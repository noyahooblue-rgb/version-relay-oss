"""Adversarial tests for tools/gate.py, tools/keyword_scan.py and tools/check_identity.py.

Every sample that would trip the gate is assembled at run time, so this file itself stays clean
under the gate it tests. There is no exemption mechanism to rely on.

Run: python3 -m unittest discover -s tools/tests -v
"""

from __future__ import annotations

import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

TOOLS = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(TOOLS))

import check_identity  # noqa: E402
import gate  # noqa: E402
import keyword_scan  # noqa: E402

DOT = "."
PRIV_IP = DOT.join(["10", "20", "30", "40"])
PUB_IP = DOT.join(["22", "10", "30", "5"])
DOC_IP = DOT.join(["192", "0", "2", "10"])
SECRETS = "sec" + "rets"
PRT = "pull_request" + "_target"
SELF_HOSTED = "self" + "-hosted"
MARK_GITLEAKS = "gitleaks" + ":allow"
MARK_OLD = "gate" + ":allow-rule-def"
PAT = "ghp" + "_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
AKCP = "AK" + "Cp" + "Zx9Yw8Vu7Ts6Rq5Po4Nm3Lk2Jh1"
PRIVKEY = "-----BEGIN " + "RSA PRIVATE KEY-----"
SHA = "34e114876b0b11c390a56381ad16ebd13914f8d5"


def good_workflow(body: str = "") -> str:
    return (
        "name: ci\n"
        "on: [push, pull_request]\n"
        "permissions:\n"
        "  contents: read\n"
        "jobs:\n"
        "  a:\n"
        "    runs-on: ubuntu-latest\n"
        "    steps:\n"
        f"      - uses: actions/checkout@{SHA}\n"
        "      - run: echo ok\n" + body
    )


class TreeCase(unittest.TestCase):
    """A throwaway git repository; the gate judges what is tracked (what would be published)."""

    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self._git("init", "-q")

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _git(self, *args: str) -> None:
        subprocess.run(["git", "-C", str(self.root), *args], check=True, capture_output=True)

    def put(self, rel: str, data: str | bytes, *, track: bool = True) -> None:
        p = self.root / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(data, bytes):
            p.write_bytes(data)
        else:
            p.write_text(data, encoding="utf-8")
        if track:
            self._git("add", "-f", rel)

    def rules(self) -> set[str]:
        return {f.rule for f in gate.scan_tree(self.root)}

    def findings(self) -> list[gate.Finding]:
        return gate.scan_tree(self.root)


class IpRules(TreeCase):
    def test_private_and_public_addresses_are_findings(self) -> None:
        self.put("a.go", f'var a = "{PRIV_IP}"\n')
        self.put("b.md", f"see {PUB_IP} for details\n")
        found = self.findings()
        self.assertEqual(sorted((f.rule, f.path) for f in found), [("R2-IP", "a.go"), ("R2-IP", "b.md")])

    def test_documentation_loopback_and_unspecified_are_allowed(self) -> None:
        loop = DOT.join(["127", "0", "0", "1"])
        any_ = DOT.join(["0", "0", "0", "0"])
        self.put("a.go", f'"{DOC_IP}" "{loop}" "{any_}"\n')
        self.assertEqual(self.rules(), set())

    def test_benchmarking_range_and_protocol_constants_are_allowed(self) -> None:
        bench = [DOT.join(["198", "18", "0", "0"]) + "/15", DOT.join(["198", "19", "7", "9"])]
        consts = [DOT.join(["255"] * 4), DOT.join(["224", "0", "0", "1"])]
        self.put("a.go", " ".join(bench + consts) + "\n")
        self.assertEqual(self.rules(), set())
        outside = [DOT.join(["198", "20", "0", "1"]), DOT.join(["224", "0", "1", "1"])]
        self.put("b.go", " ".join(outside) + "\n")
        self.assertEqual(len([f for f in self.findings() if f.rule == "R2-IP"]), 2)

    def test_no_hiding_places(self) -> None:
        for i, text in enumerate(
            [
                f"v{PRIV_IP}",  # looks like a version
                f"version {PRIV_IP}",
                f"{PRIV_IP}.",  # end of a sentence
                f"::ffff:{PRIV_IP}",  # IPv4-mapped IPv6
                f"{PRIV_IP}/16",  # a range
                f"// comment {PRIV_IP}",
                f"x{PRIV_IP}y",
            ]
        ):
            self.put(f"f{i}.go", text + "\n")
        self.assertEqual(len([f for f in self.findings() if f.rule == "R2-IP"]), 7)

    def test_a_unique_local_ipv6_address_is_a_finding(self) -> None:
        self.put("a.go", '"fd12' + ':3456:789a::1"\n')
        self.assertIn("R2-IP", self.rules())

    def test_findings_never_echo_the_matched_value(self) -> None:
        self.put("a.go", f'"{PRIV_IP}" "{PAT}"\n')
        out = subprocess.run(
            [sys.executable, str(TOOLS / "gate.py"), str(self.root)],
            capture_output=True,
            text=True,
        )
        self.assertEqual(out.returncode, 1)
        self.assertNotIn(PRIV_IP, out.stdout + out.stderr)
        self.assertNotIn(PAT, out.stdout + out.stderr)
        self.assertIn("a.go:1", out.stdout + out.stderr)


