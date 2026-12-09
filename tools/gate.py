"""Publication gate for version-relay-oss.

What it judges: every file tracked by git (``git ls-files``), i.e. exactly what would be
published. Outside a git checkout it walks the directory. No file, directory or line can be
exempted: there is no marker, no allowlist of paths, and the markers other tools use to suppress
findings are findings themselves. The gate's own source and its tests are scanned like anything
else, which is why the patterns below are assembled from pieces.

Findings print rule, file and line, never the matched text: CI logs of a public repository are
public.

Rules
  R2-IP     IPv4 literal outside 127.0.0.0/8, 0.0.0.0, the RFC 5737 documentation ranges, the
            RFC 2544 benchmarking range, 255.255.255.255 and 224.0.0.0/24; IPv6 unique-local
  R4-CRED   token and key shapes, private key headers, credentials inside URLs
  R4-EMAIL  addresses other than GitHub noreply and reserved example domains
  R9-CI     workflow and composite-action rules: no secrets in any spelling, no
            pull_request_target / workflow_run / self-hosted, explicit read-only permissions,
            actions pinned to a full commit, artifacts kept at most 7 days
  R-BIN     binary file (nothing in this repository needs one)
  R-ENC     text that is not UTF-8 (decoded anyway and judged by every rule)
  R-GATE    suppression markers or ignore files of scanning tools

Usage: python3 tools/gate.py [--staged] [ROOT]      exit 0 clean, 1 findings
       --staged judges the index (what is being committed) instead of the work tree
"""

from __future__ import annotations

import ipaddress
import re
import subprocess
import sys
from dataclasses import dataclass
from pathlib import Path

MAX_ARTIFACT_DAYS = 7


@dataclass(frozen=True)
class Finding:
    rule: str
    path: str
    line: int
    detail: str


# --- patterns (assembled so that this file does not match itself) -----------------------------

_IPV4 = re.compile(r"(?<![\d.])(\d{1,3}(?:\.\d{1,3}){3})(?!\.?\d)")
_IPV6_ULA = re.compile(r"(?<![0-9A-Za-z:])(f[cd][0-9a-f]{2}:[0-9a-f:]*:[0-9a-f:]*)", re.IGNORECASE)
# Loopback, unspecified, the RFC 5737 documentation ranges, the RFC 2544 benchmarking range
# (198.18.0.0/15: reserved for tests, never assigned to a real network; the only reserved range
# large enough for test fixtures that need /16 networks), the limited broadcast address and the
# local network control multicast block (both are protocol constants, not hosts).
_ALLOWED_V4 = tuple(
    ipaddress.ip_network(n)
    for n in (
        "127.0.0.0/8",
        "0.0.0.0/32",
        "192.0.2.0/24",
        "198.51.100.0/24",
        "203.0.113.0/24",
        "198.18.0.0/15",
        "255.255.255.255/32",
        "224.0.0.0/24",
    )
)

_CRED = re.compile(
    "|".join(
        [
            r"\bgh[pousr]" + r"_[A-Za-z0-9]{20,}",
            r"\bgithub" + r"_pat_[A-Za-z0-9_]{20,}",
            r"\bsk" + r"-[A-Za-z0-9_-]{20,}",
            r"\bAK" + r"IA[0-9A-Z]{16}\b",
            r"\bAK" + r"Cp[A-Za-z0-9]{20,}",
            r"\bxox" + r"[abprs]-[A-Za-z0-9-]{10,}",
            r"\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.",
            r"-----BEGIN [A-Z ]*" + r"PRIVATE KEY-----",
            r"\b[a-z][a-z0-9+.-]*://[^\s/:@'\"]+:[^\s/@'\"]+@",
        ]
    )
)

_EMAIL = re.compile(r"[A-Za-z0-9._%+-]+@([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+)")
_EMAIL_OK_DOMAINS = ("users.noreply." + "github.com",)
_EMAIL_OK_EXACT = ("noreply@" + "github.com",)
_EMAIL_OK_SUFFIXES = (".example", ".invalid", ".test", ".localhost")
_EMAIL_OK_EXAMPLE = ("example.com", "example.org", "example.net")

_MARKERS = re.compile(
    "|".join(
        [
            r"gitleaks" + r":allow",
            r"gate" + r":allow",
            r"gate" + r"-ignore",
            r"no" + r"gate\b",
            r"pragma" + r":\s*allow" + r"list\s+secret",
            r"detect-secrets" + r":\s*disable",
        ]
    ),
    re.IGNORECASE,
)
_IGNORE_FILES = (".gitleaks" + "ignore", ".secrets" + ".baseline", ".gate" + "ignore")

