package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
)

// DefaultTenantAttr is the span attribute that carries a span's tenant label when --usage-tenant-attr names no
// other. A sender labels its spans; ego never trusts a label beyond the sender's own namespace.
const DefaultTenantAttr = "ego.tenant"

// TenantNameAttr is the span (or resource) attribute a sender uses to say what its tenant is called; ego keeps it as the
// tenant's display name when nobody has named the tenant yet.
const TenantNameAttr = "ego.tenant.name"

// defaultTenantLabel names the tenant of a sender's spans that carry no label.
const defaultTenantLabel = "default"

var senderIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Tenants. A sender is whoever holds an ingest token: a core, an agent, a plain OpenTelemetry exporter. One sender
// can send many tenants, each named by the label on its spans. The tenant key is "<sender>/<label>", so two senders
// that both send a tenant called "acme" have two different tenants. Spans sent with the shared --otlp-token-file belong to
// no named sender: their key is the bare label.
//
// A grant (a role binding or a token's scope) names tenants by key, "<sender>/*" for every tenant of a sender, or "*"
// for all of them.

// tenantKey is the key of a tenant label sent by sender ("" for the shared token).
func tenantKey(sender, label string) string {
	if sender == "" {
		return label
	}
	if label == "" {
		label = defaultTenantLabel
	}
	return sender + "/" + label
}

// tenantPatternMatches reports whether grant pattern p covers tenant key k.
func tenantPatternMatches(p, k string) bool {
	switch {
	case p == "*":
		return true
	case p == k:
		return true
	case strings.HasSuffix(p, "/*"):
		return strings.HasPrefix(k, strings.TrimSuffix(p, "*"))
	}
	return false
}

// ParseTenantList validates a comma-separated list of tenant grants: "*", "<sender>/*", "<sender>/<label>" or a bare
// label (for sessions from the shared token). It is used by the --tenants flag of mint-token.
func ParseTenantList(s string) ([]string, error) {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if err := validTenantPattern(p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func validTenantPattern(p string) error {
	if p == "*" {
		return nil
	}
	if strings.ContainsAny(p, " \t\n,|") {
		return fmt.Errorf("invalid tenant %q: no spaces, commas or bars", p)
	}
	if i := strings.Index(p, "/"); i >= 0 {
		if !senderIDPattern.MatchString(p[:i]) || p[i+1:] == "" {
			return fmt.Errorf("invalid tenant %q: want <sender>/<tenant>, <sender>/* or *", p)
		}
	}
	return nil
}

// Sender is one ingest identity.
type Sender struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	CreatedAt string `json:"createdAt"`
}

// SenderToken is the metadata of an ingest token; the token itself is shown once, when it is created.
type SenderToken struct {
	ID     string `json:"id"`
	Sender string `json:"sender"`
	Label  string `json:"label,omitempty"`
	// Tenant binds the token to one tenant of its sender: whatever label the spans carry, they belong to this tenant,
	// and the token reads this tenant only. Empty leaves the sender's spans to label themselves.
	Tenant string `json:"tenant,omitempty"`
	// MCP lets the token also read over /mcp, as a member limited to its sender (or its tenant). A token that only
	// sends traces has it off, so a leaked exporter credential cannot read sessions, prompts and responses back.
	// Tokens minted before the field existed keep the access they had.
	MCP       bool   `json:"mcp"`
	CreatedAt string `json:"createdAt"`
}

type senderTokenRecord struct {
	SenderToken
	hash string
}

// SenderStore holds the senders and their ingest tokens: in memory always, and in SQLite when an archive is
// configured. Tokens are kept as SHA-256 hashes; a presented token is hashed and looked up.
type SenderStore struct {
	mu      sync.Mutex
	senders map[string]Sender
	tokens  map[string]senderTokenRecord // by token id
	byHash  map[string]string            // token hash -> token id
	retired map[string]bool              // ids of deleted senders, never handed out again
	archive *SQLiteStore
}

func NewSenderStore(archive *SQLiteStore) (*SenderStore, error) {
	s := &SenderStore{
		senders: map[string]Sender{}, tokens: map[string]senderTokenRecord{}, byHash: map[string]string{}, retired: map[string]bool{}, archive: archive,
	}
	if archive == nil {
		return s, nil
	}
	senders, tokens, err := archive.loadSenders()
	if err != nil {
		return nil, fmt.Errorf("loading senders: %w", err)
	}
	if s.retired, err = archive.loadRetiredSenders(); err != nil {
		return nil, fmt.Errorf("loading retired senders: %w", err)
	}
	for _, t := range senders {
		s.senders[t.ID] = t
	}
	for _, t := range tokens {
		s.tokens[t.ID] = t
		s.byHash[t.hash] = t.ID
	}
	return s, nil
}

func hashSenderToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// HasTokens reports whether any sender has an ingest token, which makes ingest require one.
func (s *SenderStore) HasTokens() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tokens) > 0
}

