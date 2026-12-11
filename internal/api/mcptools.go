package api

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/aurimasniekis/go-pulse/internal/alerts"
	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/metrics"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/tokens"
)

// Size limits of the MCP tools, chosen for an LLM's context: a page is at most 50 events of at most 1 KiB of payload
// each (about 60 KB with the envelope), and one event read on its own carries at most 64 KiB.
const (
	mcpMaxPage         = 50
	mcpDefaultPage     = 20
	mcpEventDataBytes  = 1024
	mcpGetEventBytes   = 64 << 10
	mcpPublishBytes    = 64 << 10
	mcpMaxAlertRules   = 100
	mcpMaxAlertHistory = 50
)

// alertsSubject is the subscribe grant that lets an identity read the alert tools: the subject pulsed publishes alert
// notifications on, which an operator may grant to apps like any other subscribe subject.
const alertsSubject = natsauth.ReservedAlertEvents

// MCPEvent is an event as the tools return it: the envelope fields, without the raw headers, and a payload cut to a size
// an LLM can read.
type MCPEvent struct {
	Stream        string     `json:"stream"`
	Seq           uint64     `json:"seq"`
	Subject       string     `json:"subject"`
	StreamTime    time.Time  `json:"stream_time" jsonschema:"When Pulse stored the event"`
	ID            string     `json:"id,omitempty"`
	Type          string     `json:"type,omitempty"`
	Source        string     `json:"source,omitempty"`
	ContentType   string     `json:"content_type,omitempty"`
	EventTime     *time.Time `json:"event_time,omitempty" jsonschema:"The event's own ce-time"`
	Size          int        `json:"size" jsonschema:"Stored size in bytes"`
	Data          string     `json:"data"`
	Encoding      string     `json:"encoding" jsonschema:"utf8 or base64"`
	DataTruncated bool       `json:"data_truncated,omitempty" jsonschema:"The payload was cut; get_event returns more of it"`
	Undecodable   bool       `json:"undecodable,omitempty" jsonschema:"A placeholder: this event's stored header block is malformed, so only its sequence, subject, time and size are known"`
	Verified      *bool      `json:"verified,omitempty" jsonschema:"State change events only: whether pulsed's signature verified. Do not rely on an unverified one"`
}

// mcpEvent converts a stored event, cutting its payload to max bytes.
func (d *Deps) mcpEvent(m query.Message, max int) MCPEvent {
	dto := d.eventDTO(m)
	e := MCPEvent{Stream: dto.Stream, Seq: dto.Seq, Subject: dto.Subject, StreamTime: dto.StreamTime, ID: dto.ID, Type: dto.Type, Source: dto.Source,
		ContentType: dto.ContentType, EventTime: dto.EventTime, Size: dto.Size, Data: dto.Data, Encoding: dto.Encoding, Verified: dto.Verified,
		Undecodable: dto.Undecodable}
	if len(e.Data) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(e.Data[cut]) {
			cut--
		}
		e.Data, e.DataTruncated = e.Data[:cut], true
	}
	return e
}

// SearchEventsInput is a search of the stored events.
type SearchEventsInput struct {
	Subject   string `json:"subject" jsonschema:"Subject or pattern to search, for example evt.home.> ; must be covered by one of your subscribe grants"`
	Since     string `json:"since,omitempty" jsonschema:"Only events stored at or after this time (RFC 3339)"`
	Until     string `json:"until,omitempty" jsonschema:"Only events stored at or before this time (RFC 3339)"`
	Oldest    bool   `json:"oldest_first,omitempty" jsonschema:"Read from the start of the range (default: newest first)"`
	Type      string `json:"type,omitempty" jsonschema:"Exact event type (ce-type)"`
	Contains  string `json:"contains,omitempty" jsonschema:"Payload contains this text"`
	JSONPath  string `json:"json_path,omitempty" jsonschema:"Dot path into a JSON payload, with json_value"`
	JSONValue string `json:"json_value,omitempty" jsonschema:"The value at json_path"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Events per page, 1 to 50 (default 20)"`
	Cursor    string `json:"cursor,omitempty" jsonschema:"The next value of the previous page"`
}