_WF_SECRETS_EXPR = re.compile(r"\$\{\{(?:(?!\}\}).)*?\bsecrets\b", re.IGNORECASE | re.DOTALL)
_WF_SECRETS_KEY = re.compile(r"^[ \t]*(?:-[ \t]*)?secrets[ \t]*:", re.IGNORECASE | re.MULTILINE)
_WF_FORBIDDEN = re.compile(
    r"\b(?:pull_request" + r"_target|workflow" + r"_run|self" + r"-hosted)\b", re.IGNORECASE
)
_WF_USES = re.compile(r"^[ \t]*(?:-[ \t]*)?uses[ \t]*:[ \t]*['\"]?([^'\"\s#]+)", re.MULTILINE)
_WF_PERMS_TOP = re.compile(r"^permissions[ \t]*:[ \t]*\n((?:[ \t]+.*\n?)+)", re.MULTILINE)
_WF_PERMS_ANY = re.compile(r"^[ \t]*permissions[ \t]*:(.*)$", re.MULTILINE)
_WF_WRITE = re.compile(r"^[ \t]+[a-z-]+[ \t]*:[ \t]*write\b", re.MULTILINE)
_WF_UPLOAD = re.compile(r"uses[ \t]*:[ \t]*['\"]?actions/upload-artifact@", re.IGNORECASE)
_WF_RETENTION = re.compile(r"retention-days[ \t]*:[ \t]*['\"]?(\d+)")
_SHA = re.compile(r"^[0-9a-f]{40}$")


# --- reading ----------------------------------------------------------------------------------


def _lf(text: str) -> str:
    """One line ending for every rule: a Windows (CRLF) or old Mac (CR) checkout scans the same."""
    return text.replace("\r\n", "\n").replace("\r", "\n")


def read_for_scan(path: Path) -> tuple[str | None, str | None, bool]:
    """(text, encoding note, is_binary) of a file in the work tree."""
    try:
        raw = path.read_bytes()
    except OSError as exc:
        return None, f"cannot read: {exc.__class__.__name__}", False
    return decode_for_scan(raw)


def decode_for_scan(raw: bytes) -> tuple[str | None, str | None, bool]:
    """(text, encoding note, is_binary). A file is never skipped silently."""
    text, note, binary = _decode(raw)
    return (_lf(text) if text is not None else None), note, binary


def _decode(raw: bytes) -> tuple[str | None, str | None, bool]:
    try:
        text = raw.decode("utf-8-sig")
    except UnicodeDecodeError:
        text = None
    if text is not None:
        if "\x00" in text:
            return None, None, True
        return text, None, False
    for bom, codec in (
        (b"\xff\xfe\x00\x00", "utf-32"),
        (b"\x00\x00\xfe\xff", "utf-32"),
        (b"\xff\xfe", "utf-16"),
        (b"\xfe\xff", "utf-16"),
    ):
        if raw.startswith(bom):
            try:
                return raw.decode(codec), f"{codec.upper()} text, not UTF-8", False
            except UnicodeDecodeError:
                break
    if b"\x00" in raw:
        return None, None, True
    try:
        return raw.decode("gb18030"), "not UTF-8 (decoded as GB18030)", False
    except UnicodeDecodeError:
        return None, None, True


def staged_blobs(root: Path, rels: list[str]) -> dict[str, bytes]:
    """The index (staged) content of ``rels``: what the next commit will contain."""
    if not rels:
        return {}
    proc = subprocess.run(
        ["git", "-C", str(root), "cat-file", "--batch"],
        input="".join(f":{rel}\n" for rel in rels).encode("utf-8", "surrogateescape"),
        check=True,
        capture_output=True,
    )
    out, pos, blobs = proc.stdout, 0, {}
    for rel in rels:
        end = out.index(b"\n", pos)
        header = out[pos:end].split()
        pos = end + 1
        if len(header) < 3 or header[1] != b"blob":
            continue  # a submodule or something that is not a file
        size = int(header[2])
        blobs[rel] = out[pos : pos + size]
        pos += size + 1
    return blobs


def tracked_files(root: Path) -> list[str]:
    """Files tracked by git under ``root``; a plain walk when ``root`` is not a checkout."""
    try:
        out = subprocess.run(
            ["git", "-C", str(root), "ls-files", "-z", "--cached"],
            check=True,
            capture_output=True,
        ).stdout
        return sorted(p for p in out.decode("utf-8", "surrogateescape").split("\0") if p)
    except (OSError, subprocess.CalledProcessError):
        return sorted(
            p.relative_to(root).as_posix()
            for p in root.rglob("*")
            if p.is_file() and ".git" not in p.relative_to(root).parts[:1]
        )


# --- rules ------------------------------------------------------------------------------------


def _line_of(text: str, pos: int) -> int:
    return text.count("\n", 0, pos) + 1


def _ip_findings(text: str, rel: str) -> list[Finding]:
    found: list[Finding] = []
    for m in _IPV4.finditer(text):
        try:
            addr = ipaddress.ip_address(m.group(1))
        except ValueError:
            continue  # an octet above 255: not an address
        if not any(addr in net for net in _ALLOWED_V4):
            found.append(Finding("R2-IP", rel, _line_of(text, m.start()), "IPv4 literal"))
    for m in _IPV6_ULA.finditer(text):
        try:
            addr6 = ipaddress.ip_address(m.group(1).rstrip(":"))
        except ValueError:
            continue
        if addr6 in ipaddress.ip_network("fc00::/7"):
            found.append(Finding("R2-IP", rel, _line_of(text, m.start()), "IPv6 unique-local"))
    return found


