package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/triageagent-dev/ego/internal/adk"
	"github.com/triageagent-dev/ego/internal/decision"
	"github.com/triageagent-dev/ego/internal/eval"
	"github.com/triageagent-dev/ego/internal/judge"
	"github.com/triageagent-dev/ego/internal/logx"
	"github.com/triageagent-dev/ego/internal/online"
	"github.com/triageagent-dev/ego/internal/vertexeval"
)

// Completed sessions are sampled, scored with their kind's profile, stored, folded into an hourly Runs
// run per (tenant, kind), and tested for regressions that are sent to the configured sinks. See
// docs/online-evaluation.md.

const (
	onlineQueueSize   = 256
	onlineRetention   = 90 * 24 * time.Hour
	onlineEvalTimeout = 5 * time.Minute
	onlineDigestKey   = "digest_day"
)

// OnlineEngine runs the loop. Create with NewOnlineEngine and Start.
type OnlineEngine struct {
	// cfgp is the live configuration; the jobs a person edits replace it (SetJobs), so read it through conf().
	cfgp atomic.Pointer[online.Config]
	// base is the configuration as the file wrote it; the jobs a person saved are laid over it.
	base       *online.Config
	jobsStored atomic.Bool
	// unscored counts the sessions of each kind that arrived with no job to score them, since the process started.
	unscored   map[string]int64
	store      *SQLiteStore
	sessions   *SessionStore
	tenantAttr string
	sampler    *online.Sampler
	budget     *online.BudgetMeter
	notifier   *online.Notifier
	queue      chan string
	now        func() time.Time

	// judgeTokens accumulates the current evaluation's judge tokens; the
	// worker is single, so one counter is enough.
	judgeTokens atomic.Int64

	// tickMu keeps a tick and a purge from running together: a tick would write back an alert the purge is removing.
	tickMu sync.Mutex
	mu     sync.Mutex
	counts map[string]int64
	alerts map[online.SeriesKey]*online.Alert
	runs   map[string]*onlineHourRun
	judges map[string]judge.Model
	// rjudges and recalTokens serve the anchor passes of onlinelabels.go: models of their own, so the scoring
	// worker's token counter is not shared across goroutines.
	rjudges        map[string]judge.Model
	recalTokens    atomic.Int64
	lSkippedBudget atomic.Int64
	jev            *decision.Client
	jevErr         error
	jevBuilt       bool
	// The findings pass (onlinefindings.go). fmu serialises read-modify-write of finding and correction rows between
	// the detector goroutine and the correction endpoint; it is never held across a model call or a notification.
	fmu sync.Mutex
	// gmu serialises read-modify-write of a golden case: two labels on one session must both land in its case.
	gmu              sync.Mutex
	fjudge           judge.Model
	findingsTokens   atomic.Int64 // the findings judge's usage hook adds here
	fWritten         atomic.Int64
	fSkippedBudget   atomic.Int64
	fSkippedEvidence atomic.Int64
	// fSkippedUncalibrated counts findings not written because the metric's judge is gated by the label agreement.
	fSkippedUncalibrated atomic.Int64
	// sweeping is set while a findings sweep runs, scheduled or manual.
	sweeping     atomic.Bool
	fTokensTotal atomic.Int64
	fSpendDay    string
	fSpendToday  int64
	// newJudge builds a judge model; tests replace it.
	newJudge func(ctx context.Context, model string, onUsage func(int64)) (judge.Model, error)
	lastTick time.Time
}

// conf is the configuration in force now.
func (e *OnlineEngine) conf() *online.Config { return e.cfgp.Load() }

type onlineHourRun struct {
	runID string
	hour  time.Time
}

// NewOnlineEngine wires the engine. store is required.
func NewOnlineEngine(cfg *online.Config, store *SQLiteStore, sessions *SessionStore, tenantAttr string) *OnlineEngine {
	e := &OnlineEngine{
		store:      store,
		sessions:   sessions,
		tenantAttr: tenantAttr,
		sampler:    online.NewSampler(cfg.Sampling),
		budget:     online.NewBudgetMeter(cfg.Budget),
		notifier:   &online.Notifier{Sinks: cfg.Sinks},
		queue:      make(chan string, onlineQueueSize),
		now:        time.Now,
		counts:     map[string]int64{},
		alerts:     map[online.SeriesKey]*online.Alert{},
		runs:       map[string]*onlineHourRun{},
		judges:     map[string]judge.Model{},
		rjudges:    map[string]judge.Model{},
	}
	e.cfgp.Store(cfg)
	useRedaction(cfg)
	e.base = cfg
	e.unscored = map[string]int64{}
	e.newJudge = func(ctx context.Context, model string, onUsage func(int64)) (judge.Model, error) {
		m, err := judge.NewGenAIModel(ctx, "", model)
		if err != nil {
			return nil, err
		}
		return m.WithUsageHook(onUsage), nil
	}
	return e
}

// Notice sends text to the discord sinks, best effort: it is for trouble the operator must see, such as a full volume.
func (e *OnlineEngine) Notice(text string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := e.notifier.Notice(ctx, text); err != nil {
		logx.Warnf("notice not delivered: %v", err)
	}
}

