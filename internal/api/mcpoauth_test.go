package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const signInSecret = "0123456789abcdef0123456789abcdef-sign-in"

// signInServer is an ego with GitHub sign-in as Serve mounts it, as far as MCP sign-in goes.
type signInServer struct {
	t       *testing.T
	srv     *httptest.Server
	az      *mcpAuthorizer
	roles   *RoleStore
	revoked *revocations
	archive *SQLiteStore
	cfg     *GitHubOAuthConfig
	now     time.Time
}

func newSignInServer(t *testing.T, bindings ...RoleBinding) *signInServer {
	t.Helper()
	archive, err := NewSQLiteStore(filepath.Join(t.TempDir(), "signin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { archive.Close() })
	s := &signInServer{t: t, archive: archive, now: time.Now()}
	if s.revoked, err = newRevocations(archive); err != nil {
		t.Fatal(err)
	}
	if s.roles, err = NewRoleStore(archive, RoleNone, []string{"ann"}); err != nil {
		t.Fatal(err)
	}
	for _, b := range bindings {
		if _, err := s.roles.Upsert(b); err != nil {
			t.Fatal(err)
		}
	}
	top := http.NewServeMux()
	var handler http.Handler
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(s.srv.Close)
	s.cfg = &GitHubOAuthConfig{ClientID: "gh", ClientSecret: "ghs", Org: "acme", SessionSecret: signInSecret, PublicURL: s.srv.URL,
		MCPRedirectURIs: []string{hostedRedirect}}
	if s.az, err = newMCPAuthorizer(s.cfg, s.roles, s.revoked, archive); err != nil {
		t.Fatal(err)
	}
	s.az.now = func() time.Time { return s.now }
	s.az.register(top)
	store := NewSessionStore(nil)
	backend := newMCPBackend(store, archive, nil, s.roles)
	backend.signIns = s.az
	top.Handle(mcpPath, mcpRoute(signInSecret, nil, s.roles, "acme", nil, s.revoked, backend, s.az))
	handler = securityHeaders(signedInOriginGuard("", top))
	return s
}

type reply struct {
	status int
	header http.Header
	body   string
}

func (r reply) json(t *testing.T) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(r.body), &out); err != nil {
		t.Fatalf("not JSON (%d): %s", r.status, r.body)
	}
	return out
}

func (s *signInServer) do(method, path string, body string, headers map[string]string) reply {
	s.t.Helper()
	req, err := http.NewRequest(method, s.srv.URL+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header, string(raw)}
}

func (s *signInServer) session(user string) string {
	s.roles.setTeams(user, nil)
	s.roles.signedIn(user)
	return sessionCookieName + "=" + mintSessionCookie(user, signInSecret)
}

const testVerifier = "verifier-verifier-verifier-verifier-verifier-1234"

func challengeOf(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

const (
	testRedirect = "http://localhost:33123/callback"
	// hostedRedirect stands for a hosted app's callback that the operator listed.
	hostedRedirect = "https://app.example/mcp/callback"
)

func (s *signInServer) registerClient(redirect string) string {
	s.t.Helper()
	body, _ := json.Marshal(map[string]any{"client_name": "Test App", "redirect_uris": []string{redirect}})
	r := s.do("POST", "/register", string(body), map[string]string{"Content-Type": "application/json"})
	if r.status != http.StatusCreated {
		s.t.Fatalf("register = %d %s", r.status, r.body)
	}
	return r.json(s.t)["client_id"].(string)
}

func authQuery(client, redirect, scope string) url.Values {
	q := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect}, "state": {"st-1"},
		"code_challenge": {challengeOf(testVerifier)}, "code_challenge_method": {"S256"}}
	if scope != "" {
		q.Set("scope", scope)
	}
	return q
}

