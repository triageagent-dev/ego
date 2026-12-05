package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// githubAPIStub spins up a fake GitHub API server for exactly the two
// endpoints githubTokenValidator hits (fetchGitHubLogin/checkOrgMembership)
// and points githubAPIBaseURL at it for the duration of the test, so no
// real network call to api.github.com ever happens here.
func githubAPIStub(t *testing.T, login string, isMember bool) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token ghp_validtoken0123456789abcdefghij" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"login":"` + login + `","id":42}`))
	})
	mux.HandleFunc("/orgs/triageagent-dev/members/"+login, func(w http.ResponseWriter, r *http.Request) {
		if isMember {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	original := githubAPIBaseURL
	githubAPIBaseURL = srv.URL
	t.Cleanup(func() { githubAPIBaseURL = original })
}

func TestGitHubTokenValidator_AcceptsActiveOrgMember(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})

	username, ok := v.validate("ghp_validtoken0123456789abcdefghij")
	if !ok || username != "octocat" {
		t.Fatalf("validate() = (%q, %v), want (\"octocat\", true)", username, ok)
	}
}

func TestGitHubTokenValidator_RejectsNonMember(t *testing.T) {
	githubAPIStub(t, "octocat", false)
	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})

	if _, ok := v.validate("ghp_validtoken0123456789abcdefghij"); ok {
		t.Fatal("validate() succeeded for a token belonging to a non-member")
	}
}

func TestGitHubTokenValidator_RejectsInvalidToken(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})

	if _, ok := v.validate("ghp_garbagetoken0123456789abcdefghij"); ok {
		t.Fatal("validate() succeeded for a token the fake GitHub API rejects")
	}
}

func TestGitHubTokenValidator_NilValidatorFailsClosed(t *testing.T) {
	var v *githubTokenValidator
	if _, ok := v.validate("anything"); ok {
		t.Fatal("nil validator must fail closed, not authenticate")
	}
}

