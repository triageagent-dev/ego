package api

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"regexp"
	"strings"

	"github.com/triageagent-dev/ego/internal/logx"
)

// More GitHub sign-ins beside the default one, each for another org with its own OAuth app: an enterprise's managed
// accounts cannot join an org outside the enterprise, and an enterprise org may approve only its own apps. A person
// is their GitHub login whichever sign-in admitted them, so one role binding names them in both; a team is
// "<org>/<slug>", and a person's teams are those of the org they last signed in with. So a limit bound to one org's
// team does not follow them into another sign-in, and further sign-ins therefore need --default-role none: whichever
// button is used, a person gets only what a binding grants. With more than one sign-in, /auth/login asks which; the default one is then at
// /auth/login/github and keeps its callback, /auth/callback.

// primarySignInName is the default sign-in's path segment on the page that asks.
const primarySignInName = "github"

// signInName is what a further sign-in may be called: it is a path segment, and part of a Kubernetes volume name.
var signInName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// GitHubSignIn is one further sign-in. Label is what its button says after "Sign in with" ("GitHub (<org>)" when
// empty). SecretFile, when set, is where ClientSecret is read again after a rotation.
type GitHubSignIn struct {
	Name         string
	Label        string
	Org          string
	ClientID     string
	ClientSecret string
	SecretFile   *SecretFile
}

// AddSignIn admits the active members of one more org through that org's own OAuth app.
func (c *GitHubOAuthConfig) AddSignIn(s GitHubSignIn) error {
	if c == nil {
		return errors.New("a further sign-in needs the default GitHub sign-in to be configured")
	}
	if !signInName.MatchString(s.Name) || s.Name == primarySignInName {
		return fmt.Errorf("sign-in name %q must be lowercase letters, digits and dashes, at most 32, and not %q", s.Name, primarySignInName)
	}
	if s.Org == "" {
		return fmt.Errorf("sign-in %q: an org is required: without one any GitHub user would get in", s.Name)
	}
	if s.ClientID == "" || s.ClientSecret == "" {
		return fmt.Errorf("sign-in %q: a client ID and a client secret are required", s.Name)
	}
	if strings.EqualFold(s.Org, c.Org) {
		return fmt.Errorf("sign-in %q: org %q is already admitted by the default sign-in", s.Name, s.Org)
	}
	for _, other := range c.more {
		if other.Name == s.Name {
			return fmt.Errorf("sign-in name %q is used twice", s.Name)
		}
		if strings.EqualFold(other.Org, s.Org) {
			return fmt.Errorf("sign-in %q: org %q is already admitted by sign-in %q", s.Name, s.Org, other.Name)
		}
	}
	if s.Label == "" {
		s.Label = "GitHub (" + s.Org + ")"
	}
	c.more = append(c.more, s)
	return nil
}

// checkDefaultRole refuses further sign-ins next to a default role: someone in both orgs who is limited by a team of
// one would get the unlimited default role by signing in through the other.
func (c *GitHubOAuthConfig) checkDefaultRole(role Role) error {
	if c == nil || len(c.more) == 0 || role == RoleNone {
		return nil
	}
	return fmt.Errorf("further GitHub sign-ins need --default-role none, not %q: bind roles to users and teams instead", role)
}

// forSignIn is c with s's org and OAuth app: everything else, the session secret and the identity pins among it, is
// the same for every sign-in.
func (c *GitHubOAuthConfig) forSignIn(s GitHubSignIn) *GitHubOAuthConfig {
	one := *c
	one.name, one.more = s.Name, nil
	one.Org, one.ClientID, one.ClientSecret, one.clientSecretFile = s.Org, s.ClientID, s.ClientSecret, s.SecretFile
	return &one
}

// registerSignIns mounts the sign-in routes, which a person who is not signed in must reach.
func registerSignIns(mux *http.ServeMux, cfg *GitHubOAuthConfig, roleStore *RoleStore) {
	apps := newAppSignIns()
	mux.HandleFunc(appAllowPath, apps.handleAllow(cfg))
	mux.HandleFunc(appTokenPath, apps.handleToken)
	mux.HandleFunc("/auth/callback", authCallbackHandler(cfg, roleStore, apps))
	if len(cfg.more) == 0 {
		mux.HandleFunc("/auth/login", keepAppRedirect(authLoginHandler(cfg)))
		return
	}
	mux.HandleFunc("/auth/login", keepAppRedirect(signInPageHandler(cfg)))
	mux.HandleFunc("/auth/login/"+primarySignInName, keepAppRedirect(authLoginHandler(cfg)))
	for _, s := range cfg.more {
		one := cfg.forSignIn(s)
		mux.HandleFunc("/auth/login/"+s.Name, keepAppRedirect(authLoginHandler(one)))
		mux.HandleFunc("/auth/callback/"+s.Name, authCallbackHandler(one, roleStore, apps))
		logx.Infof("one more GitHub sign-in: org=%q, callback=%q", one.Org, one.callbackURL())
	}
}

//go:embed signin.html
var signInHTML string

var signInTemplate = template.Must(template.New("signin").Parse(signInHTML))

type signInButton struct{ Path, Label string }

// signInPageHandler asks which sign-in to use. The page is fixed once the server has started.
func signInPageHandler(cfg *GitHubOAuthConfig) http.HandlerFunc {
	buttons := []signInButton{{"/auth/login/" + primarySignInName, "GitHub"}}
	for _, s := range cfg.more {
		buttons = append(buttons, signInButton{"/auth/login/" + s.Name, s.Label})
	}
	var page bytes.Buffer
	if err := signInTemplate.Execute(&page, buttons); err != nil {
		panic(err) // a fixed template over strings
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		if r.Method == http.MethodGet {
			_, _ = w.Write(page.Bytes())
		}
	}
}
