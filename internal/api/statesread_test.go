package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/states"
)

// stubStates is a StateReader over a fixed set of entries (the engine's snapshot is tested in package states).
type stubStates struct {
	mu sync.Mutex
	m  map[string]states.Entry
}

func (s *stubStates) Lookup(name string) (states.Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	en, ok := s.m[name]
	return en, ok
}

func (s *stubStates) set(en states.Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[en.Name] = en
}

// stateServers builds two public listeners over reader: PULSE_STATES_PUBLIC off and on. Auth failures are counted per
// address in fails.
func (h *harness) stateServers(t *testing.T, reader StateReader) (off, on *httptest.Server, fails *sync.Map) {
	t.Helper()
	fails = &sync.Map{}
	bans := h.deps.OnAuthFailure
	h.deps.OnAuthFailure = func(ip, source string) {
		n, _ := fails.LoadOrStore(ip, new(atomic.Int64))
		n.(*atomic.Int64).Add(1)
		bans(ip, source)
	}
	h.deps.States = reader
	h.deps.StatesPublic = false
	off = httptest.NewServer(NewPublic(h.deps))
	h.deps.StatesPublic = true
	on = httptest.NewServer(NewPublic(h.deps))
	t.Cleanup(off.Close)
	t.Cleanup(on.Close)
	return off, on, fails
}

func failCount(fails *sync.Map, ip string) int64 {
	if n, ok := fails.Load(ip); ok {
		return n.(*atomic.Int64).Load()
	}
	return 0
}

func testEntries() *stubStates {
	at := time.Date(2026, 11, 30, 8, 12, 3, 0, time.UTC)
	return &stubStates{m: map[string]states.Entry{
		"m.prot": {Name: "m.prot", Active: true, Value: json.RawMessage(`{"driving":true}`), Since: at, ChangedAt: at, Enabled: true, Visibility: states.Protected},
		"m.pub":  {Name: "m.pub", Active: true, Value: json.RawMessage(`true`), Since: at, ChangedAt: at, ExpiresAt: at.Add(time.Hour), Enabled: true, Visibility: states.Public},
		"m.times": {Name: "m.times", Active: false, Value: json.RawMessage(`0`), Since: at, ChangedAt: at, Enabled: false, Visibility: states.Public,
			PublicTimes: true},
	}}
}

var stateHeaderWant = map[string]string{
	"Cache-Control": "no-store", "CDN-Cache-Control": "no-store", "Cloudflare-CDN-Cache-Control": "no-store",
	"Vary": "Authorization", "X-Content-Type-Options": "nosniff", "X-Robots-Tag": "noindex",
}

func checkStateHeaders(t *testing.T, what string, resp *http.Response) {
	t.Helper()
	for k, v := range stateHeaderWant {
		if got := resp.Header.Get(k); got != v {
			t.Errorf("%s: %s = %q, want %q", what, k, got, v)
		}
	}
}

