package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-pulse/internal/audit"
	"github.com/aurimasniekis/go-pulse/internal/backup"
	"github.com/aurimasniekis/go-pulse/internal/rollup"
	"github.com/aurimasniekis/go-pulse/internal/streams"
)

// DeleteEventsInput selects events of EVENTS to delete (ADR-0056).
type DeleteEventsInput struct {
	Filter string     `json:"filter" minLength:"5" maxLength:"256" doc:"Subject filter within evt.>, with NATS wildcards: * for one token, > for the rest (last)"`
	Before *time.Time `json:"before,omitempty" doc:"Delete only events stored before this time"`
	Keep   uint64     `json:"keep,omitempty" maximum:"1000000000" doc:"Keep the newest N events of each subject and delete the older ones"`
	// AllEvents guards against deleting the whole history by accident.
	AllEvents bool `json:"all_events,omitempty" doc:"Must be true when the filter has only wildcards after evt (such as evt.>), which matches every event"`
}

func (in *DeleteEventsInput) spec() (rollup.PurgeSpec, error) {
	f := in.Filter
	toks := strings.Split(f, ".")
	if !validSubjectFilter(f) || len(toks) < 2 || toks[0] != "evt" {
		return rollup.PurgeSpec{}, huma.Error422UnprocessableEntity("filter must be a subject filter within evt.>, such as evt.home.>")
	}
	if in.Before != nil && in.Keep > 0 {
		return rollup.PurgeSpec{}, huma.Error422UnprocessableEntity("give before or keep, not both")
	}
	if in.Before != nil && in.Before.IsZero() {
		return rollup.PurgeSpec{}, huma.Error422UnprocessableEntity("before must be a real time, not the zero time")
	}
	s := rollup.PurgeSpec{Filter: f, Keep: in.Keep}
	if in.Before != nil {
		s.Before = *in.Before
	}
	return s, nil
}

// matchesEverything reports a filter with only wildcards after evt.
func matchesEverything(f string) bool {
	for _, t := range strings.Split(f, ".")[1:] {
		if t != "*" && t != ">" {
			return false
		}
	}
	return true
}

func registerEventsDelete(api huma.API, d *Deps) {
	tags := []string{"events"}
	need := func() error {
		if d.Rollup == nil {
			return huma.Error503ServiceUnavailable("event deletion needs the rollup engine")
		}
		return nil
	}
	huma.Register(api, huma.Operation{OperationID: "preview-event-deletion", Method: http.MethodPost, Path: "/events/delete/preview",
		Summary: "Preview deleting events by subject filter", Tags: tags,
		Description: "Counts what POST /events/delete would delete, from the stream's per-subject counts; nothing is changed. " +
			"With before, only the total is counted and subjects list their stored events."},
		func(ctx context.Context, in *struct{ Body DeleteEventsInput }) (*struct{ Body rollup.PurgePreview }, error) {
			if err := need(); err != nil {
				return nil, err
			}
			spec, err := in.Body.spec()
			if err != nil {
				return nil, err
			}
			p, err := d.Rollup.Preview(ctx, streams.Events, spec)
			if err != nil {
				return nil, mapQueryErr(d, "preview-event-deletion", err)
			}
			return &struct{ Body rollup.PurgePreview }{*p}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "delete-events", Method: http.MethodPost, Path: "/events/delete",
		Summary: "Delete events by subject filter", Tags: tags,
		Description: "Deletes the events of EVENTS that match filter (all of them, those stored before before, or all but the newest keep " +
			"of each subject) and corrects the throughput counts and the subject index. confirm must repeat the filter. " +
			"Runs to the end even if the client disconnects; one deletion at a time, never beside a backup or restore (409)."},
		func(ctx context.Context, in *struct {
			Confirm string `query:"confirm" required:"true" doc:"Must repeat the filter"`
			Body    DeleteEventsInput
		}) (*struct{ Body rollup.PurgeResult }, error) {
			if err := need(); err != nil {
				return nil, err
			}
			spec, err := in.Body.spec()
			if err != nil {
				return nil, err
			}
			if in.Confirm != in.Body.Filter {
				return nil, huma.Error422UnprocessableEntity("deleting events is final: repeat the filter in ?confirm=")
			}
			if matchesEverything(spec.Filter) && !in.Body.AllEvents {
				return nil, huma.Error422UnprocessableEntity(spec.Filter + " matches every event: set all_events to delete them")
			}
			if d.Backups != nil {
				release, err := d.Backups.Hold("event deletion")
				if errors.Is(err, backup.ErrBusy) {
					return nil, huma.Error409Conflict("a backup, prune or restore is running; try again when it ends")
				}
				if err != nil {
					return nil, d.internalErr("delete-events", err)
				}
				defer release()
			}
			bg := context.WithoutCancel(ctx)
			details := map[string]any{"filter": spec.Filter, "all_events": in.Body.AllEvents}
			if in.Body.Before != nil {
				details["before"] = in.Body.Before.UTC().Format(time.RFC3339Nano)
			}
			if spec.Keep > 0 {
				details["keep"] = spec.Keep
			}
			// Recorded before the first batch goes, so a crash mid-deletion still leaves who asked for what.
			if pv, perr := d.Rollup.Preview(bg, streams.Events, spec); perr == nil {
				details["preview_events"] = pv.Events
			}
			if err := audit.Write(bg, d.DB, d.actor(ctx), "events.delete.start", spec.Filter, audit.OK, details); err != nil {
				return nil, d.internalErr("delete-events", err)
			}
			res, err := d.Rollup.Purge(bg, streams.Events, spec)
			details["deleted"], details["subjects_removed"], details["batches"] = res.Deleted, res.SubjectsRemoved, res.Batches
			details["complete"] = err == nil
			if err != nil {
				details["error"] = err.Error()
			}
			_ = audit.Write(bg, d.DB, d.actor(ctx), "events.delete", spec.Filter, auditResult(err), details)
			switch {
			case errors.Is(err, rollup.ErrPurgeBusy):
				return nil, huma.Error409Conflict(err.Error())
			case errors.Is(err, rollup.ErrPurgeIncomplete):
				return nil, huma.Error504GatewayTimeout(fmt.Sprintf("%s (%d events deleted so far)", err, res.Deleted))
			case err != nil:
				return nil, d.internalErr("delete-events", err)
			}
			return &struct{ Body rollup.PurgeResult }{res}, nil
		})
}
