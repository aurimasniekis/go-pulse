package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/oauth"
	"github.com/aurimasniekis/go-pulse/internal/rbac"
)

// MCPApps is the dashboard's MCP page: how to connect, and the apps that registered over OAuth with their
// connections.
type MCPApps struct {
	MCPEnabled          bool          `json:"mcp_enabled" doc:"The MCP endpoint is served"`
	OAuthEnabled        bool          `json:"oauth_enabled" doc:"Remote apps can connect with OAuth"`
	RegistrationEnabled bool          `json:"registration_enabled" doc:"Apps can register themselves (dynamic client registration)"`
	MCPURL              string        `json:"mcp_url" doc:"The URL to give an MCP app; empty without a public URL"`
	Scopes              []oauth.Scope `json:"scopes" doc:"What an app can ask for"`
	Apps                []oauth.App   `json:"apps"`
}

// MCPRequest is a pending connection request as the consent page shows it.
type MCPRequest struct {
	oauth.Request
	CanApprove bool `json:"can_approve" doc:"Whether you may approve it (approving needs clients.write)"`
}

type mcpRequestRef struct {
	Req string `json:"req" minLength:"20" maxLength:"100" doc:"The req parameter of the consent page"`
}

// MCPDecision tells the browser where to go after a decision.
type MCPDecision struct {
	RedirectTo string `json:"redirect_to" doc:"Send the browser here to return to the app"`
}

func errOAuthOff() error {
	return huma.Error404NotFound("OAuth for MCP apps is not enabled on this server")
}

func errRequestGone() error {
	return huma.Error404NotFound("this request has expired or was already decided; start again from the app")
}

func (d *Deps) mcpErr(op string, err error) error {
	var inv *oauth.InvalidError
	switch {
	case errors.Is(err, oauth.ErrNotFound):
		return errRequestGone()
	case errors.As(err, &inv):
		return huma.Error422UnprocessableEntity(inv.Msg)
	}
	return d.internalErr(op, err)
}

func registerMCPApps(api huma.API, d *Deps) {
	tags := []string{"mcp"}
	huma.Register(api, huma.Operation{OperationID: "list-mcp-apps", Method: http.MethodGet, Path: "/mcp/apps", Summary: "MCP settings and connected apps",
		Description: "Whether the MCP endpoint and OAuth are on, the URL to give an app, and the apps that registered with their active connections.", Tags: tags},
		func(ctx context.Context, _ *struct{}) (*struct{ Body MCPApps }, error) {
			out := MCPApps{MCPEnabled: d.MCP, OAuthEnabled: d.MCP && d.OAuth != nil, Scopes: oauth.Scopes, Apps: []oauth.App{}}
			if d.MCP && d.PublicURL != "" {
				out.MCPURL = d.PublicURL + MCPPath
			}
			if out.OAuthEnabled {
				out.RegistrationEnabled = d.OAuth.Registration()
				apps, err := d.OAuth.Apps(ctx)
				if err != nil {
					return nil, d.internalErr("list-mcp-apps", err)
				}
				out.Apps = apps
			}
			return &struct{ Body MCPApps }{out}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "get-mcp-request", Method: http.MethodGet, Path: "/mcp/requests", Summary: "Show an app's request to connect",
		Description: "What the consent page shows: which app asks, where the browser returns to, and what it asks for.", Tags: tags},
		func(ctx context.Context, in *struct {
			Req string `query:"req" required:"true" minLength:"20" maxLength:"100" doc:"The req parameter of the consent page"`
		}) (*struct{ Body MCPRequest }, error) {
			if !d.MCP || d.OAuth == nil {
				return nil, errOAuthOff()
			}
			r, err := d.OAuth.GetRequest(ctx, in.Req)
			if err != nil {
				return nil, d.mcpErr("get-mcp-request", err)
			}
			p := principalFrom(ctx)
			return &struct{ Body MCPRequest }{MCPRequest{Request: *r, CanApprove: p != nil && rbac.Has(p.User.Roles, rbac.ClientsWrite)}}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "approve-mcp-request", Method: http.MethodPost, Path: "/mcp/requests/approve", Summary: "Approve an app",
		Description: "Connects the app with exactly these grants, within the scopes it asked for. Needs a recent sign-in.", Tags: tags},
		func(ctx context.Context, in *struct {
			Body struct {
				Req    string           `json:"req" minLength:"20" maxLength:"100" doc:"The req parameter of the consent page"`
				Grants []natsauth.Grant `json:"grants" minItems:"1" maxItems:"32" doc:"subscribe grants (events:read) and state grants (states:read)"`
			}
		}) (*struct{ Body MCPDecision }, error) {
			if !d.MCP || d.OAuth == nil {
				return nil, errOAuthOff()
			}
			to, err := d.OAuth.Approve(ctx, in.Body.Req, principalFrom(ctx).User.ID, d.actor(ctx), in.Body.Grants)
			if err != nil {
				return nil, d.mcpErr("approve-mcp-request", err)
			}
			return &struct{ Body MCPDecision }{MCPDecision{RedirectTo: to}}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "deny-mcp-request", Method: http.MethodPost, Path: "/mcp/requests/deny", Summary: "Deny an app",
		Description: "The app is told the request was denied. Nothing is shared.", Tags: tags},
		func(ctx context.Context, in *struct{ Body mcpRequestRef }) (*struct{ Body MCPDecision }, error) {
			if !d.MCP || d.OAuth == nil {
				return nil, errOAuthOff()
			}
			to, err := d.OAuth.Deny(ctx, in.Body.Req, principalFrom(ctx).User.ID, d.actor(ctx))
			if err != nil {
				return nil, d.mcpErr("deny-mcp-request", err)
			}
			return &struct{ Body MCPDecision }{MCPDecision{RedirectTo: to}}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "revoke-mcp-connection", Method: http.MethodPost, Path: "/mcp/connections/{id}/revoke",
		Summary: "Disconnect an app", Description: "Ends the connection and its tokens at once. The app can ask to connect again.", Tags: tags,
		DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *struct {
			ID string `path:"id" pattern:"^[a-z0-9]{26}$"`
		}) (*struct{}, error) {
			if !d.MCP || d.OAuth == nil {
				return nil, errOAuthOff()
			}
			err := d.OAuth.RevokeGrant(ctx, in.ID, d.actor(ctx))
			if errors.Is(err, oauth.ErrNotFound) {
				return nil, huma.Error404NotFound("connection not found")
			}
			if err != nil {
				return nil, d.internalErr("revoke-mcp-connection", err)
			}
			return &struct{}{}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "delete-mcp-app", Method: http.MethodDelete, Path: "/mcp/apps/{id}", Summary: "Delete a registered app",
		Description: "Ends every connection of the app and removes its registration.", Tags: tags, DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *struct {
			ID string `path:"id" pattern:"^[a-z0-9]{26}$"`
		}) (*struct{}, error) {
			if !d.MCP || d.OAuth == nil {
				return nil, errOAuthOff()
			}
			err := d.OAuth.DeleteClient(ctx, in.ID, d.actor(ctx))
			if errors.Is(err, oauth.ErrNotFound) {
				return nil, huma.Error404NotFound("app not found")
			}
			if err != nil {
				return nil, d.internalErr("delete-mcp-app", err)
			}
			return &struct{}{}, nil
		})
}
