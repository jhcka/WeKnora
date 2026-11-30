"""Tests for OOXML structural unit extraction and Markdown source alignment."""

import unittest
import zipfile
from io import BytesIO

from docx import Document as WordDocument
from pptx import Presentation
from pptx.util import Inches

from docreader.parser import office_locator


def _zip_with(entries: dict) -> bytes:
    buf = BytesIO()
    with zipfile.ZipFile(buf, "w") as zf:
        for name, data in entries.items():
            zf.writestr(name, data if isinstance(data, bytes) else data.encode("utf-8"))
    return buf.getvalue()


class DocxUnitsTest(unittest.TestCase):
    def test_paragraphs_tables_and_nested_table_preserve_body_block_ordinals(self):
        doc_xml = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
        <w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
          <w:body>
            <w:p><w:r><w:t>一级标题 &amp; 说明</w:t></w:r></w:p>
            <w:sdt>
              <w:sdtPr><w:alias w:val="skip-pr"/></w:sdtPr>
              <w:sdtContent>
                <w:p><w:r><w:t>内容控件正文</w:t></w:r><w:del><w:delText>已删文字</w:delText></w:del></w:p>
              </w:sdtContent>
            </w:sdt>
            <w:tbl>
              <w:tr>
                <w:tc><w:p><w:r><w:t>外层甲</w:t></w:r></w:p></w:tc>
                <w:tc>
                  <w:tbl>
                    <w:tr><w:tc><w:p><w:r><w:t>嵌套内层</w:t></w:r></w:p></w:tc></w:tr>
                  </w:tbl>
                </w:tc>
              </w:tr>
              <w:tr>
                <w:tc><w:p><w:r><w:t>第二行</w:t></w:r></w:p></w:tc>
                <w:tc><w:p><w:r><w:t>1234567.89</w:t></w:r></w:p></w:tc>
              </w:tr>
            </w:tbl>
            <w:p><w:r><w:t>尾段结束</w:t></w:r></w:p>
          </w:body>
        </w:document>"""
        data = _zip_with({"word/document.xml": doc_xml})
        units = office_locator.docx_units(data)
        self.assertEqual(
            [(u["locator"]["block"], u["text"]) for u in units],
            [
                (1, "一级标题 & 说明"),
                (2, "内容控件正文"),
                (3, "外层甲 嵌套内层"),
                (3, "第二行 1234567.89"),
                (4, "尾段结束"),
            ],
        )

    def test_toc_sdt_is_excluded_so_body_headings_remain_unique(self):
        doc_xml = """<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
        <w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
          <w:body>
            <w:sdt>
              <w:sdtPr>
                <w:docPartObj><w:docPartGallery w:val="Table of Contents"/></w:docPartObj>
              </w:sdtPr>
              <w:sdtContent>
                <w:p><w:r><w:t>第一章 总则</w:t></w:r></w:p>
              </w:sdtContent>
            </w:sdt>
            <w:p><w:r><w:t>第一章 总则</w:t></w:r></w:p>
          </w:body>
        </w:document>"""
        data = _zip_with({"word/document.xml": doc_xml})
        units = office_locator.docx_units(data)
        self.assertEqual(len(units), 1)
        # Word counts the TOC paragraph in its body position even though its
        # generated heading must not compete with the real body heading.
        self.assertEqual(units[0]["locator"], {"type": "docx", "block": 2})
        blocks = office_locator.office_source_blocks(data, "docx", "# 第一章 总则\n")
        self.assertTrue(blocks)
        self.assertEqual(blocks[0]["locator"]["block"], 2)

    def test_placeholder_empty_paragraph_and_nested_table_keep_outer_ordinals(self):
        doc_xml = """<?xml version="1.0" encoding="UTF-8"?>
        <w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main">
          <w:body>
            <w:sdt><w:sdtPr><w:showingPlcHdr/></w:sdtPr><w:sdtContent>
              <w:p><w:r><w:t>占位提示</w:t></w:r></w:p>
              <w:tbl><w:tr><w:tc><w:p><w:r><w:t>占位表格内容</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
            </w:sdtContent></w:sdt>
            <w:p/>
            <w:tbl><w:tr><w:tc><w:tcPr><w:vMerge w:val="restart"/></w:tcPr><w:p><w:r><w:t>外层甲</w:t></w:r></w:p></w:tc>
              <w:tc><w:tbl><w:tr><w:tc><w:p><w:r><w:t>嵌套乙</w:t></w:r></w:p></w:tc></w:tr></w:tbl></w:tc>
            </w:tr><w:tr><w:tc><w:tcPr><w:vMerge/></w:tcPr><w:p/></w:tc>
              <w:tc><w:p><w:r><w:t>外层丙</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
          </w:body>
        </w:document>"""
        units = office_locator.docx_units(_zip_with({"word/document.xml": doc_xml}))
        self.assertEqual([u["text"] for u in units], ["外层甲 嵌套乙", "外层丙"])
        self.assertEqual([u["locator"]["block"] for u in units], [4, 4])

    def test_invalid_or_ole_bytes_return_empty_list(self):
        self.assertEqual(office_locator.docx_units(b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"), [])
        self.assertEqual(office_locator.docx_units(b"not a zip"), [])


class PptxUnitsTest(unittest.TestCase):
    def test_missing_slide_relationship_id_does_not_compress_later_slide_numbers(self):
        pres_xml = """<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
          xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst>
          <p:sldId id="1" r:id="rId1"/><p:sldId id="2"/><p:sldId id="3" r:id="rId3"/>
        </p:sldIdLst></p:presentation>"""
        rels = """<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
          <Relationship Id="rId1" Type="slide" Target="slides/slide1.xml"/>
          <Relationship Id="rId3" Type="slide" Target="slides/slide3.xml"/>
        </Relationships>"""
        slide = lambda text: f"""<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
          xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree>
          <p:sp><p:txBody><a:p><a:r><a:t>{text}</a:t></a:r></a:p></p:txBody></p:sp>
        </p:spTree></p:cSld></p:sld>"""
        data = _zip_with({
            "ppt/presentation.xml": pres_xml,
            "ppt/_rels/presentation.xml.rels": rels,
            "ppt/slides/slide1.xml": slide("第一页"),
            "ppt/slides/slide3.xml": slide("第三页"),
        })
        self.assertEqual(
            [(u["text"], u["locator"]["slide"]) for u in office_locator.pptx_units(data)],
            [("第一页", 1), ("第三页", 3)],
        )

    def test_missing_zip_target_does_not_compress_later_slide_number(self):
        pres_xml = """<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
          xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst>
          <p:sldId id="1" r:id="rId1"/><p:sldId id="2" r:id="rId2"/>
          <p:sldId id="3" r:id="rId3"/><p:sldId id="4" r:id="rId4"/>
        </p:sldIdLst></p:presentation>"""
        rels = """<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
          <Relationship Id="rId1" Type="slide" Target="slides/slide1.xml"/>
          <Relationship Id="rId2" Type="slide" Target="slides/does-not-exist.xml"/>
          <Relationship Id="rId3" Type="slide" Target="slides/slide3.xml"/>
          <Relationship Id="rId4" Type="slide" Target="slides/slide4.xml"/>
        </Relationships>"""
        slide = lambda text: f"""<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
          xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree>
          <p:sp><p:txBody><a:p><a:r><a:t>{text}</a:t></a:r></a:p></p:txBody></p:sp>
        </p:spTree></p:cSld></p:sld>"""
        data = _zip_with({
            "ppt/presentation.xml": pres_xml,
            "ppt/_rels/presentation.xml.rels": rels,
            "ppt/slides/slide1.xml": slide("第一页"),
            "ppt/slides/slide3.xml": slide("第三页"),
            "ppt/slides/slide4.xml": slide("第四页"),
        })
        self.assertEqual(
            [(u["text"], u["locator"]["slide"]) for u in office_locator.pptx_units(data)],
            [("第一页", 1), ("第三页", 3), ("第四页", 4)],
        )

    def test_respects_presentation_order_tables_and_notes(self):
        pres_xml = """<?xml version="1.0" encoding="UTF-8"?>
        <p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
                        xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
          <p:sldIdLst>
            <p:sldId id="257" r:id="rId2"/>
            <p:sldId id="256" r:id="rId1"/>
          </p:sldIdLst>
        </p:presentation>"""
        pres_rels = """<?xml version="1.0" encoding="UTF-8"?>
        <Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
          <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/>
          <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide2.xml"/>
        </Relationships>"""
        slide2 = """<?xml version="1.0" encoding="UTF-8"?>
        <p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
               xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
          <p:cSld><p:spTree>
            <p:sp><p:txBody><a:p><a:r><a:t>第一页标题</a:t></a:r></a:p></p:txBody></p:sp>
          </p:spTree></p:cSld>
        </p:sld>"""
        slide1 = """<?xml version="1.0" encoding="UTF-8"?>
        <p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
               xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
          <p:cSld><p:spTree>
            <p:sp><p:txBody><a:p><a:r><a:t>第二页标题</a:t></a:r></a:p></p:txBody></p:sp>
            <p:graphicFrame><a:graphic><a:graphicData><a:tbl>
              <a:tr>
                <a:tc><a:txBody><a:p><a:r><a:t>A</a:t></a:r></a:p></a:txBody></a:tc>
                <a:tc><a:txBody><a:p><a:r><a:t>100</a:t></a:r></a:p></a:txBody></a:tc>
              </a:tr>
            </a:tbl></a:graphicData></a:graphic></p:graphicFrame>
          </p:spTree></p:cSld>
        </p:sld>"""
        slide1_rels = """<?xml version="1.0" encoding="UTF-8"?>
        <Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
          <Relationship Id="rIdN" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/notesSlide" Target="../notesSlides/notesSlide1.xml"/>
        </Relationships>"""
        notes1 = """<?xml version="1.0" encoding="UTF-8"?>
        <p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"
                 xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main">
          <p:cSld><p:spTree>
            <p:sp><p:txBody><a:p><a:r><a:t>演讲者备注内容</a:t></a:r></a:p></p:txBody></p:sp>
          </p:spTree></p:cSld>
        </p:notes>"""
        data = _zip_with({
            "ppt/presentation.xml": pres_xml,
            "ppt/_rels/presentation.xml.rels": pres_rels,
            "ppt/slides/slide1.xml": slide1,
            "ppt/slides/slide2.xml": slide2,
            "ppt/slides/_rels/slide1.xml.rels": slide1_rels,
            "ppt/notesSlides/notesSlide1.xml": notes1,
        })
        units = office_locator.pptx_units(data)
        self.assertEqual(
            [(u["locator"]["slide"], u["text"]) for u in units],
            [
                (1, "第一页标题"),
                (2, "第二页标题"),
                (2, "A 100"),
                (2, "演讲者备注内容"),
            ],
        )


class AlignUnitsTest(unittest.TestCase):
    def test_unmatched_inline_images_are_excluded_from_exact_ranges(self):
        examples = (
            ("Body text ![](images/after.png)", 1),
            ("![](42) Body text", 2),
        )
        for markdown, block_number in examples:
            with self.subTest(markdown=markdown):
                blocks = office_locator.align_units(
                    markdown,
                    [{
                        "text": "Body text",
                        "locator": {"type": "docx", "block": block_number},
                    }],
                )
                self.assertEqual(len(blocks), 1)
                self.assertEqual(blocks[0]["locator"]["mapping"], "exact")
                located = markdown[blocks[0]["start"]:blocks[0]["end"]]
                self.assertIn("Body text", located)
                self.assertNotIn("![](", located)

    def test_source_ranges_exclude_unmatched_image_paragraphs(self):
        image = "![](images/picture.png)"
        examples = (
            (
                "| Reference | 13% |\n\n" + image,
                [
                    {
                        "text": "Reference 13%",
                        "locator": {"type": "docx", "block": 3},
                    }
                ],
            ),
            (
                "| Reference | 13% |\n\n"
                + image
                + "\n\n| Later | 8 |",
                [
                    {
                        "text": "Reference 13%",
                        "locator": {"type": "docx", "block": 3},
                    },
                    {"text": "Later 8", "locator": {"type": "docx", "block": 5}},
                ],
            ),
        )

        for markdown, units in examples:
            with self.subTest(markdown=markdown):
                blocks = office_locator.align_units(markdown, units)
                self.assertEqual(len(blocks), len(units))
                for block, unit in zip(blocks, units):
                    located = markdown[block["start"]:block["end"]]
                    self.assertEqual(
                        block["locator"]["block"], unit["locator"]["block"]
                    )
                    self.assertNotIn(image, located)
                first = markdown[blocks[0]["start"]:blocks[0]["end"]]
                self.assertTrue(first.endswith("|"))

    def test_aligns_markdown_entities_comments_and_table_ranges(self):
        md = (
            "<!-- Slide number: 1 -->\n"
            "# Title &amp; Co\n\n"
            "Body &lt;100% &amp; test\n\n"
            "| A | 123.45 |\n"
        )
        units = [
            {"text": "Title & Co", "locator": {"type": "slide", "slide": 1}},
            {"text": "Body <100% & test", "locator": {"type": "slide", "slide": 1}},
            {"text": "A 123.45", "locator": {"type": "slide", "slide": 2}},
        ]
        blocks = office_locator.align_units(md, units)
        self.assertEqual(len(blocks), 3)
        self.assertEqual(md[blocks[0]["start"]:blocks[0]["end"]].strip(), "# Title &amp; Co")
        self.assertIn("&lt;100%", md[blocks[1]["start"]:blocks[1]["end"]])
        self.assertEqual(md[blocks[2]["start"]:blocks[2]["end"]].strip(), "| A | 123.45 |")
        self.assertEqual(blocks[2]["locator"], {"type": "slide", "slide": 2, "mapping": "exact"})

    def test_numeric_boundary_and_unmatched_content_never_fabricate_locators(self):
        md = "限额 13 万元\n温度 5%\n未提取的段落\n真实段落甲\n"
        units = [
            {"text": "限额 3 万元", "locator": {"type": "docx", "block": 1}},
            {"text": "温度 -5%", "locator": {"type": "docx", "block": 2}},
            {"text": "真实段落甲", "locator": {"type": "docx", "block": 3}},
        ]
        blocks = office_locator.align_units(md, units)
        self.assertEqual(len(blocks), 1)
        self.assertEqual(blocks[0]["locator"], {"type": "docx", "block": 3, "mapping": "exact"})
        self.assertEqual(md[blocks[0]["start"]:blocks[0]["end"]].strip(), "真实段落甲")

    def test_unaccounted_duplicate_or_displaced_unit_is_skipped(self):
        md = "重复摘要\n正文第一段\n重复摘要\n正文第二段\n"
        units = [
            {"text": "正文第一段", "locator": {"type": "docx", "block": 1}},
            {"text": "重复摘要", "locator": {"type": "docx", "block": 2}},
            {"text": "正文第二段", "locator": {"type": "docx", "block": 3}},
        ]
        blocks = office_locator.align_units(md, units)
        self.assertEqual(
            [b["locator"]["block"] for b in blocks],
            [1, 3],
        )

    def test_empty_markdown_produces_no_blocks(self):
        self.assertEqual(
            office_locator.align_units("", [{"text": "anything", "locator": {"type": "docx", "block": 1}}]),
            [],
        )


if __name__ == "__main__":
    unittest.main()
