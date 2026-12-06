package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// defaultAPITokenDays and maxAPITokenDays bound what an admin can mint without a shell: a year at most, since
	// a leaked token reads until it expires or is revoked. The command line allows longer.
	defaultAPITokenDays = 90
	maxAPITokenDays     = 365
)

// apiTokenRequest is POST /api/admin/api-tokens' body and the argument of the mint_api_token tool.
type apiTokenRequest struct {
	Name string `json:"name"`
	// Role is viewer (the default) or member. An admin token cannot be minted here: it comes from the command line,
	// where the signing secret is.
	Role string `json:"role,omitempty"`
	// Tenants are the tenants the token is limited to: keys or "<sender>/*". Never empty and never "*".
	Tenants []string `json:"tenants"`
	// TTLDays is the lifetime in days; absent means defaultAPITokenDays, and 0 is refused.
	TTLDays *int `json:"ttlDays,omitempty"`
}

// apiTokenResult is the answer. Token is the credential itself, shown once: ego keeps no copy of it.
type apiTokenResult struct {
	Token     string   `json:"token"`
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Role      Role     `json:"role"`
	Tenants   []string `json:"tenants"`
	ExpiresAt string   `json:"expiresAt"`
	issuedAt  int64
}

// keepMinted puts a freshly minted token in the list, with the person who minted it. A token that cannot be listed is
// not handed out: it was never shown, so it is as if it was not minted.
func keepMinted(ctx context.Context, revoked *revocations, out apiTokenResult) error {
	minter, _ := authenticatedUsername(ctx)
	exp, _ := time.Parse(time.RFC3339, out.ExpiresAt)
	return revoked.recordMint(mintedToken{ID: out.ID, Name: out.Name, Role: out.Role, Tenants: out.Tenants, Minter: minter,
		IssuedAt: out.issuedAt, ExpiresAt: exp.Unix()})
}

// mintAPIToken is the one place an API token is minted without the command line, for POST /api/admin/api-tokens and
// for the mint_api_token tool. The caller has already checked that it is an admin. secret is the server's session
// secret ("" when it runs without login, which has no tokens to mint). The status is the HTTP status of the error.
func mintAPIToken(secret string, req apiTokenRequest) (apiTokenResult, int, error) {
	bad := func(format string, a ...any) (apiTokenResult, int, error) {
		return apiTokenResult{}, http.StatusBadRequest, fmt.Errorf(format, a...)
	}
	if secret == "" {
		return apiTokenResult{}, http.StatusServiceUnavailable, errors.New("API tokens need --session-secret-file: this server runs without login")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return bad("name is required")
	}
	if utf8.RuneCountInString(name) > maxLabelLen {
		return bad("name is at most %d characters", maxLabelLen)
	}
	name = cleanLabel(name)

	role := RoleViewer
	if req.Role != "" {
		var err error
		if role, err = ParseRole(req.Role); err != nil {
			return bad("%s", err)
		}
	}
	if role == RoleAdmin {
		return bad("an admin token cannot be minted here: role is viewer or member (use `ego auth mint-token` on the server for an admin token)")
	}

	tenants, err := apiTokenTenants(req.Tenants)
	if err != nil {
		return bad("%s", err)
	}

	days := defaultAPITokenDays
	if req.TTLDays != nil {
		days = *req.TTLDays
	}
	if days < 1 || days > maxAPITokenDays {
		return bad("ttlDays must be between 1 and %d", maxAPITokenDays)
	}

	token, id := MintAPIToken(name, secret, role, tenants, time.Duration(days)*24*time.Hour)
	// The expiry is read back from the token, which keeps whole seconds, so the answer says what the token says.
	parsed, ok := parseToken(token, secret)
	if !ok {
		return apiTokenResult{}, http.StatusInternalServerError, errors.New("the minted token did not verify")
	}
	return apiTokenResult{Token: token, ID: id, Name: name, Role: role, Tenants: tenants,
		ExpiresAt: time.Unix(parsed.Expiry, 0).UTC().Format(time.RFC3339), issuedAt: parsed.IssuedAt}, http.StatusOK, nil
}

// apiTokenTenants checks the tenants of a token minted without the command line with the same rules as
// `ego auth mint-token --tenants` (ParseTenantList), and refuses what that command allows but this must not: no
// tenants or "*" (the operator names the tenants), and a "<sender>/=" grant (those belong to delegate tokens).
func apiTokenTenants(in []string) ([]string, error) {
	var out []string
	for _, t := range in {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		// One entry is one tenant: a comma would be split into several by ParseTenantList.
		if strings.Contains(t, ",") {
			return nil, fmt.Errorf("invalid tenant %q: send one entry per tenant", t)
		}
		list, err := ParseTenantList(t)
		if err != nil {
			return nil, err
		}
		if len(list) != 1 {
			continue
		}
		switch {
		case list[0] == "*":
			return nil, errors.New("tenants must name the tenants the token reads: \"*\" (every tenant) is not allowed here")
		case strings.HasSuffix(list[0], sameLabelSuffix):
			return nil, fmt.Errorf("invalid tenant %q: a <sender>/= grant is for delegate tokens, minted on the command line", t)
		}
		if !slices.Contains(out, list[0]) {
			out = append(out, list[0])
		}
	}
	if len(out) == 0 {
		return nil, errors.New("tenants is required: name the tenants the token reads (<sender>/<tenant> or <sender>/*)")
	}
	return out, nil
}

// adminAPITokensHandler implements POST /api/admin/api-tokens: it mints a read API token (role viewer or member,
// limited to named tenants) that authenticates on the REST API as a bearer value. The token is in the answer only:
// it is neither stored nor logged; the list keeps its id, label, grants and minter, and the audit line names the id.
// GET lists the unexpired tokens minted this way. Admin only.
func adminAPITokensHandler(sessionSecret string, revoked *revocations) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !roleInfoOrOpen(r.Context()).IsAdmin {
			writeRoleForbidden(w)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, map[string]any{"data": revoked.listMinted(), "error": nil})
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req apiTokenRequest
		if err := decodeJSONStrict(w, r, &req); err != nil {
			writeEvaluateError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
		out, status, err := mintAPIToken(sessionSecret, req)
		if err != nil {
			writeEvaluateError(w, status, err.Error())
			return
		}
		if err := keepMinted(r.Context(), revoked, out); err != nil {
			writeEvaluateError(w, http.StatusInternalServerError, "failed to list the token, so it is not handed out: "+err.Error())
			return
		}
		auditLog(r.Context(), "apitoken.mint", "name", out.Name, "role", string(out.Role),
			"tenants", strings.Join(out.Tenants, ","), "tokenId", out.ID, "expiresAt", out.ExpiresAt)
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "error": nil})
	}
}
