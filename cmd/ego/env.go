package main

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// env reads a setting from EGO_<key>.
func env(key string) string {
	return os.Getenv("EGO_" + key)
}

// secretFromFile reads a secret from the file at path; an empty path is no secret. Secrets are read from files only
// (a mounted Kubernetes Secret, a file of mode 0600 on a laptop), never from a flag value or the environment: a flag
// value shows in the process list and the pod spec, and an environment variable is readable by every process in the
// container and was printed by the usage text.
func secretFromFile(what, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	s := strings.TrimRight(string(b), "\r\n")
	if s == "" {
		return "", fmt.Errorf("%s: %s is empty", what, path)
	}
	return s, nil
}

// removedSecretEnv are the environment variables that used to carry secrets, with what replaced each. A process
// started with one of them set refuses to run, so a deployment not yet moved to files does not start with no
// secret (no sign-in) instead.
var removedSecretEnv = []struct{ name, use string }{
	{"EGO_SESSION_SECRET", "--session-secret-file (EGO_SESSION_SECRET_FILE)"},
	{"EGO_GITHUB_CLIENT_SECRET", "--github-client-secret-file (EGO_GITHUB_CLIENT_SECRET_FILE)"},
	{"EGO_OTLP_TOKEN", "--otlp-token-file (EGO_OTLP_TOKEN_FILE)"},
	{"EGO_SESSION_TOKEN", "--session-token-file (EGO_SESSION_TOKEN_FILE)"},
	{"EGO_DECISION_API_KEY", "--jev-api-key-file (EGO_DECISION_API_KEY_FILE)"},
	{"JEV_API_KEY", "--jev-api-key-file (EGO_DECISION_API_KEY_FILE)"},
}

// refuseSecretEnv fails when a removed secret environment variable is set.
func refuseSecretEnv() error {
	for _, e := range removedSecretEnv {
		if _, ok := os.LookupEnv(e.name); ok {
			return fmt.Errorf("%s is no longer read: secrets come from files only; unset it and use %s", e.name, e.use)
		}
	}
	return nil
}

// minSecretLen is the shortest signing secret accepted: cookies and tokens are HMAC-SHA256 under it, so a short
// one can be guessed offline from a single captured value.
const minSecretLen = 32

// checkSessionSecret rejects a secret that is set but too short. An empty secret is allowed here; it means
// authentication is off.
func checkSessionSecret(secret string) error {
	return checkSecret("session secret", secret)
}

// checkSecret rejects a secret that is set but shorter than minSecretLen.
func checkSecret(what, secret string) error {
	if secret != "" && len(secret) < minSecretLen {
		return fmt.Errorf("%s is %d bytes, want at least %d (try: openssl rand -hex 32)", what, len(secret), minSecretLen)
	}
	return nil
}

// envInt64OrDefault reads an integer env var, falling back to def when it is unset or not a number.
func envInt64OrDefault(key string, def int64) int64 {
	if v, err := strconv.ParseInt(env(key), 10, 64); err == nil {
		return v
	}
	return def
}

// envBool reads a boolean env var; unset or unparsable is false.
func envBool(key string) bool {
	v, err := strconv.ParseBool(env(key))
	return err == nil && v
}

// envBoolOrDefault reads a boolean env var, falling back to def when it is unset or unparsable.
func envBoolOrDefault(key string, def bool) bool {
	if v, err := strconv.ParseBool(env(key)); err == nil {
		return v
	}
	return def
}

// checkExposure refuses to serve without a login on addresses other hosts can reach. Without a session secret
// every caller is an admin who can spend judge budget and change roles, so that has to be asked for (--no-auth),
// not arrive by leaving a setting out; an empty secret from a Secret key that was never filled in lands here too.
func checkExposure(secret string, noAuth bool, addrs ...string) error {
	if secret != "" {
		if noAuth {
			return fmt.Errorf("--no-auth contradicts --session-secret: choose one")
		}
		return nil
	}
	if noAuth {
		return nil
	}
	for _, a := range addrs {
		if !isLoopbackAddr(a) {
			return fmt.Errorf("refusing to listen on %q without a login: set --session-secret (EGO_SESSION_SECRET), or --no-auth (EGO_NO_AUTH=true) to serve without one, or listen on 127.0.0.1", a)
		}
	}
	return nil
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
