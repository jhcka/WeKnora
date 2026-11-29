"""Scanned pages must reach searchable text without a vision service.

These tests drive the real PDFParser over a three-page control document:
page 1 carries a running header over a body scan (the silent-loss case),
page 2 is a pure scan, page 3 is native text. The recogniser is a double, so
no model runs; what is under test is where the text lands, what the source
blocks say, and whether a page that could not be read stays visible.
"""

import io
import json
import unittest
from unittest.mock import patch

from PIL import Image, ImageDraw

import docreader.parser.pdf_parser as pdf_parser
from docreader.parser import pdf_ocr
from docreader.parser.pdf_parser import PDFParser


BODY_TEXT = "第七条 网络运营者收集、使用个人信息"
NUMBERS = "2021-08-20"
HEADER_TEXT = "GB/T 22239-2019 信息安全技术 网络安全等级保护基本要求"


def _body_image(width=900, height=600):
    image = Image.new("RGB", (width, height), "white")
    draw = ImageDraw.Draw(image)
    draw.rectangle((40, 40, width - 40, height - 40), outline="black", width=3)
    draw.text((60, 90), "scanned body line one", fill="black")
    draw.text((60, 150), "scanned body line two", fill="black")
    return image


def _control_pdf() -> bytes:
    """Three pages: header+scan, pure scan, native text."""
    body = _body_image()
    header_page = Image.new("RGB", (1240, 1754), "white")
    draw = ImageDraw.Draw(header_page)
    draw.text((70, 40), HEADER_TEXT, fill="black")
    header_page.paste(body, (120, 420))

    scan_page = Image.new("RGB", (1240, 1754), "white")
    scan_page.paste(body.resize((1050, 1400)), (95, 170))

    buf = io.BytesIO()
    header_page.save(
        buf,
        format="PDF",
        save_all=True,
        append_images=[scan_page],
        resolution=150,
    )
    first = buf.getvalue()

    # Append a real text page through reportlab when available; otherwise the
    # document is the two image pages plus a scanned third page.
    try:
        from reportlab.lib.pagesizes import A4
        from reportlab.pdfbase import pdfmetrics
        from reportlab.pdfbase.cidfonts import UnicodeCIDFont
        from reportlab.pdfgen import canvas

        pdfmetrics.registerFont(UnicodeCIDFont("STSong-Light"))
        out = io.BytesIO()
        pdf = canvas.Canvas(out, pagesize=A4)
        pdf.setFont("STSong-Light", 12)
        pdf.drawString(60, 780, "第三章 个人信息跨境提供的规则")
        pdf.drawString(60, 750, "第三十八条 个人信息处理者因业务等需要确需向境外提供个人信息的")
        pdf.showPage()
        pdf.save()
        text_page = out.getvalue()
    except Exception:
        return first
    return _merge_pdfs(first, text_page)


def _merge_pdfs(*chunks: bytes) -> bytes:
    """Concatenate PDFs by joining their page trees (test-only helper)."""
    import pypdfium2 as pdfium

    writer_docs = [pdfium.PdfDocument(chunk) for chunk in chunks]
    target = pdfium.PdfDocument.new()
    try:
        for doc in writer_docs:
            target.import_pages(doc)
        out = io.BytesIO()
        target.save(out)
        return out.getvalue()
    finally:
        for doc in writer_docs:
            doc.close()
        target.close()


class _Line:
    def __init__(self, text, box, score=0.93):
        self.text = text
        self.box = box
        self.score = score


def _recognizer_factory(pages):
    """Return a factory whose recogniser answers per call index."""

    class _Recognizer:
        def __init__(self):
            self.calls = 0

        def recognize(self, image):
            index = self.calls
            self.calls += 1
            answer = pages[min(index, len(pages) - 1)]
            if isinstance(answer, Exception):
                raise answer
            return answer

    return lambda: _Recognizer()


OCR_OK = [
    _Line(BODY_TEXT, [0.10, 0.45, 0.80, 0.50]),
    _Line(NUMBERS, [0.10, 0.55, 0.40, 0.60]),
]


