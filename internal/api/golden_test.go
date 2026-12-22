package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/triageagent-dev/ego/internal/adk"
	"github.com/triageagent-dev/ego/internal/eval"
	"github.com/triageagent-dev/ego/internal/mcptools"
	"github.com/triageagent-dev/ego/internal/online"
)

// replayBody is a session that replays a golden case: the case id on its root span, under its own version.
func replayBody(traceID string, startMs int64, caseID, version, input, output string) map[string]any {
	body := onlineSessionBody(traceID, startMs, "rca", input, output)
	rs := body["resourceSpans"].([]any)[0].(map[string]any)
	for _, a := range rs["resource"].(map[string]any)["attributes"].([]any) {
		if m := a.(map[string]any); m["key"] == "service.version" {
			m["value"] = map[string]any{"stringValue": version}
		}
	}
	root := rs["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)[0].(map[string]any)
	root["attributes"] = append(root["attributes"].([]any), map[string]any{"key": online.GoldenCaseAttr, "value": map[string]any{"stringValue": caseID}})
	return body
}

func TestALabelMakesTheSessionAGoldenCase(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	acme := f.seed("acme", 0.9, f.now.Add(-time.Hour), "v1", "why is checkout slow", "get_pods")
	globex := f.seed("globex", 0.2, f.now.Add(-time.Hour), "v1", "why is search down", "get_pods")

	if _, err := f.e.LabelSession(adminInfo, "ops-user", labelIn(acme, online.VerdictAgree)); err != nil {
		t.Fatal(err)
	}
	cases, err := f.e.GoldenCases(adminInfo, "", "", 0)
	if err != nil || len(cases) != 1 {
		t.Fatalf("cases = %v %v", cases, err)
	}
	c := cases[0]
	if c.SessionID != acme || c.Tenant != "acme" || c.Kind != "rca" || !c.Good || c.Source != online.GoldenFromLabel ||
		c.Truth["hallucinations_v1"] != 0.9 || c.Version != "v1" || c.By != "ops-user" || c.Conversation != nil {
		t.Errorf("case = %+v", c)
	}
	// The stored case holds the conversation; the agent is handed the inputs and what the reference called, no answer.
	replays, err := f.e.GoldenReplays(member("acme"), "", "rca", 0, 0, false)
	if err != nil || len(replays) != 1 || len(replays[0].Turns) != 1 || replays[0].Turns[0].User != "why is checkout slow" ||
		len(replays[0].Tools) != 1 || replays[0].Tools[0] != "get_pods" {
		t.Fatalf("replays = %+v %v", replays, err)
	}

	// A person's low score keeps the case, as a known failure, not a reference.
	in := labelIn(acme, online.VerdictDisagree)
	in.Score = ptr(0.1)
	f.now = f.now.Add(time.Minute)
	if _, err := f.e.LabelSession(adminInfo, "", in); err != nil {
		t.Fatal(err)
	}
	if cases, _ = f.e.GoldenCases(adminInfo, "acme", "", 0); len(cases) != 1 || cases[0].Good || cases[0].Truth["hallucinations_v1"] != 0.1 || cases[0].ID != c.ID {
		t.Errorf("after a low score = %+v", cases)
	}
	// A disagreement with no score leaves nothing a person stands behind: the case goes.
	f.now = f.now.Add(time.Minute)
	if _, err := f.e.LabelSession(adminInfo, "", labelIn(acme, online.VerdictDisagree)); err != nil {
		t.Fatal(err)
	}
	if cases, _ = f.e.GoldenCases(adminInfo, "", "", 0); len(cases) != 0 {
		t.Errorf("after a bare disagreement = %+v", cases)
	}

	// By hand: the session's scores as they are. A sender's token and a viewer are refused; a foreign tenant is 404.
	if _, err := f.e.AddGoldenCase(RoleInfo{Role: RoleMember, Tenants: []string{"globex"}, FromSender: true}, "", globex, ""); statusOf(err) != 403 {
		t.Errorf("sender add = %v, want 403", err)
	}
	if _, err := f.e.AddGoldenCase(RoleInfo{Role: RoleViewer}, "", globex, ""); statusOf(err) != 403 {
		t.Errorf("viewer add = %v, want 403", err)
	}
	if _, err := f.e.AddGoldenCase(member("acme"), "", globex, ""); statusOf(err) != 404 {
		t.Errorf("foreign add = %v, want 404", err)
	}
	added, err := f.e.AddGoldenCase(member("globex"), "g-user", globex, "the known bad one")
	if err != nil || added.Good || added.Source != online.GoldenManual || added.Truth["hallucinations_v1"] != 0.2 || added.Notes[""] != "the known bad one" {
		t.Fatalf("manual add = %+v %v", added, err)
	}
	if cases, _ = f.e.GoldenCases(member("acme"), "", "", 0); len(cases) != 0 {
		t.Errorf("another tenant's cases are listed: %+v", cases)
	}
	if _, err := f.e.GoldenCases(member("acme"), "globex", "", 0); statusOf(err) != 404 {
		t.Errorf("naming a foreign tenant = %v, want 404", err)
	}
	if err := f.e.RemoveGoldenCase(member("acme"), added.ID); statusOf(err) != 404 {
		t.Errorf("foreign remove = %v, want 404", err)
	}
	if err := f.e.RemoveGoldenCase(member("globex"), added.ID); err != nil {
		t.Fatal(err)
	}
	if cases, _ = f.e.GoldenCases(adminInfo, "", "", 0); len(cases) != 0 {
		t.Errorf("after remove = %+v", cases)
	}
}

func statusOf(err error) int {
	if se, ok := err.(*statusError); ok {
		return se.Status
	}
	return 0
}

func TestGoldenReplayIsScoredAgainstTheCaseAndKeptOutOfTheLiveSeries(t *testing.T) {
	e, sessions, archive, fake := newTestEngine(t, anchorConfig)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	ctx := context.Background()
	var caseIDs []string
	for i := 0; i < 3; i++ {
		trace := fmt.Sprintf("%012d0001", i+1)
		sessions.Ingest(onlineSessionBody(trace, now.UnixMilli(), "rca", fmt.Sprintf("why is service %c down", 'a'+i), "an answer"))
		id := "otlp-" + trace[:12]
		e.process(ctx, id)
		if _, err := e.LabelSession(adminInfo, "", mcptools.LabelInput{SessionID: id, Metric: rubricMetric, Verdict: online.VerdictAgree}); err != nil {
			t.Fatal(err)
		}
		c, ok, _ := archive.GoldenCaseOfSession(id)
		if !ok || !c.Good || len(c.Conversation) != 1 {
			t.Fatalf("case of %s = %+v", id, c)
		}
		caseIDs = append(caseIDs, c.ID)
	}
	live, _ := archive.OnlineSamples(0)
	replay := func(n int, version string) {
		for i, id := range caseIDs {
			trace := fmt.Sprintf("%06d%06d0001", n, i+1)
			sessions.Ingest(replayBody(trace, now.UnixMilli(), id, version, fmt.Sprintf("why is service %c down", 'a'+i), "a new answer"))
			e.process(ctx, "otlp-"+trace[:12])
		}
	}
	now = now.Add(time.Hour)
	replay(1, "v2")
	scores, _ := archive.GoldenScores("shop", "rca")
	if len(scores) != 3 || scores[0].Version != "v2" || scores[0].Metric != rubricMetric || scores[0].Score != 1 {
		t.Fatalf("golden scores = %+v", scores)
	}
	if after, _ := archive.OnlineSamples(0); len(after) != len(live) {
		t.Errorf("a replay entered the live series: %d samples, was %d", len(after), len(live))
	}
	if counts, _ := archive.OnlineScoredCounts(0); len(counts) != 1 || counts[0].Sessions != 3 {
		t.Errorf("replays count as scored sessions: %+v", counts)
	}
	res, err := e.GoldenResults(member("shop"), "", "rca", "")
	if err != nil || res.Cases != 3 || res.Good != 3 || len(res.Versions) != 1 || res.Comparison == nil ||
		res.Comparison.Against != online.RecordedVersion || res.Comparison.Verdict != online.GoldenOK {
		t.Fatalf("results after v2 = %+v %v", res, err)
	}
	// The replay is a run of its own, named by its version.
	runs, _ := archive.ListRuns(nil, 50, "")
	golden := 0
	for _, r := range runs {
		if r.Spec.Approach == "golden" {
			golden++
		}
	}
	if golden != 1 {
		t.Errorf("golden runs = %d, want 1", golden)
	}

	// The next version answers the same inputs worse: the comparison says so, case by case.
	now = now.Add(time.Hour)
	fake.reply = judgeSaysNo
	replay(2, "v3")
	res, _ = e.GoldenResults(adminInfo, "shop", "rca", "")
	if res.Comparison == nil || res.Comparison.Version != "v3" || res.Comparison.Against != "v2" ||
		res.Comparison.Verdict != online.GoldenRegressed || len(res.Comparison.Regressed) != 3 {
		t.Fatalf("results after v3 = %+v", res.Comparison)
	}
	if cmp := e.goldenComparison("shop", "rca", "v2"); cmp == nil || cmp.Verdict != online.GoldenOK {
		t.Errorf("v2 named = %+v", cmp)
	}

	// A case that does not exist, and a session scored twice.
	before := len(scores)
	sessions.Ingest(replayBody("9999999999990001", now.UnixMilli(), "case-nope", "v3", "q", "a"))
	e.process(ctx, "otlp-999999999999")
	e.process(ctx, "otlp-000002000001")
	if scores, _ = archive.GoldenScores("shop", "rca"); len(scores) != before+3 {
		t.Errorf("golden scores = %d, want %d", len(scores), before+3)
	}
	if e.status().Counts[countGoldenUnknown] != 1 || e.status().Counts[countGoldenReplayed] != 6 {
		t.Errorf("counts = %v", e.status().Counts)
	}

	// The golden set is an eval set the interactive evaluation can name.
	sets, _ := archive.goldenEvalSets()
	setID := online.GoldenSetID("shop", "rca")
	if len(sets) != 1 || sets[0].EvalSetID != setID || sets[0].NumCases != 3 {
		t.Fatalf("golden eval sets = %+v", sets)
	}
	set, ok, err := archive.GetEvalSet(setID)
	if err != nil || !ok || len(set.EvalCases) != 3 {
		t.Fatalf("golden eval set = %+v %v %v", set, ok, err)
	}
	// With several cases a trace is matched by its first message, and one that matches none has no reference.
	if got := eval.FindExpectedInvocations(set.EvalCases[1].Conversation, &set); len(got) != 1 || got[0].UserText() != set.EvalCases[1].Conversation[0].UserText() {
		t.Errorf("matched case = %+v", got)
	}
	if got := eval.FindExpectedInvocations([]adk.Invocation{{UserContent: adk.TextOnly("user", "something else")}}, &set); got != nil {
		t.Errorf("a trace that matches no case got a reference: %+v", got)
	}
}

func TestVerification_AGoldenSetThatRegressedFailsTheCorrection(t *testing.T) {
	f, fd, c := verifyFixture(t, "v2")
	f.seedAfter(6, 0.95, "v2", time.Minute)
	at := f.now.Add(2 * time.Minute)
	var scores []online.GoldenScore
	for i := 0; i < 3; i++ {
		gc := &online.GoldenCase{ID: fmt.Sprintf("case-%d", i), Tenant: "acme", Kind: "rca", SessionID: fmt.Sprintf("s%d", i), Good: true, CreatedAt: at, UpdatedAt: at}
		gc.Scores = map[string]float64{"hallucinations_v1": 1}
		if err := f.archive.UpsertGoldenCase(gc); err != nil {
			t.Fatal(err)
		}
		scores = append(scores, online.GoldenScore{CaseID: gc.ID, SessionID: fmt.Sprintf("r%d", i), Version: "v2", Metric: "hallucinations_v1", Score: 0.2, At: at})
	}
	if err := f.archive.InsertGoldenScores("acme", "rca", scores); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Hour)
	f.e.findingsMaintain(context.Background(), f.now)
	got := f.correction(t, c.ID)
	if got.State != online.CorrectionFailed || got.Verification.Reason != "the golden set regressed" || got.Verification.Golden == nil ||
		got.Verification.Golden.Verdict != online.GoldenRegressed {
		t.Fatalf("correction = %s %+v", got.State, got.Verification)
	}
	if fresh, _, _ := f.archive.OnlineFinding(fd.ID); fresh.State != online.FindingOpen {
		t.Errorf("finding = %s, want open again", fresh.State)
	}
}

