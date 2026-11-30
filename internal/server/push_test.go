package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/langsjo/gh-gate/internal/api"
)

func TestPushApprove(t *testing.T) {
	e := newEnv(t)
	sha := commit(t, e.work, testName, testEmail, "a.txt", "a\n", "add a")
	id := e.submit("push", testRepo, "HEAD:main")
	mustState(t, e, id, api.StatePending)
	r := e.request(id)
	if r.Pinned.New != sha || r.Pinned.Force || r.Pinned.Delete || len(r.Pinned.Commits) != 1 || r.Pinned.Commits[0] != sha {
		t.Fatalf("pinned %+v", r.Pinned)
	}
	page := e.page(id)
	for _, want := range []string{"add a", "+a", "Incoming commits (1)", "Net diff", "Written by the agent (untrusted)",
		`<details class="diff-file" open>`, `<span class="diff-file-path">a.txt</span><span class="diff-file-tag">added</span>`} {
		if !strings.Contains(page, want) {
			t.Errorf("request page lacks %q", want)
		}
	}
	if e.remoteTip("refs/heads/main") == sha {
		t.Fatal("pushed before approval")
	}
	e.approve(id)
	code, out := e.wait(id)
	if code != 0 || !strings.Contains(out, sha) {
		t.Fatalf("wait: %d %s", code, out)
	}
	if got := e.remoteTip("refs/heads/main"); got != sha {
		t.Fatalf("main at %s, want %s", got, sha)
	}
	// The push leaves no remote, config or refs in the agent's repository.
	if refs := run(t, e.work, "git", "for-each-ref", "--format=%(refname)"); strings.Contains(refs, "gh-gate") {
		t.Fatalf("agent repo has gate refs: %s", refs)
	}
	if cfg := run(t, e.work, "git", "config", "--list", "--local"); strings.Contains(cfg, e.api.URL) {
		t.Fatalf("agent config mentions the gate: %s", cfg)
	}
}

func TestPushWaitFlagAndLargePack(t *testing.T) {
	e := newEnv(t)
	// Incompressible and over git's default 1 MiB http.postBuffer, so the
	// pack is sent with chunked transfer encoding.
	big := make([]byte, 3<<20)
	rand.Read(big)
	os.WriteFile(filepath.Join(e.work, "big.bin"), big, 0o644)
	run(t, e.work, "git", "add", "big.bin")
	run(t, e.work, "git", "commit", "-q", "-m", "big")
	sha := run(t, e.work, "git", "rev-parse", "HEAD")
	done := make(chan struct{})
	var code int
	var out string
	go func() {
		defer close(done)
		var errs string
		code, out, errs = e.gate(append([]string{"push", testRepo, "HEAD:feature", "--wait"}, e.fields...)...)
		out += errs
	}()
	id := e.awaitPending(done, func() string { return out })
	e.approve(id)
	<-done
	if code != 0 || e.remoteTip("refs/heads/feature") != sha {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestAdvertisementDisclosesOnlyTarget(t *testing.T) {
	e := newEnv(t)
	main := e.remoteTip("refs/heads/main")
	others := map[string]string{
		"main":        main,
		"other":       e.remoteTip("refs/heads/other"),
		"tag object":  e.remoteTip("refs/tags/v0.1"),
		"tag peeled":  e.remoteTip("refs/tags/v0.1^{}"),
		"main parent": e.remoteTip("refs/heads/main~1"),
	}
	// want lists the only known OIDs the advertisement may and must contain.
	check := func(ref string, bases []string, want ...string) {
		t.Helper()
		var body bytes.Buffer
		json.NewEncoder(&body).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo, Bases: bases,
			Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: ref}})
		resp, err := e.http.Post(e.api.URL+"/api/requests", "application/json", &body)
		if err != nil {
			t.Fatal(err)
		}
		var r api.Request
		json.NewDecoder(resp.Body).Decode(&r)
		resp.Body.Close()
		if r.State != api.StateReserved {
			t.Fatalf("not reserved: %+v", r)
		}
		adv, err := e.http.Get(e.api.URL + r.PushURL + "/info/refs?service=git-receive-pack")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(adv.Body)
		adv.Body.Close()
		if adv.StatusCode != 200 {
			t.Fatalf("advertisement: %s %s", adv.Status, data)
		}
		for name, oid := range others {
			if !slices.Contains(want, oid) && bytes.Contains(data, []byte(oid)) {
				t.Errorf("advertisement for %s discloses %s (%s):\n%s", ref, name, oid, data)
			}
		}
		for _, oid := range want {
			if !bytes.Contains(data, []byte(oid)) {
				t.Errorf("advertisement for %s lacks %s:\n%s", ref, oid, data)
			}
		}
		if bytes.Contains(data, []byte(".have")) {
			t.Errorf("advertisement has .have lines:\n%s", data)
		}
		// Upload-pack and dumb HTTP are not served.
		for _, path := range []string{"/info/refs?service=git-upload-pack", "/info/refs", "/HEAD", "/objects/info/packs"} {
			resp, err := e.http.Get(e.api.URL + r.PushURL + path)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode == 200 {
				t.Errorf("%s served with 200", path)
			}
		}
		resp, err = e.http.Post(e.api.URL+r.PushURL+"/git-upload-pack", "application/x-git-upload-pack-request", strings.NewReader("0000"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Error("git-upload-pack served")
		}
	}
	check("refs/heads/main", nil, main)
	check("refs/heads/new-branch", nil)
	// A new branch is seeded with the newest candidate base GitHub has.
	unknown := strings.Repeat("ab", 20)
	check("refs/heads/new-branch", []string{unknown, others["main parent"], others["tag peeled"]}, others["main parent"])
	// Candidates that are not commits are not seeded.
	check("refs/heads/new-branch", []string{others["tag object"]})
}

