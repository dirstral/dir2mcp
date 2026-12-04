"""Command-line entrypoints.

    # Run the recognition backend dir2mcp connects to
    # (dir2mcp config: recognize.provider=serve, recognize.base_url=http://127.0.0.1:8765)
    dirstral-annotate serve --roster roster.json [--games games.json] \
        [--scorebug] [--jersey] [--faces bank/] [--news] [--ocr-lang rus] \
        [--fps 0.5] [--min-confidence 0.3] [--host 127.0.0.1] [--port 8765]

    # Scorebug pitch counts: more pitches found, some of them invented.
    # Opt-in, because it spends precision (see ScorebugRecognizer).
    dirstral-annotate serve --roster roster.json --scorebug --scorebug-pitch-counts

    # A news archive resolves no roster, so it needs none:
    dirstral-annotate serve --news --ocr-lang rus

    # News overlay cues pass a readability gate before they are emitted.
    # It is on by default. This turns it off and returns every cue:
    dirstral-annotate serve --news --news-min-chars 0 --news-min-agreement 0

    # Also answer POST /shots with TransNetV2 cut times (dir2mcp
    # media.shots.detector: serve). Needs the `shots` extra:
    dirstral-annotate serve --news --shots

    # Also answer POST /faces with YuNet face boxes, detection only (dir2mcp
    # media.faces.engine: serve). Needs the `face-detect` extra and the YuNet
    # ONNX weights (or set DIRSTRAL_ANNOTATOR_FACE_DETECTOR to their path):
    dirstral-annotate serve --news --shots --face-detector face_detection_yunet_2023mar.onnx

    # Phase-1 accuracy gate against Statcast ground truth
    dirstral-annotate eval game7.mp4 --roster roster.json \
        (--game-pk 745123 | --feed saved-gumbo.json) --anchor "EPOCH=VIDEO_S" \
        [--report report.md] [--debug]

The report always carries per-source diagnostics (cues emitted, cues surviving
fusion and the confidence floor, near-miss distances) so a recognizer that
contributes nothing to the pitcher-keyed metric can be told apart from one the
metric cannot read; `--debug` adds sample cues per source.

`games.json` binds media basenames to their play-by-play source and time
anchors: {"game7.mp4": {"game_pk": 745123, "anchors": ["1789265400.0=60.0"]}}.
Vision recognizers whose backends are missing are reported and skipped —
the cascade degrades, it doesn't abort.
"""

from __future__ import annotations

import argparse
import os
import sys
from pathlib import Path

from .eval import diagnose as diagnose_mod
from .eval import report as report_mod
from .eval import score as score_mod
from .pipeline import GameConfig, Pipeline, load_games
# Stdlib-only and measured at 58 ms: unlike the recognizers `Pipeline`
# defers, this module pulls in no model runtime.
from .recognizers.overlay import ReadCacheMismatch
from .roster import Roster
from .serve import serve


# The path of the YuNet weights, when --face-detector is not given.
FACE_DETECTOR_ENV = "DIRSTRAL_ANNOTATOR_FACE_DETECTOR"


