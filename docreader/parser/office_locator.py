"""Office OOXML structural unit extraction and Markdown source alignment."""

from __future__ import annotations

import html
import posixpath
import unicodedata
import xml.etree.ElementTree as ET
import zipfile
from bisect import bisect_left
from collections import Counter
from io import BytesIO
from typing import Any, Dict, List, Mapping, Optional, Sequence, Tuple

from docreader.parser.source_locator import (
    _fold,
    _numeric_safe_matches,
    normalize as _normalize_plain,
)

_MAX_UNITS = 200000
_MAX_ZIP_ENTRY_BYTES = 64 << 20
_MIN_KEY_RUNES = 2
_MAX_LINE_LEAD = 16


def _local(tag: str) -> str:
    if "}" in tag:
        return tag.rsplit("}", 1)[1]
    return tag


def _read_zip_member(zf: zipfile.ZipFile, name: str) -> Optional[bytes]:
    try:
        info = zf.getinfo(name)
    except KeyError:
        return None
    if info.file_size > _MAX_ZIP_ENTRY_BYTES:
        return None
    with zf.open(info, "r") as handle:
        data = handle.read(_MAX_ZIP_ENTRY_BYTES + 1)
    if len(data) > _MAX_ZIP_ENTRY_BYTES:
        return None
    return data


def _is_toc_or_placeholder_sdt(sdt_elem: ET.Element) -> bool:
    for child in sdt_elem:
        if _local(child.tag) != "sdtPr":
            continue
        for sub in child.iter():
            name = _local(sub.tag)
            if name == "showingPlcHdr":
                return True
            if name == "docPartGallery":
                for attr_name, attr_val in sub.attrib.items():
                    if _local(attr_name) == "val" and attr_val == "Table of Contents":
                        return True
    return False


def _docx_paragraph_text(elem: ET.Element) -> str:
    parts: List[str] = []

    def walk(node: ET.Element) -> None:
        name = _local(node.tag)
        if name in ("del", "moveFrom", "delText", "instrText", "sdtPr", "sdtEndPr"):
            return
        if name == "sdt":
            if _is_toc_or_placeholder_sdt(node):
                return
            for ch in node:
                if _local(ch.tag) == "sdtContent":
                    walk(ch)
            return
        if name in ("tab", "br", "cr"):
            parts.append(" ")
            return
        if name == "t":
            if node.text:
                parts.append(node.text)
            return
        for ch in node:
            walk(ch)

    walk(elem)
    return "".join(parts).strip()


def _docx_row_text(tr_elem: ET.Element) -> str:
    """Collect text across all cells of an outer table row (including nested tables)."""
    cells: List[str] = []

    def collect_cell_text(node: ET.Element, out: List[str]) -> None:
        name = _local(node.tag)
        if name in ("del", "moveFrom", "delText", "instrText", "sdtPr", "sdtEndPr"):
            return
        if name == "sdt":
            if _is_toc_or_placeholder_sdt(node):
                return
            for ch in node:
                if _local(ch.tag) == "sdtContent":
                    collect_cell_text(ch, out)
            return
        if name in ("tab", "br", "cr"):
            out.append(" ")
            return
        if name == "t":
            if node.text:
                out.append(node.text)
            return
        for ch in node:
            collect_cell_text(ch, out)
        if name in ("p", "tc"):
            out.append(" ")

    for child in tr_elem:
        if _local(child.tag) == "tc":
            cell_parts: List[str] = []
            collect_cell_text(child, cell_parts)
            text = " ".join("".join(cell_parts).split())
            if text:
                cells.append(text)
    return " ".join(cells).strip()


