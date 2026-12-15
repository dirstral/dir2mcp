"""The served face detector (dirstral-spec SPEC §8.14): `POST /faces`.

dir2mcp with `media.faces.engine: serve` sends
`{"path": "<abs media path>", "times_ms": [...], "image_height": H}`. This
backend decodes the frame at each time, scaled to a height of at most `H`, and
answers `{"engine": {"name", "version"}, "frames": [...]}`
(spec/faces/response.schema.json).

This is detection only. Each face is a box, a score and five optional
landmarks. Nothing here computes an embedding, an identity, a cluster or an
attribute of a person, and the response has no member for one. This module
does not import the recognition code in `recognizers/`.

The detector is OpenCV's YuNet (`cv2.FaceDetectorYN`). It needs the
`face-detect` extra and the ONNX weights, which are not part of the package
(see README). The frame decode uses ffmpeg, the same tool as `/shots`. The
rest of this module is stdlib-only, so its tests run without OpenCV.
"""

from __future__ import annotations

import hashlib
import math
import subprocess
import threading
from collections.abc import Callable, Iterable, Sequence
from pathlib import Path

# The detector drops a face below this score. dir2mcp applies its own
# `media.faces.min_score` (default 0.6) on top, so keep this at or below it.
SCORE_THRESHOLD = 0.5
NMS_THRESHOLD = 0.3
TOP_K = 5000
# The most faces that one frame returns, highest scores first. dir2mcp keeps
# 32 per frame by default. The cap bounds the response for a crowd shot.
MAX_FACES_PER_FRAME = 64
# Decimal places of a box, a landmark and a score. 4 places is under a tenth
# of a pixel at 720 lines.
PLACES = 4

# A row of the YuNet layout: x, y, w, h in pixels, then five landmarks (x, y)
# in pixels, then the score. A fake detector in the tests returns the same.
Row = Sequence[float]
# decode(path, t_ms, image_height) -> (image, width, height), or None when the
# media has no frame at that time.
Decoder = Callable[[str, int, int], "tuple[object, int, int] | None"]


def decode_bmp(path: str, t_ms: int, image_height: int, ffmpeg: str = "ffmpeg") -> bytes | None:
    """Decode the frame at `t_ms` as one BMP image, at most `image_height` high.

    The scale keeps the aspect ratio and never scales a frame up: a video with
    a smaller height comes back at its own height. The input seek is exact, so
    the frame is the first one at or after `t_ms`. Returns None when the media
    has no frame there (a time past the end). Raises RuntimeError when ffmpeg
    fails.
    """
    # The quotes keep the comma inside min() from splitting the filter chain.
    # Width -2 keeps the aspect ratio with an even width.
    scale = f"scale=-2:'min(ih,{int(image_height)})'"
    cmd = [ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
           "-ss", f"{t_ms / 1000:.3f}", "-i", path, "-an", "-sn", "-dn",
           "-frames:v", "1", "-vf", scale, "-f", "image2pipe", "-c:v", "bmp", "-"]
    proc = subprocess.run(cmd, capture_output=True, check=False)
    if proc.returncode != 0:
        # Only the last line: the full text can name local paths.
        lines = proc.stderr.decode("utf-8", "replace").strip().splitlines()
        last = lines[-1] if lines else ""
        raise RuntimeError(f"ffmpeg exited with status {proc.returncode}: {last[:300]}")
    return proc.stdout or None


def _clip(v: float) -> float:
    return min(1.0, max(0.0, v))


def face_from_row(row: Row, width: int, height: int) -> dict | None:
    """Turn one detector row into a face of the contract (SPEC §8.14.4).

    The box becomes fractions of the frame, clipped to it. Landmarks are kept
    only when all five points lie in the frame. Only the first 15 values of a
    row are read, so a longer row adds nothing to the face. Returns None for a
    face that has no valid box or score.
    """
    if len(row) < 15:
        return None
    values = [float(v) for v in row[:15]]
    if not all(math.isfinite(v) for v in values):
        return None
    x, y, w, h = values[0:4]
    box = [round(_clip(x / width), PLACES), round(_clip(y / height), PLACES),
           round(_clip((x + w) / width), PLACES), round(_clip((y + h) / height), PLACES)]
    if box[0] >= box[2] or box[1] >= box[3]:
        return None
    face: dict = {"box": box, "score": round(_clip(values[14]), PLACES)}
    points = [[values[4 + 2 * i] / width, values[5 + 2 * i] / height] for i in range(5)]
    if all(0.0 <= px <= 1.0 and 0.0 <= py <= 1.0 for px, py in points):
        face["landmarks"] = [[round(px, PLACES), round(py, PLACES)] for px, py in points]
    return face


