package api

import (
	"os"
	"strings"
	"sync"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
)

// secretFileRecheck is how often a SecretFile looks at its file again.
const secretFileRecheck = 10 * time.Second

// SecretFile is a secret read from a file and read again when the file changes, so a new version written to the
// secret store (a mounted Kubernetes Secret or Secret Manager file, updated in place by the kubelet or the CSI
// driver) reaches a running server without a restart. A file that cannot be read, or reads empty, keeps the last
// value, so a rotation caught half-written does not leave the server without its secret.
type SecretFile struct {
	path string

	mu      sync.Mutex
	val     string
	mod     time.Time
	size    int64
	checked time.Time
	now     func() time.Time
}

// NewSecretFile is the secret in path, starting from value (what the caller read at start). An empty path is a
// fixed value.
func NewSecretFile(path, value string) *SecretFile {
	s := &SecretFile{path: path, val: value, now: time.Now}
	if path != "" {
		if fi, err := os.Stat(path); err == nil {
			s.mod, s.size = fi.ModTime(), fi.Size()
		}
		s.checked = s.now()
	}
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
	fi, err := os.Stat(s.path)
	if err != nil || (fi.ModTime().Equal(s.mod) && fi.Size() == s.size) {
		return s.val
	}
	b, err := os.ReadFile(s.path)
	if v := strings.TrimRight(string(b), "\r\n"); err == nil && v != "" {
		if v != s.val {
			logx.Infof("secret file %s changed: the new value is in use", s.path)
		}
		s.val, s.mod, s.size = v, fi.ModTime(), fi.Size()
	}
	return s.val
}
