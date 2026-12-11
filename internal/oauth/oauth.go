// Package oauth is the OAuth 2.1 authorization server remote MCP apps connect through (ADR-0049): dynamic client
// registration (RFC 7591) of public clients, the authorization code flow with PKCE (S256 only), an operator consent
// step in the dashboard, rotating refresh tokens with reuse detection, revocation (RFC 7009), and the metadata of
// RFC 8414 and RFC 9728. Tokens are opaque, stored as SHA-256 hashes, and valid only at the MCP endpoint (the
// resource they are bound to). What a connection may do is a list of Pulse grants the operator picks at consent, checked
// exactly as an HTTP token's grants are.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

// Token prefixes. They differ from HTTP tokens (pulse_<prefix>_…) and personal access tokens (pulse_pat_…), so no
// other authenticator accepts them.
const (
	AccessPrefix  = "pulse_oat_"
	RefreshPrefix = "pulse_ort_"
)

// Lifetimes (ADR-0049).
const (
	RequestTTL = 10 * time.Minute    // an authorization request waiting for the operator's decision
	CodeTTL    = time.Minute         // an authorization code, single use
	AccessTTL  = time.Hour           // an access token
	RefreshTTL = 30 * 24 * time.Hour // a refresh token; each use issues a new one
	GrantTTL   = 90 * 24 * time.Hour // a connection; the operator approves the app again afterwards
	// RefreshGrace is how long the previous access token keeps working after a refresh issued a new one.
	RefreshGrace = time.Minute
)

// Limits.
const (
	// MaxUnusedClients bounds registered clients nobody has connected yet; registration makes room by deleting the
	// oldest of them once they are older than RequestTTL, and refuses otherwise.
	MaxUnusedClients = 100
	// MaxGrants bounds the grants of one connection.
	MaxGrants = 32
	// MaxPendingRequests bounds the authorization requests of one app that wait for the operator's decision.
	MaxPendingRequests = 20
	maxRedirects       = 5
)

// Scopes an app may ask for. Each allows one grant action; the operator picks the subjects or state names at consent.
const (
	ScopeEvents = "events:read"
	ScopeStates = "states:read"
	// ScopePublish lets an app publish events. It changes data, so an app is offered it only when it asks for it by name.
	ScopePublish = "events:publish"
)

// Scope describes one scope.
type Scope struct {
	Scope       string          `json:"scope"`
	Action      natsauth.Action `json:"action" doc:"The grant action the scope allows"`
	Description string          `json:"description"`
}

// Scopes lists every supported scope. Adding a tool that needs another grant action means adding its scope here.
var Scopes = []Scope{
	{Scope: ScopeEvents, Action: natsauth.ActSubscribe, Description: "Read stored events on the subjects you choose"},
	{Scope: ScopeStates, Action: natsauth.ActState, Description: "Read the states whose names you choose"},
	{Scope: ScopePublish, Action: natsauth.ActPublish, Description: "Publish events on the subjects you choose"},
}

// ScopeNames returns the supported scope names.
func ScopeNames() []string {
	out := make([]string, len(Scopes))
	for i, s := range Scopes {
		out[i] = s.Scope
	}
	return out
}

func scopeOf(a natsauth.Action) string {
	for _, s := range Scopes {
		if s.Action == a {
			return s.Scope
		}
	}
	return ""
}

