package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// installHooks points the hooks directory's pre-receive at this executable.
func installHooks(dir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	link := filepath.Join(dir, "pre-receive")
	tmp := link + ".tmp"
	os.Remove(tmp)
	if err := os.Symlink(exe, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

// withAlternate adds an object directory to GIT_ALTERNATE_OBJECT_DIRECTORIES
// in env. It affects only the processes run with env; nothing is written to
// the repository, so receive-pack never advertises or serves the alternate.
func withAlternate(env []string, dir string) []string {
	const key = "GIT_ALTERNATE_OBJECT_DIRECTORIES="
	out := make([]string, 0, len(env)+1)
	value := dir
	for _, e := range env {
		if cur, ok := strings.CutPrefix(e, key); ok {
			if cur != "" {
				value = cur + string(os.PathListSeparator) + dir
			}
			continue
		}
		out = append(out, e)
	}
	return append(out, key+value)
}

// parseUpdates reads pre-receive input: one "<old> <new> <ref>" line per
// update, separated by single ASCII spaces. Ref names may contain other
// whitespace, so any line that does not split into exactly three fields is
// an error rather than skipped.
func parseUpdates(stdin io.Reader) ([][]string, error) {
	var updates [][]string
	sc := bufio.NewScanner(stdin)
	for sc.Scan() {
		f := strings.SplitN(sc.Text(), " ", 3)
		if len(f) != 3 || f[0] == "" || f[1] == "" || f[2] == "" {
			return nil, fmt.Errorf("malformed update line %q", sc.Text())
		}
		updates = append(updates, f)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read updates: %w", err)
	}
	return updates, nil
}

// IsHook reports whether the process was started as a git hook.
func IsHook(argv0 string) bool { return filepath.Base(argv0) == "pre-receive" }

// RunPreReceive implements the pre-receive hook of reservation receive
// repositories. Settings come from the repository's ghgate.* config. It runs
// inside receive-pack, so commands in the receive repository see the
// quarantined objects through the inherited environment.
func RunPreReceive(stdin io.Reader, stderr io.Writer) int {
	ctx := context.Background()
	recvEnv := os.Environ()
	recv := func(in io.Reader, args ...string) ([]byte, error) { return runGit(ctx, "git", recvEnv, in, args...) }
	cfg := func(key string) string {
		out, _ := recv(nil, "config", "--get", "ghgate."+key)
		return strings.TrimSpace(string(out))
	}
	refuse := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "gh-gate: "+format+"\n", a...)
		return 1
	}

	id, ref, old, cacheDir := cfg("reservation"), cfg("ref"), cfg("old"), cfg("cache")
	force := cfg("force") == "true"
	if id == "" || ref == "" || cacheDir == "" {
		return refuse("receive repository is not configured")
	}
	// The reservation's objects are a snapshot of the cache; the cache may
	// have been fetched since, and its tips must resolve below.
	recvEnv = withAlternate(recvEnv, filepath.Join(cacheDir, "objects"))
	cache := func(in io.Reader, args ...string) ([]byte, error) {
		return runGit(ctx, "git", gitEnv(nil), in, append([]string{"--git-dir", cacheDir}, args...)...)
	}

	updates, err := parseUpdates(stdin)
	if err != nil {
		return refuse("%v", err)
	}
	reserved := "refs/gh-gate/" + id
	if len(updates) != 1 {
		return refuse("push exactly one ref, %s", reserved)
	}
	u := updates[0]
	if u[2] != reserved {
		return refuse("this reservation only accepts %s", reserved)
	}
	if strings.Trim(u[0], "0") != "" {
		return refuse("%s already uploaded; reservations accept a single upload", reserved)
	}
	newOID := u[1]
	if strings.Trim(newOID, "0") == "" {
		return refuse("deleting %s is not allowed", reserved)
	}

	typ, err := recv(nil, "cat-file", "-t", newOID)
	if err != nil {
		return refuse("cannot read pushed object: %v", err)
	}
	isTag := strings.HasPrefix(ref, "refs/tags/")
	tagObject := ""
	switch strings.TrimSpace(string(typ)) {
	case "commit":
	case "tag":
		if !isTag {
			return refuse("%s is a branch; push a commit, not a tag object", ref)
		}
		tagObject = newOID
	default:
		return refuse("pushed object is not a commit or tag")
	}
	peeledOut, err := recv(nil, "rev-parse", "--verify", newOID+"^{commit}")
	if err != nil {
		return refuse("pushed tag does not point to a commit")
	}
	peeled := strings.TrimSpace(string(peeledOut))

	if old != "" && !force {
		if isTag {
			return refuse("%s already exists on GitHub; replacing a tag needs --force", ref)
		}
		if _, err := recv(nil, "merge-base", "--is-ancestor", old, peeled); err != nil {
			return refuse("%s on GitHub is at %s, which is not an ancestor of %s.\n"+
				"Fetch and rebase onto it, or request a force push with --force.", ref, old, peeled)
		}
	}

	commits, err := incomingCommits(recv, cache, peeled)
	if err != nil {
		return refuse("cannot list incoming commits: %v", err)
	}
	if tagObject != "" {
		// A tag object already on GitHub is not checked.
		if out, err := cache(strings.NewReader(tagObject+"\n"), "cat-file", "--batch-check"); err == nil && !strings.Contains(string(out), "missing") {
			tagObject = ""
		}
	}
	name, email := cfg("name"), cfg("email")
	problems, err := checkIdentity(recv, commits, tagObject, name, email)
	if err != nil {
		return refuse("identity check failed: %v", err)
	}
	if len(problems) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "gh-gate: pushed commits must be authored and committed by %s <%s>.\n", name, email)
		for _, p := range problems {
			fmt.Fprintf(&b, "  %s: %s is %s\n", p.Object, p.What, p.Got)
		}
		fmt.Fprintf(&b, "Create commits with:\n  git -c user.name=%q -c user.email=%q commit ...\n", name, email)
		fmt.Fprintf(&b, "Fix existing commits with:\n  git -c user.name=%q -c user.email=%q rebase --exec 'git commit --amend --no-edit --reset-author' <base>\n", name, email)
		if tagObject != "" {
			fmt.Fprintf(&b, "Recreate the tag with the same -c options.\n")
		}
		io.WriteString(stderr, b.String())
		return 1
	}
	return 0
}
