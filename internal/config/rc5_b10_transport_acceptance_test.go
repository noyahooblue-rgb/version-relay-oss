package config

// Atlas acceptance tests for rc5 batch 10 criteria 1-2 (config half).

import (
	"strings"
	"testing"
)

func TestB10TransportDefaultOff(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""), true)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JFrog.TransportExperimental != "" {
		t.Fatalf("default transport_experimental = %q, want empty (CLI)", cfg.JFrog.TransportExperimental)
	}
}

func TestB10TransportHTTPAccepted(t *testing.T) {
	cfg, err := Load(writeConfig(t, "jfrog:\n  transport_experimental: http\n"), true)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JFrog.TransportExperimental != "http" {
		t.Fatalf("transport_experimental = %q, want http", cfg.JFrog.TransportExperimental)
	}
}

func TestB10TransportIllegalValueFailsStartup(t *testing.T) {
	for _, v := range []string{"cli", "HTTP", "on", "true", "https"} {
		_, err := Load(writeConfig(t, "jfrog:\n  transport_experimental: "+v+"\n"), true)
		if err == nil || !strings.Contains(err.Error(), "transport_experimental") {
			t.Fatalf("value %q: err = %v, want startup error", v, err)
		}
	}
}