// SearchEventsOutput is a page of events.
type SearchEventsOutput struct {
	Events  []MCPEvent `json:"events"`
	Next    string     `json:"next,omitempty" jsonschema:"Pass as cursor for the next page; absent at the end"`
	Partial bool       `json:"partial" jsonschema:"The scan budget ran out before the page filled; continue with next"`
	Scanned int        `json:"scanned" jsonschema:"Events looked at to fill this page"`
}

// GetEventInput names one stored event.
type GetEventInput struct {
	Seq      uint64 `json:"seq" jsonschema:"The event's stream sequence number, as search_events shows it"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"Payload bytes to return, 1 to 65536 (default 16384)"`
}

// PublishEventInput is an event to publish.
type PublishEventInput struct {
	Subject     string `json:"subject" jsonschema:"evt.<domain>.<entity>.<action>[.<key>]; must be covered by one of your publish grants"`
	Data        string `json:"data,omitempty" jsonschema:"The payload as text, up to 64 KiB; JSON is stored as JSON"`
	Type        string `json:"type,omitempty" jsonschema:"Event type (ce-type)"`
	Source      string `json:"source,omitempty" jsonschema:"Event source (ce-source); default mcp:<your name>"`
	ID          string `json:"id,omitempty" jsonschema:"Idempotency key: publishing the same id again within 2 minutes stores nothing new"`
	ContentType string `json:"content_type,omitempty" jsonschema:"Default application/json for valid JSON, otherwise text/plain"`
}

// StreamInfoInput names a stream.
type StreamInfoInput struct {
	Stream string `json:"stream,omitempty" jsonschema:"Stream name (default EVENTS)"`
}

// AlertHistoryInput pages alert transitions.
type AlertHistoryInput struct {
	Rule     string `json:"rule,omitempty" jsonschema:"Only this rule (an id from list_alerts)"`
	BeforeID int64  `json:"before_id,omitempty" jsonschema:"Pass the last id of the previous page to continue"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Entries per page, 1 to 50 (default 20)"`
}

// parseRFC3339 reads an optional time argument.
func parseRFC3339(name, s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, huma.Error422UnprocessableEntity(name + " is an RFC 3339 time, for example 2026-12-01T00:00:00Z")
	}
	return v, nil
}

func pageLimit(n int) (int, error) {
	if n == 0 {
		return mcpDefaultPage, nil
	}
	if n < 0 || n > mcpMaxPage {
		return 0, huma.Error422UnprocessableEntity("limit is 1 to 50")
	}
	return n, nil
}

// errEventNotFound is the one answer for a missing event and one the caller's grants do not cover.
func errEventNotFound() error { return huma.Error404NotFound("event not found") }

