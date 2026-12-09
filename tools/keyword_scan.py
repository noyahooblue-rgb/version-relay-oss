"""Keyword scan with a list that never enters the repository.

The list lives outside the checkout; its path is given in VR_GATE_KEYWORDS_FILE. One keyword per
line, optionally ``category<TAB>keyword``; blank lines and lines starting with # are ignored.
Matching is case-insensitive, over every tracked file (content and path).

Output is ``file:line: category`` only. Neither the keyword nor the matching text is printed, so
the result can be pasted anywhere. A hit in a file path is shown with the matching part masked.

Exit codes: 0 clean, 1 hits, 2 cannot run (no list, or the list sits inside the repository).
"""

from __future__ import annotations

import os
import re
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

from gate import read_for_scan, tracked_files  # noqa: E402

ENV = "VR_GATE_KEYWORDS_FILE"


def load_keywords(path: Path) -> list[tuple[str, str]]:
    out: list[tuple[str, str]] = []
    for raw in path.read_text(encoding="utf-8-sig").splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        category, sep, keyword = line.partition("\t")
        if not sep:
            category, keyword = "keyword", line
        keyword = keyword.strip().casefold()
        if keyword:
            out.append((category.strip() or "keyword", keyword))
    return out


def main(argv: list[str]) -> int:
    root = (Path(argv[0]) if argv else Path(".")).resolve()
    value = os.environ.get(ENV, "")
    if not value:
        print(f"keyword_scan: {ENV} is not set; refusing to report 'clean'", file=sys.stderr)
        return 2
    kw_path = Path(value).resolve()
    if kw_path == root or root in kw_path.parents:
        print("keyword_scan: the keyword list must live outside the repository", file=sys.stderr)
        return 2
    try:
        keywords = load_keywords(kw_path)
    except OSError as exc:
        print(f"keyword_scan: cannot read the keyword list ({exc.__class__.__name__})", file=sys.stderr)
        return 2
    if not keywords:
        print("keyword_scan: the keyword list is empty; refusing to report 'clean'", file=sys.stderr)
        return 2
    patterns = [(cat, re.compile(re.escape(kw), re.IGNORECASE)) for cat, kw in keywords]
    hits = 0
    for rel in tracked_files(root):
        for cat, pat in patterns:
            if pat.search(rel):
                print(f"{pat.sub('***', rel)}: path: {cat}")
                hits += 1
        path = root / rel
        if not path.is_file():
            continue
        text, _note, binary = read_for_scan(path)
        if text is None:
            if binary:
                print(f"{rel}: binary file not scanned by keyword: review by hand")
                hits += 1
            continue
        for no, line in enumerate(text.splitlines(), start=1):
            for cat, pat in patterns:
                if pat.search(line):
                    print(f"{rel}:{no}: {cat}")
                    hits += 1
    print(f"keyword_scan: {hits} hit(s) over {len(keywords)} keyword(s)", file=sys.stderr)
    return 1 if hits else 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
