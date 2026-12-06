// mcpoauth.go lets an MCP client sign a person in to /mcp instead of being handed a token: the OAuth 2.1
// authorization-code flow with PKCE, discovery (RFC 9728 and RFC 8414) and dynamic client registration (RFC 7591), as
// MCP clients expect it. ego is the authorization server and signs people in with its own GitHub sign-in.
//
// It works the way the Triage core's MCP sign-in does:
//
//   - A client is public: PKCE, no secret. It may be sent back to the loopback interface, to a native app's own URI
//     scheme with a host, or to an https URL the operator listed (--mcp-redirect-uris; none by default).
//   - /authorize takes the browser's ego session and shows the person what the app asks for: which app, where the
//     code goes, and what it may do. Only their own click on Allow, a POST of this server's page bound to their
//     session, answers with a code. A browser that is not signed in is sent to sign in, and starts the connection
//     again afterwards.
//   - The scope an app asks for is what it gets, capped by the person's role: write only with ego:mcp.write, the admin
//     tools only with ego:mcp.admin. An app that names no scope reads and writes, never administers.
//   - A token names the person, not what they may do: every request resolves their role bindings again.
//   - Tokens are random and ego keeps their hashes, keyed with the session secret, so a new secret ends every
//     sign-in. An access token lives an hour. A refresh token is replaced at every use and says, under the secret,
//     which sign-in and which turn it is; an earlier turn presented again ends the sign-in, as a copy of it exists.
//     A sign-in ends after SignInTTL at the latest. Org membership and teams are asked of GitHub at the browser
//     sign-in only, so a sign-in stops refreshing mcpRecheckAfter after GitHub was last asked: the person signs in
//     again, and somebody who left the org or a team loses what it gave them within that time. Sooner, an admin cuts
//     a person off with a revocation (POST /api/admin/revocations, by subject), or by removing their role binding.
package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
)

// identityMCPOAuth is a person signed in to /mcp through an MCP client.
const identityMCPOAuth = "mcp-oauth"

// The scopes. Write is what lets a client register corrections and label; without it the client reads. Admin is what
// lets it use the admin tools (role bindings, tokens, purge), and only when the person is an admin of everything.
const (
	scopeMCPRead  = "ego:mcp.read"
	scopeMCPWrite = "ego:mcp.write"
	scopeMCPAdmin = "ego:mcp.admin"
)

const (
	mcpAccessPrefix  = "egoa_"
	mcpRefreshPrefix = "egor_"

	mcpCodeTTL   = 2 * time.Minute
	mcpAccessTTL = time.Hour

	// DefaultMCPSignInTTL, MinMCPSignInTTL and MaxMCPSignInTTL are the default and the bounds of --mcp-signin-ttl.
	DefaultMCPSignInTTL = 7 * 24 * time.Hour
	MinMCPSignInTTL     = time.Hour
	MaxMCPSignInTTL     = 30 * 24 * time.Hour

	// mcpRecheckAfter is how long after GitHub was last asked about a person's org and teams their MCP sign-in still
	// refreshes. Past it the app signs them in again through the browser, which asks GitHub again.
	mcpRecheckAfter = 24 * time.Hour

	// Bounds on what unauthenticated callers can make this server keep.
	maxMCPClients = 1000
	maxMCPCodes   = 1000
	// maxMCPCodesPerUser bounds the codes one person has waiting, so nobody holds up everybody else's sign-in.
	maxMCPCodesPerUser  = 10
	maxMCPGrantsPerUser = 20
	maxMCPRedirectURIs  = 10
	maxMCPRedirectBytes = 512
	maxMCPClientName    = 100
	maxMCPStateBytes    = 4096
	maxMCPBodyBytes     = 16 << 10

	protectedResource  = "/.well-known/oauth-protected-resource"
	authServerMetadata = "/.well-known/oauth-authorization-server"
)

// mcpGrant is one sign-in of one client.
type mcpGrant struct {
	ID         string `json:"id"`
	ClientID   string `json:"clientId"`
	ClientName string `json:"clientName,omitempty"`
	Username   string `json:"username"`
	// Scope is what the token answers with: what the person's role allowed when they signed in. What a call may do
	// is resolved again every time.
	Scope      string   `json:"scope"`
	Teams      []string `json:"teams,omitempty"`
	TeamsKnown bool     `json:"teamsKnown"`
	// SessionIssued is when the browser session that allowed this began: a revocation of the person after that
	// moment ends it, however late the code was traded.
	SessionIssued int64 `json:"sessionIssued"`
	SignedIn      int64 `json:"signedIn"`
	// Checked is when GitHub was last asked about the person's org membership and teams (their browser sign-in).
	Checked int64 `json:"checked"`
	Expires int64 `json:"expires"`
	// RedirectURI and Org are what the sign-in was allowed under: it ends when the server no longer allows them.
	RedirectURI string `json:"redirectUri"`
	Org         string `json:"org"`

	AccessHash    string `json:"accessHash"`
	AccessExpires int64  `json:"accessExpires"`
	RefreshHash   string `json:"refreshHash"`
	// Turn counts the refreshes.
	Turn int `json:"turn"`
}