def docx_units(data: bytes) -> List[Dict[str, Any]]:
    """Extract body paragraphs and table rows from DOCX bytes with 1-based block ordinals."""
    if not data:
        return []
    try:
        with zipfile.ZipFile(BytesIO(data), "r") as zf:
            raw_doc = _read_zip_member(zf, "word/document.xml")
    except (zipfile.BadZipFile, OSError, ValueError):
        return []
    if not raw_doc:
        return []
    try:
        root = ET.fromstring(raw_doc)
    except ET.ParseError:
        return []

    body = None
    for child in root:
        if _local(child.tag) == "body":
            body = child
            break
    if body is None:
        return []

    units: List[Dict[str, Any]] = []
    block_counter = 0

    def walk_body(container: ET.Element, include_units: bool = True) -> None:
        nonlocal block_counter
        for child in container:
            if len(units) >= _MAX_UNITS:
                return
            name = _local(child.tag)
            if name == "sdt":
                include_sdt_units = (
                    include_units and not _is_toc_or_placeholder_sdt(child)
                )
                for sub in child:
                    if _local(sub.tag) == "sdtContent":
                        walk_body(sub, include_sdt_units)
            elif name == "p":
                block_counter += 1
                text = _docx_paragraph_text(child)
                if text and include_units:
                    units.append({
                        "text": text,
                        "locator": {"type": "docx", "block": block_counter},
                    })
            elif name == "tbl":
                block_counter += 1
                for row in child:
                    if _local(row.tag) == "tr":
                        row_text = _docx_row_text(row)
                        if include_units and row_text and len(units) < _MAX_UNITS:
                            units.append({
                                "text": row_text,
                                "locator": {"type": "docx", "block": block_counter},
                            })

    walk_body(body)
    return units


def _read_rels(zf: zipfile.ZipFile, rels_path: str) -> Dict[str, Tuple[str, str]]:
    raw = _read_zip_member(zf, rels_path)
    if not raw:
        return {}
    try:
        root = ET.fromstring(raw)
    except ET.ParseError:
        return {}
    out: Dict[str, Tuple[str, str]] = {}
    for rel in root:
        if _local(rel.tag) == "Relationship":
            rid = rel.attrib.get("Id", "")
            rtype = rel.attrib.get("Type", "")
            target = rel.attrib.get("Target", "")
            if rid:
                out[rid] = (rtype, target)
    return out


def _resolve_part(base_dir: str, target: str) -> str:
    if target.startswith("/"):
        return posixpath.normpath(target.lstrip("/"))
    return posixpath.normpath(posixpath.join(base_dir, target))


def _drawing_paragraph_text(p_elem: ET.Element) -> str:
    parts: List[str] = []
    for node in p_elem.iter():
        name = _local(node.tag)
        if name == "t" and node.text:
            parts.append(node.text)
        elif name == "br":
            parts.append(" ")
    return "".join(parts).strip()


def _extract_pptx_container_units(
    root: ET.Element, slide_num: int, units: List[Dict[str, Any]]
) -> None:
    def walk(node: ET.Element) -> None:
        if len(units) >= _MAX_UNITS:
            return
        name = _local(node.tag)
        if name == "tbl":
            for tr in node:
                if _local(tr.tag) != "tr":
                    continue
                row_cells: List[str] = []
                for tc in tr:
                    if _local(tc.tag) != "tc":
                        continue
                    cell_paras = [
                        _drawing_paragraph_text(p)
                        for p in tc.iter()
                        if _local(p.tag) == "p"
                    ]
                    cell_text = " ".join(p for p in cell_paras if p)
                    if cell_text:
                        row_cells.append(cell_text)
                row_text = " ".join(row_cells).strip()
                if row_text and len(units) < _MAX_UNITS:
                    units.append({
                        "text": row_text,
                        "locator": {"type": "slide", "slide": slide_num},
                    })
            return
        if name == "p":
            text = _drawing_paragraph_text(node)
            if text:
                units.append({
                    "text": text,
                    "locator": {"type": "slide", "slide": slide_num},
                })
            return
        for child in node:
            walk(child)

    walk(root)


def pptx_units(data: bytes) -> List[Dict[str, Any]]:
    """Extract slide paragraphs, table rows and notes from PPTX bytes in slide order."""
    if not data:
        return []
    try:
        with zipfile.ZipFile(BytesIO(data), "r") as zf:
            raw_pres = _read_zip_member(zf, "ppt/presentation.xml")
            if not raw_pres:
                return []
            pres = ET.fromstring(raw_pres)
            rels = _read_rels(zf, "ppt/_rels/presentation.xml.rels")

            slide_rids: List[Optional[str]] = []
            for sld in pres.iter():
                if _local(sld.tag) == "sldId":
                    rid = next(
                        (
                            v
                            for k, v in sld.attrib.items()
                            if k.endswith("}id") and _local(k) == "id"
                        ),
                        "",
                    )
                    slide_rids.append(rid or None)

            units: List[Dict[str, Any]] = []
            for idx, rid in enumerate(slide_rids, start=1):
                if len(units) >= _MAX_UNITS:
                    break
                if not rid or rid not in rels:
                    continue
                slide_path = _resolve_part("ppt", rels[rid][1])
                raw_slide = _read_zip_member(zf, slide_path)
                if not raw_slide:
                    continue
                try:
                    slide_root = ET.fromstring(raw_slide)
                except ET.ParseError:
                    continue
                _extract_pptx_container_units(slide_root, idx, units)

                slide_rels_path = posixpath.join(
                    posixpath.dirname(slide_path),
                    "_rels",
                    posixpath.basename(slide_path) + ".rels",
                )
                for _, (rtype, target) in _read_rels(zf, slide_rels_path).items():
                    if rtype.endswith("/notesSlide"):
                        notes_path = _resolve_part(posixpath.dirname(slide_path), target)
                        raw_notes = _read_zip_member(zf, notes_path)
                        if not raw_notes:
                            continue
                        try:
                            notes_root = ET.fromstring(raw_notes)
                        except ET.ParseError:
                            continue
                        _extract_pptx_container_units(notes_root, idx, units)
            return units
    except (zipfile.BadZipFile, OSError, ValueError, ET.ParseError):
        return []


