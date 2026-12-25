package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"

	"github.com/langsjo/gh-gate/internal/api"
)

const schema = `
CREATE TABLE IF NOT EXISTS requests (
	id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL,
	state TEXT NOT NULL,
	requester_id TEXT NOT NULL,
	requester_label TEXT NOT NULL,
	caller_ip TEXT NOT NULL,
	thread TEXT NOT NULL,
	project TEXT NOT NULL,
	why TEXT NOT NULL,
	model TEXT NOT NULL,
	repo TEXT NOT NULL,
	repo_id INTEGER NOT NULL DEFAULT 0,
	payload TEXT NOT NULL,
	pinned TEXT NOT NULL DEFAULT '{}',
	content_hash TEXT NOT NULL DEFAULT '',
	revises INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	finished_at INTEGER NOT NULL DEFAULT 0,
	decided_by TEXT NOT NULL DEFAULT '',
	grant_id INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',
	result TEXT NOT NULL DEFAULT '{}',
	cleaned INTEGER NOT NULL DEFAULT 0,
	edits TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS requests_state ON requests(state);
CREATE TABLE IF NOT EXISTS attachments (
	request_id INTEGER NOT NULL,
	idx INTEGER NOT NULL,
	name TEXT NOT NULL,
	content_type TEXT NOT NULL,
	alt TEXT NOT NULL,
	size INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	PRIMARY KEY (request_id, idx)
);
CREATE TABLE IF NOT EXISTS grants (
	id INTEGER PRIMARY KEY,
	kind TEXT NOT NULL,
	actions TEXT NOT NULL DEFAULT '',
	requester_id TEXT NOT NULL,
	requester_label TEXT NOT NULL,
	repo TEXT NOT NULL,
	repo_id INTEGER NOT NULL,
	ref TEXT NOT NULL,
	number INTEGER NOT NULL,
	allow_force INTEGER NOT NULL,
	allow_delete INTEGER NOT NULL,
	allow_workflows INTEGER NOT NULL,
	allow_tags INTEGER NOT NULL DEFAULT 0,
	allow_base_state INTEGER NOT NULL DEFAULT 0,
	thread TEXT NOT NULL,
	project TEXT NOT NULL,
	model TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	revoked_at INTEGER NOT NULL DEFAULT 0,
	source TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY,
	at INTEGER NOT NULL,
	request_id INTEGER NOT NULL DEFAULT 0,
	grant_id INTEGER NOT NULL DEFAULT 0,
	event TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_request ON events(request_id);
CREATE TABLE IF NOT EXISTS api_keys (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	token_hash TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL,
	last_used_at INTEGER NOT NULL DEFAULT 0,
	revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	csrf TEXT NOT NULL,
	expires_at INTEGER NOT NULL
);
`

func openDB(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// One connection serializes all transactions, which keeps the conditional
	// state transitions free of SQLITE_BUSY races.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := addColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return db, nil
}

// addColumns adds columns that the schema defines but a database created from
// an earlier schema lacks; CREATE TABLE IF NOT EXISTS leaves such tables as
// they are.
func addColumns(db *sql.DB) error {
	for _, c := range []struct{ table, name, def string }{
		{"requests", "edits", "TEXT NOT NULL DEFAULT '[]'"},
		{"grants", "actions", "TEXT NOT NULL DEFAULT ''"},
		{"grants", "allow_tags", "INTEGER NOT NULL DEFAULT 0"},
		{"grants", "allow_base_state", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, c.table, c.name, c.def)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Pinned holds server-derived facts fixed when a request becomes reviewable.
// They are part of the content hash the approval is bound to.
type Pinned struct {
	// push
	Old       string   `json:"old,omitempty"` // expected destination tip; empty for a new ref
	New       string   `json:"new,omitempty"` // raw object id; empty for a deletion
	Peeled    string   `json:"peeled,omitempty"`
	Base      string   `json:"base,omitempty"` // base for the net diff
	Tag       bool     `json:"tag,omitempty"`
	Force     bool     `json:"force,omitempty"` // non-fast-forward transition
	Delete    bool     `json:"delete,omitempty"`
	Workflows bool     `json:"workflows,omitempty"`
	Commits   []string `json:"commits,omitempty"`   // incoming, newest first
	Displaced []string `json:"displaced,omitempty"` // commits leaving the ref, newest first

	// PRs and issues
	IsPR         bool   `json:"is_pr,omitempty"`
	CurrentTitle string `json:"current_title,omitempty"`
	CurrentBody  string `json:"current_body,omitempty"`
	HeadSHA      string `json:"head_sha,omitempty"`
	BaseRef      string `json:"base_ref,omitempty"`
	BaseSHA      string `json:"base_sha,omitempty"`
	NodeID       string `json:"node_id,omitempty"`
}

// Result is what execution recorded.
type Result struct {
	URL   string `json:"url,omitempty"`
	SHA   string `json:"sha,omitempty"`
	Error string `json:"error,omitempty"`
	Note  string `json:"note,omitempty"`
	// grant requests
	Grant   *api.GrantTerms `json:"grant,omitempty"`
	Changed []string        `json:"changed,omitempty"`
	// denied pushes: the requested file changes
	Patch string `json:"patch,omitempty"`
}

type attachment struct {
	Idx         int
	Name        string
	ContentType string
	Alt         string
	Size        int64
	SHA256      string
}

type request struct {
	ID             int64
	Kind           string
	State          string
	RequesterID    string
	RequesterLabel string
	CallerIP       string
	Fields         api.Fields
	Repo           string
	RepoID         int64
	Payload        api.Payload
	Pinned         Pinned
	ContentHash    string
	Revises        int64
	CreatedAt      time.Time
	ExpiresAt      time.Time
	FinishedAt     time.Time
	DecidedBy      string
	GrantID        int64
	Reason         string
	Result         Result
	Attachments    []attachment
	// Edits are the owner's changes to agent-written text: applied on
	// approval, or asked for in a revision on denial. Payload keeps what the
	// agent submitted.
	Edits []api.Edit
}

// pushes reports whether executing r pushes an uploaded object: a push, or
// a PR creation that pushes its head branch first.
func (r *request) pushes() bool {
	return r.Kind == api.KindPush && !r.Payload.Delete || r.Kind == api.KindPRCreate && r.Payload.Ref != ""
}

// approvedPayload returns the payload with the owner's edits applied.
func (r *request) approvedPayload() api.Payload {
	p := r.Payload
	for _, e := range r.Edits {
		v := e.Edited
		switch e.Field {
		case api.FieldTitle:
			p.Title = &v
		case api.FieldBody:
			p.Body = &v
		case api.FieldCommitTitle:
			p.CommitTitle = v
		case api.FieldCommitMessage:
			p.CommitMessage = v
		case api.FieldDraft:
			draft := v == "true"
			p.Draft = &draft
		}
	}
	return p
}

const requestCols = `id, kind, state, requester_id, requester_label, caller_ip, thread, project, why, model,
	repo, repo_id, payload, pinned, content_hash, revises, created_at, expires_at, finished_at, decided_by,
	grant_id, reason, result, edits`

type scanner interface{ Scan(...any) error }

func scanRequest(s scanner) (*request, error) {
	var r request
	var payload, pinned, result, edits string
	var created, expires, finished int64
	err := s.Scan(&r.ID, &r.Kind, &r.State, &r.RequesterID, &r.RequesterLabel, &r.CallerIP,
		&r.Fields.Thread, &r.Fields.Project, &r.Fields.Why, &r.Fields.Model,
		&r.Repo, &r.RepoID, &payload, &pinned, &r.ContentHash, &r.Revises, &created, &expires, &finished,
		&r.DecidedBy, &r.GrantID, &r.Reason, &result, &edits)
	if err != nil {
		return nil, err
	}
	r.CreatedAt, r.ExpiresAt = time.Unix(created, 0), time.Unix(expires, 0)
	if finished > 0 {
		r.FinishedAt = time.Unix(finished, 0)
	}
	if err := json.Unmarshal([]byte(payload), &r.Payload); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(pinned), &r.Pinned); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(result), &r.Result); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(edits), &r.Edits); err != nil {
		return nil, err
	}
	return &r, nil
}

