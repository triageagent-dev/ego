package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
	"github.com/triageagent-dev/ego/internal/online"
)

// The golden set's tables (docs/golden.md). golden_cases holds the cases, one per session, with the conversation in
// data so a case outlives its trace; golden_scores the scores of every replay. A case is kept until a person
// removes it or its (tenant, kind) is over golden.maxCases; the scores of old versions are pruned with the online rows (PruneOnline).

func ensureGoldenSchema(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS golden_cases (
			case_id TEXT PRIMARY KEY,
			tenant TEXT NOT NULL,
			kind TEXT NOT NULL,
			session_id TEXT NOT NULL UNIQUE,
			good INTEGER NOT NULL,
			created_ms INTEGER NOT NULL,
			updated_ms INTEGER NOT NULL,
			data TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_golden_cases_series ON golden_cases(tenant, kind, updated_ms)`,
		`CREATE TABLE IF NOT EXISTS golden_scores (
			session_id TEXT NOT NULL,
			metric TEXT NOT NULL,
			case_id TEXT NOT NULL,
			tenant TEXT NOT NULL,
			kind TEXT NOT NULL,
			version TEXT NOT NULL,
			score REAL NOT NULL,
			at_ms INTEGER NOT NULL,
			PRIMARY KEY (session_id, metric)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_golden_scores_series ON golden_scores(tenant, kind, at_ms)`,
		// For pruneGoldenScores, which reads and deletes by version.
		`CREATE INDEX IF NOT EXISTS idx_golden_scores_version ON golden_scores(tenant, kind, version, at_ms)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("creating golden set schema: %w", err)
		}
	}
	return nil
}

// UpsertGoldenCase writes a case with its conversation.
func (s *SQLiteStore) UpsertGoldenCase(c *online.GoldenCase) error {
	b, err := json.Marshal(c.GoldenData)
	if err != nil {
		return err
	}
	good := 0
	if c.Good {
		good = 1
	}
	_, err = s.db.Exec(`INSERT INTO golden_cases (case_id, tenant, kind, session_id, good, created_ms, updated_ms, data)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(case_id) DO UPDATE SET good = excluded.good, updated_ms = excluded.updated_ms, data = excluded.data`,
		c.ID, c.Tenant, c.Kind, c.SessionID, good, c.CreatedAt.UnixMilli(), c.UpdatedAt.UnixMilli(), string(b))
	return s.announce(topicQuality, err)
}

func scanGoldenCase(row interface{ Scan(...any) error }) (*online.GoldenCase, error) {
	var c online.GoldenCase
	var good int
	var created, updated int64
	var data string
	if err := row.Scan(&c.ID, &c.Tenant, &c.Kind, &c.SessionID, &good, &created, &updated, &data); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(data), &c.GoldenData); err != nil {
		return nil, fmt.Errorf("golden case %s: %w", c.ID, err)
	}
	c.Good = good != 0
	c.CreatedAt, c.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
	return &c, nil
}

const (
	goldenCaseColumns  = `case_id, tenant, kind, session_id, good, created_ms, updated_ms, data`
	goldenLightColumns = `case_id, tenant, kind, session_id, good, created_ms, updated_ms, json_remove(data, '$.conversation')`
)

// goldenKey is a case's id and tenant, for choosing the cases a role may read before any is loaded.
type goldenKey struct{ ID, Tenant string }