// parseScope keeps the supported scopes of a scope parameter, in the order of Scopes. An app that names none of them
// is offered the read scopes: publishing must be asked for.
func parseScope(scope string) []Scope {
	asked := strings.Fields(scope)
	var out []Scope
	for _, s := range Scopes {
		if slices.Contains(asked, s.Scope) {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		for _, s := range Scopes {
			if s.Scope != ScopePublish {
				out = append(out, s)
			}
		}
	}
	return out
}

// ToolAccess is an app's MCP tool allowlist as the dashboard sets it: every tool, or only the named ones. The names
// are checked by the MCP server, which knows its tools; this package stores them. An allowlist only narrows: each tool
// still checks the connection's grants.
type ToolAccess struct {
	All   bool     `json:"all" doc:"Every tool (the default). The grants still decide what each tool may read or publish."`
	Tools []string `json:"tools,omitempty" maxItems:"64" doc:"With all false: the only tools the app may list and call"`
}

// list is the allowlist to store: nil for every tool.
func (a ToolAccess) list() []string {
	if a.All {
		return nil
	}
	if a.Tools == nil {
		return []string{}
	}
	return a.Tools
}

// toolsDetail is an allowlist in an audit record.
func toolsDetail(tools []string) any {
	if tools == nil {
		return "all"
	}
	return tools
}

// toolsJSON is the stored form of an allowlist: NULL for every tool.
func toolsJSON(tools []string) any {
	if tools == nil {
		return nil
	}
	b, _ := json.Marshal(tools)
	return string(b)
}

// parseTools reads a stored allowlist; nil is every tool. A stored value that is not a list (JSON null included, which
// would decode to nil) fails closed: no tools, never every tool.
func parseTools(v sql.NullString) []string {
	if !v.Valid {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(v.String), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

// Errors of the operator-facing operations.
var (
	ErrNotFound     = errors.New("not found")
	ErrInvalidToken = errors.New("invalid token")
	// ErrUnknownToken is the ErrInvalidToken of a value that is no token this server knows: malformed, never issued or purged.
	ErrUnknownToken = fmt.Errorf("unknown %w", ErrInvalidToken)
)

// InvalidError is a refused approval (422).
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &InvalidError{Msg: fmt.Sprintf(format, a...)} }

// Error is an OAuth error answer (RFC 6749 section 5.2).
type Error struct {
	Status      int    `json:"-"`
	Code        string `json:"error"`
	Description string `json:"error_description,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Description }

func oauthErr(status int, code, desc string) *Error {
	return &Error{Status: status, Code: code, Description: desc}
}

func invalidRequest(desc string) *Error {
	return oauthErr(http.StatusBadRequest, "invalid_request", desc)
}
func invalidGrant(desc string) *Error { return oauthErr(http.StatusBadRequest, "invalid_grant", desc) }
func serverErr() *Error {
	return oauthErr(http.StatusInternalServerError, "server_error", "the request could not be completed")
}
func slowDown() *Error {
	return oauthErr(http.StatusTooManyRequests, "temporarily_unavailable", "too many requests from this address; wait a minute")
}

// Options configure the server.
type Options struct {
	// Issuer is the public base URL (PULSE_PUBLIC_URL), without a path.
	Issuer string
	// ResourcePath is the MCP endpoint's path; Issuer+ResourcePath is the resource tokens are bound to.
	ResourcePath string
	// ConsentURL is the dashboard's consent page; the authorization endpoint sends the browser there with ?req=.
	ConsentURL string
	// Registration enables dynamic client registration. Off, no new app can register; apps registered earlier keep working.
	Registration bool
	// Now is the clock (tests); nil is time.Now.
	Now func() time.Time
	Log *slog.Logger
}

// Server is the authorization server.
type Server struct {
	db *store.DB
	o  Options

	registerLimit, authorizeLimit, tokenLimit, revokeLimit *limiter

	mu       sync.Mutex
	lastSeen map[string]time.Time // throttles last-used writes per connection
}

// New returns a server.
func New(db *store.DB, o Options) *Server {
	o.Issuer = strings.TrimRight(o.Issuer, "/")
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &Server{db: db, o: o,
		registerLimit:  newLimiter(10.0/3600, 10, 100.0/3600, 100), // 10 an hour per address, 100 an hour overall
		authorizeLimit: newLimiter(30.0/60, 30, 300.0/60, 300),
		tokenLimit:     newLimiter(1, 30, 10, 300),
		revokeLimit:    newLimiter(30.0/60, 30, 300.0/60, 300),
		lastSeen:       map[string]time.Time{}}
}

func (s *Server) now() time.Time { return s.o.Now().UTC() }

// Issuer is the authorization server's identifier.
func (s *Server) Issuer() string { return s.o.Issuer }

// Resource is the identifier of the protected resource: the MCP endpoint.
func (s *Server) Resource() string { return s.o.Issuer + s.o.ResourcePath }

// ResourceMetadataURL is where clients find the protected resource metadata (RFC 9728).
func (s *Server) ResourceMetadataURL() string {
	return s.o.Issuer + "/.well-known/oauth-protected-resource" + s.o.ResourcePath
}

// Registration reports whether dynamic client registration is on.
func (s *Server) Registration() bool { return s.o.Registration }

func hash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func random() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func newID() string { return strings.ToLower(ulid.MustNew(ulid.Now(), rand.Reader).String()) }

// ---------- clients ----------

func ascii(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

func isLoopback(host string) bool { return host == "127.0.0.1" || host == "::1" || host == "localhost" }

// checkRedirect validates one redirect URI of a registration: https with a host, or http on a loopback address (an app
// on the user's own computer); plain ASCII, no credentials and no fragment. Other schemes are refused.
func checkRedirect(raw string) error {
	if len(raw) > 2000 {
		return errors.New("a redirect URI is too long")
	}
	if !ascii(raw) {
		return errors.New("a redirect URI must be plain ASCII (use the xn-- form of an international host name)")
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Fragment != "" || strings.Contains(raw, "#") || u.Opaque != "" {
		return errors.New("redirect URIs must be absolute URLs without a fragment")
	}
	switch {
	case u.User != nil || u.Host == "":
		return errors.New("a redirect URI needs a host and no credentials")
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && isLoopback(u.Hostname()):
		return nil
	case u.Scheme == "http":
		return errors.New("an http redirect URI is only allowed on localhost, 127.0.0.1 or [::1]")
	}
	return errors.New("the redirect URI scheme " + u.Scheme + " is not allowed: use https, or http on a loopback address")
}

// redirectHost describes where the browser goes after the decision, for the consent page.
func redirectHost(raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return ""
	case u.Scheme == "http":
		return "this computer (" + u.Host + ")"
	}
	return u.Host
}

// cleanName drops control and text-direction characters from an app's self-chosen name and caps it.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x200b && r <= 0x200f) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > 80 {
		s = string(r[:80])
	}
	return s
}

// Registration is an RFC 7591 client registration request, and its answer.
type Registration struct {
	ClientID                string   `json:"client_id,omitempty"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	ClientURI               string   `json:"client_uri,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	Scope                   string   `json:"scope,omitempty"`
}

func (r *Registration) validate() *Error {
	if len(r.RedirectURIs) == 0 || len(r.RedirectURIs) > maxRedirects {
		return oauthErr(http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("give between 1 and %d redirect_uris", maxRedirects))
	}
	for _, u := range r.RedirectURIs {
		if err := checkRedirect(u); err != nil {
			return oauthErr(http.StatusBadRequest, "invalid_redirect_uri", err.Error())
		}
	}
	if m := r.TokenEndpointAuthMethod; m != "" && m != "none" {
		return oauthErr(http.StatusBadRequest, "invalid_client_metadata", "only public clients are supported: token_endpoint_auth_method must be none")
	}
	for _, g := range r.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			return oauthErr(http.StatusBadRequest, "invalid_client_metadata", "grant type "+g+" is not supported")
		}
	}
	for _, t := range r.ResponseTypes {
		if t != "code" {
			return oauthErr(http.StatusBadRequest, "invalid_client_metadata", "response type "+t+" is not supported")
		}
	}
	r.ClientName = cleanName(r.ClientName)
	if r.ClientName == "" {
		r.ClientName = "Unnamed app"
	}
	if u, err := url.Parse(r.ClientURI); err != nil || u.Scheme != "https" || u.Host == "" || len(r.ClientURI) > 300 || !ascii(r.ClientURI) {
		r.ClientURI = ""
	}
	return nil
}

// Register stores a dynamically registered public client.
func (s *Server) Register(ctx context.Context, ip string, in Registration) (*Registration, *Error) {
	if !s.o.Registration {
		return nil, oauthErr(http.StatusForbidden, "access_denied", "dynamic client registration is switched off on this server")
	}
	if !s.registerLimit.allow(ip) {
		return nil, slowDown()
	}
	if e := in.validate(); e != nil {
		return nil, e
	}
	now := s.now()
	id := newID()
	uris, _ := json.Marshal(in.RedirectURIs)
	full := false
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		ok, err := s.room(ctx, tx, now)
		if err != nil || !ok {
			full = !ok
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_clients(id, name, client_uri, redirect_uris, created_at, created_ip) VALUES (?, ?, ?, ?, ?, ?)`,
			id, in.ClientName, in.ClientURI, string(uris), store.Ms(now), ip); err != nil {
			return err
		}
		return audit.Insert(ctx, tx, audit.Actor{Name: "anonymous", IP: ip}, "oauth.register", id, audit.OK,
			map[string]any{"name": in.ClientName, "redirect_uris": in.RedirectURIs})
	})
	if err != nil {
		s.o.Log.ErrorContext(ctx, "oauth register", "err", err)
		return nil, serverErr()
	}
	if full {
		return nil, oauthErr(http.StatusTooManyRequests, "temporarily_unavailable", "this server holds its maximum number of unconnected apps; try again later")
	}
	return &Registration{ClientID: id, ClientIDIssuedAt: now.Unix(), ClientName: in.ClientName, ClientURI: in.ClientURI, RedirectURIs: in.RedirectURIs,
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: "none"}, nil
}

