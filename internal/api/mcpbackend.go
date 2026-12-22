package api

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/triageagent-dev/ego/internal/mcptools"
	"github.com/triageagent-dev/ego/internal/online"
	tracepkg "github.com/triageagent-dev/ego/internal/trace"
)

// mcpBackend is the MCP tools' backend inside `serve`: it reads the stores directly, with the role the auth layer
// put in the call's context, so tenant and agent limits apply to every tool exactly as they do on the REST
// endpoints. A call without a role (no-login mode) is an admin, like every other route.
type mcpBackend struct {
	sessions *SessionStore
	archive  *SQLiteStore
	online   *OnlineEngine
	roles    *RoleStore
	// names gives tenants their display names for list_tenants; nil (a test, or no archive) names none.
	names *TenantNames
	// senders holds the ingest tokens mint_sender_token creates; nil (a test) mints none.
	senders *SenderStore
	// sessionSecret signs the API tokens mint_api_token creates; "" (no login, or a test) mints none.
	sessionSecret string
	// revoked records the API tokens revoke_api_token cuts off; nil (no session secret, or a test) revokes none.
	revoked *revocations
	// signIns is the MCP sign-in, for list_mcp_signins and end_mcp_signin; nil when it is off.
	signIns *mcpAuthorizer
}

func (b *mcpBackend) ListMCPSignIns(ctx context.Context) ([]mcptools.MCPSignIn, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	if b.signIns == nil {
		return nil, errors.New("MCP sign-in is off on this server")
	}
	out := []mcptools.MCPSignIn{}
	for _, s := range b.signIns.list() {
		out = append(out, mcptools.MCPSignIn{ID: s.ID, Username: s.Username, Client: s.Client, To: s.To, Scope: s.Scope,
			SignedIn: time.Unix(s.SignedIn, 0).UTC().Format(time.RFC3339), Checked: time.Unix(s.Checked, 0).UTC().Format(time.RFC3339),
			Expires: time.Unix(s.Expires, 0).UTC().Format(time.RFC3339)})
	}
	return out, nil
}

func (b *mcpBackend) EndMCPSignIn(ctx context.Context, id string) (map[string]bool, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	if b.signIns == nil {
		return nil, errors.New("MCP sign-in is off on this server")
	}
	ended, err := b.signIns.end(strings.TrimSpace(id))
	if err != nil {
		return nil, fmt.Errorf("failed to end the sign-in: %w", err)
	}
	if !ended {
		return nil, errors.New("no sign-in in force has that id (list_mcp_signins lists them)")
	}
	auditLog(ctx, "mcp.signin.end", "signInId", id, "via", "mcp")
	return map[string]bool{"ended": true}, nil
}

// newMCPBackend returns the in-process mcptools.Backend. archive, online and roles may be nil, as they are when
// the server runs without --session-db, --online-config or a session secret; the tools that need them then say so.
func newMCPBackend(sessions *SessionStore, archive *SQLiteStore, onlineEngine *OnlineEngine, roles *RoleStore) *mcpBackend {
	return &mcpBackend{sessions: sessions, archive: archive, online: onlineEngine, roles: roles}
}

var _ mcptools.Backend = (*mcpBackend)(nil)

// Now is the clock the tools measure relative since windows from: the online engine's, so a tool and the
// engine's own windows agree (and a fixture's fixed clock reaches the tools).
func (b *mcpBackend) Now() time.Time {
	if b.online != nil && b.online.now != nil {
		return b.online.now()
	}
	return time.Now()
}

var errRunsUnavailable = errors.New("Run history storage is not configured (start with --session-db to enable /api/runs)")

func (b *mcpBackend) Metrics(ctx context.Context) ([]mcptools.MetricInfo, error) {
	out := make([]mcptools.MetricInfo, len(allMetrics))
	for i, m := range allMetrics {
		out[i] = mcptools.MetricInfo{
			Name: m.Name, Category: m.Category,
			RequiresEvalSet: m.RequiresEvalSet, RequiresLLM: m.RequiresLLM,
			RequiresGCP: m.RequiresGCP, RequiresRubrics: m.RequiresRubrics,
			Description: m.Description, Working: workingMetrics[m.Name],
		}
	}
	return out, nil
}

