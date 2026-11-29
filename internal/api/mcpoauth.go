// mcpoauth.go lets an MCP client sign a person in to /mcp instead of being handed a token: the OAuth 2.1
// authorization-code flow with PKCE, discovery (RFC 9728 and RFC 8414) and dynamic client registration (RFC 7591), as
// MCP clients expect it. ego is the authorization server and signs people in with its own GitHub sign-in.
//
//   - A client is public: PKCE, no secret. Where it may be sent back to is the gate (redirectAllowed): the loopback
//     interface, a native app's own URI scheme, or an https URL the operator listed. Registration is open, so it is
//     kept in memory only and grants nothing.
//   - Nothing is granted by a visit. The signed-in person is shown what asks and where they will be sent, and allows
//     it; the answer is a same-origin POST bound to their session. Otherwise any page could send their browser through
//     the flow, and a hosted client's callback would receive access under somebody else's request.
//   - A token names the person, not what they may do: every request resolves their role bindings again, capped by
//     what they allowed. Admin is never part of it unless they ticked it.
//   - Tokens are random and ego keeps their hashes, keyed with the session secret, so a new secret ends every
//     sign-in. An access token lives an hour. A refresh token is replaced at every use and says, under the secret,
//     which sign-in and which turn it is; an earlier turn presented again ends the sign-in, as a copy of it exists. A sign-in ends after SignInTTL at the
//     latest. Org membership and teams are what they were at sign-in: until then an admin cuts a person off with
//     a revocation (POST /api/admin/revocations, by subject), or by removing their role binding.
package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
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

// The scopes. Write is what lets a client register corrections and label; without it the client reads.
const (
	scopeMCPRead  = "ego:mcp.read"
	scopeMCPWrite = "ego:mcp.write"
)

const (
	mcpAccessPrefix  = "egoa_"
	mcpRefreshPrefix = "egor_"

	mcpCodeTTL    = 2 * time.Minute
	mcpAccessTTL  = time.Hour
	mcpConsentTTL = 10 * time.Minute

	// DefaultMCPSignInTTL, MinMCPSignInTTL and MaxMCPSignInTTL are the default and the bounds of --mcp-signin-ttl.
	DefaultMCPSignInTTL = 30 * 24 * time.Hour
	MinMCPSignInTTL     = time.Hour
	MaxMCPSignInTTL     = 30 * 24 * time.Hour

	// Bounds on what unauthenticated callers can make this server keep.
	maxMCPClients       = 1000
	maxMCPCodes         = 1000
	maxMCPGrantsPerUser = 20
	maxMCPRedirectURIs  = 10
	maxMCPRedirectBytes = 512
	maxMCPClientName    = 100
	maxMCPStateBytes    = 4096
	maxMCPBodyBytes     = 16 << 10
	// mcpRateBurst registrations per mcpRateWindow from one source. Only registration is bounded this way: it is
	// the one public call that keeps something, and a bound on the others would let one caller who shares an address
	// with everyone (a gateway not named by --trusted-proxies) stop every sign-in and refresh.
	mcpRateBurst  = 30
	mcpRateWindow = time.Minute
	maxMCPSources = 10000

	// oauthNextCookie holds the /authorize request to come back to after signing in.
	oauthNextCookie    = "ego_oauth_next"
	maxOAuthNextBytes  = 3000
	protectedResource  = "/.well-known/oauth-protected-resource"
	authServerMetadata = "/.well-known/oauth-authorization-server"
)

// DefaultMCPRedirectURIs are the hosted MCP clients that sign in with a callback on their own host: Claude's
// connectors, and Cursor's hosted agent (which Grok's connector uses). --mcp-redirect-uris replaces the list.
var DefaultMCPRedirectURIs = []string{
	"https://claude.ai/api/mcp/auth_callback",
	"https://www.cursor.com/agents/mcp/oauth/callback",
}

