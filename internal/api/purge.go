package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
	"github.com/triageagent-dev/ego/internal/online"
)

// Purging tenants that no longer exist. Retention removes old sessions on its own, but a tenant a sender stopped
// using (or the bare label of a core that has since got a sender token) stays in the switcher until its last session
// ages out; an admin can take it out at once.

// PurgeResult counts what a purge removed, or with a dry run what it would remove.
type PurgeResult struct {
	DryRun   bool `json:"dryRun,omitempty"`
	Sessions int  `json:"sessions"`
	Calls    int  `json:"calls"`
	// Scores, Findings, Corrections, Alerts and Labels are the online evaluation rows removed. In a purge of single
	// sessions, Findings are the ones that quoted a session and lost their diagnosis, not removed.
	Scores      int `json:"scores"`
	Findings    int `json:"findings"`
	Corrections int `json:"corrections"`
	Alerts      int `json:"alerts"`
	Labels      int `json:"labels"`
	// Runs are the evaluation runs of the tenants, with their results: the judge's verdicts and rationales per
	// session. A run shared with another tenant stays.
	Runs int `json:"runs"`
	// Results are the online run results removed by a purge of single sessions; their runs stay.
	Results int `json:"results,omitempty"`
}

// allIn reports whether list is not empty and every entry of it is in set.
func allIn(list []string, set map[string]bool) bool {
	if len(list) == 0 {
		return false
	}
	for _, v := range list {
		if !set[v] {
			return false
		}
	}
	return true
}

// PurgeTenants removes every session whose tenants are all among keys, with its index row, ledger rows and online
// scores, every finding, correction, alert, score and label of the tenants, and their evaluation runs with the
// results of those runs: all that ego holds of them but the golden eval sets and rubric sets, which belong to no
// tenant. A session or run that also belongs to another tenant stays, with the other tenants' rows. With dryRun it only counts. The archive
// is deleted first and memory second, under the lock the persistence flush takes, so a flush cannot write a purged
// session back.
func (s *SessionStore) PurgeTenants(keys []string, dryRun bool) (PurgeResult, error) {
	set := map[string]bool{}
	for _, k := range keys {
		set[k] = true
	}
	defer s.lockForPurge()()

	doomed := map[string]bool{}
	s.mu.Lock()
	for _, id := range s.order {
		if sess := s.sessions[id]; sess != nil && allIn(sessionTenants(sess), set) {
			doomed[id] = true
		}
	}
	s.mu.Unlock()

	res := PurgeResult{DryRun: dryRun}
	if s.store != nil {
		var err error
		if res, err = s.store.purgeTenantRows(set, doomed, dryRun); err != nil {
			return res, err
		}
	}
	res.Sessions = len(doomed)
	if dryRun {
		return res, nil
	}

	s.forget(doomed)
	return res, nil
}

// lockForPurge keeps everything that could write a purged session back out of the way: the writers that quote a
// session (purgeGate), an evidence flush that has taken its rows and not yet written them (evidenceMu), and the
// persistence flush (persistMu). It returns the unlock.
func (s *SessionStore) lockForPurge() func() {
	s.purgeGate.Lock()
	s.evidenceMu.Lock()
	s.persistMu.Lock()
	return func() {
		s.persistMu.Unlock()
		s.evidenceMu.Unlock()
		s.purgeGate.Unlock()
	}
}

// purgeMark is taken before work on a session that ends in a write quoting it; purgedSince then says whether a purge
// removed it meanwhile. Check and write with purgeGate held for reading.
func (s *SessionStore) purgeMark() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.purgeSeq
}

func (s *SessionStore) purgedSince(mark uint64, ids ...string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if s.purged[id] > mark {
			return true
		}
	}
	return false
}

