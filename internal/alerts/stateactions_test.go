package alerts

import (
	"context"
	"database/sql"
	"testing"

	"github.com/aurimasniekis/go-pulse/internal/notify"
)

// A state action's alert (ADR-0054) is written into the history inside the caller's transaction and notified after it.
func TestRecordStateAlert(t *testing.T) {
	r := newRig(t, Options{})
	ctx := context.Background()
	var send func()
	err := r.db.Write(ctx, func(tx *sql.Tx) error {
		var err error
		send, err = r.e.RecordStateAlert(ctx, tx, StateAlert{RuleID: "state_action:a1", Name: "door open long", Key: "home.door.front",
			Severity: notify.Critical, State: "firing", Summary: "home.door.front has held its value for 10m0s", At: r.clk.now()})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.sender.msgs) != 0 {
		t.Fatal("notified before the commit")
	}
	send()
	msgs := r.sender.wait(t, 1)
	if m := msgs[0]; m.Title != "door open long" || m.Key != "home.door.front" || m.State != "firing" || m.Severity != notify.Critical {
		t.Fatalf("%+v", m)
	}
	hs, err := r.e.History(ctx, HistoryQuery{RuleID: "state_action:a1"})
	if err != nil || len(hs) != 1 || hs[0].State != "firing" || hs[0].Key != "home.door.front" || hs[0].RuleName != "door open long" {
		t.Fatalf("history: %+v %v", hs, err)
	}
	// A rolled-back transaction leaves no history.
	_ = r.db.Write(ctx, func(tx *sql.Tx) error {
		if _, err := r.e.RecordStateAlert(ctx, tx, StateAlert{RuleID: "state_action:a1", Name: "x", Key: "k", Severity: notify.Info, State: "resolved", At: r.clk.now()}); err != nil {
			return err
		}
		return sql.ErrTxDone
	})
	if hs, _ := r.e.History(ctx, HistoryQuery{RuleID: "state_action:a1"}); len(hs) != 1 {
		t.Fatalf("rolled back history kept: %+v", hs)
	}
}