// asToken is the grant as the revocation list knows it: an admin revokes one by its id, or all of a person's by name.
func (g *mcpGrant) asToken() authToken {
	return authToken{ID: g.ID, Username: g.Username, IssuedAt: g.SessionIssued}
}

type mcpClient struct {
	name         string
	redirectURIs []string
	at           time.Time
}

type mcpCode struct {
	grant mcpGrant
	// sessionID is the browser session that allowed it: logging out before the code is traded cancels it.
	sessionID   string
	challenge   string
	redirectURI string
	expires     time.Time
}

// mcpAuthorizer is the authorization server. A nil one means MCP sign-in is off.
type mcpAuthorizer struct {
	publicURL     string
	org           string
	secret        string
	signInTTL     time.Duration
	exactRedirect map[string]bool
	revoked       *revocations
	roles         *RoleStore
	archive       *SQLiteStore
	now           func() time.Time

	mu      sync.Mutex
	clients map[string]mcpClient
	codes   map[string]mcpCode
	grants  map[string]*mcpGrant
}

// newMCPAuthorizer builds the authorization server, or nil when there is nothing to sign in with: no GitHub sign-in,
// no roles, or the operator turned it off.
func newMCPAuthorizer(cfg *GitHubOAuthConfig, roles *RoleStore, revoked *revocations, archive *SQLiteStore) (*mcpAuthorizer, error) {
	if cfg == nil || cfg.NoMCPSignIn || roles == nil || cfg.PublicURL == "" || cfg.SessionSecret == "" {
		return nil, nil
	}
	ttl := cfg.MCPSignInTTL
	if ttl == 0 {
		ttl = DefaultMCPSignInTTL
	}
	a := &mcpAuthorizer{
		publicURL: cfg.PublicURL, org: cfg.Org, secret: cfg.SessionSecret, signInTTL: ttl, exactRedirect: map[string]bool{},
		revoked: revoked, roles: roles, archive: archive, now: time.Now,
		clients: map[string]mcpClient{}, codes: map[string]mcpCode{}, grants: map[string]*mcpGrant{},
	}
	for _, u := range cfg.MCPRedirectURIs {
		if u = strings.TrimSpace(u); u == "" {
			continue
		}
		key, ok := exactRedirectKey(u)
		if !ok {
			return nil, errors.New("--mcp-redirect-uris: " + u + " is not an https URL with a host and a path, without port, query or fragment")
		}
		a.exactRedirect[key] = true
	}
	if archive != nil {
		rows, err := archive.listMCPGrants()
		if err != nil {
			return nil, err
		}
		var dropped []string
		for _, g := range rows {
			// A shorter --mcp-signin-ttl, another org or a callback no longer listed applies to old sign-ins too.
			g.Expires = min(g.Expires, g.SignedIn+int64(ttl/time.Second))
			if g.Checked == 0 { // made before the check was kept: GitHub was asked at the browser sign-in.
				g.Checked = g.SessionIssued
			}
			g.AccessExpires = min(g.AccessExpires, g.Checked+int64(mcpRecheckAfter/time.Second))
			g.AccessExpires = min(g.AccessExpires, g.Expires)
			if g.Expires <= a.now().Unix() || g.Org != cfg.Org || !a.redirectAllowed(g.RedirectURI) {
				dropped = append(dropped, g.ID)
				continue
			}
			a.grants[g.ID] = g
		}
		if len(dropped) > 0 {
			if err := archive.saveMCPGrant(nil, dropped); err != nil {
				// They are left out of memory all the same; the next start tries again.
				logx.Errorf("mcp sign-in: %v", err)
			}
		}
	}
	roles.setOnTeams(a.learnTeams)
	roles.setOnSignIn(a.learnSignIn)
	return a, nil
}

// learnTeams puts newly read team memberships into the person's sign-ins, so what a client holds never goes back to
// teams they have since left. It does not renew the GitHub check: a reading may come from a cache.
func (a *mcpAuthorizer) learnTeams(username string, teams []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, g := range a.grants {
		if !strings.EqualFold(g.Username, username) || (g.TeamsKnown && slices.Equal(g.Teams, teams)) {
			continue
		}
		g.Teams, g.TeamsKnown = slices.Clone(teams), true
		if err := a.saveLocked(g, nil); err != nil {
			logx.Errorf("mcp sign-in: %v", err)
		}
	}
	for k, c := range a.codes {
		if strings.EqualFold(c.grant.Username, username) {
			c.grant.Teams, c.grant.TeamsKnown = slices.Clone(teams), true
			a.codes[k] = c
		}
	}
}

// learnSignIn renews the GitHub check of the person's sign-ins: they just signed in in the browser, after GitHub
// confirmed their org membership, so the sign-ins may renew for another mcpRecheckAfter.
func (a *mcpAuthorizer) learnSignIn(username string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now().Unix()
	for _, g := range a.grants {
		if strings.EqualFold(g.Username, username) {
			g.Checked = now
			if err := a.saveLocked(g, nil); err != nil {
				logx.Errorf("mcp sign-in: %v", err)
			}
		}
	}
}

