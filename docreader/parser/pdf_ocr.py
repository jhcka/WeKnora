"""Local CPU OCR for scanned PDF pages.

docreader has always classified scanned pages and handed their rendered JPEGs
to the Go application, which runs a vision model over them. On a target machine
with no vision service that leaves the page with no text at all. This module
does the recognition locally instead, so a scanned or mixed PDF still produces
searchable content.

Two things shape the implementation:

* RapidOCR instances carry mutable state -- parameters are written onto the
  instance when it is called -- so one instance is kept per thread rather than
  shared. The gRPC server handles requests concurrently.
* A page that cannot be read must be a verdict, not an exception: the caller
  keeps the page and reports it. Nothing here propagates a model error into the
  document parse.
"""

import hashlib
import io
import logging
import os
import threading
from dataclasses import dataclass, field
from functools import lru_cache
from typing import Any, Callable, Dict, List, Optional

logger = logging.getLogger(__name__)

ENV_ENABLED = "DOCREADER_PDF_OCR"
ENV_THREADS = "DOCREADER_OCR_THREADS"
DEFAULT_THREADS = 2

# Recognition scores below this are dropped: RapidOCR emits low-confidence boxes
# for page furniture and paper texture, and a wrong line is worse than no line.
MIN_SCORE = 0.5


@dataclass(frozen=True)
class OCRLine:
    """One recognised text line, box as fractions of the rendered page."""

    text: str
    box: List[float]
    score: float


@dataclass
class OCRResult:
    """Outcome of one page. ``status`` is ``ok``, ``empty``, ``failed`` or ``disabled``."""

    status: str
    lines: List[OCRLine] = field(default_factory=list)
    mean_score: float = 0.0
    error: Optional[str] = None

    def text(self) -> str:
        return "\n".join(line.text for line in self.lines)

    def union_box(self) -> List[float]:
        """Union of every line box, or zeros when there is nothing to cover."""
        if not self.lines:
            return [0.0, 0.0, 0.0, 0.0]
        return [
            min(line.box[0] for line in self.lines),
            min(line.box[1] for line in self.lines),
            max(line.box[2] for line in self.lines),
            max(line.box[3] for line in self.lines),
        ]


def _env_flag(raw: Optional[str], default: bool) -> bool:
    if raw is None or str(raw).strip() == "":
        return default
    return str(raw).strip().lower() in {"1", "true", "yes", "y", "on"}


def _env_threads(raw: Optional[str], default: int = DEFAULT_THREADS) -> int:
    if raw is None or str(raw).strip() == "":
        return default
    try:
        value = int(str(raw).strip())
    except ValueError:
        logger.warning("%s=%r is not an integer; using %d", ENV_THREADS, raw, default)
        return default
    if value <= 0:
        logger.warning("%s=%r is not positive; using %d", ENV_THREADS, raw, default)
        return default
    return value


class LocalOCREngine:
    """Per-process facade over RapidOCR with one recogniser per thread."""

    def __init__(
        self,
        *,
        factory: Optional[Callable[[], Any]] = None,
        enabled: bool = True,
        threads: int = DEFAULT_THREADS,
    ):
        self._factory = factory
        self._enabled = enabled
        self._threads = threads
        self._local = threading.local()

    @classmethod
    def from_env(cls, env: Optional[Dict[str, str]] = None) -> "LocalOCREngine":
        source = os.environ if env is None else env
        config = cls.config_from_env(source)
        return cls._configured(config["enabled"], config["threads"])

    @classmethod
    @lru_cache(maxsize=4)
    def _configured(cls, enabled: bool, threads: int) -> "LocalOCREngine":
        # The facade survives document parsers; its recognizers remain thread-local.
        return cls(enabled=enabled, threads=threads)

    @staticmethod
    def config_from_env(env: Optional[Dict[str, str]] = None) -> Dict[str, Any]:
        source = os.environ if env is None else env
        return {
            "enabled": _env_flag(source.get(ENV_ENABLED), True),
            "threads": _env_threads(source.get(ENV_THREADS)),
        }

    def enabled(self) -> bool:
        """Whether recognition may run at all in this process."""
        return self._enabled

    def availability(self) -> Optional[str]:
        """None when recognition can run, else the reason it cannot.

        A deployment without the engine installed must degrade to page images
        rather than fail every scanned document, so this is checked before the
        first page rather than discovered on it.
        """
        if not self._enabled:
            return "disabled"
        if self._factory is not None:
            return None
        try:
            import rapidocr  # noqa: F401
        except Exception as exc:
            return "engine import failed: %s" % exc
        return None

    def engine(self) -> Any:
        """The recogniser for the calling thread, created on first use."""
        instance = getattr(self._local, "engine", None)
        if instance is None:
            instance = (self._factory or self._build_recognizer)()
            self._local.engine = instance
        return instance

    def _build_recognizer(self) -> Any:
        from rapidocr import RapidOCR

        return _RapidOCRRecognizer(
            RapidOCR(
                params={
                    "EngineConfig.onnxruntime.intra_op_num_threads": self._threads,
                    "EngineConfig.onnxruntime.inter_op_num_threads": 1,
                }
            )
        )

    def recognize(self, image: bytes) -> OCRResult:
        """Recognise one rendered page. Never raises."""
        if not self._enabled:
            return OCRResult(status="disabled")
        if not image:
            return OCRResult(status="failed", error="empty image bytes")
        try:
            raw_lines = self.engine().recognize(image)
            lines = _normalize_lines(raw_lines)
        except Exception as exc:  # a model fault must not fail the document
            logger.warning("Local OCR failed for one page: %s", exc)
            return OCRResult(status="failed", error="%s: %s" % (type(exc).__name__, exc))

        if not lines:
            return OCRResult(status="empty")
        mean = sum(line.score for line in lines) / len(lines)
        return OCRResult(status="ok", lines=lines, mean_score=round(mean, 4))


