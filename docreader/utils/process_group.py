"""Bounded process-group ownership registry and cleanup for Docreader."""

from __future__ import annotations

import errno
import logging
import os
import selectors
import signal
import subprocess
import sys
import threading
import time
from dataclasses import dataclass, field
from typing import Callable, Optional

logger = logging.getLogger(__name__)
_REAL_POPEN = subprocess.Popen
_REAL_KILLPG = getattr(os, "killpg", None)


class ProcessShutdownError(RuntimeError):
    """Raised when Docreader is shutting down and refuses/aborts child work."""


class ProcessCleanupError(RuntimeError):
    """Raised when owned child process-group cleanup fails or remains unconfirmed."""

    def __init__(
        self,
        message: str,
        *,
        outcome: str,
        pgid: Optional[int] = None,
        cause: Optional[BaseException] = None,
    ) -> None:
        super().__init__(message)
        self.outcome = outcome
        self.pgid = pgid
        self.cause = cause


@dataclass(frozen=True)
class SignalResult:
    """Explicit result of signaling a child process group or process."""

    ok: bool
    not_found: bool = False
    error: Optional[OSError] = None


@dataclass(eq=False)
class OwnedProcessGroup:
    """Binds a detached POSIX process group to its live Popen handle."""

    pgid: Optional[int]
    process: subprocess.Popen
    lock: threading.Lock = field(default_factory=threading.Lock)
    reaped: bool = False
    unregistered: bool = False
    last_signal_error: Optional[OSError] = None
    last_outcome: Optional[str] = None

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
                outcome = _terminate_and_reap_locked(owned, immediate_kill=True)
            if outcome in ("failed", "unknown_unreaped"):
                _OWNED_GROUPS[id(owned)] = owned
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
    """Return owned PGIDs still retained in the registry (including unconfirmed ones)."""
    with _REGISTRY_LOCK:
        return tuple(
            sorted(
                g.pgid
                for g in _OWNED_GROUPS.values()
                if g.pgid is not None
            )
        )


def _is_esrch(exc: OSError) -> bool:
    return isinstance(exc, ProcessLookupError) or getattr(exc, "errno", None) == errno.ESRCH


def _is_darwin_zombie_empty_group(
    proc: Optional[subprocess.Popen],
    pgid: int,
    exc: OSError,
    killpg_call: Callable[[int, int], None],
) -> bool:
    """On Darwin/XNU, killpg() returns EPERM when only our unreaped zombie leader remains."""
    if (
        sys.platform != "darwin"
        or _REAL_KILLPG is None
        or killpg_call is not _REAL_KILLPG
        or not isinstance(proc, _REAL_POPEN)
        or getattr(exc, "errno", None) != errno.EPERM
    ):
        return False
    try:
        exited = (
            os.waitid(os.P_PID, proc.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT)
            is not None
        )
    except OSError:
        return False
    if not exited:
        return False
    try:
        _REAL_KILLPG(pgid, 0)
        return False
    except OSError as probe_exc:
        return getattr(probe_exc, "errno", None) == errno.EPERM


def signal_process_group(
    pgid: int,
    sig: int,
    *,
    killpg_fn: Optional[Callable[[int, int], None]] = None,
    process: Optional[subprocess.Popen] = None,
) -> SignalResult:
    """Send sig to pgid and distinguish ESRCH (already gone) from real errors."""
    if pgid <= 0:
        return SignalResult(ok=False, error=OSError(errno.EINVAL, f"Invalid pgid: {pgid}"))
    killpg_call = os.killpg if killpg_fn is None else killpg_fn
    try:
        killpg_call(pgid, sig)
        return SignalResult(ok=True)
    except OSError as exc:
        if _is_esrch(exc) or (
            sig == signal.SIGKILL
            and _is_darwin_zombie_empty_group(process, pgid, exc, killpg_call)
        ):
            return SignalResult(ok=True, not_found=True)
        logger.warning(
            "Failed to signal process group %s with signal %s: %s",
            pgid,
            sig,
            exc,
        )
        return SignalResult(ok=False, error=exc)


def _signal_direct_process(process: subprocess.Popen) -> SignalResult:
    try:
        process.kill()
        return SignalResult(ok=True)
    except OSError as exc:
        if _is_esrch(exc):
            return SignalResult(ok=True, not_found=True)
        logger.warning(
            "Failed to kill child process pid=%s: %s",
            getattr(process, "pid", "unknown"),
            exc,
        )
        return SignalResult(ok=False, error=exc)


def close_process_pipes(process: subprocess.Popen) -> None:
    for pipe in (getattr(process, "stdout", None), getattr(process, "stderr", None)):
        if pipe is not None:
            try:
                pipe.close()
            except OSError:
                pass


def _reap_and_close_pipes_with_error(
    process: subprocess.Popen, reap_timeout: float = 1.0
) -> tuple[bool, Optional[OSError]]:
    """Wait boundedly for the direct child, surface non-ESRCH kill errors, and close pipes."""
    reaped = False
    kill_error: Optional[OSError] = None
    try:
        process.wait(timeout=reap_timeout)
        reaped = True
    except subprocess.TimeoutExpired:
        kill_res = _signal_direct_process(process)
        if not kill_res.ok:
            kill_error = kill_res.error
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
    return reaped, kill_error


