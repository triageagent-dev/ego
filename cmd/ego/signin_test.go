package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSignIn(t *testing.T) {
	dir := t.TempDir()
	secret, id := filepath.Join(dir, "secret"), filepath.Join(dir, "id")
	if err := os.WriteFile(secret, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(id, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := parseSignIn("name=acme, org=acme-enterprise,label=GitHub (Acme),client-id=abc,client-secret-file=" + secret)
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "acme" || s.Org != "acme-enterprise" || s.Label != "GitHub (Acme)" || s.ClientID != "abc" || s.ClientSecret != "s3cret" || s.SecretFile.Value() != "s3cret" {
		t.Errorf("parsed %+v", s)
	}
	if s, err = parseSignIn("name=acme,org=o,client-id-file=" + id + ",client-secret-file=" + secret); err != nil || s.ClientID != "from-file" {
		t.Errorf("client id from a file: %q, %v", s.ClientID, err)
	}
	// A secret typed where a key or a path belongs is not echoed back.
	for _, spec := range []string{
		"name=acme,client-secret=hunter2",
		"name=acme,hunter2",
		"name=acme,org=o,client-id=abc",
		"name=acme,org=o,client-id=abc,client-secret-file=hunter2",
		"name=acme,org=o,client-id-file=hunter2,client-secret-file=" + secret,
	} {
		_, err := parseSignIn(spec)
		if err == nil {
			t.Errorf("%q was taken", spec)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error repeats the value: %v", err)
		}
	}
}
