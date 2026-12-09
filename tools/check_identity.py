"""Every commit's author and committer must use a GitHub noreply address.

python3 tools/check_identity.py [ROOT] [--rev REV]   check the history reachable from REV (HEAD)
python3 tools/check_identity.py [ROOT] --pr-merge SHA --pr-base SHA --pr-head SHA
                                                     the same, on a pull_request checkout
python3 tools/check_identity.py --current            author and committer git will use now (hook)
python3 tools/check_identity.py --email ADDRESS      check one address
Exit 0 clean, 1 offending commits/address. Offending addresses are not printed, only the commits.

Authors must be a person's noreply address (``[id+]login@users.noreply.github.com``). GitHub's own
address (``GitHub <noreply@github.com>``) is accepted only as a COMMITTER: GitHub commits web
merges with it, and it is nobody's personal address.

One exemption, for a pull_request checkout only: GitHub's synthetic test merge carries the PR
owner's account address as its author. It is not published by us (it lives under refs/pull and
only enters main if someone merges with GitHub's button). It is exempt from the author check
when BOTH hold: (1) its committer is exactly ``GitHub <noreply@github.com>``, and (2) it is the
PR's test merge: the commit given as --pr-merge (the event's github.sha), with exactly the two
parents --pr-base and --pr-head. Every other commit, a forged "GitHub" one included, is judged
as usual.
"""

from __future__ import annotations

import re
import subprocess
import sys
from pathlib import Path

_NOREPLY = re.compile(r"^(?:\d+\+)?[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?@users\.noreply\.github\.com$")
_GITHUB_NAME = "GitHub"
_GITHUB_SELF = "noreply@" + "github.com"  # commits made by GitHub itself (web merges)


def is_noreply(email: str) -> bool:
    """A person's GitHub noreply address."""
    return bool(_NOREPLY.match(email.strip()))


def committer_ok(email: str) -> bool:
    return is_noreply(email) or email.strip() == _GITHUB_SELF


def bad_commits(
    root: Path, rev: str, *, pr_merge: tuple[str, str, str] | None = None
) -> list[str]:
    """Offending commits reachable from `rev`. `pr_merge` = (merge, base, head) shas of a
    pull_request checkout: that one commit may carry the PR owner's address as its author."""
    out = subprocess.run(
        ["git", "-C", str(root), "log", "--format=%H%x00%ae%x00%cn%x00%ce%x00%P", rev],
        check=True,
        capture_output=True,
        text=True,
    ).stdout
    bad: list[str] = []
    for line in out.splitlines():
        sha, author, committer_name, committer, parents = line.split("\0")
        if not committer_ok(committer):
            bad.append(sha)
            continue
        if is_noreply(author):
            continue
        if pr_merge is not None and _is_github_test_merge(
            sha, committer_name, committer, parents.split(), pr_merge
        ):
            continue
        bad.append(sha)
    return bad


def _is_github_test_merge(
    sha: str, committer_name: str, committer: str, parents: list[str], pr: tuple[str, str, str]
) -> bool:
    merge, base, head = (s.strip().lower() for s in pr)
    by_github = committer_name == _GITHUB_NAME and committer.strip() == _GITHUB_SELF
    is_the_test_merge = sha.lower() == merge and [p.lower() for p in parents] == [base, head]
    return by_github and is_the_test_merge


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
    pr: dict[str, str] = {}
    for flag in ("--pr-merge", "--pr-base", "--pr-head"):
        if flag in argv:
            i = argv.index(flag)
            pr[flag] = argv[i + 1] if i + 1 < len(argv) else ""
            argv = argv[:i] + argv[i + 2 :]
    if pr and (len(pr) != 3 or not all(re.fullmatch(r"[0-9a-fA-F]{40}", v) for v in pr.values())):
        print("identity: --pr-merge, --pr-base and --pr-head need three full commit hashes",
              file=sys.stderr)
        return 1
    root = Path(argv[0]) if argv else Path(".")
    pr_merge = (pr["--pr-merge"], pr["--pr-base"], pr["--pr-head"]) if pr else None
    bad = bad_commits(root, rev, pr_merge=pr_merge)
    for sha in bad:
        print(f"[IDENTITY] {sha}: author or committer is not a GitHub noreply address")
    if bad:
        return 1
    print("identity: all commits use GitHub noreply addresses")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