def _email_ok(addr: str, domain: str) -> bool:
    d = domain.lower()
    return (
        addr.lower() in _EMAIL_OK_EXACT
        or d in _EMAIL_OK_DOMAINS
        or d in _EMAIL_OK_EXAMPLE
        or any(d.endswith("." + e) for e in _EMAIL_OK_EXAMPLE)
        or d.endswith(_EMAIL_OK_SUFFIXES)
    )


def _workflow_findings(text: str, rel: str) -> list[Finding]:
    found: list[Finding] = []

    def add(pos: int, detail: str) -> None:
        found.append(Finding("R9-CI", rel, _line_of(text, pos), detail))

    for m in _WF_SECRETS_EXPR.finditer(text):
        add(m.start(), "secrets referenced")
    for m in _WF_SECRETS_KEY.finditer(text):
        add(m.start(), "secrets passed")
    for m in _WF_FORBIDDEN.finditer(text):
        add(m.start(), "forbidden trigger or runner")
    for m in _WF_USES.finditer(text):
        ref = m.group(1)
        if ref.startswith("./"):
            continue
        if ref.startswith("docker://"):
            if "@sha256:" not in ref:
                add(m.start(), "container not pinned by digest")
            continue
        _, _, version = ref.partition("@")
        if not _SHA.match(version):
            add(m.start(), "action not pinned to a full commit")
    is_composite = Path(rel).name.lower() in ("action.yml", "action.yaml")
    if not is_composite:
        top = _WF_PERMS_TOP.search(text)
        if top is None or not re.search(r"^[ \t]+contents[ \t]*:[ \t]*read\b", top.group(1), re.M):
            add(0, "top-level permissions must be set and grant contents: read")
    for m in _WF_PERMS_ANY.finditer(text):
        if "write" in m.group(1):
            add(m.start(), "write permission")
    for m in _WF_WRITE.finditer(text):
        add(m.start(), "write permission")
    for m in _WF_UPLOAD.finditer(text):
        block = text[m.end() : m.end() + 600]
        nxt = re.search(r"^[ \t]*-[ \t]", block, re.MULTILINE)
        block = block[: nxt.start()] if nxt else block
        days = _WF_RETENTION.search(block)
        if days is None or int(days.group(1)) > MAX_ARTIFACT_DAYS:
            add(m.start(), f"artifact retention must be set to at most {MAX_ARTIFACT_DAYS} days")
    return found


def _is_workflow(rel: str) -> bool:
    low = rel.lower()
    return low.startswith(".github/") and low.endswith((".yml", ".yaml"))


def scan_text(text: str, rel: str) -> list[Finding]:
    found = _ip_findings(text, rel)
    for m in _CRED.finditer(text):
        found.append(Finding("R4-CRED", rel, _line_of(text, m.start()), "credential shape"))
    for m in _EMAIL.finditer(text):
        if not _email_ok(m.group(0), m.group(1)):
            found.append(Finding("R4-EMAIL", rel, _line_of(text, m.start()), "e-mail address"))
    for m in _MARKERS.finditer(text):
        found.append(Finding("R-GATE", rel, _line_of(text, m.start()), "suppression marker"))
    if _is_workflow(rel):
        found.extend(_workflow_findings(text, rel))
    return found


def scan_tree(root: Path, *, staged: bool = False) -> list[Finding]:
    """Judge every tracked file. ``staged``: read the index instead of the work tree, i.e.
    exactly what the commit being made will contain (used by the pre-commit hook)."""
    root = root.resolve()
    found: list[Finding] = []
    rels = tracked_files(root)
    blobs = staged_blobs(root, rels) if staged else {}
    for rel in rels:
        path = root / rel
        if Path(rel).name in _IGNORE_FILES:
            found.append(Finding("R-GATE", rel, 0, "ignore file of a scanning tool"))
        if staged:
            if rel not in blobs:
                continue
            text, note, binary = decode_for_scan(blobs[rel])
        elif not path.is_file():
            continue  # deleted in the work tree but still in the index: the commit decides
        else:
            text, note, binary = read_for_scan(path)
        if binary:
            found.append(Finding("R-BIN", rel, 0, "binary file"))
            continue
        if note is not None:
            found.append(Finding("R-ENC", rel, 0, note))
        if text is not None:
            found.extend(scan_text(text, rel))
    return found


def main(argv: list[str]) -> int:
    staged = "--staged" in argv
    args = [a for a in argv if a != "--staged"]
    root = Path(args[0]) if args else Path(".")
    findings = scan_tree(root, staged=staged)
    for f in findings:
        print(f"[{f.rule}] {f.path}:{f.line}: {f.detail}")
    if findings:
        print(f"gate: {len(findings)} finding(s)", file=sys.stderr)
        return 1
    print("gate: clean")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
