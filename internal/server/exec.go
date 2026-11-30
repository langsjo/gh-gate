package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

var errClaimLost = errors.New("the request is no longer pending, has expired, or changed since it was shown")

// claimTx moves a request from pending to executing inside tx. The transition
// is conditional on the state, the expiry and the content hash, so each
// approval is single-use and bound to what was shown.
func (s *Server) claimTx(ctx context.Context, tx *sql.Tx, id int64, hash, by string, grantID int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE requests SET state = ?, decided_by = ?, grant_id = ? WHERE id = ? AND state = ? AND content_hash = ? AND expires_at > ?`,
		api.StateExecuting, by, grantID, id, api.StatePending, hash, s.now().Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errClaimLost
	}
	return nil
}

// approve claims a request for the owner and starts execution. With terms, a
// grant is created in the same transaction as the claim. Edits are recorded
// in the same transaction and apply to this request only.
func (s *Server) approve(ctx context.Context, id int64, hash string, terms *api.GrantTerms, edits []api.Edit) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var grantID int64
	if terms != nil {
		r, err := s.getRequestTx(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		if ok, err := keyActive(ctx, tx, r.RequesterID); err != nil {
			return 0, err
		} else if !ok {
			return 0, errf(400, "the request's API key is revoked or predates API keys; approve without a grant")
		}
		if grantID, err = s.insertGrant(ctx, tx, terms, r.RequesterID, r.RequesterLabel, fmt.Sprintf("approval of request #%d", id)); err != nil {
			return 0, err
		}
	}
	if err := s.claimTx(ctx, tx, id, hash, "owner", 0); err != nil {
		return 0, err
	}
	detail := "by owner"
	if len(edits) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE requests SET edits = ? WHERE id = ?`, mustJSON(edits), id); err != nil {
			return 0, err
		}
		detail += ", edited " + editNames(edits)
	}
	if grantID != 0 {
		detail += fmt.Sprintf(", created grant #%d", grantID)
	}
	s.logEvent(ctx, tx, id, grantID, "approved", detail)
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.notifyChange()
	s.execute(id)
	return grantID, nil
}

// deny records the owner's denial. Edits are the changes the owner asks for
// in a revision, and patch the file edits among them as a diff.
func (s *Server) deny(ctx context.Context, id int64, reason string, edits []api.Edit, patch string) error {
	if edits == nil {
		edits = []api.Edit{}
	}
	res, err := s.db.ExecContext(ctx, `UPDATE requests SET state = ?, decided_by = 'owner', reason = ?, edits = ?, result = ?, finished_at = ? WHERE id = ? AND state = ?`,
		api.StateDenied, reason, mustJSON(edits), mustJSON(Result{Patch: patch}), s.now().Unix(), id, api.StatePending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errClaimLost
	}
	detail := reason
	if len(edits) > 0 {
		if detail != "" {
			detail += "; "
		}
		detail += "requested changes to " + editNames(edits)
	}
	s.logEvent(ctx, s.db, id, 0, api.StateDenied, detail)
	s.notifyChange()
	return nil
}