// authorize is the browser arriving at /authorize with the session cookie: the consent page.
func (s *signInServer) authorize(cookie, client, redirect, scope string) reply {
	s.t.Helper()
	return s.do("GET", "/authorize?"+authQuery(client, redirect, scope).Encode(), "", map[string]string{"Cookie": cookie})
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([a-z_]+)" value="([^"]*)">`)

// consentForm is what the consent page would post.
func consentForm(t *testing.T, page reply) url.Values {
	t.Helper()
	if page.status != http.StatusOK {
		t.Fatalf("consent page = %d %s", page.status, page.body)
	}
	form := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(page.body, -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}
	return form
}

// decide posts the person's answer on the consent page, from this server's own page.
func (s *signInServer) decide(cookie string, form url.Values, decision string) reply {
	s.t.Helper()
	form.Set("decision", decision)
	return s.do("POST", "/authorize", form.Encode(), map[string]string{"Cookie": cookie, "Origin": s.srv.URL,
		"Content-Type": "application/x-www-form-urlencoded"})
}

// approve is the person allowing the app on the consent page.
func (s *signInServer) approve(cookie, client, redirect, scope string) reply {
	s.t.Helper()
	return s.decide(cookie, consentForm(s.t, s.authorize(cookie, client, redirect, scope)), "allow")
}

// codeFor signs user in as far as the code.
func (s *signInServer) codeFor(cookie, client string) string {
	s.t.Helper()
	return s.codeWithScope(cookie, client, "")
}

func (s *signInServer) codeWithScope(cookie, client, scope string) string {
	s.t.Helper()
	r := s.approve(cookie, client, testRedirect, scope)
	loc, err := url.Parse(r.header.Get("Location"))
	if err != nil || r.status != http.StatusFound || loc.Query().Get("code") == "" || loc.Query().Get("state") != "st-1" {
		s.t.Fatalf("authorize = %d %q %s", r.status, r.header.Get("Location"), r.body)
	}
	return loc.Query().Get("code")
}

func (s *signInServer) token(form url.Values) reply {
	s.t.Helper()
	return s.do("POST", "/token", form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

type signIn struct{ client, access, refresh, scope string }

// signInAs runs the whole flow for user.
func (s *signInServer) signInAs(user string) signIn {
	s.t.Helper()
	return s.signInWithScope(user, "")
}

func (s *signInServer) signInWithScope(user, scope string) signIn {
	s.t.Helper()
	client := s.registerClient(testRedirect)
	code := s.codeWithScope(s.session(user), client, scope)
	t := s.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {testVerifier},
		"client_id": {client}, "redirect_uri": {testRedirect}, "resource": {s.srv.URL + "/mcp"}})
	if t.status != 200 || t.header.Get("Cache-Control") != "no-store" {
		s.t.Fatalf("token = %d %s", t.status, t.body)
	}
	m := t.json(s.t)
	return signIn{client: client, access: m["access_token"].(string), refresh: m["refresh_token"].(string), scope: m["scope"].(string)}
}

func (s *signInServer) mcp(token, method, params string) reply {
	s.t.Helper()
	if params == "" {
		params = "{}"
	}
	h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return s.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`, h)
}

// adminTool calls a tool only an admin may use and reports whether it answered.
func (s *signInServer) adminTool(token string) bool {
	r := s.mcp(token, "tools/call", `{"name":"list_role_bindings","arguments":{}}`)
	return r.status == 200 && !strings.Contains(r.body, `"isError":true`)
}

func (s *signInServer) refresh(in signIn) reply {
	return s.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {in.refresh}, "client_id": {in.client}})
}

