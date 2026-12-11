package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/states"
)

// StateReader answers state reads from the States engine's committed in-memory snapshot (states.Engine): a read never
// touches SQLite or NATS (docs/design/states.md §6.3).
type StateReader interface {
	Lookup(name string) (states.Entry, bool)
}

// StateDoc is a state as the public read API returns it (docs/design/states.md §6.1). It never carries the source
// subject, event ID, sequence or errors.
type StateDoc struct {
	Name      string          `json:"name"`
	Active    bool            `json:"active" doc:"Whether the state is set"`
	Value     json.RawMessage `json:"value" doc:"The state's current value (any JSON value)"`
	Since     time.Time       `json:"since,omitzero" doc:"When active last changed. Absent on public reads unless the state exposes times"`
	ChangedAt time.Time       `json:"changed_at,omitzero" doc:"When active or value last changed. Absent on public reads unless the state exposes times"`
	ExpiresAt time.Time       `json:"expires_at,omitzero" doc:"When the state clears without new events. Absent without a TTL, while cleared, and on public reads unless the state exposes times"`
	Enabled   bool            `json:"enabled" doc:"A disabled state keeps its last value"`
}

// Public state read limits (docs/design/states.md §6.3): requests without an Authorization header pass a dedicated
// per-IP bucket on top of the listener's.
const (
	stateReadRate  = 2
	stateReadBurst = 10
)

// errStateNotFound is the one 404 of the read API. Missing, protected, switched-off public states and states outside a
// valid token's grants all get these same bytes, so neither an anonymous caller nor a token holder learns which names
// exist. It never feeds the ban detector. It is a Problem rather than huma's error model, so its body carries no
// $schema link (which echoes the request's Host) and is the same bytes on every host.
func errStateNotFound() error {
	return &Problem{Status: http.StatusNotFound, Title: "Not Found", Detail: "state not found"}
}

// stateHeaders are set on every state read response, errors included (docs/design/states.md §6.4): no cache may keep a
// value (and serve a protected one to someone else).
var stateHeaders = [][2]string{
	{"Cache-Control", "no-store"},
	{"CDN-Cache-Control", "no-store"},
	{"Cloudflare-CDN-Cache-Control", "no-store"},
	{"Vary", "Authorization"},
	{"X-Content-Type-Options", "nosniff"},
	{"X-Robots-Tag", "noindex"},
}

type stateReadInput struct {
	Authorization string `header:"Authorization" doc:"Bearer pulse_… with a state grant matching the name; not needed for a public state"`
	IfNoneMatch   string `header:"If-None-Match"`
	Name          string `path:"name" doc:"The state name, e.g. car.driving"`
}

type stateDocOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   *StateDoc
}

type stateValueOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   json.RawMessage
}

// stateReads serves GET /states/{name} and /states/{name}/value on the public listener.
type stateReads struct {
	d      *Deps
	reader StateReader
	public bool // PULSE_STATES_PUBLIC: public states are served without a token
	limit  *ipLimiter
}

// read applies the read matrix (docs/design/states.md §6.3) and returns the document to serve. Without an
// Authorization header only a served public state is readable; any header is validated (401 and a ban feed when it is
// not a valid token); a valid token reads states its state grants match (with times) and served public states.
func (s *stateReads) read(ctx context.Context, authz, name string) (StateDoc, string, error) {
	var grants []natsauth.Grant
	if authz != "" {
		ip, _ := ctx.Value(clientIPKey{}).(string)
		t, err := s.d.Tokens.Authenticate(ctx, bearerOf(authz), ip)
		if err != nil {
			if s.d.OnAuthFailure != nil {
				s.d.OnAuthFailure(ip, "http_token")
			}
			metrics.StateReads.WithLabelValues("unauthorized").Inc()
			return StateDoc{}, "", unauthorized()
		}
		grants = t.Grants
	}
	doc, public, ok := s.resolve(grants, name)
	if !ok {
		metrics.StateReads.WithLabelValues("not_found").Inc()
		return StateDoc{}, "", errStateNotFound()
	}
	return doc, stateETag(doc, public), nil
}

// resolve is the read decision for a caller holding grants (none without a credential), shared by the HTTP reads and
// the MCP tools (ADR-0049): a state is readable when one of the grants' state patterns matches its name (with times),
// or when it is a public state the server serves (times only with public_times). public reports that the document was
// served as a public state. ok is false for a missing state and for one the caller may not read alike.
func (s *stateReads) resolve(grants []natsauth.Grant, name string) (doc StateDoc, public, ok bool) {
	var en states.Entry
	found := false
	if s.reader != nil {
		en, found = s.reader.Lookup(name)
	}
	// The grant match runs whether or not the state exists, so a read does the same work either way.
	allowed := natsauth.Allows(grants, natsauth.ActState, name)
	granted := found && allowed
	served := found && s.public && en.Visibility == states.Public
	if !granted && !served {
		return StateDoc{}, false, false
	}
	doc = StateDoc{Name: en.Name, Active: en.Active, Value: en.Value, Enabled: en.Enabled}
	if len(doc.Value) == 0 {
		doc.Value = json.RawMessage("null")
	}
	if granted || en.PublicTimes {
		doc.Since, doc.ChangedAt, doc.ExpiresAt = en.Since, en.ChangedAt, en.ExpiresAt
	}
	return doc, served && !granted, true
}

