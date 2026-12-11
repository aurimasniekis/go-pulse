package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/danielgtaylor/huma/v2"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/oauth"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// Per-app MCP tool allowlists and prompts (ADR-0055). An allowlist narrows what an app (an OAuth client) or an HTTP token
// may list and call; it never widens anything, since every tool still checks the identity's grants. The default, no
// allowlist, is every tool.

// MCPToolInfo describes one MCP tool for the dashboard.
type MCPToolInfo struct {
	Name  string `json:"name"`
	Does  string `json:"does" doc:"What it does"`
	Needs string `json:"needs" doc:"The grant it needs"`
}

// mcpToolCatalog lists every tool the MCP server registers (TestMCPToolCatalog keeps the two in step). Allowlists may name
// only these.
var mcpToolCatalog = []MCPToolInfo{
	{Name: "whoami", Does: "The connection and its grants", Needs: "nothing"},
	{Name: "system_info", Does: "Version, readiness and uptime", Needs: "nothing"},
	{Name: "search_events", Does: "Events in a time range, with filters", Needs: "subscribe grant covering the subject"},
	{Name: "get_event", Does: "One event with its payload", Needs: "subscribe grant covering its subject"},
	{Name: "read_events", Does: "Replay events from a time or sequence", Needs: "subscribe grant covering the subject"},
	{Name: "publish_event", Does: "Publish one event", Needs: "publish grant covering the subject"},
	{Name: "list_states", Does: "States and their values", Needs: "state grants (or public states)"},
	{Name: "read_state", Does: "One state, optionally with its signed change", Needs: "state grant; subscribe grant for the signed change"},
	{Name: "list_streams", Does: "Streams you may read, with totals", Needs: "any subscribe grant"},
	{Name: "stream_stats", Does: "Overview of a stream and disk outlook", Needs: "subscribe grant on the stream"},
	{Name: "list_alerts", Does: "Alert rules and what fires", Needs: "subscribe grant on " + alertsSubject},
	{Name: "alert_history", Does: "Firing and resolved transitions", Needs: "subscribe grant on " + alertsSubject},
}

func isMCPTool(name string) bool {
	return slices.ContainsFunc(mcpToolCatalog, func(t MCPToolInfo) bool { return t.Name == name })
}