func TestPushRefusedWithoutForceWhenNotFastForward(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "side", "origin/main~1")
	commit(t, e.work, testName, testEmail, "b.txt", "b\n", "diverge")
	code, out, errs := e.gate(append([]string{"push", testRepo, "HEAD:main"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "not an ancestor") {
		t.Fatalf("exit %d: %s %s", code, out, errs)
	}
	rows, _ := e.srv.listRequests(t.Context(), `1`)
	if len(rows) != 1 || rows[0].State != api.StateCancelled {
		t.Fatalf("reservation not cancelled: %+v", rows[0].State)
	}
}

const cliRefused = 65

func TestPushIdentityRefused(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, "Agent Account", "agent@example.com", "c.txt", "c\n", "wrong identity")
	code, _, errs := e.gate(append([]string{"push", testRepo, "HEAD:main"}, e.fields...)...)
	if code != cliRefused {
		t.Fatalf("exit %d: %s", code, errs)
	}
	for _, want := range []string{"must be authored and committed by Gate Owner <owner@example.com>", "author is Agent Account <agent@example.com>",
		"--reset-author", `git -c user.name="Gate Owner" -c user.email="owner@example.com"`} {
		if !strings.Contains(errs, want) {
			t.Errorf("output lacks %q:\n%s", want, errs)
		}
	}
	// Existing history by others is fine on a new branch.
	run(t, e.work, "git", "reset", "-q", "--hard", "origin/main")
	sha := commit(t, e.work, testName, testEmail, "d.txt", "d\n", "right identity")
	id := e.submit("push", testRepo, "HEAD:topic")
	if c := e.request(id).Pinned.Commits; len(c) != 1 || c[0] != sha {
		t.Fatalf("incoming commits %v", c)
	}
}

