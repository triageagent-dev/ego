package api

import (
	"context"
	"net/url"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

// A sign-in as a real client library does it, from nothing but the server's address: it finds out from the 401 and
// the discovery documents, registers itself, sends the person to authorize, trades the code, calls tools and
// refreshes. Only the person's clicks are played by the test.
func TestMCPSignInWithAClientLibrary(t *testing.T) {
	s := newSignInServer(t, RoleBinding{SubjectType: "user", Subject: "bob", Role: RoleMember})
	ctx := context.Background()
	tokens := client.NewMemoryTokenStore()
	c, err := client.NewOAuthStreamableHttpClient(s.srv.URL+"/mcp", client.OAuthConfig{RedirectURI: testRedirect, TokenStore: tokens, PKCEEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	hello := func() error {
		if err := c.Start(ctx); err != nil {
			return err
		}
		var req mcp.InitializeRequest
		req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		req.Params.ClientInfo = mcp.Implementation{Name: "interop", Version: "1"}
		_, err := c.Initialize(ctx, req)
		return err
	}
	err = hello()
	if !client.IsOAuthAuthorizationRequiredError(err) {
		t.Fatalf("before sign-in: %v", err)
	}
	oauth := client.GetOAuthHandler(err)
	if err := oauth.RegisterClient(ctx, "A client library"); err != nil {
		t.Fatalf("registering: %v", err)
	}
	verifier, err := client.GenerateCodeVerifier()
	if err != nil {
		t.Fatal(err)
	}
	state, err := client.GenerateState()
	if err != nil {
		t.Fatal(err)
	}
	authorize, err := oauth.GetAuthorizationURL(ctx, state, client.GenerateCodeChallenge(verifier))
	if err != nil {
		t.Fatalf("authorization URL: %v", err)
	}
	u, err := url.Parse(authorize)
	if err != nil || u.Path != "/authorize" {
		t.Fatalf("authorization URL = %q, %v", authorize, err)
	}
	cookie := s.session("bob")
	page := s.do("GET", "/authorize?"+u.RawQuery, "", map[string]string{"Cookie": cookie})
	if page.status != 200 {
		t.Fatalf("consent page = %d %s (asked %s)", page.status, page.body, u.RawQuery)
	}
	form := consentForm(page.body)
	form.Set("decision", "allow")
	back, err := url.Parse(s.answer(cookie, form, s.srv.URL).header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if err := oauth.ProcessAuthorizationResponse(ctx, back.Query().Get("code"), back.Query().Get("state"), verifier); err != nil {
		t.Fatalf("trading the code: %v", err)
	}
	if err := hello(); err != nil {
		t.Fatalf("after sign-in: %v", err)
	}
	listed, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil || len(listed.Tools) == 0 {
		t.Fatalf("tools = %v, %v", listed, err)
	}
	first, err := tokens.GetToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := oauth.RefreshToken(ctx, first.RefreshToken)
	if err != nil || second.AccessToken == first.AccessToken {
		t.Fatalf("refresh = %v", err)
	}
	if _, err := c.ListTools(ctx, mcp.ListToolsRequest{}); err != nil {
		t.Fatalf("after the refresh: %v", err)
	}
}