def _match_char(text: str, index: int) -> str:
    ch = text[index]
    value = unicodedata.normalize("NFKC", ch)
    if value in ".,:/+−-%‰<>=≤≥≠":
        before, after = index - 1, index + 1
        while before >= 0 and text[before] in " \t":
            before -= 1
        while after < len(text) and text[after] in " \t":
            after += 1
        prev_digit = before >= 0 and text[before].isdigit()
        next_digit = after < len(text) and text[after].isdigit()
        semantic = (
            (value in ".,/:" and prev_digit and next_digit)
            or (value in "+-−" and next_digit)
            or (value in "%‰" and prev_digit)
            or value in "<>=≤≥≠"
        )
        if semantic:
            return value.replace("−", "-")
    return _fold(ch)


def _index_char_not_blank_line(text: str, target: str, start: int, limit: int) -> int:
    stop = min(len(text), start + limit)
    for i in range(start, stop):
        if text[i] == target:
            return i
        if text[i] == "\n" and i + 1 < len(text) and text[i + 1] == "\n":
            return -1
    return -1


def normalize_markdown_with_positions(markdown: str) -> Tuple[str, List[int], List[int]]:
    """Project Markdown onto normalized characters, tracking source code point spans."""
    out: List[str] = []
    starts: List[int] = []
    ends: List[int] = []

    def emit(piece: str, start: int, end: int) -> None:
        for ch in piece:
            out.append(ch)
            starts.append(start)
            ends.append(end)

    n = len(markdown)
    i = 0
    while i < n:
        ch = markdown[i]
        if ch == "<" and i + 1 < n and (
            ("a" <= markdown[i + 1] <= "z")
            or ("A" <= markdown[i + 1] <= "Z")
            or markdown[i + 1] in "/!"
        ):
            end = _index_char_not_blank_line(markdown, ">", i + 1, 4096)
            if end > 0:
                i = end + 1
                continue
        elif ch == "]" and i + 1 < n and markdown[i + 1] == "(":
            end = _index_char_not_blank_line(markdown, ")", i + 2, 1 << 20)
            if end > 0:
                i = end + 1
                continue
        elif ch == "&":
            end = _index_char_not_blank_line(markdown, ";", i + 1, 32)
            if end > 0:
                raw = markdown[i:end + 1]
                decoded = html.unescape(raw)
                if decoded != raw:
                    prev_ch = markdown[i - 1] if i > 0 else " "
                    next_ch = markdown[end + 1] if end + 1 < n else " "
                    ctx = prev_ch + decoded + next_ch
                    for j in range(1, len(ctx) - 1):
                        folded = _match_char(ctx, j)
                        if folded:
                            emit(folded, i, end + 1)
                    i = end + 1
                    continue
        folded = _match_char(markdown, i)
        if folded:
            emit(folded, i, i + 1)
        i += 1

    # Keep canonical combining-class order consistent with source_locator.normalize.
    idx = 0
    while idx < len(out):
        if not unicodedata.combining(out[idx]):
            idx += 1
            continue
        stop = idx + 1
        while stop < len(out) and unicodedata.combining(out[stop]):
            stop += 1
        ordered = sorted(
            zip(out[idx:stop], starts[idx:stop], ends[idx:stop]),
            key=lambda item: unicodedata.combining(item[0]),
        )
        out[idx:stop] = [item[0] for item in ordered]
        starts[idx:stop] = [item[1] for item in ordered]
        ends[idx:stop] = [item[2] for item in ordered]
        idx = stop

    return "".join(out), starts, ends


