package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/triageagent-dev/ego/internal/mcptools"
)

const apiTokenTestSecret = "a-session-secret-that-is-long-enough"

type mintedAPIToken struct {
	Data  apiTokenResult `json:"data"`
	Error string         `json:"error"`
}

func postAPIToken(h http.HandlerFunc, info RoleInfo, body string) (*httptest.ResponseRecorder, mintedAPIToken) {
	req := withRoleInfoForTest(info)(httptest.NewRequest(http.MethodPost, "/api/admin/api-tokens", strings.NewReader(body)))
	rec := httptest.NewRecorder()
	h(rec, req)
	var out mintedAPIToken
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

var tokenAdmin = RoleInfo{Role: RoleAdmin, IsAdmin: true}

func TestAdminAPITokensHandler_AdminMintsAndNonAdminIsRefused(t *testing.T) {
	h := adminAPITokensHandler(apiTokenTestSecret, nil)
	rec, out := postAPIToken(h, tokenAdmin, `{"name":"reporting-service","tenants":["acme/*"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin = %d %s", rec.Code, rec.Body.String())
	}
	d := out.Data
	if d.Token == "" || !strings.HasPrefix(d.ID, "tok-") || d.Name != "reporting-service" || d.Role != RoleViewer || !slices.Equal(d.Tenants, []string{"acme/*"}) {
		t.Fatalf("answer = %+v", d)
	}
	// Default lifetime is 90 days; the answer's expiry is the token's own.
	exp, err := time.Parse(time.RFC3339, d.ExpiresAt)
	if err != nil || time.Until(exp) < 89*24*time.Hour || time.Until(exp) > 91*24*time.Hour {
		t.Errorf("expiresAt = %q", d.ExpiresAt)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("a token answer must not be cached")
	}

	for _, info := range []RoleInfo{{Role: RoleMember, Tenants: []string{"acme/*"}}, {Role: RoleViewer}} {
		if rec, _ := postAPIToken(h, info, `{"name":"x","tenants":["acme/*"]}`); rec.Code != http.StatusForbidden {
			t.Errorf("role %s = %d, want 403", info.Role, rec.Code)
		}
	}
	if rec, _ := postAPIToken(adminAPITokensHandler(apiTokenTestSecret, nil), tokenAdmin, `{"name":"x","tenants":["a/b"],"extra":1}`); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown key = %d, want 400", rec.Code)
	}
	req := withRoleInfoForTest(tokenAdmin)(httptest.NewRequest(http.MethodDelete, "/api/admin/api-tokens", nil))
	rr := httptest.NewRecorder()
	h(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d, want 405", rr.Code)
	}
	member := withRoleInfoForTest(RoleInfo{Role: RoleMember})(httptest.NewRequest(http.MethodGet, "/api/admin/api-tokens", nil))
	rr = httptest.NewRecorder()
	h(rr, member)
	if rr.Code != http.StatusForbidden {
		t.Errorf("GET by a member = %d, want 403", rr.Code)
	}
}

func TestAdminAPITokensHandler_NeverMintsAnAdminToken(t *testing.T) {
	h := adminAPITokensHandler(apiTokenTestSecret, nil)
	if rec, _ := postAPIToken(h, tokenAdmin, `{"name":"x","role":"admin","tenants":["acme/*"]}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "admin token cannot be minted") {
		t.Errorf("admin role = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if rec, _ := postAPIToken(h, tokenAdmin, `{"name":"x","role":"root","tenants":["acme/*"]}`); rec.Code != http.StatusBadRequest {
		t.Errorf("unknown role = %d, want 400", rec.Code)
	}
	rec, out := postAPIToken(h, tokenAdmin, `{"name":"x","role":"member","tenants":["acme/*"]}`)
	if rec.Code != http.StatusOK || out.Data.Role != RoleMember {
		t.Errorf("member = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminAPITokensHandler_RefusesBadTenants(t *testing.T) {
	h := adminAPITokensHandler(apiTokenTestSecret, nil)
	for name, tenants := range map[string]string{
		"absent":         ``,
		"empty":          `"tenants":[],`,
		"blank entries":  `"tenants":["", " "],`,
		"every tenant":   `"tenants":["*"],`,
		"star with more": `"tenants":["acme/*","*"],`,
		"bad entry":      `"tenants":["Bad Name"],`,
		"bad sender":     `"tenants":["Bad_Sender/x"],`,
		"delegate grant": `"tenants":["acme/="],`,
		"comma entry":    `"tenants":["a/b,c/d"],`,
	} {
		rec, _ := postAPIToken(h, tokenAdmin, `{`+tenants+`"name":"x"}`)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	rec, out := postAPIToken(h, tokenAdmin, `{"name":"x","tenants":[" acme/a ","acme/a","other"]}`)
	if rec.Code != http.StatusOK || !slices.Equal(out.Data.Tenants, []string{"acme/a", "other"}) {
		t.Errorf("trimmed and deduplicated = %d %+v", rec.Code, out.Data.Tenants)
	}
}

func TestAdminAPITokensHandler_NameAndLifetime(t *testing.T) {
	h := adminAPITokensHandler(apiTokenTestSecret, nil)
	for name, body := range map[string]string{
		"no name":       `{"tenants":["a/b"]}`,
		"blank name":    `{"name":"  ","tenants":["a/b"]}`,
		"long name":     `{"name":"` + strings.Repeat("n", maxLabelLen+1) + `","tenants":["a/b"]}`,
		"ttl zero":      `{"name":"x","tenants":["a/b"],"ttlDays":0}`,
		"ttl negative":  `{"name":"x","tenants":["a/b"],"ttlDays":-1}`,
		"ttl too long":  `{"name":"x","tenants":["a/b"],"ttlDays":366}`,
		"ttl a string":  `{"name":"x","tenants":["a/b"],"ttlDays":"90"}`,
		"not json":      `nope`,
		"tenants shape": `{"name":"x","tenants":"a/b"}`,
	} {
		if rec, _ := postAPIToken(h, tokenAdmin, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	for _, days := range []int{1, 365} {
		rec, out := postAPIToken(h, tokenAdmin, `{"name":"x","tenants":["a/b"],"ttlDays":`+itoa(days)+`}`)
		exp, _ := time.Parse(time.RFC3339, out.Data.ExpiresAt)
		if rec.Code != http.StatusOK || exp.Before(time.Now().Add(time.Duration(days)*24*time.Hour-time.Minute)) {
			t.Errorf("ttl %d = %d expires %s", days, rec.Code, out.Data.ExpiresAt)
		}
	}
	// A name is cleaned like a label, so it cannot carry the token's field separator.
	if _, out := postAPIToken(h, tokenAdmin, `{"name":"core | admin/x","tenants":["a/b"]}`); out.Data.Name != "core___admin_x" {
		t.Errorf("name = %q", out.Data.Name)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestAdminAPITokensHandler_NoSessionSecret(t *testing.T) {
	rec, out := postAPIToken(adminAPITokensHandler("", nil), tokenAdmin, `{"name":"x","tenants":["a/b"]}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(out.Error, "--session-secret") || out.Data.Token != "" {
		t.Errorf("no secret = %d %s, want 503 naming --session-secret", rec.Code, rec.Body.String())
	}
}

// The minted token is a bearer credential on the REST API: it sees its tenants and no others, and a viewer's cannot
// write. The chain is the one Serve builds: requireSession, then withRole, then the route.
func TestMintedAPIToken_WorksOnRESTAndIsTenantLimited(t *testing.T) {
	store := NewSessionStore(nil)
	store.IngestBound("acme", "a", labelledTracesBody("sa", "aaaa", "s1", ""))
	store.IngestBound("acme", "b", labelledTracesBody("sb", "bbbb", "s2", ""))
	store.IngestBound("other", "x", labelledTracesBody("sx", "cccc", "s3", ""))
	names, _ := NewTenantNames(nil)
	archive, err := NewSQLiteStore(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.db.Close()
	roles, err := NewRoleStore(nil, RoleNone, nil)
	if err != nil {
		t.Fatal(err)
	}
	revoked, _ := newRevocations(nil)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/tenants", tenantsHandler(store, names))
	mux.HandleFunc("/api/evalsets", saveEvalSetHandler(archive))
	mux.HandleFunc("/api/admin/api-tokens", adminAPITokensHandler(apiTokenTestSecret, nil))
	h := requireSession(apiTokenTestSecret, nil, revoked, withRole(roles, "", nil, mux.ServeHTTP))

	do := func(method, path, token, body string) (int, []byte) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}
	mint := func(bearer, body string) (int, mintedAPIToken) {
		code, raw := do(http.MethodPost, "/api/admin/api-tokens", bearer, body)
		var out mintedAPIToken
		_ = json.Unmarshal(raw, &out)
		return code, out
	}
	tenantKeys := func(token string) []string {
		code, raw := do(http.MethodGet, "/api/tenants", token, "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/tenants = %d %s", code, raw)
		}
		var env struct {
			Data []struct {
				Key string `json:"key"`
			} `json:"data"`
		}
		_ = json.Unmarshal(raw, &env)
		var keys []string
		for _, o := range env.Data {
			keys = append(keys, o.Key)
		}
		slices.Sort(keys)
		return keys
	}

	// Only an admin credential reaches the route: no credential is 401, a member's own API token 403.
	if code, _ := mint("", `{"name":"x","tenants":["acme/*"]}`); code != http.StatusUnauthorized {
		t.Errorf("no credential = %d, want 401", code)
	}
	memberTok, _ := MintAPIToken("m", apiTokenTestSecret, RoleMember, []string{"acme/*"}, time.Hour)
	if code, _ := mint(memberTok, `{"name":"x","tenants":["acme/*"]}`); code != http.StatusForbidden {
		t.Errorf("member token = %d, want 403", code)
	}
	// A minted token is never an admin, so it cannot mint another one either.
	adminTok, _ := MintAPIToken("operator", apiTokenTestSecret, RoleAdmin, nil, time.Hour)
	code, viewer := mint(adminTok, `{"name":"reporting-service","tenants":["acme/*"]}`)
	if code != http.StatusOK {
		t.Fatalf("admin mint = %d", code)
	}
	if code, _ := mint(viewer.Data.Token, `{"name":"again","tenants":["acme/*"]}`); code != http.StatusForbidden {
		t.Errorf("a minted viewer token minted a token: %d, want 403", code)
	}

	// The admin sees every tenant; the minted token only acme/*.
	if got := tenantKeys(adminTok); !slices.Equal(got, []string{"acme/a", "acme/b", "other/x"}) {
		t.Fatalf("admin tenants = %v", got)
	}
	if got := tenantKeys(viewer.Data.Token); !slices.Equal(got, []string{"acme/a", "acme/b"}) {
		t.Errorf("viewer token sees %v, want the triage tenants only", got)
	}
	_, one := mint(adminTok, `{"name":"one","tenants":["acme/b"]}`)
	if got := tenantKeys(one.Data.Token); !slices.Equal(got, []string{"acme/b"}) {
		t.Errorf("single-tenant token sees %v", got)
	}

	// A viewer token cannot write.
	evalSet := `{"eval_set_id":"set-1","eval_cases":[{"eval_id":"c","conversation":[]}]}`
	if code, _ := do(http.MethodPost, "/api/evalsets", viewer.Data.Token, evalSet); code != http.StatusForbidden {
		t.Errorf("viewer token POST /api/evalsets = %d, want 403", code)
	}

	// Revoking its id stops it.
	if err := revoked.RevokeToken(viewer.Data.ID, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if code, _ := do(http.MethodGet, "/api/tenants", viewer.Data.Token, ""); code != http.StatusUnauthorized {
		t.Errorf("revoked token = %d, want 401", code)
	}
}

// The audit line says who minted what and the token's id; neither it nor any other line carries the token.
func TestAPITokenMintIsAuditedWithoutTheToken(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := adminAPITokensHandler(apiTokenTestSecret, nil)
	req := withIdentity(withRoleInfo(httptest.NewRequest(http.MethodPost, "/api/admin/api-tokens",
		strings.NewReader(`{"name":"reporting-service","tenants":["acme/*"],"ttlDays":30}`)).Context(), tokenAdmin),
		identity{Username: "alice", Kind: identityGitHub})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"name":"reporting-service","tenants":["acme/*"],"ttlDays":30}`)).WithContext(req))
	var out mintedAPIToken
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK {
		t.Fatalf("mint = %d %s", rec.Code, rec.Body.String())
	}

	// The tool path writes the same line.
	b := &mcpBackend{sessionSecret: apiTokenTestSecret}
	toolOut, err := b.MintAPIToken(req, mcptools.APITokenInput{Name: "via-tool", Tenants: []string{"acme/a"}})
	if err != nil {
		t.Fatal(err)
	}

	log := buf.String()
	for _, want := range []string{"action=apitoken.mint", "actor=alice", "name=reporting-service", "role=viewer", "tenants=acme/*", "tokenId=" + out.Data.ID, "via=mcp", "tokenId=" + toolOut.ID} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	for _, secret := range []string{out.Data.Token, toolOut.Token} {
		if strings.Contains(log, secret) {
			t.Errorf("the log carries a token value:\n%s", log)
		}
	}
}

func TestMintAPIToken_OneFunctionForBothDoors(t *testing.T) {
	ttl := 7
	res, status, err := mintAPIToken(apiTokenTestSecret, apiTokenRequest{Name: "svc", Tenants: []string{"acme/*"}, TTLDays: &ttl})
	if err != nil || status != http.StatusOK {
		t.Fatal(status, err)
	}
	tok, ok := parseToken(res.Token, apiTokenTestSecret)
	if !ok || tok.Kind != tokenKindAPI || tok.Role != RoleViewer || tok.Username != "svc" || tok.ID != res.ID || !slices.Equal(tok.Tenants, []string{"acme/*"}) {
		t.Fatalf("token = %+v ok=%v", tok, ok)
	}
	if want := time.Now().Add(7 * 24 * time.Hour).Unix(); tok.Expiry < want-5 || tok.Expiry > want+5 {
		t.Errorf("expiry = %d, want about %d", tok.Expiry, want)
	}
	if _, ok := parseToken(res.Token, "another-secret-another-secret-aaaa"); ok {
		t.Error("the token verifies under another secret")
	}
	for _, req := range []apiTokenRequest{
		{Name: "x", Role: "admin", Tenants: []string{"a/b"}},
		{Name: "x", Tenants: nil},
		{Name: "x", Tenants: []string{"*"}},
		{Name: "", Tenants: []string{"a/b"}},
	} {
		if _, status, err := mintAPIToken(apiTokenTestSecret, req); err == nil || status != http.StatusBadRequest {
			t.Errorf("%+v = %d %v, want 400", req, status, err)
		}
	}
	if _, status, err := mintAPIToken("", apiTokenRequest{Name: "x", Tenants: []string{"a/b"}}); err == nil || status != http.StatusServiceUnavailable {
		t.Errorf("no secret = %d %v, want 503", status, err)
	}
}

func TestMintAPITokenTool(t *testing.T) {
	b := &mcpBackend{sessionSecret: apiTokenTestSecret}
	admin := asRole(tokenAdmin)
	in := mcptools.APITokenInput{Name: "reporting-service", Tenants: []string{"acme/*"}}

	out, err := b.MintAPIToken(admin, in)
	if err != nil {
		t.Fatal(err)
	}
	tok, ok := parseToken(out.Token, apiTokenTestSecret)
	if !ok || out.Role != "viewer" || out.Name != "reporting-service" || tok.ID != out.ID || tok.Role != RoleViewer || out.ExpiresAt == "" {
		t.Fatalf("out = %+v token = %+v", out, tok)
	}

	// An open server (no login) has no role in the context and is an admin, but has no secret to sign with.
	if _, err := (&mcpBackend{}).MintAPIToken(context.Background(), in); err == nil || !strings.Contains(err.Error(), "--session-secret") {
		t.Errorf("no secret: %v", err)
	}
	for name, ctx := range map[string]RoleInfo{
		"member": {Role: RoleMember, Tenants: []string{"acme/*"}},
		"viewer": {Role: RoleViewer},
	} {
		if _, err := b.MintAPIToken(asRole(ctx), in); err == nil || !strings.Contains(err.Error(), "admin") {
			t.Errorf("%s: %v, want an admin-required error", name, err)
		}
	}
	for name, bad := range map[string]mcptools.APITokenInput{
		"admin role":    {Name: "x", Role: "admin", Tenants: []string{"a/b"}},
		"no tenants":    {Name: "x"},
		"every tenant":  {Name: "x", Tenants: []string{"*"}},
		"no name":       {Tenants: []string{"a/b"}},
		"ttl zero":      {Name: "x", Tenants: []string{"a/b"}, TTLDays: ptr(0)},
		"ttl too large": {Name: "x", Tenants: []string{"a/b"}, TTLDays: ptr(400)},
	} {
		if _, err := b.MintAPIToken(admin, bad); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// What mint_api_token made, revoke_api_token cuts off: the token is refused at once, only an admin may revoke, and
// only by a tok- id, never the token itself.
func TestRevokeAPIToken_CutsOffAMintedToken(t *testing.T) {
	revoked, err := newRevocations(nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &mcpBackend{sessionSecret: apiTokenTestSecret, revoked: revoked}
	admin := withRoleInfo(context.Background(), tokenAdmin)
	minted, err := b.MintAPIToken(admin, mcptools.APITokenInput{Name: "panels", Tenants: []string{"acme/*"}})
	if err != nil {
		t.Fatal(err)
	}
	tok, ok := parseToken(minted.Token, apiTokenTestSecret)
	if !ok || revoked.revoked(tok) {
		t.Fatal("setup: the minted token is not valid")
	}

	viewer := withRoleInfo(context.Background(), RoleInfo{Role: RoleViewer})
	if _, err := b.RevokeAPIToken(viewer, minted.ID); err == nil {
		t.Error("a viewer revoked a token")
	}
	if _, err := b.RevokeAPIToken(admin, minted.Token); err == nil {
		t.Error("the token itself was taken as an id")
	}
	for _, typo := range []string{"tok-", "tok-abc", minted.ID + "x", minted.ID[:len(minted.ID)-1], minted.ID[:10] + "!" + minted.ID[11:]} {
		if _, err := b.RevokeAPIToken(admin, typo); err == nil {
			t.Errorf("a mistyped id %q was answered as revoked", typo)
		}
	}
	if out, err := b.RevokeAPIToken(admin, minted.ID); err != nil || !out["revoked"] {
		t.Fatalf("revoke = %v, %v", out, err)
	}
	if !revoked.revoked(tok) {
		t.Error("the revoked token is still accepted")
	}
	if _, err := (&mcpBackend{}).RevokeAPIToken(admin, minted.ID); err == nil || !strings.Contains(err.Error(), "--session-secret") {
		t.Errorf("no revocation store: %v", err)
	}
}

// A minted API token is listed with who minted it, never as the token; the list survives a restart; a revocation of
// the minter reaches the tokens they minted before it, not later ones; revoke_api_token says whether it knew the id.
func TestMintedAPITokensAreListedAndFollowTheirMinter(t *testing.T) {
	archive, err := NewSQLiteStore(filepath.Join(t.TempDir(), "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	revoked, err := newRevocations(archive)
	if err != nil {
		t.Fatal(err)
	}
	b := &mcpBackend{sessionSecret: apiTokenTestSecret, revoked: revoked}
	admin := withIdentity(withRoleInfo(context.Background(), tokenAdmin), identity{Username: "Ann", Kind: identityGitHub})
	first, err := b.MintAPIToken(admin, mcptools.APITokenInput{Name: "panels", Tenants: []string{"acme/*"}})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := b.ListAPITokens(admin)
	if err != nil || len(listed) != 1 || listed[0].ID != first.ID || listed[0].Minter != "ann" || listed[0].Revoked {
		t.Fatalf("list = %+v, %v", listed, err)
	}
	var stored string
	if err := archive.db.QueryRow(`SELECT data FROM api_tokens`).Scan(&stored); err != nil || strings.Contains(stored, first.Token) {
		t.Fatalf("stored = %q, %v", stored, err)
	}
	if _, err := b.ListAPITokens(withRoleInfo(context.Background(), RoleInfo{Role: RoleMember})); err == nil {
		t.Error("a member listed the tokens")
	}

	// Ann is revoked; her token goes with her, one minted after it stays.
	tok, _ := parseToken(first.Token, apiTokenTestSecret)
	if err := revoked.RevokeSubject("ann", time.Unix(tok.IssuedAt, 0)); err != nil {
		t.Fatal(err)
	}
	if !revoked.revoked(tok) {
		t.Error("the token outlived its minter's revocation")
	}
	time.Sleep(1100 * time.Millisecond) // a whole second later, as issue times are seconds
	later, err := b.MintAPIToken(admin, mcptools.APITokenInput{Name: "later", Tenants: []string{"acme/*"}})
	if err != nil {
		t.Fatal(err)
	}
	laterTok, _ := parseToken(later.Token, apiTokenTestSecret)
	if revoked.revoked(laterTok) {
		t.Error("a token minted after the revocation was refused")
	}

	// After a restart the list and the minter link are still there.
	again, err := newRevocations(archive)
	if err != nil {
		t.Fatal(err)
	}
	if !again.revoked(tok) || again.revoked(laterTok) || len(again.listMinted()) != 2 {
		t.Errorf("after a restart: first revoked %v, later revoked %v, listed %d", again.revoked(tok), again.revoked(laterTok), len(again.listMinted()))
	}
	b2 := &mcpBackend{sessionSecret: apiTokenTestSecret, revoked: again}
	if out, err := b2.RevokeAPIToken(admin, later.ID); err != nil || !out["listed"] {
		t.Errorf("revoking a listed token = %v, %v", out, err)
	}
	if out, err := b2.RevokeAPIToken(admin, "tok-AAAAAAAAAAAAAAAAAAAAAA"); err != nil || out["listed"] {
		t.Errorf("revoking an id ego never minted = %v, %v", out, err)
	}

	// The REST route lists them too, for an admin only.
	h := adminAPITokensHandler(apiTokenTestSecret, again)
	req := httptest.NewRequest(http.MethodGet, "/api/admin/api-tokens", nil).WithContext(admin)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), first.ID) || strings.Contains(rec.Body.String(), first.Token) {
		t.Errorf("GET = %d %s", rec.Code, rec.Body.String())
	}
}

// The list says revoked when the token is: also when its label is revoked as a subject. A token that could not be
// stored is not listed.
func TestMintedAPITokenListMatchesWhatIsAccepted(t *testing.T) {
	archive, err := NewSQLiteStore(filepath.Join(t.TempDir(), "tokens.db"))
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := newRevocations(archive)
	if err != nil {
		t.Fatal(err)
	}
	b := &mcpBackend{sessionSecret: apiTokenTestSecret, revoked: revoked}
	admin := withIdentity(withRoleInfo(context.Background(), tokenAdmin), identity{Username: "ann", Kind: identityGitHub})
	minted, err := b.MintAPIToken(admin, mcptools.APITokenInput{Name: "panels", Tenants: []string{"acme/*"}})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := parseToken(minted.Token, apiTokenTestSecret)
	if err := revoked.RevokeSubject("panels", time.Unix(tok.IssuedAt, 0)); err != nil {
		t.Fatal(err)
	}
	listed := revoked.listMinted()
	if !revoked.revoked(tok) || len(listed) != 1 || !listed[0].Revoked {
		t.Errorf("revoked by its label: accepted %v, listed %+v", !revoked.revoked(tok), listed)
	}
	archive.Close()
	if _, err := b.MintAPIToken(admin, mcptools.APITokenInput{Name: "unsaved", Tenants: []string{"acme/*"}}); err == nil {
		t.Error("a token that could not be stored was handed out")
	}
	if n := len(revoked.listMinted()); n != 1 {
		t.Errorf("%d tokens listed after a failed store, want 1", n)
	}
}
