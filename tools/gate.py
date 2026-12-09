"""Publication gate for version-relay-oss. Stub: rules arrive with the fix."""

from __future__ import annotations

import sys
from dataclasses import dataclass
from pathlib import Path


@dataclass(frozen=True)
class Finding:
    rule: str
    path: str
    line: int
    detail: str


def scan_tree(root: Path) -> list[Finding]:
    return []


def main(argv: list[str]) -> int:
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