// register adds the sign-in's public endpoints to mux. None of them is behind the login: a client uses them to get
// one. /authorize reads the session cookie itself.
func (a *mcpAuthorizer) register(mux *http.ServeMux) {
	for _, p := range []string{protectedResource, protectedResource + mcpPath} {
		mux.HandleFunc(p, a.resourceMetadata)
	}
	for _, p := range []string{authServerMetadata, authServerMetadata + mcpPath} {
		mux.HandleFunc(p, a.serverMetadata)
	}
	// Registration is not limited per caller: behind a gateway every caller shares one address, so a limit would let
	// one of them stop every first sign-in. What it keeps is bounded (maxMCPClients, the oldest go first), and a
	// client that was pushed out is still accepted at the addresses registration allows; the consent page then names
	// it as unregistered.
	mux.HandleFunc("/register", a.handleRegister)
	mux.HandleFunc("/authorize", a.handleAuthorize)
	mux.HandleFunc("/token", a.handleToken)
}

// challenge is the WWW-Authenticate of a 401 on /mcp without a token: where a client learns how to sign in. It says
// it twice: as the standard does (RFC 9728, resource_metadata naming the protected resource's document), and as the
// Triage core words it (resource_metadata_uri naming the authorization server's), which apps in use sign in with.
func (a *mcpAuthorizer) challenge() string {
	return `Bearer realm="` + a.publicURL + `", ` + a.resourceMetadataParam() + `, resource_metadata_uri="` + a.publicURL + authServerMetadata + `"`
}

func (a *mcpAuthorizer) resourceMetadataParam() string {
	return `resource_metadata="` + a.publicURL + protectedResource + mcpPath + `"`
}

// gate lets an access token of this server through to direct, the role-resolving handler, and everything else to
// next, whose 401 then says how to sign in.
func (a *mcpAuthorizer) gate(direct, next http.Handler) http.Handler {
	if a == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if ok && strings.HasPrefix(token, mcpAccessPrefix) {
			id, found := a.identify(token)
			if !found {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+a.publicURL+`", error="invalid_token", `+a.resourceMetadataParam())
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not authenticated"})
				return
			}
			direct.ServeHTTP(w, r.WithContext(withIdentity(r.Context(), id)))
			return
		}
		next.ServeHTTP(w, r.WithContext(withAuthChallenge(r.Context(), a.challenge())))
	})
}

// identify is the person an access token stands for.
func (a *mcpAuthorizer) identify(token string) (identity, bool) {
	hash := a.hash(token)
	a.mu.Lock()
	var g mcpGrant
	found := false
	for _, have := range a.grants {
		if have.AccessHash == hash {
			g, found = *have, true
			break
		}
	}
	a.mu.Unlock()
	now := a.now().Unix()
	if !found || now >= g.AccessExpires || now >= g.Expires || a.revoked.revoked(g.asToken()) {
		return identity{}, false
	}
	return identity{
		Username: g.Username, Kind: identityMCPOAuth, TokenID: g.ID, Expiry: g.AccessExpires,
		Teams: g.Teams, TeamsKnown: g.TeamsKnown, Scope: g.Scope,
	}, true
}

// ─── discovery ─────────────────────────────────────────────────────────────

func (a *mcpAuthorizer) resourceMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 a.publicURL + mcpPath,
		"authorization_servers":    []string{a.publicURL},
		"scopes_supported":         []string{scopeMCPRead, scopeMCPWrite, scopeMCPAdmin},
		"bearer_methods_supported": []string{"header"},
	})
}

func (a *mcpAuthorizer) serverMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                a.publicURL,
		"authorization_endpoint":                a.publicURL + "/authorize",
		"token_endpoint":                        a.publicURL + "/token",
		"registration_endpoint":                 a.publicURL + "/register",
		"scopes_supported":                      []string{scopeMCPRead, scopeMCPWrite, scopeMCPAdmin},
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// ─── where a client may be sent back to ────────────────────────────────────

func isLoopbackHost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

// exactRedirectKey is the comparison form of a listed https redirect URI.
func exactRedirectKey(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.Port() != "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.Opaque != "" || slices.Contains(strings.Split(u.Path, "/"), "..") {
		return "", false
	}
	return "https://" + strings.ToLower(u.Hostname()) + u.EscapedPath(), true
}

// redirectAllowed reports whether a code may be sent to raw, by the Triage core's rule: a loopback listener on the
// person's own device (RFC 8252), a native app's own URI scheme with a host, or an https URL the operator listed.
// Printable ASCII only, in the address and in its decoded host: a letter that merely looks like another, or folds to
// it, is another host.
func (a *mcpAuthorizer) redirectAllowed(raw string) bool {
	notASCII := func(r rune) bool { return r < 0x21 || r > 0x7e }
	if len(raw) > maxMCPRedirectBytes || strings.ContainsFunc(raw, notASCII) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Fragment != "" || u.User != nil || strings.Contains(raw, "#") ||
		strings.ContainsFunc(u.Hostname(), notASCII) {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		// An app's own scheme. Schemes a browser gives to content or files are never an app's.
		switch strings.ToLower(u.Scheme) {
		case "javascript", "data", "vbscript", "file", "blob", "about", "ftp", "ws", "wss", "filesystem", "view-source":
			return false
		}
		return true
	}
	if isLoopbackHost(u.Hostname()) {
		return true
	}
	key, ok := exactRedirectKey(raw)
	return ok && a.exactRedirect[key]
}