// room reports whether one more unconnected client may be stored. At the limit, the oldest clients nobody connected
// make room once they are older than an authorization request.
func (s *Server) room(ctx context.Context, tx *sql.Tx, now time.Time) (bool, error) {
	const unused = `id NOT IN (SELECT client_id FROM oauth_grants)`
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM oauth_clients WHERE `+unused).Scan(&n); err != nil {
		return false, err
	}
	if n < MaxUnusedClients {
		return true, nil
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM oauth_clients WHERE id IN (
		SELECT id FROM oauth_clients WHERE created_at < ? AND `+unused+` ORDER BY created_at LIMIT ?)`,
		store.Ms(now.Add(-RequestTTL)), MaxUnusedClients/10)
	if err != nil {
		return false, err
	}
	freed, _ := res.RowsAffected()
	return freed > 0, nil
}

type client struct {
	id, name, uri string
	redirects     []string
	tools         []string // nil: every tool
}

func (s *Server) client(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id string) (*client, error) {
	c := &client{}
	var uris string
	var tools sql.NullString
	err := q.QueryRowContext(ctx, `SELECT id, name, client_uri, redirect_uris, tools FROM oauth_clients WHERE id = ?`, id).Scan(&c.id, &c.name, &c.uri, &uris, &tools)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(uris), &c.redirects)
	c.tools = parseTools(tools)
	return c, nil
}

