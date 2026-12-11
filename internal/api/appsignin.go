package api

import (
	"net/http"
	"net/url"
	"strings"
)

// A desktop app signs its person in through their browser, which holds their GitHub accounts and passkeys, and the app's own window
// holds none. The app listens on an address of its own machine and starts the sign-in with app_redirect set to it; the sign-in then ends
// there, with the session in the query, and not in the browser. Only an address of the machine the browser runs on is taken, so a link
// cannot send a session anywhere else.

const (
	appRedirectParam  = "app_redirect"
	appRedirectCookie = "ego_app_redirect"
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

// keepAppRedirect remembers, for the length of a sign-in, where the app that started it listens. A start without one forgets an
// earlier one, so a sign-in begun in the browser itself ends in the browser.
func keepAppRedirect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if raw := r.URL.Query().Get(appRedirectParam); raw != "" {
			if target, ok := appRedirectTarget(raw); ok {
				setCookie(w, appRedirectCookie, url.QueryEscape(target), stateTTL)
			} else {
				http.Error(w, "app_redirect must be an http address of this machine", http.StatusBadRequest)
				return
			}
		} else if _, err := r.Cookie(appRedirectCookie); err == nil && r.URL.Path == "/auth/login" {
			deleteCookie(w, appRedirectCookie)
		}
		next(w, r)
	}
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