class CredentialRules(TreeCase):
    def test_tokens_and_keys(self) -> None:
        self.put("a.go", f'k := "{PAT}"\n')
        self.put("b.go", f'k := "{AKCP}"\n')
        self.put("c.pem.txt", PRIVKEY + "\n")
        self.put("d.sh", "curl https://" + "u" + ":" + "pw12345" + "@example.com/x\n")
        self.assertEqual({f.path for f in self.findings() if f.rule == "R4-CRED"}, {"a.go", "b.go", "c.pem.txt", "d.sh"})

    def test_email_addresses_other_than_noreply_and_examples(self) -> None:
        real = "someone" + "@" + "corp-mail" + ".cn"
        self.put("a.md", f"contact {real}\n")
        self.put(
            "b.md",
            "1+x@users.noreply.github.com noreply@github.com a@example.com b@demo.invalid c@x.test\n",
        )
        self.assertEqual({f.path for f in self.findings() if f.rule == "R4-EMAIL"}, {"a.md"})


class ExemptionMarkers(TreeCase):
    def test_suppression_markers_of_any_tool_are_findings_and_do_not_suppress(self) -> None:
        self.put("a.go", f'k := "{PAT}" // {MARK_GITLEAKS}\n')
        self.put("b.go", f'x := "{PRIV_IP}" // {MARK_OLD}\n')
        found = self.findings()
        self.assertTrue({"R-GATE", "R4-CRED", "R2-IP"} <= {f.rule for f in found})

    def test_an_ignore_file_for_gitleaks_is_a_finding(self) -> None:
        self.put(".gitleaksignore", "abc\n")
        self.assertIn("R-GATE", self.rules())

    def test_the_gate_scans_itself_and_its_tests(self) -> None:
        self.put("tools/gate.py", f'X = "{PRIV_IP}"\n')
        self.put("tools/tests/test_gate.py", f'X = "{PRIV_IP}"\n')
        self.assertEqual(len([f for f in self.findings() if f.rule == "R2-IP"]), 2)

    def test_no_directory_is_exempt(self) -> None:
        for rel in ("build/a.go", "dist/a.go", "vendor/a.go", "node_modules/a.js", "testdata/a.txt"):
            self.put(rel, f'"{PRIV_IP}"\n')
        self.assertEqual(len([f for f in self.findings() if f.rule == "R2-IP"]), 5)

    def test_untracked_files_are_not_published_and_not_judged(self) -> None:
        self.put("local.yaml", f'"{PRIV_IP}"\n', track=False)
        self.assertEqual(self.rules(), set())


