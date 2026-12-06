package api

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"

	"github.com/triageagent-dev/ego/internal/logx"
)

// The OTLP receivers are service-to-service pushes, so they cannot use the UI's cookie. A sender presents a
// bearer token (the OTLP exporters' `headers` setting). Two kinds are accepted:
//
//   - a sender token, minted by an admin for one sender: the spans it sends belong to that sender, and the tenants
//     it labels them with live in that sender's own namespace (see tenantKey);
//   - the shared --otlp-token-file: a trusted sender with no name, whose tenant labels are used as they are.
//
// With neither configured the receivers refuse every push until an admin sets --otlp-token-file or mints a sender token.
type ingestAuth struct {
	globalToken string
	// globalTokenFile, when set, is where globalToken is read again after a rotation.
	globalTokenFile *SecretFile
	senders         *SenderStore

	rejectMu   sync.Mutex
	rejectLast time.Time
	rejected   int

	fails failCounter
	// proxies names the gateways whose X-Forwarded-For is believed, so the counter sees the client, not the gateway.
	proxies *trustedProxies
}

// recordFailure counts a refused push from source and reports that the source is over its limit.
func (a *ingestAuth) recordFailure(source string) bool { return a.fails.record(source) }

// sourceOf is the host part of a remote address.
func sourceOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// rejectLogEvery bounds the refusal log: a sender with a wrong token retries on every export.
const rejectLogEvery = time.Minute

// logRejected notes a refused push, at most once a minute with the count since the last note. It says why but
// never prints the token a sender presented.
func (a *ingestAuth) logRejected(transport, header string) {
	a.rejectMu.Lock()
	defer a.rejectMu.Unlock()
	a.rejected++
	if time.Since(a.rejectLast) < rejectLogEvery {
		return
	}
	reason := "unknown token"
	if _, has := bearerToken(header); !has {
		reason = "no bearer token"
	}
	logx.Warnf("ingest: refused %d OTLP/%s push(es), latest: %s", a.rejected, transport, reason)
	a.rejectLast, a.rejected = time.Now(), 0
}

// required reports whether pushes are checked. Every served receiver is: with no token configured and no sender
// token minted yet, it refuses every push, because an open receiver lets anyone who can reach it write sessions,
// scores and usage. Only a nil gate, the in-process setup of some tests, skips the check.
func (a *ingestAuth) required() bool {
	return a != nil
}

// configured reports whether any token can be presented: the shared one or a sender's.
func (a *ingestAuth) configured() bool {
	return a != nil && (a.shared() != "" || a.senders.HasTokens())
}

func bearerToken(header string) (string, bool) {
	const prefix = "bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(header[len(prefix):]), true
}

func bearerMatches(header, token string) bool {
	got, ok := bearerToken(header)
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// resolve returns the sender a request authenticates as ("" for the shared token or an open receiver), the tenant
// its token is bound to ("" when none) and whether it may send at all.
func (a *ingestAuth) resolve(header string) (sender, tenant string, ok bool) {
	if !a.required() {
		return "", "", true
	}
	got, has := bearerToken(header)
	if !has {
		return "", "", false
	}
	if shared := a.shared(); shared != "" && subtle.ConstantTimeCompare([]byte(got), []byte(shared)) == 1 {
		return "", "", true
	}
	tok, ok := a.senders.Resolve(got)
	return tok.Sender, tok.Tenant, ok
}

type ingestSenderKey struct{}

// ingestPrincipal is who a push authenticated as: the sender, and the tenant its token is bound to.
type ingestPrincipal struct{ sender, tenant string }

func withIngestSender(ctx context.Context, sender, tenant string) context.Context {
	return context.WithValue(ctx, ingestSenderKey{}, ingestPrincipal{sender, tenant})
}

// ingestSender is the sender the receiver authenticated the sender as ("" when none), and ingestTenant the tenant
// its token is bound to ("" when none).
func ingestSender(ctx context.Context) string {
	p, _ := ctx.Value(ingestSenderKey{}).(ingestPrincipal)
	return p.sender
}

func ingestTenant(ctx context.Context) string {
	p, _ := ctx.Value(ingestSenderKey{}).(ingestPrincipal)
	return p.tenant
}

// middleware wraps an OTLP/HTTP handler.
func (a *ingestAuth) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sender, tenant, ok := a.resolve(r.Header.Get("Authorization"))
		if !ok {
			a.logRejected("http", r.Header.Get("Authorization"))
			if a.recordFailure(a.proxies.source(r)) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "too many refused pushes: slow down", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="ego-ingest"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(withIngestSender(r.Context(), sender, tenant)))
	})
}

// tapHandle is the OTLP/gRPC counterpart of middleware. It runs when the request headers arrive, before grpc-go
// creates the stream, so a client that is refused costs the server no body: nothing of it is read, decompressed or
// unmarshalled. It must not block, as it runs in the connection's reader.
func (a *ingestAuth) tapHandle() tap.ServerInHandle {
	return func(ctx context.Context, info *tap.Info) (context.Context, error) {
		var header string
		if v := info.Header.Get("authorization"); len(v) > 0 {
			header = v[0]
		}
		sender, tenant, ok := a.resolve(header)
		if !ok {
			a.logRejected("grpc", header)
			if p, ok := peer.FromContext(ctx); ok && a.recordFailure(sourceOf(p.Addr.String())) {
				return nil, status.Error(codes.ResourceExhausted, "too many refused pushes: slow down")
			}
			return nil, status.Error(codes.Unauthenticated, "unauthorized")
		}
		return withIngestSender(ctx, sender, tenant), nil
	}
}

// normalizeIngestToken accepts the shared token as a bare value or as the header value "Bearer <token>", which is
// how it is usually kept when the same Secret feeds the senders' exporter headers.
func normalizeIngestToken(s string) string {
	s = strings.TrimSpace(s)
	if t, ok := bearerToken(s); ok {
		return t
	}
	return s
}

// shared is the shared OTLP token as its file now holds it.
func (a *ingestAuth) shared() string {
	if a.globalTokenFile != nil {
		if v := normalizeIngestToken(a.globalTokenFile.Value()); v != "" {
			return v
		}
	}
	return a.globalToken
}

// minOTLPTokenLen is the shortest shared OTLP token accepted, at start (cmd/ego checkSecret) and on rotation.
const minOTLPTokenLen = 32

// ValidOTLPToken accepts a shared OTLP token of at least minOTLPTokenLen bytes once a "Bearer " prefix is taken off,
// so a truncated or placeholder rotation does not weaken ingest.
func ValidOTLPToken(v string) bool { return len(normalizeIngestToken(v)) >= minOTLPTokenLen }
