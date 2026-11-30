"""Fail-closed tests for unsupported DOCX main-body altChunk content."""

from __future__ import annotations

import hashlib
from html.parser import HTMLParser
from io import BytesIO
from pathlib import Path
import posixpath
import unittest
from unittest.mock import patch
import xml.etree.ElementTree as ET
import zipfile

from docx import Document as WordDocument
from docx.oxml import OxmlElement

from docreader.main import DocReaderServicer
from docreader.models.document import Document
from docreader.parser.base_parser import BaseParser
from docreader.parser.chain_parser import FirstParser
from docreader.parser.doc_parser import DocParser
from docreader.parser.docx_parser import DocxParser
from docreader.parser.markitdown_parser import MarkitdownParser
from docreader.parser.office_content_guard import (
    OfficeContentGuardError,
    OfficeContentValidationError,
    UnsupportedOfficeContentError,
    ensure_supported_docx_body,
)
from docreader.parser.parser import Parser
from docreader.proto.docreader_pb2 import ReadConfig, ReadRequest
from docreader.utils.process_group import ProcessCleanupError, reset_shutdown_state

_FIXTURE_PATH = (
    Path(__file__).resolve().parent / "fixtures" / "office_real_partial_altchunk.docx"
)
_FIXTURE_BYTES = 36889
_FIXTURE_SHA256 = "de9c16632b13a2e83938a6b7167d3985e8c4b06fabc7e1c3c2517fcd284e1509"
_MARKERS = (
    "WekuBeforeControl20261130XYZ",
    "WekuMiddleContentControl20261130XYZ",
    "WekuAfterControl20261130XYZ",
)
_W_TRANSITIONAL = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
_W_STRICT = "http://purl.oclc.org/ooxml/wordprocessingml/main"
_R_TRANSITIONAL = (
    "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
)
_R_STRICT = "http://purl.oclc.org/ooxml/officeDocument/relationships"
_PKG_RELS = "http://schemas.openxmlformats.org/package/2006/relationships"
_CT_NS = "http://schemas.openxmlformats.org/package/2006/content-types"


class _HtmlBodyTextParser(HTMLParser):
    def __init__(self) -> None:
        super().__init__()
        self._in_body = False
        self._skip_depth = 0
        self.parts: list[str] = []

    def handle_starttag(self, tag: str, attrs) -> None:
        lower = tag.lower()
        if lower == "body":
            self._in_body = True
        elif self._in_body and lower in ("script", "style"):
            self._skip_depth += 1

    def handle_endtag(self, tag: str) -> None:
        lower = tag.lower()
        if lower in ("script", "style") and self._skip_depth > 0:
            self._skip_depth -= 1
        elif lower == "body":
            self._in_body = False

    def handle_data(self, data: str) -> None:
        if self._in_body and self._skip_depth == 0:
            self.parts.append(data)


def _docx_parts(data: bytes) -> dict[str, bytes]:
    with zipfile.ZipFile(BytesIO(data), "r") as zf:
        return {name: zf.read(name) for name in zf.namelist()}


