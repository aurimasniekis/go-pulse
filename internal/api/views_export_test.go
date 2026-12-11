package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/rbac"
	"github.com/aurimasniekis/go-pulse/internal/users"
)

func TestExplorerViewsCRUDPerUser(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix + "/explorer/views"
	body := `{"name":"Doors, last day","preset":"24h","query":{"subject":["evt.home.>"],"dir":"forward","type":"home.door.opened.v1","header":["k=v"],"start_time":"2026-12-10T10:00:00Z"}}`
	resp, out := do(t, "POST", base, body, csrfH)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %s", resp.StatusCode, out)
	}
	var v ExplorerView
	_ = json.Unmarshal([]byte(out), &v)
	if v.Name != "Doors, last day" || v.Preset != "24h" || v.Query.Dir != "forward" || v.Query.Subject[0] != "evt.home.>" {
		t.Fatalf("view %+v", v)
	}
	// Names are unique per user, ignoring case; invalid filters are refused.
	if resp, out := do(t, "POST", base, `{"name":"doors, LAST day","query":{}}`, csrfH); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate: %d %s", resp.StatusCode, out)
	}
	for _, bad := range []string{`{"name":"x","query":{"json_path":"a"}}`, `{"name":"x","query":{"header":["novalue"]}}`,
		`{"name":"x","query":{"start_time":"2026-12-12T00:00:00Z","end_time":"2026-12-11T00:00:00Z"}}`, `{"name":"  ","query":{}}`, `{"name":"x","query":{"start_time":"yesterday"}}`} {
		if resp, out := do(t, "POST", base, bad, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("%s: %d %s", bad, resp.StatusCode, out)
		}
	}
	// Rename keeps the filters; replacing the filters keeps the name.
	resp, out = do(t, "PUT", base+"/"+v.ID, `{"name":"Doors"}`, csrfH)
	var r ExplorerView
	_ = json.Unmarshal([]byte(out), &r)
	if resp.StatusCode != http.StatusOK || r.Name != "Doors" || r.Query.Type != "home.door.opened.v1" || r.Preset != "24h" {
		t.Fatalf("rename: %d %s", resp.StatusCode, out)
	}
	resp, out = do(t, "PUT", base+"/"+v.ID, `{"query":{"contains":"front"},"preset":""}`, csrfH)
	r = ExplorerView{}
	_ = json.Unmarshal([]byte(out), &r)
	if resp.StatusCode != http.StatusOK || r.Name != "Doors" || r.Query.Contains != "front" || r.Query.Type != "" || r.Preset != "" {
		t.Fatalf("replace: %d %s", resp.StatusCode, out)
	}

	// Another user sees none of it and cannot touch it.
	other := h.signInAs(t, "other@example.com", users.RoleViewer)
	if st, out := other.do("GET", "/explorer/views", ""); st != 200 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("other list: %d %s", st, out)
	}
	if st, _ := other.do("PUT", "/explorer/views/"+v.ID, `{"name":"mine"}`); st != 404 {
		t.Fatalf("other update: %d", st)
	}
	if st, _ := other.do("DELETE", "/explorer/views/"+v.ID, ""); st != 404 {
		t.Fatalf("other delete: %d", st)
	}
	if st, _ := other.do("POST", "/explorer/views", `{"name":"Doors","query":{}}`); st != 201 {
		t.Fatalf("the same name for another user: %d", st)
	}

	if resp, out := do(t, "GET", base, "", nil); resp.StatusCode != 200 || !strings.Contains(out, `"name":"Doors"`) {
		t.Fatalf("list: %d %s", resp.StatusCode, out)
	}
	if resp, _ := do(t, "DELETE", base+"/"+v.ID, "", csrfH); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "DELETE", base+"/"+v.ID, "", csrfH); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete twice: %d", resp.StatusCode)
	}
	// The limit per user.
	for i := range MaxExplorerViews {
		st, out := other.do("POST", "/explorer/views", `{"name":"v`+string(rune('a'+i%26))+string(rune('a'+i/26))+`","query":{}}`)
		if i < MaxExplorerViews-1 && st != 201 {
			t.Fatalf("view %d: %d %s", i, st, out)
		}
		if i == MaxExplorerViews-1 && st != 422 {
			t.Fatalf("view over the limit: %d %s", st, out)
		}
	}
}

