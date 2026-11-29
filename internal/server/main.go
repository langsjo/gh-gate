package server

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

// Main is the entry point of gh-gate-server.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if IsHook(args[0]) {
		return RunPreReceive(stdin, stderr)
	}
	if len(args) > 1 && args[1] == "hash-password" {
		fmt.Fprintln(stderr, "Password (read from stdin):")
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && line == "" {
			fmt.Fprintln(stderr, "no password given")
			return 1
		}
		pw := strings.TrimRight(line, "\r\n")
		if pw == "" {
			fmt.Fprintln(stderr, "empty password")
			return 1
		}
		fmt.Fprintln(stdout, HashPassword(pw))
		return 0
	}

	cfg := DefaultConfig()
	fs := flag.NewFlagSet("gh-gate-server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&cfg.UIListen, "ui-listen", cfg.UIListen, "approval UI listen address")
	fs.StringVar(&cfg.APIListen, "api-listen", cfg.APIListen, "agent API listen address")
	proxies := fs.String("trusted-proxies", "", "comma-separated addresses or CIDRs whose X-Forwarded-For is trusted")
	fs.StringVar(&cfg.TokenFile, "token-file", "", "file holding the owner's GitHub token")
	fs.StringVar(&cfg.UIUser, "ui-user", "", "approval UI username")
	fs.StringVar(&cfg.PasswordHashFile, "ui-password-hash-file", "", "file holding the argon2id hash of the UI password (see hash-password)")
	fs.StringVar(&cfg.CommitName, "commit-name", "", "author/committer name pushed commits must carry")
	fs.StringVar(&cfg.CommitEmail, "commit-email", "", "author/committer email pushed commits must carry")
	fs.DurationVar(&cfg.RequestExpiry, "request-expiry", cfg.RequestExpiry, "time a request waits for a decision")
	fs.DurationVar(&cfg.ReservationExpiry, "reservation-expiry", cfg.ReservationExpiry, "time a push reservation waits for its upload")
	fs.IntVar(&cfg.MaxPending, "max-pending", cfg.MaxPending, "maximum number of pending requests")
	fs.Int64Var(&cfg.MaxPackBytes, "max-pack-bytes", cfg.MaxPackBytes, "maximum pack size per push")
	fs.Int64Var(&cfg.MaxAttachmentBytes, "max-attachment-bytes", cfg.MaxAttachmentBytes, "maximum total attachment size per request")
	fs.DurationVar(&cfg.Retention, "retention", cfg.Retention, "how long attachment files and staging repositories are kept after a request is final")
	fs.BoolVar(&cfg.SecureCookie, "secure-cookie", cfg.SecureCookie, "set the Secure flag on the session cookie")
	fs.StringVar(&cfg.StateDir, "state-dir", cfg.StateDir, "state directory")
	fs.BoolVar(&cfg.Tailscale, "tailscale", false, "record callers' tailnet node names through tailscaled's WhoIs")
	fs.StringVar(&cfg.TailscaleSocket, "tailscale-socket", cfg.TailscaleSocket, "tailscaled LocalAPI socket")
	fs.StringVar(&cfg.GitHubAPI, "github-api-url", cfg.GitHubAPI, "GitHub REST API base URL (for testing or GHES-like setups)")
	fs.StringVar(&cfg.GitHubUploads, "github-uploads-url", cfg.GitHubUploads, "GitHub uploads base URL (for testing or GHES-like setups)")
	fs.StringVar(&cfg.GitHubGit, "github-git-url", cfg.GitHubGit, "base URL of GitHub git repositories (for testing or GHES-like setups)")
	fs.StringVar(&cfg.Git, "git", DefaultGit, "git binary")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	var err error
	if cfg.TrustedProxies, err = ParsePrefixes(strings.Split(*proxies, ",")); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	logger := log.New(stderr, "", log.LstdFlags)
	srv, err := New(cfg, logger)
	if err != nil {
		logger.Print(err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Run(ctx); err != nil {
		logger.Print(err)
		return 1
	}
	return 0
}
