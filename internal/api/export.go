package api

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/aurimasniekis/go-pulse/internal/audit"
)

// Export limits (ADR-0052). An export is never unbounded: it stops at whichever comes first, and says so.
const (
	ExportDefaultEvents = 10_000
	ExportMaxEvents     = 50_000
	// ExportMaxConcurrent is how many exports run at once; more answer 429.
	ExportMaxConcurrent = 2
)

// The caps and the page size are variables only so tests can lower them.
var (
	// ExportMaxScanned bounds the stored messages one export reads while looking for matches.
	ExportMaxScanned = 1_000_000
	// ExportMaxBytes bounds the response body.
	ExportMaxBytes int64 = 64 << 20
	// ExportMaxTime bounds how long one export streams.
	ExportMaxTime = 60 * time.Second
	// exportWriteTimeout is how long one write to the client may block: a client that stops reading is dropped, which frees its slot.
	exportWriteTimeout = 15 * time.Second
	exportPage         = 100
)

var exportSlots = make(chan struct{}, ExportMaxConcurrent)

// ExportInput is the Explorer's filter set plus the format and the event cap.
type ExportInput struct {
	Stream    string    `query:"stream" default:"EVENTS" pattern:"^[A-Za-z0-9_-]{1,64}$"`
	Subject   []string  `query:"subject,explode" doc:"Subject filter; repeat for several (wildcards allowed)"`
	Dir       string    `query:"dir" enum:"forward,backward" default:"backward" doc:"backward = newest first"`
	StartSeq  uint64    `query:"start_seq" doc:"forward: first sequence; backward: the newest sequence to read, inclusive"`
	StartTime time.Time `query:"start_time" doc:"Stream time (RFC 3339), inclusive"`
	EndTime   time.Time `query:"end_time" doc:"Stream time (RFC 3339), inclusive: nothing newer is read"`
	ToSeq     uint64    `query:"to_seq" doc:"Last sequence to read, inclusive, in either direction"`
	Type      string    `query:"type" doc:"Exact ce-type, or (untyped)"`
	Header    []string  `query:"header,explode" doc:"key=value, repeatable"`
	Contains  string    `query:"contains" maxLength:"256"`
	JSONPath  string    `query:"json_path" maxLength:"256"`
	JSONValue string    `query:"json_value" maxLength:"256"`
	Format    string    `query:"format" enum:"ndjson,csv" default:"ndjson"`
	Max       int       `query:"max" default:"10000" minimum:"1" maximum:"50000" doc:"Cap on exported events"`
}

// exportCSVHeader is the CSV column order; the payload is the last column, UTF-8 text or base64 per the encoding column.
var exportCSVHeader = []string{"seq", "stream_time", "subject", "type", "id", "source", "content_type", "size", "encoding", "data"}

// csvCell neutralizes spreadsheet formulas: a cell that starts with = + - @ or a control character is prefixed with a quote.
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func csvRow(e EventDTO) []string {
	return []string{strconv.FormatUint(e.Seq, 10), e.StreamTime.UTC().Format(time.RFC3339Nano), csvCell(e.Subject), csvCell(e.Type), csvCell(e.ID),
		csvCell(e.Source), csvCell(e.ContentType), strconv.Itoa(e.Size), e.Encoding, csvCell(e.Data)}
}

