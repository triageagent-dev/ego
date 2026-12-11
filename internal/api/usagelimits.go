package api

import (
	"math"
	"net/http"
	"runtime/debug"
	"runtime/metrics"
	"sort"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
)

// GET /api/usage/limits: the caps and limits this server runs with and, where it counts them, how much of each
// is used now. The usage page shows them beside the spend, so a number that is about to stop work is not a surprise.

// limitDTO is one cap or limit. Limit 0 means there is none; Used is absent for a limit that is not counted
// (a size or an age rather than a running total).
type limitDTO struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Group string `json:"group"`
	Limit int64  `json:"limit"`
	Used  *int64 `json:"used,omitempty"`
	// Unit is what Limit counts: tokens, calls, count or days.
	Unit string `json:"unit"`
	Note string `json:"note,omitempty"`
}

func counted(v int64) *int64 { return &v }

// snapshot is the guard's daily cap, what interactive evaluations used today and how many run now.
// modelSnapshot lists the judge models that have a cap of their own, with what each used today.
func (g *evalGuard) modelSnapshot(now time.Time) (names []string, caps, used map[string]int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rollLocked(now)
	caps, used = map[string]int64{}, map[string]int64{}
	for name, m := range g.limits.Models {
		if m.DailyTokens > 0 && name != "*" {
			names = append(names, name)
			caps[name], used[name] = m.DailyTokens, g.byModel[name]
		}
	}
	sort.Strings(names)
	return names, caps, used
}

func (g *evalGuard) snapshot(now time.Time) (dailyCap, spent int64, running int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rollLocked(now)
	return g.dailyCap, g.spent, len(g.slots)
}

// limitsSnapshot is how many completed sessions are held in memory against their cap, and the two retention periods.
func (s *SessionStore) limitsSnapshot() (maxMemory, inMemory int, sessionRetention, usageRetention time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		if sess.IsComplete {
			inMemory++
		}
	}
	return s.maxMemory, inMemory, s.sessionRetention, s.usageRetention
}

// memoryUse is what the sessions in memory are estimated to hold and what the Go heap holds.
type memoryUse struct {
	// Completed and CompletedBytes are the finished sessions in memory, the ones the caps evict; Open and OpenBytes
	// the ones still collecting, which always stay.
	Completed, Open           int
	CompletedBytes, OpenBytes int64
	CapBytes                  int64
	// HeapLive is the heap that survived the last collection, HeapLimit the Go memory limit (0 = none).
	HeapLive, HeapLimit int64
}

// memorySnapshot reads memoryUse.
func (s *SessionStore) memorySnapshot() memoryUse {
	var m memoryUse
	s.mu.Lock()
	for _, sess := range s.sessions {
		if sess.IsComplete {
			m.Completed++
			m.CompletedBytes += sess.approxBytes
		} else {
			m.Open++
			m.OpenBytes += sess.approxBytes
		}
	}
	m.CapBytes = s.maxMemoryBytes
	s.mu.Unlock()
	sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() == metrics.KindUint64 {
		m.HeapLive = int64(sample[0].Value.Uint64())
	}
	if limit := debug.SetMemoryLimit(-1); limit < math.MaxInt64 {
		m.HeapLimit = limit
	}
	return m
}

// memoryLogEvery is how often the store writes its memory use to the log.
const memoryLogEvery = 10 * time.Minute

// logMemory writes the memory use to the log, at most once per memoryLogEvery: the pod's own figure says only how
// much the Go runtime has taken, which under a memory limit is close to the limit whatever the sessions hold.
func (s *SessionStore) logMemory() {
	s.mu.Lock()
	due := s.now().Sub(s.lastMemoryLog) >= memoryLogEvery
	if due {
		s.lastMemoryLog = s.now()
	}
	s.mu.Unlock()
	if !due {
		return
	}
	m := s.memorySnapshot()
	logx.Infof("memory: %d finished session(s) in memory, about %d MB of a %d MB cap; %d open, about %d MB; heap live %d MB of a %d MB limit",
		m.Completed, m.CompletedBytes>>20, m.CapBytes>>20, m.Open, m.OpenBytes>>20, m.HeapLive>>20, m.HeapLimit>>20)
}

func days(d time.Duration) int64 { return int64(d / (24 * time.Hour)) }