// mcpGrant is one sign-in of one client.
type mcpGrant struct {
	ID         string `json:"id"`
	ClientID   string `json:"clientId"`
	ClientName string `json:"clientName,omitempty"`
	Username   string `json:"username"`
	// Cap is the most the client may do, whatever the person's own role.
	Cap        Role     `json:"cap"`
	Teams      []string `json:"teams,omitempty"`
	TeamsKnown bool     `json:"teamsKnown"`
	// SessionIssued is when the browser session that allowed this began: a revocation of the person after that
	// moment ends it, however late the code was traded.
	SessionIssued int64 `json:"sessionIssued"`
	SignedIn      int64 `json:"signedIn"`
	Expires       int64 `json:"expires"`
	// RedirectURI and Org are what the sign-in was allowed under: it ends when the server no longer allows them.
	RedirectURI string `json:"redirectUri"`
	Org         string `json:"org"`

	AccessHash    string `json:"accessHash"`
	AccessExpires int64  `json:"accessExpires"`
	RefreshHash   string `json:"refreshHash"`
	// Turn counts the refreshes.
	Turn int `json:"turn"`
}

func (g *mcpGrant) scope() string {
	if g.Cap == RoleViewer {
		return scopeMCPRead
	}
	return scopeMCPRead + " " + scopeMCPWrite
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

type mcpRate struct {
	from time.Time
	n    int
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
	proxies       *trustedProxies
	archive       *SQLiteStore
	now           func() time.Time

	mu      sync.Mutex
	clients map[string]mcpClient
	codes   map[string]mcpCode
	rates   map[string]*mcpRate
	grants  map[string]*mcpGrant
}

// newMCPAuthorizer builds the authorization server, or nil when there is nothing to sign in with: no GitHub sign-in,
// no roles, or the operator turned it off.
func newMCPAuthorizer(cfg *GitHubOAuthConfig, roles *RoleStore, revoked *revocations, proxies *trustedProxies, archive *SQLiteStore) (*mcpAuthorizer, error) {
	if cfg == nil || cfg.NoMCPSignIn || roles == nil || cfg.PublicURL == "" || cfg.SessionSecret == "" {
		return nil, nil
	}
	ttl := cfg.MCPSignInTTL
	if ttl == 0 {
		ttl = DefaultMCPSignInTTL
	}
	uris := cfg.MCPRedirectURIs
	if uris == nil {
		uris = DefaultMCPRedirectURIs
	}
	a := &mcpAuthorizer{
		publicURL: cfg.PublicURL, org: cfg.Org, secret: cfg.SessionSecret, signInTTL: ttl, exactRedirect: map[string]bool{},
		revoked: revoked, roles: roles, proxies: proxies, archive: archive, now: time.Now,
		clients: map[string]mcpClient{}, codes: map[string]mcpCode{}, rates: map[string]*mcpRate{}, grants: map[string]*mcpGrant{},
	}
	for _, u := range uris {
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
			g.AccessExpires = min(g.AccessExpires, g.Expires)
			if g.Expires <= a.now().Unix() || g.Org != cfg.Org || !a.redirectAllowed(g.RedirectURI) {
				dropped = append(dropped, g.ID)
				continue
			}
			a.grants[g.ID] = g
		}
		if len(dropped) > 0 {
			if err := archive.saveMCPGrant(nil, dropped); err != nil {
				return nil, err
			}
		}
	}
	roles.setOnTeams(a.learnTeams)
	return a, nil
}

// learnTeams puts newly read team memberships into the person's sign-ins, so what a client holds never goes back to
// teams they have since left.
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

// register adds the sign-in's public endpoints to mux. None of them is behind the login: a client uses them to get
// one. /authorize reads the session cookie itself.
func (a *mcpAuthorizer) register(mux *http.ServeMux) {
	for _, p := range []string{protectedResource, protectedResource + mcpPath} {
		mux.HandleFunc(p, a.resourceMetadata)
	}
	for _, p := range []string{authServerMetadata, authServerMetadata + mcpPath} {
		mux.HandleFunc(p, a.serverMetadata)
	}
	mux.HandleFunc("/register", a.limited(a.handleRegister))
	mux.HandleFunc("/authorize", a.handleAuthorize)
	mux.HandleFunc("/token", a.handleToken)
}

