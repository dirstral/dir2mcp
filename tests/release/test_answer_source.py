"""Exercise the release gate's two distinct expectations for SPEC §9.4.5."""

import unittest

from release_smoke import ask_verdict


class AnswerSourceTest(unittest.TestCase):
    def setUp(self):
        self.answer = {"answer": "The office is in Paris.", "citations": [{"chunk_id": 1}]}

    def test_default_requires_an_answer_from_a_generator(self):
        for reason in ("generator_not_configured", "generator_unavailable", "generator_error"):
            with self.subTest(reason=reason):
                ok, detail = ask_verdict(dict(self.answer, answer_source="retrieval_only",
                                              answer_source_reason=reason))
                self.assertFalse(ok, detail)
                self.assertIn(reason, detail)
        self.assertTrue(ask_verdict(self.answer)[0])
        self.assertTrue(ask_verdict(dict(self.answer, answer_source="generated"))[0])

    def test_incomplete_or_unknown_provenance_never_passes(self):
        for fields in ({"answer_source": "retrieval_only"}, {"answer_source": "other"},
                       {"answer_source_reason": "generator_error"},
                       {"answer_source": "generated", "answer_source_reason": "generator_error"}):
            with self.subTest(fields=fields):
                self.assertFalse(ask_verdict(dict(self.answer, **fields))[0])

    def test_intentional_no_generator_mode(self):
        excerpt = dict(self.answer, answer_source="retrieval_only",
                       answer_source_reason="generator_not_configured")
        self.assertTrue(ask_verdict(excerpt, expect_retrieval_only=True)[0])
        for bad in (self.answer, dict(excerpt, citations=[]), dict(excerpt, answer=" "),
                    dict(excerpt, evidence="insufficient"),
                    dict(excerpt, answer_source_reason="generator_unavailable"),
                    dict(excerpt, answer_source_reason="generator_error")):
            with self.subTest(result=bad):
                self.assertFalse(ask_verdict(bad, expect_retrieval_only=True)[0])
