package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
)

// The sign-ins of MCP clients (mcpoauth.go): hashes of their tokens, never the tokens.
func ensureMCPGrantSchema(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS mcp_grants (grant_id TEXT PRIMARY KEY, data TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("creating the mcp_grants table: %w", err)
	}
	return nil
}

func (s *SQLiteStore) listMCPGrants() ([]*mcpGrant, error) {
	rows, err := s.db.Query(`SELECT data FROM mcp_grants`)
	if err != nil {
		return nil, fmt.Errorf("reading MCP sign-ins: %w", err)
	}
	defer rows.Close()
	var out []*mcpGrant
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		g := &mcpGrant{}
		if err := json.Unmarshal([]byte(raw), g); err != nil {
			return nil, fmt.Errorf("reading an MCP sign-in: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// saveMCPGrant writes g (when given) and removes the dropped ids, in one transaction.
func (s *SQLiteStore) saveMCPGrant(g *mcpGrant, dropped []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("saving an MCP sign-in: %w", err)
	}
	defer tx.Rollback()
	for _, id := range dropped {
		if _, err := tx.Exec(`DELETE FROM mcp_grants WHERE grant_id = ?`, id); err != nil {
			return fmt.Errorf("removing an MCP sign-in: %w", err)
		}
	}
	if g != nil {
		raw, err := json.Marshal(g)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO mcp_grants (grant_id, data) VALUES (?, ?)`, g.ID, string(raw)); err != nil {
			return fmt.Errorf("saving an MCP sign-in: %w", err)
		}
	}
	return tx.Commit()
}