func TestMCPSignInDiscovery(t *testing.T) {
	s := newSignInServer(t)
	r := s.mcp("", "tools/list", "")
	// The standard's parameter, and the words the Triage core answers with.
	want := `Bearer realm="` + s.srv.URL + `", resource_metadata="` + s.srv.URL + `/.well-known/oauth-protected-resource/mcp", resource_metadata_uri="` +
		s.srv.URL + `/.well-known/oauth-authorization-server"`
	if r.status != 401 || r.header.Get("WWW-Authenticate") != want {
		t.Fatalf("without a token: %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		m := s.do("GET", p, "", nil).json(t)
		if m["resource"] != s.srv.URL+"/mcp" || m["authorization_servers"].([]any)[0] != s.srv.URL {
			t.Errorf("%s = %v", p, m)
		}
	}
	m := s.do("GET", "/.well-known/oauth-authorization-server", "", nil).json(t)
	for k, v := range map[string]string{"issuer": "", "authorization_endpoint": "/authorize", "token_endpoint": "/token", "registration_endpoint": "/register"} {
		if m[k] != s.srv.URL+v {
			t.Errorf("metadata %s = %v", k, m[k])
		}
	}
}

func TestMCPSignInEndToEnd(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	in := s.signInAs("bob")
	if in.scope != "ego:mcp.read ego:mcp.write" || !strings.HasPrefix(in.access, "egoa_") {
		t.Fatalf("sign-in = %+v", in)
	}
	if r := s.mcp(in.access, "tools/list", ""); r.status != 200 || !strings.Contains(r.body, "get_findings") {
		t.Fatalf("tools/list = %d %s", r.status, r.body)
	}
	// The token opens /mcp only; a refresh token opens nothing.
	if r := s.mcp(in.refresh, "tools/list", ""); r.status != 401 {
		t.Errorf("a refresh token as a bearer = %d", r.status)
	}
	if r := s.mcp("egoa_forged", "tools/list", ""); r.status != 401 || !strings.Contains(r.header.Get("WWW-Authenticate"), "invalid_token") ||
		!strings.Contains(r.header.Get("WWW-Authenticate"), `resource_metadata="`+s.srv.URL+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Errorf("a made-up token = %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	// An access token ends after an hour; the refresh gives a new pair.
	s.now = s.now.Add(61 * time.Minute)
	if r := s.mcp(in.access, "tools/list", ""); r.status != 401 {
		t.Errorf("an expired access token = %d", r.status)
	}
	next := s.refresh(in)
	if next.status != 200 {
		t.Fatalf("refresh = %d %s", next.status, next.body)
	}
	m := next.json(t)
	newer := signIn{client: in.client, access: m["access_token"].(string), refresh: m["refresh_token"].(string)}
	if r := s.mcp(newer.access, "tools/list", ""); r.status != 200 {
		t.Fatalf("the new access token = %d %s", r.status, r.body)
	}
	// Using the replaced refresh token again ends the whole sign-in.
	if r := s.refresh(in); r.status != 400 {
		t.Errorf("a reused refresh token = %d %s", r.status, r.body)
	}
	if r := s.mcp(newer.access, "tools/list", ""); r.status != 401 {
		t.Errorf("after reuse the access token still works: %d", r.status)
	}
	if r := s.refresh(newer); r.status != 400 {
		t.Errorf("after reuse the sign-in still refreshes: %d", r.status)
	}
}

func TestMCPSignInSurvivesARestartAndKeepsNoToken(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	in := s.signInAs("bob")
	again, err := newMCPAuthorizer(s.cfg, s.roles, s.revoked, s.archive)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := again.identify(in.access); !ok || id.Username != "bob" {
		t.Errorf("after a restart: %+v %v", id, ok)
	}
	var stored string
	if err := s.archive.db.QueryRow(`SELECT data FROM mcp_grants`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, in.access) || strings.Contains(stored, in.refresh) {
		t.Error("a token is stored as it is")
	}
}

func TestMCPSignInEndsWhenAccessDoes(t *testing.T) {
	binding := RoleBinding{ID: "bob-binding", SubjectType: "user", Subject: "bob", Role: RoleMember}
	t.Run("role binding removed", func(t *testing.T) {
		s := newSignInServer(t, binding)
		in := s.signInAs("bob")
		if _, err := s.roles.Delete("bob-binding"); err != nil {
			t.Fatal(err)
		}
		if r := s.mcp(in.access, "tools/list", ""); r.status != 403 {
			t.Errorf("call = %d %s", r.status, r.body)
		}
		if r := s.refresh(in); r.status != 400 {
			t.Errorf("refresh = %d %s", r.status, r.body)
		}
	})
	t.Run("person revoked", func(t *testing.T) {
		s := newSignInServer(t, binding)
		in := s.signInAs("bob")
		if err := s.revoked.RevokeSubject("bob", time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if r := s.mcp(in.access, "tools/list", ""); r.status != 401 {
			t.Errorf("call = %d", r.status)
		}
		if r := s.refresh(in); r.status != 400 {
			t.Errorf("refresh = %d %s", r.status, r.body)
		}
	})
	t.Run("sign-in too old", func(t *testing.T) {
		s := newSignInServer(t, binding)
		in := s.signInAs("bob")
		s.now = s.now.Add(DefaultMCPSignInTTL + time.Minute)
		if r := s.refresh(in); r.status != 400 {
			t.Errorf("refresh = %d %s", r.status, r.body)
		}
	})
}

// A hosted app calls /mcp from its own servers and may name its website as Origin: it must get the 401 that starts
// the sign-in, then its answers, never a 403. A call with a cookie is still held to this server's origin.
func TestMCPSignInHostedAppOrigin(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	call := func(headers map[string]string) reply {
		h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Origin": "https://www.cursor.com"}
		for k, v := range headers {
			h[k] = v
		}
		return s.do("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, h)
	}
	if r := call(nil); r.status != 401 || !strings.Contains(r.header.Get("WWW-Authenticate"), "resource_metadata_uri=") {
		t.Errorf("without a token = %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	in := s.signInAs("bob")
	if r := call(map[string]string{"Authorization": "Bearer " + in.access}); r.status != 200 {
		t.Errorf("with the token = %d %s", r.status, r.body)
	}
	if r := call(map[string]string{"Cookie": s.session("bob")}); r.status != 403 {
		t.Errorf("another site with the person's cookie = %d", r.status)
	}
	if r := s.do("POST", "/api/online/findings/sweep", "", map[string]string{"Origin": "https://www.cursor.com"}); r.status != 403 {
		t.Errorf("the exemption reaches past /mcp: %d", r.status)
	}
}

func TestMCPSignInRedirects(t *testing.T) {
	s := newSignInServer(t)
	for uri, want := range map[string]bool{
		"http://localhost:1234/cb":                      true,
		"http://127.0.0.1:9/cb":                         true,
		"https://localhost:9/cb":                        true,
		"http://[::1]:9/cb":                             true,
		"cursor://anysphere.cursor-mcp/oauth/callback":  true,
		"some-editor://host/callback":                   true,
		hostedRedirect:                                  true,
		"https://evil.example/cb":                       false,
		"https://app.example.evil.example/mcp/callback": false,
		hostedRedirect + "?x=1":                         false,
		"https://app.example:444/mcp/callback":          false,
		"https://app.example/other":                     false,
		"http://app.example/mcp/callback":               false,
		"http://localhost.evil.example/cb":              false,
		"http://localhost@evil.example/cb":              false,
		"javascript:alert(1)":                           false,
		"data:text/html,x":                              false,
		"microsoft-edge:https://evil.example/cb":        false,
		"com.example.app:/callback":                     false,
		"javascript://x/alert(1)":                       false,
		"data://x/y":                                    false,
		"file://localhost/etc/passwd":                   false,
		"vbscript://x/y":                                false,
		"http://localhost:1/cb#frag":                    false,
		"/relative":                                     false,
		// A letter that folds to a listed host's, as it is and percent-encoded.
		"https://app.example\u0130/mcp/callback": false,
		"https://app.exampl%C4%B0/mcp/callback":  false,
	} {
		if got := s.az.redirectAllowed(uri); got != want {
			t.Errorf("redirectAllowed(%q) = %v", uri, got)
		}
	}
	// Without settings no hosted app may sign in: the code lists none.
	cfg := *s.cfg
	cfg.MCPRedirectURIs = nil
	bare, err := newMCPAuthorizer(&cfg, s.roles, s.revoked, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bare.redirectAllowed(hostedRedirect) {
		t.Error("a hosted callback was allowed with nothing listed")
	}
	// A registered client is sent only where it registered; on loopback the port may change.
	client := s.registerClient(testRedirect)
	cookie := s.session("ann")
	if r := s.approve(cookie, client, "http://localhost:40000/callback", ""); r.status != 302 {
		t.Errorf("another port = %d %s", r.status, r.body)
	}
	for _, other := range []string{"http://localhost:33123/other", "cursor://x/callback", "https://evil.example/cb"} {
		if r := s.authorize(cookie, client, other, ""); r.status != 400 || r.header.Get("Location") != "" {
			t.Errorf("%s = %d %q", other, r.status, r.header.Get("Location"))
		}
	}
	body := `{"redirect_uris":["https://evil.example/cb"]}`
	if r := s.do("POST", "/register", body, nil); r.status != 400 {
		t.Errorf("registering a stranger's callback = %d", r.status)
	}
}

func TestMCPSignInCodeIsSingleUseAndBound(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	code := func() (string, string) {
		client := s.registerClient(testRedirect)
		return s.codeFor(s.session("bob"), client), client
	}
	form := func(c, client string) url.Values {
		return url.Values{"grant_type": {"authorization_code"}, "code": {c}, "code_verifier": {testVerifier}, "client_id": {client}, "redirect_uri": {testRedirect}}
	}
	for name, change := range map[string][2]string{
		"wrong verifier": {"code_verifier", strings.Repeat("z", 50)},
		"no verifier":    {"code_verifier", ""},
		"another client": {"client_id", "mcpc-other"},
		"another uri":    {"redirect_uri", "http://localhost:1/callback"},
		"another server": {"resource", "https://other.example/mcp"},
	} {
		c, client := code()
		f := form(c, client)
		f.Set(change[0], change[1])
		if r := s.token(f); r.status != 400 {
			t.Errorf("%s = %d %s", name, r.status, r.body)
		}
	}
	// A client may leave client_id out of the exchange, as Triage lets it.
	c, client := code()
	bare := form(c, client)
	bare.Del("client_id")
	if r := s.token(bare); r.status != 200 {
		t.Errorf("without client_id = %d %s", r.status, r.body)
	}
	c, client = code()
	if r := s.token(form(c, client)); r.status != 200 {
		t.Fatalf("redeem = %d %s", r.status, r.body)
	}
	if r := s.token(form(c, client)); r.status != 400 {
		t.Errorf("a code used twice = %d", r.status)
	}
	c, client = code()
	s.now = s.now.Add(mcpCodeTTL + time.Second)
	if r := s.token(form(c, client)); r.status != 400 {
		t.Errorf("an old code = %d", r.status)
	}
}

// One person, or one caller behind the gateway everybody shares, cannot hold up the others' sign-in: codes are
// bounded per person, and a flood of registrations only pushes old clients out, which are still let in.
func TestMCPSignInCannotBeHeldUpByOneCaller(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "vic", Role: RoleViewer})
	client := s.registerClient(testRedirect)
	vic := s.session("vic")
	taken := 0
	for i := 0; i < maxMCPCodesPerUser+5; i++ {
		if r := s.approve(vic, client, testRedirect, ""); r.status == 302 {
			taken++
		} else if r.status != 429 {
			t.Fatalf("code %d = %d %s", i, r.status, r.body)
		}
	}
	if taken != maxMCPCodesPerUser {
		t.Errorf("one person took %d codes, want %d", taken, maxMCPCodesPerUser)
	}
	if code := s.codeFor(s.session("ann"), client); code == "" {
		t.Error("another person could not sign in")
	}
	for i := 0; i < maxMCPClients+50; i++ {
		if r := s.do("POST", "/register", `{"client_name":"flood","redirect_uris":["http://localhost:1/cb"]}`, nil); r.status != 201 {
			t.Fatalf("registration %d = %d", i, r.status)
		}
	}
	if len(s.az.clients) > maxMCPClients {
		t.Errorf("%d clients kept", len(s.az.clients))
	}
	// The first client was pushed out by the flood and still signs in.
	if code := s.codeFor(s.session("ann"), client); code == "" {
		t.Error("a pushed-out client could not sign in")
	}
}

func TestMCPSignInOff(t *testing.T) {
	cfg := &GitHubOAuthConfig{SessionSecret: signInSecret, PublicURL: "https://ego.example", NoMCPSignIn: true}
	roles, err := NewRoleStore(nil, RoleNone, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*GitHubOAuthConfig{"turned off": cfg, "no GitHub sign-in": nil} {
		if az, err := newMCPAuthorizer(c, roles, nil, nil); az != nil || err != nil {
			t.Errorf("%s = %v, %v", name, az, err)
		}
	}
	bad := &GitHubOAuthConfig{SessionSecret: signInSecret, PublicURL: "https://ego.example", MCPRedirectURIs: []string{"http://example.com/cb"}}
	if _, err := newMCPAuthorizer(bad, roles, nil, nil); err == nil {
		t.Error("a callback that is not https was accepted")
	}
}

// A code allowed before a revocation, or before the person logged out, must not become a sign-in after it.
func TestMCPSignInCodeDiesWithTheSession(t *testing.T) {
	for name, cut := range map[string]func(s *signInServer, session string){
		"person revoked": func(s *signInServer, _ string) {
			if err := s.revoked.RevokeSubject("bob", time.Now()); err != nil {
				t.Fatal(err)
			}
		},
		"logged out": func(s *signInServer, cookie string) {
			tok, ok := parseToken(strings.TrimPrefix(cookie, sessionCookieName+"="), signInSecret)
			if !ok {
				t.Fatal("no session")
			}
			if err := s.revoked.RevokeToken(tok.ID, tok.Expiry); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
			cookie := s.session("bob")
			client := s.registerClient(testRedirect)
			code := s.codeFor(cookie, client)
			cut(s, cookie)
			// The code is traded in a later second than the revocation.
			s.now = s.now.Add(30 * time.Second)
			r := s.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {testVerifier}, "client_id": {client}})
			if r.status != 400 {
				t.Errorf("trading the code = %d %s", r.status, r.body)
			}
		})
	}
}

// An earlier refresh token ends the sign-in however many turns ago it was, and a forged one ends nothing.
func TestMCPSignInAnyEarlierRefreshTokenIsReuse(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	first := s.signInAs("bob")
	cur := first
	for i := 0; i < 40; i++ {
		m := s.refresh(cur).json(t)
		cur = signIn{client: cur.client, access: m["access_token"].(string), refresh: m["refresh_token"].(string)}
	}
	parts := strings.Split(first.refresh, "~")
	forged := signIn{client: cur.client, refresh: parts[0] + "~0~egoc_x~" + strings.Repeat("0", 64)}
	if r := s.refresh(forged); r.status != 400 {
		t.Errorf("a forged token = %d", r.status)
	}
	if r := s.mcp(cur.access, "tools/list", ""); r.status != 200 {
		t.Fatalf("a forged token ended the sign-in: %d", r.status)
	}
	if r := s.refresh(first); r.status != 400 {
		t.Errorf("the first token again = %d", r.status)
	}
	if r := s.mcp(cur.access, "tools/list", ""); r.status != 401 {
		t.Errorf("after reuse the access token still works: %d", r.status)
	}
}

// One sign-in is cut off by the id the audit line shows.
func TestMCPSignInRevokedByItsID(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	in := s.signInAs("bob")
	other := s.signInAs("bob")
	id, ok := s.az.identify(in.access)
	if !ok {
		t.Fatal("not signed in")
	}
	if err := s.revoked.RevokeToken(id.TokenID, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if r := s.mcp(in.access, "tools/list", ""); r.status != 401 {
		t.Errorf("revoked sign-in = %d", r.status)
	}
	if r := s.mcp(other.access, "tools/list", ""); r.status != 200 {
		t.Errorf("the other sign-in = %d", r.status)
	}
}

// Newer teams replace the ones a sign-in was made with: leaving the admin team must hold after the cache forgets.
func TestMCPSignInKeepsUpWithTeams(t *testing.T) {
	s := newSignInServer(t,
		RoleBinding{SubjectType: "user", Subject: "eve", Role: RoleViewer},
		RoleBinding{SubjectType: "team", Subject: "acme/admins", Role: RoleAdmin})
	s.roles.setTeams("eve", []string{"acme/admins"})
	cookie := sessionCookieName + "=" + mintSessionCookie("eve", signInSecret)
	client := s.registerClient(testRedirect)
	code := s.codeWithScope(cookie, client, "ego:mcp.read ego:mcp.write ego:mcp.admin")
	m := s.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {testVerifier}, "client_id": {client}}).json(t)
	access := m["access_token"].(string)
	if !s.adminTool(access) {
		t.Fatal("no admin to start with")
	}
	s.roles.setTeams("eve", []string{}) // a later sign-in finds eve outside the team
	s.roles.dropTeams("eve")            // and the cache forgets (it expired, or the server restarted)
	if s.adminTool(access) {
		t.Error("the old team membership came back")
	}
	again, err := newMCPAuthorizer(s.cfg, s.roles, s.revoked, s.archive)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := again.identify(access); !ok || len(id.Teams) != 0 {
		t.Errorf("after a restart: %v %+v", ok, id.Teams)
	}
}

// What a sign-in was allowed under still holds: a new session secret, another org or a callback no longer listed
// ends it, and a shorter life applies to it.
func TestMCPSignInEndsWithTheSettingsItWasMadeUnder(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	in := s.signInAs("bob")
	reload := func(change func(*GitHubOAuthConfig)) *mcpAuthorizer {
		cfg := *s.cfg
		change(&cfg)
		az, err := newMCPAuthorizer(&cfg, s.roles, s.revoked, s.archive)
		if err != nil {
			t.Fatal(err)
		}
		return az
	}
	if _, ok := reload(func(c *GitHubOAuthConfig) { c.SessionSecret = strings.Repeat("n", 40) }).identify(in.access); ok {
		t.Error("it survived a new session secret")
	}
	if _, ok := reload(func(*GitHubOAuthConfig) {}).identify(in.access); !ok {
		t.Fatal("unchanged settings ended it")
	}
	short := reload(func(c *GitHubOAuthConfig) { c.MCPSignInTTL = time.Hour })
	short.now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	short.mu.Lock()
	for _, g := range short.grants {
		if g.Expires > g.SignedIn+3600 {
			t.Errorf("a shorter life did not apply: %d", g.Expires-g.SignedIn)
		}
	}
	short.mu.Unlock()
	if _, ok := reload(func(c *GitHubOAuthConfig) { c.Org = "other-org" }).identify(in.access); ok {
		t.Error("it survived another org")
	}
	if n := rowCount(t, s.archive, `SELECT COUNT(*) FROM mcp_grants`); n != 0 {
		t.Errorf("%d ended sign-ins still stored", n)
	}
}

// Junk sent to the sign-in's other endpoints must not use up anybody's refresh or consent.
func TestMCPSignInCannotBeFloodedShut(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	in := s.signInAs("bob")
	for i := 0; i < 90; i++ {
		s.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"egor_junk"}})
		s.do("GET", "/authorize?junk=1", "", nil)
		s.do("POST", "/register", `{}`, nil)
	}
	if r := s.refresh(in); r.status != 200 {
		t.Errorf("a real refresh after the flood = %d %s", r.status, r.body)
	}
	if r := s.approve(s.session("bob"), "mcpc-known", testRedirect, ""); r.status != 302 {
		t.Errorf("a real authorization after the flood = %d", r.status)
	}
}

