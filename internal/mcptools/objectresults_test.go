package mcptools

import (
	"encoding/json"
	"testing"
)

func TestAsObject(t *testing.T) {
	type row struct {
		A int `json:"a"`
	}
	var nilList []row
	for _, c := range []struct {
		in   any
		want string
	}{
		{[]row{{1}}, `{"items":[{"a":1}]}`},
		{[]row{}, `{"items":[]}`},
		{nilList, `{"items":[]}`},
		{row{2}, `{"a":2}`},
		{map[string]string{"b": "c"}, `{"b":"c"}`},
		{3, `{"value":3}`},
		{"x", `{"value":"x"}`},
	} {
		got, err := json.Marshal(asObject(c.in))
		if err != nil || string(got) != c.want {
			t.Errorf("asObject(%#v) = %s, %v, want %s", c.in, got, err, c.want)
		}
	}
}
