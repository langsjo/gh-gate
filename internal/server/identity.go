package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

// identity is the trusted requester: an API key.
type identity struct {
	ID    string // "key:<id>"
	Label string // the key's name
	IP    string // network origin, for information
}

// ParsePrefixes parses addresses and CIDR prefixes.
func ParsePrefixes(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("invalid trusted proxy %q", s)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

func trusted(list []netip.Prefix, a netip.Addr) bool {
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// callerIP returns the TCP peer address, or, when the peer is a trusted proxy,
// the right-most X-Forwarded-For entry that is not a trusted proxy.
func callerIP(r *http.Request, proxies []netip.Prefix) (netip.Addr, error) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("bad remote address %q", r.RemoteAddr)
	}
	peer := ap.Addr().Unmap()
	if !trusted(proxies, peer) {
		return peer, nil
	}
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return netip.Addr{}, errors.New("trusted proxy sent no X-Forwarded-For")
	}
	var hops []netip.Addr
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			a, err := netip.ParseAddr(strings.TrimSpace(part))
			if err != nil {
				return netip.Addr{}, fmt.Errorf("malformed X-Forwarded-For entry %q", strings.TrimSpace(part))
			}
			hops = append(hops, a.Unmap())
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		if !trusted(proxies, hops[i]) {
			return hops[i], nil
		}
	}
	return hops[0], nil
}

// identify authenticates an agent API call by its API key, which is the
// requester identity. The caller's network address, with its tailnet node
// when the Tailscale integration is enabled, is recorded for information.
func (s *Server) identify(r *http.Request) (identity, error) {
	ip, err := callerIP(r, s.cfg.TrustedProxies)
	if err != nil {
		return identity{}, errf(403, "%v", err)
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return identity{}, errf(401, "an API key is required; create one on the gate's API keys page")
	}
	k, err := s.keyByToken(r.Context(), token)
	if err != nil {
		return identity{}, err
	}
	where := ip.String()
	if s.whois != nil {
		if node, err := s.whois(r.Context(), ip); err == nil {
			where += " (" + node.Label + ")"
		}
	}
	return identity{ID: k.requesterID(), Label: k.Name, IP: where}, nil
}

// tailscaleWhoIs queries tailscaled's LocalAPI over its unix socket.
func tailscaleWhoIs(socket string) func(context.Context, netip.Addr) (identity, error) {
	hc := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
	return func(ctx context.Context, ip netip.Addr) (identity, error) {
		req, err := http.NewRequestWithContext(ctx, "GET", "http://local-tailscaled.sock/localapi/v0/whois?addr="+url.QueryEscape(ip.String()), nil)
		if err != nil {
			return identity{}, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return identity{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return identity{}, fmt.Errorf("whois returned %s", resp.Status)
		}
		var w struct {
			Node struct {
				StableID     string   `json:"StableID"`
				Name         string   `json:"Name"`
				ComputedName string   `json:"ComputedName"`
				Tags         []string `json:"Tags"`
			} `json:"Node"`
			UserProfile struct {
				LoginName string `json:"LoginName"`
			} `json:"UserProfile"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&w); err != nil {
			return identity{}, err
		}
		if w.Node.StableID == "" {
			return identity{}, errors.New("whois returned no node")
		}
		label := firstNonEmpty(strings.TrimSuffix(w.Node.Name, "."), w.Node.ComputedName, w.Node.StableID)
		if len(w.Node.Tags) > 0 {
			label += " [" + strings.Join(w.Node.Tags, ",") + "]"
		} else if w.UserProfile.LoginName != "" {
			label += " (" + w.UserProfile.LoginName + ")"
		}
		return identity{ID: "node:" + w.Node.StableID, Label: label}, nil
	}
}

// limiter allows n events per window per key.
type limiter struct {
	mu     sync.Mutex
	n      int
	window time.Duration
	hits   map[string][]time.Time
	swept  time.Time
}

func newLimiter(n int, window time.Duration) *limiter {
	return &limiter{n: n, window: window, hits: map[string][]time.Time{}}
}

func (l *limiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-l.window)
	if len(l.hits) > 1024 && now.Sub(l.swept) >= l.window {
		l.swept = now
		for k, h := range l.hits {
			if len(h) == 0 || h[len(h)-1].Before(cut) {
				delete(l.hits, k)
			}
		}
	}
	h := l.hits[key]
	for len(h) > 0 && h[0].Before(cut) {
		h = h[1:]
	}
	if len(h) >= l.n {
		l.hits[key] = h
		return false
	}
	l.hits[key] = append(h, now)
	return true
}

type argonParams struct {
	memory  uint32
	time    uint32
	threads uint8
	salt    []byte
	key     []byte
}

// parseArgon2 parses a PHC-format argon2id hash.
func parseArgon2(s string) (*argonParams, error) {
	parts := strings.Split(s, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != "v=19" {
		return nil, errors.New("expected an argon2id hash ($argon2id$v=19$m=...,t=...,p=...$salt$hash)")
	}
	var p argonParams
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads); err != nil {
		return nil, fmt.Errorf("argon2id parameters: %w", err)
	}
	var err error
	if p.salt, err = base64.RawStdEncoding.DecodeString(parts[4]); err != nil {
		return nil, fmt.Errorf("argon2id salt: %w", err)
	}
	if p.key, err = base64.RawStdEncoding.DecodeString(parts[5]); err != nil {
		return nil, fmt.Errorf("argon2id hash: %w", err)
	}
	if len(p.key) == 0 || p.time == 0 || p.threads == 0 {
		return nil, errors.New("argon2id hash has invalid parameters")
	}
	return &p, nil
}

func verifyPassword(hash, password string) bool {
	p, err := parseArgon2(hash)
	if err != nil {
		return false
	}
	key := argon2.IDKey([]byte(password), p.salt, p.time, p.memory, p.threads, uint32(len(p.key)))
	return subtle.ConstantTimeCompare(key, p.key) == 1
}

// HashPassword returns a PHC-format argon2id hash.
func HashPassword(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	const m, t, p = 64 * 1024, 3, 4
	key := argon2.IDKey([]byte(password), salt, t, m, p, 32)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", m, t, p,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}
