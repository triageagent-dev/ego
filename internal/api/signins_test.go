package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func signInConfig(t *testing.T) *GitHubOAuthConfig {
	t.Helper()
	cfg, err := GitHubOAuthConfigFromParams("first-id", "first-secret", "my-org", "my-session-secret", "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func acme() GitHubSignIn {
	return GitHubSignIn{Name: "acme", Org: "acme-enterprise", ClientID: "acme-id", ClientSecret: "acme-secret"}
}

func getPage(mux *http.ServeMux, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// authorizeParams is where a login path sends the browser.
func authorizeParams(t *testing.T, rec *httptest.ResponseRecorder) url.Values {
	t.Helper()
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return loc.Query()
}

func TestOneSignInGoesStraightToGitHub(t *testing.T) {
	mux := http.NewServeMux()
	registerSignIns(mux, signInConfig(t), nil)
	q := authorizeParams(t, getPage(mux, "/auth/login"))
	if q.Get("client_id") != "first-id" || q.Get("redirect_uri") != "https://example.com/auth/callback" {
		t.Errorf("sent to GitHub with %v", q)
	}
	if rec := getPage(mux, "/auth/login/github"); rec.Code != http.StatusNotFound {
		t.Errorf("/auth/login/github = %d with one sign-in, want 404", rec.Code)
	}
}

func TestMoreSignInsAskWhich(t *testing.T) {
	cfg := signInConfig(t)
	s := acme()
	s.Label = `Acme "<b>"`
	if err := cfg.AddSignIn(s); err != nil {
		t.Fatal(err)
	}
	if err := cfg.AddSignIn(GitHubSignIn{Name: "other", Org: "other-org", ClientID: "i", ClientSecret: "s"}); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerSignIns(mux, cfg, nil)

	rec := getPage(mux, "/auth/login")
	page := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("/auth/login = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, want := range []string{
		`<a href="/auth/login/github">Sign in with GitHub</a>`,
		`<a href="/auth/login/acme">Sign in with Acme &#34;&lt;b&gt;&#34;</a>`,
		`<a href="/auth/login/other">Sign in with GitHub (other-org)</a>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q:\n%s", want, page[strings.Index(page, "<main>"):])
		}
	}

	q := authorizeParams(t, getPage(mux, "/auth/login/github"))
	if q.Get("client_id") != "first-id" || q.Get("redirect_uri") != "https://example.com/auth/callback" {
		t.Errorf("the default sign-in keeps its app and callback, got %v", q)
	}
	q = authorizeParams(t, getPage(mux, "/auth/login/acme"))
	if q.Get("client_id") != "acme-id" || q.Get("redirect_uri") != "https://example.com/auth/callback/acme" {
		t.Errorf("the further sign-in uses its own app and callback, got %v", q)
	}
}

// Each callback exchanges the code with its own app, asks for its own org and reads that org's teams.
func TestSignInCallbackUsesItsOwnAppAndOrg(t *testing.T) {
	for name, c := range map[string]struct {
		path, clientID, clientSecret, org string
		member                            bool
	}{
		"the further org's member":             {"/auth/callback/acme", "acme-id", "acme-secret", "acme-enterprise", true},
		"not a member of the further org":      {"/auth/callback/acme", "acme-id", "acme-secret", "acme-enterprise", false},
		"the default org's member, unchanged":  {"/auth/callback", "first-id", "first-secret", "my-org", true},
		"not a member of the default org, too": {"/auth/callback", "first-id", "first-secret", "my-org", false},
	} {
		t.Run(name, func(t *testing.T) {
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/login/oauth/access_token":
					if got := r.PostFormValue("client_id") + "/" + r.PostFormValue("client_secret"); got != c.clientID+"/"+c.clientSecret {
						t.Errorf("exchanged with %q", got)
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "fake-token"})
				case "/user":
					_ = json.NewEncoder(w).Encode(map[string]any{"login": "alice_acme", "id": 7})
				case "/orgs/" + c.org + "/members/alice_acme":
					if c.member {
						w.WriteHeader(http.StatusNoContent)
					} else {
						w.WriteHeader(http.StatusNotFound)
					}
				case "/user/teams":
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"slug": "sre", "organization": map[string]string{"login": c.org}},
						{"slug": "elsewhere", "organization": map[string]string{"login": "someone-else"}},
					})
				default:
					t.Errorf("unexpected request to %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer fake.Close()
			origToken, origAPI := githubTokenURL, githubAPIBaseURL
			githubTokenURL, githubAPIBaseURL = fake.URL+"/login/oauth/access_token", fake.URL
			defer func() { githubTokenURL, githubAPIBaseURL = origToken, origAPI }()

			cfg := signInConfig(t)
			if err := cfg.AddSignIn(acme()); err != nil {
				t.Fatal(err)
			}
			roles, err := NewRoleStore(nil, RoleNone, nil)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			registerSignIns(mux, cfg, roles)
			rec := getPage(mux, c.path+"?code=abc&state=xyz", &http.Cookie{Name: stateCookieName, Value: "xyz"})

			var user string
			for _, k := range rec.Result().Cookies() {
				if k.Name == sessionCookieName {
					user, _ = readSessionCookie(k.Value, "my-session-secret")
				}
			}
			if !c.member {
				if rec.Code != http.StatusForbidden || user != "" || !strings.Contains(rec.Body.String(), c.org) {
					t.Fatalf("status = %d, user %q, body %s", rec.Code, user, rec.Body.String())
				}
				return
			}
			if rec.Code != http.StatusFound || user != "alice_acme" {
				t.Fatalf("status = %d, user %q, body %s", rec.Code, user, rec.Body.String())
			}
			if teams, ok := roles.getTeams("alice_acme"); !ok || len(teams) != 1 || teams[0] != c.org+"/sre" {
				t.Errorf("teams = %v, %v; want %s/sre", teams, ok, c.org)
			}
			// No binding covers them: signing in alone gives nothing under --default-role none.
			if info := roles.EffectiveRole("alice_acme", nil, true); info.Role != RoleNone {
				t.Errorf("role = %q, want none", info.Role)
			}
		})
	}
}

func TestAddSignInRefusesWhatWouldOpenOrConfuseTheGate(t *testing.T) {
	var none *GitHubOAuthConfig
	if err := none.AddSignIn(acme()); err == nil {
		t.Error("a further sign-in without the default one was taken")
	}
	for name, change := range map[string]func(*GitHubSignIn){
		"no org":                    func(s *GitHubSignIn) { s.Org = "" },
		"no client id":              func(s *GitHubSignIn) { s.ClientID = "" },
		"no client secret":          func(s *GitHubSignIn) { s.ClientSecret = "" },
		"no name":                   func(s *GitHubSignIn) { s.Name = "" },
		"a name with a slash":       func(s *GitHubSignIn) { s.Name = "a/b" },
		"the default's name":        func(s *GitHubSignIn) { s.Name = "github" },
		"the default org, any case": func(s *GitHubSignIn) { s.Org = "My-Org" },
	} {
		s := acme()
		change(&s)
		if err := signInConfig(t).AddSignIn(s); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	cfg := signInConfig(t)
	if err := cfg.AddSignIn(acme()); err != nil {
		t.Fatal(err)
	}
	same := acme()
	same.Org = "third-org"
	if err := cfg.AddSignIn(same); err == nil {
		t.Error("a name used twice was taken")
	}
	same = acme()
	same.Name = "again"
	if err := cfg.AddSignIn(same); err == nil {
		t.Error("an org admitted twice was taken")
	}
}

func TestFurtherSignInsNeedDefaultRoleNone(t *testing.T) {
	cfg := signInConfig(t)
	if err := cfg.checkDefaultRole(RoleMember); err != nil {
		t.Errorf("one sign-in keeps any default role: %v", err)
	}
	var none *GitHubOAuthConfig
	if err := none.checkDefaultRole(RoleMember); err != nil {
		t.Errorf("no sign-in at all: %v", err)
	}
	if err := cfg.AddSignIn(acme()); err != nil {
		t.Fatal(err)
	}
	for _, role := range []Role{RoleViewer, RoleMember, RoleAdmin} {
		if cfg.checkDefaultRole(role) == nil {
			t.Errorf("default role %q was taken with a further sign-in", role)
		}
	}
	if err := cfg.checkDefaultRole(RoleNone); err != nil {
		t.Error(err)
	}
}