// challenge is the WWW-Authenticate of a 401 on /mcp without a token: where a client learns how to sign in. It is
// worded as the Triage core words it, which the MCP apps in use sign in with.
func (a *mcpAuthorizer) challenge() string {
	return `Bearer realm="` + a.publicURL + `", resource_metadata_uri="` + a.publicURL + authServerMetadata + `"`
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
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+a.publicURL+`", error="invalid_token"`)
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
		Username: g.Username, Kind: identityMCPOAuth, Role: g.Cap, TokenID: g.ID, Expiry: g.AccessExpires,
		Teams: g.Teams, TeamsKnown: g.TeamsKnown,
	}, true
}

// capRole is info limited to what the person allowed the client.
func capRole(info RoleInfo, ceiling Role) RoleInfo {
	if info.Unresolved || info.Role == RoleNone {
		return info
	}
	if info.Role.rank() > ceiling.rank() {
		info.Role = ceiling
	}
	info.IsAdmin = info.IsAdmin && info.Role == RoleAdmin
	return info
}

// limited bounds how often one source may call a public endpoint.
func (a *mcpAuthorizer) limited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path + " " + a.proxies.source(r)
		now := a.now()
		a.mu.Lock()
		if len(a.rates) >= maxMCPSources {
			for k, v := range a.rates {
				if now.Sub(v.from) >= mcpRateWindow {
					delete(a.rates, k)
				}
			}
			if len(a.rates) >= maxMCPSources {
				a.rates = map[string]*mcpRate{}
			}
		}
		rate := a.rates[key]
		if rate == nil || now.Sub(rate.from) >= mcpRateWindow {
			rate = &mcpRate{from: now}
			a.rates[key] = rate
		}
		rate.n++
		over := rate.n > mcpRateBurst
		a.mu.Unlock()
		if over {
			w.Header().Set("Retry-After", strconv.Itoa(int(mcpRateWindow.Seconds())))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
			return
		}
		next(w, r)
	}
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
		"scopes_supported":         []string{scopeMCPRead, scopeMCPWrite},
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
		"scopes_supported":                      []string{scopeMCPRead, scopeMCPWrite},
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
	})
}

// ─── where a client may be sent back to ────────────────────────────────────

// A native app's own scheme is one of these editors', or a reverse domain name (RFC 8252 section 7.1). Any other
// scheme could be one that opens the web address written after it (a browser's own "open this page" schemes do), which
// would send the code to whoever holds that address.
var (
	nativeSchemes     = []string{"claude", "cursor", "vscode", "vscode-insiders", "windsurf", "zed"}
	reverseDomainName = regexp.MustCompile(`^[a-z][a-z0-9-]*(\.[a-z0-9-]+)+$`)
)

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

