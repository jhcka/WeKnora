import os
import threading
import unittest
from unittest.mock import patch

import docreader.parser.pdf_ocr as pdf_ocr


class _Line:
    """Shape-compatible stand-in for one RapidOCR text line."""

    def __init__(self, text, box, score=0.9):
        self.text = text
        self.box = box
        self.score = score


class _FakeRecognizer:
    def __init__(self, lines=None, error=None):
        self.lines = lines if lines is not None else []
        self.error = error
        self.calls = []

    def recognize(self, image):
        self.calls.append(image)
        if self.error is not None:
            raise self.error
        return self.lines


class RecognizeTest(unittest.TestCase):
    def _engine(self, recognizer):
        return pdf_ocr.LocalOCREngine(factory=lambda: recognizer)

    def test_ok_result_carries_text_boxes_and_score(self):
        recognizer = _FakeRecognizer(
            [
                _Line("第一条 目的", [0.10, 0.05, 0.60, 0.08], 0.95),
                _Line("第二条 范围", [0.10, 0.10, 0.60, 0.13], 0.85),
            ]
        )
        result = self._engine(recognizer).recognize(b"jpeg")

        self.assertEqual(result.status, "ok")
        self.assertEqual([line.text for line in result.lines], ["第一条 目的", "第二条 范围"])
        self.assertEqual(result.lines[0].box, [0.10, 0.05, 0.60, 0.08])
        self.assertAlmostEqual(result.mean_score, 0.9)
        self.assertIsNone(result.error)

    def test_no_text_is_empty_not_failed(self):
        result = self._engine(_FakeRecognizer([])).recognize(b"jpeg")

        self.assertEqual(result.status, "empty")
        self.assertEqual(result.lines, [])
        self.assertIsNone(result.error)

    def test_blank_lines_only_is_empty(self):
        result = self._engine(_FakeRecognizer([_Line("   ", [0, 0, 0, 0])])).recognize(b"jpeg")

        self.assertEqual(result.status, "empty")
        self.assertEqual(result.lines, [])

    def test_recognizer_exception_becomes_failed_never_raises(self):
        result = self._engine(_FakeRecognizer(error=RuntimeError("onnx exploded"))).recognize(b"jpeg")

        self.assertEqual(result.status, "failed")
        self.assertIn("onnx exploded", result.error)
        self.assertEqual(result.lines, [])

    def test_unexpected_result_shape_is_failed(self):
        class _Bad:
            def recognize(self, image):
                return None

        result = self._engine(_Bad()).recognize(b"jpeg")

        self.assertEqual(result.status, "failed")
        self.assertIn("unexpected", result.error.lower())

    def test_disabled_engine_reports_disabled_without_calling_recognizer(self):
        recognizer = _FakeRecognizer([_Line("x", [0, 0, 1, 1])])
        engine = pdf_ocr.LocalOCREngine(factory=lambda: recognizer, enabled=False)

        result = engine.recognize(b"jpeg")

        self.assertEqual(result.status, "disabled")
        self.assertEqual(recognizer.calls, [])

    def test_empty_image_bytes_is_failed(self):
        recognizer = _FakeRecognizer([_Line("x", [0, 0, 1, 1])])
        result = self._engine(recognizer).recognize(b"")

        self.assertEqual(result.status, "failed")
        self.assertEqual(recognizer.calls, [])


class ThreadLocalEngineTest(unittest.TestCase):
    def test_each_thread_gets_its_own_recognizer_and_reuses_it(self):
        created = []
        lock = threading.Lock()

        def factory():
            instance = _FakeRecognizer([])
            with lock:
                created.append(instance)
            return instance

        engine = pdf_ocr.LocalOCREngine(factory=factory)
        engines = {}
        reused = {}

        def worker(name):
            engines[name] = engine.engine()
            reused[name] = engine.engine()

        threads = [threading.Thread(target=worker, args=(n,)) for n in ("a", "b")]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join()

        self.assertEqual(len(created), 2)
        self.assertIsNot(engines["a"], engines["b"])
        self.assertIs(engines["a"], reused["a"])
        self.assertIs(engines["b"], reused["b"])


class EnvConfigTest(unittest.TestCase):
    def test_defaults(self):
        config = pdf_ocr.LocalOCREngine.config_from_env({})

        self.assertTrue(config["enabled"])
        self.assertEqual(config["threads"], 2)

    def test_switch_off(self):
        config = pdf_ocr.LocalOCREngine.config_from_env({"DOCREADER_PDF_OCR": "0"})

        self.assertFalse(config["enabled"])

    def test_thread_override_and_invalid_fallback(self):
        self.assertEqual(
            pdf_ocr.LocalOCREngine.config_from_env({"DOCREADER_OCR_THREADS": "4"})["threads"], 4
        )
        self.assertEqual(
            pdf_ocr.LocalOCREngine.config_from_env({"DOCREADER_OCR_THREADS": "nope"})["threads"], 2
        )
        self.assertEqual(
            pdf_ocr.LocalOCREngine.config_from_env({"DOCREADER_OCR_THREADS": "0"})["threads"], 2
        )


class IdentityTest(unittest.TestCase):
    def test_identity_reports_engine_versions_and_model_digest(self):
        identity = pdf_ocr.engine_identity()

        self.assertIn("rapidocr", identity)
        self.assertIn("onnxruntime", identity)
        self.assertIn("models", identity)
        for name, digest in identity["models"].items():
            self.assertEqual(len(digest), 64, "model %s needs a sha256" % name)
            self.assertTrue(all(c in "0123456789abcdef" for c in digest))

    def test_identity_never_raises_when_packages_missing(self):
        with patch.object(pdf_ocr, "_package_version", side_effect=ImportError("missing")):
            identity = pdf_ocr.engine_identity()

        self.assertEqual(identity["rapidocr"], "unavailable")
        self.assertEqual(identity["onnxruntime"], "unavailable")


if __name__ == "__main__":
    unittest.main()