func TestReservationReplacementRefused(t *testing.T) {
	e := newEnv(t, trustLocal)
	first := commit(t, e.work, testName, testEmail, "e.txt", "e\n", "first")
	a := e.proxy("", e.key)
	b := e.proxy("", e.newKey("other agent"))
	code, out, errs := e.gateURL(a.URL, append([]string{"push", testRepo, "HEAD:main"}, e.fields...)...)
	if code != 0 {
		t.Fatalf("push: %d %s %s", code, out, errs)
	}
	var id int64
	fmt.Sscanf(out, "request #%d", &id)
	pushURL := fmt.Sprintf("%s/r/%d/%s.git", a.URL, id, testRepo)
	second := commit(t, e.work, testName, testEmail, "e.txt", "e2\n", "second")
	gitPush := func(url, spec string) (string, error) {
		cmd := exec.Command("git", "push", url, spec)
		cmd.Dir = e.work
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// After finalizing, the reservation accepts nothing.
	if out, err := gitPush(pushURL, fmt.Sprintf("+%s:refs/gh-gate/%d", second, id)); err == nil {
		t.Fatalf("replacement accepted: %s", out)
	}
	if got := e.request(id).Pinned.New; got != first {
		t.Fatalf("pinned %s, want %s", got, first)
	}

	// A fresh reservation: other callers cannot use it, and only one
	// creation of the reserved ref is accepted.
	var body bytes.Buffer
	json.NewEncoder(&body).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo,
		Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: "refs/heads/x"}})
	resp, err := http.Post(a.URL+"/api/requests", "application/json", &body)
	if err != nil {
		t.Fatal(err)
	}
	var r api.Request
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	if out, err := gitPush(b.URL+r.PushURL, fmt.Sprintf("%s:refs/gh-gate/%d", second, r.ID)); err == nil || !strings.Contains(out, "404") {
		t.Fatalf("other caller accepted: %v %s", err, out)
	}
	if resp, _ := http.Get(b.URL + r.PushURL + "/info/refs?service=git-receive-pack"); resp.StatusCode != 404 {
		t.Fatalf("other caller got discovery: %s", resp.Status)
	}
	if out, err := gitPush(a.URL+r.PushURL, fmt.Sprintf("%s:refs/heads/x", second)); err == nil || !strings.Contains(out, "only accepts") {
		t.Fatalf("other ref accepted: %v %s", err, out)
	}
	if out, err := gitPush(a.URL+r.PushURL, fmt.Sprintf("%s:refs/gh-gate/%d", second, r.ID)); err != nil {
		t.Fatalf("upload refused: %v %s", err, out)
	}
	if out, err := gitPush(a.URL+r.PushURL, fmt.Sprintf("+%s:refs/gh-gate/%d", first, r.ID)); err == nil {
		t.Fatalf("second upload accepted: %s", out)
	}
	if got := e.request(r.ID); got.State != api.StatePending || got.Pinned.New != second {
		t.Fatalf("reservation %s %s", got.State, got.Pinned.New)
	}
}

func TestForceWithLease(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, testName, testEmail, "f.txt", "f\n", "mine")
	id := e.submit("push", testRepo, "HEAD:main")
	// The target moves after the request was made.
	other := t.TempDir()
	run(t, other, "git", "clone", "-q", filepath.Join(e.root, "owner", "repo.git"), ".")
	moved := commit(t, other, "Someone Else", "else@example.com", "g.txt", "g\n", "concurrent")
	run(t, other, "git", "push", "-q", "origin", "HEAD:main")
	e.approve(id)
	code, out := e.wait(id)
	if code != api.ExitFailed || !strings.Contains(out, "stale info") {
		t.Fatalf("wait: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/main") != moved {
		t.Fatal("lease did not protect the moved target")
	}

	// A forced update displaces commits and leases against the shown tip.
	run(t, e.work, "git", "fetch", "-q", "origin")
	run(t, e.work, "git", "reset", "-q", "--hard", "origin/main~2")
	forced := commit(t, e.work, testName, testEmail, "h.txt", "h\n", "rewrite")
	id = e.submit("push", testRepo, "HEAD:main", "--force")
	r := e.request(id)
	if !r.Pinned.Force || len(r.Pinned.Displaced) != 2 || r.Pinned.Old != moved {
		t.Fatalf("pinned %+v", r.Pinned)
	}
	if page := e.page(id); !strings.Contains(page, "Force update") || !strings.Contains(page, "Displaced commits (2)") || !strings.Contains(page, `<pre class="commit-stat">`) || !strings.Contains(page, " g.txt | 1 +") {
		t.Fatal("force banner or displaced commits missing")
	}
	e.approve(id)
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/main") != forced {
		t.Fatal("forced push did not land")
	}

	// A rollback of the target after the request also fails the lease.
	newer := commit(t, e.work, testName, testEmail, "i.txt", "i\n", "newer")
	id = e.submit("push", testRepo, "HEAD:main")
	run(t, other, "git", "fetch", "-q", "origin")
	run(t, other, "git", "push", "-q", "--force", "origin", forced+"~1:refs/heads/main")
	e.approve(id)
	if code, _ := e.wait(id); code != api.ExitFailed {
		t.Fatalf("rollback: exit %d", code)
	}
	if e.remoteTip("refs/heads/main") == newer {
		t.Fatal("push landed after rollback")
	}
}

