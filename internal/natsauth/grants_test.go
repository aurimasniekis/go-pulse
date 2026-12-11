package natsauth

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

const cid = "01hzzabcdeabcdeabcdeabcdea"

func TestValidateGrant(t *testing.T) {
	good := []Grant{
		{Action: ActPublish, Subject: "evt.home.door.opened"},
		{Action: ActSubscribe, Subject: "evt.home.>"},
		{Action: ActSubscribe, Subject: "evt.*.door.*", Stream: "EVENTS"},
		{Action: ActSubscribe, Subject: "_sys.alert.>"},
		{Action: ActRequest, Subject: "svc.weather.get"},
		{Action: ActReply, Subject: "svc.weather.>"},
		{Action: ActDurable, Subject: "evt.home.>", Name: "indexer"},
		{Action: ActBlobs},
	}
	for _, g := range good {
		if err := g.Validate(); err != nil {
			t.Errorf("%+v: %v", g, err)
		}
	}
	bad := []Grant{
		{Action: "admin", Subject: "evt.>"},
		{Action: ActPublish, Subject: ">"},
		{Action: ActPublish, Subject: "*.x"},
		{Action: ActPublish, Subject: "$JS.API.STREAM.DELETE.EVENTS"},
		{Action: ActSubscribe, Subject: "$KV.x.>"},
		{Action: ActSubscribe, Subject: "_INBOX.>"},
		{Action: ActSubscribe, Subject: "_sys.audit.>"},
		{Action: ActPublish, Subject: "evt.>.x"},
		{Action: ActPublish, Subject: "evt..x"},
		{Action: ActPublish, Subject: "evt.a b"},
		{Action: ActPublish, Subject: "evt.x", Stream: "EVENTS"},
		{Action: ActDurable, Subject: "evt.x", Name: "Bad Name"},
		{Action: ActSubscribe, Subject: "evt.x", Name: "n"},
		{Action: ActBlobs, Subject: "evt.x"},
		{Action: ActSubscribe, Subject: "evt.x", Stream: "bad.stream"},
	}
	for _, g := range bad {
		if err := g.Validate(); err == nil {
			t.Errorf("%+v accepted", g)
		}
	}
}

func has(l jwt.StringList, s string) bool { return slices.Contains(l, s) }

