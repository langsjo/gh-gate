package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

func TestCallerIP(t *testing.T) {
	proxies, err := ParsePrefixes([]string{"10.0.0.1", "192.168.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		peer string
		xff  []string
		want string
		err  bool
	}{
		{"203.0.113.5:1234", nil, "203.0.113.5", false},
		{"203.0.113.5:1234", []string{"1.2.3.4"}, "203.0.113.5", false}, // untrusted peer: header ignored
		{"10.0.0.1:1234", []string{"100.64.0.7"}, "100.64.0.7", false},
		{"10.0.0.1:1234", []string{"6.6.6.6, 100.64.0.7"}, "100.64.0.7", false},     // spoofed left entry ignored
		{"10.0.0.1:1234", []string{"100.64.0.7, 192.168.1.1"}, "100.64.0.7", false}, // chained trusted proxy skipped
		{"10.0.0.1:1234", []string{"6.6.6.6", "100.64.0.7"}, "100.64.0.7", false},   // several headers
		{"10.0.0.1:1234", []string{"192.168.1.1"}, "192.168.1.1", false},            // all trusted: left-most
		{"[::ffff:10.0.0.1]:1234", []string{"100.64.0.7"}, "100.64.0.7", false},
		{"10.0.0.1:1234", nil, "", true},
		{"10.0.0.1:1234", []string{"100.64.0.7, garbage"}, "", true},
		{"10.0.0.1:1234", []string{"100.64.0.7:443"}, "", true},
		{"10.0.0.1:1234", []string{""}, "", true},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		got, err := callerIP(r, proxies)
		if c.err {
			if err == nil {
				t.Errorf("%s %v: want error, got %s", c.peer, c.xff, got)
			}
			continue
		}
		if err != nil || got.String() != c.want {
			t.Errorf("%s %v: got %s %v, want %s", c.peer, c.xff, got, err, c.want)
		}
	}
	if _, err := ParsePrefixes([]string{"not-an-ip"}); err == nil {
		t.Error("invalid proxy accepted")
	}
}

// fakeTailscaled serves the LocalAPI whois endpoint on a unix socket.
func fakeTailscaled(t *testing.T, nodes map[string][2]string) string {
	sock := filepath.Join(t.TempDir(), "tailscaled.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/localapi/v0/whois" || r.Host != "local-tailscaled.sock" {
			http.NotFound(w, r)
			return
		}
		n, ok := nodes[r.URL.Query().Get("addr")]
		if !ok {
			http.Error(w, "no match for IP:port", 404)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"Node":        map[string]any{"ID": 1, "StableID": n[0], "Name": n[1] + ".tail.example.", "Tags": []string{"tag:agent"}},
			"UserProfile": map[string]any{"LoginName": "tagged-devices"},
		})
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func TestTailscaleOrigin(t *testing.T) {
	e := newEnv(t, trustLocal, func(c *Config) {
		c.Tailscale, c.TailscaleSocket = true, fakeTailscaled(t, map[string][2]string{"100.64.0.1": {"nStable1", "agent-host-1"}})
	})
	// The tailnet node is recorded for information; the key is the identity,
	// and callers outside the tailnet are not refused.
	for _, ip := range []string{"100.64.0.1", "203.0.113.9"} {
		p := e.proxy(ip, "")
		code, out, errs := e.gateURL(p.URL, append([]string{"issue", "create", testRepo, "--title", "x"}, e.fields...)...)
		if code != 0 {
			t.Fatalf("%s: %d %s %s", ip, code, out, errs)
		}
		var id int64
		fmt.Sscanf(out, "request #%d", &id)
		r := e.request(id)
		want := ip
		if ip == "100.64.0.1" {
			want = "100.64.0.1 (agent-host-1.tail.example [tag:agent])"
		}
		if r.RequesterID != "key:1" || r.RequesterLabel != "test-agent" || r.CallerIP != want {
			t.Fatalf("identity %q %q %q", r.RequesterID, r.RequesterLabel, r.CallerIP)
		}
	}
}

func TestAPIKeys(t *testing.T) {
	e := newEnv(t)
	call := func(token string) int {
		req, _ := http.NewRequest("GET", e.api.URL+"/api/requests", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := call(""); code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", code)
	}
	if code := call("ghgate_wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong key: %d", code)
	}
	if code := call(e.key); code != 200 {
		t.Fatalf("valid key: %d", code)
	}
	if code, _, errs := e.gateAs("", e.api.URL, "list"); code != 64 || !strings.Contains(errs, "API key is required") {
		t.Fatalf("CLI without key: %d %s", code, errs)
	}

	// The keys page creates a key and shows its token once.
	resp, body := e.uiDo("POST", "/keys", url.Values{"csrf": {e.csrf()}, "name": {"ci bot"}})
	m := regexp.MustCompile(`ghgate_[0-9a-f]{64}`).FindString(body)
	if resp.StatusCode != 200 || m == "" {
		t.Fatalf("create key: %s", resp.Status)
	}
	if _, page := e.uiDo("GET", "/keys", nil); strings.Contains(page, m) || !strings.Contains(page, "ci bot") {
		t.Fatal("keys page shows the token again or misses the key")
	}
	if resp, _ := e.uiDo("POST", "/keys", url.Values{"csrf": {e.csrf()}, "name": {"ci bot"}}); resp.StatusCode != 400 {
		t.Fatalf("duplicate name: %s", resp.Status)
	}

	// The key's name is the requester; grants bind to the key.
	id := e.submit("issue", "create", testRepo, "--title", "x")
	if r := e.request(id); r.RequesterID != "key:1" || r.RequesterLabel != "test-agent" {
		t.Fatalf("requester %q %q", r.RequesterID, r.RequesterLabel)
	}
	if !strings.Contains(e.page(id), "test-agent") {
		t.Fatal("key name not shown on the request page")
	}
	e.decide(id, "approve", url.Values{"grant": {"on"}, "duration": {"1h"}})
	if code, out := e.wait(id); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	// Another key does not see or use the first key's requests and grants.
	code, out, errs := e.gateAs(m, e.api.URL, append([]string{"issue", "create", testRepo, "--title", "y"}, e.fields...)...)
	var other int64
	if _, err := fmt.Sscanf(out, "request #%d", &other); code != 0 || err != nil {
		t.Fatalf("second key: %d %s %s", code, out, errs)
	}
	mustState(t, e, other, api.StatePending)
	if code, _, _ := e.gateAs(m, e.api.URL, "status", fmt.Sprint(id)); code == 0 {
		t.Fatal("second key read the first key's request")
	}

	// Revoking a key refuses it and revokes its grants.
	if resp, _ := e.uiDo("POST", "/keys/1/revoke", url.Values{"csrf": {e.csrf()}}); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke: %s", resp.Status)
	}
	if code := call(e.key); code != http.StatusUnauthorized {
		t.Fatalf("revoked key: %d", code)
	}
	var active int
	e.srv.db.QueryRow(`SELECT count(*) FROM grants WHERE revoked_at = 0`).Scan(&active)
	if active != 0 {
		t.Fatalf("%d grants of the revoked key still active", active)
	}
}

func TestUISecurity(t *testing.T) {
	e := newEnv(t)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(e.ui.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/login" {
		t.Fatalf("unauthenticated: %s", resp.Status)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") || resp.Header.Get("X-Frame-Options") != "DENY" {
		t.Fatal("security headers missing")
	}
	for i := 0; i < 5; i++ {
		resp, _ := c.PostForm(e.ui.URL+"/login", url.Values{"username": {"owner"}, "password": {"wrong"}})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong password: %s", resp.Status)
		}
	}
	resp, _ = c.PostForm(e.ui.URL+"/login", url.Values{"username": {"owner"}, "password": {"secret"}})
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limit: %s", resp.Status)
	}
	e.clock.Advance(2 * 60e9)
	resp, _ = c.PostForm(e.ui.URL+"/login", url.Values{"username": {"owner"}, "password": {"secret"}})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login: %s", resp.Status)
	}
	var ck *http.Cookie
	for _, x := range resp.Cookies() {
		if x.Name == sessionCookie {
			ck = x
		}
	}
	raw := resp.Header.Get("Set-Cookie")
	if ck == nil || !ck.HttpOnly || !ck.Secure || ck.SameSite != http.SameSiteStrictMode || ck.Domain != "" || ck.MaxAge != 30*24*3600 || strings.Contains(strings.ToLower(raw), "domain=") {
		t.Fatalf("cookie %s", raw)
	}
	e.cookie = ck.Value

	// Agent-written text is escaped.
	e.fields = []string{"--thread", "<b>t</b>", "--project", "p", "--why", `<img src=x onerror=alert(1)>`, "--model", "m"}
	id := e.submit("issue", "create", testRepo, "--title", "<script>x</script>")
	_, body := e.uiDo("GET", fmt.Sprintf("/requests/%d", id), nil)
	if strings.Contains(body, "<b>t</b>") || strings.Contains(body, "<img src=x") || strings.Contains(body, "<script>x") {
		t.Fatal("agent text not escaped")
	}

	// The agent API serves no HTML and ignores the session cookie.
	for _, path := range []string{"/", "/login", fmt.Sprintf("/requests/%d", id), "/grants"} {
		req, _ := http.NewRequest("GET", e.api.URL+path, nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: e.cookie})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 404 || strings.Contains(string(b), "<") {
			t.Fatalf("agent API %s: %s %s", path, resp.Status, b)
		}
	}
	form := url.Values{"csrf": {e.csrf()}, "hash": {e.request(id).ContentHash}}
	req, _ := http.NewRequest("POST", e.api.URL+fmt.Sprintf("/requests/%d/approve", id), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: e.cookie})
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != 404 && resp.StatusCode != 405 {
		t.Fatalf("approve via agent API: %s", resp.Status)
	}
	mustState(t, e, id, api.StatePending)

	// Requests are visible only to their requester through the agent API.
	if resp, _ := e.http.Get(e.api.URL + "/api/requests/999"); resp.StatusCode != 404 {
		t.Fatalf("missing request: %s", resp.Status)
	}
}

