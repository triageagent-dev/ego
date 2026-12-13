package online

import (
	"encoding/base64"
	"sort"
	"strings"
	"time"

	"github.com/triageagent-dev/ego/internal/adk"
)

// The golden set (docs/golden.md) is the sessions a person checked, kept whole as cases: the conversation, the scores
// the person stands behind, and the version that produced them. It outlives the trace it came from. It serves three
// readers: the judges (a case is an anchor: re-scored, it shows how far a judge moved from the person), the agent
// (it replays a case's inputs under a new version) and the verification of a correction (the replay against the
// version before). This file holds the decisions only.

// GoldenCaseAttr on a resource or a span marks a session as the replay of the golden case it names.
const GoldenCaseAttr = "ego.golden_case"

// Golden case sources.
const (
	GoldenFromLabel = "label"  // a person labelled a score of the session
	GoldenManual    = "manual" // a person added the session as a case
)

// Limits of one case.
const (
	// MaxGoldenTurns is how many turns of a session a case keeps, the newest.
	MaxGoldenTurns = 20
	// MaxGoldenBytes bounds a case's stored conversation; a longer session is not made a case.
	MaxGoldenBytes = 1 << 20
	// DriftMinAnchors is how many anchors a drift needs before it may gate a metric.
	DriftMinAnchors = 5
	// goldenMinShared is how many (case, metric) pairs two replays must share before they are compared.
	goldenMinShared = 3
)

// GoldenData is the JSON kept beside a case's columns.
type GoldenData struct {
	Source string `json:"source"`
	// Truth is, per metric, the score a person stands behind: the one they gave, or the judge's they agreed with.
	Truth map[string]float64 `json:"truth,omitempty"`
	Notes map[string]string  `json:"notes,omitempty"`
	// Scores is every online score the judges gave the session when it became a case: the record its replays are
	// first compared with. It stays the judges' own, since a replay is scored by them too.
	Scores map[string]float64 `json:"scores,omitempty"`
	// Version and Model are what produced the session; Profile the profile that scored it.
	Version string `json:"version,omitempty"`
	Model   string `json:"model,omitempty"`
	Profile string `json:"profile,omitempty"`
	By      string `json:"by,omitempty"`
	// Conversation is the session's turns, the reference a replay is compared with. Absent in a listing.
	Conversation []adk.Invocation `json:"conversation,omitempty"`
}