// sameRedirect reports whether presented is the registered URI. A native client listens on a new port every time,
// so on the loopback interface the port may differ (RFC 8252 section 7.3).
func sameRedirect(registered, presented string) bool {
	if registered == presented {
		return true
	}
	r, err1 := url.Parse(registered)
	p, err2 := url.Parse(presented)
	if err1 != nil || err2 != nil || !isLoopbackHost(r.Hostname()) || !isLoopbackHost(p.Hostname()) {
		return false
	}
	return r.Scheme == p.Scheme && r.EscapedPath() == p.EscapedPath() && r.RawQuery == p.RawQuery
}

// clientFor checks that a code for clientID may go to redirectURI, and returns the name the client gave. A client
// this process does not know (it restarted since the registration, and clients keep their id) is accepted at any
// address registration would accept: registration is open, so refusing it would protect nothing.
func (a *mcpAuthorizer) clientFor(clientID, redirectURI string) (name string, ok bool) {
	if clientID == "" || len(clientID) > 128 || !a.redirectAllowed(redirectURI) {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c, known := a.clients[clientID]
	if !known {
		return "", true
	}
	for _, reg := range c.redirectURIs {
		if sameRedirect(reg, redirectURI) {
			return c.name, true
		}
	}
	return "", false
}

// ─── registration ──────────────────────────────────────────────────────────

func oauthError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func (a *mcpAuthorizer) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ClientName   string   `json:"client_name"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMCPBodyBytes)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "cannot read the registration")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxMCPRedirectURIs {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "give 1 to 10 redirect_uris")
		return
	}
	for _, u := range req.RedirectURIs {
		if !a.redirectAllowed(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri",
				"a redirect_uri must be on the loopback interface, use the app's own URI scheme, or be one this server lists (--mcp-redirect-uris)")
			return
		}
	}
	name := clipRunes(strings.TrimSpace(req.ClientName), maxMCPClientName)
	id := newRandomID("mcpc")
	now := a.now()
	a.mu.Lock()
	if len(a.clients) >= maxMCPClients {
		oldest := ""
		for k, c := range a.clients {
			if oldest == "" || c.at.Before(a.clients[oldest].at) {
				oldest = k
			}
		}
		delete(a.clients, oldest)
	}
	a.clients[id] = mcpClient{name: name, redirectURIs: slices.Clone(req.RedirectURIs), at: now}
	a.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "client_id_issued_at": now.Unix(), "client_name": name, "redirect_uris": req.RedirectURIs,
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "scope": scopeMCPRead + " " + scopeMCPWrite + " " + scopeMCPAdmin,
	})
}

// ─── authorization ─────────────────────────────────────────────────────────

type mcpAuthRequest struct {
	ClientID, RedirectURI, State, Challenge, Scope, Resource, ClientName string
}

// parseAuthRequest reads and checks an authorization request. What it refuses is answered here, never at the
// redirect URI: until the URI is checked, sending the browser there is what must not happen.
func (a *mcpAuthorizer) parseAuthRequest(q url.Values) (mcpAuthRequest, string) {
	req := mcpAuthRequest{
		ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), State: q.Get("state"),
		Challenge: q.Get("code_challenge"), Scope: q.Get("scope"), Resource: q.Get("resource"),
	}
	name, ok := a.clientFor(req.ClientID, req.RedirectURI)
	req.ClientName = name
	switch {
	case !ok:
		return req, "this app may not be sent back to that address (redirect_uri)"
	case q.Get("response_type") != "code":
		return req, "only response_type=code is supported"
	case q.Get("code_challenge_method") != "S256" || req.Challenge == "" || len(req.Challenge) > 128:
		return req, "PKCE with an S256 code_challenge is required"
	case len(req.State) > maxMCPStateBytes || len(req.Scope) > maxMCPStateBytes:
		return req, "state or scope is too long"
	case !a.ownResource(req.Resource):
		return req, "the resource is not this server"
	}
	return req, ""
}

// ownResource accepts the resource indicator (RFC 8707) of this server, or none.
func (a *mcpAuthorizer) ownResource(res string) bool {
	res = strings.TrimSuffix(res, "/")
	return res == "" || res == a.publicURL+mcpPath || res == a.publicURL
}

// signedInUser is the session of the person at the browser, with their access. ok is false when they must sign in
// (again): no live session, or their teams are not known and a team binding could change what they get.
func (a *mcpAuthorizer) signedInUser(r *http.Request) (session authToken, teams []string, known bool, info RoleInfo, ok bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return session, nil, false, info, false
	}
	t, valid := parseToken(c.Value, a.secret)
	if !valid || t.Kind != tokenKindSession || a.revoked.revoked(t) {
		return session, nil, false, info, false
	}
	teams, known = a.roles.getTeams(t.Username)
	info = a.roles.EffectiveRole(t.Username, teams, known)
	if info.Unresolved || (!known && a.roles.HasTeamBindings()) {
		return session, nil, false, info, false
	}
	return t, teams, known, info, true
}

// destination names where a code goes, for the audit log.
func destination(redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	return u.Scheme + "://" + u.Host
}

// grantedScope is what the app gets: what it asked for, capped by the person's role. Write comes with a member's
// role, admin only with an admin of everything; read always. An app that names no scope reads and writes.
func grantedScope(requested string, info RoleInfo) string {
	asked := strings.Fields(requested)
	if len(asked) == 0 {
		asked = []string{scopeMCPRead, scopeMCPWrite}
	}
	out := []string{scopeMCPRead}
	if slices.Contains(asked, scopeMCPWrite) && info.Role.rank() >= RoleMember.rank() {
		out = append(out, scopeMCPWrite)
	}
	if slices.Contains(asked, scopeMCPAdmin) && info.IsAdmin {
		// Admin includes write: an admin's app never ends up able to change access but not to label.
		if !slices.Contains(out, scopeMCPWrite) {
			out = append(out, scopeMCPWrite)
		}
		out = append(out, scopeMCPAdmin)
	}
	return strings.Join(out, " ")
}

// capToScope narrows what a person may do to what their app's sign-in was granted.
func capToScope(info RoleInfo, scope string) RoleInfo {
	granted := strings.Fields(scope)
	if !slices.Contains(granted, scopeMCPAdmin) {
		info.IsAdmin = false
		if info.Role.rank() > RoleMember.rank() {
			info.Role = RoleMember
		}
	}
	if !slices.Contains(granted, scopeMCPWrite) && info.Role.rank() > RoleViewer.rank() {
		info.Role = RoleViewer
	}
	return info
}

// consentMark binds the Allow form to the browser session and to the request it shows, so only the person's own
// click on this server's page issues a code.
func (a *mcpAuthorizer) consentMark(sessionID string, req mcpAuthRequest) string {
	return a.mac("ego-mcp-consent", sessionID, req.ClientID, req.RedirectURI, req.Challenge, req.Scope, req.State, req.Resource)
}

// handleAuthorize shows the person what an app asks for (GET) and, on their Allow, answers with a code (POST).
func (a *mcpAuthorizer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	var q url.Values
	switch r.Method {
	case http.MethodGet:
		q = r.URL.Query()
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxMCPBodyBytes)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		q = r.PostForm
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	req, refused := a.parseAuthRequest(q)
	if refused != "" {
		http.Error(w, "invalid request: "+refused, http.StatusBadRequest)
		return
	}
	// Not signed in: sign in, then start the connection again from the app. No return address is kept.
	session, teams, known, info, ok := a.signedInUser(r)
	if !ok {
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	if info.Role == RoleNone {
		http.Error(w, "no access: no role binding covers you; ask an admin to add you or your team", http.StatusForbidden)
		return
	}
	target, err := url.Parse(req.RedirectURI)
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	scope := grantedScope(req.Scope, info)
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet {
		a.writeConsent(w, target, req, session, scope)
		return
	}
	if !hmac.Equal([]byte(q.Get("consent")), []byte(a.consentMark(session.ID, req))) {
		http.Error(w, "this approval did not come from your ego session: start the connection again from the app", http.StatusForbidden)
		return
	}
	answer := target.Query()
	if req.State != "" {
		answer.Set("state", req.State)
	}
	if q.Get("decision") != "allow" {
		answer.Set("error", "access_denied")
		target.RawQuery = answer.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
		return
	}
	code := randomSecret("egoc_")
	now := a.now()
	a.mu.Lock()
	for k, c := range a.codes {
		if now.After(c.expires) {
			delete(a.codes, k)
		}
	}
	mine := 0
	for _, c := range a.codes {
		if strings.EqualFold(c.grant.Username, session.Username) {
			mine++
		}
	}
	if mine >= maxMCPCodesPerUser {
		a.mu.Unlock()
		http.Error(w, "you have too many sign-ins in progress; finish one or wait two minutes", http.StatusTooManyRequests)
		return
	}
	if len(a.codes) >= maxMCPCodes {
		a.mu.Unlock()
		http.Error(w, "too many sign-ins in progress; try again shortly", http.StatusServiceUnavailable)
		return
	}
	a.codes[a.hash(code)] = mcpCode{
		grant: mcpGrant{ClientID: req.ClientID, ClientName: req.ClientName, Username: session.Username, Scope: scope, Teams: teams,
			TeamsKnown: known, SessionIssued: session.IssuedAt, Checked: session.IssuedAt, RedirectURI: req.RedirectURI, Org: a.org},
		sessionID: session.ID, challenge: req.Challenge, redirectURI: req.RedirectURI, expires: now.Add(mcpCodeTTL),
	}
	a.mu.Unlock()
	answer.Set("code", code)
	target.RawQuery = answer.Encode()
	http.Redirect(w, r, target.String(), http.StatusFound)
}

// scopeWords says a granted scope in plain words for the consent page.
func scopeWords(scope string) []string {
	words := []string{"read findings, scores, sessions and usage you can see"}
	granted := strings.Fields(scope)
	if slices.Contains(granted, scopeMCPWrite) {
		words = append(words, "register corrections and label scores")
	}
	if slices.Contains(granted, scopeMCPAdmin) {
		words = append(words, "use the admin tools: change role bindings, mint and revoke tokens, purge sessions")
	}
	return words
}

// writeConsent is the page that asks the person. The form may be sent only here, and the answer only to the app's own
// address: the page's form-action names both.
func (a *mcpAuthorizer) writeConsent(w http.ResponseWriter, target *url.URL, req mcpAuthRequest, session authToken, scope string) {
	app := req.ClientName
	if app == "" {
		app = "An app that did not register here"
	}
	back := target.Scheme + ":"
	// A CSP host source has no IPv6 literal, so an app listening on [::1] is named by its scheme: the address the
	// form's answer goes to is this server's choice, already checked, not the page's.
	if (target.Scheme == "http" || target.Scheme == "https") && !strings.Contains(target.Hostname(), ":") {
		back = target.Scheme + "://" + target.Host
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'self' "+back)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	esc := html.EscapeString
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html><head><meta charset="utf-8"><title>Allow access to ego?</title>` +
		`<style>body{font-family:system-ui,sans-serif;max-width:34rem;margin:3rem auto;padding:0 1rem;line-height:1.5}` +
		`code{word-break:break-all}button{font-size:1rem;padding:.4rem 1.2rem;margin-right:.6rem}</style></head><body>`)
	b.WriteString(`<h1>Allow access to ego?</h1><p><strong>` + esc(app) + `</strong> asks to act as <strong>` + esc(session.Username) +
		`</strong>. Its code goes to <code>` + esc(destination(req.RedirectURI)) + `</code>.</p><p>It may:</p><ul>`)
	for _, what := range scopeWords(scope) {
		b.WriteString(`<li>` + esc(what) + `</li>`)
	}
	b.WriteString(`</ul><p>Allow only an app you started yourself just now.</p><form method="post" action="/authorize">`)
	fields := [][2]string{{"response_type", "code"}, {"client_id", req.ClientID}, {"redirect_uri", req.RedirectURI},
		{"state", req.State}, {"code_challenge", req.Challenge}, {"code_challenge_method", "S256"}, {"scope", req.Scope},
		{"resource", req.Resource}, {"consent", a.consentMark(session.ID, req)}}
	for _, f := range fields {
		b.WriteString(`<input type="hidden" name="` + f[0] + `" value="` + esc(f[1]) + `">`)
	}
	b.WriteString(`<button type="submit" name="decision" value="allow">Allow</button>` +
		`<button type="submit" name="decision" value="deny">Deny</button></form></body></html>`)
	_, _ = w.Write([]byte(b.String()))
}