// forget drops the doomed sessions from memory, with their timers, the usage rows and the context documents not yet
// written, and records that they were purged.
func (s *SessionStore) forget(doomed map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeSeq++
	if s.purged == nil {
		s.purged = map[string]uint64{}
	}
	for id := range doomed {
		s.purged[id] = s.purgeSeq
	}
	docs := s.pendingEvidence[:0]
	for _, row := range s.pendingEvidence {
		if !doomed[row.SessionID] {
			docs = append(docs, row)
		}
	}
	s.pendingEvidence = docs
	order := s.order[:0]
	for _, id := range s.order {
		if !doomed[id] {
			order = append(order, id)
			continue
		}
		delete(s.sessions, id)
		delete(s.persistedSeq, id)
		if t, ok := s.idleTimers[id]; ok {
			t.Stop()
			delete(s.idleTimers, id)
		}
		if t, ok := s.completionTimers[id]; ok {
			t.Stop()
			delete(s.completionTimers, id)
		}
	}
	s.order = order
	kept := s.pendingUsage[:0]
	for _, row := range s.pendingUsage {
		if !doomed[row.SessionID] {
			kept = append(kept, row)
		}
	}
	s.pendingUsage = kept
}

// PurgeSessions removes the sessions with these ids and what quotes them, and nothing else: each one's archive row,
// index row, ledger rows, context documents, online scores, online run results and labels. It is for a session that
// was filed under the wrong tenant (a sender that sent with another tenant's token): the tenant keeps everything else.
// A finding quoting one loses its diagnosis (see scrubFindings); alerts and runs are left, as they belong to a series,
// not to one session. What a notification sink was already sent stays there. Retention may have removed the session's
// trace already: what outlives it (a golden case, labels, scores) goes all the same. An id ego holds nothing of is not
// counted.
// With dryRun it only counts. Archive first and memory second, under the locks of lockForPurge, as PurgeTenants does.
func (s *SessionStore) PurgeSessions(ids []string, dryRun bool) (PurgeResult, error) {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	defer s.lockForPurge()()

	doomed := map[string]bool{}
	s.mu.Lock()
	for id := range want {
		if s.sessions[id] != nil {
			doomed[id] = true
		}
	}
	s.mu.Unlock()

	res := PurgeResult{DryRun: dryRun}
	if s.store != nil {
		var err error
		if res, err = s.store.purgeSessionRows(want, doomed, dryRun); err != nil {
			return res, err
		}
	}
	res.Sessions = len(doomed)
	if dryRun {
		return res, nil
	}
	s.forget(doomed)
	return res, nil
}

// sessionHeld says whether any row belongs to a session. The index row alone does not tell: retention removes it with
// the trace, and the rest is kept longer. Results count only in the runs the engine makes: there the item is a session,
// while an evaluation a person started names it by trace, and a trace id is not a session's.
const sessionHeld = `SELECT EXISTS (SELECT 1 FROM session_index WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM golden_cases WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM golden_scores WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM online_evals WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM online_scores WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM online_labels WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM llm_calls WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM evidence_refs WHERE session_id = ?1)
	OR EXISTS (SELECT 1 FROM run_results r JOIN runs u ON u.run_id = r.run_id
		WHERE r.eval_set_item_id = ?1 AND json_extract(u.spec_json, '$.approach') IN ('online', 'golden'))`

