"""Every commit's author and committer must use a GitHub noreply address.

python3 tools/check_identity.py [ROOT] [--rev REV]   check the history reachable from REV (HEAD)
python3 tools/check_identity.py --current            author and committer git will use now (hook)
python3 tools/check_identity.py --email ADDRESS      check one address
Exit 0 clean, 1 offending commits/address. Offending addresses are not printed, only the commits.
"""

from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

_NOREPLY = re.compile(r"^(?:\d+\+)?[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?@users\.noreply\.github\.com$")
_GITHUB_SELF = "noreply@" + "github.com"  # commits made by GitHub itself (web merges)


def is_noreply(email: str) -> bool:
    e = email.strip()
    return e == _GITHUB_SELF or bool(_NOREPLY.match(e))


def bad_commits(root: Path, rev: str) -> list[str]:
    out = subprocess.run(
        ["git", "-C", str(root), "log", "--format=%H%x00%ae%x00%ce", rev],
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    bad: list[str] = []
    for line in out.splitlines():
        sha, author, committer = line.split("\0")
        if not (is_noreply(author) and is_noreply(committer)):
            bad.append(sha)
    return bad


_IDENT_EMAIL = re.compile(r"<([^>]*)>")


def current_emails(cwd: Path | None = None) -> list[str]:
    """The author and committer addresses git will actually record (config AND environment)."""
    out = []
    for var in ("GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"):
        ident = subprocess.run(
            ["git", "var", var], check=True, capture_output=True, text=True, cwd=cwd
        ).stdout
        m = _IDENT_EMAIL.search(ident)
        out.append(m.group(1) if m else "")
    return out


def main(argv: list[str]) -> int:
    if argv[:1] == ["--current"]:
        try:
            emails = current_emails()
        except (OSError, subprocess.CalledProcessError):
            print("identity: cannot determine the identity git will use", file=sys.stderr)
            return 1
        if all(is_noreply(e) for e in emails):
            return 0
        print("identity: author and committer must be GitHub noreply addresses", file=sys.stderr)
        return 1
    if argv[:1] == ["--email"]:
        email = argv[1] if len(argv) > 1 else ""
        if is_noreply(email):
            return 0
        print("identity: git user.email must be a GitHub noreply address", file=sys.stderr)
        return 1
    rev = "HEAD"
    if "--rev" in argv:
        i = argv.index("--rev")
        rev = argv[i + 1]
        argv = argv[:i] + argv[i + 2 :]
    root = Path(argv[0]) if argv else Path(".")
    bad = bad_commits(root, rev)
    for sha in bad:
        print(f"[IDENTITY] {sha}: author or committer is not a GitHub noreply address")
    if bad:
        return 1
    print("identity: all commits use GitHub noreply addresses")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
