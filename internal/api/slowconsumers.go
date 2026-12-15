package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-pulse/internal/slowconsumers"
)

// SlowConsumers is the System page's slow consumer view: the server's counts and the recent disconnects.
type SlowConsumers struct {
	Total  int64       `json:"total" doc:"Slow consumers the server has counted since it started"`
	ByKind SlowByKind  `json:"by_kind" doc:"The same count by connection kind; only clients can be named"`
	Events []SlowEvent `json:"events" doc:"Connections the server closed as slow consumers, newest first, from its closed connection list (a bounded ring: old entries age out, and routes, gateways and leaf nodes are not in it)"`
}

// SlowEvent is one connection closed as a slow consumer.
type SlowEvent struct {
	Time       time.Time `json:"time" doc:"When the server closed the connection"`
	Kind       string    `json:"kind" doc:"Connection kind, e.g. client or leafnode"`
	Reason     string    `json:"reason" doc:"Why it was closed: Slow Consumer (Pending Bytes) or Slow Consumer (Write Deadline)"`
	ClientID   string    `json:"client_id,omitempty" doc:"The Pulse client the connection authenticated as; empty when it is not one"`
	ClientName string    `json:"client_name,omitempty"`
	Connection string    `json:"connection_name,omitempty" doc:"The name the connection gave itself"`
	CID        uint64    `json:"cid" doc:"NATS connection ID"`
	IP         string    `json:"ip,omitempty"`
	Pending    int       `json:"pending_bytes" doc:"Bytes the server had queued for the connection when it was closed"`
	Subs       uint32    `json:"subscription_count"`
	Subjects   []string  `json:"subjects,omitempty" doc:"Some of its subscription subjects (only for the newest events)"`
}

func registerSlowConsumers(api huma.API, d *Deps) {
	huma.Register(api, huma.Operation{OperationID: "list-slow-consumers", Method: http.MethodGet, Path: "/system/slow-consumers",
		Summary: "Recent slow consumer disconnects and who they were", Tags: []string{"system"}},
		func(ctx context.Context, in *struct {
			Limit int `query:"limit" minimum:"1" maximum:"200" default:"50"`
		}) (*struct{ Body SlowConsumers }, error) {
			out := SlowConsumers{Events: []SlowEvent{}}
			if d.Sys == nil {
				return &struct{ Body SlowConsumers }{out}, nil
			}
			v, err := d.Sys.Varz(ctx)
			if err != nil {
				return nil, d.internalErr("list-slow-consumers", err)
			}
			out.Total = v.SlowConsumers
			out.ByKind = SlowByKind{Clients: v.SlowConsumerStats.Clients, Routes: v.SlowConsumerStats.Routes, Gateways: v.SlowConsumerStats.Gateways, Leafs: v.SlowConsumerStats.Leafs}
			if d.Slow != nil && out.Total > 0 {
				// A few seconds old is fine for a page that refreshes.
				evs, err := d.Slow.Recent(ctx, time.Time{}, in.Limit, 5*time.Second)
				if err != nil {
					return nil, d.internalErr("list-slow-consumers", err)
				}
				for _, e := range evs {
					out.Events = append(out.Events, slowEvent(e))
				}
			}
			return &struct{ Body SlowConsumers }{out}, nil
		})
}

func slowEvent(e slowconsumers.Event) SlowEvent {
	return SlowEvent{Time: e.Time, Kind: e.Kind, Reason: e.Reason, ClientID: e.ClientID, ClientName: e.ClientName, Connection: e.ConnName,
		CID: e.CID, IP: e.IP, Pending: e.Pending, Subs: e.Subs, Subjects: e.Subjects}
}
