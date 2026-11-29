package server

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
	"github.com/langsjo/gh-gate/internal/cli"
	"github.com/langsjo/gh-gate/internal/fakegithub"
)

const (
	testToken = "test-token"
	testName  = "Gate Owner"
	testEmail = "owner@example.com"
	testRepo  = "owner/repo"
)

var testPasswordHash = HashPassword("secret")

func TestMain(m *testing.M) {
	// Receive repositories run this binary as their pre-receive hook.
	if IsHook(os.Args[0]) {
		os.Exit(RunPreReceive(os.Stdin, os.Stderr))
	}
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Exit(m.Run())
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t      *testing.T
	root   string // fake GitHub git host
	work   string // the agent's clone
	fake   *fakegithub.Fake
	gh     *httptest.Server
	cfg    Config
	srv    *Server
	api    *httptest.Server
	ui     *httptest.Server
	clock  *fakeClock
	cookie string
	fields []string
	key    string       // the default agent's API key
	keyDir string       // holds key files
	http   *http.Client // sends the default agent's key
}

// authTransport adds the default agent's API key to requests.
type authTransport struct{ e *env }

func (a authTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if r.Header.Get("Authorization") == "" {
		r.Header.Set("Authorization", "Bearer "+a.e.key)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// newKey creates an API key and returns its token.
func (e *env) newKey(name string) string {
	e.t.Helper()
	_, token, err := e.srv.createKey(context.Background(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

// keyFile writes token to a file for the CLI's --key-file.
func (e *env) keyFile(token string) string {
	e.t.Helper()
	f, err := os.CreateTemp(e.keyDir, "key-*")
	if err != nil {
		e.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(token + "\n"); err != nil {
		e.t.Fatal(err)
	}
	return f.Name()
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

// commit creates a commit in dir with the given identity.
func commit(t *testing.T, dir, name, email, file, content, msg string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "git", "add", file)
	run(t, dir, "git", "-c", "user.name="+name, "-c", "user.email="+email, "commit", "-q", "-m", msg)
	return run(t, dir, "git", "rev-parse", "HEAD")
}

type option func(*Config)

func newEnv(t *testing.T, opts ...option) *env {
	t.Helper()
	e := &env{t: t, root: t.TempDir(), clock: &fakeClock{t: time.Unix(1_800_000_000, 0)}}
	e.fields = []string{"--thread", "t-1", "--project", "proj", "--why", "testing", "--model", "test-model"}

	// GitHub's side: a repository with history by someone else, a second
	// branch and an annotated tag.
	seed := t.TempDir()
	run(t, seed, "git", "init", "-q", "-b", "main")
	commit(t, seed, "Someone Else", "else@example.com", "README", "hello\n", "initial")
	run(t, seed, "git", "branch", "other")
	commit(t, seed, "Someone Else", "else@example.com", "README", "hello\nworld\n", "second")
	run(t, seed, "git", "-c", "user.name=Someone Else", "-c", "user.email=else@example.com", "tag", "-a", "-m", "release", "v0.1")
	run(t, seed, "git", "checkout", "-q", "other")
	commit(t, seed, "Someone Else", "else@example.com", "OTHER", "x\n", "other work")
	run(t, seed, "git", "checkout", "-q", "main")
	bare := filepath.Join(e.root, "owner", "repo.git")
	run(t, seed, "git", "clone", "-q", "--bare", seed, bare)

	e.work = t.TempDir()
	run(t, e.work, "git", "clone", "-q", bare, ".")
	run(t, e.work, "git", "config", "user.name", testName)
	run(t, e.work, "git", "config", "user.email", testEmail)

	e.fake = fakegithub.New(e.root)
	e.fake.Token = testToken
	e.gh = httptest.NewServer(e.fake)
	t.Cleanup(e.gh.Close)

	secrets := t.TempDir()
	tokenFile := filepath.Join(secrets, "token")
	hashFile := filepath.Join(secrets, "hash")
	os.WriteFile(tokenFile, []byte(testToken+"\n"), 0o600)
	os.WriteFile(hashFile, []byte(testPasswordHash+"\n"), 0o600)

	e.cfg = DefaultConfig()
	e.cfg.StateDir = t.TempDir()
	e.cfg.TokenFile = tokenFile
	e.cfg.PasswordHashFile = hashFile
	e.cfg.UIUser = "owner"
	e.cfg.CommitName, e.cfg.CommitEmail = testName, testEmail
	e.cfg.GitHubAPI, e.cfg.GitHubUploads = e.gh.URL, e.gh.URL
	e.cfg.GitHubGit = "file://" + e.root
	for _, o := range opts {
		o(&e.cfg)
	}
	e.start()
	e.keyDir = t.TempDir()
	e.key = e.newKey("test-agent")
	e.http = &http.Client{Transport: authTransport{e}}
	t.Chdir(e.work)
	return e
}

func (e *env) start() {
	srv, err := New(e.cfg, log.New(testWriter{e.t}, "server: ", 0))
	if err != nil {
		e.t.Fatal(err)
	}
	srv.now = e.clock.Now
	e.srv = srv
	e.api = httptest.NewServer(srv.APIHandler())
	e.ui = httptest.NewServer(srv.UIHandler())
	e.t.Cleanup(e.stop)
	e.cookie = ""
}

func (e *env) stop() {
	if e.srv == nil {
		return
	}
	e.api.Close()
	e.ui.Close()
	e.srv.Close()
	e.srv = nil
}

// restart simulates a gate restart on the same state directory.
func (e *env) restart() {
	e.stop()
	e.start()
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// gate runs the CLI against the agent API.
func (e *env) gate(args ...string) (int, string, string) {
	return e.gateURL(e.api.URL, args...)
}

func (e *env) gateURL(u string, args ...string) (int, string, string) {
	return e.gateAs(e.key, u, args...)
}

// gateAs runs the CLI with the API key token.
func (e *env) gateAs(token, u string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := cli.Main(append([]string{"--url", u, "--key-file", e.keyFile(token)}, args...), strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

// submit runs a request-creating CLI command with the agent fields and
// returns the new request id.
func (e *env) submit(args ...string) int64 {
	e.t.Helper()
	code, out, errs := e.gate(append(args, e.fields...)...)
	if code != 0 {
		e.t.Fatalf("gh-gate %v: exit %d\n%s%s", args, code, out, errs)
	}
	var id int64
	if _, err := fmt.Sscanf(out, "request #%d", &id); err != nil {
		e.t.Fatalf("no request id in %q", out)
	}
	return id
}

var (
	reCSRF = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	reHash = regexp.MustCompile(`name="hash" value="([^"]+)"`)
)

func (e *env) login() {
	e.t.Helper()
	if e.cookie != "" {
		return
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", e.ui.URL+"/login", strings.NewReader(url.Values{"username": {"owner"}, "password": {"secret"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", "192.0.2.10")
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			e.cookie = ck.Value
		}
	}
	if e.cookie == "" {
		e.t.Fatalf("login failed: %s", resp.Status)
	}
}

func (e *env) uiDo(method, path string, form url.Values) (*http.Response, string) {
	e.t.Helper()
	e.login()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, e.ui.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: e.cookie})
	req.Header.Set("X-Forwarded-For", "192.0.2.10")
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *env) page(id int64) string {
	e.t.Helper()
	resp, body := e.uiDo("GET", fmt.Sprintf("/requests/%d", id), nil)
	if resp.StatusCode != 200 {
		e.t.Fatalf("request page: %s: %s", resp.Status, body)
	}
	return html.UnescapeString(body)
}

// decide posts a decision form from the request page and returns the status.
func (e *env) decide(id int64, action string, extra url.Values) int {
	e.t.Helper()
	body := e.page(id)
	form := url.Values{}
	if m := reCSRF.FindStringSubmatch(body); m != nil {
		form.Set("csrf", m[1])
	}
	if m := reHash.FindStringSubmatch(body); m != nil {
		form.Set("hash", m[1])
	}
	for k, v := range extra {
		form[k] = v
	}
	resp, b := e.uiDo("POST", fmt.Sprintf("/requests/%d/%s", id, action), form)
	if resp.StatusCode >= 400 {
		e.t.Logf("%s #%d: %s: %s", action, id, resp.Status, b)
	}
	return resp.StatusCode
}

func (e *env) approve(id int64) {
	e.t.Helper()
	if code := e.decide(id, "approve", nil); code != http.StatusSeeOther {
		e.t.Fatalf("approve #%d: status %d", id, code)
	}
}

func (e *env) csrf() string {
	e.t.Helper()
	_, body := e.uiDo("GET", "/grants", nil)
	m := reCSRF.FindStringSubmatch(body)
	if m == nil {
		e.t.Fatal("no csrf token")
	}
	return m[1]
}

// wait runs `gh-gate wait` and returns its exit code and output.
func (e *env) wait(id int64) (int, string) {
	code, out, errs := e.gate("wait", fmt.Sprint(id))
	return code, out + errs
}

func (e *env) request(id int64) *request {
	e.t.Helper()
	r, err := e.srv.getRequest(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) remoteTip(ref string) string {
	out, err := exec.Command("git", "--git-dir", filepath.Join(e.root, "owner", "repo.git"), "rev-parse", "--verify", "-q", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// proxy returns a reverse proxy to the agent API that reports clientIP in
// X-Forwarded-For, as a trusted proxy would, and authenticates with the API
// key token. Empty values leave the request unchanged.
func (e *env) proxy(clientIP, token string) *httptest.Server {
	target, _ := url.Parse(e.api.URL)
	rp := httputil.NewSingleHostReverseProxy(target)
	director := rp.Director
	rp.Director = func(r *http.Request) {
		director(r)
		if clientIP != "" {
			r.Header["X-Forwarded-For"] = []string{clientIP}
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
	}
	s := httptest.NewServer(rp)
	e.t.Cleanup(s.Close)
	return s
}

func trustLocal(c *Config) {
	c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
}

func mustState(t *testing.T, e *env, id int64, want string) {
	t.Helper()
	if got := e.request(id).State; got != want {
		t.Fatalf("#%d state %s, want %s (result %+v)", id, got, want, e.request(id).Result)
	}
}

// awaitPending returns the id of the single pending request, failing if the
// CLI running in the background (done) exits first or nothing shows up.
func (e *env) awaitPending(done <-chan struct{}, output func() string) int64 {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		rows, _ := e.srv.listRequests(context.Background(), `state = ?`, api.StatePending)
		if len(rows) == 1 {
			return rows[0].ID
		}
		select {
		case <-done:
			e.t.Fatalf("command exited without a pending request:\n%s", output())
		case <-time.After(20 * time.Millisecond):
		}
	}
	e.t.Fatal("no pending request")
	return 0
}
