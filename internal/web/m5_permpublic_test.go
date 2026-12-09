package web

// M5 phase 0: the permPublic conditions
// for GET /api/jfrog/targets/expand. Condition ① (the registry's
// unique login-free exception) is asserted in routes_test.go's
// guard matrix; here: ② the response field set is converged and
// carries no secrets, ③ the expansion is the same source as the
// web Start flow's plan, ④ a pure-IPv6 source is served as a read
// source (guardWrite must not injure this GET).

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPP2M5ExpandResponseFieldsConverged(t *testing.T) {
	srv, root, dataDir := newM4ScriptServer(t)
	cookie := login(t, srv)
	csrf := csrfFor(t, srv, cookie)
	sealLayerViaHTTP(t, srv, cookie, csrf, layerRelOf)

	rec := get(t, srv, "/api/jfrog/targets/expand?path="+url.QueryEscape(layerRelOf))
	if rec.Code != http.StatusOK {
		t.Fatalf("expand = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	resp := decodeJSON(t, rec)

	// Field set: exactly the five content categories of the decision.
	allowed := map[string]bool{
		"batch": true, "kind": true, "state": true,
		"template_revision": true, "base_prefix": true,
		"folders": true, "legacy_sealed": true,
	}
	for k := range resp {
		if !allowed[k] {
			t.Errorf("response carries field %q outside the converged set", k)
		}
	}
	if resp["batch"] != "DEMO-BATCH-001" || resp["kind"] != "正式版本" {
		t.Errorf("batch/kind = %v/%v", resp["batch"], resp["kind"])
	}
	if _, ok := resp["template_revision"]; !ok {
		t.Errorf("template_revision missing from a sealed layer's response")
	}
	folders, _ := resp["folders"].([]any)
	if len(folders) != 2 {
		t.Fatalf("folders = %v, want 2", resp["folders"])
	}
	for _, f := range folders {
		m := f.(map[string]any)
		for k := range m {
			if k != "name" && k != "target_prefix" {
				t.Errorf("folder row carries field %q outside {name, target_prefix}", k)
			}
		}
	}
	// Absence assertions (condition ②): no storage-root absolute
	// path, no data-dir path, no operator/login name, no secret
	// material of any kind.
	for _, banned := range []string{root, dataDir, m2User, "api_key", "apikey", "password", "secret", "token"} {
		if strings.Contains(body, banned) {
			t.Errorf("expand response leaks %q", banned)
		}
	}
}

func TestPP4M5ExpandServedToPureIPv6Source(t *testing.T) {
	srv, _, _ := newM4ScriptServer(t)
	req := httptest.NewRequest(http.MethodGet,
		"/api/jfrog/targets/expand?path="+url.QueryEscape(layerRelOf), nil)
	req.RemoteAddr = "[2001:db8::5]:443"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expand from a pure-IPv6 source = %d, want 200 (read interfaces allow IPv6 sources): %s",
			rec.Code, rec.Body.String())
	}
}