func TestExportNDJSONCSVCapsAndAudit(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix + "/events/export"
	for i, d := range []string{"a", "=SUM(1)", "c", "d", "e"} {
		h.publishTyped(t, "evt.exp.thing.made", "exp.thing.made.v1", d+string(rune('0'+i)), nil)
	}
	h.publishTyped(t, "evt.other.thing.made", "", "x", nil)

	// Complete: no marker, oldest first, only the filtered subject.
	resp, out := do(t, "GET", base+"?subject=evt.exp.>&dir=forward", "", nil)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if resp.StatusCode != 200 || len(lines) != 5 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-ndjson") ||
		!strings.Contains(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("ndjson: %d %v\n%s", resp.StatusCode, resp.Header, out)
	}
	var first EventDTO
	_ = json.Unmarshal([]byte(lines[0]), &first)
	if first.Seq != 1 || first.Data != "a0" || strings.Contains(out, "_pulse_export") {
		t.Fatalf("first line %+v", first)
	}

	// The cap: three events, then a marker naming the reason and the last sequence.
	_, out = do(t, "GET", base+"?subject=evt.exp.>&dir=forward&max=3", "", nil)
	lines = strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("capped: %d lines\n%s", len(lines), out)
	}
	var marker struct {
		Meta struct {
			Truncated bool   `json:"truncated"`
			Reason    string `json:"reason"`
			Exported  int    `json:"exported"`
			LastSeq   uint64 `json:"last_seq"`
		} `json:"_pulse_export"`
	}
	_ = json.Unmarshal([]byte(lines[3]), &marker)
	if !marker.Meta.Truncated || marker.Meta.Reason != "events" || marker.Meta.Exported != 3 || marker.Meta.LastSeq != 3 {
		t.Fatalf("marker %s", lines[3])
	}

	// CSV: header, one row per event, formulas quoted, and a comment marker when capped.
	resp, out = do(t, "GET", base+"?subject=evt.exp.>&dir=forward&format=csv&max=2", "", nil)
	rows := strings.Split(strings.TrimSpace(out), "\n")
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/csv") || len(rows) != 4 ||
		!strings.HasPrefix(rows[0], "seq,stream_time,subject") || !strings.HasPrefix(rows[3], "# truncated: reason=events exported=2 last_seq=2") ||
		!strings.Contains(rows[2], "'=SUM(1)1") {
		t.Fatalf("csv: %d\n%s", resp.StatusCode, out)
	}
	if _, out = do(t, "GET", base+"?subject=evt.exp.>&format=csv", "", nil); strings.Contains(out, "# truncated") {
		t.Fatalf("complete csv has a marker:\n%s", out)
	}

	// Bad requests answer with a status, before any body.
	for _, q := range []string{"?json_path=a", "?header=novalue", "?max=0", "?max=50001", "?format=xml", "?stream=NOPE"} {
		if resp, _ := do(t, "GET", base+q, "", nil); resp.StatusCode < 400 {
			t.Fatalf("%s: %d", q, resp.StatusCode)
		}
	}

	// Every export is audited, with the filters but never payload text.
	es, err := audit.List(context.Background(), h.db, audit.Filter{Action: "events.export", Limit: 20})
	if err != nil || len(es) < 4 {
		t.Fatalf("audit: %v %v", err, es)
	}
	last := es[len(es)-1] // oldest: the first, complete export
	if last.Target != "EVENTS" || last.Details["format"] != "ndjson" || last.Details["exported"] != float64(5) || last.Details["truncated"] != false {
		t.Fatalf("audit entry %+v", last)
	}
}

