package server

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

func (e *env) grantCount() int {
	var n int
	e.srv.db.QueryRow(`SELECT count(*) FROM grants`).Scan(&n)
	return n
}

func TestGrantFromRequestPage(t *testing.T) {
	e := newEnv(t, trustLocal)
	agent := e.proxy("", e.key)
	other := e.proxy("", e.newKey("other agent"))
	push := func(u string, extra ...string) (int64, int, string) {
		t.Helper()
		code, out, errs := e.gateURL(u, append(append([]string{"push", testRepo, "HEAD:topic"}, extra...), e.fields...)...)
		var id int64
		fmt.Sscanf(out, "request #%d", &id)
		return id, code, out + errs
	}

	commit(t, e.work, testName, testEmail, "g1", "1\n", "g1")
	id, _, _ := push(agent.URL)
	page := e.page(id)
	if !strings.Contains(page, `value="push" data-action="push" checked`) || !strings.Contains(page, `name="grant_branch" value="topic"`) {
		t.Fatal("grant builder defaults not shown")
	}
	if code := e.decide(id, "approve", url.Values{"grant": {"on"}, "duration": {"1h"}, "bind_thread": {"on"}}); code != http.StatusSeeOther {
		t.Fatalf("approve with grant: %d", code)
	}
	if code, out, errs := e.gateURL(agent.URL, "wait", fmt.Sprint(id)); code != 0 {
		t.Fatalf("first push: %s %s", out, errs)
	}
	if e.grantCount() != 1 {
		t.Fatal("grant not created")
	}

	// A fast-forward from the same requester runs under the grant.
	sha := commit(t, e.work, testName, testEmail, "g2", "2\n", "g2")
	id, code, out := push(agent.URL, "--wait")
	if code != 0 || !strings.Contains(out, "approved by grant #1") || e.remoteTip("refs/heads/topic") != sha {
		t.Fatalf("granted push: %d %s", code, out)
	}
	if e.request(id).DecidedBy != "grant" {
		t.Fatal("not recorded as granted")
	}

	// Other requester: not covered.
	commit(t, e.work, testName, testEmail, "g3", "3\n", "g3")
	id, _, _ = push(other.URL)
	mustState(t, e, id, api.StatePending)
	e.decide(id, "deny", nil)

	// Other thread: not covered by the binding.
	saved := e.fields
	e.fields = []string{"--thread", "t-2", "--project", "proj", "--why", "testing", "--model", "test-model"}
	id, _, _ = push(agent.URL)
	mustState(t, e, id, api.StatePending)
	e.decide(id, "deny", nil)
	e.fields = saved

	// Workflow change: needs the opt-in.
	commit(t, e.work, testName, testEmail, ".github/workflows/x.yml", "on: push\n", "wf")
	id, _, _ = push(agent.URL)
	mustState(t, e, id, api.StatePending)
	e.decide(id, "deny", nil)
	run(t, e.work, "git", "reset", "-q", "--hard", "HEAD~1")

	// Force push: needs the opt-in.
	run(t, e.work, "git", "reset", "-q", "--hard", "HEAD~2")
	commit(t, e.work, testName, testEmail, "g4", "4\n", "rewrite")
	id, _, _ = push(agent.URL, "--force")
	if !e.request(id).Pinned.Force {
		t.Fatal("not flagged as force")
	}
	mustState(t, e, id, api.StatePending)
	e.decide(id, "deny", nil)

	// Expired grant.
	run(t, e.work, "git", "reset", "-q", "--hard", sha)
	commit(t, e.work, testName, testEmail, "g5", "5\n", "g5")
	e.clock.Advance(61 * time.Minute)
	id, _, _ = push(agent.URL)
	mustState(t, e, id, api.StatePending)
	e.decide(id, "deny", nil)
}

func TestGrantRevocationAndGrantsPage(t *testing.T) {
	e := newEnv(t)
	// The grants page offers the active API keys.
	issue := e.submit("issue", "create", testRepo, "--title", "target")
	e.approve(issue)
	e.wait(issue)

	form := url.Values{"csrf": {e.csrf()}, "key": {"1"}, "kind": {"comment"}, "repo": {testRepo},
		"target": {"1"}, "duration": {"2h"}}
	if resp, body := e.uiDo("POST", "/grants", form); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create grant: %s %s", resp.Status, body)
	}
	id := e.submit("comment", testRepo, "1", "--body", "auto")
	if code, out := e.wait(id); code != 0 || !strings.Contains(out, "approved by grant") {
		t.Fatalf("granted comment: %d %s", code, out)
	}
	// Comments on another number are not covered.
	other := e.submit("issue", "create", testRepo, "--title", "other")
	e.approve(other)
	e.wait(other)
	id = e.submit("comment", testRepo, "2", "--body", "x")
	mustState(t, e, id, api.StatePending)

	if resp, _ := e.uiDo("POST", "/grants/1/revoke", url.Values{"csrf": {e.csrf()}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke: %s", resp.Status)
	}
	id = e.submit("comment", testRepo, "1", "--body", "after revoke")
	mustState(t, e, id, api.StatePending)
	_, body := e.uiDo("GET", "/grants", nil)
	if !strings.Contains(body, "revoked") {
		t.Fatal("revoked grant not listed")
	}
}

