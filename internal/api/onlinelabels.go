package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/triageagent-dev/ego/internal/adk"
	"github.com/triageagent-dev/ego/internal/decision"
	"github.com/triageagent-dev/ego/internal/judge"
	"github.com/triageagent-dev/ego/internal/logx"
	"github.com/triageagent-dev/ego/internal/mcptools"
	"github.com/triageagent-dev/ego/internal/online"
)

// Labels, the judge-agreement gate and anchor re-scoring (docs/rsi.md, section 4). The decisions live in
// internal/online/labels.go; this file reads the stores, re-scores with the judge, and answers the endpoints.

const (
	// recalibrateKey remembers when the last complete anchor pass ran.
	recalibrateKey = "labels_recalibrated_ms"
	// recalJudgesKey remembers which judges that pass measured (judgesKey).
	recalJudgesKey = "labels_recalibrated_judges"
	// anchorPrefix + metric + "/" + session id keys the time an anchor was last re-scored (unix ms).
	anchorPrefix = "anchor/"
	// driftPrefix + metric keys the last pass's drift, as JSON.
	driftPrefix = "drift/"
	// tenantDriftPrefix + metric + "/" + tenant keys the last pass's drift over one tenant's anchors: what the gate
	// reads.
	tenantDriftPrefix = "tdrift/"
	// maxLabelBody bounds a POST: a label is a few short fields and a note.
	maxLabelBody = 16 << 10
)

// labelsMetricDTO is one metric's entry in `labels.perMetric` of GET /api/online/status.
type labelsMetricDTO struct {
	Agree    int `json:"agree"`
	Disagree int `json:"disagree"`
	// Agreement is agree / (agree + disagree) over the last 7 days; null when the window holds no labels.
	Agreement *float64 `json:"agreement"`
	// Gated is true when the metric's judge is too far from the people who checked it, in at least one tenant the
	// caller sees, to drive that tenant's findings; GatedTenants names those tenants.
	Gated        bool     `json:"gated"`
	GatedTenants []string `json:"gatedTenants,omitempty"`
	// Drift is the mean absolute difference between the last anchor pass's new scores and the labelled scores.
	Drift *float64 `json:"drift,omitempty"`
	// DriftGated is true when the drift over the anchors of at least one tenant the caller sees is over
	// findings.maxDrift, which keeps the metric out of that tenant's findings.
	DriftGated bool       `json:"driftGated,omitempty"`
	DriftN     int        `json:"driftN,omitempty"`
	DriftAt    *time.Time `json:"driftAt,omitempty"`
}

// labelsStatusDTO is the `labels` part of GET /api/online/status.
type labelsStatusDTO struct {
	PerMetric map[string]labelsMetricDTO `json:"perMetric"`
	// Skipped counts anchor passes cut short because the judge budget was spent (since the process started).
	Skipped struct {
		Budget int64 `json:"budget"`
	} `json:"skipped"`
}

// recentLabels reads the labels inside the agreement window.
func (e *OnlineEngine) recentLabels(now time.Time) ([]*online.Label, error) {
	return e.store.OnlineLabels("", "", "", now.Add(-online.AgreementWindow).UnixMilli(), online.MaxLabelRows)
}

// gatedTenants names, per metric, the tenants whose own labels gate the metric's judge for them.
func (e *OnlineEngine) gatedTenants(ls []*online.Label) map[string][]string {
	byTenant := map[string][]online.Label{}
	for _, l := range ls {
		byTenant[l.Tenant] = append(byTenant[l.Tenant], *l)
	}
	out := map[string][]string{}
	for tenant, labels := range byTenant {
		for metric, a := range online.AgreementByMetric(labels) {
			if a.Gated(e.conf().Findings.MinAgreement) {
				out[metric] = append(out[metric], tenant)
			}
		}
	}
	for _, ts := range out {
		sort.Strings(ts)
	}
	return out
}

func labelValues(ls []*online.Label) []online.Label {
	out := make([]online.Label, len(ls))
	for i, l := range ls {
		out[i] = *l
	}
	return out
}