func (s *Server) getRequestTx(ctx context.Context, tx *sql.Tx, id int64) (*request, error) {
	r, err := scanRequest(tx.QueryRowContext(ctx, `SELECT `+requestCols+` FROM requests WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return r, err
}

// tryGrant claims a pending request under a matching active grant. The match
// and the grant's validity are checked in the claiming transaction.
func (s *Server) tryGrant(ctx context.Context, id int64) bool {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	r, err := s.getRequestTx(ctx, tx, id)
	if err != nil || r.State != api.StatePending || r.Kind == api.KindGrant || r.Kind == api.KindPRMerge {
		return false
	}
	// A key revoked after the request was authenticated, or a network
	// identity from before API keys, matches no grant.
	if ok, err := keyActive(ctx, tx, r.RequesterID); err != nil || !ok {
		return false
	}
	grants, err := s.listGrantsTx(ctx, tx, `requester_id = ? AND repo_id = ? AND revoked_at = 0 AND expires_at > ? ORDER BY id`,
		r.RequesterID, r.RepoID, s.now().Unix())
	if err != nil {
		return false
	}
	cover := grantsCover(grants, r)
	if cover == nil {
		return false
	}
	if err := s.claimTx(ctx, tx, id, r.ContentHash, "grant", cover[0].ID); err != nil {
		return false
	}
	detail := fmt.Sprintf("by grant #%d", cover[0].ID)
	if len(cover) == 2 {
		detail = fmt.Sprintf("by grants #%d and #%d", cover[0].ID, cover[1].ID)
	}
	s.logEvent(ctx, tx, id, cover[0].ID, "approved", detail)
	if tx.Commit() != nil {
		return false
	}
	s.notifyChange()
	s.execute(id)
	return true
}

// execute runs a claimed request in the background.
func (s *Server) execute(id int64) {
	s.execWG.Add(1)
	go func() {
		defer s.execWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		r, err := s.getRequest(ctx, id)
		if err != nil || r.State != api.StateExecuting {
			return
		}
		state, res := s.run(ctx, r)
		s.finish(context.Background(), id, state, res)
	}()
}

// outcome classifies an error from a GitHub write.
func outcome(err error) (string, Result) {
	// A 5xx does not tell whether GitHub applied the write.
	var ae *apiError
	if errors.As(err, &ae) && ae.Status < 500 {
		return api.StateFailed, Result{Error: ae.Error()}
	}
	return api.StateUnknown, Result{Error: fmt.Sprintf("%v; the call may have reached GitHub, check before resubmitting", err)}
}

func failed(format string, a ...any) (string, Result) {
	return api.StateFailed, Result{Error: fmt.Sprintf(format, a...)}
}

func (s *Server) run(ctx context.Context, r *request) (string, Result) {
	p := r.approvedPayload()
	switch r.Kind {
	case api.KindPush:
		return s.runPush(ctx, r)
	case api.KindPRDraft:
		mutation := "markPullRequestReadyForReview"
		if *r.Payload.Draft {
			mutation = "convertPullRequestToDraft"
		}
		q := fmt.Sprintf("mutation($id: ID!) { pr: %s(input: {pullRequestId: $id}) { pullRequest { isDraft } } }", mutation)
		if err := s.gh.graphql(ctx, q, map[string]any{"id": r.Pinned.NodeID}); err != nil {
			return outcome(err)
		}
		note := fmt.Sprintf("PR #%d marked ready for review", r.Payload.Number)
		if *r.Payload.Draft {
			note = fmt.Sprintf("PR #%d converted to draft", r.Payload.Number)
		}
		return api.StateDone, Result{Note: note}
	case api.KindPRMerge:
		return s.runMerge(ctx, r, p)
	}

	// The remaining kinds may carry attachments, uploaded before the write.
	body := p.Body
	if body != nil && len(r.Attachments) > 0 {
		b, err := s.uploadAttachments(ctx, r, *body)
		if err != nil {
			return failed("attachment upload failed, nothing was posted: %v", err)
		}
		body = &b
	}
	// The head branch is pushed after the attachments are uploaded, so a
	// failed upload leaves GitHub's branches unchanged.
	var pushed Result
	if r.Kind == api.KindPRCreate && r.Payload.Ref != "" {
		state, res := s.runPush(ctx, r)
		switch state {
		case api.StateDone, api.StateNoop:
			pushed = res
		default:
			res.Error += "; no PR was created"
			return state, res
		}
	}
	var out struct {
		HTMLURL string `json:"html_url"`
		Head    struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	var err error
	switch r.Kind {
	case api.KindPRCreate:
		in := map[string]any{"title": *p.Title, "head": p.Head, "base": *p.Base}
		if body != nil {
			in["body"] = *body
		}
		if p.Draft != nil && *p.Draft {
			in["draft"] = true
		}
		err = s.gh.do(ctx, "POST", repoPath(r.RepoID, "/pulls"), in, &out)
	case api.KindPREdit:
		in := map[string]any{}
		if p.Title != nil {
			in["title"] = *p.Title
		}
		if body != nil {
			in["body"] = *body
		}
		if p.Base != nil {
			in["base"] = *p.Base
		}
		if p.State != nil {
			in["state"] = *p.State
		}
		err = s.gh.do(ctx, "PATCH", repoPath(r.RepoID, fmt.Sprintf("/pulls/%d", p.Number)), in, &out)
	case api.KindIssueCreate:
		in := map[string]any{"title": *p.Title}
		if body != nil {
			in["body"] = *body
		}
		err = s.gh.do(ctx, "POST", repoPath(r.RepoID, "/issues"), in, &out)
	case api.KindIssueEdit:
		err = s.gh.do(ctx, "PATCH", repoPath(r.RepoID, fmt.Sprintf("/issues/%d", p.Number)), map[string]any{"body": *body}, &out)
	case api.KindComment:
		err = s.gh.do(ctx, "POST", repoPath(r.RepoID, fmt.Sprintf("/issues/%d/comments", p.Number)), map[string]any{"body": *body}, &out)
	default:
		return failed("unsupported kind %s", r.Kind)
	}
	if err != nil {
		state, res := outcome(err)
		if pushed.SHA != "" {
			res.SHA = pushed.SHA
			res.Error = fmt.Sprintf("%s is at %s, but creating the PR failed: %s", r.Payload.Ref, pushed.SHA, res.Error)
		}
		return state, res
	}
	res := Result{URL: out.HTMLURL, SHA: pushed.SHA}
	var notes []string
	if pushed.Note != "" {
		notes = append(notes, pushed.Note)
	}
	if r.Kind == api.KindPRCreate && r.Pinned.HeadSHA != "" && out.Head.SHA != r.Pinned.HeadSHA {
		notes = append(notes, fmt.Sprintf("the PR head is %s, not %s as shown at request time", out.Head.SHA, r.Pinned.HeadSHA))
	}
	res.Note = strings.Join(notes, "; ")
	return api.StateDone, res
}

// uploadAttachments uploads the attachments that body references and
// replaces their placeholders with the asset URLs. An owner's edit may drop
// references; those attachments are not uploaded.
func (s *Server) uploadAttachments(ctx context.Context, r *request, body string) (string, error) {
	urls := make([]string, len(r.Attachments))
	used := make([]bool, len(r.Attachments))
	for _, m := range rePlaceholder.FindAllStringSubmatch(body, -1) {
		if i, err := strconv.Atoi(m[1]); err == nil && i < len(used) {
			used[i] = true
		}
	}
	for i, a := range r.Attachments {
		if !used[i] {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.attachmentDir(r.ID), strconv.Itoa(a.Idx)))
		if err != nil {
			return "", err
		}
		u, err := s.gh.uploadAsset(ctx, r.RepoID, a.Name, a.ContentType, data)
		if err != nil {
			return "", fmt.Errorf("%s: %w", a.Name, err)
		}
		urls[i] = u
	}
	return rePlaceholder.ReplaceAllStringFunc(body, func(m string) string {
		i, _ := strconv.Atoi(strings.TrimPrefix(m, api.AttachmentScheme))
		return urls[i]
	}), nil
}

func (s *Server) runMerge(ctx context.Context, r *request, p api.Payload) (string, Result) {
	pr, err := s.gh.pull(ctx, r.RepoID, r.Payload.Number)
	if err != nil {
		return failed("read PR before merging: %v", err)
	}
	// Only retargeting is refused; new commits on the base branch are not.
	if pr.Base.Ref != r.Pinned.BaseRef {
		return failed("the PR was retargeted from %s to %s since the request; nothing was merged", r.Pinned.BaseRef, pr.Base.Ref)
	}
	in := map[string]any{"merge_method": r.Payload.Method, "sha": r.Pinned.HeadSHA}
	if p.CommitTitle != "" {
		in["commit_title"] = p.CommitTitle
	}
	if p.CommitMessage != "" {
		in["commit_message"] = p.CommitMessage
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := s.gh.do(ctx, "PUT", repoPath(r.RepoID, fmt.Sprintf("/pulls/%d/merge", r.Payload.Number)), in, &out); err != nil {
		return outcome(err)
	}
	return api.StateDone, Result{SHA: out.SHA, URL: pr.HTMLURL}
}

func (s *Server) runPush(ctx context.Context, r *request) (string, Result) {
	repo, err := s.gh.repoByName(ctx, r.Repo)
	if err != nil {
		return failed("re-resolve %s before pushing: %v", r.Repo, err)
	}
	if repo.ID != r.RepoID {
		return failed("%s now resolves to repository id %d, not %d as requested; nothing was pushed", r.Repo, repo.ID, r.RepoID)
	}
	dir := s.receiveDir(r.ID)
	if r.Pinned.Delete {
		l := lockFor(&s.repoLocks, r.RepoID)
		l.Lock()
		defer l.Unlock()
		dir = s.cacheDir(r.RepoID)
	}
	pr, err := s.gitPush(ctx, dir, r.Repo, r.Payload.Ref, r.Pinned.Old, r.Pinned.New)
	if err != nil {
		if pushRefused(pr.Output) {
			return failed("push refused: %s", pr.Output)
		}
		return api.StateUnknown, Result{Error: fmt.Sprintf("push outcome unknown: %v: %s", err, pr.Output)}
	}
	switch pushState(pr) {
	case api.StateNoop:
		return api.StateNoop, Result{SHA: r.Pinned.New, Note: "destination already at this commit; nothing was pushed"}
	case api.StateDone:
		if r.Pinned.Delete {
			return api.StateDone, Result{Note: "deleted " + r.Payload.Ref}
		}
		return api.StateDone, Result{SHA: r.Pinned.New}
	case api.StateFailed:
		return failed("push rejected: %s %s", pr.Summary, pr.Output)
	default:
		return api.StateUnknown, Result{Error: fmt.Sprintf("push outcome unknown: %s %s; check GitHub before resubmitting", pr.Summary, pr.Output)}
	}
}

// pushState classifies the porcelain status of the pushed ref. "[remote
// failure]" means the remote sent no status report and may have applied the
// update, so it is not a refusal.
func pushState(pr pushResult) string {
	switch pr.Flag {
	case '=':
		return api.StateNoop
	case ' ', '+', '*', '-':
		return api.StateDone
	case '!':
		if strings.HasPrefix(pr.Summary, "[rejected]") || strings.HasPrefix(pr.Summary, "[remote rejected]") {
			return api.StateFailed
		}
		return api.StateUnknown
	}
	return api.StateUnknown
}