// ─── tokens ────────────────────────────────────────────────────────────────

func randomSecret(prefix string) string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic("mcp sign-in: no randomness: " + err.Error()) // a guessable token must never be issued.
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf)
}

// hash is a token or code as it is kept: keyed with the session secret, so replacing the secret ends them all.
func (a *mcpAuthorizer) hash(token string) string { return a.mac("ego-mcp-token", token) }

func (a *mcpAuthorizer) mac(parts ...string) string {
	mac := hmac.New(sha256.New, []byte(a.secret))
	for _, v := range parts {
		mac.Write([]byte(strconv.Itoa(len(v)) + ":" + v))
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// pkceMatches checks an S256 code_verifier against the stored challenge. RFC 7636 4.1: a verifier is
// 43 to 128 characters from [A-Za-z0-9-._~]; anything else is refused before hashing.
func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

func (a *mcpAuthorizer) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, maxMCPBodyBytes)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "cannot read the form")
		return
	}
	if !a.ownResource(r.PostForm.Get("resource")) {
		oauthError(w, http.StatusBadRequest, "invalid_target", "the resource is not this server")
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		a.redeemCode(w, r.PostForm)
	case "refresh_token":
		a.refresh(w, r.PostForm)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
	}
}

func (a *mcpAuthorizer) redeemCode(w http.ResponseWriter, form url.Values) {
	invalid := func(why string) { oauthError(w, http.StatusBadRequest, "invalid_grant", why) }
	key := a.hash(form.Get("code"))
	a.mu.Lock()
	c, found := a.codes[key]
	delete(a.codes, key) // single use, whatever comes of it.
	a.mu.Unlock()
	now := a.now()
	switch {
	case !found || now.After(c.expires):
		invalid("the code is invalid or expired")
	case !pkceMatches(form.Get("code_verifier"), c.challenge):
		invalid("PKCE verification failed")
	// PKCE binds the code to whoever asked for it; a request that leaves client_id out is not refused, one that
	// names another is.
	case form.Get("client_id") != "" && form.Get("client_id") != c.grant.ClientID:
		invalid("client_id does not match the code")
	case form.Get("redirect_uri") != "" && form.Get("redirect_uri") != c.redirectURI:
		invalid("redirect_uri does not match the code")
	default:
		g := c.grant
		g.ID = newRandomID("mcpg")
		g.SignedIn = now.Unix()
		g.Expires = now.Add(a.signInTTL).Unix()
		// The browser sign-in that allowed the code is too old to stand for a GitHub check: a grant made now would be
		// over at once.
		if now.Unix() >= g.Checked+int64(mcpRecheckAfter/time.Second) {
			invalid("your GitHub org and team membership must be checked again: sign in again")
			return
		}
		if a.revoked.revoked(g.asToken()) || a.revoked.revoked(authToken{ID: c.sessionID, Username: g.Username, IssuedAt: g.SessionIssued}) {
			invalid("access was revoked")
			return
		}
		a.mu.Lock()
		dropped := a.makeRoomLocked(g.Username, now)
		access, refresh := a.rotateLocked(&g, now)
		a.grants[g.ID] = &g
		err := a.saveLocked(&g, dropped)
		if err != nil {
			delete(a.grants, g.ID)
		}
		a.mu.Unlock()
		if err != nil {
			logx.Errorf("mcp sign-in: %v", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "cannot issue a token")
			return
		}
		// The id here is what a revocation of this one sign-in names.
		auditLog(withIdentity(context.Background(), identity{Username: g.Username, Kind: identityMCPOAuth}), "mcp.signin",
			"signInId", g.ID, "client", g.ClientName, "to", destination(g.RedirectURI), "scope", g.Scope)
		writeTokens(w, &g, access, refresh, now)
	}
}

