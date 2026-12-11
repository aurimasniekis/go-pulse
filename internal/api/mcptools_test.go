package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/alerts"
	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/notify"
	"github.com/aurimasniekis/go-pulse/internal/states"
	"github.com/aurimasniekis/go-pulse/internal/tokens"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// mcpToken creates an HTTP token with the grants and returns its name and secret.
func (h *harness) mcpToken(t *testing.T, name string, grants ...natsauth.Grant) string {
	t.Helper()
	_, secret, err := h.deps.Tokens.Create(context.Background(), tokens.CreateInput{Name: name, Grants: grants}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func sub(subject string) natsauth.Grant {
	return natsauth.Grant{Action: natsauth.ActSubscribe, Subject: subject}
}
func pubg(subject string) natsauth.Grant {
	return natsauth.Grant{Action: natsauth.ActPublish, Subject: subject}
}

func events(t *testing.T, page map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, e := range page["events"].([]any) {
		out = append(out, e.(map[string]any))
	}
	return out
}

func TestMCPToolSet(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	secret := h.mcpToken(t, "all")
	r := mcpRPC(t, pub.URL, secret, "tools/list", nil)
	var names []string
	for _, x := range r.body["result"].(map[string]any)["tools"].([]any) {
		tool := x.(map[string]any)
		names = append(names, tool["name"].(string))
		ann, _ := tool["annotations"].(map[string]any)
		if ro, _ := ann["readOnlyHint"].(bool); ro == (tool["name"] == "publish_event") {
			t.Fatalf("%v: readOnlyHint %v", tool["name"], ann)
		}
	}
	want := "alert_history,get_event,list_alerts,list_states,list_streams,publish_event,read_events,read_state,search_events,stream_stats,system_info,whoami"
	if strings.Join(names, ",") != want {
		t.Fatalf("tools: %v", names)
	}
}

// TestMCPSearchEvents: time ranges, filters, ordering, paging, size limits and the subscribe grant.
func TestMCPSearchEvents(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	secret := h.mcpToken(t, "searcher", sub("evt.test.>"))
	for i := range 3 {
		h.publishTyped(t, "evt.test.thing.created", "test.thing.created.v1", fmt.Sprintf(`{"n":%d,"kind":"early"}`, i), nil)
	}
	time.Sleep(1100 * time.Millisecond)
	mid := time.Now().UTC()
	time.Sleep(1100 * time.Millisecond)
	for i := range 3 {
		h.publishTyped(t, "evt.test.thing.updated", "test.thing.updated.v1", fmt.Sprintf(`{"n":%d,"kind":"late"}`, i), nil)
	}
	h.publishTyped(t, "evt.other.thing.created", "other.v1", `{}`, nil)
	call := func(args map[string]any) (map[string]any, string) {
		t.Helper()
		return callTool(t, pub.URL, secret, "search_events", args)
	}

	// Newest first by default, oldest first on request.
	page, msg := call(map[string]any{"subject": "evt.test.>"})
	evs := events(t, page)
	if msg != "" || len(evs) != 6 || evs[0]["subject"] != "evt.test.thing.updated" || evs[5]["subject"] != "evt.test.thing.created" || evs[0]["seq"].(float64) < evs[1]["seq"].(float64) {
		t.Fatalf("default order: %v %s", page, msg)
	}
	page, _ = call(map[string]any{"subject": "evt.test.>", "oldest_first": true, "limit": 2})
	evs = events(t, page)
	if len(evs) != 2 || evs[0]["seq"].(float64) > evs[1]["seq"].(float64) || page["next"] == nil || evs[0]["type"] != "test.thing.created.v1" {
		t.Fatalf("oldest first: %v", page)
	}
	// Time range: since / until (the end-time filter) and both together.
	page, _ = call(map[string]any{"subject": "evt.test.>", "since": mid.Format(time.RFC3339Nano)})
	if evs = events(t, page); len(evs) != 3 || evs[0]["type"] != "test.thing.updated.v1" {
		t.Fatalf("since: %v", page)
	}
	page, _ = call(map[string]any{"subject": "evt.test.>", "until": mid.Format(time.RFC3339Nano)})
	if evs = events(t, page); len(evs) != 3 || evs[0]["type"] != "test.thing.created.v1" {
		t.Fatalf("until: %v", page)
	}
	if page, _ = call(map[string]any{"subject": "evt.test.>", "since": mid.Format(time.RFC3339Nano), "until": mid.Add(time.Second).Format(time.RFC3339Nano)}); len(events(t, page)) != 0 {
		t.Fatalf("empty range: %v", page)
	}
	// Filters.
	if page, _ = call(map[string]any{"subject": "evt.test.>", "type": "test.thing.updated.v1"}); len(events(t, page)) != 3 {
		t.Fatalf("type filter: %v", page)
	}
	if page, _ = call(map[string]any{"subject": "evt.test.>", "contains": "early"}); len(events(t, page)) != 3 {
		t.Fatalf("contains filter: %v", page)
	}
	if page, _ = call(map[string]any{"subject": "evt.test.>", "json_path": "n", "json_value": "1"}); len(events(t, page)) != 2 {
		t.Fatalf("json filter: %v", page)
	}
	// Paging: pages of 2 follow next to the end without repeating an event.
	seen := map[float64]bool{}
	cursor := ""
	for range 10 {
		args := map[string]any{"subject": "evt.test.>", "limit": 2}
		if cursor != "" {
			args["cursor"] = cursor
		}
		page, msg = call(args)
		if msg != "" {
			t.Fatal(msg)
		}
		for _, e := range events(t, page) {
			if seen[e["seq"].(float64)] {
				t.Fatalf("seq %v returned twice", e["seq"])
			}
			seen[e["seq"].(float64)] = true
		}
		next, _ := page["next"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 6 {
		t.Fatalf("paging saw %d events, want 6", len(seen))
	}
	// Limits and validation.
	for _, bad := range []map[string]any{{"subject": "evt.test.>", "limit": 51}, {"subject": "evt.test.>", "limit": -1}, {"subject": "evt.test.>", "since": "yesterday"},
		{"subject": "evt.test.>", "since": "2026-12-02T00:00:00Z", "until": "2026-12-01T00:00:00Z"}, {"subject": "evt.test.>", "json_path": "n"}, {"subject": ""},
		{"subject": "evt.test.>", "contains": strings.Repeat("x", 300)}} {
		if _, msg = call(bad); msg == "" {
			t.Fatalf("accepted %v", bad)
		}
	}
	// A large payload is cut for the model; get_event returns more of it.
	h.publishTyped(t, "evt.test.big.created", "big.v1", strings.Repeat("é", 3000), map[string]string{"Content-Type": "text/plain"})
	page, _ = call(map[string]any{"subject": "evt.test.big.>"})
	big := events(t, page)[0]
	if big["data_truncated"] != true || len(big["data"].(string)) > mcpEventDataBytes || !strings.HasPrefix(big["data"].(string), "é") || !isValidUTF8(big["data"].(string)) {
		t.Fatalf("big payload: truncated=%v len=%d", big["data_truncated"], len(big["data"].(string)))
	}
	// Grants: outside them 403, audited as denied; a token with no subscribe grant at all is refused too.
	if _, msg = call(map[string]any{"subject": "evt.other.>"}); !strings.Contains(msg, "no subscribe grant for evt.other.>") {
		t.Fatalf("outside the grants: %q", msg)
	}
	if mcpAudit(t, h, "token:searcher", "search_events", audit.Denied) != 1 {
		t.Fatal("denied search not audited")
	}
	none := h.mcpToken(t, "nogrants", pubg("evt.x.>"))
	if _, msg = callTool(t, pub.URL, none, "search_events", map[string]any{"subject": "evt.test.>"}); !strings.Contains(msg, "no subscribe grant") {
		t.Fatalf("no subscribe grant: %q", msg)
	}
}

func isValidUTF8(s string) bool { return strings.ToValidUTF8(s, "") == s }

func TestMCPGetEvent(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	h.publishTyped(t, "evt.test.thing.created", "t.v1", strings.Repeat("a", 5000), nil)
	h.publishTyped(t, "evt.secret.thing.created", "s.v1", "classified", nil)
	secret := h.mcpToken(t, "getter", sub("evt.test.>"))
	ev, msg := callTool(t, pub.URL, secret, "get_event", map[string]any{"seq": 1})
	if msg != "" || ev["subject"] != "evt.test.thing.created" || ev["type"] != "t.v1" || len(ev["data"].(string)) != 5000 || ev["stream"] != "EVENTS" {
		t.Fatalf("get_event: %v %s", ev, msg)
	}
	ev, _ = callTool(t, pub.URL, secret, "get_event", map[string]any{"seq": 1, "max_bytes": 100})
	if len(ev["data"].(string)) != 100 || ev["data_truncated"] != true {
		t.Fatalf("max_bytes: %v", ev)
	}
	// An event outside the grants and a missing one answer the same, so the caller learns nothing about what exists.
	_, ungranted := callTool(t, pub.URL, secret, "get_event", map[string]any{"seq": 2})
	_, missing := callTool(t, pub.URL, secret, "get_event", map[string]any{"seq": 999})
	if ungranted != "event not found" || missing != ungranted {
		t.Fatalf("ungranted %q, missing %q", ungranted, missing)
	}
	for _, bad := range []map[string]any{{"seq": 0}, {"seq": 1, "max_bytes": 70000}, {"seq": 1, "max_bytes": -1}} {
		if _, msg = callTool(t, pub.URL, secret, "get_event", bad); msg == "" {
			t.Fatalf("accepted %v", bad)
		}
	}
	// No subscribe grant: the same answer.
	nogrant := h.mcpToken(t, "nogrant", pubg("evt.test.>"))
	if _, msg = callTool(t, pub.URL, nogrant, "get_event", map[string]any{"seq": 1}); msg != "event not found" {
		t.Fatalf("no grant: %q", msg)
	}
	if mcpAudit(t, h, "token:getter", "get_event", audit.OK) != 2 || mcpAudit(t, h, "token:getter", "get_event", audit.Error) != 5 {
		t.Fatal("get_event calls not audited as expected")
	}
}

func TestMCPPublish(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	secret := h.mcpToken(t, "writer", pubg("evt.mcp.>"), sub("evt.mcp.>"))
	ack, msg := callTool(t, pub.URL, secret, "publish_event", map[string]any{"subject": "evt.mcp.note.created", "data": `{"text":"hello"}`, "type": "mcp.note.v1", "id": "note-1"})
	if msg != "" || ack["stream"] != "EVENTS" || ack["seq"].(float64) < 1 || ack["duplicate"] != false || ack["id"] != "note-1" {
		t.Fatalf("publish: %v %s", ack, msg)
	}
	// The same id again stores nothing new.
	again, _ := callTool(t, pub.URL, secret, "publish_event", map[string]any{"subject": "evt.mcp.note.created", "data": `{"text":"hello"}`, "id": "note-1"})
	if again["duplicate"] != true || again["seq"] != ack["seq"] {
		t.Fatalf("duplicate: %v", again)
	}
	ev, _ := callTool(t, pub.URL, secret, "get_event", map[string]any{"seq": ack["seq"]})
	if ev["type"] != "mcp.note.v1" || ev["source"] != "mcp:writer" || ev["content_type"] != "application/json" || ev["data"] != `{"text":"hello"}` {
		t.Fatalf("stored event: %v", ev)
	}
	if ev, _ = callTool(t, pub.URL, secret, "publish_event", map[string]any{"subject": "evt.mcp.note.plain", "data": "just words", "source": "me"}); ev["seq"] == nil {
		t.Fatalf("plain: %v", ev)
	}
	// Outside the publish grants: 403, nothing stored. A subscribe grant is not a publish grant.
	if _, msg = callTool(t, pub.URL, secret, "publish_event", map[string]any{"subject": "evt.other.note.created", "data": "x"}); !strings.Contains(msg, "no publish grant for evt.other.note.created") {
		t.Fatalf("outside the grants: %q", msg)
	}
	readOnly := h.mcpToken(t, "reader", sub("evt.mcp.>"))
	if _, msg = callTool(t, pub.URL, readOnly, "publish_event", map[string]any{"subject": "evt.mcp.note.created"}); !strings.Contains(msg, "no publish grant") {
		t.Fatalf("read-only token: %q", msg)
	}
	// Reserved subjects are refused whatever the grants (a publish grant there cannot even be created for apps).
	wide := h.mcpToken(t, "wide", natsauth.Grant{Action: natsauth.ActPublish, Subject: "evt.>"})
	for _, s := range []string{"evt.pulse.state.changed.car.driving", "_sys.alert.x"} {
		if _, msg = callTool(t, pub.URL, wide, "publish_event", map[string]any{"subject": s}); !strings.Contains(msg, "reserved") && !strings.Contains(msg, "no publish grant") {
			t.Fatalf("reserved %s: %q", s, msg)
		}
	}
	// Limits and validation.
	for _, bad := range []map[string]any{{"subject": "evt.mcp.big", "data": strings.Repeat("x", 70000)}, {"subject": "evt.mcp"}, {"subject": ""},
		{"subject": "evt.mcp.x.y", "id": strings.Repeat("i", 200)}} {
		if _, msg = callTool(t, pub.URL, secret, "publish_event", bad); msg == "" {
			t.Fatalf("accepted %.40v", bad)
		}
	}
	if a, b, c := mcpAudit(t, h, "token:writer", "publish_event", audit.OK), mcpAudit(t, h, "token:writer", "publish_event", audit.Denied),
		mcpAudit(t, h, "token:reader", "publish_event", audit.Denied); a != 3 || b != 2 || c != 1 { // denied: evt.other.note.created and evt.mcp (not under evt.mcp.>)
		t.Fatalf("publish calls not audited as expected: ok %d denied %d, reader denied %d", a, b, c)
	}
	var n int
	_ = h.db.R().QueryRow("SELECT COUNT(*) FROM audit WHERE action = 'mcp.call' AND target = 'publish_event' AND details LIKE '%evt.other.note.created%'").Scan(&n)
	if n != 1 {
		t.Fatal("the denied subject is not in the audit details")
	}
}

// TestMCPStateVerify: read_state with verify returns the latest signed change event and says whether it verifies.
func TestMCPStateVerify(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	signer, err := h.env.Keys.StateSigner()
	if err != nil {
		t.Fatal(err)
	}
	nc := h.env.AppConn()
	send := func(subject, id string, sign bool) {
		m := nats.NewMsg(subject)
		m.Data = []byte(`{"name":"car.driving","revision":1,"active":true}`)
		m.Header.Set(envelope.HeaderID, id)
		m.Header.Set(envelope.HeaderType, states.ChangeType)
		if sign {
			signer.SignMsg(m)
		}
		if _, err := h.deps.JS.PublishMsg(context.Background(), m); err != nil {
			t.Fatal(err)
		}
	}
	both := h.mcpToken(t, "verifier", natsauth.Grant{Action: natsauth.ActState, Subject: "car.*"}, sub("evt.pulse.state.changed.car.>"))
	onlyState := h.mcpToken(t, "statesonly", natsauth.Grant{Action: natsauth.ActState, Subject: "car.*"})
	_ = nc
	out, _ := callTool(t, pub.URL, both, "read_state", map[string]any{"name": "car.driving", "verify": true})
	if out["last_change"] != nil || out["state"].(map[string]any)["name"] != "car.driving" || !strings.Contains(out["last_change_note"].(string), "no change event") {
		t.Fatalf("no change stored yet: %v", out)
	}
	send("evt.pulse.state.changed.car.driving", "state-car-1", true)
	out, _ = callTool(t, pub.URL, both, "read_state", map[string]any{"name": "car.driving", "verify": true})
	if lc, _ := out["last_change"].(map[string]any); lc == nil || lc["verified"] != true {
		t.Fatalf("signed change: %v", out)
	}
	send("evt.pulse.state.changed.car.driving", "state-car-2", false)
	out, _ = callTool(t, pub.URL, both, "read_state", map[string]any{"name": "car.driving", "verify": true})
	if lc, _ := out["last_change"].(map[string]any); lc == nil || lc["verified"] != false {
		t.Fatalf("unsigned change must show verified=false: %v", out)
	}
	// Without a subscribe grant on the change subject only the state comes back, with the reason.
	out, _ = callTool(t, pub.URL, onlyState, "read_state", map[string]any{"name": "car.driving", "verify": true})
	if out["last_change"] != nil || !strings.Contains(out["last_change_note"].(string), "no subscribe grant") || out["state"] == nil {
		t.Fatalf("state grant only: %v", out)
	}
	// A state outside the grants is still not found, verify or not; events carry verified in search results too.
	if _, msg := callTool(t, pub.URL, both, "read_state", map[string]any{"name": "home.door", "verify": true}); msg != "state not found" {
		t.Fatalf("ungranted: %q", msg)
	}
	page, _ := callTool(t, pub.URL, both, "search_events", map[string]any{"subject": "evt.pulse.state.changed.car.>", "oldest_first": true})
	if evs := events(t, page); len(evs) != 2 || evs[0]["verified"] != true || evs[1]["verified"] != false {
		t.Fatalf("search_events verified: %v", page)
	}
}

func TestMCPStreamsAndSystem(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	h.publish(t, 4)
	secret := h.mcpToken(t, "ops", sub("evt.test.>"))
	info, msg := callTool(t, pub.URL, secret, "system_info", nil)
	if msg != "" || info["version"] != "test" || info["ready"] != true || info["nats_connected"] != true {
		t.Fatalf("system_info: %v %s", info, msg)
	}
	if b, _ := json.Marshal(info); strings.Contains(string(b), "nats://") || strings.Contains(string(b), "BEGIN") || strings.Contains(string(b), h.deps.PublicURL) {
		t.Fatalf("system_info leaks connection details: %s", b)
	}
	if b, _ := json.Marshal(info); strings.Contains(string(b), "profile") || strings.Contains(string(b), "go_version") {
		t.Fatalf("system_info returns settings: %s", b)
	}
	// system_info needs only an identity (a token without any grant).
	if _, msg = callTool(t, pub.URL, h.mcpToken(t, "bare"), "system_info", nil); msg != "" {
		t.Fatalf("system_info for a bare token: %s", msg)
	}
	out, msg := callTool(t, pub.URL, secret, "list_streams", nil)
	ss, _ := out["streams"].([]any)
	if msg != "" || len(ss) != 1 || ss[0].(map[string]any)["name"] != "EVENTS" || ss[0].(map[string]any)["messages"].(float64) != 4 {
		t.Fatalf("list_streams: %v %s", out, msg)
	}
	st, msg := callTool(t, pub.URL, secret, "stream_stats", nil)
	if msg != "" || st["stream"] != "EVENTS" || st["msgs"].(float64) != 4 || st["forecast"] == nil || st["last_24h"] == nil {
		t.Fatalf("stream_stats: %v %s", st, msg)
	}
	if idx, _ := st["index"].(map[string]any); idx == nil || idx["cap"] != nil || idx["indexed"] == nil {
		t.Fatalf("stream_stats index: %v", st["index"])
	}
	// The subject rankings could name subjects outside the grants: they are not returned.
	if b, _ := json.Marshal(st); strings.Contains(string(b), "evt.test.thing") && (st["top_subjects_7d"] != nil && len(st["top_subjects_7d"].([]any)) > 0) {
		t.Fatalf("stream_stats leaks subject rankings: %s", b)
	}
	for _, key := range []string{"top_types_24h", "top_prefixes_24h", "top_subjects_7d"} {
		if l, _ := st[key].([]any); len(l) != 0 {
			t.Fatalf("%s: %v", key, l)
		}
	}
	// Grants: streams need a subscribe grant on them.
	none := h.mcpToken(t, "nosub", pubg("evt.test.>"))
	if _, msg = callTool(t, pub.URL, none, "list_streams", nil); !strings.Contains(msg, "no subscribe grant") {
		t.Fatalf("list_streams without grants: %q", msg)
	}
	if _, msg = callTool(t, pub.URL, none, "stream_stats", nil); !strings.Contains(msg, "no subscribe grant") {
		t.Fatalf("stream_stats without grants: %q", msg)
	}
	if _, msg = callTool(t, pub.URL, secret, "stream_stats", map[string]any{"stream": "OTHER"}); !strings.Contains(msg, "no subscribe grant") {
		t.Fatalf("stream_stats on a stream outside the grants: %q", msg)
	}
	if _, msg = callTool(t, pub.URL, none, "stream_stats", map[string]any{"stream": "_x"}); msg == "" {
		t.Fatal("accepted")
	}
}

func TestMCPAlerts(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	granted := h.mcpToken(t, "pager", sub("_sys.alert.>"))
	events := h.mcpToken(t, "events", sub("evt.>"))
	// The engine is off in some deployments: say so instead of failing oddly.
	if _, msg := callTool(t, pub.URL, granted, "list_alerts", nil); !strings.Contains(msg, "alert engine is not running") {
		t.Fatalf("no engine: %q", msg)
	}
	n := notify.New("discord", okSender{}, notify.Options{})
	h.deps.Alerts = alerts.New(h.db, alerts.Providers{JS: h.deps.JS, Sys: h.deps.Sys, Rollup: h.deps.Rollup,
		Certs: func() []alerts.Cert { return []alerts.Cert{{Name: "origin", NotAfter: time.Now().Add(48 * time.Hour)}} }},
		alerts.Options{Notifiers: []*notify.Notifier{n}})
	if err := h.deps.Alerts.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.deps.Alerts.Evaluate(context.Background())
	out, msg := callTool(t, pub.URL, granted, "list_alerts", nil)
	rules, _ := out["rules"].([]any)
	if msg != "" || len(rules) == 0 || out["firing"].(float64) != 1 {
		t.Fatalf("list_alerts: %v %s", out, msg)
	}
	if b, _ := json.Marshal(out); strings.Contains(string(b), "discord") || strings.Contains(string(b), "notifiers") {
		t.Fatalf("list_alerts shows notifier settings: %s", b)
	}
	if b, _ := json.Marshal(out); strings.Contains(string(b), "last_error") {
		t.Fatalf("list_alerts returns last_error: %s", b)
	}
	hist, msg := callTool(t, pub.URL, granted, "alert_history", map[string]any{"limit": 1})
	if h1, _ := hist["history"].([]any); msg != "" || len(h1) != 1 || hist["next_before_id"].(float64) == 0 {
		t.Fatalf("alert_history: %v %s", hist, msg)
	}
	for _, bad := range []map[string]any{{"limit": 51}, {"limit": -1}, {"before_id": -1}} {
		if _, msg = callTool(t, pub.URL, granted, "alert_history", bad); msg == "" {
			t.Fatalf("accepted %v", bad)
		}
	}
	// A subscribe grant on events does not cover the alert subjects.
	for _, tool := range []string{"list_alerts", "alert_history"} {
		if _, msg = callTool(t, pub.URL, events, tool, nil); !strings.Contains(msg, "no subscribe grant for _sys.alert.>") {
			t.Fatalf("%s without the alert grant: %q", tool, msg)
		}
	}
	if mcpAudit(t, h, "token:events", "list_alerts", audit.Denied) != 1 {
		t.Fatal("denied alert call not audited")
	}
}

// TestMCPToolsOAuthGrants: an app connected with OAuth is held to the grants the operator typed, for the new tools too.
func TestMCPToolsOAuthGrants(t *testing.T) {
	h := newHarness(t)
	adm, pub := h.mcpServers(t, true)
	h.publish(t, 2)
	const redirect = "https://app.example.net/oauth/callback"
	_, body := do(t, http.MethodPost, pub.URL+"/oauth/register", `{"client_name":"Writer","redirect_uris":["`+redirect+`"]}`, nil)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal([]byte(body), &reg)
	token := h.oauthConnectWith(t, pub.URL, adm.URL+AdminPrefix, reg.ClientID, redirect, "events:read events:publish",
		`[{"action":"subscribe","subject":"evt.test.>"},{"action":"publish","subject":"evt.test.>"}]`)
	ack, msg := callTool(t, pub.URL, token, "publish_event", map[string]any{"subject": "evt.test.from.app", "data": "hi"})
	if msg != "" || ack["seq"] == nil {
		t.Fatalf("publish as app: %v %s", ack, msg)
	}
	if _, msg = callTool(t, pub.URL, token, "publish_event", map[string]any{"subject": "evt.elsewhere.x"}); !strings.Contains(msg, "no publish grant") {
		t.Fatalf("outside the app's grants: %q", msg)
	}
	page, _ := callTool(t, pub.URL, token, "search_events", map[string]any{"subject": "evt.test.>", "limit": 1})
	if evs := events(t, page); len(evs) != 1 || evs[0]["source"] != "mcp:Writer" && evs[0]["subject"] != "evt.test.from.app" {
		t.Fatalf("search as app: %v", page)
	}
	if _, msg = callTool(t, pub.URL, token, "list_alerts", nil); !strings.Contains(msg, "no subscribe grant") {
		t.Fatalf("alerts for an app without the grant: %q", msg)
	}
	// An app that did not ask for publish cannot be given it at consent.
	r2 := oauthPending(t, pub.URL, reg.ClientID, redirect)
	resp, out := do(t, http.MethodPost, adm.URL+AdminPrefix+"/mcp/requests/approve", `{"req":"`+r2+`","grants":[{"action":"publish","subject":"evt.test.>"}]}`, nil)
	if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(out, "did not ask for publish") {
		t.Fatalf("approving a publish grant that was not asked for: %d %s", resp.StatusCode, out)
	}
}

// TestMCPEndToEnd drives a whole MCP session with the official client library over streamable HTTP.
func TestMCPEndToEnd(t *testing.T) {
	h := newHarness(t)
	_, pub := h.mcpServers(t, false)
	secret := h.mcpToken(t, "e2e", sub("evt.e2e.>"), pubg("evt.e2e.>"), natsauth.Grant{Action: natsauth.ActState, Subject: "car.*"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := sdk.NewClient(&sdk.Implementation{Name: "e2e", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: pub.URL + MCPPath, DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: bearerTransport{secret}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if cs.InitializeResult().ServerInfo.Name != "pulse" || !strings.Contains(cs.InitializeResult().Instructions, "search_events") {
		t.Fatalf("initialize: %+v", cs.InitializeResult())
	}
	tl, err := cs.ListTools(ctx, nil)
	if err != nil || len(tl.Tools) != 12 {
		t.Fatalf("tools: %v %v", len(tl.Tools), err)
	}
	call := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
		m, _ := res.StructuredContent.(map[string]any)
		return m
	}
	ack := call("publish_event", map[string]any{"subject": "evt.e2e.session.started", "data": `{"ok":true}`, "type": "e2e.v1"})
	seq := ack["seq"].(float64)
	page := call("search_events", map[string]any{"subject": "evt.e2e.>", "since": time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "until": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	if evs := events(t, page); len(evs) != 1 || evs[0]["seq"] != seq {
		t.Fatalf("search: %v", page)
	}
	if ev := call("get_event", map[string]any{"seq": seq}); ev["data"] != `{"ok":true}` {
		t.Fatalf("get_event: %v", ev)
	}
	if st := call("list_states", nil); len(st["states"].([]any)) != 1 {
		t.Fatalf("list_states: %v", st)
	}
	if call("list_streams", nil)["streams"] == nil || call("stream_stats", nil)["msgs"].(float64) != 1 || call("system_info", nil)["version"] != "test" || call("whoami", nil)["name"] != "e2e" {
		t.Fatal("streams, stats or system info")
	}
	// Resources: what whoami and list_states return, and the guide; each read is audited and held to the grants.
	rl, err := cs.ListResources(ctx, nil)
	if err != nil || len(rl.Resources) != 3 {
		t.Fatalf("resources: %v %v", rl, err)
	}
	read := func(uri string) string {
		t.Helper()
		r, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
		if err != nil || len(r.Contents) != 1 {
			t.Fatalf("read %s: %v", uri, err)
		}
		return r.Contents[0].Text
	}
	if s := read("pulse://whoami"); !strings.Contains(s, "evt.e2e.>") || !strings.Contains(s, "token") {
		t.Fatalf("whoami resource: %s", s)
	}
	if s := read("pulse://states"); !strings.Contains(s, "car.driving") || strings.Contains(s, "home.door") {
		t.Fatalf("states resource must hold only the granted states: %s", s)
	}
	if s := read("pulse://guide"); !strings.Contains(s, "search_events") {
		t.Fatalf("guide resource: %s", s)
	}
	if mcpAudit(t, h, "token:e2e", "resource:states", audit.OK) != 1 || mcpAudit(t, h, "token:e2e", "resource:whoami", audit.OK) != 1 {
		t.Fatal("resource reads are not audited")
	}
	// A refused call is a tool error the model can read, not a transport failure.
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "search_events", Arguments: map[string]any{"subject": "evt.private.>"}})
	if err != nil || !res.IsError || !strings.Contains(res.Content[0].(*sdk.TextContent).Text, "no subscribe grant") {
		t.Fatalf("refused call: %v %+v", err, res)
	}
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

var _ = httptest.NewServer
