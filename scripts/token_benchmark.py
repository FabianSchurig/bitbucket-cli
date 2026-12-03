#!/usr/bin/env python3
"""Count exact tokens of the bb-mcp PR review session (optional benchmark).

The Go test TestTokenBudget_PRReviewSession checks budgets with a cheap
estimate (bytes / 3.5). This script reports exact tokenizer counts next to
that estimate, for comparison with LLM benchmarks. It is not run in CI.

    BB_TOKEN_BUDGET_DUMP=/tmp/bb-mcp-session \\
        go test -run TestTokenBudget_PRReviewSession -count=1 ./cmd/bb-mcp/
    pip install tiktoken   # optional; without it only the estimate is shown
    python3 scripts/token_benchmark.py /tmp/bb-mcp-session [--encoding o200k_base]
"""

from __future__ import annotations

import argparse
import math
import sys
from pathlib import Path


def estimate(data: bytes) -> int:
    """Mirror tokenbudget.EstimateTokens: bytes / 3.5, rounded up."""
    return math.ceil(len(data) / 3.5)


def load_encoder(name: str):
    try:
        import tiktoken
    except ImportError:
        return None
    return tiktoken.get_encoding(name)


def rows(dump_dir: Path, encoder) -> list[tuple[str, int, int, int | None]]:
    out = []
    for path in sorted(dump_dir.glob("*.txt")):
        data = path.read_bytes()
        exact = len(encoder.encode(data.decode("utf-8"))) if encoder else None
        step = path.stem.split("-", 1)[1] if "-" in path.stem else path.stem
        out.append((step, len(data), estimate(data), exact))
    return out


def render(table: list[tuple[str, int, int, int | None]], encoding: str | None) -> str:
    exact_header = encoding or "exact (tiktoken not installed)"
    lines = [f"{'step':<28} {'bytes':>9} {'estimate':>9} {exact_header:>12}"]
    totals = [0, 0, 0]
    for step, size, est, exact in table:
        totals[0] += size
        totals[1] += est
        totals[2] += exact or 0
        lines.append(f"{step:<28} {size:>9} {est:>9} {exact if exact is not None else '-':>12}")
    exact_total = totals[2] if encoding else "-"
    lines.append(f"{'session':<28} {totals[0]:>9} {totals[1]:>9} {exact_total:>12}")
    return "\n".join(lines)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("dump_dir", type=Path, help="directory written via BB_TOKEN_BUDGET_DUMP")
    parser.add_argument("--encoding", default="o200k_base", help="tiktoken encoding (default: o200k_base)")
    args = parser.parse_args(argv)
    if not args.dump_dir.is_dir():
        parser.error(f"{args.dump_dir} is not a directory")
    encoder = load_encoder(args.encoding)
    print(render(rows(args.dump_dir, encoder), args.encoding if encoder else None))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
