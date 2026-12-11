// Package api's oauth.go implements this service's own GitHub OAuth
// authorization-code flow: /auth/login redirects to GitHub, /auth/callback
// exchanges the code, verifies org membership, and mints the same signed
// ego_session cookie sessionauth.go already knows how to validate.
//
// One deliberate simplification vs.
package api

import (
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
)

// GitHubOAuthConfig holds this service's own GitHub OAuth App credentials
// and the org whose active membership gates access. Constructing one (via
// GitHubOAuthConfigFromParams) is what turns the auth gate on; see Serve.
type GitHubOAuthConfig struct {
	ClientID     string
	ClientSecret string
	// clientSecretFile, when set, is where ClientSecret is read again after a rotation.
	clientSecretFile *SecretFile
	Org              string
	SessionSecret    string
	PublicURL        string // e.g. "https://your-app.example.com", no trailing slash
	// AuditLog records who signed in or was refused, by GitHub username. Off by default: the sign-in trail carries no
	// user names unless an operator asks for it. A change of access (auditLog in audit.go) is logged with the acting
	// identity regardless: who changed who may do what is the record an operator must always have.
	AuditLog bool
	// NoGitHubTokens refuses a raw GitHub access token as a bearer on /mcp: such a token is accepted whichever application
	// it was issued to. The binary sets it unless --github-tokens asks for them.
	NoGitHubTokens bool
	// SessionTTL is how long a browser session lasts (0: DefaultSessionTTL). A member removed from the org, or from a
	// team, keeps their access until the session ends, so a shorter one closes that gap sooner.
	SessionTTL time.Duration
	// NoMCPSignIn turns off signing in to /mcp from an MCP client (mcpoauth.go): clients then need a token.
	NoMCPSignIn bool
	// MCPSignInTTL is how long such a sign-in lasts at most (0: DefaultMCPSignInTTL).
	MCPSignInTTL time.Duration
	// MCPRedirectURIs are the https callbacks hosted MCP clients may use (none by default).
	MCPRedirectURIs []string
	// name is empty for the default sign-in and the path segment of a further one; more lists the further ones, on
	// the default only (signins.go).
	name string
	more []GitHubSignIn
	// pins refuses a login that now belongs to another GitHub account than the one first seen (identitypin.go).
	pins *identityPins
}

// auditf logs a sign-in event that names a user, only when the audit log is on.
func (c *GitHubOAuthConfig) auditf(format string, args ...any) {
	if c.AuditLog {
		logx.Infof(format, args...)
	}
}

// sessionTTL is how long a browser session lasts before the user signs in again, which is also when org membership
// and teams are read again. Serve sets it from GitHubOAuthConfig.SessionTTL.
var sessionTTL = DefaultSessionTTL

// DefaultSessionTTL, MinSessionTTL and MaxSessionTTL are the default and the bounds of --session-ttl.
const (
	DefaultSessionTTL = 8 * time.Hour
	MinSessionTTL     = 5 * time.Minute
	MaxSessionTTL     = 24 * time.Hour
)

const (
	stateTTL = 10 * time.Minute

	stateCookieName = "ego_oauth_state"
)

// githubAuthorizeURL/githubTokenURL/githubAPIBaseURL are vars, not consts,
// solely so tests can point them at an httptest.Server instead of real
// GitHub.
var (
	githubAuthorizeURL = "https://github.com/login/oauth/authorize"
	githubTokenURL     = "https://github.com/login/oauth/access_token"
	githubAPIBaseURL   = "https://api.github.com"
)

