package mcptools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// toolBackend answers the tools these tests call and records what the handlers asked of it.
type toolBackend struct {
	Backend
	usage    UsageQuery
	activity ActivityQuery
	limit    int
	statuses []string
	apiToken APITokenInput
}

func (b *toolBackend) Metrics(context.Context) ([]MetricInfo, error) {
	return []MetricInfo{{Name: "hallucinations_v1", Category: "grounding", RequiresLLM: true, Working: true}}, nil
}

func (b *toolBackend) Tenants(context.Context) ([]TenantInfo, error) {
	return []TenantInfo{
		{Key: "core/0123-abcd", Sender: "core", Label: "0123-abcd", Name: "Checkout", Sessions: 2},
		{Key: "core/acme", Sender: "core", Label: "acme", Sessions: 1},
		{Key: "legacy", Label: "legacy", Sessions: 3},
	}, nil
}

func (b *toolBackend) Runs(_ context.Context, limit int, statuses []string) ([]RunListItem, error) {
	b.limit, b.statuses = limit, statuses
	return []RunListItem{{RunID: "run-1", Status: "succeeded", CreatedAt: "2026-10-27T10:00:00Z"}}, nil
}

func (b *toolBackend) Usage(_ context.Context, q UsageQuery) (*Usage, error) {
	b.usage = q
	return &Usage{}, nil
}

func (b *toolBackend) EgoScore(_ context.Context, q ActivityQuery) ([]TurnScore, error) {
	b.activity = q
	score := 0.75
	return []TurnScore{{Agent: "alpha", Hours: q.Hours, Turns: 4, Score: &score}}, nil
}

func (b *toolBackend) EgoErrors(_ context.Context, q ActivityQuery) ([]EgoErrors, error) {
	b.activity = q
	return []EgoErrors{{Agent: "alpha", Hours: q.Hours, Errors: []ErrorGroup{{Tool: "search", Message: "timeout", Count: 3, Session: "s1"}}}}, nil
}

func (b *toolBackend) RunFindings(context.Context) (*SweepReport, error) {
	return &SweepReport{Candidates: 2, Written: 1, SkippedBudget: 1}, nil
}

func (b *toolBackend) MintSenderToken(_ context.Context, in SenderTokenInput) (*SenderToken, error) {
	return &SenderToken{Token: "egs_x", ID: "st1", Sender: in.Sender, Tenant: in.Tenant, MCP: in.MCP}, nil
}

func (b *toolBackend) MintAPIToken(_ context.Context, in APITokenInput) (*APIToken, error) {
	b.apiToken = in
	return &APIToken{Token: "tok_x", ID: "tok-1", Name: in.Name, Role: "viewer", Tenants: in.Tenants}, nil
}

func (b *toolBackend) PurgeSessions(context.Context, []string, bool) (*SessionPurge, error) {
	return &SessionPurge{}, nil
}

func (b *toolBackend) RevokeSenderToken(context.Context, string, string) (map[string]bool, error) {
	return map[string]bool{"revoked": true}, nil
}

func (b *toolBackend) RevokeAPIToken(context.Context, string) (map[string]bool, error) {
	return map[string]bool{"revoked": true}, nil
}

func (b *toolBackend) ListAPITokens(context.Context) ([]MintedAPIToken, error) {
	return []MintedAPIToken{}, nil
}

func (b *toolBackend) ListMCPSignIns(context.Context) ([]MCPSignIn, error) {
	return []MCPSignIn{}, nil
}

func (b *toolBackend) EndMCPSignIn(context.Context, string) (map[string]bool, error) {
	return map[string]bool{"ended": true}, nil
}

func allTools(b Backend) map[string]server.ServerTool {
	out := map[string]server.ServerTool{}
	// evaluate_traces is added by ego mcp, which reads local files; any handler stands in for it here.
	stub := func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	}
	for _, t := range Tools(b, Options{Admin: true, EvaluateTraces: stub}) {
		out[t.Tool.Name] = t
	}
	return out
}

func call(t *testing.T, tool server.ServerTool, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	var req mcp.CallToolRequest
	req.Params.Name = tool.Tool.Name
	req.Params.Arguments = args
	res, err := tool.Handler(context.Background(), req)
	if err != nil {
		t.Fatalf("%s: %v", tool.Tool.Name, err)
	}
	return res
}