// TestStateReadMatrix is the read matrix of docs/design/states.md §6.3 on both routes: missing, protected and public
// states with the public switch off and on, against no Authorization header, an invalid token, a valid token without a
// matching state grant and one with it. 404s are byte-identical, and only 401 feeds the ban detector.
func TestStateReadMatrix(t *testing.T) {
	h := newHarness(t)
	off, on, fails := h.stateServers(t, testEntries())
	grant := h.token(t, `{"name":"grant","grants":[{"action":"state","subject":"m.*"}]}`)
	nogrant := h.token(t, `{"name":"nogrant","grants":[{"action":"state","subject":"other.>"},{"action":"subscribe","subject":"evt.>"},{"action":"publish","subject":"evt.m.>"}]}`)
	callers := []struct {
		name  string
		authz string
	}{{"none", ""}, {"invalid", "Bearer " + grant + "x"}, {"nogrant", "Bearer " + nogrant}, {"grant", "Bearer " + grant}}
	type row struct {
		name   string
		srv    *httptest.Server
		state  string
		status [4]int
	}
	rows := []row{
		{"missing/off", off, "m.gone", [4]int{404, 401, 404, 404}},
		{"missing/on", on, "m.gone", [4]int{404, 401, 404, 404}},
		{"protected/off", off, "m.prot", [4]int{404, 401, 404, 200}},
		{"protected/on", on, "m.prot", [4]int{404, 401, 404, 200}},
		{"public/on", on, "m.pub", [4]int{200, 401, 200, 200}},
		{"public/off", off, "m.pub", [4]int{404, 401, 404, 200}},
	}
	var notFound string
	ip := 0
	for _, r := range rows {
		for ci, c := range callers {
			for _, route := range []string{"", "/value"} {
				ip++
				addr := fmt.Sprintf("198.51.100.%d", ip)
				hdr := map[string]string{"X-Test-IP": addr}
				if c.authz != "" {
					hdr["Authorization"] = c.authz
				}
				what := fmt.Sprintf("%s %s%s", r.name, c.name, route)
				resp, body := do(t, "GET", r.srv.URL+PublicPrefix+"/states/"+r.state+route, "", hdr)
				if resp.StatusCode != r.status[ci] {
					t.Errorf("%s: %d, want %d: %s", what, resp.StatusCode, r.status[ci], body)
					continue
				}
				checkStateHeaders(t, what, resp)
				switch resp.StatusCode {
				case http.StatusNotFound:
					if notFound == "" {
						notFound = body
					} else if body != notFound {
						t.Errorf("%s: 404 body differs:\n%s\n%s", what, body, notFound)
					}
				case http.StatusOK:
					if resp.Header.Get("ETag") == "" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
						t.Errorf("%s: headers %v", what, resp.Header)
					}
				case http.StatusUnauthorized:
					if resp.Header.Get("WWW-Authenticate") == "" {
						t.Errorf("%s: no WWW-Authenticate", what)
					}
				}
				wantFails := int64(0)
				if resp.StatusCode == http.StatusUnauthorized {
					wantFails = 1
				}
				if got := failCount(fails, addr); got != wantFails {
					t.Errorf("%s: %d auth failures reported, want %d", what, got, wantFails)
				}
			}
		}
	}
	if notFound != `{"status":404,"title":"Not Found","detail":"state not found"}`+"\n" {
		t.Fatalf("404 body %q", notFound)
	}
}

// TestStateReadDocuments: the document and value bodies, timestamps only for grant holders or with public_times, and
// nothing about the source event.
func TestStateReadDocuments(t *testing.T) {
	h := newHarness(t)
	_, on, _ := h.stateServers(t, testEntries())
	grant := h.token(t, `{"name":"grant","grants":[{"action":"state","subject":"m.prot"},{"action":"state","subject":"m.pub"}]}`)
	base := on.URL + PublicPrefix + "/states/"
	get := func(path string, hdr map[string]string) (int, string) {
		resp, body := do(t, "GET", base+path, "", hdr)
		return resp.StatusCode, body
	}
	if st, body := get("m.pub", nil); st != 200 || !strings.HasSuffix(body, `,"name":"m.pub","active":true,"value":true,"enabled":true}`+"\n") {
		t.Fatalf("public document: %d %q", st, body)
	}
	if st, body := get("m.pub/value", nil); st != 200 || strings.TrimSpace(body) != "true" {
		t.Fatalf("public value: %d %q", st, body)
	}
	st, body := get("m.pub", bearer(grant, nil))
	if st != 200 || !strings.Contains(body, `"since":"2026-11-30T08:12:03Z"`) || !strings.Contains(body, `"expires_at":"2026-11-30T09:12:03Z"`) {
		t.Fatalf("public document read with a grant: %d %s", st, body)
	}
	if st, body := get("m.prot", bearer(grant, nil)); st != 200 || !strings.Contains(body, `"value":{"driving":true}`) || !strings.Contains(body, `"changed_at"`) || strings.Contains(body, "expires_at") {
		t.Fatalf("protected document: %d %s", st, body)
	}
	if st, body := get("m.prot/value", bearer(grant, nil)); st != 200 || strings.TrimSpace(body) != `{"driving":true}` {
		t.Fatalf("protected value: %d %s", st, body)
	}
	if st, body := get("m.times", nil); st != 200 || !strings.Contains(body, `"since"`) || !strings.Contains(body, `"enabled":false`) || !strings.Contains(body, `"active":false`) {
		t.Fatalf("public_times document: %d %s", st, body)
	}
	for _, leak := range []string{"subject", "seq", "error", "visibility", "\"id\""} {
		if strings.Contains(body, leak) {
			t.Errorf("document leaks %s: %s", leak, body)
		}
	}
}