// uncalibrated reports whether a metric's judge is gated for one tenant: enough of that tenant's recent labels and
// agreement below the floor. The gate is per tenant so that one tenant's labels, which a member can write freely
// for its own sessions, cannot stop the findings of every other tenant.
func (e *OnlineEngine) uncalibrated(metric, tenant string, now time.Time) bool {
	ls, err := e.store.OnlineLabels(metric, "", tenant, now.Add(-online.AgreementWindow).UnixMilli(), online.MaxLabelRows)
	if err != nil {
		logx.Warnf("online: reading labels for the agreement gate: %v", err)
		return false
	}
	if online.AgreementByMetric(labelValues(ls))[metric].Gated(e.conf().Findings.MinAgreement) {
		return true
	}
	// A judge that has moved away from what people said about this tenant's anchors is no better than one they
	// disagree with. The drift is the tenant's own, like the agreement: another tenant's anchors gate nothing here.
	return e.driftGated(e.storedDrift(tenantDriftPrefix+metric+"/"+tenant), now)
}

// driftGated applies the drift gate to a stored drift: over findings.maxDrift, measured on the judges in force and
// within the last three pass intervals.
func (e *OnlineEngine) driftGated(d *online.Drift, now time.Time) bool {
	return d != nil && d.Gated(e.conf().Findings.MaxDrift, e.judgesKey(), now, 3*e.conf().Findings.RecalibrateEvery.D())
}

func (e *OnlineEngine) storedDrift(key string) *online.Drift {
	v, err := e.store.OnlineState(key)
	if err != nil || v == "" {
		return nil
	}
	var d online.Drift
	if json.Unmarshal([]byte(v), &d) != nil {
		return nil
	}
	return &d
}

// labelsStatus is the agreement per metric. A tenant-limited caller counts only the labels of its tenants, and
// `gated` is true when one of those tenants is gated (gatedTenants names them); an admin sees every tenant's.
// Drift, which is not attributable to a tenant, is not shown to a tenant-limited caller.
func (e *OnlineEngine) labelsStatus(info RoleInfo) labelsStatusDTO {
	st := labelsStatusDTO{PerMetric: map[string]labelsMetricDTO{}}
	st.Skipped.Budget = e.lSkippedBudget.Load()
	now := e.now()
	ls, err := e.recentLabels(now)
	if err != nil {
		logx.Warnf("online: reading labels: %v", err)
		return st
	}
	visible := ls
	if info.TenantScoped() {
		visible = filterByTenant(ls, info, func(l *online.Label) string { return l.Tenant })
	}
	gated := e.gatedTenants(visible)
	for metric, a := range online.AgreementByMetric(labelValues(visible)) {
		dto := labelsMetricDTO{Agree: a.Agree, Disagree: a.Disagree, Gated: len(gated[metric]) > 0, GatedTenants: gated[metric]}
		if rate, ok := a.Rate(); ok {
			dto.Agreement = &rate
		}
		st.PerMetric[metric] = dto
	}
	if info.TenantScoped() {
		return st
	}
	// A metric whose labels all aged out of the window still reports its last drift.
	drifts, err := e.store.OnlineStatePrefix(driftPrefix)
	if err != nil {
		return st
	}
	for key := range drifts {
		metric := strings.TrimPrefix(key, driftPrefix)
		d := e.storedDrift(key)
		if d == nil {
			continue
		}
		dto := st.PerMetric[metric]
		dto.Drift, dto.DriftN, dto.DriftAt = &d.MeanAbsDiff, d.N, &d.At
		st.PerMetric[metric] = dto
	}
	// The gate is per tenant; the status says whether any tenant is gated by drift on the metric.
	if byTenant, err := e.store.OnlineStatePrefix(tenantDriftPrefix); err == nil {
		for key := range byTenant {
			metric, _, _ := strings.Cut(strings.TrimPrefix(key, tenantDriftPrefix), "/")
			if e.driftGated(e.storedDrift(key), now) {
				dto := st.PerMetric[metric]
				dto.DriftGated = true
				st.PerMetric[metric] = dto
			}
		}
	}
	return st
}

