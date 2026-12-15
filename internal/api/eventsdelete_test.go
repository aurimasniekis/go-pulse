package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/backup"
	"github.com/aurimasniekis/go-pulse/internal/rollup"
	"github.com/aurimasniekis/go-pulse/internal/streams"
	"github.com/aurimasniekis/go-pulse/internal/users"
)

func TestDeleteEvents(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for i := range 5 {
		if _, err := h.app.Publish(ctx, "evt.test.a.created", "test.a.v1", map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		if _, err := h.app.Publish(ctx, "evt.test.b.created", "test.b.v1", map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if n, _, _ := h.deps.Rollup.IndexStats(ctx, streams.Events); n == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	base := h.admin.URL + AdminPrefix
	del := func(confirm, body string) (*http.Response, string) {
		return do(t, "POST", base+"/events/delete?confirm="+url.QueryEscape(confirm), body, csrfH)
	}

	// Preview: counts only, nothing changes.
	resp, body := do(t, "POST", base+"/events/delete/preview", `{"filter":"evt.test.a.>","keep":2}`, csrfH)
	var pv rollup.PurgePreview
	_ = json.Unmarshal([]byte(body), &pv)
	if resp.StatusCode != 200 || pv.Events != 3 || pv.SubjectsTotal != 1 || pv.Subjects[0].Stored != 5 || *pv.Subjects[0].Deleted != 3 {
		t.Fatalf("preview %d %s", resp.StatusCode, body)
	}

	// Validation and confirmation.
	for _, c := range []struct{ confirm, body, want string }{
		{"_sys.>", `{"filter":"_sys.>"}`, "within evt.>"},
		{"evt.a..b", `{"filter":"evt.a..b"}`, "within evt.>"},
		{"evt.>.x", `{"filter":"evt.>.x"}`, "within evt.>"},
		{"evt.test.>", `{"filter":"evt.test.>","keep":1,"before":"2026-01-01T00:00:00Z"}`, "not both"},
		{"evt.test.b", `{"filter":"evt.test.a.>"}`, "repeat the filter"},
		{"evt.>", `{"filter":"evt.>"}`, "all_events"},
		{"evt.*.*.*", `{"filter":"evt.*.*.*"}`, "all_events"},
	} {
		if resp, body := del(c.confirm, c.body); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s", c.body, resp.StatusCode, body)
		}
	}
	if resp, body := do(t, "POST", base+"/events/delete", `{"filter":"evt.test.a.>"}`, csrfH); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("no confirm: %d %s", resp.StatusCode, body)
	}

	// Administrators only: operators can neither preview nor delete.
	operator := h.signInAs(t, "operator@example.com", users.RoleOperator)
	if code, _ := operator.do("POST", "/events/delete/preview", `{"filter":"evt.test.a.>"}`); code != http.StatusForbidden {
		t.Fatalf("operator preview: %d", code)
	}
	if code, _ := operator.do("POST", "/events/delete?confirm=evt.test.a.%3E", `{"filter":"evt.test.a.>"}`); code != http.StatusForbidden {
		t.Fatalf("operator delete: %d", code)
	}

	// Never beside a backup or restore.
	h.deps.Backups = backup.New(h.db, h.deps.NC, h.deps.JS, backup.Options{})
	release, err := h.deps.Backups.Hold("test")
	if err != nil {
		t.Fatal(err)
	}
	if resp, body := del("evt.test.a.>", `{"filter":"evt.test.a.>"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("beside a backup: %d %s", resp.StatusCode, body)
	}
	release()

	resp, body = del("evt.test.a.>", `{"filter":"evt.test.a.>","keep":2}`)
	var res rollup.PurgeResult
	_ = json.Unmarshal([]byte(body), &res)
	if resp.StatusCode != 200 || res.Deleted != 3 || res.SubjectsRemoved != 0 {
		t.Fatalf("keep 2: %d %s", resp.StatusCode, body)
	}
	resp, body = del("evt.test.a.>", `{"filter":"evt.test.a.>"}`)
	_ = json.Unmarshal([]byte(body), &res)
	if resp.StatusCode != 200 || res.Deleted != 2 || res.SubjectsRemoved != 1 {
		t.Fatalf("delete: %d %s", resp.StatusCode, body)
	}
	if h.deps.Backups.Running() != "" {
		t.Fatal("backup lock not released")
	}
	if s, err := h.deps.Rollup.Subject(ctx, streams.Events, "evt.test.a.created"); err == nil {
		t.Fatalf("subject still indexed: %+v", s)
	}
	if b, err := h.deps.Rollup.Subject(ctx, streams.Events, "evt.test.b.created"); err != nil || b.Msgs != 3 {
		t.Fatalf("other subject: %+v %v", b, err)
	}
	entries, err := audit.List(ctx, h.db, audit.Filter{Action: "events.delete"})
	if err != nil || len(entries) != 2 {
		t.Fatalf("audit %+v %v", entries, err)
	}
	if e := entries[0]; e.Target != "evt.test.a.>" || e.Result != audit.OK || e.Details["deleted"] != float64(2) || e.Actor == "" {
		t.Fatalf("audit entry %+v", e)
	}
	if e := entries[1]; e.Details["keep"] != float64(2) || e.Details["deleted"] != float64(3) {
		t.Fatalf("audit keep entry %+v", e)
	}

	// The start of each deletion is audited before its first batch.
	starts, err := audit.List(ctx, h.db, audit.Filter{Action: "events.delete.start"})
	if err != nil || len(starts) != 2 {
		t.Fatalf("start audit %+v %v", starts, err)
	}
	for _, s := range starts {
		if s.Actor == "" || s.Result != audit.OK || s.Details["filter"] != s.Target || s.Details["preview_events"] == nil {
			t.Fatalf("start entry %+v", s)
		}
	}
	// The zero time is not a cutoff.
	if resp, body := del("evt.test.b.>", `{"filter":"evt.test.b.>","before":"0001-01-01T00:00:00Z"}`); resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("zero before: %d %s", resp.StatusCode, body)
	}

	// A session older than the re-authentication window is refused.
	keys, err := users.DeriveKeys(h.env.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	h.deps.Users = users.New(h.db, keys, users.Options{MFARequiredRoles: []string{}, ReauthWindow: time.Minute, SessionIdle: 48 * time.Hour,
		SessionAbsolute: 72 * time.Hour, Now: func() time.Time { return time.Now().Add(time.Hour) }})
	if resp, body := del("evt.test.b.>", `{"filter":"evt.test.b.>"}`); resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "_required") {
		t.Fatalf("stale session: %d %s", resp.StatusCode, body)
	}
	if resp, body := do(t, "POST", base+"/events/delete/preview", `{"filter":"evt.test.b.>"}`, csrfH); resp.StatusCode != 200 {
		t.Fatalf("preview with a stale session: %d %s", resp.StatusCode, body)
	}
}
