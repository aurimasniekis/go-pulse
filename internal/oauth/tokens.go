package oauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/rbac"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

// TokenResponse is the token endpoint's answer.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// TokenParams are the form fields of /oauth/token.
type TokenParams struct {
	GrantType, Code, RedirectURI, ClientID, CodeVerifier, RefreshToken, Resource, Scope string
}

var (
	tokenRE    = regexp.MustCompile(`^pulse_o[ar]t_[A-Za-z0-9_-]{43}$`)
	verifierRE = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

// Token exchanges an authorization code or a refresh token.
func (s *Server) Token(ctx context.Context, ip string, p TokenParams) (*TokenResponse, *Error) {
	if !s.tokenLimit.allow(ip) {
		return nil, slowDown()
	}
	if p.Resource != "" && p.Resource != s.Resource() {
		return nil, oauthErr(http.StatusBadRequest, "invalid_target", "this server only issues tokens for "+s.Resource())
	}
	var out *TokenResponse
	var oe *Error
	err := s.db.Write(ctx, func(tx *sql.Tx) error {
		now := s.now()
		switch p.GrantType {
		case "authorization_code":
			out, oe = s.exchangeCode(ctx, tx, now, ip, p)
		case "refresh_token":
			out, oe = s.refresh(ctx, tx, now, ip, p)
		default:
			oe = oauthErr(http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		}
		if oe != nil && oe.Status >= http.StatusInternalServerError {
			return oe // roll back: a half-done exchange must not spend a code
		}
		return nil // commit a refusal too: it may have spent a code or ended a connection
	})
	if err != nil {
		s.o.Log.ErrorContext(ctx, "oauth token", "err", err)
		return nil, serverErr()
	}
	return out, oe
}

func (s *Server) exchangeCode(ctx context.Context, tx *sql.Tx, now time.Time, ip string, p TokenParams) (*TokenResponse, *Error) {
	bad := invalidGrant("the authorization code is invalid, expired or already used")
	if p.Code == "" || p.CodeVerifier == "" || p.ClientID == "" || len(p.Code) > 100 {
		return nil, invalidRequest("code, code_verifier, client_id and redirect_uri are required")
	}
	var id, clientID, redirectURI, status, challenge, grantsJSON, scope, resource, name string
	var userID, grantID sql.NullString
	var codeExp sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT r.id, r.client_id, r.redirect_uri, r.status, r.code_challenge, r.grants, r.scope, r.resource, r.user_id,
			r.grant_id, r.code_expires_at, c.name
		FROM oauth_requests r JOIN oauth_clients c ON c.id = r.client_id WHERE r.code_hash = ?`, hash(p.Code)).
		Scan(&id, &clientID, &redirectURI, &status, &challenge, &grantsJSON, &scope, &resource, &userID, &grantID, &codeExp, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bad
	}
	if err != nil {
		return nil, serverErr()
	}
	if status == "used" {
		// A code presented twice may have been stolen: what the first use obtained is withdrawn (RFC 6749 `4.1.2).
		if grantID.Valid {
			s.o.Log.WarnContext(ctx, "oauth authorization code replayed", "grant", grantID.String)
			if err := s.revokeGrant(ctx, tx, now, grantID.String, "the authorization code was used twice", audit.Actor{Name: "system", IP: ip}); err != nil {
				return nil, serverErr()
			}
		}
		return nil, bad
	}
	if status != "approved" || !userID.Valid || !codeExp.Valid || store.Ms(now) >= codeExp.Int64 {
		return nil, bad
	}
	sum := sha256.Sum256([]byte(p.CodeVerifier))
	verifierOK := verifierRE.MatchString(p.CodeVerifier) &&
		subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
	if p.ClientID != clientID || p.RedirectURI != redirectURI || !verifierOK || resource != s.Resource() {
		// A failed exchange spends the code.
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_requests SET status = 'used' WHERE id = ?`, id); err != nil {
			return nil, serverErr()
		}
		return nil, bad
	}
	grant := newID()
	grantExp := now.Add(GrantTTL)
	if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants(id, client_id, user_id, grants, scope, resource, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, grant, clientID, userID.String, grantsJSON, scope, resource, store.Ms(now), store.Ms(grantExp)); err != nil {
		return nil, serverErr()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_requests SET status = 'used', grant_id = ? WHERE id = ?`, grant, id); err != nil {
		return nil, serverErr()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET last_used_at = ? WHERE id = ?`, store.Ms(now), clientID); err != nil {
		return nil, serverErr()
	}
	var grants []natsauth.Grant
	_ = json.Unmarshal([]byte(grantsJSON), &grants)
	if err := audit.Insert(ctx, tx, Actor(grant, ip), "oauth.connect", grant, audit.OK,
		map[string]any{"app": name, "client_id": clientID, "user_id": userID.String, "grants": grants, "scope": scope}); err != nil {
		return nil, serverErr()
	}
	out, err := s.issue(ctx, tx, now, grant, grantExp, scope)
	if err != nil {
		return nil, serverErr()
	}
	return out, nil
}

func (s *Server) refresh(ctx context.Context, tx *sql.Tx, now time.Time, ip string, p TokenParams) (*TokenResponse, *Error) {
	bad := invalidGrant("the refresh token is invalid, expired or revoked")
	if !tokenRE.MatchString(p.RefreshToken) || !strings.HasPrefix(p.RefreshToken, RefreshPrefix) {
		return nil, bad
	}
	var tokenID, grantID, clientID, scope, resource string
	var exp, grantExp int64
	var used, revoked sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT t.id, t.grant_id, t.expires_at, t.used_at, g.client_id, g.scope, g.resource, g.expires_at, g.revoked_at
		FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.token_hash = ? AND t.kind = 'refresh'`, hash(p.RefreshToken)).
		Scan(&tokenID, &grantID, &exp, &used, &clientID, &scope, &resource, &grantExp, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, bad
	}
	if err != nil {
		return nil, serverErr()
	}
	// Every client is public, so the token request names the client the refresh token was issued to.
	if p.ClientID == "" {
		return nil, invalidRequest("client_id is required")
	}
	if p.ClientID != clientID {
		return nil, bad
	}
	if used.Valid {
		// A refresh token used twice means two parties hold it: the connection ends and the operator approves the app
		// again (OAuth 2.1 `4.3.1 refresh token rotation).
		s.o.Log.WarnContext(ctx, "oauth refresh token reused", "grant", grantID)
		if err := s.revokeGrant(ctx, tx, now, grantID, "a refresh token was used twice", audit.Actor{Name: "system", IP: ip}); err != nil {
			return nil, serverErr()
		}
		return nil, bad
	}
	if revoked.Valid || store.Ms(now) >= exp || store.Ms(now) >= grantExp || resource != s.Resource() {
		return nil, bad
	}
	// A refresh never widens the scope, and this server does not narrow it either: tokens carry the connection's scope, so
	// a request for a different one is refused rather than answered with more than was asked (RFC 6749 `6 allows either).
	if p.Scope != "" {
		held, asked := strings.Fields(scope), strings.Fields(p.Scope)
		slices.Sort(held)
		slices.Sort(asked)
		if !slices.Equal(held, slices.Compact(asked)) {
			return nil, oauthErr(http.StatusBadRequest, "invalid_scope", "the scope of a connection is fixed: omit scope or send exactly \""+scope+"\"")
		}
	}
	if ok, err := s.userCanConnect(ctx, tx, grantID); err != nil {
		return nil, serverErr()
	} else if !ok {
		return nil, bad
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET used_at = ? WHERE id = ?`, store.Ms(now), tokenID); err != nil {
		return nil, serverErr()
	}
	// The previous round's access tokens end soon, not at once: a call in flight (or a client that has not stored the new
	// token yet) must not fail. Their own expiry applies when it is sooner.
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_tokens SET expires_at = MIN(expires_at, ?) WHERE grant_id = ? AND kind = 'access'`,
		store.Ms(now.Add(RefreshGrace)), grantID); err != nil {
		return nil, serverErr()
	}
	out, err := s.issue(ctx, tx, now, grantID, store.FromMs(grantExp), scope)
	if err != nil {
		return nil, serverErr()
	}
	return out, nil
}

