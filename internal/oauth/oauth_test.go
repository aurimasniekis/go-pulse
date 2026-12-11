package oauth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

const (
	issuer   = "https://events.example.com"
	mcpPath  = "/api/v1/mcp"
	consent  = "https://admin.events.example.com/connect"
	redirect = "https://app.example.net/callback"
	verifier = "a-very-long-code-verifier-of-the-app-0123456789-abcdefghij"
	userID   = "u1"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type fx struct {
	t   *testing.T
	db  *store.DB
	s   *Server
	clk *clock
	ip  int
}

func newFx(t *testing.T) *fx {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "pulse.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	f := &fx{t: t, db: db, clk: &clock{t: time.Now().UTC()}}
	f.exec(`INSERT INTO users(id, email, display_name, enabled, provisioned_via, created_at, created_by, updated_at) VALUES (?, 'op@example.com', 'Op', 1, 'admin', 0, 'test', 0)`, userID)
	f.exec(`INSERT INTO user_roles(user_id, role, source) VALUES (?, 'operator', 'manual')`, userID)
	f.s = New(db, Options{Issuer: issuer, ResourcePath: mcpPath, ConsentURL: consent, Registration: true, Now: f.clk.now})
	return f
}

func (f *fx) exec(q string, args ...any) {
	f.t.Helper()
	if err := f.db.Write(context.Background(), func(tx *sql.Tx) error { _, err := tx.ExecContext(context.Background(), q, args...); return err }); err != nil {
		f.t.Fatal(err)
	}
}

// addr returns a fresh caller address, so tests do not share rate limit buckets unless they mean to.
func (f *fx) addr() string { f.ip++; return fmt.Sprintf("192.0.2.%d", f.ip) }

func challenge(v string) string {
	s := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(s[:])
}

func (f *fx) register() string {
	f.t.Helper()
	r, e := f.s.Register(context.Background(), f.addr(), Registration{ClientName: "Test app", RedirectURIs: []string{redirect}})
	if e != nil {
		f.t.Fatal(e)
	}
	return r.ClientID
}

func (f *fx) authorize(clientID, scope string) string {
	f.t.Helper()
	to, e := f.s.Authorize(context.Background(), f.addr(), AuthorizeParams{ResponseType: "code", ClientID: clientID, RedirectURI: redirect,
		Scope: scope, State: "st-1", CodeChallenge: challenge(verifier), CodeChallengeMethod: "S256", Resource: issuer + mcpPath})
	if e != nil {
		f.t.Fatal(e)
	}
	u, _ := url.Parse(to)
	if !strings.HasPrefix(to, consent+"?req=") {
		f.t.Fatalf("consent URL %s", to)
	}
	return u.Query().Get("req")
}

var testGrants = []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.home.>"}, {Action: natsauth.ActState, Subject: "car.*"}}

func (f *fx) approve(handle string, grants []natsauth.Grant) string {
	f.t.Helper()
	to, err := f.s.Approve(context.Background(), handle, userID, audit.Actor{Name: "user:op@example.com"}, grants, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	u, _ := url.Parse(to)
	q := u.Query()
	if q.Get("state") != "st-1" || q.Get("iss") != issuer || q.Get("code") == "" || !strings.HasPrefix(to, redirect+"?") {
		f.t.Fatalf("redirect %s", to)
	}
	return q.Get("code")
}

func (f *fx) exchange(clientID, code, v string) (*TokenResponse, *Error) {
	return f.s.Token(context.Background(), f.addr(), TokenParams{GrantType: "authorization_code", Code: code, RedirectURI: redirect, ClientID: clientID, CodeVerifier: v})
}

func (f *fx) connect() (string, *TokenResponse) {
	f.t.Helper()
	c := f.register()
	tok, e := f.exchange(c, f.approve(f.authorize(c, "events:read states:read"), testGrants), verifier)
	if e != nil {
		f.t.Fatal(e)
	}
	return c, tok
}

func (f *fx) refresh(clientID, rt, scope string) (*TokenResponse, *Error) {
	return f.s.Token(context.Background(), f.addr(), TokenParams{GrantType: "refresh_token", RefreshToken: rt, ClientID: clientID, Scope: scope})
}

func (f *fx) valid(access string) bool {
	_, err := f.s.Authenticate(context.Background(), access, "192.0.2.200")
	return err == nil
}

func wantErr(t *testing.T, e *Error, code string) {
	t.Helper()
	if e == nil || e.Code != code {
		t.Fatalf("want %s, got %v", code, e)
	}
}

func (f *fx) auditCount(action string) int {
	var n int
	_ = f.db.R().QueryRow(`SELECT count(*) FROM audit WHERE action = ?`, action).Scan(&n)
	return n
}

func TestMetadata(t *testing.T) {
	f := newFx(t)
	mux := http.NewServeMux()
	f.s.Mount(mux, func(*http.Request) string { return "192.0.2.1" })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get := func(p string) map[string]any {
		resp, err := http.Get(srv.URL + p) //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || resp.Header.Get("Access-Control-Allow-Origin") != "*" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %v", p, resp.StatusCode, resp.Header)
		}
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return m
	}
	for _, p := range []string{PathResourceMetadata + mcpPath, PathResourceMetadata} {
		m := get(p)
		if m["resource"] != issuer+mcpPath || fmt.Sprint(m["authorization_servers"]) != "["+issuer+"]" || fmt.Sprint(m["scopes_supported"]) != "[events:read states:read events:publish]" {
			t.Fatalf("resource metadata %v", m)
		}
	}
	m := get(PathServerMetadata)
	for k, v := range map[string]string{"issuer": issuer, "authorization_endpoint": issuer + PathAuthorize, "token_endpoint": issuer + PathToken,
		"revocation_endpoint": issuer + PathRevoke, "registration_endpoint": issuer + PathRegister, "code_challenge_methods_supported": "[S256]",
		"token_endpoint_auth_methods_supported": "[none]", "grant_types_supported": "[authorization_code refresh_token]", "response_types_supported": "[code]"} {
		if fmt.Sprint(m[k]) != v {
			t.Errorf("%s = %v, want %s", k, m[k], v)
		}
	}
	f.s.o.Registration = false
	if _, ok := f.s.ServerMetadata()["registration_endpoint"]; ok {
		t.Fatal("registration_endpoint advertised with registration off")
	}
}

func TestRegisterValidation(t *testing.T) {
	f := newFx(t)
	for name, r := range map[string]Registration{
		"no redirect":        {},
		"http not loopback":  {RedirectURIs: []string{"http://app.example.net/cb"}},
		"custom scheme":      {RedirectURIs: []string{"myapp://cb"}},
		"javascript":         {RedirectURIs: []string{"javascript:alert(1)"}},
		"fragment":           {RedirectURIs: []string{"https://app.example.net/cb#x"}},
		"credentials":        {RedirectURIs: []string{"https://u:p@app.example.net/cb"}},
		"non-ascii":          {RedirectURIs: []string{"https://exämple.net/cb"}},
		"relative":           {RedirectURIs: []string{"/cb"}},
		"confidential":       {RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "client_secret_basic"},
		"client credentials": {RedirectURIs: []string{redirect}, GrantTypes: []string{"client_credentials"}},
		"implicit":           {RedirectURIs: []string{redirect}, ResponseTypes: []string{"token"}},
		"too many redirects": {RedirectURIs: []string{redirect, redirect + "2", redirect + "3", redirect + "4", redirect + "5", redirect + "6"}},
	} {
		if _, e := f.s.Register(context.Background(), f.addr(), r); e == nil || e.Status != 400 {
			t.Errorf("%s: want 400, got %v", name, e)
		}
	}
	r, e := f.s.Register(context.Background(), f.addr(), Registration{ClientName: "  Evil\u202eppa  ", ClientURI: "javascript:x",
		RedirectURIs: []string{redirect, "http://127.0.0.1:33418/callback", "http://localhost/cb"}})
	if e != nil || r.ClientName != "Evilppa" || r.ClientURI != "" || r.TokenEndpointAuthMethod != "none" || r.ClientID == "" {
		t.Fatalf("%+v %v", r, e)
	}
	if f.auditCount("oauth.register") != 1 {
		t.Fatal("registration not audited")
	}
}

func TestRegisterLimits(t *testing.T) {
	f := newFx(t)
	for i := range 10 {
		if _, e := f.s.Register(context.Background(), "198.51.100.7", Registration{RedirectURIs: []string{redirect}}); e != nil {
			t.Fatalf("registration %d: %v", i, e)
		}
	}
	_, e := f.s.Register(context.Background(), "198.51.100.7", Registration{RedirectURIs: []string{redirect}})
	if e == nil || e.Status != http.StatusTooManyRequests {
		t.Fatalf("11th registration from one address: %v", e)
	}
	// The cap on unconnected clients: old ones make room, young ones do not.
	f2 := newFx(t)
	for i := range MaxUnusedClients {
		f2.exec(`INSERT INTO oauth_clients(id, name, redirect_uris, created_at) VALUES (?, 'x', '[]', ?)`, fmt.Sprintf("c%03d", i), store.Ms(f2.clk.now()))
	}
	if _, e := f2.s.Register(context.Background(), f2.addr(), Registration{RedirectURIs: []string{redirect}}); e == nil || e.Status != http.StatusTooManyRequests {
		t.Fatalf("over the cap with young clients: %v", e)
	}
	f2.clk.add(RequestTTL + time.Second)
	if _, e := f2.s.Register(context.Background(), f2.addr(), Registration{RedirectURIs: []string{redirect}}); e != nil {
		t.Fatalf("old unconnected clients should make room: %v", e)
	}
	f2.s.o.Registration = false
	if _, e := f2.s.Register(context.Background(), f2.addr(), Registration{RedirectURIs: []string{redirect}}); e == nil || e.Status != http.StatusForbidden {
		t.Fatalf("registration off: %v", e)
	}
}

func TestAuthorizeValidation(t *testing.T) {
	f := newFx(t)
	c := f.register()
	ok := AuthorizeParams{ResponseType: "code", ClientID: c, RedirectURI: redirect, CodeChallenge: challenge(verifier), CodeChallengeMethod: "S256"}
	for name, tc := range map[string]struct {
		mut  func(*AuthorizeParams)
		code string
	}{
		"unknown client":       {func(p *AuthorizeParams) { p.ClientID = "nope" }, "invalid_client"},
		"redirect not exact":   {func(p *AuthorizeParams) { p.RedirectURI = redirect + "/" }, "invalid_request"},
		"redirect other query": {func(p *AuthorizeParams) { p.RedirectURI = redirect + "?x=1" }, "invalid_request"},
		"redirect missing":     {func(p *AuthorizeParams) { p.RedirectURI = "" }, "invalid_request"},
		"token response":       {func(p *AuthorizeParams) { p.ResponseType = "token" }, "unsupported_response_type"},
		"no PKCE":              {func(p *AuthorizeParams) { p.CodeChallenge, p.CodeChallengeMethod = "", "" }, "invalid_request"},
		"plain PKCE":           {func(p *AuthorizeParams) { p.CodeChallengeMethod = "plain" }, "invalid_request"},
		"short challenge":      {func(p *AuthorizeParams) { p.CodeChallenge = "abc" }, "invalid_request"},
		"wrong resource":       {func(p *AuthorizeParams) { p.Resource = "https://other.example.com/api/v1/mcp" }, "invalid_target"},
	} {
		p := ok
		tc.mut(&p)
		if _, e := f.s.Authorize(context.Background(), f.addr(), p); e == nil || e.Code != tc.code {
			t.Errorf("%s: want %s, got %v", name, tc.code, e)
		}
	}
	if _, e := f.s.Authorize(context.Background(), f.addr(), ok); e != nil {
		t.Fatal(e)
	}
}

func TestConsentRequest(t *testing.T) {
	f := newFx(t)
	c := f.register()
	h := f.authorize(c, "states:read unknown:scope")
	r, err := f.s.GetRequest(context.Background(), h)
	if err != nil || r.ClientName != "Test app" || r.RedirectHost != "app.example.net" || len(r.Scopes) != 1 || r.Scopes[0].Scope != ScopeStates {
		t.Fatalf("%+v %v", r, err)
	}
	// An app that names no known scope is offered the read scopes; publishing must be asked for by name.
	r, _ = f.s.GetRequest(context.Background(), f.authorize(c, ""))
	if len(r.Scopes) != 2 || r.Scopes[0].Scope != ScopeEvents || r.Scopes[1].Scope != ScopeStates {
		t.Fatalf("%+v", r.Scopes)
	}
	r, _ = f.s.GetRequest(context.Background(), f.authorize(c, "events:publish"))
	if len(r.Scopes) != 1 || r.Scopes[0].Scope != ScopePublish || r.Scopes[0].Action != natsauth.ActPublish {
		t.Fatalf("%+v", r.Scopes)
	}
	if _, err := f.s.GetRequest(context.Background(), "not-a-real-handle-but-long-enough"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	// Scope beyond the request: the operator cannot grant what the app did not ask for.
	var inv *InvalidError
	_, err = f.s.Approve(context.Background(), h, userID, audit.System, []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.>"}}, nil)
	if !errors.As(err, &inv) {
		t.Fatalf("subscribe grant on a states:read request: %v", err)
	}
	for name, g := range map[string][]natsauth.Grant{
		"none":       nil,
		"publish":    {{Action: natsauth.ActPublish, Subject: "evt.x.y.z"}},
		"bad state":  {{Action: natsauth.ActState, Subject: "Car..x"}},
		"named":      {{Action: natsauth.ActState, Subject: "car.x", Name: "d"}},
		"other strm": {{Action: natsauth.ActState, Subject: "car.x", Stream: "OTHER"}},
	} {
		if _, err := f.s.Approve(context.Background(), h, userID, audit.System, g, nil); !errors.As(err, &inv) {
			t.Errorf("%s: want invalid, got %v", name, err)
		}
	}
	// Expired requests are gone.
	f.clk.add(RequestTTL)
	if _, err := f.s.Approve(context.Background(), h, userID, audit.System, []natsauth.Grant{{Action: natsauth.ActState, Subject: "car.x"}}, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired request: %v", err)
	}
}

func TestDeny(t *testing.T) {
	f := newFx(t)
	c := f.register()
	h := f.authorize(c, "")
	to, err := f.s.Deny(context.Background(), h, userID, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(to)
	if q := u.Query(); q.Get("error") != "access_denied" || q.Get("state") != "st-1" || q.Get("iss") != issuer || q.Get("code") != "" {
		t.Fatalf("deny redirect %s", to)
	}
	if _, err := f.s.Approve(context.Background(), h, userID, audit.System, testGrants, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a decided request cannot be approved: %v", err)
	}
}

func TestFlowAndRefreshRotation(t *testing.T) {
	f := newFx(t)
	c, tok := f.connect()
	if tok.TokenType != "Bearer" || tok.ExpiresIn != int64(AccessTTL/time.Second) || tok.Scope != "events:read states:read" ||
		!strings.HasPrefix(tok.AccessToken, AccessPrefix) || !strings.HasPrefix(tok.RefreshToken, RefreshPrefix) {
		t.Fatalf("%+v", tok)
	}
	id, err := f.s.Authenticate(context.Background(), tok.AccessToken, "192.0.2.9")
	if err != nil || id.ClientID != c || id.UserID != userID || len(id.Grants) != 2 || id.ClientName != "Test app" {
		t.Fatalf("%+v %v", id, err)
	}
	// A refresh token is not an access token.
	if f.valid(tok.RefreshToken) {
		t.Fatal("refresh token accepted as an access token")
	}
	// Rotation: new tokens; the old access token keeps working for the grace period, then ends.
	tok2, e := f.refresh(c, tok.RefreshToken, "")
	if e != nil || tok2.RefreshToken == tok.RefreshToken || tok2.Scope != tok.Scope {
		t.Fatalf("%+v %v", tok2, e)
	}
	if !f.valid(tok.AccessToken) || !f.valid(tok2.AccessToken) {
		t.Fatal("the previous access token must survive a refresh for a short grace period")
	}
	f.clk.add(RefreshGrace - time.Second)
	if !f.valid(tok.AccessToken) {
		t.Fatal("grace period ended early")
	}
	f.clk.add(2 * time.Second)
	if f.valid(tok.AccessToken) || !f.valid(tok2.AccessToken) {
		t.Fatal("rotation did not end the previous access token after the grace period")
	}
	if _, err := f.s.Authenticate(context.Background(), tok.AccessToken, "192.0.2.200"); !errors.Is(err, ErrInvalidToken) || errors.Is(err, ErrUnknownToken) {
		t.Fatalf("a replaced token is known and invalid, not unknown: %v", err)
	}
	// The scope of a connection is fixed: a different one (wider or narrower) is refused, the same one is accepted.
	for _, sc := range []string{"events:read publish:events", "events:read", "events:read states:read events:publish"} {
		if _, e := f.refresh(c, tok2.RefreshToken, sc); e == nil || e.Code != "invalid_scope" {
			t.Fatalf("refresh with scope %q: %v", sc, e)
		}
	}
	// A refresh names its client.
	if _, e := f.refresh("", tok2.RefreshToken, ""); e == nil || e.Code != "invalid_request" {
		t.Fatalf("refresh without client_id: %v", e)
	}
	// Another client cannot use the refresh token.
	if _, e := f.refresh("someone-else", tok2.RefreshToken, ""); e == nil || e.Code != "invalid_grant" {
		t.Fatalf("foreign client: %v", e)
	}
	tok3, e := f.refresh(c, tok2.RefreshToken, "states:read events:read")
	if e != nil || tok3.Scope != tok.Scope {
		t.Fatalf("refresh with the held scope in another order: %+v %v", tok3, e)
	}
	// Reuse of a spent refresh token ends the connection: the newest tokens stop working too.
	if _, e := f.refresh(c, tok2.RefreshToken, ""); e == nil || e.Code != "invalid_grant" {
		t.Fatalf("reused refresh token: %v", e)
	}
	if f.valid(tok3.AccessToken) {
		t.Fatal("connection still valid after refresh token reuse")
	}
	if _, e := f.refresh(c, tok3.RefreshToken, ""); e == nil {
		t.Fatal("refresh after the connection ended")
	}
	if f.auditCount("oauth.connect") != 1 || f.auditCount("oauth.revoke") != 1 || f.auditCount("oauth.approve") != 1 {
		t.Fatal("flow not audited")
	}
}

func TestCodeSingleUseAndReplay(t *testing.T) {
	f := newFx(t)
	c := f.register()
	code := f.approve(f.authorize(c, ""), testGrants)
	tok, e := f.exchange(c, code, verifier)
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.exchange(c, code, verifier)
	wantErr(t, e, "invalid_grant")
	if f.valid(tok.AccessToken) {
		t.Fatal("a replayed code must revoke what the first exchange obtained")
	}
}

func TestPKCEAndCodeChecks(t *testing.T) {
	f := newFx(t)
	c := f.register()
	for name, tc := range map[string]func(code string) (*TokenResponse, *Error){
		"wrong verifier": func(code string) (*TokenResponse, *Error) { return f.exchange(c, code, verifier+"x") },
		"short verifier": func(code string) (*TokenResponse, *Error) { return f.exchange(c, code, "short") },
		"other client": func(code string) (*TokenResponse, *Error) {
			return f.s.Token(context.Background(), f.addr(), TokenParams{GrantType: "authorization_code", Code: code, RedirectURI: redirect, ClientID: f.register(), CodeVerifier: verifier})
		},
		"other redirect": func(code string) (*TokenResponse, *Error) {
			return f.s.Token(context.Background(), f.addr(), TokenParams{GrantType: "authorization_code", Code: code, RedirectURI: redirect + "x", ClientID: c, CodeVerifier: verifier})
		},
	} {
		code := f.approve(f.authorize(c, ""), testGrants)
		_, e := tc(code)
		if e == nil {
			t.Fatalf("%s: accepted", name)
		}
		// Any failed exchange spends the code.
		if _, e := f.exchange(c, code, verifier); e == nil {
			t.Fatalf("%s: code still usable after a failed exchange", name)
		}
	}
	// A token request for another resource is refused (RFC 8707).
	code := f.approve(f.authorize(c, ""), testGrants)
	_, e := f.s.Token(context.Background(), f.addr(), TokenParams{GrantType: "authorization_code", Code: code, RedirectURI: redirect, ClientID: c,
		CodeVerifier: verifier, Resource: "https://other.example.com/api/v1/mcp"})
	wantErr(t, e, "invalid_target")
	// Expired code.
	code = f.approve(f.authorize(c, ""), testGrants)
	f.clk.add(CodeTTL)
	_, e = f.exchange(c, code, verifier)
	wantErr(t, e, "invalid_grant")
	_, e = f.s.Token(context.Background(), f.addr(), TokenParams{GrantType: "password"})
	wantErr(t, e, "unsupported_grant_type")
}

func TestExpiry(t *testing.T) {
	f := newFx(t)
	c, tok := f.connect()
	f.clk.add(AccessTTL)
	if f.valid(tok.AccessToken) {
		t.Fatal("expired access token accepted")
	}
	tok2, e := f.refresh(c, tok.RefreshToken, "")
	if e != nil || !f.valid(tok2.AccessToken) {
		t.Fatalf("refresh after access expiry: %v", e)
	}
	f.clk.add(RefreshTTL)
	if _, e := f.refresh(c, tok2.RefreshToken, ""); e == nil {
		t.Fatal("expired refresh token accepted")
	}
	// The connection's own lifetime caps every token.
	c, tok = f.connect()
	c2 := tok
	for range 3 { // refresh within the refresh lifetime until the connection's end
		f.clk.add(RefreshTTL - time.Hour)
		if c2, e = f.refresh(c, c2.RefreshToken, ""); e != nil {
			t.Fatalf("refresh within the connection's lifetime: %v", e)
		}
	}
	f.clk.add(GrantTTL)
	if _, e := f.refresh(c, c2.RefreshToken, ""); e == nil {
		t.Fatal("refresh after the connection expired")
	}
}

func TestRevocation(t *testing.T) {
	f := newFx(t)
	c, tok := f.connect()
	f.s.Revoke(context.Background(), f.addr(), "pulse_oat_unknown")
	f.s.Revoke(context.Background(), f.addr(), tok.AccessToken)
	if f.valid(tok.AccessToken) {
		t.Fatal("revoked access token accepted")
	}
	if _, e := f.refresh(c, tok.RefreshToken, ""); e == nil {
		t.Fatal("revoking the access token must end the connection")
	}
	// The dashboard's revoke and delete.
	c, tok = f.connect()
	apps, err := f.s.Apps(context.Background())
	if err != nil || len(apps) == 0 {
		t.Fatal(apps, err)
	}
	var grantID string
	for _, a := range apps {
		if a.ID == c && len(a.Connections) == 1 {
			grantID = a.Connections[0].ID
			if a.Connections[0].ApprovedBy != "op@example.com" || len(a.Connections[0].Grants) != 2 {
				t.Fatalf("%+v", a.Connections[0])
			}
		}
	}
	if err := f.s.RevokeGrant(context.Background(), grantID, audit.System); err != nil || f.valid(tok.AccessToken) {
		t.Fatalf("dashboard revoke: %v", err)
	}
	if err := f.s.RevokeGrant(context.Background(), grantID, audit.System); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	c, tok = f.connect()
	if err := f.s.DeleteClient(context.Background(), c, audit.System); err != nil || f.valid(tok.AccessToken) {
		t.Fatalf("delete app: %v", err)
	}
	if _, e := f.s.Authorize(context.Background(), f.addr(), AuthorizeParams{ResponseType: "code", ClientID: c, RedirectURI: redirect,
		CodeChallenge: challenge(verifier), CodeChallengeMethod: "S256"}); e == nil {
		t.Fatal("a deleted app can still start a flow")
	}
}

// unknownTo reports whether Authenticate calls a token a guess (what feeds the ban detector).
func (f *fx) known(access string) (valid, guess bool) {
	_, err := f.s.Authenticate(context.Background(), access, "192.0.2.200")
	return err == nil, errors.Is(err, ErrUnknownToken)
}

// A token of a connection that ended is refused but never taken for a guess, whatever ended it and however long after.
func TestEndedConnectionsStayKnown(t *testing.T) {
	ctx := context.Background()
	check := func(f *fx, what, access string) {
		t.Helper()
		if ok, guess := f.known(access); ok || guess {
			t.Fatalf("%s: accepted=%v unknown=%v, want refused and known", what, ok, guess)
		}
	}
	f := newFx(t)

	// RFC 7009 revoke by the app, also of the previous round's access token that a refresh left a 60 s grace.
	c, tok := f.connect()
	tok2, e := f.refresh(c, tok.RefreshToken, "")
	if e != nil || !f.valid(tok.AccessToken) {
		t.Fatalf("refresh and grace: %v", e)
	}
	f.s.Revoke(ctx, f.addr(), tok2.AccessToken)
	check(f, "revoked, access token", tok2.AccessToken)
	check(f, "revoked, access token in its grace", tok.AccessToken)
	if _, e := f.refresh(c, tok2.RefreshToken, ""); e == nil {
		t.Fatal("refresh token of a revoked connection accepted")
	}
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	check(f, "revoked, after purge", tok2.AccessToken)

	// The dashboard's disconnect.
	c, tok = f.connect()
	var grantID string
	_ = f.db.R().QueryRow(`SELECT id FROM oauth_grants WHERE client_id = ? AND revoked_at IS NULL`, c).Scan(&grantID)
	if err := f.s.RevokeGrant(ctx, grantID, audit.System); err != nil {
		t.Fatal(err)
	}
	check(f, "disconnected", tok.AccessToken)
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	check(f, "disconnected, after purge", tok.AccessToken)

	// A reused refresh token ends the connection the same way.
	c, tok = f.connect()
	tok2, _ = f.refresh(c, tok.RefreshToken, "")
	if _, e := f.refresh(c, tok.RefreshToken, ""); e == nil {
		t.Fatal("reused refresh token accepted")
	}
	check(f, "refresh reuse", tok2.AccessToken)

	// Expiry on the clock and the hourly purge: kept for a day, then it is no token anyone issued any more.
	f = newFx(t)
	_, tok = f.connect()
	f.clk.add(AccessTTL + time.Minute)
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	check(f, "expired, purged", tok.AccessToken)
	f.clk.add(23 * time.Hour)
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	check(f, "expired a day ago", tok.AccessToken)
	f.clk.add(2 * time.Hour)
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, guess := f.known(tok.AccessToken); ok || !guess {
		t.Fatalf("a token purged a day after it expired: accepted=%v unknown=%v", ok, guess)
	}
}

func TestWrongAudience(t *testing.T) {
	f := newFx(t)
	_, tok := f.connect()
	// The same database behind another resource (another public URL or path) refuses the token.
	other := New(f.db, Options{Issuer: "https://other.example.com", ResourcePath: mcpPath, Registration: true, Now: f.clk.now})
	if _, err := other.Authenticate(context.Background(), tok.AccessToken, "192.0.2.1"); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("token for %s accepted by %s", f.s.Resource(), other.Resource())
	}
	if _, err := New(f.db, Options{Issuer: issuer, ResourcePath: "/api/v1/other", Registration: true, Now: f.clk.now}).
		Authenticate(context.Background(), tok.AccessToken, "192.0.2.1"); !errors.Is(err, ErrInvalidToken) {
		t.Fatal("token accepted for another path")
	}
}

func TestOperatorLosesPermission(t *testing.T) {
	f := newFx(t)
	_, tok := f.connect()
	f.exec(`UPDATE user_roles SET role = 'viewer' WHERE user_id = ?`, userID)
	if f.valid(tok.AccessToken) {
		t.Fatal("token valid after the approving operator lost clients.write")
	}
	f.exec(`UPDATE user_roles SET role = 'operator' WHERE user_id = ?`, userID)
	f.exec(`UPDATE users SET enabled = 0 WHERE id = ?`, userID)
	if f.valid(tok.AccessToken) {
		t.Fatal("token valid after the approving operator was disabled")
	}
}

func TestPurge(t *testing.T) {
	f := newFx(t)
	f.connect()
	f.authorize(f.register(), "")
	f.clk.add(GrantTTL + 31*24*time.Hour)
	if err := f.s.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"oauth_requests", "oauth_tokens", "oauth_grants", "oauth_clients"} {
		var n int
		_ = f.db.R().QueryRow("SELECT count(*) FROM " + tbl).Scan(&n)
		if n != 0 {
			t.Errorf("%s: %d rows left", tbl, n)
		}
	}
}

func TestLimiterKeysIPv6ByPrefix(t *testing.T) {
	l := newLimiter(1, 3, 1000, 1000)
	// Every address of one /64 shares a bucket; IPv4 stays per address; a mapped IPv4 address is the IPv4 address.
	ok := 0
	for i := range 50 {
		if l.allow(fmt.Sprintf("2001:db8:1:2::%x", i+1)) {
			ok++
		}
	}
	if ok != 3 {
		t.Fatalf("a /64 got %d requests through, want its burst of 3", ok)
	}
	if !l.allow("2001:db8:1:3::1") {
		t.Fatal("another /64 shares the first one's bucket")
	}
	if limitKey("::ffff:192.0.2.1") != "192.0.2.1" || limitKey("192.0.2.1") == limitKey("192.0.2.2") || limitKey("fe80::1%eth0") != limitKey("fe80::2") {
		t.Fatalf("keys: %q %q", limitKey("::ffff:192.0.2.1"), limitKey("fe80::1%eth0"))
	}
}

// TestOnePrefixCannotExhaustTheCeiling: a client holding a whole /64 spends its own burst and nothing more of the ceiling,
// so everyone else still passes.
func TestOnePrefixCannotExhaustTheCeiling(t *testing.T) {
	f := newFx(t)
	for i := range 2000 {
		_, _ = f.s.Token(context.Background(), fmt.Sprintf("2001:db8:ffff:1::%x", i+1), TokenParams{GrantType: "refresh_token", RefreshToken: "pulse_ort_" + strings.Repeat("a", 43), ClientID: "x"})
	}
	if _, e := f.s.Token(context.Background(), "198.51.100.77", TokenParams{GrantType: "refresh_token", RefreshToken: "bad"}); e != nil && e.Status == http.StatusTooManyRequests {
		t.Fatal("one /64 exhausted the token endpoint's shared ceiling")
	}
}

func TestPendingRequestsAreCappedAndPurged(t *testing.T) {
	f := newFx(t)
	c := f.register()
	other := f.register()
	for range MaxPendingRequests {
		f.authorize(c, "")
	}
	_, e := f.s.Authorize(context.Background(), f.addr(), AuthorizeParams{ResponseType: "code", ClientID: c, RedirectURI: redirect, State: "s",
		CodeChallenge: challenge(verifier), CodeChallengeMethod: "S256"})
	if e == nil || e.Status != http.StatusTooManyRequests {
		t.Fatalf("over the cap: %v", e)
	}
	f.authorize(other, "") // another app is not held back
	// Expired requests are purged on insert, which makes room.
	f.clk.add(RequestTTL + time.Second)
	f.authorize(c, "")
	var n int
	if err := f.db.R().QueryRow(`SELECT COUNT(*) FROM oauth_requests WHERE client_id = ?`, c).Scan(&n); err != nil || n != 1 {
		t.Fatalf("expired requests were not purged on insert: %d %v", n, err)
	}
}

// TestRegistrationOffKeepsConnections: closing registration stops new apps only.
func TestRegistrationOffKeepsConnections(t *testing.T) {
	f := newFx(t)
	c, tok := f.connect()
	f.s.o.Registration = false
	if !f.valid(tok.AccessToken) {
		t.Fatal("an existing connection stopped working when registration was turned off")
	}
	tok2, e := f.refresh(c, tok.RefreshToken, "")
	if e != nil || !f.valid(tok2.AccessToken) {
		t.Fatalf("refresh with registration off: %v", e)
	}
	// The app can ask the operator again (the connection ends after 90 days); a new app cannot register.
	f.authorize(c, "")
	if _, e := f.s.Register(context.Background(), f.addr(), Registration{RedirectURIs: []string{redirect}}); e == nil || e.Status != http.StatusForbidden {
		t.Fatalf("registration off: %v", e)
	}
	if _, ok := f.s.ServerMetadata()["registration_endpoint"]; ok {
		t.Fatal("registration endpoint advertised while off")
	}
}

// Deleting an app drops its token rows; tombstones keep its tokens known (refused, not a guess) for as long as the rows
// would have been kept, and then the purge forgets them.
func TestDeletedAppTokensStayKnown(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	c, tok := f.connect()
	tok2, e := f.refresh(c, tok.RefreshToken, "")
	if e != nil {
		t.Fatal(e)
	}
	if err := f.s.DeleteClient(ctx, c, audit.System); err != nil {
		t.Fatal(err)
	}
	tombs := func() int {
		var n int
		_ = f.db.R().QueryRow(`SELECT COUNT(*) FROM oauth_token_tombstones`).Scan(&n)
		return n
	}
	if n := tombs(); n != 4 {
		t.Fatalf("tombstones %d, want both rounds' access and refresh tokens", n)
	}
	for what, a := range map[string]string{"access": tok2.AccessToken, "previous access": tok.AccessToken} {
		if ok, guess := f.known(a); ok || guess {
			t.Fatalf("%s token of a deleted app: accepted=%v unknown=%v", what, ok, guess)
		}
	}
	if _, e := f.refresh(c, tok2.RefreshToken, ""); e == nil || e.Code != "invalid_grant" {
		t.Fatalf("refresh of a deleted app: %v", e)
	}
	// An hour on, the access tokens have expired; their tombstones stay a day like their rows would.
	f.clk.add(AccessTTL + 23*time.Hour)
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, guess := f.known(tok2.AccessToken); ok || guess {
		t.Fatalf("a day later: accepted=%v unknown=%v", ok, guess)
	}
	f.clk.add(2 * time.Hour)
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, guess := f.known(tok2.AccessToken); ok || !guess {
		t.Fatalf("a day after expiry: accepted=%v unknown=%v", ok, guess)
	}
	if n := tombs(); n != 2 {
		t.Fatalf("refresh token tombstones left %d, want 2", n)
	}
	f.clk.add(RefreshTTL)
	if err := f.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	if n := tombs(); n != 0 {
		t.Fatalf("tombstones after every token expired: %d", n)
	}
	var n int
	_ = f.db.R().QueryRow(`SELECT COUNT(*) FROM audit WHERE action = 'oauth.client.delete' AND details LIKE '%"tombstoned_tokens":4%'`).Scan(&n)
	if n != 1 {
		t.Fatal("the delete's audit record does not count the tombstones")
	}
}

// A stored allowlist that is not a list fails closed: a JSON null decodes to nil, which would mean every tool.
func TestParseToolsFailsClosed(t *testing.T) {
	if got := parseTools(sql.NullString{}); got != nil {
		t.Fatalf("NULL is every tool: %#v", got)
	}
	for _, raw := range []string{"null", "{}", "not json"} {
		if got := parseTools(sql.NullString{String: raw, Valid: true}); got == nil || len(got) != 0 {
			t.Fatalf("%s: want no tools, got %#v", raw, got)
		}
	}
	if got := parseTools(sql.NullString{String: "[]", Valid: true}); got == nil || len(got) != 0 {
		t.Fatalf("[]: want no tools, got %#v", got)
	}
	if got := parseTools(sql.NullString{String: `["whoami"]`, Valid: true}); !slices.Equal(got, []string{"whoami"}) {
		t.Fatalf("list: %v", got)
	}
}

// A corrupt stored allowlist on an app or its connection is no tools at all, through every reader.
func TestCorruptStoredToolsFailClosed(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	c, tok := f.connect()
	f.exec(`UPDATE oauth_clients SET tools = 'null' WHERE id = ?`, c)
	id, err := f.s.Authenticate(ctx, tok.AccessToken, f.addr())
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if id.Tools == nil || len(id.Tools) != 0 {
		t.Fatalf("connection: want no tools, got %#v", id.Tools)
	}
	apps, err := f.s.Apps(ctx)
	if err != nil || len(apps) != 1 || apps[0].Tools == nil || len(apps[0].Tools) != 0 {
		t.Fatalf("Apps: %+v %v", apps, err)
	}
}

// An app's tool allowlist: unset by default, set at consent or later, read with every access token, left alone by an
// approval that does not send one.
func TestToolAllowlist(t *testing.T) {
	ctx := context.Background()
	f := newFx(t)
	c, tok := f.connect()
	id, err := f.s.Authenticate(ctx, tok.AccessToken, f.addr())
	if err != nil || id.Tools != nil {
		t.Fatalf("default: %v %v", id, err)
	}
	if err := f.s.SetTools(ctx, c, ToolAccess{Tools: []string{"whoami"}}, audit.System); err != nil {
		t.Fatal(err)
	}
	if id, _ := f.s.Authenticate(ctx, tok.AccessToken, f.addr()); !slices.Equal(id.Tools, []string{"whoami"}) {
		t.Fatalf("after SetTools: %v", id.Tools)
	}
	apps, _ := f.s.Apps(ctx)
	if len(apps) != 1 || !slices.Equal(apps[0].Tools, []string{"whoami"}) {
		t.Fatalf("Apps: %+v", apps)
	}
	h := f.authorize(c, "events:read")
	r, _ := f.s.GetRequest(ctx, h)
	if !slices.Equal(r.Tools, []string{"whoami"}) {
		t.Fatalf("GetRequest: %v", r.Tools)
	}
	// An approval without a list keeps it; one with a list replaces it; All clears it.
	f.approve(h, testGrants[:1])
	apps, _ = f.s.Apps(ctx)
	if !slices.Equal(apps[0].Tools, []string{"whoami"}) {
		t.Fatalf("approve without tools: %v", apps[0].Tools)
	}
	h = f.authorize(c, "events:read")
	if _, err := f.s.Approve(ctx, h, userID, audit.System, testGrants[:1], &ToolAccess{Tools: []string{"search_events", "whoami"}}); err != nil {
		t.Fatal(err)
	}
	apps, _ = f.s.Apps(ctx)
	if !slices.Equal(apps[0].Tools, []string{"search_events", "whoami"}) {
		t.Fatalf("approve with tools: %v", apps[0].Tools)
	}
	if err := f.s.SetTools(ctx, c, ToolAccess{All: true}, audit.System); err != nil {
		t.Fatal(err)
	}
	if id, _ := f.s.Authenticate(ctx, tok.AccessToken, f.addr()); id.Tools != nil {
		t.Fatalf("all: %v", id.Tools)
	}
	if err := f.s.SetTools(ctx, "00000000000000000000000000", ToolAccess{All: true}, audit.System); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown app: %v", err)
	}
	if n := f.auditCount("oauth.client.tools"); n != 2 {
		t.Fatalf("oauth.client.tools audited %d times", n)
	}
}