class EncodingAndBinary(TreeCase):
    def test_gbk_text_is_scanned_and_reported(self) -> None:
        self.put("a.go", f"// 说明\nvar a = \"{PRIV_IP}\"\n".encode("gb18030"))
        self.assertTrue({"R-ENC", "R2-IP"} <= self.rules())

    def test_utf16_workflow_is_scanned_and_reported(self) -> None:
        text = good_workflow().replace("ubuntu-latest", SELF_HOSTED)
        self.put(".github/workflows/x.yml", text.encode("utf-16"))
        self.assertTrue({"R-ENC", "R9-CI"} <= self.rules())

    def test_binary_files_are_findings(self) -> None:
        self.put("evidence/shot.png", b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
        self.put("blob.bin", b"\xff\xfe\xfd\x00\x01")
        self.assertEqual({f.path for f in self.findings() if f.rule == "R-BIN"}, {"evidence/shot.png", "blob.bin"})

    def test_plain_utf8_with_bom_is_fine(self) -> None:
        self.put("a.md", "说明\n".encode("utf-8-sig"))
        self.assertEqual(self.rules(), set())


class WorkflowRules(TreeCase):
    def _wf(self, text: str) -> set[str]:
        self.put(".github/workflows/w.yml", text)
        return {f.detail for f in self.findings() if f.rule == "R9-CI"}

    def test_a_hardened_workflow_is_clean(self) -> None:
        self.put(".github/workflows/w.yml", good_workflow())
        self.assertEqual(self.rules(), set())

    def test_secrets_in_any_spelling(self) -> None:
        for i, expr in enumerate(
            [
                "${{ " + SECRETS + ".X }}",
                "${{" + SECRETS.upper() + "['X']}}",
                "${{ toJSON(" + SECRETS + ") }}",
                "${{ format('{0}',\n  " + SECRETS + ".X) }}",
                "# ${{ " + SECRETS + ".X }}",
            ]
        ):
            self.put(f".github/workflows/w{i}.yml", good_workflow(f"      - run: echo {expr}\n"))
        self.put(".github/workflows/k.yml", good_workflow(f"    {SECRETS}: inherit\n"))
        self.assertEqual(len([f for f in self.findings() if f.rule == "R9-CI"]), 6)

    def test_fork_exposed_triggers_and_runners(self) -> None:
        self.assertTrue(self._wf(good_workflow().replace("[push, pull_request]", f"[{PRT}]")))
        self.put(".github/workflows/w.yml", good_workflow().replace("ubuntu-latest", SELF_HOSTED))
        self.assertIn("R9-CI", self.rules())
        self.put(".github/workflows/w.yml", good_workflow().replace("[push, pull_request]", "[workflow_run]"))
        self.assertIn("R9-CI", self.rules())

    def test_permissions_must_be_read_only_and_explicit(self) -> None:
        self.assertTrue(self._wf(good_workflow().replace("permissions:\n  contents: read\n", "")))
        self.assertTrue(self._wf(good_workflow().replace("contents: read", "contents: write")))
        self.assertTrue(self._wf(good_workflow() + "    permissions: write-all\n"))

    def test_actions_must_be_pinned_to_a_commit(self) -> None:
        self.assertTrue(self._wf(good_workflow().replace(f"@{SHA}", "@v4")))
        self.assertTrue(self._wf(good_workflow().replace(f"@{SHA}", "@main")))
        self.assertTrue(self._wf(good_workflow("      - uses: docker://alpine:3\n")))
        self.assertFalse(self._wf(good_workflow("      - uses: ./.github/actions/local\n")))

    def test_artifacts_are_kept_at_most_seven_days(self) -> None:
        up = f"      - uses: actions/upload-artifact@{SHA}\n        with:\n          name: x\n          path: out/\n"
        self.assertTrue(self._wf(good_workflow(up)))  # no retention-days at all
        self.assertTrue(self._wf(good_workflow(up + "          retention-days: 90\n")))
        self.assertFalse(self._wf(good_workflow(up + "          retention-days: 7\n")))

    def test_composite_actions_are_workflows_too(self) -> None:
        self.put(".github/actions/x/action.yml", "runs:\n  using: composite\n  steps:\n    - run: echo ${{ " + SECRETS + ".X }}\n      shell: bash\n")
        self.assertIn("R9-CI", self.rules())


class KeywordScan(unittest.TestCase):
    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        base = Path(self._tmp.name)
        self.repo = base / "repo"
        self.repo.mkdir()
        subprocess.run(["git", "-C", str(self.repo), "init", "-q"], check=True)
        self.kw = base / "keywords.txt"
        self.kw.write_text("# comment\norg\tAcmeCorp\nperson\tDEMO-PERSON\nfoo\n", encoding="utf-8")

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _track(self, rel: str, text: str) -> None:
        p = self.repo / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text, encoding="utf-8")
        subprocess.run(["git", "-C", str(self.repo), "add", rel], check=True)

    def _run(self, kw: Path | None) -> subprocess.CompletedProcess[str]:
        env = dict(os.environ)
        env.pop("VR_GATE_KEYWORDS_FILE", None)
        if kw is not None:
            env["VR_GATE_KEYWORDS_FILE"] = str(kw)
        return subprocess.run(
            [sys.executable, str(TOOLS / "keyword_scan.py"), str(self.repo)],
            capture_output=True,
            text=True,
            env=env,
        )

    def test_reports_file_line_and_category_only(self) -> None:
        self._track("a.go", "x\n// acmecorp internal\n")
        self._track("dir/AcmeCorp-notes.md", "nothing\n")
        out = self._run(self.kw)
        self.assertEqual(out.returncode, 1)
        text = out.stdout + out.stderr
        self.assertIn("a.go:2: org", text)
        self.assertIn("dir/", text)  # a hit in the path itself
        self.assertNotIn("AcmeCorp", text)
        self.assertNotIn("acmecorp", text.lower().replace("dir/", ""))

    def test_no_output_line_ever_contains_a_keyword(self) -> None:
        kw = self.kw.parent / "two.txt"
        kw.write_text("sys\tAlphaProj\nteam\tBetaTeam\n", encoding="utf-8")
        self._track("docs/AlphaProj/BetaTeam-notes.md", "intro\nsee alphaproj and betateam\n")
        self._track("AlphaProj/blob.md", "x\n")
        blob = self.repo / "AlphaProj" / "img.bin"
        blob.write_bytes(b"\x00\x01\x02")
        subprocess.run(["git", "-C", str(self.repo), "add", "AlphaProj/img.bin"], check=True)
        out = self._run(kw)
        self.assertEqual(out.returncode, 1)
        text = (out.stdout + out.stderr).lower()
        self.assertNotIn("alphaproj", text)
        self.assertNotIn("betateam", text)
        self.assertIn("docs/***/***-notes.md:2: sys", out.stdout)
        self.assertIn("binary", text)

    def test_staged_mode_reads_the_index(self) -> None:
        self._track("a.md", "acmecorp here\n")
        (self.repo / "a.md").write_text("clean now\n", encoding="utf-8")
        env = dict(os.environ, VR_GATE_KEYWORDS_FILE=str(self.kw))
        out = subprocess.run(
            [sys.executable, str(TOOLS / "keyword_scan.py"), "--staged", str(self.repo)],
            capture_output=True,
            text=True,
            env=env,
        )
        self.assertEqual(out.returncode, 1)
        self.assertIn("a.md:1: org", out.stdout)

    def test_clean_tree_passes(self) -> None:
        self._track("a.go", "nothing here\n")
        self.assertEqual(self._run(self.kw).returncode, 0)

    def test_without_the_variable_it_refuses_instead_of_passing(self) -> None:
        self._track("a.go", "x\n")
        self.assertEqual(self._run(None).returncode, 2)

    def test_a_keyword_file_inside_the_repository_is_refused(self) -> None:
        inside = self.repo / "kw.txt"
        inside.write_text("foo\n", encoding="utf-8")
        self._track("a.go", "x\n")
        self.assertEqual(self._run(inside).returncode, 2)

    def test_the_scanner_has_no_keywords_of_its_own(self) -> None:
        self.assertEqual(keyword_scan.load_keywords(self.kw)[0], ("org", "acmecorp"))