def _face_detector(args):
    """The /faces backend, or None when no model path is given. A given model
    that does not load stops startup: the operator asked for the route."""
    if not getattr(args, "face_detector", None):
        return None
    from .facedetect import SCORE_THRESHOLD, yunet_faces  # cv2 is loaded only on request

    threshold = args.face_score_threshold
    if threshold is None:
        threshold = SCORE_THRESHOLD
    if not 0.0 <= threshold <= 1.0:
        raise SystemExit("--face-score-threshold must be in [0, 1]")
    try:
        return yunet_faces(args.face_detector, threshold)
    except RuntimeError as exc:
        raise SystemExit(str(exc)) from exc


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog="dirstral-annotate")
    sub = p.add_subparsers(dest="command", required=True)

    def vision_flags(c):
        c.add_argument("--scorebug", action="store_true", help="enable scorebug OCR")
        c.add_argument("--scorebug-pitch-counts", action="store_true",
                       help="also read a pitch from each +1 of the bug's pitch count "
                            "(more recall, less precision; needs --scorebug)")
        c.add_argument("--jersey", action="store_true", help="enable jersey-number OCR")
        c.add_argument("--faces", type=Path, help="roster image bank dir; enables face recognition")
        c.add_argument("--caption", action="store_true",
                       help="enable scene captioning with the #923 claim gate "
                            "(Qwen3-VL via the `caption` extra; needs a GPU)")
        c.add_argument("--caption-model", default=None, metavar="HF_ID",
                       help="vision-language model id (default: the one the 0.99 gate "
                            "was calibrated on; changing it invalidates the threshold)")
        c.add_argument("--caption-device", default="cuda:0", metavar="DEV",
                       help="torch device for captioning (default cuda:0; cpu only for tests)")
        c.add_argument("--caption-fps", type=float, default=None, metavar="F",
                       help="frame rate for captioning (default: --fps); captions cost "
                            "~10x a face embedding, so a lower rate is the cost lever")
        c.add_argument("--caption-prompt", default=None, metavar="TEXT",
                       help="what to ask the vision model about each frame. The default "
                            "is calibrated for a sports broadcast and describes any "
                            "archive in those terms; supply your own domain's wording "
                            "and treat the claim gate as uncalibrated")
        c.add_argument("--caption-prefix", default=None, metavar="TEXT",
                       help="marker prepended to each caption cue so a reader can tell "
                            "an auto description from a recorded fact (default names a "
                            "game feed); pass an empty string for no marker")
        c.add_argument("--caption-max-span", type=float, default=None, metavar="SEC",
                       help="longest span one caption cue may cover (default 120s). "
                            "Uniform footage describes alike for hours, and without a "
                            "ceiling a whole recording collapses into one cue that "
                            "cites everything; pass 0 for no ceiling")
        c.add_argument("--caption-keep-uninformative", action="store_true",
                       help="keep scene cues whose caption describes nothing citable "
                            "(a black, blank or unreadable frame); they are dropped by "
                            "default because they are indexed on their text and compete "
                            "with real moments in retrieval")
        c.add_argument("--news", action="store_true",
                       help="enable news overlay text (headline banner + ticker); needs no roster")
        c.add_argument("--news-min-chars", type=int, metavar="N",
                       help="drop news overlay cues shorter than N characters "
                            "(default 20; 0 disables this half of the gate)")
        c.add_argument("--news-min-agreement", type=float, metavar="F",
                       help="drop news overlay cues read with less agreement than F "
                            "(default 0.6; 0 disables this half of the gate)")
        c.add_argument("--ocr-lang", help="OCR language for the overlay readers (e.g. rus)")
        c.add_argument("--fps", type=float, default=0.5, help="frame sampling rate (default 0.5)")
        c.add_argument("--min-confidence", type=float, default=0.0)

    s = sub.add_parser("serve", help="run the recognition backend for dir2mcp")
    s.add_argument("--roster", type=Path,
                   help="entity vocabulary; required unless the only recognizer is --news")
    s.add_argument("--games", type=Path, help="games.json: media basename -> play-by-play binding")
    s.add_argument("--host", default="127.0.0.1")
    s.add_argument("--port", type=int, default=8765)
    s.add_argument("--shots", action="store_true",
                   help="also answer POST /shots with TransNetV2 cut times (SPEC 8.10.3); needs the shots extra")
    s.add_argument("--shots-device", default=None, metavar="DEV",
                   help="torch device for --shots (default: cuda when available, else cpu)")
    s.add_argument("--face-detector", type=Path, metavar="ONNX",
                   default=os.environ.get(FACE_DETECTOR_ENV) or None,
                   help="YuNet ONNX weights; also answer POST /faces with face boxes, detection "
                        f"only (SPEC 8.14); needs the face-detect extra (default: ${FACE_DETECTOR_ENV})")
    s.add_argument("--face-score-threshold", type=float, default=None, metavar="F",
                   help="YuNet drops a face below this score (default 0.5); keep it at or below "
                        "dir2mcp's media.faces.min_score")
    vision_flags(s)

    e = sub.add_parser("eval", help="score recognition against Statcast ground truth")
    e.add_argument("media", type=Path)
    e.add_argument("--roster", type=Path, required=True)
    e.add_argument("--game-pk", type=int)
    e.add_argument("--feed", type=Path, help="saved GUMBO JSON (skips the network fetch)")
    e.add_argument("--anchor", action="append", default=[], metavar="EPOCH=VIDEO_S", required=True)
    e.add_argument("--report", type=Path, help="write markdown report here")
    e.add_argument(
        "--vision-only",
        action="store_true",
        help="score the vision cascade alone: the feed supplies ground truth but "
             "does NOT run as a recognizer",
    )
    e.add_argument(
        "--debug",
        action="store_true",
        help="add per-source sample cues to the report's diagnostics",
    )
    e.add_argument(
        "--ocr-cache",
        type=Path,
        metavar="DIR",
        help="record the scorebug and news OCR here, and replay it on a later "
             "run instead of reading the video again. OCR dominates the pass, "
             "so this makes a change to a rule above it (name matching, the "
             "pitch-count rule, fusion, scoring) measurable in seconds. A log "
             "recorded by a different reader is refused; delete it to re-record",
    )
    e.add_argument(
        "--dump-cues",
        type=Path,
        metavar="PATH",
        help="write the pre-fusion cues here, so a later run can replay them "
             "with --cues instead of re-reading the video",
    )
    e.add_argument(
        "--cues",
        type=Path,
        metavar="PATH",
        help="replay cues recorded by --dump-cues instead of running the "
             "cascade. Fusion, --min-confidence and scoring still run; a "
             "change to a recognizer does NOT, so it needs a fresh pass. "
             "A cache recorded under different cascade settings is refused",
    )
    vision_flags(e)
    return p


