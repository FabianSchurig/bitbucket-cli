import tempfile
import unittest
from pathlib import Path

import scripts.token_benchmark as token_benchmark


class FakeEncoder:
    def encode(self, text: str) -> list[str]:
        return text.split()


class TokenBenchmarkTests(unittest.TestCase):
    def test_estimate_matches_go_estimator(self):
        # Same cases as TestEstimateTokens in internal/tokenbudget.
        for size, want in {0: 0, 1: 1, 7: 2, 8: 3, 35: 10, 36: 11}.items():
            self.assertEqual(token_benchmark.estimate(b"x" * size), want, size)

    def test_rows_and_render(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "01-tools-list.txt").write_text("one two three")
            Path(tmp, "02-get_pull_request.txt").write_text("four five")
            table = token_benchmark.rows(Path(tmp), FakeEncoder())
            self.assertEqual(table, [("tools-list", 13, 4, 3), ("get_pull_request", 9, 3, 2)])
            out = token_benchmark.render(table, "fake")
            self.assertIn("session", out.splitlines()[-1])
            self.assertTrue(out.splitlines()[-1].endswith(" 5"))

    def test_render_without_tokenizer(self):
        out = token_benchmark.render([("patch", 7, 2, None)], None)
        self.assertIn("tiktoken not installed", out)
        self.assertTrue(out.splitlines()[-1].endswith("-"))


if __name__ == "__main__":
    unittest.main()