// TestStateReadETag: If-None-Match gives 304 with the ETag and the cache headers while the state is unchanged.
func TestStateReadETag(t *testing.T) {
	h := newHarness(t)
	reader := testEntries()
	_, on, _ := h.stateServers(t, reader)
	grant := h.token(t, `{"name":"grant","grants":[{"action":"state","subject":"m.pub"}]}`)
	for _, route := range []string{"m.pub", "m.pub/value"} {
		url := on.URL + PublicPrefix + "/states/" + route
		resp, _ := do(t, "GET", url, "", map[string]string{"X-Test-IP": "203.0.113.20"})
		etag := resp.Header.Get("ETag")
		if resp.StatusCode != 200 || !strings.HasPrefix(etag, `"`) {
			t.Fatalf("%s: %d etag %q", route, resp.StatusCode, etag)
		}
		for _, inm := range []string{etag, "W/" + etag, `"other", ` + etag, "*"} {
			resp, body := do(t, "GET", url, "", map[string]string{"If-None-Match": inm, "X-Test-IP": "203.0.113.21"})
			if resp.StatusCode != http.StatusNotModified || body != "" || resp.Header.Get("ETag") != etag {
				t.Fatalf("%s If-None-Match %s: %d %q %q", route, inm, resp.StatusCode, body, resp.Header.Get("ETag"))
			}
			checkStateHeaders(t, route+" 304", resp)
		}
		if resp, _ := do(t, "GET", url, "", map[string]string{"If-None-Match": `"stale"`, "X-Test-IP": "203.0.113.22"}); resp.StatusCode != 200 {
			t.Fatalf("%s stale etag: %d", route, resp.StatusCode)
		}
		// The same value read with a grant exposes the times: another representation, another ETag.
		if resp, _ := do(t, "GET", url, "", bearer(grant, map[string]string{"If-None-Match": etag})); resp.StatusCode != 200 || resp.Header.Get("ETag") == etag {
			t.Fatalf("%s with a grant: %d %q", route, resp.StatusCode, resp.Header.Get("ETag"))
		}
	}
	resp, _ := do(t, "GET", on.URL+PublicPrefix+"/states/m.pub", "", map[string]string{"X-Test-IP": "203.0.113.23"})
	etag := resp.Header.Get("ETag")
	en, _ := reader.Lookup("m.pub")
	en.Value = json.RawMessage("false")
	reader.set(en)
	if resp, body := do(t, "GET", on.URL+PublicPrefix+"/states/m.pub", "", map[string]string{"If-None-Match": etag, "X-Test-IP": "203.0.113.23"}); resp.StatusCode != 200 || !strings.Contains(body, `"value":false`) || resp.Header.Get("ETag") == etag {
		t.Fatalf("changed value: %d %s", resp.StatusCode, body)
	}
}

// The ETag carries how the document was served: a public state whose times are public reads as the same document
// with and without a grant, and the two still have different ETags (the visibility prefix of stateETag).
func TestStateReadETagVisibility(t *testing.T) {
	doc := StateDoc{Name: "m.times", Active: true, Value: json.RawMessage("1"), Enabled: true}
	if stateETag(doc, true) == stateETag(doc, false) {
		t.Fatal("a public and a protected read of one document share an ETag")
	}
	again := doc
	if stateETag(doc, true) != stateETag(again, true) {
		t.Fatal("the ETag is not stable")
	}
	h := newHarness(t)
	_, on, _ := h.stateServers(t, testEntries())
	grant := h.token(t, `{"name":"grant","grants":[{"action":"state","subject":"m.times"}]}`)
	url := on.URL + PublicPrefix + "/states/m.times"
	anon, abody := do(t, "GET", url, "", map[string]string{"X-Test-IP": "203.0.113.30"})
	granted, gbody := do(t, "GET", url, "", bearer(grant, nil))
	if anon.StatusCode != 200 || granted.StatusCode != 200 || abody != gbody {
		t.Fatalf("documents differ: %d %q / %d %q", anon.StatusCode, abody, granted.StatusCode, gbody)
	}
	if anon.Header.Get("ETag") == "" || anon.Header.Get("ETag") == granted.Header.Get("ETag") {
		t.Fatalf("ETags %q and %q", anon.Header.Get("ETag"), granted.Header.Get("ETag"))
	}
	// The $schema link of a 200 document echoes the request host, like every JSON response; the ETag does not.
	if !strings.Contains(abody, `"$schema"`) {
		t.Fatalf("public document lost its $schema link: %s", abody)
	}
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Host = "other.example.com"
	req.Header.Set("X-Test-IP", "203.0.113.31")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.Header.Get("ETag") != anon.Header.Get("ETag") {
		t.Fatalf("the ETag depends on the request host: %q vs %q", resp.Header.Get("ETag"), anon.Header.Get("ETag"))
	}
}

