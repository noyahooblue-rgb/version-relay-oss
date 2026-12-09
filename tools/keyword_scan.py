"""Keyword scan with a list that never enters the repository.

The list lives outside the checkout; its path is given in VR_GATE_KEYWORDS_FILE. One keyword per
line, optionally ``category<TAB>keyword``; blank lines and lines starting with # are ignored.
Matching is case-insensitive, over every tracked file (content and path). Every line (and every
path segment) is matched as written AND after decoding: percent-encoding (also with + for a
space), \\uXXXX and \\xXX escapes, HTML entities. Decoding is repeated until nothing changes, so
nested and mixed encodings unfold. One keyword counts once per line, however it was spelled.

Output is ``file:line: category`` only. Neither the keyword nor the matching text is printed, so
the result can be pasted anywhere. Every path is printed with ALL keywords of the list masked.
``--staged`` reads the index (what is being committed) instead of the work tree.

Exit codes: 0 clean, 1 hits, 2 cannot run (no list, or the list sits inside the repository).
"""

from __future__ import annotations

import html
import os
import re
import sys
from pathlib import Path
from urllib.parse import unquote, unquote_plus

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


_U_RUN = re.compile(r"(?:\\u[0-9A-Fa-f]{4})+")
_X_RUN = re.compile(r"(?:\\x[0-9A-Fa-f]{2})+")
MAX_DECODE_ROUNDS = 6


def _decode_u(text: str) -> str:
    def one(m: re.Match[str]) -> str:
        units = [int(h, 16) for h in re.findall(r"[0-9A-Fa-f]{4}", m.group(0))]
        raw = b"".join(u.to_bytes(2, "big") for u in units)
        return raw.decode("utf-16-be", errors="replace")  # surrogate pairs join here

    return _U_RUN.sub(one, text)


def _decode_x(text: str) -> str:
    def one(m: re.Match[str]) -> str:
        raw = bytes(int(h, 16) for h in re.findall(r"[0-9A-Fa-f]{2}", m.group(0)))
        return raw.decode("utf-8", errors="replace")

    return _X_RUN.sub(one, text)


def _decode_once(text: str, plus: bool) -> str:
    text = html.unescape(text)
    text = _decode_u(text)
    text = _decode_x(text)
    return unquote_plus(text, errors="replace") if plus else unquote(text, errors="replace")


def decoded_variants(text: str) -> set[str]:
    """``text`` as written plus every stage of decoding it, until nothing changes."""
    out = {text}
    for plus in (False, True):
        cur = text
        for _ in range(MAX_DECODE_ROUNDS):
            nxt = _decode_once(cur, plus)
            if nxt == cur:
                break
            out.add(nxt)
            cur = nxt
    return out


def keyword_pattern(keyword: str) -> re.Pattern[str]:
    return re.compile(re.escape(keyword), re.IGNORECASE)


def matches(text: str, pat: re.Pattern[str]) -> bool:
    return any(pat.search(v) for v in decoded_variants(text))


def mask_all(text: str, patterns: list[tuple[str, re.Pattern[str]]]) -> str:
    """``text`` (a path) with every keyword of the list replaced by ***. A segment that still
    holds a keyword once decoded is replaced by *** as a whole."""
    segments = []
    for seg in text.split("/"):
        for _cat, pat in patterns:
            seg = pat.sub("***", seg)
        if any(matches(seg, pat) for _cat, pat in patterns):
            seg = "***"
        segments.append(seg)
    return "/".join(segments)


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
            if matches(rel, pat):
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
            variants = decoded_variants(line)
            for cat, pat in patterns:
                if any(pat.search(v) for v in variants):
                    print(f"{safe_rel}:{no}: {cat}")
                    hits += 1
    print(f"keyword_scan: {hits} hit(s) over {len(keywords)} keyword(s)", file=sys.stderr)
    return 1 if hits else 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
