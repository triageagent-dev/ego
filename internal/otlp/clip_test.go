package otlp

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	tracepkg "github.com/triageagent-dev/ego/internal/trace"
)

func span(tags map[string]any) *tracepkg.Span { return &tracepkg.Span{Tags: tags} }

func TestClipContent_JSONMessagesStayValidAndInstructionsAreShorter(t *testing.T) {
	system := strings.Repeat("rule ", 2000) // 10000 chars
	question := "why is checkout down?"
	answer := strings.Repeat("a", 500)
	msgs, _ := json.Marshal([]any{
		map[string]any{"role": "system", "content": system},
		map[string]any{"role": "user", "content": question},
		map[string]any{"role": "tool", "content": strings.Repeat("log ", 1000)},
	})
	sp := span(map[string]any{
		"gen_ai.input.messages":  string(msgs),
		"gen_ai.output.messages": []any{map[string]any{"role": "assistant", "parts": []any{map[string]any{"type": "text", "content": answer}}}},
		"gen_ai.request.model":   "m",
	})
	if !ClipContent(sp, ContentLimits{Text: 1000, Instructions: 100}) {
		t.Fatal("nothing clipped")
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(sp.Tags["gen_ai.input.messages"].(string)), &got); err != nil {
		t.Fatalf("clipped messages are not JSON: %v", err)
	}
	if n := utf8.RuneCountInString(got[0]["content"].(string)); n > 100 {
		t.Errorf("system message kept %d chars, want <= 100", n)
	}
	if got[1]["content"] != question {
		t.Errorf("user message changed: %q", got[1]["content"])
	}
	if c := got[2]["content"].(string); utf8.RuneCountInString(c) > 1000 || !strings.HasPrefix(c, "log log") || !strings.Contains(c, "ego kept") {
		t.Errorf("tool result not clipped to its head with a note: %d chars", utf8.RuneCountInString(c))
	}
	out := sp.Tags["gen_ai.output.messages"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)["content"]
	if out != answer {
		t.Error("short answer changed")
	}
}

func TestClipContent_Idempotent(t *testing.T) {
	sp := span(map[string]any{"output.value": strings.Repeat("é", 5000)})
	l := ContentLimits{Text: 300}
	ClipContent(sp, l)
	once := sp.Tags["output.value"].(string)
	if !utf8.ValidString(once) || utf8.RuneCountInString(once) > 300 {
		t.Fatalf("clipped text invalid or too long: %d", utf8.RuneCountInString(once))
	}
	if ClipContent(sp, l) || sp.Tags["output.value"] != once {
		t.Error("a clipped text was clipped again")
	}
}

func TestClipContent_InstructionAttributesAndLegacyRoles(t *testing.T) {
	long := strings.Repeat("x", 5000)
	sp := span(map[string]any{
		"gen_ai.system_instructions": []any{map[string]any{"type": "text", "content": long}},
		"gen_ai.prompt.0.role":       "system",
		"gen_ai.prompt.0.content":    long,
		"gen_ai.prompt.1.role":       "user",
		"gen_ai.prompt.1.content":    long,
	})
	ClipContent(sp, ContentLimits{Text: 4000, Instructions: 200})
	if n := utf8.RuneCountInString(sp.Tags["gen_ai.system_instructions"].([]any)[0].(map[string]any)["content"].(string)); n > 200 {
		t.Errorf("system_instructions kept %d", n)
	}
	if n := utf8.RuneCountInString(sp.Tags["gen_ai.prompt.0.content"].(string)); n > 200 {
		t.Errorf("legacy system prompt kept %d", n)
	}
	if n := utf8.RuneCountInString(sp.Tags["gen_ai.prompt.1.content"].(string)); n > 4000 || n < 3000 {
		t.Errorf("legacy user prompt kept %d, want the text limit", n)
	}
}

func TestClipContent_ZeroKeepsWholeAndShortJSONStructureIsKept(t *testing.T) {
	long := strings.Repeat("y", 5000)
	sp := span(map[string]any{"input.value": long})
	if ClipContent(sp, ContentLimits{}) || sp.Tags["input.value"] != long {
		t.Error("zero limits changed a text")
	}
	parts := make([]any, 200)
	for i := range parts {
		parts[i] = map[string]any{"role": "user", "content": "short"}
	}
	b, _ := json.Marshal(parts)
	sp = span(map[string]any{"gen_ai.input.messages": string(b)})
	if ClipContent(sp, ContentLimits{Text: 100}) || sp.Tags["gen_ai.input.messages"] != string(b) {
		t.Error("JSON of short texts was rewritten")
	}
}