class KeywordScanEncodedForms(unittest.TestCase):
    """A keyword written in an encoded form is still the keyword: URLs carry it percent-encoded,
    JSON/Go/JS strings carry it as \\u or \\x escapes, HTML as numeric entities."""

    WORD = "虚构公司"

    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        base = Path(self._tmp.name)
        self.repo = base / "repo"
        self.repo.mkdir()
        subprocess.run(["git", "-C", str(self.repo), "init", "-q"], check=True)
        self.kw = base / "keywords.txt"
        self.kw.write_text(f"system\t{self.WORD}\norg\tAcme Corp\n", encoding="utf-8")

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _track(self, rel: str, text: str) -> None:
        p = self.repo / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text, encoding="utf-8")
        subprocess.run(["git", "-C", str(self.repo), "add", rel], check=True)

    def _run(self) -> subprocess.CompletedProcess[str]:
        env = dict(os.environ, VR_GATE_KEYWORDS_FILE=str(self.kw))
        return subprocess.run(
            [sys.executable, str(TOOLS / "keyword_scan.py"), str(self.repo)],
            capture_output=True,
            text=True,
            env=env,
        )

    def forms(self) -> dict[str, str]:
        from urllib.parse import quote

        w = self.WORD
        return {
            "pct-upper": quote(w),
            "pct-lower": quote(w).lower(),
            "u-escape": "".join(f"\\u{ord(c):04x}" for c in w),
            "u-escape-upper": "".join(f"\\u{ord(c):04X}" for c in w),
            "x-escape": "".join(f"\\x{b:02x}" for b in w.encode()),
            "html-dec": "".join(f"&#{ord(c)};" for c in w),
            "html-hex": "".join(f"&#x{ord(c):x};" for c in w),
        }

    def test_every_encoded_form_is_a_hit(self) -> None:
        forms = self.forms()
        body = "".join(f"x {v} y\n" for v in forms.values())
        self._track("ci/smoke.yml", body)
        out = self._run()
        self.assertEqual(out.returncode, 1, out.stdout + out.stderr)
        for no in range(1, len(forms) + 1):
            self.assertIn(f"ci/smoke.yml:{no}: system", out.stdout)

    def test_mixed_ascii_keyword_is_found_with_only_its_non_ascii_part_escaped(self) -> None:
        self.kw.write_text("system\tDEMO-虚构\n", encoding="utf-8")
        u = "".join(f"\\u{ord(c):04x}" for c in "虚构")
        x = "".join(f"\\x{b:02x}" for b in "虚构".encode())
        self._track("a.json", f'{{"p": "DEMO-{u}"}}\n"DEMO-{x}"\n')
        out = self._run()
        self.assertIn("a.json:1: system", out.stdout)
        self.assertIn("a.json:2: system", out.stdout)

    def test_a_space_in_a_keyword_is_matched_percent_encoded_too(self) -> None:
        self._track("a.md", "see /x/Acme%20Corp/y\n")
        out = self._run()
        self.assertEqual(out.returncode, 1)
        self.assertIn("a.md:1: org", out.stdout)

    def test_one_hit_per_keyword_per_line_and_no_echo_of_any_form(self) -> None:
        f = self.forms()
        self._track(f"dl/{f['pct-upper']}/app.bin.txt", f"{self.WORD} {f['pct-upper']} {f['u-escape']}\n")
        out = self._run()
        text = out.stdout + out.stderr
        self.assertEqual(out.stdout.count(":1: system"), 1, out.stdout)
        for v in list(f.values()) + [self.WORD]:
            self.assertNotIn(v.lower(), text.lower())
        self.assertIn("dl/***/app.bin.txt: path: system", out.stdout)