// GoldenCase is one case. The wire shape is snake_case like findings.
type GoldenCase struct {
	ID        string `json:"case_id"`
	Tenant    string `json:"tenant"`
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	// Good is true when every score a person stands behind is at or above findings.minScore: the conversation is
	// then an answer to match. A case that is not good is a known failure: an anchor for the judges, and a prompt to
	// replay, but not a reference.
	Good      bool      `json:"good"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	GoldenData
}

// IsGood reports whether a case is a reference: at least one score a person stands behind, and no score below
// minScore, counting for each metric the person's score when there is one and the judge's otherwise. A session a
// person agreed with on one metric while another of its scores fails is not an answer to match.
func IsGood(truth, scores map[string]float64, minScore float64) bool {
	if len(truth) == 0 {
		return false
	}
	for _, s := range truth {
		if s < minScore {
			return false
		}
	}
	for m, s := range scores {
		if _, labelled := truth[m]; !labelled && s < minScore {
			return false
		}
	}
	return true
}

// ApplyLabel folds a label into a case's truth: an agreement or a given score sets the metric, a disagreement with
// no score removes it (the judge is known wrong there and no truth was given).
func (c *GoldenCase) ApplyLabel(l Label, minScore float64) {
	if c.Truth == nil {
		c.Truth = map[string]float64{}
	}
	if c.Notes == nil {
		c.Notes = map[string]string{}
	}
	if l.Verdict == VerdictDisagree && l.Score == nil {
		delete(c.Truth, l.Metric)
		delete(c.Notes, l.Metric)
	} else {
		c.Truth[l.Metric] = l.Reference()
		if l.Note != "" {
			c.Notes[l.Metric] = l.Note
		} else {
			delete(c.Notes, l.Metric)
		}
	}
	c.Good = IsGood(c.Truth, c.Scores, minScore)
}

// GoldenTurn is one turn of a case as the agent replays it: what it was asked, and the documents it was given.
type GoldenTurn struct {
	User    string           `json:"user"`
	Context []adk.ContextDoc `json:"context,omitempty"`
}

// GoldenReplay is a case as get_golden_cases hands it to the agent: the inputs, never the recorded answer, so the
// replay is the agent's own work.
type GoldenReplay struct {
	ID      string       `json:"case_id"`
	Tenant  string       `json:"tenant"`
	Kind    string       `json:"kind"`
	Good    bool         `json:"good"`
	Version string       `json:"recorded_version,omitempty"`
	Turns   []GoldenTurn `json:"turns"`
	// Tools is the tool-call names of the recorded conversation, in order: what the reference did, for a case that
	// is good.
	Tools     []string  `json:"reference_tools,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Replay is the case as an agent replays it. withContext adds each turn's context documents.
func (c *GoldenCase) Replay(withContext bool) GoldenReplay {
	r := GoldenReplay{ID: c.ID, Tenant: c.Tenant, Kind: c.Kind, Good: c.Good, Version: c.Version, UpdatedAt: c.UpdatedAt, Turns: []GoldenTurn{}}
	for _, inv := range c.Conversation {
		t := GoldenTurn{User: inv.UserText()}
		if withContext {
			t.Context = inv.Context
		}
		r.Turns = append(r.Turns, t)
		if c.Good {
			for _, tc := range inv.ToolCalls() {
				r.Tools = append(r.Tools, tc.Name)
			}
		}
	}
	return r
}

// GoldenScore is one score of one replay of a case.
type GoldenScore struct {
	CaseID    string    `json:"case_id"`
	SessionID string    `json:"session_id"`
	Version   string    `json:"version"`
	Metric    string    `json:"metric"`
	Score     float64   `json:"score"`
	At        time.Time `json:"at"`
}

// Golden comparison verdicts.
const (
	GoldenOK         = "ok"
	GoldenRegressed  = "regressed"
	GoldenImproved   = "improved"
	GoldenNoBaseline = "no_baseline" // too little in common with what came before to say
)

// RecordedVersion names the scores a case was recorded with, where a comparison has no earlier replay to use.
const RecordedVersion = "recorded"

// GoldenDelta is one (case, metric) whose score moved between two replays.
type GoldenDelta struct {
	CaseID string  `json:"case_id"`
	Metric string  `json:"metric"`
	Before float64 `json:"before"`
	After  float64 `json:"after"`
}

// GoldenComparison is a replay of the golden set at one version against what came before it.
type GoldenComparison struct {
	Version string `json:"version"`
	// Against is the version compared with, or "recorded" for the scores the cases were recorded with.
	Against string `json:"against"`
	// Shared is how many (case, metric) pairs both sides scored; Before and After their means.
	Shared  int     `json:"shared"`
	Before  float64 `json:"before"`
	After   float64 `json:"after"`
	Verdict string  `json:"verdict"`
	// Regressed lists the pairs that fell by at least the detector's minDrop, the largest fall first.
	Regressed []GoldenDelta `json:"regressed,omitempty"`
}

type caseMetric struct{ c, m string }

// latestByCase keeps, of scores of one version, the newest of each (case, metric).
func latestByCase(scores []GoldenScore) map[caseMetric]GoldenScore {
	out := map[caseMetric]GoldenScore{}
	for _, s := range scores {
		k := caseMetric{s.CaseID, s.Metric}
		if cur, ok := out[k]; !ok || s.At.After(cur.At) {
			out[k] = s
		}
	}
	return out
}

// LatestGoldenScores is the scores of one version, the newest of each (case, metric), ordered by case and metric.
func LatestGoldenScores(scores []GoldenScore, version string) []GoldenScore {
	var at []GoldenScore
	for _, s := range scores {
		if s.Version == version {
			at = append(at, s)
		}
	}
	var out []GoldenScore
	for _, s := range latestByCase(at) {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CaseID+"\x00"+out[i].Metric < out[j].CaseID+"\x00"+out[j].Metric })
	return out
}

// GoldenVersions lists the versions scores were replayed at, the one replayed first first.
func GoldenVersions(scores []GoldenScore) []string {
	first := map[string]time.Time{}
	for _, s := range scores {
		if t, ok := first[s.Version]; !ok || s.At.Before(t) {
			first[s.Version] = s.At
		}
	}
	out := make([]string, 0, len(first))
	for v := range first {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if !first[out[i]].Equal(first[out[j]]) {
			return first[out[i]].Before(first[out[j]])
		}
		return out[i] < out[j]
	})
	return out
}

