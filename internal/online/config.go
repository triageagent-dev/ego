// Package online is the continuous evaluation loop: it samples completed
// sessions, budgets judge spend, detects score regressions and formats
// notifications. Unlike a one-off run over
// uploaded traces, it works on live sessions. The package holds the decisions only; internal/api wires it to
// the session store, the evaluators and SQLite. See docs/online-evaluation.md.
package online

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/triageagent-dev/ego/internal/decision"
	"github.com/triageagent-dev/ego/internal/redact"
)

// Evaluator is one evaluator of a profile, in the POST /api/evaluate
// evaluator shape so every metric family works unchanged.
type Evaluator struct {
	Type                string          `json:"type,omitempty"`
	Name                string          `json:"name"`
	JudgeModel          string          `json:"judgeModel,omitempty"`
	Threshold           *float64        `json:"threshold,omitempty"`
	TrajectoryMatchType string          `json:"trajectoryMatchType,omitempty"`
	Rubrics             []string        `json:"rubrics,omitempty"`
	Questions           json.RawMessage `json:"questions,omitempty"`
	// NumSamples is the judge samples per invocation; 0 means 1 here.
	NumSamples int `json:"numSamples,omitempty"`
	// MaxToolOutputChars and MaxToolOutputsTotal are how many bytes of one tool result, and of all a turn's results,
	// hallucinations_v1 shows its judge; 0 keeps the defaults (6000 and 24000).
	MaxToolOutputChars  int `json:"maxToolOutputChars,omitempty"`
	MaxToolOutputsTotal int `json:"maxToolOutputsTotal,omitempty"`
}

// Profile maps sessions of one call kind (optionally narrowed to a service
// or tenant) to the evaluators that score them. Kind is a name or a glob such as "*-spot"; a profile naming the kind
// exactly beats a glob.
type Profile struct {
	Kind    string `json:"kind"`
	Service string `json:"service,omitempty"`
	Tenant  string `json:"tenant,omitempty"`
	// MaxInvocations scores only the last N invocations (default 3).
	MaxInvocations int `json:"maxInvocations,omitempty"`
	// PerHour is how many sessions of each (tenant, kind) this profile scores per hour; 0 takes sampling.perKindPerHour.
	PerHour float64 `json:"perHour,omitempty"`
	// PerDay caps how many sessions of each (tenant, kind) this profile scores in a UTC day, the sessions boosted for
	// an error, an outlier or a change included; 0 sets no cap.
	PerDay     int         `json:"perDay,omitempty"`
	Evaluators []Evaluator `json:"evaluators"`
}

// Jobs is the part of the configuration a person edits at runtime: which kinds are scored, with what, and how
// often. Budgets, the detector, findings and sinks stay in the file.
type Jobs struct {
	PerKindPerHour float64   `json:"perKindPerHour"`
	Profiles       []Profile `json:"profiles"`
}

// Jobs returns the editable part of the configuration.
func (c *Config) Jobs() Jobs {
	return Jobs{PerKindPerHour: c.Sampling.PerKindPerHour, Profiles: append([]Profile{}, c.Profiles...)}
}

// WithJobs returns a copy of the configuration with its jobs replaced, filled and checked like a file config.
func (c *Config) WithJobs(j Jobs) (*Config, error) {
	n := *c
	n.Sampling.PerKindPerHour = j.PerKindPerHour
	n.Profiles = make([]Profile, len(j.Profiles))
	for i, p := range j.Profiles {
		p.Evaluators = append([]Evaluator(nil), p.Evaluators...)
		n.Profiles[i] = p
	}
	n.fillDefaults()
	if err := n.validate(); err != nil {
		return nil, err
	}
	return &n, nil
}

// Key names the profile in counters and cost estimates.
func (p Profile) Key() string {
	k := p.Kind
	if p.Service != "" {
		k += "@" + p.Service
	}
	if p.Tenant != "" {
		k += "#" + p.Tenant
	}
	return k
}

// ScoringRevision is raised when a release changes what a judge is shown or how its answer becomes a score, so the
// scores before and after are not one series for a verification.
const ScoringRevision = 1