class KeywordScanDecodesEachLine(unittest.TestCase):
    """Each line is scanned as written AND after percent-, \\uXXXX-, \\xXX- and HTML-entity
    decoding (repeated, so nested or mixed encodings unfold). Spellings that no fixed list of
    encoded forms can anticipate must still hit."""

    WORD = "虚构公司"

    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        base = Path(self._tmp.name)
        self.repo = base / "repo"
        self.repo.mkdir()
        subprocess.run(["git", "-C", str(self.repo), "init", "-q"], check=True)
        self.kw = base / "keywords.txt"
        self.kw.write_text(f"system\t{self.WORD}\norg\tAcme Corp\n", encoding="utf-8")

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def _scan(self, rel: str, text: str) -> subprocess.CompletedProcess[str]:
        p = self.repo / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text, encoding="utf-8")
        subprocess.run(["git", "-C", str(self.repo), "add", rel], check=True)
        env = dict(os.environ, VR_GATE_KEYWORDS_FILE=str(self.kw))
        return subprocess.run(
            [sys.executable, str(TOOLS / "keyword_scan.py"), str(self.repo)],
            capture_output=True,
            text=True,
            env=env,
        )

    def _assert_hit(self, spelled: str, category: str) -> None:
        out = self._scan("a.txt", f"x\nurl={spelled}\n")
        self.assertEqual(out.returncode, 1, f"{spelled!r}: {out.stdout}{out.stderr}")
        self.assertIn(f"a.txt:2: {category}", out.stdout)
        self.assertNotIn(spelled.lower(), (out.stdout + out.stderr).lower())

    def test_partly_percent_encoded(self) -> None:
        from urllib.parse import quote

        self._assert_hit("虚" + quote("构公") + "司", "system")

    def test_percent_encoded_ascii_letters(self) -> None:
        self._assert_hit("%41cme%20Corp", "org")
        self._assert_hit("%41%63%6D%65%20%43%6F%72%70", "org")

    def test_plus_for_space_in_a_query_string(self) -> None:
        self._assert_hit("Acme+Corp", "org")

    def test_u_escaped_ascii_letters(self) -> None:
        self._assert_hit("\\u0041cme \\u0043orp", "org")

    def test_entities_with_leading_zeros_and_mixed_forms(self) -> None:
        self._assert_hit("&#0034394;&#x00006784;公司", "system")
        self._assert_hit("&#x865A;\\u6784%E5%85%AC&#21496;", "system")

    def test_nested_encodings_unfold(self) -> None:
        from urllib.parse import quote

        self._assert_hit(quote(quote(self.WORD)), "system")  # %25E8%2599...
        self._assert_hit(quote("&#34394;&#26500;公司"), "system")  # an entity, percent-encoded

    def test_a_decoded_path_is_masked_too(self) -> None:
        out = self._scan("dl/%41cme%20Corp/readme.txt", "nothing\n")
        self.assertEqual(out.returncode, 1)
        self.assertIn("dl/***/readme.txt: path: org", out.stdout)
        self.assertNotIn("%41cme", out.stdout)

    def test_clean_encoded_text_stays_clean(self) -> None:
        out = self._scan("a.txt", "%E6%AD%A3%E5%BC%8F &#x6b63; \\u5f0f a+b %41%42\n")
        self.assertEqual(out.returncode, 0, out.stdout)


