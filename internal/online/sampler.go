package online

import (
	"github.com/triageagent-dev/ego/internal/logx"
	"math"
	"strings"
	"sync"
	"time"
)

// Sampling reasons and skip reasons, as counted at /api/online/status.
const (
	ReasonError   = "error"
	ReasonOutlier = "outlier"
	ReasonChange  = "change"
	ReasonBase    = "base"

	SkipNoKind      = "no_kind"
	SkipNoProfile   = "no_profile"
	SkipDuplicate   = "duplicate"
	SkipRate        = "rate"
	SkipBudget      = "budget"
	SkipNoInvocs    = "no_invocations"
	SkipAlreadySeen = "already_seen"
	SkipQueueFull   = "queue_full"
	SkipTrivial     = "trivial"
	SkipDaily       = "daily_cap"
	SkipCutInput    = "cut_input"
	// SkipPairs: the sender already has maxPairsPerSender (tenant, kind) pairs in use; a new one is not taken on.
	SkipPairs = "too_many_pairs"
)

// Decision is the sampler's answer for one session.
type Decision struct {
	Sample bool
	// Lane is "boost" or "base" when sampled.
	Lane string
	// Reasons lists why the session is interesting (error, outlier,
	// change), or "base" for a plain sample.
	Reasons []string
	Skip    string
}

// changeMemory is how long a (version, model) pair counts as known for a
// kind; a pair unseen for longer starts a new burst.
const changeMemory = 24 * time.Hour

// outlierMinSamples is how many sessions a kind needs before its token and
// latency baselines can flag an outlier.
const outlierMinSamples = 20

type bucket struct {
	tokens float64
	last   time.Time
}

