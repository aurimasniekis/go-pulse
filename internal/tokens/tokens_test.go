package tokens

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/natsauth"
	"github.com/aurimasniekis/go-pulse/internal/store"
)

func svc(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(t.TempDir(), "pulse.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return New(db)
}

func TestLifecycle(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	tok, secret, err := s.Create(ctx, CreateInput{Name: "ci", Grants: []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "evt.ci.>"}}, CIDRs: []string{"10.1.2.3", "192.168.0.0/16"}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, "pulse_"+tok.Prefix+"_") || len(secret) < 50 || tok.CIDRs[0] != "10.1.2.3/32" {
		t.Fatalf("%s %+v", secret, tok)
	}
	got, err := s.Authenticate(ctx, secret, "192.168.4.5")
	if err != nil || got.ID != tok.ID {
		t.Fatalf("auth: %v", err)
	}
	for name, c := range map[string]struct{ bearer, ip string }{
		"wrong ip":       {secret, "8.8.8.8"},
		"tampered":       {secret[:len(secret)-1] + "x", "10.1.2.3"},
		"unknown prefix": {"pulse_zzzzzzzz_" + secret[16:], "10.1.2.3"},
		"garbage":        {"Bearer nope", "10.1.2.3"},
		"empty":          {"", "10.1.2.3"},
	} {
		if _, err := s.Authenticate(ctx, c.bearer, c.ip); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.Revoke(ctx, tok.ID, audit.System); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, secret, "10.1.2.3"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("revoked token authenticated")
	}
	got, _ = s.Get(ctx, tok.ID)
	if got.Status != "revoked" {
		t.Fatalf("status %s", got.Status)
	}
	if err := s.Revoke(ctx, "nope", audit.System); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke unknown: %v", err)
	}
}