func TestEditGrantCoversOnlyTitleAndBody(t *testing.T) {
	e := newEnv(t)
	e.pushBranch("feature")
	e.pushBranch("base2")
	pr := e.submit("pr", "create", testRepo, "--base", "main", "--head", "feature", "--title", "T")
	e.approve(pr)
	e.wait(pr)
	id := e.submit("pr", "edit", testRepo, "1", "--title", "T2")
	e.decide(id, "approve", url.Values{"grant": {"on"}, "duration": {"1h"}})
	e.wait(id)
	id = e.submit("pr", "edit", testRepo, "1", "--body", "covered")
	if code, _ := e.wait(id); code != 0 || e.request(id).DecidedBy != "grant" {
		t.Fatal("body edit not covered")
	}
	id = e.submit("pr", "edit", testRepo, "1", "--title", "T3", "--base", "base2")
	mustState(t, e, id, api.StatePending)
	if page := e.page(id); !strings.Contains(page, `name="allow_base_state" checked`) {
		t.Fatal("base edit page does not pre-check base/state opt-in")
	}
	id2 := e.submit("pr", "merge", testRepo, "1", "--method", "merge")
	mustState(t, e, id2, api.StatePending)
}

func TestAgentGrantRequestEdited(t *testing.T) {
	e := newEnv(t)
	done := make(chan struct{})
	var code int
	var out string
	go func() {
		defer close(done)
		var errs string
		code, out, errs = e.gate(append([]string{"grant", "push", testRepo + ":topic", "--for", "4h", "--allow-force", "--allow-workflows", "--wait"}, e.fields...)...)
		out += errs
	}()
	id := e.awaitPending(done, func() string { return out })
	page := e.page(id)
	if !strings.Contains(page, "Proposed: fast-forward pushes to refs/heads/topic in owner/repo, force pushes allowed, .github/workflows/ changes allowed, for 4h0m0s") {
		t.Fatalf("proposed terms missing:\n%s", page)
	}
	// Broadening is refused.
	if c := e.decide(id, "approve", url.Values{"duration": {"8h"}, "allow_force": {"on"}}); c != http.StatusBadRequest {
		t.Fatalf("longer duration: %d", c)
	}
	if e.grantCount() != 0 {
		t.Fatal("grant created by refused approval")
	}
	if c := e.decide(id, "approve", url.Values{"duration": {"1h"}, "allow_workflows": {"on"}, "bind_project": {"on"}}); c != http.StatusSeeOther {
		t.Fatalf("approve: %d", c)
	}
	<-done
	for _, want := range []string{"grant #1 created", "changed by the owner: duration 4h0m0s -> 1h0m0s", "changed by the owner: allow force removed", `changed by the owner: bound to project "proj"`} {
		if !strings.Contains(out, want) {
			t.Errorf("wait output lacks %q:\n%s", want, out)
		}
	}
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	evs, _ := e.srv.events(t.Context(), `request_id = ? AND event = 'approved'`, id)
	if len(evs) != 1 || !strings.Contains(evs[0].Detail, "proposed: ") || !strings.Contains(evs[0].Detail, "effective: ") {
		t.Fatalf("audit %+v", evs)
	}

	// The effective grant covers fast-forwards but not force pushes.
	commit(t, e.work, testName, testEmail, "k", "k\n", "k")
	pid := e.submit("push", testRepo, "HEAD:topic")
	if code, out := e.wait(pid); code != 0 || !strings.Contains(out, "grant #1") {
		t.Fatalf("granted push: %d %s", code, out)
	}
	run(t, e.work, "git", "commit", "-q", "--amend", "-m", "k2")
	pid = e.submit("push", testRepo, "HEAD:topic", "--force")
	mustState(t, e, pid, api.StatePending)
}

func TestGrantClaimLostCreatesNoGrant(t *testing.T) {
	e := newEnv(t)
	issue := e.submit("issue", "create", testRepo, "--title", "t")
	body := e.page(issue)
	e.gate("cancel", fmt.Sprint(issue))
	form := url.Values{"csrf": {reCSRF.FindStringSubmatch(body)[1]}, "hash": {reHash.FindStringSubmatch(body)[1]}, "grant": {"on"}, "duration": {"1h"}}
	if resp, _ := e.uiDo("POST", fmt.Sprintf("/requests/%d/approve", issue), form); resp.StatusCode != http.StatusConflict {
		t.Fatalf("approve cancelled: %s", resp.Status)
	}
	if e.grantCount() != 0 {
		t.Fatal("grant created without a claim")
	}
}

