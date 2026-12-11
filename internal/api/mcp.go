package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/oauth"
	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// MCPPath is the streamable HTTP MCP endpoint on the public listener (ADR-0049).
const MCPPath = PublicPrefix + "/mcp"

// MCP tool call limits per identity (an HTTP token or an app's connection): 120 a minute with bursts of 60.
const (
	mcpCallRate  = 2
	mcpCallBurst = 60
)

// mcpIdentity is who calls the MCP endpoint: an HTTP token or an app's OAuth connection. Both carry Pulse grants,
// and every tool checks them with the same functions as the token API.
type mcpIdentity struct {
	via     string // "token" or "oauth"
	id      string // token ID or connection (grant) ID
	name    string // token name or the app's self-chosen name
	grants  []natsauth.Grant
	scope   string
	expires time.Time
	actor   audit.Actor
	tools   []string // the allowlist of the app or token; nil is every tool
}

type mcpIdentityKey struct{}

type mcpServer struct {
	d     *Deps
	reads *stateReads
	limit *ipLimiter
	srv   *sdk.Server
}

const mcpInstructions = "Pulse is an event bus. Events are stored on NATS subjects such as evt.<domain>.<entity>.<action>; states are named " +
	"values derived from events (for example car.driving). Your access is limited to the grants the operator gave you: call whoami first " +
	"to see them. Read with search_events (time ranges, filters, newest first), get_event, read_events, list_states and read_state; " +
	"publish_event needs a publish grant; list_streams, stream_stats, system_info, list_alerts and alert_history describe the server. " +
	"Results are small pages: follow next to continue. An operator may limit a connection to some of the tools: tools/list shows only those. " +
	"Every call is written to Pulse's audit log."

// mcpHandler serves MCP over streamable HTTP (stateless, JSON responses). A request needs Authorization: Bearer with
// an HTTP token or, when OAuth is on, an app's access token.
func (d *Deps) mcpHandler() http.Handler {
	m := &mcpServer{d: d, reads: &stateReads{d: d, reader: d.States, public: d.StatesPublic}, limit: newIPLimiter(mcpCallRate, mcpCallBurst)}
	m.srv = sdk.NewServer(&sdk.Implementation{Name: "pulse", Title: "Pulse", Version: d.Version}, &sdk.ServerOptions{Instructions: mcpInstructions})
	m.addTools()
	m.addEventTools()
	m.addSystemTools()
	m.addResources()
	m.addPrompts()
	m.srv.AddReceivingMiddleware(m.filterLists)
	stream := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return m.srv }, &sdk.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true,
		// The endpoint takes no ambient credentials (no cookies), only a bearer token, so a DNS-rebound page gains
		// nothing; the SDK's localhost check would refuse deployments behind a local reverse proxy.
		DisableLocalhostProtection: true,
	})
	// The SDK hands the verified identity to tool handlers as TokenInfo; authentication itself happened below.
	inner := auth.RequireBearerToken(func(_ context.Context, _ string, r *http.Request) (*auth.TokenInfo, error) {
		id, _ := r.Context().Value(mcpIdentityKey{}).(*mcpIdentity)
		if id == nil {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{Scopes: strings.Fields(id.scope), Extra: map[string]any{"identity": id}}, nil
	}, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(stream)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Protocol-Version, Mcp-Session-Id, Last-Event-ID")
		w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		id, err := m.authenticate(r)
		if err != nil {
			m.challenge(w, err)
			return
		}
		inner.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpIdentityKey{}, id)))
	})
}

var (
	errMCPNoToken  = errors.New("missing bearer token")
	errMCPBadToken = errors.New("invalid bearer token")
)

