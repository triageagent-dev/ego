package mcptools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/triageagent-dev/ego/internal/online"
	"github.com/triageagent-dev/ego/internal/otlp"
	tracepkg "github.com/triageagent-dev/ego/internal/trace"
)

// REST is the Backend of `ego mcp`: a client of a running `serve`'s REST API, acting with the caller's token.
type REST struct {
	baseURL string
	token   string
	client  *http.Client
}

// NewREST returns a client of the server at baseURL. token, when set, is sent as a bearer credential.
func NewREST(baseURL, token string, client *http.Client) *REST {
	return &REST{baseURL: strings.TrimRight(baseURL, "/"), token: token, client: client}
}

type envelope struct {
	Data  json.RawMessage `json:"data"`
	Error *string         `json:"error"`
}

func (b *REST) request(ctx context.Context, method, path string, body, out any) error {
	var reqBody io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.baseURL+path, reqBody)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach ego server at %s: %w (start it with: ego serve)", b.baseURL, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response from %s: %w", path, err)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("server at %s returned 401 Unauthorized - pass --session-token-file (mint one with: ego auth mint-token --name <label>)", b.baseURL)
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("server error %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var env envelope
	if err := json.Unmarshal(respBody, &env); err != nil {
		return fmt.Errorf("decoding response from %s: %w", path, err)
	}
	if env.Error != nil && *env.Error != "" {
		return fmt.Errorf("API error: %s", *env.Error)
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decoding data from %s: %w", path, err)
		}
	}
	return nil
}

func (b *REST) get(ctx context.Context, path string, out any) error {
	return b.request(ctx, http.MethodGet, path, nil, out)
}

func (b *REST) post(ctx context.Context, path string, body, out any) error {
	return b.request(ctx, http.MethodPost, path, body, out)
}

func (b *REST) delete(ctx context.Context, path string, out any) error {
	return b.request(ctx, http.MethodDelete, path, nil, out)
}

func (b *REST) Metrics(ctx context.Context) ([]MetricInfo, error) {
	// The REST DTO is camelCase to match the UI; the tool contract is snake_case.
	var raw []struct {
		Name            string `json:"name"`
		Category        string `json:"category"`
		RequiresEvalSet bool   `json:"requiresEvalSet"`
		RequiresLLM     bool   `json:"requiresLLM"`
		RequiresGCP     bool   `json:"requiresGCP"`
		RequiresRubrics bool   `json:"requiresRubrics"`
		Description     string `json:"description"`
		Working         bool   `json:"working"`
	}
	if err := b.get(ctx, "/api/metrics", &raw); err != nil {
		return nil, err
	}
	out := make([]MetricInfo, len(raw))
	for i, m := range raw {
		out[i] = MetricInfo{
			Name: m.Name, Category: m.Category,
			RequiresEvalSet: m.RequiresEvalSet, RequiresLLM: m.RequiresLLM,
			RequiresGCP: m.RequiresGCP, RequiresRubrics: m.RequiresRubrics,
			Description: m.Description, Working: m.Working,
		}
	}
	return out, nil
}

func (b *REST) Sessions(ctx context.Context, filter SessionFilter) ([]SessionListItem, error) {
	var raw []struct {
		SessionID   string   `json:"sessionId"`
		IsComplete  bool     `json:"isComplete"`
		SpanCount   int      `json:"spanCount"`
		StartedAt   string   `json:"startedAt"`
		Agents      []string `json:"agents"`
		Tenants     []string `json:"tenants"`
		Service     string   `json:"service"`
		Errors      int      `json:"errors"`
		TotalTokens int64    `json:"totalTokens"`
		Scored      bool     `json:"scored"`
		Thread      string   `json:"thread"`
		Part        int      `json:"part"`
	}
	// The server filters, after the caller's role limits, so the filter cannot widen what the caller sees.
	path := "/api/streaming/sessions"
	if q := filter.Values().Encode(); q != "" {
		path += "?" + q
	}
	if err := b.get(ctx, path, &raw); err != nil {
		return nil, err
	}
	out := make([]SessionListItem, len(raw))
	for i, s := range raw {
		out[i] = SessionListItem{
			SessionID: s.SessionID, IsComplete: s.IsComplete, SpanCount: s.SpanCount, StartedAt: s.StartedAt,
			Agent: strings.Join(s.Agents, ", "), Tenant: strings.Join(s.Tenants, ", "), Service: s.Service,
			ErrorSpans: s.Errors, TotalTokens: s.TotalTokens, Scored: s.Scored, Thread: s.Thread, Part: s.Part,
		}
	}
	return out, nil
}

