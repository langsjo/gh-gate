package server

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

type grant struct {
	api.GrantTerms
	ID             int64
	RequesterID    string
	RequesterLabel string
	CreatedAt      time.Time
	ExpiresAt      time.Time
	RevokedAt      time.Time
	Source         string
}

func (g *grant) active(now time.Time) bool { return g.RevokedAt.IsZero() && now.Before(g.ExpiresAt) }

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (s *Server) listGrantsTx(ctx context.Context, q querier, where string, args ...any) ([]*grant, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, kind, requester_id, requester_label, repo, repo_id, ref, number,
		allow_force, allow_delete, allow_workflows, thread, project, model, created_at, expires_at, revoked_at, source
		FROM grants WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*grant
	for rows.Next() {
		var g grant
		var created, expires, revoked int64
		if err := rows.Scan(&g.ID, &g.Kind, &g.RequesterID, &g.RequesterLabel, &g.Repo, &g.RepoID, &g.Ref, &g.Number,
			&g.AllowForce, &g.AllowDelete, &g.AllowWorkflows, &g.Thread, &g.Project, &g.Model, &created, &expires, &revoked, &g.Source); err != nil {
			return nil, err
		}
		g.CreatedAt, g.ExpiresAt = time.Unix(created, 0), time.Unix(expires, 0)
		if revoked > 0 {
			g.RevokedAt = time.Unix(revoked, 0)
		}
		out = append(out, &g)
	}
	return out, rows.Err()
}

