package oauth

import (
	"encoding/json"
	"html"
	"net/http"
	"strings"
)

// Paths of the endpoints on the public listener.
const (
	PathServerMetadata   = "/.well-known/oauth-authorization-server"
	PathResourceMetadata = "/.well-known/oauth-protected-resource"
	PathRegister         = "/oauth/register"
	PathAuthorize        = "/oauth/authorize"
	PathToken            = "/oauth/token" //nolint:gosec // an endpoint path, not a credential
	PathRevoke           = "/oauth/revoke"
)

// Mount adds the endpoints apps call to mux. None of them reads a cookie or acts for a signed-in user, so cross-origin
// calls are allowed (browser-based MCP clients). clientIP returns the real caller address (rate limits, audit).
func (s *Server) Mount(mux *http.ServeMux, clientIP func(*http.Request) string) {
	h := &handlers{s: s, ip: clientIP}
	mux.HandleFunc("GET "+PathResourceMetadata, cors(h.resourceMetadata))
	mux.HandleFunc("GET "+PathResourceMetadata+s.o.ResourcePath, cors(h.resourceMetadata))
	mux.HandleFunc("GET "+PathServerMetadata, cors(h.serverMetadata))
	mux.HandleFunc("GET "+PathAuthorize, h.authorize)
	for _, p := range []string{PathResourceMetadata, PathResourceMetadata + s.o.ResourcePath, PathServerMetadata, PathRegister, PathToken, PathRevoke} {
		mux.HandleFunc("OPTIONS "+p, cors(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	}
	mux.HandleFunc("POST "+PathRegister, cors(h.register))
	mux.HandleFunc("POST "+PathToken, cors(h.token))
	mux.HandleFunc("POST "+PathRevoke, cors(h.revoke))
}

type handlers struct {
	s  *Server
	ip func(*http.Request) string
}

func cors(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Mcp-Protocol-Version")
		h(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, e *Error) {
	if e.Status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "60")
	}
	writeJSON(w, e.Status, e)
}

// ResourceMetadata is the protected resource metadata (RFC 9728).
func (s *Server) ResourceMetadata() map[string]any {
	return map[string]any{"resource": s.Resource(), "authorization_servers": []string{s.o.Issuer}, "scopes_supported": ScopeNames(),
		"bearer_methods_supported": []string{"header"}, "resource_name": "Pulse"}
}

// ServerMetadata is the authorization server metadata (RFC 8414).
func (s *Server) ServerMetadata() map[string]any {
	m := map[string]any{
		"issuer": s.o.Issuer, "authorization_endpoint": s.o.Issuer + PathAuthorize, "token_endpoint": s.o.Issuer + PathToken,
		"revocation_endpoint": s.o.Issuer + PathRevoke, "response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"},
		"grant_types_supported": []string{"authorization_code", "refresh_token"}, "code_challenge_methods_supported": []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"}, "revocation_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported": ScopeNames(), "authorization_response_iss_parameter_supported": true,
	}
	if s.o.Registration {
		m["registration_endpoint"] = s.o.Issuer + PathRegister
	}
	return m
}

func (h *handlers) resourceMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.s.ResourceMetadata())
}

func (h *handlers) serverMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.s.ServerMetadata())
}

func (h *handlers) register(w http.ResponseWriter, r *http.Request) {
	var in Registration
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeErr(w, oauthErr(http.StatusBadRequest, "invalid_client_metadata", "the body must be a JSON object"))
		return
	}
	out, e := h.s.Register(r.Context(), h.ip(r), in)
	if e != nil {
		writeErr(w, e)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// authorize starts the flow in the operator's browser: it stores the request and hands over to the dashboard's
// consent page, which asks for sign-in when needed.
func (h *handlers) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	to, e := h.s.Authorize(r.Context(), h.ip(r), AuthorizeParams{ResponseType: q.Get("response_type"), ClientID: q.Get("client_id"),
		RedirectURI: q.Get("redirect_uri"), Scope: q.Get("scope"), State: q.Get("state"), CodeChallenge: q.Get("code_challenge"),
		CodeChallengeMethod: q.Get("code_challenge_method"), Resource: q.Get("resource")})
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if e == nil {
		http.Redirect(w, r, to, http.StatusFound)
		return
	}
	// Said here, never redirected: see Authorize.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(e.Status)
	_, _ = w.Write([]byte(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<title>Pulse</title><body style="font-family:system-ui,sans-serif;max-width:32rem;margin:15vh auto;padding:0 1.5rem;line-height:1.5">` +
		`<h1 style="font-size:1.25rem">This app cannot be connected</h1><p>` + html.EscapeString(e.Description) +
		`.</p><p>Nothing was shared. Close this page and try again from the app.</p></body></html>`))
}

func (h *handlers) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") || r.ParseForm() != nil {
		writeErr(w, invalidRequest("send the parameters as application/x-www-form-urlencoded"))
		return
	}
	f := r.PostForm
	if r.Header.Get("Authorization") != "" || f.Get("client_secret") != "" {
		writeErr(w, oauthErr(http.StatusUnauthorized, "invalid_client", "this server has public clients only: send client_id without a secret"))
		return
	}
	out, e := h.s.Token(r.Context(), h.ip(r), TokenParams{GrantType: f.Get("grant_type"), Code: f.Get("code"), RedirectURI: f.Get("redirect_uri"),
		ClientID: f.Get("client_id"), CodeVerifier: f.Get("code_verifier"), RefreshToken: f.Get("refresh_token"), Resource: f.Get("resource"),
		Scope: f.Get("scope")})
	if e != nil {
		writeErr(w, e)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) revoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if r.ParseForm() == nil {
		h.s.Revoke(r.Context(), h.ip(r), r.PostForm.Get("token"))
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}
