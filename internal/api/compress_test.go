package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompressAPI(t *testing.T) {
	body := `{"data":"` + strings.Repeat("run ", 500) + `"}`
	h := compressAPI(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/page" {
			w.Header().Set("Content-Type", "text/html")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		if r.URL.Path == "/api/missing" {
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, body)
	}))
	for _, c := range []struct {
		method, path, accept string
		packed               bool
	}{
		{"GET", "/api/runs", "gzip, deflate, br", true},
		{"GET", "/api/runs", "br", false},
		{"GET", "/api/runs", "gzip;q=0", false},
		{"GET", "/api/runs", "", false},
		{"POST", "/api/runs", "gzip", false},
		{"GET", "/api/page", "gzip", false},
		{"GET", "/api/missing", "gzip", false},
		{"GET", "/runs", "gzip", false},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		r.Header.Set("Accept-Encoding", c.accept)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if packed := w.Header().Get("Content-Encoding") == "gzip"; packed != c.packed {
			t.Errorf("%s %s accepting %q: compressed %v, want %v", c.method, c.path, c.accept, packed, c.packed)
			continue
		}
		got := w.Body.String()
		if c.packed {
			if w.Body.Len() >= len(body)/4 {
				t.Errorf("%s %s: %d bytes of %d", c.method, c.path, w.Body.Len(), len(body))
			}
			zr, err := gzip.NewReader(w.Body)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(zr)
			if err != nil {
				t.Fatal(err)
			}
			got = string(b)
		}
		if got != body {
			t.Errorf("%s %s accepting %q: the body changed", c.method, c.path, c.accept)
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for _, c := range []struct {
		headers []string
		want    bool
	}{
		{[]string{"gzip, deflate, br"}, true},
		{[]string{"br", "GZIP"}, true},
		{[]string{"gzip ; q=1"}, true},
		{[]string{"gzip;q=0.5"}, true},
		{[]string{"gzip;q=0"}, false},
		{[]string{"gzip; q=0.000"}, false},
		{[]string{"br"}, false},
		{nil, false},
	} {
		r := httptest.NewRequest("GET", "/api/runs", nil)
		for _, h := range c.headers {
			r.Header.Add("Accept-Encoding", h)
		}
		if got := acceptsGzip(r); got != c.want {
			t.Errorf("%q: %v, want %v", c.headers, got, c.want)
		}
	}
}