func usageLimits(store *SessionStore, online *OnlineEngine, info RoleInfo, now time.Time) []limitDTO {
	out := []limitDTO{}

	capTokens, spent, running := interactiveEval.snapshot(now)
	out = append(out,
		limitDTO{Key: "eval.tokens", Label: "Judge tokens per day", Group: "Evaluate page", Limit: capTokens, Used: counted(spent), Unit: "tokens",
			Note: "Shared by everyone who evaluates here; resets at 00:00 UTC."},
		limitDTO{Key: "eval.running", Label: "Evaluations at once", Group: "Evaluate page", Limit: maxConcurrentEvals, Used: counted(int64(running)), Unit: "count"},
		limitDTO{Key: "eval.user.running", Label: "Your evaluations at once", Group: "Evaluate page", Limit: int64(interactiveEval.userConcurrentLimit()), Unit: "count",
			Note: "Per member; an admin is not held to it."},
		limitDTO{Key: "eval.user.rate", Label: "Evaluations you may start per minute", Group: "Evaluate page", Limit: int64(interactiveEval.userRateLimit()), Unit: "count",
			Note: "Per member; an admin is not held to it."},
		limitDTO{Key: "eval.traces", Label: "Traces in one evaluation", Group: "Evaluate page", Limit: maxTraceFiles, Unit: "count"},
		limitDTO{Key: "eval.metrics", Label: "Metrics in one evaluation", Group: "Evaluate page", Limit: maxEvaluators, Unit: "count"},
		limitDTO{Key: "eval.samples", Label: "Judge samples per metric", Group: "Evaluate page", Limit: maxJudgeSamples, Unit: "count"},
		limitDTO{Key: "eval.rubrics", Label: "Rubrics per metric", Group: "Evaluate page", Limit: maxRubrics, Unit: "count"},
	)

	names, caps, used := interactiveEval.modelSnapshot(now)
	for _, name := range names {
		out = append(out, limitDTO{Key: "eval.model." + name, Label: "Judge tokens per day: " + name, Group: "Evaluate page", Limit: caps[name], Used: counted(used[name]), Unit: "tokens",
			Note: "Of this model alone, whoever asks; resets at 00:00 UTC."})
	}

	// The online budget is not per tenant, so a role limited to tenants or agents does not see it, as on the quality page.
	if online != nil && !info.Scoped() && !info.TenantScoped() {
		b := online.budget.Status(now)
		out = append(out,
			limitDTO{Key: "online.tokens", Label: "Judge tokens per day", Group: "Live scoring", Limit: b.Caps.JudgeTokensPerDay, Used: counted(b.Spent.JudgeTokens), Unit: "tokens",
				Note: "Scoring of live sessions and the findings pass; resets at 00:00 UTC."},
			limitDTO{Key: "online.jev", Label: "Decision-model calls per day", Group: "Live scoring", Limit: b.Caps.JevCallsPerDay, Used: counted(b.Spent.JevCalls), Unit: "calls"},
		)
	}

	if store != nil {
		maxMem, inMem, sessRet, usageRet := store.limitsSnapshot()
		mem := store.memorySnapshot()
		out = append(out,
			limitDTO{Key: "sessions.memory", Label: "Finished sessions kept in memory", Group: "Storage", Limit: int64(maxMem), Used: counted(int64(inMem)), Unit: "count",
				Note: "Older ones are read from the database when opened."},
			limitDTO{Key: "sessions.memory_bytes", Label: "Finished sessions in memory, estimated size", Group: "Storage", Limit: mem.CapBytes, Used: counted(mem.CompletedBytes), Unit: "bytes",
				Note: "An estimate from the spans' attributes. The oldest leave first."},
			limitDTO{Key: "process.heap", Label: "Heap in use after the last collection", Group: "Storage", Limit: mem.HeapLimit, Used: counted(mem.HeapLive), Unit: "bytes",
				Note: "Against the Go memory limit. The pod's own figure stays near the limit whatever is held."},
			limitDTO{Key: "sessions.retention", Label: "Sessions are kept for", Group: "Storage", Limit: days(sessRet), Unit: "days"},
			limitDTO{Key: "sessions.sampled_retention", Label: "Scored sessions are kept for", Group: "Storage", Limit: days(store.sampledKept()), Unit: "days"},
			limitDTO{Key: "scores.retention", Label: "Scores and findings are kept for", Group: "Storage", Limit: days(onlineRetention), Unit: "days"},
			limitDTO{Key: "usage.retention", Label: "Token usage is kept for", Group: "Storage", Limit: days(usageRet), Unit: "days"},
			limitDTO{Key: "runs.retention", Label: "Evaluation runs are kept for", Group: "Storage", Limit: days(store.runsRetention), Unit: "days"},
		)
		// Sizes cover every tenant's data, so they are shown like the online budget: not to a limited role.
		if st, ok := store.store.Storage(); ok && !info.Scoped() && !info.TenantScoped() {
			out = append(out, limitDTO{Key: "storage.database", Label: "Database on disk", Group: "Storage", Limit: st.Capacity, Used: counted(st.DBBytes), Unit: "bytes",
				Note: "The database file with its write-ahead log, out of the volume it sits on."})
			if st.Capacity > 0 {
				out = append(out, limitDTO{Key: "storage.volume", Label: "Volume in use", Group: "Storage", Limit: st.Capacity, Used: counted(st.Capacity - st.Free), Unit: "bytes",
					Note: "Everything on the database's volume, not only the database."})
			}
		}
	}
	return out
}

func usageLimitsHandler(store *SessionStore, online *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": usageLimits(store, online, roleInfoOrOpen(r.Context()), time.Now()), "error": nil})
	}
}

// sampledKept is how long a session the online evaluation scored is kept; 0 is for ever.
func (s *SessionStore) sampledKept() time.Duration {
	if s.sessionRetention <= 0 {
		return 0
	}
	return max(s.sessionRetention, s.sampledRetention)
}