func (b *mcpBackend) Sessions(ctx context.Context, filter mcptools.SessionFilter) ([]mcptools.SessionListItem, error) {
	out := []mcptools.SessionListItem{}
	found, busy := b.sessions.FindFor(filter, roleInfoOrOpen(ctx))
	if busy {
		return nil, errors.New("busy: try again in a moment")
	}
	for _, s := range found {
		out = append(out, mcptools.SessionListItem{
			SessionID: s.SessionID, IsComplete: s.IsComplete, SpanCount: s.SpanCount, StartedAt: s.StartedAt,
			Agent: strings.Join(s.Agents, ", "), Tenant: strings.Join(s.Tenants, ", "), Service: s.Service,
			ErrorSpans: s.Errors, TotalTokens: s.TotalTokens, Scored: s.Scored, Thread: s.Thread, Part: s.Part,
		})
	}
	return out, nil
}

func (b *mcpBackend) Threads(ctx context.Context, filter mcptools.SessionFilter, limit int) ([]mcptools.ThreadListItem, error) {
	rows, err := b.sessions.Threads(filter, limit, roleInfoOrOpen(ctx))
	if err != nil {
		return nil, fmt.Errorf("failed to read threads: %w", err)
	}
	out := make([]mcptools.ThreadListItem, len(rows))
	for i, t := range rows {
		out[i] = mcptools.ThreadListItem{
			Thread: t.Thread, FirstSeen: t.FirstSeen, LastSeen: t.LastSeen, Segments: t.Segments, Open: t.Open,
			TotalTokens: t.TotalTokens, LastScore: t.LastScore, Agent: strings.Join(t.Agents, ", "), Tenant: strings.Join(t.Tenants, ", "),
		}
	}
	return out, nil
}

// Usage reads the same two ledger queries as GET /api/usage and /api/usage/calls?group=session, with the same role
// limits, and builds the answer with the code the REST backend uses.
func (b *mcpBackend) Usage(ctx context.Context, q mcptools.UsageQuery) (*mcptools.Usage, error) {
	info := roleInfoOrOpen(ctx)
	if info.Scoped() {
		return nil, errors.New("this view is not available to an agent-scoped role")
	}
	if b.archive == nil {
		return nil, errRunsUnavailable
	}
	to := time.Now()
	from := to.Add(-time.Duration(q.Hours) * time.Hour)
	tenants := narrowTenants(info.Tenants, q.Tenant)
	buckets, err := b.archive.UsageSeries(from, to, int64(24*time.Hour/time.Millisecond), tenants)
	if err != nil {
		return nil, fmt.Errorf("failed to read usage: %w", err)
	}
	rows, err := b.archive.TopUsageSessions(from, to, mcptools.UsageSessionRows, tenants)
	if err != nil {
		return nil, fmt.Errorf("failed to read usage sessions: %w", err)
	}
	cells := make([]mcptools.UsageCell, len(buckets))
	for i, c := range buckets {
		cells[i] = mcptools.UsageCell(c)
	}
	sessions := make([]mcptools.UsageSessionRow, len(rows))
	for i, r := range rows {
		sessions[i] = mcptools.UsageSessionRow(r)
	}
	return mcptools.BuildUsage(q, cells, sessions), nil
}

func (b *mcpBackend) SessionTraces(ctx context.Context, sessionID string) ([]*tracepkg.Trace, int, error) {
	tr, ok := b.sessions.Trace(sessionID)
	if !ok || !sessionVisible(b.sessions, roleInfoOrOpen(ctx), sessionID) {
		return nil, 0, errors.New("session not found")
	}
	return []*tracepkg.Trace{tr}, len(tr.AllSpans), nil
}

