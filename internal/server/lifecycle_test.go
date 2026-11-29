package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

func TestDenyAndRevise(t *testing.T) {
	e := newEnv(t)
	id := e.submit("issue", "create", testRepo, "--title", "Bug", "--body", "first text")
	if code := e.decide(id, "deny", url.Values{"reason": {"say more"}}); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	code, out := e.wait(id)
	if code != api.ExitDenied || !strings.Contains(out, "say more") || !strings.Contains(out, fmt.Sprintf("--revises %d", id)) {
		t.Fatalf("wait: %d %s", code, out)
	}
	// Approving after the deny does nothing.
	if code := e.decide(id, "approve", nil); code != http.StatusConflict {
		t.Fatalf("approve after deny: %d", code)
	}
	rev := e.submit("issue", "create", testRepo, "--title", "Bug", "--body", "second text", "--revises", fmt.Sprint(id))
	page := e.page(rev)
	for _, want := range []string{fmt.Sprintf("Revision of <a href=\"/requests/%d\">#%d</a>", id, id), "Deny reason: say more", "-first text", "+second text"} {
		if !strings.Contains(page, want) {
			t.Errorf("revision page lacks %q", want)
		}
	}
	for _, c := range e.fake.Calls() {
		if c.Method == "POST" && strings.HasSuffix(c.Path, "/issues") {
			t.Fatal("denied request reached GitHub")
		}
	}
}

func TestPushRevisionRangeDiff(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, testName, testEmail, "r.txt", "one\n", "feature")
	id := e.submit("push", testRepo, "HEAD:topic")
	e.decide(id, "deny", url.Values{"reason": {"typo"}})
	run(t, e.work, "git", "commit", "-q", "--amend", "-m", "feature, fixed")
	rev := e.submit("push", testRepo, "HEAD:topic", "--revises", fmt.Sprint(id))
	page := e.page(rev)
	if !strings.Contains(page, "Range-diff against") || !strings.Contains(page, "feature, fixed") {
		t.Fatalf("range-diff missing:\n%s", page)
	}
}

func TestExpiry(t *testing.T) {
	e := newEnv(t)
	id := e.submit("issue", "create", testRepo, "--title", "Old")
	body := e.page(id)
	e.clock.Advance(25 * time.Hour)
	// The claim checks expiry even before the sweeper runs.
	form := url.Values{"csrf": {reCSRF.FindStringSubmatch(body)[1]}, "hash": {reHash.FindStringSubmatch(body)[1]}}
	if resp, _ := e.uiDo("POST", fmt.Sprintf("/requests/%d/approve", id), form); resp.StatusCode != http.StatusConflict {
		t.Fatalf("approve after expiry: %s", resp.Status)
	}
	e.srv.expire(t.Context())
	mustState(t, e, id, api.StateExpired)
	if code, _ := e.wait(id); code != api.ExitExpired {
		t.Fatalf("wait: %d", code)
	}
	// Unused reservations expire after the reservation expiry and refuse
	// uploads from then on.
	var body2 bytes.Buffer
	json.NewEncoder(&body2).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo,
		Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: "refs/heads/late"}})
	resp, err := e.http.Post(e.api.URL+"/api/requests", "application/json", &body2)
	if err != nil {
		t.Fatal(err)
	}
	var r api.Request
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	e.clock.Advance(2 * time.Hour)
	if resp, _ := e.http.Get(e.api.URL + r.PushURL + "/info/refs?service=git-receive-pack"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expired reservation served discovery: %s", resp.Status)
	}
	e.srv.expire(t.Context())
	mustState(t, e, r.ID, api.StateExpired)
}

func TestRestartPersistenceAndUnknown(t *testing.T) {
	e := newEnv(t)
	sha := commit(t, e.work, testName, testEmail, "p.txt", "p\n", "persist")
	push := e.submit("push", testRepo, "HEAD:main")
	issue := e.submit("issue", "create", testRepo, "--title", "Persist")
	e.restart()
	mustState(t, e, push, api.StatePending)
	e.approve(push)
	if code, out := e.wait(push); code != 0 || e.remoteTip("refs/heads/main") != sha {
		t.Fatalf("after restart: %d %s", code, out)
	}

	// A request claimed but never recorded becomes unknown on restart.
	if _, err := e.srv.db.Exec(`UPDATE requests SET state = ? WHERE id = ?`, api.StateExecuting, issue); err != nil {
		t.Fatal(err)
	}
	e.restart()
	mustState(t, e, issue, api.StateUnknown)
	if code, out := e.wait(issue); code != api.ExitUnknown || !strings.Contains(out, "check GitHub") {
		t.Fatalf("unknown: %d %s", code, out)
	}
}

