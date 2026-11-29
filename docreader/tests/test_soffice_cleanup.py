import os
import shlex
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest.mock import Mock, call, patch

from docreader.parser.excel_convert import run_soffice


@unittest.skipUnless(os.name == "posix", "process-group cleanup is POSIX-specific")
class TestRunSofficeCleanup(unittest.TestCase):
    def test_normal_command_returns_output(self):
        res = run_soffice([sys.executable, "-c", "print('ok')"], timeout=5)
        self.assertEqual(res.returncode, 0)
        self.assertEqual(res.stdout.strip(), b"ok")

    def test_timeout_kills_same_group_descendants_without_touching_unrelated_session(self):
        unrelated = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(30)"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
        )
        try:
            with tempfile.TemporaryDirectory() as temp_dir:
                child_pid_file = Path(temp_dir) / "child.pid"
                cmd = [
                    "sh",
                    "-c",
                    f"sleep 30 & echo $! > {shlex.quote(str(child_pid_file))}; wait",
                ]
                with self.assertRaises(subprocess.TimeoutExpired):
                    run_soffice(cmd, timeout=0.15)

                deadline = time.monotonic() + 2.0
                while not child_pid_file.exists() or not child_pid_file.stat().st_size:
                    if time.monotonic() >= deadline:
                        self.fail("child process did not write pid file")
                    time.sleep(0.01)
                child_pid = int(child_pid_file.read_text().strip())

                kill_deadline = time.monotonic() + 1.5
                while True:
                    try:
                        os.kill(child_pid, 0)
                    except ProcessLookupError:
                        break
                    if time.monotonic() >= kill_deadline:
                        self.fail(f"same-group descendant {child_pid} survived timeout cleanup")
                    time.sleep(0.02)

            self.assertIsNone(
                unrelated.poll(),
                "unrelated session process was terminated by run_soffice cleanup",
            )
        finally:
            try:
                os.killpg(unrelated.pid, signal.SIGKILL)
            except OSError:
                pass
            unrelated.wait(timeout=2)

    def test_timeout_returns_bounded_when_escaped_writer_holds_pipe(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            escaped_pid_file = Path(temp_dir) / "escaped.pid"
            cmd = [
                sys.executable,
                "-c",
                (
                    "import os, time\n"
                    f"pid_file = {str(escaped_pid_file)!r}\n"
                    "if os.fork() == 0:\n"
                    "    os.setsid()\n"
                    "    with open(pid_file, 'w', encoding='utf-8') as handle:\n"
                    "        handle.write(str(os.getpid()))\n"
                    "    time.sleep(5)\n"
                    "    os._exit(0)\n"
                    "time.sleep(30)\n"
                ),
            ]
            started = time.monotonic()
            with self.assertRaises(subprocess.TimeoutExpired):
                run_soffice(cmd, timeout=0.15)
            elapsed = time.monotonic() - started
            self.assertLess(
                elapsed,
                2.5,
                f"run_soffice hung {elapsed:.2f}s waiting on escaped pipe writer",
            )

            deadline = time.monotonic() + 2.0
            while not escaped_pid_file.exists() or not escaped_pid_file.stat().st_size:
                if time.monotonic() >= deadline:
                    self.fail("escaped writer did not write pid file")
                time.sleep(0.01)
            escaped_pid = int(escaped_pid_file.read_text().strip())
            try:
                os.kill(escaped_pid, signal.SIGKILL)
            except ProcessLookupError:
                pass

    def test_keyboard_interrupt_kills_group_bounds_reap_and_reraises(self):
        proc = Mock(pid=43210, returncode=None)
        proc.stdout = Mock()
        proc.stderr = Mock()
        proc.communicate.side_effect = KeyboardInterrupt()
        proc.wait.return_value = -signal.SIGKILL

        with (
            patch("docreader.parser.excel_convert.subprocess.Popen", return_value=proc),
            patch("docreader.utils.process_group.os.killpg") as killpg,
        ):
            with self.assertRaises(KeyboardInterrupt):
                run_soffice(["soffice"], timeout=1.0)

        killpg.assert_called_with(43210, signal.SIGKILL)
        self.assertEqual(proc.communicate.call_args_list, [call(timeout=1.0)])
        proc.wait.assert_called()
        proc.stdout.close.assert_called_once_with()
        proc.stderr.close.assert_called_once_with()

    def test_owned_pgid_registry_cleanup_only_targets_registered_groups(self):
        from docreader.utils.process_group import (
            cleanup_owned_process_groups,
            register_owned_process,
            reset_shutdown_state,
            snapshot_owned_pgids,
            unregister_owned_process,
        )

        owned_proc = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(30)"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
        )
        unrelated = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(30)"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
        )
        owned_handle = None
        try:
            owned_handle = register_owned_process(owned_proc, owned_proc.pid)
            self.assertIn(owned_proc.pid, snapshot_owned_pgids())
            report = cleanup_owned_process_groups(grace_period=0.05)
            if sys.platform == "darwin":
                # On Darwin/XNU, post-SIGTERM killpg(SIGKILL) when only a zombie
                # leader remains returns EPERM identically to a MAC/permission-refused
                # live group, so cleanup refuses to infer empty and keeps ownership.
                self.assertIn(owned_proc.pid, report.failed + report.cleaned)
                if owned_proc.pid in report.failed:
                    self.assertIn(owned_proc.pid, snapshot_owned_pgids())
            else:
                self.assertIn(owned_proc.pid, report.cleaned)
                self.assertNotIn(owned_proc.pid, snapshot_owned_pgids())
            self.assertIsNotNone(owned_proc.poll())
            self.assertIsNone(unrelated.poll())
        finally:
            unregister_owned_process(owned_handle)
            reset_shutdown_state()
            for p in (owned_proc, unrelated):
                try:
                    os.killpg(p.pid, signal.SIGKILL)
                except OSError:
                    pass
                try:
                    p.wait(timeout=1)
                except subprocess.TimeoutExpired:
                    pass

    def test_servicer_close_cleans_up_owned_process_groups(self):
        from docreader.main import DocReaderServicer

        servicer = object.__new__(DocReaderServicer)
        servicer._preprocess_runner = Mock()
        servicer._preprocess_executor = Mock()
        with patch("docreader.main.cleanup_owned_process_groups") as cleanup_pgids:
            servicer.close()

        servicer._preprocess_runner.close.assert_called_once_with()
        servicer._preprocess_executor.shutdown.assert_called_once_with(
            wait=True, cancel_futures=True
        )
        cleanup_pgids.assert_called_once_with()