// issue stores a new access and refresh token for a connection.
func (s *Server) issue(ctx context.Context, tx *sql.Tx, now time.Time, grantID string, grantExp time.Time, scope string) (*TokenResponse, error) {
	access, refresh := AccessPrefix+random(), RefreshPrefix+random()
	accessExp, refreshExp := earliest(now.Add(AccessTTL), grantExp), earliest(now.Add(RefreshTTL), grantExp)
	for _, t := range []struct {
		kind, raw string
		exp       time.Time
	}{{"access", access, accessExp}, {"refresh", refresh, refreshExp}} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO oauth_tokens(id, grant_id, kind, token_hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
			newID(), grantID, t.kind, hash(t.raw), store.Ms(now), store.Ms(t.exp)); err != nil {
			return nil, err
		}
	}
	return &TokenResponse{AccessToken: access, TokenType: "Bearer", ExpiresIn: max(int64(accessExp.Sub(now)/time.Second), 1), RefreshToken: refresh,
		Scope: scope}, nil
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// userCanConnect reports whether the operator who approved a connection is still enabled and still holds the
// permission approving needs (clients.write): demoting or disabling them ends their apps' access at the next call.
func (s *Server) userCanConnect(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, grantID string) (bool, error) {
	var userID string
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT u.id, u.enabled FROM oauth_grants g JOIN users u ON u.id = g.user_id WHERE g.id = ?`, grantID).Scan(&userID, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !enabled {
		return false, err
	}
	rows, err := q.QueryContext(ctx, `SELECT role FROM user_roles WHERE user_id = ?`, userID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var roles []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			return false, err
		}
		roles = append(roles, r)
	}
	return rbac.Has(roles, rbac.ClientsWrite), rows.Err()
}

// revokeGrant ends a connection and audits it. The token rows stay (Purge removes them with the connection): the revoked grant
// refuses every one of them, and a known token that is refused is not a guess, so it must not feed the ban detector.
func (s *Server) revokeGrant(ctx context.Context, tx *sql.Tx, now time.Time, grantID, reason string, actor audit.Actor) error {
	res, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at = ?, revoked_reason = ? WHERE id = ? AND revoked_at IS NULL`, store.Ms(now), reason, grantID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil // already ended
	}
	var name, clientID string
	if err := tx.QueryRowContext(ctx, `SELECT c.name, c.id FROM oauth_grants g JOIN oauth_clients c ON c.id = g.client_id WHERE g.id = ?`, grantID).
		Scan(&name, &clientID); err != nil {
		return err
	}
	return audit.Insert(ctx, tx, actor, "oauth.revoke", grantID, audit.OK, map[string]any{"app": name, "client_id": clientID, "reason": reason})
}