// authenticate resolves the bearer token. An invalid one feeds the ban detector, as on the token API.
func (m *mcpServer) authenticate(r *http.Request) (*mcpIdentity, error) {
	ctx := r.Context()
	ip, _ := ctx.Value(clientIPKey{}).(string)
	raw := bearerOf(r.Header.Get("Authorization"))
	if raw == "" {
		return nil, errMCPNoToken
	}
	// fail answers 401 invalid_token. feed adds the address to the ban detector's count: it is for a value that is no
	// credential at all (guessing), not for a known token that has expired, was replaced by a refresh or was revoked,
	// which a well-behaved app meets as a matter of routine.
	fail := func(feed bool) (*mcpIdentity, error) {
		if feed && m.d.OnAuthFailure != nil {
			m.d.OnAuthFailure(ip, "http_token")
		}
		return nil, errMCPBadToken
	}
	if oauth.IsToken(raw) {
		if m.d.OAuth == nil {
			return fail(true)
		}
		c, err := m.d.OAuth.Authenticate(ctx, raw, ip)
		if err != nil {
			return fail(errors.Is(err, oauth.ErrUnknownToken) || !errors.Is(err, oauth.ErrInvalidToken))
		}
		return &mcpIdentity{via: "oauth", id: c.GrantID, name: c.ClientName, grants: c.Grants, scope: c.Scope, expires: c.ExpiresAt,
			actor: oauth.Actor(c.GrantID, ip), tools: c.Tools}, nil
	}
	t, err := m.d.Tokens.Authenticate(ctx, raw, ip)
	if err != nil {
		return fail(true)
	}
	return &mcpIdentity{via: "token", id: t.ID, name: t.Name, grants: t.Grants, expires: t.ExpiresAt, actor: audit.Actor{Name: "token:" + t.Name, IP: ip},
		tools: t.MCPTools}, nil
}

// challenge answers 401 with a WWW-Authenticate header that, with OAuth on, names the protected resource metadata so an
// app can discover the authorization server (RFC 9728 `5.1).
func (m *mcpServer) challenge(w http.ResponseWriter, err error) {
	c := `Bearer realm="pulse"`
	if m.d.OAuth != nil {
		c += `, resource_metadata="` + m.d.OAuth.ResourceMetadataURL() + `"`
	}
	if errors.Is(err, errMCPBadToken) {
		c += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", c)
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(&Problem{Status: http.StatusUnauthorized, Title: "Unauthorized", Detail: err.Error()})
}

func identityOf(req *sdk.CallToolRequest) *mcpIdentity {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return nil
	}
	id, _ := req.Extra.TokenInfo.Extra["identity"].(*mcpIdentity)
	return id
}

// addTool registers a tool behind the per-identity rate limit, the identity's tool allowlist, the metrics and the audit
// log: every call writes one audit record (action mcp.call, target the tool) with the identity, the subject or state it
// named and the outcome. The allowlist is checked here, on every call, whether or not tools/list showed the tool.
func addTool[In any](m *mcpServer, t *sdk.Tool, target func(In) string, run func(context.Context, *mcpIdentity, In) (any, error)) {
	sdk.AddTool(m.srv, t, func(ctx context.Context, req *sdk.CallToolRequest, in In) (*sdk.CallToolResult, any, error) {
		id := identityOf(req)
		if id == nil {
			return nil, nil, errors.New("not authenticated")
		}
		var out any
		var err error
		outcome := "ok"
		switch {
		case !m.limit.allow(id.via + ":" + id.id):
			outcome, err = "rate_limited", errors.New("too many tool calls; wait a moment and try again")
		case !id.allows(t.Name):
			err = errToolNotAllowed(t.Name)
		default:
			out, err = run(ctx, id, in)
		}
		result, msg := audit.OK, ""
		if err != nil {
			msg = err.Error()
			var se huma.StatusError
			switch {
			case outcome == "rate_limited":
				result = audit.Denied
			case errors.As(err, &se) && (se.GetStatus() == http.StatusForbidden || se.GetStatus() == http.StatusUnauthorized):
				outcome, result = "denied", audit.Denied
			default:
				outcome, result = "error", audit.Error
			}
		}
		m.auditCall(ctx, id, t.Name, target(in), result, msg)
		metrics.MCPCalls.WithLabelValues(t.Name, outcome).Inc()
		if err != nil {
			return nil, nil, errors.New(msg)
		}
		return nil, out, nil
	})
}