func TestVerification_OtherJudgesAreNotARecovery(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	seedJudged := func(score float64, at time.Time, judge string) {
		id := f.seed("acme", score, at, "v1", fmt.Sprintf("q %d", f.n), "get_pods")
		if _, err := f.archive.db.Exec(`UPDATE online_scores SET judge = ? WHERE session_id = ?`, judge, id); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 9; i++ {
		seedJudged(0.3, f.now.Add(-time.Hour+time.Duration(i)*time.Minute), "judges-a")
	}
	f.e.findingsMaintain(context.Background(), f.now)
	fs := f.findings(t, "open")
	if len(fs) != 1 {
		t.Fatalf("findings = %d", len(fs))
	}
	c, err := f.e.RegisterCorrection(member("acme"), mcptools.CorrectionInput{FindingID: fs[0].ID, Kind: "rca", What: "a change"})
	if err != nil || c.Judge != "judges-a" || c.Verification.Before.N != 9 {
		t.Fatalf("correction = %+v %v", c, err)
	}
	// The judges change; every session after scores high. That is the new judges, not the agent.
	for i := 0; i < 8; i++ {
		seedJudged(0.95, f.now.Add(time.Duration(i+1)*time.Minute), "judges-b")
	}
	f.now = f.now.Add(time.Hour)
	f.e.findingsMaintain(context.Background(), f.now)
	if got := f.correction(t, c.ID); got.State != online.CorrectionPending || got.Verification.After.N != 0 {
		t.Fatalf("with other judges = %s %+v, want pending with nothing counted", got.State, got.Verification)
	}
	f.now = f.now.Add(48 * time.Hour)
	f.e.findingsMaintain(context.Background(), f.now)
	got := f.correction(t, c.ID)
	if got.State != online.CorrectionInconclusive {
		t.Fatalf("at the window's end = %s %q, want inconclusive", got.State, got.Verification.Reason)
	}
	fresh, _, _ := f.archive.OnlineFinding(fs[0].ID)
	if fresh.State != online.FindingOpen || len(fresh.History) != 1 || fresh.History[0].State != online.CorrectionInconclusive {
		t.Errorf("finding = %s %+v", fresh.State, fresh.History)
	}
}

func TestFindingsSweep_AQuietSeriesIsJudgedOnItsNewestSessions(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	// Two sessions a day for five days: never eight in a day.
	for i := 0; i < 10; i++ {
		f.seed("acme", 0.3, f.now.Add(-time.Duration(i*12+1)*time.Hour), "v1", fmt.Sprintf("question %c about checkout", 'a'+i), "get_pods")
	}
	f.e.findingsMaintain(context.Background(), f.now)
	fs := f.findings(t, "open")
	if len(fs) != 1 || fs[0].Window.N != 8 {
		t.Fatalf("findings = %+v, want one written from the newest 8 sessions", fs)
	}
	if fs[0].Window.To.Sub(fs[0].Window.From) <= 24*time.Hour {
		t.Errorf("window = %s..%s, want one that reaches past the day", fs[0].Window.From, fs[0].Window.To)
	}
}

func TestAGoldenCaseIsAnAnchorAfterItsTraceIsGoneAndDriftGatesTheMetric(t *testing.T) {
	e, _, archive, fake := newTestEngine(t, anchorConfig)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	// Six cases a person scored 1, whose sessions ego no longer holds.
	for i := 0; i < 6; i++ {
		c := &online.GoldenCase{ID: fmt.Sprintf("case-%d", i), Tenant: "shop", Kind: "rca", SessionID: fmt.Sprintf("gone-%d", i), Good: true,
			CreatedAt: now.Add(-60 * 24 * time.Hour), UpdatedAt: now.Add(-60 * 24 * time.Hour)}
		c.Truth = map[string]float64{rubricMetric: 1}
		c.Profile = "rca"
		c.Conversation = []adk.Invocation{{InvocationID: "i1", UserContent: adk.TextOnly("user", "why is it down"), FinalResponse: adk.TextOnly("model", "the pod restarted")}}
		if err := archive.UpsertGoldenCase(c); err != nil {
			t.Fatal(err)
		}
	}
	e.recalibrate(context.Background(), now)
	d := e.storedDrift(driftPrefix + rubricMetric)
	if fake.calls != 6 || d == nil || d.N != 6 || d.MeanAbsDiff != 0 {
		t.Fatalf("first pass: calls=%d drift=%+v", fake.calls, d)
	}
	if e.uncalibrated(rubricMetric, "shop", now) {
		t.Error("a judge that agrees with its anchors is gated")
	}
	// The rubric changes: a pass runs at once, whatever the interval, and the judge now says no to what people accepted.
	cfg := *e.conf()
	cfg.Profiles = append([]online.Profile(nil), cfg.Profiles...)
	cfg.Profiles[0].Evaluators = []online.Evaluator{{Name: rubricMetric, Rubrics: []string{"The response names the root cause"}, NumSamples: 1}}
	e.cfgp.Store(&cfg)
	fake.reply = judgeSaysNo
	now = now.Add(time.Minute)
	e.recalibrate(context.Background(), now)
	d = e.storedDrift(driftPrefix + rubricMetric)
	if fake.calls != 12 || d == nil || d.MeanAbsDiff != 1 {
		t.Fatalf("after the judges changed: calls=%d drift=%+v", fake.calls, d)
	}
	if !e.uncalibrated(rubricMetric, "shop", now) {
		t.Error("a judge that left its anchors is not gated")
	}
	if st := e.labelsStatus(adminInfo).PerMetric[rubricMetric]; !st.DriftGated {
		t.Errorf("status = %+v, want driftGated", st)
	}
	// The gate is the tenant's own: another tenant's findings on the metric go on.
	if e.uncalibrated(rubricMetric, "other", now) {
		t.Error("one tenant's anchors gate another tenant")
	}
	// A drift no pass refreshes ages out, and one measured on other judges gates nothing.
	if e.uncalibrated(rubricMetric, "shop", now.Add(4*24*time.Hour)) {
		t.Error("a drift three passes old still gates")
	}
	cfg2 := *e.conf()
	cfg2.Profiles = append([]online.Profile(nil), cfg2.Profiles...)
	cfg2.Profiles[0].Evaluators = []online.Evaluator{{Name: rubricMetric, Rubrics: []string{"Another rubric"}, NumSamples: 1}}
	e.cfgp.Store(&cfg2)
	if e.uncalibrated(rubricMetric, "shop", now) {
		t.Error("a drift measured on judges no longer in force still gates")
	}
}

func TestOnlineGoldenHandlers(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	acme := f.seed("acme", 0.9, f.now.Add(-time.Hour), "v1", "why is checkout slow", "get_pods")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/online/golden", onlineGoldenHandler(f.e))
	mux.HandleFunc("/api/online/golden/results", onlineGoldenResultsHandler(f.e))
	mux.HandleFunc("/api/online/golden/{id}", onlineGoldenCaseHandler(f.e))
	do := func(info RoleInfo, method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(withRoleInfo(context.Background(), info))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var env map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		return rec.Code, env
	}
	code, env := do(member("acme"), http.MethodPost, "/api/online/golden", fmt.Sprintf(`{"sessionId": %q, "note": "a clean one"}`, acme))
	c, _ := env["data"].(map[string]any)
	if code != 201 || c["good"] != true || c["session_id"] != acme || c["source"] != "manual" || c["conversation"] != nil {
		t.Fatalf("POST = %d %v", code, env)
	}
	id, _ := c["case_id"].(string)
	if code, _ := do(RoleInfo{Role: RoleViewer}, http.MethodPost, "/api/online/golden", fmt.Sprintf(`{"sessionId": %q}`, acme)); code != 403 {
		t.Errorf("viewer POST = %d, want 403", code)
	}
	if code, _ := do(member("acme"), http.MethodPost, "/api/online/golden", `{"sessionId": "otlp-nope"}`); code != 404 {
		t.Errorf("unknown session = %d, want 404", code)
	}
	if code, env := do(member("acme"), http.MethodGet, "/api/online/golden", ""); code != 200 || len(env["data"].([]any)) != 1 {
		t.Errorf("list = %d %v", code, env)
	}
	code, env = do(member("acme"), http.MethodGet, "/api/online/golden?replay=1&kind=rca", "")
	rows, _ := env["data"].([]any)
	if code != 200 || len(rows) != 1 || rows[0].(map[string]any)["case_id"] != id || rows[0].(map[string]any)["turns"].([]any)[0].(map[string]any)["user"] != "why is checkout slow" {
		t.Errorf("replay list = %d %v", code, env)
	}
	if code, env := do(member("globex"), http.MethodGet, "/api/online/golden", ""); code != 200 || len(env["data"].([]any)) != 0 {
		t.Errorf("another tenant's list = %d %v", code, env)
	}
	code, env = do(member("acme"), http.MethodGet, "/api/online/golden/results?kind=rca", "")
	if res, _ := env["data"].(map[string]any); code != 200 || res["cases"] != 1.0 || res["good"] != 1.0 || res["tenant"] != "acme" || res["comparison"] != nil {
		t.Errorf("results = %d %v", code, env)
	}
	// A role with no tenant limit that names none means the tenant of sessions sent with no label; a role limited
	// to several must name one.
	if code, env := do(adminInfo, http.MethodGet, "/api/online/golden/results?kind=rca", ""); code != 200 || env["data"].(map[string]any)["cases"] != 0.0 {
		t.Errorf("results of the empty tenant = %d %v", code, env)
	}
	if code, _ := do(member("acme", "globex"), http.MethodGet, "/api/online/golden/results?kind=rca", ""); code != 400 {
		t.Errorf("results with several tenants and none named = %d, want 400", code)
	}
	if code, _ := do(member("acme"), http.MethodGet, "/api/online/golden/results", ""); code != 400 {
		t.Errorf("results with no kind = %d, want 400", code)
	}
	if code, _ := do(member("globex"), http.MethodDelete, "/api/online/golden/"+id, ""); code != 404 {
		t.Errorf("foreign DELETE = %d, want 404", code)
	}
	if code, _ := do(member("acme"), http.MethodDelete, "/api/online/golden/"+id, ""); code != 200 {
		t.Errorf("DELETE = %d, want 200", code)
	}
	if code, env := do(adminInfo, http.MethodGet, "/api/online/golden", ""); code != 200 || len(env["data"].([]any)) != 0 {
		t.Errorf("list after delete = %d %v", code, env)
	}
	rec := httptest.NewRecorder()
	onlineGoldenHandler(nil)(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != 503 {
		t.Errorf("unconfigured = %d, want 503", rec.Code)
	}
}

func TestRegisterCorrection_ChangeIDAppliedAtAndAGatedJudge(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	ids := f.seedBad("acme", 9)
	applied := f.now.Add(-30 * time.Minute) // after the first four of the nine, which end an hour ago
	in := mcptools.CorrectionInput{Tenant: "acme", Kind: "rca", What: "a knob", ChangeID: "rsi-42", AppliedAt: applied.Format(time.RFC3339)}
	c, err := f.e.RegisterCorrection(member("acme"), in)
	if err != nil || c.ChangeID != "rsi-42" || !c.CreatedAt.Equal(applied) || !c.Verification.WindowEnd.Equal(applied.Add(48*time.Hour)) {
		t.Fatalf("correction = %+v %v", c, err)
	}
	// The same change again is the same correction, not a second one.
	again, err := f.e.RegisterCorrection(member("acme"), in)
	if err != nil || again.ID != c.ID {
		t.Fatalf("registered twice = %+v %v", again, err)
	}
	if all, _ := f.e.Corrections(adminInfo, "", ""); len(all) != 1 {
		t.Errorf("corrections = %d, want 1", len(all))
	}
	in.ChangeID, in.AppliedAt = "rsi-43", f.now.Add(time.Hour).Format(time.RFC3339)
	if _, err := f.e.RegisterCorrection(member("acme"), in); statusOf(err) != 400 {
		t.Errorf("an applied time in the future = %v, want 400", err)
	}
	in.AppliedAt = f.now.Add(-100 * 24 * time.Hour).Format(time.RFC3339)
	if _, err := f.e.RegisterCorrection(member("acme"), in); statusOf(err) != 400 {
		t.Errorf("an applied time before the baseline = %v, want 400", err)
	}

	// A correction of a finding whose metric people disagree with is not decided while the judge is gated.
	f.e.findingsMaintain(context.Background(), f.now)
	fs := f.findings(t, "open")
	if len(fs) != 1 {
		t.Fatalf("findings = %d", len(fs))
	}
	fc, err := f.e.RegisterCorrection(member("acme"), mcptools.CorrectionInput{FindingID: fs[0].ID, Kind: "rca", What: "another"})
	if err != nil {
		t.Fatal(err)
	}
	f.seedAfter(8, 0.95, "v1", time.Minute)
	labelAll(t, f, append(ids, f.seedBad("acme", 3)...), 1, time.Second) // 1 agreement in 12: gated
	f.now = f.now.Add(time.Hour)
	f.e.findingsMaintain(context.Background(), f.now)
	if got := f.correction(t, fc.ID); got.State != online.CorrectionPending || !strings.Contains(got.Verification.Reason, "gated") {
		t.Fatalf("with a gated judge = %s %q, want pending", got.State, got.Verification.Reason)
	}
	f.now = f.now.Add(49 * time.Hour)
	f.e.findingsMaintain(context.Background(), f.now)
	if got := f.correction(t, fc.ID); got.State != online.CorrectionInconclusive {
		t.Errorf("gated to the window's end = %s %q, want inconclusive", got.State, got.Verification.Reason)
	}
}

func TestGoldenCases_ARoleGetsItsOwnHoweverManyOthersKeep(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	at := f.now
	put := func(tenant string, n int, age time.Duration) {
		for i := 0; i < n; i++ {
			c := &online.GoldenCase{ID: fmt.Sprintf("case-%s-%d", tenant, i), Tenant: tenant, Kind: "rca", SessionID: fmt.Sprintf("s-%s-%d", tenant, i), Good: true,
				CreatedAt: at.Add(-age), UpdatedAt: at.Add(-age)}
			c.Conversation = []adk.Invocation{{UserContent: adk.TextOnly("user", "q")}}
			if err := f.archive.UpsertGoldenCase(c); err != nil {
				t.Fatal(err)
			}
		}
	}
	put("old/a", 5, 48*time.Hour)
	put("new/b", maxGoldenListed+20, time.Hour)
	got, err := f.e.GoldenReplays(RoleInfo{Role: RoleMember, Tenants: []string{"old/*"}}, "", "", 0, 0, false)
	if err != nil || len(got) != 5 || len(got[0].Turns) != 1 {
		t.Fatalf("the older sender's cases = %d %v, want its 5", len(got), err)
	}
	if list, _ := f.e.GoldenCases(adminInfo, "", "", 3); len(list) != 3 || list[0].Conversation != nil {
		t.Errorf("limited list = %+v", list)
	}
}

func TestACaseIsBuiltAgainWhenItsSessionGrew(t *testing.T) {
	e, sessions, archive, _ := newTestEngine(t, anchorConfig)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	ctx := context.Background()
	sessions.Ingest(onlineTurnBody("chat-1", "0000000000010001", now.UnixMilli(), "rca", "why is it down", "a pod restarted", false))
	e.process(ctx, "chat-1")
	if _, err := e.LabelSession(adminInfo, "", mcptools.LabelInput{SessionID: "chat-1", Metric: rubricMetric, Verdict: online.VerdictAgree}); err != nil {
		t.Fatal(err)
	}
	first, ok, _ := archive.GoldenCaseOfSession("chat-1")
	if !ok || len(first.Conversation) != 1 {
		t.Fatalf("case = %+v", first)
	}
	// The chat goes on and is scored again; the next label is about two turns.
	now = now.Add(7 * time.Hour)
	sessions.Ingest(onlineTurnBody("chat-1", "0000000000020001", now.UnixMilli(), "rca", "and why did it restart", "it ran out of memory", false))
	e.process(ctx, "chat-1")
	if _, err := e.LabelSession(adminInfo, "", mcptools.LabelInput{SessionID: "chat-1", Metric: rubricMetric, Verdict: online.VerdictDisagree, Score: ptr(0.2)}); err != nil {
		t.Fatal(err)
	}
	second, _, _ := archive.GoldenCaseOfSession("chat-1")
	if second.ID != first.ID || len(second.Conversation) != 2 || second.Good || second.Truth[rubricMetric] != 0.2 {
		t.Errorf("after the session grew = id %s turns %d good %v truth %v", second.ID, len(second.Conversation), second.Good, second.Truth)
	}
}

func TestRegisterCorrection_AfterAJudgeChangeTheBeforeIsTheNewJudgesOwn(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	seedJudged := func(score float64, at time.Time, judge string) {
		id := f.seed("acme", score, at, "v1", fmt.Sprintf("q %d", f.n), "get_pods")
		if _, err := f.archive.db.Exec(`UPDATE online_scores SET judge = ? WHERE session_id = ?`, judge, id); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 9; i++ {
		seedJudged(0.3, f.now.Add(-3*time.Hour+time.Duration(i)*time.Minute), "judges-a")
	}
	f.e.findingsMaintain(context.Background(), f.now)
	fs := f.findings(t, "open")
	if len(fs) != 1 {
		t.Fatalf("findings = %d", len(fs))
	}
	// The rubric is loosened: the same agent now scores 0.75.
	for i := 0; i < 6; i++ {
		seedJudged(0.75, f.now.Add(-time.Hour+time.Duration(i)*time.Minute), "judges-b")
	}
	c, err := f.e.RegisterCorrection(member("acme"), mcptools.CorrectionInput{FindingID: fs[0].ID, Kind: "rca", What: "a change"})
	if err != nil || c.Judge != "judges-b" || c.Verification.Before.N != 6 || c.Verification.Before.Mean != 0.75 {
		t.Fatalf("before = %+v judge %q %v, want the new judges' own 0.75 over 6", c.Verification.Before, c.Judge, err)
	}
	for i := 0; i < 8; i++ {
		seedJudged(0.75, f.now.Add(time.Duration(i+1)*time.Minute), "judges-b")
	}
	f.now = f.now.Add(time.Hour)
	f.e.findingsMaintain(context.Background(), f.now)
	if got := f.correction(t, c.ID); got.State != online.CorrectionFailed {
		t.Errorf("an unchanged agent under a looser rubric = %s %q, want failed", got.State, got.Verification.Reason)
	}
}

func TestGoldenReviewFixes(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	at := f.now
	put := func(id, tenant string, good bool) {
		c := &online.GoldenCase{ID: id, Tenant: tenant, Kind: "rca", SessionID: "s-" + id, Good: good, CreatedAt: at, UpdatedAt: at}
		c.Conversation = []adk.Invocation{{UserContent: adk.TextOnly("user", "q "+id)}}
		if err := f.archive.UpsertGoldenCase(c); err != nil {
			t.Fatal(err)
		}
	}
	// The golden eval set of the empty tenant holds its own cases, not every tenant's.
	put("c-none", "", true)
	put("c-acme", "acme", true)
	put("c-bad", "", false)
	set, ok, err := f.archive.GetEvalSet(online.GoldenSetID("", "rca"))
	if err != nil || !ok || len(set.EvalCases) != 1 || set.EvalCases[0].EvalID != "c-none" {
		t.Fatalf("the empty tenant's set = %+v %v %v", set.EvalCases, ok, err)
	}

	// A case replayed twice at one version counts once, as in the comparison.
	sc := func(c string, score float64, min int) online.GoldenScore {
		return online.GoldenScore{CaseID: c, SessionID: fmt.Sprintf("r-%s-%d", c, min), Version: "v2", Metric: "m", Score: score, At: at.Add(time.Duration(min) * time.Minute)}
	}
	if err := f.archive.InsertGoldenScores("acme", "rca", []online.GoldenScore{sc("c-acme", 0, 1), sc("c-acme", 1, 2), sc("c-acme", 1, 3)}); err != nil {
		t.Fatal(err)
	}
	res, err := f.e.GoldenResults(member("acme"), "", "rca", "")
	if err != nil || len(res.Versions) != 1 || res.Versions[0].Mean != 1 || res.Versions[0].PerMetric["m"] != 1 || res.Versions[0].Cases != 1 {
		t.Fatalf("results = %+v %v, want the newest replay only", res.Versions, err)
	}

	// A case made by hand goes too when a bare disagreement leaves nothing a person stands behind.
	id := f.seed("acme", 0.9, f.now.Add(-time.Hour), "v1", "why is checkout slow", "get_pods")
	added, err := f.e.AddGoldenCase(adminInfo, "", id, "")
	if err != nil || added.Source != online.GoldenManual {
		t.Fatalf("add = %+v %v", added, err)
	}
	if _, err := f.e.LabelSession(adminInfo, "", labelIn(id, online.VerdictDisagree)); err != nil {
		t.Fatal(err)
	}
	if _, still, _ := f.archive.GoldenCaseOfSession(id); still {
		t.Error("a manual case with no truth left is kept")
	}
	// A case a label made becomes manual when a person adds it by hand.
	if _, err := f.e.LabelSession(adminInfo, "", labelIn(id, online.VerdictAgree)); err != nil {
		t.Fatal(err)
	}
	if again, err := f.e.AddGoldenCase(adminInfo, "", id, ""); err != nil || again.Source != online.GoldenManual {
		t.Errorf("label-made case added by hand = %+v %v", again, err)
	}

	// The same change registered by many callers at once is one correction.
	f.seedBad("globex", 9)
	var wg sync.WaitGroup
	ids := make([]string, 12)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := f.e.RegisterCorrection(member("globex"), mcptools.CorrectionInput{Tenant: "globex", Kind: "rca", What: "a knob", ChangeID: "rsi-7"})
			if err == nil {
				ids[i] = c.ID
			}
		}(i)
	}
	wg.Wait()
	all, _ := f.e.Corrections(member("globex"), "", "")
	if len(all) != 1 {
		t.Errorf("corrections for one change id = %d, want 1", len(all))
	}
	for _, got := range ids {
		if got != all[0].ID {
			t.Errorf("a caller got correction %q, want %q", got, all[0].ID)
		}
	}
}

func TestAReplayThatIsNotScoredKeepsNoEvidence(t *testing.T) {
	e, sessions, _, _ := newTestEngine(t, anchorConfig)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	body := replayBody("0000000000070001", now.UnixMilli(), "case-nope", "v2", "why is it down", "an answer")
	spans := body["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)
	llm := spans[1].(map[string]any)
	llm["attributes"] = append(llm["attributes"].([]any), map[string]any{"key": adk.EgoEvidenceDocuments,
		"value": map[string]any{"stringValue": `[{"id":"d1","content":"the pod was restarted by the kubelet"}]`}})
	sessions.Ingest(body)
	id := "otlp-000000000007"
	if err := sessions.flushEvidence(); err != nil {
		t.Fatal(err)
	}
	if n := evidenceRefs(t, e.store, id); n == 0 {
		t.Fatal("the fixture stored no context document")
	}
	e.process(context.Background(), id)
	if n := evidenceRefs(t, e.store, id); n != 0 {
		t.Errorf("a replay of an unknown case kept %d context documents", n)
	}
	if e.status().Counts[countGoldenUnknown] != 1 {
		t.Errorf("counts = %v", e.status().Counts)
	}
}

func evidenceRefs(t *testing.T, s *SQLiteStore, session string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM evidence_refs WHERE session_id = ?`, session).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Retention removes a session's trace first; a purge must still reach what outlives it.
func TestPurgeSessionsReachesWhatOutlivesTheTrace(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	id := f.seed("acme", 0.9, f.now.Add(-time.Hour), "v1", "a private question", "get_pods")
	other := f.seed("acme", 0.9, f.now.Add(-time.Hour), "v1", "another question", "get_pods")
	for _, s := range []string{id, other} {
		if _, err := f.e.LabelSession(adminInfo, "", labelIn(s, online.VerdictAgree)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.sessions.flushPersist(); err != nil {
		t.Fatal(err)
	}
	if ids, err := f.archive.PruneSessions(time.Now().Add(time.Hour), time.Now().Add(time.Hour)); err != nil || len(ids) != 2 {
		t.Fatalf("pruned %v %v, want both", ids, err)
	}
	f.sessions.mu.Lock()
	f.sessions.sessions, f.sessions.order = map[string]*Session{}, nil
	f.sessions.mu.Unlock()

	// An evaluation a person started names its items by trace id: that is no session, and its results stay.
	trace := strings.Repeat("ab", 16)
	run, err := f.archive.CreateRun(runSpecSummaryDTO{Approach: "traces"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.archive.InsertRunResults(run.RunID, []runResultRowDTO{{ResultID: "res-1", RunID: run.RunID, EvalSetItemID: trace,
		EvaluatorName: "m", EvaluatorType: "builtin", Status: "passed", CreatedAt: nowRFC3339()}}); err != nil {
		t.Fatal(err)
	}
	if res, err := f.sessions.PurgeSessions([]string{trace}, false); err != nil || res.Sessions != 0 {
		t.Fatalf("purge of a trace id = %+v %v, want nothing", res, err)
	}
	if rows, _ := f.archive.GetRunResults(run.RunID); len(rows) != 1 {
		t.Errorf("the evaluation has %d results after a purge of its trace id, want 1", len(rows))
	}

	dry, err := f.sessions.PurgeSessions([]string{id, "nobody"}, true)
	if err != nil || dry.Sessions != 1 || dry.Labels != 1 || dry.Scores != 1 {
		t.Fatalf("dry run = %+v %v", dry, err)
	}
	if _, still, _ := f.archive.GoldenCaseOfSession(id); !still {
		t.Fatal("a dry run removed the case")
	}
	res, err := f.sessions.PurgeSessions([]string{id, "nobody"}, false)
	if err != nil || res.Sessions != 1 {
		t.Fatalf("purge = %+v %v", res, err)
	}
	if _, still, _ := f.archive.GoldenCaseOfSession(id); still {
		t.Error("the case of the purged session is kept")
	}
	for _, table := range []string{"online_labels", "online_scores", "online_evals"} {
		var n, rest int
		f.archive.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE session_id = ?`, id).Scan(&n)
		f.archive.db.QueryRow(`SELECT COUNT(*) FROM `+table+` WHERE session_id = ?`, other).Scan(&rest)
		if n != 0 || rest != 1 {
			t.Errorf("%s: %d rows of the purged session, %d of the other; want 0 and 1", table, n, rest)
		}
	}
	if _, kept, _ := f.archive.GoldenCaseOfSession(other); !kept {
		t.Error("the other session's case went too")
	}
}

