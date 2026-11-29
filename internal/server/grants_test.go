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
	if !strings.Contains(e.page(id), "Grant terms: fast-forward pushes to refs/heads/topic in owner/repo") {
		t.Fatal("grant terms not shown")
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
	if strings.Contains(e.page(id), "Approve and allow similar") {
		t.Fatal("base edits offered as grant")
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