func TestPushNoop(t *testing.T) {
	e := newEnv(t)
	sha := commit(t, e.work, testName, testEmail, "j.txt", "j\n", "j")
	id := e.submit("push", testRepo, "HEAD:main")
	run(t, e.work, "git", "push", "-q", "origin", "HEAD:main")
	e.approve(id)
	code, out := e.wait(id)
	if code != 0 || !strings.Contains(out, "noop") {
		t.Fatalf("wait: %d %s", code, out)
	}
	mustState(t, e, id, api.StateNoop)
	if e.remoteTip("refs/heads/main") != sha {
		t.Fatal("tip changed")
	}
}

func TestPushDeleteTagAndWorkflows(t *testing.T) {
	e := newEnv(t)
	// Deletion: no upload, the old tip is pinned.
	id := e.submit("push", testRepo, ":other")
	r := e.request(id)
	if !r.Pinned.Delete || r.Pinned.Old == "" || r.State != api.StatePending {
		t.Fatalf("delete request %+v", r)
	}
	if !strings.Contains(e.page(id), "Deletes refs/heads/other") {
		t.Fatal("deletion banner missing")
	}
	e.approve(id)
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("delete: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/other") != "" {
		t.Fatal("branch not deleted")
	}

	// Annotated tag: the tag object is preserved.
	commit(t, e.work, testName, testEmail, ".github/workflows/ci.yml", "on: push\n", "add workflow")
	run(t, e.work, "git", "tag", "-a", "-m", "signed-ish", "v1.0")
	tagObj := run(t, e.work, "git", "rev-parse", "v1.0")
	id = e.submit("push", testRepo, "v1.0:v1.0")
	r = e.request(id)
	if r.Payload.Ref != "refs/tags/v1.0" || r.Pinned.New != tagObj || !r.Pinned.Tag || !r.Pinned.Workflows {
		t.Fatalf("tag request %+v %+v", r.Payload, r.Pinned)
	}
	page := e.page(id)
	if !strings.Contains(page, "Changes under .github/workflows/") || !strings.Contains(page, "<div class=\"banner\">Tag</div>") {
		t.Fatal("tag/workflow banners missing")
	}
	if !strings.Contains(page, "signed-ish") {
		t.Fatal("tag message not shown")
	}
	e.approve(id)
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("tag: %d %s", code, out)
	}
	if e.remoteTip("refs/tags/v1.0") != tagObj {
		t.Fatal("tag object not preserved")
	}

	// A tag object by another identity is refused.
	run(t, e.work, "git", "-c", "user.name=Other", "-c", "user.email=o@example.com", "tag", "-a", "-m", "x", "v2.0")
	code, _, errs := e.gate(append([]string{"push", testRepo, "v2.0:v2.0"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "tagger is Other <o@example.com>") {
		t.Fatalf("foreign tagger: %d %s", code, errs)
	}
}

func TestPushOverHTTPGitHost(t *testing.T) {
	e := newEnv(t)
	e.stop()
	e.cfg.GitHubGit = e.gh.URL + "/git"
	e.start()
	sha := commit(t, e.work, testName, testEmail, "http.txt", "h\n", "over http")
	id := e.submit("push", testRepo, "HEAD:main")
	e.approve(id)
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/main") != sha {
		t.Fatal("push over HTTP did not land")
	}
	sawGit := false
	for _, c := range e.fake.Calls() {
		if strings.HasPrefix(c.Path, "/git/owner/repo.git/") {
			sawGit = true
		}
	}
	if !sawGit {
		t.Fatal("git host not used")
	}
}

