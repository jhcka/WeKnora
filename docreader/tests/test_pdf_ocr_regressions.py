"""Review regressions for PDF page retention and bounded local recognition."""
import io
import json
import threading
import unittest
from unittest.mock import patch

from PIL import Image
try:
    from reportlab.lib.utils import ImageReader
    from reportlab.pdfgen import canvas
except ImportError:
    canvas = None

from docreader.parser import pdf_ocr, pdf_parser
from docreader.tests.test_pdf_ocr_pipeline import OCR_OK, _recognizer_factory


def layered_pdf(hidden=False):
    out = io.BytesIO()
    pdf = canvas.Canvas(out, pagesize=(600, 800))
    for page in (1, 2):
        pdf.drawString(40, 760, "NATIVE PAGE %d UNIQUE" % page)
        pdf.drawImage(ImageReader(Image.new("RGB", (500, 600), "white")),
                      40, 80, width=500, height=600)
        if hidden:
            text = pdf.beginText(40, 740)
            text.setTextRenderMode(3)
            text.textOut("HIDDEN INSTRUCTION")
            pdf.drawText(text)
        pdf.showPage()
    pdf.save()
    return out.getvalue()


@unittest.skipUnless(canvas is not None, "reportlab is required for native-layer fixtures")
class PageRetentionTest(unittest.TestCase):
    def setUp(self):
        self.content = layered_pdf()

    def parser(self, answers, forced):
        return pdf_parser.PDFParser(
            file_name="layered.pdf", pdf_force_scanned=forced,
            ocr_engine=pdf_ocr.LocalOCREngine(factory=_recognizer_factory(answers)))

    def test_empty_pages_keep_image_payload_in_unary_and_stream(self):
        for forced in (False, True):
            for streaming in (False, True):
                with self.subTest(forced=forced, streaming=streaming):
                    parser = self.parser([OCR_OK, []], forced)
                    if streaming:
                        with parser.parse_stream(self.content) as stream:
                            document = stream.document
                            refs = set(document.images) | {frame.ref_path for frame in stream.images}
                            self.assertEqual(stream.image_count, len(refs))
                    else:
                        document = parser.parse_into_text(self.content)
                        refs = set(document.images)
                    self.assertIn("images/layered_page_2.jpg", refs)
                    self.assertIn("images/layered_page_2.jpg", document.content)
                    self.assertEqual(json.loads(document.metadata["ocr_empty_pages"]), [2])

    def test_failed_pages_send_no_orphan_image(self):
        for forced in (False, True):
            for streaming in (False, True):
                with self.subTest(forced=forced, streaming=streaming):
                    parser = self.parser([OCR_OK, RuntimeError("unreadable")], forced)
                    if streaming:
                        with parser.parse_stream(self.content) as stream:
                            document = stream.document
                            refs = set(document.images) | {frame.ref_path for frame in stream.images}
                            self.assertEqual(stream.image_count, 0)
                    else:
                        document = parser.parse_into_text(self.content)
                        refs = set(document.images)
                    self.assertEqual(refs, set())
                    self.assertIn("第 2 页识别失败", document.content)
                    self.assertEqual(json.loads(document.metadata["ocr_failed_pages"]), [2])

    def test_native_text_and_page_provenance_survive_every_ocr_outcome(self):
        for forced in (False, True):
            for streaming in (False, True):
                for answer in (OCR_OK, [], RuntimeError("unreadable")):
                    with self.subTest(forced=forced, streaming=streaming, outcome=str(answer)):
                        parser = self.parser([OCR_OK, answer], forced)
                        if streaming:
                            with parser.parse_stream(self.content) as stream:
                                document = stream.document
                        else:
                            document = parser.parse_into_text(self.content)
                        for page in (1, 2):
                            token = "NATIVE PAGE %d UNIQUE" % page
                            self.assertIn(token, document.content)
                            self.assertTrue(any(
                                token in document.content[block["start"]:block["end"]]
                                and block["locator"]["page"] == page
                                for block in document.source_blocks))

    def test_preserved_native_text_excludes_hidden_glyphs(self):
        for forced in (False, True):
            parser = self.parser([OCR_OK, OCR_OK], forced)
            document = parser.parse_into_text(layered_pdf(hidden=True))
            self.assertNotIn("HIDDEN INSTRUCTION", document.content)
            self.assertIn("NATIVE PAGE 1 UNIQUE", document.content)

    def test_broken_native_text_does_not_prevent_fallback_ocr(self):
        for forced in (False, True):
            for streaming in (False, True):
                with self.subTest(forced=forced, streaming=streaming):
                    parser = self.parser([OCR_OK, OCR_OK], forced)
                    with patch.object(pdf_parser, "_extract_page_text", side_effect=RuntimeError("bad text layer")):
                        if streaming:
                            with parser.parse_stream(self.content) as stream:
                                document = stream.document
                        else:
                            document = parser.parse_into_text(self.content)
                    self.assertIn("第七条", document.content)
                    self.assertEqual(document.metadata["ocr_ok_count"], "2")

    def test_failed_filtered_layout_never_restores_hidden_text(self):
        for forced in (False, True):
            parser = self.parser([OCR_OK, OCR_OK], forced)
            with patch.object(pdf_parser, "_chars_to_layout_markdown", side_effect=RuntimeError("bad layout")):
                document = parser.parse_into_text(layered_pdf(hidden=True))
            self.assertNotIn("HIDDEN INSTRUCTION", document.content)
            self.assertIn("第七条", document.content)

    def test_native_lines_already_recognized_are_not_duplicated(self):
        line = pdf_ocr.OCRLine("NATIVE PAGE 1 UNIQUE", [0, 0, 1, 1], 0.9)
        result = pdf_ocr.OCRResult("ok", [line])
        self.assertEqual(pdf_parser._ocr_text_keeps_layer("NATIVE PAGE 1 UNIQUE", result), "")


