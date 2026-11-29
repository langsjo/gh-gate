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
	"strings"
	"testing"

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

func TestTailscaleIdentity(t *testing.T) {
	var sock string
	e := newEnv(t, trustLocal, func(c *Config) {
		sock = fakeTailscaled(t, map[string][2]string{"100.64.0.1": {"nStable1", "agent-host-1"}, "100.64.0.2": {"nStable2", "agent-host-2"}})
		c.Tailscale, c.TailscaleSocket = true, sock
	})
	a := e.proxy("100.64.0.1")
	outsider := e.proxy("203.0.113.9")
	code, out, errs := e.gateURL(a.URL, append([]string{"issue", "create", testRepo, "--title", "x"}, e.fields...)...)
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	var id int64
	fmt.Sscanf(out, "request #%d", &id)
	r := e.request(id)
	if r.RequesterID != "node:nStable1" || r.RequesterLabel != "agent-host-1.tail.example [tag:agent]" || r.CallerIP != "100.64.0.1" {
		t.Fatalf("identity %q %q %q", r.RequesterID, r.RequesterLabel, r.CallerIP)
	}
	code, _, errs = e.gateURL(outsider.URL, append([]string{"issue", "create", testRepo, "--title", "x"}, e.fields...)...)
	if code != cliRefused || !strings.Contains(errs, "tailnet identity") {
		t.Fatalf("non-tailnet caller: %d %s", code, errs)
	}
	// Grants bind the node's stable id.
	e.decide(id, "approve", url.Values{"grant": {"on"}, "duration": {"1h"}})
	var g string
	e.srv.db.QueryRow(`SELECT requester_id FROM grants`).Scan(&g)
	if g != "node:nStable1" {
		t.Fatalf("grant bound to %q", g)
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
	if resp, _ := http.Get(e.api.URL + "/api/requests/999"); resp.StatusCode != 404 {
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