func TestNewRefUploadsIncrementally(t *testing.T) {
	e := newEnv(t)
	// GitHub's history holds a large incompressible blob.
	big := make([]byte, 2<<20)
	rand.Read(big)
	os.WriteFile(filepath.Join(e.work, "blob.bin"), big, 0o644)
	run(t, e.work, "git", "add", "blob.bin")
	run(t, e.work, "git", "commit", "-q", "-m", "large blob")
	run(t, e.work, "git", "push", "-q", "origin", "HEAD:main")

	var uploaded atomic.Int64
	handler := e.srv.APIHandler()
	counter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			r.Body = countingReader{r.Body, &uploaded}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(counter.Close)

	push := func(spec string) int64 {
		t.Helper()
		uploaded.Store(0)
		code, out, errs := e.gateURL(counter.URL, append([]string{"push", testRepo, spec}, e.fields...)...)
		if code != 0 {
			t.Fatalf("push %s: %d %s %s", spec, code, out, errs)
		}
		if n := uploaded.Load(); n == 0 || n > 64<<10 {
			t.Fatalf("push %s uploaded %d bytes", spec, n)
		}
		var id int64
		fmt.Sscanf(out, "request #%d", &id)
		return id
	}

	sha := commit(t, e.work, testName, testEmail, "small.txt", "small\n", "small change")
	id := push("HEAD:new-branch")
	if c := e.request(id).Pinned.Commits; len(c) != 1 || c[0] != sha {
		t.Fatalf("incoming %v", c)
	}
	e.approve(id)
	if code, out := e.wait(id); code != 0 || e.remoteTip("refs/heads/new-branch") != sha {
		t.Fatalf("new branch: %d %s", code, out)
	}

	run(t, e.work, "git", "tag", "-a", "-m", "release", "v9")
	tagObj := run(t, e.work, "git", "rev-parse", "v9")
	id = push("v9:v9")
	e.approve(id)
	if code, out := e.wait(id); code != 0 || e.remoteTip("refs/tags/v9") != tagObj {
		t.Fatalf("tag: %d %s", code, out)
	}
}

type countingReader struct {
	r io.ReadCloser
	n *atomic.Int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func (c countingReader) Close() error { return c.r.Close() }

func TestReceiveRepoAppearsConfigured(t *testing.T) {
	e := newEnv(t)
	if err := e.srv.refreshCache(t.Context(), e.fake.RepoID(testRepo), testRepo); err != nil {
		t.Fatal(err)
	}
	const id = 9999
	dir := e.srv.receiveDir(id)
	stop := make(chan struct{})
	bad := make(chan string, 1)
	go func() {
		for {
			select {
			case <-stop:
				close(bad)
				return
			default:
			}
			if _, err := os.Stat(dir); err == nil {
				cfg, _ := os.ReadFile(filepath.Join(dir, "config"))
				if !strings.Contains(string(cfg), "hooksPath") || !strings.Contains(string(cfg), "email") {
					bad <- string(cfg)
					return
				}
			}
		}
	}()
	err := e.srv.seedReceive(t.Context(), receiveSettings{ID: id, Ref: "refs/heads/x", Cache: e.srv.cacheDir(e.fake.RepoID(testRepo))})
	close(stop)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, ok := <-bad; ok {
		t.Fatalf("served path visible before it was configured:\n%s", cfg)
	}

	// A reservation whose receive repository is not in place is not served.
	var body bytes.Buffer
	json.NewEncoder(&body).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo,
		Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: "refs/heads/y"}})
	resp, err := e.http.Post(e.api.URL+"/api/requests", "application/json", &body)
	if err != nil {
		t.Fatal(err)
	}
	var r api.Request
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	os.RemoveAll(e.srv.receiveDir(r.ID))
	if resp, _ := e.http.Get(e.api.URL + r.PushURL + "/info/refs?service=git-receive-pack"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("missing receive repository: %s", resp.Status)
	}
}

