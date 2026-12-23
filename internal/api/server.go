package api

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/triageagent-dev/ego/internal/logx"
	"github.com/triageagent-dev/ego/internal/mcptools"
	"github.com/triageagent-dev/ego/internal/online"
	"github.com/triageagent-dev/ego/internal/otlp"
	tracepkg "github.com/triageagent-dev/ego/internal/trace"
	uiassets "github.com/triageagent-dev/ego/ui"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// Version defaults to "dev" for a plain `go build`/`go run`; the release
// build (see .ko.yaml) overrides it via -ldflags -X at link time to match
// the image tag, so GET /api/health reports the version actually running
// instead of a stale placeholder.
var Version = "dev"

const persistInterval = 10 * time.Second

// Neither OTLP receiver is ever gated by sessionSecret: trace ingestion is a service-to-service push, not a
// UI/API call a signed session cookie applies to. Health lives on its own port rather than being one exempted
// path on addr's mux: mixing an unauthenticated route into an otherwise-gated mux is exactly the shape of bug
// that took this service down in the cluster (Kubernetes probes hit /api/health with no credentials; when it
// shared addr and only that one path was carved out of the auth wrapper, a routing slip there would have
// silently exposed - or, as it briefly did before the carve-out, silently broken - the probe). A separate
// listener makes "health is never gated" true by construction instead of by a mux-ordering detail.
//
// sessionSecret gates every other route behind the same signed
// ego_session cookie readSessionCookie validates. If githubOAuth is
// non-nil, this service also runs its own /auth/login -> /auth/callback ->
// /auth/logout GitHub OAuth flow (oauth.go) to mint that cookie itself -
// it depends on no other process being up to log a user in. If
// githubOAuth is nil but sessionSecret is set, this service only
// validates cookies minted elsewhere sharing that secret (e.g. for a
// transitional period running alongside another service that mints them);
// if both are empty, auth is disabled entirely (see requireSession).
//
// The UI is baked into the binary via the ui package's go:embed (see Makefile's build-ui - embedding reads
// whatever was on disk in ui/dist at `go build` time). Blocks until any listener returns an error or the
// process receives SIGINT/SIGTERM, in which case it flushes a final snapshot before returning.
func Serve(addr, otlpAddr, otlpGRPCAddr, healthAddr, sessionDBPath, sessionSecret string, githubOAuth *GitHubOAuthConfig, adminGitHubUsers []string, defaultRole string, limits SessionLimits, onlineConfigPath string, otlpToken *SecretFile, otlpTLS OTLPTLS, uiTLS UITLS, trustedProxyList string) error {
	if err := otlpTLS.check(); err != nil {
		return err
	}
	proxies, err := parseTrustedProxies(trustedProxyList)
	if err != nil {
		return err
	}
	if err := uiTLS.check(); err != nil {
		return err
	}
	uiTLSConfig, err := uiTLS.config()
	if err != nil {
		return err
	}
	otlpTLSConfig, err := otlpTLS.config()
	if err != nil {
		return err
	}
	interactiveEval.setDailyCap(limits.EvalDailyTokens)
	if limits.EvalLimitsFile != "" {
		if err := LoadEvalLimitsFile(limits.EvalLimitsFile, interactiveEval); err != nil {
			return err
		}
	}
	if limits.UsageTenantAttr == "" {
		limits.UsageTenantAttr = DefaultTenantAttr
	}
	hub := newSSEHub()

	var store *SessionStore
	var archive *SQLiteStore
	if sessionDBPath != "" {
		var err error
		archive, err = NewSQLiteStore(sessionDBPath)
		if err != nil {
			return fmt.Errorf("opening session archive: %w", err)
		}
		archive.SetOnChange(hub.notifyChanged)
		if limits.EvalLimitsFile == "" {
			LoadEvalLimits(archive, interactiveEval)
		}
		store = NewSessionStoreWithArchive(hub, archive, limits)
		if err := store.LoadPersisted(); err != nil {
			return err
		}
		stop := make(chan struct{})
		defer close(stop)
		defer store.Close()
	} else {
		store = NewSessionStore(hub)
		store.contentLimits = otlp.ContentLimits{Text: limits.ContentMaxChars, Instructions: limits.InstructionsMaxChars}
	}

	// Online evaluation (docs/online-evaluation.md) needs the archive: it
	// stores scores and alerts there and reads spans back by session.
	var onlineEngine *OnlineEngine
	if onlineConfigPath != "" {
		if archive == nil {
			return fmt.Errorf("--online-config needs --session-db")
		}
		cfg, err := online.Load(onlineConfigPath)
		if err != nil {
			return err
		}
		onlineEngine = NewOnlineEngine(cfg, archive, store, limits.UsageTenantAttr)
		store.SetOnComplete(onlineEngine.Enqueue)
		store.SetStorageNotice(onlineEngine.Notice)
		onlineStop := make(chan struct{})
		defer close(onlineStop)
		onlineEngine.Start(onlineStop)
	}

	if archive != nil {
		persistStop := make(chan struct{})
		defer close(persistStop)
		store.StartPersistence(persistInterval, persistStop)
	}

	senderStore, err := NewSenderStore(archive)
	if err != nil {
		return err
	}

	tenantNames, err := NewTenantNames(archive)
	if err != nil {
		return err
	}
	store.SetTenantNamer(tenantNames.Fill)

	var revoked *revocations
	if sessionSecret != "" {
		var err error
		if revoked, err = newRevocations(archive); err != nil {
			return err
		}
		revoked.SetOnChange(hub.kickAll)
	}

	var roleStore *RoleStore
	if sessionSecret != "" {
		role, err := ParseDefaultRole(defaultRole)
		if err != nil {
			return fmt.Errorf("default role: %w", err)
		}
		if err := githubOAuth.checkDefaultRole(role); err != nil {
			return err
		}
		roleStore, err = NewRoleStore(archive, role, adminGitHubUsers)
		if err != nil {
			return fmt.Errorf("opening role store: %w", err)
		}
		roleStore.SetOnChange(hub.kickAll)
	}

	var pins *identityPins
	if githubOAuth != nil {
		pins = newIdentityPins(archive)
		githubOAuth.pins = pins
		sessionTTL = DefaultSessionTTL
		if githubOAuth.SessionTTL > 0 {
			sessionTTL = githubOAuth.SessionTTL
		}
	}
	ghTokens := newGitHubTokenValidator(githubOAuth)
	ghTokens.proxies = proxies
	mux := http.NewServeMux()
	mux.HandleFunc("/api/streaming/sessions", sessionsHandler(store))
	mux.HandleFunc("/api/streaming/get-trace", getTraceHandler(store))
	mux.HandleFunc("/api/streaming/session-spans", sessionSpansHandler(store))
	mux.HandleFunc("/api/streaming/create-eval-set", createEvalSetHandler(store))
	mux.HandleFunc("/stream/ui-updates", uiUpdatesHandler(hub))
	mux.HandleFunc("/ws/ui-updates", wsUpdatesHandler(hub))
	mux.HandleFunc("/api/config", configHandler)
	mux.HandleFunc("/api/metrics", metricsHandler)
	mux.HandleFunc("/api/tenants", tenantsHandler(store, tenantNames))
	mux.HandleFunc("/api/threads", threadsHandler(store))
	mux.HandleFunc("/api/activity/turns", turnsHandler(store))
	mux.HandleFunc("/api/activity/score", egoHandler(store, "score", func(s *SessionStore, i RoleInfo, q mcptools.ActivityQuery) any { return turnScores(s, i, q) }))
	mux.HandleFunc("/api/activity/tools", egoHandler(store, "tools", func(s *SessionStore, i RoleInfo, q mcptools.ActivityQuery) any { return egoTools(s, i, q) }))
	mux.HandleFunc("/api/activity/errors", egoHandler(store, "errors", func(s *SessionStore, i RoleInfo, q mcptools.ActivityQuery) any { return egoErrors(s, i, q) }))
	mux.HandleFunc("/api/activity", activityHandler(store))
	mux.HandleFunc("/api/usage", usageHandler(archive))
	mux.HandleFunc("/api/usage/calls", usageCallsHandler(archive))
	mux.HandleFunc("/api/usage/limits", usageLimitsHandler(store, onlineEngine))
	mux.HandleFunc("/api/usage/pricing", usagePricingHandler(archive))
	mux.HandleFunc("/api/admin/pricing/{model...}", adminPricingHandler(archive))
	mux.HandleFunc("/api/usage/failed", usageFailedHandler(archive))
	mux.HandleFunc("/api/runs", listRunsHandler(archive))
	mux.HandleFunc("/api/runs/{id}", getRunHandler(archive))
	mux.HandleFunc("/api/runs/{id}/results", getRunResultsHandler(archive))
	mux.HandleFunc("/api/evalsets", evalSetsHandler(archive))
	mux.HandleFunc("/api/evalsets/{id}", getEvalSetHandler(archive))
	mux.HandleFunc("/api/rubricsets", rubricSetsHandler(archive))
	mux.HandleFunc("/api/rubricsets/{id}", rubricSetHandler(archive))
	mux.HandleFunc("/api/convert", convertHandler(store))
	mux.HandleFunc("/api/evaluate", evaluateHandler(archive, store))
	mux.HandleFunc("/api/evaluate/stream", evaluateStreamHandler(archive, store))
	mux.HandleFunc("/api/online/status", onlineStatusHandler(onlineEngine))
	mux.HandleFunc("/api/online/jobs", onlineJobsHandler(onlineEngine))
	mux.HandleFunc("/api/online/failed", onlineFailedHandler(onlineEngine, archive))
	mux.HandleFunc("/api/online/series", onlineSeriesHandler(onlineEngine))
	mux.HandleFunc("/api/online/alerts", onlineAlertsHandler(onlineEngine))
	mux.HandleFunc("/api/online/alerts/{id}/explain", onlineExplainAlertHandler(onlineEngine))
	mux.HandleFunc("/api/online/sessions/{id}/explain", onlineExplainSessionHandler(onlineEngine))
	mux.HandleFunc("/api/online/quality", onlineQualityHandler(onlineEngine))
	mux.HandleFunc("/api/online/findings", onlineFindingsHandler(onlineEngine))
	mux.HandleFunc("/api/online/findings/{id}", onlineFindingHandler(onlineEngine))
	mux.HandleFunc("/api/online/findings/sweep", onlineFindingsSweepHandler(onlineEngine))
	mux.HandleFunc("/api/online/findings/dismiss", onlineFindingsDismissHandler(onlineEngine))
	mux.HandleFunc("/api/online/findings/{id}/review", onlineFindingReviewHandler(onlineEngine))
	mux.HandleFunc("/api/online/corrections", onlineCorrectionsHandler(onlineEngine))
	mux.HandleFunc("/api/online/labels", onlineLabelsHandler(onlineEngine))
	mux.HandleFunc("/api/online/golden", onlineGoldenHandler(onlineEngine))
	mux.HandleFunc("/api/online/golden/results", onlineGoldenResultsHandler(onlineEngine))
	mux.HandleFunc("/api/online/golden/{id}", onlineGoldenCaseHandler(onlineEngine))
	mux.HandleFunc("/api/admin/roles", adminRolesHandler(roleStore))
	mux.HandleFunc("/api/admin/roles/{id}", adminRoleByIDHandler(roleStore))
	mux.HandleFunc("/api/admin/revocations", adminRevocationsHandler(revoked, ghTokens, roleStore))
	mux.HandleFunc("/api/admin/identities/{login}", adminIdentityHandler(pins))
	mux.HandleFunc("/api/admin/tenant-names", adminTenantNamesHandler(tenantNames))
	var purgeGuarded purgeGuard
	if onlineEngine != nil {
		purgeGuarded = onlineEngine.PurgeTenants
	}
	mux.HandleFunc("/api/admin/purge-tenants", adminPurgeTenantsHandler(store, tenantNames, purgeGuarded))
	var sessionPurgeGuarded sessionPurgeGuard
	if onlineEngine != nil {
		sessionPurgeGuarded = onlineEngine.PurgeSessions
	}
	mux.HandleFunc("/api/admin/purge-sessions", adminPurgeSessionsHandler(store, sessionPurgeGuarded))
	var mergeGuarded mergeGuard
	if onlineEngine != nil {
		mergeGuarded = onlineEngine.MergeTenants
	}
	mux.HandleFunc("/api/admin/eval-limits", evalLimitsHandler(archive))
	mux.HandleFunc("/api/admin/merge-tenants", adminMergeTenantsHandler(store, tenantNames, senderStore, mergeGuarded))
	mux.HandleFunc("/api/admin/overview", adminOverviewHandler(store, archive, tenantNames, senderStore))
	mux.HandleFunc("/api/admin/senders", adminSendersHandler(senderStore))
	mux.HandleFunc("/api/admin/senders/{id}", adminSenderByIDHandler(senderStore))
	mux.HandleFunc("/api/admin/senders/{id}/tokens", adminSenderTokensHandler(senderStore, tenantNames))
	mux.HandleFunc("/api/admin/senders/{id}/tokens/{tokenId}", adminSenderTokenByIDHandler(senderStore))
	mux.HandleFunc("/api/admin/api-tokens", adminAPITokensHandler(sessionSecret, revoked))

	uiDist, err := fs.Sub(uiassets.DistFS, "dist")
	if err != nil {
		return fmt.Errorf("opening embedded UI assets: %w", err)
	}
	if _, err := fs.Stat(uiDist, "index.html"); err == nil {
		mux.Handle("/", newUIFiles(uiDist))
		logx.Debugf("serving UI embedded in binary")
	} else {
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "UI not built: run `make build-ui` before `go build` (ui/dist/index.html not found in embedded assets)", http.StatusNotFound)
		})
	}

	otlpMux := http.NewServeMux()
	ingest := &ingestAuth{globalToken: normalizeIngestToken(otlpToken.Value()), globalTokenFile: otlpToken, senders: senderStore, proxies: proxies}
	otlpMux.Handle("/v1/traces", ingest.middleware(otlpTracesHandler(store)))
	if ingest.configured() {
		logx.Infof("OTLP ingest requires a bearer token (Authorization header / gRPC metadata)")
	} else {
		logx.Warnf("OTLP ingest has no token yet: every push on %s and %s is refused until --otlp-token-file is set or a sender token is created (POST /api/admin/senders)", otlpAddr, otlpGRPCAddr)
	}

	healthMux := http.NewServeMux()
	healthMux.HandleFunc("/api/health", healthFor(store))

	if sessionSecret != "" {
		logx.Infof("gh-auth enabled for %s: requires a signed ego_session cookie", addr)
	}

	errCh := make(chan error, 4)
	go func() {
		logx.Infof("ego health check listening on %s (GET /api/health, never gated)", healthAddr)
		errCh <- newHTTPServer(healthAddr, healthMux, 10*time.Second, 10*time.Second).ListenAndServe()
	}()
	go func() {
		srv := newHTTPServer(otlpAddr, otlpMux, 60*time.Second, 60*time.Second)
		if otlpTLSConfig != nil {
			srv.TLSConfig = otlpTLSConfig
			logx.Infof("ego OTLP/HTTP receiver listening on %s with TLS (POST /v1/traces)", otlpAddr)
			errCh <- srv.ListenAndServeTLS("", "")
			return
		}
		logx.Infof("ego OTLP/HTTP receiver listening on %s (POST /v1/traces)", otlpAddr)
		errCh <- srv.ListenAndServe()
	}()
	go func() {
		lis, err := net.Listen("tcp", otlpGRPCAddr)
		if err != nil {
			errCh <- fmt.Errorf("listening on %s for OTLP/gRPC: %w", otlpGRPCAddr, err)
			return
		}
		var creds []grpc.ServerOption
		if otlpTLSConfig != nil {
			creds = append(creds, grpc.Creds(credentials.NewTLS(otlpTLSConfig)))
		}
		logx.Infof("ego OTLP/gRPC receiver listening on %s (TLS %t)", otlpGRPCAddr, otlpTLSConfig != nil)
		errCh <- newOTLPGRPCServer(store, ingest, creds...).Serve(lis)
	}()
	// /api/health and /auth/me stay reachable on addr itself, unwrapped by
	// requireSession, alongside the dedicated health port: k8s probes hit
	// healthAddr, but the UI's own client code also calls
	// config.api.endpoints.health (a same-origin connectivity check) and
	// auth/me (its "am I logged in" check, which must answer with 401 JSON
	// rather than a redirect even when there's no session - see
	// authMeHandler). /auth/login, /auth/callback and /auth/logout must
	// likewise stay unwrapped: a not-yet-authenticated user has to be able
	// to reach them to *become* authenticated in the first place - wrapping
	// them in requireSession would be a login flow that redirects anyone
	// without a session straight back to itself. Everything else on addr
	// goes through requireSession.
	topMux := http.NewServeMux()
	roleOrg := ""
	if githubOAuth != nil {
		roleOrg = githubOAuth.Org
	}
	topMux.HandleFunc("/api/health", healthFor(store))
	topMux.HandleFunc("/auth/me", authMeHandler(sessionSecret, ghTokens, revoked, roleStore, roleOrg))
	if githubOAuth != nil {
		registerSignIns(topMux, githubOAuth, roleStore)
		// The sign-in pages show the icon before there is a session, and a browser asks for the .ico by itself.
		topMux.Handle("/favicon.svg", mux)
		topMux.Handle("/favicon.ico", mux)
		topMux.HandleFunc("/auth/logout", authLogoutHandler(sessionSecret, revoked))
		topMux.HandleFunc("/auth/signed-out", signedOutHandler)
		logx.Infof("independent GitHub OAuth enabled for %s: org=%q, callback=%q", addr, githubOAuth.Org, githubOAuth.callbackURL())
	}
	if roleStore != nil {
		logx.Infof("multi-user RBAC enabled for %s: default role=%q, %d role binding(s) loaded", addr, defaultRole, len(roleStore.List()))
	}
	topMux.Handle("/", requireSession(sessionSecret, ghTokens, revoked, withRole(roleStore, roleOrg, ghTokens, mux.ServeHTTP)))

	mcpTools := newMCPBackend(store, archive, onlineEngine, roleStore)
	mcpTools.names = tenantNames
	mcpTools.senders = senderStore
	mcpTools.sessionSecret = sessionSecret
	mcpTools.revoked = revoked
	mcpSignIn, err := newMCPAuthorizer(githubOAuth, roleStore, revoked, archive)
	if err != nil {
		return fmt.Errorf("MCP sign-in: %w", err)
	}
	mcpTools.signIns = mcpSignIn
	// Mounted with sign-in off too, so a client is told so rather than given the page.
	mux.HandleFunc("/api/admin/mcp-signins", adminMCPSignInsHandler(mcpSignIn))
	mux.HandleFunc("/api/admin/mcp-signins/{id}", adminMCPSignInsHandler(mcpSignIn))
	if mcpSignIn != nil {
		mcpSignIn.register(topMux)
		logx.Infof("MCP clients may sign in at %s%s (a sign-in lasts at most %s)", githubOAuth.PublicURL, mcpPath, mcpSignIn.signInTTL)
	}
	topMux.Handle(mcpPath, mcpRoute(sessionSecret, senderStore, roleStore, roleOrg, ghTokens, revoked, mcpTools, mcpSignIn))

	go func() {
		logx.Infof("ego listening on %s (TLS %t, client certificate required %t)", addr, uiTLSConfig != nil, uiTLS.ClientCAFile != "")
		// No write timeout: the live feed, server-sent events and streaming evaluations are long-lived.
		publicHost := ""
		if githubOAuth != nil {
			if u, err := url.Parse(githubOAuth.PublicURL); err == nil {
				publicHost = u.Host
			}
		}
		guard := originGuard
		if sessionSecret != "" {
			guard = signedInOriginGuard
		}
		var handler http.Handler = securityHeaders(guard(publicHost, compressAPI(topMux)))
		// With no login on a loopback address every caller is an admin; a page on another domain that rebinds its name
		// to 127.0.0.1 would pass the origin check, so only a loopback name is answered.
		if sessionSecret == "" && listensOnLoopback(addr) {
			handler = loopbackHostOnly(handler)
		}
		errCh <- listenAndServe(newHTTPServer(addr, handler, 120*time.Second, 0), uiTLSConfig)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-sigCh:
		// The deferred store.Close()/close(stop) above still run on this
		// return, flushing a final snapshot before the process exits.
		logx.Infof("received %s, shutting down", sig)
		return nil
	}
}

