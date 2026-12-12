package online

import (
	"math"
	"time"
)

// Corrections record what an agent (or a person) changed in answer to a finding, and ego's verdict on whether the
// scores recovered (docs/rsi.md, section 3).

// Correction states.
const (
	CorrectionPending  = "pending"
	CorrectionVerified = "verified"
	CorrectionFailed   = "failed"
	// CorrectionInconclusive: the window ended without scores the "before" can be compared with, because the judges
	// changed meanwhile. It says nothing about the change, so the finding reopens without a failed attempt.
	CorrectionInconclusive = "inconclusive"
)

// verifyZ is how many standard errors the gain must exceed (one-sided, about 95%): a mean that moved by less than
// its own noise is not a recovery.
const verifyZ = 1.64

// Limits on a registered correction.
const (
	MaxWhatChars = 2000
	MaxByChars   = 200
	MaxVersion   = 200
	// MaxKindChars and MaxTenantChars bound the free-text identifiers of a correction.
	MaxKindChars   = 200
	MaxTenantChars = 200
	// MaxPendingPerSeries is how many unverified corrections one (tenant, kind) may hold. Verified and failed ones
	// do not count, so a caller that keeps correcting is slowed by verification, not stopped for good.
	MaxPendingPerSeries = 20
)

// VWindow is one side of a verification: the mean score and the number of sessions.
type VWindow struct {
	Mean float64 `json:"mean"`
	N    int     `json:"n"`
	// Var is the sample variance of the scores (0 with fewer than two, and on a correction recorded before it was
	// kept).
	Var float64 `json:"var,omitempty"`
}

// Verification is the numbers behind a correction's verdict. Before is fixed when the correction is registered;
// After is refreshed on every detector tick until the verdict.
type Verification struct {
	Before VWindow `json:"before"`
	After  VWindow `json:"after"`
	// WindowEnd is when a correction that has not shown enough sessions counts as failed.
	WindowEnd time.Time `json:"window_end"`
	// Reason says in a few words why the verdict is what it is.
	Reason string `json:"reason,omitempty"`
	// Z is the gain in standard errors, once both sides have scores.
	Z float64 `json:"z,omitempty"`
	// Golden is the replay of the golden set at the correction's version against the one before it, when there is one.
	Golden *GoldenComparison `json:"golden,omitempty"`
}

// CorrectionData is the JSON in online_corrections.data.
type CorrectionData struct {
	What string `json:"what"`
	By   string `json:"by,omitempty"`
	// ChangeID is the caller's own id of the change, when it gave one.
	ChangeID string `json:"change_id,omitempty"`
	// Judge is Profile.JudgeOf of the scores the "before" was read from; only scores of the same judge count after.
	Judge        string       `json:"judge,omitempty"`
	Verification Verification `json:"verification"`
}

