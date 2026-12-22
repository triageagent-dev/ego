package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/triageagent-dev/ego/internal/adk"
	"github.com/triageagent-dev/ego/internal/decision"
	"github.com/triageagent-dev/ego/internal/eval"
	"github.com/triageagent-dev/ego/internal/logx"
	"github.com/triageagent-dev/ego/internal/mcptools"
	"github.com/triageagent-dev/ego/internal/online"
	tracepkg "github.com/triageagent-dev/ego/internal/trace"
)

// The golden set (docs/golden.md): cases made of the sessions people checked, the scoring of their replays, and the
// comparison a correction is verified with. The decisions live in internal/online/golden.go.

// Counters of GET /api/online/status for the golden set.
const (
	countGoldenReplayed = "golden_replayed"
	countGoldenUnknown  = "golden_unknown_case"
	countGoldenOff      = "golden_disabled"
	countGoldenCap      = "golden_daily_cap"
	countGoldenLive     = "golden_on_live_session"
)

// goldenReplaysPerCase bounds a tenant's replays in a UTC day at this many per case it may keep: room for a few
// versions of the whole set, and an end to a sender that marks every session a replay, which would otherwise spend
// its share of the judge budget outside the sampler's rates.
const goldenReplaysPerCase = 3

// maxGoldenListed bounds one listing of cases.
const maxGoldenListed = 500

// Bounds in bytes, since one case may hold online.MaxGoldenBytes: what one answer of get_golden_cases carries, and what
// a golden set read as an eval set loads. Variables so a test can lower them.
var (
	maxGoldenReplayBytes  = 8 << 20
	maxGoldenEvalSetBytes = 32 << 20
)

// goldenCaseOf is the golden case a session says it replays: the attribute on any of its spans.
func goldenCaseOf(spans []*tracepkg.Span) string {
	for _, sp := range spans {
		if id := strings.TrimSpace(sp.TagString(online.GoldenCaseAttr)); id != "" {
			return id
		}
	}
	return ""
}

// judgesKey identifies the judges of every profile in force, so a changed rubric, model or scoring revision is seen.
func (e *OnlineEngine) judgesKey() string {
	var parts []string
	for _, p := range e.conf().Profiles {
		parts = append(parts, p.Key()+"="+p.Judges())
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, ";")))
	return hex.EncodeToString(sum[:8])
}

// goldenAnchors is every score a person stands behind in the golden set, as labels, for the anchor pass.
func (e *OnlineEngine) goldenAnchors() []online.Label {
	if !e.conf().Golden.Enabled {
		return nil
	}
	cases, err := e.store.GoldenCases("", "", online.MaxLabelRows, false)
	if err != nil {
		logx.Warnf("online: reading golden cases: %v", err)
		return nil
	}
	var out []online.Label
	for _, c := range cases {
		for metric, score := range c.Truth {
			s := score
			out = append(out, online.Label{
				ID: "golden/" + c.ID + "/" + metric, SessionID: c.SessionID, Tenant: c.Tenant, Kind: c.Kind, Metric: metric,
				JudgeScore: score, Verdict: online.VerdictAgree, Score: &s, CreatedAt: c.UpdatedAt,
			})
		}
	}
	return out
}

// caseOfSession builds the case of a scored session from its trace and its scoring record. ok is false when the
// session has no conversation left to keep, or one too large to.
func (e *OnlineEngine) caseOfSession(rec onlineEvalRow, now time.Time) (*online.GoldenCase, bool) {
	tr, have := e.sessions.Trace(rec.SessionID)
	if !have {
		return nil, false
	}
	conv := adk.ConvertTrace(tr).Invocations
	if len(conv) == 0 {
		return nil, false
	}
	if len(conv) > online.MaxGoldenTurns {
		conv = conv[len(conv)-online.MaxGoldenTurns:]
	}
	if b, err := json.Marshal(conv); err != nil || len(b) > online.MaxGoldenBytes {
		return nil, false
	}
	c := &online.GoldenCase{
		ID: newRandomID("case"), Tenant: rec.Tenant, Kind: rec.Kind, SessionID: rec.SessionID,
		CreatedAt: now.UTC(), UpdatedAt: now.UTC(),
	}
	c.Conversation, c.Profile = conv, rec.Profile
	c.Scores = map[string]float64{}
	if scores, err := e.store.OnlineScoresOf(rec.SessionID); err == nil {
		for _, sc := range scores {
			if sc.Score != nil && sc.Status != "errored" {
				c.Scores[sc.Metric] = *sc.Score
			}
			c.Version, c.Model = sc.Version, sc.Model
		}
	}
	return c, true
}