// ---------- authorization requests ----------

// AuthorizeParams are the query parameters of /oauth/authorize.
type AuthorizeParams struct {
	ResponseType, ClientID, RedirectURI, Scope, State, CodeChallenge, CodeChallengeMethod, Resource string
}

var challengeRE = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// Authorize validates an authorization request and stores it. It returns the consent page URL to send the browser to.
// Every refusal is an *Error to show in the browser, never a redirect to the client: a redirect URI nobody approved
// must not turn this endpoint into a way to bounce people from Pulse's address to any website.
func (s *Server) Authorize(ctx context.Context, ip string, p AuthorizeParams) (string, *Error) {
	if !s.authorizeLimit.allow(ip) {
		return "", slowDown()
	}
	if p.ClientID == "" || len(p.ClientID) > 64 {
		return "", oauthErr(http.StatusBadRequest, "invalid_client", "unknown client_id")
	}
	c, err := s.client(ctx, s.db.R(), p.ClientID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", oauthErr(http.StatusBadRequest, "invalid_client", "unknown client_id")
	}
	if err != nil {
		return "", serverErr()
	}
	// Exact string comparison: no prefix, port or normalization leeway.
	if p.RedirectURI == "" || !slices.Contains(c.redirects, p.RedirectURI) {
		return "", invalidRequest("the redirect_uri is not registered for this client")
	}
	switch {
	case p.ResponseType != "code":
		return "", oauthErr(http.StatusBadRequest, "unsupported_response_type", "only response_type=code is supported")
	case p.CodeChallengeMethod != "S256":
		return "", invalidRequest("PKCE is required: send code_challenge with code_challenge_method=S256")
	case !challengeRE.MatchString(p.CodeChallenge):
		return "", invalidRequest("code_challenge must be the base64url SHA-256 of the code verifier")
	case len(p.State) > 1000 || len(p.Scope) > 1000:
		return "", invalidRequest("state or scope is too long")
	case p.Resource != "" && p.Resource != s.Resource():
		return "", oauthErr(http.StatusBadRequest, "invalid_target", "this server only issues tokens for "+s.Resource())
	}
	handle := random()
	now := s.now()
	var tooMany bool
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		// Requests nobody decided in time go first, then one app may hold only so many open ones: authorize is open to
		// anyone with a client_id, and every request stores a state of up to 1000 bytes until the hourly purge.
		if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_requests WHERE expires_at < ? AND status IN ('pending', 'denied')`, store.Ms(now)); err != nil {
			return err
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM oauth_requests WHERE client_id = ? AND status = 'pending'`, c.id).Scan(&open); err != nil {
			return err
		}
		if open >= MaxPendingRequests {
			tooMany = true
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO oauth_requests(id, handle_hash, client_id, redirect_uri, scope, state, code_challenge, resource,
			created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, newID(), hash(handle), c.id, p.RedirectURI, p.Scope, p.State, p.CodeChallenge,
			s.Resource(), store.Ms(now), store.Ms(now.Add(RequestTTL)))
		return err
	}); err != nil {
		s.o.Log.ErrorContext(ctx, "oauth authorize", "err", err)
		return "", serverErr()
	}
	if tooMany {
		return "", oauthErr(http.StatusTooManyRequests, "temporarily_unavailable", "this app has too many requests waiting for approval; wait a few minutes and try again")
	}
	return s.o.ConsentURL + "?req=" + url.QueryEscape(handle), nil
}