// auditCall writes the mcp.call record of a tool call or resource read.
func (m *mcpServer) auditCall(ctx context.Context, id *mcpIdentity, tool, target, result, msg string) {
	details := map[string]any{"via": id.via, "tool": tool}
	if id.via == "oauth" {
		details["app"] = id.name
	} else {
		details["token_id"] = id.id
	}
	if target != "" {
		details["target"] = target
	}
	if msg != "" {
		details["error"] = msg
	}
	// The audit write uses its own context: a client that hangs up must not drop the record.
	if err := audit.Write(context.WithoutCancel(ctx), m.d.DB, id.actor, "mcp.call", tool, result, details); err != nil {
		m.d.log().Error("mcp audit", "err", err)
	}
}

func whoamiOf(id *mcpIdentity) map[string]any {
	out := map[string]any{"via": id.via, "name": id.name, "grants": id.grants}
	if id.scope != "" {
		out["scope"] = id.scope
	}
	if !id.expires.IsZero() {
		out["expires_at"] = id.expires
	}
	if id.tools != nil {
		out["tools"] = id.tools
	}
	return out
}

func readOnly(title string) *sdk.ToolAnnotations {
	f := false
	return &sdk.ToolAnnotations{Title: title, ReadOnlyHint: true, OpenWorldHint: &f}
}

// WhoamiInput takes no arguments.
type WhoamiInput struct{}

// ListStatesInput filters list_states.
type ListStatesInput struct {
	Prefix string `json:"prefix,omitempty" jsonschema:"Only states whose name starts with this text"`
}

// ReadStateInput names a state.
type ReadStateInput struct {
	Name   string `json:"name" jsonschema:"The state name, for example car.driving"`
	Verify bool   `json:"verify,omitempty" jsonschema:"Also return the state's latest change event with its signature check (needs a subscribe grant on evt.pulse.state.changed.<name>)"`
}

// ReadEventsInput is a replay request.
type ReadEventsInput struct {
	Subject string `json:"subject" jsonschema:"Subject or pattern to read, for example evt.home.door.> ; must be covered by one of your subscribe grants"`
	Since   string `json:"since,omitempty" jsonschema:"Start at this time (RFC 3339)"`
	Until   string `json:"until,omitempty" jsonschema:"Stop at this time (RFC 3339, inclusive)"`
	Seq     uint64 `json:"seq,omitempty" jsonschema:"Start at this stream sequence"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Events per page, 1 to 50 (default 20)"`
	Cursor  string `json:"cursor,omitempty" jsonschema:"The next value of the previous page"`
}

// maxListedStates bounds list_states.
const maxListedStates = 200

// stateLister is implemented by the States engine; list_states needs every committed state.
type stateLister interface{ Entries() []states.Entry }