func TestUnknownOutcomeOnTransportError(t *testing.T) {
	e := newEnv(t)
	id := e.submit("issue", "create", testRepo, "--title", "Lost")
	e.fake.Before = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/issues") {
			// Drop the connection after the request arrived.
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return true
		}
		return false
	}
	e.approve(id)
	code, out := e.wait(id)
	if code != api.ExitUnknown || !strings.Contains(out, "may have reached GitHub") {
		t.Fatalf("wait: %d %s", code, out)
	}
	// GitHub refusing is a failure, not unknown.
	e.fake.Before = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/issues") {
			w.WriteHeader(403)
			w.Write([]byte(`{"message":"Resource not accessible by personal access token"}`))
			return true
		}
		return false
	}
	id = e.submit("issue", "create", testRepo, "--title", "Refused")
	e.approve(id)
	code, out = e.wait(id)
	if code != api.ExitFailed || !strings.Contains(out, "Resource not accessible") {
		t.Fatalf("wait: %d %s", code, out)
	}
	// A server error from GitHub does not say whether the write happened.
	e.fake.Before = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/issues") {
			w.WriteHeader(502)
			w.Write([]byte(`{"message":"Server Error"}`))
			return true
		}
		return false
	}
	id = e.submit("issue", "create", testRepo, "--title", "Bad gateway")
	e.approve(id)
	if code, out = e.wait(id); code != api.ExitUnknown {
		t.Fatalf("wait after 502: %d %s", code, out)
	}
}

func TestCancelListAndLimits(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxPending = 2 })
	a := e.submit("issue", "create", testRepo, "--title", "A")
	e.submit("issue", "create", testRepo, "--title", "B")
	code, _, errs := e.gate(append([]string{"issue", "create", testRepo, "--title", "C"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "too many pending") {
		t.Fatalf("limit: %d %s", code, errs)
	}
	code, out, _ := e.gate("list")
	if code != 0 || strings.Count(out, "\n") != 2 {
		t.Fatalf("list: %s", out)
	}
	if code, out, errs := e.gate("cancel", fmt.Sprint(a)); code != 0 {
		t.Fatalf("cancel: %s %s", out, errs)
	}
	if code, _ := e.wait(a); code != api.ExitExpired {
		t.Fatalf("wait cancelled: %d", code)
	}
	if code := e.decide(a, "approve", nil); code != http.StatusConflict {
		t.Fatalf("approve cancelled: %d", code)
	}
	// Missing agent fields are refused.
	code, _, errs = e.gate("issue", "create", testRepo, "--title", "D", "--thread", "x")
	if code != 64 {
		t.Fatalf("missing fields: %d %s", code, errs)
	}
}

func TestApproveBoundToContentHash(t *testing.T) {
	e := newEnv(t)
	id := e.submit("issue", "create", testRepo, "--title", "Bound")
	body := e.page(id)
	form := url.Values{"csrf": {reCSRF.FindStringSubmatch(body)[1]}, "hash": {"0000"}}
	if resp, _ := e.uiDo("POST", fmt.Sprintf("/requests/%d/approve", id), form); resp.StatusCode != http.StatusConflict {
		t.Fatalf("wrong hash: %s", resp.Status)
	}
	form.Set("hash", reHash.FindStringSubmatch(body)[1])
	form.Set("csrf", "wrong")
	if resp, _ := e.uiDo("POST", fmt.Sprintf("/requests/%d/approve", id), form); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong csrf: %s", resp.Status)
	}
	mustState(t, e, id, api.StatePending)
	e.approve(id)
	if code, _ := e.wait(id); code != 0 {
		t.Fatal("approve failed")
	}
	// Single use.
	form.Set("csrf", reCSRF.FindStringSubmatch(body)[1])
	if resp, _ := e.uiDo("POST", fmt.Sprintf("/requests/%d/approve", id), form); resp.StatusCode != http.StatusConflict {
		t.Fatalf("second approval: %s", resp.Status)
	}
	n := 0
	for _, c := range e.fake.Calls() {
		if c.Method == "POST" && strings.HasSuffix(c.Path, "/issues") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d issue creations", n)
	}
}

func TestRetention(t *testing.T) {
	e := newEnv(t)
	commit(t, e.work, testName, testEmail, "q.txt", "q\n", "q")
	push := e.submit("push", testRepo, "HEAD:main")
	img := filepath.Join(t.TempDir(), "x.png")
	os.WriteFile(img, pngData, 0o644)
	issue := e.submit("issue", "create", testRepo, "--title", "files", "--attach", img)
	e.approve(push)
	e.approve(issue)
	e.wait(push)
	e.wait(issue)
	e.srv.maintain(t.Context())
	if _, err := os.Stat(e.srv.receiveDir(push)); err != nil {
		t.Fatal("staging removed before retention")
	}
	e.clock.Advance(31 * 24 * time.Hour)
	e.srv.maintain(t.Context())
	for _, p := range []string{e.srv.receiveDir(push), e.srv.attachmentDir(issue)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s kept after retention", p)
		}
	}
	if e.request(push).State != api.StateDone {
		t.Fatal("metadata lost")
	}
}

