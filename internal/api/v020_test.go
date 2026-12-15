package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/sysapi"
	"github.com/aurimasniekis/go-pulse/internal/tail"
)

func (h *harness) publishTyped(t *testing.T, subject, typ, data string, hdr map[string]string) {
	t.Helper()
	m := nats.NewMsg(subject)
	m.Data = []byte(data)
	if typ != "" {
		m.Header.Set("ce-type", typ)
	}
	for k, v := range hdr {
		m.Header.Set(k, v)
	}
	if _, err := h.deps.JS.PublishMsg(context.Background(), m); err != nil {
		t.Fatal(err)
	}
}

func getPage(t *testing.T, u string, hdr map[string]string) (int, EventsPage) {
	t.Helper()
	resp, body := do(t, "GET", u, "", hdr)
	var p EventsPage
	if resp.StatusCode == 200 {
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
	}
	return resp.StatusCode, p
}

// pageSeqs follows next cursors and returns the sequences in order.
func pageSeqs(t *testing.T, u string, hdr map[string]string) []uint64 {
	t.Helper()
	var out []uint64
	cursor := ""
	for range 100 {
		q := u
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		code, p := getPage(t, q, hdr)
		if code != 200 {
			t.Fatalf("%s: %d", q, code)
		}
		for _, e := range p.Events {
			out = append(out, e.Seq)
		}
		if p.Next == "" {
			return out
		}
		cursor = p.Next
	}
	t.Fatal("paging does not terminate")
	return nil
}

func seqRange(from, to uint64, desc bool) []uint64 {
	var out []uint64
	for s := from; s <= to; s++ {
		out = append(out, s)
	}
	if desc {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out
}

func eq(a, b []uint64) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

func TestEventsEndBounds(t *testing.T) {
	h := newHarness(t)
	h.publish(t, 30)
	base := h.admin.URL + AdminPrefix + "/events?limit=4"
	_, one := getPage(t, h.admin.URL+AdminPrefix+"/events?dir=forward&limit=30", nil)
	at := func(seq int) string { return url.QueryEscape(one.Events[seq-1].StreamTime.Format(time.RFC3339Nano)) }

	for _, c := range []struct {
		name string
		q    string
		want func(desc bool) []uint64
	}{
		{"to_seq", "&to_seq=11", func(d bool) []uint64 { return seqRange(1, 11, d) }},
		{"end_time", "&end_time=" + at(9), func(d bool) []uint64 { return seqRange(1, 9, d) }},
		{"start_time and end_time", "&start_time=" + at(5) + "&end_time=" + at(9), func(d bool) []uint64 { return seqRange(5, 9, d) }},
		{"start_time and to_seq", "&start_time=" + at(20) + "&to_seq=24", func(d bool) []uint64 { return seqRange(20, 24, d) }},
		{"end_time after the stream", "&end_time=" + url.QueryEscape(time.Now().Add(time.Hour).Format(time.RFC3339)), func(d bool) []uint64 { return seqRange(1, 30, d) }},
		{"to_seq before the first", "&to_seq=1", func(d bool) []uint64 { return seqRange(1, 1, d) }},
	} {
		for _, dir := range []string{"forward", "backward"} {
			got := pageSeqs(t, base+"&dir="+dir+c.q, nil)
			if want := c.want(dir == "backward"); !eq(got, want) {
				t.Errorf("%s %s: got %v want %v", c.name, dir, got, want)
			}
		}
	}

	// A bound with no events inside it is an empty page with no cursor.
	code, p := getPage(t, base+"&dir=backward&start_time="+at(25)+"&end_time="+at(25)+"&to_seq=3", nil)
	if code != 200 || len(p.Events) != 0 || p.Next != "" {
		t.Fatalf("empty range: %d %+v", code, p)
	}
	// The scan position is reported.
	code, p = getPage(t, base+"&dir=forward&to_seq=11", nil)
	if code != 200 || len(p.Events) != 4 || p.ScannedSeq != 4 || p.Next == "" {
		t.Fatalf("scanned_seq: %d %+v", code, p)
	}
	_, p = getPage(t, base+"&dir=backward&to_seq=11", nil)
	if p.ScannedSeq != 8 || p.Events[0].Seq != 11 {
		t.Fatalf("backward scanned_seq: %+v", p)
	}

	// start after end is 422; a cursor does not carry over to other bounds.
	for _, q := range []string{"&start_time=" + at(9) + "&end_time=" + at(5), "&dir=forward&start_seq=9&to_seq=5"} {
		if resp, _ := do(t, "GET", base+q, "", nil); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", q, resp.StatusCode)
		}
	}
	if resp, _ := do(t, "GET", base+"&to_seq=12&cursor="+url.QueryEscape(p.Next), "", nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("cursor with other bounds: %d", resp.StatusCode)
	}
}