func TestWorkflowDetection(t *testing.T) {
	e := newEnv(t)
	// A symlink in place of the workflow directory.
	os.MkdirAll(filepath.Join(e.work, ".github"), 0o755)
	if err := os.Symlink("../docs", filepath.Join(e.work, ".github", "workflows")); err != nil {
		t.Fatal(err)
	}
	run(t, e.work, "git", "add", ".github/workflows")
	run(t, e.work, "git", "commit", "-q", "-m", "link workflows")
	if id := e.submit("push", testRepo, "HEAD:link"); !e.request(id).Pinned.Workflows {
		t.Error(".github/workflows symlink not flagged")
	}
	run(t, e.work, "git", "reset", "-q", "--hard", "origin/main")

	// A name git quotes in its output.
	commit(t, e.work, testName, testEmail, ".github/workflows/we\"ird.yml", "on: push\n", "quoted workflow")
	id := e.submit("push", testRepo, "HEAD:topic")
	if !e.request(id).Pinned.Workflows {
		t.Error("quoted workflow path not flagged")
	}

	// A workflow renamed out of the directory by the net diff of a force
	// push whose incoming commit does not touch the directory.
	run(t, e.work, "git", "reset", "-q", "--hard", "origin/main")
	commit(t, e.work, "Someone Else", "else@example.com", ".github/workflows/ci.yml", "on: push\njobs: {}\n", "add ci")
	run(t, e.work, "git", "push", "-q", "origin", "HEAD:main")
	run(t, e.work, "git", "reset", "-q", "--hard", "HEAD~1")
	commit(t, e.work, testName, testEmail, "old-ci.yml", "on: push\njobs: {}\n", "keep a copy")
	id = e.submit("push", testRepo, "HEAD:main", "--force")
	r := e.request(id)
	if !r.Pinned.Force || len(r.Pinned.Commits) != 1 {
		t.Fatalf("pinned %+v", r.Pinned)
	}
	if !r.Pinned.Workflows {
		t.Error("workflow renamed out of the directory not flagged")
	}
}

func TestIncomingUsesLiveCache(t *testing.T) {
	e := newEnv(t)
	var body bytes.Buffer
	json.NewEncoder(&body).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo,
		Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: "refs/heads/topic"}})
	resp, err := e.http.Post(e.api.URL+"/api/requests", "application/json", &body)
	if err != nil {
		t.Fatal(err)
	}
	var r api.Request
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()

	// Upstream advances after the reservation was seeded; the agent only
	// has the first of the two new commits.
	other := t.TempDir()
	run(t, other, "git", "clone", "-q", filepath.Join(e.root, "owner", "repo.git"), ".")
	x := commit(t, other, "Someone Else", "else@example.com", "x.txt", "x\n", "upstream x")
	run(t, other, "git", "push", "-q", "origin", "HEAD:main")
	run(t, e.work, "git", "fetch", "-q", "origin")
	commit(t, other, "Someone Else", "else@example.com", "t.txt", "t\n", "upstream t")
	run(t, other, "git", "push", "-q", "origin", "HEAD:main")
	repoID := e.fake.RepoID(testRepo)
	l := lockFor(&e.srv.repoLocks, repoID)
	l.Lock()
	err = e.srv.refreshCache(t.Context(), repoID, testRepo)
	l.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	run(t, e.work, "git", "checkout", "-q", x)
	a := commit(t, e.work, testName, testEmail, "a.txt", "a\n", "mine on x")
	cmd := exec.Command("git", "-c", "http.extraHeader=Authorization: Bearer "+e.key, "push", e.api.URL+r.PushURL, fmt.Sprintf("%s:refs/gh-gate/%d", a, r.ID))
	cmd.Dir = e.work
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("push refused: %v\n%s", err, out)
	}
	if c := e.request(r.ID).Pinned.Commits; len(c) != 1 || c[0] != a {
		t.Fatalf("incoming %v, want only %s", c, a)
	}
}

