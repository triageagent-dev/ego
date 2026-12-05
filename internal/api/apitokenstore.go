package api

import (
	"database/sql"

	"encoding/json"
	"fmt"
	"github.com/triageagent-dev/ego/internal/logx"
	"sort"
	"strings"
	"time"
)

// mintedToken is what ego keeps of an API token an admin minted over REST or MCP: never the token, only what says
// which it is and who made it. The list is what an operator searches and revokes from, and the minter is what a
// revocation of that person reaches.
type mintedToken struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Role      Role     `json:"role"`
	Tenants   []string `json:"tenants"`
	Minter    string   `json:"minter"`
	IssuedAt  int64    `json:"issuedAt"`
	ExpiresAt int64    `json:"expiresAt"`
}

func ensureAPITokensSchema(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS api_tokens (token_id TEXT PRIMARY KEY, data TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("creating the api_tokens table: %w", err)
	}
	return nil
}

func (s *SQLiteStore) saveMintedToken(m mintedToken) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO api_tokens (token_id, data) VALUES (?, ?)`, m.ID, string(raw)); err != nil {
		return fmt.Errorf("saving a minted API token: %w", err)
	}
	return nil
}

func (s *SQLiteStore) dropMintedTokens(ids []string) error {
	for _, id := range ids {
		if _, err := s.db.Exec(`DELETE FROM api_tokens WHERE token_id = ?`, id); err != nil {
			return fmt.Errorf("removing an expired API token: %w", err)
		}
	}
	return nil
}

func (s *SQLiteStore) listMintedTokens() ([]mintedToken, error) {
	rows, err := s.db.Query(`SELECT data FROM api_tokens`)
	if err != nil {
		return nil, fmt.Errorf("reading minted API tokens: %w", err)
	}
	defer rows.Close()
	var out []mintedToken
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var m mintedToken
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return nil, fmt.Errorf("reading a minted API token: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// recordMint keeps m in the list. Expired entries go at the same time.
func (r *revocations) recordMint(m mintedToken) error {
	if r == nil {
		return nil
	}
	m.Minter = strings.ToLower(m.Minter)
	now := time.Now().Unix()
	r.mu.Lock()
	defer r.mu.Unlock()
	var expired []string
	for id, have := range r.minted {
		if have.ExpiresAt <= now {
			expired = append(expired, id)
		}
	}
	// Stored first: a token that could not be stored is not handed out, so it must not be listed either.
	if r.archive != nil {
		// Cleanup first and never fatal: the save is what decides whether the token is handed out, so a token in the
		// store is always one that was.
		if err := r.archive.dropMintedTokens(expired); err != nil {
			logx.Warnf("api tokens: removing expired entries: %v", err)
			expired = nil
		}
		if err := r.archive.saveMintedToken(m); err != nil {
			return err
		}
	}
	for _, id := range expired {
		delete(r.minted, id)
	}
	r.minted[m.ID] = m
	return nil
}

// mintedTokenView is one entry of the list as an admin sees it.
type mintedTokenView struct {
	mintedToken
	Revoked bool `json:"revoked"`
}

// listMinted is the unexpired API tokens minted over REST or MCP, newest first, each with whether it is revoked (by
// its id, or because its minter was).
func (r *revocations) listMinted() []mintedTokenView {
	if r == nil {
		return []mintedTokenView{}
	}
	now := time.Now().Unix()
	r.mu.Lock()
	out := make([]mintedTokenView, 0, len(r.minted))
	for _, m := range r.minted {
		if m.ExpiresAt > now {
			out = append(out, mintedTokenView{mintedToken: m, Revoked: r.revokedLocked(authToken{ID: m.ID, Username: m.Name, IssuedAt: m.IssuedAt})})
		}
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].IssuedAt > out[j].IssuedAt })
	return out
}

// isMinted reports whether id is a token in the list.
func (r *revocations) isMinted(id string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.minted[id]
	return ok
}