// checkToolAccess validates an allowlist from the dashboard and returns it normalized (sorted, without duplicates).
func checkToolAccess(a oauth.ToolAccess) (oauth.ToolAccess, error) {
	if a.All {
		if len(a.Tools) > 0 {
			return a, huma.Error422UnprocessableEntity("choose either every tool or a list of tools, not both")
		}
		return oauth.ToolAccess{All: true}, nil
	}
	if len(a.Tools) == 0 {
		return a, huma.Error422UnprocessableEntity("choose at least one tool, or allow every tool")
	}
	out := make([]string, 0, len(a.Tools))
	for _, n := range a.Tools {
		if !isMCPTool(n) {
			return a, huma.Error422UnprocessableEntity(fmt.Sprintf("%q is not an MCP tool", n))
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return oauth.ToolAccess{Tools: out}, nil
}

// allows reports whether the identity's allowlist lets it use a tool. nil is every tool.
func (id *mcpIdentity) allows(tool string) bool {
	return id.tools == nil || slices.Contains(id.tools, tool)
}

// errToolNotAllowed is the answer to a call of a tool outside the allowlist. It is a 403, so the audit record says denied.
func errToolNotAllowed(tool string) error {
	return huma.Error403Forbidden("this connection may not use the tool " + tool + ": an operator limited the tools it may call")
}

// resourceTool is the tool whose answer a resource returns; a resource is offered only to identities that may call it.
var resourceTool = map[string]string{"pulse://whoami": "whoami", "pulse://states": "list_states"}

func identityFromExtra(ex *sdk.RequestExtra) *mcpIdentity {
	if ex == nil || ex.TokenInfo == nil {
		return nil
	}
	id, _ := ex.TokenInfo.Extra["identity"].(*mcpIdentity)
	return id
}

// filterLists hides what an allowlist leaves out from tools/list, prompts/list and resources/list. Calls are refused
// where they are handled (addTool, the resource and prompt handlers), so a hidden tool cannot be called by name either.
func (m *mcpServer) filterLists(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil || req == nil {
			return res, err
		}
		id := identityFromExtra(req.GetExtra())
		if id == nil || id.tools == nil {
			return res, err
		}
		switch r := res.(type) {
		case *sdk.ListToolsResult:
			r.Tools = slices.DeleteFunc(slices.Clone(r.Tools), func(t *sdk.Tool) bool { return !id.allows(t.Name) })
		case *sdk.ListPromptsResult:
			r.Prompts = slices.DeleteFunc(slices.Clone(r.Prompts), func(p *sdk.Prompt) bool { return !promptAllowed(id, p.Name) })
		case *sdk.ListResourcesResult:
			r.Resources = slices.DeleteFunc(slices.Clone(r.Resources), func(x *sdk.Resource) bool {
				t, ok := resourceTool[x.URI]
				return ok && !id.allows(t)
			})
		}
		return res, err
	}
}

// ---------- prompts ----------

// MCPPromptInfo describes one MCP prompt for the dashboard.
type MCPPromptInfo struct {
	Name  string   `json:"name"`
	Title string   `json:"title"`
	Tools []string `json:"tools" doc:"The tools it uses; an app sees it only if it may call all of them"`
}

// mcpPrompt is a prompt template: the tools it tells the model to use and the text it builds.
type mcpPrompt struct {
	prompt *sdk.Prompt
	tools  []string
	target string // the argument the audit record names
	build  func(id *mcpIdentity, args map[string]string, now time.Time) (string, error)
}

const maxPromptArg = 256

// promptArg reads one argument: plain text, no control characters, at most 256 bytes.
func promptArg(args map[string]string, name string, required bool) (string, error) {
	v := strings.TrimSpace(args[name])
	if v == "" {
		if required {
			return "", fmt.Errorf("the argument %s is required", name)
		}
		return "", nil
	}
	if len(v) > maxPromptArg || strings.ContainsFunc(v, func(r rune) bool { return unicode.IsControl(r) || r == '`' }) {
		return "", fmt.Errorf("the argument %s must be plain text of at most %d characters", name, maxPromptArg)
	}
	return v, nil
}

// promptTime reads an optional RFC 3339 argument, or returns def.
func promptTime(args map[string]string, name string, def time.Time) (time.Time, error) {
	v, err := promptArg(args, name, false)
	if err != nil || v == "" {
		return def, err
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return def, fmt.Errorf("the argument %s is an RFC 3339 time, for example 2026-12-01T00:00:00Z", name)
	}
	return t.UTC(), nil
}

func rfc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

var mcpPrompts = []mcpPrompt{
	{
		prompt: &sdk.Prompt{Name: "summarize_events", Title: "Summarise events on a subject",
			Description: "Summarise the events on a subject since a time: counts by type, first and last, anything unusual.",
			Arguments: []*sdk.PromptArgument{
				{Name: "subject", Title: "Subject", Description: "Subject or pattern, for example evt.home.>", Required: true},
				{Name: "since", Title: "Since", Description: "RFC 3339 start time (default: 24 hours ago)"},
				{Name: "until", Title: "Until", Description: "RFC 3339 end time (default: now)"},
			}},
		tools:  []string{"search_events"},
		target: "subject",
		build: func(_ *mcpIdentity, args map[string]string, now time.Time) (string, error) {
			subject, err := promptArg(args, "subject", true)
			if err != nil {
				return "", err
			}
			since, err := promptTime(args, "since", now.Add(-24*time.Hour))
			if err != nil {
				return "", err
			}
			until, err := promptTime(args, "until", time.Time{})
			if err != nil {
				return "", err
			}
			call := fmt.Sprintf("subject %q, since %q", subject, rfc(since))
			end := "now"
			if !until.IsZero() {
				call += fmt.Sprintf(", until %q", rfc(until))
				end = rfc(until)
			}
			return fmt.Sprintf("Summarise the events stored in Pulse on the subject %s from %s to %s.\n\n"+
				"1. Call search_events with %s and limit 50. Follow next for at most four more pages; if there are still more, say that the "+
				"summary covers only the newest events you read.\n"+
				"2. Group the events by type and by subject, with a count and the first and last time of each group.\n"+
				"3. Point out anything unusual: bursts, long gaps, errors or unexpected values in the payloads.\n\n"+
				"Base the summary only on what search_events returns. If it reports a missing subscribe grant, say that this connection may "+
				"not read the subject and stop. If a page says the search was partial, say the summary may be incomplete.",
				subject, rfc(since), end, call), nil
		},
	},
	{
		prompt: &sdk.Prompt{Name: "state_changes_today", Title: "What changed in a state today",
			Description: "The changes of one state since midnight (UTC) or a given time, in order, with its current value.",
			Arguments: []*sdk.PromptArgument{
				{Name: "name", Title: "State", Description: "The state name, for example car.driving", Required: true},
				{Name: "since", Title: "Since", Description: "RFC 3339 start time (default: today 00:00 UTC)"},
			}},
		tools:  []string{"read_state", "search_events"},
		target: "name",
		build: func(_ *mcpIdentity, args map[string]string, now time.Time) (string, error) {
			name, err := promptArg(args, "name", true)
			if err != nil {
				return "", err
			}
			y, mo, d := now.UTC().Date()
			since, err := promptTime(args, "since", time.Date(y, mo, d, 0, 0, 0, 0, time.UTC))
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Explain what happened to the Pulse state %s since %s.\n\n"+
				"1. Call read_state with name %q and verify true: its current value and its latest signed change.\n"+
				"2. Call search_events with subject %q, since %q, oldest_first true and limit 50, following next while there are more pages. "+
				"Each event is one change of the state.\n"+
				"3. Tell the story in order: each change with its time and its new value, how long each value held, and the current value. "+
				"Say whether the change events are verified (signed by Pulse); do not rely on one whose verified field is false.\n\n"+
				"If read_state says the state is not found, it either does not exist or this connection may not read it: say so. If "+
				"search_events reports a missing subscribe grant, explain from the current value alone.",
				name, rfc(since), name, statesig.EventPrefix+name, rfc(since)), nil
		},
	},
	{
		prompt: &sdk.Prompt{Name: "explain_alert", Title: "Explain an alert",
			Description: "Why an alert rule fires (or the alerts firing now): what it watches, since when, how often, what to check.",
			Arguments: []*sdk.PromptArgument{
				{Name: "rule", Title: "Rule", Description: "The rule's id or name (default: every alert pending or firing now)"},
			}},
		tools:  []string{"list_alerts", "alert_history"},
		target: "rule",
		build: func(id *mcpIdentity, args map[string]string, _ time.Time) (string, error) {
			rule, err := promptArg(args, "rule", false)
			if err != nil {
				return "", err
			}
			what, find, hist := "the alerts that are pending or firing now", "", "for the recent transitions of those rules"
			if rule != "" {
				what = fmt.Sprintf("the alert rule %q", rule)
				find = fmt.Sprintf(" Find the rule whose id or name is %q.", rule)
				hist = "with that rule's id for its recent transitions"
			}
			text := fmt.Sprintf("Explain %s in Pulse.\n\n"+
				"1. Call list_alerts for the rules and the instances that are pending or firing now.%s\n"+
				"2. Call alert_history %s (firing and resolved).\n"+
				"3. Explain in plain words what the rule watches, whether and why it fires now, since when, how often it fired recently, "+
				"and what to check next.", what, find, hist)
			if id.allows("search_events") {
				text += " If the rule watches a subject this connection may read, search_events around the time it fired shows the events behind it."
			}
			return text + "\n\nIf list_alerts reports a missing subscribe grant, say that this connection may not read alerts and stop.", nil
		},
	},
}

