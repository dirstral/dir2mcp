"""The served recognition backend (design 0004 §5).

dir2mcp with `recognize.provider: serve` POSTs `{"path": "<abs media path>"}`
to `/recognize` and indexes the returned annotations. `/health` answers 200
for probes (docling-serve parity). Two optional routes share the process:
`/shots` (SPEC §8.10.3) and `/faces` (SPEC §8.14). Stdlib-only.

One pipeline serves every request, so the recognizers it caches are shared by
every request too, and this runs on ThreadingHTTPServer. The pipeline owns that
contract: it builds each recognizer once and lets one request at a time into it.
See `pipeline._Shared`.
"""

from __future__ import annotations

import json
import logging
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from .emit import build_response
from .model import Document
from .pipeline import Pipeline
from .recognizers.base import scrubbed_traceback

log = logging.getLogger(__name__)

MAX_REQUEST_BYTES = 1 << 20


def _faces_request(payload) -> tuple[Path, list[int], int]:
    """Read a `/faces` body (SPEC §8.14.3). Raises ValueError when a member is
    missing or has the wrong type."""
    if not isinstance(payload, dict):
        raise ValueError("body is not an object")
    path, times, height = payload.get("path"), payload.get("times_ms"), payload.get("image_height")
    if not isinstance(path, str) or not path:
        raise ValueError("path")
    # bool is an int in Python; true is not a time or a height.
    if not isinstance(times, list) or not all(
            isinstance(t, int) and not isinstance(t, bool) and t >= 0 for t in times):
        raise ValueError("times_ms")
    if not isinstance(height, int) or isinstance(height, bool) or height < 1:
        raise ValueError("image_height")
    return Path(path), times, height


def make_handler(pipeline: Pipeline, shots=None, faces=None):
    """Build the request handler. `shots` is an optional shot detector with
    `identity()` and `cuts(path)` (see `shots.TransNetV2Shots`); without one,
    `/shots` answers 404 like any unknown path. `faces` is an optional face
    detector with `identity()` and `frames(path, times_ms, image_height)` (see
    `facedetect.ServedFaces`); without one, `/faces` answers 404 too."""

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):  # noqa: N802 (http.server API)
            if self.path == "/health":
                self._reply(200, {"status": "ok"})
            else:
                self._reply(404, {"error": "not found"})

        def do_POST(self):  # noqa: N802
            served = {"/recognize": True, "/shots": shots is not None, "/faces": faces is not None}
            if not served.get(self.path, False):
                self._reply(404, {"error": "not found"})
                return
            try:
                declared = int(self.headers.get("Content-Length", 0))
                if declared < 0:
                    raise ValueError("negative Content-Length")
                length = min(declared, MAX_REQUEST_BYTES)
                payload = json.loads(self.rfile.read(length) or b"{}")
                if self.path == "/faces":
                    media, times_ms, image_height = _faces_request(payload)
                else:
                    # TypeError covers a valid-JSON but non-object body (null,
                    # [], a number): payload["path"] would otherwise raise
                    # uncaught.
                    media = Path(payload["path"])
            except (ValueError, KeyError, TypeError):
                if self.path == "/faces":
                    self._reply(400, {"error": "body must be JSON with 'path', 'times_ms' and 'image_height'"})
                else:
                    self._reply(400, {"error": "body must be JSON with a 'path' field"})
                return
            if not media.is_file():
                self._reply(404, {"error": "media file not found"})
                return
            if self.path == "/shots":
                self._shots(media)
                return
            if self.path == "/faces":
                self._faces(media, times_ms, image_height)
                return
            try:
                annotations = pipeline.annotations_for(media)
            except Exception as exc:  # surface as 502, never a hung request
                # The body carries a STABLE code and no exception text: the
                # message can interpolate a request URL, a header or a local
                # path (CWE-209), and the caller (dir2mcp) deliberately does
                # not echo backend bodies anyway. The reason lives in this
                # process's journal, frames intact and message scrubbed, so a
                # failed run is diagnosable here and leaks nothing there (#945).
                log.error("recognize %s failed\n%s", media.name, scrubbed_traceback(exc))
                self._reply(502, {"error": "recognition failed", "code": "RECOGNITION_FAILED"})
                return
            skipped = pipeline.skipped
            if skipped:
                # A degraded request is a 200 with fewer cues. That is the right
                # wire contract (the schema is closed and the caller cannot act
                # on it), but it must not be a silent one on this side.
                log.warning("recognize %s: %d recognizer(s) skipped: %s",
                            media.name, len(skipped), "; ".join(skipped))
            doc = Document(media=media.name, annotations=annotations)
            self._reply(200, build_response(doc, pipeline.roster))

        def _shots(self, media: Path) -> None:
            """SPEC §8.10.3: the cut times of one video. A failure is a 502 with
            a stable code and no exception text, as for /recognize."""
            try:
                cuts = shots.cuts(str(media))
            except Exception as exc:
                log.error("shots %s failed\n%s", media.name, scrubbed_traceback(exc))
                self._reply(502, {"error": "shot detection failed", "code": "SHOTS_FAILED"})
                return
            self._reply(200, {"detector": shots.identity(), "cuts": cuts})

        def _faces(self, media: Path, times_ms: list[int], image_height: int) -> None:
            """SPEC §8.14.4: the faces on the keyframes of one video. Detection
            only: a box, a score and optional landmarks for each face. A failure
            is a 502 with a stable code and no exception text."""
            try:
                frames = faces.frames(str(media), times_ms, image_height)
                engine = faces.identity()
            except Exception as exc:
                log.error("faces %s failed\n%s", media.name, scrubbed_traceback(exc))
                self._reply(502, {"error": "face detection failed", "code": "FACES_FAILED"})
                return
            self._reply(200, {"engine": engine, "frames": frames})

        def _reply(self, status: int, payload: dict) -> None:
            body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, fmt, *args):  # quiet by default; dir2mcp logs its side
            pass

    return Handler


def serve(pipeline: Pipeline, host: str = "127.0.0.1", port: int = 8765, shots=None,
          faces=None) -> ThreadingHTTPServer:
    """Build the server (caller runs serve_forever; tests use ephemeral ports).
    With a `shots` detector the server also answers POST /shots, and with a
    `faces` detector also POST /faces."""
    return ThreadingHTTPServer((host, port), make_handler(pipeline, shots, faces))
