package api

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"html"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
)

// A desktop app signs its person in through their browser, which holds their GitHub accounts and passkeys, and the app's own window
// holds none. The app listens on an address of its own machine and starts the sign-in with app_redirect set to it; the sign-in then ends
// there, and not in the browser. Only an address of the machine the browser runs on is taken, so a link cannot send a session anywhere
// else, and the person allows it on a page first, so a link cannot send one to whatever program listens there either.
//
// An app that sends app_challenge (the S256 challenge of a secret it keeps, as in PKCE) gets a code, used once, and trades it with the
// secret at appTokenPath: the session is in no address. An app from before that gets the session itself.

const (
	appRedirectParam   = "app_redirect"
	appChallengeParam  = "app_challenge"
	appRedirectCookie  = "ego_app_redirect"
	appChallengeCookie = "ego_app_challenge"
	appPendingCookie   = "ego_app_pending"

	appAllowPath = "/auth/app"
	appTokenPath = "/auth/app/token"

	// appCodeTTL is how long the app has to trade its code: it does so at once.
	appCodeTTL = time.Minute
	// maxAppSignIns bounds the sign-ins waiting for an answer or a trade. Each took a member's whole GitHub sign-in.
	maxAppSignIns = 1000
)

// appSignIn is a finished GitHub sign-in on its way to an app.
type appSignIn struct {
	session, username, back, challenge string
	expires                            time.Time
}

// appSignIns holds them, by the id of the page that asks and then by the code the app trades. In memory: a restart
// means signing in again.
type appSignIns struct {
	mu      sync.Mutex
	waiting map[string]appSignIn
	now     func() time.Time
}

func newAppSignIns() *appSignIns { return &appSignIns{waiting: map[string]appSignIn{}, now: time.Now} }

// put keeps s for ttl and returns the secret that takes it; "" when too many wait.
func (a *appSignIns) put(prefix string, s appSignIn, ttl time.Duration) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	for k, w := range a.waiting {
		if !now.Before(w.expires) {
			delete(a.waiting, k)
		}
	}
	if len(a.waiting) >= maxAppSignIns {
		return ""
	}
	key := randomSecret(prefix)
	s.expires = now.Add(ttl)
	a.waiting[key] = s
	return key
}

// take returns what key holds, once.
func (a *appSignIns) take(prefix, key string) (appSignIn, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.waiting[key]
	if !ok || !strings.HasPrefix(key, prefix) {
		return appSignIn{}, false
	}
	delete(a.waiting, key)
	return s, a.now().Before(s.expires)
}

const (
	appPagePrefix = "page_"
	appCodePrefix = "code_"
)

// appRedirectTarget returns raw when it is a plain http address of this machine with a port and a path, and nothing else in it.
func appRedirectTarget(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() == "" || len(raw) > 512 {
		return "", false
	}
	if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return "", false
	}
	if !strings.HasPrefix(u.Path, "/") {
		return "", false
	}
	return u.String(), true
}

// validChallenge is an S256 challenge: 32 bytes as base64url without padding.
func validChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}
	return strings.Trim(c, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") == ""
}

// keepAppRedirect remembers, for the length of a sign-in, where the app that started it listens. A start without one forgets an
// earlier one, so a sign-in begun in the browser itself ends in the browser.
func keepAppRedirect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if raw := r.URL.Query().Get(appRedirectParam); raw != "" {
			target, ok := appRedirectTarget(raw)
			if !ok {
				http.Error(w, "app_redirect must be an http address of this machine", http.StatusBadRequest)
				return
			}
			challenge := r.URL.Query().Get(appChallengeParam)
			if challenge != "" && !validChallenge(challenge) {
				http.Error(w, "app_challenge must be an S256 challenge", http.StatusBadRequest)
				return
			}
			setCookie(w, appRedirectCookie, url.QueryEscape(target), stateTTL)
			if challenge != "" {
				setCookie(w, appChallengeCookie, challenge, stateTTL)
			} else {
				deleteCookie(w, appChallengeCookie)
			}
		} else if _, err := r.Cookie(appRedirectCookie); err == nil && r.URL.Path == "/auth/login" && opensPage(r) {
			deleteCookie(w, appRedirectCookie)
			deleteCookie(w, appChallengeCookie)
		}
		next(w, r)
	}
}

// opensPage reports whether the browser opens r as a page. What a page loads by itself, such as an icon, is sent here too when there
// is no session, and that is not a new sign-in. A browser that does not say is taken to open it.
func opensPage(r *http.Request) bool {
	dest := r.Header.Get("Sec-Fetch-Dest")
	return dest == "" || dest == "document"
}

// appRedirectOf returns where the app that started this sign-in listens, if an app started it.
func appRedirectOf(r *http.Request) (string, bool) {
	c, err := r.Cookie(appRedirectCookie)
	if err != nil {
		return "", false
	}
	raw, err := url.QueryUnescape(c.Value)
	if err != nil {
		return "", false
	}
	return appRedirectTarget(raw)
}

