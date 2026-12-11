package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-pulse/internal/outbound"
)

// registerReplays serves the replay jobs of outbound hooks (ADR-0053).
func registerReplays(api huma.API, d *Deps) {
	out := []string{"webhooks-out"}
	huma.Register(api, huma.Operation{OperationID: "start-replay", Method: http.MethodPost, Path: "/hooks/outbound/{id}/replays", Summary: "Replay stored events to a hook",
		Description: "Starts a job that re-sends stored EVENTS matching the filter to the hook, oldest first, through the normal delivery path " +
			"(signature, SSRF guard, delivery log) with Pulse-Replay headers. Capped (max_events), rate limited (rate), one job per hook. " +
			"Administrators only; audited.", Tags: out, DefaultStatus: http.StatusAccepted},
		func(ctx context.Context, i *struct {
			ID   string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			Body outbound.ReplayInput
		}) (*struct{ Body *outbound.ReplayJob }, error) {
			j, err := d.Outbound.StartReplay(ctx, i.ID, i.Body, d.actor(ctx))
			if err != nil {
				return nil, hookErr(d, "start-replay", err)
			}
			return &struct{ Body *outbound.ReplayJob }{j}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "list-replays", Method: http.MethodGet, Path: "/hooks/outbound/{id}/replays", Summary: "Replay jobs of a hook", Tags: out},
		func(ctx context.Context, i *struct {
			ID    string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			Limit int    `query:"limit" default:"20" minimum:"1" maximum:"100"`
		}) (*struct{ Body []*outbound.ReplayJob }, error) {
			if _, err := d.Outbound.Get(ctx, i.ID); err != nil {
				return nil, hookErr(d, "list-replays", err)
			}
			js, err := d.Outbound.ReplayJobs(ctx, i.ID, i.Limit)
			if err != nil {
				return nil, d.internalErr("list-replays", err)
			}
			return &struct{ Body []*outbound.ReplayJob }{js}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "get-replay", Method: http.MethodGet, Path: "/hooks/replays/{job}", Summary: "Replay job progress", Tags: out},
		func(ctx context.Context, i *struct {
			Job string `path:"job" pattern:"^[a-z0-9]{6,32}$"`
		}) (*struct{ Body *outbound.ReplayJob }, error) {
			j, err := d.Outbound.ReplayJob(ctx, i.Job)
			if err != nil {
				return nil, hookErr(d, "get-replay", err)
			}
			return &struct{ Body *outbound.ReplayJob }{j}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "cancel-replay", Method: http.MethodPost, Path: "/hooks/replays/{job}/cancel", Summary: "Cancel a running replay",
		Description: "Events already sent stay sent.", Tags: out},
		func(ctx context.Context, i *struct {
			Job string `path:"job" pattern:"^[a-z0-9]{6,32}$"`
		}) (*struct{ Body *outbound.ReplayJob }, error) {
			j, err := d.Outbound.CancelReplay(ctx, i.Job, d.actor(ctx))
			if err != nil {
				return nil, hookErr(d, "cancel-replay", err)
			}
			return &struct{ Body *outbound.ReplayJob }{j}, nil
		})
}