func TestExpiryAndValidation(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	_, secret, err := s.Create(ctx, CreateInput{Name: "short", ExpiresIn: time.Second}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if _, err := s.Authenticate(ctx, secret, "1.2.3.4"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("expired token authenticated")
	}
	for name, in := range map[string]CreateInput{
		"bad name":      {Name: "Bad Name"},
		"durable grant": {Name: "d", Grants: []natsauth.Grant{{Action: natsauth.ActDurable, Subject: "evt.>", Name: "x"}}},
		"bad grant":     {Name: "g", Grants: []natsauth.Grant{{Action: natsauth.ActPublish, Subject: ">"}}},
		"bad cidr":      {Name: "c", CIDRs: []string{"10.0.0.0/99"}},
	} {
		if _, _, err := s.Create(ctx, in, audit.System); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := s.Create(ctx, CreateInput{Name: "short"}, audit.System); !errors.Is(err, ErrInvalid) {
		t.Fatal("duplicate name accepted")
	}
}

// TestNeverExpires: a narrow publish-only token can be created without expiry; it authenticates with the clock far in
// the future, cannot be deleted while active, and revocation still works (ADR-0042).
func TestNeverExpires(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	grants := []natsauth.Grant{{Action: natsauth.ActPublish, Subject: "evt.car.driving.*"}, {Action: natsauth.ActPublish, Subject: "evt.car.driving.started.home"}}
	tok, secret, err := s.Create(ctx, CreateInput{Name: "phone", Grants: grants, NeverExpires: true}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if !tok.NeverExpires || !tok.ExpiresAt.IsZero() || tok.Status != "active" {
		t.Fatalf("created %+v", tok)
	}
	var exp sql.NullInt64
	if err := s.db.R().QueryRowContext(ctx, "SELECT expires_at FROM http_tokens WHERE id = ?", tok.ID).Scan(&exp); err != nil || exp.Valid {
		t.Fatalf("stored expires_at %v %v", exp, err)
	}
	s.now = func() time.Time { return time.Now().AddDate(200, 0, 0) }
	got, err := s.Authenticate(ctx, secret, "203.0.113.7")
	if err != nil || got.ID != tok.ID || !got.NeverExpires || got.Status != "active" {
		t.Fatalf("auth in 200 years: %+v %v", got, err)
	}
	if ts, _ := s.List(ctx); len(ts) != 1 || !ts[0].NeverExpires || ts[0].Status != "active" {
		t.Fatalf("list %+v", ts)
	}
	if err := s.Delete(ctx, tok.ID, audit.System); !errors.Is(err, ErrActive) {
		t.Fatalf("delete active never-expiring token: %v", err)
	}
	es, err := audit.List(ctx, s.db, audit.Filter{Action: "token.create", Target: tok.ID, Limit: 10})
	if err != nil || len(es) != 1 || es[0].Details["never_expires"] != true {
		t.Fatalf("audit %+v %v", es, err)
	}
	if err := s.Revoke(ctx, tok.ID, audit.System); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Authenticate(ctx, secret, "203.0.113.7"); !errors.Is(err, ErrUnauthenticated) {
		t.Fatal("revoked never-expiring token authenticated")
	}
	if got, _ := s.Get(ctx, tok.ID); got.Status != "revoked" {
		t.Fatalf("status %s", got.Status)
	}
	if err := s.Delete(ctx, tok.ID, audit.System); err != nil {
		t.Fatalf("delete revoked: %v", err)
	}

	// An ordinary token keeps its default expiry.
	plain, _, err := s.Create(ctx, CreateInput{Name: "plain", Grants: grants}, audit.System)
	if err != nil || plain.NeverExpires || plain.ExpiresAt.Sub(s.now()) < DefaultExpiry-time.Minute || plain.ExpiresAt.Sub(s.now()) > DefaultExpiry {
		t.Fatalf("plain %+v %v", plain, err)
	}
}

// TestNeverExpiresScope: every rule of the qualifying scope is enforced on the server.
func TestNeverExpiresScope(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	pub := func(subj string) natsauth.Grant { return natsauth.Grant{Action: natsauth.ActPublish, Subject: subj} }
	for _, subj := range []string{"evt.car.driving.started", "evt.car.driving.*", "evt.car.driving.*.x", "evt.a.b.*.*"} {
		if err := CheckNeverExpiresScope([]natsauth.Grant{pub(subj)}); err != nil {
			t.Errorf("%s refused: %v", subj, err)
		}
	}
	// CheckNeverExpiresScope validates the grants itself, so a malformed one is refused rather than panicking or passing.
	for name, g := range map[string]natsauth.Grant{
		"unknown action": {Action: "bogus", Subject: "evt.car.driving.started"},
		"empty subject":  {Action: natsauth.ActPublish, Subject: ""},
		"bad subject":    {Action: natsauth.ActPublish, Subject: "evt..driving.started"},
		"inbox subject":  {Action: natsauth.ActPublish, Subject: "_INBOX.a.b.c"},
	} {
		if err := CheckNeverExpiresScope([]natsauth.Grant{g}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		grants    []natsauth.Grant
		expiresIn time.Duration
		want      string
	}{
		"no grants":         {nil, 0, "at least one publish or state grant"},
		"subscribe grant":   {[]natsauth.Grant{pub("evt.car.driving.started"), {Action: natsauth.ActSubscribe, Subject: "evt.car.driving.started"}}, 0, "only have publish and state grants"},
		"request grant":     {[]natsauth.Grant{{Action: natsauth.ActRequest, Subject: "evt.car.driving.started"}}, 0, "only have publish and state grants"},
		"full wildcard":     {[]natsauth.Grant{pub("evt.>")}, 0, "'>'"},
		"tail wildcard":     {[]natsauth.Grant{pub("evt.car.driving.>")}, 0, "'>'"},
		"domain wildcard":   {[]natsauth.Grant{pub("evt.*.driving.started")}, 0, "literal evt.<domain>.<entity>"},
		"entity wildcard":   {[]natsauth.Grant{pub("evt.car.*.started")}, 0, "literal evt.<domain>.<entity>"},
		"all wildcards":     {[]natsauth.Grant{pub("evt.*.*.*")}, 0, "literal evt.<domain>.<entity>"},
		"not under evt":     {[]natsauth.Grant{pub("svc.x.y.z")}, 0, "literal evt.<domain>.<entity>"},
		"three tokens":      {[]natsauth.Grant{pub("evt.car.driving")}, 0, "at least 4 tokens"},
		"both expiry kinds": {[]natsauth.Grant{pub("evt.car.driving.started")}, 24 * time.Hour, "mutually exclusive"},
	} {
		_, _, err := s.Create(ctx, CreateInput{Name: "n", Grants: c.grants, ExpiresIn: c.expiresIn, NeverExpires: true}, audit.System)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if ts, _ := s.List(ctx); len(ts) != 0 {
		t.Fatalf("refused tokens stored: %+v", ts)
	}
}

// TestNeverExpiresStateScope: never-expiring tokens may carry narrow state grants (ADR-0043, operator decision A)
// beside the unchanged publish rule; broad state patterns, pulse-prefixed ones and every other action still give 422
// naming the grant. Expiring tokens may read any state pattern, pulse.* included.
func TestNeverExpiresStateScope(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	st := func(p string) natsauth.Grant { return natsauth.Grant{Action: natsauth.ActState, Subject: p} }
	pub := natsauth.Grant{Action: natsauth.ActPublish, Subject: "evt.car.driving.*"}
	for name, grants := range map[string][]natsauth.Grant{
		"literal name":         {st("car.driving")},
		"one-token name":       {st("office-occupied")},
		"four-token name":      {st("home.door.front.lock")},
		"second-token *":       {st("car.*")},
		"middle *":             {st("home.*.open")},
		"several":              {st("car.driving"), st("home.*")},
		"state and publish":    {pub, st("car.driving")},
		"state before publish": {st("car.*"), pub},
	} {
		if err := CheckNeverExpiresScope(grants); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		grants []natsauth.Grant
		want   string
	}{
		"every state":          {[]natsauth.Grant{st(">")}, `">"`},
		"one-token wildcard":   {[]natsauth.Grant{st("*")}, `"*"`},
		"tail wildcard":        {[]natsauth.Grant{st("car.>")}, `"car.>" may not contain '>'`},
		"leading wildcard":     {[]natsauth.Grant{st("*.driving")}, `"*.driving" must start with a literal token`},
		"pulse pattern":        {[]natsauth.Grant{st("pulse.*")}, `"pulse.*" may not start with pulse`},
		"pulse name":           {[]natsauth.Grant{st("pulse.uptime")}, `"pulse.uptime" may not start with pulse`},
		"invalid pattern":      {[]natsauth.Grant{st("Car.Driving")}, "invalid state name token"},
		"broad beside narrow":  {[]natsauth.Grant{st("car.driving"), st("home.>")}, `grant 1: a never-expiring token's state grant "home.>"`},
		"subscribe with state": {[]natsauth.Grant{st("car.driving"), {Action: natsauth.ActSubscribe, Subject: "evt.pulse.state.>"}}, "only have publish and state grants, not subscribe"},
		"request with state":   {[]natsauth.Grant{st("car.driving"), {Action: natsauth.ActRequest, Subject: "svc.car.get"}}, "only have publish and state grants, not request"},
		"broad publish":        {[]natsauth.Grant{st("car.driving"), {Action: natsauth.ActPublish, Subject: "evt.car.>"}}, "may not contain '>'"},
	} {
		_, _, err := s.Create(ctx, CreateInput{Name: "n", Grants: c.grants, NeverExpires: true}, audit.System)
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A state-only token qualifies and authenticates without expiry.
	tok, secret, err := s.Create(ctx, CreateInput{Name: "widget", Grants: []natsauth.Grant{st("car.driving")}, NeverExpires: true}, audit.System)
	if err != nil || !tok.NeverExpires {
		t.Fatalf("state-only never-expiring token: %+v %v", tok, err)
	}
	s.now = func() time.Time { return time.Now().AddDate(100, 0, 0) }
	if got, err := s.Authenticate(ctx, secret, "203.0.113.9"); err != nil || !natsauth.Allows(got.Grants, natsauth.ActState, "car.driving") {
		t.Fatalf("auth: %+v %v", got, err)
	}
	s.now = time.Now
	// Expiring tokens may read pulse.* and every state.
	for _, p := range []string{"pulse.*", "pulse.uptime", ">", "*", "*.driving", "car.>"} {
		if _, _, err := s.Create(ctx, CreateInput{Name: "reader-" + strings.NewReplacer(".", "-", "*", "star", ">", "gt").Replace(p), Grants: []natsauth.Grant{st(p)}}, audit.System); err != nil {
			t.Errorf("expiring token with state grant %q: %v", p, err)
		}
	}
	// Invalid state patterns are refused on every token.
	if _, _, err := s.Create(ctx, CreateInput{Name: "bad", Grants: []natsauth.Grant{st("car.>.x")}}, audit.System); !errors.Is(err, ErrInvalid) {
		t.Errorf("invalid pattern: %v", err)
	}
}

// _sys.state.> is subscribe-only on tokens too.
func TestTokenStateNotifyGrants(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	for _, a := range []natsauth.Action{natsauth.ActPublish, natsauth.ActRequest, natsauth.ActReply} {
		if _, _, err := s.Create(ctx, CreateInput{Name: "bad", Grants: []natsauth.Grant{{Action: a, Subject: "_sys.state.>"}}}, audit.System); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s on _sys.state.>: %v", a, err)
		}
	}
	if _, _, err := s.Create(ctx, CreateInput{Name: "reader", Grants: []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "_sys.state.>"}}}, audit.System); err != nil {
		t.Errorf("subscribe on _sys.state.>: %v", err)
	}
}

// The MCP tool allowlist: every tool by default (nil), a list once set, read back by Authenticate, Get and List.
func TestMCPTools(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	tok, secret, err := s.Create(ctx, CreateInput{Name: "agent", Grants: []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.>"}}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Authenticate(ctx, secret, "192.0.2.1"); got.MCPTools != nil {
		t.Fatalf("default: %v", got.MCPTools)
	}
	if err := s.SetMCPTools(ctx, tok.ID, []string{"read_events", "whoami"}, audit.System); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Authenticate(ctx, secret, "192.0.2.1")
	if strings.Join(got.MCPTools, ",") != "read_events,whoami" {
		t.Fatalf("after set: %v", got.MCPTools)
	}
	if l, _ := s.List(ctx); len(l) != 1 || len(l[0].MCPTools) != 2 {
		t.Fatalf("list: %+v", l)
	}
	if err := s.SetMCPTools(ctx, tok.ID, nil, audit.System); err != nil {
		t.Fatal(err)
	}
	if g, _ := s.Get(ctx, tok.ID); g.MCPTools != nil {
		t.Fatalf("every tool again: %v", g.MCPTools)
	}
	if err := s.SetMCPTools(ctx, "nope", nil, audit.System); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}

// A stored value that is not a list fails closed: a JSON null (or garbage) in mcp_tools is no tools, never every tool.
func TestMCPToolsCorruptStoredFailsClosed(t *testing.T) {
	s := svc(t)
	ctx := context.Background()
	tok, secret, err := s.Create(ctx, CreateInput{Name: "agent", Grants: []natsauth.Grant{{Action: natsauth.ActSubscribe, Subject: "evt.>"}}}, audit.System)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"null", "{}", "not json"} {
		if err := s.db.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE http_tokens SET mcp_tools = ? WHERE id = ?", raw, tok.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		got, err := s.Authenticate(ctx, secret, "192.0.2.1")
		if err != nil {
			t.Fatalf("%s: authenticate: %v", raw, err)
		}
		if got.MCPTools == nil || len(got.MCPTools) != 0 {
			t.Fatalf("%s: want no tools, got %#v", raw, got.MCPTools)
		}
		if g, _ := s.Get(ctx, tok.ID); g.MCPTools == nil || len(g.MCPTools) != 0 {
			t.Fatalf("%s: Get want no tools, got %#v", raw, g.MCPTools)
		}
	}
}
