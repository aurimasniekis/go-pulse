package bootstrap

import (
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/statesig"
)

// A new install gets a state signing key; a key set written before it existed gains one at the next start (Upgrade)
// without any other key changing, and keeps it afterwards.
func TestStateSigningKeyUpgrade(t *testing.T) {
	o := testOpts(t)
	if _, err := Init(o); err != nil {
		t.Fatal(err)
	}
	ks, err := LoadKeySet(o.Layout.KeysFile(), o.MasterKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ks.StateSigner(); err != nil {
		t.Fatalf("new install: %v", err)
	}

	// An existing install from before the key.
	before := *ks
	before.StateSigning = ""
	if err := before.Save(o.Layout.KeysFile(), o.MasterKey); err != nil {
		t.Fatal(err)
	}
	up, changed, err := Upgrade(o.Layout.KeysFile(), o.MasterKey, time.Now())
	if err != nil || !changed {
		t.Fatalf("upgrade: changed %v, %v", changed, err)
	}
	if up.StateSigning == "" || up.StateSigning == ks.StateSigning {
		t.Fatal("no new state signing key")
	}
	if up.Operator != ks.Operator || up.AppAccount != ks.AppAccount || up.AppUserSeed != ks.AppUserSeed || up.CAKey != ks.CAKey ||
		up.ACMEAccountKey != ks.ACMEAccountKey || up.OperatorJWT != ks.OperatorJWT {
		t.Fatal("upgrade changed an existing key")
	}
	again, changed, err := Upgrade(o.Layout.KeysFile(), o.MasterKey, time.Now())
	if err != nil || changed || again.StateSigning != up.StateSigning {
		t.Fatalf("second upgrade: changed %v, %v", changed, err)
	}
	if r, err := Init(o); err != nil || len(r.Changed) != 0 {
		t.Fatalf("init after upgrade changed %v (%v)", r, err)
	}

	// Messages signed with the key verify with the published keys, retired ones included.
	signer, err := again.StateSigner()
	if err != nil {
		t.Fatal(err)
	}
	old, _ := statesig.GenerateSigner()
	again.StateSigningRetired = []string{old.Key().String()}
	keys, err := again.StateKeys()
	if err != nil || len(keys) != 2 || keys[0].ID != signer.Key().ID {
		t.Fatalf("keys %+v %v", keys, err)
	}
	for _, s := range []*statesig.Signer{signer, old} {
		m := nats.NewMsg("evt.pulse.state.changed.a")
		m.Header.Set(envelope.HeaderID, "state-1-1")
		s.SignMsg(m)
		if err := statesig.VerifyMsg(m, keys); err != nil {
			t.Fatal(err)
		}
	}
	again.StateSigning = "not base64"
	if _, err := again.StateSigner(); err == nil {
		t.Fatal("corrupt key accepted")
	}
}
