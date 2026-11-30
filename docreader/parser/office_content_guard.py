"""Fail-closed content guard for unsupported or unverifiable OOXML DOCX bodies."""

from __future__ import annotations

import io
import posixpath
import zipfile
import zlib

from lxml import etree

_WORD_NAMESPACES = (
    "http://schemas.openxmlformats.org/wordprocessingml/2006/main",
    "http://purl.oclc.org/ooxml/wordprocessingml/main",
)
_DOCUMENT_TAGS = frozenset(f"{{{ns}}}document" for ns in _WORD_NAMESPACES)
_BODY_TAGS = frozenset(f"{{{ns}}}body" for ns in _WORD_NAMESPACES)
_ALT_CHUNK_TAGS = tuple(f"{{{ns}}}altChunk" for ns in _WORD_NAMESPACES)

_PKG_REL_NS = "http://schemas.openxmlformats.org/package/2006/relationships"
_RELATIONSHIP_TAG = f"{{{_PKG_REL_NS}}}Relationship"
_OFFICE_DOC_REL_TYPES = frozenset(
    {
        "http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument",
        "http://purl.oclc.org/ooxml/officeDocument/relationships/officeDocument",
    }
)
_DEFAULT_MAIN_PART = "word/document.xml"
_ROOT_RELS_PART = "_rels/.rels"
_MAX_XML_ENTRY_BYTES = 64 << 20

_ALT_CHUNK_ERROR_MESSAGE = (
    "Unsupported DOCX altChunk body content; "
    "complete text could not be imported; "
    "original file is unchanged."
)


class OfficeContentGuardError(ValueError):
    """Terminal error when DOCX body guard rejects or cannot verify content."""


class UnsupportedOfficeContentError(OfficeContentGuardError):
    """Raised when an Office document contains unsupported body content."""


class OfficeContentValidationError(OfficeContentGuardError):
    """Raised when a DOCX package main body cannot be safely verified."""


def _parse_xml_bytes(data: bytes, part_name: str) -> etree._Element:
    parser = etree.XMLParser(resolve_entities=False, no_network=True)
    try:
        return etree.fromstring(data, parser=parser)
    except etree.XMLSyntaxError as exc:
        raise OfficeContentValidationError(
            f"DOCX OOXML part is malformed XML: {part_name}"
        ) from exc


def _index_zip_entries(archive: zipfile.ZipFile) -> dict[str, list[zipfile.ZipInfo]]:
    entries: dict[str, list[zipfile.ZipInfo]] = {}
    for info in archive.infolist():
        normalized = info.filename.replace("\\", "/").lstrip("/")
        entries.setdefault(normalized, []).append(info)
    return entries


def _read_single_entry(
    archive: zipfile.ZipFile,
    entries: dict[str, list[zipfile.ZipInfo]],
    part_name: str,
) -> bytes:
    matches = entries.get(part_name)
    if not matches:
        raise OfficeContentValidationError(f"DOCX OOXML part is missing: {part_name}")
    if len(matches) != 1:
        raise OfficeContentValidationError(
            f"DOCX OOXML part is ambiguous: {part_name}"
        )
    info = matches[0]
    if info.file_size > _MAX_XML_ENTRY_BYTES:
        raise OfficeContentValidationError(
            f"DOCX OOXML part exceeds size limit: {part_name}"
        )
    try:
        with archive.open(info, "r") as handle:
            data = handle.read(_MAX_XML_ENTRY_BYTES + 1)
    except (zipfile.BadZipFile, zlib.error, EOFError, RuntimeError) as exc:
        raise OfficeContentValidationError(
            f"DOCX OOXML part could not be read: {part_name}"
        ) from exc
    if len(data) > _MAX_XML_ENTRY_BYTES:
        raise OfficeContentValidationError(
            f"DOCX OOXML part exceeds size limit: {part_name}"
        )
    return data


def _resolve_main_document_part(
    archive: zipfile.ZipFile,
    entries: dict[str, list[zipfile.ZipInfo]],
) -> str:
    if _ROOT_RELS_PART not in entries:
        return _DEFAULT_MAIN_PART

    rels_bytes = _read_single_entry(archive, entries, _ROOT_RELS_PART)
    rels_root = _parse_xml_bytes(rels_bytes, _ROOT_RELS_PART)

    seen_ids: set[str] = set()
    targets: set[str] = set()
    for rel in rels_root:
        if rel.tag != _RELATIONSHIP_TAG:
            continue
        rel_id = (rel.get("Id") or "").strip()
        if rel_id:
            if rel_id in seen_ids:
                raise OfficeContentValidationError(
                    "Ambiguous DOCX package relationship Id"
                )
            seen_ids.add(rel_id)
        if rel.get("Type") not in _OFFICE_DOC_REL_TYPES:
            continue
        if (rel.get("TargetMode") or "").strip().lower() == "external":
            raise OfficeContentValidationError(
                "External main document relationship is unsupported"
            )
        raw_target = (rel.get("Target") or "").strip().replace("\\", "/")
        normalized = posixpath.normpath(raw_target.lstrip("/"))
        if not raw_target or normalized in ("", ".") or normalized.startswith(".."):
            raise OfficeContentValidationError(
                "Invalid main document relationship target"
            )
        targets.add(normalized)

    if len(targets) > 1:
        raise OfficeContentValidationError("Ambiguous DOCX main document relationships")
    if len(targets) == 1:
        return next(iter(targets))
    return _DEFAULT_MAIN_PART


def ensure_supported_docx_body(content: bytes) -> None:
    """Validate that a DOCX package contains no unsupported main-body altChunk.

    Inspects only the in-memory ZIP container and main WordprocessingML body
    without unpacking to disk, resolving XML entities, accessing external
    targets, or importing embedded chunk payloads. Unverifiable OOXML packages
    raise ``OfficeContentValidationError`` (a terminal ``OfficeContentGuardError``)
    so downstream fallback parsers cannot publish incomplete content.
    """
    with zipfile.ZipFile(io.BytesIO(content), "r") as archive:
        entries = _index_zip_entries(archive)
        main_part = _resolve_main_document_part(archive, entries)
        main_xml = _read_single_entry(archive, entries, main_part)

    root = _parse_xml_bytes(main_xml, main_part)
    if root.tag not in _DOCUMENT_TAGS:
        raise OfficeContentValidationError(
            "DOCX main document root is not WordprocessingML document"
        )

    bodies = [child for child in root if child.tag in _BODY_TAGS]
    if not bodies:
        raise OfficeContentValidationError("DOCX main document body is missing")

    for body in bodies:
        for alt_chunk_tag in _ALT_CHUNK_TAGS:
            if next(body.iter(alt_chunk_tag), None) is not None:
                raise UnsupportedOfficeContentError(_ALT_CHUNK_ERROR_MESSAGE)
