package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestFlagSetUsageHidesSecretDefaults(t *testing.T) {
	fs := newFlagSet("serve")
	var out bytes.Buffer
	fs.SetOutput(&out)
	fs.String("session-secret", "s3cr3t-from-env", "signs cookies")
	fs.String("otlp-token", "Bearer abc123", "receiver token")
	fs.String("public-url", "https://ego.example", "own URL")
	fs.Usage()
	got := out.String()
	for _, leak := range []string{"s3cr3t-from-env", "abc123"} {
		if strings.Contains(got, leak) {
			t.Errorf("usage shows %q:\n%s", leak, got)
		}
	}
	if !strings.Contains(got, "https://ego.example") {
		t.Errorf("usage lost a plain default:\n%s", got)
	}
	if f := fs.Lookup("session-secret"); f.DefValue != "s3cr3t-from-env" {
		t.Errorf("default not restored: %q", f.DefValue)
	}
}
