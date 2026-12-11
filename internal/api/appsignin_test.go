package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAppRedirectTakesOnlyAnAddressOfThisMachine(t *testing.T) {
	for raw, want := range map[string]bool{
		"http://localhost:49152/signin/abc":     true,
		"http://127.0.0.1:49152/signin/abc":     true,
		"http://[::1]:49152/signin/abc":         true,
		"http://localhost/signin/abc":           false, // no port
		"https://localhost:49152/signin/abc":    false,
		"http://example.com:80/signin":          false,
		"http://localhost.example.com:80/x":     false,
		"http://localhost:49152@example.com/x":  false,
		"http://user@localhost:49152/x":         false,
		"http://localhost:49152/x?token=1":      false,
		"http://localhost:49152/x#f":            false,
		"//localhost:49152/x":                   false,
		"http://localhost:49152":                false,
		"http://169.254.169.254:80/latest/meta": false,
	} {
		if _, ok := appRedirectTarget(raw); ok != want {
			t.Errorf("%s: got %v, want %v", raw, ok, want)
		}
	}
}

// signInAt runs a whole sign-in against a fake GitHub and returns the callback's answer.
func signInAt(t *testing.T, loginURL string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "fake-token"})
		case "/user":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"login": "octocat"})
		case "/orgs/my-org/members/octocat":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fake.Close)
	origAuthorize, origToken, origAPI := githubAuthorizeURL, githubTokenURL, githubAPIBaseURL
	githubAuthorizeURL, githubTokenURL, githubAPIBaseURL = fake.URL+"/login/oauth/authorize", fake.URL+"/login/oauth/access_token", fake.URL
	t.Cleanup(func() { githubAuthorizeURL, githubTokenURL, githubAPIBaseURL = origAuthorize, origToken, origAPI })

	cfg := &GitHubOAuthConfig{ClientID: "id", ClientSecret: "secret", Org: "my-org", SessionSecret: "session-secret", PublicURL: "https://example.com"}
	mux := http.NewServeMux()
	registerSignIns(mux, cfg, nil)

	req := httptest.NewRequest(http.MethodGet, loginURL, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	start := httptest.NewRecorder()
	mux.ServeHTTP(start, req)
	if start.Code != http.StatusFound {
		t.Fatalf("the start answered %d: %s", start.Code, start.Body.String())
	}
	loc, _ := url.Parse(start.Header().Get("Location"))
	back := httptest.NewRequest(http.MethodGet, "/auth/callback?code=abc&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	jar := map[string]*http.Cookie{}
	for _, c := range cookies {
		jar[c.Name] = c
	}
	for _, c := range start.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(jar, c.Name)
		} else {
			jar[c.Name] = c
		}
	}
	for _, c := range jar {
		back.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	end := httptest.NewRecorder()
	mux.ServeHTTP(end, back)
	return end
}

func sessionCookieOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

func TestASignInAnAppStartedEndsAtTheAppAndNotInTheBrowser(t *testing.T) {
	app := "http://localhost:49152/signin/abc"
	end := signInAt(t, "/auth/login?app_redirect="+url.QueryEscape(app))
	if end.Code != http.StatusFound {
		t.Fatalf("the callback answered %d: %s", end.Code, end.Body.String())
	}
	loc, err := url.Parse(end.Header().Get("Location"))
	if err != nil || loc.Scheme+"://"+loc.Host+loc.Path != app {
		t.Fatalf("the sign-in ended at %q, want the app at %q", end.Header().Get("Location"), app)
	}
	if who, ok := readSessionCookie(loc.Query().Get("token"), "session-secret"); !ok || who != "octocat" {
		t.Errorf("the app got a session of (%q, %v)", who, ok)
	}
	if c := sessionCookieOf(end); c != nil {
		t.Errorf("the browser got a session too: %+v", c)
	}
}

func TestASignInTheBrowserStartedStaysInTheBrowser(t *testing.T) {
	// A cookie left by an app sign-in that was given up does not send this one away.
	stale := &http.Cookie{Name: appRedirectCookie, Value: url.QueryEscape("http://localhost:49152/signin/old")}
	end := signInAt(t, "/auth/login", stale)
	if got := end.Header().Get("Location"); got != "/evals" {
		t.Fatalf("the sign-in ended at %q, want /evals", got)
	}
	if sessionCookieOf(end) == nil {
		t.Error("the browser got no session")
	}
}

func TestASignInIsNotStartedForAnAddressElsewhere(t *testing.T) {
	cfg := &GitHubOAuthConfig{ClientID: "id", ClientSecret: "secret", Org: "my-org", SessionSecret: "s", PublicURL: "https://example.com"}
	mux := http.NewServeMux()
	registerSignIns(mux, cfg, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/login?app_redirect="+url.QueryEscape("https://evil.example.com/take"), nil))
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Header().Get("Set-Cookie"), appRedirectCookie) {
		t.Errorf("got %d with cookies %q, want a refusal and no cookie", rec.Code, rec.Header().Get("Set-Cookie"))
	}
}

func TestAnAppSignInThroughTheChoicePageKeepsItsWayBack(t *testing.T) {
	cfg := &GitHubOAuthConfig{ClientID: "id", ClientSecret: "secret", Org: "my-org", SessionSecret: "s", PublicURL: "https://example.com",
		more: []GitHubSignIn{{Name: "two", Label: "Two", Org: "two-org", ClientID: "id2", ClientSecret: "s2"}}}
	mux := http.NewServeMux()
	registerSignIns(mux, cfg, nil)
	app := "http://localhost:49152/signin/abc"
	page := httptest.NewRecorder()
	mux.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/auth/login?app_redirect="+url.QueryEscape(app), nil))
	if page.Code != http.StatusOK {
		t.Fatalf("the choice page answered %d", page.Code)
	}
	var kept *http.Cookie
	for _, c := range page.Result().Cookies() {
		if c.Name == appRedirectCookie {
			kept = c
		}
	}
	if kept == nil || !kept.HttpOnly || !kept.Secure {
		t.Fatalf("the way back was not kept safely: %+v", kept)
	}
	// The button pressed on the page carries no address; the way back stays.
	pick := httptest.NewRequest(http.MethodGet, "/auth/login/two", nil)
	pick.AddCookie(&http.Cookie{Name: kept.Name, Value: kept.Value})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, pick)
	for _, c := range rec.Result().Cookies() {
		if c.Name == appRedirectCookie && c.MaxAge < 0 {
			t.Error("picking a sign-in forgot the app's way back")
		}
	}
	if got, ok := appRedirectOf(pick); !ok || got != app {
		t.Errorf("the way back is (%q, %v)", got, ok)
	}
}