// The app acts with the person's own role, capped by the scope it asked for: admin tools only with ego:mcp.admin. A
// browser that is not signed in is sent to sign in with no return address kept.
func TestMCPSignInActsAsThePerson(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember},
		RoleBinding{SubjectType: "user", Subject: "vic", Role: RoleViewer})
	admin := s.signInWithScope("ann", "ego:mcp.read ego:mcp.write ego:mcp.admin") // the bootstrap admin
	if admin.scope != "ego:mcp.read ego:mcp.write ego:mcp.admin" || !s.adminTool(admin.access) {
		t.Errorf("an admin's app = %q", admin.scope)
	}
	if member := s.signInWithScope("bob", "ego:mcp.read ego:mcp.write ego:mcp.admin"); member.scope != "ego:mcp.read ego:mcp.write" || s.adminTool(member.access) {
		t.Errorf("a member's app = %q", member.scope)
	}
	if viewer := s.signInAs("vic"); viewer.scope != "ego:mcp.read" || s.adminTool(viewer.access) {
		t.Errorf("a viewer's app = %q", viewer.scope)
	}
	client := s.registerClient(testRedirect)
	if r := s.authorize(s.session("nobody"), client, testRedirect, ""); r.status != 403 || r.header.Get("Location") != "" {
		t.Errorf("somebody with no role = %d %q", r.status, r.header.Get("Location"))
	}
	r := s.authorize("", client, testRedirect, "")
	if r.status != 302 || r.header.Get("Location") != "/auth/login" || r.header.Get("Set-Cookie") != "" {
		t.Errorf("signed out = %d %q %q", r.status, r.header.Get("Location"), r.header.Get("Set-Cookie"))
	}
	if r := s.do("PUT", "/authorize", "", map[string]string{"Cookie": s.session("bob"), "Origin": s.srv.URL}); r.status != 405 {
		t.Errorf("PUT /authorize = %d", r.status)
	}
}

