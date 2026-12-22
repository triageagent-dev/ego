package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/triageagent-dev/ego/internal/mcptools"
)

// REST twins of get_findings, list_corrections and register_correction. They answer in the tools' own shape (the
// types of internal/online), so the stdio client decodes them straight into it.

// maxCorrectionBody bounds a POST: what is at most 2000 characters, the rest are short labels.
const maxCorrectionBody = 64 << 10

// onlineFindingsHandler implements GET /api/online/findings?state=&kind=&tenant=&since=. An empty state lists
// every state; since is an RFC 3339 time or a duration such as 24h.
func onlineFindingsHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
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
		out, err := e.Findings(narrowedInfo(r), isPerson(r.Context()), q.Get("kind"), q.Get("state"), since)
		if err != nil {
			writeStatusError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
	}
}

// onlineFindingsSweepHandler implements POST /api/online/findings/sweep: the REST twin of run_findings.
func onlineFindingsSweepHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		out, err := e.SweepNow(r.Context(), roleInfoOrOpen(r.Context()))
		if err != nil {
			writeStatusError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
	}
}

// onlineFindingHandler implements GET /api/online/findings/{id}.
func onlineFindingHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		out, err := e.Finding(roleInfoOrOpen(r.Context()), isPerson(r.Context()), r.PathValue("id"))
		if err != nil {
			writeStatusError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
	}
}

// onlineFindingReviewHandler implements POST /api/online/findings/{id}/review {"decision":"approved"|"rejected"}.
func onlineFindingReviewHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Decision string `json:"decision"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCorrectionBody)).Decode(&in); err != nil {
			writeEvaluateError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		out, err := e.ReviewFinding(roleInfoOrOpen(r.Context()), callerName(r.Context()), isPerson(r.Context()), r.PathValue("id"), in.Decision)
		if err != nil {
			writeStatusError(w, err)
			return
		}
		auditLog(r.Context(), "finding.review", "findingId", out.ID, "decision", in.Decision)
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
	}
}

// onlineFindingsDismissHandler implements POST /api/online/findings/dismiss {"ids":[...],"reason":"..."}: the REST
// twin of dismiss_findings. Admin only.
func onlineFindingsDismissHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			IDs    []string `json:"ids"`
			Reason string   `json:"reason"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCorrectionBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			writeEvaluateError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
			return
		}
		out, err := e.DismissFindings(r.Context(), roleInfoOrOpen(r.Context()), callerName(r.Context()), in.IDs, in.Reason)
		for _, f := range out {
			auditLog(r.Context(), "finding.dismiss", "findingId", f.ID)
		}
		if err != nil {
			writeStatusError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
	}
}

// onlineCorrectionsHandler implements GET /api/online/corrections?state=&kind=&tenant= and POST (a write: a
// viewer gets 403, a tenant-limited member may post for its own tenants only).
func onlineCorrectionsHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query()
			out, err := e.Corrections(narrowedInfo(r), q.Get("kind"), q.Get("state"))
			if err != nil {
				writeStatusError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
		case http.MethodPost:
			var in mcptools.CorrectionInput
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCorrectionBody))
			if err := dec.Decode(&in); err != nil {
				var tooBig *http.MaxBytesError
				if errors.As(err, &tooBig) {
					writeEvaluateError(w, http.StatusRequestEntityTooLarge, "request body too large")
				} else if errors.Is(err, io.EOF) {
					writeEvaluateError(w, http.StatusBadRequest, "request body required")
				} else {
					writeEvaluateError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
				}
				return
			}
			out, err := e.RegisterCorrection(roleInfoOrOpen(r.Context()), in)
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

// onlineGoldenHandler implements GET /api/online/golden?tenant=&kind=&limit= (the cases, without their
// conversations; with replay=1 the cases as an agent replays them, offset skips cases and context=1 adds the context documents) and
// POST (a session becomes a case: a write, so a viewer and a sender's token get 403).
func onlineGoldenHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query()
			limit, _ := strconv.Atoi(q.Get("limit"))
			offset, _ := strconv.Atoi(q.Get("offset"))
			var out any
			var err error
			if q.Get("replay") == "1" {
				out, err = e.GoldenReplays(roleInfoOrOpen(r.Context()), q.Get("tenant"), q.Get("kind"), limit, offset, q.Get("context") == "1")
			} else {
				out, err = e.GoldenCases(roleInfoOrOpen(r.Context()), q.Get("tenant"), q.Get("kind"), limit)
			}
			if err != nil {
				writeStatusError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
		case http.MethodPost:
			var in mcptools.GoldenCaseInput
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCorrectionBody)).Decode(&in); err != nil {
				writeEvaluateError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
				return
			}
			out, err := e.AddGoldenCase(roleInfoOrOpen(r.Context()), callerName(r.Context()), in.SessionID, in.Note)
			if err != nil {
				writeStatusError(w, err)
				return
			}
			auditLog(r.Context(), "golden.add", "caseId", out.ID, "session", out.SessionID)
			writeJSON(w, http.StatusCreated, map[string]any{"data": out, "error": nil})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// onlineGoldenCaseHandler implements DELETE /api/online/golden/{id}.
func onlineGoldenCaseHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := r.PathValue("id")
		if err := e.RemoveGoldenCase(roleInfoOrOpen(r.Context()), id); err != nil {
			writeStatusError(w, err)
			return
		}
		auditLog(r.Context(), "golden.remove", "caseId", id)
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]bool{"removed": true}, "error": nil})
	}
}

// onlineGoldenResultsHandler implements GET /api/online/golden/results?kind=&tenant=&version=.
func onlineGoldenResultsHandler(e *OnlineEngine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		out, err := e.GoldenResults(roleInfoOrOpen(r.Context()), q.Get("tenant"), q.Get("kind"), q.Get("version"))
		if err != nil {
			writeStatusError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
	}
}
