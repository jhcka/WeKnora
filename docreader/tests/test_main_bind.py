import os
import unittest
from types import SimpleNamespace
from unittest.mock import Mock, patch

import grpc
from grpc import _common as grpc_common

from docreader import config, main as docreader_main


def _run_main_with_config(cfg, *, tls_creds=None, bind_exc=None):
    recorded = {
        "secure": [],
        "insecure": [],
        "started": False,
        "closed": False,
        "ready_logged": False,
    }

    fake_server = Mock()

    def record_secure(addr, creds):
        recorded["secure"].append((addr, creds))
        if bind_exc is not None:
            raise bind_exc(addr)
        return cfg.grpc_port

    def record_insecure(addr):
        recorded["insecure"].append(addr)
        if bind_exc is not None:
            raise bind_exc(addr)
        return cfg.grpc_port

    fake_server.add_secure_port.side_effect = record_secure
    fake_server.add_insecure_port.side_effect = record_insecure

    def mark_start():
        recorded["started"] = True

    fake_server.start.side_effect = mark_start

    fake_servicer = Mock()
    fake_servicer.close.side_effect = lambda: recorded.__setitem__("closed", True)

    orig_info = docreader_main.logger.info

    def tracked_info(msg, *args, **kwargs):
        if "ready to accept connections" in str(msg):
            recorded["ready_logged"] = True
        return orig_info(msg, *args, **kwargs)

    with (
        patch.object(docreader_main, "CONFIG", cfg),
        patch.object(config, "CONFIG", cfg),
        patch("docreader.main.config.print_config"),
        patch("docreader.main.grpc.server", return_value=fake_server),
        patch("docreader.main.DocReaderServicer", return_value=fake_servicer),
        patch("docreader.main.load_tls_credentials", return_value=tls_creds),
        patch("docreader.main.docreader_pb2_grpc.add_DocReaderServicer_to_server"),
        patch("docreader.main.health_pb2_grpc.add_HealthServicer_to_server"),
        patch("docreader.main.signal.signal"),
        patch.object(docreader_main.logger, "info", side_effect=tracked_info),
    ):
        docreader_main.main()

    return recorded


class DocReaderMainBindTest(unittest.TestCase):
    def test_insecure_and_secure_bind_loopback_and_explicit_override(self):
        with patch.dict(os.environ, {}, clear=True):
            default_cfg = config.load_config()
        with patch.dict(
            os.environ,
            {"DOCREADER_GRPC_ADDR": "0.0.0.0", "DOCREADER_GRPC_PORT": "50151"},
            clear=True,
        ):
            override_cfg = config.load_config()

        tls_sentinel = SimpleNamespace(name="tls")

        insecure_default = _run_main_with_config(default_cfg, tls_creds=None)
        self.assertEqual(insecure_default["insecure"], ["127.0.0.1:50051"])
        self.assertEqual(insecure_default["secure"], [])
        self.assertTrue(insecure_default["started"])
        self.assertTrue(insecure_default["ready_logged"])
        self.assertTrue(insecure_default["closed"])

        secure_default = _run_main_with_config(default_cfg, tls_creds=tls_sentinel)
        self.assertEqual(secure_default["secure"], [("127.0.0.1:50051", tls_sentinel)])
        self.assertEqual(secure_default["insecure"], [])
        self.assertTrue(secure_default["started"])

        insecure_override = _run_main_with_config(override_cfg, tls_creds=None)
        self.assertEqual(insecure_override["insecure"], ["0.0.0.0:50151"])

        secure_override = _run_main_with_config(override_cfg, tls_creds=tls_sentinel)
        self.assertEqual(secure_override["secure"], [("0.0.0.0:50151", tls_sentinel)])

    def test_bind_error_from_real_grpc_validator_aborts_before_start_and_ready(self):
        with patch.dict(os.environ, {}, clear=True):
            default_cfg = config.load_config()

        # Verify real gRPC port validation raises RuntimeError when port == 0.
        def real_grpc_bind_failure(addr):
            grpc_common.validate_port_binding_result(addr, 0)

        for tls_creds in (None, SimpleNamespace(name="tls")):
            with self.subTest(tls=tls_creds is not None):
                started_flag = {"started": False, "ready": False, "closed": False}
                fake_server = Mock()
                fake_server.add_insecure_port.side_effect = real_grpc_bind_failure
                fake_server.add_secure_port.side_effect = (
                    lambda addr, _creds: real_grpc_bind_failure(addr)
                )
                fake_server.start.side_effect = lambda: started_flag.__setitem__(
                    "started", True
                )
                fake_servicer = Mock()
                fake_servicer.close.side_effect = lambda: started_flag.__setitem__(
                    "closed", True
                )

                orig_info = docreader_main.logger.info

                def tracked_info(msg, *args, **kwargs):
                    if "ready to accept connections" in str(msg):
                        started_flag["ready"] = True
                    return orig_info(msg, *args, **kwargs)

                with (
                    patch.object(docreader_main, "CONFIG", default_cfg),
                    patch.object(config, "CONFIG", default_cfg),
                    patch("docreader.main.config.print_config"),
                    patch("docreader.main.grpc.server", return_value=fake_server),
                    patch("docreader.main.DocReaderServicer", return_value=fake_servicer),
                    patch("docreader.main.load_tls_credentials", return_value=tls_creds),
                    patch(
                        "docreader.main.docreader_pb2_grpc.add_DocReaderServicer_to_server"
                    ),
                    patch(
                        "docreader.main.health_pb2_grpc.add_HealthServicer_to_server"
                    ),
                    patch("docreader.main.signal.signal"),
                    patch.object(docreader_main.logger, "info", side_effect=tracked_info),
                ):
                    with self.assertRaisesRegex(RuntimeError, "Failed to bind"):
                        docreader_main.main()

                self.assertFalse(started_flag["started"])
                self.assertFalse(started_flag["ready"])


if __name__ == "__main__":
    unittest.main()
