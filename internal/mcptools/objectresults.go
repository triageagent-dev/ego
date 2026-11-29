package mcptools

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// MCP defines a tool result's structuredContent as a JSON object, and a client that holds a server to that refuses the
// whole answer when it is anything else. Many of ego's answers are lists, so objectResults, applied to every tool of
// the registry, puts one under "items" (any other value that is not an object under "value"). The text content is left
// as the tool wrote it: a client that reads the text sees the list itself, as before.
func objectResults(tools []server.ServerTool) []server.ServerTool {
	for i := range tools {
		next := tools[i].Handler
		tools[i].Handler = func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, err := next(ctx, req)
			if res != nil && res.StructuredContent != nil {
				res.StructuredContent = asObject(res.StructuredContent)
			}
			return res, err
		}
	}
	return tools
}

// asObject is v when it marshals to a JSON object, else v wrapped in one. A value that cannot be marshalled is left
// for the transport to report.
func asObject(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) > 0 && raw[0] == '{':
		return v
	case string(raw) == "null" || (len(raw) > 0 && raw[0] == '['):
		if string(raw) == "null" {
			raw = []byte("[]")
		}
		return map[string]any{"items": json.RawMessage(raw)}
	}
	return map[string]any{"value": json.RawMessage(raw)}
}
