"""The served face detector (SPEC §8.14, spec 0.109.0).

Stdlib-only: the /faces route and the row conversion are tested with a fake
detector and a fake decoder, so no OpenCV and no model are needed. The real
ffmpeg decode is tested when ffmpeg is on PATH. One test runs the real YuNet
model, only when DIRSTRAL_ANNOTATOR_TEST_FACE_DETECTOR points to its weights.
"""

import ast
import json
import os
import shutil
import struct
import subprocess
import threading
import urllib.error
import urllib.request
from pathlib import Path

import jsonschema
import pytest

import dirstral_annotator.facedetect as facedetect
from dirstral_annotator.facedetect import (
    MAX_FACES_PER_FRAME, ServedFaces, decode_bmp, face_from_row, frame_faces,
)
from dirstral_annotator.pipeline import Pipeline
from dirstral_annotator.roster import Roster
from dirstral_annotator.serve import serve

# The members that SPEC §8.14.4 defines, and no other.
TOP_KEYS = {"engine", "frames"}
ENGINE_KEYS = {"name", "version"}
FRAME_KEYS = {"t_ms", "width", "height", "faces"}
FACE_KEYS = {"box", "score"}
FACE_OPTIONAL_KEYS = {"landmarks"}


def _row(x, y, w, h, score, landmarks=None):
    """A detector row in the YuNet layout: box, five landmarks, score."""
    if landmarks is None:
        landmarks = [(x + w * 0.3, y + h * 0.4), (x + w * 0.7, y + h * 0.4), (x + w * 0.5, y + h * 0.6),
                     (x + w * 0.35, y + h * 0.8), (x + w * 0.65, y + h * 0.8)]
    flat = [v for point in landmarks for v in point]
    return [x, y, w, h, *flat, score]


class _FakeDetector:
    """Returns fixed rows for every frame. `extra` appends values to each row,
    as a detector that also returned an embedding would."""

    def __init__(self, rows, extra=0):
        self._rows = [list(r) + [0.123] * extra for r in rows]
        self.calls = []

    def identity(self):
        return {"name": "fake", "version": "1"}

    def detect(self, image, width, height):
        self.calls.append((image, width, height))
        return self._rows


def _fake_decoder(width=1280, height=720, end_ms=None, fail=False):
    def decode(path, t_ms, image_height):
        if fail:
            raise RuntimeError(f"ffmpeg crashed reading {path}")
        if end_ms is not None and t_ms >= end_ms:
            return None
        h = min(height, image_height)
        return (f"frame@{t_ms}", round(width * h / height), h)
    return decode


def _post(port, route, body):
    data = body if isinstance(body, bytes) else json.dumps(body).encode()
    req = urllib.request.Request(f"http://127.0.0.1:{port}{route}", data=data,
                                 headers={"Content-Type": "application/json"}, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=10) as resp:
            return resp.status, json.loads(resp.read())
    except urllib.error.HTTPError as err:
        return err.code, json.loads(err.read())


def _served(faces):
    server = serve(Pipeline(roster=Roster([]), games={}), host="127.0.0.1", port=0, faces=faces)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server


def _request(faces, body):
    server = _served(faces)
    try:
        return _post(server.server_address[1], "/faces", body)
    finally:
        server.shutdown()


def _spec_schema():
    root = Path(__file__).resolve().parents[2]
    path = root / "dirstral-spec" / "spec" / "faces" / "response.schema.json"
    return json.loads(path.read_text()) if path.is_file() else None


def _assert_contract_members_only(body):
    assert set(body) == TOP_KEYS
    assert set(body["engine"]) == ENGINE_KEYS
    for frame in body["frames"]:
        assert set(frame) == FRAME_KEYS
        for face in frame["faces"]:
            assert FACE_KEYS <= set(face) <= FACE_KEYS | FACE_OPTIONAL_KEYS


@pytest.fixture
def media(tmp_path):
    path = tmp_path / "clip.mp4"
    path.write_bytes(b"\x00")
    return path


