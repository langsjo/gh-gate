package server

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOwnerEditsPRCreate(t *testing.T) {
	e := newEnv(t)
	e.pushBranch("feature")
	id := e.submit("pr", "create", testRepo, "--base", "main", "--head", "feature", "--title", "Add feature",
		"--body", "line one\nline two\nline three")
	page := e.page(id)
	if !strings.Contains(page, "Edit before approving") || !strings.Contains(page, `name="edit_title"`) || !strings.Contains(page, `name="edit_body"`) {
		t.Fatal("edit fields missing")
	}

	for _, bad := range []url.Values{
		{"edit_title": {"  "}},
		{"edit_title": {"two\nlines"}},
		{"edit_body": {"![x](gh-gate-attachment:0)"}},
	} {
		if code := e.decide(id, "approve", bad); code != http.StatusBadRequest {
			t.Fatalf("edit %v: status %d", bad, code)
		}
	}
	mustState(t, e, id, "pending")

	// Browsers send textarea line breaks as CRLF.
	if code := e.decide(id, "approve", url.Values{"edit_title": {"Add the feature"}, "edit_body": {"line one\r\nline 2\r\nline three"}}); code != http.StatusSeeOther {
		t.Fatalf("approve: %d", code)
	}
	code, out := e.wait(id)
	if code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	for _, want := range []string{"The owner edited this request", "title:\n  @@ -1 +1 @@\n  -Add feature\n  +Add the feature\n",
		"body:\n  @@ -1,3 +1,3 @@\n   line one\n  -line two\n  +line 2\n   line three\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("wait output lacks %q:\n%s", want, out)
		}
	}
	if title, body, _, _, _, _ := e.fake.PullState(testRepo, 1); title != "Add the feature" || body != "line one\nline 2\nline three" {
		t.Fatalf("posted %q %q", title, body)
	}
	r := e.request(id)
	if *r.Payload.Title != "Add feature" || len(r.Edits) != 2 {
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