func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// A host treats a missing hint as the unsafe default and a directory refuses the tool, so every tool declares all
// four, and they say what the handler does: what only reads ego's data is read-only, what writes is not, what
// removes or replaces a role binding is destructive, and what reaches a model or a local file is open-world.
func TestToolsDeclareTheirBehaviour(t *testing.T) {
	type want struct{ readOnly, destructive, idempotent, openWorld bool }
	reads := want{true, false, true, false}
	expected := map[string]want{
		"list_metrics":        reads,
		"evaluate_traces":     {true, false, true, true},
		"list_sessions":       reads,
		"list_tenants":        reads,
		"list_threads":        reads,
		"summarize_session":   reads,
		"get_session_spans":   reads,
		"list_runs":           reads,
		"get_run_results":     reads,
		"get_usage":           reads,
		"get_quality":         reads,
		"get_ego_score":       reads,
		"get_ego_tools":       reads,
		"get_ego_errors":      reads,
		"explain_regression":  reads,
		"explain_session":     reads,
		"get_findings":        reads,
		"list_corrections":    reads,
		"list_role_bindings":  reads,
		"list_api_tokens":     reads,
		"list_mcp_signins":    reads,
		"end_mcp_signin":      {false, true, true, false},
		"register_correction": {false, false, false, false},
		"label_session":       {false, false, false, false},
		"get_golden_cases":    reads,
		"get_golden_results":  reads,
		"add_golden_case":     {false, false, true, false},
		"remove_golden_case":  {false, true, true, false},
		"set_role_binding":    {false, true, true, false},
		"mint_sender_token":   {false, false, false, false},
		"mint_api_token":      {false, false, false, false},
		"run_findings":        {false, false, false, true},
		"delete_role_binding": {false, true, true, false},
		"revoke_sender_token": {false, true, true, false},
		"revoke_api_token":    {false, true, true, false},
		"purge_sessions":      {false, true, true, false},
		"dismiss_findings":    {false, true, false, false},
	}
	tools := allTools(&toolBackend{})
	if len(tools) != len(expected) {
		t.Errorf("%d tools registered, the table names %d: a tool was added or removed without its hints", len(tools), len(expected))
	}
	for name, w := range expected {
		tool, ok := tools[name]
		if !ok {
			t.Errorf("%s is not registered", name)
			continue
		}
		a := tool.Tool.Annotations
		if a.ReadOnlyHint == nil || a.DestructiveHint == nil || a.IdempotentHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s: a hint is missing: %+v", name, a)
			continue
		}
		if got := (want{*a.ReadOnlyHint, *a.DestructiveHint, *a.IdempotentHint, *a.OpenWorldHint}); got != w {
			t.Errorf("%s: hints %+v, want %+v", name, got, w)
		}
	}
	for name := range tools {
		if _, ok := expected[name]; !ok {
			t.Errorf("%s has no expected hints in this test", name)
		}
	}
}

func TestListMetricsTool(t *testing.T) {
	res := call(t, allTools(&toolBackend{})["list_metrics"], nil)
	if res.IsError || !strings.Contains(string(mustJSON(t, res.StructuredContent)), "hallucinations_v1") {
		t.Errorf("list_metrics = %+v", res)
	}
}

func TestListRunsTool(t *testing.T) {
	b := &toolBackend{}
	res := call(t, allTools(b)["list_runs"], map[string]any{"limit": 5, "status": []any{"failed"}})
	if res.IsError || b.limit != 5 || len(b.statuses) != 1 || b.statuses[0] != "failed" {
		t.Errorf("list_runs passed limit %d status %v, result %+v", b.limit, b.statuses, res)
	}
	call(t, allTools(b)["list_runs"], nil)
	if b.limit != 20 || b.statuses != nil {
		t.Errorf("list_runs defaults: limit %d status %v, want 20 and none", b.limit, b.statuses)
	}
}

func TestGetUsageTool(t *testing.T) {
	b := &toolBackend{}
	tool := allTools(b)["get_usage"]
	if res := call(t, tool, nil); res.IsError || b.usage.Hours != defaultUsageHours || b.usage.Group != UsageByKind || b.usage.Top != defaultUsageTop {
		t.Errorf("defaults: query %+v, result error %v", b.usage, res.IsError)
	}
	call(t, tool, map[string]any{"hours": 48, "tenant": "s/t", "group": UsageByModel, "top": 3})
	if b.usage.Hours != 48 || b.usage.Tenant != "s/t" || b.usage.Group != UsageByModel || b.usage.Top != 3 {
		t.Errorf("arguments not passed: %+v", b.usage)
	}
	for name, args := range map[string]map[string]any{
		"window too long": {"hours": maxUsageHours + 1},
		"no window":       {"hours": 0},
		"too many":        {"top": maxUsageTop + 1},
		"unknown group":   {"group": "colour"},
	} {
		if res := call(t, tool, args); !res.IsError {
			t.Errorf("%s: want an error result", name)
		}
	}
}