// refresh replaces a refresh token with a new one and a new access token.
func (a *mcpAuthorizer) refresh(w http.ResponseWriter, form url.Values) {
	invalid := func(why string) { oauthError(w, http.StatusBadRequest, "invalid_grant", why) }
	presented := form.Get("refresh_token")
	id, turn, ok := a.readRefresh(presented)
	if !ok {
		invalid("the refresh token is invalid or expired")
		return
	}
	now := a.now()
	a.mu.Lock()
	g := a.grants[id]
	if g == nil {
		a.mu.Unlock()
		invalid("the refresh token is invalid or expired")
		return
	}
	// The client is checked first: a token presented by somebody else changes nothing.
	if form.Get("client_id") != g.ClientID {
		a.mu.Unlock()
		invalid("client_id does not match the refresh token")
		return
	}
	// end removes the sign-in. It is revoked as well, so removing the row failing does not by itself bring it back.
	end := func(why string) {
		delete(a.grants, g.ID)
		if err := a.saveLocked(nil, []string{g.ID}); err != nil {
			logx.Errorf("mcp sign-in: %v", err)
		}
		a.mu.Unlock()
		if a.revoked != nil {
			if err := a.revoked.RevokeToken(g.ID, g.Expires); err != nil {
				logx.Errorf("mcp sign-in: recording the end of a sign-in: %v", err)
			}
		}
		invalid(why)
	}
	switch {
	case turn != g.Turn || a.hash(presented) != g.RefreshHash:
		logx.Warnf("mcp sign-in: a refresh token was used twice; the sign-in %s is ended", g.ID)
		end("this refresh token was already used: sign in again")
		return
	case now.Unix() >= g.Expires:
		end("the sign-in has expired: sign in again")
		return
	case now.Unix() >= g.Checked+int64(mcpRecheckAfter/time.Second):
		end("your GitHub org and team membership must be checked again: sign in again")
		return
	case a.revoked.revoked(g.asToken()):
		end("access was revoked")
		return
	}
	// The lock is held across the role check, so one of two uses of a token at the same moment finds it spent. The
	// order is always this lock, then the role store's.
	teams, known := a.roles.getTeams(g.Username)
	if !known {
		teams, known = g.Teams, g.TeamsKnown
	}
	info := a.roles.EffectiveRole(g.Username, teams, known)
	if !info.Unresolved && info.Role == RoleNone {
		end("this account no longer has access")
		return
	}
	updated := *g
	updated.Turn++
	access, refresh := a.rotateLocked(&updated, now)
	if err := a.saveLocked(&updated, nil); err != nil {
		a.mu.Unlock()
		logx.Errorf("mcp sign-in: %v", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "cannot issue a token")
		return
	}
	a.grants[updated.ID] = &updated
	a.mu.Unlock()
	writeTokens(w, &updated, access, refresh, now)
}