// purgeSessionRows deletes the rows of the wanted sessions in one transaction; doomed gains the wanted ids the
// archive holds anything of. With dryRun it counts and deletes nothing.
func (s *SQLiteStore) purgeSessionRows(want map[string]bool, doomed map[string]bool, dryRun bool) (PurgeResult, error) {
	res := PurgeResult{DryRun: dryRun}
	tx, err := s.db.Begin()
	if err != nil {
		return res, err
	}
	defer holdTimer("purge")()
	defer tx.Rollback()
	if !dryRun {
		if err := takeWriteLock(tx); err != nil {
			return res, err
		}
	}
	for id := range want {
		var held bool
		if err := tx.QueryRow(sessionHeld, id).Scan(&held); err != nil {
			return res, err
		}
		if held {
			doomed[id] = true
		}
	}
	runs := map[string]bool{}
	for id := range doomed {
		if err := collectRunsOfItem(tx, id, runs); err != nil {
			return res, err
		}
		for _, q := range []struct {
			count string
			n     *int
		}{
			{`SELECT COUNT(*) FROM llm_calls WHERE session_id = ?`, &res.Calls},
			{`SELECT COUNT(*) FROM online_scores WHERE session_id = ?`, &res.Scores},
			{`SELECT COUNT(*) FROM run_results WHERE eval_set_item_id = ?`, &res.Results},
			{`SELECT COUNT(*) FROM online_labels WHERE session_id = ?`, &res.Labels},
		} {
			var n int
			if err := tx.QueryRow(q.count, id).Scan(&n); err != nil {
				return res, err
			}
			*q.n += n
		}
		if dryRun {
			continue
		}
		for _, q := range []string{
			`DELETE FROM sessions WHERE session_id = ?`,
			`DELETE FROM session_index WHERE session_id = ?`,
			`DELETE FROM online_evals WHERE session_id = ?`,
			`DELETE FROM online_scores WHERE session_id = ?`,
			`DELETE FROM llm_calls WHERE session_id = ?`,
			`DELETE FROM evidence_refs WHERE session_id = ?`,
			`DELETE FROM run_results WHERE eval_set_item_id = ?`,
			`DELETE FROM online_labels WHERE session_id = ?`,
			// A case made of the session, the scores of its replays, and the session's own scores if it was a replay.
			`DELETE FROM golden_scores WHERE case_id IN (SELECT case_id FROM golden_cases WHERE session_id = ?1) OR session_id = ?1`,
			`DELETE FROM golden_cases WHERE session_id = ?`,
		} {
			if _, err := tx.Exec(q, id); err != nil {
				return res, err
			}
		}
	}
	// Every wanted id: a finding can be the last thing that quotes a session.
	if res.Findings, err = scrubFindings(tx, want, dryRun, time.Now()); err != nil {
		return res, err
	}
	if dryRun {
		return res, nil
	}
	if _, err := tx.Exec(deleteOrphanEvidence); err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	s.resummarizeRuns(runs)
	s.announce(topicUsage, nil)
	return res, nil
}

// collectRunsOfItem adds to runs the ids of the runs holding results of item.
func collectRunsOfItem(tx *sql.Tx, item string, runs map[string]bool) error {
	rows, err := tx.Query(`SELECT DISTINCT run_id FROM run_results WHERE eval_set_item_id = ?`, item)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		runs[id] = true
	}
	return rows.Err()
}

// resummarizeRuns recomputes the summary of the finished runs that lost results. The results are gone already, so a
// failure leaves only counts that are off, and is logged.
func (s *SQLiteStore) resummarizeRuns(runs map[string]bool) {
	for id := range runs {
		rows, err := s.GetRunResults(id)
		if err != nil {
			logx.Warnf("purge: summarizing run %s: %v", id, err)
			continue
		}
		raw, err := json.Marshal(summarizeResultRows(rows))
		if err != nil {
			logx.Warnf("purge: summarizing run %s: %v", id, err)
			continue
		}
		if _, err := s.db.Exec(`UPDATE runs SET summary_json = ? WHERE run_id = ? AND summary_json IS NOT NULL`, string(raw), id); err != nil {
			logx.Warnf("purge: summarizing run %s: %v", id, err)
		}
	}
}

// scrubbedFinding is what a finding that quoted a purged session says in place of its diagnosis.
const scrubbedFinding = "removed: it quoted a purged session"