func TestEgoScoreAndErrorsTools(t *testing.T) {
	b := &toolBackend{}
	tools := allTools(b)

	res := call(t, tools["get_ego_score"], map[string]any{"agent": "alpha", "hours": 12})
	if res.IsError || b.activity.Agent != "alpha" || b.activity.Hours != 12 || b.activity.By != ScoreByAgent {
		t.Errorf("get_ego_score: query %+v, result %+v", b.activity, res)
	}
	if !strings.Contains(text(res), "alpha") {
		t.Errorf("get_ego_score answer lacks the agent: %q", text(res))
	}

	res = call(t, tools["get_ego_errors"], nil)
	if res.IsError || b.activity.Hours != defaultActivityHours {
		t.Errorf("get_ego_errors: query %+v, result %+v", b.activity, res)
	}
	if out := text(res); !strings.Contains(out, "search") || !strings.Contains(out, "timeout") {
		t.Errorf("get_ego_errors answer lacks the failing tool and its message: %q", out)
	}

	for _, name := range []string{"get_ego_score", "get_ego_errors"} {
		for label, args := range map[string]map[string]any{
			"window too long": {"hours": maxActivityHours + 1},
			"unknown cut":     {"by": "weather"},
			"too many rows":   {"limit": MaxScoreRows + 1},
		} {
			if res := call(t, tools[name], args); !res.IsError {
				t.Errorf("%s, %s: want an error result", name, label)
			}
		}
	}
}

func TestRunFindingsTool(t *testing.T) {
	res := call(t, allTools(&toolBackend{})["run_findings"], nil)
	out := string(mustJSON(t, res.StructuredContent))
	if res.IsError || !strings.Contains(out, `"written":1`) || !strings.Contains(out, `"candidates":2`) {
		t.Errorf("run_findings = %s", out)
	}
}

// mint_api_token passes its arguments on as they came: a missing role and a missing ttl_days stay missing, so the
// server's defaults (viewer, 90 days) apply in one place, and an explicit ttl_days of 0 is not swallowed.
func TestMintAPITokenTool(t *testing.T) {
	b := &toolBackend{}
	tool, ok := allTools(b)["mint_api_token"]
	if !ok {
		t.Fatal("mint_api_token is not registered")
	}
	for _, want := range []string{"once", "secret store", "never into a chat or a log", "admin"} {
		if !strings.Contains(tool.Tool.Description, want) {
			t.Errorf("the description lacks %q", want)
		}
	}
	if got := tool.Tool.InputSchema.Required; len(got) != 2 {
		t.Errorf("required = %v, want name and tenants", got)
	}

	res := call(t, tool, map[string]any{"name": "reporting-service", "tenants": []any{"acme/*"}})
	out := string(mustJSON(t, res.StructuredContent))
	if res.IsError || !strings.Contains(out, `"token":"tok_x"`) || !strings.Contains(out, `"tenants":["acme/*"]`) {
		t.Errorf("mint_api_token = %s", out)
	}
	if b.apiToken.Name != "reporting-service" || b.apiToken.Role != "" || b.apiToken.TTLDays != nil || len(b.apiToken.Tenants) != 1 {
		t.Errorf("input = %+v", b.apiToken)
	}

	call(t, tool, map[string]any{"name": "n", "role": "member", "tenants": []any{"a/b", "c/*"}, "ttl_days": 30})
	if b.apiToken.Role != "member" || b.apiToken.TTLDays == nil || *b.apiToken.TTLDays != 30 || len(b.apiToken.Tenants) != 2 {
		t.Errorf("input = %+v", b.apiToken)
	}
	call(t, tool, map[string]any{"name": "n", "tenants": []any{"a/b"}, "ttl_days": 0})
	if b.apiToken.TTLDays == nil || *b.apiToken.TTLDays != 0 {
		t.Errorf("an explicit ttl_days of 0 became %v", b.apiToken.TTLDays)
	}
	if res := call(t, tool, map[string]any{"tenants": []any{"a/b"}}); !res.IsError {
		t.Error("a call without a name was accepted")
	}
}