// rotateLocked gives g new tokens, never outliving the sign-in.
func (a *mcpAuthorizer) rotateLocked(g *mcpGrant, now time.Time) (access, refresh string) {
	access = randomSecret(mcpAccessPrefix)
	refresh = a.newRefresh(g.ID, g.Turn)
	g.AccessHash, g.RefreshHash = a.hash(access), a.hash(refresh)
	g.AccessExpires = min(now.Add(mcpAccessTTL).Unix(), g.Expires, g.Checked+int64(mcpRecheckAfter/time.Second))
	return access, refresh
}

// newRefresh is a refresh token: the sign-in and turn it belongs to, a random part, and the server's mark over the
// three. The mark is what lets an old turn be known for a used one however long ago it was.
func (a *mcpAuthorizer) newRefresh(id string, turn int) string {
	n, nonce := strconv.Itoa(turn), randomSecret("")
	return mcpRefreshPrefix + id + "~" + n + "~" + nonce + "~" + a.mac("ego-mcp-refresh", id, n, nonce)
}

func (a *mcpAuthorizer) readRefresh(token string) (id string, turn int, ok bool) {
	rest, found := strings.CutPrefix(token, mcpRefreshPrefix)
	parts := strings.Split(rest, "~")
	if !found || len(parts) != 4 || !hmac.Equal([]byte(parts[3]), []byte(a.mac("ego-mcp-refresh", parts[0], parts[1], parts[2]))) {
		return "", 0, false
	}
	turn, err := strconv.Atoi(parts[1])
	return parts[0], turn, err == nil
}