// Enqueue is the session-complete hook. It never blocks.
func (e *OnlineEngine) Enqueue(sessionID string) {
	select {
	case e.queue <- sessionID:
	default:
		e.count(online.SkipQueueFull)
	}
}

func (e *OnlineEngine) count(key string) {
	e.mu.Lock()
	e.counts[key]++
	e.mu.Unlock()
}

// Start restores state and runs the worker and the detector until stop.
func (e *OnlineEngine) Start(stop <-chan struct{}) {
	e.loadJobs()
	now := e.now()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if spent, err := e.store.OnlineSpentSince(day.UnixMilli()); err != nil {
		logx.Warnf("online: restoring today's spend: %v", err)
	} else {
		spent.JudgeTokens += e.restoreFindingsSpend(now)
		bySender := map[string]online.Cost{}
		if byTenant, err := e.store.OnlineSpentByTenantSince(day.UnixMilli()); err != nil {
			logx.Warnf("online: restoring today's spend per sender: %v", err)
		} else {
			for tenant, c := range byTenant {
				s := bySender[online.SenderOf(tenant)]
				s.JudgeTokens += c.JudgeTokens
				s.JevCalls += c.JevCalls
				bySender[online.SenderOf(tenant)] = s
			}
		}
		seen, err := e.store.OnlineSendersSince(now.Add(-7 * 24 * time.Hour).UnixMilli())
		if err != nil {
			logx.Warnf("online: restoring the senders of the last week: %v", err)
		}
		e.budget.Restore(spent, bySender, seen, now)
	}
	if open, err := e.store.OnlineAlerts("open", 1000); err != nil {
		logx.Warnf("online: loading open alerts: %v", err)
	} else {
		for _, a := range open {
			e.alerts[a.Key] = a
		}
	}
	e.finishStaleRuns(true)
	if today, err := e.store.OnlineSampledSince(day.UnixMilli()); err != nil {
		logx.Warnf("online: restoring today's sample counts: %v", err)
	} else {
		for _, c := range today {
			e.sampler.Seed(c.Tenant, c.Kind, c.Sessions, now)
		}
	}
	if !decision.Configured() {
		for _, p := range e.conf().Profiles {
			if p.UsesJev() {
				logx.Warnf("online: profile %s has jev_* evaluators but no decision model is configured (EGO_DECISION_API_KEY_FILE or EGO_DECISION_URL); they will report errors", p.Key())
			}
		}
	}
	logx.Infof("online evaluation: %d profile(s), %d sink(s), judge cap %d tokens/day, jev cap %d calls/day",
		len(e.conf().Profiles), len(e.conf().Sinks), e.conf().Budget.JudgeTokensPerDay, e.conf().Budget.JevCallsPerDay)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-stop
		cancel()
	}()
	go func() {
		for {
			select {
			case id := <-e.queue:
				e.process(ctx, id)
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() {
		t := time.NewTicker(e.conf().Detector.Every.D())
		defer t.Stop()
		for {
			select {
			case <-t.C:
				e.Tick(ctx)
			case <-ctx.Done():
				return
			}
		}
	}()
}

// process samples and maybe scores one session that completed (SessionStore.closeSegmentLocked is the only caller
// of the hook that queues it). A segment is scored once, after its final trace: a closed segment never reopens,
// and spans of its own traces that arrive after the score do not change it. A plain session reopens on a late
// span and completes again; it is scored again only when it grew, as a chat does when the person speaks again
// after the first score: its new turns were never judged, and OnlineEvalInvocations is what tells the two apart.
func (e *OnlineEngine) process(ctx context.Context, sessionID string) {
	// Taken before the session is read: scoring takes minutes, and a purge meanwhile must win.
	mark := e.sessions.purgeMark()
	tr, ok := e.sessions.Trace(sessionID)
	if !ok {
		return
	}
	invocations := adk.ConvertTrace(tr).Invocations
	scoredN, scored, err := e.store.OnlineEvalInvocations(sessionID)
	if err != nil {
		logx.Errorf("online: %v", err)
		return
	}
	if scored && len(invocations) <= scoredN {
		e.count(online.SkipAlreadySeen)
		return
	}
	// A session that is not going to be scored keeps no context documents. One scored before keeps them: its scores
	// are explained from them.
	// The replay of a golden case is scored against the case and kept out of the live series, the sampler and its
	// caps (golden.go).
	keepEvidence := scored
	defer func() {
		if !keepEvidence {
			e.sessions.DropEvidence(sessionID)
		}
	}()
	// A session that names a case and is not scored (an unknown case, the cap, the budget) keeps no context documents
	// either: the attribute is the sender's to set, and must not be a way round that cleanup.
	caseID := goldenCaseOf(tr.AllSpans)
	live := false
	if caseID != "" && scored {
		// The live series scored it before a span named the case (a slow turn ends its root span late, or a later turn
		// names one). The replay counts, and the live scores stay: the attribute is the sender's, and must not remove a
		// score.
		rec, _, err := e.store.OnlineEval(sessionID)
		if err != nil {
			logx.Errorf("online: %v", err)
			return
		}
		live = rec.Lane != laneGolden
	}
	if caseID != "" {
		keepEvidence = e.processGolden(ctx, mark, sessionID, tr.AllSpans, invocations, caseID, live) || scored
		return
	}
	f := online.FeaturesOf(sessionID, tr.AllSpans, e.tenantAttr)
	if f.Kind == "" {
		e.count(online.SkipNoKind)
		return
	}
	p, ok := e.conf().Match(f.Kind, f.Service, f.Tenant)
	if !ok {
		e.count(online.SkipNoProfile)
		e.countUnscored(f.Kind)
		return
	}
	// Before the sampler sees it, so a greeting neither uses up the kind's allowance nor shifts its baselines.
	if f.NotWorthJudging(e.conf().Sampling.Trivial) {
		e.count(online.SkipTrivial)
		return
	}
	// Neither is a session nothing can be scored of: it takes no sample from the rate or the daily cap.
	if len(invocations) == 0 {
		e.count(online.SkipNoInvocs)
		return
	}
	if nothingRatable(p, invocations) {
		e.count(online.SkipCutInput)
		return
	}
	// Profiles match on the label the sender wrote; scores, alerts and series are keyed with the sender too, so two
	// senders that both send a tenant called "acme" stay apart.
	f.Tenant = tenantKey(e.sessions.SenderOf(sessionID), f.Tenant)
	if scored {
		// A grown session is a new conversation state, not a repeat of the one the sampler saw: its fingerprint
		// carries the turn count, so the dedup window does not swallow the second score. The rate still applies.
		f.Fingerprint += "#" + strconv.Itoa(len(invocations))
	}
	now := e.now()
	d := e.sampler.DecideCapped(f, p.PerHour, p.PerDay, now)
	if !d.Sample {
		e.count(d.Skip)
		return
	}
	// The count the score covers is of the whole session, before the profile's cap takes the newest.
	covered := len(invocations)
	if len(invocations) > p.MaxInvocations {
		invocations = invocations[len(invocations)-p.MaxInvocations:]
	}
	sender := online.SenderOf(f.Tenant)
	reserved, ok := e.budget.Reserve(p, sender, false, judgedTokens(invocations), now)
	if !ok {
		e.count(online.SkipBudget)
		return
	}
	keepEvidence = true

	evalCtx, cancel := context.WithTimeout(ctx, onlineEvalTimeout)
	defer cancel()
	var jevCalls atomic.Int64
	evalCtx = decision.CountCalls(evalCtx, &jevCalls)
	// The part of the thread before this one, as context for the judge (segment n >= 2 only).
	getJudge := e.getJudge(evalCtx)
	if earlier, ok := e.sessions.EarlierPart(sessionID); ok {
		inner := getJudge
		getJudge = func(model string) (judge.Model, error) {
			m, err := inner(model)
			if err != nil {
				return nil, err
			}
			return judge.WithEarlierPart(m, earlier), nil
		}
	}
	e.judgeTokens.Store(0)
	evaluators := profileEvaluators(p)
	scoringStart := time.Now()
	result := evaluateInvocations(evalCtx, traceResultDTO{
		TraceID:            f.TraceID,
		NumInvocations:     len(invocations),
		MetricResults:      []metricResultDTO{},
		ConversionWarnings: []string{},
		AgentName:          f.Service,
		Model:              f.Model,
	}, invocations, evaluators, nil, getJudge, noVertexEval, e.getJev, nil)
	scoringMs := time.Since(scoringStart).Milliseconds()
	for i := range result.MetricResults {
		result.MetricResults[i] = unscoredAsError(result.MetricResults[i])
	}

	actual := online.Cost{JudgeTokens: e.judgeTokens.Load(), JevCalls: jevCalls.Load()}
	e.budget.Settle(p, sender, false, reserved, &actual, now)

	e.sessions.purgeGate.RLock()
	defer e.sessions.purgeGate.RUnlock()
	if e.sessions.purgedSince(mark, sessionID) {
		// Nothing of it may be written back. The tokens were spent all the same, and no scored row will carry them
		// over a restart.
		logx.Infof("online: %s was purged while it was scored; its scores are not kept", sessionID)
		e.persistSpend(now, actual.JudgeTokens)
		return
	}

	lane := d.Lane
	for _, r := range d.Reasons {
		e.count("sampled_" + r)
	}
	runID := e.recordRun("online", "", f, p, result, now, scoringMs)
	scores := make([]onlineScoreRow, 0, len(result.MetricResults))
	for _, m := range result.MetricResults {
		scores = append(scores, onlineScoreRow{Metric: m.MetricName, Score: m.Score, Status: runStatusFromMetric(m), Judge: p.JudgeOf(m.MetricName)})
	}
	if err := e.store.InsertOnlineEval(onlineEvalRow{
		SessionID:   sessionID,
		TraceID:     f.TraceID,
		AtMs:        now.UnixMilli(),
		Tenant:      f.Tenant,
		Kind:        f.Kind,
		Service:     f.Service,
		Profile:     p.Key(),
		Lane:        lane,
		Reasons:     strings.Join(d.Reasons, ","),
		JudgeTokens: actual.JudgeTokens,
		JevCalls:    actual.JevCalls,
		RunID:       runID,
		Invocations: covered,
	}, f.Version, f.Model, scores); err != nil {
		logx.Errorf("online: storing scores for %s: %v", sessionID, err)
	}
}

// nothingRatable reports whether every metric of the profile needs the whole input and none of the turns it would
// score has it, so that scoring the session could only skip every metric.
func nothingRatable(p online.Profile, invocations []adk.Invocation) bool {
	if len(p.Evaluators) == 0 {
		return false
	}
	for _, ev := range p.Evaluators {
		if !needsWholeInput(ev.Name) {
			return false
		}
	}
	if len(invocations) > p.MaxInvocations {
		invocations = invocations[len(invocations)-p.MaxInvocations:]
	}
	return len(wholeInput(invocations)) == 0
}

func profileEvaluators(p online.Profile) []evaluatorConfigDTO {
	out := make([]evaluatorConfigDTO, 0, len(p.Evaluators))
	for _, ev := range p.Evaluators {
		out = append(out, evaluatorConfigDTO{
			Type:                ev.Type,
			Name:                ev.Name,
			JudgeModel:          ev.JudgeModel,
			Threshold:           ev.Threshold,
			TrajectoryMatchType: ev.TrajectoryMatchType,
			Rubrics:             ev.Rubrics,
			Questions:           ev.Questions,
			NumSamples:          ev.NumSamples,
			MaxToolOutputChars:  ev.MaxToolOutputChars,
			MaxToolOutputsTotal: ev.MaxToolOutputsTotal,
		})
	}
	return out
}

// resolvedEvaluators is the profile's evaluators with what scoring settled on in place of what the profile left empty
// (the type, the threshold, the judge model, the trajectory match type), so a run shows the configuration it ran with.
// The model of a jev metric is known only from its results.
func resolvedEvaluators(p online.Profile, results []metricResultDTO) []evaluatorConfigDTO {
	out := profileEvaluators(p)
	for i := range out {
		ev := &out[i]
		if ev.Type == "" {
			ev.Type = "builtin"
		}
		if ev.Threshold == nil {
			t := defaultThreshold
			ev.Threshold = &t
		}
		switch {
		case decision.IsMetric(ev.Name):
			for _, r := range results {
				if r.JudgeModel != "" && decision.IsMetric(r.MetricName) {
					ev.JudgeModel = r.JudgeModel
					break
				}
			}
		case judgeMetrics[ev.Name]:
			if ev.JudgeModel == "" {
				ev.JudgeModel = judge.DefaultModel
			}
		case vertexEvalMetrics[ev.Name]:
			ev.JudgeModel = vertexEvalServiceLabel
		default:
			if ev.TrajectoryMatchType == "" && strings.Contains(ev.Name, "trajectory") {
				ev.TrajectoryMatchType = string(eval.MatchExact)
			}
		}
	}
	return out
}

func noVertexEval() (*vertexeval.Client, error) {
	return nil, errors.New("Vertex managed-eval metrics are not available to online evaluation")
}

// getJudge returns a judge getter whose models report tokens to the
// engine's counter. Models are cached across evaluations.
func (e *OnlineEngine) getJudge(ctx context.Context) func(string) (judge.Model, error) {
	return func(name string) (judge.Model, error) {
		if name == "" {
			name = judge.DefaultModel
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if m, ok := e.judges[name]; ok {
			return m, nil
		}
		m, err := e.newJudge(context.Background(), name, func(n int64) { e.judgeTokens.Add(n) })
		if err != nil {
			return nil, fmt.Errorf("setting up judge model %s: %w", name, err)
		}
		e.judges[name] = m
		return m, nil
	}
}

func (e *OnlineEngine) getJev() (*decision.Client, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.jevBuilt {
		e.jev, e.jevErr = decision.NewClient("", "", "")
		e.jevBuilt = true
	}
	return e.jev, e.jevErr
}

// recordRun appends a session's results to its (tenant, kind) run for the
// current UTC hour, opening it (and finishing the previous hour's) as
// needed. It returns the run ID, "" on a storage error. approach is "online", or "golden" for the replays of the
// golden set at one version, which have a run of their own.
func (e *OnlineEngine) recordRun(approach, version string, f online.Features, p online.Profile, result traceResultDTO, now time.Time, scoringMs int64) string {
	hour := now.UTC().Truncate(time.Hour)
	key := f.Tenant + "\x00" + f.Kind
	if approach != "online" {
		key += "\x00" + approach + "\x00" + version
	}
	e.mu.Lock()
	hr := e.runs[key]
	e.mu.Unlock()
	if hr != nil && !hr.hour.Equal(hour) {
		e.finishRun(hr.runID)
		hr = nil
	}
	if hr == nil {
		label := approach + " · " + f.Kind
		if f.Tenant != "" {
			label = approach + " · " + f.Tenant + " · " + f.Kind
		}
		target := map[string]any{
			"kind": approach, "tenant": f.Tenant, "callKind": f.Kind, "profile": p.Key(),
			"hour": hour.Format(time.RFC3339),
		}
		if approach != "online" {
			label += " · " + version
			target["version"] = version
		}
		cfg := map[string]any{"evaluators": resolvedEvaluators(p, result.MetricResults)}
		run, err := e.store.CreateRun(runSpecSummaryDTO{
			Approach:   approach,
			EvalSet:    map[string]any{"name": label},
			EvalConfig: cfg,
			Target:     target,
		})
		if err != nil {
			logx.Errorf("online: creating run: %v", err)
			return ""
		}
		hr = &onlineHourRun{runID: run.RunID, hour: hour}
		e.mu.Lock()
		e.runs[key] = hr
		e.mu.Unlock()
	}
	created := nowRFC3339()
	rows := make([]runResultRowDTO, 0, len(result.MetricResults))
	traceID := result.TraceID
	for _, m := range result.MetricResults {
		rows = append(rows, runResultRowDTO{
			ResultID:            newRandomID("res"),
			RunID:               hr.runID,
			EvalSetItemID:       f.SessionID,
			EvalSetItemName:     f.SessionID,
			EvaluatorName:       m.MetricName,
			EvaluatorType:       "builtin",
			Status:              runStatusFromMetric(m),
			Score:               m.Score,
			PerInvocationScores: m.PerInvocationScores,
			TraceID:             &traceID,
			Details:             withSource(m.Details, f.Service, f.Model, scoringMs),
			ErrorText:           m.Error,
			CreatedAt:           created,
		})
	}
	if err := e.store.InsertRunResults(hr.runID, rows); err != nil {
		logx.Errorf("online: writing run results: %v", err)
	}
	return hr.runID
}

// withSource records the session's service and model, and how long scoring it took, in a result's details, so the
// run summary can name its agents (for role scoping) and models and add up its duration.
func withSource(details map[string]any, service, model string, scoringMs int64) map[string]any {
	if service == "" && model == "" && scoringMs == 0 {
		return details
	}
	out := map[string]any{}
	if scoringMs > 0 {
		out["scoringMs"] = scoringMs
	}
	if service != "" {
		out["agent"] = service
	}
	if model != "" {
		out["model"] = model
	}
	for k, v := range details {
		out[k] = v
	}
	return out
}

// finishRun computes a run's summary from its results and closes it.
func (e *OnlineEngine) finishRun(runID string) {
	rows, err := e.store.GetRunResults(runID)
	if err != nil {
		logx.Errorf("online: reading run %s: %v", runID, err)
		return
	}
	summary := summarizeResultRows(rows)
	if err := e.store.FinishRun(runID, "succeeded", &summary, nil); err != nil {
		logx.Errorf("online: finishing run %s: %v", runID, err)
	}
}

// detailMillis reads a millisecond count from a result's details: a number from JSON, or the int64 it was written as.
func detailMillis(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	}
	return 0
}

// summarizeResultRows builds a run summary from stored result rows.
func summarizeResultRows(rows []runResultRowDTO) runSummaryDTO {
	summary := runSummaryDTO{PerMetric: map[string]perMetricSummaryDTO{}}
	sessions := map[string]bool{}
	agents := map[string]bool{}
	models := map[string]bool{}
	scoring := map[string]int64{}
	sums := map[string]float64{}
	scored := map[string]int{}
	for _, r := range rows {
		sessions[r.EvalSetItemID] = true
		if a, _ := r.Details["agent"].(string); a != "" {
			agents[a] = true
		}
		if m, _ := r.Details["model"].(string); m != "" {
			models[m] = true
		}
		if ms := detailMillis(r.Details["scoringMs"]); ms > 0 {
			scoring[r.EvalSetItemID] = ms
		}
		pm := summary.PerMetric[r.EvaluatorName]
		switch r.Status {
		case "passed":
			summary.ResultCounts.Passed++
			pm.Passed++
		case "failed":
			summary.ResultCounts.Failed++
			pm.Failed++
		case "errored":
			summary.ResultCounts.Errored++
			pm.Errored++
		}
		if r.Score != nil && r.Status != "errored" {
			sums[r.EvaluatorName] += *r.Score
			scored[r.EvaluatorName]++
		}
		summary.PerMetric[r.EvaluatorName] = pm
	}
	for name, n := range scored {
		pm := summary.PerMetric[name]
		avg := sums[name] / float64(n)
		pm.AvgScore = &avg
		summary.PerMetric[name] = pm
	}
	summary.TraceCount = len(sessions)
	for a := range agents {
		summary.Agents = append(summary.Agents, a)
	}
	sort.Strings(summary.Agents)
	summary.Models = sortedKeys(models)
	for _, ms := range scoring {
		summary.DurationMs += ms
	}
	return summary
}

// finishStaleRuns closes online runs whose hour is over. At startup (all)
// it also closes runs left open by a previous process.
func (e *OnlineEngine) finishStaleRuns(all bool) {
	hour := e.now().UTC().Truncate(time.Hour)
	if all {
		runs, err := e.store.ListRuns([]string{"running"}, 1000, "")
		if err != nil {
			logx.Errorf("online: listing open runs: %v", err)
			return
		}
		for _, r := range runs {
			if r.Spec.Approach == "online" || r.Spec.Approach == "golden" {
				e.finishRun(r.RunID)
			}
		}
		return
	}
	e.mu.Lock()
	var stale []string
	for key, hr := range e.runs {
		if !hr.hour.Equal(hour) {
			stale = append(stale, hr.runID)
			delete(e.runs, key)
		}
	}
	e.mu.Unlock()
	for _, id := range stale {
		e.finishRun(id)
	}
}

// Tick closes finished hourly runs, runs the regression detector, sends
// alert events, the daily digest, and prunes old rows once a day.
func (e *OnlineEngine) Tick(ctx context.Context) {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	now := e.now()
	e.finishStaleRuns(false)
	e.detect(ctx, now)
	e.findingsMaintain(ctx, now)
	e.recalibrate(ctx, now)
	e.digest(ctx, now)
	if now.Sub(e.lastTick) > 24*time.Hour {
		if !e.lastTick.IsZero() {
			if err := e.store.PruneOnline(now.Add(-onlineRetention)); err != nil {
				logx.Warnf("online: prune: %v", err)
			}
		}
		e.lastTick = now
	}
}

func (e *OnlineEngine) detect(ctx context.Context, now time.Time) {
	cfg := e.conf().Detector
	rows, err := e.store.OnlineSamples(now.Add(-cfg.Baseline.D()).UnixMilli())
	if err != nil {
		logx.Errorf("online: reading samples: %v", err)
		return
	}
	// The rows come oldest first, which is what Split cuts.
	series := map[online.SeriesKey][]online.Sample{}
	for _, r := range rows {
		series[r.Key] = append(series[r.Key], r.Sample)
	}
	e.mu.Lock()
	for key := range e.alerts {
		if _, ok := series[key]; !ok {
			series[key] = nil
		}
	}
	e.mu.Unlock()

	keys := make([]online.SeriesKey, 0, len(series))
	for k := range series {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].Tenant+keys[i].Kind+keys[i].Metric < keys[j].Tenant+keys[j].Kind+keys[j].Metric
	})
	for _, key := range keys {
		base, cur := online.Split(series[key], now, cfg)
		r := online.Test(base, cur, cfg)
		e.mu.Lock()
		prev := e.alerts[key]
		e.mu.Unlock()
		next, event := online.Step(prev, key, r, cfg, now, func() string { return newRandomID("alert") })
		if next == nil {
			continue
		}
		if next.Status == "open" {
			e.mu.Lock()
			e.alerts[key] = next
			e.mu.Unlock()
		} else {
			e.mu.Lock()
			delete(e.alerts, key)
			e.mu.Unlock()
		}
		if err := e.store.UpsertOnlineAlert(next); err != nil {
			logx.Errorf("online: storing alert: %v", err)
		}
		if event != "" {
			logx.Infof("online: alert %s %s %s/%s/%s %.2f -> %.2f (n=%d)", next.ID, event,
				key.Tenant, key.Kind, key.Metric, r.BaseMean, r.CurMean, r.NCur)
			if err := e.notifier.Alert(ctx, online.PayloadOf(event, next, e.conf())); err != nil {
				logx.Warnf("online: notifying alert %s: %v", next.ID, err)
			}
		}
	}
}

