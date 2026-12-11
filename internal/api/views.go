package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/oklog/ulid/v2"

	"github.com/aurimasniekis/go-pulse/internal/store"
)

// MaxExplorerViews is how many saved views one user keeps.
const MaxExplorerViews = 50

// ViewQuery is the Explorer filter set a view keeps: the parameters of GET /events without paging.
type ViewQuery struct {
	Stream    string   `json:"stream,omitempty" pattern:"^[A-Za-z0-9_-]{1,64}$"`
	Subject   []string `json:"subject,omitempty" maxItems:"20" doc:"Subject filters (wildcards allowed)"`
	Dir       string   `json:"dir,omitempty" enum:"forward,backward"`
	StartSeq  uint64   `json:"start_seq,omitempty"`
	ToSeq     uint64   `json:"to_seq,omitempty"`
	StartTime string   `json:"start_time,omitempty" format:"date-time" doc:"Stream time (RFC 3339), inclusive"`
	EndTime   string   `json:"end_time,omitempty" format:"date-time" doc:"Stream time (RFC 3339), inclusive"`
	Type      string   `json:"type,omitempty" maxLength:"256"`
	Header    []string `json:"header,omitempty" maxItems:"20" doc:"key=value filters"`
	Contains  string   `json:"contains,omitempty" maxLength:"256"`
	JSONPath  string   `json:"json_path,omitempty" maxLength:"256"`
	JSONValue string   `json:"json_value,omitempty" maxLength:"256"`
}

// eventsInput converts the view into the parameters GET /events takes.
func (v ViewQuery) eventsInput() (*EventsInput, error) {
	in := &EventsInput{Stream: v.Stream, Subject: v.Subject, Dir: v.Dir, StartSeq: v.StartSeq, ToSeq: v.ToSeq, Type: v.Type, Header: v.Header,
		Contains: v.Contains, JSONPath: v.JSONPath, JSONValue: v.JSONValue, Limit: 50}
	if in.Stream == "" {
		in.Stream = "EVENTS"
	}
	if in.Dir == "" {
		in.Dir = "backward"
	}
	var err error
	if v.StartTime != "" {
		if in.StartTime, err = time.Parse(time.RFC3339, v.StartTime); err != nil {
			return nil, huma.Error422UnprocessableEntity("start_time is not an RFC 3339 time")
		}
	}
	if v.EndTime != "" {
		if in.EndTime, err = time.Parse(time.RFC3339, v.EndTime); err != nil {
			return nil, huma.Error422UnprocessableEntity("end_time is not an RFC 3339 time")
		}
	}
	return in, nil
}

// validate holds a view's filters to the rules GET /events applies, so a saved view always opens.
func (v ViewQuery) validate() error {
	in, err := v.eventsInput()
	if err != nil {
		return err
	}
	r, err := in.toRequest()
	if err != nil {
		return huma.Error422UnprocessableEntity(err.Error())
	}
	if err := r.Validate(); err != nil {
		return huma.Error422UnprocessableEntity(err.Error())
	}
	if err := r.ValidateFilters(); err != nil {
		return huma.Error422UnprocessableEntity(err.Error())
	}
	return nil
}

