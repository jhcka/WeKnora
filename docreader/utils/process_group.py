"""Bounded process-group ownership registry and cleanup for Docreader."""

from __future__ import annotations

import logging
import os
import selectors
import signal
import subprocess
import threading
import time
from dataclasses import dataclass, field
from typing import Callable, Optional

logger = logging.getLogger(__name__)
_REAL_POPEN = subprocess.Popen


class ProcessShutdownError(RuntimeError):
    """Raised when Docreader is shutting down and refuses/aborts child work."""


@dataclass(eq=False)
class OwnedProcessGroup:
    """Binds a detached POSIX process group to its live Popen handle."""

    pgid: Optional[int]
    process: subprocess.Popen
    lock: threading.Lock = field(default_factory=threading.Lock)
    reaped: bool = False
    unregistered: bool = False

    def is_reaped_locked(self) -> bool:
        return self.reaped or getattr(self.process, "returncode", None) is not None


@dataclass(frozen=True)
class ProcessCleanupReport:
    """Explicit outcome buckets for server-close process-group cleanup."""

    cleaned: tuple[int, ...] = ()
    already_reaped: tuple[int, ...] = ()
    failed: tuple[int, ...] = ()
    unknown: tuple[int, ...] = ()


_REGISTRY_LOCK = threading.Lock()
_SHUTTING_DOWN = False
_STOP_EVENT = threading.Event()
_OWNED_GROUPS: dict[int, OwnedProcessGroup] = {}


def is_shutting_down() -> bool:
    with _REGISTRY_LOCK:
        return _SHUTTING_DOWN


def wait_for_retry_or_shutdown(seconds: float) -> bool:
    """Sleep up to seconds, returning True immediately if shutdown began."""
    if is_shutting_down():
        return True
    if seconds <= 0:
        return is_shutting_down()
    return _STOP_EVENT.wait(seconds)


def reset_shutdown_state() -> None:
    """Reset shutdown flag and registry (for unit tests only)."""
    global _SHUTTING_DOWN
    with _REGISTRY_LOCK:
        _SHUTTING_DOWN = False
        _STOP_EVENT.clear()
        _OWNED_GROUPS.clear()


def _extract_pgid(process: subprocess.Popen, is_posix: bool) -> Optional[int]:
    if not is_posix:
        return None
    raw_pid = getattr(process, "pid", None)
    if isinstance(raw_pid, int) and not isinstance(raw_pid, bool) and raw_pid > 0:
        return raw_pid
    return None


def spawn_owned_process(
    cmd: list[str],
    *,
    popen_fn: Callable[..., subprocess.Popen] = subprocess.Popen,
    stdout=subprocess.PIPE,
    stderr=subprocess.PIPE,
    env=None,
) -> OwnedProcessGroup:
    """Atomically check shutdown, spawn in a new session, and register ownership."""
    is_posix = os.name == "posix"
    popen_kwargs = {
        "stdout": stdout,
        "stderr": stderr,
        "start_new_session": is_posix,
    }
    if env is not None:
        popen_kwargs["env"] = env

    with _REGISTRY_LOCK:
        if _SHUTTING_DOWN:
            raise ProcessShutdownError("Docreader server is shutting down")
        proc = popen_fn(cmd, **popen_kwargs)
        pgid = _extract_pgid(proc, is_posix)
        owned = OwnedProcessGroup(pgid=pgid, process=proc)
        _OWNED_GROUPS[id(owned)] = owned
        return owned


def register_owned_process(
    process: subprocess.Popen, pgid: Optional[int] = None
) -> OwnedProcessGroup:
    """Register an already-created Popen handle under atomic shutdown protection."""
    resolved_pgid = (
        pgid
        if (isinstance(pgid, int) and not isinstance(pgid, bool) and pgid > 0)
        else _extract_pgid(process, os.name == "posix")
    )
    owned = OwnedProcessGroup(pgid=resolved_pgid, process=process)
    with _REGISTRY_LOCK:
        if _SHUTTING_DOWN:
            with owned.lock:
                _terminate_and_reap_locked(owned, immediate_kill=True)
            raise ProcessShutdownError("Docreader server is shutting down")
        _OWNED_GROUPS[id(owned)] = owned
        return owned