func (e *OnlineEngine) digest(ctx context.Context, now time.Time) {
	hour := *e.conf().DigestHourUTC
	if hour < 0 || !e.notifier.HasDigestSink() || now.UTC().Hour() != hour {
		return
	}
	today := now.UTC().Format("2006-01-02")
	if last, err := e.store.OnlineState(onlineDigestKey); err != nil || last == today {
		return
	}
	rows, err := e.store.OnlineSamples(now.Add(-48 * time.Hour).UnixMilli())
	if err != nil {
		logx.Errorf("online: digest samples: %v", err)
		return
	}
	split := now.Add(-24 * time.Hour)
	type acc struct {
		sum, prevSum float64
		n, prevN     int
	}
	by := map[online.SeriesKey]*acc{}
	for _, r := range rows {
		a := by[r.Key]
		if a == nil {
			a = &acc{}
			by[r.Key] = a
		}
		if r.Sample.At.Before(split) {
			a.prevSum += r.Sample.Score
			a.prevN++
		} else {
			a.sum += r.Sample.Score
			a.n++
		}
	}
	var out []online.DigestRow
	for k, a := range by {
		if a.n == 0 {
			continue
		}
		row := online.DigestRow{Key: k, Mean: a.sum / float64(a.n), N: a.n, PrevN: a.prevN}
		if a.prevN > 0 {
			row.Prev = a.prevSum / float64(a.prevN)
		}
		out = append(out, row)
	}
	e.mu.Lock()
	open := len(e.alerts)
	e.mu.Unlock()
	text := online.DigestText(out, e.digestAgreement(now), e.budget.Status(now), open, e.conf().PublicURL)
	if err := e.notifier.Digest(ctx, text); err != nil {
		logx.Errorf("online: digest: %v", err)
		return
	}
	if err := e.store.SetOnlineState(onlineDigestKey, today); err != nil {
		logx.Errorf("online: digest state: %v", err)
	}
}