func findPrompt(name string) *mcpPrompt {
	for i := range mcpPrompts {
		if mcpPrompts[i].prompt.Name == name {
			return &mcpPrompts[i]
		}
	}
	return nil
}

// promptAllowed: a prompt is offered only to an identity that may call every tool it uses.
func promptAllowed(id *mcpIdentity, name string) bool {
	p := findPrompt(name)
	if p == nil {
		return false
	}
	for _, t := range p.tools {
		if !id.allows(t) {
			return false
		}
	}
	return true
}

func mcpPromptCatalog() []MCPPromptInfo {
	out := make([]MCPPromptInfo, len(mcpPrompts))
	for i, p := range mcpPrompts {
		out[i] = MCPPromptInfo{Name: p.prompt.Name, Title: p.prompt.Title, Tools: p.tools}
	}
	return out
}

// addPrompts registers the prompts. A prompts/get takes the identity, the per-identity rate limit and an audit record
// (mcp.call, tool prompt:<name>) like a tool call, and is refused when the allowlist leaves out a tool the prompt uses.
// A prompt only returns text: whatever the model then does is a tool call with its own checks.
func (m *mcpServer) addPrompts() {
	for i := range mcpPrompts {
		p := &mcpPrompts[i]
		label := "prompt:" + p.prompt.Name
		m.srv.AddPrompt(p.prompt, func(ctx context.Context, req *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
			var id *mcpIdentity
			if req != nil {
				id = identityFromExtra(req.Extra)
			}
			if id == nil {
				return nil, errors.New("not authenticated")
			}
			var args map[string]string
			if req.Params != nil {
				args = req.Params.Arguments
			}
			target, _ := promptArg(args, p.target, false)
			var text string
			var err error
			result, outcome := audit.OK, "ok"
			switch {
			case !m.limit.allow(id.via + ":" + id.id):
				result, outcome, err = audit.Denied, "rate_limited", errors.New("too many tool calls; wait a moment and try again")
			case !promptAllowed(id, p.prompt.Name):
				result, outcome = audit.Denied, "denied"
				err = errors.New("this connection may not use the prompt " + p.prompt.Name + ": it needs the tools " + strings.Join(p.tools, ", "))
			default:
				if text, err = p.build(id, args, time.Now()); err != nil {
					result, outcome = audit.Error, "error"
				}
			}
			msg := ""
			if err != nil {
				msg = err.Error()
			}
			m.auditCall(ctx, id, label, target, result, msg)
			metrics.MCPCalls.WithLabelValues(label, outcome).Inc()
			if err != nil {
				return nil, err
			}
			return &sdk.GetPromptResult{Description: p.prompt.Description,
				Messages: []*sdk.PromptMessage{{Role: "user", Content: &sdk.TextContent{Text: text}}}}, nil
		})
	}
}