// digestAgreement is the agreement lines of the daily digest.
func (e *OnlineEngine) digestAgreement(now time.Time) []online.AgreementRow {
	ls, err := e.recentLabels(now)
	if err != nil {
		return nil
	}
	var out []online.AgreementRow
	gated := e.gatedTenants(ls)
	for metric, a := range online.AgreementByMetric(labelValues(ls)) {
		out = append(out, online.AgreementRow{Metric: metric, Agreement: a, Gated: len(gated[metric]) > 0})
	}
	return out
}

// LabelSession stores a verdict on the online score of one metric of one session. `by` is the caller's identity
// when the auth layer knows one; it is never taken from the request. The session must have an online score for the
// metric (404 otherwise, also for a tenant the caller may not see, so a refusal reveals nothing).
func (e *OnlineEngine) LabelSession(info RoleInfo, by string, in mcptools.LabelInput) (*online.Label, error) {
	if e == nil {
		return nil, errOnlineUnavailable
	}
	if info.Scoped() {
		return nil, errAgentScopedOnline
	}
	if info.Role != RoleAdmin && info.Role != RoleMember {
		return nil, &statusError{http.StatusForbidden, "this role cannot label sessions"}
	}
	// A label is a person's verdict and the score of record: the agent being judged must not write its own.
	if info.FromSender {
		return nil, &statusError{http.StatusForbidden, "a sender token cannot label sessions"}
	}
	in.SessionID, in.Metric, in.Note = strings.TrimSpace(in.SessionID), strings.TrimSpace(in.Metric), strings.TrimSpace(in.Note)
	switch {
	case in.SessionID == "" || in.Metric == "":
		return nil, &statusError{http.StatusBadRequest, "sessionId and metric are required"}
	case !online.ValidVerdict(in.Verdict):
		return nil, &statusError{http.StatusBadRequest, "verdict is agree or disagree"}
	case in.Score != nil && (*in.Score < 0 || *in.Score > 1 || *in.Score != *in.Score):
		return nil, &statusError{http.StatusBadRequest, "score is between 0 and 1"}
	case len([]rune(in.Note)) > online.MaxLabelNoteChars:
		return nil, &statusError{http.StatusBadRequest, "note is at most " + strconv.Itoa(online.MaxLabelNoteChars) + " characters"}
	}
	// Held from the lookup to the insert, so a purge cannot leave a label of a session it removed.
	e.sessions.purgeGate.RLock()
	defer e.sessions.purgeGate.RUnlock()
	rec, ok, err := e.store.OnlineEval(in.SessionID)
	if err != nil {
		return nil, err
	}
	if !ok || !info.AllowsAnyTenant([]string{rec.Tenant}) {
		return nil, notFound("scored session")
	}
	scores, err := e.store.OnlineScoresOf(in.SessionID)
	if err != nil {
		return nil, err
	}
	var judgeScore *float64
	for _, sc := range scores {
		if sc.Metric == in.Metric && sc.Score != nil {
			judgeScore = sc.Score
		}
	}
	if judgeScore == nil {
		return nil, notFound("online score for that metric on the session")
	}
	l := &online.Label{
		ID: newRandomID("label"), SessionID: in.SessionID, Tenant: rec.Tenant, Kind: rec.Kind, Metric: in.Metric,
		JudgeScore: *judgeScore, Verdict: in.Verdict, Score: in.Score, Note: in.Note,
		By: clipRunes(strings.TrimSpace(by), online.MaxLabelByChars), CreatedAt: e.now().UTC(),
	}
	// Checked after the session lookups so a refusal reveals nothing about sessions the caller cannot see.
	if n, err := e.store.CountOnlineLabels(in.SessionID, in.Metric); err != nil {
		return nil, err
	} else if n >= online.MaxLabelsPerSession {
		return nil, &statusError{http.StatusConflict, "this session already has " + strconv.Itoa(online.MaxLabelsPerSession) + " labels for that metric"}
	}
	if err := e.store.InsertOnlineLabel(l); err != nil {
		return nil, err
	}
	// A checked session becomes a golden case, or updates the one it already is.
	e.promoteLabel(l, rec)
	return l, nil
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// Labels lists the labels of the tenants info may see, newest first.
func (e *OnlineEngine) Labels(info RoleInfo, metric, sessionID string, since time.Time) ([]online.Label, error) {
	if e == nil {
		return nil, errOnlineUnavailable
	}
	if info.Scoped() {
		return nil, errAgentScopedOnline
	}
	var sinceMs int64
	if !since.IsZero() {
		sinceMs = since.UnixMilli()
	}
	rows, err := e.store.OnlineLabels(metric, sessionID, "", sinceMs, maxListed)
	if err != nil {
		return nil, err
	}
	out := []online.Label{}
	for _, l := range filterByTenant(rows, info, func(l *online.Label) string { return l.Tenant }) {
		out = append(out, *l)
	}
	return out, nil
}

// callerName is who the request authenticated as, "" in the no-login mode.
// isPerson reports whether the request came from a person at the UI: a signed-in session cookie, or an open server
// with no sign-in at all. Every bearer value is what an agent or a script holds (an API, delegate or ingest token, and
// a GitHub token on /mcp, where the caller is an MCP client by definition), so it is not.
func isPerson(ctx context.Context) bool {
	id, ok := identityFromContext(ctx)
	if !ok {
		return true
	}
	return id.Kind == tokenKindSession
}

func callerName(ctx context.Context) string {
	if id, ok := identityFromContext(ctx); ok {
		return id.Username
	}
	return ""
}

// onlineLabelsHandler implements GET /api/online/labels?metric=&session=&tenant=&since= and POST (a write: a viewer
// gets 403, a tenant-limited member may label its own tenants' sessions).
func onlineLabelsHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if e == nil {
				writeOnlineUnavailable(w)
				return
			}
			q := r.URL.Query()
			since, err := mcptools.ParseSince(q.Get("since"), e.now())
			if err != nil {
				writeEvaluateError(w, http.StatusBadRequest, err.Error())
				return
			}
			out, err := e.Labels(narrowedInfo(r), q.Get("metric"), q.Get("session"), since)
			if err != nil {
				writeStatusError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
		case http.MethodPost:
			if e == nil {
				writeOnlineUnavailable(w)
				return
			}
			var in mcptools.LabelInput
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLabelBody))
			if err := dec.Decode(&in); err != nil {
				var tooBig *http.MaxBytesError
				switch {
				case errors.As(err, &tooBig):
					writeEvaluateError(w, http.StatusRequestEntityTooLarge, "request body too large")
				case errors.Is(err, io.EOF):
					writeEvaluateError(w, http.StatusBadRequest, "request body required")
				default:
					writeEvaluateError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
				}
				return
			}
			out, err := e.LabelSession(roleInfoOrOpen(r.Context()), callerName(r.Context()), in)
			if err != nil {
				writeStatusError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, map[string]any{"data": out, "error": nil})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// --- Anchor re-scoring ---