// onlineStatusDTO is GET /api/online/status.
type onlineStatusDTO struct {
	Profiles []string            `json:"profiles"`
	Sampling online.Sampling     `json:"sampling"`
	Detector online.Detector     `json:"detector"`
	Budget   online.BudgetStatus `json:"budget"`
	Queue    int                 `json:"queue"`
	Counts   map[string]int64    `json:"counts"`
	// SessionsScored24h is how many sessions were scored in the last 24 hours, counted from the store, so a restart
	// does not reset it (Counts does, as it counts since the process started).
	SessionsScored24h int               `json:"sessionsScored24h"`
	OpenAlerts        int               `json:"openAlerts"`
	Sinks             []string          `json:"sinks"`
	Findings          findingsStatusDTO `json:"findings"`
	Labels            labelsStatusDTO   `json:"labels"`
}

// status is the unrestricted view; statusFor limits the labels to what info may see.
func (e *OnlineEngine) status() onlineStatusDTO {
	return e.statusFor(RoleInfo{Role: RoleAdmin, IsAdmin: true})
}

func (e *OnlineEngine) statusFor(info RoleInfo) onlineStatusDTO {
	st := onlineStatusDTO{
		Sampling: e.conf().Sampling,
		Detector: e.conf().Detector,
		Budget:   e.budget.Status(e.now()),
		Counts:   map[string]int64{},
		Profiles: []string{},
		Sinks:    []string{},
	}
	for _, p := range e.conf().Profiles {
		st.Profiles = append(st.Profiles, p.Key())
	}
	for _, s := range e.conf().Sinks {
		st.Sinks = append(st.Sinks, s.Type)
	}
	limited := info.TenantScoped()
	e.mu.Lock()
	if limited {
		// The queue and the decision counts are the whole server's and say how busy the other tenants keep it,
		// so a role limited to some tenants gets neither; it counts only its own tenants' open alerts.
		for k := range e.alerts {
			if info.AllowsAnyTenant([]string{k.Tenant}) {
				st.OpenAlerts++
			}
		}
	} else {
		st.Queue = len(e.queue)
		for k, v := range e.counts {
			st.Counts[k] = v
		}
		st.OpenAlerts = len(e.alerts)
	}
	e.mu.Unlock()
	if limited {
		// The budget is the whole server's; a view of some tenants shows what those spent today, against the caps.
		st.Budget.Reserved = online.Cost{}
		st.Budget.Spent = online.Cost{}
		if e.store != nil {
			now := e.now()
			day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			if spent, err := e.store.OnlineSpentByTenantSince(day.UnixMilli()); err != nil {
				logx.Warnf("online: reading today's spend per tenant: %v", err)
			} else {
				for tenant, c := range spent {
					if info.AllowsAnyTenant([]string{tenant}) {
						st.Budget.Spent.JudgeTokens += c.JudgeTokens
						st.Budget.Spent.JevCalls += c.JevCalls
					}
				}
			}
		}
	}
	if e.store != nil {
		since := e.now().Add(-24 * time.Hour).UnixMilli()
		if counts, err := e.store.OnlineScoredCounts(since); err != nil {
			logx.Warnf("online: counting the sessions scored in 24 hours: %v", err)
		} else {
			for _, c := range filterByTenant(counts, info, func(c onlineScoredCount) string { return c.Tenant }) {
				st.SessionsScored24h += c.Sessions
			}
		}
	}
	st.Findings = e.findingsStatus()
	if limited {
		// The findings counters are one sweep over every tenant; a limited role learns only whether findings are on.
		st.Findings = findingsStatusDTO{Enabled: st.Findings.Enabled}
	}
	st.Labels = e.labelsStatus(info)
	return st
}