func TestTokenExpiryBanner(t *testing.T) {
	e := newEnv(t)
	e.fake.TokenExpiry = e.clock.Now().Add(5 * 24 * 3600e9).UTC().Format("2006-01-02 15:04:05 MST")
	e.submit("issue", "create", testRepo, "--title", "x")
	_, body := e.uiDo("GET", "/", nil)
	if !strings.Contains(body, "The GitHub token expires") {
		t.Fatal("token banner missing")
	}
}

func TestAgentAPIRefusesBrowserRequests(t *testing.T) {
	e := newEnv(t)
	body := `{"kind":"issue-create","repo":"owner/repo","fields":{"thread":"t","project":"p","why":"w","model":"m"},"payload":{"title":"x"}}`
	for _, h := range [][2]string{{"Origin", "https://evil.example"}, {"Origin", "null"}, {"Sec-Fetch-Site", "cross-site"}} {
		req, _ := http.NewRequest("POST", e.api.URL+"/api/requests", strings.NewReader(body))
		req.Header.Set("Content-Type", "text/plain")
		req.Header.Set(h[0], h[1])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %s: status %d", h[0], h[1], resp.StatusCode)
		}
	}
	if rows, _ := e.srv.listRequests(t.Context(), `1 = 1`); len(rows) != 0 {
		t.Fatalf("browser request stored: %d rows", len(rows))
	}
}

func TestStatusPollRechecksKey(t *testing.T) {
	e := newEnv(t)
	id := e.submit("issue", "create", testRepo, "--title", "x")
	got := make(chan int, 1)
	go func() {
		resp, err := e.http.Get(fmt.Sprintf("%s/api/requests/%d?wait=2", e.api.URL, id))
		if err != nil {
			got <- 0
			return
		}
		resp.Body.Close()
		got <- resp.StatusCode
	}()
	time.Sleep(500 * time.Millisecond)
	if err := e.srv.revokeKey(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if code := <-got; code != http.StatusUnauthorized {
		t.Fatalf("poll after revocation: %d", code)
	}
}