// MCPToolOptions are the tools `serve` offers at /mcp: the whole registry but evaluate_traces, which reads files
// from the local disk and so exists only in `ego mcp`. The role-binding tools are there; the backend requires an
// admin for them.
func MCPToolOptions() mcptools.Options {
	return mcptools.Options{Admin: true}
}

// mcpRoute is the MCP endpoint behind the same login and roles as /api. Agents also get in with the ingest token
// of their sender, as a member limited to that sender's tenants.
// A signIn, when given, lets MCP clients sign a person in (mcpoauth.go).
func mcpRoute(secret string, senders *SenderStore, roleStore *RoleStore, org string, ghTokens *githubTokenValidator, revoked *revocations, backend mcptools.Backend, signIn ...*mcpAuthorizer) http.Handler {
	roled := withRole(roleStore, org, ghTokens, delegateTenant(mcptools.NewHTTPHandler(backend, MCPToolOptions())).ServeHTTP)
	route := senderGate(secret, senders, roled, requireSession(secret, ghTokens, revoked, roled))
	if len(signIn) > 0 {
		route = signIn[0].gate(roled, route)
	}
	return route
}

// healthHandler implements GET /api/health, enveloped the same way..., "error": null} response shape (confirmed
// by a live side-by-side call, not assumed).
func healthHandler(w http.ResponseWriter, r *http.Request) { healthFor(nil)(w, r) }