// ExplorerView is a saved Explorer view of one user.
type ExplorerView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Query     ViewQuery `json:"query"`
	Preset    string    `json:"preset,omitempty" doc:"A relative range such as 24h: opening the view recomputes the start instead of reusing the saved instant"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ExplorerViewInput creates a view, or (on update) changes the given parts of one.
type ExplorerViewInput struct {
	Name   string     `json:"name,omitempty" minLength:"0" maxLength:"60"`
	Query  *ViewQuery `json:"query,omitempty"`
	Preset *string    `json:"preset,omitempty" maxLength:"16" pattern:"^[a-z0-9]*$"`
}

func viewErr(d *Deps, op string, err error) error {
	switch {
	case errors.Is(err, errViewNotFound):
		return huma.Error404NotFound("view not found")
	case errors.Is(err, errViewExists):
		return huma.Error409Conflict("you already have a view with this name")
	case errors.Is(err, errViewLimit):
		return huma.Error422UnprocessableEntity("too many saved views; delete one first")
	default:
		return d.internalErr(op, err)
	}
}

var (
	errViewNotFound = errors.New("view not found")
	errViewExists   = errors.New("view exists")
	errViewLimit    = errors.New("view limit")
)

func (d *Deps) viewOwner(ctx context.Context) (string, error) {
	p := principalFrom(ctx)
	if p == nil || p.User == nil {
		return "", huma.Error401Unauthorized("sign in to use saved views")
	}
	return p.User.ID, nil
}

const viewCols = "id, name, query, preset, created_at, updated_at"

func scanView(r interface{ Scan(...any) error }) (*ExplorerView, error) {
	var v ExplorerView
	var q string
	var c, u int64
	if err := r.Scan(&v.ID, &v.Name, &q, &v.Preset, &c, &u); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(q), &v.Query)
	v.CreatedAt, v.UpdatedAt = store.FromMs(c), store.FromMs(u)
	return &v, nil
}

func (d *Deps) getView(ctx context.Context, user, id string) (*ExplorerView, error) {
	v, err := scanView(d.DB.R().QueryRowContext(ctx, "SELECT "+viewCols+" FROM explorer_views WHERE id = ? AND user_id = ?", id, user))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errViewNotFound
	}
	return v, err
}

func registerViews(api huma.API, d *Deps) {
	tags := []string{"events"}
	type idIn struct {
		ID string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
	}
	huma.Register(api, huma.Operation{OperationID: "list-explorer-views", Method: http.MethodGet, Path: "/explorer/views", Summary: "List your saved Explorer views", Tags: tags},
		func(ctx context.Context, _ *struct{}) (*struct{ Body []*ExplorerView }, error) {
			user, err := d.viewOwner(ctx)
			if err != nil {
				return nil, err
			}
			rows, err := d.DB.R().QueryContext(ctx, "SELECT "+viewCols+" FROM explorer_views WHERE user_id = ? ORDER BY name COLLATE NOCASE", user)
			if err != nil {
				return nil, d.internalErr("list-views", err)
			}
			defer rows.Close()
			out := []*ExplorerView{}
			for rows.Next() {
				v, err := scanView(rows)
				if err != nil {
					return nil, d.internalErr("list-views", err)
				}
				out = append(out, v)
			}
			if err := rows.Err(); err != nil {
				return nil, d.internalErr("list-views", err)
			}
			return &struct{ Body []*ExplorerView }{out}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "create-explorer-view", Method: http.MethodPost, Path: "/explorer/views", Summary: "Save the current Explorer filters under a name",
		Description: "Views belong to the signed-in user; names are unique per user (case-insensitive); at most 50 per user.", Tags: tags, DefaultStatus: http.StatusCreated},
		func(ctx context.Context, i *struct{ Body ExplorerViewInput }) (*struct{ Body *ExplorerView }, error) {
			user, err := d.viewOwner(ctx)
			if err != nil {
				return nil, err
			}
			b := i.Body
			name := strings.TrimSpace(b.Name)
			if name == "" {
				return nil, huma.Error422UnprocessableEntity("a view needs a name")
			}
			q := ViewQuery{}
			if b.Query != nil {
				q = *b.Query
			}
			if err := q.validate(); err != nil {
				return nil, err
			}
			qb, _ := json.Marshal(q)
			preset := ""
			if b.Preset != nil {
				preset = *b.Preset
			}
			id := strings.ToLower(ulid.MustNew(ulid.Now(), rand.Reader).String())
			now := store.Ms(store.Now())
			err = d.DB.Write(ctx, func(tx *sql.Tx) error {
				var n int
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM explorer_views WHERE user_id = ?", user).Scan(&n); err != nil {
					return err
				}
				if n >= MaxExplorerViews {
					return errViewLimit
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO explorer_views(id, user_id, name, query, preset, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
					id, user, name, string(qb), preset, now, now); err != nil {
					if strings.Contains(err.Error(), "UNIQUE") {
						return errViewExists
					}
					return err
				}
				return nil
			})
			if err != nil {
				return nil, viewErr(d, "create-view", err)
			}
			v, err := d.getView(ctx, user, id)
			if err != nil {
				return nil, viewErr(d, "create-view", err)
			}
			return &struct{ Body *ExplorerView }{v}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "update-explorer-view", Method: http.MethodPut, Path: "/explorer/views/{id}", Summary: "Rename a view or replace its filters",
		Description: "Fields left out keep their value.", Tags: tags},
		func(ctx context.Context, i *struct {
			ID   string `path:"id" pattern:"^[a-z0-9]{6,32}$"`
			Body ExplorerViewInput
		}) (*struct{ Body *ExplorerView }, error) {
			user, err := d.viewOwner(ctx)
			if err != nil {
				return nil, err
			}
			cur, err := d.getView(ctx, user, i.ID)
			if err != nil {
				return nil, viewErr(d, "update-view", err)
			}
			b := i.Body
			if name := strings.TrimSpace(b.Name); name != "" {
				cur.Name = name
			}
			if b.Query != nil {
				if err := b.Query.validate(); err != nil {
					return nil, err
				}
				cur.Query = *b.Query
			}
			if b.Preset != nil {
				cur.Preset = *b.Preset
			}
			qb, _ := json.Marshal(cur.Query)
			err = d.DB.Write(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, "UPDATE explorer_views SET name = ?, query = ?, preset = ?, updated_at = ? WHERE id = ? AND user_id = ?",
					cur.Name, string(qb), cur.Preset, store.Ms(store.Now()), i.ID, user)
				if err != nil && strings.Contains(err.Error(), "UNIQUE") {
					return errViewExists
				}
				return err
			})
			if err != nil {
				return nil, viewErr(d, "update-view", err)
			}
			v, err := d.getView(ctx, user, i.ID)
			if err != nil {
				return nil, viewErr(d, "update-view", err)
			}
			return &struct{ Body *ExplorerView }{v}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "delete-explorer-view", Method: http.MethodDelete, Path: "/explorer/views/{id}", Summary: "Delete a saved view",
		Tags: tags, DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, i *idIn) (*struct{}, error) {
			user, err := d.viewOwner(ctx)
			if err != nil {
				return nil, err
			}
			err = d.DB.Write(ctx, func(tx *sql.Tx) error {
				res, err := tx.ExecContext(ctx, "DELETE FROM explorer_views WHERE id = ? AND user_id = ?", i.ID, user)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n == 0 {
					return errViewNotFound
				}
				return nil
			})
			if err != nil {
				return nil, viewErr(d, "delete-view", err)
			}
			return &struct{}{}, nil
		})
}