// Nothing but the person's click on Allow, on this server's page in their own session, issues a code: the page alone
// does not, a form made elsewhere does not, and Deny sends the app access_denied.
func TestMCPSignInNeedsThePersonsConsent(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	client := s.registerClient(testRedirect)
	cookie := s.session("bob")
	page := s.authorize(cookie, client, testRedirect, "")
	if page.status != 200 || page.header.Get("Location") != "" || !strings.Contains(page.body, "Test App") ||
		!strings.Contains(page.body, "http://localhost:33123") || !strings.Contains(page.header.Get("Content-Security-Policy"), "form-action 'self' http://localhost:33123") {
		t.Fatalf("consent page = %d %q %s", page.status, page.header.Get("Content-Security-Policy"), page.body)
	}
	form := consentForm(t, page)
	// The same form under another person's session, or with a field changed, is refused.
	if r := s.decide(s.session("ann"), form, "allow"); r.status != 403 || r.header.Get("Location") != "" {
		t.Errorf("another session = %d %q", r.status, r.header.Get("Location"))
	}
	for _, field := range []string{"redirect_uri", "scope", "code_challenge", "consent"} {
		changed := url.Values{}
		for k, v := range form {
			changed[k] = v
		}
		switch field {
		case "redirect_uri":
			changed.Set(field, "http://localhost:40000/callback")
		case "code_challenge":
			changed.Set(field, challengeOf("another-verifier-another-verifier-another-1"))
		default:
			changed.Set(field, field+"-changed")
		}
		if r := s.decide(cookie, changed, "allow"); r.status/100 != 4 || r.header.Get("Location") != "" {
			t.Errorf("%s changed = %d %q", field, r.status, r.header.Get("Location"))
		}
	}
	// A page of another site cannot post it with the person's cookie.
	form.Set("decision", "allow")
	if r := s.do("POST", "/authorize", form.Encode(), map[string]string{"Cookie": cookie, "Origin": "https://evil.example",
		"Content-Type": "application/x-www-form-urlencoded"}); r.status != 403 {
		t.Errorf("from another site = %d", r.status)
	}
	r := s.decide(cookie, consentForm(t, s.authorize(cookie, client, testRedirect, "")), "deny")
	loc, _ := url.Parse(r.header.Get("Location"))
	if r.status != 302 || loc == nil || loc.Query().Get("error") != "access_denied" || loc.Query().Get("code") != "" {
		t.Errorf("deny = %d %q", r.status, r.header.Get("Location"))
	}
	// An app that did not register here is named as such.
	if p := s.authorize(cookie, "mcpc-unknown", testRedirect, ""); p.status != 200 || !strings.Contains(p.body, "did not register here") {
		t.Errorf("an unregistered app = %d %s", p.status, p.body)
	}
}