func TestHistoryPagination(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxPending = 1000 })
	for i := 0; i < historyPage+5; i++ {
		e.srv.insert(t.Context(), &request{Kind: api.KindIssueCreate, State: api.StateDenied, RequesterID: "ip:x", RequesterLabel: "x",
			CallerIP: "x", Repo: testRepo, RepoID: 1, CreatedAt: e.clock.Now(), ExpiresAt: e.clock.Now()}, nil)
	}
	_, body := e.uiDo("GET", "/history?state=denied", nil)
	if strings.Count(body, `<a href="/requests/`) != historyPage {
		t.Fatalf("first page has %d rows", strings.Count(body, `<a href="/requests/`))
	}
	m := regexp.MustCompile(`<a href="(/history\?[^"]+)">Older</a>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no older link")
	}
	next := html.UnescapeString(m[1])
	if !strings.Contains(next, "before=6") || !strings.Contains(next, "state=denied") {
		t.Fatalf("older link %s", next)
	}
	_, body = e.uiDo("GET", next, nil)
	if n := strings.Count(body, `<a href="/requests/`); n != 5 || !strings.Contains(body, `href="/requests/1"`) || strings.Contains(body, ">Older<") {
		t.Fatalf("second page: %d rows", n)
	}
}

func TestMaxPendingCheckedOnInsert(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxPending = 1 })
	e.submit("issue", "create", testRepo, "--title", "A")
	// A submission that passed the early check races with the one above.
	err := e.srv.insert(t.Context(), &request{Kind: api.KindIssueCreate, State: api.StatePending, RequesterID: "ip:x", RequesterLabel: "x",
		CallerIP: "x", Repo: testRepo, RepoID: 1, CreatedAt: e.clock.Now(), ExpiresAt: e.clock.Now().Add(time.Hour)}, nil)
	var he *httpError
	if !errors.As(err, &he) || he.status != 429 {
		t.Fatalf("insert over the limit: %v", err)
	}
	var n int
	e.srv.db.QueryRow(`SELECT count(*) FROM requests`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d requests stored", n)
	}
}

func TestLateUploadNotFinalized(t *testing.T) {
	e := newEnv(t)
	var body bytes.Buffer
	json.NewEncoder(&body).Encode(api.CreateRequest{Kind: api.KindPush, Repo: testRepo,
		Fields: api.Fields{Thread: "t", Project: "p", Why: "w", Model: "m"}, Payload: api.Payload{Ref: "refs/heads/late"}})
	resp, err := e.http.Post(e.api.URL+"/api/requests", "application/json", &body)
	if err != nil {
		t.Fatal(err)
	}
	var r api.Request
	json.NewDecoder(resp.Body).Decode(&r)
	resp.Body.Close()
	// The upload completes after the reservation deadline.
	run(t, e.work, "git", "--git-dir", e.srv.receiveDir(r.ID), "update-ref", fmt.Sprintf("refs/gh-gate/%d", r.ID), e.remoteTip("refs/heads/main"))
	e.clock.Advance(e.cfg.ReservationExpiry + time.Minute)
	if err := e.srv.finalizePush(t.Context(), r.ID); err != nil {
		t.Fatal(err)
	}
	mustState(t, e, r.ID, api.StateReserved)
	e.srv.expire(t.Context())
	mustState(t, e, r.ID, api.StateExpired)
}

func TestDecidedRequestPage(t *testing.T) {
	e := newEnv(t)
	denied := e.submit("issue", "create", testRepo, "--title", "Bug", "--body", "text")
	if code := e.decide(denied, "deny", url.Values{"reason": {"too vague"}}); code != http.StatusSeeOther {
		t.Fatalf("deny: %d", code)
	}
	page := e.page(denied)
	for _, want := range []string{"Denied by the owner at", "disabled>too vague</textarea>", `deny-card chosen`, `approve-card not-chosen`} {
		if !strings.Contains(page, want) {
			t.Errorf("denied page lacks %q", want)
		}
	}
	if strings.Contains(page, `action="/requests/`) || strings.Contains(page, `name="hash"`) {
		t.Error("denied page has a decision form")
	}

	// A grant duration outside the usual presets is accepted and shown.
	approved := e.submit("issue", "create", testRepo, "--title", "Bug 2", "--body", "text")
	if code := e.decide(approved, "approve", url.Values{"grant": {"on"}, "duration": {"90m"}, "bind_project": {"on"}}); code != http.StatusSeeOther {
		t.Fatalf("approve with grant: %d", code)
	}
	page = e.page(approved)
	for _, want := range []string{"creating grant <span class=\"mono\">#1</span> for similar requests", `similar-card chosen`, `value="1h30m0s"`, `name="bind_project" checked disabled`, `name="bind_thread" disabled`} {
		if !strings.Contains(page, want) {
			t.Errorf("approved page lacks %q", want)
		}
	}
}