func (b *mcpBackend) Runs(ctx context.Context, limit int, statuses []string) ([]mcptools.RunListItem, error) {
	if b.archive == nil {
		return nil, errRunsUnavailable
	}
	runs, err := b.archive.ListRunsFor(roleInfoOrOpen(ctx), "", statuses, clampLimit(limit, 100), "")
	if err != nil {
		return nil, fmt.Errorf("failed to list runs: %w", err)
	}
	out := make([]mcptools.RunListItem, len(runs))
	for i, r := range runs {
		out[i] = mcptools.RunListItem{
			RunID: r.RunID, Status: r.Status, Approach: r.Spec.Approach, Error: r.Error, Summary: toolRunSummary(r.Summary),
			CreatedAt: r.CreatedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
		}
	}
	return out, nil
}

func (b *mcpBackend) RunResults(ctx context.Context, runID string) (*mcptools.RunResults, error) {
	if b.archive == nil {
		return nil, errRunsUnavailable
	}
	run, ok, err := b.archive.GetRunFor(roleInfoOrOpen(ctx), runID)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch run: %w", err)
	}
	if !ok {
		return nil, errors.New("run not found")
	}
	rows, err := b.archive.GetRunResults(runID)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch run results: %w", err)
	}
	out := &mcptools.RunResults{
		RunID: run.RunID, Status: run.Status, Approach: run.Spec.Approach, Error: run.Error, Summary: toolRunSummary(run.Summary),
		CreatedAt: run.CreatedAt, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
		Results: make([]mcptools.RunResultRow, len(rows)),
	}
	for i, r := range rows {
		out.Results[i] = mcptools.RunResultRow{
			ResultID: r.ResultID, EvalSetItemID: r.EvalSetItemID, EvalSetItemName: r.EvalSetItemName,
			EvaluatorName: r.EvaluatorName, EvaluatorType: r.EvaluatorType, Status: r.Status, Score: r.Score,
			PerInvocationScores: r.PerInvocationScores, TraceID: r.TraceID, Details: r.Details, ErrorText: r.ErrorText,
		}
	}
	return out, nil
}

func toolRunSummary(s *runSummaryDTO) *mcptools.RunSummary {
	if s == nil {
		return nil
	}
	out := &mcptools.RunSummary{
		TraceCount:   s.TraceCount,
		ResultCounts: mcptools.RunResultCounts(s.ResultCounts),
		Agents:       s.Agents,
		Errors:       s.Errors,
	}
	if s.PerMetric != nil {
		out.PerMetric = make(map[string]mcptools.RunPerMetric, len(s.PerMetric))
		for name, pm := range s.PerMetric {
			out.PerMetric[name] = mcptools.RunPerMetric{
				Passed: pm.Passed, Failed: pm.Failed, Errored: pm.Errored, Skipped: pm.Skipped, AvgScore: pm.AvgScore,
			}
		}
	}
	return out
}

// adminRoles is the role store, for a caller who may manage it.
func (b *mcpBackend) adminRoles(ctx context.Context) (*RoleStore, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	if b.roles == nil {
		return nil, errors.New("role management requires --session-secret-file (and GitHub OAuth) to be enabled")
	}
	return b.roles, nil
}

// Tenants answers list_tenants with the rows of GET /api/tenants, under the caller's role.
func (b *mcpBackend) Tenants(ctx context.Context) ([]mcptools.TenantInfo, error) {
	opts, err := tenantOptions(b.sessions, b.names, roleInfoOrOpen(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]mcptools.TenantInfo, len(opts))
	for i, o := range opts {
		out[i] = mcptools.TenantInfo{Key: o.Key, Sender: o.Sender, Label: o.Label, Name: o.Name, Sessions: o.Sessions}
		for _, svc := range o.Services {
			out[i].Services = append(out[i].Services, mcptools.ServiceInfo{Name: svc.Name, Sessions: svc.Sessions})
		}
	}
	return out, nil
}