func GitHubOAuthConfigFromParams(clientID, clientSecret, org, sessionSecret, publicURL string) (*GitHubOAuthConfig, error) {
	if clientID == "" || clientSecret == "" {
		return nil, nil
	}
	if org == "" {
		return nil, fmt.Errorf("github client id/secret are set but no org was given: an org-less GitHub OAuth gate authenticates but does not authorize - refusing to start rather than silently letting any GitHub user in")
	}
	if sessionSecret == "" {
		return nil, fmt.Errorf("github client id is set but no session secret was given")
	}
	publicURL = strings.TrimRight(publicURL, "/")
	if publicURL == "" {
		return nil, fmt.Errorf("github client id is set but no public URL was given: this service needs an exact redirect_uri to send GitHub, and derives no fallback from the incoming request (see oauth.go's package doc)")
	}
	return &GitHubOAuthConfig{
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		Org:           org,
		SessionSecret: sessionSecret,
		PublicURL:     publicURL,
	}, nil
}

// WithClientSecretFile reads the client secret from f from now on, so a rotated secret is used without a restart.
func (c *GitHubOAuthConfig) WithClientSecretFile(f *SecretFile) *GitHubOAuthConfig {
	if c != nil {
		c.clientSecretFile = f
	}
	return c
}

func (c *GitHubOAuthConfig) clientSecret() string {
	if v := c.clientSecretFile.Value(); v != "" {
		return v
	}
	return c.ClientSecret
}

func (c *GitHubOAuthConfig) callbackURL() string {
	if c.name != "" {
		return c.PublicURL + "/auth/callback/" + c.name
	}
	return c.PublicURL + "/auth/callback"
}

// makeStateToken is an opaque CSRF nonce: set as an HttpOnly cookie before
// redirecting to GitHub, echoed back verbatim as ?state=, and only ever
// compared for equality against its own cookie (see verifyState) - unlike
// the session cookie, it needs no signature or cross-service portability,
// since this service both sets and checks it.
func makeStateToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func verifyState(cookieValue, queryValue string) bool {
	if cookieValue == "" || queryValue == "" {
		return false
	}
	return hmac.Equal([]byte(cookieValue), []byte(queryValue))
}

// oauthCookieOpts.
func setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   int(maxAge.Seconds()),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

func deleteCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}

// Redirects to GitHub's OAuth authorize endpoint with a freshly minted CSRF state, which is also stashed in a
// short-lived cookie for authCallbackHandler to check against GitHub's echoed-back ?state=.
func authLoginHandler(cfg *GitHubOAuthConfig) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		state, err := makeStateToken()
		if err != nil {
			http.Error(w, "failed to generate OAuth state", http.StatusInternalServerError)
			return
		}
		setCookie(w, stateCookieName, state, stateTTL)
		params := url.Values{
			"client_id":    {cfg.ClientID},
			"redirect_uri": {cfg.callbackURL()},
			"scope":        {"read:org"},
			"state":        {state},
		}
		http.Redirect(w, r, githubAuthorizeURL+"?"+params.Encode(), http.StatusFound)
	}
}

