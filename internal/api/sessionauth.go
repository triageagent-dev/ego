package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

const sessionCookieName = "ego_session"

// authenticatedUsernameKey stashes the username requireSession already
// validated into the request context, so a handler further down the
// chain - the in-process MCP mount (see mcp.go), currently the only user -
// can act on whose request this is without re-parsing the cookie/bearer
// value or re-checking it against GitHub a second time.
type identityContextKey struct{}

// identity is who a request authenticated as. Kind is the token kind (tokenKindSession, tokenKindAPI, tokenKindDelegate) or
// identityGitHub for a raw GitHub access token.
type identity struct {
	Username string
	Kind     string
	Role     Role // API tokens: the role the token was minted with.
	Tenants  []string
	TokenID  string
	Expiry   int64
	Sender   string // identitySender only: the sender whose ingest token authenticated the request.
	// SenderTenant is the tenant that token is bound to ("" when it is not): it then reads that tenant only.
	SenderTenant string
	// identityMCPOAuth only: the person's GitHub teams as of their sign-in.
	Teams      []string
	TeamsKnown bool
	// identityMCPOAuth only: the scope the app's sign-in was granted, which caps the person's role.
	Scope string
}

const identityGitHub = "github"

type authChallengeKey struct{}

// withAuthChallenge sets what a 401 of requireSession says in WWW-Authenticate: how a client signs in.
func withAuthChallenge(ctx context.Context, challenge string) context.Context {
	return context.WithValue(ctx, authChallengeKey{}, challenge)
}

// identitySender is a sender authenticated by its ingest token, on /mcp only; Username is "sender:<id>".
const identitySender = "sender"

// mcpPath is where the MCP tools are served.
const mcpPath = "/mcp"

func withIdentity(ctx context.Context, id identity) context.Context {
	return context.WithValue(ctx, identityContextKey{}, id)
}

func identityFromContext(ctx context.Context) (identity, bool) {
	id, ok := ctx.Value(identityContextKey{}).(identity)
	return id, ok && id.Username != ""
}

// authenticatedUsername returns the username requireSession validated for
// this request, if any. Empty/false when auth is disabled (requireSession
// never wraps the handler at all in that case) or - defensively - if
// called somewhere requireSession never ran.
func authenticatedUsername(ctx context.Context) (string, bool) {
	id, ok := identityFromContext(ctx)
	return id.Username, ok
}

func signSessionPayload(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return hex.EncodeToString(mac.Sum(nil))
}

// authenticate identifies the caller. A session cookie is accepted only as the cookie and an API token only as a
// bearer value, so a copied cookie is not a bearer token; both must be unrevoked. A bearer value that is not one
// of this service's own tokens gets one more try as a raw GitHub access token on the MCP path only (ghTokens is nil
// when no GitHub OAuth config is set) - see githubtoken.go.
func authenticate(r *http.Request, secret string, ghTokens *githubTokenValidator, revoked *revocations) (identity, bool) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil {
		if t, ok := parseToken(cookie.Value, secret); ok && t.Kind == tokenKindSession && !revoked.revoked(t) {
			return identity{Username: t.Username, Kind: t.Kind, TokenID: t.ID, Expiry: t.Expiry}, true
		}
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		token := strings.TrimSpace(auth[7:])
		if t, ok := parseToken(token, secret); ok {
			if t.Kind == tokenKindAPI && !revoked.revoked(t) {
				return identity{Username: t.Username, Kind: t.Kind, Role: t.Role, Tenants: t.Tenants, TokenID: t.ID, Expiry: t.Expiry}, true
			}
			// A delegate token opens the MCP path only, where each call names its tenant.
			if t.Kind == tokenKindDelegate && r.URL.Path == mcpPath && !revoked.revoked(t) {
				return identity{Username: t.Username, Kind: t.Kind, Role: t.Role, Tenants: t.Tenants, TokenID: t.ID, Expiry: t.Expiry}, true
			}
			return identity{}, false
		}
		// Only the MCP path takes a raw GitHub token: that is where `ego mcp` and other MCP clients sign in with the
		// output of `gh auth token`. The UI and the REST API take a session, an API token or a delegate token.
		if r.URL.Path == mcpPath {
			// A raw token carries no issue time, so a revocation of its person holds for every such token, later ones
			// included: once revoked, the person signs in through the browser or an MCP sign-in.
			if username, ok := ghTokens.validateFrom(ghTokens.sourceFor(r), token); ok && !revoked.revoked(authToken{Username: username}) {
				return identity{Username: username, Kind: identityGitHub}, true
			}
		}
	}
	return identity{}, false
}

// apiPathPrefixes are the paths whose clients are programs: an unauthenticated request gets a 401, not a redirect to
// the login page.
var apiPathPrefixes = []string{"/api/", "/stream", mcpPath}

func isAPIPath(path string) bool {
	for _, prefix := range apiPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// If secret is empty, auth is disabled and handler is returned unwrapped -
// the default for local/port-forward use. ghTokens (nil unless a GitHub
// OAuth config is set) additionally accepts a raw GitHub access token as
// the bearer value on the MCP path only - see githubtoken.go - so an MCP
// client can authenticate with `gh auth token`'s output
// instead of a separately minted ego bearer token.
func requireSession(secret string, ghTokens *githubTokenValidator, revoked *revocations, handler http.Handler) http.Handler {
	if secret == "" {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := authenticate(r, secret, ghTokens, revoked); ok {
			r = r.WithContext(withIdentity(r.Context(), id))
			handler.ServeHTTP(w, r)
			return
		}
		if isAPIPath(r.URL.Path) {
			if challenge, ok := r.Context().Value(authChallengeKey{}).(string); ok {
				w.Header().Set("WWW-Authenticate", challenge)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "not authenticated"})
			return
		}
		http.Redirect(w, r, "/auth/login", http.StatusFound)
	})
}

// senderGate lets a sender's ingest token through to direct, the role-resolving handler, as the sender itself:
// the agent that sends its traces with that token reads its own verdicts with it, and needs no second credential.
// Any other request, including one bearing the shared --otlp-token-file (which names no sender), goes to session, the
// usual login check. It applies to the MCP path only, so a token minted for sending traces opens nothing else, and
// only to a token minted with mcp: a token that just sends traces is not a read credential.
//
// Without a session secret there is no login and every caller is an admin, and without a SenderStore there are no
// sender tokens: the gate is then inert and session is returned as it is.
func senderGate(secret string, senders *SenderStore, direct, session http.Handler) http.Handler {
	if secret == "" || senders == nil {
		return session
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := bearerToken(r.Header.Get("Authorization")); ok {
			if tok, found := senders.Resolve(token); found && tok.MCP {
				id := identity{Username: "sender:" + tok.Sender, Kind: identitySender, Sender: tok.Sender, SenderTenant: tok.Tenant}
				direct.ServeHTTP(w, r.WithContext(withIdentity(r.Context(), id)))
				return
			}
		}
		session.ServeHTTP(w, r)
	})
}