def frame_faces(rows: Iterable[Row], width: int, height: int) -> list[dict]:
    """The faces of one frame, highest scores first, at most MAX_FACES_PER_FRAME."""
    faces = [f for f in (face_from_row(r, width, height) for r in rows) if f is not None]
    faces.sort(key=lambda f: -f["score"])  # stable: equal scores keep detector order
    return faces[:MAX_FACES_PER_FRAME]


class ServedFaces:
    """Answers one `/faces` request: decode each keyframe, detect, build frames.

    `detector` has `identity()` and `detect(image, width, height)`, which
    returns rows of the YuNet layout. `decode` returns the image of one time.
    Both are injected, so tests run without OpenCV or ffmpeg.
    """

    def __init__(self, detector, decode: Decoder) -> None:
        self._detector = detector
        self._decode = decode

    def identity(self) -> dict:
        return self._detector.identity()

    def frames(self, path: str, times_ms: Sequence[int], image_height: int) -> list[dict]:
        out: list[dict] = []
        seen: set[int] = set()
        for t in times_ms:
            if t in seen:
                continue
            seen.add(t)
            decoded = self._decode(path, t, image_height)
            if decoded is None:
                continue  # no frame at this time: a keyframe with no faces
            image, width, height = decoded
            rows = self._detector.detect(image, width, height)
            out.append({"t_ms": t, "width": width, "height": height,
                        "faces": frame_faces(rows, width, height)})
        return out


class YuNetDetector:
    """OpenCV's YuNet face detector over ONNX weights.

    One detector serves every request. The lock covers only the model call:
    the ffmpeg decode of each request runs in parallel.
    """

    def __init__(self, model: Path, score_threshold: float = SCORE_THRESHOLD) -> None:
        try:
            import cv2
        except ImportError as exc:  # pragma: no cover - depends on the extra
            raise RuntimeError(
                "face detection needs the `face-detect` extra: pip install 'dirstral-annotator[face-detect]'"
            ) from exc
        model = Path(model)
        if not model.is_file():
            raise RuntimeError(f"face detector model not found: {model}")
        self._cv2 = cv2
        self._model = cv2.FaceDetectorYN.create(str(model), "", (320, 320), score_threshold,
                                                NMS_THRESHOLD, TOP_K)
        self._lock = threading.Lock()
        digest = hashlib.sha256(model.read_bytes()).hexdigest()[:12]
        self.version = (f"opencv {cv2.__version__}; {model.name} sha256:{digest}; "
                        f"score {score_threshold:g}; nms {NMS_THRESHOLD:g}")

    def identity(self) -> dict:
        return {"name": "yunet", "version": self.version}

    def detect(self, image, width: int, height: int) -> list[list[float]]:
        with self._lock:
            self._model.setInputSize((width, height))
            _, faces = self._model.detect(image)
        return [] if faces is None else [list(map(float, row)) for row in faces]


def cv2_decoder(ffmpeg: str = "ffmpeg") -> Decoder:
    """A decoder that reads the BMP from ffmpeg into a BGR image for YuNet."""
    import cv2
    import numpy as np

    def decode(path: str, t_ms: int, image_height: int):
        data = decode_bmp(path, t_ms, image_height, ffmpeg)
        if data is None:
            return None
        image = cv2.imdecode(np.frombuffer(data, dtype=np.uint8), cv2.IMREAD_COLOR)
        if image is None:
            raise RuntimeError("ffmpeg returned a frame that does not decode")
        height, width = image.shape[:2]
        return image, width, height

    return decode


def yunet_faces(model: Path, score_threshold: float = SCORE_THRESHOLD,
                ffmpeg: str = "ffmpeg") -> ServedFaces:
    """The production backend: YuNet over frames that ffmpeg decodes."""
    return ServedFaces(YuNetDetector(model, score_threshold), cv2_decoder(ffmpeg))