// ego mcp reaches the same minting through POST /api/admin/api-tokens.
func TestRESTMintAPIToken(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/admin/api-tokens" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"data":{"token":"T","id":"tok-1","name":"n","role":"viewer","tenants":["a/b"],"expiresAt":"2027-01-01T00:00:00Z"},"error":null}`))
	}))
	defer srv.Close()
	days := 30
	out, err := NewREST(srv.URL, "", srv.Client()).MintAPIToken(context.Background(), APITokenInput{Name: "n", Tenants: []string{"a/b"}, TTLDays: &days})
	if err != nil {
		t.Fatal(err)
	}
	if out.Token != "T" || out.ID != "tok-1" || out.Role != "viewer" || out.ExpiresAt != "2027-01-01T00:00:00Z" {
		t.Errorf("out = %+v", out)
	}
	if body["name"] != "n" || body["ttlDays"] != float64(30) || body["role"] != nil {
		t.Errorf("body = %v", body)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// What a host and a directory read is the tools/list answer, so the hints are checked on the wire: all four keys
// on every tool, with false written out and not dropped.
func TestToolsListCarriesAllFourHints(t *testing.T) {
	h := NewHTTPHandler(NewREST("", "", nil), Options{})
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var answer struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				Annotations map[string]any `json:"annotations"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatalf("tools/list: %v: %s", err, rec.Body.String())
	}
	if len(answer.Result.Tools) == 0 {
		t.Fatal("no tools listed")
	}
	for _, tool := range answer.Result.Tools {
		for _, key := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if _, ok := tool.Annotations[key].(bool); !ok {
				t.Errorf("%s: %s is not a boolean on the wire: %v", tool.Name, key, tool.Annotations[key])
			}
		}
	}
}

// list_tenants hands back what the backend allows and narrows it by query over the key and the name, so a caller
// who only knows a tenant's display name finds the key that grants and filters need.
func TestListTenantsFindsAKeyByName(t *testing.T) {
	tool := allTools(&toolBackend{})["list_tenants"]
	all := string(mustJSON(t, call(t, tool, nil).StructuredContent))
	for _, want := range []string{`"key":"core/0123-abcd"`, `"name":"Checkout"`, `"key":"core/acme"`, `"key":"legacy"`, `"sessions":3`} {
		if !strings.Contains(all, want) {
			t.Errorf("list_tenants without query lacks %s: %s", want, all)
		}
	}
	byName := string(mustJSON(t, call(t, tool, map[string]any{"query": "checkout"}).StructuredContent))
	if !strings.Contains(byName, `"key":"core/0123-abcd"`) || strings.Contains(byName, `"core/acme"`) || strings.Contains(byName, `"legacy"`) {
		t.Errorf("query checkout = %s, want only core/0123-abcd", byName)
	}
	bySender := string(mustJSON(t, call(t, tool, map[string]any{"query": "CORE/"}).StructuredContent))
	if strings.Contains(bySender, `"legacy"`) || !strings.Contains(bySender, `"core/acme"`) {
		t.Errorf("query CORE/ = %s, want the two core tenants", bySender)
	}
	// A list is under "items" in structuredContent, which MCP wants to be an object; the text is the list itself.
	res := call(t, tool, map[string]any{"query": "nowhere"})
	if none := string(mustJSON(t, res.StructuredContent)); none != `{"items":[]}` || text(res) != "[]" {
		t.Errorf("query nowhere = %s, text %q, want an empty list", none, text(res))
	}
}

// Over stdio a revocation goes through when the server has no token list (an older one) and answers without listed.
func TestRESTRevokeAPITokenDoesNotNeedTheList(t *testing.T) {
	posted := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/admin/revocations":
			posted = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"revoked":true},"error":null}`))
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()
	out, err := NewREST(srv.URL, "t", srv.Client()).RevokeAPIToken(context.Background(), "tok-AAAAAAAAAAAAAAAAAAAAAA")
	if err != nil || !posted || !out["revoked"] {
		t.Fatalf("revoke = %v, %v (posted %v)", out, err, posted)
	}
	if _, has := out["listed"]; has {
		t.Errorf("listed answered without a list: %v", out)
	}
}