// Revoke ends the connection a token belongs to (RFC 7009). Unknown tokens are ignored, as the specification asks.
func (s *Server) Revoke(ctx context.Context, ip, token string) {
	if !tokenRE.MatchString(token) || !s.revokeLimit.allow(ip) {
		return
	}
	var grantID string
	if err := s.db.R().QueryRowContext(ctx, `SELECT grant_id FROM oauth_tokens WHERE token_hash = ?`, hash(token)).Scan(&grantID); err != nil {
		return // unknown: stop here without taking the write lock
	}
	if err := s.db.Write(ctx, func(tx *sql.Tx) error {
		return s.revokeGrant(ctx, tx, s.now(), grantID, "revoked by the app", Actor(grantID, ip))
	}); err != nil {
		s.o.Log.WarnContext(ctx, "oauth revoke", "err", err)
	}
}

// Identity is an authenticated OAuth access token: one connection of an app.
type Identity struct {
	GrantID    string
	ClientID   string
	ClientName string
	UserID     string
	Grants     []natsauth.Grant
	Scope      string
	ExpiresAt  time.Time
	// Tools is the app's MCP tool allowlist; nil is every tool.
	Tools []string
}

// Actor is the audit actor of a connection.
func Actor(grantID, ip string) audit.Actor { return audit.Actor{Name: "app:" + grantID, IP: ip} }