class _FakePipe:
    def __init__(self):
        self.closed = False

    def close(self):
        self.closed = True


class _FakeReapReuseProcess:
    """In-memory subprocess.Popen double that marks PGID reused once wait() reaps it."""

    def __init__(self, pid: int, *, communicate_exc: BaseException | None = None, wait_timeout_forever: bool = False):
        self.pid = pid
        self.returncode = None
        self.stdout = _FakePipe()
        self.stderr = _FakePipe()
        self.reaped = False
        self.foreign_generation = False
        self.killed_direct = False
        self.wait_calls = 0
        self._communicate_exc = communicate_exc
        self._wait_timeout_forever = wait_timeout_forever

    def communicate(self, timeout=None):
        if self._communicate_exc is not None:
            raise self._communicate_exc
        self.wait(timeout=timeout)
        return b"", b""

    def wait(self, timeout=None):
        self.wait_calls += 1
        if self._wait_timeout_forever:
            raise subprocess.TimeoutExpired(["fake"], timeout or 0)
        self.reaped = True
        self.returncode = 0
        self.foreign_generation = True
        return 0

    def kill(self):
        self.killed_direct = True


@unittest.skipUnless(os.name == "posix", "process-group cleanup is POSIX-specific")
class TestLifecycleRacesAndPgidReuse(unittest.TestCase):
    def tearDown(self):
        try:
            from docreader.utils.process_group import reset_shutdown_state
            reset_shutdown_state()
        except ImportError:
            pass

    def test_r1_server_close_stops_excel_retry_without_spawning_new_group(self):
        from docreader.main import DocReaderServicer
        from docreader.parser.excel_convert import convert_excel_to_xlsx_bytes
        from docreader.utils.process_group import snapshot_owned_pgids

        spawned_pids = []
        first_spawned = __import__("threading").Event()
        real_popen = subprocess.Popen

        def fake_popen(cmd, **kwargs):
            # Replace soffice binary with a harmless sleep child so real Popen/PGID/pipes run.
            sleep_cmd = [sys.executable, "-c", "import time; time.sleep(30)"]
            proc = real_popen(sleep_cmd, **kwargs)
            spawned_pids.append(proc.pid)
            first_spawned.set()
            return proc

        result_holder = {}

        def run_convert():
            result_holder["value"] = convert_excel_to_xlsx_bytes(b"not-real-xls", suffix=".xls")

        servicer = object.__new__(DocReaderServicer)
        servicer._preprocess_runner = Mock()
        servicer._preprocess_executor = Mock()

        with (
            patch("docreader.parser.excel_convert.find_soffice", return_value="/usr/bin/soffice"),
            patch("docreader.parser.excel_convert.subprocess.Popen", side_effect=fake_popen),
        ):
            worker = __import__("threading").Thread(target=run_convert, daemon=True)
            worker.start()
            self.assertTrue(first_spawned.wait(timeout=3.0), "first conversion did not spawn")

            # Wait until registered before calling server close.
            deadline = time.monotonic() + 2.0
            while not snapshot_owned_pgids() and time.monotonic() < deadline:
                time.sleep(0.01)

            report = servicer.close()
            worker.join(timeout=3.0)

        self.assertFalse(worker.is_alive(), "conversion thread hung after server close")
        self.assertIsNone(result_holder.get("value"))
        self.assertEqual(len(spawned_pids), 1, f"retry spawned new process after close: {spawned_pids}")
        if sys.platform == "darwin":
            # Darwin/XNU returns EPERM on post-SIGTERM killpg(SIGKILL) over zombie-only
            # or unpermitted groups; unconfirmable EPERM must remain failed & retained.
            self.assertEqual(set(report.cleaned) | set(report.failed), set(spawned_pids))
            self.assertEqual(snapshot_owned_pgids(), tuple(sorted(report.failed)))
        else:
            self.assertEqual(snapshot_owned_pgids(), ())
        for pid in spawned_pids:
            with self.assertRaises(ProcessLookupError):
                os.kill(pid, 0)

    def test_r1_ppt_convert_refuses_spawn_after_server_close(self):
        from docreader.main import DocReaderServicer
        from docreader.parser.ppt_convert import convert_ppt_to_pptx_bytes

        servicer = object.__new__(DocReaderServicer)
        servicer._preprocess_runner = Mock()
        servicer._preprocess_executor = Mock()
        servicer.close()

        with (
            patch("docreader.parser.ppt_convert.find_soffice", return_value="/usr/bin/soffice"),
            patch("docreader.parser.excel_convert.subprocess.Popen") as popen_mock,
        ):
            out = convert_ppt_to_pptx_bytes(b"not-real-ppt", suffix=".ppt")

        self.assertIsNone(out)
        popen_mock.assert_not_called()

    def test_r2_doc_sandbox_non_timeout_exception_kills_live_child_before_unregister(self):
        from docreader.parser.doc_parser import SandboxExecutor
        from docreader.utils.process_group import snapshot_owned_pgids

        real_proc = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(30)"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            start_new_session=True,
        )
        try:
            for exc_cls in (KeyboardInterrupt, RuntimeError):
                proc = real_proc
                if proc.poll() is not None:
                    proc = subprocess.Popen(
                        [sys.executable, "-c", "import time; time.sleep(30)"],
                        stdout=subprocess.PIPE,
                        stderr=subprocess.PIPE,
                        start_new_session=True,
                    )
                with (
                    patch("docreader.parser.doc_parser.subprocess.Popen", return_value=proc),
                    patch("docreader.parser.doc_parser.communicate_owned", side_effect=exc_cls("injected failure")),
                ):
                    with self.assertRaises(exc_cls) as raised_ctx:
                        SandboxExecutor(default_timeout=1)._execute_with_proxy(["soffice"])

                if exc_cls is KeyboardInterrupt or sys.platform != "darwin":
                    self.assertEqual(snapshot_owned_pgids(), ())
                else:
                    outcome = getattr(raised_ctx.exception, "cleanup_outcome", None)
                    if outcome == "failed":
                        self.assertIn(proc.pid, snapshot_owned_pgids())
                    else:
                        self.assertEqual(snapshot_owned_pgids(), ())
                self.assertIsNotNone(
                    proc.poll(),
                    f"DOC child pid={proc.pid} stayed alive after {exc_cls.__name__}",
                )
        finally:
            try:
                os.killpg(real_proc.pid, signal.SIGKILL)
            except OSError:
                pass
            try:
                real_proc.wait(timeout=1)
            except subprocess.TimeoutExpired:
                pass

    def test_pgid_reuse_terminate_and_reap_never_signals_foreign_generation(self):
        from docreader.utils.process_group import terminate_and_reap

        fake_proc = _FakeReapReuseProcess(424242, communicate_exc=subprocess.TimeoutExpired(["soffice"], 0.1))
        signals_sent = []

        def record_killpg(pgid, sig):
            signals_sent.append((pgid, sig, fake_proc.foreign_generation))

        with (
            patch("docreader.utils.process_group.os.killpg", side_effect=record_killpg),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            outcome = terminate_and_reap(fake_proc, 424242, grace_period=0.02, reap_timeout=0.05)

        self.assertEqual(outcome, "cleaned")

        self.assertTrue(any(sig == signal.SIGKILL for _, sig, _ in signals_sent))
        foreign_signals = [item for item in signals_sent if item[2]]
        self.assertEqual(foreign_signals, [], f"sent signals to foreign generation: {signals_sent}")
        self.assertTrue(fake_proc.stdout.closed)
        self.assertTrue(fake_proc.stderr.closed)

    def test_pgid_reuse_doc_sandbox_never_signals_foreign_generation(self):
        from docreader.parser.doc_parser import SandboxExecutor

        fake_proc = _FakeReapReuseProcess(424243, communicate_exc=subprocess.TimeoutExpired(["soffice"], 0.1))
        signals_sent = []

        def record_killpg(pgid, sig):
            signals_sent.append((pgid, sig, fake_proc.foreign_generation))

        with (
            patch("docreader.parser.doc_parser.os.name", "posix"),
            patch("docreader.parser.doc_parser.subprocess.Popen", return_value=fake_proc),
            patch("docreader.parser.doc_parser.os.killpg", side_effect=record_killpg),
            patch("docreader.parser.doc_parser.time.sleep"),
        ):
            with self.assertRaises(RuntimeError):
                SandboxExecutor(default_timeout=1)._execute_with_proxy(["soffice"])

        foreign_signals = [item for item in signals_sent if item[2]]
        self.assertEqual(foreign_signals, [], f"DOC SandboxExecutor signaled foreign generation: {signals_sent}")

    def test_pgid_reuse_server_registry_never_signals_reaped_or_probed_pgid(self):
        from docreader.utils.process_group import (
            cleanup_owned_process_groups,
            register_owned_process,
        )

        fake_proc = _FakeReapReuseProcess(424244)
        # Simulate leader already reaped before server cleanup runs (reused numeric PGID).
        fake_proc.wait()
        signals_sent = []

        def record_killpg(pgid, sig):
            signals_sent.append((pgid, sig, fake_proc.foreign_generation))

        register_owned_process(fake_proc, 424244)
        with patch("docreader.utils.process_group.os.killpg", side_effect=record_killpg):
            report = cleanup_owned_process_groups(grace_period=0.02)

        self.assertEqual(signals_sent, [], f"registry signaled already-reaped foreign PGID: {signals_sent}")
        self.assertIn(424244, report.already_reaped)
        self.assertEqual(report.cleaned, ())

    def test_cleanup_reports_unknown_when_reap_times_out(self):
        from docreader.utils.process_group import terminate_and_reap

        fake_proc = _FakeReapReuseProcess(424245, wait_timeout_forever=True)
        with patch("docreader.utils.process_group.os.killpg"):
            outcome = terminate_and_reap(fake_proc, 424245, grace_period=0.01, reap_timeout=0.01)

        self.assertEqual(outcome, "unknown_unreaped")
        self.assertTrue(fake_proc.stdout.closed)
        self.assertTrue(fake_proc.stderr.closed)

    def test_r1_concurrent_spawn_and_server_close_leaves_zero_live_groups(self):
        import threading
        from docreader.main import DocReaderServicer
        from docreader.utils.process_group import ProcessShutdownError, snapshot_owned_pgids

        spawned_pids = []
        pids_lock = threading.Lock()
        real_popen = subprocess.Popen

        def tracked_popen(cmd, **kwargs):
            proc = real_popen(cmd, **kwargs)
            with pids_lock:
                spawned_pids.append(proc.pid)
            return proc

        servicer = object.__new__(DocReaderServicer)
        servicer._preprocess_runner = Mock()
        servicer._preprocess_executor = Mock()

        errors = []

        def worker():
            for _ in range(4):
                try:
                    run_soffice([sys.executable, "-c", "import time; time.sleep(10)"], timeout=5)
                except ProcessShutdownError:
                    return
                except Exception as exc:
                    errors.append(exc)
                    return

        with patch("docreader.parser.excel_convert.subprocess.Popen", side_effect=tracked_popen):
            threads = [threading.Thread(target=worker, daemon=True) for _ in range(4)]
            for t in threads:
                t.start()
            time.sleep(0.08)
            report = servicer.close()
            for t in threads:
                t.join(timeout=3.0)

        self.assertEqual(errors, [])
        if sys.platform == "darwin":
            # Any group where XNU returned EPERM on SIGKILL after SIGTERM stays in
            # report.failed / report.unknown and retained in snapshot_owned_pgids()
            # rather than falsifying cleaned.
            self.assertEqual(
                snapshot_owned_pgids(),
                tuple(sorted(set(report.failed) | set(report.unknown))),
            )
        else:
            self.assertEqual(report.failed, ())
            self.assertEqual(report.unknown, ())
            self.assertEqual(snapshot_owned_pgids(), ())
        for pid in spawned_pids:
            with self.assertRaises(ProcessLookupError):
                os.kill(pid, 0)


class _RetryableFakeProcess:
    """In-memory subprocess.Popen double whose wait() behavior can change per call."""

    def __init__(self, pid: int, *, wait_outcomes=None, communicate_exc=None):
        self.pid = pid
        self.returncode = None
        self.stdout = _FakePipe()
        self.stderr = _FakePipe()
        self._wait_outcomes = list(wait_outcomes or [0])
        self._communicate_exc = communicate_exc
        self.wait_calls = 0

    def communicate(self, timeout=None):
        if self._communicate_exc is not None:
            raise self._communicate_exc
        return b"", b""

    def wait(self, timeout=None):
        self.wait_calls += 1
        outcome = self._wait_outcomes.pop(0) if len(self._wait_outcomes) > 1 else self._wait_outcomes[0]
        if isinstance(outcome, BaseException):
            raise outcome
        self.returncode = outcome
        return outcome

    def kill(self):
        pass


@unittest.skipUnless(os.name == "posix", "process-group cleanup is POSIX-specific")
class TestCleanupFailureRetentionAndSignalErrors(unittest.TestCase):
    def tearDown(self):
        from docreader.utils.process_group import reset_shutdown_state

        reset_shutdown_state()

    def test_p2_1_unknown_retains_owner_and_second_cleanup_succeeds_and_unregisters(self):
        from docreader.utils.process_group import (
            cleanup_owned_process_groups,
            register_owned_process,
            snapshot_owned_pgids,
        )

        fake_proc = _RetryableFakeProcess(
            424250,
            wait_outcomes=[
                subprocess.TimeoutExpired(["soffice"], 1.0),
                subprocess.TimeoutExpired(["soffice"], 1.0),
                0,
            ],
        )
        register_owned_process(fake_proc, 424250)

        with (
            patch("docreader.utils.process_group.os.killpg"),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report1 = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report1.unknown, (424250,))
            self.assertEqual(report1.cleaned, ())
            self.assertIn(424250, snapshot_owned_pgids())

            report2 = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report2.cleaned, (424250,))
            self.assertEqual(report2.unknown, ())
            self.assertEqual(snapshot_owned_pgids(), ())

            report3 = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report3.cleaned, ())
            self.assertEqual(report3.unknown, ())

    def test_p2_1_servicer_close_surfaces_report_and_retries_unknown_owner(self):
        from docreader.main import DocReaderServicer
        from docreader.utils.process_group import (
            register_owned_process,
            snapshot_owned_pgids,
        )

        fake_proc = _RetryableFakeProcess(
            424252,
            wait_outcomes=[
                subprocess.TimeoutExpired(["soffice"], 1.0),
                subprocess.TimeoutExpired(["soffice"], 1.0),
                0,
            ],
        )
        register_owned_process(fake_proc, 424252)

        servicer = object.__new__(DocReaderServicer)
        servicer._preprocess_runner = Mock()
        servicer._preprocess_executor = Mock()

        with (
            patch("docreader.utils.process_group.os.killpg"),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report1 = servicer.close()
            self.assertIsNotNone(report1)
            self.assertEqual(report1.unknown, (424252,))
            self.assertIn(424252, snapshot_owned_pgids())

            report2 = servicer.close()
            self.assertIsNotNone(report2)
            self.assertEqual(report2.cleaned, (424252,))
            self.assertEqual(snapshot_owned_pgids(), ())

    def test_p2_1_excel_and_doc_consumers_retain_unknown_owner_and_surface_failure(self):
        from docreader.parser.doc_parser import DocParser, SandboxExecutor
        from docreader.parser.excel_convert import convert_excel_to_xlsx_bytes
        from docreader.utils.process_group import (
            reset_shutdown_state,
            snapshot_owned_pgids,
        )

        # Excel path: run_soffice + convert_excel_to_xlsx_bytes must not drop responsibility.
        excel_proc = _RetryableFakeProcess(
            424253,
            communicate_exc=subprocess.TimeoutExpired(["soffice"], 0.1),
            wait_outcomes=[subprocess.TimeoutExpired(["soffice"], 1.0)],
        )
        with (
            patch("docreader.parser.excel_convert.find_soffice", return_value="/usr/bin/soffice"),
            patch("docreader.parser.excel_convert.subprocess.Popen", return_value=excel_proc),
            patch("docreader.utils.process_group.os.killpg"),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            with self.assertRaises(subprocess.TimeoutExpired) as ctx:
                convert_excel_to_xlsx_bytes(b"not-real-xls", suffix=".xls")
        self.assertIn(424253, snapshot_owned_pgids())
        self.assertIsNotNone(getattr(ctx.exception, "cleanup_error", None))
        reset_shutdown_state()

        # DOC path: SandboxExecutor + DocParser must retain owner and not mask as empty Document.
        doc_proc = _RetryableFakeProcess(
            424254,
            communicate_exc=subprocess.TimeoutExpired(["soffice"], 1.0),
            wait_outcomes=[subprocess.TimeoutExpired(["soffice"], 1.0)],
        )
        with (
            patch("docreader.parser.doc_parser.subprocess.Popen", return_value=doc_proc),
            patch("docreader.parser.doc_parser.os.killpg"),
            patch("docreader.parser.doc_parser.time.sleep"),
        ):
            with self.assertRaisesRegex(RuntimeError, "timeout after 1") as doc_ctx:
                SandboxExecutor(default_timeout=1)._execute_with_proxy(["soffice"])
        self.assertIn(424254, snapshot_owned_pgids())
        self.assertIsNotNone(getattr(doc_ctx.exception, "cleanup_error", None))
        reset_shutdown_state()

        doc_parser = DocParser()
        doc_proc2 = _RetryableFakeProcess(
            424256,
            communicate_exc=subprocess.TimeoutExpired(["soffice"], 1.0),
            wait_outcomes=[subprocess.TimeoutExpired(["soffice"], 1.0)],
        )
        with (
            patch("docreader.parser.doc_parser.subprocess.Popen", return_value=doc_proc2),
            patch("docreader.parser.doc_parser.os.killpg"),
            patch("docreader.parser.doc_parser.time.sleep"),
        ):
            with self.assertRaises(RuntimeError):
                doc_parser.parse_into_text(b"fake-doc")
        self.assertIn(424256, snapshot_owned_pgids())

    def test_p2_2_eperm_on_kill_or_term_is_not_masked_by_leader_wait_zero(self):
        from docreader.parser.doc_parser import SandboxExecutor
        from docreader.utils.process_group import (
            cleanup_owned_process_groups,
            register_owned_process,
            reset_shutdown_state,
            snapshot_owned_pgids,
        )

        # 1) SIGKILL raises PermissionError while leader.wait() returns 0 -> failed, retained,
        #    and subsequent cleanup must NOT resignal the already-reaped numeric PGID.
        fake_kill_perm = _RetryableFakeProcess(424251, wait_outcomes=[0])
        register_owned_process(fake_kill_perm, 424251)
        recorded_calls = []

        def killpg_kill_eperm(pgid, sig):
            recorded_calls.append((pgid, sig))
            if sig == signal.SIGKILL:
                raise PermissionError(1, "Operation not permitted")

        with (
            patch("docreader.utils.process_group.os.killpg", side_effect=killpg_kill_eperm),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report1 = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report1.failed, (424251,))
            self.assertEqual(report1.cleaned, ())
            self.assertIn(424251, snapshot_owned_pgids())

            calls_before_retry = len(recorded_calls)
            report2 = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(len(recorded_calls), calls_before_retry)
            self.assertEqual(report2.cleaned, ())
            self.assertEqual(report2.already_reaped, ())
            self.assertIn(424251, report2.unknown)

        reset_shutdown_state()

        # 2) SIGTERM raises PermissionError while leader.wait() returns 0 -> failed, not cleaned.
        fake_term_perm = _RetryableFakeProcess(424257, wait_outcomes=[0])
        register_owned_process(fake_term_perm, 424257)

        def killpg_term_eperm(pgid, sig):
            if sig == signal.SIGTERM:
                raise PermissionError(1, "Operation not permitted")

        with (
            patch("docreader.utils.process_group.os.killpg", side_effect=killpg_term_eperm),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report_term = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report_term.failed, (424257,))
            self.assertEqual(report_term.cleaned, ())
            self.assertIn(424257, snapshot_owned_pgids())

        reset_shutdown_state()

        # 3) ProcessLookupError (ESRCH) on TERM/KILL + leader.wait() == 0 -> idempotent cleaned.
        fake_esrch = _RetryableFakeProcess(424258, wait_outcomes=[0])
        register_owned_process(fake_esrch, 424258)
        with (
            patch("docreader.utils.process_group.os.killpg", side_effect=ProcessLookupError()),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report_esrch = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report_esrch.cleaned, (424258,))
            self.assertEqual(report_esrch.failed, ())
            self.assertEqual(snapshot_owned_pgids(), ())

        reset_shutdown_state()

        # 4) DOC SandboxExecutor with PermissionError on killpg + wait == 0 must retain & surface.
        doc_perm_proc = _RetryableFakeProcess(
            424255,
            communicate_exc=subprocess.TimeoutExpired(["soffice"], 1.0),
            wait_outcomes=[0],
        )
        with (
            patch("docreader.parser.doc_parser.subprocess.Popen", return_value=doc_perm_proc),
            patch(
                "docreader.parser.doc_parser.os.killpg",
                side_effect=PermissionError(1, "Operation not permitted"),
            ),
            patch("docreader.parser.doc_parser.time.sleep"),
        ):
            with self.assertRaisesRegex(RuntimeError, "timeout after 1") as doc_perm_ctx:
                SandboxExecutor(default_timeout=1)._execute_with_proxy(["soffice"])
        self.assertIn(424255, snapshot_owned_pgids())
        self.assertEqual(getattr(doc_perm_ctx.exception, "cleanup_outcome", None), "failed")

    def test_p2_1_ppt_consumer_and_main_exit_status_surface_incomplete_cleanup(self):
        from docreader import main as docreader_main
        from docreader.parser.ppt_convert import convert_ppt_to_pptx_bytes
        from docreader.utils.process_group import (
            ProcessCleanupError,
            ProcessCleanupReport,
            reset_shutdown_state,
            snapshot_owned_pgids,
        )

        # PPT path must propagate unconfirmed cleanup rather than returning None.
        ppt_proc = _RetryableFakeProcess(
            424259,
            communicate_exc=subprocess.TimeoutExpired(["soffice"], 0.1),
            wait_outcomes=[subprocess.TimeoutExpired(["soffice"], 1.0)],
        )
        with (
            patch("docreader.parser.ppt_convert.find_soffice", return_value="/usr/bin/soffice"),
            patch("docreader.parser.excel_convert.subprocess.Popen", return_value=ppt_proc),
            patch("docreader.utils.process_group.os.killpg"),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            with self.assertRaises(subprocess.TimeoutExpired) as ppt_ctx:
                convert_ppt_to_pptx_bytes(b"fake-ppt", suffix=".ppt")
        self.assertIn(424259, snapshot_owned_pgids())
        self.assertIsInstance(getattr(ppt_ctx.exception, "cleanup_error", None), ProcessCleanupError)
        reset_shutdown_state()

        # main() retries once when unknown is non-empty, then exits 1 if still incomplete.
        mock_server = Mock()
        mock_servicer = Mock()
        mock_servicer.close.side_effect = [
            ProcessCleanupReport(unknown=(424260,)),
            ProcessCleanupReport(unknown=(), failed=(424260,)),
        ]
        with (
            patch("docreader.main.grpc.server", return_value=mock_server),
            patch("docreader.main.DocReaderServicer", return_value=mock_servicer),
            patch("docreader.main.signal.signal"),
            patch("docreader.main.init_logging_request_id"),
            patch("docreader.main.docreader_pb2_grpc.add_DocReaderServicer_to_server"),
            patch("docreader.main.health_pb2_grpc.add_HealthServicer_to_server"),
        ):
            with self.assertRaises(SystemExit) as exit_ctx:
                docreader_main.main()
        self.assertEqual(exit_ctx.exception.code, 1)
        self.assertEqual(mock_servicer.close.call_count, 2)

    def test_p2_darwin_zombie_plus_eperm_live_group_must_fail_not_cleaned(self):
        """Pure recorder test entering the Darwin zombie+killpg(0) EPERM exemption branch.

        Simulates a zombie leader alongside unpermitted live group members where
        both SIGKILL and killpg(pgid, 0) raise EPERM while leader.wait() == 0.
        Must report failed and retain ownership (never not_found -> cleaned).
        """
        from docreader.utils import process_group as pg_mod

        class _DarwinRecorderProc(_RetryableFakeProcess):
            pass

        fake_proc = _DarwinRecorderProc(424271, wait_outcomes=[0])
        pg_mod.register_owned_process(fake_proc, 424271)
        recorded_calls = []

        def recorder_killpg(pgid, sig):
            recorded_calls.append((pgid, sig))
            if sig in (signal.SIGKILL, 0):
                raise PermissionError(1, "Operation not permitted")

        def fake_waitid(_idtype, _pid, _options):
            return object()

        with (
            patch.object(sys, "platform", "darwin"),
            patch.object(pg_mod, "_REAL_POPEN", _DarwinRecorderProc, create=True),
            patch.object(pg_mod, "_REAL_KILLPG", recorder_killpg, create=True),
            patch("docreader.utils.process_group.os.killpg", recorder_killpg),
            patch("docreader.utils.process_group.os.waitid", side_effect=fake_waitid),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report1 = pg_mod.cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report1.cleaned, ())
            self.assertEqual(report1.failed, (424271,))
            self.assertIn(424271, pg_mod.snapshot_owned_pgids())
            self.assertNotIn((424271, 0), recorded_calls)

            calls_before_retry = len(recorded_calls)
            report2 = pg_mod.cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(len(recorded_calls), calls_before_retry)
            self.assertEqual(report2.cleaned, ())
            self.assertEqual(report2.already_reaped, ())
            self.assertEqual(report2.unknown, (424271,))

    def test_p2_linux_esrch_vs_eperm_signal_contract(self):
        """Linux target contract: ESRCH on SIGKILL cleans & unregisters; EPERM fails & retains."""
        from docreader.utils.process_group import (
            cleanup_owned_process_groups,
            register_owned_process,
            reset_shutdown_state,
            snapshot_owned_pgids,
        )

        # On Linux, after SIGTERM kills the group, SIGKILL raises ESRCH -> idempotent cleaned.
        linux_esrch_proc = _RetryableFakeProcess(424272, wait_outcomes=[0])
        register_owned_process(linux_esrch_proc, 424272)

        def killpg_linux_esrch(pgid, sig):
            if sig == signal.SIGKILL:
                raise ProcessLookupError(3, "No such process")

        with (
            patch.object(sys, "platform", "linux"),
            patch("docreader.utils.process_group.os.killpg", side_effect=killpg_linux_esrch),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report_ok = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report_ok.cleaned, (424272,))
            self.assertEqual(report_ok.failed, ())
            self.assertEqual(snapshot_owned_pgids(), ())

        reset_shutdown_state()

        # On Linux, EPERM on SIGKILL despite leader.wait() == 0 -> failed & retained.
        linux_eperm_proc = _RetryableFakeProcess(424273, wait_outcomes=[0])
        register_owned_process(linux_eperm_proc, 424273)

        def killpg_linux_eperm(pgid, sig):
            if sig == signal.SIGKILL:
                raise PermissionError(1, "Operation not permitted")

        with (
            patch.object(sys, "platform", "linux"),
            patch("docreader.utils.process_group.os.killpg", side_effect=killpg_linux_eperm),
            patch("docreader.utils.process_group.time.sleep"),
        ):
            report_fail = cleanup_owned_process_groups(grace_period=0.01, reap_timeout=0.01)
            self.assertEqual(report_fail.cleaned, ())
            self.assertEqual(report_fail.failed, (424273,))
            self.assertIn(424273, snapshot_owned_pgids())


if __name__ == "__main__":
    unittest.main()