func TestGrantDurationBounded(t *testing.T) {
	g := &api.GrantTerms{Kind: api.GrantPRCreate, Repo: testRepo, DurationSeconds: 18446747674}
	if err := validateTerms(g); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("oversized duration: %v", err)
	}
	for _, v := range []string{"100000000000d", "1000000h", "-213503d", "0d"} {
		if _, err := parseDurationField(v); err == nil {
			t.Errorf("duration %q accepted", v)
		}
	}
}

func TestRevokedKeyMatchesNoGrant(t *testing.T) {
	e := newEnv(t)
	id := e.submit("issue", "create", testRepo, "--title", "x")
	r := e.request(id)
	// A grant created around the revocation, which revokeKey did not see.
	terms := &api.GrantTerms{Kind: api.GrantIssueCreate, Repo: testRepo, RepoID: r.RepoID, DurationSeconds: 3600}
	if _, err := e.srv.db.Exec(`UPDATE api_keys SET revoked_at = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.insertGrant(t.Context(), e.srv.db, terms, r.RequesterID, r.RequesterLabel, "test"); err != nil {
		t.Fatal(err)
	}
	if e.srv.tryGrant(t.Context(), id) {
		t.Fatal("grant claimed a request of a revoked key")
	}
	page := e.page(id)
	if !strings.Contains(page, "API key is revoked") || strings.Contains(page, `name="grant"`) {
		t.Fatal("revoked key not flagged, or grant option offered")
	}
	if code := e.decide(id, "approve", url.Values{"grant": {"on"}, "duration": {"1h"}}); code != 400 {
		t.Fatalf("approve with grant for revoked key: %d", code)
	}
	mustState(t, e, id, api.StatePending)
	// Approval without a grant still works.
	e.approve(id)
	e.srv.execWG.Wait()
	mustState(t, e, id, api.StateDone)
}

func TestDynamicGrantFromRequestPage(t *testing.T) {
	e := newEnv(t)
	// Start from a plain push request, and in the same approval grant unrelated
	// permissions (any-branch push, PR create/edit/draft/merge, comment, issue create).
	commit(t, e.work, testName, testEmail, "d1.txt", "1\n", "d1")
	id := e.submit("push", testRepo, "HEAD:topic")
	form := url.Values{
		"grant":            {"on"},
		"grant_custom":     {"1"},
		"grant_repo":       {testRepo},
		"grant_action":     {"push", "pr-create", "pr-edit", "pr-draft", "pr-merge", "comment", "issue-create"},
		"grant_branch":     {""}, // any branch
		"allow_base_state": {"on"},
		"duration":         {"2h"},
	}
	if code := e.decide(id, "approve", form); code != http.StatusSeeOther {
		t.Fatalf("approve with dynamic grant: %d", code)
	}
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("push wait: %d %s", code, out)
	}

	// Single combined grant covers `pr create --push` on any branch.
	run(t, e.work, "git", "checkout", "-q", "-b", "another-branch")
	commit(t, e.work, testName, testEmail, "d2.txt", "2\n", "d2")
	pr := e.submit("pr", "create", testRepo, "--push", "--title", "Dynamic PR", "--body", "auto")
	if code, out := e.wait(pr); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("pr create --push under combined grant: %d %s", code, out)
	}

	// Comment, draft/ready, base+state edit, and merge all auto-approve.
	cm := e.submit("comment", testRepo, "1", "--body", "looks good")
	if code, out := e.wait(cm); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("comment: %d %s", code, out)
	}
	dr := e.submit("pr", "edit", testRepo, "1", "--draft")
	if code, out := e.wait(dr); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("pr draft: %d %s", code, out)
	}
	e.pushBranch("base2")
	ed := e.submit("pr", "edit", testRepo, "1", "--base", "base2")
	if code, out := e.wait(ed); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("pr edit base: %d %s", code, out)
	}
	mg := e.submit("pr", "merge", testRepo, "1", "--method", "squash")
	if code, out := e.wait(mg); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("pr merge: %d %s", code, out)
	}

	// Issue create is covered, but issue edit was not checked so it stays pending.
	iss := e.submit("issue", "create", testRepo, "--title", "Auto issue")
	if code, out := e.wait(iss); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("issue create: %d %s", code, out)
	}
	ie := e.submit("issue", "edit", testRepo, "2", "--body", "updated")
	mustState(t, e, ie, api.StatePending)
	e.decide(ie, "deny", nil)

	// Force push and tags were not opted in, so a tag push stays pending.
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "tag", "-a", "-m", "v1", "v1.0")
	tp := e.submit("push", testRepo, "refs/tags/v1.0:refs/tags/v1.0")
	mustState(t, e, tp, api.StatePending)
	e.decide(tp, "deny", nil)

	// Submitting an empty permission set is refused.
	bad := e.submit("issue", "edit", testRepo, "2", "--body", "empty")
	if code := e.decide(bad, "approve", url.Values{"grant": {"on"}, "grant_custom": {"1"}, "grant_repo": {testRepo}, "duration": {"1h"}}); code != http.StatusBadRequest {
		t.Fatalf("empty grant permissions: %d", code)
	}
}

func TestDynamicGrantFromGrantsPageAndTags(t *testing.T) {
	e := newEnv(t)
	form := url.Values{
		"csrf":         {e.csrf()},
		"grant_custom": {"1"},
		"key":          {"1"},
		"repo":         {testRepo},
		"grant_action": {"push", "issue-create", "issue-edit"},
		"allow_tags":   {"on"},
		"duration":     {"1h"},
	}
	if resp, body := e.uiDo("POST", "/grants", form); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("create dynamic grant: %s %s", resp.Status, body)
	}
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "tag", "-a", "-m", "release", "v2.0")
	tp := e.submit("push", testRepo, "refs/tags/v2.0:refs/tags/v2.0")
	if code, out := e.wait(tp); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("tag push under grant: %d %s", code, out)
	}
	iss := e.submit("issue", "create", testRepo, "--title", "Track")
	if code, out := e.wait(iss); code != 0 {
		t.Fatalf("issue create: %d %s", code, out)
	}
	ie := e.submit("issue", "edit", testRepo, "1", "--body", "edited")
	if code, out := e.wait(ie); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("issue edit: %d %s", code, out)
	}
}

func TestAgentCombinedGrantRequestNarrowed(t *testing.T) {
	e := newEnv(t)
	done := make(chan struct{})
	var code int
	var out string
	go func() {
		defer close(done)
		var errs string
		code, out, errs = e.gate(append([]string{
			"grant", testRepo,
			"--allow", "push,pr-create,pr-merge,comment",
			"--for", "4h",
			"--allow-force",
			"--wait",
		}, e.fields...)...)
		out += errs
	}()
	id := e.awaitPending(done, func() string { return out })

	// Trying to add an action that was not proposed is refused.
	bad := url.Values{
		"grant_custom": {"1"},
		"grant_action": {"push", "issue-create"},
		"duration":     {"2h"},
	}
	if c := e.decide(id, "approve", bad); c != http.StatusBadRequest {
		t.Fatalf("adding unproposed action: %d", c)
	}

	// Owner removes pr-merge and allow-force, narrows branch to topic and number to #1.
	narrow := url.Values{
		"grant_custom": {"1"},
		"grant_action": {"push", "pr-create", "comment"},
		"grant_branch": {"topic"},
		"grant_number": {"1"},
		"duration":     {"1h"},
	}
	if c := e.decide(id, "approve", narrow); c != http.StatusSeeOther {
		t.Fatalf("narrow approve: %d", c)
	}
	<-done
	if code != 0 {
		t.Fatalf("wait exit %d: %s", code, out)
	}
	for _, want := range []string{
		"grant #1 created",
		"pr-merge removed",
		"branch narrowed to refs/heads/topic",
		"narrowed to #1",
		"allow force removed",
		"duration 4h0m0s -> 1h0m0s",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("wait output lacks %q:\n%s", want, out)
		}
	}

	// Pushing to topic + creating PR is covered, pushing to other-branch is not.
	run(t, e.work, "git", "checkout", "-q", "-b", "topic")
	commit(t, e.work, testName, testEmail, "t.txt", "t\n", "topic")
	pr := e.submit("pr", "create", testRepo, "--push", "--title", "Topic PR")
	if code, out := e.wait(pr); code != 0 || !strings.Contains(out, "approved by grant #1") {
		t.Fatalf("topic pr create --push: %d %s", code, out)
	}
	// Merging PR #1 was removed from the grant, so it stays pending.
	mg := e.submit("pr", "merge", testRepo, "1", "--method", "merge")
	mustState(t, e, mg, api.StatePending)
	e.decide(mg, "deny", nil)
	// Comment on #1 is covered; comment on #2 is not.
	cm1 := e.submit("comment", testRepo, "1", "--body", "on 1")
	if code, _ := e.wait(cm1); code != 0 || e.request(cm1).DecidedBy != "grant" {
		t.Fatal("comment on #1 not covered")
	}
}