// IsToken reports whether a bearer value has the shape of an OAuth token (it may still be invalid).
func IsToken(raw string) bool {
	return strings.HasPrefix(raw, AccessPrefix) || strings.HasPrefix(raw, RefreshPrefix)
}

// Authenticate resolves an access token presented at the resource. A failure is ErrUnknownToken when no token of that value
// was ever issued (or it was purged), and ErrInvalidToken for a known one that is expired, replaced by a refresh, revoked,
// bound to another resource (audience), or approved by an operator who is disabled or no longer holds clients.write.
// Only the first is evidence of guessing: callers feed it, and not the second, to the ban detector. Both satisfy
// errors.Is(err, ErrInvalidToken).
func (s *Server) Authenticate(ctx context.Context, raw, ip string) (*Identity, error) {
	if !tokenRE.MatchString(raw) || !strings.HasPrefix(raw, AccessPrefix) {
		return nil, ErrUnknownToken
	}
	id := &Identity{}
	var grantsJSON, resource string
	var tools sql.NullString
	var exp, grantExp int64
	var revoked sql.NullInt64
	err := s.db.R().QueryRowContext(ctx, `SELECT g.id, g.client_id, c.name, g.user_id, g.grants, g.scope, g.resource, g.expires_at, g.revoked_at, t.expires_at, c.tools
		FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id JOIN oauth_clients c ON c.id = g.client_id
		WHERE t.token_hash = ? AND t.kind = 'access'`, hash(raw)).
		Scan(&id.GrantID, &id.ClientID, &id.ClientName, &id.UserID, &grantsJSON, &id.Scope, &resource, &grantExp, &revoked, &exp, &tools)
	now := store.Ms(s.now())
	if errors.Is(err, sql.ErrNoRows) {
		// A token of a deleted app is known: its tombstone refuses it like a revoked one.
		if s.tombstoned(ctx, raw) {
			return nil, ErrInvalidToken
		}
		return nil, ErrUnknownToken
	}
	if err != nil || revoked.Valid || now >= exp || now >= grantExp || resource != s.Resource() {
		return nil, ErrInvalidToken
	}
	if ok, err := s.userCanConnect(ctx, s.db.R(), id.GrantID); err != nil || !ok {
		return nil, ErrInvalidToken
	}
	_ = json.Unmarshal([]byte(grantsJSON), &id.Grants)
	id.ExpiresAt = store.FromMs(exp)
	id.Tools = parseTools(tools)
	s.touch(ctx, id.GrantID, ip)
	return id, nil
}

// tombstoned reports whether a token belonged to an app that was deleted (and its tombstone has not been purged yet).
func (s *Server) tombstoned(ctx context.Context, raw string) bool {
	var n int
	err := s.db.R().QueryRowContext(ctx, `SELECT 1 FROM oauth_token_tombstones WHERE token_hash = ?`, hash(raw)).Scan(&n)
	return err == nil
}

// touch records a connection's last use at most once a minute.
func (s *Server) touch(ctx context.Context, grantID, ip string) {
	now := s.now()
	s.mu.Lock()
	if last, ok := s.lastSeen[grantID]; ok && now.Sub(last) < time.Minute {
		s.mu.Unlock()
		return
	}
	s.lastSeen[grantID] = now
	s.mu.Unlock()
	_ = s.db.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_grants SET last_used_at = ?, last_used_ip = ? WHERE id = ?`, store.Ms(now), ip, grantID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET last_used_at = ? WHERE id = (SELECT client_id FROM oauth_grants WHERE id = ?)`, store.Ms(now), grantID)
		return err
	})
}