def _line_lead_start(markdown: str, pos: int, floor: int) -> int:
    start = pos
    while start > floor and markdown[start - 1] != "\n":
        if pos - start >= _MAX_LINE_LEAD or markdown[start - 1].isalpha():
            return pos
        start -= 1
    return start


def _markdown_image_spans(markdown: str) -> List[Tuple[int, int]]:
    # Use the same image syntax accepted by MarkdownImageUtil when clipping
    # source ranges around images whose empty alt text has no normalized chars.
    from docreader.parser.markdown_parser import MarkdownImageUtil

    return [
        match.span()
        for match in MarkdownImageUtil().image_pattern.finditer(markdown)
    ]


def align_units(markdown: str, units: Sequence[Mapping[str, Any]]) -> List[Dict[str, Any]]:
    """Align structural units onto ``markdown`` code point ranges."""
    if not markdown or not units:
        return []
    norm_text, starts, ends = normalize_markdown_with_positions(markdown)
    if not norm_text:
        return []
    image_spans = _markdown_image_spans(markdown)
    image_starts = [start for start, _ in image_spans]

    keys = [_normalize_plain(str(u.get("text") or "")) for u in units]
    counts = Counter(keys)
    matches: Dict[str, List[int]] = {}
    for key in counts:
        if len(unicodedata.normalize("NFC", key)) >= _MIN_KEY_RUNES:
            matches[key] = _numeric_safe_matches(norm_text, key, starts, markdown)

    last_occurrence: List[int] = []
    for key in keys:
        positions = matches.get(key)
        if not positions or len(positions) != counts[key]:
            last_occurrence.append(-1)
        else:
            last_occurrence.append(positions[-1])

    suffix_min_last = [-1] * (len(units) + 1)
    for i in range(len(units) - 1, -1, -1):
        nxt = suffix_min_last[i + 1]
        cur = last_occurrence[i]
        if cur >= 0 and (nxt < 0 or cur < nxt):
            suffix_min_last[i] = cur
        else:
            suffix_min_last[i] = nxt

    blocks: List[Dict[str, Any]] = []
    cursor = 0
    floor = 0
    for i, (unit, key) in enumerate(zip(units, keys)):
        positions = matches.get(key)
        if not positions or len(positions) != counts[key]:
            continue
        at = next((p for p in positions if p >= cursor), -1)
        if at < 0:
            continue
        end_norm = at + len(key)
        nxt = suffix_min_last[i + 1]
        if nxt >= cursor and nxt < end_norm:
            continue

        start = _line_lead_start(markdown, starts[at], floor)
        preceding_image = bisect_left(image_starts, starts[at]) - 1
        if preceding_image >= 0:
            image_start, image_end = image_spans[preceding_image]
            if image_start < starts[at] and image_end > start:
                start = image_end

        end = ends[end_norm - 1]
        line_end = markdown.find("\n", end)
        if line_end < 0:
            line_end = len(markdown)
        next_start = starts[end_norm] if end_norm < len(norm_text) else None
        if next_start is None or next_start >= line_end:
            # Retain trailing Markdown syntax for this source line (table
            # delimiters, emphasis markers, and similar markup) without
            # crossing an unlocated image or paragraph on a later line.
            end = line_end
        following_image = bisect_left(image_starts, ends[end_norm - 1])
        if following_image < len(image_spans):
            image_start, _ = image_spans[following_image]
            if image_start < end:
                end = image_start

        if end > start:
            locator = dict(unit["locator"])
            locator["mapping"] = "exact"
            blocks.append({"start": start, "end": end, "locator": locator})
            cursor = end_norm
            floor = end

    return blocks


def office_source_blocks(
    ooxml_bytes: bytes, file_type: str, markdown: str
) -> List[Dict[str, Any]]:
    """Build source_blocks for DOCX or PPTX bytes aligned to ``markdown``."""
    ft = (file_type or "").lstrip(".").lower()
    if ft in ("docx", "docm"):
        units = docx_units(ooxml_bytes)
    elif ft in ("pptx", "pptm"):
        units = pptx_units(ooxml_bytes)
    else:
        return []
    return align_units(markdown, units)


__all__ = [
    "align_units",
    "docx_units",
    "normalize_markdown_with_positions",
    "office_source_blocks",
    "pptx_units",
]