// pageMark ties the form of a page to its sign-in, without the id that takes it.
func pageMark(page string) string {
	sum := sha256.Sum256([]byte(page))
	return hex.EncodeToString(sum[:])
}

// ask shows the person where their sign-in goes; nothing goes there before they allow it.
func (a *appSignIns) ask(w http.ResponseWriter, r *http.Request, back, username, session string) {
	s := appSignIn{session: session, username: username, back: back}
	if c, err := r.Cookie(appChallengeCookie); err == nil {
		if !validChallenge(c.Value) {
			http.Error(w, "the sign-in did not finish: start it again from the app", http.StatusBadRequest)
			return
		}
		s.challenge = c.Value
	}
	deleteCookie(w, appRedirectCookie)
	deleteCookie(w, appChallengeCookie)
	page := a.put(appPagePrefix, s, stateTTL)
	if page == "" {
		http.Error(w, "too many sign-ins are waiting: try again in a few minutes", http.StatusServiceUnavailable)
		return
	}
	setCookie(w, appPendingCookie, page, stateTTL)
	target, _ := url.Parse(back) // appRedirectTarget parsed it before
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	// A CSP host source has no IPv6 literal, so an app on [::1] is named by its scheme (see writeConsent).
	to := "http:"
	if !strings.Contains(target.Hostname(), ":") {
		to = "http://" + target.Host
	}
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self' "+to)
	_, _ = w.Write([]byte(`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><meta name="color-scheme" content="dark"><title>ego</title>` +
		`<style>body{background:#14161f;color:#e8eef3;font:15px/1.5 -apple-system,system-ui,sans-serif;max-width:30rem;margin:20vh auto 0;padding:0 1rem}` +
		`h1{font-size:1.4rem}button{font:inherit;padding:.5rem 1.4rem;margin:.6rem .6rem 0 0;border:1px solid #3a4052;border-radius:8px;background:none;color:inherit}` +
		`button[value=allow]{background:#b5abfc;color:#14161f;border-color:#b5abfc}</style></head><body><h1>Sign in to the app?</h1><p>An app on this computer (<code>` +
		html.EscapeString(target.Host) + `</code>) gets your session as <strong>` + html.EscapeString(username) +
		`</strong>. Allow only an app you started yourself just now.</p><form method="post" action="` + appAllowPath + `">` +
		`<input type="hidden" name="page" value="` + pageMark(page) + `">` +
		`<button type="submit" name="decision" value="allow">Allow</button><button type="submit" name="decision" value="deny">Deny</button></form></body></html>`))
}

// handleAllow takes the person's answer. Only the browser that finished the sign-in holds the page's cookie, and a post from
// another site is refused before it gets here (originGuard) and carries no such cookie (SameSite).
func (a *appSignIns) handleAllow(cfg *GitHubOAuthConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		c, err := r.Cookie(appPendingCookie)
		if err != nil {
			http.Error(w, "the sign-in did not finish: start it again from the app", http.StatusBadRequest)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
		// A later sign-in replaced the cookie: this page's answer is not one to that sign-in, which goes on waiting for its own.
		if subtle.ConstantTimeCompare([]byte(r.PostFormValue("page")), []byte(pageMark(c.Value))) != 1 {
			http.Error(w, "a newer sign-in replaced this one: answer on its page, or start again from the app", http.StatusBadRequest)
			return
		}
		deleteCookie(w, appPendingCookie)
		s, ok := a.take(appPagePrefix, c.Value)
		if !ok {
			http.Error(w, "the sign-in did not finish: start it again from the app", http.StatusBadRequest)
			return
		}
		answer := url.Values{}
		switch {
		case r.PostFormValue("decision") != "allow":
			answer.Set("error", "access_denied")
		case s.challenge == "":
			answer.Set("token", s.session)
		default:
			code := a.put(appCodePrefix, s, appCodeTTL)
			if code == "" {
				http.Error(w, "too many sign-ins are waiting: try again in a few minutes", http.StatusServiceUnavailable)
				return
			}
			answer.Set("code", code)
		}
		if answer.Get("error") == "" {
			cfg.auditf("auth: GitHub OAuth: the session of %s goes to an app on their machine", s.username)
		}
		http.Redirect(w, r, s.back+"?"+answer.Encode(), http.StatusSeeOther)
	}
}

// handleToken trades a code and the secret behind its challenge for the session. A code is spent by the first try, right or wrong.
func (a *appSignIns) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	s, ok := a.take(appCodePrefix, in.Code)
	matches := ok && pkceMatches(in.Verifier, s.challenge)
	if ok && !matches {
		// Only a real code gets here, so a caller that guesses cannot fill the log.
		logx.Warnf("auth: an app sign-in was refused: its code came without the secret that belongs to it")
	}
	if !matches {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the code is not valid"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": s.session})
}