// grown reports whether the session was scored again over more turns than the case holds: its case, its scores and
// what people said of them describe a conversation that has since gone on.
func grown(c *online.GoldenCase, rec onlineEvalRow) bool {
	return len(c.Conversation) < online.MaxGoldenTurns && rec.Invocations > len(c.Conversation)
}

// caseFor returns the case of a scored session to fold a verdict into: the stored one, built again from the trace
// when the session has grown since (its id and creation kept, its truth dropped: it was said of fewer turns), or a
// new one. ok is false when there is nothing to keep. Call with gmu held.
func (e *OnlineEngine) caseFor(rec onlineEvalRow, now time.Time) (c *online.GoldenCase, isNew, ok bool) {
	stored, exists, err := e.store.GoldenCaseOfSession(rec.SessionID)
	if err != nil {
		logx.Warnf("golden: reading the case of %s: %v", rec.SessionID, err)
		return nil, false, false
	}
	if exists && !grown(stored, rec) {
		return stored, false, true
	}
	fresh, built := e.caseOfSession(rec, now)
	if !built {
		// The trace is gone: the stored case, if any, is still what there is.
		return stored, false, exists
	}
	if exists {
		fresh.ID, fresh.CreatedAt, fresh.Source, fresh.By = stored.ID, stored.CreatedAt, stored.Source, stored.By
		return fresh, false, true
	}
	return fresh, true, true
}

// promoteLabel makes the labelled session a golden case, or folds the label into the case it already is. A case
// left with no score a person stands behind is removed. It never fails the label: what goes wrong is logged.
func (e *OnlineEngine) promoteLabel(l *online.Label, rec onlineEvalRow) {
	if !e.conf().Golden.Enabled || rec.Lane == laneGolden {
		return
	}
	e.gmu.Lock()
	defer e.gmu.Unlock()
	c, isNew, ok := e.caseFor(rec, l.CreatedAt)
	if !ok {
		return
	}
	if isNew {
		if l.Verdict == online.VerdictDisagree && l.Score == nil {
			return // nothing a person stands behind yet
		}
		c.Source, c.By = online.GoldenFromLabel, l.By
	}
	c.ApplyLabel(*l, e.conf().Findings.MinScore)
	c.UpdatedAt = l.CreatedAt
	// Nothing a person stands behind is left, however the case was made: it is no anchor and no reference.
	if len(c.Truth) == 0 {
		if !isNew {
			if err := e.store.DeleteGoldenCase(c.ID); err != nil {
				logx.Warnf("golden: removing case %s: %v", c.ID, err)
			}
		}
		return
	}
	if err := e.store.UpsertGoldenCase(c); err != nil {
		logx.Warnf("golden: storing case %s: %v", c.ID, err)
		return
	}
	if err := e.store.TrimGoldenCases(c.Tenant, c.Kind, e.conf().Golden.MaxCases); err != nil {
		logx.Warnf("golden: trimming %s/%s: %v", c.Tenant, c.Kind, err)
	}
}

// goldenEvaluators is what a replay is scored with: the profile's own evaluators and, for a case whose conversation
// is a reference, the comparisons with it. The tool trajectory is compared in order, since a replay may call one
// more tool than the reference and still be right.
func goldenEvaluators(p online.Profile, c *online.GoldenCase) []evaluatorConfigDTO {
	out := profileEvaluators(p)
	if !c.Good {
		return out
	}
	tools := false
	for _, inv := range c.Conversation {
		if len(inv.ToolCalls()) > 0 {
			tools = true
		}
	}
	if tools {
		out = append(out, evaluatorConfigDTO{Name: "tool_trajectory_avg_score", TrajectoryMatchType: string(eval.MatchInOrder)})
	}
	if p.UsesJudge() {
		out = append(out, evaluatorConfigDTO{Name: "final_response_match_v2", NumSamples: 1})
	}
	return out
}