// Exchanges the code for an access token, looks up the authenticated user's login, then checks their membership
// in cfg.Org - per GitHub's API, only a 204 response means "confirmed active member"; a 302 (membership exists
// but this token can't see it) or 404 (not a member) must both deny, since "can't tell" is not a safe default
// for an access gate. On success, mints and sets the same signed session cookie requireSession validates, then
// redirects to /evals (this service's own canonical UI path now - see charts/ego's HTTPRoute). roleStore, if
// non-nil (RBAC configured - see server.go's Serve), also has this user's GitHub team memberships resolved and
// cached here - the only point this service ever holds their own GitHub access token, needed to let a
// team-based RoleBinding apply to their browser session at all (see roles.go's teamCacheTTL doc comment).
func authCallbackHandler(cfg *GitHubOAuthConfig, roleStore *RoleStore) http.HandlerFunc {
	client := &http.Client{Timeout: 10 * time.Second}
	return func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("code")
		state := r.URL.Query().Get("state")
		cookieState := ""
		if c, err := r.Cookie(stateCookieName); err == nil {
			cookieState = c.Value
		}
		if code == "" || !verifyState(cookieState, state) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid or expired OAuth state"})
			return
		}

		accessToken, err := exchangeCodeForToken(client, cfg, code)
		if err != nil {
			logx.Warnf("auth: GitHub OAuth token exchange failed: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "GitHub OAuth token exchange failed"})
			return
		}

		username, userID, err := fetchGitHubUser(client, accessToken)
		if err != nil {
			logx.Warnf("auth: fetching GitHub user failed: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to fetch GitHub user"})
			return
		}

		member, err := checkOrgMembership(client, cfg.Org, username, accessToken)
		if err != nil {
			logx.Warnf("auth: checking org membership failed: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to verify org membership"})
			return
		}
		if !member {
			cfg.auditf("auth: GitHub OAuth: %s denied (not an active member of org %s)", username, cfg.Org)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": fmt.Sprintf("GitHub user %q is not an active member of the %q org", username, cfg.Org)})
			return
		}

		if same, err := cfg.pins.check(username, userID); err != nil {
			logx.Warnf("auth: checking the GitHub account of a login failed: %v", err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to verify the GitHub account"})
			return
		} else if !same {
			logx.Warnf("auth: a sign-in was refused: its login belongs to another GitHub account than the one first seen under it; an admin can forget that account with DELETE /api/admin/identities/<login>")
			cfg.auditf("auth: GitHub OAuth: %s denied (the login belongs to another GitHub account than the one first seen)", username)
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "this GitHub login was first used here by another account; ask an admin"})
			return
		}

		if roleStore != nil {
			if teams, err := FetchUserTeams(client, cfg.Org, accessToken); err != nil {
				logx.Warnf("auth: resolving GitHub team memberships failed: %v", err)
				// Signing in without teams would give them defaultRole instead of what their team grants or limits.
				if roleStore.HasTeamBindings() {
					writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to resolve team membership; try again shortly"})
					return
				}
			} else {
				roleStore.setTeams(username, teams)
			}
		}

		if roleStore != nil {
			roleStore.signedIn(username)
		}
		cfg.auditf("auth: GitHub OAuth: %s authenticated (member of %s)", username, cfg.Org)
		session := mintSessionCookie(username, cfg.SessionSecret)
		deleteCookie(w, stateCookieName)
		// A sign-in an app started ends at the app, which keeps the session; the browser gets none.
		if back, ok := appRedirectOf(r); ok {
			deleteCookie(w, appRedirectCookie)
			cfg.auditf("auth: GitHub OAuth: the session of %s goes to an app on their machine", username)
			http.Redirect(w, r, back+"?"+url.Values{"token": {session}}.Encode(), http.StatusFound)
			return
		}
		setCookie(w, sessionCookieName, session, sessionTTL)
		http.Redirect(w, r, "/evals", http.StatusFound)
	}
}

// authLogoutHandler ends the browser session and revokes its cookie. POST only: a GET could be triggered by any page that embeds a link
// or image pointing here.
func authLogoutHandler(secret string, revoked *revocations) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// The cookie itself stays valid until it expires if only the browser forgets it, so a copy would keep working.
		if c, err := r.Cookie(sessionCookieName); err == nil && revoked != nil {
			if t, ok := parseToken(c.Value, secret); ok && t.Kind == tokenKindSession {
				if err := revoked.RevokeToken(t.ID, t.Expiry); err != nil {
					logx.Warnf("auth: recording a logout failed: %v", err)
				}
			}
		}
		deleteCookie(w, sessionCookieName)
		http.Redirect(w, r, "/auth/signed-out", http.StatusSeeOther)
	}
}

func exchangeCodeForToken(client *http.Client, cfg *GitHubOAuthConfig, code string) (string, error) {
	form := url.Values{
		"client_id":     {cfg.ClientID},
		"client_secret": {cfg.clientSecret()},
		"code":          {code},
		"redirect_uri":  {cfg.callbackURL()},
	}
	req, err := http.NewRequest(http.MethodPost, githubTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub token endpoint returned %d", resp.StatusCode)
	}

	var data struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", err
	}
	if data.AccessToken == "" {
		return "", fmt.Errorf("no access_token in response (error=%q)", data.Error)
	}
	return data.AccessToken, nil
}