// CompareGolden compares the replay at version with the replay at the version before it, or, when it is the first,
// with the scores the cases were recorded with (recorded: case id to metric to score). The pairs are the same
// inputs answered twice, so the difference is the agent's: it regressed when the mean over the shared pairs fell by
// minDrop/2 or more, improved when it rose by as much. Fewer than three shared pairs say nothing.
func CompareGolden(scores []GoldenScore, recorded map[string]map[string]float64, version string, minDrop float64) *GoldenComparison {
	var cur []GoldenScore
	for _, s := range scores {
		if s.Version == version {
			cur = append(cur, s)
		}
	}
	if len(cur) == 0 {
		return nil
	}
	cmp := &GoldenComparison{Version: version, Against: RecordedVersion, Verdict: GoldenNoBaseline}
	before := map[caseMetric]float64{}
	versions := GoldenVersions(scores)
	for i, v := range versions {
		if v == version && i > 0 {
			cmp.Against = versions[i-1]
			var prev []GoldenScore
			for _, s := range scores {
				if s.Version == cmp.Against {
					prev = append(prev, s)
				}
			}
			for k, s := range latestByCase(prev) {
				before[k] = s.Score
			}
		}
	}
	if cmp.Against == RecordedVersion {
		for id, ms := range recorded {
			for m, s := range ms {
				before[caseMetric{id, m}] = s
			}
		}
	}
	var sumB, sumA float64
	for k, s := range latestByCase(cur) {
		b, ok := before[k]
		if !ok {
			continue
		}
		cmp.Shared++
		sumB += b
		sumA += s.Score
		if b-s.Score >= minDrop {
			cmp.Regressed = append(cmp.Regressed, GoldenDelta{CaseID: k.c, Metric: k.m, Before: b, After: s.Score})
		}
	}
	sort.Slice(cmp.Regressed, func(i, j int) bool {
		a, b := cmp.Regressed[i], cmp.Regressed[j]
		if da, db := a.Before-a.After, b.Before-b.After; da != db {
			return da > db
		}
		return a.CaseID+a.Metric < b.CaseID+b.Metric
	})
	if cmp.Shared == 0 {
		return cmp
	}
	cmp.Before, cmp.After = sumB/float64(cmp.Shared), sumA/float64(cmp.Shared)
	if cmp.Shared < goldenMinShared {
		return cmp
	}
	switch d := cmp.After - cmp.Before; {
	case d <= -minDrop/2+improvementEpsilon:
		cmp.Verdict = GoldenRegressed
	case d >= minDrop/2-improvementEpsilon:
		cmp.Verdict = GoldenImproved
	default:
		cmp.Verdict = GoldenOK
	}
	return cmp
}

// Gated reports whether a judge has moved too far from its anchors to drive findings: enough anchors, a drift over
// maxDrift, measured on the judges in force now (judges) and no longer ago than maxAge. A drift that no pass
// refreshes ages out, so a metric is never gated on a measurement nothing can correct.
func (d Drift) Gated(maxDrift float64, judges string, now time.Time, maxAge time.Duration) bool {
	return maxDrift > 0 && maxDrift < 1 && d.N >= DriftMinAnchors && d.MeanAbsDiff > maxDrift &&
		d.Judges == judges && now.Sub(d.At) <= maxAge
}

// GoldenSetID names the golden set of one (tenant, kind) where an eval set id is expected. The pair is encoded: a
// tenant key holds a slash and a kind can be any span name, and the id travels in a URL path.
func GoldenSetID(tenant, kind string) string {
	return "golden:" + base64.RawURLEncoding.EncodeToString([]byte(tenant+"\x00"+kind))
}

// ParseGoldenSetID reads GoldenSetID back.
func ParseGoldenSetID(id string) (tenant, kind string, ok bool) {
	rest, found := strings.CutPrefix(id, "golden:")
	if !found {
		return "", "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return "", "", false
	}
	tenant, kind, ok = strings.Cut(string(b), "\x00")
	return tenant, kind, ok && kind != ""
}