def unregister_owned_process(owned: Optional[OwnedProcessGroup]) -> None:
    if owned is None:
        return
    with _REGISTRY_LOCK:
        owned.unregistered = True
        _OWNED_GROUPS.pop(id(owned), None)


def snapshot_owned_pgids() -> tuple[int, ...]:
    """Return active owned PGIDs (only entries whose process handle is still registered)."""
    with _REGISTRY_LOCK:
        return tuple(
            sorted(
                g.pgid
                for g in _OWNED_GROUPS.values()
                if g.pgid is not None and not g.reaped
            )
        )


def signal_process_group(pgid: int, sig: int) -> None:
    """Send sig to pgid without touching unrelated process groups."""
    if pgid <= 0:
        return
    try:
        os.killpg(pgid, sig)
    except OSError:
        pass


def close_process_pipes(process: subprocess.Popen) -> None:
    for pipe in (getattr(process, "stdout", None), getattr(process, "stderr", None)):
        if pipe is not None:
            try:
                pipe.close()
            except OSError:
                pass


def reap_and_close_pipes(
    process: subprocess.Popen, reap_timeout: float = 1.0
) -> bool:
    """Wait boundedly for the direct child and close pipes without draining EOF."""
    reaped = False
    try:
        process.wait(timeout=reap_timeout)
        reaped = True
    except subprocess.TimeoutExpired:
        try:
            process.kill()
        except OSError:
            pass
        try:
            process.wait(timeout=reap_timeout)
            reaped = True
        except subprocess.TimeoutExpired:
            logger.warning(
                "Timed-out command pid=%s did not exit after SIGKILL",
                getattr(process, "pid", "unknown"),
            )
    finally:
        close_process_pipes(process)
    return reaped


def _terminate_and_reap_locked(
    owned: OwnedProcessGroup,
    *,
    grace_period: float = 0.5,
    reap_timeout: float = 1.0,
    immediate_kill: bool = False,
) -> str:
    """Terminate an un-reaped owned process group under owned.lock.

    Never calls process.wait() between SIGTERM and SIGKILL, and never signals
    pgid if the leader has already been reaped (preventing PID/PGID reuse
    from signaling an unrelated foreign generation).
    """
    proc = owned.process
    pgid = owned.pgid

    if owned.is_reaped_locked():
        owned.reaped = True
        close_process_pipes(proc)
        unregister_owned_process(owned)
        return "already_reaped"

    try:
        if pgid is None:
            try:
                proc.kill()
            except OSError:
                pass
        elif immediate_kill or grace_period <= 0:
            signal_process_group(pgid, signal.SIGKILL)
        else:
            signal_process_group(pgid, signal.SIGTERM)
            time.sleep(grace_period)
            if not owned.is_reaped_locked():
                signal_process_group(pgid, signal.SIGKILL)

        reaped = reap_and_close_pipes(proc, reap_timeout=reap_timeout)
        if reaped or getattr(proc, "returncode", None) is not None:
            owned.reaped = True
            return "cleaned"
        return "unknown_unreaped"
    finally:
        unregister_owned_process(owned)


def terminate_and_reap(
    process: subprocess.Popen,
    pgid: Optional[int],
    *,
    grace_period: float = 0.5,
    reap_timeout: float = 1.0,
    immediate_kill: bool = False,
) -> str:
    """Boundedly terminate and reap a process/group without signaling after reap."""
    owned = OwnedProcessGroup(pgid=pgid, process=process)
    with owned.lock:
        return _terminate_and_reap_locked(
            owned,
            grace_period=grace_period,
            reap_timeout=reap_timeout,
            immediate_kill=immediate_kill,
        )


def terminate_and_reap_owned(
    owned: OwnedProcessGroup,
    *,
    grace_period: float = 0.5,
    reap_timeout: float = 1.0,
    immediate_kill: bool = False,
) -> str:
    with owned.lock:
        return _terminate_and_reap_locked(
            owned,
            grace_period=grace_period,
            reap_timeout=reap_timeout,
            immediate_kill=immediate_kill,
        )