func fetchGitHubLogin(client *http.Client, accessToken string) (string, error) {
	login, _, err := fetchGitHubUser(client, accessToken)
	return login, err
}

// fetchGitHubUser is fetchGitHubLogin with the account's numeric id, which stays the same when the login changes.
func fetchGitHubUser(client *http.Client, accessToken string) (string, int64, error) {
	req, err := http.NewRequest(http.MethodGet, githubAPIBaseURL+"/user", nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Authorization", "token "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", 0, fmt.Errorf("%w: GitHub user endpoint returned %d", errGitHubRefused, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("GitHub user endpoint returned %d", resp.StatusCode)
	}

	var data struct {
		Login string `json:"login"`
		ID    int64  `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return "", 0, err
	}
	if data.Login == "" {
		return "", 0, fmt.Errorf("GitHub user endpoint returned no login")
	}
	return data.Login, data.ID, nil
}

// teamsFetchMaxPages/teamsFetchPerPage bound GET /user/teams pagination -
// a user in an unusually large number of teams across many orgs can't
// make FetchUserTeams loop indefinitely; 500 teams (5 pages * 100) is far
// beyond any real GitHub org's team count.
const (
	teamsFetchMaxPages = 5
	teamsFetchPerPage  = 100
)

// FetchUserTeams returns the "org/slug" team memberships (filtered to
// org) of the GitHub user identified by accessToken, via GET /user/teams -
// the only GitHub API that lists a user's *own* teams without requiring
// org-admin privileges. Used exclusively to resolve team-based
// RoleBinding subjects (see roles.go); never to gate org membership
// itself - checkOrgMembership remains the sole authority for "is this
// user allowed in at all".
func FetchUserTeams(client *http.Client, org, accessToken string) ([]string, error) {
	var slugs []string
	for page := 1; page <= teamsFetchMaxPages; page++ {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/user/teams?per_page=%d&page=%d", githubAPIBaseURL, teamsFetchPerPage, page), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "token "+accessToken)
		req.Header.Set("Accept", "application/vnd.github+json")

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		var batch []struct {
			Slug         string `json:"slug"`
			Organization struct {
				Login string `json:"login"`
			} `json:"organization"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&batch)
		status := resp.StatusCode
		resp.Body.Close()
		if status != http.StatusOK {
			return nil, fmt.Errorf("GitHub /user/teams returned %d", status)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, t := range batch {
			if strings.EqualFold(t.Organization.Login, org) {
				slugs = append(slugs, org+"/"+t.Slug)
			}
		}
		if len(batch) < teamsFetchPerPage {
			break
		}
	}
	return slugs, nil
}

func checkOrgMembership(client *http.Client, org, username, accessToken string) (bool, error) {
	membershipURL := fmt.Sprintf("%s/orgs/%s/members/%s", githubAPIBaseURL, url.PathEscape(org), url.PathEscape(username))
	req, err := http.NewRequest(http.MethodGet, membershipURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "token "+accessToken)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return true, nil
	case http.StatusNotFound, http.StatusFound, http.StatusUnauthorized, http.StatusForbidden:
		// GitHub's answers for "not a member", "not visible to this token" and a bad token: a refusal.
		return false, nil
	}
	// Anything else (a rate limit, a 5xx) says nothing about membership.
	return false, fmt.Errorf("GitHub membership endpoint returned %d", resp.StatusCode)
}

// errGitHubRefused marks a lookup that GitHub answered with "this token is not valid", as opposed to one that did
// not get an answer. Only a refusal is remembered and counted against the caller's source.
var errGitHubRefused = errors.New("github refused the token")
