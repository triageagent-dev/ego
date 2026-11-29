package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every tool answers structuredContent as a JSON object, as MCP requires: clients that check it refuse a list. Each
// tool the server lists is called, with arguments enough for the ones that read to answer over seeded data.
func TestEveryToolAnswersAnObject(t *testing.T) {
	f := newFindingsFixture(t, findingsConfig)
	ids := f.seedBad("acme", 9)
	f.e.findingsMaintain(context.Background(), f.now)
	roles, err := NewRoleStore(f.archive, RoleNone, []string{"ann"})
	if err != nil {
		t.Fatal(err)
	}
	h := mcpRoute("", nil, nil, "", nil, nil, newMCPBackend(f.sessions, f.archive, f.e, roles))

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var listed struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil || len(listed.Result.Tools) < 20 {
		t.Fatalf("tools/list = %d tools, %v", len(listed.Result.Tools), err)
	}

	args := map[string]map[string]any{
		"get_session_spans": {"session_id": ids[0]},
		"summarize_session": {"session_id": ids[0]},
		"explain_session":   {"session_id": ids[0]},
		"get_findings":      {"state": "all"},
	}
	answered, lists := map[string]bool{}, 0
	for _, tool := range listed.Result.Tools {
		_, res := callTool(t, h, "", tool.Name, args[tool.Name])
		if res.IsError || len(res.Raw) == 0 {
			continue
		}
		answered[tool.Name] = true
		if !strings.HasPrefix(strings.TrimSpace(string(res.Raw)), "{") {
			t.Errorf("%s: structuredContent is not an object: %.120s", tool.Name, res.Raw)
		}
		// The text is still the list itself.
		if len(res.Content) > 0 && strings.HasPrefix(res.Content[0].Text, "[") {
			lists++
		}
	}
	for _, name := range []string{"list_tenants", "list_sessions", "get_findings", "list_corrections", "get_ego_score", "list_role_bindings", "list_metrics"} {
		if !answered[name] {
			t.Errorf("%s did not answer, so its shape was not checked", name)
		}
	}
	if lists < 4 {
		t.Errorf("only %d list answers: the test no longer covers them", lists)
	}
}
