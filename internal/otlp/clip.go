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

// The limits of a JSON text clipped in place, the same as for an attribute decoded at ingest (internal/adk), and
// how much JSON text one request may decode for clipping: twice the largest OTLP body, as a JSON text inside another
// is decoded again.
const (
	maxClipJSONBytes    = 8 << 20
	maxClipJSONElements = 500_000
	maxClipDecode       = 32 << 20
)

// wholeJSONFactor bounds a JSON text as a whole, at this many times the text limit: a conversation of many short
// messages, repeated on every model call, is as costly as one long text.
const wholeJSONFactor = 4

// ClipBudget is how much JSON text one request may still decode for clipping; past it a long JSON text is cut as
// plain text. A nil budget has no limit (a file read by the CLI is the operator's).
type ClipBudget struct{ left int }

// NewClipBudget is the budget of one request.
func NewClipBudget() *ClipBudget { return &ClipBudget{left: maxClipDecode} }

func (b *ClipBudget) take(n int) bool {
	if b == nil {
		return true
	}
	if n > b.left {
		return false
	}
	b.left -= n
	return true
}

// instructionAttrs are attributes that hold the model's instructions or its tool definitions.
var instructionAttrs = map[string]bool{
	"gen_ai.system_instructions": true,
	"gen_ai.tool.definitions":    true,
	"llm.tools":                  true,
}

// instructionKeys are the keys under which a request body (OpenAI, Anthropic, Gemini, ADK) carries the model's
// instructions or its tool definitions. They count at the top of a request body and in its config (ADK), not
// deeper, where a tool's result may use the same words.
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
func ClipContent(span *tracepkg.Span, l ContentLimits, b *ClipBudget) bool {
	if l.Text <= 0 && l.Instructions <= 0 {
		return false
	}
	c := clipper{l: l, b: b}
	changed := false
	for k, v := range span.Tags {
		nv, ok := c.walk(v, instructionAttrs[k] || legacyInstruction(span.Tags, k), 0)
		if ok {
			span.Tags[k] = nv
			changed = true
		}
	}
	return changed
}

// legacyInstruction is true for an indexed message attribute (gen_ai.prompt.0.content,
// llm.input_messages.0.message.content, llm.input_messages.0.message.contents.0.message_content.text) whose
// message's role attribute names the instructions.
func legacyInstruction(tags map[string]any, key string) bool {
	if prefix, _, ok := strings.Cut(key, ".contents."); ok {
		return instructionRole(tags[prefix+".role"])
	}
	if prefix, ok := strings.CutSuffix(key, ".content"); ok {
		return instructionRole(tags[prefix+".role"])
	}
	return false
}

func instructionRole(v any) bool {
	r, _ := v.(string)
	return r == "system" || r == "developer"
}

type clipper struct {
	l ContentLimits
	b *ClipBudget
}

func (c clipper) limit(instr bool) int {
	if instr && c.l.Instructions > 0 {
		return c.l.Instructions
	}
	return c.l.Text
}

// walk clips the texts of v; depth counts the maps above it in one JSON value, so an instruction key is read at the
// top of a request body and in its config only.
func (c clipper) walk(v any, instr bool, depth int) (any, bool) {
	switch t := v.(type) {
	case string:
		return c.text(t, instr)
	case []any:
		changed := false
		for i, e := range t {
			if nv, ok := c.walk(e, instr, depth); ok {
				t[i] = nv
				changed = true
			}
		}
		return t, changed
	case map[string]any:
		instr = instr || instructionRole(t["role"])
		changed := false
		for k, e := range t {
			ki := instr || (depth == 0 && instructionKeys[k])
			d := depth + 1
			if depth == 0 && k == "config" {
				d = 0
			}
			if nv, ok := c.walk(e, ki, d); ok {
				t[k] = nv
				changed = true
			}
		}
		return t, changed
	}
	return v, false
}

// text clips one string. A JSON object or array is clipped inside and written back as JSON; one still longer than
// wholeJSONFactor times the limit loses the middle elements of its longest array (a conversation keeps its first
// and its latest messages).
func (c clipper) text(s string, instr bool) (string, bool) {
	lim := c.limit(instr)
	if lim <= 0 || len(s) <= lim || utf8.RuneCountInString(s) <= lim {
		return s, false
	}
	if t := strings.TrimSpace(s); t != "" && (t[0] == '{' || t[0] == '[') &&
		tracepkg.JSONFits(t, maxClipJSONBytes, maxClipJSONElements) && c.b.take(len(t)) {
		dec := json.NewDecoder(strings.NewReader(t))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil && !dec.More() {
			nv, changed := c.walk(v, instr, 0)
			out := t
			if changed {
				enc, err := encodeJSON(nv)
				if err != nil {
					return cut(s, lim), true
				}
				out = enc
			}
			if whole := lim * wholeJSONFactor; len(out) > whole {
				if enc, ok := thinJSON(nv, whole); ok {
					return enc, true
				}
			}
			return out, changed
		}
	}
	return cut(s, lim), true
}

func encodeJSON(v any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// thinJSON drops middle elements of the longest array in v, the top value or one a level down (messages, contents),
// until its JSON fits in max bytes, keeping the first element and as many of the last as fit. ok is false when no
// array is there to thin.
func thinJSON(v any, max int) (string, bool) {
	var arr *[]any
	consider := func(p *[]any) {
		if len(*p) > 2 && (arr == nil || len(*p) > len(*arr)) {
			arr = p
		}
	}
	switch t := v.(type) {
	case []any:
		consider(&t)
		if arr != nil {
			return thinArray(arr, func() (string, error) { return encodeJSON(*arr) }, max)
		}
	case map[string]any:
		var key string
		for k, e := range t {
			if a, ok := e.([]any); ok {
				before := arr
				consider(&a)
				if arr != before {
					key = k
				}
			}
		}
		if arr != nil {
			return thinArray(arr, func() (string, error) { t[key] = *arr; return encodeJSON(t) }, max)
		}
	}
	return "", false
}

// thinArray keeps (*arr)[0] and a tail of *arr, the longest tail whose encoding fits in max; with no tail fitting,
// the first and the last element.
func thinArray(arr *[]any, encode func() (string, error), max int) (string, bool) {
	all := *arr
	lo, hi := 1, len(all)-1 // tail length
	best := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		*arr = append([]any{all[0]}, all[len(all)-mid:]...)
		enc, err := encode()
		if err != nil {
			return "", false
		}
		if len(enc) <= max {
			best, lo = enc, mid+1
		} else {
			hi = mid - 1
		}
	}
	if best == "" {
		*arr = []any{all[0], all[len(all)-1]}
		enc, err := encode()
		if err != nil {
			return "", false
		}
		best = enc
	}
	return best, true
}

// cut keeps the head of s and says how much was left out, in lim characters at most, so a text clipped once is
// not clipped again.
func cut(s string, lim int) string {
	total := utf8.RuneCountInString(s)
	noteFor := func(keep int) string { return fmt.Sprintf(" … [ego kept %d of %d characters]", keep, total) }
	keep := lim
	for range 4 { // the note's length depends on keep and keep on the note's length; it settles in two rounds
		k := lim - utf8.RuneCountInString(noteFor(keep))
		if k == keep {
			break
		}
		keep = k
	}
	if n := utf8.RuneCountInString(noteFor(keep)); keep+n > lim {
		keep = lim - n // a smaller keep never has a longer note
	}
	note := noteFor(keep)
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