func TestPublicReplayUntil(t *testing.T) {
	h := newHarness(t)
	tok := h.token(t, `{"name":"reader","grants":[{"action":"subscribe","subject":"evt.test.>"}]}`)
	h.publish(t, 12)
	_, one := getPage(t, h.admin.URL+AdminPrefix+"/events?dir=forward&limit=12", nil)
	until := url.QueryEscape(one.Events[6].StreamTime.Format(time.RFC3339Nano))
	pub := h.public.URL + PublicPrefix + "/events?subject=evt.test.>&limit=3"
	got := pageSeqs(t, pub+"&until="+until, bearer(tok, nil))
	if !eq(got, seqRange(1, 7, false)) {
		t.Fatalf("until: %v", got)
	}
	since := url.QueryEscape(one.Events[9].StreamTime.Format(time.RFC3339Nano))
	if resp, _ := do(t, "GET", pub+"&since="+since+"&until="+until, "", bearer(tok, nil)); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("since after until: %d", resp.StatusCode)
	}
}

func TestTailFiltersAndFromSeq(t *testing.T) {
	h := newHarness(t)
	h.deps.Tail = tail.New(h.deps.JS, 10, 1000)
	open := func(q string, hdr map[string]string) (*http.Response, *bufio.Reader, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", h.admin.URL+AdminPrefix+"/tail?"+q, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); _ = resp.Body.Close() })
		return resp, bufio.NewReader(resp.Body), cancel
	}

	// from_seq replays stored events, then goes live; Last-Event-ID wins over it.
	h.publishTyped(t, "evt.t.a.created", "t.a", `{"n":1}`, nil)
	h.publishTyped(t, "evt.t.a.created", "t.b", `{"n":2}`, map[string]string{"x-shard": "7"})
	h.publishTyped(t, "evt.t.a.created", "", `{"n":3,"color":"red"}`, nil)
	_, r, cancel := open("subject=evt.t.>&from_seq=2", nil)
	if got := readSSE(t, r, 2); got[0].id != "2" || got[1].id != "3" {
		t.Fatalf("from_seq: %+v", got)
	}
	cancel()
	_, r, cancel = open("subject=evt.t.>&from_seq=1", map[string]string{"Last-Event-ID": "2"})
	if got := readSSE(t, r, 1); got[0].id != "3" {
		t.Fatalf("Last-Event-ID wins: %+v", got)
	}
	cancel()

	// Filters apply to replayed and live events with the Explorer's semantics.
	for name, q := range map[string]string{
		"type":     "type=t.b",
		"untyped":  "type=" + url.QueryEscape("(untyped)"),
		"header":   "header=x-shard%3D7",
		"contains": "contains=red",
		"json":     "json_path=n&json_value=",
	} {
		want := map[string]string{"type": "2", "untyped": "3", "header": "2", "contains": "3"}[name]
		if name == "json" {
			q, want = "json_path=n&json_value=2", "2"
		}
		_, r, cancel := open("subject=evt.t.>&from_seq=1&"+q, nil)
		h.publishTyped(t, "evt.t.a.created", "t.zzz", `{"n":99}`, nil) // never matches
		got := readSSE(t, r, 1)
		if got[0].id != want || strings.Contains(got[0].data, `"n":99`) {
			t.Errorf("%s: %+v want id %s", name, got, want)
		}
		cancel()
	}
	// A live event that matches comes through; one that does not is skipped without a drop notice.
	_, r, cancel = open("subject=evt.t.>&type=t.live", nil)
	time.Sleep(200 * time.Millisecond)
	h.publishTyped(t, "evt.t.a.created", "t.other", "{}", nil)
	h.publishTyped(t, "evt.t.a.created", "t.live", `{"live":true}`, nil)
	got := readSSE(t, r, 1)
	if got[0].event != "event" || !strings.Contains(got[0].data, "t.live") {
		t.Fatalf("live: %+v", got)
	}
	cancel()

	// Mistakes are answered before the stream opens.
	for _, q := range []string{"header=novalue", "json_path=a", "from_seq=2&since=2026-01-01T00:00:00Z"} {
		if resp, _, _ := open("subject=evt.t.>&"+q, nil); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", q, resp.StatusCode)
		}
	}
}