// Resolve returns the token a presented ingest token is: its sender, and the tenant it is bound to ("" when none).
func (s *SenderStore) Resolve(token string) (SenderToken, bool) {
	if s == nil || token == "" {
		return SenderToken{}, false
	}
	h := hashSenderToken(token)
	s.mu.Lock()
	defer s.mu.Unlock()
	id, found := s.byHash[h]
	if !found {
		return SenderToken{}, false
	}
	return s.tokens[id].SenderToken, true
}

// maxLabelLen bounds a tenant label, in characters.
const maxLabelLen = 128

// cleanLabel makes a tenant label sent on spans safe to build keys and session ids from: letters, digits and . _ - @ +
// stay, every other character (a colon, slash, bar, star, space, control or format character, the index separator)
// becomes an underscore, and the label is cut at maxLabelLen. A key is "<sender>/<label>" and a session id
// "<sender>:<label>:<name>", so a label that could hold "/", ":" or the separator would name another sender's or
// tenant's key.
func cleanLabel(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxLabelLen {
			break
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._-@+", r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		n++
	}
	return b.String()
}

// cleanIdentity drops the control and format characters (the index separator among them) from an agent or model
// name, which is listed in the session index and shown beside sessions.
func cleanIdentity(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return -1
		}
		return r
	}, s)
}

// ValidTenantLabel checks the label a token is bound to: the part of a tenant key after "<sender>/". It must be
// what cleanLabel would leave unchanged, so it can neither be "*" nor hold a "/" or a ":".
func ValidTenantLabel(label string) error {
	if label == "" || cleanLabel(label) != label {
		return fmt.Errorf("tenant must be 1-%d letters, digits or . _ - @ + (no spaces, slashes, colons or stars)", maxLabelLen)
	}
	return nil
}

func (s *SenderStore) List() []Sender {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Sender, 0, len(s.senders))
	for _, t := range s.senders {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *SenderStore) Exists(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.senders[id]
	return ok
}

// Create adds a sender. The id is a lowercase slug, since it prefixes the ids of the sender's sessions and the keys
// of its tenants.
func (s *SenderStore) Create(id, name string) (Sender, error) {
	if !senderIDPattern.MatchString(id) {
		return Sender{}, fmt.Errorf("sender id must be lowercase letters, digits and dashes, 1 to 63 characters, starting with a letter or digit")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.senders[id]; ok {
		return Sender{}, fmt.Errorf("sender %q already exists", id)
	}
	if s.retired[id] {
		return Sender{}, fmt.Errorf("sender id %q was used by a deleted sender; its sessions and grants still carry it, so pick a new id", id)
	}
	t := Sender{ID: id, Name: strings.TrimSpace(name), CreatedAt: nowRFC3339()}
	if s.archive != nil {
		if err := s.archive.saveSender(t); err != nil {
			return Sender{}, err
		}
	}
	s.senders[id] = t
	return t, nil
}

// Delete removes a sender and its tokens. Its sessions stay, visible to unrestricted roles, and its id is retired.
func (s *SenderStore) Delete(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.senders[id]; !ok {
		return false, nil
	}
	if s.archive != nil {
		if err := s.archive.deleteSender(id); err != nil {
			return false, err
		}
	}
	delete(s.senders, id)
	s.retired[id] = true
	for tid, t := range s.tokens {
		if t.Sender == id {
			delete(s.byHash, t.hash)
			delete(s.tokens, tid)
		}
	}
	return true, nil
}

// NewToken mints an ingest token for sender and returns it; it is not stored in clear and cannot be shown again.
func (s *SenderStore) NewToken(sender, label, tenant string, mcp bool) (token string, meta SenderToken, err error) {
	if tenant != "" {
		if err := ValidTenantLabel(tenant); err != nil {
			return "", SenderToken{}, err
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", SenderToken{}, err
	}
	token = "egs_" + base64.RawURLEncoding.EncodeToString(buf)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.senders[sender]; !ok {
		return "", SenderToken{}, fmt.Errorf("sender %q does not exist", sender)
	}
	rec := senderTokenRecord{
		SenderToken: SenderToken{ID: newRandomID("st"), Sender: sender, Label: strings.TrimSpace(label), Tenant: tenant, MCP: mcp, CreatedAt: nowRFC3339()},
		hash:        hashSenderToken(token),
	}
	if s.archive != nil {
		if err := s.archive.saveSenderToken(rec); err != nil {
			return "", SenderToken{}, err
		}
	}
	s.tokens[rec.ID] = rec
	s.byHash[rec.hash] = rec.ID
	return token, rec.SenderToken, nil
}

func (s *SenderStore) Tokens(sender string) []SenderToken {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []SenderToken{}
	for _, t := range s.tokens {
		if t.Sender == sender {
			out = append(out, t.SenderToken)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

// RevokeToken deletes one token of sender.
func (s *SenderStore) RevokeToken(sender, tokenID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tokens[tokenID]
	if !ok || t.Sender != sender {
		return false, nil
	}
	if s.archive != nil {
		if err := s.archive.deleteSenderToken(tokenID); err != nil {
			return false, err
		}
	}
	delete(s.byHash, t.hash)
	delete(s.tokens, tokenID)
	return true, nil
}