func (s *Server) insertGrant(ctx context.Context, x execer, t *api.GrantTerms, requesterID, requesterLabel, source string) (int64, error) {
	if err := validateTerms(t); err != nil {
		return 0, err
	}
	now := s.now()
	res, err := x.ExecContext(ctx, `INSERT INTO grants (kind, requester_id, requester_label, repo, repo_id, ref, number,
		allow_force, allow_delete, allow_workflows, thread, project, model, created_at, expires_at, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Kind, requesterID, requesterLabel, t.Repo, t.RepoID, t.Ref, t.Number, t.AllowForce, t.AllowDelete, t.AllowWorkflows,
		t.Thread, t.Project, t.Model, now.Unix(), now.Add(time.Duration(t.DurationSeconds)*time.Second).Unix(), source)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	s.logEvent(ctx, x, 0, id, "grant created", fmt.Sprintf("%s: %s", source, describeTerms(t)))
	return id, nil
}

// grantApplies reports whether g is bound to the requester, repository and
// agent-written fields of r.
func grantApplies(g *grant, r *request) bool {
	if g.RequesterID != r.RequesterID || g.RepoID != r.RepoID {
		return false
	}
	return (g.Thread == "" || g.Thread == r.Fields.Thread) && (g.Project == "" || g.Project == r.Fields.Project) && (g.Model == "" || g.Model == r.Fields.Model)
}

// grantCovers reports whether one grant covers every effect of a request.
// The request's flags are the server-derived ones pinned for execution.
func grantCovers(g *grant, r *request) bool {
	if !grantApplies(g, r) {
		return false
	}
	p := r.Payload
	switch g.Kind {
	case api.GrantPush:
		return r.Kind == api.KindPush && pushCovered(g, r)
	case api.GrantComment:
		return r.Kind == api.KindComment && p.Number == g.Number
	case api.GrantEdit:
		switch r.Kind {
		case api.KindPREdit:
			return p.Number == g.Number && p.Base == nil && p.State == nil
		case api.KindIssueEdit:
			return p.Number == g.Number
		}
	case api.GrantPRCreate:
		return r.Kind == api.KindPRCreate && p.Ref == ""
	case api.GrantIssueCreate:
		return r.Kind == api.KindIssueCreate
	}
	return false
}

// pushCovered reports whether push grant g covers the push of r.
func pushCovered(g *grant, r *request) bool {
	return g.Kind == api.GrantPush && r.Payload.Ref == g.Ref && !r.Pinned.Tag &&
		(!r.Pinned.Force || g.AllowForce) && (!r.Pinned.Delete || g.AllowDelete) && (!r.Pinned.Workflows || g.AllowWorkflows)
}

// grantsCover returns the grants that together cover every effect of r, or
// nil. A PR creation that pushes its head needs a pr-create grant and a push
// grant for the head branch; the pr-create grant comes first.
func grantsCover(grants []*grant, r *request) []*grant {
	if r.Kind != api.KindPRCreate || r.Payload.Ref == "" {
		for _, g := range grants {
			if grantCovers(g, r) {
				return []*grant{g}
			}
		}
		return nil
	}
	var create, push *grant
	for _, g := range grants {
		if !grantApplies(g, r) {
			continue
		}
		switch {
		case create == nil && g.Kind == api.GrantPRCreate:
			create = g
		case push == nil && pushCovered(g, r):
			push = g
		}
	}
	if create == nil || push == nil {
		return nil
	}
	return []*grant{create, push}
}

// termsFor derives the grant that would cover requests like r, or nil when no
// grant kind can.
func termsFor(r *request) *api.GrantTerms {
	t := &api.GrantTerms{Repo: r.Repo, RepoID: r.RepoID}
	p := r.Payload
	switch {
	case r.Kind == api.KindPush && !r.Pinned.Tag:
		t.Kind, t.Ref = api.GrantPush, p.Ref
		t.AllowForce, t.AllowDelete, t.AllowWorkflows = r.Pinned.Force, r.Pinned.Delete, r.Pinned.Workflows
	case r.Kind == api.KindComment:
		t.Kind, t.Number = api.GrantComment, p.Number
	case r.Kind == api.KindPREdit && p.Base == nil && p.State == nil, r.Kind == api.KindIssueEdit:
		t.Kind, t.Number = api.GrantEdit, p.Number
	case r.Kind == api.KindPRCreate && p.Ref == "":
		t.Kind = api.GrantPRCreate
	case r.Kind == api.KindIssueCreate:
		t.Kind = api.GrantIssueCreate
	default:
		return nil
	}
	return t
}

func describeTerms(t *api.GrantTerms) string {
	var s string
	switch t.Kind {
	case api.GrantPush:
		s = fmt.Sprintf("fast-forward pushes to %s in %s", t.Ref, t.Repo)
		if t.AllowForce {
			s += ", force pushes allowed"
		}
		if t.AllowDelete {
			s += ", deletion allowed"
		}
		if t.AllowWorkflows {
			s += ", .github/workflows/ changes allowed"
		}
	case api.GrantComment:
		s = fmt.Sprintf("comments on %s#%d", t.Repo, t.Number)
	case api.GrantEdit:
		s = fmt.Sprintf("title/body edits of %s#%d", t.Repo, t.Number)
	case api.GrantPRCreate:
		s = fmt.Sprintf("creating PRs in %s", t.Repo)
	case api.GrantIssueCreate:
		s = fmt.Sprintf("creating issues in %s", t.Repo)
	}
	for _, b := range [][2]string{{"thread", t.Thread}, {"project", t.Project}, {"model", t.Model}} {
		if b[1] != "" {
			s += fmt.Sprintf(", only with %s %q", b[0], b[1])
		}
	}
	if t.DurationSeconds > 0 {
		s += fmt.Sprintf(", for %s", time.Duration(t.DurationSeconds)*time.Second)
	}
	return s
}

// narrowTerms checks that effective terms are equal to or narrower than the
// proposed ones and lists what the owner changed.
func narrowTerms(proposed, effective *api.GrantTerms) ([]string, error) {
	if proposed.Kind != effective.Kind || proposed.RepoID != effective.RepoID || proposed.Ref != effective.Ref || proposed.Number != effective.Number {
		return nil, errf(400, "the grant's kind and target cannot be changed")
	}
	var changed []string
	if effective.DurationSeconds > proposed.DurationSeconds {
		return nil, errf(400, "the duration can only be shortened")
	}
	if effective.DurationSeconds != proposed.DurationSeconds {
		changed = append(changed, fmt.Sprintf("duration %s -> %s", time.Duration(proposed.DurationSeconds)*time.Second, time.Duration(effective.DurationSeconds)*time.Second))
	}
	for _, o := range []struct {
		name string
		p, e bool
	}{{"allow force", proposed.AllowForce, effective.AllowForce}, {"allow delete", proposed.AllowDelete, effective.AllowDelete}, {"allow workflows", proposed.AllowWorkflows, effective.AllowWorkflows}} {
		if o.e && !o.p {
			return nil, errf(400, "%s cannot be added", o.name)
		}
		if o.p && !o.e {
			changed = append(changed, o.name+" removed")
		}
	}
	for _, b := range []struct{ name, p, e string }{{"thread", proposed.Thread, effective.Thread}, {"project", proposed.Project, effective.Project}, {"model", proposed.Model, effective.Model}} {
		if b.p != "" && b.e != b.p {
			return nil, errf(400, "the %s binding cannot be removed or changed", b.name)
		}
		if b.p == "" && b.e != "" {
			changed = append(changed, fmt.Sprintf("bound to %s %q", b.name, b.e))
		}
	}
	return changed, nil
}

// approveGrantRequest creates the grant an agent asked for, with the owner's
// possibly narrowed terms, and completes the request in one transaction.
func (s *Server) approveGrantRequest(ctx context.Context, id int64, hash string, effective *api.GrantTerms) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	r, err := s.getRequestTx(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if r.Kind != api.KindGrant || r.Payload.Grant == nil {
		return 0, errf(400, "not a grant request")
	}
	if ok, err := keyActive(ctx, tx, r.RequesterID); err != nil {
		return 0, err
	} else if !ok {
		return 0, errf(400, "the request's API key is revoked or predates API keys")
	}
	changed, err := narrowTerms(r.Payload.Grant, effective)
	if err != nil {
		return 0, err
	}
	for _, b := range []struct{ name, v, field string }{{"thread", effective.Thread, r.Fields.Thread}, {"project", effective.Project, r.Fields.Project}, {"model", effective.Model, r.Fields.Model}} {
		if b.v != "" && b.v != b.field {
			return 0, errf(400, "a %s binding must use the requester's value", b.name)
		}
	}
	gid, err := s.insertGrant(ctx, tx, effective, r.RequesterID, r.RequesterLabel, fmt.Sprintf("grant request #%d", id))
	if err != nil {
		return 0, err
	}
	if err := s.claimTx(ctx, tx, id, hash, "owner", gid); err != nil {
		return 0, err
	}
	res := Result{Grant: effective, Changed: changed}
	if _, err := tx.ExecContext(ctx, `UPDATE requests SET state = ?, result = ?, finished_at = ? WHERE id = ?`,
		api.StateDone, mustJSON(res), s.now().Unix(), id); err != nil {
		return 0, err
	}
	s.logEvent(ctx, tx, id, gid, "approved", fmt.Sprintf("proposed: %s; effective: %s", describeTerms(r.Payload.Grant), describeTerms(effective)))
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.notifyChange()
	return gid, nil
}

func (s *Server) revokeGrant(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE grants SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, s.now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errf(409, "grant #%d is not active", id)
	}
	s.logEvent(ctx, s.db, 0, id, "grant revoked", "")
	return nil
}