func writeOnlineUnavailable(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"data":  nil,
		"error": "Online evaluation is not configured (start with --session-db and --online-config)",
	})
}

// narrowedInfo is the caller's role with the tenant picked in the switcher (?tenant=) applied. A pick narrows an
// unrestricted role too, which then sees only the matching tenants.
func narrowedInfo(r *http.Request) RoleInfo {
	info := roleInfoOrOpen(r.Context())
	info.Tenants = narrowTenants(info.Tenants, r.URL.Query().Get("tenant"))
	return info
}

// filterByTenant keeps the items a tenant-scoped role may see; other roles see all.
func filterByTenant[T any](items []T, info RoleInfo, tenantOf func(T) string) []T {
	if !info.TenantScoped() {
		return items
	}
	out := make([]T, 0, len(items))
	for _, it := range items {
		if info.AllowsAnyTenant([]string{tenantOf(it)}) {
			out = append(out, it)
		}
	}
	return out
}

// onlineStatusHandler implements GET /api/online/status.
func onlineStatusHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// A tenant-limited role is served, narrowed to its tenants (statusFor); only an agent-scoped role has no
		// tenants to narrow to and is refused.
		if denyAgentScoped(w, r) {
			return
		}
		if e == nil {
			writeOnlineUnavailable(w)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": e.statusFor(narrowedInfo(r)), "error": nil})
	}
}

