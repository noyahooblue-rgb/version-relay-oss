#!/usr/bin/env python3
"""Initialize a fresh Artifactory OSS container for VersionRelay N9-01 E2E.

Creates:
  1. Local Generic repository (default: vr-e2e-repo)
  2. Non-admin user (default: vr-e2e-uploader)
  3. Permission target granting ONLY Deploy/Cache (write) + Read (read),
     explicitly WITHOUT Delete, Manage, or Annotate.

Queries back the permission target and user record (read-only GET), verifies
that delete/manage permissions are absent, and writes the proof to
--out-json (e.g. permission-check.json).

Uses only Python 3 standard library. Issues NO DELETE requests (G1).
"""

import argparse
import base64
import http.cookiejar
import json
import sys
import time
import urllib.error
import urllib.request


class ArtifactoryUI:
    def __init__(self, base_url: str, admin_user: str = "admin", admin_pass: str = "password"):
        self.base_url = base_url.rstrip("/")
        self.admin_user = admin_user
        self.admin_pass = admin_pass
        self.cj = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.cj))
        self.headers = {
            "Content-Type": "application/json",
            "Accept": "application/json",
            "X-Requested-With": "XMLHttpRequest",
        }

    def basic_req(self, method: str, path: str, raw_body=None, content_type: str = "application/xml", accept: str = "*/*", timeout: int = 30):
        if method not in ("GET", "POST", "PUT", "PATCH"):
            raise ValueError(f"disallowed HTTP method: {method}")
        token = base64.b64encode(f"{self.admin_user}:{self.admin_pass}".encode("utf-8")).decode("ascii")
        hdrs = {
            "Authorization": f"Basic {token}",
            "Accept": accept,
        }
        data = None
        if raw_body is not None:
            hdrs["Content-Type"] = content_type
            data = raw_body.encode("utf-8") if isinstance(raw_body, str) else raw_body
        request = urllib.request.Request(
            self.base_url + path,
            data=data,
            headers=hdrs,
            method=method,
        )
        try:
            with self.opener.open(request, timeout=timeout) as resp:
                raw = resp.read().decode("utf-8", errors="replace")
                return resp.status, raw
        except urllib.error.HTTPError as e:
            raw = e.read().decode("utf-8", errors="replace")
            return e.code, raw

    def req(self, method: str, path: str, body=None, timeout: int = 30, accept: str = "application/json"):
        if method not in ("GET", "POST", "PUT"):
            raise ValueError(f"disallowed HTTP method: {method}")
        data = None
        if body is not None:
            data = json.dumps(body).encode("utf-8")
        hdrs = dict(self.headers)
        hdrs["Accept"] = accept
        request = urllib.request.Request(
            self.base_url + path,
            data=data,
            headers=hdrs,
            method=method,
        )
        try:
            with self.opener.open(request, timeout=timeout) as resp:
                raw = resp.read().decode("utf-8", errors="replace")
                return resp.status, raw
        except urllib.error.HTTPError as e:
            raw = e.read().decode("utf-8", errors="replace")
            return e.code, raw

    def wait_ready(self, timeout_sec: int = 240):
        deadline = time.time() + timeout_sec
        last_err = ""
        while time.time() < deadline:
            try:
                status, raw = self.req("GET", "/artifactory/api/system/ping", timeout=5, accept="*/*")
                if status == 200 and "OK" in raw:
                    # Also ensure UI auth endpoint responds (router + frontend ready).
                    st2, _ = self.req("GET", "/router/api/v1/system/health", timeout=5, accept="*/*")
                    if st2 == 200:
                        return
                    last_err = f"router health={st2}"
                else:
                    last_err = f"ping={status} {raw[:120]}"
            except Exception as e:
                last_err = str(e)
            time.sleep(3)
        raise RuntimeError(f"Artifactory OSS did not become ready within {timeout_sec}s: {last_err}")

    def login(self, username: str, password: str):
        status, raw = self.req(
            "POST",
            "/ui/api/v1/ui/auth/login?_spring_security_remember_me=false",
            {"user": username, "password": password, "type": "login"},
        )
        if status not in (200, 201):
            raise RuntimeError(f"UI login failed (http {status}): {raw[:400]}")

    def ensure_generic_repo(self, repo_key: str):
        # Check if repo exists via REST API (Basic Auth).
        st_get, _ = self.basic_req("GET", f"/artifactory/api/repositories/{repo_key}", accept="application/json")
        if st_get == 200:
            print(f"[init] repository {repo_key} already exists")
            return
        payload = json.dumps({
            "key": repo_key,
            "rclass": "local",
            "packageType": "generic",
            "repoLayoutRef": "simple-default",
            "description": "VersionRelay N9-01 E2E fictional repo",
        })
        st, raw = self.basic_req(
            "PUT",
            f"/artifactory/api/repositories/{repo_key}",
            raw_body=payload,
            content_type="application/json",
            accept="application/json",
        )
        if st in (200, 201):
            print(f"[init] created generic local repository via REST: {repo_key}")
            return
        # Fallback: PATCH /artifactory/api/system/configuration (YAML).
        yaml_patch = (
            f"localRepositories:\n"
            f"  {repo_key}:\n"
            f"    type: generic\n"
            f"    repoLayout: simple-default\n"
            f"    description: VersionRelay N9-01 E2E fictional repo\n"
        )
        st2, raw2 = self.basic_req(
            "PATCH",
            "/artifactory/api/system/configuration",
            raw_body=yaml_patch,
            content_type="application/yaml",
            accept="*/*",
        )
        if st2 in (200, 201):
            print(f"[init] created generic local repository via YAML PATCH: {repo_key}")
            return
        raise RuntimeError(
            f"failed to create repo {repo_key}: rest=({st} {raw[:300]}), yaml=({st2} {raw2[:300]})"
        )

    def ensure_uploader_user(self, username: str, password: str):
        status, raw = self.req("GET", f"/ui/api/v1/ui/users/{username}")
        if status == 200:
            print(f"[init] user {username} already exists")
            return
        payload = {
            "name": username,
            "email": f"{username}@example.invalid",
            "password": password,
            "admin": False,
            "profileUpdatable": True,
            "internalPasswordDisabled": False,
            "disableUIAccess": False,
            "groups": [],
        }
        status, raw = self.req("POST", "/ui/api/v1/ui/users", payload)
        if status in (200, 201):
            print(f"[init] created non-admin user: {username}")
            return
        raise RuntimeError(f"failed to create user {username} (http {status}): {raw[:400]}")

    def ensure_deploy_read_permission(self, perm_name: str, repo_key: str, username: str):
        # Artifactory OSS 7.77.x UI permission targets endpoint:
        # POST /ui/api/v1/ui/permissiontargets
        # Permissions: read + upload (Deploy/Cache + Read) ONLY.
        # Explicitly NO delete, NO manage, NO annotate.
        get_path = f"/ui/api/v1/ui/permissiontargets/{perm_name}"
        payload = {
            "name": perm_name,
            "repoPermission": {
                "userPermissionActions": [
                    {"principal": username, "actions": ["read", "upload"]},
                ],
                "groupPermissionActions": [],
                "repoKeys": [repo_key],
                "includePatterns": ["**"],
                "excludePatterns": [],
            },
        }
        st, raw = self.req("POST", "/ui/api/v1/ui/permissiontargets", payload)
        if st == 409:
            st, raw = self.req("PUT", get_path, payload)
        if st in (200, 201):
            print(f"[init] created permission target {perm_name} via ui/permissiontargets (http {st}): read+upload only")
            return ("ui_permissiontargets", "", get_path)
        raise RuntimeError(f"failed to create permission target {perm_name}: http {st} {raw[:300]}")

    def query_and_verify_permissions(self, perm_name: str, repo_key: str, username: str, perm_meta):
        tag, token, get_path = perm_meta
        if tag == "access_v2":
            status, raw = self.bearer_req("GET", get_path, token)
        else:
            status, raw = self.req("GET", get_path)
        if status != 200:
            raise RuntimeError(f"failed to query permission target {perm_name} via {get_path} (http {status}): {raw[:400]}")
        perm_doc = json.loads(raw)

        u_status, u_raw = self.req("GET", f"/ui/api/v1/ui/users/{username}")
        if u_status != 200:
            raise RuntimeError(f"failed to query user {username} (http {u_status}): {u_raw[:400]}")
        user_doc = json.loads(u_raw)

        targets = []
        raw_actions = []
        if tag == "access_v2":
            art = (perm_doc.get("resources") or {}).get("artifact") or {}
            targets = list((art.get("targets") or {}).keys())
            raw_actions = ((art.get("actions") or {}).get("users") or {}).get(username) or []
        else:
            repo_perm = perm_doc.get("repoPermission") or {}
            targets = repo_perm.get("repoKeys") or []
            for entry in repo_perm.get("userPermissionActions") or []:
                if isinstance(entry, dict) and entry.get("principal") == username:
                    raw_actions = entry.get("actions") or []
                    break

        action_set = {str(a).lower() for a in raw_actions}
        is_admin = bool(user_doc.get("admin", False))
        has_read = "read" in action_set or "r" in action_set
        has_write = any(tok in action_set for tok in ("write", "w", "deploy", "cache", "deployandcache", "deploy_cache", "deploy-cache", "deploy_and_cache", "deploy/cache", "create", "upload"))
        has_delete = "delete" in action_set or "d" in action_set
        has_manage = "manage" in action_set or "m" in action_set

        if is_admin:
            raise RuntimeError(f"E2E user {username} must NOT be admin!")
        if not (has_read and has_write):
            raise RuntimeError(f"E2E user {username} missing read/write: {raw_actions} (doc={perm_doc})")
        if has_delete or has_manage:
            raise RuntimeError(f"E2E user {username} MUST NOT have delete/manage: {raw_actions}")
        if repo_key not in targets:
            raise RuntimeError(f"permission target {perm_name} missing repo {repo_key}: {targets}")

        # Redact any password/secret fields from user_doc before saving.
        safe_user = {
            "name": user_doc.get("name"),
            "admin": is_admin,
            "groups": user_doc.get("groups", []),
            "status": user_doc.get("status"),
        }
        return {
            "verified": True,
            "api_variant": tag,
            "username": username,
            "repository": repo_key,
            "permission_target": perm_name,
            "granted_actions": sorted(action_set),
            "has_delete_or_overwrite": has_delete,
            "has_manage": has_manage,
            "is_admin": is_admin,
            "user_query": safe_user,
            "permission_query": perm_doc,
        }


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--url", default="http://127.0.0.1:8082")
    p.add_argument("--admin-user", default="admin")
    p.add_argument("--admin-pass", default="password")
    p.add_argument("--repo", default="vr-e2e-repo")
    p.add_argument("--uploader-user", default="vr-e2e-uploader")
    p.add_argument("--uploader-pass", required=True)
    p.add_argument("--perm-name", default="vr-e2e-deploy-read")
    p.add_argument("--out-json", required=True)
    p.add_argument("--wait-timeout", type=int, default=240)
    args = p.parse_args()

    ui = ArtifactoryUI(args.url, args.admin_user, args.admin_pass)
    print(f"[init] waiting for Artifactory OSS at {args.url} ...")
    ui.wait_ready(timeout_sec=args.wait_timeout)
    print("[init] Artifactory OSS is healthy; logging in as bootstrap admin")
    ui.login(args.admin_user, args.admin_pass)
    ui.ensure_generic_repo(args.repo)
    ui.ensure_uploader_user(args.uploader_user, args.uploader_pass)
    api_ver = ui.ensure_deploy_read_permission(args.perm_name, args.repo, args.uploader_user)
    proof = ui.query_and_verify_permissions(args.perm_name, args.repo, args.uploader_user, api_ver)

    with open(args.out_json, "w", encoding="utf-8") as f:
        json.dump(proof, f, indent=2, ensure_ascii=False)
        f.write("\n")

    print(
        f"[init] permission check PASSED: user={args.uploader_user}, repo={args.repo}, "
        f"actions={proof['granted_actions']}, delete={proof['has_delete_or_overwrite']}, admin={proof['is_admin']}"
    )


if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(f"[init] ERROR: {exc}", file=sys.stderr)
        sys.exit(1)