def _needs_roster(args) -> bool:
    """Whether any enabled recognizer resolves names against a roster.

    `eval` always does: it scores against a feed whose identities are roster
    ids, so a run without one would report zero recall and look like a
    recognition failure rather than a missing argument.
    """
    if args.command != "serve":
        return True
    return bool(args.scorebug or args.jersey or args.faces or args.games)


def _caption_backend(args):
    """Load the captioner, the prober, the settings they were built from, and
    any skip notes the load produced.

    Returns empty values when --caption is not set. An unavailable backend
    returns the same, plus a skip note: the caller must be able to tell "no
    captioning was asked for" from "captioning was asked for and is missing".

    Loading happens once, at startup, where the operator can see a failure.
    An unavailable backend (extra not installed, no CUDA device for the torch
    wheel) is reported and the server comes up WITHOUT captioning, the same
    degrade-with-reason contract every other heavy recognizer follows: a
    systemd-managed serve must not crash-loop because one optional recognizer
    cannot load, but it must also never pretend the capability is there.
    """
    if not getattr(args, "caption", False):
        return None, None, {}, ()
    from .recognizers.base import RecognizerUnavailable
    from .recognizers import qwen_vl

    kwargs = {"device": args.caption_device}
    if args.caption_model:
        kwargs["model_name"] = args.caption_model
    if getattr(args, "caption_prompt", None):
        kwargs["caption_prompt"] = args.caption_prompt
    try:
        caption_fn, probe_fn = qwen_vl.load_backend(**kwargs)
    except RecognizerUnavailable as exc:
        print(f"warning: --caption requested but unavailable, serving without it: {exc}",
              file=sys.stderr)
        # Returned, not just printed. A caption backend that fails HERE leaves
        # the pipeline with no caption recognizer to register and therefore no
        # skip to report, so an eval run would record a cue file as a complete
        # cascade with the requested caption cues missing from it.
        return None, None, {}, (f"caption: {exc}",)
    # Returned alongside the backends, not derived later: a loaded callable
    # cannot be fingerprinted, and the eval cue cache has to notice that
    # --caption-model or --caption-prompt changed. Only the builder knows.
    return caption_fn, probe_fn, dict(kwargs), ()


