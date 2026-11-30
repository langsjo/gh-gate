package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
	"github.com/langsjo/gh-gate/internal/cli"
)

func TestOwnerEditsPRCreate(t *testing.T) {
	e := newEnv(t)
	e.pushBranch("feature")
	id := e.submit("pr", "create", testRepo, "--base", "main", "--head", "feature", "--title", "Add feature",
		"--body", "line one\nline two\nline three")
	page := e.page(id)
	if !strings.Contains(page, "Edit before deciding") || !strings.Contains(page, `name="edit_title"`) || !strings.Contains(page, `name="edit_body"`) {
		t.Fatal("edit fields missing")
	}

	for _, bad := range []url.Values{
		{"edit_title": {"  "}},
		{"edit_title": {"nul\x00"}},
		{"edit_body": {"![x](gh-gate-attachment:0)"}},
		{"edit_draft": {"false", "maybe"}},
	} {
		if code := e.decide(id, "approve", bad); code != http.StatusBadRequest {
			t.Fatalf("edit %v: status %d", bad, code)
		}
	}
	mustState(t, e, id, "pending")

	// Browsers send textarea line breaks as CRLF.
	// A checked draft box submits the hidden "false" and then "true".
	if code := e.decide(id, "approve", url.Values{"edit_title": {"Add the feature"}, "edit_body": {"line one\r\nline 2\r\nline three"}, "edit_draft": {"false", "true"}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	code, out := e.wait(id)
	if code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	for _, want := range []string{"The owner edited this request", "title:\n  @@ -1 +1 @@\n  -Add feature\n  +Add the feature\n", "draft: true, not false\n",
		"body:\n  @@ -1,3 +1,3 @@\n   line one\n  -line two\n  +line 2\n   line three\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("wait output lacks %q:\n%s", want, out)
		}
	}
	if title, body, _, draft, _, _ := e.fake.PullState(testRepo, 1); title != "Add the feature" || body != "line one\nline 2\nline three" || !draft {
		t.Fatalf("posted %q %q draft %v", title, body, draft)
	}
	r := e.request(id)
	if *r.Payload.Title != "Add feature" || len(r.Edits) != 3 {
		t.Fatalf("stored payload %q, edits %+v", *r.Payload.Title, r.Edits)
	}
	page = e.page(id)
	if !strings.Contains(page, "Edited by the owner before approval") || !strings.Contains(page, "-Add feature") ||
		strings.Contains(page, `name="edit_title"`) {
		t.Fatal("decided page does not show the edits")
	}
	_, status, _ := e.gate("status", fmt.Sprint(id))
	if !strings.Contains(status, "+Add the feature") {
		t.Fatalf("status lacks edits:\n%s", status)
	}

	// A PR edit offers only the fields it changes.
	id = e.submit("pr", "edit", testRepo, "1", "--body", "new body")
	page = e.page(id)
	if strings.Contains(page, `name="edit_title"`) || !strings.Contains(page, `name="edit_body"`) {
		t.Fatal("pr edit offers fields it does not change")
	}
	if code := e.decide(id, "approve", url.Values{"edit_title": {"sneaky"}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	if code, out := e.wait(id); code != 0 || strings.Contains(out, "edited") {
		t.Fatalf("pr edit: %d %s", code, out)
	}
	if title, _, _, _, _, _ := e.fake.PullState(testRepo, 1); title != "Add the feature" {
		t.Fatalf("title changed to %q", title)
	}
}

func TestOwnerEditsComments(t *testing.T) {
	e := newEnv(t)
	issue := e.submit("issue", "create", testRepo, "--title", "Bug")
	e.approve(issue)
	e.wait(issue)

	// Line ending differences alone are not edits.
	id := e.submit("comment", testRepo, "1", "--body", "a\nb")
	if code := e.decide(id, "approve", url.Values{"edit_body": {"a\r\nb"}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	if code, out := e.wait(id); code != 0 || strings.Contains(out, "edited") || len(e.request(id).Edits) != 0 {
		t.Fatalf("unchanged comment: %d %s", code, out)
	}

	id = e.submit("comment", testRepo, "1", "--body", "first")
	if code := e.decide(id, "approve", url.Values{"edit_body": {" "}}); code != http.StatusBadRequest {
		t.Fatalf("empty comment: %d", code)
	}
	// Edits apply with "approve and allow similar"; the grant then covers
	// later comments as submitted.
	if code := e.decide(id, "approve", url.Values{"grant": {"on"}, "duration": {"1h"}, "edit_body": {"first, edited"}}); code != http.StatusSeeOther {
		t.Fatalf("approve with grant: %d", code)
	}
	if code, out := e.wait(id); code != 0 || !strings.Contains(out, "-first\n  +first, edited") {
		t.Fatalf("edited comment: %d %s", code, out)
	}
	next := e.submit("comment", testRepo, "1", "--body", "second")
	if code, out := e.wait(next); code != 0 || strings.Contains(out, "edited") {
		t.Fatalf("granted comment: %d %s", code, out)
	}
	_, _, comments, _ := e.fake.IssueState(testRepo, 1)
	if len(comments) != 3 || comments[1] != "first, edited" || comments[2] != "second" {
		t.Fatalf("comments %q", comments)
	}
}

func TestOwnerEditsMerge(t *testing.T) {
	e := newEnv(t)
	e.pushBranch("feature")
	pr := e.submit("pr", "create", testRepo, "--base", "main", "--head", "feature", "--title", "T")
	e.approve(pr)
	e.wait(pr)

	id := e.submit("pr", "merge", testRepo, "1", "--method", "squash")
	if code := e.decide(id, "approve", url.Values{"edit_commit_title": {"Squashed feature"}, "edit_commit_message": {""}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	if code, out := e.wait(id); code != 0 || !strings.Contains(out, "commit_title:") || strings.Contains(out, "commit_message:") {
		t.Fatalf("merge: %d %s", code, out)
	}
	var merge string
	for _, c := range e.fake.Calls() {
		if c.Method == "PUT" {
			merge = c.Body
		}
	}
	if !strings.Contains(merge, `"commit_title":"Squashed feature"`) || strings.Contains(merge, "commit_message") {
		t.Fatalf("merge body %s", merge)
	}

	// A rebase merge makes no commit to carry a requested title.
	e.pushBranch("feature2")
	pr = e.submit("pr", "create", testRepo, "--base", "main", "--head", "feature2", "--title", "T2")
	e.approve(pr)
	e.wait(pr)
	id = e.submit("pr", "merge", testRepo, "2", "--method", "squash")
	e.decide(id, "deny", url.Values{"edit_commit_title": {"Better"}})
	rev := e.submit("pr", "merge", testRepo, "2", "--method", "rebase", "--commit-title", "Better", "--revises", fmt.Sprint(id))
	if page := e.page(rev); !strings.Contains(page, `class="req-missing">not made: commit_title`) {
		t.Fatal("rebase revision credited with the requested title")
	}
}

func TestOwnerEditDropsAttachment(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.png"), filepath.Join(dir, "b.png")
	os.WriteFile(a, pngData, 0o644)
	os.WriteFile(b, pngData, 0o644)
	id := e.submit("issue", "create", testRepo, "--title", "Shots", "--body", "intro", "--attach", a, "--attach", b)
	body := *e.request(id).Payload.Body
	edited := strings.Replace(body, "gh-gate-attachment:1", "", 1)
	if edited == body {
		t.Fatalf("no placeholder for attachment 1 in %q", body)
	}
	if code := e.decide(id, "approve", url.Values{"edit_body": {edited}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	uploads := 0
	for _, c := range e.fake.Calls() {
		if strings.Contains(c.Path, "user-attachments") {
			uploads++
			if strings.Contains(c.Query, "b.png") {
				t.Fatal("dropped attachment uploaded")
			}
		}
	}
	if uploads != 1 {
		t.Fatalf("%d uploads", uploads)
	}
}

func TestEditsColumnAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gate.db")
	old := strings.Replace(schema, ",\n\tedits TEXT NOT NULL DEFAULT '[]'", "", 1)
	if old == schema {
		t.Fatal("schema has no edits column to remove")
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(old); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`SELECT edits FROM requests`); err != nil {
		t.Fatalf("edits column missing: %v", err)
	}
}

func TestRequestChangesToCommitMessages(t *testing.T) {
	e := newEnv(t)
	c1 := commit(t, e.work, testName, testEmail, "a.txt", "a\n", "add a")
	c2 := commit(t, e.work, testName, testEmail, "b.txt", "b\n", "add b\n\nbody text")
	id := e.submit("push", testRepo, "HEAD:main")
	page := e.page(id)
	for _, want := range []string{`name="edit_message_` + c1 + `"`, `name="edit_message_` + c2 + `"`, "add b\n\nbody text</textarea>",
		`<script src="/assets/request.js" defer></script>`} {
		if !strings.Contains(page, want) {
			t.Fatalf("page lacks %q", want)
		}
	}
	reworded := url.Values{"edit_message_" + c2: {"Add b\r\n\r\nbody text\r\n"}}

	// The gate does not rewrite pushed commits, so edits block approval.
	for _, extra := range []url.Values{{}, {"grant": {"on"}, "duration": {"1h"}}} {
		form := url.Values{}
		for k, v := range reworded {
			form[k] = v
		}
		for k, v := range extra {
			form[k] = v
		}
		if code := e.decide(id, "approve", form); code != http.StatusBadRequest {
			t.Fatalf("approve with edits %v: %d", extra, code)
		}
	}
	if code := e.decide(id, "deny", url.Values{"edit_message_" + c1: {" \r\n"}}); code != http.StatusBadRequest {
		t.Fatalf("empty message: %d", code)
	}
	mustState(t, e, id, "pending")

	// A denial without a reason carries the edits.
	if code := e.decide(id, "deny", reworded); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	code, out := e.wait(id)
	if code != 1 {
		t.Fatalf("wait: %d %s", code, out)
	}
	for _, want := range []string{"requests these changes", "message of commit " + c2 + ":\n", "  -add b\n  +Add b\n", "git rebase -i",
		fmt.Sprintf("--revises %d", id)} {
		if !strings.Contains(out, want) {
			t.Fatalf("deny output lacks %q:\n%s", want, out)
		}
	}
	if r := e.request(id); len(r.Edits) != 1 || r.Edits[0].Commit != c2 || r.Edits[0].Edited != "Add b\n\nbody text" {
		t.Fatalf("stored edits %+v", r.Edits)
	}
	if page := e.page(id); !strings.Contains(page, "Changes requested by the owner") || strings.Contains(page, "request.js") {
		t.Fatal("denied page does not show the requested changes")
	}

	// The revision shows which requested changes it made.
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "commit", "-q", "--amend", "-m", "Add b", "-m", "body text")
	tip := run(t, e.work, "git", "rev-parse", "HEAD")
	rev := e.submit("push", testRepo, "HEAD:main", "--revises", fmt.Sprint(id))
	if page := e.page(rev); !strings.Contains(page, `class="req-done">made: message of commit `+c2[:12]+": Add b") {
		t.Fatal("revision page does not confirm the reworded message")
	}
	// Unchanged fields, as browsers submit them, do not block approval.
	if code := e.decide(rev, "approve", url.Values{"edit_message_" + tip: {"Add b\r\n\r\nbody text\r\n"}}); code != http.StatusSeeOther {
		t.Fatalf("approve revision: %d", code)
	}
	if code, out := e.wait(rev); code != 0 || strings.Contains(out, "edited") {
		t.Fatalf("revision: %d %s", code, out)
	}
	if e.remoteTip("refs/heads/main") != tip {
		t.Fatal("revision not pushed")
	}
}

func TestRequestChangesToText(t *testing.T) {
	e := newEnv(t)
	issue := e.submit("issue", "create", testRepo, "--title", "Bug")
	e.approve(issue)
	e.wait(issue)

	id := e.submit("comment", testRepo, "1", "--body", "Fixed in main.")
	if code := e.decide(id, "deny", url.Values{"reason": {"name the commit"}, "edit_body": {"Fixed in main by abc123."}}); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	code, out := e.wait(id)
	if code != 1 || !strings.Contains(out, "denied: name the commit") || !strings.Contains(out, "body:\n  @@ -1 +1 @@\n  -Fixed in main.\n  +Fixed in main by abc123.\n") ||
		strings.Contains(out, "rebase") {
		t.Fatalf("deny output: %d %s", code, out)
	}
	if _, _, comments, _ := e.fake.IssueState(testRepo, 1); len(comments) != 0 {
		t.Fatalf("denied comment posted: %q", comments)
	}
	rev := e.submit("comment", testRepo, "1", "--body", "Fixed.", "--revises", fmt.Sprint(id))
	if page := e.page(rev); !strings.Contains(page, "not made: body") {
		t.Fatal("revision page does not flag the missing change")
	}
}

func TestRequestScript(t *testing.T) {
	e := newEnv(t)
	resp, body := e.uiDo("GET", "/assets/request.js", nil)
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/javascript") || !strings.Contains(body, "decide-form") {
		t.Fatalf("script: %s %s", resp.Status, resp.Header.Get("Content-Type"))
	}
	resp, _ = e.uiDo("GET", "/", nil)
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "; script-src 'self';") {
		t.Fatalf("scripts not limited to the gate: %q", csp)
	}
}

func TestRequestChangesToFiles(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, testName, testEmail, "a.txt", "one\ntwo\nthree\n", "add a")
	commit(t, e.work, testName, testEmail, "crlf.txt", "x\r\ny\r\n", "add crlf")
	commit(t, e.work, testName, testEmail, "bin.dat", "a\x00b", "add binary")
	commit(t, e.work, testName, testEmail, "big.txt", strings.Repeat("big\n", maxEditFile/4+1), "add big")
	id := e.submit("push", testRepo, "HEAD:main")
	page := e.page(id)
	for name, want := range map[string]bool{"a.txt": true, "crlf.txt": true, "bin.dat": false, "big.txt": false} {
		if got := strings.Contains(page, `name="`+fileField(name)+`"`); got != want {
			t.Errorf("%s offered for editing: %v", name, got)
		}
	}
	edited := url.Values{fileField("a.txt"): {"one\r\n2\r\nthree\r\n"}, fileField("crlf.txt"): {"x\r\nY\r\n"}}
	if code := e.decide(id, "approve", edited); code != http.StatusBadRequest {
		t.Fatalf("approve with file edits: %d", code)
	}
	if code := e.decide(id, "deny", edited); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	code, out := e.wait(id)
	if code != 1 || !strings.Contains(out, "file changes:\n") || !strings.Contains(out, "  -two\n  +2\n") ||
		!strings.Contains(out, fmt.Sprintf("gh-gate patch %d | git apply", id)) {
		t.Fatalf("deny output: %d %s", code, out)
	}
	if page := e.page(id); !strings.Contains(page, "File changes, sent to the agent as a patch") {
		t.Fatal("denied page lacks the patch")
	}

	code, patch, errs := e.gate("patch", fmt.Sprint(id))
	if code != 0 {
		t.Fatalf("patch: %d %s", code, errs)
	}
	patchFile := filepath.Join(t.TempDir(), "changes.patch")
	os.WriteFile(patchFile, []byte(patch), 0o644)
	run(t, e.work, "git", "apply", patchFile)
	for file, want := range map[string]string{"a.txt": "one\n2\nthree\n", "crlf.txt": "x\r\nY\r\n"} {
		if got, _ := os.ReadFile(filepath.Join(e.work, file)); string(got) != want {
			t.Fatalf("%s after git apply: %q", file, got)
		}
	}
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "commit", "-q", "-am", "apply requested changes")
	rev := e.submit("push", testRepo, "HEAD:main", "--revises", fmt.Sprint(id))
	page = e.page(rev)
	for _, want := range []string{`class="req-done">made: file a.txt`, `class="req-done">made: file crlf.txt`} {
		if !strings.Contains(page, want) {
			t.Fatalf("revision page lacks %q", want)
		}
	}
	// Unchanged contents, as browsers submit them, do not block approval.
	if code := e.decide(rev, "approve", url.Values{fileField("a.txt"): {"one\r\n2\r\nthree\r\n"}}); code != http.StatusSeeOther {
		t.Fatalf("approve revision: %d", code)
	}
	if code, out := e.wait(rev); code != 0 {
		t.Fatalf("revision: %d %s", code, out)
	}
	if code, _, _ := e.gate("patch", fmt.Sprint(rev)); code != 1 {
		t.Fatalf("patch of a request without file changes: %d", code)
	}
}

func TestEditsOnPRCreatePush(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	sha := commit(t, e.work, testName, testEmail, "f.txt", "f\n", "add f")
	id := e.submit("pr", "create", testRepo, "--push", "--title", "Add f")
	page := e.page(id)
	for _, want := range []string{`name="edit_title"`, `name="edit_message_` + sha + `"`, `name="` + fileField("f.txt") + `"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("page lacks %q", want)
		}
	}
	// Commit and file edits cannot be approved, even next to a title edit.
	if code := e.decide(id, "approve", url.Values{"edit_title": {"Add F"}, "edit_message_" + sha: {"Add f"}}); code != http.StatusBadRequest {
		t.Fatalf("approve with message edit: %d", code)
	}
	if code := e.decide(id, "deny", url.Values{"edit_message_" + sha: {"Add f"}, fileField("f.txt"): {"F\r\n"}}); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	code, out := e.wait(id)
	if code != 1 || !strings.Contains(out, "  -add f\n  +Add f\n") || !strings.Contains(out, "  -f\n  +F\n") {
		t.Fatalf("deny output: %d %s", code, out)
	}
	_, patch, _ := e.gate("patch", fmt.Sprint(id))
	patchFile := filepath.Join(t.TempDir(), "p")
	os.WriteFile(patchFile, []byte(patch), 0o644)
	run(t, e.work, "git", "apply", patchFile)
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "commit", "-q", "-a", "--amend", "-m", "Add f")
	tip := run(t, e.work, "git", "rev-parse", "HEAD")

	rev := e.submit("pr", "create", testRepo, "--push", "--title", "Add f", "--revises", fmt.Sprint(id))
	page = e.page(rev)
	for _, want := range []string{`class="req-done">made: message of commit ` + sha[:12] + ": Add f", `class="req-done">made: file f.txt`} {
		if !strings.Contains(page, want) {
			t.Fatalf("revision page lacks %q", want)
		}
	}
	// A title edit on the same request is approvable.
	if code := e.decide(rev, "approve", url.Values{"edit_title": {"Add F"}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	if code, out := e.wait(rev); code != 0 || !strings.Contains(out, "+Add F") {
		t.Fatalf("approved revision: %d %s", code, out)
	}
	if title, _, _, _, _, ok := e.fake.PullState(testRepo, 1); !ok || title != "Add F" {
		t.Fatalf("PR title %q", title)
	}
	if e.remoteTip("refs/heads/feature") != tip {
		t.Fatal("branch not pushed")
	}
}

// fileField is the decision-form field that edits path.
func fileField(path string) string {
	return editField{Name: api.FieldFile, Path: path}.FormName()
}

func TestEditEdgeCases(t *testing.T) {
	e := newEnv(t)
	// Titles must be single lines, so a browser cannot turn a stripped line
	// break into an owner edit.
	code, _, errs := e.gate(append([]string{"issue", "create", testRepo, "--title", "two\nlines"}, e.fields...)...)
	if code != cli.ExitRefused || !strings.Contains(errs, "single line") {
		t.Fatalf("multi-line title: %d %s", code, errs)
	}

	run(t, e.work, "ln", "-s", "target", "link")
	run(t, e.work, "git", "add", "link")
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "commit", "-q", "-m", "add link")
	run(t, e.work, "git", "push", "-q", "origin", "HEAD:refs/heads/main")
	os.WriteFile(filepath.Join(e.work, ":(top)odd"), []byte("odd\n"), 0o644)
	run(t, e.work, "git", "add", "--", ":(literal):(top)odd")
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "commit", "-q", "-m", "add odd")
	commit(t, e.work, testName, testEmail, "mixed.txt", "a\r\nb\n", "add mixed")
	// The symlink becomes a regular file: git diff shows a deletion and an
	// addition of one path.
	run(t, e.work, "rm", "link")
	commit(t, e.work, testName, testEmail, "link", "now a file\n", "replace link")
	id := e.submit("push", testRepo, "HEAD:main")
	page := e.page(id)
	if strings.Contains(page, `name="`+fileField("mixed.txt")+`"`) || !strings.Contains(page, `name="`+fileField(":(top)odd")+`"`) {
		t.Error("wrong files offered for editing")
	}
	if n := strings.Count(page, `name="`+fileField("link")+`"`); n != 1 {
		t.Errorf("type-changed file has %d editors", n)
	}

	// A path starting with pathspec magic is taken literally.
	if code := e.decide(id, "deny", url.Values{fileField(":(top)odd"): {"even\n"}, fileField("link"): {"still a file\n"}}); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	_, patch, _ := e.gate("patch", fmt.Sprint(id))
	if !strings.Contains(patch, "+even") || !strings.Contains(patch, "+still a file") {
		t.Fatalf("patch:\n%s", patch)
	}

	// A form larger than the limit is refused as such.
	big := url.Values{fileField("link"): {strings.Repeat("x\n", 5<<20)}}
	id = e.submit("push", testRepo, "HEAD:main", "--revises", fmt.Sprint(id))
	if code := e.decide(id, "deny", big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("large form: %d", code)
	}
}

func TestRequestedChangesNeedSameTarget(t *testing.T) {
	e := newEnv(t)
	for _, title := range []string{"one", "two"} {
		id := e.submit("issue", "create", testRepo, "--title", title)
		e.approve(id)
		e.wait(id)
	}
	id := e.submit("comment", testRepo, "1", "--body", "first")
	e.decide(id, "deny", url.Values{"edit_body": {"done"}})
	// A revision on another issue is not checked against the request.
	rev := e.submit("comment", testRepo, "2", "--body", "done", "--revises", fmt.Sprint(id))
	if page := e.page(rev); strings.Contains(page, "Changes requested on") {
		t.Fatal("revision on another issue checked against the requested changes")
	}

	// A PR edit that leaves the body out does not make a requested body change.
	e.pushBranch("feature")
	pr := e.submit("pr", "create", testRepo, "--base", "main", "--head", "feature", "--title", "T", "--body", "b")
	e.approve(pr)
	e.wait(pr)
	id = e.submit("pr", "edit", testRepo, "3", "--body", "new")
	e.decide(id, "deny", url.Values{"edit_body": {""}})
	rev = e.submit("pr", "edit", testRepo, "3", "--title", "T2", "--revises", fmt.Sprint(id))
	if page := e.page(rev); !strings.Contains(page, "not made: body") {
		t.Fatal("omitted body counted as the requested change")
	}
}

func TestRequestedChangeChecks(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, testName, testEmail, "b.txt", "b\n", "Fix timeout")
	a := commit(t, e.work, testName, testEmail, "a.txt", "a\n", "add a")
	id := e.submit("push", testRepo, "HEAD:main")
	if code := e.decide(id, "deny", url.Values{"edit_message_" + a: {"Fix timeout"}}); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	// Another commit already carrying the requested message does not make
	// the change.
	rev := e.submit("push", testRepo, "HEAD:main", "--revises", fmt.Sprint(id))
	if page := e.page(rev); !strings.Contains(page, `class="req-missing">not made: message of commit `+a[:12]) {
		t.Fatal("unrelated commit credited with the reword")
	}
	// Once the decided revision's objects are cleaned up, the check says so,
	// and a stale approval is refused as such.
	e.decide(rev, "deny", nil)
	os.RemoveAll(e.srv.receiveDir(rev))
	if page := e.page(rev); !strings.Contains(page, `class="req-unknown">not checked (the objects the revision pushed are no longer kept)`) {
		t.Fatal("check after cleanup not marked as unchecked")
	}
	if code := e.decide(rev, "approve", nil); code != http.StatusConflict {
		t.Fatalf("approve of a denied request: %d", code)
	}
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "commit", "-q", "--amend", "-m", "Fix timeout")
	rev = e.submit("push", testRepo, "HEAD:main", "--revises", fmt.Sprint(id))
	if page := e.page(rev); !strings.Contains(page, `class="req-done">made: message of commit `+a[:12]) {
		t.Fatal("reword not credited")
	}

	e.pushBranch("feature")
	e.pushBranch("release")
	pr := e.submit("pr", "create", testRepo, "--base", "main", "--head", "feature", "--title", "T")
	e.decide(pr, "deny", url.Values{"edit_title": {"Better"}})
	// A revision with another base is a different target.
	rev = e.submit("pr", "create", testRepo, "--base", "release", "--head", "feature", "--title", "Better", "--revises", fmt.Sprint(pr))
	if page := e.page(rev); strings.Contains(page, "Changes requested on") {
		t.Fatal("revision with another base checked against the requested changes")
	}
	// Single-line fields refuse line breaks from non-browser posts.
	if code := e.decide(rev, "approve", url.Values{"edit_title": {"x\ny"}}); code != http.StatusBadRequest {
		t.Fatalf("multi-line title edit: %d", code)
	}
}

func TestFileEditorsOnOddPaths(t *testing.T) {
	e := newEnv(t)
	// "foo b/bar" sorts after "bar" and "a b/z" before "z"; a header for a
	// mode change of either can be misread as the other path's.
	paths := []string{"bar", "foo b/bar", "a b/z", "z", "ä b/q", "q"}
	for _, p := range paths {
		commit(t, e.work, testName, testEmail, p, p+"\n", "add "+p)
	}
	run(t, e.work, "git", "push", "-q", "origin", "HEAD:refs/heads/main")
	for _, p := range []string{"bar", "z", "q"} {
		commit(t, e.work, testName, testEmail, p, p+" 2\n", "change "+p)
	}
	for _, p := range []string{"foo b/bar", "a b/z", "ä b/q"} {
		run(t, e.work, "chmod", "+x", p)
	}
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "commit", "-q", "-am", "make files executable")
	id := e.submit("push", testRepo, "HEAD:main")
	page := e.page(id)
	for _, p := range paths {
		if n := strings.Count(page, `name="`+fileField(p)+`"`); n != 1 {
			t.Errorf("%q has %d editors", p, n)
		}
		if !strings.Contains(page, `<span class="diff-file-path">`+p+`</span>`) {
			t.Errorf("no net diff section for %q", p)
		}
	}
}

func TestEditorsPastPreview(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, testName, testEmail, "a.txt", strings.Repeat("a long line of text\n", 3*maxPreview/20), "add a")
	z := commit(t, e.work, testName, testEmail, "z.txt", "z\n", "add z")
	id := e.submit("push", testRepo, "HEAD:main")
	page := e.page(id)
	if !strings.Contains(page, "past the end of the preview") {
		t.Fatal("page lacks the editors past the preview")
	}
	for _, name := range []string{fileField("z.txt"), "edit_message_" + z} {
		if n := strings.Count(page, `name="`+name+`"`); n != 1 {
			t.Errorf("%s has %d editors", name, n)
		}
	}
}

func TestRequestedMessagesMatchCommits(t *testing.T) {
	e := newEnv(t)
	base := e.remoteTip("refs/heads/main")
	c1 := commit(t, e.work, testName, testEmail, "a.txt", "a\n", "A")
	c2 := commit(t, e.work, testName, testEmail, "b.txt", "b\n", "B")
	id := e.submit("push", testRepo, "HEAD:main")
	e.decide(id, "deny", url.Values{"edit_message_" + c1: {"B"}, "edit_message_" + c2: {"A"}})
	revise := func(commits ...[3]string) string {
		run(t, e.work, "git", "reset", "-q", "--hard", base)
		for _, c := range commits {
			commit(t, e.work, testName, testEmail, c[0], c[1], c[2])
		}
		rev := e.submit("push", testRepo, "HEAD:main", "--revises", fmt.Sprint(id))
		page := e.page(rev)
		e.decide(rev, "deny", nil)
		return page
	}
	made := func(page string) int { return strings.Count(page, `class="req-done">made: message of commit`) }
	// Unrelated commits carrying the requested messages do not make them.
	if page := revise([3]string{"a.txt", "a\n", "A"}, [3]string{"b.txt", "b\n", "B"}, [3]string{"c.txt", "c\n", "B"}, [3]string{"d.txt", "d\n", "A"}); made(page) != 0 {
		t.Fatal("unrelated commits credited with the rewords")
	}
	if page := revise([3]string{"a.txt", "a\n", "B"}, [3]string{"b.txt", "b\n", "B"}); made(page) != 1 {
		t.Fatal("one reword not credited once")
	}
	// Swapped messages are both made.
	if page := revise([3]string{"a.txt", "a\n", "B"}, [3]string{"b.txt", "b\n", "A"}); made(page) != 2 {
		t.Fatal("swapped messages not credited")
	}
	// A commit whose changes differ is matched by position, and cannot be
	// matched once the commits differ in number.
	if page := revise([3]string{"a.txt", "a2\n", "B"}, [3]string{"b.txt", "b\n", "A"}); made(page) != 2 {
		t.Fatal("amended commit not matched by position")
	}
	if page := revise([3]string{"a.txt", "a2\n", "B"}); !strings.Contains(page, "not checked (no incoming commit of the revision has the same changes)") {
		t.Fatal("unmatched commit not marked as unchecked")
	}
	// The commit at a position does not stand in when its changes are
	// another requested commit's.
	if page := revise([3]string{"b.txt", "b\n", "B"}, [3]string{"a.txt", "a2\n", "A"}); made(page) != 0 {
		t.Fatal("reordered commit credited by position")
	}
}

func TestRequestedMessagesOfMerges(t *testing.T) {
	e := newEnv(t)
	base := e.remoteTip("refs/heads/main")
	git := func(args ...string) string {
		return run(t, e.work, append([]string{"git", "-c", "user.name=" + testName, "-c", "user.email=" + testEmail}, args...)...)
	}
	// merges builds two merges of side branches onto base, with the given
	// messages, and returns their commits.
	merges := func(m1, m2 string) (string, string) {
		git("checkout", "-q", "-B", "main", base)
		var out [2]string
		for i, m := range []string{m1, m2} {
			side := fmt.Sprint("side", i)
			git("checkout", "-q", "-B", side, base)
			commit(t, e.work, testName, testEmail, side+".txt", side+"\n", side)
			git("checkout", "-q", "main")
			git("merge", "-q", "--no-ff", "-m", m, side)
			out[i] = git("rev-parse", "HEAD")
		}
		return out[0], out[1]
	}
	m1, _ := merges("Merge one", "Merge two")
	id := e.submit("push", testRepo, "HEAD:main")
	e.decide(id, "deny", url.Values{"edit_message_" + m1: {"Better"}})
	// Rewording the other merge does not make the change.
	merges("Merge one", "Better")
	commit(t, e.work, testName, testEmail, "extra.txt", "extra\n", "extra")
	rev := e.submit("push", testRepo, "HEAD:main", "--revises", fmt.Sprint(id))
	if page := e.page(rev); strings.Contains(page, `class="req-done"`) {
		t.Fatal("reword of another merge credited")
	}
}

func TestNonUTF8CommitMessage(t *testing.T) {
	e := newEnv(t)
	os.WriteFile(filepath.Join(e.work, "l.txt"), []byte("l\n"), 0o644)
	msgFile := filepath.Join(t.TempDir(), "msg")
	os.WriteFile(msgFile, []byte("caf\xe9\n"), 0o644)
	run(t, e.work, "git", "add", "l.txt")
	run(t, e.work, "git", "-c", "user.name="+testName, "-c", "user.email="+testEmail, "-c", "i18n.commitEncoding=ISO-8859-1", "commit", "-q", "-F", msgFile)
	latin := run(t, e.work, "git", "rev-parse", "HEAD")
	utf := commit(t, e.work, testName, testEmail, "u.txt", "u\n", "café")
	page := e.page(e.submit("push", testRepo, "HEAD:main"))
	if strings.Contains(page, `name="edit_message_`+latin+`"`) || !strings.Contains(page, `name="edit_message_`+utf+`"`) {
		t.Fatal("wrong commit messages offered for editing")
	}
}

func TestRequestedCheckOnRevisionWithoutUpload(t *testing.T) {
	e := newEnv(t)
	a := commit(t, e.work, testName, testEmail, "a.txt", "a\n", "a")
	id := e.submit("push", testRepo, "HEAD:main")
	e.decide(id, "deny", url.Values{"edit_message_" + a: {"Add a"}})
	var body bytes.Buffer
	json.NewEncoder(&body).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo, Revises: id,
		Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: "refs/heads/main"}})
	resp, err := e.http.Post(e.api.URL+"/api/requests", "application/json", &body)
	if err != nil {
		t.Fatal(err)
	}
	var r api.Request
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	if page := e.page(r.ID); !strings.Contains(page, "not checked (the revision is waiting for its upload)") {
		t.Fatal("reserved revision not marked as waiting")
	}
	e.clock.Advance(e.cfg.ReservationExpiry + time.Minute)
	e.srv.expire(t.Context())
	mustState(t, e, r.ID, api.StateExpired)
	if page := e.page(r.ID); !strings.Contains(page, "not checked (the revision ended before its upload)") {
		t.Fatal("expired revision not marked as ended")
	}
}

func TestPRCreatePushLayout(t *testing.T) {
	e := newEnv(t)
	run(t, e.work, "git", "checkout", "-q", "-b", "feature")
	commit(t, e.work, testName, testEmail, "a.txt", "a\nb\n", "Add a\n\nWhy a is needed.")
	commit(t, e.work, testName, testEmail, "b.txt", "b\n", "Add b")
	id := e.submit("pr", "create", testRepo, "--push", "--title", "Add a and b", "--body", "PR body text", "--draft")
	page := e.page(id)
	order := []string{"Create pull request", "PR body text", "Push the head branch", "Net diff", "Incoming commits (2)"}
	for i := 1; i < len(order); i++ {
		if a, b := strings.Index(page, order[i-1]), strings.Index(page, order[i]); a < 0 || b < 0 || a > b {
			t.Fatalf("%q does not come before %q", order[i-1], order[i])
		}
	}
	for _, want := range []string{
		"<details class=\"diff-section\">\n<summary>Incoming commits (2)",
		`<span class="diff-commit-title">Add a</span>`,
		`<pre class="commit-body">Why a is needed.</pre>`,
		`data-gutter>1
2
</pre>`,
		`value="true" form="decide-form" data-edit-input checked> open the pull request as a draft`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("page lacks %q", want)
		}
	}
	if strings.Contains(page, "Author:") || strings.Contains(page, "Committer:") {
		t.Fatal("page shows commit metadata")
	}
	// Clearing the draft box is an approvable edit.
	if code := e.decide(id, "approve", url.Values{"edit_draft": {"false"}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	if code, out := e.wait(id); code != 0 || !strings.Contains(out, "draft: false, not true") {
		t.Fatalf("wait: %d %s", code, out)
	}
	if _, _, _, draft, _, _ := e.fake.PullState(testRepo, 1); draft {
		t.Fatal("PR opened as a draft")
	}
}
