package api

import (
	"path/filepath"
	"testing"
	"time"
)

// reportOf is one program's report of a session: its service, and calls as {offset ms, duration ms, input, output}.
func reportOf(service, idAttr, session, spanPrefix string, at int64, calls ...[4]int) map[string]any {
	str := func(k, v string) any { return map[string]any{"key": k, "value": map[string]any{"stringValue": v}} }
	num := func(k string, n int) any {
		return map[string]any{"key": k, "value": map[string]any{"intValue": strconvI(int64(n))}}
	}
	resource := []any{str("service.name", service)}
	var spans []any
	for i, c := range calls {
		attrs := []any{str("gen_ai.request.model", "m"), str("gen_ai.agent.name", service), num("gen_ai.usage.input_tokens", c[2]), num("gen_ai.usage.output_tokens", c[3])}
		if idAttr == genAIConversationID {
			attrs = append(attrs, str(idAttr, session), str(traceThreadAttr, "listed-"+session))
		}
		start := at + int64(c[0])
		spans = append(spans, map[string]any{
			"traceId": spanPrefix + "00000000000000000000000000" + strconvI(int64(i+10)), "spanId": spanPrefix + "0000000000" + strconvI(int64(i+10)), "name": "chat m",
			"startTimeUnixNano": strconvI(start * 1_000_000), "endTimeUnixNano": strconvI((start + int64(c[1])) * 1_000_000), "attributes": attrs,
		})
	}
	if idAttr == threadAttr {
		resource = append(resource, str(idAttr, session))
	}
	return map[string]any{"resourceSpans": []any{map[string]any{
		"resource": map[string]any{"attributes": resource}, "scopeSpans": []any{map[string]any{"spans": spans}},
	}}}
}

func TestASessionReportedByTwoProgramsIsCountedOnce(t *testing.T) {
	at := time.Now().Add(-time.Hour).UnixMilli()
	// The caller reports two requests; the agent the model calls within them, three in all, as its clock has it.
	caller := reportOf("caller", genAIConversationID, "s-1", "aaaa", at, [4]int{0, 5000, 300, 30}, [4]int{6000, 3000, 200, 20})
	agent := reportOf("agent", threadAttr, "s-1", "bbbb", at, [4]int{-40, 2000, 100, 10}, [4]int{2500, 2000, 200, 20}, [4]int{6100, 2500, 200, 20})
	other := reportOf("agent", threadAttr, "s-2", "cccc", at, [4]int{100, 1000, 7, 1})
	later := reportOf("agent", threadAttr, "s-1", "dddd", at, [4]int{60000, 1000, 50, 5})
	more := reportOf("agent", threadAttr, "s-1", "eeee", at, [4]int{100, 1000, 9000, 5})
	for name, c := range map[string]struct {
		reports   []map[string]any
		calls, in int64
		// left is the calls counted once the caller's report is removed; 0 leaves it.
		left int64
	}{
		"caller first":                         {[]map[string]any{caller, agent}, 2, 500, 3},
		"agent first":                          {[]map[string]any{agent, caller}, 2, 500, 3},
		"only the agent":                       {[]map[string]any{agent}, 3, 500, 0},
		"only the caller":                      {[]map[string]any{caller}, 2, 500, 0},
		"another session":                      {[]map[string]any{caller, other}, 3, 507, 0},
		"a call outside the caller's requests": {[]map[string]any{caller, later}, 3, 550, 0},
		"more tokens than the caller reports":  {[]map[string]any{caller, more}, 3, 9500, 0},
	} {
		t.Run(name, func(t *testing.T) {
			archive, err := NewSQLiteStore(filepath.Join(t.TempDir(), "o.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer archive.Close()
			store := NewSessionStoreWithArchive(nil, archive, SessionLimits{})
			for _, r := range c.reports {
				store.Ingest(r)
				if err := store.flushUsage(); err != nil {
					t.Fatal(err)
				}
			}
			if calls, in, _ := ledgerTotals(t, archive); calls != c.calls || in != c.in {
				t.Errorf("counted %d calls with %d input tokens, want %d with %d", calls, in, c.calls, c.in)
			}
			if c.left == 0 {
				return
			}
			if _, err := archive.db.Exec(`DELETE FROM llm_calls WHERE service = 'caller'`); err != nil {
				t.Fatal(err)
			}
			if calls, in, _ := ledgerTotals(t, archive); calls != c.left || in != 500 {
				t.Errorf("without the caller's report: %d calls with %d input tokens, want %d with 500", calls, in, c.left)
			}
		})
	}
}