var errNotFound = errors.New("not found")

func (s *Server) getRequest(ctx context.Context, id int64) (*request, error) {
	r, err := scanRequest(s.db.QueryRowContext(ctx, `SELECT `+requestCols+` FROM requests WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT idx, name, content_type, alt, size, sha256 FROM attachments WHERE request_id = ? ORDER BY idx`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a attachment
		if err := rows.Scan(&a.Idx, &a.Name, &a.ContentType, &a.Alt, &a.Size, &a.SHA256); err != nil {
			return nil, err
		}
		r.Attachments = append(r.Attachments, a)
	}
	return r, rows.Err()
}

func (s *Server) listRequests(ctx context.Context, where string, args ...any) ([]*request, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+requestCols+` FROM requests WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*request
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// contentHash binds an approval to the exact stored request.
func contentHash(r *request) string {
	type att struct {
		Name, ContentType, Alt, SHA256 string
	}
	atts := make([]att, len(r.Attachments))
	for i, a := range r.Attachments {
		atts[i] = att{a.Name, a.ContentType, a.Alt, a.SHA256}
	}
	b, _ := json.Marshal(struct {
		ID          int64
		Kind        string
		RequesterID string
		Fields      api.Fields
		Repo        string
		RepoID      int64
		Revises     int64
		Payload     api.Payload
		Pinned      Pinned
		Attachments []att
	}{r.ID, r.Kind, r.RequesterID, r.Fields, r.Repo, r.RepoID, r.Revises, r.Payload, r.Pinned, atts})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Server) logEvent(ctx context.Context, x execer, requestID, grantID int64, event, detail string) {
	if _, err := x.ExecContext(ctx, `INSERT INTO events (at, request_id, grant_id, event, detail) VALUES (?, ?, ?, ?, ?)`,
		s.now().Unix(), requestID, grantID, event, detail); err != nil {
		s.log.Printf("event %s for #%d: %v", event, requestID, err)
	}
}

type event struct {
	At      time.Time
	Request int64
	Grant   int64
	Event   string
	Detail  string
}

func (s *Server) events(ctx context.Context, where string, args ...any) ([]event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, request_id, grant_id, event, detail FROM events WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []event
	for rows.Next() {
		var e event
		var at int64
		if err := rows.Scan(&at, &e.Request, &e.Grant, &e.Event, &e.Detail); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// finish records a final state for an executing request.
func (s *Server) finish(ctx context.Context, id int64, state string, res Result) {
	_, err := s.db.ExecContext(ctx, `UPDATE requests SET state = ?, result = ?, finished_at = ? WHERE id = ? AND state = ?`,
		state, mustJSON(res), s.now().Unix(), id, api.StateExecuting)
	if err != nil {
		s.log.Printf("record result of #%d: %v", id, err)
		return
	}
	detail := res.Error
	if detail == "" {
		detail = firstNonEmpty(res.URL, res.SHA, res.Note)
	}
	s.logEvent(ctx, s.db, id, 0, state, detail)
	s.notifyChange()
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
