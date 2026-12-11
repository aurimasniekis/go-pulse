package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/oauth"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/tokens"
	"github.com/aurimasniekis/go-pulse/internal/users"
)

// Entries lists the stub's states (list_states).
func (s *stubStates) Entries() []states.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]states.Entry, 0, len(s.m))
	for _, en := range s.m {
		out = append(out, en)
	}
	return out
}

const testConsent = "https://admin.events.example.test/connect"

// mcpServers enables MCP (and OAuth when withOAuth) and builds fresh admin and public listeners over the harness's
// Deps (the harness's own servers were built before the fields were set).
func (h *harness) mcpServers(t *testing.T, withOAuth bool) (admin, public *httptest.Server) {
	t.Helper()
	h.deps.MCP = true
	h.deps.States = &stubStates{m: map[string]states.Entry{
		"car.driving": {Name: "car.driving", Active: true, Value: json.RawMessage("true"), Enabled: true, Visibility: states.Protected},
		"home.door":   {Name: "home.door", Active: false, Value: json.RawMessage(`"closed"`), Enabled: true, Visibility: states.Protected},
	}}
	if withOAuth {
		h.deps.OAuth = oauth.New(h.db, oauth.Options{Issuer: h.deps.PublicURL, ResourcePath: MCPPath, ConsentURL: testConsent, Registration: true})
	}
	admin, public = httptest.NewServer(NewAdmin(h.deps)), httptest.NewServer(NewPublic(h.deps))
	t.Cleanup(admin.Close)
	t.Cleanup(public.Close)
	return admin, public
}

type rpcResult struct {
	status int
	header http.Header
	body   map[string]any
	raw    string
}

func mcpRPC(t *testing.T, base, token, method string, params any) rpcResult {
	t.Helper()
	return mcpRPCFrom(t, base, token, "198.51.100.20", method, params)
}

// mcpRPCFrom sends from a chosen client address (the public listener limits each address on its own).
func mcpRPCFrom(t *testing.T, base, token, ip, method string, params any) rpcResult {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	hdr := map[string]string{"Accept": "application/json, text/event-stream", "Content-Type": "application/json", "X-Test-IP": ip}
	if token != "" {
		hdr["Authorization"] = "Bearer " + token
	}
	resp, body := do(t, http.MethodPost, base+MCPPath, string(b), hdr)
	r := rpcResult{status: resp.StatusCode, header: resp.Header, raw: body}
	_ = json.Unmarshal([]byte(body), &r.body)
	return r
}

// callTool calls a tool and returns its structured result, or its error text when the result is a tool error.
func callTool(t *testing.T, base, token, name string, args map[string]any) (map[string]any, string) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	r := mcpRPC(t, base, token, "tools/call", map[string]any{"name": name, "arguments": args})
	if r.status != http.StatusOK {
		t.Fatalf("tools/call %s: %d %s", name, r.status, r.raw)
	}
	res, _ := r.body["result"].(map[string]any)
	if res == nil {
		t.Fatalf("tools/call %s: %s", name, r.raw)
	}
	if isErr, _ := res["isError"].(bool); isErr {
		c, _ := res["content"].([]any)
		if len(c) > 0 {
			m, _ := c[0].(map[string]any)
			s, _ := m["text"].(string)
			return nil, s
		}
		return nil, "error"
	}
	sc, _ := res["structuredContent"].(map[string]any)
	return sc, ""
}