func TestPermissionsNoGrants(t *testing.T) {
	p, err := Permissions(cid, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// An empty allow list would mean "allow everything not denied".
	if len(p.Pub.Allow) != 1 || p.Pub.Allow[0] != DenyAllSentinel {
		t.Fatalf("pub allow %v", p.Pub.Allow)
	}
	if len(p.Sub.Allow) != 1 || p.Sub.Allow[0] != "_INBOX_"+cid+".>" {
		t.Fatalf("sub allow %v", p.Sub.Allow)
	}
	for _, d := range []string{"$KV.>", "$O.>", "$SYS.>", "$JS.API.STREAM.DELETE.>", "$JS.API.DIRECT.GET.EVENTS", "$JS.API.STREAM.MSG.GET.>", "evt.pulse.state.>"} {
		if !has(p.Pub.Deny, d) {
			t.Errorf("missing deny %s", d)
		}
	}
	if p.Resp != nil {
		t.Fatal("responses allowed without a reply grant")
	}
}

func TestPermissionsByAction(t *testing.T) {
	p, err := Permissions(cid, []Grant{
		{Action: ActPublish, Subject: "evt.a.>"},
		{Action: ActSubscribe, Subject: "evt.b.>"},
		{Action: ActDurable, Subject: "evt.c.>", Name: "idx"},
		{Action: ActReply, Subject: "svc.x"},
		{Action: ActBlobs},
	}, []string{InboxPrefix(cid), BridgeInboxPrefix})
	if err != nil {
		t.Fatal(err)
	}
	wantPub := []string{
		"_INBOX_" + cid + ".>",
		"_INBOX__bridge.>",
		"evt.a.>",
		"$JS.API.CONSUMER.CREATE.EVENTS.*.evt.b.>",
		"$JS.API.DIRECT.GET.EVENTS.evt.b.>",
		"$JS.API.CONSUMER.CREATE.EVENTS." + cid + "_idx.evt.c.>",
		"$JS.API.CONSUMER.DELETE.EVENTS." + cid + "_idx",
		"$O.blobs.>",
		"$JS.API.CONSUMER.DELETE.OBJ_blobs.*",
	}
	for _, w := range wantPub {
		if !has(p.Pub.Allow, w) {
			t.Errorf("missing pub allow %s", w)
		}
	}
	for _, w := range []string{"evt.b.>", "svc.x", "_INBOX_" + cid + ".>"} {
		if !has(p.Sub.Allow, w) {
			t.Errorf("missing sub allow %s", w)
		}
	}
	if has(p.Pub.Deny, "$O.>") {
		t.Error("blobs grant still denies $O.>")
	}
	if has(p.Pub.Allow, "$JS.API.CONSUMER.DELETE.EVENTS.*") {
		t.Error("ephemeral grants must not delete arbitrary consumers")
	}
	// The only consumer deletes allowed: the durable's own, and the object-store read consumers on the blobs stream.
	for _, a := range p.Pub.Allow {
		if strings.HasPrefix(a, "$JS.API.CONSUMER.DELETE.") && a != "$JS.API.CONSUMER.DELETE.EVENTS."+cid+"_idx" && a != "$JS.API.CONSUMER.DELETE.OBJ_blobs.*" {
			t.Errorf("unexpected consumer delete allow %s", a)
		}
	}
	// Without a blobs grant there is no delete on the blobs stream.
	if np, err := Permissions(cid, []Grant{{Action: ActSubscribe, Subject: "evt.b.>"}}, nil); err != nil || has(np.Pub.Allow, "$JS.API.CONSUMER.DELETE.OBJ_blobs.*") {
		t.Errorf("consumer delete on the blobs stream without a blobs grant: %v", err)
	}
	if p.Resp != nil {
		t.Error("reply grant set response permissions")
	}
	// Deterministic: same input, same output order.
	q, _ := Permissions(cid, []Grant{
		{Action: ActBlobs},
		{Action: ActReply, Subject: "svc.x"},
		{Action: ActDurable, Subject: "evt.c.>", Name: "idx"},
		{Action: ActSubscribe, Subject: "evt.b.>"},
		{Action: ActPublish, Subject: "evt.a.>"},
	}, []string{BridgeInboxPrefix, InboxPrefix(cid)})
	if !slices.Equal(p.Pub.Allow, q.Pub.Allow) || !slices.Equal(p.Sub.Allow, q.Sub.Allow) || !slices.Equal(p.Pub.Deny, q.Pub.Deny) {
		t.Fatal("permissions depend on grant order")
	}
}

func TestPermissionsRejectsBadInput(t *testing.T) {
	if _, err := Permissions("BAD ID", nil, nil); err == nil {
		t.Fatal("bad client id accepted")
	}
	if _, err := Permissions(cid, []Grant{{Action: ActPublish, Subject: ">"}}, nil); err == nil {
		t.Fatal("bad grant accepted")
	}
}

func TestAccountEquivalent(t *testing.T) {
	// Covered end to end in internal/clients; here only the negative path on garbage input.
	if AccountEquivalent("x", "y") {
		t.Fatal("garbage considered equivalent")
	}
}

func TestSubsetAndAllows(t *testing.T) {
	for _, c := range []struct {
		filter, pattern string
		want            bool
	}{
		{"evt.a.b.c", "evt.a.>", true}, {"evt.a", "evt.a.>", false}, {"evt.a.>", "evt.a.>", true}, {"evt.a.b.>", "evt.a.>", true},
		{"evt.>", "evt.a.>", false}, {"evt.*.b.c", "evt.a.>", false}, {"evt.a.*.c", "evt.a.>", true}, {"evt.a.b", "evt.*.b", true},
		{"evt.*.b", "evt.*.b", true}, {"evt.>", "evt.*.b", false}, {"evt.a.b", "evt.a.b", true}, {"evt.a.b", "evt.a.c", false},
		{"evt.a.b.c", "evt.a.b", false}, {">", ">", true}, {"x", ">", true},
	} {
		if got := Subset(c.filter, c.pattern); got != c.want {
			t.Errorf("Subset(%q, %q) = %v", c.filter, c.pattern, got)
		}
	}
	gs := []Grant{{Action: ActPublish, Subject: "evt.home.>"}, {Action: ActDurable, Subject: "evt.work.>", Name: "x"}, {Action: ActRequest, Subject: "svc.*"}}
	if !Allows(gs, ActPublish, "evt.home.door.opened") || Allows(gs, ActPublish, "evt.work.a.b") {
		t.Error("publish")
	}
	if !Allows(gs, ActSubscribe, "evt.work.build.>") || Allows(gs, ActSubscribe, "evt.home.>") {
		t.Error("subscribe via durable")
	}
	if !Allows(gs, ActRequest, "svc.weather") || Allows(gs, ActRequest, "svc.a.b") {
		t.Error("request")
	}
}

// The state change events' subjects are reserved for pulsed (docs/design/states.md §5.6): every client's fixed publish
// denies include them, whatever its grants, and publish/request/reply grants inside them are refused.
func TestReservedStateEvents(t *testing.T) {
	p, err := Permissions(cid, []Grant{{Action: ActPublish, Subject: "evt.>"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !has(p.Pub.Allow, "evt.>") || !has(p.Pub.Deny, ReservedStateEvents) {
		t.Fatalf("evt.> publish must be allowed with the reserved deny: allow %v deny %v", p.Pub.Allow, p.Pub.Deny)
	}
	refused := []Grant{
		{Action: ActPublish, Subject: "evt.pulse.state.>"},
		{Action: ActPublish, Subject: "evt.pulse.state.changed.car.driving"},
		{Action: ActRequest, Subject: "evt.pulse.state.changed.*"},
		{Action: ActReply, Subject: "evt.pulse.state.x.>"},
	}
	for _, g := range refused {
		if err := g.CheckReserved(); err == nil {
			t.Errorf("%+v accepted", g)
		}
	}
	allowed := []Grant{
		{Action: ActSubscribe, Subject: "evt.pulse.state.>"},
		{Action: ActDurable, Subject: "evt.pulse.state.>", Name: "states"},
		{Action: ActPublish, Subject: "evt.>"},
		{Action: ActPublish, Subject: "evt.pulse.*.x"},
		{Action: ActPublish, Subject: "evt.pulse.status.x"},
		{Action: ActRequest, Subject: "svc.pulse.state.x"},
	}
	for _, g := range allowed {
		if err := g.CheckReserved(); err != nil {
			t.Errorf("%+v refused: %v", g, err)
		}
	}
	for s, want := range map[string]bool{"evt.pulse.state.changed.a": true, "evt.pulse.state.>": true, "evt.pulse.state": false,
		"evt.>": false, "evt.pulse.>": false, "evt.pulse.stateful.x": false} {
		if got := InsideReserved(s); got != want {
			t.Errorf("InsideReserved(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestOverlaps(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"svc.x", "svc.x", true}, {"svc.x", "svc.y", false}, {"svc.*", "svc.x", true}, {"svc.x", "svc.*", true},
		{"svc.>", "svc.x.y", true}, {"svc.x.y", "svc.>", true}, {"svc.>", "svc", false}, {"svc", "svc.>", false},
		{"svc.>", "svc.*", true}, {"svc.*", "svc.>", true}, {"svc.*.a", "svc.b.*", true}, {"svc.*.a", "svc.b.c", false},
		{"svc.*", "svc.x.y", false}, {"svc.x.y", "svc.*", false}, {"svc.>", "other.>", false}, {"*.x", "svc.>", true},
		{"svc.a.>", "svc.*.b", true}, {"svc.a.>", "svc.b.>", false}, {"svc.x", "svc.x.y", false}, {">", "a", true},
	} {
		if got := Overlaps(c.a, c.b); got != c.want {
			t.Errorf("Overlaps(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := Overlaps(c.b, c.a); got != c.want {
			t.Errorf("Overlaps(%q, %q) = %v, want %v (symmetry)", c.b, c.a, got, c.want)
		}
	}
}

// allGrants is one grant of every action, reply included.
var allGrants = []Grant{
	{Action: ActPublish, Subject: "evt.a.>"},
	{Action: ActSubscribe, Subject: "evt.b.>"},
	{Action: ActRequest, Subject: "svc.q"},
	{Action: ActReply, Subject: "svc.r"},
	{Action: ActDurable, Subject: "evt.c.>", Name: "idx"},
	{Action: ActBlobs},
}

// ADR-0044: generated permissions never enable dynamic response permissions, whatever the grants.
func TestPermissionsNeverSetResponsePermissions(t *testing.T) {
	for mask := 0; mask < 1<<len(allGrants); mask++ {
		var gs []Grant
		for i, g := range allGrants {
			if mask&(1<<i) != 0 {
				gs = append(gs, g)
			}
		}
		scope := ClientScope{ClientID: cid, Grants: gs}
		p, err := Permissions(cid, gs, ReplyTargets(scope, []ClientScope{scope}))
		if err != nil {
			t.Fatal(err)
		}
		if p.Resp != nil {
			t.Fatalf("grants %v: response permissions set", gs)
		}
	}
}

func TestReplyGrantTargets(t *testing.T) {
	const r, q1, q2, q3, q4 = "responder01", "requester01", "publisher01", "wildcard001", "unrelated01"
	responder := ClientScope{ClientID: r, Grants: []Grant{{Action: ActReply, Subject: "svc.weather.>"}, {Action: ActReply, Subject: "svc.time"}}}
	clients := []ClientScope{
		responder,
		{ClientID: q1, Grants: []Grant{{Action: ActRequest, Subject: "svc.weather.today"}}},
		{ClientID: q2, Grants: []Grant{{Action: ActPublish, Subject: "svc.time"}}},
		{ClientID: q3, Grants: []Grant{{Action: ActRequest, Subject: "svc.*.today"}, {Action: ActRequest, Subject: "svc.>"}}},
		{ClientID: q4, Grants: []Grant{
			{Action: ActRequest, Subject: "svc.other"}, {Action: ActSubscribe, Subject: "svc.time"},
			{Action: ActReply, Subject: "svc.weather.>"}, {Action: ActRequest, Subject: "svc.weather"},
		}},
	}
	want := []string{BridgeInboxPrefix, InboxPrefix(q2), InboxPrefix(q1), InboxPrefix(q3)}
	slices.Sort(want)
	if got := ReplyTargets(responder, clients); !slices.Equal(got, want) {
		t.Fatalf("targets %v, want %v", got, want)
	}
	// The responder's own request grant makes its own inbox a target; a requester missing from the list (revoked or
	// expired clients are not in the spec) is not.
	self := ClientScope{ClientID: r, Grants: append(slices.Clone(responder.Grants), Grant{Action: ActRequest, Subject: "svc.time"})}
	if got := ReplyTargets(self, []ClientScope{self}); !slices.Equal(got, []string{BridgeInboxPrefix, InboxPrefix(r)}) {
		t.Fatalf("self targets %v", got)
	}
	if got := ReplyTargets(clients[1], clients); got != nil {
		t.Fatalf("client without reply grants has targets %v", got)
	}

	p, err := Permissions(r, responder.Grants, ReplyTargets(responder, clients))
	if err != nil {
		t.Fatal(err)
	}
	wantPub := []string{"_INBOX__bridge.>", "_INBOX_" + q2 + ".>", "_INBOX_" + q1 + ".>", "_INBOX_" + q3 + ".>"}
	slices.Sort(wantPub)
	if !slices.Equal([]string(p.Pub.Allow), wantPub) {
		t.Fatalf("pub allow %v, want %v", p.Pub.Allow, wantPub)
	}
	for _, bad := range []string{"_INBOX", "_INBOX.", "_INBOX_X", "evt.a", "_INBOX_" + r + ".>", "_INBOX__bridge.x"} {
		if _, err := Permissions(r, responder.Grants, []string{bad}); err == nil {
			t.Errorf("reply target %q accepted", bad)
		}
	}
}

// ADR-0044: no JWT pulsed generates carries response permissions.
func TestGeneratedJWTsCarryNoResponsePermissions(t *testing.T) {
	op, _ := nkeys.CreateOperator()
	acct, _ := nkeys.CreateAccount()
	signer, _ := nkeys.CreateAccount()
	acctPub, _ := acct.PublicKey()
	signerPub, _ := signer.PublicKey()
	var spec AppAccountSpec
	spec.SigningKey = signerPub
	for i, id := range []string{"client000001", "client000002", "client000003"} {
		sk, _ := nkeys.CreateAccount()
		skPub, _ := sk.PublicKey()
		spec.Clients = append(spec.Clients, ClientScope{ClientID: id, SigningKey: skPub, Grants: allGrants[i:]})
	}
	ac, err := AppAccountClaims(acctPub, spec)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := EncodeAccount(ac, op)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := jwt.DecodeAccountClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	scopes := 0
	for k := range dec.SigningKeys {
		s, ok := dec.SigningKeys.GetScope(k)
		if !ok || s == nil {
			continue
		}
		scopes++
		if us, ok := s.(*jwt.UserScope); !ok || us.Template.Resp != nil {
			t.Fatalf("scope %s carries response permissions", k)
		}
	}
	if scopes != len(spec.Clients) {
		t.Fatalf("%d scopes, want %d", scopes, len(spec.Clients))
	}
	iss, err := IssueClient("client000001", "c", acctPub, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	user, _ := nkeys.CreateUser()
	userPub, _ := user.PublicKey()
	plain, err := UserJWT(userPub, acctPub, signer, UserOptions{Name: "pulsed"})
	if err != nil {
		t.Fatal(err)
	}
	userTok := strings.SplitN(strings.SplitN(string(iss.Creds), "-----\n", 2)[1], "\n", 2)[0]
	for name, tok := range map[string]string{"account": tok, "client": userTok, "pulsed": plain} {
		parts := strings.Split(tok, ".")
		if len(parts) != 3 {
			t.Fatalf("%s: not a JWT", name)
		}
		body, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), `"resp"`) {
			t.Fatalf("%s JWT carries response permissions: %s", name, body)
		}
	}
}

// Alert notifications are published only by pulsed: _sys.alert.> is subscribe-only. Every other action is refused by
// CheckReserved, and the fixed publish deny covers grants stored before the restriction.
func TestReservedAlertEvents(t *testing.T) {
	for _, a := range []Action{ActPublish, ActRequest, ActReply} {
		for _, s := range []string{"_sys.alert.>", "_sys.alert.*", "_sys.alert.cert_expiry", "_sys.alert"} {
			g := Grant{Action: a, Subject: s}
			if err := g.Validate(); err != nil {
				t.Fatalf("%+v must stay valid so stored grants load: %v", g, err)
			}
			if err := g.CheckReserved(); err == nil || !strings.Contains(err.Error(), "subscribe-only") {
				t.Errorf("%+v: got %v, want a subscribe-only error", g, err)
			}
		}
	}
	for _, g := range []Grant{
		{Action: ActSubscribe, Subject: "_sys.alert.>"},
		{Action: ActSubscribe, Subject: "_sys.alert.cert_expiry"},
		{Action: ActDurable, Subject: "_sys.alert.>", Name: "alerts"},
		{Action: ActPublish, Subject: "evt.alert.x"},
	} {
		if err := g.CheckReserved(); err != nil {
			t.Errorf("%+v refused: %v", g, err)
		}
	}
	// A grant stored before the restriction still generates permissions, with the publish denied.
	p, err := Permissions(cid, []Grant{{Action: ActPublish, Subject: "_sys.alert.>"}, {Action: ActSubscribe, Subject: "_sys.alert.>"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !has(p.Pub.Deny, ReservedAlertEvents) || !has(p.Sub.Allow, "_sys.alert.>") {
		t.Fatalf("deny %v sub allow %v", p.Pub.Deny, p.Sub.Allow)
	}
}

// State grants (docs/design/states.md §6.2): one state name or a pattern with * and a final >, validated against the
// name grammar; HTTP tokens only, so the permission generator ignores them.
func TestStateGrant(t *testing.T) {
	for _, s := range []string{"car.driving", "office-occupied", "car.*", "home.*.open", "home.>", ">", "*", "a.b.c.d", "a.b.c.>", "pulse.x", "*.driving"} {
		if err := (Grant{Action: ActState, Subject: s}).Validate(); err != nil {
			t.Errorf("%q refused: %v", s, err)
		}
	}
	for _, g := range []Grant{
		{Action: ActState},
		{Action: ActState, Subject: "Car.driving"},
		{Action: ActState, Subject: "car..driving"},
		{Action: ActState, Subject: "car.>.x"},
		{Action: ActState, Subject: "a.b.c.d.e"},
		{Action: ActState, Subject: "a.b.c.d.>"},
		{Action: ActState, Subject: "car driving"},
		{Action: ActState, Subject: "evt.$x"},
		{Action: ActState, Subject: strings.Repeat("a", 129)},
		{Action: ActState, Subject: "car.driving", Stream: "EVENTS"},
		{Action: ActState, Subject: "car.driving", Name: "x"},
	} {
		if err := g.Validate(); err == nil {
			t.Errorf("%+v accepted", g)
		}
	}
	grants := []Grant{{Action: ActState, Subject: "car.*"}, {Action: ActState, Subject: "home.>"}}
	for name, want := range map[string]bool{"car.driving": true, "car": false, "car.driving.x": false, "home.door.front": true, "home": false, "office": false} {
		if got := Allows(grants, ActState, name); got != want {
			t.Errorf("Allows(%s) = %v, want %v", name, got, want)
		}
	}
	if Allows([]Grant{{Action: ActSubscribe, Subject: "car.>"}}, ActState, "car.driving") || Allows(grants, ActSubscribe, "car.driving") {
		t.Error("state and subscribe grants must not stand in for each other")
	}
	// Ignored by the generator: the permissions are those of the other grants alone.
	base := []Grant{{Action: ActPublish, Subject: "evt.car.>"}}
	want, err := Permissions(cid, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Permissions(cid, append(base, grants...), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Pub.Allow, want.Pub.Allow) || !slices.Equal(got.Pub.Deny, want.Pub.Deny) || !slices.Equal(got.Sub.Allow, want.Sub.Allow) {
		t.Fatalf("state grants changed the permissions: %+v vs %+v", got, want)
	}
}

// State change notifications (_sys.state.<name>) are published only by pulsed: _sys.state.> is grantable for subscribe
// and subscribe-only. Publish, request and reply are refused by CheckReserved, and the fixed publish deny covers it.
func TestReservedStateNotify(t *testing.T) {
	for _, a := range []Action{ActPublish, ActRequest, ActReply} {
		for _, s := range []string{"_sys.state.>", "_sys.state.*", "_sys.state.car.driving", "_sys.state"} {
			g := Grant{Action: a, Subject: s}
			if err := g.Validate(); err != nil {
				t.Fatalf("%+v must be valid so CheckReserved can explain the refusal: %v", g, err)
			}
			if err := g.CheckReserved(); err == nil || !strings.Contains(err.Error(), "subscribe-only") {
				t.Errorf("%+v: got %v, want a subscribe-only error", g, err)
			}
		}
	}
	for _, g := range []Grant{
		{Action: ActSubscribe, Subject: "_sys.state.>"},
		{Action: ActSubscribe, Subject: "_sys.state.car.*"},
		{Action: ActDurable, Subject: "_sys.state.>", Name: "states"},
	} {
		if err := g.Validate(); err != nil {
			t.Errorf("%+v invalid: %v", g, err)
		}
		if err := g.CheckReserved(); err != nil {
			t.Errorf("%+v refused: %v", g, err)
		}
	}
	for _, s := range []string{"_sys.states.x", "_sys.>", "_sys.*.x", "_sys.audit.x"} {
		if err := (Grant{Action: ActSubscribe, Subject: s}).Validate(); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
	p, err := Permissions(cid, []Grant{{Action: ActSubscribe, Subject: "_sys.state.>"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !has(p.Pub.Deny, ReservedStateNotify) || !has(p.Sub.Allow, "_sys.state.>") {
		t.Fatalf("deny %v sub allow %v", p.Pub.Deny, p.Sub.Allow)
	}
}
