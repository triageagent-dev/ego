package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSecretFromFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	if err := os.WriteFile(p, []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, err := secretFromFile("x", p); err != nil || v != "abc" {
		t.Errorf("got %q, %v", v, err)
	}
	if v, err := secretFromFile("x", ""); err != nil || v != "" {
		t.Errorf("empty path: %q, %v", v, err)
	}
	if _, err := secretFromFile("x", p+"-missing"); err == nil {
		t.Error("missing file accepted")
	}
	if err := os.WriteFile(p, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := secretFromFile("x", p); err == nil {
		t.Error("empty file accepted")
	}
}

func TestRefuseSecretEnv(t *testing.T) {
	for _, e := range removedSecretEnv {
		t.Run(e.name, func(t *testing.T) {
			t.Setenv(e.name, "v")
			if err := refuseSecretEnv(); err == nil || !strings.Contains(err.Error(), e.name) {
				t.Errorf("%s set: err = %v", e.name, err)
			}
		})
	}
}

func TestServeRefusesSecretEnv(t *testing.T) {
	t.Setenv("EGO_SESSION_SECRET", "0123456789abcdef0123456789abcdef")
	if err := serveCmd([]string{"--addr", "127.0.0.1:0"}); err == nil || !strings.Contains(err.Error(), "EGO_SESSION_SECRET is no longer read") {
		t.Errorf("serve with EGO_SESSION_SECRET: err = %v", err)
	}
}