func mcpAudit(t *testing.T, h *harness, actor, tool, result string) int {
	t.Helper()
	var n int
	if err := h.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action = 'mcp.call' AND actor = ? AND target = ? AND result = ?", actor, tool, result).
		Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMCPOffByDefault(t *testing.T) {
	h := newHarness(t)
	if r := mcpRPC(t, h.public.URL, "", "tools/list", nil); r.status != http.StatusNotFound {
		t.Fatalf("MCP served while off: %d", r.status)
	}
	resp, _ := do(t, http.MethodGet, h.public.URL+oauth.PathServerMetadata, "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("OAuth metadata served while off: %d", resp.StatusCode)
	}
}

// TestMCPWithHTTPToken: bearer HTTP tokens, the same grant checks as the token API, and an audit record per call.
func TestMCPWithHTTPToken(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	h.publish(t, 3)
	tok, secret, err := h.deps.Tokens.Create(context.Background(), tokens.CreateInput{Name: "assistant", Grants: []natsauth.Grant{
		{Action: natsauth.ActSubscribe, Subject: "evt.test.>"}, {Action: natsauth.ActState, Subject: "car.*"}}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	// Without a token: 401 naming the realm only (OAuth is off), no ban feed.
	before := authFailures.Load()
	r := mcpRPC(t, pub.URL, "", "tools/list", nil)
	if r.status != http.StatusUnauthorized || r.header.Get("WWW-Authenticate") != `Bearer realm="pulse"` || authFailures.Load() != before {
		t.Fatalf("no token: %d %q", r.status, r.header.Get("WWW-Authenticate"))
	}
	// An invalid token, a personal access token and a revoked token: 401 and a ban feed.
	for _, bad := range []string{"pulse_abcdefgh_wrong", users.PATPrefix + "abcdefgh_wrong", oauth.AccessPrefix + strings.Repeat("a", 43)} {
		r = mcpRPC(t, pub.URL, bad, "tools/list", nil)
		if r.status != http.StatusUnauthorized || !strings.Contains(r.header.Get("WWW-Authenticate"), `error="invalid_token"`) {
			t.Fatalf("%s: %d %v", bad, r.status, r.header)
		}
	}
	if authFailures.Load() != before+3 {
		t.Fatalf("invalid MCP tokens must feed the ban detector: %d", authFailures.Load()-before)
	}
	r = mcpRPC(t, pub.URL, secret, "tools/list", nil)
	if r.status != http.StatusOK {
		t.Fatalf("tools/list: %d %s", r.status, r.raw)
	}
	var names []string
	for _, x := range r.body["result"].(map[string]any)["tools"].([]any) {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	if len(names) != 12 || names[len(names)-1] != "whoami" {
		t.Fatalf("tools: %v", names)
	}
	who, _ := callTool(t, pub.URL, secret, "whoami", nil)
	if who["via"] != "token" || who["name"] != "assistant" {
		t.Fatalf("whoami: %v", who)
	}
	// Events: granted subject, and the same 403 as the token API outside the grants.
	page, msg := callTool(t, pub.URL, secret, "read_events", map[string]any{"subject": "evt.test.>", "limit": 2})
	if msg != "" || len(page["events"].([]any)) != 2 || page["next"] == "" {
		t.Fatalf("read_events: %v %s", page, msg)
	}
	if _, msg = callTool(t, pub.URL, secret, "read_events", map[string]any{"subject": "evt.>"}); !strings.Contains(msg, "no subscribe grant for evt.>") {
		t.Fatalf("read_events beyond the grants: %q", msg)
	}
	resp, _ := do(t, http.MethodGet, pub.URL+PublicPrefix+"/events?subject=evt.>", "", map[string]string{"Authorization": "Bearer " + secret})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("token API disagrees: %d", resp.StatusCode)
	}
	// States: within the grants, and the same not-found outside them.
	st, msg := callTool(t, pub.URL, secret, "read_state", map[string]any{"name": "car.driving"})
	if msg != "" || st["name"] != "car.driving" || st["value"] != true {
		t.Fatalf("read_state: %v %s", st, msg)
	}
	if _, msg = callTool(t, pub.URL, secret, "read_state", map[string]any{"name": "home.door"}); msg != "state not found" {
		t.Fatalf("read_state beyond the grants: %q", msg)
	}
	list, _ := callTool(t, pub.URL, secret, "list_states", nil)
	if b, _ := json.Marshal(list["states"]); !strings.Contains(string(b), "car.driving") || strings.Contains(string(b), "home.door") {
		t.Fatalf("list_states: %s", b)
	}
	actor := "token:" + tok.Name
	if mcpAudit(t, h, actor, "read_events", audit.OK) != 1 || mcpAudit(t, h, actor, "read_events", audit.Denied) != 1 ||
		mcpAudit(t, h, actor, "read_state", audit.OK) != 1 || mcpAudit(t, h, actor, "read_state", audit.Error) != 1 ||
		mcpAudit(t, h, actor, "whoami", audit.OK) != 1 || mcpAudit(t, h, actor, "list_states", audit.OK) != 1 {
		t.Fatal("every tool call must be audited with its outcome")
	}
	var details string
	_ = h.db.R().QueryRow("SELECT details FROM audit WHERE action = 'mcp.call' AND result = 'denied'").Scan(&details)
	var dm map[string]any
	_ = json.Unmarshal([]byte(details), &dm)
	if dm["target"] != "evt.>" || dm["via"] != "token" || dm["token_id"] != tok.ID || strings.Contains(details, secret) {
		t.Fatalf("audit details: %s", details)
	}
	// A revoked token stops at once.
	if err := h.deps.Tokens.Revoke(context.Background(), tok.ID, audit.System); err != nil {
		t.Fatal(err)
	}
	if r = mcpRPC(t, pub.URL, secret, "tools/list", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("revoked token: %d", r.status)
	}
}

func TestMCPRateLimit(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	_, secret, err := h.deps.Tokens.Create(context.Background(), tokens.CreateInput{Name: "busy"}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	limited := false
	for i := range mcpCallBurst + 5 {
		// Each call from another address: the limit is per identity, not per address.
		r := mcpRPCFrom(t, pub.URL, secret, fmt.Sprintf("198.51.100.%d", i+1), "tools/call", map[string]any{"name": "whoami", "arguments": map[string]any{}})
		if strings.Contains(r.raw, "too many tool calls") {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("tool calls are not rate limited per identity")
	}
	if mcpAudit(t, h, "token:busy", "whoami", audit.Denied) == 0 {
		t.Fatal("a rate-limited call must be audited")
	}
}

func pkce() (verifier, challenge string) {
	verifier = "test-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"
	s := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(s[:])
}

// TestMCPOAuthFlow is the remote app flow end to end: discovery, registration, authorization with PKCE, the operator's
// consent in the dashboard, tokens, tool calls within the approved grants, refresh, and revocation from both sides.
func TestMCPOAuthFlow(t *testing.T) {
	h := newHarness(t)
	adm, pub := h.mcpServers(t, true)
	h.publish(t, 2)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. Discovery from the 401.
	r := mcpRPC(t, pub.URL, "", "tools/list", nil)
	meta := h.deps.PublicURL + "/.well-known/oauth-protected-resource" + MCPPath
	if r.status != http.StatusUnauthorized || !strings.Contains(r.header.Get("WWW-Authenticate"), `resource_metadata="`+meta+`"`) {
		t.Fatalf("401 challenge: %v", r.header)
	}
	resp, body := do(t, http.MethodGet, pub.URL+"/.well-known/oauth-protected-resource"+MCPPath, "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"resource":"`+h.deps.PublicURL+MCPPath+`"`) {
		t.Fatalf("resource metadata: %d %s", resp.StatusCode, body)
	}
	resp, body = do(t, http.MethodGet, pub.URL+oauth.PathServerMetadata, "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"registration_endpoint":"`+h.deps.PublicURL+oauth.PathRegister+`"`) {
		t.Fatalf("server metadata: %d %s", resp.StatusCode, body)
	}

	// 2. Registration.
	const redirect = "https://app.example.net/oauth/callback"
	resp, body = do(t, http.MethodPost, pub.URL+oauth.PathRegister, `{"client_name":"Example assistant","redirect_uris":["`+redirect+`"]}`, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %s", resp.StatusCode, body)
	}
	var reg oauth.Registration
	_ = json.Unmarshal([]byte(body), &reg)

	// 3. Authorization: the browser lands on the dashboard's consent page.
	verifier, challenge := pkce()
	q := url.Values{"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {redirect}, "scope": {"events:read states:read"},
		"state": {"xyz"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {h.deps.PublicURL + MCPPath}}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, pub.URL+oauth.PathAuthorize+"?"+q.Encode(), nil)
	aresp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	aresp.Body.Close()
	loc, _ := url.Parse(aresp.Header.Get("Location"))
	handle := loc.Query().Get("req")
	if aresp.StatusCode != http.StatusFound || !strings.HasPrefix(loc.String(), testConsent+"?req=") || handle == "" {
		t.Fatalf("authorize: %d %s", aresp.StatusCode, loc)
	}
	// A redirect URI that is not registered is refused on Pulse's own page, never redirected.
	q2 := url.Values{}
	for k, v := range q {
		q2[k] = v
	}
	q2.Set("redirect_uri", "https://evil.example.org/cb")
	req, _ = http.NewRequestWithContext(context.Background(), http.MethodGet, pub.URL+oauth.PathAuthorize+"?"+q2.Encode(), nil)
	if bresp, err := noRedirect.Do(req); err != nil || bresp.StatusCode != http.StatusBadRequest || bresp.Header.Get("Location") != "" {
		t.Fatalf("unregistered redirect: %v %v", bresp, err)
	} else {
		bresp.Body.Close()
	}

	// 4. Consent in the dashboard (session, CSRF and same-origin checked by the admin API).
	base := adm.URL + AdminPrefix
	resp, body = do(t, http.MethodGet, base+"/mcp/requests?req="+url.QueryEscape(handle), "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"client_name":"Example assistant"`) || !strings.Contains(body, `"can_approve":true`) ||
		!strings.Contains(body, `"redirect_host":"app.example.net"`) {
		t.Fatalf("consent request: %d %s", resp.StatusCode, body)
	}
	approve := `{"req":"` + handle + `","grants":[{"action":"subscribe","subject":"evt.test.>"},{"action":"state","subject":"car.*"}]}`
	// Without the CSRF token, and as a viewer, approval is refused.
	resp, _ = do(t, http.MethodPost, base+"/mcp/requests/approve", approve, map[string]string{CSRFHeader: "wrong"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("approve without CSRF: %d", resp.StatusCode)
	}
	viewer := h.signInAs(t, "viewer@example.com", users.RoleViewer)
	viewer.base = base
	if st, b := viewer.do(http.MethodGet, "/mcp/requests?req="+url.QueryEscape(handle), ""); st != http.StatusOK || !strings.Contains(b, `"can_approve":false`) {
		t.Fatalf("viewer sees the request: %d %s", st, b)
	}
	if st, _ := viewer.do(http.MethodPost, "/mcp/requests/approve", approve); st != http.StatusForbidden {
		t.Fatalf("viewer approves: %d", st)
	}
	if st, _ := viewer.do(http.MethodGet, "/mcp/requests?req=not-a-real-handle-but-long-enough", ""); st != http.StatusNotFound {
		t.Fatalf("unknown request: %d", st)
	}
	// Beyond the request's scopes: refused.
	resp, body = do(t, http.MethodPost, base+"/mcp/requests/approve", `{"req":"`+handle+`","grants":[{"action":"publish","subject":"evt.test.x.y"}]}`, nil)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("publish grant: %d %s", resp.StatusCode, body)
	}
	resp, body = do(t, http.MethodPost, base+"/mcp/requests/approve", approve, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("approve: %d %s", resp.StatusCode, body)
	}
	var dec MCPDecision
	_ = json.Unmarshal([]byte(body), &dec)
	cb, _ := url.Parse(dec.RedirectTo)
	code := cb.Query().Get("code")
	if !strings.HasPrefix(dec.RedirectTo, redirect+"?") || cb.Query().Get("state") != "xyz" || code == "" {
		t.Fatalf("decision: %s", dec.RedirectTo)
	}

	// 5. Tokens.
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "client_id": {reg.ClientID}, "code_verifier": {verifier}}
	tresp, body := do(t, http.MethodPost, pub.URL+oauth.PathToken, form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if tresp.StatusCode != http.StatusOK || tresp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("token: %d %s", tresp.StatusCode, body)
	}
	var tok oauth.TokenResponse
	_ = json.Unmarshal([]byte(body), &tok)

	// 6. Tool calls within the approved grants, audited as the app's connection.
	who, _ := callTool(t, pub.URL, tok.AccessToken, "whoami", nil)
	if who["via"] != "oauth" || who["name"] != "Example assistant" || who["scope"] != "events:read states:read" {
		t.Fatalf("whoami: %v", who)
	}
	if _, msg := callTool(t, pub.URL, tok.AccessToken, "read_events", map[string]any{"subject": "evt.test.>"}); msg != "" {
		t.Fatalf("read_events: %s", msg)
	}
	if _, msg := callTool(t, pub.URL, tok.AccessToken, "read_events", map[string]any{"subject": "evt.other.>"}); !strings.Contains(msg, "no subscribe grant") {
		t.Fatalf("read_events beyond the grants: %q", msg)
	}
	if _, msg := callTool(t, pub.URL, tok.AccessToken, "read_state", map[string]any{"name": "home.door"}); msg != "state not found" {
		t.Fatalf("read_state beyond the grants: %q", msg)
	}
	var grantID string
	_ = h.db.R().QueryRow("SELECT id FROM oauth_grants").Scan(&grantID)
	if mcpAudit(t, h, "app:"+grantID, "read_events", audit.OK) != 1 || mcpAudit(t, h, "app:"+grantID, "read_events", audit.Denied) != 1 {
		t.Fatal("OAuth tool calls are not audited")
	}
	// The access token is bound to the MCP endpoint: the token API refuses it.
	resp, _ = do(t, http.MethodGet, pub.URL+PublicPrefix+"/events?subject=evt.test.>", "", map[string]string{"Authorization": "Bearer " + tok.AccessToken})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("OAuth token on the token API: %d", resp.StatusCode)
	}

	// 7. The dashboard lists the app with its connection.
	resp, body = do(t, http.MethodGet, base+"/mcp/apps", "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"oauth_enabled":true`) || !strings.Contains(body, grantID) ||
		!strings.Contains(body, `"mcp_url":"`+h.deps.PublicURL+MCPPath+`"`) {
		t.Fatalf("apps: %d %s", resp.StatusCode, body)
	}

	// 8. Refresh rotates; revoke from the app ends the connection.
	refresh := func(rt string) (int, oauth.TokenResponse) {
		f := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {reg.ClientID}}
		resp, body := do(t, http.MethodPost, pub.URL+oauth.PathToken, f.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
		var out oauth.TokenResponse
		_ = json.Unmarshal([]byte(body), &out)
		return resp.StatusCode, out
	}
	st, tok2 := refresh(tok.RefreshToken)
	if st != http.StatusOK || tok2.AccessToken == tok.AccessToken {
		t.Fatalf("refresh: %d", st)
	}
	// The previous access token survives the refresh for a short grace period (calls in flight must not fail) ...
	if r := mcpRPC(t, pub.URL, tok.AccessToken, "tools/list", nil); r.status != http.StatusOK {
		t.Fatalf("old access token inside the grace period: %d", r.status)
	}
	// ... and when it has ended, the token is known and expired: 401 invalid_token without feeding the ban detector, which
	// is for values that are no credential at all.
	if err := h.db.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), "UPDATE oauth_tokens SET expires_at = 1 WHERE kind = 'access'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	failsBefore := authFailures.Load()
	if r := mcpRPC(t, pub.URL, tok.AccessToken, "tools/list", nil); r.status != http.StatusUnauthorized || !strings.Contains(r.header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("expired access token: %d %v", r.status, r.header)
	}
	if r := mcpRPC(t, pub.URL, tok2.AccessToken, "tools/list", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("expired new access token: %d", r.status)
	}
	if authFailures.Load() != failsBefore {
		t.Fatal("routine expiry of known OAuth tokens fed the ban detector")
	}
	if r := mcpRPC(t, pub.URL, oauth.AccessPrefix+strings.Repeat("b", 43), "tools/list", nil); r.status != http.StatusUnauthorized || authFailures.Load() != failsBefore+1 {
		t.Fatalf("an unknown token must still feed the ban detector: %d %d", r.status, authFailures.Load()-failsBefore)
	}
	resp, _ = do(t, http.MethodPost, pub.URL+oauth.PathRevoke, url.Values{"token": {tok2.RefreshToken}}.Encode(),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	if r := mcpRPC(t, pub.URL, tok2.AccessToken, "tools/list", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("access token after revoke: %d", r.status)
	}
	// A revoked token is known: it is refused and never feeds the ban detector (the purge is covered in the oauth package,
	// on a clock; the expiry forced above is far in the past and is purged at once).
	failsBefore = authFailures.Load()
	for _, a := range []string{tok.AccessToken, tok2.AccessToken} {
		if r := mcpRPC(t, pub.URL, a, "tools/list", nil); r.status != http.StatusUnauthorized {
			t.Fatalf("revoked access token: %d", r.status)
		}
	}
	if authFailures.Load() != failsBefore {
		t.Fatal("revoked OAuth tokens fed the ban detector")
	}

	// 9. Dashboard revocation of a second connection, and deleting the app.
	tok3 := h.oauthConnect(t, pub.URL, base, reg.ClientID, redirect)
	_ = h.db.R().QueryRow("SELECT id FROM oauth_grants WHERE revoked_at IS NULL").Scan(&grantID)
	resp, body = do(t, http.MethodPost, base+"/mcp/connections/"+grantID+"/revoke", "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("dashboard revoke: %d %s", resp.StatusCode, body)
	}
	if r := mcpRPC(t, pub.URL, tok3, "tools/list", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("after dashboard revoke: %d", r.status)
	}
	if err := h.deps.OAuth.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	failsBefore = authFailures.Load()
	if r := mcpRPC(t, pub.URL, tok3, "tools/list", nil); r.status != http.StatusUnauthorized || authFailures.Load() != failsBefore {
		t.Fatalf("disconnected token after purge: %d, ban feed %d", r.status, authFailures.Load()-failsBefore)
	}
	tok4 := h.oauthConnect(t, pub.URL, base, reg.ClientID, redirect)
	resp, _ = do(t, http.MethodDelete, base+"/mcp/apps/"+reg.ClientID, "", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete app: %d", resp.StatusCode)
	}
	if r := mcpRPC(t, pub.URL, tok4, "tools/list", nil); r.status != http.StatusUnauthorized {
		t.Fatalf("after deleting the app: %d", r.status)
	}
	for _, a := range []string{"oauth.register", "oauth.approve", "oauth.connect", "oauth.revoke", "oauth.client.delete"} {
		var n int
		_ = h.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action = ?", a).Scan(&n)
		if n == 0 {
			t.Errorf("%s not audited", a)
		}
	}
}

// oauthConnect runs authorize, approve and the code exchange for a registered client and returns the access token.
func (h *harness) oauthConnect(t *testing.T, pub, adminBase, clientID, redirect string) string {
	t.Helper()
	return h.oauthConnectWith(t, pub, adminBase, clientID, redirect, "", `[{"action":"state","subject":"car.driving"}]`)
}

// oauthAuthorize starts an authorization request and returns its handle and the PKCE verifier.
func oauthAuthorize(t *testing.T, pub, clientID, redirect, scope string) (handle, verifier string) {
	t.Helper()
	verifier, challenge := pkce()
	q := url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	if scope != "" {
		q.Set("scope", scope)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, pub+oauth.PathAuthorize+"?"+q.Encode(), nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	return loc.Query().Get("req"), verifier
}

// oauthPending starts an authorization request for the scopes of events:read and returns its handle.
func oauthPending(t *testing.T, pub, clientID, redirect string) string {
	t.Helper()
	h, _ := oauthAuthorize(t, pub, clientID, redirect, "events:read")
	return h
}

// oauthConnectWith runs authorize (asking for scope), approve (with the grants JSON) and the code exchange.
func (h *harness) oauthConnectWith(t *testing.T, pub, adminBase, clientID, redirect, scope, grants string) string {
	t.Helper()
	return h.oauthConnectWithTools(t, pub, adminBase, clientID, redirect, scope, grants, "")
}

// oauthConnectWithTools is oauthConnectWith with a tool allowlist (JSON) on the approval; "" sends none.
func (h *harness) oauthConnectWithTools(t *testing.T, pub, adminBase, clientID, redirect, scope, grants, tools string) string {
	t.Helper()
	handle, verifier := oauthAuthorize(t, pub, clientID, redirect, scope)
	extra := ""
	if tools != "" {
		extra = `,"tools":` + tools
	}
	r, body := do(t, http.MethodPost, adminBase+"/mcp/requests/approve", `{"req":"`+handle+`","grants":`+grants+extra+`}`, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("approve: %d %s", r.StatusCode, body)
	}
	var dec MCPDecision
	_ = json.Unmarshal([]byte(body), &dec)
	cb, _ := url.Parse(dec.RedirectTo)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {cb.Query().Get("code")}, "redirect_uri": {redirect}, "client_id": {clientID}, "code_verifier": {verifier}}
	r, body = do(t, http.MethodPost, pub+oauth.PathToken, form.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("token: %d %s", r.StatusCode, body)
	}
	var tok oauth.TokenResponse
	_ = json.Unmarshal([]byte(body), &tok)
	return tok.AccessToken
}

// TestMCPDeny: the operator denies; the app is told so and gets nothing.
func TestMCPDeny(t *testing.T) {
	h := newHarness(t)
	adm, pub := h.mcpServers(t, true)
	resp, body := do(t, http.MethodPost, pub.URL+oauth.PathRegister, `{"redirect_uris":["http://127.0.0.1:33418/callback"]}`, nil)
	var reg oauth.Registration
	if err := json.Unmarshal([]byte(body), &reg); err != nil || resp.StatusCode != http.StatusCreated || reg.ClientName != "Unnamed app" {
		t.Fatalf("register: %d %s", resp.StatusCode, body)
	}
	_, challenge := pkce()
	q := url.Values{"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {"http://127.0.0.1:33418/callback"}, "state": {"s"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 10 * time.Second}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, pub.URL+oauth.PathAuthorize+"?"+q.Encode(), nil)
	aresp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	aresp.Body.Close()
	loc, _ := url.Parse(aresp.Header.Get("Location"))
	base := adm.URL + AdminPrefix
	if _, b := do(t, http.MethodGet, base+"/mcp/requests?req="+url.QueryEscape(loc.Query().Get("req")), "", nil); !strings.Contains(b, "this computer (127.0.0.1:33418)") {
		t.Fatalf("loopback redirect host: %s", b)
	}
	resp, body = do(t, http.MethodPost, base+"/mcp/requests/deny", `{"req":"`+loc.Query().Get("req")+`"}`, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "error=access_denied") {
		t.Fatalf("deny: %d %s", resp.StatusCode, body)
	}
	if auditCount(t, h, "oauth.deny", reg.ClientID) != 1 {
		t.Fatal("deny not audited")
	}
}
