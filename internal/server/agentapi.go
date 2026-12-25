package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

// APIHandler serves the agent API and the git receive endpoint. It serves no
// HTML and ignores cookies.
func (s *Server) APIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/requests", s.handleCreate)
	mux.HandleFunc("GET /api/requests", s.handleList)
	mux.HandleFunc("GET /api/requests/{id}", s.handleStatus)
	mux.HandleFunc("POST /api/requests/{id}/cancel", s.handleCancel)
	mux.HandleFunc("GET /r/{id}/{owner}/{repo}/info/refs", s.handleGit)
	mux.HandleFunc("POST /r/{id}/{owner}/{repo}/git-receive-pack", s.handleGit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Cookie")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		// The agent API is for the CLI and git, which send neither Origin nor
		// Sec-Fetch-Site. Browsers send Origin on every POST and
		// Sec-Fetch-Site on requests they initiate, so web pages that can
		// reach this listener are kept out of it.
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			writeJSON(w, http.StatusForbidden, api.Error{Error: "browser requests are not accepted"})
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func errf(status int, format string, a ...any) error {
	return &httpError{status, fmt.Sprintf(format, a...)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) writeErr(w http.ResponseWriter, err error) {
	var he *httpError
	var ae *apiError
	switch {
	case errors.As(err, &he):
		writeJSON(w, he.status, api.Error{Error: he.msg})
	case errors.As(err, &ae):
		writeJSON(w, http.StatusBadGateway, api.Error{Error: ae.Error()})
	default:
		s.log.Printf("agent API: %v", err)
		writeJSON(w, http.StatusInternalServerError, api.Error{Error: err.Error()})
	}
}

var (
	reRepo      = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)
	reForkOwner = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

func validRef(ref string) bool {
	if !strings.HasPrefix(ref, "refs/heads/") && !strings.HasPrefix(ref, "refs/tags/") {
		return false
	}
	if strings.ContainsAny(ref, " ~^:?*[\\\x7f") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") ||
		strings.Contains(ref, "//") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") {
		return false
	}
	for _, c := range ref {
		if c < 0x20 {
			return false
		}
	}
	for _, part := range strings.Split(ref, "/") {
		if part == "" || strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// validRepo reports whether name is owner/name. Names are placed in GitHub
// API paths, so "." and ".." are refused.
func validRepo(name string) bool {
	return reRepo.MatchString(name) && !strings.HasSuffix(name, "/.") && !strings.HasSuffix(name, "/..")
}

// validBranch reports whether name is a valid branch name. Branch names are
// placed in GitHub API paths, so this also rules out "." and ".." segments.
func validBranch(name string) bool { return validRef("refs/heads/" + name) }

var imageTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".svg": "image/svg+xml",
}
var videoTypes = map[string]string{".mp4": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm"}

// maxGrantSeconds bounds grant durations well below the range where
// time.Duration arithmetic on them overflows.
const maxGrantSeconds = 10 * 366 * 24 * 60 * 60

const (
	maxAttachments = 50
	maxImageBytes  = 10 << 20
	maxVideoBytes  = 100 << 20
)

var rePlaceholder = regexp.MustCompile(regexp.QuoteMeta(api.AttachmentScheme) + `(\d+)`)

type upload struct {
	meta api.Attachment
	data []byte
}

func (s *Server) readCreate(w http.ResponseWriter, r *http.Request) (*api.CreateRequest, []upload, error) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxAttachmentBytes+(1<<20))
	var cr api.CreateRequest
	ct := r.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "multipart/form-data") {
		if err := json.NewDecoder(r.Body).Decode(&cr); err != nil {
			return nil, nil, errf(400, "invalid request body: %v", err)
		}
		if len(cr.Attachments) > 0 {
			return nil, nil, errf(400, "attachments need a multipart body")
		}
		return &cr, nil, nil
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, nil, errf(400, "invalid multipart body: %v", err)
	}
	files := map[string][]byte{}
	var total int64
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, errf(400, "invalid multipart body: %v", err)
		}
		name := part.FormName()
		data, err := io.ReadAll(part)
		if err != nil {
			return nil, nil, errf(413, "request too large: %v", err)
		}
		if name == "request" {
			if err := json.Unmarshal(data, &cr); err != nil {
				return nil, nil, errf(400, "invalid request part: %v", err)
			}
			continue
		}
		total += int64(len(data))
		if total > s.cfg.MaxAttachmentBytes {
			return nil, nil, errf(413, "attachments exceed %d bytes", s.cfg.MaxAttachmentBytes)
		}
		files[name] = data
	}
	if len(cr.Attachments) > maxAttachments {
		return nil, nil, errf(400, "at most %d attachments per request", maxAttachments)
	}
	if len(files) != len(cr.Attachments) {
		return nil, nil, errf(400, "attachment parts do not match the attachment list")
	}
	ups := make([]upload, len(cr.Attachments))
	for i, a := range cr.Attachments {
		data, ok := files[fmt.Sprintf("file%d", i)]
		if !ok {
			return nil, nil, errf(400, "missing part file%d", i)
		}
		base := filepath.Base(a.Name)
		if base != a.Name || base == "." || base == "/" || strings.ContainsAny(base, "\x00\n\r") {
			return nil, nil, errf(400, "attachment name %q must be a plain file name", a.Name)
		}
		ext := strings.ToLower(filepath.Ext(base))
		ctype, limit := imageTypes[ext], int64(maxImageBytes)
		if ctype == "" {
			ctype, limit = videoTypes[ext], maxVideoBytes
		}
		if ctype == "" {
			return nil, nil, errf(400, "%s: unsupported file type (png, jpg, gif, webp, svg, mp4, mov, webm)", a.Name)
		}
		if len(data) == 0 || int64(len(data)) > limit {
			return nil, nil, errf(400, "%s: size must be between 1 and %d bytes", a.Name, limit)
		}
		sum := sha256.Sum256(data)
		ups[i] = upload{api.Attachment{Name: base, ContentType: ctype, Alt: a.Alt, Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}, data}
	}
	return &cr, ups, nil
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	id, err := s.identify(r)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	cr, ups, err := s.readCreate(w, r)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	resp, err := s.create(r.Context(), id, cr, ups)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, 201, resp)
}