func (b *REST) Threads(ctx context.Context, filter SessionFilter, limit int) ([]ThreadListItem, error) {
	var raw []struct {
		Thread      string   `json:"thread"`
		FirstSeen   string   `json:"firstSeen"`
		LastSeen    string   `json:"lastSeen"`
		Segments    int      `json:"segments"`
		Open        bool     `json:"open"`
		TotalTokens int64    `json:"totalTokens"`
		LastScore   *float64 `json:"lastScore"`
		Tenants     []string `json:"tenants"`
		Agents      []string `json:"agents"`
	}
	q := filter.Values()
	q.Del("thread")
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if err := b.get(ctx, "/api/threads?"+q.Encode(), &raw); err != nil {
		return nil, err
	}
	out := make([]ThreadListItem, len(raw))
	for i, t := range raw {
		out[i] = ThreadListItem{
			Thread: t.Thread, FirstSeen: t.FirstSeen, LastSeen: t.LastSeen, Segments: t.Segments, Open: t.Open,
			TotalTokens: t.TotalTokens, LastScore: t.LastScore, Agent: strings.Join(t.Agents, ", "), Tenant: strings.Join(t.Tenants, ", "),
		}
	}
	return out, nil
}

// Usage reads the two endpoints the Usage view reads and builds the answer from their rows.
func (b *REST) Usage(ctx context.Context, q UsageQuery) (*Usage, error) {
	v := url.Values{}
	v.Set("hours", strconv.Itoa(q.Hours))
	if q.Tenant != "" {
		v.Set("tenant", wireTenant(q.Tenant))
	}
	// Whole-day cells are enough for totals and keep the response small; the window is the same either way.
	cellsQuery := url.Values{"bucket": {"day"}}
	for k, vals := range v {
		cellsQuery[k] = vals
	}
	var cells struct {
		Buckets []UsageCell `json:"buckets"`
	}
	if err := b.get(ctx, "/api/usage?"+cellsQuery.Encode(), &cells); err != nil {
		return nil, err
	}
	v.Set("group", "session")
	v.Set("limit", strconv.Itoa(UsageSessionRows))
	var sessions []UsageSessionRow
	if err := b.get(ctx, "/api/usage/calls?"+v.Encode(), &sessions); err != nil {
		return nil, err
	}
	return BuildUsage(q, cells.Buckets, sessions), nil
}

func (b *REST) SessionTraces(ctx context.Context, sessionID string) ([]*tracepkg.Trace, int, error) {
	var raw struct {
		TraceContent string `json:"traceContent"`
		NumSpans     int    `json:"numSpans"`
	}
	if err := b.post(ctx, "/api/streaming/get-trace", map[string]string{"session_id": sessionID}, &raw); err != nil {
		return nil, 0, err
	}
	traces, err := otlp.ParseJSONLSpans([]byte(raw.TraceContent))
	if err != nil {
		return nil, 0, fmt.Errorf("parsing trace content: %v", err)
	}
	return traces, raw.NumSpans, nil
}

// runDTO is the REST shape of a run (internal/api's runDTO), reduced to what the tools show.
type runDTO struct {
	RunID  string `json:"runId"`
	Status string `json:"status"`
	Spec   struct {
		Approach string `json:"approach,omitempty"`
	} `json:"spec"`
	Error      *string     `json:"error,omitempty"`
	Summary    *RunSummary `json:"summary,omitempty"`
	CreatedAt  string      `json:"createdAt"`
	StartedAt  *string     `json:"startedAt,omitempty"`
	FinishedAt *string     `json:"finishedAt,omitempty"`
}