func toolRoleBinding(r RoleBinding) mcptools.RoleBinding {
	return mcptools.RoleBinding{
		ID: r.ID, SubjectType: r.SubjectType, Subject: r.Subject, Role: string(r.Role),
		Agents: r.Agents, Tenants: r.Tenants, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func (b *mcpBackend) RoleBindings(ctx context.Context) ([]mcptools.RoleBinding, error) {
	roles, err := b.adminRoles(ctx)
	if err != nil {
		return nil, err
	}
	list := roles.List()
	out := make([]mcptools.RoleBinding, len(list))
	for i, r := range list {
		out[i] = toolRoleBinding(r)
	}
	return out, nil
}

func (b *mcpBackend) SetRoleBinding(ctx context.Context, in mcptools.RoleBindingInput) (mcptools.RoleBinding, error) {
	roles, err := b.adminRoles(ctx)
	if err != nil {
		return mcptools.RoleBinding{}, err
	}
	role, err := ParseRole(in.Role)
	if err != nil {
		return mcptools.RoleBinding{}, err
	}
	binding, err := roles.Upsert(RoleBinding{
		ID: in.ID, SubjectType: in.SubjectType, Subject: in.Subject, Role: role, Agents: in.Agents, Tenants: in.Tenants,
	})
	if err != nil {
		return mcptools.RoleBinding{}, err
	}
	auditLog(ctx, "role.set", "bindingId", binding.ID, "subjectType", binding.SubjectType, "subject", binding.Subject,
		"role", string(binding.Role), "agents", binding.Agents, "tenants", binding.Tenants, "via", "mcp")
	return toolRoleBinding(binding), nil
}

func (b *mcpBackend) DeleteRoleBinding(ctx context.Context, id string) (map[string]bool, error) {
	roles, err := b.adminRoles(ctx)
	if err != nil {
		return nil, err
	}
	ok, err := roles.Delete(id)
	if err != nil {
		return nil, fmt.Errorf("failed to delete role binding: %w", err)
	}
	if !ok {
		return nil, errors.New("role binding not found")
	}
	auditLog(ctx, "role.delete", "bindingId", id, "via", "mcp")
	return map[string]bool{"deleted": true}, nil
}

func (b *mcpBackend) PurgeSessions(ctx context.Context, ids []string, dryRun bool) (*mcptools.SessionPurge, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	var guard sessionPurgeGuard
	if b.online != nil {
		guard = b.online.PurgeSessions
	}
	who := "an admin"
	if id, ok := identityFromContext(ctx); ok && id.Username != "" {
		who = id.Username
	}
	res, err := purgeSessions(b.sessions, guard, ids, dryRun, who+" (mcp)")
	if err != nil {
		return nil, err
	}
	if !dryRun {
		auditLog(ctx, "sessions.purge", "sessions", fmt.Sprint(res.Sessions), "via", "mcp")
	}
	return &mcptools.SessionPurge{DryRun: res.DryRun, Sessions: res.Sessions, Calls: res.Calls, Scores: res.Scores,
		Results: res.Results, Labels: res.Labels, Findings: res.Findings}, nil
}

func (b *mcpBackend) RevokeSenderToken(ctx context.Context, sender, tokenID string) (map[string]bool, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	if b.senders == nil {
		return nil, errors.New("ingest tokens are not available on this server")
	}
	ok, err := b.senders.RevokeToken(sender, tokenID)
	if err != nil {
		return nil, fmt.Errorf("failed to revoke token: %w", err)
	}
	if !ok {
		return nil, errors.New("token not found")
	}
	auditLog(ctx, "token.revoke", "sender", sender, "tokenId", tokenID, "via", "mcp")
	return map[string]bool{"revoked": true}, nil
}

func (b *mcpBackend) MintSenderToken(ctx context.Context, in mcptools.SenderTokenInput) (*mcptools.SenderToken, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	if b.senders == nil {
		return nil, errors.New("ingest tokens are not available on this server")
	}
	if !b.senders.Exists(in.Sender) {
		if !in.CreateSender {
			return nil, errors.New("sender not found (pass create_sender to register it)")
		}
		if _, err := b.senders.Create(in.Sender, ""); err != nil {
			return nil, err
		}
		auditLog(ctx, "sender.create", "sender", in.Sender, "via", "mcp")
	}
	token, meta, _, err := mintSenderToken(b.senders, b.names, in.Sender, senderTokenRequest{
		Label: in.Label, Tenant: in.Tenant, TenantName: in.TenantName, MCP: in.MCP,
	})
	if err != nil {
		return nil, err
	}
	auditLog(ctx, "token.mint", "sender", in.Sender, "tokenId", meta.ID, "tenant", meta.Tenant, "mcp", meta.MCP, "via", "mcp")
	return &mcptools.SenderToken{Token: token, ID: meta.ID, Sender: meta.Sender, Label: meta.Label,
		Tenant: meta.Tenant, MCP: meta.MCP, CreatedAt: meta.CreatedAt}, nil
}

func (b *mcpBackend) MintAPIToken(ctx context.Context, in mcptools.APITokenInput) (*mcptools.APIToken, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	out, _, err := mintAPIToken(b.sessionSecret, apiTokenRequest{Name: in.Name, Role: in.Role, Tenants: in.Tenants, TTLDays: in.TTLDays})
	if err != nil {
		return nil, err
	}
	if err := keepMinted(ctx, b.revoked, out); err != nil {
		return nil, fmt.Errorf("failed to list the token, so it is not handed out: %w", err)
	}
	auditLog(ctx, "apitoken.mint", "name", out.Name, "role", string(out.Role),
		"tenants", strings.Join(out.Tenants, ","), "tokenId", out.ID, "expiresAt", out.ExpiresAt, "via", "mcp")
	return &mcptools.APIToken{Token: out.Token, ID: out.ID, Name: out.Name, Role: string(out.Role),
		Tenants: out.Tenants, ExpiresAt: out.ExpiresAt}, nil
}

// apiTokenRevocationKeep is how long a revoked API token's entry is kept: past the longest life a minted token has
// (365 days), after which the token has expired anyway.
const apiTokenRevocationKeep = 366 * 24 * time.Hour

// apiTokenID is the shape of the id newRandomID("tok") makes. An id of another shape is refused rather than answered
// as revoked; one of this shape that ego has no record of is revoked and answered with listed false.
var apiTokenID = regexp.MustCompile(`^tok-[A-Za-z0-9_-]{22}$`)

func (b *mcpBackend) RevokeAPIToken(ctx context.Context, tokenID string) (map[string]bool, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	if b.revoked == nil {
		return nil, errors.New("token revocation requires --session-secret-file to be enabled")
	}
	tokenID = strings.TrimSpace(tokenID)
	if !apiTokenID.MatchString(tokenID) {
		return nil, errors.New("not an API token id: an id is tok- and 22 letters, digits, - or _ (the id mint_api_token answered with, never the token)")
	}
	if err := b.revoked.RevokeToken(tokenID, time.Now().Add(apiTokenRevocationKeep).Unix()); err != nil {
		return nil, fmt.Errorf("failed to record the revocation: %w", err)
	}
	auditLog(ctx, "revocation.add", "tokenId", tokenID, "via", "mcp")
	// listed false: ego has no record of minting it (minted before the list was kept, on the command line, or the
	// id is mistyped). The id is revoked all the same.
	return map[string]bool{"revoked": true, "listed": b.revoked.isMinted(tokenID)}, nil
}

func (b *mcpBackend) ListAPITokens(ctx context.Context) ([]mcptools.MintedAPIToken, error) {
	if !roleInfoOrOpen(ctx).IsAdmin {
		return nil, errors.New("admin role required")
	}
	if b.revoked == nil {
		return nil, errors.New("API tokens require --session-secret-file to be enabled")
	}
	out := []mcptools.MintedAPIToken{}
	for _, m := range b.revoked.listMinted() {
		out = append(out, mcptools.MintedAPIToken{ID: m.ID, Name: m.Name, Role: string(m.Role), Tenants: m.Tenants, Minter: m.Minter,
			IssuedAt: time.Unix(m.IssuedAt, 0).UTC().Format(time.RFC3339), ExpiresAt: time.Unix(m.ExpiresAt, 0).UTC().Format(time.RFC3339),
			Revoked: m.Revoked})
	}
	return out, nil
}

func (b *mcpBackend) EgoScore(ctx context.Context, q mcptools.ActivityQuery) ([]mcptools.TurnScore, error) {
	return egoTyped(b.sessions, "score", roleInfoOrOpen(ctx), q, turnScores)
}

func (b *mcpBackend) EgoTools(ctx context.Context, q mcptools.ActivityQuery) ([]mcptools.EgoTools, error) {
	return egoTyped(b.sessions, "tools", roleInfoOrOpen(ctx), q, egoTools)
}

func (b *mcpBackend) EgoErrors(ctx context.Context, q mcptools.ActivityQuery) ([]mcptools.EgoErrors, error) {
	return egoTyped(b.sessions, "errors", roleInfoOrOpen(ctx), q, egoErrors)
}

func (b *mcpBackend) Quality(ctx context.Context, kind string, hours int) (*mcptools.Quality, error) {
	return b.online.Quality(roleInfoOrOpen(ctx), kind, hours)
}

func (b *mcpBackend) ExplainRegression(ctx context.Context, alertID string) (*mcptools.RegressionExplanation, error) {
	return b.online.ExplainRegression(roleInfoOrOpen(ctx), alertID)
}

func (b *mcpBackend) ExplainSession(ctx context.Context, sessionID string) (*mcptools.SessionEvidence, error) {
	return b.online.ExplainSession(roleInfoOrOpen(ctx), sessionID)
}

func (b *mcpBackend) Findings(ctx context.Context, kind, state string, since time.Time) ([]online.Finding, error) {
	return b.online.Findings(roleInfoOrOpen(ctx), isPerson(ctx), kind, state, since)
}

func (b *mcpBackend) RegisterCorrection(ctx context.Context, in mcptools.CorrectionInput) (*online.Correction, error) {
	return b.online.RegisterCorrection(roleInfoOrOpen(ctx), in)
}

func (b *mcpBackend) DismissFindings(ctx context.Context, ids []string, reason string) ([]online.Finding, error) {
	out, err := b.online.DismissFindings(ctx, roleInfoOrOpen(ctx), callerName(ctx), ids, reason)
	for _, f := range out {
		auditLog(ctx, "finding.dismiss", "findingId", f.ID, "via", "mcp")
	}
	return out, err
}

func (b *mcpBackend) GoldenCases(ctx context.Context, tenant, kind string, limit, offset int, withContext bool) ([]online.GoldenReplay, error) {
	return b.online.GoldenReplays(roleInfoOrOpen(ctx), tenant, kind, limit, offset, withContext)
}

func (b *mcpBackend) GoldenResults(ctx context.Context, tenant, kind, version string) (*mcptools.GoldenResults, error) {
	return b.online.GoldenResults(roleInfoOrOpen(ctx), tenant, kind, version)
}

func (b *mcpBackend) AddGoldenCase(ctx context.Context, in mcptools.GoldenCaseInput) (*online.GoldenCase, error) {
	out, err := b.online.AddGoldenCase(roleInfoOrOpen(ctx), callerName(ctx), in.SessionID, in.Note)
	if err == nil {
		auditLog(ctx, "golden.add", "caseId", out.ID, "session", out.SessionID, "via", "mcp")
	}
	return out, err
}

func (b *mcpBackend) RemoveGoldenCase(ctx context.Context, id string) (map[string]bool, error) {
	if err := b.online.RemoveGoldenCase(roleInfoOrOpen(ctx), id); err != nil {
		return nil, err
	}
	auditLog(ctx, "golden.remove", "caseId", id, "via", "mcp")
	return map[string]bool{"removed": true}, nil
}

func (b *mcpBackend) RunFindings(ctx context.Context) (*mcptools.SweepReport, error) {
	return b.online.SweepNow(ctx, roleInfoOrOpen(ctx))
}

func (b *mcpBackend) Corrections(ctx context.Context, kind, state string) ([]online.Correction, error) {
	return b.online.Corrections(roleInfoOrOpen(ctx), kind, state)
}

func (b *mcpBackend) LabelSession(ctx context.Context, in mcptools.LabelInput) (*online.Label, error) {
	return b.online.LabelSession(roleInfoOrOpen(ctx), callerName(ctx), in)
}