func TestExportNeedsEventsRead(t *testing.T) {
	h := newHarness(t)
	nobody := h.signInAs(t, "nobody@example.com")
	if st, _ := nobody.do("GET", "/events/export", ""); st != 403 {
		t.Fatalf("no roles: %d", st)
	}
	viewer := h.signInAs(t, "viewer@example.com", users.RoleViewer)
	if st, _ := viewer.do("GET", "/events/export", ""); st != 200 {
		t.Fatalf("viewer: %d", st)
	}
}

func TestExportBusy(t *testing.T) {
	h := newHarness(t)
	for range ExportMaxConcurrent {
		exportSlots <- struct{}{}
	}
	defer func() {
		for range ExportMaxConcurrent {
			<-exportSlots
		}
	}()
	if resp, _ := do(t, "GET", h.admin.URL+AdminPrefix+"/events/export", "", nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("busy: %d", resp.StatusCode)
	}
}

func TestReplayAPIAdminOnlyAndAudited(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	for range 3 {
		h.publishTyped(t, "evt.test.thing.created", "test.thing.created.v1", `{"n":1}`, nil)
	}
	got := make(chan http.Header, 10)
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got <- r.Header.Clone() }))
	defer recv.Close()
	_, out := do(t, "POST", base+"/hooks/outbound", `{"name":"recv","filter":"evt.test.>","url":"`+recv.URL+`"}`, csrfH)
	var ob struct {
		Hook struct {
			ID string `json:"id"`
		} `json:"hook"`
	}
	_ = json.Unmarshal([]byte(out), &ob)
	path := "/hooks/outbound/" + ob.Hook.ID + "/replays"

	// Only administrators start or cancel one; an operator may read progress.
	operator := h.signInAs(t, "operator@example.com", users.RoleOperator)
	if st, _ := operator.do("POST", path, `{}`); st != 403 {
		t.Fatalf("operator start: %d", st)
	}
	if st, _ := operator.do("POST", "/hooks/replays/abcdefgh/cancel", ""); st != 403 {
		t.Fatalf("operator cancel: %d", st)
	}
	if st, _ := operator.do("GET", path, ""); st != 200 {
		t.Fatalf("operator list: %d", st)
	}
	if rbac.Has([]string{users.RoleOperator}, rbac.WebhooksReplay) || !rbac.Has([]string{users.RoleAdministrator}, rbac.WebhooksReplay) {
		t.Fatal("webhooks.replay belongs to administrators only")
	}

	resp, out := do(t, "POST", base+path, `{"filter":{"subjects":["evt.test.>"]},"max_events":2,"rate":50}`, csrfH)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start: %d %s", resp.StatusCode, out)
	}
	var job struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(out), &job)
	for range 2 {
		select {
		case hd := <-got:
			if hd.Get("Pulse-Replay") != "true" || hd.Get("Pulse-Replay-Job") != job.ID {
				t.Fatalf("headers %v", hd)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no replayed delivery")
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, out = do(t, "GET", base+"/hooks/replays/"+job.ID, "", nil)
		if strings.Contains(out, `"state":"completed"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job never completed: %s", out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(out, `"sent":2`) || !strings.Contains(out, `"reason":"max_events"`) {
		t.Fatalf("job %s", out)
	}
	if _, out = do(t, "GET", base+"/hooks/outbound/"+ob.Hook.ID+"/deliveries", "", nil); !strings.Contains(out, `"replay_job":"`+job.ID+`"`) {
		t.Fatalf("delivery log does not mark the replay: %s", out)
	}
	if resp, _ := do(t, "POST", base+"/hooks/replays/"+job.ID+"/cancel", "", csrfH); resp.StatusCode != http.StatusConflict {
		t.Fatalf("cancel of a finished job: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "POST", base+"/hooks/outbound/nosuchhook/replays", `{}`, csrfH); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown hook: %d", resp.StatusCode)
	}
	es, _ := audit.List(context.Background(), h.db, audit.Filter{Action: "hook_out.replay", Limit: 5})
	if len(es) != 1 || es[0].Target != ob.Hook.ID || es[0].Details["job"] != job.ID {
		t.Fatalf("audit %+v", es)
	}
	if es, _ := audit.List(context.Background(), h.db, audit.Filter{Action: "hook_out.replay.end", Limit: 5}); len(es) != 1 {
		t.Fatalf("end audit %+v", es)
	}
}

// lowerExportCaps sets the export caps for one test.
func lowerExportCaps(t *testing.T, scanned int, bytes int64, maxTime time.Duration, page int) {
	t.Helper()
	os, ob, ot, op := ExportMaxScanned, ExportMaxBytes, ExportMaxTime, exportPage
	ExportMaxScanned, ExportMaxBytes, ExportMaxTime, exportPage = scanned, bytes, maxTime, page
	t.Cleanup(func() { ExportMaxScanned, ExportMaxBytes, ExportMaxTime, exportPage = os, ob, ot, op })
}

func TestExportScannedBytesAndTimeCaps(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix + "/events/export?subject=evt.cap.%3E&dir=forward"
	for i := range 6 {
		h.publishTyped(t, "evt.cap.thing.made", "", "payload"+strconv.Itoa(i), nil)
	}
	reasonOf := func(format string) (string, int) {
		_, out := do(t, "GET", base+"&format="+format, "", nil)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		last := lines[len(lines)-1]
		if format == "csv" {
			rest, ok := strings.CutPrefix(last, "# truncated: reason=")
			if !ok {
				return "", len(lines)
			}
			return strings.Fields(rest)[0], len(lines)
		}
		var m struct {
			Meta struct {
				Reason string `json:"reason"`
			} `json:"_pulse_export"`
		}
		_ = json.Unmarshal([]byte(last), &m)
		return m.Meta.Reason, len(lines)
	}

	lowerExportCaps(t, 2, 1<<30, time.Minute, 2) // two messages scanned: stops after the first page
	if r, n := reasonOf("ndjson"); r != "scanned" || n != 3 {
		t.Fatalf("scanned cap: %q, %d lines", r, n)
	}
	lowerExportCaps(t, 1_000_000, 1<<30, time.Nanosecond, 2)
	if r, n := reasonOf("ndjson"); r != "time" || n != 3 {
		t.Fatalf("time cap: %q, %d lines", r, n)
	}
	// The byte cap is checked per event, in the page: one event, then the marker.
	lowerExportCaps(t, 1_000_000, 1, time.Minute, 100)
	if r, n := reasonOf("ndjson"); r != "bytes" || n != 2 {
		t.Fatalf("bytes cap: %q, %d lines", r, n)
	}
	if r, n := reasonOf("csv"); r != "bytes" || n != 3 { // header, one row, marker
		t.Fatalf("csv bytes cap: %q, %d lines", r, n)
	}
}

func TestExportStalledReaderFreesItsSlot(t *testing.T) {
	h := newHarness(t)
	chunk := strings.Repeat("x", 200<<10)
	for range 60 { // about 12 MB: more than the socket buffers hold
		h.publishTyped(t, "evt.stall.thing.made", "", chunk, nil)
	}
	old := exportWriteTimeout
	exportWriteTimeout = 300 * time.Millisecond
	defer func() { exportWriteTimeout = old }()

	// The client's socket keeps a tiny receive buffer, and the test never reads the body.
	prev := http.DefaultTransport
	tr := prev.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetReadBuffer(4096)
		}
		return c, err
	}
	http.DefaultTransport = tr
	defer func() { http.DefaultTransport = prev; tr.CloseIdleConnections() }()
	req, _ := http.NewRequestWithContext(context.Background(), "GET", h.admin.URL+AdminPrefix+"/events/export?subject=evt.stall.%3E&dir=forward", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Read nothing. The export takes a slot, blocks on the full socket, and must give the slot back.
	deadline := time.Now().Add(15 * time.Second)
	sawSlot := false
	for time.Now().Before(deadline) {
		n := len(exportSlots)
		if n > 0 {
			sawSlot = true
		}
		if n == 0 && sawSlot {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("slot still held after the reader stalled (seen=%v)", sawSlot)
}