// GoldenCaseKeys lists every case's id and tenant, last updated first; an empty kind takes every kind, and tenant
// narrows to one when named is true (the empty tenant is a tenant: sessions sent with no tenant label).
func (s *SQLiteStore) GoldenCaseKeys(tenant string, named bool, kind string) ([]goldenKey, error) {
	q, args := `SELECT case_id, tenant FROM golden_cases WHERE 1=1`, []any{}
	if named {
		q += ` AND tenant = ?`
		args = append(args, tenant)
	}
	if kind != "" {
		q += ` AND kind = ?`
		args = append(args, kind)
	}
	rows, err := s.db.Query(q+` ORDER BY updated_ms DESC, case_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []goldenKey
	for rows.Next() {
		var k goldenKey
		if err := rows.Scan(&k.ID, &k.Tenant); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// GoldenCaseLight returns one case by id without its conversation.
func (s *SQLiteStore) GoldenCaseLight(id string) (*online.GoldenCase, bool, error) {
	c, err := scanGoldenCase(s.db.QueryRow(`SELECT `+goldenLightColumns+` FROM golden_cases WHERE case_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return c, err == nil, err
}

// GoldenSeriesCases lists every case of one (tenant, kind) without its conversation, for a comparison.
func (s *SQLiteStore) GoldenSeriesCases(tenant, kind string) ([]*online.GoldenCase, error) {
	rows, err := s.db.Query(`SELECT `+goldenLightColumns+` FROM golden_cases WHERE tenant = ? AND kind = ? ORDER BY updated_ms DESC, case_id`, tenant, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*online.GoldenCase
	for rows.Next() {
		c, err := scanGoldenCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GoldenCase returns one case by id, with its conversation.
func (s *SQLiteStore) GoldenCase(id string) (*online.GoldenCase, bool, error) {
	c, err := scanGoldenCase(s.db.QueryRow(`SELECT `+goldenCaseColumns+` FROM golden_cases WHERE case_id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return c, err == nil, err
}

// GoldenCaseOfSession returns the case made of a session, with its conversation.
func (s *SQLiteStore) GoldenCaseOfSession(sessionID string) (*online.GoldenCase, bool, error) {
	c, err := scanGoldenCase(s.db.QueryRow(`SELECT `+goldenCaseColumns+` FROM golden_cases WHERE session_id = ?`, sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return c, err == nil, err
}

// GoldenCases lists cases, last updated first; an empty tenant or kind takes every one. whole keeps the
// conversations.
func (s *SQLiteStore) GoldenCases(tenant, kind string, limit int, whole bool) ([]*online.GoldenCase, error) {
	// A listing leaves the conversations in the database: they are most of a case's size.
	cols := goldenCaseColumns
	if !whole {
		cols = goldenLightColumns
	}
	q, args := `SELECT `+cols+` FROM golden_cases WHERE 1=1`, []any{}
	if tenant != "" {
		q += ` AND tenant = ?`
		args = append(args, tenant)
	}
	if kind != "" {
		q += ` AND kind = ?`
		args = append(args, kind)
	}
	rows, err := s.db.Query(q+` ORDER BY updated_ms DESC, case_id LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*online.GoldenCase{}
	for rows.Next() {
		c, err := scanGoldenCase(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// goldenSeries is one (tenant, kind) that has cases.
type goldenSeries struct {
	Tenant, Kind string
	Cases, Good  int
	UpdatedMs    int64
}

// GoldenSeries counts the cases of every (tenant, kind).
func (s *SQLiteStore) GoldenSeries() ([]goldenSeries, error) {
	rows, err := s.db.Query(`SELECT tenant, kind, COUNT(*), SUM(good), MAX(updated_ms) FROM golden_cases
		GROUP BY tenant, kind ORDER BY tenant, kind`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []goldenSeries
	for rows.Next() {
		var g goldenSeries
		if err := rows.Scan(&g.Tenant, &g.Kind, &g.Cases, &g.Good, &g.UpdatedMs); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// DeleteGoldenCase removes a case and the scores of its replays.
func (s *SQLiteStore) DeleteGoldenCase(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM golden_scores WHERE case_id = ?`, `DELETE FROM golden_cases WHERE case_id = ?`} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return s.announce(topicQuality, tx.Commit())
}

// TrimGoldenCases keeps the newest max cases of one (tenant, kind) and removes the rest with their scores.
func (s *SQLiteStore) TrimGoldenCases(tenant, kind string, max int) error {
	rows, err := s.db.Query(`SELECT case_id FROM golden_cases WHERE tenant = ? AND kind = ?
		ORDER BY updated_ms DESC, case_id LIMIT -1 OFFSET ?`, tenant, kind, max)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.DeleteGoldenCase(id); err != nil {
			return err
		}
	}
	return nil
}

// InsertGoldenScores writes the scores of one replay.
func (s *SQLiteStore) InsertGoldenScores(tenant, kind string, scores []online.GoldenScore) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, sc := range scores {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO golden_scores (session_id, metric, case_id, tenant, kind, version, score, at_ms)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, sc.SessionID, sc.Metric, sc.CaseID, tenant, kind, sc.Version, sc.Score, sc.At.UnixMilli()); err != nil {
			return err
		}
	}
	return s.announce(topicQuality, tx.Commit())
}

// GoldenScores returns the replay scores of one (tenant, kind), oldest first.
func (s *SQLiteStore) GoldenScores(tenant, kind string) ([]online.GoldenScore, error) {
	rows, err := s.db.Query(`SELECT case_id, session_id, version, metric, score, at_ms FROM golden_scores
		WHERE tenant = ? AND kind = ? ORDER BY at_ms`, tenant, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []online.GoldenScore
	for rows.Next() {
		var g online.GoldenScore
		var at int64
		if err := rows.Scan(&g.CaseID, &g.SessionID, &g.Version, &g.Metric, &g.Score, &at); err != nil {
			return nil, err
		}
		g.At = time.UnixMilli(at).UTC()
		out = append(out, g)
	}
	return out, rows.Err()
}

// GoldenReplaysSince counts the replays of one tenant scored since sinceMs: by their records, and by their scores for a
// session whose record is the live series'.
func (s *SQLiteStore) GoldenReplaysSince(tenant string, sinceMs int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM (
		SELECT session_id FROM online_evals WHERE lane = 'golden' AND tenant = ?1 AND at_ms >= ?2
		UNION SELECT session_id FROM golden_scores WHERE tenant = ?1 AND at_ms >= ?2)`, tenant, sinceMs).Scan(&n)
	return n, err
}

// ExtendOnlineEval adds a later scoring's turns and spend to a session's record, leaving its scores as they are.
func (s *SQLiteStore) ExtendOnlineEval(sessionID string, invocations int, spent online.Cost) error {
	_, err := s.db.Exec(`UPDATE online_evals SET invocations = ?, judge_tokens = judge_tokens + ?, jev_calls = jev_calls + ?
		WHERE session_id = ?`, invocations, spent.JudgeTokens, spent.JevCalls, sessionID)
	return s.announce(topicQuality, err)
}

// GoldenReferences returns the good cases of exactly one (tenant, kind) with their conversations, last updated first:
// at most limit of them, and no more than fit in maxBytes as stored (always the first).
func (s *SQLiteStore) GoldenReferences(tenant, kind string, limit, maxBytes int) ([]*online.GoldenCase, error) {
	rows, err := s.db.Query(`SELECT length(CAST(data AS BLOB)), `+goldenCaseColumns+` FROM golden_cases WHERE tenant = ? AND kind = ? AND good = 1
		ORDER BY updated_ms DESC, case_id LIMIT ?`, tenant, kind, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*online.GoldenCase
	size := 0
	for rows.Next() {
		var n int
		c, err := scanGoldenCase(sized{rows, &n})
		if err != nil {
			return nil, err
		}
		if size += n; size > maxBytes && len(out) > 0 {
			logx.Warnf("golden: the eval set of %s/%s is cut to its %d cases updated last (%d MB)", tenant, kind, len(out), maxBytes>>20)
			break
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// sized scans a row whose first column is the stored size of the case that follows.
type sized struct {
	row interface{ Scan(...any) error }
	n   *int
}

func (s sized) Scan(dest ...any) error { return s.row.Scan(append([]any{s.n}, dest...)...) }