// onlineSeriesHandler implements GET /api/online/series?hours=N (default
// 168, at most 2160): hourly mean score per (tenant, kind, metric).
func onlineSeriesHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if denyAgentScoped(w, r) {
			return
		}
		if e == nil {
			writeOnlineUnavailable(w)
			return
		}
		hours := 168
		if v, err := strconv.Atoi(r.URL.Query().Get("hours")); err == nil && v > 0 {
			hours = min(v, 2160)
		}
		points, err := e.store.OnlineSeries(e.now().Add(-time.Duration(hours) * time.Hour).UnixMilli())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"data": nil, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": filterByTenant(points, narrowedInfo(r), func(p onlineSeriesPoint) string { return p.Tenant }), "error": nil})
	}
}

// onlineAlertsHandler implements GET /api/online/alerts?state=open|all.
func onlineAlertsHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if denyAgentScoped(w, r) {
			return
		}
		if e == nil {
			writeOnlineUnavailable(w)
			return
		}
		status := "open"
		if r.URL.Query().Get("state") == "all" {
			status = ""
		}
		alerts, err := e.store.OnlineAlerts(status, 200)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"data": nil, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": filterByTenant(alerts, narrowedInfo(r), func(a *online.Alert) string { return a.Key.Tenant }), "error": nil})
	}
}

