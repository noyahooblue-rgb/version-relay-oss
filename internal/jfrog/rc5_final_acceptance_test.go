package jfrog

// Atlas acceptance tests for rc5 final-review fixes (qm7zsdrk #472):
// Path B credential preference / 401 switch, secret hygiene, gate
// path cleaning. Claude does not modify these tests.

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	finalPass  = "DEMO-SENTINEL-PASSWORD-7f3a"
	finalKey   = "DEMO-SENTINEL-APIKEY-7f3a"
	finalToken = "DEMO-SENTINEL-TOKEN-7f3a"
)

func finalUploader(t *testing.T, url string, cfg HTTPServerConfig) *HTTPUploader {
	t.Helper()
	cfg.ServerID = "DEMO"
	cfg.URL = url
	up, err := NewHTTPUploader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(up.Close)
	return up
}

func basicOf(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// Criterion 1: user/password plus an expired accessToken — Path B uses
// Basic directly, never sees the 401 the token would get.
func TestFinalPersistentCredWinsOverExpiredToken(t *testing.T) {
	fake := &fakeArt{fn: func(w http.ResponseWriter, r *http.Request, body []byte) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("Token failed verification: expired"))
			return
		}
		if r.Header.Get("X-Checksum-Deploy") == "true" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	up := finalUploader(t, srv.URL+"/artifactory/", HTTPServerConfig{
		User: "DEMO-USER-A", Password: finalPass, AccessToken: finalToken,
	})
	p, want := b10File(t, "demo-final-content")
	res, err := up.PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
	if err != nil {
		t.Fatalf("PutFile: %v", err)
	}
	if res.ChecksumHit {
		t.Fatal("expected content PUT after checksum 404")
	}
	reqs := fake.all()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (checksum + content, no 401 retry)", len(reqs))
	}
	for i, r := range reqs {
		if got := r.header.Get("Authorization"); got != basicOf("DEMO-USER-A", finalPass) {
			t.Fatalf("req %d Authorization = %q, want Basic", i, got)
		}
	}
}

// Criterion 2: accessToken only — Bearer, as before.
func TestFinalTokenOnlyUsesBearer(t *testing.T) {
	fake := &fakeArt{}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	up := finalUploader(t, srv.URL+"/artifactory/", HTTPServerConfig{AccessToken: finalToken})
	p, want := b10File(t, "demo-final-token")
	res, err := up.PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
	if err != nil || !res.ChecksumHit {
		t.Fatalf("PutFile = %+v, %v", res, err)
	}
	reqs := fake.all()
	if len(reqs) != 1 || reqs[0].header.Get("Authorization") != "Bearer "+finalToken {
		t.Fatalf("reqs = %+v", reqs)
	}
}

// Criterion 3: server refuses Basic but the token is valid — checksum
// 401 switches to Bearer once, later requests use Bearer directly and
// the content PUT is sent exactly once.
func TestFinalBasicRefusedSwitchesToBearer(t *testing.T) {
	fake := &fakeArt{fn: func(w http.ResponseWriter, r *http.Request, body []byte) {
		if strings.HasPrefix(r.Header.Get("Authorization"), "Basic ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Checksum-Deploy") == "true" {
			// First file misses, second file hits.
			if strings.Contains(r.URL.Path, "one.bin") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	up := finalUploader(t, srv.URL+"/artifactory/", HTTPServerConfig{
		User: "DEMO-USER-A", Password: finalPass, AccessToken: finalToken,
	})
	p, want := b10File(t, "demo-final-switch")
	if _, err := up.PutFile(context.Background(), p, "DEMO-repo/one.bin", want); err != nil {
		t.Fatalf("PutFile one: %v", err)
	}
	if _, err := up.PutFile(context.Background(), p, "DEMO-repo/two.bin", want); err != nil {
		t.Fatalf("PutFile two: %v", err)
	}
	reqs := fake.all()
	// checksum(Basic,401) + checksum(Bearer,404) + content(Bearer) + checksum(Bearer,201)
	if len(reqs) != 4 {
		t.Fatalf("requests = %d, want 4: %+v", len(reqs), reqs)
	}
	if !strings.HasPrefix(reqs[0].header.Get("Authorization"), "Basic ") {
		t.Fatal("first request should try Basic")
	}
	content := 0
	for i, r := range reqs[1:] {
		if r.header.Get("Authorization") != "Bearer "+finalToken {
			t.Fatalf("req %d Authorization = %q, want Bearer (switch sticks)", i+1, r.header.Get("Authorization"))
		}
		if len(r.body) > 0 {
			content++
			if string(r.body) != "demo-final-switch" {
				t.Fatalf("content body = %q", r.body)
			}
		}
	}
	if content != 1 {
		t.Fatalf("content PUTs = %d, want exactly 1", content)
	}
}

// Criterion 4: secrets never appear in errors (both credential kinds
// refused, and a 500 body echoing nothing of ours).
func TestFinalSecretsNotInErrors(t *testing.T) {
	fake := &fakeArt{fn: func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("denied"))
	}}
	srv := httptest.NewServer(http.HandlerFunc(fake.handler))
	defer srv.Close()
	for _, cfg := range []HTTPServerConfig{
		{User: "DEMO-USER-A", Password: finalPass, AccessToken: finalToken},
		{APIKey: finalKey, AccessToken: finalToken},
		{AccessToken: finalToken},
	} {
		up := finalUploader(t, srv.URL+"/artifactory/", cfg)
		p, want := b10File(t, "demo-final-secret")
		_, err := up.PutFile(context.Background(), p, "DEMO-repo/demo.bin", want)
		if err == nil {
			t.Fatal("expected error when all credentials refused")
		}
		for _, s := range []string{finalPass, finalKey, finalToken} {
			if strings.Contains(err.Error(), s) {
				t.Fatalf("error leaks secret: %v", err)
			}
		}
	}
}

// Criterion 6: gate path cleaning refuses traversal into forbidden
// families and bare family names; aql POST and normal paths pass.
func TestFinalGatePathCleaning(t *testing.T) {
	bad := []struct{ method, path string }{
		{"PUT", "/repo/../api/trash/x"},
		{"PUT", "/api/move"},
		{"GET", "//api//security/x"},
		{"PUT", "/DEMO-repo/../api/move/x"},
		{"POST", "/api/search/../trash/x"},
	}
	for _, b := range bad {
		if err := CheckArtifactoryRequest(b.method, b.path); err == nil {
			t.Errorf("%s %s: expected refusal", b.method, b.path)
		}
	}
	good := []struct{ method, path string }{
		{"POST", "/api/search/aql"},
		{"PUT", "/DEMO-repo/DEMO-ABC-V1.2.3-20260101/app.jar"},
		{"GET", "/DEMO-repo/a.bin"},
	}
	for _, g := range good {
		if err := CheckArtifactoryRequest(g.method, g.path); err != nil {
			t.Errorf("%s %s: unexpected refusal %v", g.method, g.path, err)
		}
	}
}
