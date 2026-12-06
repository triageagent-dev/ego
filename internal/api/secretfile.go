package api

import (
	"os"
	"strings"
	"sync"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
)

// secretFileRecheck is how often a SecretFile reads its file again.
const secretFileRecheck = 10 * time.Second

// SecretFile is a secret read from a file and read again every secretFileRecheck, so a new version written to the
// secret store (a mounted Kubernetes Secret or Secret Manager file, updated in place by the kubelet or the CSI
// driver) reaches a running server without a restart. The file is read whole each time (a secret is a few bytes),
// so a rewrite of the same size within one mtime tick or a symlink swap is never missed. A file that cannot be read,
// reads empty or fails valid keeps the last good value, and says so in the log once until it reads well again.
type SecretFile struct {
	path  string
	valid func(string) bool

	mu      sync.Mutex
	val     string
	checked time.Time
	failing bool
	now     func() time.Time
}

// NewSecretFile is the secret in path, starting from value (what the caller read and checked at start). valid, when
// set, must accept a new value before it replaces the last one. An empty path is a fixed value.
func NewSecretFile(path, value string, valid func(string) bool) *SecretFile {
	s := &SecretFile{path: path, val: value, valid: valid, now: time.Now}
	s.checked = s.now()
	return s
}

// Value is the secret as the file now holds it; "" for a nil SecretFile.
func (s *SecretFile) Value() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" || s.now().Sub(s.checked) < secretFileRecheck {
		return s.val
	}
	s.checked = s.now()
	b, err := os.ReadFile(s.path)
	v := strings.TrimRight(string(b), "\r\n")
	var why string
	switch {
	case err != nil:
		why = err.Error()
	case v == "":
		why = "the file is empty"
	case s.valid != nil && !s.valid(v):
		why = "the new value is not a valid secret"
	}
	if why != "" {
		if !s.failing {
			logx.Warnf("secret file %s: %s; keeping the last good value", s.path, why)
			s.failing = true
		}
		return s.val
	}
	if s.failing {
		logx.Infof("secret file %s reads again", s.path)
		s.failing = false
	}
	if v != s.val {
		logx.Infof("secret file %s changed: the new value is in use", s.path)
		s.val = v
	}
	return s.val
}