def _pack_parts(parts: dict[str, bytes]) -> bytes:
    buf = BytesIO()
    with zipfile.ZipFile(buf, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        for name, value in parts.items():
            zf.writestr(name, value)
    return buf.getvalue()


def _make_three_paragraph_docx() -> bytes:
    doc = WordDocument()
    for marker in _MARKERS:
        doc.add_paragraph(marker)
    buf = BytesIO()
    doc.save(buf)
    return buf.getvalue()


def _make_three_sdt_docx() -> bytes:
    doc = WordDocument()
    for marker in _MARKERS:
        p = doc.add_paragraph(marker)
        sdt = OxmlElement("w:sdt")
        sdt_content = OxmlElement("w:sdtContent")
        sdt.append(sdt_content)
        p._p.addprevious(sdt)
        sdt_content.append(p._p)
    buf = BytesIO()
    doc.save(buf)
    return buf.getvalue()


def _make_docx_with_custom_main_xml(
    main_xml: bytes,
    *,
    main_part: str = "word/document.xml",
    strict_rel: bool = False,
    extra_parts: dict[str, bytes] | None = None,
    rels_xml: bytes | None = None,
) -> bytes:
    parts = _docx_parts(_make_three_paragraph_docx())
    if main_part != "word/document.xml":
        parts.pop("word/document.xml", None)
    parts[main_part] = main_xml
    if strict_rel or main_part != "word/document.xml":
        rel_type = (
            f"{_R_STRICT}/officeDocument"
            if strict_rel
            else f"{_R_TRANSITIONAL}/officeDocument"
        )
        root_rels = ET.fromstring(parts["_rels/.rels"])
        for rel in list(root_rels):
            if rel.attrib.get("Type", "").endswith("/officeDocument"):
                rel.attrib["Type"] = rel_type
                rel.attrib["Target"] = main_part
        parts["_rels/.rels"] = ET.tostring(
            root_rels, encoding="utf-8", xml_declaration=True
        )
    if rels_xml is not None:
        parts["word/_rels/document.xml.rels"] = rels_xml
    if extra_parts:
        parts.update(extra_parts)
    return _pack_parts(parts)


class RealAltChunkFixtureIntegrationTests(unittest.TestCase):
    def test_real_fixture_groundtruth_and_hash_integrity(self):
        data = _FIXTURE_PATH.read_bytes()
        self.assertEqual(len(data), _FIXTURE_BYTES)
        self.assertEqual(hashlib.sha256(data).hexdigest(), _FIXTURE_SHA256)

        with zipfile.ZipFile(BytesIO(data), "r") as zf:
            names = zf.namelist()
            self.assertEqual(len(names), len(set(names)))
            doc_xml = zf.read("word/document.xml")
            rels_xml = zf.read("word/_rels/document.xml.rels")
            ct_xml = zf.read("[Content_Types].xml")
            html_bytes = zf.read("word/afchunk/weku-middle.html")

        doc_root = ET.fromstring(doc_xml)
        body = doc_root.find(f"{{{_W_TRANSITIONAL}}}body")
        self.assertIsNotNone(body)
        alt_chunks = list(body.iter(f"{{{_W_TRANSITIONAL}}}altChunk"))
        self.assertEqual(len(alt_chunks), 1)
        rid = alt_chunks[0].attrib.get(f"{{{_R_TRANSITIONAL}}}id")
        self.assertEqual(rid, "rIdWekuBodyChunk")

        rels_root = ET.fromstring(rels_xml)
        matches = [
            rel
            for rel in rels_root.findall(f"{{{_PKG_RELS}}}Relationship")
            if rel.attrib.get("Id") == rid
        ]
        self.assertEqual(len(matches), 1)
        self.assertEqual(matches[0].attrib.get("Type"), f"{_R_TRANSITIONAL}/aFChunk")
        self.assertNotEqual(
            matches[0].attrib.get("TargetMode", "Internal").lower(), "external"
        )
        resolved_target = posixpath.normpath(
            posixpath.join("word", matches[0].attrib["Target"])
        )
        self.assertEqual(resolved_target, "word/afchunk/weku-middle.html")

        ct_root = ET.fromstring(ct_xml)
        self.assertIn(
            "text/html",
            [
                el.attrib.get("ContentType")
                for el in ct_root.findall(f"{{{_CT_NS}}}Default")
                if el.attrib.get("Extension") == "html"
            ],
        )

        parser = _HtmlBodyTextParser()
        parser.feed(html_bytes.decode("utf-8"))
        html_body_text = "".join(parser.parts)
        main_wt = "".join(el.text or "" for el in body.iter(f"{{{_W_TRANSITIONAL}}}t"))
        self.assertIn(_MARKERS[0], main_wt)
        self.assertNotIn(_MARKERS[1], main_wt)
        self.assertIn(_MARKERS[2], main_wt)
        self.assertIn(_MARKERS[1], html_body_text)

        ordered_children = []
        for child in body:
            if child.tag == f"{{{_W_TRANSITIONAL}}}p":
                ordered_children.append(
                    ("p", "".join(t.text or "" for t in child.iter(f"{{{_W_TRANSITIONAL}}}t")))
                )
            elif child.tag == f"{{{_W_TRANSITIONAL}}}altChunk":
                ordered_children.append(("altChunk", html_body_text))
        self.assertEqual(ordered_children[0], ("p", _MARKERS[0]))
        self.assertEqual(ordered_children[1][0], "altChunk")
        self.assertIn(_MARKERS[1], ordered_children[1][1])
        self.assertEqual(ordered_children[2], ("p", _MARKERS[2]))

    def test_real_read_fails_closed_for_default_and_markitdown(self):
        raw = _FIXTURE_PATH.read_bytes()
        sha_before = hashlib.sha256(raw).hexdigest()

        service = DocReaderServicer()
        self.addCleanup(reset_shutdown_state)
        try:
            for engine in ("", "markitdown"):
                with self.subTest(engine=engine or "default"):
                    reply = service.Read(
                        ReadRequest(
                            file_name=_FIXTURE_PATH.name,
                            file_type="docx",
                            file_content=raw,
                            config=ReadConfig(parser_engine=engine),
                        ),
                        None,
                    )
                    self.assertTrue(reply.error)
                    self.assertIn("altChunk", reply.error)
                    self.assertEqual(reply.markdown_content, "")
                    self.assertEqual(len(reply.source_blocks), 0)
                    self.assertEqual(len(reply.image_refs), 0)
                    for marker in _MARKERS:
                        self.assertNotIn(marker, reply.error)
                    self.assertNotIn("<html>", reply.error.lower())
                    self.assertNotIn(str(_FIXTURE_PATH), reply.error)
        finally:
            service.close()

        self.assertEqual(
            hashlib.sha256(_FIXTURE_PATH.read_bytes()).hexdigest(), sha_before
        )

    def test_real_read_stream_yields_single_error_meta_and_ends(self):
        raw = _FIXTURE_PATH.read_bytes()
        sha_before = hashlib.sha256(raw).hexdigest()

        service = DocReaderServicer()
        self.addCleanup(reset_shutdown_state)
        try:
            for engine in ("", "markitdown"):
                with self.subTest(engine=engine or "default"):
                    stream = service.ReadStream(
                        ReadRequest(
                            file_name=_FIXTURE_PATH.name,
                            file_type="docx",
                            file_content=raw,
                            config=ReadConfig(parser_engine=engine),
                        ),
                        None,
                    )
                    frames = list(stream)
                    self.assertEqual(len(frames), 1)
                    self.assertEqual(frames[0].WhichOneof("payload"), "meta")
                    meta = frames[0].meta
                    self.assertTrue(meta.error)
                    self.assertIn("altChunk", meta.error)
                    self.assertEqual(meta.markdown_content, "")
                    self.assertEqual(meta.image_count, 0)
                    self.assertEqual(len(meta.source_blocks), 0)
        finally:
            service.close()

        self.assertEqual(
            hashlib.sha256(_FIXTURE_PATH.read_bytes()).hexdigest(), sha_before
        )

    def test_three_sdt_positive_control_retains_all_markers_and_blocks(self):
        sdt_bytes = _make_three_sdt_docx()
        ensure_supported_docx_body(sdt_bytes)

        service = DocReaderServicer()
        self.addCleanup(reset_shutdown_state)
        try:
            for engine in ("", "markitdown"):
                with self.subTest(engine=engine or "default"):
                    reply = service.Read(
                        ReadRequest(
                            file_name="sdt-positive.docx",
                            file_type="docx",
                            file_content=sdt_bytes,
                            config=ReadConfig(parser_engine=engine),
                        ),
                        None,
                    )
                    self.assertEqual(reply.error, "")
                    for marker in _MARKERS:
                        self.assertIn(marker, reply.markdown_content)
                    self.assertEqual(len(reply.source_blocks), 3)
        finally:
            service.close()


class OfficeContentGuardUnitTests(unittest.TestCase):
    def test_allows_normal_sdt_unused_afchunk_and_unreferenced_html(self):
        normal = _make_three_paragraph_docx()
        snapshot = bytes(normal)
        ensure_supported_docx_body(normal)
        self.assertEqual(normal, snapshot)

        ensure_supported_docx_body(_make_three_sdt_docx())

        parts = _docx_parts(normal)
        rels_root = ET.fromstring(parts["word/_rels/document.xml.rels"])
        ET.SubElement(
            rels_root,
            f"{{{_PKG_RELS}}}Relationship",
            {
                "Id": "rIdUnusedChunk",
                "Type": f"{_R_TRANSITIONAL}/aFChunk",
                "Target": "afchunk/unused.html",
            },
        )
        parts["word/_rels/document.xml.rels"] = ET.tostring(
            rels_root, encoding="utf-8", xml_declaration=True
        )
        parts["word/afchunk/unused.html"] = b"<html><body><p>unused</p></body></html>"
        parts["word/header1.xml"] = (
            f'<w:hdr xmlns:w="{_W_TRANSITIONAL}" xmlns:r="{_R_TRANSITIONAL}">'
            f'<w:altChunk r:id="rIdHeader"/></w:hdr>'
        ).encode("utf-8")
        ensure_supported_docx_body(_pack_parts(parts))

    def test_rejects_body_altchunk_variants_including_table_sdt_strict_and_broken_rels(self):
        # Nested inside table cell
        table_xml = (
            f'<w:document xmlns:w="{_W_TRANSITIONAL}" xmlns:r="{_R_TRANSITIONAL}">'
            "<w:body><w:tbl><w:tr><w:tc>"
            '<w:altChunk r:id="rIdMissing"/>'
            "</w:tc></w:tr></w:tbl></w:body></w:document>"
        ).encode("utf-8")
        # Nested inside w:sdt
        sdt_xml = (
            f'<w:document xmlns:w="{_W_TRANSITIONAL}" xmlns:r="{_R_TRANSITIONAL}">'
            "<w:body><w:sdt><w:sdtContent>"
            '<w:altChunk r:id="rIdSdtChunk"/>'
            "</w:sdtContent></w:sdt></w:body></w:document>"
        ).encode("utf-8")
        # Strict OOXML namespace
        strict_xml = (
            f'<w:document xmlns:w="{_W_STRICT}" xmlns:r="{_R_STRICT}">'
            '<w:body><w:p><w:r><w:t>Before</w:t></w:r></w:p>'
            '<w:altChunk r:id="rIdStrictChunk"/>'
            "</w:body></w:document>"
        ).encode("utf-8")
        # External relationship + script tag in HTML (must never fetch or execute)
        external_rels = (
            f'<?xml version="1.0" encoding="UTF-8"?>'
            f'<Relationships xmlns="{_PKG_RELS}">'
            f'<Relationship Id="rIdExt" Type="{_R_TRANSITIONAL}/aFChunk" '
            f'Target="http://127.0.0.1:9/never.html" TargetMode="External"/>'
            "</Relationships>"
        ).encode("utf-8")
        ext_xml = (
            f'<w:document xmlns:w="{_W_TRANSITIONAL}" xmlns:r="{_R_TRANSITIONAL}">'
            '<w:body><w:altChunk r:id="rIdExt"/></w:body></w:document>'
        ).encode("utf-8")

        cases = [
            ("table_missing_rels", _make_docx_with_custom_main_xml(table_xml)),
            ("sdt_body", _make_docx_with_custom_main_xml(sdt_xml)),
            (
                "strict_namespace",
                _make_docx_with_custom_main_xml(
                    strict_xml, main_part="word/strict_doc.xml", strict_rel=True
                ),
            ),
            (
                "external_relationship",
                _make_docx_with_custom_main_xml(ext_xml, rels_xml=external_rels),
            ),
        ]
        for label, payload in cases:
            with self.subTest(label=label):
                with self.assertRaises(UnsupportedOfficeContentError) as ctx:
                    ensure_supported_docx_body(payload)
                self.assertIsInstance(ctx.exception, OfficeContentGuardError)
                self.assertIsInstance(ctx.exception, ValueError)
                self.assertIsInstance(ctx.exception, Exception)
                self.assertEqual(
                    UnsupportedOfficeContentError.__bases__,
                    (OfficeContentGuardError,),
                )
                self.assertEqual(OfficeContentGuardError.__bases__, (ValueError,))

    def test_malformed_zip_and_main_xml_are_never_treated_as_valid_anchor_free(self):
        with self.assertRaises(zipfile.BadZipFile):
            ensure_supported_docx_body(b"not a zip")

        normal = _make_three_paragraph_docx()
        with self.assertRaises(zipfile.BadZipFile):
            ensure_supported_docx_body(normal[: len(normal) // 2])

        parts_missing = _docx_parts(normal)
        parts_missing.pop("word/document.xml")
        with self.assertRaises(OfficeContentValidationError):
            ensure_supported_docx_body(_pack_parts(parts_missing))

        bad_main_xml = (
            f'<w:document xmlns:w="{_W_TRANSITIONAL}" xmlns:r="{_R_TRANSITIONAL}">'
            "<w:body><w:p><w:r><w:t>Partial</w:t></w:r></w:p>"
            '<w:altChunk r:id="rId1"/><unclosed'
        ).encode("utf-8")
        bad_xml_docx = _make_docx_with_custom_main_xml(bad_main_xml)
        with self.assertRaises(OfficeContentValidationError):
            ensure_supported_docx_body(bad_xml_docx)

        service = DocReaderServicer()
        self.addCleanup(reset_shutdown_state)
        try:
            for engine in ("", "markitdown"):
                reply = service.Read(
                    ReadRequest(
                        file_name="bad.docx",
                        file_type="docx",
                        file_content=bad_xml_docx,
                        config=ReadConfig(parser_engine=engine),
                    ),
                    None,
                )
                self.assertTrue(reply.error)
                self.assertEqual(reply.markdown_content, "")
                frames = list(
                    service.ReadStream(
                        ReadRequest(
                            file_name="bad.docx",
                            file_type="docx",
                            file_content=bad_xml_docx,
                            config=ReadConfig(parser_engine=engine),
                        ),
                        None,
                    )
                )
                self.assertEqual(len(frames), 1)
                self.assertEqual(frames[0].WhichOneof("payload"), "meta")
                self.assertTrue(frames[0].meta.error)
                self.assertEqual(frames[0].meta.markdown_content, "")
        finally:
            service.close()


class OfficeGuardFallbackAndChainTests(unittest.TestCase):
    def test_docx_parser_and_simple_fallback_reject_altchunk_and_keep_normal_fallback(self):
        alt_bytes = _FIXTURE_PATH.read_bytes()
        parser = DocxParser(file_type="docx")

        with (
            patch("docreader.parser.docx_parser.Docx.__call__") as docx_call,
            patch.object(parser, "_parse_using_simple_method") as simple_call,
        ):
            with self.assertRaises(UnsupportedOfficeContentError):
                parser.parse_into_text(alt_bytes)
        docx_call.assert_not_called()
        simple_call.assert_not_called()

        with self.assertRaises(UnsupportedOfficeContentError):
            parser._parse_using_simple_method(alt_bytes)

        normal_bytes = _make_three_paragraph_docx()
        with patch(
            "docreader.parser.docx_parser.Docx.__call__",
            side_effect=RuntimeError("worker unavailable"),
        ):
            fallback_doc = parser.parse_into_text(normal_bytes)
        for marker in _MARKERS:
            self.assertIn(marker, fallback_doc.content)

    def test_first_parser_reraises_unsupported_without_calling_next_parser(self):
        class FailUnsupported(BaseParser):
            def parse_into_text(self, content: bytes) -> Document:
                raise UnsupportedOfficeContentError("unsupported altChunk")

        class FailValidation(BaseParser):
            def parse_into_text(self, content: bytes) -> Document:
                raise OfficeContentValidationError("ambiguous body")

        class FailRecoverable(BaseParser):
            def parse_into_text(self, content: bytes) -> Document:
                raise RuntimeError("transient error")

        class NextParser(BaseParser):
            called = False

            def parse_into_text(self, content: bytes) -> Document:
                type(self).called = True
                return Document(content="fallback text")

        NextParser.called = False
        ChainStop = FirstParser.create(FailUnsupported, NextParser)
        with self.assertRaises(UnsupportedOfficeContentError):
            ChainStop().parse_into_text(b"ignored")
        self.assertFalse(NextParser.called)

        NextParser.called = False
        ChainStopValidation = FirstParser.create(FailValidation, NextParser)
        with self.assertRaises(OfficeContentValidationError):
            ChainStopValidation().parse_into_text(b"ignored")
        self.assertFalse(NextParser.called)

        NextParser.called = False
        ChainRecover = FirstParser.create(FailRecoverable, NextParser)
        recovered = ChainRecover().parse_into_text(b"ignored")
        self.assertTrue(NextParser.called)
        self.assertEqual(recovered.content, "fallback text")

        with patch("docreader.parser.docx_parser.DocxParser.parse_into_text") as fallback:
            with self.assertRaises(UnsupportedOfficeContentError):
                Parser().parse_file("real.docx", "docx", _FIXTURE_PATH.read_bytes())
        fallback.assert_not_called()

    def test_doc_parser_and_markitdown_doc_conversion_seams_reject_altchunk_without_antiword(self):
        alt_bytes = _FIXTURE_PATH.read_bytes()
        legacy_ole = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-doc-payload"

        for name, ftype in (("legacy.doc", "doc"), ("renamed.docx", "docx")):
            with self.subTest(path="builtin_doc_parser", name=name):
                with (
                    patch.object(
                        DocParser, "_try_convert_doc_to_docx", return_value=alt_bytes
                    ) as convert,
                    patch.object(DocParser, "_parse_with_antiword") as antiword,
                ):
                    with self.assertRaises(UnsupportedOfficeContentError):
                        Parser().parse_file(name, ftype, legacy_ole, parser_engine="")
                convert.assert_called_once()
                antiword.assert_not_called()

            with self.subTest(path="markitdown_doc_branch", name=name):
                with (
                    patch.object(
                        DocParser, "_try_convert_doc_to_docx", return_value=alt_bytes
                    ) as convert,
                    patch(
                        "docreader.parser.markitdown_parser.fill_vertical_merged_cells_docx"
                    ) as merge_fn,
                ):
                    with self.assertRaises(UnsupportedOfficeContentError):
                        Parser().parse_file(
                            name, ftype, legacy_ole, parser_engine="markitdown"
                        )
                convert.assert_called_once()
                merge_fn.assert_not_called()

        # Verify normal converted DOC still passes on markitdown (OLE not checked as ZIP)
        normal_docx = _make_three_paragraph_docx()
        with patch.object(
            DocParser, "_try_convert_doc_to_docx", return_value=normal_docx
        ):
            doc_ok = Parser().parse_file(
                "ok.doc", "doc", legacy_ole, parser_engine="markitdown"
            )
        for marker in _MARKERS:
            self.assertIn(marker, doc_ok.content)

    def test_doc_parser_preserves_cleanup_error_precedence(self):
        legacy_ole = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-doc-payload"
        cleanup_err = ProcessCleanupError(
            "cleanup unconfirmed", outcome="unknown", pgid=999
        )
        with (
            patch.object(
                DocParser, "_try_convert_doc_to_docx", side_effect=cleanup_err
            ),
            patch.object(DocParser, "_parse_with_antiword") as antiword,
        ):
            with self.assertRaises(ProcessCleanupError):
                Parser().parse_file("cleanup.doc", "doc", legacy_ole)
        antiword.assert_not_called()

    @staticmethod
    def _make_duplicate_office_document_rel_variant(*, same_id: bool) -> bytes:
        parts = _docx_parts(_FIXTURE_PATH.read_bytes())
        rels = ET.fromstring(parts["_rels/.rels"])
        main = next(
            el for el in rels if el.get("Type", "").endswith("/officeDocument")
        )
        extra = ET.Element(main.tag, dict(main.attrib))
        if not same_id:
            extra.set("Id", "rIdShadowMain")
        extra.set("Target", "word/alternate.xml")
        rels.insert(0, extra)
        parts["_rels/.rels"] = ET.tostring(
            rels, encoding="utf-8", xml_declaration=True
        )
        parts["word/alternate.xml"] = parts["word/document.xml"]
        ct = ET.fromstring(parts["[Content_Types].xml"])
        orig_ct = next(
            el for el in ct if el.get("PartName") == "/word/document.xml"
        )
        extra_ct = ET.Element(orig_ct.tag, dict(orig_ct.attrib))
        extra_ct.set("PartName", "/word/alternate.xml")
        ct.append(extra_ct)
        parts["[Content_Types].xml"] = ET.tostring(
            ct, encoding="utf-8", xml_declaration=True
        )
        return _pack_parts(parts)

    def test_duplicate_office_document_relationship_variant_fails_closed_everywhere(self):
        # F1 regression: duplicate officeDocument relationship (same Id or
        # distinct Id) lets python-docx read the shadowed body with missing
        # altChunk content; all public Read/Stream and fallback paths must
        # reject body validation uncertainty as terminal.
        for same_id in (True, False):
            variant = self._make_duplicate_office_document_rel_variant(same_id=same_id)
            with self.subTest(same_id=same_id):
                if same_id:
                    # Confirm python-docx reads the shadowed body when Id collides,
                    # proving the exact F1 fallback bypass vector.
                    pydocx_texts = [
                        p.text for p in WordDocument(BytesIO(variant)).paragraphs
                    ]
                    self.assertEqual(pydocx_texts, [_MARKERS[0], _MARKERS[2]])

                with self.assertRaises(OfficeContentValidationError) as guard_ctx:
                    ensure_supported_docx_body(variant)
                self.assertIsInstance(guard_ctx.exception, OfficeContentGuardError)
                self.assertIsInstance(guard_ctx.exception, ValueError)

                docx_parser = DocxParser(file_type="docx")
                with (
                    patch("docreader.parser.docx_parser.Docx.__call__") as docx_call,
                    patch.object(
                        docx_parser, "_parse_using_simple_method"
                    ) as simple_call,
                ):
                    with self.assertRaises(OfficeContentValidationError):
                        docx_parser.parse_into_text(variant)
                docx_call.assert_not_called()
                simple_call.assert_not_called()

                with self.assertRaises(OfficeContentValidationError):
                    docx_parser._parse_using_simple_method(variant)

                with patch(
                    "docreader.parser.docx_parser.DocxParser.parse_into_text"
                ) as docx_fallback:
                    with self.assertRaises(OfficeContentValidationError):
                        Parser().parse_file("ambiguous.docx", "docx", variant)
                docx_fallback.assert_not_called()

                legacy_ole = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1legacy-doc-payload"
                with (
                    patch.object(
                        DocParser, "_try_convert_doc_to_docx", return_value=variant
                    ),
                    patch.object(DocParser, "_parse_with_antiword") as antiword,
                ):
                    with self.assertRaises(OfficeContentValidationError):
                        Parser().parse_file(
                            "ambiguous.doc", "doc", legacy_ole, parser_engine=""
                        )
                antiword.assert_not_called()

                with (
                    patch.object(
                        DocParser, "_try_convert_doc_to_docx", return_value=variant
                    ),
                    patch(
                        "docreader.parser.markitdown_parser.fill_vertical_merged_cells_docx"
                    ) as merge_fn,
                ):
                    with self.assertRaises(OfficeContentValidationError):
                        Parser().parse_file(
                            "ambiguous.doc",
                            "doc",
                            legacy_ole,
                            parser_engine="markitdown",
                        )
                merge_fn.assert_not_called()

                service = DocReaderServicer()
                self.addCleanup(reset_shutdown_state)
                try:
                    for engine in ("", "markitdown"):
                        reply = service.Read(
                            ReadRequest(
                                file_name="ambiguous.docx",
                                file_type="docx",
                                file_content=variant,
                                config=ReadConfig(parser_engine=engine),
                            ),
                            None,
                        )
                        self.assertTrue(reply.error)
                        self.assertEqual(reply.markdown_content, "")
                        self.assertEqual(len(reply.source_blocks), 0)
                        self.assertEqual(len(reply.image_refs), 0)

                        frames = list(
                            service.ReadStream(
                                ReadRequest(
                                    file_name="ambiguous.docx",
                                    file_type="docx",
                                    file_content=variant,
                                    config=ReadConfig(parser_engine=engine),
                                ),
                                None,
                            )
                        )
                        self.assertEqual(len(frames), 1)
                        self.assertEqual(frames[0].WhichOneof("payload"), "meta")
                        self.assertTrue(frames[0].meta.error)
                        self.assertEqual(frames[0].meta.markdown_content, "")
                        self.assertEqual(frames[0].meta.image_count, 0)
                        self.assertEqual(len(frames[0].meta.source_blocks), 0)
                finally:
                    service.close()


if __name__ == "__main__":
    unittest.main()