type countWriter struct {
	w *bufio.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// deadlineWriter bounds every write to the client: a reader that stalls ends the export instead of holding its slot. The deadline is
// extended per write but never past the export's overall time cap plus one write timeout.
type deadlineWriter struct {
	w       io.Writer
	rc      *http.ResponseController
	started time.Time
}

func (d *deadlineWriter) Write(p []byte) (int, error) {
	if d.rc != nil {
		_ = d.rc.SetWriteDeadline(minTime(time.Now().Add(exportWriteTimeout), d.started.Add(ExportMaxTime+exportWriteTimeout)))
	}
	return d.w.Write(p)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func registerExport(api huma.API, d *Deps) {
	huma.Register(api, huma.Operation{OperationID: "export-events", Method: http.MethodGet, Path: "/events/export", Summary: "Export events as NDJSON or CSV",
		Description: "Streams the events the Explorer filters select, oldest or newest first as asked, within the Explorer's scan budgets. Never unbounded: it stops " +
			"at max events (at most 50000), 1000000 scanned messages, 64 MiB or 60 s, and a stopped export ends with a marker, a final " +
			"`{\"_pulse_export\":{\"truncated\":true,...}}` line (NDJSON) or `# truncated: ...` line (CSV), naming the reason and the last sequence exported, " +
			"so a complete export has none. CSV cells that could run as spreadsheet formulas are prefixed with a quote. Audited (events.export).",
		Tags: []string{"events"}, Responses: map[string]*huma.Response{"200": {Description: "The events", Content: map[string]*huma.MediaType{
			"application/x-ndjson": {}, "text/csv": {}}}}},
		func(ctx context.Context, in *ExportInput) (*huma.StreamResponse, error) {
			select {
			case exportSlots <- struct{}{}:
			default:
				return nil, huma.Error429TooManyRequests("too many exports running; try again shortly")
			}
			released := false
			release := func() {
				if !released {
					released = true
					<-exportSlots
				}
			}
			ei := EventsInput{Stream: in.Stream, Subject: in.Subject, Dir: in.Dir, StartSeq: in.StartSeq, StartTime: in.StartTime, EndTime: in.EndTime,
				ToSeq: in.ToSeq, Type: in.Type, Header: in.Header, Contains: in.Contains, JSONPath: in.JSONPath, JSONValue: in.JSONValue, Limit: exportPage}
			req, err := ei.toRequest()
			if err != nil {
				release()
				return nil, err
			}
			if err := req.ValidateFilters(); err != nil {
				release()
				return nil, huma.Error422UnprocessableEntity(err.Error())
			}
			// The first page runs before the response starts, so a bad request or a busy engine answers with a status, not a broken body.
			req.Limit = min(exportPage, in.Max)
			first, err := d.Query.Run(ctx, req)
			if err != nil {
				release()
				return nil, mapQueryErr(d, "export-events", err)
			}
			actor := d.actor(ctx)
			started := time.Now()
			return &huma.StreamResponse{Body: func(hc huma.Context) {
				defer release()
				exported, scanned, lastSeq, reason := 0, 0, uint64(0), ""
				dw := &deadlineWriter{w: hc.BodyWriter(), started: started}
				if rw, ok := hc.BodyWriter().(http.ResponseWriter); ok {
					dw.rc = http.NewResponseController(rw)
				}
				cw := &countWriter{w: bufio.NewWriterSize(dw, 32<<10)}
				flush := func() error {
					err := cw.w.Flush()
					if f, ok := hc.BodyWriter().(http.Flusher); ok && err == nil {
						f.Flush()
					}
					return err
				}
				defer func() {
					details := map[string]any{"format": in.Format, "exported": exported, "scanned": scanned, "bytes": cw.n, "truncated": reason != "",
						"reason": reason, "max": in.Max, "dir": req.Dir, "filter": exportFilter(&ei)}
					_ = audit.Write(context.WithoutCancel(ctx), d.DB, actor, "events.export", in.Stream, audit.OK, details)
				}()
				ext, ctype := "ndjson", "application/x-ndjson; charset=utf-8"
				if in.Format == "csv" {
					ext, ctype = "csv", "text/csv; charset=utf-8"
				}
				hc.SetHeader("Content-Type", ctype)
				hc.SetHeader("Content-Disposition", fmt.Sprintf("attachment; filename=\"pulse-%s-%s.%s\"", in.Stream, started.UTC().Format("20060102T150405Z"), ext))
				hc.SetHeader("X-Content-Type-Options", "nosniff")
				hc.SetStatus(http.StatusOK)
				var cwr *csv.Writer
				if in.Format == "csv" {
					cwr = csv.NewWriter(cw)
					_ = cwr.Write(exportCSVHeader)
				}
				enc := json.NewEncoder(cw)
				page := first
			pages:
				for {
					scanned += page.Scanned
					for i, m := range page.Messages {
						dto := d.eventDTO(m)
						if cwr != nil {
							_ = cwr.Write(csvRow(dto))
						} else {
							_ = enc.Encode(dto)
						}
						exported++
						lastSeq = m.Seq
						if cwr != nil {
							cwr.Flush() // so the byte count below sees the row
						}
						// The byte cap is checked per event, not per page: a page of large events must not run far past it.
						if cw.n >= ExportMaxBytes && (i < len(page.Messages)-1 || page.Next != "") {
							reason = "bytes"
							break pages
						}
					}
					if cwr != nil {
						cwr.Flush()
					}
					if err := flush(); err != nil {
						reason = "write" // the client stopped reading or went away
						return
					}
					switch {
					case ctx.Err() != nil:
						return // the client went away
					case page.Next == "":
						return // everything the filters select was read
					case exported >= in.Max:
						reason = "events"
					case scanned >= ExportMaxScanned:
						reason = "scanned"
					case cw.n >= ExportMaxBytes:
						reason = "bytes"
					case time.Since(started) >= ExportMaxTime:
						reason = "time"
					}
					if reason != "" {
						break pages
					}
					req.Cursor = page.Next
					req.Limit = min(exportPage, in.Max-exported)
					var err error
					if page, err = d.Query.Run(ctx, req); err != nil {
						reason = "error"
						break pages
					}
				}
				meta := map[string]any{"truncated": true, "reason": reason, "exported": exported, "last_seq": lastSeq, "max": in.Max}
				if cwr != nil {
					cwr.Flush()
					_, _ = fmt.Fprintf(cw, "# truncated: reason=%s exported=%d last_seq=%d max=%d\n", reason, exported, lastSeq, in.Max)
				} else {
					_ = enc.Encode(map[string]any{"_pulse_export": meta})
				}
				_ = flush()
			}}, nil
		})
}

// exportFilter is what the audit log keeps of the filters: which were set, never payload text.
func exportFilter(in *EventsInput) map[string]any {
	m := map[string]any{"stream": in.Stream}
	if len(in.Subject) > 0 {
		m["subjects"] = in.Subject
	}
	if in.Type != "" {
		m["type"] = in.Type
	}
	if !in.StartTime.IsZero() {
		m["start_time"] = in.StartTime.UTC().Format(time.RFC3339)
	}
	if !in.EndTime.IsZero() {
		m["end_time"] = in.EndTime.UTC().Format(time.RFC3339)
	}
	if in.StartSeq != 0 {
		m["start_seq"] = in.StartSeq
	}
	if in.ToSeq != 0 {
		m["to_seq"] = in.ToSeq
	}
	m["headers"], m["payload_filter"] = len(in.Header), in.Contains != "" || in.JSONPath != ""
	return m
}