func bodyKinds(kind string) bool {
	switch kind {
	case api.KindPRCreate, api.KindPREdit, api.KindIssueCreate, api.KindIssueEdit, api.KindComment:
		return true
	}
	return false
}

// create validates a request, reads what is needed from GitHub to pin it, and
// stores it. Pushes with an upload are stored as reservations.
func (s *Server) create(ctx context.Context, who identity, cr *api.CreateRequest, ups []upload) (*api.Request, error) {
	f := cr.Fields
	if strings.TrimSpace(f.Thread) == "" || strings.TrimSpace(f.Project) == "" || strings.TrimSpace(f.Why) == "" || strings.TrimSpace(f.Model) == "" {
		return nil, errf(400, "thread, project, why and model are all required")
	}
	if !validRepo(cr.Repo) {
		return nil, errf(400, "repository must be owner/name")
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE state IN (?, ?)`, api.StateReserved, api.StatePending).Scan(&n); err != nil {
		return nil, err
	}
	if n >= s.cfg.MaxPending {
		return nil, errf(429, "too many pending requests (%d); wait for decisions or cancel some", n)
	}
	if cr.Revises != 0 {
		prev, err := s.getRequest(ctx, cr.Revises)
		if err != nil || prev.RequesterID != who.ID {
			return nil, errf(400, "request #%d to revise not found", cr.Revises)
		}
		if prev.Kind != cr.Kind {
			return nil, errf(400, "a revision must have the same kind as #%d (%s)", prev.ID, prev.Kind)
		}
	}
	p := cr.Payload
	if len(ups) > 0 && !bodyKinds(cr.Kind) {
		return nil, errf(400, "%s requests cannot have attachments", cr.Kind)
	}
	if p.Body != nil && strings.Contains(*p.Body, "\x00") {
		return nil, errf(400, "body contains NUL")
	}
	if p.Title != nil && strings.ContainsAny(*p.Title, "\r\n\x00") {
		return nil, errf(400, "title must be a single line")
	}
	if strings.ContainsAny(p.CommitTitle, "\r\n\x00") || strings.Contains(p.CommitMessage, "\x00") {
		return nil, errf(400, "commit title must be a single line, and the commit message cannot contain NUL")
	}
	if bodyKinds(cr.Kind) {
		if err := checkPlaceholders(p.Body, len(ups)); err != nil {
			return nil, err
		}
	}

	repo, err := s.gh.repoByName(ctx, cr.Repo)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == 404 {
			return nil, errf(404, "repository %s not found with the owner's token", cr.Repo)
		}
		return nil, err
	}
	req := &request{
		Kind: cr.Kind, State: api.StatePending, RequesterID: who.ID, RequesterLabel: who.Label, CallerIP: who.IP,
		Fields: f, Repo: cr.Repo, RepoID: repo.ID, Payload: p, Revises: cr.Revises,
		CreatedAt: s.now(), ExpiresAt: s.now().Add(s.cfg.RequestExpiry),
	}
	for i, u := range ups {
		req.Attachments = append(req.Attachments, attachment{Idx: i, Name: u.meta.Name, ContentType: u.meta.ContentType, Alt: u.meta.Alt, Size: u.meta.Size, SHA256: u.meta.SHA256})
	}
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	var rs *receiveSettings

	switch cr.Kind {
	case api.KindPush:
		if !validRef(p.Ref) {
			return nil, errf(400, "destination must be a valid refs/heads/... or refs/tags/... ref")
		}
		if p.Number != 0 || p.Title != nil || p.Body != nil || p.Base != nil || p.Head != "" || p.Draft != nil || p.State != nil || p.Method != "" || p.Grant != nil {
			return nil, errf(400, "unexpected fields for push")
		}
		l := lockFor(&s.repoLocks, repo.ID)
		l.Lock()
		defer l.Unlock()
		if err := s.refreshCache(ctx, repo.ID, cr.Repo); err != nil {
			return nil, err
		}
		if p.Delete {
			old := s.revParse(ctx, s.cacheDir(repo.ID), p.Ref)
			if old == "" {
				return nil, errf(400, "%s does not exist on GitHub", p.Ref)
			}
			req.Pinned = Pinned{Old: old, Delete: true, Tag: strings.HasPrefix(p.Ref, "refs/tags/")}
			break
		}
		if rs, err = s.reserve(ctx, req, repo.ID, repo.DefaultBranch, cr.Bases); err != nil {
			return nil, err
		}

	case api.KindPRCreate:
		if str(p.Base) == "" && repo.DefaultBranch != "" {
			b := repo.DefaultBranch
			p.Base, req.Payload.Base = &b, &b
		}
		if strings.TrimSpace(str(p.Title)) == "" || str(p.Base) == "" || p.Head == "" {
			return nil, errf(400, "pr create needs title, base and head")
		}
		if p.Number != 0 || p.State != nil || p.Method != "" || p.Delete || p.Grant != nil {
			return nil, errf(400, "unexpected fields for pr create")
		}
		if p.Force && p.Ref == "" {
			return nil, errf(400, "force applies only when the request pushes the head branch")
		}
		if !validBranch(*p.Base) {
			return nil, errf(400, "invalid base branch %q", *p.Base)
		}
		base, err := s.gh.branchSHA(ctx, repo.ID, *p.Base)
		if err != nil {
			return nil, errf(400, "base branch %s: %v", *p.Base, err)
		}
		req.Pinned.BaseRef, req.Pinned.BaseSHA = *p.Base, base
		if p.Head == *p.Base {
			return nil, errf(400, "head and base are both %s; a PR needs a separate head branch", p.Head)
		}
		if p.Ref != "" {
			// The head branch is pushed on approval, before the PR is created.
			if !validBranch(p.Head) || p.Ref != "refs/heads/"+p.Head {
				return nil, errf(400, "a pushed head must be a branch of %s, with ref refs/heads/<head>", cr.Repo)
			}
			l := lockFor(&s.repoLocks, repo.ID)
			l.Lock()
			defer l.Unlock()
			if err := s.refreshCache(ctx, repo.ID, cr.Repo); err != nil {
				return nil, err
			}
			if rs, err = s.reserve(ctx, req, repo.ID, *p.Base, cr.Bases); err != nil {
				return nil, err
			}
			break
		}
		if owner, branch, fork := strings.Cut(p.Head, ":"); fork {
			if !reForkOwner.MatchString(owner) || !validBranch(branch) {
				return nil, errf(400, "head must be branch or fork-owner:branch")
			}
			if fr, err := s.gh.repoByName(ctx, owner+"/"+strings.SplitN(cr.Repo, "/", 2)[1]); err == nil {
				req.Pinned.HeadSHA, _ = s.gh.branchSHA(ctx, fr.ID, branch)
			}
		} else {
			if !validBranch(p.Head) {
				return nil, errf(400, "invalid head branch %q", p.Head)
			}
			head, err := s.gh.branchSHA(ctx, repo.ID, p.Head)
			if err != nil {
				return nil, errf(400, "head branch %s: %v (add --push to push it with this request)", p.Head, err)
			}
			req.Pinned.HeadSHA = head
		}

	case api.KindPREdit, api.KindPRDraft, api.KindPRMerge:
		if p.Number <= 0 {
			return nil, errf(400, "PR number required")
		}
		switch cr.Kind {
		case api.KindPREdit:
			if p.Title == nil && p.Body == nil && p.Base == nil && p.State == nil {
				return nil, errf(400, "nothing to edit")
			}
			if p.Base != nil && !validBranch(*p.Base) {
				return nil, errf(400, "invalid base branch %q", *p.Base)
			}
			if p.State != nil && *p.State != "open" && *p.State != "closed" {
				return nil, errf(400, "state must be open or closed")
			}
			if p.Title != nil && strings.TrimSpace(*p.Title) == "" {
				return nil, errf(400, "title cannot be empty")
			}
			if p.Draft != nil || p.Method != "" || p.Head != "" {
				return nil, errf(400, "draft/ready is a separate request and cannot be combined with other edits")
			}
		case api.KindPRDraft:
			if p.Draft == nil || p.Title != nil || p.Body != nil || p.Base != nil || p.State != nil {
				return nil, errf(400, "draft/ready cannot be combined with other edits")
			}
		case api.KindPRMerge:
			if p.Method != "merge" && p.Method != "squash" && p.Method != "rebase" {
				return nil, errf(400, "merge method must be merge, squash or rebase")
			}
		}
		pr, err := s.gh.pull(ctx, repo.ID, p.Number)
		if err != nil {
			return nil, errf(400, "PR #%d: %v", p.Number, err)
		}
		req.Pinned.IsPR = true
		req.Pinned.CurrentTitle, req.Pinned.CurrentBody, req.Pinned.NodeID = pr.Title, pr.Body, pr.NodeID
		req.Pinned.HeadSHA, req.Pinned.BaseRef, req.Pinned.BaseSHA = pr.Head.SHA, pr.Base.Ref, pr.Base.SHA
		if cr.Kind == api.KindPRMerge && (pr.State != "open" || pr.Merged) {
			return nil, errf(400, "PR #%d is not open", p.Number)
		}

	case api.KindIssueCreate:
		if strings.TrimSpace(str(p.Title)) == "" {
			return nil, errf(400, "issue create needs a title")
		}
		if p.Number != 0 || p.Base != nil || p.Head != "" || p.State != nil || p.Draft != nil || p.Method != "" || p.Ref != "" || p.Grant != nil {
			return nil, errf(400, "unexpected fields for issue create")
		}

	case api.KindIssueEdit, api.KindComment:
		if p.Number <= 0 || p.Body == nil {
			return nil, errf(400, "number and body required")
		}
		if p.Title != nil || p.Base != nil || p.Head != "" || p.State != nil || p.Draft != nil || p.Method != "" || p.Ref != "" || p.Grant != nil {
			return nil, errf(400, "unexpected fields for %s", cr.Kind)
		}
		is, err := s.gh.issue(ctx, repo.ID, p.Number)
		if err != nil {
			return nil, errf(400, "#%d: %v", p.Number, err)
		}
		req.Pinned.IsPR = len(is.PullRequest) > 0 && string(is.PullRequest) != "null"
		req.Pinned.CurrentTitle = is.Title
		if cr.Kind == api.KindIssueEdit {
			if req.Pinned.IsPR {
				return nil, errf(400, "#%d is a PR; use pr edit", p.Number)
			}
			req.Pinned.CurrentBody = is.Body
		}

	case api.KindGrant:
		g := p.Grant
		if g == nil {
			return nil, errf(400, "grant terms required")
		}
		g.Repo, g.RepoID = cr.Repo, repo.ID
		if err := validateTerms(g); err != nil {
			return nil, err
		}
		req.Payload = api.Payload{Grant: g}

	default:
		return nil, errf(400, "unknown kind %q", cr.Kind)
	}

	if err := s.insert(ctx, req, ups); err != nil {
		return nil, err
	}
	if rs != nil {
		rs.ID = req.ID
		if err := s.seedReceive(ctx, *rs); err != nil {
			s.db.ExecContext(ctx, `UPDATE requests SET state = ?, finished_at = ?, result = ? WHERE id = ?`,
				api.StateFailed, s.now().Unix(), mustJSON(Result{Error: "staging failed"}), req.ID)
			return nil, err
		}
	} else {
		s.afterPending(ctx, req.ID)
	}
	return s.view(ctx, req.ID)
}

// reserve turns req into an upload reservation for its push to
// req.Payload.Ref. A new branch's net diff starts at its merge base with
// diffBase. The caller holds the repository lock and has refreshed the cache.
func (s *Server) reserve(ctx context.Context, req *request, repoID int64, diffBase string, bases []string) (*receiveSettings, error) {
	cache := s.cacheDir(repoID)
	req.State = api.StateReserved
	req.ExpiresAt = s.now().Add(s.cfg.ReservationExpiry)
	defaultTip := ""
	if diffBase != "" {
		defaultTip = s.revParse(ctx, cache, "refs/heads/"+diffBase+"^{commit}")
	}
	seed, err := s.pickSeed(ctx, cache, bases)
	if err != nil {
		return nil, err
	}
	p := req.Payload
	return &receiveSettings{Ref: p.Ref, Old: s.revParse(ctx, cache, p.Ref), Force: p.Force, Cache: cache, Default: defaultTip, Seed: seed}, nil
}

var reOID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// pickSeed returns the first of the agent's candidate bases that the cache
// holds as a commit. Answering this only tells the agent whether objects it
// already has exist on GitHub.
func (s *Server) pickSeed(ctx context.Context, cacheDir string, bases []string) (string, error) {
	if len(bases) == 0 {
		return "", nil
	}
	if len(bases) > api.MaxBases {
		return "", errf(400, "at most %d bases", api.MaxBases)
	}
	for _, b := range bases {
		if !reOID.MatchString(b) {
			return "", errf(400, "invalid base %q", b)
		}
	}
	out, err := s.git(ctx, cacheDir, nil, strings.NewReader(strings.Join(bases, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return "", err
	}
	for _, l := range lines(out) {
		if f := strings.Fields(l); len(f) == 2 && f[1] == "commit" {
			return f[0], nil
		}
	}
	return "", nil
}

func checkPlaceholders(body *string, n int) error {
	seen := make([]bool, n)
	if body != nil {
		for _, m := range rePlaceholder.FindAllStringSubmatch(*body, -1) {
			i, err := strconv.Atoi(m[1])
			if err != nil || i >= n {
				return errf(400, "body references unknown attachment %s", m[0])
			}
			seen[i] = true
		}
	}
	for i, ok := range seen {
		if !ok {
			return errf(400, "attachment %d is not referenced in the body", i)
		}
	}
	return nil
}

func validGrantAction(a string) bool {
	for _, known := range api.GrantActions {
		if a == known {
			return true
		}
	}
	return false
}

func validateTerms(g *api.GrantTerms) error {
	if len(g.Actions) > 0 {
		for _, a := range g.Actions {
			if !validGrantAction(a) {
				return errf(400, "unknown grant action %q", a)
			}
		}
		g.Actions = g.EffectiveActions()
		if g.HasPush() {
			if g.Ref != "" && (!strings.HasPrefix(g.Ref, "refs/heads/") || !validRef(g.Ref)) {
				return errf(400, "branch must be a valid branch name (refs/heads/...)")
			}
		} else {
			if g.Ref != "" {
				return errf(400, "branch filter applies only when push is included")
			}
			if g.AllowForce || g.AllowDelete || g.AllowWorkflows || g.AllowTags {
				return errf(400, "force, delete, workflow and tag opt-ins apply only when push is included")
			}
		}
		if g.Number < 0 {
			return errf(400, "PR/issue number must be positive")
		}
		if !g.HasNumbered() && g.Number != 0 {
			return errf(400, "PR/issue number applies only to numbered actions")
		}
		if !g.HasAction(api.KindPREdit) && g.AllowBaseState {
			return errf(400, "base/state opt-in applies only when pr-edit is included")
		}
	} else {
		switch g.Kind {
		case api.GrantPush:
			if !strings.HasPrefix(g.Ref, "refs/heads/") || !validRef(g.Ref) || g.Number != 0 {
				return errf(400, "push grants cover one branch (refs/heads/...)")
			}
		case api.GrantComment, api.GrantEdit:
			if g.Number <= 0 || g.Ref != "" {
				return errf(400, "%s grants cover one PR or issue number", g.Kind)
			}
		case api.GrantPRCreate, api.GrantIssueCreate:
			if g.Number != 0 || g.Ref != "" {
				return errf(400, "%s grants cover a repository", g.Kind)
			}
		default:
			return errf(400, "select at least one grant action")
		}
		if g.Kind != api.GrantPush && (g.AllowForce || g.AllowDelete || g.AllowWorkflows || g.AllowTags) {
			return errf(400, "force, delete, workflow and tag opt-ins apply to push grants only")
		}
		if g.Kind != api.GrantEdit && g.AllowBaseState {
			return errf(400, "base/state opt-in applies to edit grants only")
		}
	}
	if g.DurationSeconds <= 0 || g.DurationSeconds > maxGrantSeconds {
		return errf(400, "grant duration must be positive and at most %s", time.Duration(maxGrantSeconds)*time.Second)
	}
	return nil
}

func (s *Server) insert(ctx context.Context, r *request, ups []upload) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if r.State == api.StatePending || r.State == api.StateReserved {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE state IN (?, ?)`, api.StateReserved, api.StatePending).Scan(&n); err != nil {
			return err
		}
		if n >= s.cfg.MaxPending {
			return errf(429, "too many pending requests (%d); wait for decisions or cancel some", n)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO requests (kind, state, requester_id, requester_label, caller_ip, thread, project, why, model,
		repo, repo_id, payload, pinned, revises, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Kind, r.State, r.RequesterID, r.RequesterLabel, r.CallerIP, r.Fields.Thread, r.Fields.Project, r.Fields.Why, r.Fields.Model,
		r.Repo, r.RepoID, mustJSON(r.Payload), mustJSON(r.Pinned), r.Revises, r.CreatedAt.Unix(), r.ExpiresAt.Unix())
	if err != nil {
		return err
	}
	r.ID, _ = res.LastInsertId()
	for _, a := range r.Attachments {
		if _, err := tx.ExecContext(ctx, `INSERT INTO attachments (request_id, idx, name, content_type, alt, size, sha256) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.ID, a.Idx, a.Name, a.ContentType, a.Alt, a.Size, a.SHA256); err != nil {
			return err
		}
	}
	if len(ups) > 0 {
		dir := s.attachmentDir(r.ID)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
		for i, u := range ups {
			if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), u.data, 0o640); err != nil {
				return err
			}
		}
	}
	if r.State == api.StatePending {
		r.ContentHash = contentHash(r)
		if _, err := tx.ExecContext(ctx, `UPDATE requests SET content_hash = ? WHERE id = ?`, r.ContentHash, r.ID); err != nil {
			return err
		}
	}
	s.logEvent(ctx, tx, r.ID, 0, "created", r.RequesterLabel)
	if err := tx.Commit(); err != nil {
		os.RemoveAll(s.attachmentDir(r.ID))
		return err
	}
	s.notifyChange()
	return nil
}

// afterPending runs once a request is reviewable: it is executed under a
// matching grant, or announced to the notifier.
func (s *Server) afterPending(ctx context.Context, id int64) {
	if s.tryGrant(ctx, id) {
		return
	}
	if r, err := s.getRequest(ctx, id); err == nil && r.State == api.StatePending {
		s.notifier.Notify(ctx, Event{RequestID: id, Kind: r.Kind, Repo: r.Repo, Requester: r.RequesterLabel})
	}
}

// finalizePush turns an uploaded reservation into a pending request once its
// ref is committed in the receive repository.
func (s *Server) finalizePush(ctx context.Context, id int64) error {
	l := lockFor(&s.reqLocks, id)
	l.Lock()
	defer l.Unlock()
	r, err := s.getRequest(ctx, id)
	if err != nil || r.State != api.StateReserved {
		return err
	}
	dir := s.receiveDir(id)
	newOID := s.revParse(ctx, dir, fmt.Sprintf("refs/gh-gate/%d", id))
	if newOID == "" {
		return nil
	}
	cfg := func(key string) string {
		out, _ := s.git(ctx, dir, nil, nil, "config", "--get", "ghgate."+key)
		return strings.TrimSpace(string(out))
	}
	pinned, err := s.analyzePush(ctx, id, r.RepoID, r.Payload.Ref, cfg("old"), newOID, cfg("default"))
	if err != nil {
		// The upload is final, so a push that cannot be analyzed fails rather
		// than staying reserved, where a later restart would finalize it.
		msg := err.Error()
		var ie *identityError
		if !errors.As(err, &ie) {
			s.log.Printf("analyze push #%d: %v", id, err)
			msg = "analyze push: " + msg
		}
		res, err := s.db.ExecContext(ctx, `UPDATE requests SET state = ?, result = ?, finished_at = ? WHERE id = ? AND state = ? AND expires_at > ?`,
			api.StateFailed, mustJSON(Result{Error: msg}), s.now().Unix(), id, api.StateReserved, s.now().Unix())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		s.logEvent(ctx, s.db, id, 0, api.StateFailed, msg)
		s.notifyChange()
		return nil
	}
	if r.Kind == api.KindPRCreate {
		pinned.BaseRef, pinned.BaseSHA, pinned.HeadSHA = r.Pinned.BaseRef, r.Pinned.BaseSHA, pinned.New
	}
	r.Pinned = pinned
	r.State = api.StatePending
	r.ExpiresAt = s.now().Add(s.cfg.RequestExpiry)
	r.ContentHash = contentHash(r)
	// An upload finishing after the reservation deadline is not finalized;
	// the request expires instead.
	res, err := s.db.ExecContext(ctx, `UPDATE requests SET state = ?, pinned = ?, content_hash = ?, expires_at = ? WHERE id = ? AND state = ? AND expires_at > ?`,
		api.StatePending, mustJSON(pinned), r.ContentHash, r.ExpiresAt.Unix(), id, api.StateReserved, s.now().Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	s.logEvent(ctx, s.db, id, 0, "uploaded", newOID)
	s.notifyChange()
	s.afterPending(ctx, id)
	return nil
}

func (s *Server) view(ctx context.Context, id int64) (*api.Request, error) {
	r, err := s.getRequest(ctx, id)
	if err != nil {
		return nil, err
	}
	v := &api.Request{
		ID: r.ID, Kind: r.Kind, State: r.State, Repo: r.Repo, CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt,
		Reason: r.Reason, Error: r.Result.Error, URL: r.Result.URL, SHA: r.Result.SHA, Note: r.Result.Note,
		GrantID: r.GrantID, Grant: r.Result.Grant, Changed: r.Result.Changed, Patch: r.Result.Patch,
	}
	for _, e := range r.Edits {
		if e.Field == api.FieldFile {
			e.Submitted, e.Edited = "", ""
		}
		v.Edits = append(v.Edits, e)
	}
	if r.State == api.StateReserved {
		v.PushURL = fmt.Sprintf("/r/%d/%s.git", r.ID, r.Repo)
	}
	switch {
	case r.DecidedBy == "grant":
		v.ApprovedBy = fmt.Sprintf("grant #%d", r.GrantID)
	case r.DecidedBy == "owner" && r.State != api.StateDenied:
		v.ApprovedBy = "owner"
	}
	if r.Kind == api.KindGrant {
		v.ApprovedBy = ""
		if r.DecidedBy == "owner" && r.State == api.StateDone {
			v.ApprovedBy = "owner"
		}
	}
	return v, nil
}

func (s *Server) ownRequest(w http.ResponseWriter, r *http.Request) (*request, identity, bool) {
	who, err := s.identify(r)
	if err != nil {
		s.writeErr(w, err)
		return nil, who, false
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSON(w, 404, api.Error{Error: "not found"})
		return nil, who, false
	}
	req, err := s.getRequest(r.Context(), id)
	if err != nil || req.RequesterID != who.ID {
		writeJSON(w, 404, api.Error{Error: "not found"})
		return nil, who, false
	}
	return req, who, true
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	req, _, ok := s.ownRequest(w, r)
	if !ok {
		return
	}
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	if wait > 60 {
		wait = 60
	}
	deadline := time.After(time.Duration(wait) * time.Second)
	for wait > 0 {
		ch := s.changes()
		cur, err := s.getRequest(r.Context(), req.ID)
		if err != nil {
			s.writeErr(w, err)
			return
		}
		if api.Final(cur.State) {
			break
		}
		select {
		case <-ch:
			continue
		case <-deadline:
		case <-r.Context().Done():
			return
		}
		break
	}
	// The key may have been revoked while the poll waited.
	if active, err := keyActive(r.Context(), s.db, req.RequesterID); err != nil {
		s.writeErr(w, err)
		return
	} else if !active {
		s.writeErr(w, errf(401, "invalid or revoked API key"))
		return
	}
	v, err := s.view(r.Context(), req.ID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, 200, v)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	req, who, ok := s.ownRequest(w, r)
	if !ok {
		return
	}
	res, err := s.db.ExecContext(r.Context(), `UPDATE requests SET state = ?, finished_at = ? WHERE id = ? AND state IN (?, ?)`,
		api.StateCancelled, s.now().Unix(), req.ID, api.StateReserved, api.StatePending)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeJSON(w, 409, api.Error{Error: "request is no longer pending"})
		return
	}
	s.logEvent(r.Context(), s.db, req.ID, 0, api.StateCancelled, who.Label)
	s.notifyChange()
	v, _ := s.view(r.Context(), req.ID)
	writeJSON(w, 200, v)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	who, err := s.identify(r)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	rows, err := s.listRequests(r.Context(), `requester_id = ? AND state IN (?, ?, ?) ORDER BY id`, who.ID, api.StateReserved, api.StatePending, api.StateExecuting)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	out := []*api.Request{}
	for _, row := range rows {
		if v, err := s.view(r.Context(), row.ID); err == nil {
			out = append(out, v)
		}
	}
	writeJSON(w, 200, out)
}

// handleGit serves only the receive-pack routes of a reservation's receive
// repository, and only to the caller that made the reservation.
func (s *Server) handleGit(w http.ResponseWriter, r *http.Request) {
	who, err := s.identify(r)
	if err != nil {
		http.Error(w, err.Error(), 403)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	req, err := s.getRequest(r.Context(), id)
	if err != nil || req.RequesterID != who.ID || !req.pushes() {
		http.NotFound(w, r)
		return
	}
	if r.PathValue("owner")+"/"+r.PathValue("repo") != req.Repo+".git" {
		http.NotFound(w, r)
		return
	}
	if req.State != api.StateReserved || !s.now().Before(req.ExpiresAt) {
		http.Error(w, "reservation is not open for upload", 403)
		return
	}
	if _, err := os.Stat(s.receiveDir(id)); err != nil {
		http.Error(w, "reservation is still being prepared", http.StatusServiceUnavailable)
		return
	}
	isPost := r.Method == "POST"
	if !isPost && r.URL.Query().Get("service") != "git-receive-pack" {
		http.Error(w, "only git-receive-pack is served", 403)
		return
	}
	s.serveReceivePack(w, r, req)
	if isPost {
		if err := s.finalizePush(context.WithoutCancel(r.Context()), id); err != nil {
			s.log.Printf("finalize #%d: %v", id, err)
		}
	}
}

// serveReceivePack runs git http-backend for a reservation's receive
// repository under the request lock.
func (s *Server) serveReceivePack(w http.ResponseWriter, r *http.Request, req *request) {
	id := req.ID
	l := lockFor(&s.reqLocks, id)
	l.Lock()
	defer l.Unlock()
	if r.Method == "POST" {
		// net/http/cgi refuses chunked bodies, which git sends for packs over
		// http.postBuffer, so the body is spooled and passed with a length.
		spool, err := os.CreateTemp(s.cfg.StateDir, "upload-*")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer spool.Close()
		// Unlinked at once so a crash cannot leave it behind.
		if err := os.Remove(spool.Name()); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		n, err := io.Copy(spool, http.MaxBytesReader(w, r.Body, s.cfg.MaxPackBytes))
		if err != nil {
			http.Error(w, fmt.Sprintf("upload failed or exceeds %d bytes: %v", s.cfg.MaxPackBytes, err), http.StatusRequestEntityTooLarge)
			return
		}
		if _, err := spool.Seek(0, io.SeekStart); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		r = r.Clone(r.Context())
		r.Body, r.ContentLength, r.TransferEncoding = spool, n, nil
		r.Header.Del("Transfer-Encoding")
	}
	// The CGI environment would carry the API key to git and the hook.
	r = r.Clone(r.Context())
	r.Header.Del("Authorization")
	dir := s.receiveDir(id)
	h := &cgi.Handler{
		Path: s.cfg.Git,
		Args: []string{"http-backend"},
		Root: fmt.Sprintf("/r/%d/%s.git", id, req.Repo),
		Env: []string{
			"GIT_PROJECT_ROOT=" + dir,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=gh-gate",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		},
		InheritEnv: []string{"PATH"},
		Logger:     s.log,
	}
	h.ServeHTTP(w, r)
}
