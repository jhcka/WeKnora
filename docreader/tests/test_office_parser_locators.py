"""Parser integration tests for DOC/DOCX/PPT/PPTX source_blocks."""

import json
import unittest
from html import unescape
from io import BytesIO
from unittest.mock import patch

from docx import Document as WordDocument
from pptx import Presentation
from pptx.util import Inches
from PIL import Image

from docreader.models.document import Document
from docreader.parser.base_parser import BaseParser
from docreader.parser.doc_parser import DocParser
from docreader.parser.chain_parser import PipelineParser
from docreader.parser.docx_parser import DocxParser
from docreader.parser.markitdown_parser import MarkitdownParser
from docreader.parser.parser import Parser
from docreader.source_wire import source_blocks_to_proto


def _make_docx_bytes() -> bytes:
    doc = WordDocument()
    doc.add_heading("Weku Office 控制样本", level=1)
    doc.add_paragraph("中文段落：网络预约出租汽车平台应当建立安全管理制度。")
    doc.add_paragraph("数字核对：1234567.89")
    tbl = doc.add_table(rows=2, cols=2)
    tbl.cell(0, 0).text = "字段"
    tbl.cell(0, 1).text = "数值"
    tbl.cell(1, 0).text = "等级"
    tbl.cell(1, 1).text = "三级"
    buf = BytesIO()
    doc.save(buf)
    return buf.getvalue()


def _make_pptx_bytes() -> bytes:
    pres = Presentation()
    s1 = pres.slides.add_slide(pres.slide_layouts[1])
    s1.shapes.title.text = "第一页标题"
    s1.placeholders[1].text = "中文正文第一页"
    s2 = pres.slides.add_slide(pres.slide_layouts[5])
    s2.shapes.title.text = "第二页标题"
    tbl = s2.shapes.add_table(
        2, 2, Inches(0.5), Inches(1.8), Inches(6), Inches(1.2)
    ).table
    tbl.cell(0, 0).text = "字段"
    tbl.cell(0, 1).text = "数值"
    tbl.cell(1, 0).text = "编号"
    tbl.cell(1, 1).text = "WL-20261130-0001"
    buf = BytesIO()
    pres.save(buf)
    return buf.getvalue()


def _make_complex_docx_bytes() -> bytes:
    doc = WordDocument()
    doc.add_heading("😀 第一章 & 总则", level=1)
    doc.add_paragraph("正文实体 A & B；数字边界 13% 与 -5%。")
    table = doc.add_table(rows=2, cols=2)
    for cell, value in zip(table.rows[0].cells, ("Control", "Value")):
        cell.text = value
    for cell, value in zip(table.rows[1].cells, ("Reference", "13%")):
        cell.text = value
    image = Image.new("RGB", (2, 2), color=(20, 60, 100))
    image_bytes = BytesIO()
    image.save(image_bytes, format="PNG")
    doc.add_picture(BytesIO(image_bytes.getvalue()), width=Inches(0.1))
    output = BytesIO()
    doc.save(output)
    return output.getvalue()


def _assert_valid_wire_blocks(test: unittest.TestCase, doc: Document, expected_type: str):
    test.assertTrue(doc.content.strip())
    test.assertTrue(
        doc.source_blocks, f"expected non-empty source_blocks for {expected_type}"
    )
    wire = source_blocks_to_proto(doc)
    test.assertEqual(len(wire), len(doc.source_blocks))
    for block, proto_block in zip(doc.source_blocks, wire):
        start, end = block["start"], block["end"]
        test.assertGreaterEqual(start, 0)
        test.assertLess(start, end)
        test.assertLessEqual(end, len(doc.content))
        locator = json.loads(proto_block.locator_json)
        test.assertEqual(locator["type"], expected_type)
        test.assertEqual(locator["mapping"], "exact")
        if expected_type == "docx":
            test.assertGreater(locator["block"], 0)
        elif expected_type == "slide":
            test.assertGreater(locator["slide"], 0)