func (b *REST) Runs(ctx context.Context, limit int, statuses []string) ([]RunListItem, error) {
	var raw []runDTO
	path := fmt.Sprintf("/api/runs?limit=%d", limit)
	for _, s := range statuses {
		path += "&status=" + url.QueryEscape(s)
	}
	if err := b.get(ctx, path, &raw); err != nil {
		return nil, err
	}
	out := make([]RunListItem, len(raw))
	for i, r := range raw {
		out[i] = RunListItem{
			RunID: r.RunID, Status: r.Status, Approach: r.Spec.Approach, Error: r.Error, Summary: r.Summary,
			CreatedAt: r.CreatedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
		}
	}
	return out, nil
}

func (b *REST) RunResults(ctx context.Context, runID string) (*RunResults, error) {
	var run runDTO
	if err := b.get(ctx, "/api/runs/"+url.PathEscape(runID), &run); err != nil {
		return nil, err
	}
	var rows []struct {
		ResultID            string         `json:"resultId"`
		EvalSetItemID       string         `json:"evalSetItemId"`
		EvalSetItemName     string         `json:"evalSetItemName"`
		EvaluatorName       string         `json:"evaluatorName"`
		EvaluatorType       string         `json:"evaluatorType"`
		Status              string         `json:"status"`
		Score               *float64       `json:"score"`
		PerInvocationScores []*float64     `json:"perInvocationScores"`
		TraceID             *string        `json:"traceId,omitempty"`
		Details             map[string]any `json:"details,omitempty"`
		ErrorText           *string        `json:"errorText,omitempty"`
	}
	if err := b.get(ctx, "/api/runs/"+url.PathEscape(runID)+"/results", &rows); err != nil {
		return nil, err
	}
	out := &RunResults{
		RunID: run.RunID, Status: run.Status, Approach: run.Spec.Approach, Error: run.Error, Summary: run.Summary,
		CreatedAt: run.CreatedAt, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
		Results: make([]RunResultRow, len(rows)),
	}
	for i, r := range rows {
		out.Results[i] = RunResultRow{
			ResultID: r.ResultID, EvalSetItemID: r.EvalSetItemID, EvalSetItemName: r.EvalSetItemName,
			EvaluatorName: r.EvaluatorName, EvaluatorType: r.EvaluatorType, Status: r.Status, Score: r.Score,
			PerInvocationScores: r.PerInvocationScores, TraceID: r.TraceID, Details: r.Details, ErrorText: r.ErrorText,
		}
	}
	return out, nil
}

// roleBindingRaw is the REST shape of a role binding (camelCase).
type roleBindingRaw struct {
	ID          string   `json:"id"`
	SubjectType string   `json:"subjectType"`
	Subject     string   `json:"subject"`
	Role        string   `json:"role"`
	Agents      []string `json:"agents,omitempty"`
	Tenants     []string `json:"tenants,omitempty"`
	CreatedAt   string   `json:"createdAt"`
	UpdatedAt   string   `json:"updatedAt"`
}