// makeRoomLocked drops expired sign-ins, and the person's oldest past the bound, and returns their ids.
func (a *mcpAuthorizer) makeRoomLocked(username string, now time.Time) []string {
	var dropped []string
	var theirs []*mcpGrant
	for id, g := range a.grants {
		if now.Unix() >= g.Expires {
			dropped = append(dropped, id)
		} else if strings.EqualFold(g.Username, username) {
			theirs = append(theirs, g)
		}
	}
	sort.Slice(theirs, func(i, j int) bool { return theirs[i].SignedIn < theirs[j].SignedIn })
	for i := 0; i <= len(theirs)-maxMCPGrantsPerUser; i++ {
		dropped = append(dropped, theirs[i].ID)
	}
	for _, id := range dropped {
		delete(a.grants, id)
	}
	return dropped
}

// saveLocked writes a changed sign-in and removes the dropped ones.
func (a *mcpAuthorizer) saveLocked(g *mcpGrant, dropped []string) error {
	if a.archive == nil {
		return nil
	}
	return a.archive.saveMCPGrant(g, dropped)
}

func writeTokens(w http.ResponseWriter, g *mcpGrant, access, refresh string, now time.Time) {
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": g.AccessExpires - now.Unix(),
		"refresh_token": refresh, "scope": g.Scope,
	})
}

// ─── admin: the sign-ins in force ──────────────────────────────────────────

// mcpSignInView is one sign-in as an admin sees it: whose, which app, where its codes went, what it may do and until
// when. Never a token or its hash.
type mcpSignInView struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Client   string `json:"client,omitempty"`
	To       string `json:"to"`
	Scope    string `json:"scope"`
	SignedIn int64  `json:"signedIn"`
	// Checked is when GitHub was last asked about the person; the sign-in renews until Checked + 24h.
	Checked int64 `json:"checked"`
	Expires int64 `json:"expires"`
}

// list is every sign-in in force, newest first.
func (a *mcpAuthorizer) list() []mcpSignInView {
	if a == nil {
		return []mcpSignInView{}
	}
	now := a.now().Unix()
	a.mu.Lock()
	out := make([]mcpSignInView, 0, len(a.grants))
	for _, g := range a.grants {
		if now >= g.Expires || a.revoked.revoked(g.asToken()) {
			continue
		}
		out = append(out, mcpSignInView{ID: g.ID, Username: g.Username, Client: g.ClientName, To: destination(g.RedirectURI),
			Scope: g.Scope, SignedIn: g.SignedIn, Checked: g.Checked, Expires: g.Expires})
	}
	a.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].SignedIn > out[j].SignedIn })
	return out
}

// end ends one sign-in by its id: its access token is refused at once and its refresh token renews nothing.
func (a *mcpAuthorizer) end(id string) (bool, error) {
	if a == nil {
		return false, nil
	}
	a.mu.Lock()
	g := a.grants[id]
	if g == nil {
		a.mu.Unlock()
		return false, nil
	}
	delete(a.grants, id)
	err := a.saveLocked(nil, []string{id})
	a.mu.Unlock()
	if a.revoked != nil {
		if rerr := a.revoked.RevokeToken(id, g.Expires); rerr != nil && err == nil {
			err = rerr
		}
	}
	return true, err
}

// adminMCPSignInsHandler implements GET /api/admin/mcp-signins (the sign-ins in force) and DELETE
// /api/admin/mcp-signins/{id} (end one). Admin only.
func adminMCPSignInsHandler(a *mcpAuthorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !roleInfoOrOpen(r.Context()).IsAdmin {
			writeRoleForbidden(w)
			return
		}
		if a == nil {
			writeEvaluateError(w, http.StatusServiceUnavailable, "MCP sign-in is off on this server")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		id := r.PathValue("id")
		switch {
		case r.Method == http.MethodGet && id == "":
			writeJSON(w, http.StatusOK, map[string]any{"data": a.list(), "error": nil})
		case r.Method == http.MethodDelete && id != "":
			ended, err := a.end(id)
			if err != nil {
				writeEvaluateError(w, http.StatusInternalServerError, "failed to end the sign-in: "+err.Error())
				return
			}
			if !ended {
				writeEvaluateError(w, http.StatusNotFound, "no sign-in in force has that id")
				return
			}
			auditLog(r.Context(), "mcp.signin.end", "signInId", id)
			writeJSON(w, http.StatusOK, map[string]any{"data": map[string]bool{"ended": true}, "error": nil})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}