func TestFinalizeRevalidatesIdentity(t *testing.T) {
	e := newEnv(t)
	other := t.TempDir()
	run(t, other, "git", "clone", "-q", filepath.Join(e.root, "owner", "repo.git"), ".")
	base := strings.TrimSpace(run(t, other, "git", "rev-parse", "HEAD"))
	commit(t, other, "Someone Else", "else@example.com", "x.txt", "x\n", "upstream x")
	run(t, other, "git", "push", "-q", "origin", "HEAD:main")
	run(t, e.work, "git", "pull", "-q", "origin", "main")
	commit(t, e.work, testName, testEmail, "a.txt", "a\n", "mine on x")
	id := e.submit("push", testRepo, "HEAD:topic")
	r := e.request(id)
	if r.State != api.StatePending || len(r.Pinned.Commits) != 1 {
		t.Fatalf("request %s %v", r.State, r.Pinned.Commits)
	}

	// Upstream drops the other author's commit before finalization reads
	// the cache; it would join the pinned set without an identity check.
	run(t, other, "git", "push", "-q", "--force", "origin", base+":main")
	repoID := e.fake.RepoID(testRepo)
	l := lockFor(&e.srv.repoLocks, repoID)
	l.Lock()
	err := e.srv.refreshCache(t.Context(), repoID, testRepo)
	l.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var ie *identityError
	_, err = e.srv.analyzePush(t.Context(), id, repoID, "refs/heads/topic", "", r.Pinned.New, "")
	if !errors.As(err, &ie) || !strings.Contains(err.Error(), "else@example.com") {
		t.Fatalf("analyze after upstream rewrite: %v", err)
	}
}

func TestPaddedCommitIdentity(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.CommitName, c.CommitEmail = " "+testName+" ", " "+testEmail+"\n" })
	commit(t, e.work, testName, testEmail, "p.txt", "p\n", "padded config")
	id := e.submit("push", testRepo, "HEAD:topic")
	if r := e.request(id); r.State != api.StatePending {
		t.Fatalf("state %s: %s", r.State, r.Result.Error)
	}
}

func TestRevokedKeyCannotUpload(t *testing.T) {
	e := newEnv(t)
	var body bytes.Buffer
	json.NewEncoder(&body).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo,
		Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: "refs/heads/x"}})
	resp, err := e.http.Post(e.api.URL+"/api/requests", "application/json", &body)
	if err != nil {
		t.Fatal(err)
	}
	var r api.Request
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	if err := e.srv.revokeKey(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if resp, _ := e.http.Get(e.api.URL + r.PushURL + "/info/refs?service=git-receive-pack"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoked key got discovery: %s", resp.Status)
	}
}