class ScannedPagesToTextTest(unittest.TestCase):
    def setUp(self):
        self.pdf_bytes = _control_pdf()

    def _parse(self, pages, env=None):
        engine = pdf_ocr.LocalOCREngine(factory=_recognizer_factory(pages))
        env = env if env is not None else {"DOCREADER_PDF_OCR": "1"}
        with patch.dict("os.environ", env, clear=False):
            parser = PDFParser(
                file_name="control.pdf", file_type="pdf", ocr_engine=engine
            )
            return parser.parse_into_text(self.pdf_bytes)

    def test_scanned_pages_become_searchable_text(self):
        document = self._parse([OCR_OK, OCR_OK])

        self.assertIn(BODY_TEXT, document.content)
        self.assertIn(NUMBERS, document.content)
        self.assertNotIn("![" + "control_page_1.jpg", document.content)

    def test_scanned_pages_carry_pdf_source_blocks_with_page_and_box(self):
        document = self._parse([OCR_OK, OCR_OK])

        locators = []
        for block in document.source_blocks:
            locator = block["locator"]
            if locator.get("type") != "pdf":
                continue
            text = document.content[block["start"]:block["end"]]
            if BODY_TEXT in text:
                locators.append(locator)

        self.assertTrue(locators, "OCR text must be locatable")
        locator = locators[0]
        self.assertEqual(locator["page"], 1, "the header page is page 1")
        self.assertEqual(locator["mapping"], "exact")
        self.assertTrue(locator["source_id"].startswith("pdf:1:ocr:"))
        x0, y0, x1, y1 = locator["bbox"]
        for value in (x0, y0, x1, y1):
            self.assertGreaterEqual(value, 0.0)
            self.assertLessEqual(value, 1.0)

    def test_source_block_offsets_cover_the_ocr_text(self):
        document = self._parse([OCR_OK, OCR_OK])

        for block in document.source_blocks:
            self.assertLess(block["start"], block["end"])
            self.assertLessEqual(block["end"], len(document.content))
            self.assertTrue(
                document.content[block["start"]:block["end"]].strip(),
                "a block must not cover only whitespace",
            )

    def test_metadata_reports_engine_pages_and_success_count(self):
        document = self._parse([OCR_OK, OCR_OK])
        metadata = document.metadata

        self.assertEqual(metadata["ocr_enabled"], "true")
        self.assertEqual(metadata["ocr_page_count"], "2")
        self.assertEqual(metadata["ocr_ok_count"], "2")
        self.assertEqual(json.loads(metadata["ocr_failed_pages"]), [])
        self.assertEqual(metadata["ocr_engine"], "rapidocr")
        self.assertIn("ocr_total_ms", metadata)

    def test_failed_page_is_visible_and_not_counted_as_success(self):
        document = self._parse([OCR_OK, RuntimeError("model blew up")])

        self.assertIn("第 2 页", document.content)
        self.assertIn("识别失败", document.content)
        metadata = document.metadata
        self.assertEqual(metadata["ocr_ok_count"], "1")
        self.assertEqual(json.loads(metadata["ocr_failed_pages"]), [2])

    def test_empty_page_is_reported_separately_and_keeps_its_image(self):
        # "No text found" is not "no image needed": the page may be a photo.
        document = self._parse([OCR_OK, []])

        self.assertEqual(json.loads(document.metadata["ocr_failed_pages"]), [])
        self.assertEqual(json.loads(document.metadata["ocr_empty_pages"]), [2])
        self.assertIn("![control_page_2.jpg]", document.content)
        self.assertIn("images/control_page_2.jpg", document.images)

    def test_all_scanned_pages_failing_is_a_document_error(self):
        with self.assertRaises(pdf_parser.PDFScanUnreadable):
            self._parse([RuntimeError("dead"), RuntimeError("dead")])

    def test_ocr_switch_off_restores_image_placeholders(self):
        # No engine is injected here: the environment switch decides, and an
        # explicit engine must not be silently overridden by it.
        with patch.dict("os.environ", {"DOCREADER_PDF_OCR": "0"}, clear=False):
            parser = PDFParser(file_name="control.pdf", file_type="pdf")
            document = parser.parse_into_text(self.pdf_bytes)

        self.assertNotIn(BODY_TEXT, document.content)
        self.assertIn("![", document.content)
        self.assertEqual(document.metadata["ocr_enabled"], "false")

    def test_text_page_is_untouched_by_ocr(self):
        document = self._parse([OCR_OK, OCR_OK])

        self.assertIn("第三十八条", document.content)
        self.assertNotIn(BODY_TEXT, document.content.split("第三十八条")[-1])