// ---------- registered apps (dashboard) ----------

// Connection is one approval of an app.
type Connection struct {
	ID         string           `json:"id"`
	ApprovedBy string           `json:"approved_by" doc:"The operator who approved it"`
	Grants     []natsauth.Grant `json:"grants"`
	Scope      string           `json:"scope"`
	CreatedAt  time.Time        `json:"created_at"`
	ExpiresAt  time.Time        `json:"expires_at" doc:"When the operator must approve the app again"`
	LastUsedAt time.Time        `json:"last_used_at,omitzero"`
	LastUsedIP string           `json:"last_used_ip,omitempty"`
}

// App is a registered client with its active connections.
type App struct {
	ID           string    `json:"id" doc:"The client_id"`
	Name         string    `json:"name" doc:"The name the app gave itself (not verified)"`
	ClientURI    string    `json:"client_uri,omitempty"`
	RedirectURIs []string  `json:"redirect_uris"`
	CreatedAt    time.Time `json:"created_at"`
	CreatedIP    string    `json:"created_ip,omitempty"`
	LastUsedAt   time.Time `json:"last_used_at,omitzero"`
	// Tools is the MCP tool allowlist; nil (absent) is every tool and an empty list no tool; omitzero keeps the two apart in JSON.
	Tools       []string     `json:"tools,omitzero" doc:"The only MCP tools the app may list and call; absent means every tool, an empty list no tool"`
	Connections []Connection `json:"connections"`
}

// Apps lists the registered apps, newest first, with their active connections.
func (s *Server) Apps(ctx context.Context) ([]App, error) {
	out, err := s.clients(ctx)
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	for i, a := range out {
		idx[a.ID] = i
	}
	rows, err := s.db.R().QueryContext(ctx, `SELECT g.id, g.client_id, COALESCE(u.email, u.display_name, g.user_id), g.grants, g.scope, g.created_at, g.expires_at,
			COALESCE(g.last_used_at, 0), g.last_used_ip
		FROM oauth_grants g LEFT JOIN users u ON u.id = g.user_id WHERE g.revoked_at IS NULL AND g.expires_at > ? ORDER BY g.created_at DESC`, store.Ms(s.now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c Connection
		var client, grants string
		var created, expires, used int64
		if err := rows.Scan(&c.ID, &client, &c.ApprovedBy, &grants, &c.Scope, &created, &expires, &used, &c.LastUsedIP); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(grants), &c.Grants)
		c.CreatedAt, c.ExpiresAt, c.LastUsedAt = store.FromMs(created), store.FromMs(expires), store.FromMs(used)
		if i, ok := idx[client]; ok {
			out[i].Connections = append(out[i].Connections, c)
		}
	}
	return out, rows.Err()
}

func (s *Server) clients(ctx context.Context) ([]App, error) {
	rows, err := s.db.R().QueryContext(ctx, `SELECT id, name, client_uri, redirect_uris, created_at, created_ip, COALESCE(last_used_at, 0), tools
		FROM oauth_clients ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []App{}
	for rows.Next() {
		var a App
		var uris string
		var tools sql.NullString
		var created, used int64
		if err := rows.Scan(&a.ID, &a.Name, &a.ClientURI, &uris, &created, &a.CreatedIP, &used, &tools); err != nil {
			return nil, err
		}
		a.Tools = parseTools(tools)
		_ = json.Unmarshal([]byte(uris), &a.RedirectURIs)
		a.CreatedAt, a.LastUsedAt, a.Connections = store.FromMs(created), store.FromMs(used), []Connection{}
		out = append(out, a)
	}
	return out, rows.Err()
}

// RevokeGrant ends one connection.
func (s *Server) RevokeGrant(ctx context.Context, id string, actor audit.Actor) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		var revoked sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT revoked_at FROM oauth_grants WHERE id = ?`, id).Scan(&revoked)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && revoked.Valid) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return s.revokeGrant(ctx, tx, s.now(), id, "revoked in the dashboard", actor)
	})
}

