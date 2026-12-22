package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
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
	end, _ := appSignInServer(t, loginURL, cookies...)
	return end
}

// appSignInServer is signInAt that also returns the server, for what comes after the callback.
func appSignInServer(t *testing.T, loginURL string, cookies ...*http.Cookie) (*httptest.ResponseRecorder, http.Handler) {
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
	return end, mux
}

func sessionCookieOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge >= 0 {
			return c
		}
	}
	return nil
}

// answer posts the person's decision with the cookies the page set.
func answer(h http.Handler, page *httptest.ResponseRecorder, decision string) *httptest.ResponseRecorder {
	return answerForm(h, page, page, decision)
}

// answerForm posts the form of one page with the cookies of another.
func answerForm(h http.Handler, form, page *httptest.ResponseRecorder, decision string) *httptest.ResponseRecorder {
	_, mark, _ := strings.Cut(form.Body.String(), `name="page" value="`)
	mark, _, _ = strings.Cut(mark, `"`)
	req := httptest.NewRequest(http.MethodPost, appAllowPath, strings.NewReader(url.Values{"decision": {decision}, "page": {mark}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, c := range page.Result().Cookies() {
		if c.MaxAge >= 0 {
			req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func trade(h http.Handler, code, verifier string) (int, string) {
	b, _ := json.Marshal(map[string]string{"code": code, "verifier": verifier})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, appTokenPath, strings.NewReader(string(b))))
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out["token"]
}

const testApp = "http://localhost:49152/signin/abc"

func TestAnAppGetsACodeOnlyAfterThePersonAllowsIt(t *testing.T) {
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	start := "/auth/login?" + url.Values{"app_redirect": {testApp}, "app_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}}.Encode()

	page, h := appSignInServer(t, start)
	if page.Code != http.StatusOK || page.Header().Get("Location") != "" || !strings.Contains(page.Body.String(), "octocat") ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "form-action 'self' http://localhost:49152") {
		t.Fatalf("the callback answered %d to %q, want a page that asks", page.Code, page.Header().Get("Location"))
	}
	if sessionCookieOf(page) != nil {
		t.Error("the browser got a session")
	}
	got := answer(h, page, "allow")
	loc, err := url.Parse(got.Header().Get("Location"))
	if err != nil || got.Code != http.StatusSeeOther || loc.Scheme+"://"+loc.Host+loc.Path != testApp || loc.Query().Get("token") != "" {
		t.Fatalf("Allow ended at %q (%d), want a code at the app", got.Header().Get("Location"), got.Code)
	}
	if again := answer(h, page, "allow"); again.Code != http.StatusBadRequest {
		t.Errorf("the page answered twice: %d", again.Code)
	}
	code := loc.Query().Get("code")
	status, session := trade(h, code, verifier)
	if who, ok := readSessionCookie(session, "session-secret"); status != http.StatusOK || !ok || who != "octocat" {
		t.Fatalf("the trade gave %d and a session of (%q, %v)", status, who, ok)
	}
	if status, _ := trade(h, code, verifier); status != http.StatusBadRequest {
		t.Errorf("a code was traded twice: %d", status)
	}

	// Another program that caught the code has no secret, and its try spends the code.
	page, h = appSignInServer(t, start)
	loc, _ = url.Parse(answer(h, page, "allow").Header().Get("Location"))
	if status, _ := trade(h, loc.Query().Get("code"), strings.Repeat("x", 43)); status != http.StatusBadRequest {
		t.Errorf("a wrong secret was taken: %d", status)
	}
	if status, _ := trade(h, loc.Query().Get("code"), verifier); status != http.StatusBadRequest {
		t.Errorf("a code outlived a wrong try: %d", status)
	}

	// The page's own id is not a code.
	page, h = appSignInServer(t, start)
	for _, c := range page.Result().Cookies() {
		if c.Name == appPendingCookie {
			if status, _ := trade(h, c.Value, verifier); status != http.StatusBadRequest {
				t.Errorf("the page's id was traded: %d", status)
			}
		}
	}
	// Deny sends nothing but the refusal.
	if loc := answer(h, page, "deny").Header().Get("Location"); loc != testApp+"?error=access_denied" {
		t.Errorf("Deny ended at %q", loc)
	}
}

func TestAnAppWithoutAChallengeIsToldToUpdate(t *testing.T) {
	mux := http.NewServeMux()
	registerSignIns(mux, &GitHubOAuthConfig{ClientID: "id", ClientSecret: "secret", Org: "my-org", SessionSecret: "s", PublicURL: "https://example.com"}, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/login?app_redirect="+url.QueryEscape(testApp), nil))
	if rec.Code != http.StatusBadRequest || len(rec.Result().Cookies()) != 0 || !strings.Contains(rec.Body.String(), "update the app") {
		t.Errorf("got %d %q", rec.Code, rec.Body.String())
	}
	// A challenge lost on the way ends the sign-in: the session goes nowhere.
	page := httptest.NewRecorder()
	newAppSignIns().ask(page, httptest.NewRequest(http.MethodGet, "/auth/callback", nil), testApp, "octocat", "the-session")
	if page.Code != http.StatusBadRequest || strings.Contains(page.Body.String(), "the-session") {
		t.Errorf("without its challenge: %d", page.Code)
	}
}

func TestAPageAnswersOnlyItsOwnSignIn(t *testing.T) {
	cfg := &GitHubOAuthConfig{SessionSecret: "s"}
	a := newAppSignIns()
	h := a.handleAllow(cfg)
	ask := func(back string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/auth/callback", nil)
		req.AddCookie(&http.Cookie{Name: appChallengeCookie, Value: strings.Repeat("A", 43)})
		a.ask(rec, req, back, "octocat", "session")
		return rec
	}
	older, newer := ask(testApp), ask("http://localhost:49153/x")
	if got := answerForm(h, older, newer, "allow"); got.Code != http.StatusBadRequest || got.Header().Get("Location") != "" || len(got.Result().Cookies()) != 0 {
		t.Fatalf("the older page answered for the newer sign-in: %d %q", got.Code, got.Header().Get("Location"))
	}
	if got := answer(h, newer, "allow"); got.Code != http.StatusSeeOther || !strings.HasPrefix(got.Header().Get("Location"), "http://localhost:49153/x?") {
		t.Errorf("the newer page no longer works: %d %q", got.Code, got.Header().Get("Location"))
	}
}

func TestAnAppSignInEndsWithItsTime(t *testing.T) {
	a := newAppSignIns()
	now := time.Now()
	a.now = func() time.Time { return now }
	key := a.put(appCodePrefix, appSignIn{session: "s"}, appCodeTTL)
	now = now.Add(appCodeTTL)
	if _, ok := a.take(appCodePrefix, key); ok {
		t.Error("a code was taken after its time")
	}
	for i := 0; i < maxAppSignIns; i++ {
		a.put(appCodePrefix, appSignIn{}, appCodeTTL)
	}
	if a.put(appCodePrefix, appSignIn{}, appCodeTTL) != "" {
		t.Error("the waiting sign-ins are not bounded")
	}
	now = now.Add(appCodeTTL)
	if a.put(appCodePrefix, appSignIn{}, appCodeTTL) == "" {
		t.Error("sign-ins past their time still take the room")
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

func TestWhatASignInPageLoadsKeepsTheAppsWayBack(t *testing.T) {
	h := keepAppRedirect(func(http.ResponseWriter, *http.Request) {})
	for dest, kept := range map[string]bool{"image": true, "empty": true, "document": false, "": false} {
		req := httptest.NewRequest(http.MethodGet, "/auth/login", nil)
		req.AddCookie(&http.Cookie{Name: appRedirectCookie, Value: url.QueryEscape(testApp)})
		if dest != "" {
			req.Header.Set("Sec-Fetch-Dest", dest)
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		if got := len(rec.Result().Cookies()) == 0; got != kept {
			t.Errorf("Sec-Fetch-Dest %q: kept %v, want %v", dest, got, kept)
		}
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
	mux.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/auth/login?app_challenge="+strings.Repeat("A", 43)+"&app_redirect="+url.QueryEscape(app), nil))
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