// scrubFindings takes the text out of every finding that rests on a purged session. The whole diagnosis goes, as the
// judge that wrote it read all the evidence at once; an open finding goes stale, so the next sweep can diagnose its
// series again from what is left. The record and its corrections stay. It returns how many findings that is.
func scrubFindings(tx *sql.Tx, doomed map[string]bool, dryRun bool, now time.Time) (int, error) {
	if len(doomed) == 0 {
		return 0, nil
	}
	type hit struct {
		id, state string
		data      online.FindingData
	}
	rows, err := tx.Query(`SELECT finding_id, state, data FROM online_findings`)
	if err != nil {
		return 0, err
	}
	var hits []hit
	for rows.Next() {
		var h hit
		var raw string
		if err := rows.Scan(&h.id, &h.state, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		if err := json.Unmarshal([]byte(raw), &h.data); err != nil {
			rows.Close()
			return 0, fmt.Errorf("reading finding %s: %w", h.id, err)
		}
		quotes := false
		for _, id := range h.data.Sessions {
			quotes = quotes || doomed[id]
		}
		for _, e := range h.data.Diagnosis.Evidence {
			quotes = quotes || doomed[e.SessionID]
		}
		if quotes {
			hits = append(hits, h)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || dryRun {
		return len(hits), err
	}
	for _, h := range hits {
		kept := []string{}
		for _, id := range h.data.Sessions {
			if !doomed[id] {
				kept = append(kept, id)
			}
		}
		h.data.Sessions = kept
		h.data.Diagnosis = online.Diagnosis{FailureMode: scrubbedFinding, Evidence: []online.DiagnosisEvidence{}}
		h.data.Approval = nil
		if h.state == online.FindingOpen {
			h.state = online.FindingStale
		}
		raw, err := json.Marshal(h.data)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`UPDATE online_findings SET state = ?, data = ?, updated_ms = ? WHERE finding_id = ?`,
			h.state, string(raw), now.UnixMilli(), h.id); err != nil {
			return 0, err
		}
	}
	return len(hits), nil
}

// purgeTenantRows finds the archived sessions whose tenants are all in set (doomed gains them) and deletes them, with
// the online rows and ledger rows of the tenants, in one transaction. With dryRun it counts and deletes nothing.
func (s *SQLiteStore) purgeTenantRows(set map[string]bool, doomed map[string]bool, dryRun bool) (PurgeResult, error) {
	res := PurgeResult{DryRun: dryRun}
	rows, err := s.db.Query(`SELECT session_id, tenants FROM session_index WHERE tenants != ''`)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var id, tenants string
		if err := rows.Scan(&id, &tenants); err != nil {
			rows.Close()
			return res, err
		}
		if allIn(splitIndexList(tenants), set) {
			doomed[id] = true
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return res, err
	}

	tx, err := s.db.Begin()
	if err != nil {
		return res, err
	}
	defer holdTimer("purge")()
	defer tx.Rollback()
	if !dryRun {
		if err := takeWriteLock(tx); err != nil {
			return res, err
		}
	}
	// The runs are found before the online rows go: an online run is tied to its tenant by them as well as by its spec.
	runs, err := doomedRunIDs(tx, set)
	if err != nil {
		return res, err
	}
	res.Runs = len(runs)
	// Per tenant: the rows that carry the tenant key itself.
	byTenant := []struct {
		count, del string
		n          *int
	}{
		{`SELECT COUNT(*) FROM llm_calls WHERE tenant = ?`, `DELETE FROM llm_calls WHERE tenant = ?`, &res.Calls},
		{`SELECT COUNT(*) FROM online_scores WHERE tenant = ?`, `DELETE FROM online_scores WHERE tenant = ?`, &res.Scores},
		{`SELECT COUNT(*) FROM online_findings WHERE tenant = ?`, `DELETE FROM online_findings WHERE tenant = ?`, &res.Findings},
		{`SELECT COUNT(*) FROM online_corrections WHERE tenant = ?`, `DELETE FROM online_corrections WHERE tenant = ?`, &res.Corrections},
		{`SELECT COUNT(*) FROM online_labels WHERE tenant = ?`, `DELETE FROM online_labels WHERE tenant = ?`, &res.Labels},
		{`SELECT COUNT(*) FROM online_alerts WHERE json_extract(data, '$.key.tenant') = ?`, `DELETE FROM online_alerts WHERE json_extract(data, '$.key.tenant') = ?`, &res.Alerts},
		{`SELECT COUNT(*) FROM online_evals WHERE tenant = ?`, `DELETE FROM online_evals WHERE tenant = ?`, new(int)},
		{`SELECT COUNT(*) FROM golden_cases WHERE tenant = ?`, `DELETE FROM golden_cases WHERE tenant = ?`, new(int)},
		{`SELECT COUNT(*) FROM golden_scores WHERE tenant = ?`, `DELETE FROM golden_scores WHERE tenant = ?`, new(int)},
	}
	for k := range set {
		for _, q := range byTenant {
			var n int
			if err := tx.QueryRow(q.count, k).Scan(&n); err != nil {
				return res, err
			}
			*q.n += n
			if !dryRun {
				if _, err := tx.Exec(q.del, k); err != nil {
					return res, err
				}
			}
		}
	}
	if dryRun {
		return res, nil
	}
	for _, id := range runs {
		for _, q := range []string{`DELETE FROM run_results WHERE run_id = ?`, `DELETE FROM runs WHERE run_id = ?`} {
			if _, err := tx.Exec(q, id); err != nil {
				return res, err
			}
		}
	}
	for id := range doomed {
		for _, q := range []string{
			`DELETE FROM sessions WHERE session_id = ?`,
			`DELETE FROM session_index WHERE session_id = ?`,
			`DELETE FROM online_evals WHERE session_id = ?`,
			`DELETE FROM online_scores WHERE session_id = ?`,
			`DELETE FROM llm_calls WHERE session_id = ?`,
			`DELETE FROM evidence_refs WHERE session_id = ?`,
		} {
			if _, err := tx.Exec(q, id); err != nil {
				return res, err
			}
		}
	}
	if _, err := tx.Exec(deleteOrphanEvidence); err != nil {
		return res, err
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	s.announce(topicUsage, nil)
	return res, nil
}

// doomedRunIDs are the runs whose tenants are all among set: an evaluation started on sessions of those tenants, or
// an online run made for one of them. A run that cannot be attributed to a tenant (uploaded files) is not theirs.
func doomedRunIDs(tx *sql.Tx, set map[string]bool) ([]string, error) {
	online := map[string]string{}
	rows, err := tx.Query(`SELECT DISTINCT run_id, tenant FROM online_evals WHERE run_id != ''`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, tenant string
		if err := rows.Scan(&id, &tenant); err != nil {
			rows.Close()
			return nil, err
		}
		online[id] = tenant
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	rows, err = tx.Query(`SELECT run_id, spec_json FROM runs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, specJSON string
		if err := rows.Scan(&id, &specJSON); err != nil {
			return nil, err
		}
		var spec runSpecSummaryDTO
		if json.Unmarshal([]byte(specJSON), &spec) != nil {
			continue
		}
		if allIn(runTenants(runDTO{RunID: id, Spec: spec}, online[id]), set) {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// purgeGuard runs a purge while the online engine is held still, so that nothing it keeps in memory is written back
// over the purge. It is nil when online evaluation is off.
type purgeGuard func(keys []string, dryRun bool, purge func() (PurgeResult, error)) (PurgeResult, error)

type purgeTenantsRequest struct {
	Keys []string `json:"keys"`
	// DryRun counts what the purge would remove and removes nothing.
	DryRun bool `json:"dryRun,omitempty"`
}

// adminPurgeTenantsHandler implements POST /api/admin/purge-tenants {"keys": [...]}. Admin only. It removes the
// sessions, usage rows and names of the tenant keys it is given, and nothing else.
func adminPurgeTenantsHandler(store *SessionStore, names *TenantNames, guard purgeGuard) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !roleInfoOrOpen(r.Context()).IsAdmin {
			writeRoleForbidden(w)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req purgeTenantsRequest
		// Strict: an ignored "dry_run" would turn a preview into the purge.
		if err := decodeJSONStrict(w, r, &req); err != nil {
			writeEvaluateError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		var keys []string
		for _, k := range req.Keys {
			k = strings.TrimSpace(k)
			if k == "" || k == "*" || strings.HasSuffix(k, "/*") {
				writeEvaluateError(w, http.StatusBadRequest, "keys must be tenant keys, not patterns")
				return
			}
			keys = append(keys, k)
		}
		if len(keys) == 0 {
			writeEvaluateError(w, http.StatusBadRequest, "keys is required")
			return
		}
		who := "an admin"
		if id, ok := identityFromContext(r.Context()); ok && id.Username != "" {
			who = id.Username
		}
		// The names go first: clearing one cannot fail after the data is gone, and a name left over for a tenant that
		// no longer exists is harmless.
		if !req.DryRun {
			for _, k := range keys {
				if err := names.Set(k, ""); err != nil {
					writeEvaluateError(w, http.StatusInternalServerError, "failed to clear tenant name: "+err.Error())
					return
				}
			}
		}
		purge := func() (PurgeResult, error) { return store.PurgeTenants(keys, req.DryRun) }
		var res PurgeResult
		var err error
		if guard != nil {
			res, err = guard(keys, req.DryRun, purge)
		} else {
			res, err = purge()
		}
		if err != nil {
			logx.Errorf("purge tenants %v by %s failed: %v", keys, who, err)
			writeEvaluateError(w, http.StatusInternalServerError, "failed to purge tenants: "+err.Error())
			return
		}
		logx.Warnf("purge tenants %v by %s: dry run %v, %+v", keys, who, req.DryRun, res)
		writeJSON(w, http.StatusOK, map[string]any{"data": res, "error": nil})
	}
}

// maxPurgeSessions bounds one call: this is for a few misfiled sessions, and a tenant goes with purge-tenants.
const maxPurgeSessions = 100

type purgeSessionsRequest struct {
	IDs []string `json:"ids"`
	// DryRun counts what the purge would remove and removes nothing.
	DryRun bool `json:"dryRun,omitempty"`
}

// purgeSessions checks the ids and runs the purge for who, with the online engine held still when there is one.
func purgeSessions(store *SessionStore, guard sessionPurgeGuard, ids []string, dryRun bool, who string) (PurgeResult, error) {
	var clean []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return PurgeResult{}, errPurgeNoIDs
	}
	if len(clean) > maxPurgeSessions {
		return PurgeResult{}, errPurgeTooMany
	}
	purge := func() (PurgeResult, error) { return store.PurgeSessions(clean, dryRun) }
	var res PurgeResult
	var err error
	if guard != nil {
		res, err = guard(dryRun, purge)
	} else {
		res, err = purge()
	}
	if err != nil {
		logx.Errorf("purge sessions %v by %s failed: %v", clean, who, err)
		return res, err
	}
	logx.Warnf("purge sessions %v by %s: dry run %v, %+v", clean, who, dryRun, res)
	return res, nil
}

var (
	errPurgeNoIDs   = errors.New("ids is required: the session ids to remove")
	errPurgeTooMany = fmt.Errorf("at most %d session ids in one call", maxPurgeSessions)
)

// sessionPurgeGuard runs a purge of sessions while the online engine is held still. Nil when online evaluation is off.
type sessionPurgeGuard func(dryRun bool, purge func() (PurgeResult, error)) (PurgeResult, error)

// adminPurgeSessionsHandler implements POST /api/admin/purge-sessions {"ids": [...]}. Admin only. It removes the
// sessions it is given by id, and nothing else of their tenants.
func adminPurgeSessionsHandler(store *SessionStore, guard sessionPurgeGuard) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !roleInfoOrOpen(r.Context()).IsAdmin {
			writeRoleForbidden(w)
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req purgeSessionsRequest
		// Strict: an ignored "dry_run" would turn a preview into the purge.
		if err := decodeJSONStrict(w, r, &req); err != nil {
			writeEvaluateError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		who := "an admin"
		if id, ok := identityFromContext(r.Context()); ok && id.Username != "" {
			who = id.Username
		}
		res, err := purgeSessions(store, guard, req.IDs, req.DryRun, who)
		switch {
		case errors.Is(err, errPurgeNoIDs), errors.Is(err, errPurgeTooMany):
			writeEvaluateError(w, http.StatusBadRequest, err.Error())
			return
		case err != nil:
			writeEvaluateError(w, http.StatusInternalServerError, "failed to purge sessions: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": res, "error": nil})
	}
}
