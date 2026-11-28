// Package fakegithub is a minimal stand-in for the GitHub REST, GraphQL and
// attachment upload endpoints used by gh-gate. Repositories are bare git
// repositories under Root, laid out as <owner>/<name>.git. They are served
// over smart HTTP under /git/, and the same directory can serve as the git
// host through a file:// URL.
//
// It exists for tests and is not a faithful GitHub implementation.
package fakegithub

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Call records one request received by the fake.
type Call struct {
	Method string
	Path   string
	Query  string
	Body   string
}

type pull struct {
	Number   int
	NodeID   string
	Title    string
	Body     string
	State    string
	Draft    bool
	Head     string // "branch" or "owner:branch"
	Base     string
	Merged   bool
	MergeSHA string
}

type issue struct {
	Number   int
	Title    string
	Body     string
	State    string
	Comments []string
}

type repo struct {
	ID     int64
	Owner  string
	Name   string
	Pulls  map[int]*pull
	Issues map[int]*issue
	Next   int
}

// Fake implements http.Handler for the API and upload hosts.
type Fake struct {
	Root  string
	Token string // when set, requests must carry it
	// TokenExpiry is sent as github-authentication-token-expiration when set.
	TokenExpiry string
	// Before, when set, runs first and may answer the request itself by
	// returning true.
	Before func(w http.ResponseWriter, r *http.Request, body []byte) bool

	mu      sync.Mutex
	nextID  int64
	byName  map[string]*repo
	byID    map[int64]*repo
	calls   []Call
	uploads map[string][]byte
}

// New returns a fake serving the bare repositories under root.
func New(root string) *Fake {
	return &Fake{Root: root, nextID: 1000, byName: map[string]*repo{}, byID: map[int64]*repo{}, uploads: map[string][]byte{}}
}

// Calls returns a copy of the recorded requests.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// Upload returns the bytes uploaded under an asset URL.
func (f *Fake) Upload(url string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.uploads[url]
	return b, ok
}

// RepoID returns the id of a repository, registering it on first use.
func (f *Fake) RepoID(fullName string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.lookup(fullName)
	if r == nil {
		return 0
	}
	return r.ID
}

// Reassign makes fullName resolve to a different repository id, as after a
// rename or transfer.
func (f *Fake) Reassign(fullName string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	owner, name, _ := strings.Cut(fullName, "/")
	f.nextID++
	r := &repo{ID: f.nextID, Owner: owner, Name: name, Pulls: map[int]*pull{}, Issues: map[int]*issue{}, Next: 1}
	f.byName[strings.ToLower(fullName)] = r
	f.byID[r.ID] = r
	return r.ID
}

// PullState reports a pull request as stored by the fake.
func (f *Fake) PullState(fullName string, n int) (title, body, state string, draft, merged bool, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.lookup(fullName)
	if r == nil || r.Pulls[n] == nil {
		return
	}
	p := r.Pulls[n]
	return p.Title, p.Body, p.State, p.Draft, p.Merged, true
}

// IssueState reports an issue (or PR conversation) as stored by the fake.
func (f *Fake) IssueState(fullName string, n int) (title, body string, comments []string, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.lookup(fullName)
	if r == nil {
		return
	}
	if i := r.Issues[n]; i != nil {
		return i.Title, i.Body, append([]string(nil), i.Comments...), true
	}
	return
}

func (f *Fake) lookup(fullName string) *repo {
	key := strings.ToLower(fullName)
	if r := f.byName[key]; r != nil {
		return r
	}
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok {
		return nil
	}
	if _, err := os.Stat(filepath.Join(f.Root, owner, name+".git")); err != nil {
		return nil
	}
	f.nextID++
	r := &repo{ID: f.nextID, Owner: owner, Name: name, Pulls: map[int]*pull{}, Issues: map[int]*issue{}, Next: 1}
	f.byName[key] = r
	f.byID[r.ID] = r
	return r
}

func (f *Fake) gitDir(r *repo) string { return filepath.Join(f.Root, r.Owner, r.Name+".git") }

