package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

// TestLive exercises the real GitHub path against a sandbox repository. It
// runs only when GH_GATE_LIVE_TOKEN_FILE (a token with Contents, Pull
// requests and Issues write access) and GH_GATE_LIVE_REPO (owner/name) are
// set. It creates and cleans up branches, PRs, issues, comments and uploads
// in that repository only.
func TestLive(t *testing.T) {
	tokenFile, repo := os.Getenv("GH_GATE_LIVE_TOKEN_FILE"), os.Getenv("GH_GATE_LIVE_REPO")
	if tokenFile == "" || repo == "" {
		t.Skip("set GH_GATE_LIVE_TOKEN_FILE and GH_GATE_LIVE_REPO to run")
	}
	tokenBytes, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(tokenBytes))

	rest := func(method, path string, in, out any) int {
		t.Helper()
		var body io.Reader
		if in != nil {
			b, _ := json.Marshal(in)
			body = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, "https://api.github.com"+path, body)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if out != nil {
			json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	stamp := time.Now().UTC().Format("20060102-150405")
	base, head := "gh-gate-live-"+stamp+"-base", "gh-gate-live-"+stamp+"-head"
	var prNumber, issueNumber int
	t.Cleanup(func() {
		if prNumber != 0 {
			rest("PATCH", fmt.Sprintf("/repos/%s/pulls/%d", repo, prNumber), map[string]string{"state": "closed"}, nil)
		}
		if issueNumber != 0 {
			rest("PATCH", fmt.Sprintf("/repos/%s/issues/%d", repo, issueNumber), map[string]string{"state": "closed"}, nil)
		}
		for _, b := range []string{head, base} {
			rest("DELETE", fmt.Sprintf("/repos/%s/git/refs/heads/%s", repo, b), nil, nil)
		}
	})

	e := &env{t: t, clock: &fakeClock{t: time.Now()}}
	e.fields = []string{"--thread", "live-" + stamp, "--project", "gh-gate", "--why", "live check", "--model", "test"}
	e.cfg = DefaultConfig()
	e.cfg.StateDir = t.TempDir()
	e.cfg.TokenFile = tokenFile
	hashFile := filepath.Join(t.TempDir(), "hash")
	os.WriteFile(hashFile, []byte(testPasswordHash), 0o600)
	e.cfg.PasswordHashFile = hashFile
	e.cfg.UIUser = "owner"
	e.cfg.CommitName, e.cfg.CommitEmail = "gh-gate live test", "gh-gate-live@example.invalid"
	srv, err := New(e.cfg, log.New(testWriter{t}, "server: ", 0))
	if err != nil {
		t.Fatal(err)
	}
	e.srv = srv
	e.api, e.ui = httptest.NewServer(srv.APIHandler()), httptest.NewServer(srv.UIHandler())
	t.Cleanup(e.stop)

	// The agent's own clone, read directly from GitHub.
	e.work = t.TempDir()
	clone := exec.Command("git", "clone", "-q", "https://github.com/"+repo+".git", e.work)
	clone.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token)))
	if out, err := clone.CombinedOutput(); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	t.Chdir(e.work)
	run(t, e.work, "git", "config", "user.name", e.cfg.CommitName)
	run(t, e.work, "git", "config", "user.email", e.cfg.CommitEmail)

	approve := func(id int64) (int, string) {
		t.Helper()
		e.approve(id)
		return e.wait(id)
	}
	mustOK := func(what string, code int, out string) {
		t.Helper()
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", what, code, out)
		}
		t.Logf("%s: %s", what, strings.TrimSpace(out))
	}

	// New branch, then a fast-forward on top of it.
	baseSHA := commit(t, e.work, e.cfg.CommitName, e.cfg.CommitEmail, "gh-gate-live/"+stamp+".txt", "base\n", "gh-gate live check: base")
	id := e.submit("push", repo, "HEAD:"+base)
	if c := e.request(id).Pinned.Commits; len(c) != 1 || c[0] != baseSHA {
		t.Fatalf("incoming commits %v", c)
	}
	code, out := approve(id)
	mustOK("push new branch", code, out)
	headSHA := commit(t, e.work, e.cfg.CommitName, e.cfg.CommitEmail, "gh-gate-live/"+stamp+".txt", "base\nhead\n", "gh-gate live check: head")
	code, out = approve(e.submit("push", repo, "HEAD:"+head))
	mustOK("push head branch", code, out)
	var br struct {
		Commit struct{ SHA string } `json:"commit"`
	}
	rest("GET", fmt.Sprintf("/repos/%s/branches/%s", repo, head), nil, &br)
	if br.Commit.SHA != headSHA {
		t.Fatalf("head branch at %s, want %s", br.Commit.SHA, headSHA)
	}

	// A target moved after the request fails the lease on GitHub.
	commit(t, e.work, e.cfg.CommitName, e.cfg.CommitEmail, "gh-gate-live/"+stamp+".txt", "base\nhead\nmore\n", "gh-gate live check: more")
	id = e.submit("push", repo, "HEAD:"+head)
	var refOut struct{}
	if code := rest("PATCH", fmt.Sprintf("/repos/%s/git/refs/heads/%s", repo, head), map[string]any{"sha": baseSHA, "force": true}, &refOut); code != 200 {
		t.Fatalf("move head branch: %d", code)
	}
	code, out = approve(id)
	if code != api.ExitFailed {
		t.Fatalf("lease: exit %d %s", code, out)
	}
	t.Logf("lease refused as expected: %s", strings.TrimSpace(out))
	rest("PATCH", fmt.Sprintf("/repos/%s/git/refs/heads/%s", repo, head), map[string]any{"sha": headSHA, "force": true}, nil)

	// Draft PR with an attachment, then ready, comment, merge.
	img := filepath.Join(t.TempDir(), "pixel.png")
	pixel, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	os.WriteFile(img, pixel, 0o644)
	id = e.submit("pr", "create", repo, "--base", base, "--head", head, "--title", "gh-gate live check "+stamp,
		"--body", "Opened by the gh-gate live check; closed automatically.", "--attach", img+"#one pixel", "--draft")
	code, out = approve(id)
	mustOK("pr create", code, out)
	fmt.Sscanf(out[strings.LastIndex(out, "/pull/")+len("/pull/"):], "%d", &prNumber)
	var pr struct {
		Body  string `json:"body"`
		Draft bool   `json:"draft"`
	}
	rest("GET", fmt.Sprintf("/repos/%s/pulls/%d", repo, prNumber), nil, &pr)
	if !pr.Draft || !strings.Contains(pr.Body, "![one pixel](https://github.com/user-attachments/assets/") {
		t.Fatalf("PR draft=%v body %q", pr.Draft, pr.Body)
	}
	code, out = approve(e.submit("pr", "edit", repo, fmt.Sprint(prNumber), "--ready"))
	mustOK("pr ready", code, out)
	code, out = approve(e.submit("pr", "edit", repo, fmt.Sprint(prNumber), "--title", "gh-gate live check "+stamp+" (edited)"))
	mustOK("pr edit", code, out)

	// A grant from the first comment covers the second.
	id = e.submit("comment", repo, fmt.Sprint(prNumber), "--body", "First comment from the gh-gate live check.")
	if code := e.decide(id, "approve", url.Values{"grant": {"on"}, "duration": {"1h"}}); code != http.StatusSeeOther {
		t.Fatalf("approve with grant: %d", code)
	}
	code, out = e.wait(id)
	mustOK("comment", code, out)
	code, out, errs := e.gate(append([]string{"comment", repo, fmt.Sprint(prNumber), "--body", "Second comment, approved by grant.", "--wait"}, e.fields...)...)
	if !strings.Contains(out, "approved by grant") {
		t.Fatalf("granted comment: %d %s %s", code, out, errs)
	}
	mustOK("granted comment", code, out)

	code, out = approve(e.submit("pr", "merge", repo, fmt.Sprint(prNumber), "--method", "squash"))
	mustOK("pr merge", code, out)
	var merged struct {
		Merged bool `json:"merged"`
	}
	rest("GET", fmt.Sprintf("/repos/%s/pulls/%d", repo, prNumber), nil, &merged)
	if !merged.Merged {
		t.Fatal("PR not merged")
	}

	// Issue create, edit, comment.
	id = e.submit("issue", "create", repo, "--title", "gh-gate live check "+stamp, "--body", "Opened by the gh-gate live check.")
	code, out = approve(id)
	mustOK("issue create", code, out)
	fmt.Sscanf(out[strings.LastIndex(out, "/issues/")+len("/issues/"):], "%d", &issueNumber)
	code, out = approve(e.submit("issue", "edit", repo, fmt.Sprint(issueNumber), "--body", "Edited by the gh-gate live check; closed automatically."))
	mustOK("issue edit", code, out)
	code, out = approve(e.submit("issue", "comment", repo, fmt.Sprint(issueNumber), "--body", "Comment from the gh-gate live check."))
	mustOK("issue comment", code, out)

	// Branch deletions through the gate.
	for _, b := range []string{head, base} {
		code, out = approve(e.submit("push", repo, ":"+b))
		mustOK("delete "+b, code, out)
		if code := rest("GET", fmt.Sprintf("/repos/%s/branches/%s", repo, b), nil, nil); code != 404 {
			t.Fatalf("%s still exists: %d", b, code)
		}
	}
}