// JudgeOf identifies the judge of one metric of the profile: the evaluator that produces it, as configured, without
// its pass threshold (which changes no score), with the turns it is shown and the scoring revision. Two scores of a
// metric with different values were not made by the same judge, and a verification does not compare them. Editing
// another evaluator of the profile leaves it alone. A metric no evaluator names (a custom question's own key) takes
// the evaluator whose questions made it.
func (p Profile) JudgeOf(metric string) string {
	var ev *Evaluator
	for i := range p.Evaluators {
		if p.Evaluators[i].Name == metric {
			ev = &p.Evaluators[i]
		}
	}
	if ev == nil {
		for i := range p.Evaluators {
			if p.Evaluators[i].Name == decision.CustomMetricName {
				ev = &p.Evaluators[i]
			}
		}
	}
	if ev == nil {
		return ""
	}
	e := *ev
	e.Threshold = nil
	b, _ := json.Marshal(struct {
		R int       `json:"r"`
		M int       `json:"m"`
		E Evaluator `json:"e"`
	}{ScoringRevision, p.MaxInvocations, e})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

// Judges identifies every judge of the profile, for telling that one of them changed.
func (p Profile) Judges() string {
	var parts []string
	for _, e := range p.Evaluators {
		parts = append(parts, e.Name+"="+p.JudgeOf(e.Name))
	}
	return strings.Join(parts, ",")
}

// Budget caps judge spend per UTC day. Zero disables that family.
type Budget struct {
	JudgeTokensPerDay int64 `json:"judgeTokensPerDay"`
	JevCallsPerDay    int64 `json:"jevCallsPerDay"`
	// SenderShare is the most of each daily cap the sessions of one sender may use, 0 to 1. 0 (the default) is
	// automatic: all of it while one sender has sent in the last week, half once several have, so no sender can
	// starve the others. 1 turns the share off.
	SenderShare float64 `json:"senderShare,omitempty"`
}

// Sampling sets the per-(tenant, kind) rates and the dedup window.
type Sampling struct {
	PerKindPerHour      float64  `json:"perKindPerHour"`
	BoostPerKindPerHour float64  `json:"boostPerKindPerHour"`
	AfterChangeSessions int      `json:"afterChangeSessions"`
	DedupWindow         Duration `json:"dedupWindow"`
	// Trivial keeps greetings and the like out of the sample; see Features.NotWorthJudging.
	Trivial Trivial `json:"trivial"`
	// MaxPairsPerSender bounds the (tenant, kind) pairs one sender keeps in the sampler, each with its own hourly
	// allowance; 0 is the default, 1024. A session of a new pair past it is skipped as too_many_pairs, with a warning.
	MaxPairsPerSender int `json:"maxPairsPerSender,omitempty"`
}

// Trivial is the "not worth judging" rule: a session with no tool calls whose first user message is at most
// MaxUserChars and whose last reply is at most MaxReplyChars is not sampled. Zero values take the defaults (40 and
// 100); Disabled turns the rule off.
type Trivial struct {
	Disabled      bool `json:"disabled,omitempty"`
	MaxUserChars  int  `json:"maxUserChars,omitempty"`
	MaxReplyChars int  `json:"maxReplyChars,omitempty"`
}

// Detector sets the regression test.
type Detector struct {
	Window     Duration `json:"window"`
	Baseline   Duration `json:"baseline"`
	MinSamples int      `json:"minSamples"`
	MinDrop    float64  `json:"minDrop"`
	Every      Duration `json:"every"`
	// MaxWindow is how far back the current side may reach when Window holds fewer than MinSamples scores: a series
	// scored a few times a day is then tested on its newest MinSamples scores instead of never. Default: half the
	// baseline.
	MaxWindow Duration `json:"maxWindow,omitempty"`
}

// Findings configures the findings pass and the verification of corrections (docs/rsi.md, sections 2 and 3).
// MinAgreement and RecalibrateEvery belong to the label gate and anchor re-scoring; they are parsed and checked
// now so a config written for the later phase loads, and used there.
type Findings struct {
	// Enabled false writes no findings; corrections can still be registered and verified.
	Enabled bool `json:"enabled"`
	// RequireApproval keeps a finding's suggested correction from every caller but an admin who is a person (not an
	// admin's API token in an agent's hands) until a person has approved that text. The suggestion is written by a judge model from sessions the agent's users influence, and an
	// agent that applies it rewrites itself; this is the human between the two. On unless the config turns it off.
	RequireApproval bool `json:"requireApproval"`
	// Every is the sweep interval over series that have always been bad.
	Every Duration `json:"every"`
	// Window is the span of scores a finding is written from (and the time a series must stay healthy to go stale).
	Window Duration `json:"window"`
	// MinSessions is how many sessions a series needs in the window before the sweep may judge it.
	MinSessions int `json:"minSessions"`
	// MinScore is the mean below which a series with enough sessions gets a finding.
	MinScore float64 `json:"minScore"`
	// MaxSessions is how many of the lowest-scoring sessions a finding quotes.
	MaxSessions int `json:"maxSessions"`
	// VerifyWithin is how long a correction may stay pending before it counts as failed.
	VerifyWithin     Duration `json:"verifyWithin"`
	MinAgreement     float64  `json:"minAgreement"`
	RecalibrateEvery Duration `json:"recalibrateEvery"`
	// MaxWindow is how far back a finding may reach when Window holds fewer than MinSessions sessions: a quiet series
	// is then judged on its newest MinSessions sessions. Default 7 days, never under Window.
	MaxWindow Duration `json:"maxWindow,omitempty"`
	// MaxDrift gates a metric out of findings when its judge, re-scored on the golden cases and labelled sessions,
	// has moved this far (mean absolute difference) from what people said, over at least DriftMinAnchors of them.
	// Default 0.25; 1 turns the gate off.
	MaxDrift float64 `json:"maxDrift,omitempty"`
}

// Golden configures the golden set: the sessions people checked, kept whole as cases (docs/golden.md).
type Golden struct {
	// Enabled false keeps no cases and scores no replays.
	Enabled bool `json:"enabled"`
	// MaxCases is how many cases one (tenant, kind) keeps; the oldest go first. Default 200.
	MaxCases int `json:"maxCases,omitempty"`
}

// Sink is one notification target.
type Sink struct {
	// Type is "discord", "webhook" (the AlertPayload body) or "event" (a
	// generic event body, see EventOf).
	Type string `json:"type"`
	URL  string `json:"url,omitempty"`
	// URLFile is a file holding the URL, so a secret URL (Discord's carries its token) stays out of the ConfigMap;
	// the chart mounts it from a Secret. It is read on every send.
	URLFile string `json:"urlFile,omitempty"`
	// URLEnv is no longer read (secrets come from files); a config that sets it is refused.
	URLEnv string `json:"urlEnv,omitempty"`
	// BearerTokenFile is read on every send (a projected token rotates).
	BearerTokenFile string `json:"bearerTokenFile,omitempty"`
	// Digest sends the daily digest to this sink (discord only).
	Digest bool `json:"digest,omitempty"`
}

// ResolvedURL is URL, or the content of URLFile ("" when it cannot be read).
func (s Sink) ResolvedURL() string {
	if s.URL != "" {
		return s.URL
	}
	if s.URLFile != "" {
		b, err := os.ReadFile(s.URLFile)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	return ""
}

// Config is the --online-config file.
type Config struct {
	Budget   Budget    `json:"budget"`
	Sampling Sampling  `json:"sampling"`
	Profiles []Profile `json:"profiles"`
	Detector Detector  `json:"detector"`
	Findings Findings  `json:"findings"`
	Golden   Golden    `json:"golden"`
	Sinks    []Sink    `json:"sinks"`
	// Redact masks credentials and email addresses in trace text before it goes to a judge, the decision service or
	// Vertex's managed evaluation. On unless the config turns it off.
	Redact redact.Config `json:"redact"`
	// PublicURL prefixes session links in notifications.
	PublicURL string `json:"publicUrl,omitempty"`
	// DigestHourUTC is the hour of the daily digest (default 8; -1 = off).
	DigestHourUTC *int `json:"digestHourUTC,omitempty"`
}

// Duration is a time.Duration written as a Go duration string in JSON.
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"6h\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// unmeteredMetrics run on Vertex's managed service, whose cost the budget
// cannot see, so profiles may not use them.
var unmeteredMetrics = map[string]bool{
	"safety_v1":                        true,
	"multi_turn_task_success_v1":       true,
	"multi_turn_trajectory_quality_v1": true,
	"multi_turn_tool_use_quality_v1":   true,
}

// referenceMetrics need a golden eval set, which production traffic has not.
var referenceMetrics = map[string]bool{
	"final_response_match_v2": true,
	"response_match_score":    true,
	"jev_matches_reference":   true,
}

// Load reads and validates a config file, filling defaults.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse validates a config document, filling defaults.
func Parse(b []byte) (*Config, error) {
	// The findings pass is on unless the config turns it off, and a bool cannot tell "absent" from "false" after
	// decoding.
	c := Config{Findings: Findings{Enabled: true, RequireApproval: true}, Golden: Golden{Enabled: true}, Redact: redact.Defaults()}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parsing online config: %w", err)
	}
	c.fillDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) fillDefaults() {
	if c.Sampling.PerKindPerHour == 0 {
		c.Sampling.PerKindPerHour = 6
	}
	if c.Sampling.BoostPerKindPerHour == 0 {
		c.Sampling.BoostPerKindPerHour = 6
	}
	if c.Sampling.AfterChangeSessions == 0 {
		c.Sampling.AfterChangeSessions = 20
	}
	if c.Sampling.Trivial.MaxUserChars == 0 {
		c.Sampling.Trivial.MaxUserChars = 40
	}
	if c.Sampling.Trivial.MaxReplyChars == 0 {
		c.Sampling.Trivial.MaxReplyChars = 100
	}
	if c.Sampling.DedupWindow == 0 {
		c.Sampling.DedupWindow = Duration(6 * time.Hour)
	}
	if c.Detector.Window == 0 {
		c.Detector.Window = Duration(6 * time.Hour)
	}
	if c.Detector.Baseline == 0 {
		c.Detector.Baseline = Duration(7 * 24 * time.Hour)
	}
	if c.Detector.MinSamples == 0 {
		c.Detector.MinSamples = 12
	}
	if c.Detector.MinDrop == 0 {
		c.Detector.MinDrop = 0.1
	}
	if c.Detector.Every == 0 {
		c.Detector.Every = Duration(10 * time.Minute)
	}
	if c.Detector.MaxWindow == 0 {
		c.Detector.MaxWindow = c.Detector.Baseline / 2
	}
	if c.Detector.MaxWindow < c.Detector.Window {
		c.Detector.MaxWindow = c.Detector.Window
	}
	f := &c.Findings
	if f.Every == 0 {
		f.Every = Duration(6 * time.Hour)
	}
	if f.Window == 0 {
		f.Window = Duration(24 * time.Hour)
	}
	if f.MinSessions == 0 {
		f.MinSessions = 8
	}
	if f.MinScore == 0 {
		f.MinScore = 0.7
	}
	if f.MaxSessions == 0 {
		f.MaxSessions = 8
	}
	if f.VerifyWithin == 0 {
		f.VerifyWithin = Duration(48 * time.Hour)
	}
	if f.MinAgreement == 0 {
		f.MinAgreement = 0.7
	}
	if f.RecalibrateEvery == 0 {
		f.RecalibrateEvery = Duration(24 * time.Hour)
	}
	if f.MaxWindow == 0 {
		f.MaxWindow = Duration(7 * 24 * time.Hour)
	}
	if f.MaxWindow < f.Window {
		f.MaxWindow = f.Window
	}
	if f.MaxDrift == 0 {
		f.MaxDrift = 0.25
	}
	if c.Golden.MaxCases == 0 {
		c.Golden.MaxCases = 200
	}
	if c.DigestHourUTC == nil {
		h := 8
		c.DigestHourUTC = &h
	}
	for i := range c.Profiles {
		p := &c.Profiles[i]
		if p.MaxInvocations == 0 {
			p.MaxInvocations = 3
		}
		for j := range p.Evaluators {
			if p.Evaluators[j].NumSamples == 0 {
				p.Evaluators[j].NumSamples = 1
			}
		}
	}
}

func (c *Config) validate() error {
	if c.Budget.SenderShare < 0 || c.Budget.SenderShare > 1 {
		return fmt.Errorf("budget.senderShare must be between 0 and 1, got %v", c.Budget.SenderShare)
	}
	if c.Budget.JudgeTokensPerDay < 0 || c.Budget.JevCallsPerDay < 0 {
		return fmt.Errorf("online config: budget caps must not be negative")
	}
	if c.Sampling.Trivial.MaxUserChars < 0 || c.Sampling.Trivial.MaxReplyChars < 0 {
		return fmt.Errorf("online config: sampling.trivial limits must not be negative")
	}
	if c.Detector.Window >= c.Detector.Baseline {
		return fmt.Errorf("online config: detector.window (%s) must be shorter than detector.baseline (%s)",
			c.Detector.Window.D(), c.Detector.Baseline.D())
	}
	if c.Detector.MaxWindow >= c.Detector.Baseline {
		return fmt.Errorf("online config: detector.maxWindow (%s) must be shorter than detector.baseline (%s)",
			c.Detector.MaxWindow.D(), c.Detector.Baseline.D())
	}
	if c.Golden.MaxCases < 0 || c.Golden.MaxCases > 5000 {
		return fmt.Errorf("online config: golden.maxCases must be 1..5000")
	}
	if c.Detector.MinSamples < 3 {
		return fmt.Errorf("online config: detector.minSamples must be at least 3")
	}
	if err := c.Findings.validate(); err != nil {
		return err
	}
	if _, err := redact.New(c.Redact); err != nil {
		return fmt.Errorf("online config: redact: %w", err)
	}
	if len(c.Profiles) > maxProfiles {
		return fmt.Errorf("online config: %d profiles, at most %d", len(c.Profiles), maxProfiles)
	}
	seen := map[string]bool{}
	for _, p := range c.Profiles {
		if p.Kind == "" {
			return fmt.Errorf("online config: every profile needs a kind")
		}
		if _, err := path.Match(p.Kind, ""); err != nil {
			return fmt.Errorf("online config: profile kind %q is not a valid pattern", p.Kind)
		}
		if p.PerHour < 0 || p.PerDay < 0 || p.MaxInvocations < 0 {
			return fmt.Errorf("online config: profile %q: perHour and maxInvocations must not be negative", p.Key())
		}
		if seen[p.Key()] {
			return fmt.Errorf("online config: duplicate profile %q", p.Key())
		}
		seen[p.Key()] = true
		if len(p.Evaluators) == 0 {
			return fmt.Errorf("online config: profile %q has no evaluators", p.Key())
		}
		if len(p.Evaluators) > maxEvaluatorsPerProfile {
			return fmt.Errorf("online config: profile %q has %d evaluators, at most %d", p.Key(), len(p.Evaluators), maxEvaluatorsPerProfile)
		}
		if p.UsesJev() && c.Budget.JevCallsPerDay == 0 {
			return fmt.Errorf("online config: profile %q uses jev_* evaluators but budget.jevCallsPerDay is 0", p.Key())
		}
		if p.UsesJudge() && c.Budget.JudgeTokensPerDay == 0 {
			return fmt.Errorf("online config: profile %q uses Gemini judges but budget.judgeTokensPerDay is 0", p.Key())
		}
		for _, e := range p.Evaluators {
			if !knownEvaluator(e.Name) && !unmeteredMetrics[e.Name] && !referenceMetrics[e.Name] {
				return fmt.Errorf("online config: profile %q: %q is not an evaluator online evaluation runs (hallucinations_v1, rubric_based_final_response_quality_v1, rubric_based_tool_use_quality_v1, or a jev_* metric)", p.Key(), e.Name)
			}
			if unmeteredMetrics[e.Name] {
				return fmt.Errorf("online config: profile %q: %s runs on Vertex's managed service, which the budget cannot meter", p.Key(), e.Name)
			}
			if referenceMetrics[e.Name] {
				return fmt.Errorf("online config: profile %q: %s needs a golden eval set, which live traffic has not", p.Key(), e.Name)
			}
			if e.JudgeModel != "" && !judgeModelName.MatchString(e.JudgeModel) {
				return fmt.Errorf("online config: profile %q: %s judgeModel %q is not a model name", p.Key(), e.Name, e.JudgeModel)
			}
			if len(e.Rubrics) > maxRubricsPerEvaluator {
				return fmt.Errorf("online config: profile %q: %s has %d rubrics, at most %d", p.Key(), e.Name, len(e.Rubrics), maxRubricsPerEvaluator)
			}
			if strings.HasPrefix(e.Name, "rubric_based_") && !hasText(e.Rubrics) {
				return fmt.Errorf("online config: profile %q: %s needs rubrics", p.Key(), e.Name)
			}
			if e.Name == decision.CustomMetricName && len(e.Questions) == 0 {
				return fmt.Errorf("online config: profile %q: %s needs questions", p.Key(), e.Name)
			}
			if e.MaxToolOutputChars < 0 || e.MaxToolOutputChars > 100000 || e.MaxToolOutputsTotal < 0 || e.MaxToolOutputsTotal > 400000 {
				return fmt.Errorf("online config: profile %q: %s maxToolOutputChars must be 0..100000 and maxToolOutputsTotal 0..400000", p.Key(), e.Name)
			}
			if e.NumSamples < 1 || e.NumSamples > 5 {
				return fmt.Errorf("online config: profile %q: %s numSamples must be 1..5", p.Key(), e.Name)
			}
		}
	}
	for _, s := range c.Sinks {
		switch s.Type {
		case "discord", "webhook", "event":
		default:
			return fmt.Errorf("online config: sink type %q is not discord, webhook or event", s.Type)
		}
		if s.URLEnv != "" {
			return fmt.Errorf("online config: %s sink: urlEnv is no longer read, secrets come from files: use urlFile", s.Type)
		}
		if s.URL == "" && s.URLFile == "" {
			return fmt.Errorf("online config: %s sink needs url or urlFile", s.Type)
		}
	}
	return nil
}

func (f Findings) validate() error {
	for name, d := range map[string]Duration{"every": f.Every, "window": f.Window, "verifyWithin": f.VerifyWithin, "recalibrateEvery": f.RecalibrateEvery} {
		if d <= 0 {
			return fmt.Errorf("online config: findings.%s must be positive", name)
		}
	}
	if f.MinSessions < 1 {
		return fmt.Errorf("online config: findings.minSessions must be at least 1")
	}
	if f.MaxSessions < 1 || f.MaxSessions > 20 {
		return fmt.Errorf("online config: findings.maxSessions must be 1..20")
	}
	if f.MinScore <= 0 || f.MinScore > 1 {
		return fmt.Errorf("online config: findings.minScore must be in (0, 1]")
	}
	if f.MaxDrift < 0 || f.MaxDrift > 1 {
		return fmt.Errorf("online config: findings.maxDrift must be in (0, 1]")
	}
	if f.MinAgreement <= 0 || f.MinAgreement > 1 {
		return fmt.Errorf("online config: findings.minAgreement must be in (0, 1]")
	}
	return nil
}

// Match returns the most specific profile for a session's kind, service and
// tenant: a profile naming service or tenant beats one naming only the kind.
func (c *Config) Match(kind, service, tenant string) (Profile, bool) {
	best, bestScore := Profile{}, -1
	for _, p := range c.Profiles {
		if ok, _ := path.Match(p.Kind, kind); !ok {
			continue
		}
		if p.Service != "" && p.Service != service {
			continue
		}
		if p.Tenant != "" && p.Tenant != tenant {
			continue
		}
		score := 0
		if p.Kind == kind {
			score += 4
		}
		if p.Service != "" {
			score++
		}
		if p.Tenant != "" {
			score++
		}
		if score > bestScore {
			best, bestScore = p, score
		}
	}
	return best, bestScore >= 0
}

// UsesJev reports whether a profile has a jev_* evaluator.
func (p Profile) UsesJev() bool {
	for _, e := range p.Evaluators {
		if strings.HasPrefix(e.Name, "jev_") {
			return true
		}
	}
	return false
}

// What one configuration may ask for. The judge model name is the pattern the interactive path accepts; the counts
// are far above any real use and keep a mistaken or hostile configuration from making every session cost without end.
const (
	maxProfiles             = 100
	maxEvaluatorsPerProfile = 20
	maxRubricsPerEvaluator  = 50
)

var judgeModelName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// judgeEvaluators are the Gemini judges that need no golden set, so live traffic can use them.
var judgeEvaluators = map[string]bool{
	"hallucinations_v1":                      true,
	"rubric_based_final_response_quality_v1": true,
	"rubric_based_tool_use_quality_v1":       true,
}

// knownEvaluator reports whether name is a judge or a jev_* decision that online evaluation can run: a typo in a
// profile is refused when the profile is saved, not when a session first reaches it.
func knownEvaluator(name string) bool {
	if judgeEvaluators[name] || name == decision.CustomMetricName {
		return true
	}
	m, ok := decision.Builtin(name)
	return ok && !m.NeedsReference
}

// hasText reports whether any of list is more than white space.
func hasText(list []string) bool {
	for _, s := range list {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

// UsesJudge reports whether a profile has a Gemini judge evaluator.
// JudgeCalls is how many judge prompts scoring one invocation sends: one per sample of each judge evaluator.
func (p Profile) JudgeCalls() int64 {
	var n int64
	for _, e := range p.Evaluators {
		if judgeEvaluators[e.Name] {
			n += int64(max(e.NumSamples, 1))
		}
	}
	return n
}

func (p Profile) UsesJudge() bool {
	for _, e := range p.Evaluators {
		if judgeEvaluators[e.Name] {
			return true
		}
	}
	return false
}
