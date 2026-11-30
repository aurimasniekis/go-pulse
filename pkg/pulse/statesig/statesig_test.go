package statesig

import (
	"errors"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

func signed(t *testing.T, s *Signer, subject, id, body string) *nats.Msg {
	t.Helper()
	m := nats.NewMsg(subject)
	m.Header.Set(envelope.HeaderID, id)
	m.Data = []byte(body)
	s.SignMsg(m)
	return m
}

func TestChangeEventSignature(t *testing.T) {
	s, err := GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	keys := []Key{s.Key()}
	const subject, id, body = "evt.pulse.state.changed.car.driving", "state-01abc-3", `{"name":"car.driving","revision":3}`
	m := signed(t, s, subject, id, body)
	if !strings.HasPrefix(m.Header.Get(Header), "v1;kid="+s.Key().ID+";sig=") {
		t.Fatalf("header %q", m.Header.Get(Header))
	}
	if err := VerifyMsg(m, keys); err != nil {
		t.Fatalf("verify: %v", err)
	}
	notify := signed(t, s, "_sys.state.car.driving", id, body)
	if err := VerifyMsg(notify, keys); err != nil {
		t.Fatalf("verify notification: %v", err)
	}

	other, _ := GenerateSigner()
	tamper := []struct {
		name string
		mod  func(m *nats.Msg)
		want error
	}{
		{"other subject kind", func(m *nats.Msg) { m.Subject = "_sys.state.car.driving" }, ErrBadSignature},
		{"other state", func(m *nats.Msg) { m.Subject = "evt.pulse.state.changed.car.parked" }, ErrBadSignature},
		{"other message ID", func(m *nats.Msg) { m.Header.Set(envelope.HeaderID, "state-01abc-4") }, ErrBadSignature},
		{"other body", func(m *nats.Msg) { m.Data = []byte(`{"name":"car.driving","revision":4}`) }, ErrBadSignature},
		{"no message ID", func(m *nats.Msg) { m.Header.Del(envelope.HeaderID) }, ErrMalformed},
		{"two message IDs", func(m *nats.Msg) { m.Header.Add(envelope.HeaderID, "x") }, ErrMalformed},
		{"unsigned", func(m *nats.Msg) { m.Header.Del(Header) }, ErrUnsigned},
		{"two signatures", func(m *nats.Msg) { m.Header.Add(Header, m.Header.Get(Header)) }, ErrMalformed},
		{"extra subject header", func(m *nats.Msg) { m.Header.Set("Nats-Subject", m.Subject); m.Header.Add("Nats-Subject", m.Subject) }, ErrMalformed},
		{"other subject header", func(m *nats.Msg) { m.Header.Set("Nats-Subject", "evt.other.x.y") }, ErrMalformed},
		{"unknown key", func(m *nats.Msg) { other.SignMsg(m) }, ErrUnknownKey},
		{"forged kid", func(m *nats.Msg) {
			m.Header.Set(Header, strings.Replace(other.Sign(m.Subject, id, m.Data), other.Key().ID, s.Key().ID, 1))
		}, ErrBadSignature},
		{"version", func(m *nats.Msg) { m.Header.Set(Header, "v2"+strings.TrimPrefix(m.Header.Get(Header), "v1")) }, ErrMalformed},
		{"garbage", func(m *nats.Msg) { m.Header.Set(Header, "v1;kid=x;sig=!!") }, ErrMalformed},
		{"short signature", func(m *nats.Msg) { m.Header.Set(Header, "v1;kid="+s.Key().ID+";sig=AAAA") }, ErrMalformed},
	}
	for _, tc := range tamper {
		c := signed(t, s, subject, id, body)
		tc.mod(c)
		if err := VerifyMsg(c, keys); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, err, tc.want)
		}
	}
	if err := VerifyMsg(m, nil); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("no keys: %v", err)
	}
}

// After a rotation the old public key stays listed: history signed with it still verifies, new messages use the new key.
func TestChangeEventSignatureRotation(t *testing.T) {
	old, _ := GenerateSigner()
	cur, _ := GenerateSigner()
	keys := []Key{cur.Key(), old.Key()}
	if err := VerifyMsg(signed(t, old, "evt.pulse.state.changed.a", "state-1-1", "{}"), keys); err != nil {
		t.Fatalf("old key: %v", err)
	}
	if err := VerifyMsg(signed(t, cur, "evt.pulse.state.changed.a", "state-1-2", "{}"), keys); err != nil {
		t.Fatalf("new key: %v", err)
	}
	if err := VerifyMsg(signed(t, old, "evt.pulse.state.changed.a", "state-1-1", "{}"), []Key{cur.Key()}); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("retired key dropped: %v", err)
	}
}

func TestKeyEncoding(t *testing.T) {
	s, _ := GenerateSigner()
	k, err := ParseKey(s.Key().String())
	if err != nil || k.ID != s.Key().ID || !k.Public.Equal(s.Key().Public) {
		t.Fatalf("round trip: %+v %v", k, err)
	}
	if len(k.ID) != 16 {
		t.Fatalf("key ID %q", k.ID)
	}
	for _, bad := range []string{"", "AAAA", "!!"} {
		if _, err := ParseKey(bad); err == nil {
			t.Fatalf("%q parsed", bad)
		}
	}
	if !Covered("evt.pulse.state.changed.x") || !Covered("_sys.state.x") || !Covered("evt.pulse.state.other") || Covered("evt.pulse.other") {
		t.Fatal("Covered")
	}
}
