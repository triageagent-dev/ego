package api

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSecretFile_ReadsARotatedValue(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	if err := os.WriteFile(p, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := NewSecretFile(p, "old")
	s.now = func() time.Time { return now }
	if err := os.WriteFile(p, []byte("new-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := s.Value(); got != "old" {
		t.Errorf("read again before the recheck interval: %q", got)
	}
	now = now.Add(secretFileRecheck + time.Second)
	if got := s.Value(); got != "new-value" {
		t.Errorf("after rotation: %q, want new-value", got)
	}
	// A half-written (empty) or missing file keeps the last value.
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(secretFileRecheck + time.Second)
	if got := s.Value(); got != "new-value" {
		t.Errorf("empty file: %q, want the last value", got)
	}
	os.Remove(p)
	now = now.Add(secretFileRecheck + time.Second)
	if got := s.Value(); got != "new-value" {
		t.Errorf("missing file: %q, want the last value", got)
	}
	var none *SecretFile
	if none.Value() != "" {
		t.Error("nil SecretFile has a value")
	}
}

func TestIngestAuth_UsesTheRotatedSharedToken(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tok")
	old, rotated := "old-token-0123456789abcdef0123456789", "new-token-0123456789abcdef0123456789"
	if err := os.WriteFile(p, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f := NewSecretFile(p, old)
	f.now = func() time.Time { return now }
	a := &ingestAuth{globalToken: old, globalTokenFile: f}
	if err := os.WriteFile(p, []byte(rotated+"x"), 0o600); err != nil { // a different size, as a real rotation
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(rotated), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(secretFileRecheck + time.Second)
	if a.shared() != rotated {
		t.Errorf("shared token = %q, want the rotated one", a.shared())
	}
}

func TestGitHubOAuth_UsesTheRotatedClientSecret(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(p, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f := NewSecretFile(p, "first")
	f.now = func() time.Time { return now }
	c := (&GitHubOAuthConfig{ClientSecret: "first"}).WithClientSecretFile(f)
	if err := os.WriteFile(p, []byte("second-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(secretFileRecheck + time.Second)
	if c.clientSecret() != "second-secret" {
		t.Errorf("client secret = %q", c.clientSecret())
	}
}
