package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
	rows, err := q.QueryContext(ctx, `SELECT id, kind, actions, requester_id, requester_label, repo, repo_id, ref, number,
		allow_force, allow_delete, allow_workflows, allow_tags, allow_base_state, thread, project, model, created_at, expires_at, revoked_at, source
		FROM grants WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*grant
	for rows.Next() {
		var g grant
		var actionsJSON string
		var created, expires, revoked int64
		if err := rows.Scan(&g.ID, &g.Kind, &actionsJSON, &g.RequesterID, &g.RequesterLabel, &g.Repo, &g.RepoID, &g.Ref, &g.Number,
			&g.AllowForce, &g.AllowDelete, &g.AllowWorkflows, &g.AllowTags, &g.AllowBaseState,
			&g.Thread, &g.Project, &g.Model, &created, &expires, &revoked, &g.Source); err != nil {
			return nil, err
		}
		if actionsJSON != "" {
			if err := json.Unmarshal([]byte(actionsJSON), &g.Actions); err != nil {
				return nil, err
			}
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
	actionsJSON := ""
	if len(t.Actions) > 0 {
		actionsJSON = mustJSON(t.EffectiveActions())
	}
	now := s.now()
	res, err := x.ExecContext(ctx, `INSERT INTO grants (kind, actions, requester_id, requester_label, repo, repo_id, ref, number,
		allow_force, allow_delete, allow_workflows, allow_tags, allow_base_state, thread, project, model, created_at, expires_at, source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.Kind, actionsJSON, requesterID, requesterLabel, t.Repo, t.RepoID, t.Ref, t.Number,
		t.AllowForce, t.AllowDelete, t.AllowWorkflows, t.AllowTags, t.AllowBaseState,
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

// pushCovered reports whether grant g covers the push of r.
func pushCovered(g *grant, r *request) bool {
	if !g.HasPush() {
		return false
	}
	if r.Pinned.Tag {
		if !g.AllowTags {
			return false
		}
	} else if g.Ref != "" && r.Payload.Ref != g.Ref {
		return false
	}
	return (!r.Pinned.Force || g.AllowForce) && (!r.Pinned.Delete || g.AllowDelete) && (!r.Pinned.Workflows || g.AllowWorkflows)
}

func numberCovered(g *grant, n int) bool {
	return g.Number == 0 || g.Number == n
}

// grantCovers reports whether one grant covers every effect of a request.
// The request's flags are the server-derived ones pinned for execution.
func grantCovers(g *grant, r *request) bool {
	if !grantApplies(g, r) {
		return false
	}
	p := r.Payload
	switch r.Kind {
	case api.KindPush:
		return pushCovered(g, r)
	case api.KindPRCreate:
		if !g.HasAction(api.KindPRCreate) {
			return false
		}
		return p.Ref == "" || pushCovered(g, r)
	case api.KindPREdit:
		if !g.HasAction(api.KindPREdit) || !numberCovered(g, p.Number) {
			return false
		}
		return (p.Base == nil && p.State == nil) || g.AllowBaseState
	case api.KindPRDraft:
		return g.HasAction(api.KindPRDraft) && numberCovered(g, p.Number)
	case api.KindPRMerge:
		return g.HasAction(api.KindPRMerge) && numberCovered(g, p.Number)
	case api.KindIssueCreate:
		return g.HasAction(api.KindIssueCreate)
	case api.KindIssueEdit:
		return g.HasAction(api.KindIssueEdit) && numberCovered(g, p.Number)
	case api.KindComment:
		return g.HasAction(api.KindComment) && numberCovered(g, p.Number)
	}
	return false
}

// grantsCover returns the grants that together cover every effect of r, or
// nil. A PR creation that pushes its head is covered by one grant authorizing
// both, or by a pair of grants (pr-create first, push second).
func grantsCover(grants []*grant, r *request) []*grant {
	for _, g := range grants {
		if grantCovers(g, r) {
			return []*grant{g}
		}
	}
	if r.Kind != api.KindPRCreate || r.Payload.Ref == "" {
		return nil
	}
	var create, push *grant
	for _, g := range grants {
		if !grantApplies(g, r) {
			continue
		}
		switch {
		case create == nil && g.HasAction(api.KindPRCreate):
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

// termsFor derives default grant terms matching r for the request page's grant
// builder, or nil for grant requests.
func termsFor(r *request) *api.GrantTerms {
	if r.Kind == api.KindGrant {
		return nil
	}
	t := &api.GrantTerms{Repo: r.Repo, RepoID: r.RepoID}
	p := r.Payload
	switch r.Kind {
	case api.KindPush:
		t.Actions = []string{api.KindPush}
		if !r.Pinned.Tag {
			t.Ref = p.Ref
		}
		t.AllowForce, t.AllowDelete, t.AllowWorkflows, t.AllowTags = r.Pinned.Force, r.Pinned.Delete, r.Pinned.Workflows, r.Pinned.Tag
	case api.KindPRCreate:
		if p.Ref != "" {
			t.Actions = []string{api.KindPush, api.KindPRCreate}
			t.Ref = p.Ref
			t.AllowForce, t.AllowDelete, t.AllowWorkflows = r.Pinned.Force, r.Pinned.Delete, r.Pinned.Workflows
		} else {
			t.Actions = []string{api.KindPRCreate}
		}
	case api.KindPREdit:
		t.Actions = []string{api.KindPREdit}
		t.Number = p.Number
		t.AllowBaseState = p.Base != nil || p.State != nil
	case api.KindPRDraft:
		t.Actions = []string{api.KindPRDraft}
		t.Number = p.Number
	case api.KindPRMerge:
		t.Actions = []string{api.KindPRMerge}
		t.Number = p.Number
	case api.KindIssueCreate:
		t.Actions = []string{api.KindIssueCreate}
	case api.KindIssueEdit:
		t.Actions = []string{api.KindIssueEdit}
		t.Number = p.Number
	case api.KindComment:
		t.Actions = []string{api.KindComment}
		t.Number = p.Number
	default:
		return nil
	}
	return t
}

func describeTerms(t *api.GrantTerms) string {
	var s string
	if len(t.Actions) == 0 && t.Kind != "" {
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
	} else {
		var parts []string
		for _, a := range t.EffectiveActions() {
			switch a {
			case api.KindPush:
				var p string
				if t.Ref != "" {
					p = "pushes to " + t.Ref
				} else {
					p = "pushes to any branch"
				}
				var opts []string
				if t.AllowForce {
					opts = append(opts, "force")
				}
				if t.AllowDelete {
					opts = append(opts, "delete")
				}
				if t.AllowWorkflows {
					opts = append(opts, "workflows")
				}
				if t.AllowTags {
					opts = append(opts, "tags")
				}
				if len(opts) > 0 {
					p += " (" + strings.Join(opts, ", ") + ")"
				}
				parts = append(parts, p)
			case api.KindPRCreate:
				parts = append(parts, "create PRs")
			case api.KindPREdit:
				p := "edit PRs"
				if t.AllowBaseState {
					p += " (incl. base/state)"
				}
				parts = append(parts, p)
			case api.KindPRDraft:
				parts = append(parts, "draft/ready PRs")
			case api.KindPRMerge:
				parts = append(parts, "merge PRs")
			case api.KindIssueCreate:
				parts = append(parts, "create issues")
			case api.KindIssueEdit:
				parts = append(parts, "edit issues")
			case api.KindComment:
				parts = append(parts, "comment")
			}
		}
		s = strings.Join(parts, ", ")
		if t.Number > 0 && t.HasNumbered() {
			s += fmt.Sprintf(" on #%d", t.Number)
		}
		s += " in " + t.Repo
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
	if proposed.RepoID != effective.RepoID {
		return nil, errf(400, "the grant's repository cannot be changed")
	}
	propActions := proposed.EffectiveActions()
	effActions := effective.EffectiveActions()
	if len(effActions) == 0 {
		return nil, errf(400, "select at least one action")
	}
	for _, a := range effActions {
		if !slices.Contains(propActions, a) {
			return nil, errf(400, "action %q cannot be added", a)
		}
	}
	var changed []string
	for _, a := range propActions {
		if !slices.Contains(effActions, a) {
			changed = append(changed, a+" removed")
		}
	}
	if effective.HasPush() {
		if proposed.Ref != "" && effective.Ref != proposed.Ref {
			return nil, errf(400, "the branch cannot be changed")
		}
		if proposed.Ref == "" && effective.Ref != "" {
			changed = append(changed, "branch narrowed to "+effective.Ref)
		}
	} else if effective.Ref != "" {
		return nil, errf(400, "branch only applies when push is included")
	}
	if effective.HasNumbered() {
		if proposed.Number > 0 && effective.Number != proposed.Number {
			return nil, errf(400, "the PR/issue number cannot be changed")
		}
		if proposed.Number == 0 && effective.Number > 0 {
			changed = append(changed, fmt.Sprintf("narrowed to #%d", effective.Number))
		}
	} else if effective.Number != 0 {
		return nil, errf(400, "PR/issue number only applies to numbered actions")
	}
	if effective.DurationSeconds > proposed.DurationSeconds {
		return nil, errf(400, "the duration can only be shortened")
	}
	if effective.DurationSeconds != proposed.DurationSeconds {
		changed = append(changed, fmt.Sprintf("duration %s -> %s", time.Duration(proposed.DurationSeconds)*time.Second, time.Duration(effective.DurationSeconds)*time.Second))
	}
	for _, o := range []struct {
		name string
		p, e bool
	}{
		{"allow force", proposed.AllowForce, effective.AllowForce},
		{"allow delete", proposed.AllowDelete, effective.AllowDelete},
		{"allow workflows", proposed.AllowWorkflows, effective.AllowWorkflows},
		{"allow tags", proposed.AllowTags, effective.AllowTags},
		{"allow base/state", proposed.AllowBaseState, effective.AllowBaseState},
	} {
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