func TestServerStatsFromVarz(t *testing.T) {
	var v sysapi.Varz
	v.MaxConn, v.TLSRequired, v.TLSVerify, v.Routes, v.Leafs = 100, true, true, 2, 1
	if s := serverStats(&v); s.Cluster != nil || s.Leaf != nil || s.JSDomain != "" || s.MaxConns != 100 || !s.TLSRequired || !s.TLSVerify || s.Routes != 2 || s.LeafNodes != 1 {
		t.Fatalf("%+v", s)
	}
	v.Cluster.Name, v.Cluster.Port, v.Cluster.TLSRequired = "c1", 6222, true
	v.LeafNode.Port, v.LeafNode.TLSVerify = 7422, true
	v.JetStream.Config = &struct {
		Domain string `json:"domain"`
	}{Domain: "hub"}
	s := serverStats(&v)
	if s.Cluster == nil || s.Cluster.Name != "c1" || s.Cluster.Port != 6222 || !s.Cluster.TLSRequired ||
		s.Leaf == nil || s.Leaf.Port != 7422 || !s.Leaf.TLSVerify || s.JSDomain != "hub" {
		t.Fatalf("%+v %+v %+v", s, s.Cluster, s.Leaf)
	}
	var raw sysapi.Varz
	if err := json.Unmarshal([]byte(`{"max_connections":65536,"cluster":{"name":"c","cluster_port":6222},"leaf":{"port":7422,"tls_required":true},"jetstream":{"config":{"domain":"d"}},"routes":3,"leafnodes":1}`), &raw); err != nil ||
		raw.MaxConn != 65536 || raw.Cluster.Port != 6222 || !raw.LeafNode.TLSRequired || raw.JetStream.Config.Domain != "d" || raw.Routes != 3 {
		t.Fatalf("%v %+v", err, raw)
	}
}

func TestSystemInfoServerStats(t *testing.T) {
	h := newHarness(t)
	_, body := do(t, http.MethodGet, h.admin.URL+AdminPrefix+"/system/info", "", nil)
	var si SystemInfo
	_ = json.Unmarshal([]byte(body), &si)
	if si.Disk == nil || si.Disk.StoreBytes == nil || *si.Disk.StoreBytes <= 0 || si.Disk.FSAvail > si.Disk.FSSize {
		t.Fatalf("implausible disk stats: %+v", si.Disk)
	}
	if si.Server == nil || si.Server.MaxConns <= 0 || !strings.Contains(body, `"tls_required"`) || !strings.Contains(body, `"routes"`) {
		t.Fatalf("%s", body)
	}
}

func TestStatesEngineHealth(t *testing.T) {
	h := newHarness(t)
	base := h.stateAdmin(t)
	if resp, body := do(t, "POST", base, stateBody("car.driving", ""), jsonH); resp.StatusCode != http.StatusCreated {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	var before, after StatesEngineHealth
	_, body := do(t, "GET", base+"/engine", "", nil)
	before = decode[StatesEngineHealth](t, body)
	h.publishTyped(t, "evt.cars.one.started", "car.started", `{}`, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, body = do(t, "GET", base+"/engine", "", nil)
		after = decode[StatesEngineHealth](t, body)
		if after.Evaluated > before.Evaluated && after.CaughtUp && after.Lag == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("engine did not evaluate the event: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !after.Running || after.Processed == 0 || after.States["protected"]+after.States["public"] != 1 || after.MemoryBytes <= 0 ||
		len(after.Cover) == 0 || after.EvalAborted == nil || !strings.Contains(body, `"eval_aborted_total":{`) {
		t.Fatalf("%s", body)
	}
}

func TestStatesEngineHealthWithoutService(t *testing.T) {
	h := newHarness(t)
	if resp, _ := do(t, "GET", h.admin.URL+AdminPrefix+"/states/engine", "", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("%d", resp.StatusCode)
	}
}