class Identity(unittest.TestCase):
    def test_noreply_rules(self) -> None:
        # GitHub's own address is not a person's noreply address: it never passes as an author.
        ok = ["123+someone@users.noreply.github.com", "someone@users.noreply.github.com"]
        bad = [
            "someone@users.noreply.github.com" + ".evil",
            "x@example.com",
            "",
            "a@b",
            "noreply@github.com",
        ]
        for e in ok:
            self.assertTrue(check_identity.is_noreply(e), e)
        for e in bad:
            self.assertFalse(check_identity.is_noreply(e), e)

    def test_the_workflow_exempts_only_the_verified_pr_test_merge(self) -> None:
        # On pull_request the checkout is GitHub's synthetic test merge (author: the account
        # that owns the PR). The step checks the WHOLE checked-out history and hands the tool
        # the three event values (through env, never interpolated into the script).
        wf = (TOOLS.parent / ".github" / "workflows" / "gate.yml").read_text(encoding="utf-8")
        wf = wf.replace("\r\n", "\n")
        step = wf[wf.index("name: Commit identities"):]
        for want in (
            "PR_MERGE: ${{ github.sha }}",
            "PR_BASE: ${{ github.event.pull_request.base.sha }}",
            "PR_HEAD: ${{ github.event.pull_request.head.sha }}",
            '--pr-merge "$PR_MERGE" --pr-base "$PR_BASE" --pr-head "$PR_HEAD"',
        ):
            self.assertIn(want, step)
        self.assertNotIn("--rev", step)
        run_block = step[step.index("run: |"):]
        self.assertNotIn("${{", run_block)

    def test_history_with_a_personal_address_fails(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            run = lambda *a: subprocess.run(["git", "-C", td, *a], check=True, capture_output=True)  # noqa: E731
            run("init", "-q")
            (root / "a").write_text("x", encoding="utf-8")
            run("add", "a")
            run("-c", "user.name=D", "-c", "user.email=1+d@users.noreply.github.com", "commit", "-qm", "a")
            self.assertEqual(check_identity.bad_commits(root, "HEAD"), [])
            (root / "b").write_text("y", encoding="utf-8")
            run("add", "b")
            run("-c", "user.name=D", "-c", "user.email=d@" + "corp-mail.cn", "commit", "-qm", "b")
            self.assertEqual(len(check_identity.bad_commits(root, "HEAD")), 1)


class SyntheticMergeExemption(unittest.TestCase):
    """Only GitHub's own PR test merge is exempt from the author check, and only when BOTH hold:
    committed by GitHub (name GitHub, noreply@github.com) AND it is exactly the PR's test merge
    (the given commit, with parents base and head). Every other commit is judged as before."""

    GH = {"GIT_COMMITTER_NAME": "GitHub", "GIT_COMMITTER_EMAIL": "noreply@github.com"}
    ME = {"GIT_AUTHOR_NAME": "D", "GIT_AUTHOR_EMAIL": "1+d@users.noreply.github.com",
          "GIT_COMMITTER_NAME": "D", "GIT_COMMITTER_EMAIL": "1+d@users.noreply.github.com"}
    OWNER = {"GIT_AUTHOR_NAME": "owner", "GIT_AUTHOR_EMAIL": "owner@" + "mail-provider.example"}

    def setUp(self) -> None:
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name)
        self.git("init", "-q", "-b", "main")
        self.commit("base", self.ME)
        self.base = self.rev("HEAD")
        self.git("checkout", "-q", "-b", "pr")
        self.commit("pr work", self.ME)
        self.head = self.rev("HEAD")
        self.git("checkout", "-q", "main")
        self.commit("main moved", self.ME)
        self.base = self.rev("HEAD")

    def tearDown(self) -> None:
        self._tmp.cleanup()

    def git(self, *args: str, env: dict[str, str] | None = None) -> str:
        e = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        e.update(env or {})
        return subprocess.run(
            ["git", "-C", str(self.root), "-c", "commit.gpgsign=false", *args],
            check=True, capture_output=True, text=True, env=e,
        ).stdout.strip()

    def rev(self, ref: str) -> str:
        return self.git("rev-parse", ref)

    def commit(self, msg: str, ident: dict[str, str]) -> None:
        self._n = getattr(self, "_n", 0) + 1
        f = self.root / f"f{self._n}-{msg.replace(' ', '-')}"
        f.write_text(msg, encoding="utf-8")
        self.git("add", ".")
        self.git("commit", "-qm", msg, env={**self.ME, **ident})

    def make_merge(self, ident: dict[str, str] | None = None) -> str:
        ident = ident if ident is not None else {**self.OWNER, **self.GH}
        self.git("merge", "--no-ff", "-q", "-m", f"Merge {self.head} into {self.base}", self.head,
                 env={**self.ME, **ident})
        return self.rev("HEAD")

    def bad(self, pr: tuple[str, str, str] | None) -> list[str]:
        return check_identity.bad_commits(self.root, "HEAD", pr_merge=pr)

    def test_the_real_shape_passes(self) -> None:
        merge = self.make_merge()
        self.assertEqual(self.bad((merge, self.base, self.head)), [])

    def test_without_the_event_values_the_test_merge_is_judged_like_any_commit(self) -> None:
        merge = self.make_merge()
        self.assertEqual(self.bad(None), [merge])

    def test_a_forged_ordinary_commit_named_after_github_is_red(self) -> None:
        self.commit("forged", {"GIT_AUTHOR_NAME": "GitHub", "GIT_AUTHOR_EMAIL": "noreply@github.com",
                               **self.GH})
        forged = self.rev("HEAD")
        self.assertEqual(self.bad(None), [forged])
        # even when it is handed over as the "test merge": it has one parent
        self.assertEqual(self.bad((forged, self.base, self.head)), [forged])

    def test_a_personal_author_on_an_ordinary_github_committed_commit_is_red(self) -> None:
        self.commit("web edit", {**self.OWNER, **self.GH})
        c = self.rev("HEAD")
        self.assertEqual(self.bad((c, self.base, self.head)), [c])

    def test_a_merge_with_other_parents_is_red(self) -> None:
        merge = self.make_merge()
        self.assertEqual(self.bad((merge, self.base, self.base)), [merge])
        self.assertEqual(self.bad((merge, self.head, self.head)), [merge])

    def test_a_test_merge_not_committed_by_github_is_red(self) -> None:
        merge = self.make_merge({**self.OWNER, "GIT_COMMITTER_NAME": "GitHub",
                                 "GIT_COMMITTER_EMAIL": "owner@" + "mail-provider.example"})
        self.assertEqual(self.bad((merge, self.base, self.head)), [merge])
        self.setUp_again()
        merge = self.make_merge({**self.OWNER, "GIT_COMMITTER_NAME": "Not GitHub",
                                 "GIT_COMMITTER_EMAIL": "noreply@github.com"})
        self.assertEqual(self.bad((merge, self.base, self.head)), [merge])

    def setUp_again(self) -> None:  # noqa: N802
        self.tearDown()
        self.setUp()

    def test_the_exemption_does_not_cover_any_other_commit(self) -> None:
        self.git("checkout", "-q", "pr")
        self.commit("personal", self.OWNER)
        self.head = self.rev("HEAD")
        self.git("checkout", "-q", "main")
        merge = self.make_merge()
        self.assertEqual(self.bad((merge, self.base, self.head)), [self.head])

    def test_the_cli_takes_the_three_values(self) -> None:
        merge = self.make_merge()
        cli = [sys.executable, str(TOOLS / "check_identity.py"), str(self.root)]
        ok = subprocess.run(cli + ["--pr-merge", merge, "--pr-base", self.base, "--pr-head", self.head],
                            capture_output=True, text=True)
        self.assertEqual(ok.returncode, 0, ok.stdout + ok.stderr)
        plain = subprocess.run(cli, capture_output=True, text=True)
        self.assertEqual(plain.returncode, 1)
        self.assertNotIn("mail-provider", plain.stdout + plain.stderr)