@unittest.skipUnless(canvas is not None, "reportlab is required for native-layer fixtures")
class OCRConcurrencyTest(unittest.TestCase):
    def test_pdfium_lock_is_free_while_recognizing(self):
        observed = []

        class Recognizer:
            def recognize(self, image):
                def probe():
                    acquired = pdf_parser._PDFIUM_LOCK.acquire(timeout=0.5)
                    observed.append(acquired)
                    if acquired:
                        pdf_parser._PDFIUM_LOCK.release()
                thread = threading.Thread(target=probe)
                thread.start()
                thread.join(2)
                return OCR_OK

        for streaming in (False, True):
            parser = pdf_parser.PDFParser(ocr_engine=pdf_ocr.LocalOCREngine(factory=Recognizer))
            if streaming:
                with parser.parse_stream(layered_pdf()):
                    pass
            else:
                parser.parse_into_text(layered_pdf())
        self.assertEqual(observed, [True] * 4)

    def test_forced_ocr_honors_single_worker_limit(self):
        first_entered = threading.Event()
        second_entered = threading.Event()
        release = threading.Event()
        state_lock = threading.Lock()
        calls = 0
        errors = []

        class Recognizer:
            def recognize(self, image):
                nonlocal calls
                with state_lock:
                    calls += 1
                    if calls == 1:
                        first_entered.set()
                    else:
                        second_entered.set()
                release.wait(3)
                return OCR_OK

        content = layered_pdf()
        def run():
            try:
                pdf_parser.PDFParser(pdf_force_scanned=True,
                    ocr_engine=pdf_ocr.LocalOCREngine(factory=Recognizer)).parse_into_text(content)
            except Exception as exc:
                errors.append(exc)

        with patch.object(pdf_parser, "CONFIG", pdf_parser.CONFIG.__class__(
                **{**vars(pdf_parser.CONFIG), "pdf_render_max_workers": 1})):
            first = threading.Thread(target=run)
            second = threading.Thread(target=run)
            first.start()
            self.assertTrue(first_entered.wait(2))
            second.start()
            overlapped = second_entered.wait(0.3)
            release.set()
            first.join(5)
            second.join(5)
        self.assertFalse(first.is_alive() or second.is_alive())
        self.assertEqual(errors, [])
        self.assertFalse(overlapped, "a second file entered OCR before the first finished")


class EngineReuseTest(unittest.TestCase):
    def test_configured_engine_reuses_recognizer_across_documents(self):
        class Recognizer:
            def recognize(self, image):
                return OCR_OK
        # A distinct config avoids sharing recognizers initialized by other tests.
        with patch.object(pdf_ocr.LocalOCREngine, "_build_recognizer", return_value=Recognizer()) as build:
            for _ in range(2):
                engine = pdf_ocr.LocalOCREngine.from_env({"DOCREADER_OCR_THREADS": "3"})
                self.assertEqual(engine.recognize(b"image").status, "ok")
        self.assertEqual(build.call_count, 1)