// TestStateReadRateLimit: requests without Authorization pass a 2 req/s, burst 10 per-address bucket (429 with
// Retry-After and the state headers); token reads and other addresses are not limited by it, and 429 feeds no ban.
func TestStateReadRateLimit(t *testing.T) {
	h := newHarness(t)
	_, on, fails := h.stateServers(t, testEntries())
	grant := h.token(t, `{"name":"grant","grants":[{"action":"state","subject":"m.*"}]}`)
	url := on.URL + PublicPrefix + "/states/m.gone"
	ip := map[string]string{"X-Test-IP": "203.0.113.30"}
	limited := 0
	for range 14 {
		resp, _ := do(t, "GET", url, "", ip)
		switch resp.StatusCode {
		case http.StatusNotFound:
		case http.StatusTooManyRequests:
			limited++
			if resp.Header.Get("Retry-After") == "" {
				t.Error("429 without Retry-After")
			}
			checkStateHeaders(t, "429", resp)
		default:
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	// 10 burst plus at most a token or two refilled while the loop ran.
	if limited < 2 || limited > 4 {
		t.Fatalf("%d of 14 requests limited, want 2-4", limited)
	}
	if resp, _ := do(t, "GET", on.URL+PublicPrefix+"/states/m.prot", "", bearer(grant, ip)); resp.StatusCode != 200 {
		t.Fatalf("token read from a limited address: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "GET", url, "", map[string]string{"X-Test-IP": "203.0.113.31"}); resp.StatusCode != 404 {
		t.Fatalf("another address: %d", resp.StatusCode)
	}
	if n := failCount(fails, "203.0.113.30"); n != 0 {
		t.Fatalf("rate limited reads fed %d auth failures", n)
	}
}

// TestStateReadBans: repeated invalid tokens on the state routes ban the address (403 before the matrix); repeated
// 404s, with or without a valid token, do not.
func TestStateReadBans(t *testing.T) {
	h := newHarness(t)
	_, on, _ := h.stateServers(t, testEntries())
	nogrant := h.token(t, `{"name":"nogrant","grants":[{"action":"state","subject":"other.*"}]}`)
	url := on.URL + PublicPrefix + "/states/m.prot"
	quiet := map[string]string{"X-Test-IP": "203.0.113.40"}
	for range 30 {
		if resp, _ := do(t, "GET", url, "", bearer(nogrant, quiet)); resp.StatusCode != 404 {
			t.Fatalf("no-grant read: %d", resp.StatusCode)
		}
	}
	if h.deps.Bans.IsBanned("203.0.113.40") {
		t.Fatal("404s banned the address")
	}
	bad := map[string]string{"X-Test-IP": "203.0.113.41"}
	banned := false
	for range 30 {
		resp, _ := do(t, "GET", url, "", bearer("pulse_abcdefgh_wrong", bad))
		if resp.StatusCode == http.StatusForbidden {
			banned = true
			break
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("invalid token: %d", resp.StatusCode)
		}
	}
	if !banned || !h.deps.Bans.IsBanned("203.0.113.41") {
		t.Fatal("repeated invalid tokens did not ban the address")
	}
	if resp, _ := do(t, "GET", on.URL+PublicPrefix+"/states/m.pub", "", bad); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("banned address reading a public state: %d", resp.StatusCode)
	}
}

// TestNeverExpiringStateToken: a never-expiring token with a narrow state grant is created through the admin API and
// reads the named state (and nothing else); broad patterns and pulse-prefixed ones are refused (422 naming the grant),
// while an expiring token may hold them.
func TestNeverExpiringStateToken(t *testing.T) {
	h := newHarness(t)
	_, on, _ := h.stateServers(t, testEntries())
	base := h.admin.URL + AdminPrefix
	resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"widget","never_expires":true,"grants":[{"action":"state","subject":"m.prot"},{"action":"publish","subject":"evt.car.driving.*"}]}`, csrfH)
	if resp.StatusCode != http.StatusCreated || !strings.Contains(body, `"never_expires":true`) {
		t.Fatalf("create: %d %s", resp.StatusCode, body)
	}
	var out struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	if resp, body := do(t, "GET", on.URL+PublicPrefix+"/states/m.prot/value", "", bearer(out.Secret, nil)); resp.StatusCode != 200 || strings.TrimSpace(body) != `{"driving":true}` {
		t.Fatalf("read: %d %s", resp.StatusCode, body)
	}
	if resp, _ := do(t, "GET", on.URL+PublicPrefix+"/states/m.times", "", bearer(out.Secret, nil)); resp.StatusCode != 200 {
		t.Fatalf("public state: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "GET", on.URL+PublicPrefix+"/states/m.other", "", bearer(out.Secret, nil)); resp.StatusCode != 404 {
		t.Fatalf("outside the grant: %d", resp.StatusCode)
	}
	if resp, _ := do(t, "POST", h.public.URL+PublicPrefix+"/publish/evt.car.driving.started", "{}", bearer(out.Secret, nil)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish: %d", resp.StatusCode)
	}
	if resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"widget2","never_expires":true,"grants":[{"action":"state","subject":"home.*.open"}]}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Fatalf("state-only pattern token: %d %s", resp.StatusCode, body)
	}
	for _, p := range []string{">", "*", "car.>", "*.driving", "pulse.*", "pulse.uptime"} {
		g := `[{"action":"state","subject":"` + p + `"}]`
		resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"bad","never_expires":true,"grants":`+g+`}`, csrfH)
		if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, p) {
			t.Errorf("never-expiring %s: %d %s", p, resp.StatusCode, body)
		}
	}
	for i, p := range []string{">", "pulse.*", "car.>"} {
		g := `[{"action":"state","subject":"` + p + `"}]`
		if resp, body := do(t, http.MethodPost, base+"/tokens", fmt.Sprintf(`{"name":"reader%d","grants":%s}`, i, g), csrfH); resp.StatusCode != http.StatusCreated {
			t.Errorf("expiring %s: %d %s", p, resp.StatusCode, body)
		}
	}
	if resp, body := do(t, http.MethodPost, base+"/tokens", `{"name":"bad","grants":[{"action":"state","subject":"Car"}]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("invalid pattern: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, http.MethodPost, base+"/clients", `{"name":"bad","grants":[{"action":"state","subject":"car.driving"}]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "HTTP tokens only") {
		t.Errorf("client state grant: %d %s", resp.StatusCode, body)
	}
}