// stateETag hashes what the response exposes: the name, how it was served (public or protected), active, the value,
// enabled and the exposed times.
func stateETag(doc StateDoc, public bool) string {
	b, _ := json.Marshal(doc)
	h := sha256.New()
	if public {
		h.Write([]byte("public\n"))
	} else {
		h.Write([]byte("protected\n"))
	}
	h.Write(b)
	return `"` + base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:18]) + `"`
}

// etagMatches reports whether an If-None-Match header lists etag (weak comparison, RFC 9110 §13.1.2) or is "*".
func etagMatches(header, etag string) bool {
	for _, c := range strings.Split(header, ",") {
		c = strings.TrimPrefix(strings.TrimSpace(c), "W/")
		if c == "*" || c == etag {
			return true
		}
	}
	return false
}

// middleware sets the state headers on every response and applies the unauthenticated per-IP bucket.
func (s *stateReads) middleware(api huma.API) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		for _, h := range stateHeaders {
			ctx.SetHeader(h[0], h[1])
		}
		if ctx.Header("Authorization") == "" {
			r, _ := humago.Unwrap(ctx)
			if !s.limit.allow(s.d.clientIP(r)) {
				metrics.StateReads.WithLabelValues("rate_limited").Inc()
				ctx.SetHeader("Retry-After", "1")
				_ = huma.WriteErr(api, ctx, http.StatusTooManyRequests, "rate limited")
				return
			}
		}
		next(ctx)
	}
}

const stateReadDescription = "Without a token, only a public state is readable, and only when the server allows public states. " +
	"With a token, a state is readable when one of the token's state grants matches its name; public states need no grant. " +
	"A missing state, a protected state without a matching grant and a public state on a server that does not serve public " +
	"states all return the same 404. An invalid token gets 401. Requests without a token are rate limited per address " +
	"(2 per second, burst 10). Responses are never cached (no-store) and carry an ETag; send If-None-Match to get 304 " +
	"while the state is unchanged. The 200 document carries a `$schema` link like every other JSON response; it names the " +
	"request's host and is not a resource Pulse serves, so ignore it (the ETag does not depend on it)."

func registerStateReads(api huma.API, d *Deps) {
	s := &stateReads{d: d, reader: d.States, public: d.StatesPublic, limit: newIPLimiter(stateReadRate, stateReadBurst)}
	mw := huma.Middlewares{s.middleware(api)}
	sec := []map[string][]string{{}, {"bearer": {}}}
	errs := []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests}
	huma.Register(api, huma.Operation{OperationID: "read-state", Method: http.MethodGet, Path: "/states/{name}", Summary: "Read a state",
		Description: stateReadDescription, Tags: []string{"states"}, Security: sec, Middlewares: mw, Errors: errs},
		func(ctx context.Context, in *stateReadInput) (*stateDocOutput, error) {
			doc, etag, err := s.read(ctx, in.Authorization, in.Name)
			if err != nil {
				return nil, err
			}
			if in.IfNoneMatch != "" && etagMatches(in.IfNoneMatch, etag) {
				metrics.StateReads.WithLabelValues("not_modified").Inc()
				return &stateDocOutput{Status: http.StatusNotModified, ETag: etag}, nil
			}
			metrics.StateReads.WithLabelValues("ok").Inc()
			return &stateDocOutput{Status: http.StatusOK, ETag: etag, Body: &doc}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "read-state-value", Method: http.MethodGet, Path: "/states/{name}/value",
		Summary: "Read a state's value", Description: "Returns only the value as JSON (true, 3, {\"driving\":true}). " + stateReadDescription,
		Tags: []string{"states"}, Security: sec, Middlewares: mw, Errors: errs},
		func(ctx context.Context, in *stateReadInput) (*stateValueOutput, error) {
			doc, etag, err := s.read(ctx, in.Authorization, in.Name)
			if err != nil {
				return nil, err
			}
			if in.IfNoneMatch != "" && etagMatches(in.IfNoneMatch, etag) {
				metrics.StateReads.WithLabelValues("not_modified").Inc()
				return &stateValueOutput{Status: http.StatusNotModified, ETag: etag}, nil
			}
			metrics.StateReads.WithLabelValues("ok").Inc()
			return &stateValueOutput{Status: http.StatusOK, ETag: etag, Body: doc.Value}, nil
		})
}