// SetTools sets an app's MCP tool allowlist (names validated by the caller). It applies to every connection of the app
// from its next call on.
func (s *Server) SetTools(ctx context.Context, id string, access ToolAccess, actor audit.Actor) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		c, err := s.client(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		list := access.list()
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_clients SET tools = ? WHERE id = ?`, toolsJSON(list), id); err != nil {
			return err
		}
		return audit.Insert(ctx, tx, actor, "oauth.client.tools", id, audit.OK,
			map[string]any{"app": c.name, "tools": toolsDetail(list), "previous": toolsDetail(c.tools)})
	})
}

// DeleteClient ends every connection of an app and deletes its registration. The app can register again. The hashes of
// the app's tokens that are not purged yet move to tombstones (kept as long as the tokens would have been), so the app's
// later calls are refused as known tokens and not counted as guessing.
func (s *Server) DeleteClient(ctx context.Context, id string, actor audit.Actor) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		c, err := s.client(ctx, tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		grants, err := activeGrants(ctx, tx, id)
		if err != nil {
			return err
		}
		now := s.now()
		for _, g := range grants {
			if err := s.revokeGrant(ctx, tx, now, g, "the app was deleted in the dashboard", actor); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO oauth_token_tombstones(token_hash, client_id, expires_at, deleted_at)
			SELECT t.token_hash, g.client_id, t.expires_at, ? FROM oauth_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE g.client_id = ?`,
			store.Ms(now), id)
		if err != nil {
			return err
		}
		kept, _ := res.RowsAffected()
		if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_clients WHERE id = ?`, id); err != nil {
			return err
		}
		return audit.Insert(ctx, tx, actor, "oauth.client.delete", id, audit.OK, map[string]any{"app": c.name, "tombstoned_tokens": kept})
	})
}

func activeGrants(ctx context.Context, tx *sql.Tx, clientID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM oauth_grants WHERE client_id = ? AND revoked_at IS NULL`, clientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Purge deletes what has expired: undecided and denied requests at once, decided ones after a day (a used one must
// outlive its code, to catch a replay), expired tokens, connections that ended 30 days ago, and clients nobody
// connected within a day.
func (s *Server) Purge(ctx context.Context) error {
	now := s.now()
	return s.db.Write(ctx, func(tx *sql.Tx) error {
		for _, q := range []struct {
			sql string
			arg int64
		}{
			{`DELETE FROM oauth_requests WHERE expires_at < ? AND status IN ('pending', 'denied')`, store.Ms(now)},
			{`DELETE FROM oauth_requests WHERE created_at < ?`, store.Ms(now.Add(-24 * time.Hour))},
			// An expired token stays a day: a client that presents it still gets ErrInvalidToken, not the guessing signal.
			{`DELETE FROM oauth_tokens WHERE expires_at < ?`, store.Ms(now.Add(-24 * time.Hour))},
			// A deleted app's tokens are remembered exactly as long as their rows would have been.
			{`DELETE FROM oauth_token_tombstones WHERE expires_at < ?`, store.Ms(now.Add(-24 * time.Hour))},
			{`DELETE FROM oauth_grants WHERE COALESCE(revoked_at, expires_at) < ?`, store.Ms(now.Add(-30 * 24 * time.Hour))},
			{`DELETE FROM oauth_clients WHERE created_at < ? AND id NOT IN (SELECT client_id FROM oauth_grants)
				AND id NOT IN (SELECT client_id FROM oauth_requests WHERE status IN ('pending', 'approved'))`, store.Ms(now.Add(-24 * time.Hour))},
		} {
			if _, err := tx.ExecContext(ctx, q.sql, q.arg); err != nil {
				return err
			}
		}
		return nil
	})
}