// TestReservedStateNotifySubjects: _sys.state.> is subscribe-only. publish, request and reply grants give 422 on tokens
// and clients, subscribe grants are accepted, and HTTP publish and the request bridge refuse the subjects.
func TestReservedStateNotifySubjects(t *testing.T) {
	h := newHarness(t)
	base := h.admin.URL + AdminPrefix
	for _, a := range []string{"publish", "request", "reply"} {
		g := `{"action":"` + a + `","subject":"_sys.state.>"}`
		if resp, out := do(t, "POST", base+"/tokens", `{"name":"bad","grants":[`+g+`]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
			t.Errorf("token %s grant: %d %s", a, resp.StatusCode, out)
		} else if a != "reply" && !strings.Contains(out, "subscribe-only") {
			t.Errorf("token %s grant: %s", a, out)
		}
		if resp, out := do(t, "POST", base+"/clients", `{"name":"bad","grants":[`+g+`]}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(out, "subscribe-only") {
			t.Errorf("client %s grant: %d %s", a, resp.StatusCode, out)
		}
	}
	if resp, out := do(t, "POST", base+"/tokens", `{"name":"reader","grants":[{"action":"subscribe","subject":"_sys.state.>"}]}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Errorf("token subscribe grant: %d %s", resp.StatusCode, out)
	}
	if resp, out := do(t, "POST", base+"/clients", `{"name":"reader","grants":[{"action":"subscribe","subject":"_sys.state.car.*"}]}`, csrfH); resp.StatusCode != http.StatusCreated {
		t.Errorf("client subscribe grant: %d %s", resp.StatusCode, out)
	}
	wide := h.token(t, `{"name":"wide","grants":[{"action":"publish","subject":"evt.>"},{"action":"request","subject":"evt.>"}]}`)
	pub := h.public.URL + PublicPrefix
	for _, s := range []string{"_sys.state.car.driving", "_sys.state.x"} {
		if resp, out := do(t, "POST", pub+"/publish/"+s, "{}", bearer(wide, nil)); resp.StatusCode != http.StatusForbidden || !strings.Contains(out, "subscribe-only") {
			t.Errorf("publish %s: %d %s", s, resp.StatusCode, out)
		}
		if resp, out := do(t, "POST", pub+"/request/"+s+"?timeout_ms=300", "x", bearer(wide, nil)); resp.StatusCode != http.StatusForbidden || !strings.Contains(out, "subscribe-only") {
			t.Errorf("request %s: %d %s", s, resp.StatusCode, out)
		}
	}
}