func TestAReplayKeepsTheLiveScoresTheSessionHad(t *testing.T) {
	e, sessions, archive, _ := newTestEngine(t, anchorConfig)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	e.now = func() time.Time { return now }
	ctx := context.Background()
	sessions.Ingest(onlineSessionBody("0000000000010001", now.UnixMilli(), "rca", "why is a down", "an answer"))
	e.process(ctx, "otlp-000000000001")
	if _, err := e.LabelSession(adminInfo, "", mcptools.LabelInput{SessionID: "otlp-000000000001", Metric: rubricMetric, Verdict: online.VerdictAgree}); err != nil {
		t.Fatal(err)
	}
	c, ok, _ := archive.GoldenCaseOfSession("otlp-000000000001")
	if !ok {
		t.Fatal("no case")
	}
	turn := func(trace, text string, mark bool) {
		now = now.Add(time.Hour)
		body := onlineTurnBody("chat-1", trace, now.UnixMilli(), "rca", text, "an answer", false)
		if mark {
			root := body["resourceSpans"].([]any)[0].(map[string]any)["scopeSpans"].([]any)[0].(map[string]any)["spans"].([]any)[0].(map[string]any)
			root["attributes"] = append(root["attributes"].([]any), map[string]any{"key": online.GoldenCaseAttr, "value": map[string]any{"stringValue": c.ID}})
		}
		sessions.Ingest(body)
		e.process(ctx, "chat-1")
	}
	turn("dddddddddddd0001", "why is checkout down?", false)
	first, _, _ := archive.OnlineEval("chat-1")
	turn("dddddddddddd0002", "and the quote image?", true)
	rec, _, _ := archive.OnlineEval("chat-1")
	scores, _ := archive.OnlineScoresOf("chat-1")
	if rec.Lane == laneGolden || len(scores) != 1 || rec.Invocations != 2 || rec.JudgeTokens <= first.JudgeTokens {
		t.Errorf("record = %+v (was %+v), %d scores; want the live record kept, with both turns and the spend", rec, first, len(scores))
	}
	if replayed, _ := archive.GoldenScores("shop", "rca"); len(replayed) == 0 {
		t.Error("the replay was not scored against the case")
	}
	if n, err := archive.GoldenReplaysSince("shop", 0); err != nil || n != 1 {
		t.Errorf("replays counted for the cap = %d %v, want 1", n, err)
	}
	if n := e.status().Counts[countGoldenLive]; n != 1 {
		t.Errorf("%s = %d, want 1", countGoldenLive, n)
	}
}