// What an app may do is the scope it asked for, never more than the person's role.
func TestMCPSignInScopeIsEnforced(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	admin := s.signInAs("ann")
	if admin.scope != "ego:mcp.read ego:mcp.write" || s.adminTool(admin.access) {
		t.Errorf("an admin's app that did not ask for admin = %q, admin tools %v", admin.scope, s.adminTool(admin.access))
	}
	reader := s.signInWithScope("ann", "ego:mcp.read")
	if reader.scope != "ego:mcp.read" || s.adminTool(reader.access) {
		t.Errorf("a read-only app = %q", reader.scope)
	}
	id, _ := s.az.identify(reader.access)
	if info := roleForIdentity(nil, s.roles, "acme", nil, id); info.Role != RoleViewer || info.IsAdmin {
		t.Errorf("a read-only app of an admin acts as %+v", info)
	}
	if got := grantedScope("ego:mcp.write ego:mcp.admin bogus", RoleInfo{Role: RoleViewer}); got != "ego:mcp.read" {
		t.Errorf("a viewer asking for everything = %q", got)
	}
	if got := grantedScope("ego:mcp.admin", RoleInfo{Role: RoleAdmin}); got != "ego:mcp.read" {
		t.Errorf("an admin limited to some tenants asking for admin = %q", got)
	}
}