func TestGitHubTokenValidator_CachesResult(t *testing.T) {
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"login":"octocat"}`))
	})
	mux.HandleFunc("/orgs/triageagent-dev/members/octocat", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	original := githubAPIBaseURL
	githubAPIBaseURL = srv.URL
	t.Cleanup(func() { githubAPIBaseURL = original })

	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	for i := 0; i < 3; i++ {
		if _, ok := v.validate("ghp_validtoken0123456789abcdefghij"); !ok {
			t.Fatalf("validate() call %d failed", i)
		}
	}
	if calls != 1 {
		t.Fatalf("GitHub /user was hit %d times, want 1 (cache should absorb the other calls)", calls)
	}
}

// TestAuthenticate_GitHubTokenFallback exercises the full path
// used by requireSession: a bearer value that isn't a valid signed
// session token but is a valid GitHub token for an org member still
// authenticates on the MCP path, and only there.
func TestExtractSessionUsername_GitHubTokenFallback(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	ghTokens := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})

	req := httptest.NewRequest(http.MethodPost, mcpPath, nil)
	req.Header.Set("Authorization", "Bearer ghp_validtoken0123456789abcdefghij")

	id, ok := authenticate(req, "session-secret", ghTokens, nil)
	if !ok || id.Username != "octocat" || id.Kind != identityGitHub {
		t.Fatalf("authenticate() = (%+v, %v), want octocat via GitHub", id, ok)
	}
}

func TestAuthenticate_GitHubTokenIsRefusedOutsideMCP(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	ghTokens := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	for _, path := range []string{"/api/runs", "/api/admin/overview", "/stream/ui-updates", "/"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer ghp_validtoken0123456789abcdefghij")
		if id, ok := authenticate(req, "session-secret", ghTokens, nil); ok {
			t.Fatalf("authenticate(%s) accepted a raw GitHub token as %+v, want it refused", path, id)
		}
	}
}

func TestRequireSession_AcceptsGitHubTokenBearer(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	ghTokens := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})

	var sawUsername string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawUsername, _ = authenticatedUsername(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	handler := requireSession("session-secret", ghTokens, nil, inner)

	req := httptest.NewRequest(http.MethodPost, mcpPath, nil)
	req.Header.Set("Authorization", "Bearer ghp_validtoken0123456789abcdefghij")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if sawUsername != "octocat" {
		t.Fatalf("authenticatedUsername in request context = %q, want octocat", sawUsername)
	}
}

func TestRequireSession_RejectsInvalidGitHubToken(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	ghTokens := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	handler := requireSession("session-secret", ghTokens, nil, okHandler())

	req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
	req.Header.Set("Authorization", "Bearer ghp_notarealtoken0123456789abcdefgh")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

// A value that cannot be a GitHub token must not reach GitHub at all.
func TestGitHubTokenValidator_ImplausibleTokenMakesNoRequest(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++ }))
	defer srv.Close()
	original := githubAPIBaseURL
	githubAPIBaseURL = srv.URL
	defer func() { githubAPIBaseURL = original }()

	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	for _, tok := range []string{"x", "not-a-token", "Bearer", "ghp_short", strings.Repeat("a", 500)} {
		if _, ok := v.validate(tok); ok {
			t.Errorf("validate(%q) succeeded", tok)
		}
	}
	if calls != 0 {
		t.Fatalf("%d request(s) reached GitHub for implausible tokens, want 0", calls)
	}
}

// Concurrent callers with the same token share one lookup, and the cache never outgrows its bound.
func TestGitHubTokenValidator_SharedLookupAndBoundedCache(t *testing.T) {
	var mu sync.Mutex
	userCalls := 0
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		userCalls++
		mu.Unlock()
		<-release
		w.WriteHeader(http.StatusUnauthorized)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	original := githubAPIBaseURL
	githubAPIBaseURL = srv.URL
	defer func() { githubAPIBaseURL = original }()

	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	const tok = "ghp_sharedtoken0123456789abcdefghijk"
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); v.validate(tok) }()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	if userCalls != 1 {
		t.Fatalf("ten callers with one token made %d GitHub lookups, want 1", userCalls)
	}

	for i := 0; i < maxGitHubCacheEntries+50; i++ {
		v.validate(fmt.Sprintf("ghp_%036d", i))
	}
	if len(v.cache) > maxGitHubCacheEntries {
		t.Fatalf("cache holds %d entries, want at most %d", len(v.cache), maxGitHubCacheEntries)
	}
}

// A source whose tokens GitHub keeps refusing gets no more lookups in the window, while a token already known
// still answers from the cache, so a flood of made-up values cannot starve people signing in with real ones.
func TestGitHubTokenLookupsStopForASourceWhoseTokensAreRefused(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++ // GitHub refuses every token here
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	original := githubAPIBaseURL
	githubAPIBaseURL = srv.URL
	t.Cleanup(func() { githubAPIBaseURL = original })
	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	for i := 0; i < failLimit+10; i++ {
		v.validateFrom("203.0.113.9", fmt.Sprintf("ghp_%036d", i))
	}
	if calls > (failLimit+1)*3 {
		t.Fatalf("GitHub was called %d times for %d refused tokens from one source", calls, failLimit+10)
	}
	before := calls
	v.validateFrom("203.0.113.9", "ghp_brandnewtoken0123456789abcdefghij")
	if calls != before {
		t.Error("a source over its limit still got a lookup")
	}
	v.validateFrom("198.51.100.1", "ghp_anothernewtoken0123456789abcdefghi")
	if calls == before {
		t.Error("another source was refused lookups because of the first")
	}
}

// A GitHub outage is not a refusal: it is neither remembered for the token nor counted against the source, so
// nobody is locked out by it and the next request asks again.
func TestGitHubOutageIsNeitherCachedNorCounted(t *testing.T) {
	var calls int
	mux := http.NewServeMux()
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadGateway)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	original := githubAPIBaseURL
	githubAPIBaseURL = srv.URL
	t.Cleanup(func() { githubAPIBaseURL = original })

	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	for i := 0; i < failLimit+5; i++ {
		if _, ok := v.validateFrom("203.0.113.9", fmt.Sprintf("ghp_%036d", i)); ok {
			t.Fatal("a token was accepted during an outage")
		}
	}
	if calls != failLimit+5 {
		t.Fatalf("GitHub was asked %d times; an outage must not lock the source out", calls)
	}
	if v.fails.over("203.0.113.9") {
		t.Fatal("an outage counted as refusals")
	}
	if len(v.cache) != 0 {
		t.Fatalf("%d outage answers were cached", len(v.cache))
	}
}

// With raw GitHub tokens turned off a member's valid token is refused.
func TestGitHubTokenValidator_RefusesWhenTurnedOff(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	v := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev", NoGitHubTokens: true})
	if _, ok := v.validate("ghp_validtoken0123456789abcdefghij"); ok {
		t.Error("a raw GitHub token was accepted with NoGitHubTokens set")
	}
}

// A member's token is refused when its login was first used here by another GitHub account.
func TestGitHubTokenValidator_RefusesALoginThatChangedHands(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	cfg := &GitHubOAuthConfig{Org: "triageagent-dev", pins: newIdentityPins(nil)}
	if ok, err := cfg.pins.check("octocat", 7); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok := newGitHubTokenValidator(cfg).validate("ghp_validtoken0123456789abcdefghij"); ok {
		t.Error("account 42 was accepted under a login pinned to account 7")
	}
	cfg.pins.forget("octocat")
	if _, ok := newGitHubTokenValidator(cfg).validate("ghp_validtoken0123456789abcdefghij"); !ok {
		t.Error("the account was refused after the pin was forgotten")
	}
}

// A raw GitHub token has no issue time: once its person is revoked by subject, every such token of theirs is refused,
// while the person is still an org member.
func TestAuthenticate_GitHubTokenOfARevokedPersonIsRefused(t *testing.T) {
	githubAPIStub(t, "octocat", true)
	ghTokens := newGitHubTokenValidator(&GitHubOAuthConfig{Org: "triageagent-dev"})
	revoked, err := newRevocations(nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, mcpPath, nil)
	req.Header.Set("Authorization", "Bearer ghp_validtoken0123456789abcdefghij")
	if _, ok := authenticate(req, "session-secret", ghTokens, revoked); !ok {
		t.Fatal("not accepted before the revocation")
	}
	if err := revoked.RevokeSubject("OctoCat", time.Now()); err != nil {
		t.Fatal(err)
	}
	ghTokens.forgetUser("octocat")
	if id, ok := authenticate(req, "session-secret", ghTokens, revoked); ok {
		t.Errorf("a revoked person's GitHub token was accepted as %+v", id)
	}
}