def reap_and_close_pipes(
    process: subprocess.Popen, reap_timeout: float = 1.0
) -> bool:
    """Wait boundedly for the direct child and close pipes without draining EOF."""
    reaped, _ = _reap_and_close_pipes_with_error(process, reap_timeout=reap_timeout)
    return reaped


def _terminate_and_reap_locked(
    owned: OwnedProcessGroup,
    *,
    grace_period: float = 0.5,
    reap_timeout: float = 1.0,
    immediate_kill: bool = False,
    killpg_fn: Optional[Callable[[int, int], None]] = None,
    sleep_fn: Optional[Callable[[float], None]] = None,
    is_posix: Optional[bool] = None,
) -> str:
    """Signal and reap an owned process group under owned.lock.

    Retains ownership when cleanup fails or cannot be confirmed so retries or
    close() callers observe it; never re-signals a numeric PGID once the leader
    has already been reaped after a prior signaling failure.
    """
    proc = owned.process
    pgid = owned.pgid
    if is_posix is False:
        pgid = None
    sleep_call = time.sleep if sleep_fn is None else sleep_fn

    if owned.is_reaped_locked():
        if owned.last_signal_error is not None:
            close_process_pipes(proc)
            owned.last_outcome = "unknown_unreaped"
            return "unknown_unreaped"
        owned.reaped = True
        owned.last_outcome = "already_reaped"
        close_process_pipes(proc)
        unregister_owned_process(owned)
        return "already_reaped"

    signal_errors: list[OSError] = []
    if pgid is None:
        res = _signal_direct_process(proc)
        if not res.ok and res.error is not None:
            signal_errors.append(res.error)
    elif immediate_kill or grace_period <= 0:
        res = signal_process_group(
            pgid, signal.SIGKILL, killpg_fn=killpg_fn, process=proc
        )
        if not res.ok and res.error is not None:
            signal_errors.append(res.error)
    else:
        term_res = signal_process_group(
            pgid, signal.SIGTERM, killpg_fn=killpg_fn, process=proc
        )
        if not term_res.ok and term_res.error is not None:
            signal_errors.append(term_res.error)
        sleep_call(grace_period)
        if not owned.is_reaped_locked():
            kill_res = signal_process_group(
                pgid, signal.SIGKILL, killpg_fn=killpg_fn, process=proc
            )
            if not kill_res.ok and kill_res.error is not None:
                signal_errors.append(kill_res.error)

    reaped, reap_signal_err = _reap_and_close_pipes_with_error(
        proc, reap_timeout=reap_timeout
    )
    if reap_signal_err is not None:
        signal_errors.append(reap_signal_err)

    if reaped or getattr(proc, "returncode", None) is not None:
        owned.reaped = True

    if signal_errors:
        owned.last_signal_error = signal_errors[-1]
        owned.last_outcome = "failed"
        return "failed"

    if owned.reaped:
        owned.last_signal_error = None
        owned.last_outcome = "cleaned"
        unregister_owned_process(owned)
        return "cleaned"

    owned.last_outcome = "unknown_unreaped"
    return "unknown_unreaped"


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
    killpg_fn: Optional[Callable[[int, int], None]] = None,
    sleep_fn: Optional[Callable[[float], None]] = None,
    is_posix: Optional[bool] = None,
) -> str:
    with owned.lock:
        return _terminate_and_reap_locked(
            owned,
            grace_period=grace_period,
            reap_timeout=reap_timeout,
            immediate_kill=immediate_kill,
            killpg_fn=killpg_fn,
            sleep_fn=sleep_fn,
            is_posix=is_posix,
        )


def cleanup_failed_owned(
    owned: OwnedProcessGroup,
    *,
    grace_period: float = 0.5,
    reap_timeout: float = 1.0,
    immediate_kill: bool = False,
    killpg_fn: Optional[Callable[[int, int], None]] = None,
    sleep_fn: Optional[Callable[[float], None]] = None,
    is_posix: Optional[bool] = None,
) -> Optional[ProcessCleanupError]:
    """Terminate an owned process group on error/timeout and return ProcessCleanupError if incomplete."""
    outcome = terminate_and_reap_owned(
        owned,
        grace_period=grace_period,
        reap_timeout=reap_timeout,
        immediate_kill=immediate_kill,
        killpg_fn=killpg_fn,
        sleep_fn=sleep_fn,
        is_posix=is_posix,
    )
    if outcome in ("cleaned", "already_reaped"):
        return None
    return ProcessCleanupError(
        f"Owned process cleanup incomplete (pgid={owned.pgid}, outcome={outcome})",
        outcome=outcome,
        pgid=owned.pgid,
        cause=owned.last_signal_error,
    )


def attach_cleanup_error(
    exc: BaseException, cleanup_err: Optional[ProcessCleanupError]
) -> BaseException:
    """Attach explicit cleanup failure metadata onto a raised exception."""
    if cleanup_err is None:
        return exc
    setattr(exc, "cleanup_outcome", cleanup_err.outcome)
    setattr(exc, "cleanup_error", cleanup_err)
    if exc.__cause__ is None:
        exc.__cause__ = cleanup_err
    return exc


def has_cleanup_error(exc: BaseException) -> bool:
    """Return True if exc is or carries an unconfirmed/failed cleanup error."""
    return isinstance(exc, ProcessCleanupError) or (
        getattr(exc, "cleanup_error", None) is not None
        or isinstance(getattr(exc, "__cause__", None), ProcessCleanupError)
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
        elif outcome == "failed":
            failed.append(pid_label)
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