func TestParseUpdates(t *testing.T) {
	z := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	got, err := parseUpdates(strings.NewReader(z + " " + a + " refs/gh-gate/1\n"))
	if err != nil || len(got) != 1 || got[0][2] != "refs/gh-gate/1" {
		t.Fatalf("valid input: %v %v", got, err)
	}
	// A ref name with non-ASCII whitespace is one field, and a line that
	// does not split into three fields is refused rather than skipped.
	got, err = parseUpdates(strings.NewReader(z + " " + a + " refs/heads/a\u00a0b\n"))
	if err != nil || len(got) != 1 || got[0][2] != "refs/heads/a\u00a0b" {
		t.Fatalf("non-ASCII whitespace: %v %v", got, err)
	}
	for _, in := range []string{z + " " + a + "\n", z + "  " + a + " refs/x\n", "\n"} {
		if _, err := parseUpdates(strings.NewReader(in)); err == nil {
			t.Errorf("malformed %q accepted", in)
		}
	}
}

func TestCraftedTagIdentity(t *testing.T) {
	e := newEnv(t)
	head := run(t, e.work, "git", "rev-parse", "HEAD")
	// extra holds headers after the tagger lines.
	var extra string
	mktag := func(name, target, typ string, taggers ...string) {
		t.Helper()
		var b strings.Builder
		fmt.Fprintf(&b, "object %s\ntype %s\ntag %s\n", target, typ, name)
		for _, who := range taggers {
			fmt.Fprintf(&b, "tagger %s 1700000000 +0000\n", who)
		}
		b.WriteString(extra)
		b.WriteString("\nmessage\n")
		cmd := exec.Command("git", "hash-object", "-t", "tag", "-w", "--stdin")
		cmd.Dir = e.work
		cmd.Stdin = strings.NewReader(b.String())
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("hash-object: %v", err)
		}
		run(t, e.work, "git", "update-ref", "refs/tags/"+name, strings.TrimSpace(string(out)))
	}
	owner := testName + " <" + testEmail + ">"

	// Readers take the first of several tagger headers; the check must not
	// accept a later matching one.
	mktag("dup", head, "commit", "Evil <evil@example.com>", owner)
	code, _, errs := e.gate(append([]string{"push", testRepo, "dup:dup"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "given 2 times") {
		t.Fatalf("duplicate tagger: %d %s", code, errs)
	}

	// A tag of a tag would publish an unchecked inner tag object.
	mktag("inner", head, "commit", "Evil <evil@example.com>")
	inner := run(t, e.work, "git", "rev-parse", "refs/tags/inner")
	mktag("outer", inner, "tag", owner)
	code, _, errs = e.gate(append([]string{"push", testRepo, "outer:outer"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "must be one commit") {
		t.Fatalf("nested tag: %d %s", code, errs)
	}
	// Tag objects are read whole, so their size is bounded.
	msg := filepath.Join(t.TempDir(), "msg")
	os.WriteFile(msg, []byte(strings.Repeat("x\n", maxTagBytes/2+1)), 0o644)
	run(t, e.work, "git", "tag", "-a", "-F", msg, "huge")
	code, _, errs = e.gate(append([]string{"push", testRepo, "huge:huge"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "at most") {
		t.Fatalf("huge tag: %d %s", code, errs)
	}
	// A trailing type header does not hide the tagged tag.
	extra = "type commit\n"
	mktag("trailing", inner, "tag", owner)
	code, _, errs = e.gate(append([]string{"push", testRepo, "trailing:trailing"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "must be one commit") {
		t.Fatalf("trailing type header: %d %s", code, errs)
	}
}

func TestFinalizeFailureIsTerminal(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, testName, testEmail, "f.txt", "f\n", "finalize")
	id := e.submit("push", testRepo, "HEAD:topic")
	// Put the upload back into the reserved state and make analysis fail.
	if _, err := e.srv.db.Exec(`UPDATE requests SET state = ? WHERE id = ?`, api.StateReserved, id); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(e.srv.cacheDir(e.request(id).RepoID))
	if err := e.srv.finalizePush(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	mustState(t, e, id, api.StateFailed)
	code, out := e.wait(id)
	if code == 0 || !strings.Contains(out, fmt.Sprintf("request #%d failed: analyze push", id)) || strings.Contains(out, "approved") {
		t.Fatalf("wait: %d %s", code, out)
	}
}