// A sign-in refreshes only while GitHub was asked about the person recently: past mcpRecheckAfter they sign in again
// in the browser, which asks GitHub again, and somebody GitHub no longer lists is out.
func TestMCPSignInRechecksMembership(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	in := s.signInAs("bob")
	cur := in
	step := func() reply {
		s.now = s.now.Add(50 * time.Minute)
		r := s.refresh(cur)
		if r.status == 200 {
			m := r.json(t)
			cur = signIn{client: cur.client, access: m["access_token"].(string), refresh: m["refresh_token"].(string)}
		}
		return r
	}
	for s.now.Before(time.Now().Add(mcpRecheckAfter - time.Hour)) {
		if r := step(); r.status != 200 {
			t.Fatalf("refresh within the window = %d %s", r.status, r.body)
		}
	}
	// No access token outlives the check.
	g, _ := s.az.identify(cur.access)
	if g.Expiry > time.Now().Add(mcpRecheckAfter).Unix()+1 {
		t.Errorf("an access token lives past the check: %d", g.Expiry-time.Now().Unix())
	}
	last := step()
	for i := 0; i < 3 && last.status == 200; i++ {
		last = step()
	}
	if last.status != 400 || !strings.Contains(last.body, "checked again") {
		t.Errorf("refresh past the window = %d %s", last.status, last.body)
	}
	if r := s.mcp(cur.access, "tools/list", ""); r.status != 401 {
		t.Errorf("the access token past the window = %d", r.status)
	}

	// A browser sign-in, which asks GitHub, renews the window of the person's sign-ins.
	s2 := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	again := s2.signInAs("bob")
	s2.now = s2.now.Add(mcpRecheckAfter - time.Minute)
	s2.roles.setTeams("bob", nil) // a cached team reading renews nothing
	s2.now = s2.now.Add(2 * time.Hour)
	if r := s2.refresh(again); r.status != 400 {
		t.Fatalf("a team reading renewed the GitHub check: %d %s", r.status, r.body)
	}
	s2 = newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	again = s2.signInAs("bob")
	s2.now = s2.now.Add(mcpRecheckAfter - time.Minute)
	s2.roles.signedIn("bob") // a browser sign-in, after GitHub confirmed the org
	s2.now = s2.now.Add(2 * time.Hour)
	if r := s2.refresh(again); r.status != 200 {
		t.Errorf("refresh after a new browser sign-in = %d %s", r.status, r.body)
	}
}