class LineEndings(TreeCase):
    """P1-OSS1: a Windows checkout (CRLF) must give exactly the same verdicts."""

    def test_a_hardened_crlf_workflow_is_clean(self) -> None:
        self.put(".github/workflows/w.yml", good_workflow().replace("\n", "\r\n").encode())
        self.assertEqual(self.rules(), set())

    def test_crlf_and_old_mac_line_endings_still_find_everything(self) -> None:
        bad = good_workflow(f"      - run: echo ${{{{ {SECRETS}.X }}}}\n").replace(
            "ubuntu-latest", SELF_HOSTED
        )
        self.put(".github/workflows/a.yml", bad.replace("\n", "\r\n").encode())
        self.put(".github/workflows/b.yml", bad.replace("\n", "\r").encode())
        self.put("c.go", f"x\r\ny\r\nz := \"{PRIV_IP}\"\r\n".encode())
        found = self.findings()
        self.assertEqual(len([f for f in found if f.path == ".github/workflows/a.yml"]), 2)
        self.assertEqual(len([f for f in found if f.path == ".github/workflows/b.yml"]), 2)
        self.assertEqual([(f.rule, f.line) for f in found if f.path == "c.go"], [("R2-IP", 3)])

    def test_permissions_block_is_recognised_with_crlf(self) -> None:
        text = good_workflow().replace("permissions:\n  contents: read\n", "")
        self.put(".github/workflows/w.yml", text.replace("\n", "\r\n").encode())
        self.assertIn("R9-CI", self.rules())

    def test_the_whole_suite_passes_on_a_crlf_checkout_of_this_repository(self) -> None:
        if os.environ.get("VR_GATE_CRLF_CHILD"):
            self.skipTest("already inside the CRLF copy")
        src = TOOLS.parent
        if not (src / ".git").exists():
            self.skipTest("not a git checkout")
        files = subprocess.run(
            ["git", "-C", str(src), "ls-files", "-z"], check=True, capture_output=True
        ).stdout.decode().split("\0")
        for rel in [f for f in files if f]:
            data = (src / rel).read_bytes().replace(b"\r\n", b"\n").replace(b"\n", b"\r\n")
            self.put(rel, data)
        env = dict(os.environ, VR_GATE_CRLF_CHILD="1")
        out = subprocess.run(
            [sys.executable, "-m", "unittest", "discover", "-s", str(self.root / "tools" / "tests")],
            capture_output=True,
            text=True,
            env=env,
            cwd=self.root,
        )
        self.assertEqual(out.returncode, 0, out.stderr[-2000:])
        self.assertEqual(gate.scan_tree(self.root), [])

    def test_workflow_extensions_are_case_insensitive(self) -> None:
        text = good_workflow(f"      - run: echo ${{{{ {SECRETS}.X }}}}\n")
        self.put(".github/workflows/w.YML", text)
        self.put(".github/workflows/v.Yaml", text)
        self.assertEqual(len([f for f in self.findings() if f.rule == "R9-CI"]), 2)