func TestGoldenAnswersAreBoundedInSize(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	replay, set := maxGoldenReplayBytes, maxGoldenEvalSetBytes
	t.Cleanup(func() { maxGoldenReplayBytes, maxGoldenEvalSetBytes = replay, set })
	maxGoldenReplayBytes, maxGoldenEvalSetBytes = 2500, 2500
	for i := 0; i < 5; i++ {
		c := &online.GoldenCase{ID: fmt.Sprintf("c-%d", i), Tenant: "acme", Kind: "rca", SessionID: fmt.Sprintf("s-%d", i), Good: true, CreatedAt: f.now, UpdatedAt: f.now}
		size := 1000
		if i == 0 {
			size = 5000 // over the bound by itself: still answered
		}
		c.Conversation = []adk.Invocation{{UserContent: adk.TextOnly("user", strings.Repeat("x", size))}}
		if err := f.archive.UpsertGoldenCase(c); err != nil {
			t.Fatal(err)
		}
	}
	var pages []int
	seen := map[string]bool{}
	for offset := 0; ; {
		page, err := f.e.GoldenReplays(member("acme"), "", "", 500, offset, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, r := range page {
			seen[r.ID] = true
		}
		pages, offset = append(pages, len(page)), offset+len(page)
	}
	if fmt.Sprint(pages) != "[1 2 2]" || len(seen) != 5 {
		t.Errorf("pages = %v with %d cases, want [1 2 2] and all 5", pages, len(seen))
	}
	if got, err := f.archive.GoldenReferences("acme", "rca", 500, 2500); err != nil || len(got) != 1 {
		t.Errorf("references = %d %v, want the first case only", len(got), err)
	}
	var off *OnlineEngine
	if _, err := off.GoldenReplays(adminInfo, "", "", 0, 0, false); err == nil {
		t.Error("an engine that is off answers cases")
	}
}

func TestOldReplayVersionsGoWholeAndTheBaselineStays(t *testing.T) {
	const day = 24 * time.Hour
	for name, c := range map[string]struct {
		ages map[string][]int // version to the ages of its replays in days
		want string
	}{
		"the one before the first in its time stays": {map[string][]int{"v1": {400}, "v2": {300}, "v3": {200}, "v4": {10}}, "v3 v4"},
		"nothing in its time":                        {map[string][]int{"v1": {400}, "v2": {300}, "v3": {200}}, "v2 v3"},
		"a version replayed again keeps its place":   {map[string][]int{"v0": {500}, "v1": {100, 20}, "v2": {60}}, "v0 v1 v2"},
		"an old one between newer ones stays":        {map[string][]int{"v0": {600}, "v1": {500}, "v2": {400, 5}, "v3": {200}, "v4": {1}}, "v1 v2 v3 v4"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFindingsFixture(t, findingsConfig)
			if err := f.archive.UpsertGoldenCase(&online.GoldenCase{ID: "c-1", Tenant: "acme", Kind: "rca", SessionID: "s-1", CreatedAt: f.now.AddDate(-2, 0, 0), UpdatedAt: f.now.AddDate(-2, 0, 0)}); err != nil {
				t.Fatal(err)
			}
			rows := 0
			for version, ages := range c.ages {
				for _, age := range ages {
					rows++
					score := online.GoldenScore{CaseID: "c-1", SessionID: fmt.Sprintf("%s-%d", version, age), Version: version, Metric: "m", Score: 1, At: f.now.Add(-time.Duration(age) * day)}
					if err := f.archive.InsertGoldenScores("acme", "rca", []online.GoldenScore{score}); err != nil {
						t.Fatal(err)
					}
				}
			}
			// Another kind has its own versions.
			if err := f.archive.InsertGoldenScores("acme", "chat", []online.GoldenScore{{CaseID: "c-2", SessionID: "other", Version: "v0", Metric: "m", At: f.now.Add(-900 * day)}}); err != nil {
				t.Fatal(err)
			}
			if err := f.archive.PruneOnline(f.now.Add(-onlineRetention)); err != nil {
				t.Fatal(err)
			}
			left, _ := f.archive.GoldenScores("acme", "rca")
			if got := strings.Join(online.GoldenVersions(left), " "); got != c.want {
				t.Errorf("versions left = %q, want %q", got, c.want)
			}
			if name == "a version replayed again keeps its place" && len(left) != rows {
				t.Errorf("%d of %d scores left: a version went in part", len(left), rows)
			}
			if chat, _ := f.archive.GoldenScores("acme", "chat"); len(chat) != 1 {
				t.Error("another kind's only version went")
			}
			if _, ok, _ := f.archive.GoldenCase("c-1"); !ok {
				t.Error("the case went with its scores")
			}
		})
	}
}