// subscribeStreams lists the streams the identity may read: those its subscribe (or durable) grants name, EVENTS by default.
func subscribeStreams(grants []natsauth.Grant) []string {
	var out []string
	for _, g := range grants {
		if g.Action != natsauth.ActSubscribe && g.Action != natsauth.ActDurable {
			continue
		}
		s := g.Stream
		if s == "" {
			s = natsauth.DefaultStream
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func noGrant(what string) error {
	return huma.Error403Forbidden("no subscribe grant: " + what + " needs one")
}

func (m *mcpServer) addEventTools() {
	addTool(m, &sdk.Tool{Name: "search_events", Description: "Search stored events on a subject within a time range, newest first by default, with optional " +
		"type, text and JSON field filters. Needs a subscribe grant covering the subject. Payloads are cut at 1 KiB (data_truncated); get_event returns more. " +
		"Page with next.", Annotations: readOnly("Search events")},
		func(in SearchEventsInput) string { return in.Subject },
		func(ctx context.Context, id *mcpIdentity, in SearchEventsInput) (any, error) {
			if in.Subject == "" || len(in.Subject) > 256 {
				return nil, huma.Error422UnprocessableEntity("subject is required (at most 256 characters)")
			}
			if err := checkGrant(id.grants, natsauth.ActSubscribe, in.Subject); err != nil {
				return nil, err
			}
			limit, err := pageLimit(in.Limit)
			if err != nil {
				return nil, err
			}
			if len(in.Cursor) > 512 || len(in.Contains) > 256 || len(in.JSONPath) > 256 || len(in.JSONValue) > 256 || len(in.Type) > 256 {
				return nil, huma.Error422UnprocessableEntity("a filter or the cursor is too long (at most 256 and 512 characters)")
			}
			if (in.JSONPath == "") != (in.JSONValue == "") {
				return nil, huma.Error422UnprocessableEntity("json_path and json_value go together")
			}
			since, err := parseRFC3339("since", in.Since)
			if err != nil {
				return nil, err
			}
			until, err := parseRFC3339("until", in.Until)
			if err != nil {
				return nil, err
			}
			if !since.IsZero() && !until.IsZero() && since.After(until) {
				return nil, huma.Error422UnprocessableEntity("since is after until")
			}
			dir := query.Backward
			if in.Oldest {
				dir = query.Forward
			}
			res, err := m.d.Query.Run(ctx, query.Request{Stream: streams.Events, Subjects: []string{in.Subject}, Dir: dir, StartTime: since, EndTime: until,
				Limit: limit, Type: in.Type, Contains: in.Contains, JSONPath: in.JSONPath, JSONValue: in.JSONValue, Cursor: in.Cursor})
			if err != nil {
				return nil, mapQueryErr(m.d, "mcp search_events", err)
			}
			out := SearchEventsOutput{Events: make([]MCPEvent, 0, len(res.Messages)), Next: res.Next, Partial: res.Partial, Scanned: res.Scanned}
			for _, msg := range res.Messages {
				out.Events = append(out.Events, m.d.mcpEvent(msg, mcpEventDataBytes))
			}
			return out, nil
		})
	addTool(m, &sdk.Tool{Name: "get_event", Description: "Read one stored event by its sequence number (from search_events), with up to 64 KiB of its payload. " +
		"Needs a subscribe grant covering its subject; a missing event and one you may not read give the same 'event not found'.",
		Annotations: readOnly("Get an event")},
		func(in GetEventInput) string { return strconv.FormatUint(in.Seq, 10) },
		func(ctx context.Context, id *mcpIdentity, in GetEventInput) (any, error) {
			if in.Seq == 0 {
				return nil, huma.Error422UnprocessableEntity("seq is required")
			}
			if in.MaxBytes == 0 {
				in.MaxBytes = 16 << 10
			}
			if in.MaxBytes < 0 || in.MaxBytes > mcpGetEventBytes {
				return nil, huma.Error422UnprocessableEntity("max_bytes is 1 to 65536")
			}
			// Nothing is read before the identity holds some subscribe grant, so a caller without one learns nothing.
			if !slices.Contains(subscribeStreams(id.grants), streams.Events) {
				return nil, errEventNotFound()
			}
			s, err := m.d.JS.Stream(ctx, streams.Events)
			if err != nil {
				return nil, mapQueryErr(m.d, "mcp get_event", err)
			}
			raw, err := s.GetMsg(ctx, in.Seq)
			// An event whose header block cannot be read has no subject to check the grants against: it answers like a missing one.
			if errors.Is(err, jetstream.ErrMsgNotFound) || errors.Is(query.WrapReadErr(err), query.ErrUndecodable) {
				return nil, errEventNotFound()
			}
			if err != nil {
				return nil, mapQueryErr(m.d, "mcp get_event", err)
			}
			subject, seq, ts := query.StoredMeta(raw)
			if !natsauth.Allows(id.grants, natsauth.ActSubscribe, subject) {
				return nil, errEventNotFound()
			}
			query.StripReadHeaders(raw.Header)
			return m.d.mcpEvent(query.Message{Stream: streams.Events, Seq: seq, Subject: subject, Time: ts.UTC(), Headers: raw.Header, Data: raw.Data,
				Size: query.MessageSize(subject, raw.Header, raw.Data)}, in.MaxBytes), nil
		})
	addTool(m, &sdk.Tool{Name: "publish_event", Description: "Publish one event into the EVENTS stream. Needs a publish grant covering the subject; subjects " +
		"reserved for pulsed's state changes and alerts are refused. Pass id to make a retry harmless.",
		Annotations: &sdk.ToolAnnotations{Title: "Publish an event", DestructiveHint: boolp(false), IdempotentHint: false, OpenWorldHint: boolp(false)}},
		func(in PublishEventInput) string { return in.Subject },
		func(ctx context.Context, id *mcpIdentity, in PublishEventInput) (any, error) {
			if in.Subject == "" || len(in.Subject) > 256 || len(in.Type) > 256 || len(in.Source) > 256 || len(in.ID) > 128 || len(in.ContentType) > 128 {
				return nil, huma.Error422UnprocessableEntity("subject is required; subject, type and source are at most 256 characters, id and content_type 128")
			}
			if len(in.Data) > mcpPublishBytes {
				return nil, huma.Error413RequestEntityTooLarge("data is at most 64 KiB; store larger payloads as blobs and publish a reference")
			}
			if err := checkGrant(id.grants, natsauth.ActPublish, in.Subject); err != nil {
				return nil, err
			}
			ct := in.ContentType
			if ct == "" {
				ct = "text/plain"
				if json.Valid([]byte(in.Data)) {
					ct = "application/json"
				}
			}
			src := in.Source
			if src == "" {
				src = "mcp:" + id.name
			}
			out, err := m.d.publishVia(ctx, "mcp", &tokens.Token{Name: id.name}, BatchEvent{Subject: in.Subject, Type: in.Type, Source: src, ID: in.ID, ContentType: ct}, []byte(in.Data))
			if err != nil {
				return nil, err
			}
			return out, nil
		})
}

func boolp(b bool) *bool { return &b }

// StreamSummary is a stream the identity may read, with its totals.
type StreamSummary struct {
	Name      string    `json:"name"`
	Messages  uint64    `json:"messages"`
	Bytes     uint64    `json:"bytes"`
	FirstSeq  uint64    `json:"first_seq"`
	LastSeq   uint64    `json:"last_seq"`
	FirstTime time.Time `json:"first_time,omitzero"`
	LastTime  time.Time `json:"last_time,omitzero"`
}

func (m *mcpServer) streamSummary(ctx context.Context, name string) (StreamSummary, error) {
	s, err := m.d.JS.Stream(ctx, name)
	if err != nil {
		return StreamSummary{}, mapQueryErr(m.d, "mcp streams", err)
	}
	i, err := s.Info(ctx)
	if err != nil {
		return StreamSummary{}, mapQueryErr(m.d, "mcp streams", err)
	}
	return StreamSummary{Name: name, Messages: i.State.Msgs, Bytes: i.State.Bytes, FirstSeq: i.State.FirstSeq, LastSeq: i.State.LastSeq,
		FirstTime: i.State.FirstTime, LastTime: i.State.LastTime}, nil
}

// mcpIndexStats is IndexStats without the cap, which is a setting.
type mcpIndexStats struct {
	Indexed int   `json:"indexed"`
	Dropped int64 `json:"dropped"`
}

// mcpStreamStats is the stream_stats result: the Overview with the index's cap left out.
type mcpStreamStats struct {
	Overview
	Index mcpIndexStats `json:"index"`
}

// MCPSystemInfo is the small, non-sensitive status system_info returns (no addresses, certificates or configuration).
type MCPSystemInfo struct {
	Version       string    `json:"version"`
	Ready         bool      `json:"ready"`
	Started       time.Time `json:"started,omitzero"`
	UptimeSeconds int64     `json:"uptime_seconds,omitempty"`
	NATSConnected bool      `json:"nats_connected"`
	Time          time.Time `json:"time" jsonschema:"The server's clock"`
}

func (m *mcpServer) addSystemTools() {
	addTool(m, &sdk.Tool{Name: "system_info", Description: "Pulse's version, readiness and uptime. Any connection may call it; it reports no addresses, " +
		"certificates or settings.", Annotations: readOnly("System info")},
		func(struct{}) string { return "" },
		func(_ context.Context, _ *mcpIdentity, _ struct{}) (any, error) {
			d := m.d
			out := MCPSystemInfo{Version: d.Version, Time: time.Now().UTC(), Started: d.Started}
			if d.Ready != nil {
				out.Ready = d.Ready()
			}
			if !d.Started.IsZero() {
				out.UptimeSeconds = int64(time.Since(d.Started).Seconds())
			}
			out.NATSConnected = d.NC != nil && d.NC.IsConnected()
			return out, nil
		})
	addTool(m, &sdk.Tool{Name: "list_streams", Description: "List the streams you may read (those your subscribe grants name, normally just EVENTS) with " +
		"their totals. Needs a subscribe grant.", Annotations: readOnly("List streams")},
		func(struct{}) string { return "" },
		func(ctx context.Context, id *mcpIdentity, _ struct{}) (any, error) {
			names := subscribeStreams(id.grants)
			if len(names) == 0 {
				return nil, noGrant("list_streams")
			}
			out := make([]StreamSummary, 0, len(names))
			for _, n := range names {
				s, err := m.streamSummary(ctx, n)
				if err != nil {
					return nil, err
				}
				out = append(out, s)
			}
			return map[string]any{"streams": out}, nil
		})
	addTool(m, &sdk.Tool{Name: "stream_stats", Description: "Overview of one stream: totals, events in the last hour and day, and the disk outlook. " +
		"Needs a subscribe grant on the stream. Totals cover the whole stream, not only the subjects you may read.", Annotations: readOnly("Stream stats")},
		func(in StreamInfoInput) string { return in.Stream },
		func(ctx context.Context, id *mcpIdentity, in StreamInfoInput) (any, error) {
			name := in.Stream
			if name == "" {
				name = streams.Events
			}
			if !slices.Contains(subscribeStreams(id.grants), name) {
				return nil, noGrant("stream_stats on " + name)
			}
			o, err := m.d.overview(ctx, name)
			if err != nil {
				return nil, err
			}
			// The subject and type rankings name subjects the grants may not cover: not returned. Neither is the subject
			// index's cap, a setting (PL-MCP-010); the outer Index field hides the embedded one.
			o.TopTypes24h, o.TopPrefixes24h, o.TopSubjects7d = nil, nil, nil
			return mcpStreamStats{Overview: o, Index: mcpIndexStats{Indexed: o.Index.Indexed, Dropped: o.Index.Dropped}}, nil
		})
	addTool(m, &sdk.Tool{Name: "list_alerts", Description: "Alert rules with the instances that are pending or firing now. Needs a subscribe grant on " +
		alertsSubject + " (the subject alert notifications use).", Annotations: readOnly("List alerts")},
		func(struct{}) string { return "" },
		func(ctx context.Context, id *mcpIdentity, _ struct{}) (any, error) {
			if err := m.alertsAllowed(id); err != nil {
				return nil, err
			}
			o, err := m.d.alertsOverview(ctx)
			if err != nil {
				return nil, alertErr(m.d, "mcp list_alerts", err)
			}
			// Copies without last_error: an evaluation error can quote operator configuration (PL-MCP-010).
			rules := make([]*alerts.AlertRule, len(o.Rules))
			for i, r := range o.Rules {
				c := *r
				c.LastError = ""
				rules[i] = &c
			}
			truncated := len(rules) > mcpMaxAlertRules
			if truncated {
				rules = rules[:mcpMaxAlertRules]
			}
			// Notifier settings are the operator's: only the rules and what fires are returned.
			return map[string]any{"rules": rules, "firing": o.Firing, "truncated": truncated}, nil
		})
	addTool(m, &sdk.Tool{Name: "alert_history", Description: "Alert transitions (firing, resolved), newest first, at most 50 a page. Needs a subscribe " +
		"grant on " + alertsSubject + ". Continue with before_id.", Annotations: readOnly("Alert history")},
		func(in AlertHistoryInput) string { return in.Rule },
		func(ctx context.Context, id *mcpIdentity, in AlertHistoryInput) (any, error) {
			if err := m.alertsAllowed(id); err != nil {
				return nil, err
			}
			limit := in.Limit
			if limit == 0 {
				limit = mcpDefaultPage
			}
			if limit < 0 || limit > mcpMaxAlertHistory || in.BeforeID < 0 || len(in.Rule) > 128 {
				return nil, huma.Error422UnprocessableEntity("limit is 1 to 50 and before_id is not negative")
			}
			h, err := m.d.Alerts.History(ctx, alerts.HistoryQuery{RuleID: in.Rule, BeforeID: in.BeforeID, Limit: limit})
			if err != nil {
				return nil, alertErr(m.d, "mcp alert_history", err)
			}
			next := int64(0)
			if len(h) == limit {
				next = h[len(h)-1].ID
			}
			return map[string]any{"history": h, "next_before_id": next}, nil
		})
}

// alertsAllowed checks the alert engine runs and the identity holds a subscribe grant covering the alert subjects.
func (m *mcpServer) alertsAllowed(id *mcpIdentity) error {
	if !natsauth.Allows(id.grants, natsauth.ActSubscribe, alertsSubject) {
		return huma.Error403Forbidden("no subscribe grant for " + alertsSubject)
	}
	if m.d.Alerts == nil {
		return errNoAlerts
	}
	return nil
}

const mcpGuide = `# Pulse for AI apps

Events are stored on subjects such as evt.<domain>.<entity>.<action>[.<key>] (for example evt.home.door.opened.front).
A subject filter may use * for one token and > for the rest. Every event has a stream sequence number (seq), the time Pulse
stored it (stream_time), and optionally a type, a source and a payload.

States are named values derived from events (for example car.driving), with up to four dot-separated tokens. Reading one
needs a state grant; a state you may not read looks the same as one that does not exist.

Tools: whoami, system_info, search_events, get_event, read_events, publish_event, list_states, read_state, list_streams,
stream_stats, list_alerts, alert_history. Call whoami first: it lists your grants, and nothing outside them can be read or
published. Search with since and until (RFC 3339) to keep answers small, and follow next for the following page.
Payloads in search results are cut at 1 KiB; get_event returns up to 64 KiB. An operator may limit a connection to some of
the tools: whoami then lists them, and the others are refused.

Prompts: summarize_events (events on a subject since a time), state_changes_today (what changed in a state) and
explain_alert (why an alert fires). Each is offered only when the connection may use the tools it needs.

Events under evt.pulse.state.changed.<name> are signed by Pulse. Their verified field says whether the signature checks out;
do not rely on an event where it is false.
`

// addResources registers the read-only resources, the way the sibling projects' MCP servers do: what whoami, list_states and
// the guide return, for apps that browse resources rather than call tools. They need a valid identity like any call, take
// the per-identity rate limit and are audited as mcp.call with the tool name resource:<name>.
func (m *mcpServer) addResources() {
	add := func(uri, name, title, desc string, read func(*mcpIdentity) (string, string)) {
		m.srv.AddResource(&sdk.Resource{URI: uri, Name: name, Title: title, Description: desc, MIMEType: "application/json"},
			func(ctx context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
				var id *mcpIdentity
				if req != nil && req.Extra != nil && req.Extra.TokenInfo != nil {
					id, _ = req.Extra.TokenInfo.Extra["identity"].(*mcpIdentity)
				}
				if id == nil {
					return nil, errors.New("not authenticated")
				}
				result, outcome, msg := audit.OK, "ok", ""
				if !m.limit.allow(id.via + ":" + id.id) {
					result, outcome, msg = audit.Denied, "rate_limited", "too many tool calls; wait a moment and try again"
				} else if tool, ok := resourceTool[uri]; ok && !id.allows(tool) {
					// A resource returns what its tool would: the tool's allowlist entry decides.
					result, outcome, msg = audit.Denied, "denied", errToolNotAllowed(tool).Error()
				}
				m.auditCall(ctx, id, "resource:"+name, "", result, msg)
				metrics.MCPCalls.WithLabelValues("resource:"+name, outcome).Inc()
				if outcome != "ok" {
					return nil, errors.New(msg)
				}
				text, mime := read(id)
				return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: uri, MIMEType: mime, Text: text}}}, nil
			})
	}
	js := func(v any) (string, string) {
		var b strings.Builder
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false) // evt.> reads as it is written
		e.SetIndent("", "  ")
		_ = e.Encode(v)
		return b.String(), "application/json"
	}
	add("pulse://whoami", "whoami", "Who am I", "This connection and the grants that limit what it may read or publish.",
		func(id *mcpIdentity) (string, string) { return js(whoamiOf(id)) })
	add("pulse://states", "states", "States", "The states this connection may read, with current values (at most 200).",
		func(id *mcpIdentity) (string, string) { return js(m.listStates(id, "")) })
	add("pulse://guide", "guide", "Guide", "Subjects, states, the tools and their limits.",
		func(*mcpIdentity) (string, string) { return mcpGuide, "text/markdown" })
}