def test_faces_route_answers_with_the_wire_shape(media):
    detector = _FakeDetector([_row(320, 90, 64, 80, 0.91)])
    faces = ServedFaces(detector, _fake_decoder())
    status, body = _request(faces, {"path": str(media), "times_ms": [2800, 9100], "image_height": 360})
    assert status == 200
    assert body["engine"] == {"name": "fake", "version": "1"}
    assert [f["t_ms"] for f in body["frames"]] == [2800, 9100]
    frame = body["frames"][0]
    # 1280x720 scaled to a height of 360 keeps the aspect ratio.
    assert (frame["width"], frame["height"]) == (640, 360)
    [face] = frame["faces"]
    assert face["score"] == 0.91
    # The box and the landmarks are fractions of the decoded 640x360 frame.
    assert face["box"] == [0.5, 0.25, 0.6, 0.4722]
    assert face["landmarks"][0] == [0.53, 0.3389]
    assert len(face["landmarks"]) == 5
    schema = _spec_schema()
    if schema is not None:
        jsonschema.validate(body, schema)


def test_response_holds_no_member_outside_the_contract(media):
    # A detector row with 128 extra values (the size of a face embedding)
    # adds nothing: only the box, the landmarks and the score are read.
    detector = _FakeDetector([_row(100, 100, 80, 90, 0.8), _row(400, 120, 60, 70, 0.7)], extra=128)
    faces = ServedFaces(detector, _fake_decoder())
    status, body = _request(faces, {"path": str(media), "times_ms": [0, 500, 1000], "image_height": 720})
    assert status == 200
    _assert_contract_members_only(body)
    text = json.dumps(body)
    for word in ("embedding", "identity", "cluster", "age", "gender", "emotion", "ethnicity", "0.123"):
        assert word not in text
    schema = _spec_schema()
    if schema is not None:
        jsonschema.validate(body, schema)


def test_never_scales_a_frame_up(media):
    detector = _FakeDetector([])
    faces = ServedFaces(detector, _fake_decoder(width=640, height=360))
    status, body = _request(faces, {"path": str(media), "times_ms": [0], "image_height": 720})
    assert status == 200
    assert body["frames"] == [{"t_ms": 0, "width": 640, "height": 360, "faces": []}]


def test_time_past_the_end_has_no_frame_and_repeats_are_read_once(media):
    detector = _FakeDetector([])
    faces = ServedFaces(detector, _fake_decoder(end_ms=5000))
    status, body = _request(faces, {"path": str(media), "times_ms": [1000, 1000, 9000], "image_height": 720})
    assert status == 200
    assert [f["t_ms"] for f in body["frames"]] == [1000]
    assert len(detector.calls) == 1


def test_empty_times_is_an_empty_answer(media):
    faces = ServedFaces(_FakeDetector([]), _fake_decoder())
    status, body = _request(faces, {"path": str(media), "times_ms": [], "image_height": 720})
    assert status == 200
    assert body == {"engine": {"name": "fake", "version": "1"}, "frames": []}


@pytest.mark.parametrize("body", [
    {"times_ms": [0], "image_height": 720},
    {"path": "x", "image_height": 720},
    {"path": "x", "times_ms": [0]},
    {"path": "x", "times_ms": "0", "image_height": 720},
    {"path": "x", "times_ms": [-1], "image_height": 720},
    {"path": "x", "times_ms": [1.5], "image_height": 720},
    {"path": "x", "times_ms": [True], "image_height": 720},
    {"path": "x", "times_ms": [0], "image_height": 0},
    {"path": "x", "times_ms": [0], "image_height": "720"},
    [],
    None,
])
def test_bad_request_is_a_400(body, media):
    if isinstance(body, dict) and body.get("path") == "x":
        body = {**body, "path": str(media)}
    status, answer = _request(ServedFaces(_FakeDetector([]), _fake_decoder()), body)
    assert status == 400
    assert answer["error"].startswith("body must be JSON")


def test_missing_media_is_a_404(tmp_path):
    faces = ServedFaces(_FakeDetector([]), _fake_decoder())
    status, _ = _request(faces, {"path": str(tmp_path / "gone.mp4"), "times_ms": [0], "image_height": 720})
    assert status == 404


def test_failure_is_a_502_without_exception_text(media):
    faces = ServedFaces(_FakeDetector([]), _fake_decoder(fail=True))
    status, body = _request(faces, {"path": str(media), "times_ms": [0], "image_height": 720})
    assert status == 502
    assert body == {"error": "face detection failed", "code": "FACES_FAILED"}
    assert str(media.parent) not in json.dumps(body)