def communicate_owned(
    owned: OwnedProcessGroup,
    cmd: list[str],
    *,
    timeout: Optional[float] = None,
) -> tuple[bytes, bytes, int]:
    """Read stdout/stderr and reap only under owned.lock.

    For real POSIX subprocess.Popen instances, reads pipes with selectors and
    polls exit via os.waitid(WNOHANG | WNOWAIT) so the direct child stays
    un-reaped (kernel-pinning its PGID) until either normal exit is reaped
    inside owned.lock or cleanup kills it, and pipe.close() never blocks.
    """
    proc = owned.process
    if os.name != "posix" or not isinstance(proc, _REAL_POPEN):
        stdout, stderr = proc.communicate(timeout=timeout)
        with owned.lock:
            owned.reaped = True
            unregister_owned_process(owned)
        if is_shutting_down():
            raise ProcessShutdownError("Docreader server is shutting down")
        return stdout, stderr, proc.returncode

    stdout_chunks: list[bytes] = []
    stderr_chunks: list[bytes] = []
    selector = selectors.DefaultSelector()
    pipe_map: dict[int, tuple[object, list[bytes]]] = {}
    for pipe, chunks in ((proc.stdout, stdout_chunks), (proc.stderr, stderr_chunks)):
        if pipe is not None:
            fd = pipe.fileno()
            pipe_map[fd] = (pipe, chunks)
            selector.register(fd, selectors.EVENT_READ, data=chunks)

    deadline = None if timeout is None else (time.monotonic() + timeout)
    exited = False
    try:
        while True:
            if is_shutting_down():
                raise ProcessShutdownError("Docreader server is shutting down")

            if not exited:
                try:
                    if os.waitid(os.P_PID, proc.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is not None:
                        exited = True
                except OSError:
                    exited = True

            if exited and not selector.get_map():
                break

            wait_slice = 0.05
            if deadline is not None:
                left = deadline - time.monotonic()
                if left <= 0:
                    raise subprocess.TimeoutExpired(cmd, timeout)
                wait_slice = min(wait_slice, left)

            if selector.get_map():
                events = selector.select(timeout=wait_slice)
                for key, _ in events:
                    try:
                        chunk = os.read(key.fd, 65536)
                    except BlockingIOError:
                        continue
                    except OSError:
                        chunk = b""
                    if chunk:
                        key.data.append(chunk)
                    else:
                        selector.unregister(key.fd)
            else:
                _STOP_EVENT.wait(wait_slice)
    finally:
        selector.close()

    with owned.lock:
        if is_shutting_down():
            raise ProcessShutdownError("Docreader server is shutting down")
        if not owned.is_reaped_locked():
            proc.wait(timeout=0)
            owned.reaped = True
        close_process_pipes(proc)
        unregister_owned_process(owned)

    return b"".join(stdout_chunks), b"".join(stderr_chunks), proc.returncode


def cleanup_owned_process_groups(
    grace_period: float = 0.5, reap_timeout: float = 1.0
) -> ProcessCleanupReport:
    """Atomically close new spawns and boundedly clean up all active owned groups."""
    global _SHUTTING_DOWN
    with _REGISTRY_LOCK:
        _SHUTTING_DOWN = True
        _STOP_EVENT.set()
        groups = list(_OWNED_GROUPS.values())

    cleaned: list[int] = []
    already_reaped: list[int] = []
    failed: list[int] = []
    unknown: list[int] = []

    for owned in groups:
        pid_label = (
            owned.pgid
            if owned.pgid is not None
            else getattr(owned.process, "pid", 0)
        )
        try:
            with owned.lock:
                outcome = _terminate_and_reap_locked(
                    owned, grace_period=grace_period, reap_timeout=reap_timeout
                )
        except Exception as exc:
            logger.warning(
                "Failed cleaning up owned process group %s: %s", pid_label, exc
            )
            failed.append(pid_label)
            continue

        if outcome == "cleaned":
            cleaned.append(pid_label)
        elif outcome == "already_reaped":
            already_reaped.append(pid_label)
        else:
            unknown.append(pid_label)

    report = ProcessCleanupReport(
        cleaned=tuple(cleaned),
        already_reaped=tuple(already_reaped),
        failed=tuple(failed),
        unknown=tuple(unknown),
    )
    if report.unknown or report.failed:
        logger.warning(
            "Owned process group cleanup finished with incomplete items: unknown=%s failed=%s",
            report.unknown,
            report.failed,
        )
    return report