// recalJudge is the judge for anchor passes: its own models and token counter, because the scoring worker's models
// report to a counter that process() resets and the two run on different goroutines.
func (e *OnlineEngine) getRecalJudge() func(string) (judge.Model, error) {
	return func(name string) (judge.Model, error) {
		if name == "" {
			name = judge.DefaultModel
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if m, ok := e.rjudges[name]; ok {
			return m, nil
		}
		m, err := e.newJudge(context.Background(), name, func(n int64) { e.recalTokens.Add(n) })
		if err != nil {
			return nil, err
		}
		e.rjudges[name] = m
		return m, nil
	}
}

// anchorResult is what re-scoring one labelled session found.
type anchorResult int

const (
	anchorScored  anchorResult = iota // new scores are in the map
	anchorSkipped                     // nothing to re-score with (no trace, profile gone); do not retry at once
	anchorBudget                      // the judge budget is spent
)

// rescoreSession scores a session again with the profile that scored it, against the same budget, and returns the
// new score of each metric that produced one.
func (e *OnlineEngine) rescoreSession(ctx context.Context, now time.Time, sessionID string) (map[string]float64, anchorResult) {
	rec, ok, err := e.store.OnlineEval(sessionID)
	if err != nil {
		return nil, anchorSkipped
	}
	// A golden case keeps the conversation and the profile's name, so its anchor outlives the trace and the scoring
	// record.
	gc, isCase, _ := e.store.GoldenCaseOfSession(sessionID)
	profile := rec.Profile
	if !ok {
		if !isCase {
			return nil, anchorSkipped
		}
		profile = gc.Profile
	}
	var p online.Profile
	found := false
	for _, cand := range e.conf().Profiles {
		if cand.Key() == profile {
			p, found = cand, true
		}
	}
	if !found {
		return nil, anchorSkipped
	}
	var invocations []adk.Invocation
	if tr, haveTrace := e.sessions.Trace(sessionID); haveTrace {
		invocations = adk.ConvertTrace(tr).Invocations
	} else if isCase {
		invocations = gc.Conversation
	}
	if len(invocations) == 0 {
		return nil, anchorSkipped
	}
	if len(invocations) > p.MaxInvocations {
		invocations = invocations[len(invocations)-p.MaxInvocations:]
	}
	// A person asked for it: the server's own spend, held to the caps only.
	reserved, ok := e.budget.Reserve(p, "", true, judgedTokens(invocations), now)
	if !ok {
		return nil, anchorBudget
	}
	evalCtx, cancel := context.WithTimeout(ctx, onlineEvalTimeout)
	defer cancel()
	var jevCalls atomic.Int64
	evalCtx = decision.CountCalls(evalCtx, &jevCalls)
	before := e.recalTokens.Load()
	result := evaluateInvocations(evalCtx, traceResultDTO{
		TraceID: rec.TraceID, NumInvocations: len(invocations), MetricResults: []metricResultDTO{},
		ConversionWarnings: []string{}, AgentName: rec.Service,
	}, invocations, profileEvaluators(p), nil, e.getRecalJudge(), noVertexEval, e.getJev, nil)

	actual := online.Cost{JudgeTokens: e.recalTokens.Load() - before}
	scores := map[string]float64{}
	for _, m := range result.MetricResults {
		m = unscoredAsError(m)
		if m.Error == nil && m.Score != nil {
			scores[m.MetricName] = *m.Score
		}
	}
	actual.JevCalls = jevCalls.Load()
	e.budget.Settle(p, "", true, reserved, &actual, now)
	e.persistSpend(now, actual.JudgeTokens)
	return scores, anchorScored
}

// recalibrate re-scores the labelled sessions (anchors) of each metric, oldest re-score first, and records how far
// the new scores are from what people said. The drift over all anchors of a metric is reported; the drift over one
// tenant's anchors gates that tenant's findings on the metric (uncalibrated). A pass runs every
// findings.recalibrateEvery, and at once when the judges changed; one cut short by the budget is retried on the next
// tick.
func (e *OnlineEngine) recalibrate(ctx context.Context, now time.Time) {
	// A pass is due every findings.recalibrateEvery, and at once when the judges changed: a new rubric or judge model
	// is measured against the anchors before its scores drive anything.
	judges := e.judgesKey()
	if last, _ := e.store.OnlineState(recalJudgesKey); last == judges || last == "" {
		if v, err := e.store.OnlineState(recalibrateKey); err == nil && v != "" {
			if ms, perr := strconv.ParseInt(v, 10, 64); perr == nil && now.Sub(time.UnixMilli(ms)) < e.conf().Findings.RecalibrateEvery.D() {
				return
			}
		}
	}
	// Only labels young enough to count (the agreement window, or the pass interval when that is longer) are
	// anchors, and at most MaxLabelRows of them: this read must not grow with the table.
	anchorWindow := max(online.AgreementWindow, e.conf().Findings.RecalibrateEvery.D())
	all, err := e.store.OnlineLabels("", "", "", now.Add(-anchorWindow).UnixMilli(), online.MaxLabelRows)
	if err != nil {
		logx.Errorf("online: reading labels: %v", err)
		return
	}
	byMetric := map[string][]online.Label{}
	for _, l := range all {
		byMetric[l.Metric] = append(byMetric[l.Metric], *l)
	}
	// Every golden case is an anchor for as long as it is kept, whatever the age of its label.
	for _, l := range e.goldenAnchors() {
		byMetric[l.Metric] = append(byMetric[l.Metric], l)
	}
	metrics := make([]string, 0, len(byMetric))
	for m := range byMetric {
		metrics = append(metrics, m)
	}
	sort.Strings(metrics)

	picks := map[string][]online.Label{}
	var order []string
	queued := map[string]bool{}
	for _, m := range metrics {
		rescored := map[string]time.Time{}
		state, err := e.store.OnlineStatePrefix(anchorPrefix + m + "/")
		if err != nil {
			logx.Errorf("online: reading anchor times: %v", err)
			return
		}
		for key, v := range state {
			if ms, perr := strconv.ParseInt(v, 10, 64); perr == nil {
				rescored[online.AnchorKey(strings.TrimPrefix(key, anchorPrefix+m+"/"), m)] = time.UnixMilli(ms)
			}
		}
		picks[m] = online.PickAnchors(byMetric[m], rescored, online.AnchorsPerMetric)
		for _, l := range picks[m] {
			if !queued[l.SessionID] {
				queued[l.SessionID] = true
				order = append(order, l.SessionID)
			}
		}
	}

	newScores := map[string]map[string]float64{}
	attempted := map[string]bool{}
	budgetHit := false
	for _, id := range order {
		scores, res := e.rescoreSession(ctx, now, id)
		if res == anchorBudget {
			budgetHit = true
			break
		}
		attempted[id] = true
		if res == anchorScored {
			newScores[id] = scores
		}
		if ctx.Err() != nil {
			return
		}
	}

	for _, m := range metrics {
		var fresh, ref []float64
		type pair struct{ fresh, ref []float64 }
		byTenant := map[string]*pair{}
		for _, l := range picks[m] {
			if !attempted[l.SessionID] {
				continue
			}
			if err := e.store.SetOnlineState(anchorPrefix+m+"/"+l.SessionID, strconv.FormatInt(now.UnixMilli(), 10)); err != nil {
				logx.Warnf("online: saving anchor time: %v", err)
			}
			if s, ok := newScores[l.SessionID][m]; ok {
				fresh, ref = append(fresh, s), append(ref, l.Reference())
				t := byTenant[l.Tenant]
				if t == nil {
					t = &pair{}
					byTenant[l.Tenant] = t
				}
				t.fresh, t.ref = append(t.fresh, s), append(t.ref, l.Reference())
			}
		}
		if len(fresh) == 0 {
			continue
		}
		for tenant, t := range byTenant {
			td := online.Drift{MeanAbsDiff: online.MeanAbsDiff(t.fresh, t.ref), N: len(t.fresh), At: now.UTC(), Judges: judges}
			tb, _ := json.Marshal(td)
			if err := e.store.SetOnlineState(tenantDriftPrefix+m+"/"+tenant, string(tb)); err != nil {
				logx.Warnf("online: saving drift: %v", err)
			}
		}
		d := online.Drift{MeanAbsDiff: online.MeanAbsDiff(fresh, ref), N: len(fresh), At: now.UTC(), Judges: judges}
		b, _ := json.Marshal(d)
		if err := e.store.SetOnlineState(driftPrefix+m, string(b)); err != nil {
			logx.Warnf("online: saving drift: %v", err)
		}
		logx.Infof("online: judge drift on %s: %.3f over %d anchor(s)", m, d.MeanAbsDiff, d.N)
	}

	if budgetHit {
		e.lSkippedBudget.Add(1)
		return
	}
	if err := e.store.SetOnlineState(recalibrateKey, strconv.FormatInt(now.UnixMilli(), 10)); err != nil {
		logx.Warnf("online: saving recalibration time: %v", err)
	}
	if err := e.store.SetOnlineState(recalJudgesKey, judges); err != nil {
		logx.Warnf("online: saving the judges of the recalibration: %v", err)
	}
}

// isJevMetric reports whether a metric is scored by the Jev decision model, which is metered in calls, not tokens.
func isJevMetric(name string) bool {
	return decision.IsMetric(name) || strings.HasPrefix(name, "jev:")
}
