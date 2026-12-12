"""Answer credit, evidence locations and fallbacks in the end-to-end benchmark."""

import contextlib
import io
import unittest
from unittest.mock import Mock

import run
import score


def question(i, kind="answerable"):
    return {"id": str(i), "kind": kind, "question": "Where?", "answers": ["Paris"],
            "gold_rel_path": "cities.md", "gold_line": 8}


def row(q, answer, **fields):
    return dict(id=q["id"], kind=q["kind"], answer=answer, citations=[],
                latency_ms=1, is_error=False, **fields)


class AnswerProvenanceTest(unittest.TestCase):
    def test_explicit_fallback_is_retrieval_only(self):
        questions = [question(1), question(2, "unanswerable_in_corpus")]
        response = {
            "answer": "Paris [cities.md:L7-L9]. No relevant context found.",
            "citations": [{"rel_path": "cities.md",
                           "span": {"kind": "lines", "start_line": 7, "end_line": 9}}],
            "answer_source": "retrieval_only",
            "answer_source_reason": "generator_unavailable",
        }
        client = Mock()
        client.call.return_value = {"structuredContent": response}
        with contextlib.redirect_stdout(io.StringIO()):
            rows = run.ask_all(client, questions, 2)
        self.assertEqual(rows[0]["answer_source"], "retrieval_only")
        self.assertEqual(rows[0]["answer_source_reason"], "generator_unavailable")
        report = score.score({"results": rows}, questions)
        for key in ("answer_contains_gold", "answer_contains_gold_and_cites_span",
                    "false_abstention_answerable", "abstention_unanswerable_all"):
            self.assertEqual(report[key], {"num": 0, "den": 1, "value": 0})
        self.assertEqual(report["answer_token_f1_mean"], 0)
        self.assertEqual(report["answer_gold_token_recall_mean"], 0)
        self.assertEqual(report["inline_citations"]["precision_span"]["den"], 0)
        self.assertEqual(report["returned_citations"]["supporting_rate_span"]["num"], 1)
        self.assertEqual(report["retrieval_only"]["value"], 1)
        self.assertEqual(report["retrieval_only_by_reason"]["generator_unavailable"]["num"], 2)
        self.assertIn("generator_unavailable", score.render_markdown(report, {}))

    def test_joint_metric_requires_both_on_the_same_answer(self):
        qs = [question(i) for i in range(6)]
        rows = [row(qs[0], "Paris [cities.md:L8]"),
                row(qs[1], "Paris [cities.md:L9-L10]"),
                row(qs[2], "Lyon [cities.md:L8]"),
                row(qs[3], "Paris [other/cities.md:L8]"),
                row(qs[4], "Paris\nSources: [cities.md:L8]"),
                row(qs[5], "Paris [cities.md:L8]")]
        rows[-1]["is_error"] = True
        report = score.score({"results": rows}, qs)
        self.assertEqual(report["answer_contains_gold"]["num"], 4)
        self.assertEqual(report["answer_contains_gold_and_cites_span"]["num"], 1)
        self.assertEqual(report["answer_contains_gold_and_cites_span"]["den"], 6)
        # Historical files did not record source. Their fallback rate is unknown.
        self.assertIsNone(report["retrieval_only"]["value"])
        self.assertIn("16.7% (1/6)", score.render_markdown(report, {}))

    def test_omitted_source_and_explicit_generation(self):
        qs = [question(i) for i in range(4)]
        rows = [row(qs[0], "Paris [cities.md:L8]", answer_source=None),
                row(qs[1], "Paris [cities.md:L8]", answer_source="generated"),
                row(qs[2], "Paris [cities.md:L8]", answer_source="retrieval_only",
                    answer_source_reason="generator_error"),
                row(qs[3], "Paris [cities.md:L8]", answer_source=None, faithfulness="unsupported")]
        report = score.score({"results": rows}, qs)
        self.assertEqual(report["answer_contains_gold_and_cites_span"]["value"], 0.5)
        self.assertEqual(report["false_abstention_answerable"]["value"], 0.25)
        self.assertEqual(report["retrieval_only_by_reason"]["generator_error"]["value"], 0.25)
        self.assertIsNone(score.score({"results": []}, [])["answer_contains_gold_and_cites_span"]["value"])

    def test_inconsistent_provenance_and_citation_text_get_no_answer_credit(self):
        qs = [question(i) for i in range(4)]
        qs[0]["gold_rel_path"] = "Paris history.md"
        rows = [row(qs[0], "[Paris history.md:L8]"),
                row(qs[1], "Lyon [cities.md:L8]\nSources: Paris"),
                row(qs[2], "Paris [cities.md:L8]", answer_source="generated",
                    answer_source_reason="generator_error"),
                row(qs[3], "Paris [cities.md:L8]", answer_source=None,
                    answer_source_reason="generator_unavailable")]
        report = score.score({"results": rows}, qs)
        self.assertEqual(report["answer_contains_gold"]["num"], 0)
        self.assertEqual(report["answer_contains_gold_and_cites_span"]["num"], 0)
        self.assertEqual(report["inline_citations"]["precision_span"]["den"], 2)
