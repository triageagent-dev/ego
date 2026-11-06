package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"testing/fstest"
	"time"
)

const extSecret = "0123456789abcdef0123456789abcdef"

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func same(t *testing.T, want, got any, what string) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		t.Errorf("%s: want %v, got %v", what, want, got)
	}
}

// extServer wires an extension the way Serve does: the open side on top, everything else behind the login and the
// role resolution.
func extServer(t *testing.T, mk func(host **Host) *Extension, defaultRole Role) (*httptest.Server, *Host) {
	t.Helper()
	var host *Host
	ext := mk(&host)
	must(t, ext.check())
	roles, err := NewRoleStore(nil, defaultRole, nil)
	must(t, err)
	host = &Host{secret: extSecret, roles: roles}
	mux := http.NewServeMux()
	ext.mountGated(mux)
	top := http.NewServeMux()
	ext.mountOpen(top)
	top.Handle("/", requireSession(extSecret, nil, nil, withRole(roles, "", nil, mux.ServeHTTP)))
	srv := httptest.NewServer(top)
	t.Cleanup(srv.Close)
	return srv, host
}

func testExtension(host **Host) *Extension {
	return &Extension{
		Name: "test",
		Open: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/login":
				(*host).StartSession(w, r.URL.Query().Get("as"))
			case "/who":
				if u, ok := (*host).Identity(r); ok {
					_, _ = w.Write([]byte(u))
				} else {
					_, _ = w.Write([]byte("nobody"))
				}
			}
		}),
		OpenPaths: []string{"/login", "/who"},
		Gated: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a := (*host).Access(r)
			_ = json.NewEncoder(w).Encode(map[string]any{"role": a.Role, "admin": a.Admin})
		}),
		GatedPaths: []string{"/console/"},
		Panels: []Panel{
			{ID: "home", Label: "Home", Script: "home.js"},
			{ID: "keys", Label: "Keys", Script: "keys.js", Group: "admin", Admin: true},
		},
		Assets:  fstest.MapFS{"home.js": {Data: []byte("export default () => {}")}, "keys.js": {Data: []byte("export default () => {}")}},
		Landing: "keys",
		First:   true,
		Lift:    []string{"usage"},
	}
}