def test_faces_route_is_404_without_a_detector(media):
    status, _ = _request(None, {"path": str(media), "times_ms": [0], "image_height": 720})
    assert status == 404


def test_box_is_clipped_to_the_frame():
    face = face_from_row(_row(-20, -10, 120, 100, 0.9), 1000, 500)
    assert face["box"] == [0.0, 0.0, 0.1, 0.18]
    # Two landmarks of this face lie outside the frame, so it has none.
    assert "landmarks" not in face_from_row(
        _row(-20, -10, 120, 100, 0.9, landmarks=[(-5, 10)] * 5), 1000, 500)


@pytest.mark.parametrize("row", [
    _row(10, 10, 0, 20, 0.9),               # no width
    _row(1100, 10, 50, 20, 0.9),            # wholly right of the frame
    _row(10, 10, 20, 20, float("nan")),     # score not finite
    [10, 10, 20, 20, 0.9],                  # too short a row
])
def test_bad_row_is_no_face(row):
    assert face_from_row(row, 1000, 500) is None


def test_score_is_clipped_and_faces_are_sorted_and_capped():
    rows = [_row(i, 10, 20, 20, 0.5 + (i % 7) / 100) for i in range(MAX_FACES_PER_FRAME + 10)]
    rows.append(_row(500, 10, 20, 20, 1.7))
    faces = frame_faces(rows, 1000, 500)
    assert len(faces) == MAX_FACES_PER_FRAME
    assert faces[0]["score"] == 1.0
    scores = [f["score"] for f in faces]
    assert scores == sorted(scores, reverse=True)


def test_module_imports_no_identity_code():
    # Detection only: the module never reaches the recognition code or an
    # identity model.
    tree = ast.parse(Path(facedetect.__file__).read_text())
    names = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            names.update(a.name for a in node.names)
        elif isinstance(node, ast.ImportFrom):
            names.add(("." * node.level) + (node.module or ""))
    assert not any("recognizers" in n or "insightface" in n or "roster" in n for n in names), names


def _bmp_size(data):
    width, height = struct.unpack_from("<ii", data, 18)
    return width, abs(height)


@pytest.fixture
def video(tmp_path):
    path = tmp_path / "two_seconds.mp4"
    subprocess.run(["ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi",
                    "-i", "testsrc=s=640x480:d=2:r=25", "-pix_fmt", "yuv420p", str(path)],
                   check=True)
    return path


@pytest.mark.skipif(shutil.which("ffmpeg") is None, reason="ffmpeg not on PATH")
def test_decode_bmp_scales_down_never_up_and_ends(video):
    assert _bmp_size(decode_bmp(str(video), 500, 240)) == (320, 240)
    assert _bmp_size(decode_bmp(str(video), 500, 720)) == (640, 480)
    assert decode_bmp(str(video), 9000, 720) is None


@pytest.mark.skipif(shutil.which("ffmpeg") is None, reason="ffmpeg not on PATH")
def test_decode_bmp_fails_loudly(tmp_path):
    bad = tmp_path / "not_a_video.mp4"
    bad.write_bytes(b"nope")
    with pytest.raises(RuntimeError, match="ffmpeg exited"):
        decode_bmp(str(bad), 0, 720)


MODEL_ENV = "DIRSTRAL_ANNOTATOR_TEST_FACE_DETECTOR"


@pytest.mark.skipif(not os.environ.get(MODEL_ENV), reason=f"{MODEL_ENV} not set")
@pytest.mark.skipif(shutil.which("ffmpeg") is None, reason="ffmpeg not on PATH")
def test_real_yunet_model_answers_the_contract(video):
    pytest.importorskip("cv2")
    from dirstral_annotator.facedetect import yunet_faces

    faces = yunet_faces(Path(os.environ[MODEL_ENV]))
    status, body = _request(faces, {"path": str(video), "times_ms": [500, 1500, 9000], "image_height": 240})
    assert status == 200
    assert body["engine"]["name"] == "yunet"
    assert [(f["t_ms"], f["width"], f["height"]) for f in body["frames"]] == [(500, 320, 240), (1500, 320, 240)]
    _assert_contract_members_only(body)
    schema = _spec_schema()
    if schema is not None:
        jsonschema.validate(body, schema)
