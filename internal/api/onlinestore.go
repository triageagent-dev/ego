package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/triageagent-dev/ego/internal/online"
)

// See docs/online-evaluation.md.

func ensureOnlineSchema(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS online_evals (
			session_id TEXT PRIMARY KEY,
			trace_id TEXT NOT NULL,
			at_ms INTEGER NOT NULL,
			tenant TEXT NOT NULL,
			kind TEXT NOT NULL,
			service TEXT NOT NULL,
			profile TEXT NOT NULL,
			lane TEXT NOT NULL,
			reasons TEXT NOT NULL,
			judge_tokens INTEGER NOT NULL,
			jev_calls INTEGER NOT NULL,
			run_id TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_online_evals_at ON online_evals(at_ms)`,
		// A tenant-limited run is visible through the sessions scored in it, a join on run_id.
		`CREATE INDEX IF NOT EXISTS idx_online_evals_run ON online_evals(run_id)`,
		`CREATE TABLE IF NOT EXISTS online_scores (
			session_id TEXT NOT NULL,
			at_ms INTEGER NOT NULL,
			tenant TEXT NOT NULL,
			kind TEXT NOT NULL,
			version TEXT NOT NULL,
			model TEXT NOT NULL,
			metric TEXT NOT NULL,
			score REAL,
			status TEXT NOT NULL,
			PRIMARY KEY (session_id, metric)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_online_scores_at ON online_scores(at_ms)`,
		`CREATE TABLE IF NOT EXISTS online_alerts (
			alert_id TEXT PRIMARY KEY,
			status TEXT NOT NULL,
			updated_ms INTEGER NOT NULL,
			data TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_online_alerts_status ON online_alerts(status, updated_ms)`,
		`CREATE TABLE IF NOT EXISTS online_findings (
			finding_id TEXT PRIMARY KEY,
			tenant TEXT NOT NULL,
			kind TEXT NOT NULL,
			metric TEXT NOT NULL,
			state TEXT NOT NULL,
			alert_id TEXT NOT NULL,
			created_ms INTEGER NOT NULL,
			updated_ms INTEGER NOT NULL,
			data TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_online_findings_state ON online_findings(state, updated_ms)`,
		`CREATE INDEX IF NOT EXISTS idx_online_findings_alert ON online_findings(alert_id)`,
		`CREATE TABLE IF NOT EXISTS online_corrections (
			correction_id TEXT PRIMARY KEY,
			tenant TEXT NOT NULL,
			kind TEXT NOT NULL,
			metric TEXT NOT NULL,
			finding_id TEXT NOT NULL,
			version TEXT NOT NULL,
			state TEXT NOT NULL,
			created_ms INTEGER NOT NULL,
			verified_ms INTEGER NOT NULL,
			data TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_online_corrections_state ON online_corrections(state, created_ms)`,
		`CREATE INDEX IF NOT EXISTS idx_online_corrections_finding ON online_corrections(finding_id)`,
		`CREATE TABLE IF NOT EXISTS online_labels (
			label_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			tenant TEXT NOT NULL,
			kind TEXT NOT NULL,
			metric TEXT NOT NULL,
			judge_score REAL NOT NULL,
			verdict TEXT NOT NULL,
			score REAL,
			note TEXT NOT NULL,
			"by" TEXT NOT NULL,
			created_ms INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_online_labels_metric ON online_labels(metric, created_ms)`,
		`CREATE INDEX IF NOT EXISTS idx_online_labels_session ON online_labels(session_id)`,
		// The score of record joins each score with its newest label (truthFrom).
		`CREATE INDEX IF NOT EXISTS idx_online_labels_truth ON online_labels(session_id, metric, created_ms)`,
		`CREATE TABLE IF NOT EXISTS online_state (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		// The prices an admin set for models (usage views apply them over the built-in list); one row a model, so a
		// price is one UPDATE.
		`CREATE TABLE IF NOT EXISTS model_prices (
			model TEXT PRIMARY KEY,
			input_per_million REAL NOT NULL,
			output_per_million REAL NOT NULL,
			cache_read_factor REAL,
			cache_write_factor REAL
		)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("creating online evaluation schema: %w", err)
		}
	}
	// How many invocations the score covered, so a session that grows after its score is scored again.
	if err := addColumn(db, "online_evals", "invocations", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	// Which judge made each score (online.Profile.JudgeOf), so a verification compares like with like.
	return addColumn(db, "online_scores", "judge", "TEXT NOT NULL DEFAULT ''")
}

type onlineEvalRow struct {
	SessionID   string
	TraceID     string
	AtMs        int64
	Tenant      string
	Kind        string
	Service     string
	Profile     string
	Lane        string
	Reasons     string
	JudgeTokens int64
	JevCalls    int64
	RunID       string
	// Invocations the score covered.
	Invocations int
}

// laneGolden marks the record of a golden replay: scored, but no part of the live series, the samples or the caps.
const laneGolden = "golden"

type onlineScoreRow struct {
	Metric string
	Score  *float64
	Status string
	// Judge is the scoring profile's JudgeOf(Metric).
	Judge string
}

// InsertOnlineEval writes one scored session and its scores.
func (s *SQLiteStore) InsertOnlineEval(e onlineEvalRow, version, model string, scores []onlineScoreRow) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer holdTimer("InsertOnlineEval")()
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR REPLACE INTO online_evals
		(session_id, trace_id, at_ms, tenant, kind, service, profile, lane, reasons, judge_tokens, jev_calls, run_id, invocations)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.SessionID, e.TraceID, e.AtMs, e.Tenant, e.Kind, e.Service, e.Profile, e.Lane, e.Reasons,
		e.JudgeTokens, e.JevCalls, e.RunID, e.Invocations); err != nil {
		return err
	}
	// A session scored again replaces its scores: a metric its profile no longer has would otherwise linger.
	if _, err := tx.Exec(`DELETE FROM online_scores WHERE session_id = ?`, e.SessionID); err != nil {
		return err
	}
	for _, sc := range scores {
		var score sql.NullFloat64
		if sc.Score != nil {
			score = sql.NullFloat64{Float64: *sc.Score, Valid: true}
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO online_scores
			(session_id, at_ms, tenant, kind, version, model, metric, score, status, judge)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.SessionID, e.AtMs, e.Tenant, e.Kind, version, model, sc.Metric, score, sc.Status, sc.Judge); err != nil {
			return err
		}
	}
	return s.announce(topicQuality, tx.Commit())
}

// OnlineEvalExists reports whether a session was already scored.
func (s *SQLiteStore) OnlineEvalExists(sessionID string) (bool, error) {
	_, ok, err := s.OnlineEvalInvocations(sessionID)
	return ok, err
}

// OnlineEvalInvocations is how many invocations a session's score covered, and whether it was scored at all. A
// session that reopens and completes again with the same invocations is scored once; one that grew (a chat whose
// person spoke again after the first score) is scored again, as its new turns were never judged.
func (s *SQLiteStore) OnlineEvalInvocations(sessionID string) (n int, scored bool, err error) {
	err = s.db.QueryRow(`SELECT invocations FROM online_evals WHERE session_id = ?`, sessionID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return n, err == nil, err
}

// onlineSampledCount is how many sessions of one (tenant, kind) were scored.
type onlineSampledCount struct {
	Tenant, Kind string
	Sessions     int
}

// OnlineSampledSince counts the sessions scored since sinceMs by tenant and kind, for the daily caps at startup.
func (s *SQLiteStore) OnlineSampledSince(sinceMs int64) ([]onlineSampledCount, error) {
	rows, err := s.db.Query(`SELECT tenant, kind, COUNT(*) FROM online_evals WHERE at_ms >= ? AND lane != 'golden' GROUP BY tenant, kind`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []onlineSampledCount
	for rows.Next() {
		var c onlineSampledCount
		if err := rows.Scan(&c.Tenant, &c.Kind, &c.Sessions); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// OnlineSpentSince sums judge cost since sinceMs (today's spend at startup).
func (s *SQLiteStore) OnlineSpentSince(sinceMs int64) (online.Cost, error) {
	var c online.Cost
	err := s.db.QueryRow(`SELECT COALESCE(SUM(judge_tokens), 0), COALESCE(SUM(jev_calls), 0)
		FROM online_evals WHERE at_ms >= ?`, sinceMs).Scan(&c.JudgeTokens, &c.JevCalls)
	return c, err
}

// OnlineSendersSince is when each sender last had a session scored since sinceMs.
func (s *SQLiteStore) OnlineSendersSince(sinceMs int64) (map[string]time.Time, error) {
	rows, err := s.db.Query(`SELECT tenant, MAX(at_ms) FROM online_evals WHERE at_ms >= ? GROUP BY tenant`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var tenant string
		var at int64
		if err := rows.Scan(&tenant, &at); err != nil {
			return nil, err
		}
		sender, when := online.SenderOf(tenant), time.UnixMilli(at)
		if when.After(out[sender]) {
			out[sender] = when
		}
	}
	return out, rows.Err()
}

// OnlineSpentByTenantSince is OnlineSpentSince per tenant, for a view limited to some of them.
func (s *SQLiteStore) OnlineSpentByTenantSince(sinceMs int64) (map[string]online.Cost, error) {
	rows, err := s.db.Query(`SELECT tenant, COALESCE(SUM(judge_tokens), 0), COALESCE(SUM(jev_calls), 0)
		FROM online_evals WHERE at_ms >= ? GROUP BY tenant`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]online.Cost{}
	for rows.Next() {
		var tenant string
		var c online.Cost
		if err := rows.Scan(&tenant, &c.JudgeTokens, &c.JevCalls); err != nil {
			return nil, err
		}
		out[tenant] = c
	}
	return out, rows.Err()
}

type onlineSampleRow struct {
	Key    online.SeriesKey
	Sample online.Sample
}

// The score of record (docs/rsi.md, section 4). Every read that aggregates scores joins each score with the
// newest label of its (session, metric): a person's score, when they gave one, replaces the judge's; a
// disagreement without a score leaves the session out, because the judge is known wrong and no truth was given;
// an agreement keeps the judge's score and marks it confirmed. truthFrom is the FROM clause (the score is `s`,
// the label `l`), truthWhere the condition that a score counts, truthScore and truthHuman the columns.
const (
	truthFrom = ` FROM online_scores s LEFT JOIN online_labels l ON l.label_id = (
		SELECT x.label_id FROM online_labels x WHERE x.session_id = s.session_id AND x.metric = s.metric
		ORDER BY x.created_ms DESC, x.label_id DESC LIMIT 1)`
	truthWhere = ` s.score IS NOT NULL AND s.status != 'errored' AND (l.verdict IS NULL OR l.verdict = 'agree' OR l.score IS NOT NULL)`
	truthScore = `COALESCE(l.score, s.score)`
	truthHuman = `l.verdict IS NOT NULL, COALESCE(l.note, '')`
)

// OnlineSamples returns every score of record (passed or failed, not errored) since sinceMs, oldest first.
func (s *SQLiteStore) OnlineSamples(sinceMs int64) ([]onlineSampleRow, error) {
	rows, err := s.db.Query(`SELECT s.session_id, s.at_ms, s.tenant, s.kind, s.version, s.model, s.metric, `+truthScore+`, `+truthHuman+
		truthFrom+` WHERE s.at_ms >= ? AND`+truthWhere+` ORDER BY s.at_ms`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []onlineSampleRow
	for rows.Next() {
		var r onlineSampleRow
		var at int64
		if err := rows.Scan(&r.Sample.SessionID, &at, &r.Key.Tenant, &r.Key.Kind, &r.Sample.Version,
			&r.Sample.Model, &r.Key.Metric, &r.Sample.Score, &r.Sample.Human, &r.Sample.Note); err != nil {
			return nil, err
		}
		r.Sample.At = time.UnixMilli(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// OnlineScoredAmong reports which of the given sessions have at least one decided online score. A server without
// online evaluation has no scores table; that reads as nothing scored.
func (s *SQLiteStore) OnlineScoredAmong(ids []string) map[string]bool {
	out := map[string]bool{}
	const chunk = 400
	for start := 0; start < len(ids); start += chunk {
		end := min(start+chunk, len(ids))
		args := make([]any, 0, end-start)
		for _, id := range ids[start:end] {
			args = append(args, id)
		}
		q := `SELECT DISTINCT session_id FROM online_scores WHERE score IS NOT NULL AND session_id IN (?` +
			strings.Repeat(",?", len(args)-1) + `)`
		rows, err := s.db.Query(q, args...)
		if err != nil {
			return out
		}
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				out[id] = true
			}
		}
		rows.Close()
	}
	return out
}

// OnlineScoredSince lists the sessions scored at or after sinceMs, newest first, up to limit.
func (s *SQLiteStore) OnlineScoredSince(sinceMs int64, limit int) []string {
	rows, err := s.db.Query(`SELECT session_id, MAX(at_ms) AS last FROM online_scores WHERE score IS NOT NULL AND at_ms >= ?
		GROUP BY session_id ORDER BY last DESC LIMIT ?`, sinceMs, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		var last int64
		if rows.Scan(&id, &last) == nil {
			out = append(out, id)
		}
	}
	return out
}

// OnlineSamplesFor returns the scores of record of one (tenant, kind) in [sinceMs, untilMs), oldest first. An
// empty metric pools every metric of the kind; an empty version takes every version. Verification reads its
// "after" sessions this way.
func (s *SQLiteStore) OnlineSamplesFor(tenant, kind, metric, version string, sinceMs, untilMs int64) ([]online.Sample, error) {
	q := `SELECT s.session_id, s.at_ms, s.version, s.model, ` + truthScore + `, ` + truthHuman + `, s.judge` + truthFrom +
		` WHERE s.tenant = ? AND s.kind = ? AND s.at_ms >= ? AND s.at_ms < ? AND` + truthWhere
	args := []any{tenant, kind, sinceMs, untilMs}
	if metric != "" {
		q += ` AND s.metric = ?`
		args = append(args, metric)
	}
	if version != "" {
		q += ` AND s.version = ?`
		args = append(args, version)
	}
	rows, err := s.db.Query(q+` ORDER BY s.at_ms`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []online.Sample
	for rows.Next() {
		var sm online.Sample
		var at int64
		if err := rows.Scan(&sm.SessionID, &at, &sm.Version, &sm.Model, &sm.Score, &sm.Human, &sm.Note, &sm.Judge); err != nil {
			return nil, err
		}
		sm.At = time.UnixMilli(at)
		out = append(out, sm)
	}
	return out, rows.Err()
}

type onlineSeriesPoint struct {
	BucketMs int64   `json:"bucketMs"`
	Tenant   string  `json:"tenant"`
	Kind     string  `json:"kind"`
	Metric   string  `json:"metric"`
	Mean     float64 `json:"mean"`
	N        int     `json:"n"`
}

// OnlineSeries returns hourly means of the scores of record per (tenant, kind, metric).
func (s *SQLiteStore) OnlineSeries(sinceMs int64) ([]onlineSeriesPoint, error) {
	rows, err := s.db.Query(`SELECT (s.at_ms / 3600000) * 3600000 AS bucket, s.tenant, s.kind, s.metric, AVG(`+truthScore+`), COUNT(*)`+
		truthFrom+` WHERE s.at_ms >= ? AND`+truthWhere+`
		GROUP BY bucket, s.tenant, s.kind, s.metric ORDER BY bucket`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []onlineSeriesPoint{}
	for rows.Next() {
		var p onlineSeriesPoint
		if err := rows.Scan(&p.BucketMs, &p.Tenant, &p.Kind, &p.Metric, &p.Mean, &p.N); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// UpsertOnlineAlert writes an alert's state.
func (s *SQLiteStore) UpsertOnlineAlert(a *online.Alert) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT OR REPLACE INTO online_alerts (alert_id, status, updated_ms, data) VALUES (?, ?, ?, ?)`,
		a.ID, a.Status, a.UpdatedAt.UnixMilli(), string(b))
	return s.announce(topicQuality, err)
}

// OnlineAlerts lists alerts newest first; status "" lists all.
func (s *SQLiteStore) OnlineAlerts(status string, limit int) ([]*online.Alert, error) {
	q := `SELECT data FROM online_alerts`
	var args []any
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY updated_ms DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*online.Alert{}
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var a online.Alert
		if err := json.Unmarshal([]byte(data), &a); err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

// OnlineState reads a small key ("" when unset).
func (s *SQLiteStore) OnlineState(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM online_state WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetOnlineState writes a small key.
func (s *SQLiteStore) SetOnlineState(key, value string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO online_state (key, value) VALUES (?, ?)`, key, value)
	return err
}

// OnlineStatePrefix returns every state key that starts with prefix, with its value.
func (s *SQLiteStore) OnlineStatePrefix(prefix string) (map[string]string, error) {
	// substr rather than LIKE: metric names carry underscores, which LIKE reads as wildcards.
	rows, err := s.db.Query(`SELECT key, value FROM online_state WHERE substr(key, 1, ?) = ?`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// pruneGoldenScores deletes the replay scores of old versions; the cases stay. A version goes whole and only from the
// oldest end, so the order of the rest does not change (online.GoldenVersions: by first score), and the version before the
// first one still in its time stays, or before the newest when none is: that is what the next one is compared with.
const pruneGoldenScores = `WITH
	v AS (SELECT tenant, kind, version, MIN(at_ms) AS first, MAX(at_ms) AS last FROM golden_scores GROUP BY tenant, kind, version),
	kept AS (SELECT tenant, kind, COALESCE(MIN(CASE WHEN last >= ? THEN first END), MAX(first)) AS first FROM v GROUP BY tenant, kind),
	base AS (SELECT v.tenant, v.kind, MAX(v.first) AS first FROM v JOIN kept ON kept.tenant = v.tenant AND kept.kind = v.kind
		WHERE v.first < kept.first GROUP BY v.tenant, v.kind)
	DELETE FROM golden_scores WHERE (tenant, kind, version) IN (
		SELECT v.tenant, v.kind, v.version FROM v JOIN base ON base.tenant = v.tenant AND base.kind = v.kind WHERE v.first < base.first)`

// PruneOnline deletes online rows older than cutoff; resolved alerts too.
func (s *SQLiteStore) PruneOnline(cutoff time.Time) error {
	ms := cutoff.UnixMilli()
	for _, q := range []string{
		`DELETE FROM online_evals WHERE at_ms < ?`,
		`DELETE FROM online_scores WHERE at_ms < ?`,
		`DELETE FROM online_alerts WHERE status = 'resolved' AND updated_ms < ?`,
		`DELETE FROM online_findings WHERE state IN ('resolved', 'stale') AND updated_ms < ?`,
		`DELETE FROM online_corrections WHERE state != 'pending' AND created_ms < ?`,
		`DELETE FROM online_labels WHERE created_ms < ?`,
		pruneGoldenScores,
	} {
		if _, err := s.db.Exec(q, ms); err != nil {
			return err
		}
	}
	return nil
}

// OnlineEval returns the stored scoring record of one session.
func (s *SQLiteStore) OnlineEval(sessionID string) (onlineEvalRow, bool, error) {
	var e onlineEvalRow
	err := s.db.QueryRow(`SELECT session_id, trace_id, at_ms, tenant, kind, service, profile, lane, reasons,
		judge_tokens, jev_calls, run_id, invocations FROM online_evals WHERE session_id = ?`, sessionID).Scan(
		&e.SessionID, &e.TraceID, &e.AtMs, &e.Tenant, &e.Kind, &e.Service, &e.Profile, &e.Lane, &e.Reasons,
		&e.JudgeTokens, &e.JevCalls, &e.RunID, &e.Invocations)
	if errors.Is(err, sql.ErrNoRows) {
		return onlineEvalRow{}, false, nil
	}
	return e, err == nil, err
}

// onlineSessionScore is one stored score of a session with the version and model it was produced at.
type onlineSessionScore struct {
	Metric  string
	Score   *float64
	Status  string
	Version string
	Model   string
}

// OnlineScoresOf returns every score of one session, ordered by metric name.
func (s *SQLiteStore) OnlineScoresOf(sessionID string) ([]onlineSessionScore, error) {
	rows, err := s.db.Query(`SELECT metric, score, status, version, model FROM online_scores
		WHERE session_id = ? ORDER BY metric`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []onlineSessionScore
	for rows.Next() {
		var sc onlineSessionScore
		var score sql.NullFloat64
		if err := rows.Scan(&sc.Metric, &score, &sc.Status, &sc.Version, &sc.Model); err != nil {
			return nil, err
		}
		if score.Valid {
			sc.Score = &score.Float64
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

// OnlineAlert returns one alert by id.
func (s *SQLiteStore) OnlineAlert(id string) (*online.Alert, bool, error) {
	var data string
	err := s.db.QueryRow(`SELECT data FROM online_alerts WHERE alert_id = ?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var a online.Alert
	if err := json.Unmarshal([]byte(data), &a); err != nil {
		return nil, false, err
	}
	return &a, true, nil
}

type onlineScoredCount struct {
	Tenant   string
	Kind     string
	Sessions int
}

// OnlineScoredCounts counts the sessions scored since sinceMs per tenant and kind.
func (s *SQLiteStore) OnlineScoredCounts(sinceMs int64) ([]onlineScoredCount, error) {
	rows, err := s.db.Query(`SELECT tenant, kind, COUNT(*) FROM online_evals WHERE at_ms >= ? AND lane != 'golden'
		GROUP BY tenant, kind ORDER BY tenant, kind`, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []onlineScoredCount
	for rows.Next() {
		var c onlineScoredCount
		if err := rows.Scan(&c.Tenant, &c.Kind, &c.Sessions); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// OnlineRunTenants maps the id of every online run to its tenant. An hourly run holds the sessions of one
// (tenant, kind), so a run has one tenant; this is what makes a run attributable to a tenant-limited role.
func (s *SQLiteStore) OnlineRunTenants() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT run_id, tenant FROM online_evals WHERE run_id != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, tenant string
		if err := rows.Scan(&id, &tenant); err != nil {
			return nil, err
		}
		out[id] = tenant
	}
	return out, rows.Err()
}

// OnlineRunTenant returns the tenant of one online run; ok is false for a run that online evaluation did not make.
func (s *SQLiteStore) OnlineRunTenant(runID string) (tenant string, ok bool, err error) {
	if runID == "" {
		return "", false, nil
	}
	err = s.db.QueryRow(`SELECT tenant FROM online_evals WHERE run_id = ? LIMIT 1`, runID).Scan(&tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return tenant, err == nil, err
}

// failedOnlineSession is a session with a score below its threshold: the metrics that failed, the lowest score, and
// when the last of them was written.
type failedOnlineSession struct {
	SessionID string  `json:"sessionId"`
	LastAt    int64   `json:"lastAt"`
	Tenant    string  `json:"tenant"`
	Kind      string  `json:"kind"`
	Metrics   string  `json:"metrics"`
	Lowest    float64 `json:"lowest"`
}

// FailedOnlineSessions returns the sessions with a failed online score in [fromMs, toMs), the one scored last first.
// A metric that errored did not fail: only a score that came out below the threshold counts.
func (s *SQLiteStore) FailedOnlineSessions(fromMs, toMs int64, limit int) ([]failedOnlineSession, error) {
	rows, err := s.db.Query(`SELECT session_id, MAX(at_ms), tenant, kind, GROUP_CONCAT(metric, ','), COALESCE(MIN(score), 0)
		FROM online_scores WHERE status = 'failed' AND at_ms >= ? AND at_ms < ?
		GROUP BY session_id ORDER BY MAX(at_ms) DESC LIMIT ?`, fromMs, toMs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []failedOnlineSession{}
	for rows.Next() {
		var f failedOnlineSession
		if err := rows.Scan(&f.SessionID, &f.LastAt, &f.Tenant, &f.Kind, &f.Metrics, &f.Lowest); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// backfillRunModels gives the finished online runs written before runs named their models the models their sessions
// were scored with (online_scores keeps the model per session). A run that has them, or whose sessions have none,
// is left as it is.
func backfillRunModels(db *sql.DB) error {
	rows, err := db.Query(`SELECT r.run_id, GROUP_CONCAT(DISTINCT sc.model)
		FROM runs r
		JOIN online_evals e ON e.run_id = r.run_id
		JOIN online_scores sc ON sc.session_id = e.session_id AND sc.model != ''
		WHERE r.summary_json IS NOT NULL AND json_extract(r.summary_json, '$.models') IS NULL
		GROUP BY r.run_id`)
	if err != nil {
		return fmt.Errorf("reading run models: %w", err)
	}
	models := map[string][]string{}
	for rows.Next() {
		var id, joined string
		if err := rows.Scan(&id, &joined); err != nil {
			rows.Close()
			return err
		}
		list := strings.Split(joined, ",")
		sort.Strings(list)
		models[id] = list
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for id, list := range models {
		b, _ := json.Marshal(list)
		if _, err := db.Exec(`UPDATE runs SET summary_json = json_set(summary_json, '$.models', json(?)) WHERE run_id = ?`, string(b), id); err != nil {
			return fmt.Errorf("writing models of run %s: %w", id, err)
		}
	}
	return nil
}