func get(t *testing.T, srv *httptest.Server, path string, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
	must(t, err)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	must(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func sessionOf(t *testing.T, resp *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatal("no session cookie set")
	return nil
}

// The sign-in side answers a stranger; everything else does not, and a session the host started opens it.
func TestExtensionOpenAndGatedPaths(t *testing.T) {
	srv, _ := extServer(t, testExtension, RoleViewer)

	same(t, http.StatusOK, get(t, srv, "/who").StatusCode, "open path")
	same(t, http.StatusFound, get(t, srv, "/console/x").StatusCode, "a page redirects to the login")
	same(t, http.StatusUnauthorized, get(t, srv, "/api/ext/panels").StatusCode, "panels without a session")
	same(t, http.StatusFound, get(t, srv, "/ext/home.js").StatusCode, "assets without a session")

	cookie := sessionOf(t, get(t, srv, "/login?as=accounts:u1"))
	resp := get(t, srv, "/console/x", cookie)
	same(t, http.StatusOK, resp.StatusCode, "gated path with a session")
	var body map[string]any
	must(t, json.NewDecoder(resp.Body).Decode(&body))
	same(t, "viewer", body["role"], "role")
	same(t, false, body["admin"], "admin")
	same(t, http.StatusOK, get(t, srv, "/ext/home.js", cookie).StatusCode, "assets with a session")

	who, err := io.ReadAll(get(t, srv, "/who", cookie).Body)
	must(t, err)
	same(t, "accounts:u1", string(who), "identity on an open path")
}

// An admin-only panel is not listed to anyone else, and a role binding the host writes decides who is an admin.
func TestExtensionPanelsFollowTheRole(t *testing.T) {
	srv, host := extServer(t, testExtension, RoleViewer)
	_, err := host.Roles().Upsert(RoleBinding{SubjectType: "user", Subject: "accounts:boss", Role: RoleAdmin})
	must(t, err)

	list := func(user string) []string {
		cookie := sessionOf(t, get(t, srv, "/login?as="+user))
		resp := get(t, srv, "/api/ext/panels", cookie)
		same(t, http.StatusOK, resp.StatusCode, "panels")
		var out struct{ Panels []Panel }
		must(t, json.NewDecoder(resp.Body).Decode(&out))
		var ids []string
		for _, p := range out.Panels {
			ids = append(ids, p.ID)
		}
		return ids
	}
	// The landing panel is named only to a person who may see it.
	landing := func(user string) any {
		cookie := sessionOf(t, get(t, srv, "/login?as="+user))
		var out map[string]any
		must(t, json.NewDecoder(get(t, srv, "/api/ext/panels", cookie).Body).Decode(&out))
		same(t, true, out["first"], "first")
		same(t, []any{"usage"}, out["lift"], "lift")
		return out["landing"]
	}
	same(t, "", landing("accounts:someone"), "landing for a viewer, who may not see it")
	same(t, "keys", landing("accounts:boss"), "landing for an admin")
	same(t, []string{"home"}, list("accounts:someone"), "a viewer's panels")
	same(t, []string{"home", "keys"}, list("accounts:boss"), "an admin's panels")
}

// A person no binding covers is refused when the default is none: the extension adds no way in.
func TestExtensionHonoursNoDefaultRole(t *testing.T) {
	srv, _ := extServer(t, testExtension, RoleNone)
	cookie := sessionOf(t, get(t, srv, "/login?as=accounts:stranger"))
	same(t, http.StatusForbidden, get(t, srv, "/console/x", cookie).StatusCode, "gated")
	same(t, http.StatusForbidden, get(t, srv, "/api/ext/panels", cookie).StatusCode, "panels")
}

// Access on a request that never went through the login is no access, not ego's open default.
func TestExtensionAccessWithoutLoginIsNone(t *testing.T) {
	h := &Host{secret: extSecret}
	a := h.Access(httptest.NewRequest(http.MethodGet, "/", nil))
	same(t, RoleNone, a.Role, "role")
	same(t, false, a.Admin, "admin")
}

func TestExtensionChecks(t *testing.T) {
	assets := fstest.MapFS{"a.js": {Data: []byte("x")}}
	bad := map[string]*Extension{
		"open without paths":   {Name: "x", Open: http.NotFoundHandler()},
		"paths without gated":  {Name: "x", GatedPaths: []string{"/a/"}},
		"panel without script": {Name: "x", Assets: assets, Panels: []Panel{{ID: "a", Label: "A"}}},
		"missing script":       {Name: "x", Assets: assets, Panels: []Panel{{ID: "a", Label: "A", Script: "b.js"}}},
		"link-hostile id":      {Name: "x", Assets: assets, Panels: []Panel{{ID: "a/b", Label: "A", Script: "a.js"}}},
		"duplicate id":         {Name: "x", Assets: assets, Panels: []Panel{{ID: "a", Label: "A", Script: "a.js"}, {ID: "a", Label: "B", Script: "a.js"}}},
		"ego's own path":       {Name: "x", Gated: http.NotFoundHandler(), GatedPaths: []string{"/api/ext/x"}},
		"the assets path":      {Name: "x", Open: http.NotFoundHandler(), OpenPaths: []string{"/ext/x"}},
		"scripts, no assets":   {Name: "x", Panels: []Panel{{ID: "a", Label: "A", Script: "a.js"}}},
		"landing is no panel":  {Name: "x", Assets: assets, Landing: "b", Panels: []Panel{{ID: "a", Label: "A", Script: "a.js"}}},
	}
	for name, ext := range bad {
		if ext.check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := &Extension{Name: "x", Assets: assets, Panels: []Panel{{ID: "a", Label: "A", Script: "a.js"}}}
	must(t, ok.check())
}

// The session reports when it started, and ending every session of a person stops the ones they hold.
func TestExtensionSessionStartAndEndAll(t *testing.T) {
	revoked, err := newRevocations(nil)
	must(t, err)
	h := &Host{secret: extSecret, revoked: revoked}
	rec := httptest.NewRecorder()
	h.StartSession(rec, "accounts:u9")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(sessionOf(t, rec.Result()))

	name, started, ok := h.Session(req)
	same(t, true, ok, "a fresh session")
	same(t, "accounts:u9", name, "username")
	if d := time.Since(started); d < 0 || d > 5*time.Second {
		t.Errorf("started %v ago", d)
	}

	time.Sleep(1100 * time.Millisecond) // the cutoff is in whole seconds
	must(t, h.EndAllSessions("accounts:u9"))
	_, _, ok = h.Session(req)
	same(t, false, ok, "the session after ending all")

	time.Sleep(1100 * time.Millisecond)
	again := httptest.NewRecorder()
	h.StartSession(again, "accounts:u9")
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.AddCookie(sessionOf(t, again.Result()))
	_, _, ok = h.Session(req2)
	same(t, true, ok, "a session started after")
}

// The host may name a signed-in person for the account chip; anyone it has no name for stays the username.
func TestExtensionDisplayNameInAuthMe(t *testing.T) {
	must(t, UseExtension(&Extension{Name: "t", Display: func(u string) string {
		if u == "accounts:u1" {
			return "Ann"
		}
		return ""
	}}))
	t.Cleanup(func() { _ = UseExtension(nil) })
	h := authMeHandler(extSecret, nil, nil, nil, "")
	me := func(user string) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: mintSessionCookie(user, extSecret)})
		rec := httptest.NewRecorder()
		h(rec, req)
		var out map[string]any
		must(t, json.NewDecoder(rec.Body).Decode(&out))
		return out
	}
	a := me("accounts:u1")
	same(t, "Ann", a["name"], "named person")
	same(t, "accounts:u1", a["username"], "username kept")
	if _, ok := me("accounts:u2")["name"]; ok {
		t.Error("a person the host has no name for got one")
	}
}