class OfficeParserLocatorsTest(unittest.TestCase):
    def test_native_docx_produces_aligned_block_locators_on_both_engines(self):
        docx_bytes = _make_docx_bytes()
        for engine in ("", "markitdown"):
            with self.subTest(engine=engine):
                doc = Parser().parse_file(
                    "sample.docx", "docx", docx_bytes, parser_engine=engine
                )
                _assert_valid_wire_blocks(self, doc, "docx")
                first = doc.source_blocks[0]
                self.assertEqual(first["locator"]["block"], 1)
                self.assertIn(
                    "Weku Office 控制样本",
                    doc.content[first["start"]:first["end"]],
                )
                table_blocks = [b for b in doc.source_blocks if b["locator"]["block"] == 4]
                self.assertTrue(table_blocks)
                self.assertIn(
                    "三级",
                    "".join(
                        doc.content[b["start"]:b["end"]] for b in table_blocks
                    ),
                )

        # Fallback path through DocxParser directly
        with patch.object(MarkitdownParser, "parse_into_text", side_effect=RuntimeError("boom")):
            fallback_doc = Parser().parse_file("sample.docx", "docx", docx_bytes)
        _assert_valid_wire_blocks(self, fallback_doc, "docx")

        simple_doc = DocxParser(file_type="docx")._parse_using_simple_method(docx_bytes)
        self.assertTrue(simple_doc.source_blocks)
        self.assertTrue(
            all(
                0 <= b["start"] < b["end"] <= len(simple_doc.content)
                for b in simple_doc.source_blocks
            )
        )

    def test_native_pptx_produces_slide_locators_across_multiple_slides(self):
        pptx_bytes = _make_pptx_bytes()
        for engine in ("", "markitdown"):
            with self.subTest(engine=engine):
                doc = Parser().parse_file(
                    "sample.pptx", "pptx", pptx_bytes, parser_engine=engine
                )
                _assert_valid_wire_blocks(self, doc, "slide")
                slides_seen = sorted({b["locator"]["slide"] for b in doc.source_blocks})
                self.assertEqual(slides_seen, [1, 2])
                slide2_text = "".join(
                    doc.content[b["start"]:b["end"]]
                    for b in doc.source_blocks
                    if b["locator"]["slide"] == 2
                )
                self.assertIn("第二页标题", slide2_text)
                self.assertIn("WL-20261130-0001", slide2_text)

    def test_markitdown_doc_conversion_is_once_and_keeps_only_final_document_data(self):
        legacy = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-doc"
        converted = _make_docx_bytes()
        for name, ftype in (
            ("legacy.doc", "doc"),
            ("renamed.docx", "docx"),
        ):
            for engine in ("", "markitdown"):
                with self.subTest(name=name, engine=engine):
                    source = bytes(legacy)
                    with patch.object(
                        DocParser, "_try_convert_doc_to_docx", return_value=converted
                    ) as convert:
                        doc = Parser().parse_file(name, ftype, source, parser_engine=engine)
                    convert.assert_called_once()
                    self.assertEqual(source, legacy)
                    _assert_valid_wire_blocks(self, doc, "docx")
                    self.assertFalse(
                        any(
                            isinstance(v, (bytes, bytearray))
                            for v in doc.metadata.values()
                        )
                    )

    def test_legacy_ppt_normalizes_once_and_keeps_only_final_document_data(self):
        legacy = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-ppt"
        converted = _make_pptx_bytes()
        for name, ftype, data in (
            ("legacy.ppt", "ppt", legacy),
            ("renamed.pptx", "pptx", legacy),
            ("zip-named.ppt", "ppt", converted),
        ):
            for engine in ("", "markitdown"):
                with self.subTest(name=name, engine=engine):
                    source = bytes(data)
                    with patch(
                        "docreader.parser.markitdown_parser.normalize_ppt_bytes",
                        return_value=(converted, ".pptx"),
                    ) as normalize:
                        doc = Parser().parse_file(name, ftype, source, parser_engine=engine)
                    normalize.assert_called_once()
                    self.assertEqual(source, data)
                    _assert_valid_wire_blocks(self, doc, "slide")
                    self.assertFalse(
                        any(
                            isinstance(v, (bytes, bytearray))
                            for v in doc.metadata.values()
                        )
                    )

    def test_converted_doc_and_ole_renamed_docx_produce_docx_locators(self):
        legacy = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-doc"
        converted = _make_docx_bytes()
        for name, ftype in [("legacy.doc", "doc"), ("renamed.docx", "docx")]:
            with self.subTest(name=name):
                with patch.object(DocParser, "_try_convert_doc_to_docx", return_value=converted):
                    doc = Parser().parse_file(name, ftype, legacy)
                _assert_valid_wire_blocks(self, doc, "docx")
                self.assertEqual(doc.source_blocks[0]["locator"]["block"], 1)

    def test_converted_ppt_and_ole_renamed_pptx_produce_slide_locators(self):
        legacy = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-ppt"
        converted = _make_pptx_bytes()
        for name, ftype in [("legacy.ppt", "ppt"), ("renamed.pptx", "pptx")]:
            with self.subTest(name=name):
                with patch(
                    "docreader.parser.ppt_convert.convert_ppt_to_pptx_bytes",
                    return_value=converted,
                ):
                    doc = Parser().parse_file(name, ftype, legacy)
                _assert_valid_wire_blocks(self, doc, "slide")
                self.assertEqual(
                    sorted({b["locator"]["slide"] for b in doc.source_blocks}),
                    [1, 2],
                )

    def test_antiword_fallback_and_corrupt_files_never_fabricate_locators(self):
        legacy = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-doc"
        with (
            patch.object(DocParser, "_try_convert_doc_to_docx", return_value=None),
            patch.object(
                DocParser,
                "_parse_with_antiword",
                return_value=Document(content="plain antiword text"),
            ),
            self.assertLogs("docreader.parser.doc_parser", level="WARNING") as logs,
        ):
            doc = Parser().parse_file("fallback.doc", "doc", legacy)
        self.assertTrue(
            any(
                "Failed to parse DOC with _parse_with_docx" in line
                for line in logs.output
            )
        )
        self.assertEqual(doc.content, "plain antiword text")
        self.assertEqual(doc.source_blocks, [])

        with self.assertLogs("docreader.parser.docx_parser", level="ERROR") as logs:
            empty_doc = DocxParser(file_type="docx").parse_into_text(
                b"corrupt-not-zip"
            )
        self.assertTrue(any("Failed to load DOCX document" in line for line in logs.output))
        self.assertEqual(empty_doc.content, "")
        self.assertEqual(empty_doc.source_blocks, [])

    def test_process_cleanup_failure_is_not_swallowed_as_missing_locators(self):
        from docreader.utils.process_group import ProcessCleanupError

        cleanup_failure = ProcessCleanupError(
            "cleanup unconfirmed", outcome="unknown", pgid=12345
        )
        with (
            patch.object(
                DocParser, "_try_convert_doc_to_docx", side_effect=cleanup_failure
            ),
            patch.object(
                DocParser,
                "_parse_with_antiword",
                side_effect=AssertionError("must propagate"),
            ),
            self.assertRaises(ProcessCleanupError),
        ):
            Parser().parse_file(
                "cleanup.doc", "doc", b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy"
            )

    def test_stream_exposes_final_source_blocks_and_wire_round_trip(self):
        docx_bytes = _make_docx_bytes()
        stream = Parser().parse_file_stream("stream.docx", "docx", docx_bytes)
        try:
            doc = stream.document
            _assert_valid_wire_blocks(self, doc, "docx")
            self.assertEqual(len(source_blocks_to_proto(doc)), len(doc.source_blocks))
            self.assertTrue(
                all(
                    0 <= b["start"] < b["end"] <= len(doc.content)
                    for b in doc.source_blocks
                )
            )
        finally:
            stream.close()

    def test_complex_ooxml_runs_through_public_stream_and_wire_after_markdown_rewrites(self):
        stream = Parser().parse_file_stream(
            "complex.docx", "docx", _make_complex_docx_bytes()
        )
        try:
            document = stream.document
            content = document.content
            blocks = document.source_blocks
            self.assertIn("😀", content)
            self.assertIn("第一章", content)
            self.assertTrue(document.images)
            self.assertNotIn("_office_source", document.metadata)
            self.assertNotIn("data:image/png;base64,", content)
            self.assertTrue(blocks)
            self.assertTrue(
                all(0 <= b["start"] < b["end"] <= len(content) for b in blocks)
            )
            located = [
                unescape(content[b["start"]:b["end"]]) for b in blocks
            ]
            self.assertEqual(
                [b["locator"]["block"] for b in blocks], [1, 2, 3, 3]
            )
            self.assertIn("第一章 & 总则", located[0])
            self.assertNotIn("正文实体", located[0])
            self.assertIn("正文实体 A & B", located[1])
            self.assertNotIn("第一章", located[1])
            self.assertTrue(
                any("Control" in text and "Value" in text for text in located[2:])
            )
            self.assertTrue(
                any("Reference" in text and "13%" in text for text in located[2:])
            )
            for table_row in located[2:]:
                self.assertTrue(table_row.rstrip().endswith("|"))
                self.assertNotIn("![](", table_row)
                self.assertNotIn("data:image", table_row)
            self.assertEqual(len(source_blocks_to_proto(document)), len(blocks))
        finally:
            stream.close()

    def test_docx_engine_instance_clears_valid_empty_and_bad_zip_results(self):
        parser = MarkitdownParser(file_name="state.docx", file_type="docx")
        valid = parser.parse_into_text(_make_docx_bytes())
        self.assertTrue(valid.source_blocks)

        empty_bytes = BytesIO()
        WordDocument().save(empty_bytes)
        empty = parser.parse_into_text(empty_bytes.getvalue())
        self.assertEqual(empty.source_blocks, [])

        malformed = parser.parse_into_text(b"malformed zip")
        self.assertEqual(malformed.source_blocks, [])

        recovered = parser.parse_into_text(_make_docx_bytes())
        self.assertTrue(recovered.source_blocks)
        self.assertTrue(
            all(
                0 <= b["start"] < b["end"] <= len(recovered.content)
                for b in recovered.source_blocks
            )
        )

    def test_ppt_engine_instance_recovers_after_libreoffice_conversion_failure(self):
        parser = MarkitdownParser(file_name="state.ppt", file_type="ppt")
        pptx_bytes = _make_pptx_bytes()
        valid = parser.parse_into_text(pptx_bytes)
        self.assertTrue(valid.source_blocks)

        ole_bytes = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1bad-ppt"
        with patch(
            "docreader.parser.ppt_convert.convert_ppt_to_pptx_bytes",
            return_value=None,
        ), self.assertRaisesRegex(ValueError, "LibreOffice is required"):
            parser.parse_into_text(ole_bytes)

        recovered = parser.parse_into_text(pptx_bytes)
        self.assertTrue(recovered.source_blocks)
        self.assertEqual(
            sorted({b["locator"]["slide"] for b in recovered.source_blocks}),
            [1, 2],
        )

    def test_doc_parser_restores_nested_file_types_after_success_and_conversion_failure(self):
        parser = DocParser(file_name="state.doc", file_type="doc")
        legacy = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-doc"
        converted = _make_docx_bytes()

        def file_types(root):
            return [root.file_type] + [
                value
                for child in getattr(root, "_parsers", ())
                for value in file_types(child)
            ]

        expected_types = file_types(parser)
        with patch.object(
            DocParser,
            "_try_convert_doc_to_docx",
            side_effect=[converted, None, converted],
        ) as convert, patch.object(
            DocParser,
            "_parse_with_antiword",
            return_value=Document(content=""),
        ) as antiword:
            first = parser.parse_into_text(legacy)
            self.assertTrue(first.source_blocks)
            self.assertEqual(file_types(parser), expected_types)

            with self.assertLogs("docreader.parser.doc_parser", level="WARNING") as logs:
                failed = parser.parse_into_text(legacy)
            self.assertEqual(failed.source_blocks, [])
            self.assertEqual(failed.content, "")
            self.assertEqual(file_types(parser), expected_types)
            self.assertTrue(
                any("Failed to parse DOC" in line for line in logs.output)
            )

            third = parser.parse_into_text(legacy)
            self.assertTrue(third.source_blocks)
            self.assertEqual(file_types(parser), expected_types)

        self.assertEqual(convert.call_count, 3)
        antiword.assert_called_once()

    def test_valid_then_corrupt_request_does_not_retain_source_blocks(self):
        parser = Parser()
        valid = parser.parse_file("valid.docx", "docx", _make_docx_bytes())
        self.assertTrue(valid.source_blocks)
        empty = parser.parse_file("bad.docx", "docx", b"bad zip")
        self.assertEqual(empty.source_blocks, [])
        self.assertEqual(empty.is_valid(), bool(empty.content))

    def test_final_offsets_use_python_codepoints_and_survive_entities(self):
        content = (
            "😀\n\n![x](data:image/png;base64,AAAA)\n\n"
            "| 名称 | 值 |\n| --- | --- |\n| A &amp; B | 13% |\n\n"
            "说明 &lt;13 与 -5%"
        )
        from docreader.parser.office_locator import office_source_blocks
        from docx import Document as WordDocument
        doc = WordDocument()
        doc.add_paragraph("😀")
        doc.add_table(rows=2, cols=2).cell(0, 0).text = "A & B"
        doc.tables[0].cell(0, 1).text = "13%"
        doc.tables[0].cell(1, 0).text = "限额"
        doc.tables[0].cell(1, 1).text = "-5%"
        buf = BytesIO()
        doc.save(buf)
        blocks = office_source_blocks(buf.getvalue(), "docx", content)
        self.assertTrue(blocks)
        for block in blocks:
            self.assertTrue(0 <= block["start"] < block["end"] <= len(content))
            self.assertIsInstance(content[block["start"]:block["end"]], str)
        self.assertEqual(
            [block["locator"]["block"] for block in blocks], [2]
        )
        located_text = content[blocks[0]["start"]:blocks[0]["end"]]
        self.assertIn("A &amp; B", located_text)
        self.assertIn("13%", located_text)

    def test_pipeline_carries_blocks_only_when_downstream_text_is_unchanged(self):
        source = [{"start": 0, "end": 6, "locator": {"type": "docx", "block": 1}}]

        class Source(BaseParser):
            def parse_into_text(self, content):
                return Document(content="stable", source_blocks=source)

        class Same(BaseParser):
            def parse_into_text(self, content):
                return Document(content="stable")

        class Rewrite(BaseParser):
            def parse_into_text(self, content):
                return Document(content="rewritten")

        SamePipeline = PipelineParser.create(Source, Same)
        RewritePipeline = PipelineParser.create(Source, Rewrite)
        self.assertEqual(SamePipeline().parse_into_text(b"input").source_blocks, source)
        self.assertEqual(RewritePipeline().parse_into_text(b"input").source_blocks, [])


if __name__ == "__main__":
    unittest.main()