func (f *Fake) tip(r *repo, branch string) string {
	out, err := exec.Command("git", "--git-dir", f.gitDir(r), "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (f *Fake) defaultBranch(r *repo) string {
	out, err := exec.Command("git", "--git-dir", f.gitDir(r), "symbolic-ref", "--short", "HEAD").Output()
	if err != nil {
		return "main"
	}
	return strings.TrimSpace(string(out))
}

var (
	reRepoByName = regexp.MustCompile(`^/repos/([^/]+)/([^/]+)$`)
	reByID       = regexp.MustCompile(`^/repositories/(\d+)(/.*)?$`)
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"message": msg})
}

// serveGit serves the repositories over smart HTTP under /git/, checking the
// token the way GitHub accepts it from git (Basic auth, any user name).
func (f *Fake) serveGit(w http.ResponseWriter, r *http.Request) {
	if f.Token != "" {
		_, pass, ok := r.BasicAuth()
		if !ok || pass != f.Token {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			http.Error(w, "authentication required", 401)
			return
		}
	}
	git, err := exec.LookPath("git")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	h := &cgi.Handler{
		Path: git, Args: []string{"http-backend"}, Root: "/git",
		Env:        []string{"GIT_PROJECT_ROOT=" + f.Root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=fake"},
		InheritEnv: []string{"PATH", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL"},
	}
	h.ServeHTTP(w, r)
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/git/") {
		f.mu.Lock()
		f.calls = append(f.calls, Call{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery})
		f.mu.Unlock()
		f.serveGit(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, Call{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: string(body)})
	before := f.Before
	f.mu.Unlock()
	if before != nil && before(w, r, body) {
		return
	}
	if f.Token != "" {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+f.Token && auth != "token "+f.Token {
			fail(w, 401, "Bad credentials")
			return
		}
	}
	if f.TokenExpiry != "" {
		w.Header().Set("github-authentication-token-expiration", f.TokenExpiry)
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	p := r.URL.Path
	switch {
	case p == "/user" && r.Method == "GET":
		writeJSON(w, 200, map[string]any{"login": "owner"})
	case p == "/user-attachments/assets" && r.Method == "POST":
		f.serveUpload(w, r, body)
	case p == "/graphql" && r.Method == "POST":
		f.serveGraphQL(w, body)
	case reRepoByName.MatchString(p) && r.Method == "GET":
		m := reRepoByName.FindStringSubmatch(p)
		rp := f.lookup(m[1] + "/" + m[2])
		if rp == nil {
			fail(w, 404, "Not Found")
			return
		}
		writeJSON(w, 200, f.repoJSON(rp))
	case reByID.MatchString(p):
		m := reByID.FindStringSubmatch(p)
		id, _ := strconv.ParseInt(m[1], 10, 64)
		rp := f.byID[id]
		if rp == nil {
			fail(w, 404, "Not Found")
			return
		}
		f.serveRepo(w, r, rp, m[2], body)
	default:
		fail(w, 404, "Not Found")
	}
}

func (f *Fake) repoJSON(r *repo) map[string]any {
	return map[string]any{
		"id": r.ID, "name": r.Name, "full_name": r.Owner + "/" + r.Name,
		"default_branch": f.defaultBranch(r), "owner": map[string]any{"login": r.Owner},
	}
}

func (f *Fake) serveUpload(w http.ResponseWriter, r *http.Request, body []byte) {
	q := r.URL.Query()
	id, _ := strconv.ParseInt(q.Get("repository_id"), 10, 64)
	if f.byID[id] == nil || q.Get("name") == "" || q.Get("content_type") == "" {
		fail(w, 404, "Not Found")
		return
	}
	url := fmt.Sprintf("https://github.invalid/user-attachments/assets/%d-%s", len(f.uploads)+1, q.Get("name"))
	f.uploads[url] = body
	writeJSON(w, 201, map[string]any{"url": url, "name": q.Get("name"), "content_type": q.Get("content_type")})
}

func (f *Fake) pullJSON(r *repo, p *pull) map[string]any {
	headRef, headRepo := p.Head, r.Owner+"/"+r.Name
	if o, b, ok := strings.Cut(p.Head, ":"); ok {
		headRef, headRepo = b, o+"/"+r.Name
	}
	headSHA := ""
	if headRepo == r.Owner+"/"+r.Name {
		headSHA = f.tip(r, headRef)
	}
	return map[string]any{
		"number": p.Number, "node_id": p.NodeID, "state": p.State, "draft": p.Draft,
		"title": p.Title, "body": p.Body, "merged": p.Merged,
		"html_url": fmt.Sprintf("https://github.invalid/%s/%s/pull/%d", r.Owner, r.Name, p.Number),
		"head":     map[string]any{"ref": headRef, "sha": headSHA, "repo": map[string]any{"full_name": headRepo}},
		"base":     map[string]any{"ref": p.Base, "sha": f.tip(r, p.Base)},
	}
}

func (f *Fake) serveRepo(w http.ResponseWriter, r *http.Request, rp *repo, rest string, body []byte) {
	var in map[string]any
	if len(body) > 0 {
		if err := json.Unmarshal(body, &in); err != nil {
			fail(w, 400, "Problems parsing JSON")
			return
		}
	}
	str := func(k string) (string, bool) { v, ok := in[k].(string); return v, ok }
	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	num := func(i int) int {
		if len(parts) <= i {
			return 0
		}
		n, _ := strconv.Atoi(parts[i])
		return n
	}
	switch {
	case rest == "" && r.Method == "GET":
		writeJSON(w, 200, f.repoJSON(rp))
	case len(parts) >= 2 && parts[0] == "branches" && r.Method == "GET":
		b := strings.Join(parts[1:], "/")
		sha := f.tip(rp, b)
		if sha == "" {
			fail(w, 404, "Branch not found")
			return
		}
		writeJSON(w, 200, map[string]any{"name": b, "commit": map[string]any{"sha": sha}})
	case rest == "/pulls" && r.Method == "POST":
		title, _ := str("title")
		head, _ := str("head")
		base, _ := str("base")
		bodyText, _ := str("body")
		draft, _ := in["draft"].(bool)
		headBranch := head
		if _, b, ok := strings.Cut(head, ":"); ok {
			headBranch = b
		}
		if title == "" || f.tip(rp, base) == "" || (!strings.Contains(head, ":") && f.tip(rp, headBranch) == "") {
			fail(w, 422, "Validation Failed")
			return
		}
		n := rp.Next
		rp.Next++
		p := &pull{Number: n, NodeID: fmt.Sprintf("PR_%d_%d", rp.ID, n), Title: title, Body: bodyText, State: "open", Draft: draft, Head: head, Base: base}
		rp.Pulls[n] = p
		rp.Issues[n] = &issue{Number: n, Title: title, Body: bodyText, State: "open"}
		writeJSON(w, 201, f.pullJSON(rp, p))
	case len(parts) == 2 && parts[0] == "pulls" && (r.Method == "GET" || r.Method == "PATCH"):
		p := rp.Pulls[num(1)]
		if p == nil {
			fail(w, 404, "Not Found")
			return
		}
		if r.Method == "PATCH" {
			if v, ok := str("title"); ok {
				p.Title = v
				rp.Issues[p.Number].Title = v
			}
			if v, ok := str("body"); ok {
				p.Body = v
				rp.Issues[p.Number].Body = v
			}
			if v, ok := str("base"); ok {
				if f.tip(rp, v) == "" {
					fail(w, 422, "Validation Failed")
					return
				}
				p.Base = v
			}
			if v, ok := str("state"); ok {
				p.State = v
			}
		}
		writeJSON(w, 200, f.pullJSON(rp, p))
	case len(parts) == 3 && parts[0] == "pulls" && parts[2] == "merge" && r.Method == "PUT":
		p := rp.Pulls[num(1)]
		if p == nil {
			fail(w, 404, "Not Found")
			return
		}
		if p.State != "open" || p.Merged {
			fail(w, 405, "Pull Request is not mergeable")
			return
		}
		pj := f.pullJSON(rp, p)
		if sha, _ := str("sha"); sha != "" && sha != pj["head"].(map[string]any)["sha"] {
			fail(w, 409, "Head branch was modified. Review and try the merge again.")
			return
		}
		p.Merged, p.State = true, "closed"
		p.MergeSHA = fmt.Sprintf("%040x", rp.ID*1000+int64(p.Number))
		writeJSON(w, 200, map[string]any{"sha": p.MergeSHA, "merged": true, "message": "Pull Request successfully merged"})
	case rest == "/issues" && r.Method == "POST":
		title, _ := str("title")
		if title == "" {
			fail(w, 422, "Validation Failed")
			return
		}
		bodyText, _ := str("body")
		n := rp.Next
		rp.Next++
		rp.Issues[n] = &issue{Number: n, Title: title, Body: bodyText, State: "open"}
		writeJSON(w, 201, f.issueJSON(rp, rp.Issues[n]))
	case len(parts) == 2 && parts[0] == "issues" && (r.Method == "GET" || r.Method == "PATCH"):
		i := rp.Issues[num(1)]
		if i == nil {
			fail(w, 404, "Not Found")
			return
		}
		if r.Method == "PATCH" {
			if v, ok := str("title"); ok {
				i.Title = v
			}
			if v, ok := str("body"); ok {
				i.Body = v
				if p := rp.Pulls[i.Number]; p != nil {
					p.Body = v
				}
			}
			if v, ok := str("state"); ok {
				i.State = v
			}
		}
		writeJSON(w, 200, f.issueJSON(rp, i))
	case len(parts) == 3 && parts[0] == "issues" && parts[2] == "comments" && r.Method == "POST":
		i := rp.Issues[num(1)]
		if i == nil {
			fail(w, 404, "Not Found")
			return
		}
		bodyText, _ := str("body")
		i.Comments = append(i.Comments, bodyText)
		writeJSON(w, 201, map[string]any{
			"id":       len(i.Comments),
			"body":     bodyText,
			"html_url": fmt.Sprintf("https://github.invalid/%s/%s/issues/%d#issuecomment-%d", rp.Owner, rp.Name, i.Number, len(i.Comments)),
		})
	default:
		fail(w, 404, "Not Found")
	}
}

func (f *Fake) issueJSON(r *repo, i *issue) map[string]any {
	m := map[string]any{
		"number": i.Number, "title": i.Title, "body": i.Body, "state": i.State,
		"html_url": fmt.Sprintf("https://github.invalid/%s/%s/issues/%d", r.Owner, r.Name, i.Number),
	}
	if r.Pulls[i.Number] != nil {
		m["pull_request"] = map[string]any{"url": "x"}
		m["html_url"] = fmt.Sprintf("https://github.invalid/%s/%s/pull/%d", r.Owner, r.Name, i.Number)
	}
	return m
}

func (f *Fake) serveGraphQL(w http.ResponseWriter, body []byte) {
	var q struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(body, &q); err != nil {
		fail(w, 400, "Problems parsing JSON")
		return
	}
	id, _ := q.Variables["id"].(string)
	var target *pull
	for _, r := range f.byID {
		for _, p := range r.Pulls {
			if p.NodeID == id {
				target = p
			}
		}
	}
	if target == nil {
		writeJSON(w, 200, map[string]any{"errors": []any{map[string]any{"message": "Could not resolve to a node with the global id of '" + id + "'"}}})
		return
	}
	switch {
	case strings.Contains(q.Query, "convertPullRequestToDraft"):
		target.Draft = true
	case strings.Contains(q.Query, "markPullRequestReadyForReview"):
		target.Draft = false
	default:
		writeJSON(w, 200, map[string]any{"errors": []any{map[string]any{"message": "unsupported"}}})
		return
	}
	writeJSON(w, 200, map[string]any{"data": map[string]any{"pr": map[string]any{"pullRequest": map[string]any{"isDraft": target.Draft}}}})
}
