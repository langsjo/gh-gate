// Package server implements gh-gate-server: the agent API, the git receive
// endpoint, the approval UI and the execution of approved requests.
package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
)

// Config is the server configuration. Durations and sizes are always set;
// see DefaultConfig.
type Config struct {
	UIListen  string
	APIListen string
	// TrustedProxies may set X-Forwarded-For.
	TrustedProxies []netip.Prefix

	TokenFile        string
	UIUser           string
	PasswordHashFile string

	CommitName  string
	CommitEmail string

	RequestExpiry      time.Duration
	ReservationExpiry  time.Duration
	MaxPending         int
	MaxPackBytes       int64
	MaxAttachmentBytes int64
	Retention          time.Duration
	SecureCookie       bool
	StateDir           string

	Tailscale       bool
	TailscaleSocket string

	GitHubAPI     string
	GitHubUploads string
	GitHubGit     string

	Git string
}

// DefaultGit is the git binary used when Config.Git is empty. Packaging sets
// it to an absolute path at link time.
var DefaultGit = "git"

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		UIListen:           "127.0.0.1:8470",
		APIListen:          "127.0.0.1:8471",
		RequestExpiry:      24 * time.Hour,
		ReservationExpiry:  time.Hour,
		MaxPending:         20,
		MaxPackBytes:       200 << 20,
		MaxAttachmentBytes: 100 << 20,
		Retention:          30 * 24 * time.Hour,
		SecureCookie:       true,
		StateDir:           "/var/lib/gh-gate",
		TailscaleSocket:    "/var/run/tailscale/tailscaled.sock",
		GitHubAPI:          "https://api.github.com",
		GitHubUploads:      "https://uploads.github.com",
		GitHubGit:          "https://github.com",
	}
}

// Event is passed to a Notifier.
type Event struct {
	RequestID int64
	Kind      string
	Repo      string
	Requester string
}

// Notifier is told about requests waiting for a decision. It is for
// notification only; approvals happen in the UI.
type Notifier interface {
	Notify(ctx context.Context, e Event)
}

type nopNotifier struct{}

func (nopNotifier) Notify(context.Context, Event) {}

// Server is a running gate.
type Server struct {
	cfg      Config
	db       *sql.DB
	gh       *github
	log      *log.Logger
	now      func() time.Time
	notifier Notifier
	whois    func(ctx context.Context, ip netip.Addr) (identity, error)

	passwordHash string
	loginLimit   *limiter

	repoLocks sync.Map // repo id -> *sync.Mutex
	reqLocks  sync.Map // request id -> *sync.Mutex

	changeMu sync.Mutex
	changed  chan struct{}

	tokenExpiry atomic.Int64 // unix seconds; 0 when unknown
	lastGC      time.Time

	execWG sync.WaitGroup
	stop   chan struct{}
	stopMu sync.Once
}