// healthFor is healthHandler that also reports the archive: its "status" stays "ok" whatever it says, because the
// Kubernetes probes read this endpoint and a full volume is no reason to restart the pod.
func healthFor(store *SessionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		data := map[string]any{
			"status":  "ok",
			"version": Version,
		}
		if archive := store.StorageHealth(); archive != nil {
			data["archive"] = archive
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "error": nil})
	}
}

// otlpTracesHandler implements POST /v1/traces (ExportTraceServiceRequest), accepting both
// application/x-protobuf and OTLP/JSON.
func otlpTracesHandler(store *SessionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		reqBody, status, err := otlpRequestBody(w, r)
		if err != nil {
			http.Error(w, err.Error(), status)
			return
		}
		defer reqBody.Close()

		contentType := r.Header.Get("Content-Type")
		var body map[string]any

		if strings.Contains(contentType, "application/x-protobuf") {
			raw, err := io.ReadAll(reqBody)
			if err != nil {
				writeBodyError(w, err)
				return
			}
			body, err = otlp.DecodeProtobufTraces(raw)
			if err != nil {
				status := http.StatusBadRequest
				if errors.Is(err, otlp.ErrBodyTooDense) {
					status = http.StatusRequestEntityTooLarge
				}
				http.Error(w, err.Error(), status)
				return
			}
		} else {
			raw, err := io.ReadAll(reqBody)
			if err != nil {
				writeBodyError(w, err)
				return
			}
			if body, err = otlp.DecodeJSONBody(raw); err != nil {
				if errors.Is(err, otlp.ErrBodyTooDense) {
					http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}

		store.IngestBound(ingestSender(r.Context()), ingestTenant(r.Context()), body)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"partialSuccess":{}}`))
	}
}

// writeBodyError answers a failed body read: 413 for a body over a limit, 400 otherwise.
func writeBodyError(w http.ResponseWriter, err error) {
	if isTooLarge(err) {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}

// otlpRequestBody returns r's body with its Content-Encoding undone. The returned status is only meaningful
// when err is non-nil.
//
// The body is capped as received (maxOTLPBody) and again once decompressed (maxOTLPDecoded); reading past
// either limit fails with errTooLarge.
func otlpRequestBody(w http.ResponseWriter, r *http.Request) (io.ReadCloser, int, error) {
	raw := http.MaxBytesReader(w, r.Body, maxOTLPBody)
	switch enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))); enc {
	case "", "identity":
		return raw, 0, nil
	case "gzip":
		zr, err := gzip.NewReader(raw)
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("invalid gzip body: %w", err)
		}
		return newCapReader(zr, maxOTLPDecoded, func() error { _ = zr.Close(); return raw.Close() }), 0, nil
	default:
		return nil, http.StatusUnsupportedMediaType, fmt.Errorf("unsupported Content-Encoding %q", enc)
	}
}

func sessionsHandler(store *SessionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		info := roleInfoOrOpen(r.Context())
		// ?id= returns just that session (an empty list when unknown or out of scope), including one evicted from
		// memory.
		if id := r.URL.Query().Get("id"); id != "" {
			one := []SessionSummary{}
			if sum, ok := store.Summary(id); ok && info.AllowsSession(sum.Agents, sum.Tenants) {
				one = append(one, sum)
				store.markScored(one)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": one, "error": nil})
			return
		}
		filter, err := mcptools.ParseSessionFilter(r.URL.Query(), time.Now())
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "error": err.Error()})
			return
		}
		// ?limit= pages the list: newest first, ?cursor= from the previous answer's "next", filters in the archive.
		if lim := r.URL.Query().Get("limit"); lim != "" {
			n, err := strconv.Atoi(lim)
			if err != nil || n < 1 {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "error": "limit must be a positive number"})
				return
			}
			llm, _ := strconv.ParseBool(r.URL.Query().Get("llm"))
			page, err := store.Page(SessionPageRequest{
				Filter: filter, LLMOnly: llm, Cursor: r.URL.Query().Get("cursor"), Limit: n,
				Unrestricted: !info.Scoped() && !info.TenantScoped(), RoleTenants: info.Tenants,
			}, allowedBy(info))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "error": err.Error()})
				return
			}
			var next any
			if page.Next != "" {
				next = page.Next
			}
			out := map[string]any{"data": page.Items, "next": next, "error": nil}
			if page.TotalKnown {
				out["total"], out["totalApprox"] = page.Total, page.TotalApprox
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		// The optional filters narrow what the role already allows; a query also reaches the archive.
		all, busy := store.FindFor(filter, info)
		if busy {
			writeEvaluateError(w, http.StatusTooManyRequests, "busy: try again in a moment")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": all, "error": nil})
	}
}

// sessionInScope reports whether the request's role may see the session: always for an unscoped role, otherwise
// only when one of the session's agents is in scope. A session out of scope is answered like a missing one.
func sessionInScope(store *SessionStore, r *http.Request, sessionID string) bool {
	return sessionVisible(store, roleInfoOrOpen(r.Context()), sessionID)
}

// sessionVisible is sessionInScope for a role already resolved, as the MCP tools have it.
func sessionVisible(store *SessionStore, info RoleInfo, sessionID string) bool {
	if !info.Scoped() && !info.TenantScoped() {
		return true
	}
	sum, ok := store.Summary(sessionID)
	return ok && info.AllowsSession(sum.Agents, sum.Tenants)
}

// createEvalSetRequest is POST /api/streaming/create-eval-set's request body.
type createEvalSetRequest struct {
	SessionID string `json:"session_id"`
	EvalSetID string `json:"eval_set_id"`
}

// createEvalSetHandler implements POST /api/streaming/create-eval-set: batch-converts a session's full trace
// into an ADK EvalSet golden reference file.
func createEvalSetHandler(store *SessionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req createEvalSetRequest
		if err := decodeJSON(w, r, &req); err != nil {
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}

		tr, ok := store.Trace(req.SessionID)
		if !ok || !sessionInScope(store, r, req.SessionID) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}

		evalSet, detail := goldenEvalSet(tr, req.EvalSetID)
		if detail != "" {
			http.Error(w, detail, http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"evalSet":        evalSet,
				"numInvocations": len(evalSet.EvalCases[0].Conversation),
			},
			"error": nil,
		})
	}
}

// getTraceRequest is POST /api/streaming/get-trace's request body.
type getTraceRequest struct {
	SessionID string `json:"session_id"`
}

// getTraceHandler implements POST /api/streaming/get-trace: hands back a session's full trace as OTLP JSONL
// text, the same format /api/streaming/create-eval-set and /api/evaluate consume, so the UI can blob it
// straight into a re-uploaded .jsonl file (LiveStreamingView.tsx's handleContinueToEvaluation,
// AnnotationQueueView.tsx).
func getTraceHandler(store *SessionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req getTraceRequest
		if err := decodeJSON(w, r, &req); err != nil {
			http.Error(w, "invalid request body: "+err.Error(), http.StatusBadRequest)
			return
		}

		tr, ok := store.Trace(req.SessionID)
		if !ok || !sessionInScope(store, r, req.SessionID) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}

		content, err := otlp.EncodeTraceJSONL(tr)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"sessionId":    req.SessionID,
				"traceContent": string(content),
				"numSpans":     len(tr.AllSpans),
			},
			"error": nil,
		})
	}
}

// sessionSpanDTO is one row of GET /api/streaming/session-spans: a span with every attribute (status and
// exception fields included, see otlp.parseSpan) and its depth in the trace tree, so the UI can draw an
// indented list without rebuilding the tree.
type sessionSpanDTO struct {
	SpanID        string         `json:"span_id"`
	ParentSpanID  string         `json:"parent_span_id,omitempty"`
	OperationName string         `json:"operation_name"`
	StartTime     int64          `json:"start_time"`
	Duration      int64          `json:"duration"`
	Depth         int            `json:"depth"`
	Tags          map[string]any `json:"tags"`
}

// sessionSpansHandler implements GET /api/streaming/session-spans?session_id=: the session's spans in
// depth-first order (children by start time), each with its attributes.
func sessionSpansHandler(store *SessionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		id := r.URL.Query().Get("session_id")
		out, ok := store.SpanRows(id)
		if !ok || !sessionInScope(store, r, id) {
			writeEvaluateError(w, http.StatusNotFound, "session not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"sessionId": id, "spans": out}, "error": nil})
	}
}

// spanDTO is the JSON-serializable form of internal/trace.Span. Exposed
// shape is provisional - matching the UI's exact undocumented response
// contract is follow-up work; see README.md.
type spanDTO struct {
	SpanID        string         `json:"span_id"`
	ParentSpanID  string         `json:"parent_span_id,omitempty"`
	OperationName string         `json:"operation_name"`
	StartTime     int64          `json:"start_time"`
	Duration      int64          `json:"duration"`
	Tags          map[string]any `json:"tags"`
	Children      []spanDTO      `json:"children,omitempty"`
}

func spanToDTO(s *tracepkg.Span) spanDTO {
	children := make([]spanDTO, 0, len(s.Children))
	for _, c := range s.Children {
		children = append(children, spanToDTO(c))
	}
	return spanDTO{
		SpanID:        s.SpanID,
		ParentSpanID:  s.ParentSpanID,
		OperationName: s.OperationName,
		StartTime:     s.StartTime,
		Duration:      s.Duration,
		Tags:          s.Tags,
		Children:      children,
	}
}