func (m *mcpServer) addTools() {
	addTool(m, &sdk.Tool{Name: "whoami", Description: "Describe this connection: who it is and the grants that limit what it may read.",
		Annotations: readOnly("Who am I")}, func(WhoamiInput) string { return "" },
		func(_ context.Context, id *mcpIdentity, _ WhoamiInput) (any, error) {
			return whoamiOf(id), nil
		})
	addTool(m, &sdk.Tool{Name: "list_states", Description: "List the states this connection may read (its state grants, and public states when the server serves them), " +
		"with their current values. At most 200.", Annotations: readOnly("List states")},
		func(in ListStatesInput) string { return in.Prefix },
		func(_ context.Context, id *mcpIdentity, in ListStatesInput) (any, error) {
			return m.listStates(id, in.Prefix), nil
		})
	addTool(m, &sdk.Tool{Name: "read_state", Description: "Read one state's current value. Needs a state grant matching the name (or a public state). " +
		"A missing state and one you may not read give the same 'state not found'.", Annotations: readOnly("Read a state")},
		func(in ReadStateInput) string { return in.Name },
		func(ctx context.Context, id *mcpIdentity, in ReadStateInput) (any, error) {
			doc, _, ok := m.reads.resolve(id.grants, in.Name)
			if !ok {
				return nil, errStateNotFound()
			}
			if !in.Verify {
				return doc, nil
			}
			return m.withLastChange(ctx, id, doc)
		})
	addTool(m, &sdk.Tool{Name: "read_events", Description: "Read stored events on a subject, oldest first, from since or seq. Needs a subscribe grant covering the subject. " +
		"Page with cursor.", Annotations: readOnly("Read events")},
		func(in ReadEventsInput) string { return in.Subject },
		func(ctx context.Context, id *mcpIdentity, in ReadEventsInput) (any, error) {
			if in.Subject == "" || len(in.Subject) > 256 {
				return nil, huma.Error422UnprocessableEntity("subject is required (at most 256 characters)")
			}
			if err := checkGrant(id.grants, natsauth.ActSubscribe, in.Subject); err != nil {
				return nil, err
			}
			p := replayParams{Subject: in.Subject, Seq: in.Seq, Limit: in.Limit, Cursor: in.Cursor}
			if p.Limit <= 0 {
				p.Limit = 20
			}
			if p.Limit > 50 || len(p.Cursor) > 512 {
				return nil, huma.Error422UnprocessableEntity("limit is at most 50 and cursor at most 512 characters")
			}
			for _, t := range []struct {
				s   string
				dst *time.Time
			}{{in.Since, &p.Since}, {in.Until, &p.Until}} {
				if t.s == "" {
					continue
				}
				v, err := time.Parse(time.RFC3339, t.s)
				if err != nil {
					return nil, huma.Error422UnprocessableEntity("since and until are RFC 3339 times")
				}
				*t.dst = v
			}
			return m.d.replay(ctx, p)
		})
}

// withLastChange returns a state with its latest change event, whose signature pulsed's keys check (verified). The event is
// an event like any other: it needs a subscribe grant covering its subject, and without one only the state is returned.
func (m *mcpServer) withLastChange(ctx context.Context, id *mcpIdentity, doc StateDoc) (any, error) {
	subject := statesig.EventPrefix + doc.Name
	out := map[string]any{"state": doc}
	if !natsauth.Allows(id.grants, natsauth.ActSubscribe, subject) {
		out["last_change_note"] = "no subscribe grant for " + subject + ": the signed change event is not shown"
		return out, nil
	}
	res, err := m.d.Query.Run(ctx, query.Request{Stream: streams.Events, Subjects: []string{subject}, Dir: query.Backward, Limit: 1})
	if err != nil {
		return nil, mapQueryErr(m.d, "mcp read_state", err)
	}
	if len(res.Messages) == 0 {
		if res.Partial {
			out["last_change_note"] = "the search budget ran out before a change event was found (partial scan): one may still exist, so this is not proof the state has no signed change; search_events on " + subject + " can look further"
		} else {
			out["last_change_note"] = "no change event is stored for this state"
		}
		return out, nil
	}
	out["last_change"] = m.d.mcpEvent(res.Messages[0], mcpEventDataBytes)
	return out, nil
}

// listStates is list_states and the pulse://states resource: the committed states the identity may read, at most 200.
func (m *mcpServer) listStates(id *mcpIdentity, prefix string) map[string]any {
	l, ok := m.reads.reader.(stateLister)
	out := []StateDoc{}
	if ok {
		for _, en := range l.Entries() {
			if !strings.HasPrefix(en.Name, prefix) {
				continue
			}
			if doc, _, ok := m.reads.resolve(id.grants, en.Name); ok {
				out = append(out, doc)
			}
		}
	}
	slices.SortFunc(out, func(a, b StateDoc) int { return strings.Compare(a.Name, b.Name) })
	truncated := len(out) > maxListedStates
	if truncated {
		out = out[:maxListedStates]
	}
	return map[string]any{"states": out, "truncated": truncated}
}