// New opens the state directory and recovers interrupted work.
func New(cfg Config, logger *log.Logger) (*Server, error) {
	if logger == nil {
		logger = log.New(os.Stderr, "", log.LstdFlags)
	}
	if cfg.Git == "" {
		cfg.Git = DefaultGit
	}
	// net/http/cgi does not search PATH.
	git, err := exec.LookPath(cfg.Git)
	if err != nil {
		return nil, fmt.Errorf("git: %w", err)
	}
	cfg.Git = git
	// The hook trims these after reading them back from git config.
	cfg.CommitName, cfg.CommitEmail = strings.TrimSpace(cfg.CommitName), strings.TrimSpace(cfg.CommitEmail)
	if cfg.CommitName == "" || cfg.CommitEmail == "" {
		return nil, errors.New("commit identity (name and email) is required")
	}
	if cfg.UIUser == "" || cfg.PasswordHashFile == "" || cfg.TokenFile == "" {
		return nil, errors.New("UI user, password hash file and token file are required")
	}
	hash, err := os.ReadFile(cfg.PasswordHashFile)
	if err != nil {
		return nil, fmt.Errorf("read password hash: %w", err)
	}
	if _, err := parseArgon2(strings.TrimSpace(string(hash))); err != nil {
		return nil, fmt.Errorf("password hash file: %w", err)
	}
	// The cache's object directory is passed in GIT_ALTERNATE_OBJECT_DIRECTORIES,
	// which git splits at ':'.
	if strings.ContainsAny(cfg.StateDir, ":\"") {
		return nil, errors.New("state directory path must not contain ':' or '\"'")
	}
	for _, d := range []string{"", "cache", "receive", "attachments", "hooks"} {
		if err := os.MkdirAll(filepath.Join(cfg.StateDir, d), 0o750); err != nil {
			return nil, err
		}
	}
	if err := installHooks(filepath.Join(cfg.StateDir, "hooks")); err != nil {
		return nil, fmt.Errorf("install hooks: %w", err)
	}
	db, err := openDB(filepath.Join(cfg.StateDir, "gh-gate.db"))
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg:          cfg,
		db:           db,
		log:          logger,
		now:          time.Now,
		notifier:     nopNotifier{},
		passwordHash: strings.TrimSpace(string(hash)),
		loginLimit:   newLimiter(5, time.Minute),
		changed:      make(chan struct{}),
		stop:         make(chan struct{}),
	}
	s.gh = &github{
		api: strings.TrimRight(cfg.GitHubAPI, "/"), uploads: strings.TrimRight(cfg.GitHubUploads, "/"),
		tokenFile: cfg.TokenFile, hc: &http.Client{Timeout: 2 * time.Minute},
		onExpiry: func(t time.Time) { s.tokenExpiry.Store(t.Unix()) },
	}
	if cfg.Tailscale {
		s.whois = tailscaleWhoIs(cfg.TailscaleSocket)
	}
	if err := s.recover(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// SetNotifier installs a notifier for new pending requests.
func (s *Server) SetNotifier(n Notifier) { s.notifier = n }

// recover handles state left behind by a previous process: claimed requests
// whose outcome was never recorded become unknown, and uploads that completed
// without being finalized are finalized.
func (s *Server) recover(ctx context.Context) error {
	rows, err := s.listRequests(ctx, `state = ?`, api.StateExecuting)
	if err != nil {
		return err
	}
	for _, r := range rows {
		s.db.ExecContext(ctx, `UPDATE requests SET state = ?, finished_at = ?, result = ? WHERE id = ? AND state = ?`,
			api.StateUnknown, s.now().Unix(), mustJSON(Result{Error: "the gate stopped before the outcome was recorded; check GitHub before resubmitting"}),
			r.ID, api.StateExecuting)
		s.logEvent(ctx, s.db, r.ID, 0, api.StateUnknown, "interrupted by restart")
	}
	reserved, err := s.listRequests(ctx, `state = ?`, api.StateReserved)
	if err != nil {
		return err
	}
	for _, r := range reserved {
		if _, err := os.Stat(s.receiveDir(r.ID)); err != nil {
			continue
		}
		if err := s.finalizePush(ctx, r.ID); err != nil {
			s.log.Printf("finalize #%d: %v", r.ID, err)
		}
	}
	return nil
}

// notifyChange wakes long-polling waiters.
func (s *Server) notifyChange() {
	s.changeMu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.changeMu.Unlock()
}

func (s *Server) changes() <-chan struct{} {
	s.changeMu.Lock()
	defer s.changeMu.Unlock()
	return s.changed
}

func lockFor(m *sync.Map, key any) *sync.Mutex {
	l, _ := m.LoadOrStore(key, &sync.Mutex{})
	return l.(*sync.Mutex)
}

// Run serves both listeners until ctx is cancelled.
func (s *Server) Run(ctx context.Context) error {
	ui := &http.Server{Addr: s.cfg.UIListen, Handler: s.UIHandler(), ReadHeaderTimeout: 30 * time.Second}
	agent := &http.Server{Addr: s.cfg.APIListen, Handler: s.APIHandler(), ReadHeaderTimeout: 30 * time.Second}
	errc := make(chan error, 2)
	go func() { errc <- ui.ListenAndServe() }()
	go func() { errc <- agent.ListenAndServe() }()
	go s.background(ctx)
	go s.checkToken(ctx)
	s.log.Printf("approval UI on %s, agent API on %s", s.cfg.UIListen, s.cfg.APIListen)
	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ui.Shutdown(shutdownCtx)
	agent.Shutdown(shutdownCtx)
	s.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// Close waits for running executions and closes the database.
func (s *Server) Close() error {
	s.stopMu.Do(func() { close(s.stop) })
	s.execWG.Wait()
	return s.db.Close()
}

func (s *Server) checkToken(ctx context.Context) {
	if err := s.gh.do(ctx, "GET", "/user", nil, nil); err != nil {
		s.log.Printf("token check: %v", err)
	}
}

func (s *Server) background(ctx context.Context) {
	expire := time.NewTicker(15 * time.Second)
	maint := time.NewTicker(time.Hour)
	defer expire.Stop()
	defer maint.Stop()
	s.maintain(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stop:
			return
		case <-expire.C:
			s.expire(ctx)
		case <-maint.C:
			s.maintain(ctx)
		}
	}
}

// expire moves overdue reservations and pending requests to expired.
func (s *Server) expire(ctx context.Context) {
	now := s.now().Unix()
	rows, err := s.db.QueryContext(ctx, `UPDATE requests SET state = ?, finished_at = ? WHERE state IN (?, ?) AND expires_at <= ? RETURNING id`,
		api.StateExpired, now, api.StateReserved, api.StatePending, now)
	if err != nil {
		s.log.Printf("expire: %v", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		s.logEvent(ctx, s.db, id, 0, api.StateExpired, "")
	}
	if len(ids) > 0 {
		s.notifyChange()
	}
}

// maintain deletes staging data past retention and compacts repo caches.
func (s *Server) maintain(ctx context.Context) {
	s.expire(ctx)
	s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, s.now().Unix())
	cutoff := s.now().Add(-s.cfg.Retention).Unix()
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM requests WHERE cleaned = 0 AND finished_at > 0 AND finished_at <= ?`, cutoff)
	if err != nil {
		s.log.Printf("retention: %v", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		os.RemoveAll(s.receiveDir(id))
		os.RemoveAll(s.receiveDir(id) + ".tmp")
		os.RemoveAll(s.attachmentDir(id))
		s.db.ExecContext(ctx, `UPDATE requests SET cleaned = 1 WHERE id = ?`, id)
	}
	if s.now().Sub(s.lastGC) < 24*time.Hour {
		return
	}
	s.lastGC = s.now()
	entries, _ := os.ReadDir(filepath.Join(s.cfg.StateDir, "cache"))
	for _, e := range entries {
		var id int64
		if _, err := fmt.Sscanf(e.Name(), "%d.git", &id); err != nil {
			continue
		}
		l := lockFor(&s.repoLocks, id)
		l.Lock()
		if _, err := s.git(ctx, s.cacheDir(id), nil, nil, "gc", "--quiet", "--prune=now"); err != nil {
			s.log.Printf("gc cache %d: %v", id, err)
		}
		l.Unlock()
	}
}

func (s *Server) cacheDir(repoID int64) string {
	return filepath.Join(s.cfg.StateDir, "cache", fmt.Sprintf("%d.git", repoID))
}

func (s *Server) receiveDir(id int64) string {
	return filepath.Join(s.cfg.StateDir, "receive", fmt.Sprintf("%d.git", id))
}

func (s *Server) attachmentDir(id int64) string {
	return filepath.Join(s.cfg.StateDir, "attachments", fmt.Sprint(id))
}
