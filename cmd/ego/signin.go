package main

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/triageagent-dev/ego/internal/api"
)

// parseSignIn reads one --github-sign-in value, "key=value,key=value". Its errors name keys only, never a value:
// someone may put a secret where a file's path belongs.
func parseSignIn(spec string) (api.GitHubSignIn, error) {
	var s api.GitHubSignIn
	var idFile, secretFile string
	fields := map[string]*string{
		"name": &s.Name, "org": &s.Org, "label": &s.Label,
		"client-id": &s.ClientID, "client-id-file": &idFile, "client-secret-file": &secretFile,
	}
	for _, part := range strings.Split(spec, ",") {
		key, value, ok := strings.Cut(part, "=")
		field := fields[strings.TrimSpace(key)]
		if !ok || field == nil {
			return s, errors.New("takes name=, org=, label=, client-id=, client-id-file= and client-secret-file=, separated by commas")
		}
		*field = strings.TrimSpace(value)
	}
	if secretFile == "" {
		return s, fmt.Errorf("sign-in %q: client-secret-file is required", s.Name)
	}
	// A path that cannot be read is not repeated: it may be the secret itself.
	read := func(key, path string) (string, error) {
		v, err := secretFromFile(key, path)
		var unread *fs.PathError
		if errors.As(err, &unread) {
			return "", fmt.Errorf("sign-in %q: %s: cannot read the file: %w", s.Name, key, unread.Err)
		}
		return v, err
	}
	secret, err := read("client-secret-file", secretFile)
	if err != nil {
		return s, err
	}
	s.ClientSecret, s.SecretFile = secret, api.NewSecretFile(secretFile, secret, nil)
	if idFile != "" {
		if s.ClientID, err = read("client-id-file", idFile); err != nil {
			return s, err
		}
	}
	return s, nil
}