// redirectAllowed reports whether a code may be sent to raw: a loopback listener on the person's own device
// (RFC 8252), a native app's own URI scheme, or a listed https URL. Any other web address could be anybody's.
func (a *mcpAuthorizer) redirectAllowed(raw string) bool {
	// Printable ASCII only: a letter that merely looks like another, or folds to it, is another host.
	if len(raw) > maxMCPRedirectBytes || strings.ContainsAny(raw, " \"'<>\\;,") ||
		strings.ContainsFunc(raw, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Fragment != "" || u.User != nil || strings.Contains(raw, "#") {
		return false
	}
	switch {
	case (u.Scheme == "http" || u.Scheme == "https") && isLoopbackHost(u.Hostname()):
		return true
	case u.Scheme == "https":
		key, ok := exactRedirectKey(raw)
		return ok && a.exactRedirect[key]
	}
	return slices.Contains(nativeSchemes, u.Scheme) || reverseDomainName.MatchString(u.Scheme)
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
		"response_types": []string{"code"}, "scope": scopeMCPRead + " " + scopeMCPWrite,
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

// asked is the most the request's scope asks for: a client that names scopes and not write only reads.
func (req mcpAuthRequest) asked() Role {
	fields := strings.Fields(req.Scope)
	if slices.Contains(fields, scopeMCPRead) && !slices.Contains(fields, scopeMCPWrite) {
		return RoleViewer
	}
	return RoleMember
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

//go:embed mcpconsent.html
var mcpConsentHTML string

var mcpConsentTemplate = template.Must(template.New("consent").Parse(mcpConsentHTML))

type mcpConsentPage struct {
	Username, ClientName, Destination     string
	LastsAtMost                           string
	CanWrite, CanAdmin                    bool
	ClientID, RedirectURI, State, Scope   string
	Challenge, Resource, Expires, Confirm string
}

// consentProof binds a consent answer to the session that was shown the page and to exactly what it showed.
func (a *mcpAuthorizer) consentProof(session authToken, req mcpAuthRequest, expires string) string {
	return a.mac("ego-mcp-consent", session.ID, req.ClientID, req.RedirectURI, req.State, req.Challenge, req.Scope, req.Resource, expires)
}

// lasting says a sign-in's longest life in words.
func lasting(d time.Duration) string {
	if d >= 48*time.Hour {
		return strconv.Itoa(int(d/(24*time.Hour))) + " days"
	}
	return strconv.Itoa(int(d/time.Hour)) + " hours"
}

// destination names where the code goes, for the person to read.
func destination(redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	switch {
	case isLoopbackHost(u.Hostname()):
		return "an app on this computer (" + u.Host + ")"
	case u.Scheme == "https":
		return u.Host
	}
	return "the app that opens " + u.Scheme + ": links on this device"
}

func (a *mcpAuthorizer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.showConsent(w, r)
	case http.MethodPost:
		a.answerConsent(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *mcpAuthorizer) showConsent(w http.ResponseWriter, r *http.Request) {
	req, refused := a.parseAuthRequest(r.URL.Query())
	if refused != "" {
		http.Error(w, "invalid request: "+refused, http.StatusBadRequest)
		return
	}
	session, _, _, info, ok := a.signedInUser(r)
	if !ok {
		next := "/authorize?" + r.URL.RawQuery
		if len(next) > maxOAuthNextBytes {
			http.Error(w, "invalid request: too long to sign in from; sign in to ego first, then connect again", http.StatusBadRequest)
			return
		}
		setCookie(w, oauthNextCookie, base64.RawURLEncoding.EncodeToString([]byte(next)), stateTTL)
		http.Redirect(w, r, "/auth/login", http.StatusFound)
		return
	}
	if info.Role == RoleNone {
		http.Error(w, "no access: no role binding covers you; ask an admin to add you or your team", http.StatusForbidden)
		return
	}
	shown := destination(req.RedirectURI)
	expires := strconv.FormatInt(a.now().Add(mcpConsentTTL).Unix(), 10)
	page := mcpConsentPage{
		Username: session.Username, ClientName: req.ClientName, Destination: shown, LastsAtMost: lasting(a.signInTTL),
		CanWrite: info.Role.rank() >= RoleMember.rank() && req.asked() == RoleMember,
		CanAdmin: info.IsAdmin && req.asked() == RoleMember,
		ClientID: req.ClientID, RedirectURI: req.RedirectURI, State: req.State, Scope: req.Scope,
		Challenge: req.Challenge, Resource: req.Resource, Expires: expires,
		Confirm: a.consentProof(session, req, expires),
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	// No form-action: the answer redirects to the client, and a browser holds that redirect, and any the client's own
	// address makes after it, to the directive. The page has no script and one form, whose address is this server.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	if err := mcpConsentTemplate.Execute(w, page); err != nil {
		logx.Warnf("mcp sign-in: writing the consent page: %v", err)
	}
}

// answerConsent handles the consent form. originGuard has refused it unless it comes from this server's own origin.
func (a *mcpAuthorizer) answerConsent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMCPBodyBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	form := r.PostForm
	form.Set("response_type", "code")
	form.Set("code_challenge_method", "S256")
	req, refused := a.parseAuthRequest(form)
	if refused != "" {
		http.Error(w, "invalid request: "+refused, http.StatusBadRequest)
		return
	}
	session, teams, known, info, ok := a.signedInUser(r)
	if !ok {
		http.Error(w, "your ego session has ended; start the connection again from the app", http.StatusUnauthorized)
		return
	}
	expires := form.Get("expires")
	until, err := strconv.ParseInt(expires, 10, 64)
	if err != nil || a.now().Unix() > until ||
		!hmac.Equal([]byte(form.Get("confirm")), []byte(a.consentProof(session, req, expires))) {
		http.Error(w, "this page is no longer valid; start the connection again from the app", http.StatusBadRequest)
		return
	}
	target, err := url.Parse(req.RedirectURI)
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	answer := target.Query()
	if req.State != "" {
		answer.Set("state", req.State)
	}
	if form.Get("decision") != "allow" || info.Role == RoleNone {
		answer.Set("error", "access_denied")
		target.RawQuery = answer.Encode()
		http.Redirect(w, r, target.String(), http.StatusSeeOther)
		return
	}
	ceiling := req.asked()
	if form.Get("access") == "read" {
		ceiling = RoleViewer
	}
	if ceiling == RoleMember && info.IsAdmin && form.Get("admin") == "yes" {
		ceiling = RoleAdmin
	}
	if info.Role.rank() < ceiling.rank() {
		ceiling = info.Role
	}
	code := randomSecret("egoc_")
	now := a.now()
	a.mu.Lock()
	for k, c := range a.codes {
		if now.After(c.expires) {
			delete(a.codes, k)
		}
	}
	if len(a.codes) >= maxMCPCodes {
		a.mu.Unlock()
		http.Error(w, "too many sign-ins in progress; try again shortly", http.StatusServiceUnavailable)
		return
	}
	a.codes[a.hash(code)] = mcpCode{
		grant: mcpGrant{ClientID: req.ClientID, ClientName: req.ClientName, Username: session.Username, Cap: ceiling, Teams: teams,
			TeamsKnown: known, SessionIssued: session.IssuedAt, RedirectURI: req.RedirectURI, Org: a.org},
		sessionID: session.ID, challenge: req.Challenge, redirectURI: req.RedirectURI, expires: now.Add(mcpCodeTTL),
	}
	a.mu.Unlock()
	answer.Set("code", code)
	target.RawQuery = answer.Encode()
	auditLog(withIdentity(r.Context(), identity{Username: session.Username, Kind: tokenKindSession}), "mcp.connect",
		"client", req.ClientName, "to", destination(req.RedirectURI), "access", string(ceiling))
	http.Redirect(w, r, target.String(), http.StatusSeeOther)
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

func pkceMatches(verifier, challenge string) bool {
	if verifier == "" || len(verifier) > 128 {
		return false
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
			"signInId", g.ID, "client", g.ClientName, "to", destination(g.RedirectURI), "access", string(g.Cap))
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
	// end removes the sign-in. It is revoked as well, so it stays ended if removing the row fails.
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
	case a.revoked.revoked(g.asToken()):
		end("access was revoked")
		return
	}
	snapshot := *g
	a.mu.Unlock()

	// Roles are asked without the lock: the role store calls back into learnTeams.
	teams, known := a.roles.getTeams(snapshot.Username)
	if !known {
		teams, known = snapshot.Teams, snapshot.TeamsKnown
	}
	info := a.roles.EffectiveRole(snapshot.Username, teams, known)

	a.mu.Lock()
	g = a.grants[id]
	if g == nil || g.Turn != turn || g.RefreshHash != snapshot.RefreshHash {
		a.mu.Unlock()
		invalid("the refresh token is invalid or expired")
		return
	}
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
	g.AccessExpires = min(now.Add(mcpAccessTTL).Unix(), g.Expires)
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
		"refresh_token": refresh, "scope": g.scope(),
	})
}

// nextAfterSignIn is where the sign-in callback goes: back to the authorization request that sent the person to sign
// in, else the UI. Only a path of /authorize is followed, so the cookie cannot send anyone elsewhere.
func nextAfterSignIn(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(oauthNextCookie)
	if err != nil {
		return "/evals"
	}
	deleteCookie(w, oauthNextCookie)
	raw, err := base64.RawURLEncoding.DecodeString(c.Value)
	next := string(raw)
	if err != nil || !strings.HasPrefix(next, "/authorize?") || len(next) > maxOAuthNextBytes || strings.ContainsFunc(next, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "/evals"
	}
	return next
}
