package server

import (
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/langsjo/gh-gate/internal/api"
	"github.com/langsjo/gh-gate/internal/cli"
)

func (e *env) pullCreated() bool {
	for _, c := range e.fake.Calls() {
		if c.Method == "POST" && strings.HasSuffix(c.Path, "/pulls") {
			return true
		}
	}
	return false
}

// moveRemote points a branch of the fake GitHub repository at rev.
func (e *env) moveRemote(ref, rev string) {
	e.t.Helper()
	args := []string{"--git-dir", filepath.Join(e.root, "owner", "repo.git"), "update-ref"}
	if rev == "" {
		args = append(args, "-d", ref)
	} else {
		args = append(args, ref, rev)
	}
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		e.t.Fatalf("update-ref: %v %s", err, out)
	}
}

func TestPRCreatePushesHead(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	sha := commit(t, e.work, testName, testEmail, "f.txt", "f\n", "add f")
	id := e.submit("pr", "create", testRepo, "--push", "--title", "Add f")
	mustState(t, e, id, api.StatePending)
	r := e.request(id)
	if r.Payload.Ref != "refs/heads/feature" || r.Payload.Head != "feature" || *r.Payload.Base != "main" {
		t.Fatalf("payload %+v", r.Payload)
	}
	if r.Pinned.New != sha || r.Pinned.HeadSHA != sha || r.Pinned.BaseRef != "main" || r.Pinned.BaseSHA != e.remoteTip("refs/heads/main") ||
		len(r.Pinned.Commits) != 1 || r.Pinned.Base != e.remoteTip("refs/heads/main") {
		t.Fatalf("pinned %+v", r.Pinned)
	}
	page := e.page(id)
	for _, want := range []string{"Push head branch to", "Incoming commits (1)", "add f", "Net diff", "Create pull request", "(pushed on approval;"} {
		if !strings.Contains(page, want) {
			t.Errorf("request page lacks %q", want)
		}
	}
	// Grant builder pre-checks both push and pr-create for the head branch.
	if !strings.Contains(page, `value="push" data-action="push" checked`) || !strings.Contains(page, `value="pr-create" data-action="pr-create" checked`) {
		t.Error("grant builder did not pre-check push and pr-create")
	}
	if e.remoteTip("refs/heads/feature") != "" || e.pullCreated() {
		t.Fatal("acted before approval")
	}
	e.approve(id)
	code, out := e.wait(id)
	if code != 0 || !strings.Contains(out, "/pull/1") || !strings.Contains(out, sha) {
		t.Fatalf("wait: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/feature") != sha {
		t.Fatal("head not pushed")
	}
	if _, _, _, _, _, ok := e.fake.PullState(testRepo, 1); !ok {
		t.Fatal("PR not created")
	}
}

func TestPRCreatePushRefusals(t *testing.T) {
	e := newEnv(t)
	gate := func(args ...string) (int, string) {
		t.Helper()
		code, out, errs := e.gate(append(append([]string{"pr", "create", testRepo, "--title", "T"}, args...), e.fields...)...)
		return code, out + errs
	}
	commit(t, e.work, testName, testEmail, "m.txt", "m\n", "on main")
	if code, out := gate("--push"); code != cli.ExitRefused || !strings.Contains(out, "head and base are both main") {
		t.Fatalf("head == base: %d %s", code, out)
	}
	// Without --push, a head branch missing on GitHub is refused with a hint.
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	if code, out := gate(); code != cli.ExitRefused || !strings.Contains(out, "add --push") {
		t.Fatalf("unpushed head: %d %s", code, out)
	}
	if code, out := gate("--force"); code != api.ExitUsage || !strings.Contains(out, "--force applies only with --push") {
		t.Fatalf("--force without --push: %d %s", code, out)
	}
	if code, out := gate("--push", "--head", "nolocal"); code != api.ExitUsage || !strings.Contains(out, "no local branch nolocal") {
		t.Fatalf("missing local branch: %d %s", code, out)
	}
	if code, out := gate("--push", "--head", "someone:feature"); code != api.ExitUsage || !strings.Contains(out, "fork") {
		t.Fatalf("fork head: %d %s", code, out)
	}
	run(t, e.work, "git", "checkout", "-q", "--detach")
	if code, out := gate("--push"); code != api.ExitUsage || !strings.Contains(out, "not on a branch") {
		t.Fatalf("detached: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/main") == run(t, e.work, "git", "rev-parse", "HEAD") || e.remoteTip("refs/heads/feature") != "" || e.pullCreated() {
		t.Fatal("a refused request reached GitHub")
	}
}

func TestPRCreatePushFailureCreatesNoPR(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	e.pushBranch("feature")
	commit(t, e.work, testName, testEmail, "f2.txt", "2\n", "more")
	id := e.submit("pr", "create", testRepo, "--push", "--title", "T")
	if r := e.request(id); r.Pinned.Old == "" || len(r.Pinned.Commits) != 1 {
		t.Fatalf("pinned %+v", r.Pinned)
	}
	// The branch moves after the request was shown, so the lease fails.
	e.moveRemote("refs/heads/feature", e.remoteTip("refs/heads/main"))
	e.approve(id)
	code, out := e.wait(id)
	if code != api.ExitFailed || !strings.Contains(out, "no PR was created") {
		t.Fatalf("wait: %d %s", code, out)
	}
	if e.pullCreated() {
		t.Fatal("PR created after a failed push")
	}
}

func TestPRCreateFailureAfterPush(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	sha := commit(t, e.work, testName, testEmail, "f.txt", "f\n", "add f")
	id := e.submit("pr", "create", testRepo, "--push", "--title", "T", "--base", "other")
	// The base disappears before approval, so GitHub refuses the PR.
	e.moveRemote("refs/heads/other", "")
	e.approve(id)
	code, out := e.wait(id)
	if code != api.ExitFailed || !strings.Contains(out, "refs/heads/feature is at "+sha+", but creating the PR failed") {
		t.Fatalf("wait: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/feature") != sha {
		t.Fatal("head not pushed")
	}
}

func TestPRCreatePushGrants(t *testing.T) {
	e := newEnv(t)
	grant := func(args ...string) {
		t.Helper()
		id := e.submit(append([]string{"grant"}, append(args, "--for", "1h")...)...)
		if code := e.decide(id, "approve", url.Values{"duration": {"1h"}}); code != http.StatusSeeOther {
			t.Fatalf("approve grant: %d", code)
		}
		if code, out := e.wait(id); code != 0 {
			t.Fatalf("grant: %d %s", code, out)
		}
	}
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	commit(t, e.work, testName, testEmail, "f.txt", "f\n", "add f")

	// A pr-create grant alone does not cover the push.
	grant("pr-create", testRepo)
	id := e.submit("pr", "create", testRepo, "--push", "--title", "T")
	mustState(t, e, id, api.StatePending)
	if code := e.decide(id, "deny", url.Values{"reason": {"later"}}); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}

	// A push grant for the head branch alone does not cover the PR.
	other := e.newKey("other agent")
	e.key, other = other, e.key
	grant("push", testRepo+":feature")
	id = e.submit("pr", "create", testRepo, "--push", "--title", "T")
	mustState(t, e, id, api.StatePending)
	e.decide(id, "deny", nil)
	e.key = other

	// Both together do.
	grant("push", testRepo+":feature")
	code, out, errs := e.gate(append([]string{"pr", "create", testRepo, "--push", "--title", "T", "--wait"}, e.fields...)...)
	if code != 0 || !strings.Contains(out, "approved by grant #1") || !strings.Contains(out, "/pull/1") {
		t.Fatalf("granted: %d %s%s", code, out, errs)
	}
	evs, _ := e.srv.events(t.Context(), `event = 'approved' ORDER BY id DESC LIMIT 1`)
	if len(evs) != 1 || evs[0].Detail != "by grants #1 and #3" {
		t.Fatalf("approval event %+v", evs)
	}
}

func TestPRCreatePushRevision(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	commit(t, e.work, testName, testEmail, "f.txt", "f\n", "add f")
	id := e.submit("pr", "create", testRepo, "--push", "--title", "T")
	e.decide(id, "deny", url.Values{"reason": {"typo"}})
	run(t, e.work, "git", "commit", "-q", "--amend", "-m", "add f, fixed")
	rev := e.submit("pr", "create", testRepo, "--push", "--title", "T2", "--revises", fmt.Sprint(id))
	page := e.page(rev)
	for _, want := range []string{"Range-diff against", "add f, fixed", "-T", "+T2"} {
		if !strings.Contains(page, want) {
			t.Errorf("revision page lacks %q", want)
		}
	}
}

func TestPRCreateHeadForms(t *testing.T) {
	e := newEnv(t)
	// --head with --push pushes that local branch, whatever is checked out.
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	sha := commit(t, e.work, testName, testEmail, "f.txt", "f\n", "add f")
	run(t, e.work, "git", "checkout", "-q", "main")
	id := e.submit("pr", "create", testRepo, "--head", "feature", "--push", "--title", "T")
	if r := e.request(id); r.Payload.Ref != "refs/heads/feature" || r.Pinned.New != sha {
		t.Fatalf("request %+v %+v", r.Payload, r.Pinned)
	}
	e.approve(id)
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}

	// Without --push, the head defaults to the current branch and nothing is
	// pushed.
	run(t, e.work, "git", "checkout", "-q", "-b", "second")
	e.pushBranch("second")
	commit(t, e.work, testName, testEmail, "local.txt", "x\n", "local only")
	id = e.submit("pr", "create", testRepo, "--title", "Second")
	r := e.request(id)
	if r.Payload.Head != "second" || r.Payload.Ref != "" || r.State != api.StatePending || r.Pinned.HeadSHA != e.remoteTip("refs/heads/second") {
		t.Fatalf("request %s %+v %+v", r.State, r.Payload, r.Pinned)
	}
}

func TestPRCreateHeadWithSameNamedTag(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	commit(t, e.work, testName, testEmail, "f.txt", "f\n", "add f")
	run(t, e.work, "git", "tag", "feature")
	id := e.submit("pr", "create", testRepo, "--push", "--title", "T")
	if r := e.request(id); r.Payload.Head != "feature" || r.Payload.Ref != "refs/heads/feature" {
		t.Fatalf("payload %+v", r.Payload)
	}
}