def _normalize_lines(raw_lines: Any) -> List[OCRLine]:
    """Turn a recogniser payload into filtered, whitespace-collapsed lines."""
    if raw_lines is None:
        raise ValueError("recognizer returned an unexpected payload: None")
    lines: List[OCRLine] = []
    for item in raw_lines:
        text = " ".join(str(getattr(item, "text", "")).split())
        if not text:
            continue
        score = float(getattr(item, "score", 0.0) or 0.0)
        if score < MIN_SCORE:
            continue
        box = [float(v) for v in (getattr(item, "box", []) or [])]
        if len(box) != 4:
            box = [0.0, 0.0, 1.0, 1.0]
        lines.append(OCRLine(text=text, box=box, score=score))
    return lines


class _RapidOCRRecognizer:
    """Adapt one RapidOCR instance to the ``recognize(image) -> lines`` shape."""

    def __init__(self, engine: Any):
        self._engine = engine

    def recognize(self, image: bytes) -> List[Any]:
        import numpy as np
        from PIL import Image

        with Image.open(io.BytesIO(image)) as handle:
            array = np.array(handle.convert("RGB"))
        height, width = array.shape[0], array.shape[1]
        result = self._engine(array)
        return _rapidocr_lines(result, width, height)


def _rapidocr_lines(result: Any, width: int, height: int) -> List[Any]:
    """Map a RapidOCR result onto normalised line records."""
    boxes = getattr(result, "boxes", None)
    txts = getattr(result, "txts", None)
    scores = getattr(result, "scores", None)
    if boxes is None or txts is None:
        return []

    lines = []
    safe_w = float(width) or 1.0
    safe_h = float(height) or 1.0
    for index, text in enumerate(txts):
        try:
            quad = boxes[index]
        except (IndexError, TypeError):
            continue
        try:
            xs = [float(point[0]) for point in quad]
            ys = [float(point[1]) for point in quad]
        except (TypeError, ValueError, IndexError):
            continue
        score = 0.0
        if scores is not None:
            try:
                score = float(scores[index])
            except (IndexError, TypeError, ValueError):
                score = 0.0
        lines.append(
            _RawLine(
                text=str(text),
                box=[
                    max(0.0, min(1.0, min(xs) / safe_w)),
                    max(0.0, min(1.0, min(ys) / safe_h)),
                    max(0.0, min(1.0, max(xs) / safe_w)),
                    max(0.0, min(1.0, max(ys) / safe_h)),
                ],
                score=score,
            )
        )
    return lines


@dataclass(frozen=True)
class _RawLine:
    text: str
    box: List[float]
    score: float


def _package_version(name: str) -> str:
    from importlib import metadata

    return metadata.version(name)


_MODEL_DIGESTS_CACHE: Optional[Dict[str, str]] = None


def _model_digests() -> Dict[str, str]:
    """SHA-256 of every bundled model, so a result can name what read it.

    Cached for the life of the process: the models are installed files that do
    not change while the server runs, and hashing 30 MiB per document would put
    tens of milliseconds on every scan for no new information.
    """
    global _MODEL_DIGESTS_CACHE
    if _MODEL_DIGESTS_CACHE is not None:
        return _MODEL_DIGESTS_CACHE
    try:
        import rapidocr
    except Exception:
        return {}
    root = os.path.join(os.path.dirname(rapidocr.__file__), "models")
    digests: Dict[str, str] = {}
    try:
        names = sorted(os.listdir(root))
    except OSError:
        return {}
    for name in names:
        if not name.endswith(".onnx"):
            continue
        try:
            with open(os.path.join(root, name), "rb") as handle:
                digests[name] = hashlib.sha256(handle.read()).hexdigest()
        except OSError:
            continue
    _MODEL_DIGESTS_CACHE = digests
    return digests


def engine_identity() -> Dict[str, Any]:
    """Engine, package versions and model digests actually in use."""
    identity: Dict[str, Any] = {}
    for name in ("rapidocr", "onnxruntime"):
        try:
            identity[name] = _package_version(name)
        except Exception:
            identity[name] = "unavailable"
    identity["models"] = _model_digests()
    return identity
