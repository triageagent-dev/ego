package otlp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	tracepkg "github.com/triageagent-dev/ego/internal/trace"
)

// ContentLimits bound the text ego keeps of a span it receives. A model call's span carries the whole prompt
// (instructions, tool definitions, the conversation so far) and its answer; kept whole, every call of every
// session lies in the archive for the retention period. A judge needs the user's request, the answer, the tool
// calls and the gist of the instructions, not every byte of them.
type ContentLimits struct {
	// Text is the most characters kept of one text: a message part, a tool's arguments or result, a plain
	// attribute value. 0 keeps every text whole.
	Text int
	// Instructions is the most characters kept of the instructions given to the model (a system or developer
	// message, gen_ai.system_instructions) and of its tool definitions, which a session repeats on every call.
	// 0 falls back to Text.
	Instructions int
}

// The limits of a JSON text clipped in place, the same as for an attribute decoded at ingest (internal/adk).
const (
	maxClipJSONBytes    = 8 << 20
	maxClipJSONElements = 500_000
)

// instructionAttrs are attributes that hold the model's instructions or its tool definitions.
var instructionAttrs = map[string]bool{
	"gen_ai.system_instructions": true,
	"gen_ai.tool.definitions":    true,
	"llm.tools":                  true,
}

// instructionKeys are the keys under which a request body (OpenAI, Anthropic, Gemini, ADK) carries the model's
// instructions or its tool definitions.
var instructionKeys = map[string]bool{
	"system":              true,
	"system_instruction":  true,
	"systemInstruction":   true,
	"system_instructions": true,
	"instructions":        true,
	"tools":               true,
	"tool_definitions":    true,
}

// ClipContent shortens every text of span's attributes that is longer than its limit, in place, and says whether
// it changed one. A JSON text (messages sent as one string attribute) is clipped inside, so it stays valid JSON
// and the converters still read its roles, tool calls and the head of each text.
func ClipContent(span *tracepkg.Span, l ContentLimits) bool {
	if l.Text <= 0 && l.Instructions <= 0 {
		return false
	}
	c := clipper{l}
	changed := false
	for k, v := range span.Tags {
		nv, ok := c.walk(v, instructionAttrs[k] || legacyInstruction(span.Tags, k))
		if ok {
			span.Tags[k] = nv
			changed = true
		}
	}
	return changed
}

// legacyInstruction is true for an indexed message attribute (gen_ai.prompt.0.content,
// llm.input_messages.0.message.content) whose sibling role attribute names the instructions.
func legacyInstruction(tags map[string]any, key string) bool {
	prefix, ok := strings.CutSuffix(key, ".content")
	if !ok {
		return false
	}
	return instructionRole(tags[prefix+".role"])
}

func instructionRole(v any) bool {
	r, _ := v.(string)
	return r == "system" || r == "developer"
}

type clipper struct{ l ContentLimits }

func (c clipper) limit(instr bool) int {
	if instr && c.l.Instructions > 0 {
		return c.l.Instructions
	}
	return c.l.Text
}

func (c clipper) walk(v any, instr bool) (any, bool) {
	switch t := v.(type) {
	case string:
		return c.text(t, instr)
	case []any:
		changed := false
		for i, e := range t {
			if nv, ok := c.walk(e, instr); ok {
				t[i] = nv
				changed = true
			}
		}
		return t, changed
	case map[string]any:
		instr = instr || instructionRole(t["role"])
		changed := false
		for k, e := range t {
			if nv, ok := c.walk(e, instr || instructionKeys[k]); ok {
				t[k] = nv
				changed = true
			}
		}
		return t, changed
	}
	return v, false
}

// text clips one string. A JSON object or array is clipped inside and written back as JSON; a JSON text whose
// own texts are all short is kept whole, as its structure is what a converter reads.
func (c clipper) text(s string, instr bool) (string, bool) {
	lim := c.limit(instr)
	if lim <= 0 || len(s) <= lim || utf8.RuneCountInString(s) <= lim {
		return s, false
	}
	if t := strings.TrimSpace(s); (t[0] == '{' || t[0] == '[') && tracepkg.JSONFits(t, maxClipJSONBytes, maxClipJSONElements) {
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil && !dec.More() {
			nv, changed := c.walk(v, instr)
			if !changed {
				return s, false
			}
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(nv); err == nil {
				return strings.TrimSuffix(b.String(), "\n"), true
			}
		}
	}
	return cut(s, lim), true
}

// cut keeps the head of s and says how much was left out, in lim characters at most, so a text clipped once is
// not clipped again.
func cut(s string, lim int) string {
	total := utf8.RuneCountInString(s)
	keep := lim
	note := ""
	for range 2 { // the note's length depends on keep, which depends on the note's length
		note = fmt.Sprintf(" … [ego kept %d of %d characters]", keep, total)
		keep = lim - utf8.RuneCountInString(note)
	}
	if keep < 1 {
		keep, note = lim, ""
	}
	i := 0
	for n := 0; i < len(s) && n < keep; n++ {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i] + note
}
