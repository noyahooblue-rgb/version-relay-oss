"""Keyword scan with a keyword list kept outside the repository. Stub."""

from __future__ import annotations

import sys
from pathlib import Path


def load_keywords(path: Path) -> list[tuple[str, str]]:
    return []


def main(argv: list[str]) -> int:
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