// unscoredAsError turns a NOT_EVALUATED metric (for a judge, a reply with
// no readable verdict) into an error without a score. Recorded as a 0 it
// would read as the worst quality and feed the detector a false drop.
func unscoredAsError(m metricResultDTO) metricResultDTO {
	if m.EvalStatus != string(eval.StatusNotEvaluated) {
		return m
	}
	msg := "not evaluated: the metric produced no score for this session"
	if strings.HasPrefix(m.MetricName, "rubric_based_") {
		msg = "not evaluated: the judge gave no readable verdict for any rubric"
	}
	m.Score = nil
	m.EvalStatus = "ERROR"
	m.Error = &msg
	return m
}

// onlineFailedHandler implements GET /api/online/failed?hours=24&limit=5: the sessions that failed an online
// evaluation (a score below its threshold), the one scored last first, for the sidebar's flag. A tenant-limited role
// gets the failures of its tenants only.
func onlineFailedHandler(e *OnlineEngine, store *SQLiteStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if denyAgentScoped(w, r) {
			return
		}
		if e == nil || store == nil {
			writeOnlineUnavailable(w)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		hours, limit := 24, 5
		if v, err := strconv.Atoi(r.URL.Query().Get("hours")); err == nil && v > 0 {
			hours = min(v, 24*30)
		}
		if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
			limit = min(v, 50)
		}
		now := e.now()
		// The role is checked after the read, so the read takes more than the page: a role that sees few tenants
		// would otherwise get a page of other people's failures cut down to nothing.
		failed, err := store.FailedOnlineSessions(now.Add(-time.Duration(hours)*time.Hour).UnixMilli(), now.Add(time.Minute).UnixMilli(), 500)
		if err != nil {
			writeEvaluateError(w, http.StatusInternalServerError, "failed to read failed sessions: "+err.Error())
			return
		}
		failed = filterByTenant(failed, narrowedInfo(r), func(f failedOnlineSession) string { return f.Tenant })
		if len(failed) > limit {
			failed = failed[:limit]
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": failed, "error": nil})
	}
}