class StreamMetadataTest(unittest.TestCase):
    """ReadStream sends its metadata frame before any page image.

    OCR therefore has to happen while the document is built, or the frame
    leaves with no text.
    """

    def setUp(self):
        self.pdf_bytes = _control_pdf()

    def test_stream_document_carries_ocr_text_and_matching_image_count(self):
        engine = pdf_ocr.LocalOCREngine(factory=_recognizer_factory([OCR_OK, OCR_OK]))
        with patch.dict("os.environ", {"DOCREADER_PDF_OCR": "1"}, clear=False):
            parser = PDFParser(
                file_name="control.pdf", file_type="pdf", ocr_engine=engine
            )
            stream = parser.parse_stream(self.pdf_bytes)
            try:
                self.assertIn(BODY_TEXT, stream.document.content)
                frames = list(stream.images)
            finally:
                stream.close()

        self.assertEqual(stream.image_count, len(frames))
        self.assertEqual(frames, [], "recognised pages need no image frames")


class ForceScannedTest(unittest.TestCase):
    def test_force_scanned_document_still_yields_text(self):
        pdf_bytes = _control_pdf()
        engine = pdf_ocr.LocalOCREngine(factory=_recognizer_factory([OCR_OK]))
        with patch.dict("os.environ", {"DOCREADER_PDF_OCR": "1"}, clear=False):
            parser = PDFParser(
                file_name="forced.pdf",
                file_type="pdf",
                pdf_force_scanned="true",
                ocr_engine=engine,
            )
            document = parser.parse_into_text(pdf_bytes)

        self.assertIn(BODY_TEXT, document.content)
        self.assertGreaterEqual(int(document.metadata["ocr_ok_count"]), 1)


if __name__ == "__main__":
    unittest.main()


class EngineUnavailableTest(unittest.TestCase):
    """A deployment without the engine must degrade, not fail every scan."""

    def setUp(self):
        self.pdf_bytes = _control_pdf()

    def test_missing_engine_falls_back_to_page_images(self):
        engine = pdf_ocr.LocalOCREngine(factory=None, enabled=True)
        with patch.object(
            pdf_ocr, "_package_version", side_effect=ImportError("no rapidocr")
        ):
            with patch.object(pdf_ocr.LocalOCREngine, "availability", return_value="missing"):
                with patch.dict("os.environ", {"DOCREADER_PDF_OCR": "1"}, clear=False):
                    parser = PDFParser(file_name="control.pdf", file_type="pdf")
                    document = parser.parse_into_text(self.pdf_bytes)

        # Pages came back as images rather than the document failing.
        self.assertIn("![", document.content)
        self.assertEqual(document.metadata["ocr_enabled"], "false")
        self.assertIn("images/control_page_1.jpg", document.images)


class RotatedPageLocatorTest(unittest.TestCase):
    """The OCR box is in displayed-page space, which is what a viewer uses."""

    def test_box_stays_inside_the_page_on_a_rotated_scan(self):
        # A page whose /Rotate is 90 renders landscape; the locator must still
        # be fractions of the displayed page, never negative or out of range.
        body = _body_image(1000, 700)
        buf = io.BytesIO()
        body.save(buf, format="PDF", resolution=150)
        try:
            import pypdfium2 as pdfium

            source = pdfium.PdfDocument.new()
            try:
                imported = pdfium.PdfDocument(buf.getvalue())
                try:
                    source.import_pages(imported)
                finally:
                    imported.close()
                source[0].set_rotation(90)
                out = io.BytesIO()
                source.save(out)
                rotated = out.getvalue()
            finally:
                source.close()
        except Exception:
            self.skipTest("pdfium build cannot set page rotation")

        engine = pdf_ocr.LocalOCREngine(factory=_recognizer_factory([OCR_OK]))
        with patch.dict("os.environ", {"DOCREADER_PDF_OCR": "1"}, clear=False):
            parser = PDFParser(file_name="rotated.pdf", file_type="pdf", ocr_engine=engine)
            document = parser.parse_into_text(rotated)

        boxes = [
            block["locator"]["bbox"]
            for block in document.source_blocks
            if block["locator"].get("type") == "pdf" and "bbox" in block["locator"]
        ]
        self.assertTrue(boxes, "the rotated page should still be locatable")
        for box in boxes:
            for value in box:
                self.assertGreaterEqual(value, 0.0)
                self.assertLessEqual(value, 1.0)