// Request is what the consent page shows.
type Request struct {
	ClientID     string    `json:"client_id"`
	ClientName   string    `json:"client_name" doc:"The name the app gave itself when it registered. Anyone can register an app under any name."`
	ClientURI    string    `json:"client_uri,omitempty" doc:"The home page the app gave itself (not verified)"`
	RedirectURI  string    `json:"redirect_uri"`
	RedirectHost string    `json:"redirect_host" doc:"Where the browser is sent after the decision"`
	Scopes       []Scope   `json:"scopes" doc:"What the app asks for; the operator chooses the grants within these"`
	Tools        []string  `json:"tools,omitzero" doc:"The MCP tools the app is limited to now, if an operator limited it; absent means every tool, an empty list no tool"`
	ExpiresAt    time.Time `json:"expires_at"`
}

type requestRow struct {
	id, clientID, redirectURI, scope, state string
	expires                                 int64
}

func (s *Server) pending(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, handle string) (*requestRow, error) {
	if len(handle) < 20 || len(handle) > 100 {
		return nil, ErrNotFound
	}
	r := &requestRow{}
	var status string
	err := q.QueryRowContext(ctx, `SELECT id, client_id, redirect_uri, scope, state, status, expires_at FROM oauth_requests WHERE handle_hash = ?`,
		hash(handle)).Scan(&r.id, &r.clientID, &r.redirectURI, &r.scope, &r.state, &status, &r.expires)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (status != "pending" || store.Ms(s.now()) >= r.expires)) {
		return nil, ErrNotFound
	}
	return r, err
}

// GetRequest describes a pending request.
func (s *Server) GetRequest(ctx context.Context, handle string) (*Request, error) {
	r, err := s.pending(ctx, s.db.R(), handle)
	if err != nil {
		return nil, err
	}
	c, err := s.client(ctx, s.db.R(), r.clientID)
	if err != nil {
		return nil, err
	}
	return &Request{ClientID: c.id, ClientName: c.name, ClientURI: c.uri, RedirectURI: r.redirectURI, RedirectHost: redirectHost(r.redirectURI),
		Scopes: parseScope(r.scope), Tools: c.tools, ExpiresAt: store.FromMs(r.expires)}, nil
}