func (r roleBindingRaw) toTool() RoleBinding {
	return RoleBinding{
		ID: r.ID, SubjectType: r.SubjectType, Subject: r.Subject, Role: r.Role,
		Agents: r.Agents, Tenants: r.Tenants, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// Tenants reads GET /api/tenants, whose rows have the shape of TenantInfo.
func (b *REST) Tenants(ctx context.Context) ([]TenantInfo, error) {
	var out []TenantInfo
	if err := b.get(ctx, "/api/tenants", &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) RoleBindings(ctx context.Context) ([]RoleBinding, error) {
	var raw []roleBindingRaw
	if err := b.get(ctx, "/api/admin/roles", &raw); err != nil {
		return nil, err
	}
	out := make([]RoleBinding, len(raw))
	for i, r := range raw {
		out[i] = r.toTool()
	}
	return out, nil
}

func (b *REST) SetRoleBinding(ctx context.Context, in RoleBindingInput) (RoleBinding, error) {
	body := map[string]any{"subjectType": in.SubjectType, "subject": in.Subject, "role": in.Role}
	if len(in.Agents) > 0 {
		body["agents"] = in.Agents
	}
	if len(in.Tenants) > 0 {
		body["tenants"] = in.Tenants
	}
	if in.ID != "" {
		body["id"] = in.ID
	}
	var raw roleBindingRaw
	if err := b.post(ctx, "/api/admin/roles", body, &raw); err != nil {
		return RoleBinding{}, err
	}
	return raw.toTool(), nil
}

func (b *REST) DeleteRoleBinding(ctx context.Context, id string) (map[string]bool, error) {
	var out map[string]bool
	if err := b.delete(ctx, "/api/admin/roles/"+url.PathEscape(id), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) RevokeSenderToken(ctx context.Context, sender, tokenID string) (map[string]bool, error) {
	var out map[string]bool
	if err := b.delete(ctx, "/api/admin/senders/"+url.PathEscape(sender)+"/tokens/"+url.PathEscape(tokenID), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// apiTokenID is the shape of a minted API token's id.
var apiTokenID = regexp.MustCompile(`^tok-[A-Za-z0-9_-]{22}$`)

func (b *REST) RevokeAPIToken(ctx context.Context, tokenID string) (map[string]bool, error) {
	tokenID = strings.TrimSpace(tokenID)
	if !apiTokenID.MatchString(tokenID) {
		return nil, fmt.Errorf("not an API token id: an id is tok- and 22 letters, digits, - or _")
	}
	// Revoked first, whatever the list says: an older server has no list, and a list that fails to load must not keep
	// a leaked token alive.
	if err := b.post(ctx, "/api/admin/revocations", map[string]any{"tokenId": tokenID}, nil); err != nil {
		return nil, err
	}
	out := map[string]bool{"revoked": true}
	if listed, err := b.ListAPITokens(ctx); err == nil {
		known := false
		for _, t := range listed {
			known = known || t.ID == tokenID
		}
		out["listed"] = known
	}
	return out, nil
}

func (b *REST) ListMCPSignIns(ctx context.Context) ([]MCPSignIn, error) {
	var raw []struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Client   string `json:"client"`
		To       string `json:"to"`
		Scope    string `json:"scope"`
		SignedIn int64  `json:"signedIn"`
		Checked  int64  `json:"checked"`
		Expires  int64  `json:"expires"`
	}
	if err := b.get(ctx, "/api/admin/mcp-signins", &raw); err != nil {
		return nil, err
	}
	at := func(s int64) string { return time.Unix(s, 0).UTC().Format(time.RFC3339) }
	out := make([]MCPSignIn, len(raw))
	for i, r := range raw {
		out[i] = MCPSignIn{ID: r.ID, Username: r.Username, Client: r.Client, To: r.To, Scope: r.Scope,
			SignedIn: at(r.SignedIn), Checked: at(r.Checked), Expires: at(r.Expires)}
	}
	return out, nil
}

func (b *REST) EndMCPSignIn(ctx context.Context, id string) (map[string]bool, error) {
	id = strings.TrimSpace(id)
	if id == "" || strings.ContainsAny(id, "/?#") {
		return nil, fmt.Errorf("give the id list_mcp_signins answered with")
	}
	if err := b.request(ctx, http.MethodDelete, "/api/admin/mcp-signins/"+url.PathEscape(id), nil, nil); err != nil {
		return nil, err
	}
	return map[string]bool{"ended": true}, nil
}

func (b *REST) ListAPITokens(ctx context.Context) ([]MintedAPIToken, error) {
	var raw []struct {
		ID        string   `json:"id"`
		Name      string   `json:"name"`
		Role      string   `json:"role"`
		Tenants   []string `json:"tenants"`
		Minter    string   `json:"minter"`
		IssuedAt  int64    `json:"issuedAt"`
		ExpiresAt int64    `json:"expiresAt"`
		Revoked   bool     `json:"revoked"`
	}
	if err := b.get(ctx, "/api/admin/api-tokens", &raw); err != nil {
		return nil, err
	}
	out := make([]MintedAPIToken, len(raw))
	for i, r := range raw {
		out[i] = MintedAPIToken{ID: r.ID, Name: r.Name, Role: r.Role, Tenants: r.Tenants, Minter: r.Minter, Revoked: r.Revoked,
			IssuedAt: time.Unix(r.IssuedAt, 0).UTC().Format(time.RFC3339), ExpiresAt: time.Unix(r.ExpiresAt, 0).UTC().Format(time.RFC3339)}
	}
	return out, nil
}

func (b *REST) MintAPIToken(ctx context.Context, in APITokenInput) (*APIToken, error) {
	body := map[string]any{"name": in.Name, "tenants": in.Tenants}
	if in.Role != "" {
		body["role"] = in.Role
	}
	if in.TTLDays != nil {
		body["ttlDays"] = *in.TTLDays
	}
	var raw struct {
		Token     string   `json:"token"`
		ID        string   `json:"id"`
		Name      string   `json:"name"`
		Role      string   `json:"role"`
		Tenants   []string `json:"tenants"`
		ExpiresAt string   `json:"expiresAt"`
	}
	if err := b.post(ctx, "/api/admin/api-tokens", body, &raw); err != nil {
		return nil, err
	}
	return &APIToken{Token: raw.Token, ID: raw.ID, Name: raw.Name, Role: raw.Role, Tenants: raw.Tenants, ExpiresAt: raw.ExpiresAt}, nil
}

func (b *REST) MintSenderToken(ctx context.Context, in SenderTokenInput) (*SenderToken, error) {
	if in.CreateSender {
		var senders []struct {
			ID string `json:"id"`
		}
		if err := b.get(ctx, "/api/admin/senders", &senders); err != nil {
			return nil, err
		}
		found := false
		for _, s := range senders {
			found = found || s.ID == in.Sender
		}
		if !found {
			if err := b.post(ctx, "/api/admin/senders", map[string]any{"id": in.Sender}, nil); err != nil {
				return nil, err
			}
		}
	}
	body := map[string]any{"mcp": in.MCP}
	if in.Label != "" {
		body["label"] = in.Label
	}
	if in.Tenant != "" {
		body["tenant"] = in.Tenant
	}
	if in.TenantName != "" {
		body["tenantName"] = in.TenantName
	}
	var raw struct {
		Token string `json:"token"`
		Meta  struct {
			ID        string `json:"id"`
			Sender    string `json:"sender"`
			Label     string `json:"label"`
			Tenant    string `json:"tenant"`
			MCP       bool   `json:"mcp"`
			CreatedAt string `json:"createdAt"`
		} `json:"meta"`
	}
	if err := b.post(ctx, "/api/admin/senders/"+url.PathEscape(in.Sender)+"/tokens", body, &raw); err != nil {
		return nil, err
	}
	return &SenderToken{Token: raw.Token, ID: raw.Meta.ID, Sender: raw.Meta.Sender, Label: raw.Meta.Label,
		Tenant: raw.Meta.Tenant, MCP: raw.Meta.MCP, CreatedAt: raw.Meta.CreatedAt}, nil
}

// The quality and explain endpoints answer in the tools' own shape, so they decode straight into it.

func (b *REST) EgoScore(ctx context.Context, q ActivityQuery) ([]TurnScore, error) {
	var out []TurnScore
	if err := b.get(ctx, "/api/activity/score?"+activityValues(q).Encode(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) EgoTools(ctx context.Context, q ActivityQuery) ([]EgoTools, error) {
	var out []EgoTools
	if err := b.get(ctx, "/api/activity/tools?"+activityValues(q).Encode(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) EgoErrors(ctx context.Context, q ActivityQuery) ([]EgoErrors, error) {
	var out []EgoErrors
	if err := b.get(ctx, "/api/activity/errors?"+activityValues(q).Encode(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func activityValues(q ActivityQuery) url.Values {
	v := url.Values{"hours": {strconv.Itoa(q.Hours)}}
	if q.Agent != "" {
		v.Set("agent", q.Agent)
	}
	if q.Tenant != "" {
		v.Set("tenant", q.Tenant)
	}
	if q.Session != "" {
		v.Set("session", q.Session)
	}
	if q.By != "" {
		v.Set("by", q.By)
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	return v
}

func (b *REST) Quality(ctx context.Context, kind string, hours int) (*Quality, error) {
	q := url.Values{"hours": {strconv.Itoa(hours)}}
	if kind != "" {
		q.Set("kind", kind)
	}
	var out Quality
	if err := b.get(ctx, "/api/online/quality?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) ExplainRegression(ctx context.Context, alertID string) (*RegressionExplanation, error) {
	var out RegressionExplanation
	if err := b.get(ctx, "/api/online/alerts/"+url.PathEscape(alertID)+"/explain", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) ExplainSession(ctx context.Context, sessionID string) (*SessionEvidence, error) {
	var out SessionEvidence
	if err := b.get(ctx, "/api/online/sessions/"+url.PathEscape(sessionID)+"/explain", &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) Findings(ctx context.Context, kind, state string, since time.Time) ([]online.Finding, error) {
	q := url.Values{}
	if kind != "" {
		q.Set("kind", kind)
	}
	if state != "" {
		q.Set("state", state)
	}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	var out []online.Finding
	if err := b.get(ctx, "/api/online/findings?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) GoldenCases(ctx context.Context, tenant, kind string, limit, offset int, withContext bool) ([]online.GoldenReplay, error) {
	q := url.Values{"replay": {"1"}, "limit": {strconv.Itoa(limit)}}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	if tenant != "" {
		q.Set("tenant", tenant)
	}
	if kind != "" {
		q.Set("kind", kind)
	}
	if withContext {
		q.Set("context", "1")
	}
	var out []online.GoldenReplay
	if err := b.get(ctx, "/api/online/golden?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) GoldenResults(ctx context.Context, tenant, kind, version string) (*GoldenResults, error) {
	q := url.Values{"kind": {kind}}
	if tenant != "" {
		q.Set("tenant", tenant)
	}
	if version != "" {
		q.Set("version", version)
	}
	var out GoldenResults
	if err := b.get(ctx, "/api/online/golden/results?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) AddGoldenCase(ctx context.Context, in GoldenCaseInput) (*online.GoldenCase, error) {
	var out online.GoldenCase
	if err := b.post(ctx, "/api/online/golden", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) RemoveGoldenCase(ctx context.Context, id string) (map[string]bool, error) {
	var out map[string]bool
	if err := b.delete(ctx, "/api/online/golden/"+url.PathEscape(id), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) RegisterCorrection(ctx context.Context, in CorrectionInput) (*online.Correction, error) {
	var out online.Correction
	if err := b.post(ctx, "/api/online/corrections", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) PurgeSessions(ctx context.Context, ids []string, dryRun bool) (*SessionPurge, error) {
	var out SessionPurge
	if err := b.post(ctx, "/api/admin/purge-sessions", map[string]any{"ids": ids, "dryRun": dryRun}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) DismissFindings(ctx context.Context, ids []string, reason string) ([]online.Finding, error) {
	var out []online.Finding
	if err := b.post(ctx, "/api/online/findings/dismiss", map[string]any{"ids": ids, "reason": reason}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) RunFindings(ctx context.Context) (*SweepReport, error) {
	var out SweepReport
	if err := b.post(ctx, "/api/online/findings/sweep", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *REST) Corrections(ctx context.Context, kind, state string) ([]online.Correction, error) {
	q := url.Values{}
	if kind != "" {
		q.Set("kind", kind)
	}
	if state != "" {
		q.Set("state", state)
	}
	var out []online.Correction
	if err := b.get(ctx, "/api/online/corrections?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *REST) LabelSession(ctx context.Context, in LabelInput) (*online.Label, error) {
	var out online.Label
	if err := b.post(ctx, "/api/online/labels", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