def _pipeline(args, roster: Roster, games) -> Pipeline:
    caption_fn, probe_fn, caption_config, startup_skips = _caption_backend(args)
    return Pipeline(
        startup_skips=startup_skips,
        roster=roster,
        games=games,
        caption_fn=caption_fn,
        probe_fn=probe_fn,
        caption_config=caption_config,
        # `is not None`, not truthiness: an explicit --caption-fps 0 must reach
        # the recognizer, which rejects it with a reason, rather than be read
        # as "unset" and silently sample at --fps.
        caption_fps=(args.caption_fps if getattr(args, "caption_fps", None) is not None else args.fps),
        # `is not None` again: --caption-prefix "" is a request for no marker,
        # not an absent flag.
        caption_prefix=(args.caption_prefix
                        if getattr(args, "caption_prefix", None) is not None else None),
        # `is not None` a third time, and here it carries the OFF switch:
        # --caption-max-span 0 asks for no ceiling and must not read as unset.
        caption_max_span=(args.caption_max_span
                          if getattr(args, "caption_max_span", None) is not None else None),
        # The flag is the OPT-OUT, so only its presence says anything: absent
        # leaves the recognizer's default rather than asserting True.
        caption_drop_uninformative=(False if getattr(args, "caption_keep_uninformative", False) else None),
        scorebug=args.scorebug,
        scorebug_pitch_counts=args.scorebug_pitch_counts,
        jersey=args.jersey,
        news=args.news,
        news_min_chars=args.news_min_chars,
        news_min_agreement=args.news_min_agreement,
        ocr_lang=args.ocr_lang,
        faces_bank=args.faces,
        fps=args.fps,
        read_cache=getattr(args, "ocr_cache", None),
        min_confidence=args.min_confidence,
    )


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    # A news archive has no roster, and inventing an empty one for the
    # recognizers that DO read one would silently resolve nobody rather than
    # say why. So the roster is optional exactly when nothing needs it.
    if args.roster is None:
        if _needs_roster(args):
            raise SystemExit(
                "--roster is required for --scorebug, --jersey, --faces and "
                "play-by-play; only --news reads no roster"
            )
        roster = Roster([])
    else:
        roster = Roster.load(args.roster)

    if args.command == "serve":
        games = load_games(args.games) if args.games else {}
        shots = None
        if args.shots:
            from .shots import TransNetV2Shots  # torch is loaded only on request

            shots = TransNetV2Shots(device=args.shots_device)  # fails loudly without the extra
        faces = _face_detector(args)
        server = serve(_pipeline(args, roster, games), host=args.host, port=args.port, shots=shots,
                       faces=faces)
        print(f"recognition backend listening on http://{args.host}:{server.server_address[1]} "
              f"({len(games)} game binding(s))")
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            server.shutdown()
        return 0

    # eval
    if not (args.game_pk or args.feed):
        raise SystemExit("eval needs --game-pk or --feed for ground truth")
    game = GameConfig.parse({
        "game_pk": args.game_pk,
        "feed": str(args.feed) if args.feed else None,
        "anchors": args.anchor,
    })
    if not game.anchors:
        raise SystemExit("eval needs at least one --anchor to place labels on the video timeline")
    alignment = game.alignment()
    if alignment.drifty:
        print(
            f"warning: anchors disagree by {alignment.spread_s:.1f}s — "
            "timeline may be spliced; results near splices will be off",
            file=sys.stderr,
        )

    # `--vision-only` is the feed-free measurement (#741 milestone 1). The feed
    # still supplies ground truth, which is what a label set IS, but it is kept
    # out of the pipeline so play-by-play does not run as a recognizer.
    #
    # Without this the headline is mostly a measurement of wall-clock alignment:
    # play-by-play emits a `pitch` cue per feed event, the scorer reads `pitch`
    # annotations, and the feed is therefore scored against itself. That is the
    # right number for a corpus that HAS a feed and a misleading one for the
    # archives this milestone targets.
    bindings = {} if args.vision_only else {args.media.name: game}
    pipeline = _pipeline(args, roster, bindings)
    if args.vision_only:
        print("vision-only: play-by-play supplies ground truth only, not cues",
              file=sys.stderr)
    # Keep the pre-fusion cues: they are what makes an empty source row
    # explainable (ineligible / floored / weak) instead of just empty.
    #
    # `--cues` replays a recorded cascade. The expensive pass then runs once
    # and every later question about fusion, the confidence floor or scoring
    # is answered in seconds (#741).
    try:
        cues, annotations = diagnose_mod.run_pipeline(
            pipeline, args.media, cues_in=args.cues, cues_out=args.dump_cues,
        )
    except (diagnose_mod.CueCacheMismatch, diagnose_mod.IncompleteCascade,
            ReadCacheMismatch) as exc:
        # A stale cache is a configuration error, not a crash, and it must be
        # loud: replaying one silently would report a scorecard for a
        # configuration that never ran. Same for recording one from a cascade
        # that did not fully run.
        raise SystemExit(str(exc)) from exc
    if args.cues:
        print(f"replayed {len(cues)} cue(s) from {args.cues}: the cascade did not run",
              file=sys.stderr)
    if args.dump_cues:
        print(f"wrote {len(cues)} cue(s) to {args.dump_cues}", file=sys.stderr)
    for msg in pipeline.skipped:
        print(f"skipped: {msg}", file=sys.stderr)

    events = game.events()
    card = score_mod.score(annotations, events, alignment, roster)
    diagnostics = diagnose_mod.diagnose(
        cues, annotations, events, alignment, roster, card,
        min_confidence=args.min_confidence,
    )
    text = report_mod.render(
        card, alignment, roster, title=args.media.name,
        diagnostics=diagnostics, debug=args.debug,
    )
    if args.report:
        args.report.write_text(text, encoding="utf-8")
        print(f"wrote {args.report}")
    else:
        print(text)
    recall = card.overall.recall
    precision = card.overall.precision
    ok = recall is not None and recall >= 0.90 and precision is not None and precision >= 0.95
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
