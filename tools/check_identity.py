"""Commit identity check (GitHub noreply addresses only). Stub."""

from __future__ import annotations

import sys
from pathlib import Path


def is_noreply(email: str) -> bool:
    return True


def bad_commits(root: Path, rev: str) -> list[str]:
    return []


def main(argv: list[str]) -> int:
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
