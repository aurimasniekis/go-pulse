package app

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/aurimasniekis/go-pulse/internal/alerts"
	"github.com/aurimasniekis/go-pulse/internal/outbound"
	"github.com/aurimasniekis/go-pulse/internal/states"
)

// stateActionSinks connects the state action dispatcher to the outbound webhooks and the alert engine (ADR-0054).
func stateActionSinks(out *outbound.Service, al *alerts.Engine, log *slog.Logger) states.ActionSinks {
	s := states.ActionSinks{Log: log}
	if out != nil {
		s.Webhook = func(ctx context.Context, hookID string, d states.ActionDelivery) (string, time.Duration) {
			return out.DeliverAction(ctx, hookID, outbound.ActionDelivery{EventID: d.EventID, Subject: d.Subject, Type: d.Type, Time: d.Time,
				Data: d.Data, Attempt: d.Attempt})
		}
	}
	if al != nil {
		s.Alert = func(ctx context.Context, tx *sql.Tx, a states.StateAlert) (func(), error) {
			return al.RecordStateAlert(ctx, tx, alerts.StateAlert{RuleID: states.AlertRulePrefix + a.ActionID, Name: a.ActionName, Key: a.State,
				Severity: a.Severity, State: a.Kind, Summary: a.Summary, At: a.At})
		}
	}
	return s
}