func TestAnEvalSetTraceIsClippedToo(t *testing.T) {
	store := NewSessionStore(nil)
	store.contentLimits.Text = 100
	kept := func(trace string, evalSet bool) int {
		body := onlineSessionBody(trace, time.Now().UnixMilli(), "rca", strings.Repeat("x", 5000), "ok")
		if evalSet {
			res := body["resourceSpans"].([]any)[0].(map[string]any)["resource"].(map[string]any)
			res["attributes"] = append(res["attributes"].([]any), map[string]any{"key": evalSetIDAttr, "value": map[string]any{"stringValue": "set"}})
		}
		store.Ingest(body)
		tr, ok := store.Trace("otlp-" + trace[:12])
		if !ok {
			t.Fatal("no session")
		}
		return strings.Count(tr.AllSpans[0].TagString("input.value"), "x")
	}
	plain, set := kept("aaaaaaaaaaaa0001", false), kept("bbbbbbbbbbbb0001", true)
	if plain == 0 || plain > 100 || set <= plain || set > 100*evalSetClipFactor {
		t.Errorf("kept %d characters, and %d of an eval-set trace; want up to 100 and up to %d", plain, set, 100*evalSetClipFactor)
	}
}

func TestPruningReplayScoresReadsAndDeletesByIndex(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	rows, err := f.archive.db.Query("EXPLAIN QUERY PLAN "+pruneGoldenScores, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	used := 0
	for rows.Next() {
		var id, parent, x int
		var step string
		if err := rows.Scan(&id, &parent, &x, &step); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(step, "golden_scores") {
			if !strings.Contains(step, "idx_golden_scores_version") {
				t.Errorf("not by the version index: %s", step)
			}
			used++
		}
	}
	if used < 2 {
		t.Errorf("the index was used %d times, want for the read and for the delete", used)
	}
}
