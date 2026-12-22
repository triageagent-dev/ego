// Package mcptools is the one MCP tool registry of ego. `ego mcp` (stdio) and `serve` (POST /mcp) register the
// same tools; they differ only in the Backend behind them: a REST client for the first, the stores themselves for
// the second.
package mcptools

import (
	"context"
	"time"

	"github.com/triageagent-dev/ego/internal/online"
	tracepkg "github.com/triageagent-dev/ego/internal/trace"
)

// Backend is what the tools need from an ego server. Every method takes the tool call's context: the in-process
// implementation reads the caller's role from it, so tenant and agent limits apply to every tool; the REST
// implementation sends the caller's credential and lets the server apply them.
type Backend interface {
	Metrics(ctx context.Context) ([]MetricInfo, error)

	// Sessions lists the sessions the caller may see that match filter, in no particular order. The filter applies
	// after the caller's role limits.
	Sessions(ctx context.Context, filter SessionFilter) ([]SessionListItem, error)
	// Threads answers list_threads: one row per thread the caller may see, the one seen last first. Of the filter,
	// Agent, Tenant, Since (last seen) and Query apply.
	Threads(ctx context.Context, filter SessionFilter, limit int) ([]ThreadListItem, error)
	// SessionTraces returns a session's traces and its span count.
	SessionTraces(ctx context.Context, sessionID string) (traces []*tracepkg.Trace, numSpans int, err error)

	Runs(ctx context.Context, limit int, statuses []string) ([]RunListItem, error)
	RunResults(ctx context.Context, runID string) (*RunResults, error)

	// Usage answers get_usage from the token usage ledger, limited to the caller's tenants. A role limited to
	// agents is refused: the ledger cannot be attributed to an agent.
	Usage(ctx context.Context, q UsageQuery) (*Usage, error)

	// Tenants answers list_tenants: the tenants the caller may see, with their display names, by key. An
	// agent-scoped role is refused, as on the tenant switcher.
	Tenants(ctx context.Context) ([]TenantInfo, error)

	// Role bindings require an admin.
	RoleBindings(ctx context.Context) ([]RoleBinding, error)
	SetRoleBinding(ctx context.Context, in RoleBindingInput) (RoleBinding, error)
	DeleteRoleBinding(ctx context.Context, id string) (map[string]bool, error)

	// MintSenderToken answers mint_sender_token: a new ingest token for an existing sender. Requires an admin.
	MintSenderToken(ctx context.Context, in SenderTokenInput) (*SenderToken, error)
	// MintAPIToken answers mint_api_token: a viewer or member API token limited to named tenants, never an admin one.
	// Requires an admin.
	MintAPIToken(ctx context.Context, in APITokenInput) (*APIToken, error)
	// RevokeSenderToken answers revoke_sender_token: deletes one ingest token of a sender, so what uses it is refused
	// at once. Requires an admin.
	RevokeSenderToken(ctx context.Context, sender, tokenID string) (map[string]bool, error)
	// RevokeAPIToken answers revoke_api_token: cuts off one API token by its id (the tok-… id mint_api_token
	// answered with), so what uses it is refused at once. Requires an admin.
	RevokeAPIToken(ctx context.Context, tokenID string) (map[string]bool, error)
	// ListAPITokens answers list_api_tokens: the unexpired API tokens admins minted over REST or MCP, with who minted
	// each and whether it is revoked. Requires an admin.
	ListAPITokens(ctx context.Context) ([]MintedAPIToken, error)
	// ListMCPSignIns answers list_mcp_signins: the apps people signed in to /mcp, in force now. Requires an admin.
	ListMCPSignIns(ctx context.Context) ([]MCPSignIn, error)
	// EndMCPSignIn answers end_mcp_signin: ends one such sign-in by its id. Requires an admin.
	EndMCPSignIn(ctx context.Context, id string) (map[string]bool, error)

	// PurgeSessions answers purge_sessions: removes single sessions by id, with their ledger rows and scores, and
	// nothing else of their tenants. Requires an admin.
	PurgeSessions(ctx context.Context, ids []string, dryRun bool) (*SessionPurge, error)

	// DismissFindings answers dismiss_findings: open findings go stale, each keeping the reason. Requires an admin.
	DismissFindings(ctx context.Context, ids []string, reason string) ([]online.Finding, error)

	// EgoScore answers get_ego_score: the score of the agents that work in turns, from their turns, for the
	// caller's tenants.
	EgoScore(ctx context.Context, q ActivityQuery) ([]TurnScore, error)
	// EgoTools answers get_ego_tools: how each tool of the agents did, from their turns.
	EgoTools(ctx context.Context, q ActivityQuery) ([]EgoTools, error)
	// EgoErrors answers get_ego_errors: what failed, grouped, from their turns.
	EgoErrors(ctx context.Context, q ActivityQuery) ([]EgoErrors, error)

	// Quality answers get_quality for the caller's tenants.
	Quality(ctx context.Context, kind string, hours int) (*Quality, error)
	// ExplainRegression answers explain_regression; an alert outside the caller's tenants is refused.
	ExplainRegression(ctx context.Context, alertID string) (*RegressionExplanation, error)
	// ExplainSession answers explain_session; a session outside the caller's tenants is refused.
	ExplainSession(ctx context.Context, sessionID string) (*SessionEvidence, error)

	// Findings answers get_findings: the caller's tenants' findings, last updated first. state "" or "all" is every
	// state; a zero since is no limit.
	Findings(ctx context.Context, kind, state string, since time.Time) ([]online.Finding, error)
	// RegisterCorrection answers register_correction.
	RegisterCorrection(ctx context.Context, in CorrectionInput) (*online.Correction, error)
	// Corrections answers list_corrections; state "" or "all" is every state.
	Corrections(ctx context.Context, kind, state string) ([]online.Correction, error)
	// LabelSession answers label_session: it stores a verdict on a session's online score. The label's author is
	// the caller's own identity, which the backend knows; the tool cannot name one.
	LabelSession(ctx context.Context, in LabelInput) (*online.Label, error)
	// GoldenCases answers get_golden_cases: the caller's tenants' golden cases as an agent replays them, the inputs
	// without the recorded answers, past the first offset. An answer is bounded in size and may hold fewer than limit.
	GoldenCases(ctx context.Context, tenant, kind string, limit, offset int, withContext bool) ([]online.GoldenReplay, error)
	// GoldenResults answers get_golden_results: the replays of one (tenant, kind) per version, and one version
	// against what came before it.
	GoldenResults(ctx context.Context, tenant, kind, version string) (*GoldenResults, error)
	// AddGoldenCase answers add_golden_case; RemoveGoldenCase answers remove_golden_case. Neither is open to a
	// sender's token.
	AddGoldenCase(ctx context.Context, in GoldenCaseInput) (*online.GoldenCase, error)
	RemoveGoldenCase(ctx context.Context, id string) (map[string]bool, error)
	// RunFindings answers run_findings: one sweep of the findings pass now, whatever the cadence. Admin only.
	RunFindings(ctx context.Context) (*SweepReport, error)
}
