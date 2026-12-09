"""Keyword scan with a list that never enters the repository.

The list lives outside the checkout; its path is given in VR_GATE_KEYWORDS_FILE. One keyword per
line, optionally ``category<TAB>keyword``; blank lines and lines starting with # are ignored.
Matching is case-insensitive, over every tracked file (content and path). Each keyword is also
matched in its encoded forms: percent-encoded UTF-8 (URLs), \\uXXXX and \\xXX escapes (JSON, Go,
JS, Python strings) and HTML numeric entities. All forms of one keyword count as one hit per line.

Output is ``file:line: category`` only. Neither the keyword nor the matching text is printed, so
the result can be pasted anywhere. Every path is printed with ALL keywords of the list masked.
``--staged`` reads the index (what is being committed) instead of the work tree.

Exit codes: 0 clean, 1 hits, 2 cannot run (no list, or the list sits inside the repository).
"""

from __future__ import annotations

import os
import re
import sys
from pathlib import Path
from urllib.parse import quote

sys.path.insert(0, str(Path(__file__).resolve().parent))

from gate import decode_for_scan, read_for_scan, staged_blobs, tracked_files  # noqa: E402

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


def encoded_forms(keyword: str) -> list[str]:
    """The keyword plus the encoded spellings it takes inside URLs, string literals and HTML."""
    forms = {keyword, quote(keyword, safe=""), quote(keyword, safe="-._~")}
    if any(ord(c) > 127 for c in keyword):
        def u_escape(c: str) -> str:  # BMP and surrogate pairs alike
            b = c.encode("utf-16-be")
            return "".join(f"\\u{int.from_bytes(b[i : i + 2], 'big'):04x}" for i in range(0, len(b), 2))

        forms.add("".join(c if ord(c) < 128 else u_escape(c) for c in keyword))
        forms.add("".join(u_escape(c) for c in keyword))
        forms.add("".join(c if ord(c) < 128 else "".join(f"\\x{b:02x}" for b in c.encode()) for c in keyword))
        forms.add("".join(c if ord(c) < 128 else f"&#{ord(c)};" for c in keyword))
        forms.add("".join(c if ord(c) < 128 else f"&#x{ord(c):x};" for c in keyword))
    return sorted(forms, key=len, reverse=True)


def keyword_pattern(keyword: str) -> re.Pattern[str]:
    return re.compile("|".join(re.escape(f) for f in encoded_forms(keyword)), re.IGNORECASE)


def mask_all(text: str, patterns: list[tuple[str, re.Pattern[str]]]) -> str:
    """``text`` with every keyword of the list replaced by ***."""
    for _cat, pat in patterns:
        text = pat.sub("***", text)
    return text


def main(argv: list[str]) -> int:
    staged = "--staged" in argv
    args = [a for a in argv if a != "--staged"]
    root = (Path(args[0]) if args else Path(".")).resolve()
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
    patterns = [(cat, keyword_pattern(kw)) for cat, kw in keywords]
    rels = tracked_files(root)
    blobs = staged_blobs(root, rels) if staged else {}
    hits = 0
    for rel in rels:
        # Every line printed for this file uses safe_rel: the path with ALL keywords masked.
        safe_rel = mask_all(rel, patterns)
        for cat, pat in patterns:
            if pat.search(rel):
                print(f"{safe_rel}: path: {cat}")
                hits += 1
        if staged:
            if rel not in blobs:
                continue
            text, _note, binary = decode_for_scan(blobs[rel])
        else:
            path = root / rel
            if not path.is_file():
                continue
            text, _note, binary = read_for_scan(path)
        if text is None:
            if binary:
                print(f"{safe_rel}: binary file not scanned by keyword: review by hand")
                hits += 1
            continue
        for no, line in enumerate(text.splitlines(), start=1):
            for cat, pat in patterns:
                if pat.search(line):
                    print(f"{safe_rel}:{no}: {cat}")
                    hits += 1
    print(f"keyword_scan: {hits} hit(s) over {len(keywords)} keyword(s)", file=sys.stderr)
    return 1 if hits else 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
