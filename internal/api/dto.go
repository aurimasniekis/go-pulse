package api

import (
	"encoding/base64"
	"time"
	"unicode/utf8"

	"github.com/nats-io/nats.go"

	"github.com/aurimasniekis/go-pulse/internal/query"
	"github.com/aurimasniekis/go-pulse/pkg/pulse/envelope"
)

// EventDTO is one stored event as the API returns it.
type EventDTO struct {
	Stream       string              `json:"stream"`
	Seq          uint64              `json:"seq"`
	Subject      string              `json:"subject"`
	StreamTime   time.Time           `json:"stream_time" doc:"When NATS stored the event"`
	Size         int                 `json:"size"`
	Headers      map[string][]string `json:"headers"`
	Data         string              `json:"data"`
	Encoding     string              `json:"encoding" enum:"utf8,base64"`
	ID           string              `json:"id,omitempty"`
	Type         string              `json:"type,omitempty"`
	Source       string              `json:"source,omitempty"`
	ContentType  string              `json:"content_type,omitempty"`
	EventTime    *time.Time          `json:"event_time,omitempty" doc:"ce-time"`
	Untyped      bool                `json:"untyped"`
	SubjectValid bool                `json:"subject_valid" doc:"Subject follows evt.<domain>.<entity>.<action>[.<key>]"`
	Blob         *envelope.BlobRef   `json:"blob,omitempty"`
	Undecodable  bool                `json:"undecodable,omitempty" doc:"Placeholder for an event whose stored header block is malformed: only seq, subject, stream_time and size are known; headers and data are empty"`
	Reason       string              `json:"reason,omitempty" doc:"Why the event is a placeholder (only with undecodable)"`
	Verified     *bool               `json:"verified,omitempty" doc:"Only for state change subjects (evt.pulse.state.>): whether pulsed's signature verified. Do not rely on an unverified one."`
}

func toDTO(m query.Message) EventDTO {
	h := nats.Header(m.Headers)
	e := envelope.Decode(m.Subject, h, m.Data)
	d := EventDTO{
		Stream: m.Stream, Seq: m.Seq, Subject: m.Subject, StreamTime: m.Time, Size: m.Size, Headers: m.Headers,
		ID: e.ID, Type: e.Type, Source: e.Source, ContentType: e.ContentType, Untyped: e.Untyped(), Blob: e.Blob,
		SubjectValid: envelope.ValidateSubject(m.Subject) == nil, Undecodable: m.Undecodable, Reason: m.Reason,
	}
	if d.Headers == nil {
		d.Headers = map[string][]string{}
	}
	if !e.Time.IsZero() {
		t := e.Time
		d.EventTime = &t
	}
	if isText(m.Data) {
		d.Data, d.Encoding = string(m.Data), "utf8"
	} else {
		d.Data, d.Encoding = base64.StdEncoding.EncodeToString(m.Data), "base64"
	}
	return d
}

// isText reports whether data is UTF-8 without control characters other than tab, newline and carriage return.
func isText(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	for _, r := range string(data) {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0x7f {
			return false
		}
	}
	return true
}