class StagedContent(TreeCase):
    """P1-OSS3: the hook judges what is being committed, not the work tree."""

    def test_gate_staged_reads_the_index_not_the_work_tree(self) -> None:
        self.put("app.go", f'host := "{PRIV_IP}"\n')
        (self.root / "app.go").write_text(f'host := "{DOC_IP}"\n', encoding="utf-8")
        self.assertEqual({f.rule for f in gate.scan_tree(self.root, staged=True)}, {"R2-IP"})
        self.assertEqual(gate.scan_tree(self.root), [])  # the work tree alone looks clean

    def test_a_clean_index_with_a_dirty_work_tree_passes_staged(self) -> None:
        self.put("app.go", f'host := "{DOC_IP}"\n')
        (self.root / "app.go").write_text(f'host := "{PRIV_IP}"\n', encoding="utf-8")
        self.assertEqual(gate.scan_tree(self.root, staged=True), [])

    def test_a_staged_file_deleted_from_the_work_tree_is_still_judged(self) -> None:
        self.put("gone.go", f'x := "{PRIV_IP}"\n')
        (self.root / "gone.go").unlink()
        self.assertEqual({f.rule for f in gate.scan_tree(self.root, staged=True)}, {"R2-IP"})

    def test_the_hook_blocks_a_partially_staged_leak(self) -> None:
        tools = self.root / "tools"
        tools.mkdir()
        for name in ("gate.py", "keyword_scan.py", "check_identity.py"):
            (tools / name).write_bytes((TOOLS / name).read_bytes())
        hooks = self.root / ".githooks"
        hooks.mkdir()
        hook = hooks / "pre-commit"
        hook.write_bytes((TOOLS.parent / ".githooks" / "pre-commit").read_bytes())
        hook.chmod(0o755)
        self._git("add", "tools", ".githooks")
        self._git("config", "core.hooksPath", ".githooks")
        self._git("config", "user.name", "D")
        self._git("config", "user.email", "1+d@users.noreply.github.com")
        self.put("app.go", f'host := "{PRIV_IP}"\n')
        (self.root / "app.go").write_text(f'host := "{DOC_IP}"\n', encoding="utf-8")
        env = {k: v for k, v in os.environ.items() if k != "VR_GATE_KEYWORDS_FILE"}
        out = subprocess.run(
            ["git", "-C", str(self.root), "commit", "-qm", "x"],
            capture_output=True,
            text=True,
            env=env,
        )
        self.assertNotEqual(out.returncode, 0, out.stdout + out.stderr)
        self.assertNotIn(PRIV_IP, out.stdout + out.stderr)

    def test_the_hook_checks_the_identity_git_will_actually_use(self) -> None:
        hook = (TOOLS.parent / ".githooks" / "pre-commit").read_text(encoding="utf-8")
        self.assertIn("--staged", hook)
        self.assertIn("--current", hook)
        self.assertNotIn("config user.email", hook)


class IdentityOverrides(unittest.TestCase):
    """P2-OSS1: GIT_AUTHOR_EMAIL / GIT_COMMITTER_EMAIL override user.email."""

    def _run(self, **env_over: str) -> int:
        with tempfile.TemporaryDirectory() as td:
            subprocess.run(["git", "-C", td, "init", "-q"], check=True)
            subprocess.run(["git", "-C", td, "config", "user.name", "D"], check=True)
            subprocess.run(
                ["git", "-C", td, "config", "user.email", "1+d@users.noreply.github.com"], check=True
            )
            env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
            env.update(env_over)
            return subprocess.run(
                [sys.executable, str(TOOLS / "check_identity.py"), "--current"],
                cwd=td,
                env=env,
                capture_output=True,
            ).returncode

    def test_config_only_is_fine(self) -> None:
        self.assertEqual(self._run(), 0)

    def test_an_author_override_is_caught(self) -> None:
        self.assertEqual(self._run(GIT_AUTHOR_EMAIL="d@" + "corp-mail.cn"), 1)

    def test_a_committer_override_is_caught(self) -> None:
        self.assertEqual(self._run(GIT_COMMITTER_EMAIL="d@" + "corp-mail.cn"), 1)


class ThisRepository(unittest.TestCase):
    def test_the_repository_itself_is_clean(self) -> None:
        root = TOOLS.parent
        if not (root / ".git").exists():
            self.skipTest("not a git checkout")
        self.assertEqual([f"{f.rule} {f.path}:{f.line}" for f in gate.scan_tree(root)], [])


if __name__ == "__main__":
    unittest.main()