// processGolden scores the replay of a golden case: a session whose spans carry ego.golden_case. The case must be
// of the sender's own tenant. The scores go to golden_scores and a "golden" run of the version, never to the live
// series; the session's record in online_evals keeps it from being scored twice and carries the spend. It reports
// whether the replay was scored, which is when its context documents are kept. live says the live series scored the
// session before: that record and its scores then stay, and only take on what the replay covered and spent.
func (e *OnlineEngine) processGolden(ctx context.Context, mark uint64, sessionID string, spans []*tracepkg.Span, invocations []adk.Invocation, caseID string, live bool) (scored bool) {
	if !e.conf().Golden.Enabled {
		e.count(countGoldenOff)
		return false
	}
	if len(invocations) == 0 {
		e.count(online.SkipNoInvocs)
		return false
	}
	f := online.FeaturesOf(sessionID, spans, e.tenantAttr)
	label := f.Tenant
	f.Tenant = tenantKey(e.sessions.SenderOf(sessionID), label)
	c, ok, err := e.store.GoldenCase(caseID)
	if err != nil {
		logx.Errorf("golden: %v", err)
		return false
	}
	// A case of another tenant is answered as one that does not exist.
	if !ok || c.Tenant != f.Tenant {
		e.count(countGoldenUnknown)
		return false
	}
	p, ok := e.conf().Match(c.Kind, f.Service, label)
	if !ok {
		e.count(online.SkipNoProfile)
		return false
	}
	f.Kind = c.Kind
	now := e.now()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if n, err := e.store.GoldenReplaysSince(f.Tenant, day.UnixMilli()); err != nil {
		logx.Errorf("golden: %v", err)
		return false
	} else if n >= goldenReplaysPerCase*e.conf().Golden.MaxCases {
		e.count(countGoldenCap)
		return false
	}
	covered := len(invocations)
	// Turn n of the replay answers turn n of the case; what one has beyond the other has nothing to be compared with.
	ref := c.Conversation
	n := min(len(invocations), len(ref))
	invocations, ref = invocations[:n], ref[:n]
	if n > p.MaxInvocations {
		invocations, ref = invocations[n-p.MaxInvocations:], ref[n-p.MaxInvocations:]
	}
	sender := online.SenderOf(f.Tenant)
	// The comparison with the reference is a second reading of the same text.
	reserved, ok := e.budget.Reserve(p, sender, false, 2*judgedTokens(invocations), now)
	if !ok {
		e.count(online.SkipBudget)
		return false
	}
	evalCtx, cancel := context.WithTimeout(ctx, onlineEvalTimeout)
	defer cancel()
	var jevCalls atomic.Int64
	evalCtx = decision.CountCalls(evalCtx, &jevCalls)
	e.judgeTokens.Store(0)
	scoringStart := time.Now()
	result := evaluateInvocations(evalCtx, traceResultDTO{
		TraceID: f.TraceID, NumInvocations: len(invocations), MetricResults: []metricResultDTO{},
		ConversionWarnings: []string{}, AgentName: f.Service, Model: f.Model,
	}, invocations, goldenEvaluators(p, c),
		&adk.EvalSet{EvalSetID: online.GoldenSetID(c.Tenant, c.Kind), EvalCases: []adk.EvalCase{{EvalID: c.ID, Conversation: ref}}},
		e.getJudge(evalCtx), noVertexEval, e.getJev, nil)
	scoringMs := time.Since(scoringStart).Milliseconds()
	for i := range result.MetricResults {
		result.MetricResults[i] = unscoredAsError(result.MetricResults[i])
	}
	actual := online.Cost{JudgeTokens: e.judgeTokens.Load(), JevCalls: jevCalls.Load()}
	e.budget.Settle(p, sender, false, reserved, &actual, now)

	e.sessions.purgeGate.RLock()
	defer e.sessions.purgeGate.RUnlock()
	if e.sessions.purgedSince(mark, sessionID, c.SessionID) {
		e.persistSpend(now, actual.JudgeTokens)
		return false
	}
	version := f.Version
	if version == "" {
		version = "unversioned"
	}
	var scores []online.GoldenScore
	for _, m := range result.MetricResults {
		if m.Score != nil && m.Error == nil && runStatusFromMetric(m) != "skipped" {
			scores = append(scores, online.GoldenScore{CaseID: c.ID, SessionID: sessionID, Version: version, Metric: m.MetricName, Score: *m.Score, At: now.UTC()})
		}
	}
	if err := e.store.InsertGoldenScores(c.Tenant, c.Kind, scores); err != nil {
		logx.Errorf("golden: storing the scores of %s: %v", sessionID, err)
	}
	runID := e.recordRun("golden", version, f, p, result, now, scoringMs)
	if live {
		if err := e.store.ExtendOnlineEval(sessionID, covered, actual); err != nil {
			logx.Errorf("golden: storing the record of %s: %v", sessionID, err)
		}
		e.count(countGoldenLive)
	} else if err := e.store.InsertOnlineEval(onlineEvalRow{
		SessionID: sessionID, TraceID: f.TraceID, AtMs: now.UnixMilli(), Tenant: f.Tenant, Kind: f.Kind, Service: f.Service,
		Profile: p.Key(), Lane: laneGolden, Reasons: "golden:" + c.ID, JudgeTokens: actual.JudgeTokens, JevCalls: actual.JevCalls,
		RunID: runID, Invocations: covered,
	}, f.Version, f.Model, nil); err != nil {
		logx.Errorf("golden: storing the record of %s: %v", sessionID, err)
	}
	e.count(countGoldenReplayed)
	return true
}