// Correction is one registered change. The wire shape is the MCP tools' snake_case.
type Correction struct {
	ID         string     `json:"correction_id"`
	FindingID  string     `json:"finding_id,omitempty"`
	Tenant     string     `json:"tenant"`
	Kind       string     `json:"kind"`
	Metric     string     `json:"metric,omitempty"`
	Version    string     `json:"version,omitempty"`
	State      string     `json:"state"`
	CreatedAt  time.Time  `json:"created_at"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	CorrectionData
}

// Note is the correction as a finding's history keeps it.
func (c *Correction) Note() CorrectionNote {
	v := c.Verification
	return CorrectionNote{CorrectionID: c.ID, What: c.What, Version: c.Version, By: c.By, State: c.State, At: c.CreatedAt, Verification: &v}
}

// improvementEpsilon absorbs float error in "improved by at least minDrop / 2".
const improvementEpsilon = 1e-9

// MeanOf is the mean score of samples and their count.
func MeanOf(samples []Sample) VWindow {
	if len(samples) == 0 {
		return VWindow{}
	}
	m, v := meanVar(samples)
	return VWindow{Mean: m, N: len(samples), Var: v}
}

// SameJudge keeps the samples scored by the judges named (every sample when judge is ""), and reports whether any
// were left out: scores of other judges exist.
func SameJudge(samples []Sample, judge string) (kept []Sample, others bool) {
	if judge == "" {
		return samples, false
	}
	for _, s := range samples {
		if s.Judge == judge {
			kept = append(kept, s)
		} else {
			others = true
		}
	}
	return kept, others
}

// VerifyInput is one pending correction at one tick.
type VerifyInput struct {
	Before VWindow
	// After are the scores since the correction (at its version, when it names one).
	After []Sample
	// AlertResolved is true when the alert the finding came from has resolved.
	AlertResolved bool
	// JudgeChanged is true when sessions were scored after the correction by other judges than the "before" ones.
	JudgeChanged bool
	// Gated is true while the metric's judge is gated (people disagree with it, or it drifted from its anchors): its
	// scores decide nothing then.
	Gated bool
	// Golden is the golden set replayed at the correction's version, nil when it was not replayed.
	Golden       *GoldenComparison
	Created, Now time.Time
}

// Verify decides a pending correction. With at least det.MinSamples sessions after it: verified when the mean
// improved by det.MinDrop/2 or the alert resolved, failed otherwise. With fewer it stays pending until
// f.VerifyWithin has elapsed, then fails. "Improved" is a gain of det.MinDrop/2 that is also more than verifyZ standard
// errors: a low window read again comes out higher by chance alone, and that is not a recovery. A golden set that
// regressed at the correction's version fails it whatever the live mean did; a window that ended with the judges
// changed is inconclusive. A correction with no baseline (nothing scored before it) is compared with
// f.MinScore instead, the only bar left.
func Verify(in VerifyInput, det Detector, f Findings) (state string, v Verification) {
	after := MeanOf(in.After)
	v = Verification{Before: in.Before, After: after, WindowEnd: in.Created.Add(f.VerifyWithin.D()), Golden: in.Golden}
	// improved: the gain is there and clear of the noise. gained: it is there, and more sessions may yet clear it.
	var improved, gained bool
	if in.Before.N == 0 {
		improved = after.N > 0 && after.Mean >= f.MinScore
	} else {
		gain := after.Mean - in.Before.Mean
		se := math.Max(math.Sqrt(in.Before.Var/float64(in.Before.N)+after.Var/float64(max(after.N, 1))), 0.01)
		if after.N > 0 {
			v.Z = gain / se
		}
		gained = after.N > 0 && gain >= det.MinDrop/2-improvementEpsilon
		improved = gained && v.Z >= verifyZ
	}
	switch {
	case in.Golden != nil && in.Golden.Verdict == GoldenRegressed:
		// The same inputs answered worse at the new version: whatever the live mean did, the change is not a fix.
		v.Reason = "the golden set regressed"
		return CorrectionFailed, v
	case in.Gated && in.Now.Before(v.WindowEnd):
		v.Reason = "the metric's judge is gated, so its scores are not counted"
		return CorrectionPending, v
	case in.Gated:
		v.Reason = "the metric's judge stayed gated for the whole window"
		return CorrectionInconclusive, v
	case after.N >= det.MinSamples && (improved || in.AlertResolved):
		v.Reason = "the mean improved"
		if !improved {
			v.Reason = "the alert resolved"
		}
		return CorrectionVerified, v
	case after.N >= det.MinSamples && gained && in.Now.Before(v.WindowEnd):
		// A gain that the sessions so far do not yet tell from noise gets the rest of the window to show itself.
		v.Reason = "the mean is higher, not yet clearly: waiting for more sessions"
		return CorrectionPending, v
	case after.N >= det.MinSamples:
		v.Reason = "the mean did not improve enough"
		return CorrectionFailed, v
	case !in.Now.Before(v.WindowEnd) && in.JudgeChanged:
		v.Reason = "the judges changed during the window, so the scores before and after are not comparable"
		return CorrectionInconclusive, v
	case !in.Now.Before(v.WindowEnd):
		v.Reason = "too few sessions were scored before the window ended"
		return CorrectionFailed, v
	}
	return CorrectionPending, v
}