// take refills at ratePerHour and takes a token. The capacity is one hour's worth, and never under one token: a
// rate below one an hour would otherwise never hold the whole token a session costs. A rate of 0 or less takes none.
func (b *bucket) take(ratePerHour float64, now time.Time) bool {
	if ratePerHour <= 0 {
		return false
	}
	capacity := math.Max(1, ratePerHour)
	if b.last.IsZero() {
		b.tokens = capacity
	} else {
		b.tokens = math.Min(capacity, b.tokens+now.Sub(b.last).Hours()*ratePerHour)
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// ewma is an exponentially weighted mean and variance.
type ewma struct {
	n        int
	mean, vr float64
}

const ewmaAlpha = 0.05

func (e *ewma) add(x float64) {
	e.n++
	if e.n == 1 {
		e.mean = x
		return
	}
	d := x - e.mean
	e.mean += ewmaAlpha * d
	e.vr = (1 - ewmaAlpha) * (e.vr + ewmaAlpha*d*d)
}

// above reports x more than 3 standard deviations above the mean.
func (e *ewma) above(x float64) bool {
	if e.n < outlierMinSamples || e.vr <= 0 {
		return false
	}
	return x > e.mean+3*math.Sqrt(e.vr)
}

type stream struct {
	base, boost bucket
	tokens, lat ewma
	versions    map[string]time.Time
	burst       int
	// day and today count what was sampled this UTC day, for a profile's daily cap.
	day   string
	today int
	// last is when a session of the pair was last seen: a pair idle for streamMemory is forgotten.
	last time.Time
}

// defaultMaxPairsPerSender bounds the (tenant, kind) pairs one sender keeps in the sampler (Sampling.MaxPairsPerSender):
// names are the sender's to choose, and each pair has its own hourly allowance. streamMemory is how long an idle pair
// is kept.
const (
	defaultMaxPairsPerSender = 1024
	streamMemory             = 48 * time.Hour
)

func (s *Sampler) maxPairsLocked() int {
	if s.cfg.MaxPairsPerSender > 0 {
		return s.cfg.MaxPairsPerSender
	}
	return defaultMaxPairsPerSender
}

// seenKey is what the duplicate check remembers of a session: one tenant's session never makes another's a repeat.
func (f Features) seenKey() string { return f.Tenant + "\x00" + f.Fingerprint }

// Sampler decides which completed sessions to score. Safe for concurrent use.
type Sampler struct {
	mu        sync.Mutex
	cfg       Sampling
	streams   map[string]*stream
	seen      map[string]time.Time // seenKey -> last sampled
	lastPrune time.Time
	// warned is the day a sender was last warned of reaching maxPairsPerSender.
	warned map[string]string
}

func NewSampler(cfg Sampling) *Sampler {
	return &Sampler{cfg: cfg, streams: map[string]*stream{}, seen: map[string]time.Time{}, warned: map[string]string{}}
}

// Decide samples or skips one session, and folds it into the kind's
// baselines either way. The caller has already matched a profile.
func (s *Sampler) Decide(f Features, now time.Time) Decision { return s.DecideAt(f, 0, now) }

// SetConfig replaces the rates and rules for the next decisions; what the sampler has learned of each kind stays.
func (s *Sampler) SetConfig(cfg Sampling) {
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
}

// DecideAt is Decide with the base rate of the session's profile; 0 takes the configured per-kind rate.
func (s *Sampler) DecideAt(f Features, perHour float64, now time.Time) Decision {
	return s.DecideCapped(f, perHour, 0, now)
}

// Seed counts n sessions of (tenant, kind) as sampled today, as a restart finds them in the store.
func (s *Sampler) Seed(tenant, kind string, n int, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.streamLocked(tenant, kind)
	st.last = now
	st.rollDay(now)
	st.today += n
}

func (s *Sampler) streamLocked(tenant, kind string) *stream {
	key := tenant + "\x00" + kind
	st := s.streams[key]
	if st == nil {
		st = &stream{versions: map[string]time.Time{}}
		s.streams[key] = st
	}
	return st
}

func (st *stream) rollDay(now time.Time) {
	if day := now.UTC().Format(time.DateOnly); st.day != day {
		st.day, st.today = day, 0
	}
}

// DecideCapped is DecideAt with at most perDay sessions of (tenant, kind) sampled in a UTC day, both lanes counted;
// 0 sets no cap.
func (s *Sampler) DecideCapped(f Features, perHour float64, perDay int, now time.Time) Decision {
	if perHour <= 0 {
		s.mu.Lock()
		perHour = s.cfg.PerKindPerHour
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)

	if s.streams[f.Tenant+"\x00"+f.Kind] == nil && s.pairsOfLocked(SenderOf(f.Tenant)) >= s.maxPairsLocked() {
		sender, day := SenderOf(f.Tenant), now.UTC().Format(time.DateOnly)
		if s.warned[sender] != day {
			s.warned[sender] = day
			logx.Warnf("online: sender %q has %d (tenant, kind) pairs in use, the most sampling.maxPairsPerSender allows; sessions of new pairs are not scored", sender, s.maxPairsLocked())
		}
		return Decision{Skip: SkipPairs}
	}
	st := s.streamLocked(f.Tenant, f.Kind)
	st.last = now
	st.rollDay(now)

	var reasons []string
	if f.Errors > 0 {
		reasons = append(reasons, ReasonError)
	}
	lt, ll := math.Log1p(float64(f.Tokens)), math.Log1p(float64(f.LatencyMs))
	if st.tokens.above(lt) || st.lat.above(ll) {
		reasons = append(reasons, ReasonOutlier)
	}
	st.tokens.add(lt)
	st.lat.add(ll)

	vm := f.Version + "|" + f.Model
	if last, ok := st.versions[vm]; (!ok || now.Sub(last) > changeMemory) && len(st.versions) > 0 {
		st.burst = s.cfg.AfterChangeSessions
	}
	st.versions[vm] = now
	if st.burst > 0 {
		reasons = append(reasons, ReasonChange)
	}

	if perDay > 0 && st.today >= perDay {
		return Decision{Skip: SkipDaily}
	}

	if len(reasons) > 0 && st.boost.take(s.cfg.BoostPerKindPerHour, now) {
		if st.burst > 0 {
			st.burst--
		}
		s.seen[f.seenKey()] = now
		st.today++
		return Decision{Sample: true, Lane: "boost", Reasons: reasons}
	}
	if last, ok := s.seen[f.seenKey()]; ok && now.Sub(last) < s.cfg.DedupWindow.D() {
		return Decision{Skip: SkipDuplicate}
	}
	if !st.base.take(perHour, now) {
		return Decision{Skip: SkipRate}
	}
	s.seen[f.seenKey()] = now
	if len(reasons) == 0 {
		reasons = []string{ReasonBase}
	}
	st.today++
	return Decision{Sample: true, Lane: "base", Reasons: reasons}
}

// StartBurst boosts the next AfterChangeSessions sessions of (tenant, kind), as a new service.version does. A
// correction is a change to the agent, so the sessions that show whether it worked should be scored first. The
// tenant is the key scores are stored under (sender/label).
func (s *Sampler) StartBurst(tenant, kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := tenant + "\x00" + kind
	st := s.streams[key]
	if st == nil {
		st = &stream{versions: map[string]time.Time{}}
		s.streams[key] = st
	}
	st.burst = s.cfg.AfterChangeSessions
}

func (s *Sampler) pruneLocked(now time.Time) {
	if now.Sub(s.lastPrune) < 10*time.Minute {
		return
	}
	s.lastPrune = now
	for fp, t := range s.seen {
		if now.Sub(t) > s.cfg.DedupWindow.D() {
			delete(s.seen, fp)
		}
	}
	for key, st := range s.streams {
		if !st.last.IsZero() && now.Sub(st.last) > streamMemory {
			delete(s.streams, key)
			continue
		}
		for vm, t := range st.versions {
			if now.Sub(t) > 2*changeMemory {
				delete(st.versions, vm)
			}
		}
	}
}

// pairsOfLocked counts the (tenant, kind) pairs of one sender.
func (s *Sampler) pairsOfLocked(sender string) int {
	n := 0
	for key := range s.streams {
		tenant, _, _ := strings.Cut(key, "\x00")
		if SenderOf(tenant) == sender {
			n++
		}
	}
	return n
}