// A code allowed from a browser sign-in at the edge of the recheck window is not traded for a grant that is over at
// once.
func TestMCPSignInCodeFromAnOldBrowserSignInIsRefused(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	cookie := s.session("bob")
	client := s.registerClient(testRedirect)
	s.now = time.Now().Add(mcpRecheckAfter - time.Minute)
	code := s.codeFor(cookie, client)
	s.now = s.now.Add(2 * time.Minute)
	r := s.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {testVerifier}, "client_id": {client}})
	if r.status != 400 || !strings.Contains(r.body, "checked again") {
		t.Errorf("trading the code = %d %s", r.status, r.body)
	}
}

// An admin sees the sign-ins in force and ends one: its access token is refused at once and it cannot renew. Only
// an admin may, over MCP and REST.
func TestMCPSignInsAreListedAndEnded(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	bob := s.signInAs("bob")
	admin := s.signInWithScope("ann", "ego:mcp.read ego:mcp.write ego:mcp.admin")
	r := s.mcp(admin.access, "tools/call", `{"name":"list_mcp_signins","arguments":{}}`)
	if r.status != 200 || !strings.Contains(r.body, `"username":"bob"`) || strings.Contains(r.body, bob.access) {
		t.Fatalf("list = %d %s", r.status, r.body)
	}
	id, _ := s.az.identify(bob.access)
	if r := s.mcp(bob.access, "tools/call", `{"name":"end_mcp_signin","arguments":{"signin_id":"`+id.TokenID+`"}}`); !strings.Contains(r.body, `"isError":true`) {
		t.Errorf("a member ended a sign-in: %s", r.body)
	}
	if r := s.mcp(admin.access, "tools/call", `{"name":"end_mcp_signin","arguments":{"signin_id":"`+id.TokenID+`"}}`); !strings.Contains(r.body, `"ended":true`) {
		t.Fatalf("end = %s", r.body)
	}
	if r := s.mcp(bob.access, "tools/list", ""); r.status != 401 {
		t.Errorf("the ended sign-in's token = %d", r.status)
	}
	if r := s.refresh(bob); r.status != 400 {
		t.Errorf("the ended sign-in renewed: %d", r.status)
	}
	if r := s.mcp(admin.access, "tools/call", `{"name":"end_mcp_signin","arguments":{"signin_id":"mcpg-none"}}`); !strings.Contains(r.body, `"isError":true`) {
		t.Errorf("an unknown id was ended: %s", r.body)
	}
	// The REST twin, as the admin page calls it.
	h := adminMCPSignInsHandler(s.az)
	ctx := withRoleInfo(context.Background(), RoleInfo{Role: RoleAdmin, IsAdmin: true})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/api/admin/mcp-signins", nil).WithContext(ctx))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"username":"bob"`) || !strings.Contains(rec.Body.String(), `"username":"ann"`) {
		t.Errorf("GET = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/api/admin/mcp-signins", nil).WithContext(withRoleInfo(context.Background(), RoleInfo{Role: RoleMember})))
	if rec.Code != 403 {
		t.Errorf("GET by a member = %d", rec.Code)
	}
}

// An app listening on IPv6 loopback is named by its scheme in the consent page's form-action, as a CSP host source
// cannot hold an IPv6 literal; an admin scope comes with write; the sign-ins route answers when sign-in is off.
func TestMCPSignInEdges(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	v6 := "http://[::1]:5173/cb"
	client := s.registerClient(v6)
	page := s.authorize(s.session("bob"), client, v6, "")
	if csp := page.header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' http:") || strings.Contains(csp, "[::1]") {
		t.Errorf("IPv6 consent CSP = %q", csp)
	}
	if got := grantedScope(scopeMCPAdmin, RoleInfo{Role: RoleAdmin, IsAdmin: true}); got != "ego:mcp.read ego:mcp.write ego:mcp.admin" {
		t.Errorf("admin alone = %q", got)
	}
	rec := httptest.NewRecorder()
	adminMCPSignInsHandler(nil)(rec, httptest.NewRequest(http.MethodGet, "/api/admin/mcp-signins", nil).WithContext(
		withRoleInfo(context.Background(), RoleInfo{Role: RoleAdmin, IsAdmin: true})))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "off") {
		t.Errorf("sign-in off = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPKCEVerifierLength(t *testing.T) {
	for name, tc := range map[string]struct {
		verifier string
		ok       bool
	}{
		"42 chars":       {strings.Repeat("a", 42), false},
		"43 chars":       {strings.Repeat("a", 43), true},
		"128 chars":      {strings.Repeat("a", 128), true},
		"129 chars":      {strings.Repeat("a", 129), false},
		"bad character":  {strings.Repeat("a", 42) + "+", false},
		"all unreserved": {"AZaz09-._~" + strings.Repeat("b", 33), true},
	} {
		if got := pkceMatches(tc.verifier, challengeOf(tc.verifier)); got != tc.ok {
			t.Errorf("%s: pkceMatches = %v, want %v", name, got, tc.ok)
		}
	}
}