// quiet runs fn with the detector held still and the open alerts and hourly runs of the tenants dropped from memory
// first. Otherwise the next tick would find an open alert of a tenant whose rows fn changed in memory and write its
// old row back, and a worker would add results to a run that is gone.
func (e *OnlineEngine) quiet(keys []string, fn func()) {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	// fmu: a finding read before the purge must not be stored over what the purge made of it.
	e.fmu.Lock()
	defer e.fmu.Unlock()
	set := map[string]bool{}
	for _, k := range keys {
		set[k] = true
	}
	e.mu.Lock()
	for key := range e.alerts {
		if set[key.Tenant] {
			delete(e.alerts, key)
		}
	}
	for key := range e.runs {
		if tenant, _, _ := strings.Cut(key, "\x00"); set[tenant] {
			delete(e.runs, key)
		}
	}
	e.mu.Unlock()
	fn()
}

// PurgeSessions runs purge (the removal of single sessions) with the detector held still. The scoring worker is not
// stopped: it checks for a purge before it writes (see process). It drops nothing the engine keeps: alerts and runs
// belong to a series.
func (e *OnlineEngine) PurgeSessions(dryRun bool, purge func() (PurgeResult, error)) (PurgeResult, error) {
	if dryRun {
		return purge()
	}
	var res PurgeResult
	var err error
	e.quiet(nil, func() { res, err = purge() })
	return res, err
}

// PurgeTenants runs purge (the removal of the tenants' rows) with the engine held still (see quiet).
func (e *OnlineEngine) PurgeTenants(keys []string, dryRun bool, purge func() (PurgeResult, error)) (PurgeResult, error) {
	if dryRun {
		return purge()
	}
	var res PurgeResult
	var err error
	e.quiet(keys, func() { res, err = purge() })
	return res, err
}

// MergeTenants runs merge with the engine held still (see quiet), for the tenant whose rows it moves.
func (e *OnlineEngine) MergeTenants(from string, dryRun bool, merge func() (MergeResult, error)) (MergeResult, error) {
	if dryRun {
		return merge()
	}
	var res MergeResult
	var err error
	e.quiet([]string{from}, func() { res, err = merge() })
	return res, err
}

// judgedTokens is about how many tokens of the invocations a judge prompt carries: the user's text, the answer and the
// context documents, at 4 bytes a token.
func judgedTokens(invocations []adk.Invocation) int64 {
	var n int
	for _, inv := range invocations {
		n += len(inv.UserText())
		if inv.FinalResponse != nil {
			for _, part := range inv.FinalResponse.Parts {
				n += len(part.Text)
			}
		}
		for _, d := range inv.Context {
			n += len(d.Text)
		}
	}
	return int64(n / 4)
}
