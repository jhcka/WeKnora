"""LibreOffice helpers for normalizing legacy or unusual Excel uploads."""

from __future__ import annotations

import io
import logging
import os
import subprocess
import tempfile
import time
from pathlib import Path
from typing import Optional

from docreader.utils.process_group import (
    ProcessShutdownError,
    attach_cleanup_error,
    cleanup_failed_owned,
    communicate_owned,
    has_cleanup_error,
    is_shutting_down,
    spawn_owned_process,
    wait_for_retry_or_shutdown,
)

logger = logging.getLogger(__name__)

_XLS_MAGIC = b"\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"
_ZIP_MAGIC = b"PK\x03\x04"


def detect_excel_format(content: bytes) -> str | None:
    """Return pandas/excel format id: xlsx, xls, xlsb, ods, or None."""
    if not content:
        return None

    from pandas.io.excel._base import inspect_excel_format

    # pandas 3 refuses raw bytes ("Expected file path name or file-like
    # object"), and setup.py only floors pandas at 2.x, so the workbook has to
    # travel as a file-like object the newer versions still accept.
    ext = inspect_excel_format(content_or_path=io.BytesIO(content))
    if ext in ("xlsx", "xls", "xlsb", "ods"):
        return ext
    if ext == "zip":
        return "xlsx"

    if content.startswith(_ZIP_MAGIC):
        return "xlsx"
    if len(content) >= len(_XLS_MAGIC) and content.startswith(_XLS_MAGIC):
        return "xls"
    return None


def engine_for_format(ext: str | None) -> str:
    if ext == "xls":
        return "xlrd"
    if ext in ("xlsx", "xlsb"):
        return "openpyxl"
    if ext == "ods":
        return "odf"
    return "openpyxl"


def run_soffice(cmd: list[str], timeout: int = 120) -> subprocess.CompletedProcess[bytes]:
    """Run LibreOffice in its own process group and clean up boundedly on error/timeout."""
    owned = spawn_owned_process(cmd, popen_fn=subprocess.Popen)
    try:
        stdout, stderr, returncode = communicate_owned(owned, cmd, timeout=timeout)
        return subprocess.CompletedProcess(cmd, returncode, stdout, stderr)
    except KeyboardInterrupt as exc:
        attach_cleanup_error(exc, cleanup_failed_owned(owned, immediate_kill=True))
        raise
    except ProcessShutdownError as exc:
        attach_cleanup_error(
            exc, cleanup_failed_owned(owned, grace_period=0.5, reap_timeout=1.0)
        )
        raise
    except BaseException as exc:
        cleanup_err = cleanup_failed_owned(owned, grace_period=0.5, reap_timeout=1.0)
        if is_shutting_down():
            shutdown_exc = ProcessShutdownError("Docreader server is shutting down")
            attach_cleanup_error(shutdown_exc, cleanup_err)
            raise shutdown_exc from exc
        attach_cleanup_error(exc, cleanup_err)
        raise


def convert_excel_to_xlsx_bytes(content: bytes, suffix: str = ".xlsx") -> bytes | None:
    """Convert arbitrary spreadsheet bytes to XLSX using LibreOffice, if available."""
    soffice = find_soffice()
    if not soffice:
        return None

    max_attempts = 3
    for attempt in range(1, max_attempts + 1):
        if is_shutting_down():
            return None
        with tempfile.TemporaryDirectory() as temp_dir, tempfile.TemporaryDirectory() as profile_dir:
            src = os.path.join(temp_dir, f"input{suffix}")
            with open(src, "wb") as handle:
                handle.write(content)

            user_installation = Path(profile_dir).as_uri()
            cmd = [
                soffice,
                "--headless",
                f"-env:UserInstallation={user_installation}",
                "--convert-to",
                "xlsx",
                "--outdir",
                temp_dir,
                src,
            ]
            try:
                result = run_soffice(cmd, timeout=120)
            except ProcessShutdownError as exc:
                if has_cleanup_error(exc):
                    raise
                logger.info("LibreOffice convert aborted due to server shutdown")
                return None
            except (OSError, subprocess.TimeoutExpired) as exc:
                if has_cleanup_error(exc):
                    raise
                logger.warning("LibreOffice convert failed to start: %s", exc)
                return None

            if result.returncode != 0:
                stderr = result.stderr.decode("utf-8", errors="ignore")
                logger.warning(
                    "LibreOffice convert failed (attempt %s/%s): %s",
                    attempt,
                    max_attempts,
                    stderr,
                )
                if attempt < max_attempts:
                    if wait_for_retry_or_shutdown(0.5 * attempt):
                        return None
                    continue
                return None

            for name in os.listdir(temp_dir):
                if name.endswith(".xlsx"):
                    with open(os.path.join(temp_dir, name), "rb") as handle:
                        converted = handle.read()
                    logger.info(
                        "Converted spreadsheet via LibreOffice (%s -> xlsx, %d bytes)",
                        suffix,
                        len(converted),
                    )
                    return converted

            if attempt < max_attempts:
                if wait_for_retry_or_shutdown(0.5 * attempt):
                    return None
    return None


def normalize_excel_bytes(content: bytes, file_type: str | None = None) -> bytes:
    """Return bytes readable by pandas, converting via LibreOffice when needed."""
    ext = detect_excel_format(content)
    if ext is not None:
        return content

    suffixes = []
    if file_type:
        suffixes.append(f".{file_type.lstrip('.')}")
    suffixes.extend([".xlsx", ".xls", ".et", ".csv"])
    seen: set[str] = set()
    for suffix in suffixes:
        if suffix in seen:
            continue
        seen.add(suffix)
        converted = convert_excel_to_xlsx_bytes(content, suffix=suffix)
        if converted and detect_excel_format(converted) is not None:
            return converted

    raise ValueError(
        "Unrecognized Excel file format; the file may be corrupt, encrypted, "
        "or not a spreadsheet"
    )


def find_soffice() -> Optional[str]:
    possible_paths = [
        "/usr/bin/soffice",
        "/usr/lib/libreoffice/program/soffice",
        "/opt/libreoffice25.2/program/soffice",
        "/Applications/LibreOffice.app/Contents/MacOS/soffice",
        "C:\\Program Files\\LibreOffice\\program\\soffice.exe",
        "C:\\Program Files (x86)\\LibreOffice\\program\\soffice.exe",
    ]
    for path in possible_paths:
        if path and os.path.exists(path):
            return path

    result = subprocess.run(["which", "soffice"], capture_output=True, text=True)
    if result.returncode == 0 and result.stdout.strip():
        return result.stdout.strip()
    return None