// recordedScores is, per case, the scores it was recorded with: what a first replay is compared with. They are the
// profile's own metrics only. The comparisons with the reference have no recorded value (a case is not scored
// against itself), so they are first compared between two replays: a first replay that words a right answer
// differently must not read as a regression.
func recordedScores(cases []*online.GoldenCase) map[string]map[string]float64 {
	out := map[string]map[string]float64{}
	for _, c := range cases {
		out[c.ID] = c.Scores
	}
	return out
}

// goldenComparison compares the replay of (tenant, kind) at version with what came before; nil when the version was
// not replayed.
func (e *OnlineEngine) goldenComparison(tenant, kind, version string) *online.GoldenComparison {
	scores, err := e.store.GoldenScores(tenant, kind)
	if err != nil || len(scores) == 0 {
		return nil
	}
	cases, err := e.store.GoldenSeriesCases(tenant, kind)
	if err != nil {
		return nil
	}
	return online.CompareGolden(scores, recordedScores(cases), version, e.conf().Detector.MinDrop)
}

// goldenTenant resolves the tenant of a call: the one named, or the only one the role has. named is false when
// neither gives one, which for a list means every tenant the role may see. The empty tenant is a tenant (sessions
// sent with no tenant label), so it cannot be told from "not named" by its value.
func goldenTenant(info RoleInfo, tenant string) (key string, named bool, err error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		if t, ok := singleTenant(info); ok {
			return t, true, nil
		}
		return "", false, nil
	}
	if !info.AllowsAnyTenant([]string{tenant}) {
		return "", false, notFound("tenant")
	}
	return tenant, true, nil
}

func (e *OnlineEngine) goldenReady(info RoleInfo) error {
	switch {
	case e == nil:
		return errOnlineUnavailable
	case info.Scoped():
		return errAgentScopedOnline
	case !e.conf().Golden.Enabled:
		return &statusError{http.StatusConflict, "the golden set is disabled in the online config"}
	}
	return nil
}