// redirectWith adds parameters to a redirect URI, keeping its own query, and names the issuer (RFC 9207).
func (s *Server) redirectWith(redirectURI string, params map[string]string) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	q.Set("iss", s.o.Issuer)
	u.RawQuery = q.Encode()
	return u.String()
}

// checkGrants validates the grants an operator approves for a request and returns them deduplicated with the scopes
// they amount to.
func checkGrants(asked []Scope, grants []natsauth.Grant) ([]natsauth.Grant, []string, error) {
	if len(grants) == 0 {
		return nil, nil, invalid("choose at least one grant, or deny the request")
	}
	if len(grants) > MaxGrants {
		return nil, nil, invalid("a connection has at most %d grants", MaxGrants)
	}
	var out []natsauth.Grant
	var scopes []string
	for i, g := range grants {
		g.Subject = strings.TrimSpace(g.Subject)
		sc := scopeOf(g.Action)
		if sc == "" || !slices.ContainsFunc(asked, func(s Scope) bool { return s.Scope == sc }) {
			return nil, nil, invalid("grant %d: the app did not ask for %s access", i+1, g.Action)
		}
		if g.Name != "" || (g.Stream != "" && g.Stream != natsauth.DefaultStream) {
			return nil, nil, invalid("grant %d: an app's grants have only a subject", i+1)
		}
		g.Stream = ""
		if err := g.Validate(); err != nil {
			return nil, nil, invalid("grant %d: %v", i+1, err)
		}
		if err := g.CheckReserved(); err != nil {
			return nil, nil, invalid("grant %d: %v", i+1, err)
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
		if !slices.Contains(scopes, sc) {
			scopes = append(scopes, sc)
		}
	}
	slices.Sort(scopes)
	return out, scopes, nil
}

// Approve records the operator's approval with the grants they chose and returns where to send the browser. tools, when
// not nil, also sets the app's MCP tool allowlist (validated by the caller; nil Tools with All false is refused there);
// nil leaves it as it is.
func (s *Server) Approve(ctx context.Context, handle, userID string, actor audit.Actor, grants []natsauth.Grant, tools *ToolAccess) (string, error) {
	var to string
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		r, err := s.pending(ctx, tx, handle)
		if err != nil {
			return err
		}
		c, err := s.client(ctx, tx, r.clientID)
		if err != nil {
			return err
		}
		ok, scopes, err := checkGrants(parseScope(r.scope), grants)
		if err != nil {
			return err
		}
		code := random()
		gj, _ := json.Marshal(ok)
		now := s.now()
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_requests SET status = 'approved', user_id = ?, grants = ?, scope = ?, code_hash = ?, code_expires_at = ?
			WHERE id = ?`, userID, string(gj), strings.Join(scopes, " "), hash(code), store.Ms(now.Add(CodeTTL)), r.id); err != nil {
			return err
		}
		details := map[string]any{"app": c.name, "grants": ok, "scope": strings.Join(scopes, " "), "redirect": redirectHost(r.redirectURI)}
		if tools != nil {
			list := tools.list()
			if _, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET tools = ? WHERE id = ?`, toolsJSON(list), c.id); err != nil {
				return err
			}
			c.tools = list
		}
		details["tools"] = toolsDetail(c.tools)
		to = s.redirectWith(r.redirectURI, map[string]string{"code": code, "state": r.state})
		return audit.Insert(ctx, tx, actor, "oauth.approve", c.id, audit.OK, details)
	})
	return to, err
}

// Deny records the operator's refusal and returns where to send the browser.
func (s *Server) Deny(ctx context.Context, handle, userID string, actor audit.Actor) (string, error) {
	var to string
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		r, err := s.pending(ctx, tx, handle)
		if err != nil {
			return err
		}
		c, err := s.client(ctx, tx, r.clientID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_requests SET status = 'denied', user_id = ? WHERE id = ?`, userID, r.id); err != nil {
			return err
		}
		to = s.redirectWith(r.redirectURI, map[string]string{"error": "access_denied", "error_description": "the operator denied the request", "state": r.state})
		return audit.Insert(ctx, tx, actor, "oauth.deny", c.id, audit.OK, map[string]any{"app": c.name})
	})
	return to, err
}