// GoldenCases lists the cases of the tenants info may see, last updated first, without their conversations.
func (e *OnlineEngine) GoldenCases(info RoleInfo, tenant, kind string, limit int) ([]online.GoldenCase, error) {
	out := []online.GoldenCase{}
	err := e.eachGolden(info, tenant, kind, limit, 0, false, func(c *online.GoldenCase) (bool, error) {
		out = append(out, *c)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// eachGolden hands fn the cases a role may see, last updated first, past the first offset, until fn returns false. The
// role is applied to the ids before any case is loaded, so a sender's agent gets its own cases however many other
// tenants keep; one case is loaded at a time, with its conversation when whole, so what fn does not keep is not held.
func (e *OnlineEngine) eachGolden(info RoleInfo, tenant, kind string, limit, offset int, whole bool,
	fn func(*online.GoldenCase) (more bool, err error)) error {
	if err := e.goldenReady(info); err != nil {
		return err
	}
	tenant, named, err := goldenTenant(info, tenant)
	if err != nil {
		return err
	}
	if limit <= 0 || limit > maxGoldenListed {
		limit = maxGoldenListed
	}
	keys, err := e.store.GoldenCaseKeys(tenant, named, strings.TrimSpace(kind))
	if err != nil {
		return err
	}
	keys = filterByTenant(keys, info, func(k goldenKey) string { return k.Tenant })
	keys = keys[min(max(offset, 0), len(keys)):]
	if len(keys) > limit {
		keys = keys[:limit]
	}
	get := e.store.GoldenCaseLight
	if whole {
		get = e.store.GoldenCase
	}
	for _, k := range keys {
		c, ok, err := get(k.ID)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if more, err := fn(c); err != nil || !more {
			return err
		}
	}
	return nil
}

// GoldenReplays answers get_golden_cases: the cases as an agent replays them, the inputs without the answers. It stops
// before maxGoldenReplayBytes, but never before the first case, so a caller that goes on with offset reaches them all.
func (e *OnlineEngine) GoldenReplays(info RoleInfo, tenant, kind string, limit, offset int, withContext bool) ([]online.GoldenReplay, error) {
	if limit <= 0 {
		limit = 20
	}
	out, size := []online.GoldenReplay{}, 0
	err := e.eachGolden(info, tenant, kind, limit, offset, true, func(c *online.GoldenCase) (bool, error) {
		r := c.Replay(withContext)
		b, err := json.Marshal(r)
		if err != nil {
			return false, err
		}
		if size += len(b); size > maxGoldenReplayBytes && len(out) > 0 {
			return false, nil
		}
		out = append(out, r)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AddGoldenCase makes a scored session a golden case by hand: the person stands behind its scores as they are. A
// sender's token is refused, as for a label: the agent under evaluation does not choose its own references.
func (e *OnlineEngine) AddGoldenCase(info RoleInfo, by, sessionID, note string) (*online.GoldenCase, error) {
	if err := e.goldenReady(info); err != nil {
		return nil, err
	}
	if info.Role != RoleAdmin && info.Role != RoleMember {
		return nil, &statusError{http.StatusForbidden, "this role cannot add golden cases"}
	}
	if info.FromSender {
		return nil, &statusError{http.StatusForbidden, "a sender token cannot add golden cases"}
	}
	sessionID, note = strings.TrimSpace(sessionID), strings.TrimSpace(note)
	if sessionID == "" {
		return nil, &statusError{http.StatusBadRequest, "sessionId is required"}
	}
	if len([]rune(note)) > online.MaxLabelNoteChars {
		return nil, &statusError{http.StatusBadRequest, "note is at most " + strconv.Itoa(online.MaxLabelNoteChars) + " characters"}
	}
	e.sessions.purgeGate.RLock()
	defer e.sessions.purgeGate.RUnlock()
	rec, ok, err := e.store.OnlineEval(sessionID)
	if err != nil {
		return nil, err
	}
	if !ok || rec.Lane == laneGolden || !info.AllowsAnyTenant([]string{rec.Tenant}) {
		return nil, notFound("scored session")
	}
	now := e.now()
	e.gmu.Lock()
	defer e.gmu.Unlock()
	c, _, ok := e.caseFor(rec, now)
	if !ok {
		return nil, &statusError{http.StatusConflict, "the session has no conversation to keep, or one too long for a case"}
	}
	// Added by hand, whatever made it first: the person now stands behind all of its scores.
	c.Source = online.GoldenManual
	if len(c.Scores) == 0 {
		return nil, &statusError{http.StatusConflict, "the session has no online score to stand behind"}
	}
	// The scores of record: a label a person already gave wins over the judge's score.
	if c.Truth == nil {
		c.Truth = map[string]float64{}
	}
	for metric, s := range c.Scores {
		if _, labelled := c.Truth[metric]; !labelled {
			c.Truth[metric] = s
		}
	}
	if note != "" {
		if c.Notes == nil {
			c.Notes = map[string]string{}
		}
		c.Notes[""] = note
	}
	c.By, c.UpdatedAt = clipRunes(strings.TrimSpace(by), online.MaxLabelByChars), now.UTC()
	c.Good = online.IsGood(c.Truth, c.Scores, e.conf().Findings.MinScore)
	if err := e.store.UpsertGoldenCase(c); err != nil {
		return nil, err
	}
	if err := e.store.TrimGoldenCases(c.Tenant, c.Kind, e.conf().Golden.MaxCases); err != nil {
		logx.Warnf("golden: trimming %s/%s: %v", c.Tenant, c.Kind, err)
	}
	c.Conversation = nil
	return c, nil
}

// RemoveGoldenCase deletes a case and the scores of its replays.
func (e *OnlineEngine) RemoveGoldenCase(info RoleInfo, id string) error {
	if err := e.goldenReady(info); err != nil {
		return err
	}
	if info.Role != RoleAdmin && info.Role != RoleMember {
		return &statusError{http.StatusForbidden, "this role cannot remove golden cases"}
	}
	if info.FromSender {
		return &statusError{http.StatusForbidden, "a sender token cannot remove golden cases"}
	}
	c, ok, err := e.store.GoldenCase(strings.TrimSpace(id))
	if err != nil {
		return err
	}
	if !ok || !info.AllowsAnyTenant([]string{c.Tenant}) {
		return notFound("golden case")
	}
	return e.store.DeleteGoldenCase(c.ID)
}

// GoldenResults answers get_golden_results: how the golden set of one (tenant, kind) did at each version it was
// replayed at, and the newest (or the named) version against what came before it.
func (e *OnlineEngine) GoldenResults(info RoleInfo, tenant, kind, version string) (*mcptools.GoldenResults, error) {
	if err := e.goldenReady(info); err != nil {
		return nil, err
	}
	kind = strings.TrimSpace(kind)
	if kind == "" {
		return nil, &statusError{http.StatusBadRequest, "kind is required"}
	}
	tenant, named, err := goldenTenant(info, tenant)
	if err != nil {
		return nil, err
	}
	// Not named: only a role with no tenant limit may mean the empty tenant, the one of sessions sent with no label.
	if !named && info.TenantScoped() {
		return nil, &statusError{http.StatusBadRequest, "tenant is required: name it, or use a token limited to one tenant"}
	}
	cases, err := e.store.GoldenSeriesCases(tenant, kind)
	if err != nil {
		return nil, err
	}
	scores, err := e.store.GoldenScores(tenant, kind)
	if err != nil {
		return nil, err
	}
	out := &mcptools.GoldenResults{Tenant: tenant, Kind: kind, Cases: len(cases), Versions: []mcptools.GoldenVersion{}}
	for _, c := range cases {
		if c.Good {
			out.Good++
		}
	}
	versions := online.GoldenVersions(scores)
	for _, v := range versions {
		gv := mcptools.GoldenVersion{Version: v, PerMetric: map[string]float64{}}
		seen := map[string]bool{}
		sums, counts := map[string]float64{}, map[string]int{}
		var total float64
		var n int
		// The newest score of each (case, metric), as the comparison counts them: a case replayed twice at one
		// version counts once.
		for _, s := range online.LatestGoldenScores(scores, v) {
			seen[s.CaseID] = true
			sums[s.Metric] += s.Score
			counts[s.Metric]++
			total += s.Score
			n++
			if gv.At.IsZero() || s.At.After(gv.At) {
				gv.At = s.At
			}
		}
		gv.Cases = len(seen)
		if n > 0 {
			gv.Mean = total / float64(n)
		}
		for m, sum := range sums {
			gv.PerMetric[m] = sum / float64(counts[m])
		}
		out.Versions = append(out.Versions, gv)
	}
	version = strings.TrimSpace(version)
	if version == "" && len(versions) > 0 {
		version = versions[len(versions)-1]
	}
	if version != "" {
		out.Comparison = online.CompareGolden(scores, recordedScores(cases), version, e.conf().Detector.MinDrop)
	}
	return out, nil
}

// goldenEvalSets lists the golden sets as eval sets, so the interactive evaluation can run against one by id.
func (s *SQLiteStore) goldenEvalSets() ([]evalSetSummaryDTO, error) {
	series, err := s.GoldenSeries()
	if err != nil {
		return nil, err
	}
	var out []evalSetSummaryDTO
	for _, g := range series {
		if g.Good == 0 {
			continue
		}
		at := time.UnixMilli(g.UpdatedMs).UTC().Format(time.RFC3339)
		out = append(out, evalSetSummaryDTO{
			EvalSetID: online.GoldenSetID(g.Tenant, g.Kind), Name: "golden · " + g.Tenant + " · " + g.Kind,
			Description: "The sessions of this tenant and kind that people checked and accepted", NumCases: g.Good,
			CreatedAt: at, UpdatedAt: at,
		})
	}
	return out, nil
}

// goldenEvalSet is the golden set of one (tenant, kind) as an eval set: its reference cases.
func (s *SQLiteStore) goldenEvalSet(id string) (adk.EvalSet, bool, error) {
	tenant, kind, ok := online.ParseGoldenSetID(id)
	if !ok {
		return adk.EvalSet{}, false, nil
	}
	// Exactly this tenant: the empty tenant is one (sessions sent with no label), not "every tenant".
	cases, err := s.GoldenReferences(tenant, kind, maxGoldenListed, maxGoldenEvalSetBytes)
	if err != nil {
		return adk.EvalSet{}, false, err
	}
	set := adk.EvalSet{EvalSetID: id, Name: "golden · " + tenant + " · " + kind}
	for _, c := range cases {
		set.EvalCases = append(set.EvalCases, adk.EvalCase{EvalID: c.ID, Conversation: c.Conversation})
	}
	return set, len(set.EvalCases) > 0, nil
}
