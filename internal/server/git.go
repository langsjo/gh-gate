package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

const zeroOID = "0000000000000000000000000000000000000000"

// gitEnv returns the environment for git subprocesses: the inherited one
// without GIT_* variables, isolated from user and system configuration.
func gitEnv(extra []string) []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	return append(env, extra...)
}

type gitError struct {
	Args   []string
	Err    error
	Stderr string
}

func (e *gitError) Error() string {
	return fmt.Sprintf("git %s: %v: %s", strings.Join(e.Args, " "), e.Err, strings.TrimSpace(e.Stderr))
}

func runGit(ctx context.Context, git string, env []string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, git, args...)
	cmd.Env = env
	cmd.Stdin = stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &gitError{Args: args, Err: err, Stderr: stderr.String()}
	}
	return stdout.Bytes(), nil
}

// git runs git against the repository at dir (no repository when dir is "").
func (s *Server) git(ctx context.Context, dir string, extraEnv []string, stdin io.Reader, args ...string) ([]byte, error) {
	if dir != "" {
		args = append([]string{"--git-dir", dir}, args...)
	}
	return runGit(ctx, s.cfg.Git, gitEnv(extraEnv), stdin, args...)
}

func (s *Server) gitURL(fullName string) string {
	return strings.TrimRight(s.cfg.GitHubGit, "/") + "/" + fullName + ".git"
}

// refreshCache fetches all branches and tags of a repository into its cache.
// The caller holds the repository lock.
func (s *Server) refreshCache(ctx context.Context, repoID int64, fullName string) error {
	dir := s.cacheDir(repoID)
	if _, err := os.Stat(dir); err != nil {
		if _, err := s.git(ctx, "", nil, nil, "init", "--bare", "-q", dir); err != nil {
			return err
		}
		for _, kv := range [][2]string{{"gc.auto", "0"}, {"core.logAllRefUpdates", "false"}} {
			if _, err := s.git(ctx, dir, nil, nil, "config", kv[0], kv[1]); err != nil {
				return err
			}
		}
	}
	auth, err := s.gh.gitAuthEnv()
	if err != nil {
		return err
	}
	_, err = s.git(ctx, dir, auth, nil, "fetch", "--prune", "--no-tags", "-q", s.gitURL(fullName),
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	if err != nil {
		return fmt.Errorf("fetch from GitHub: %w", err)
	}
	return nil
}

func (s *Server) revParse(ctx context.Context, dir, rev string) string {
	out, err := s.git(ctx, dir, nil, nil, "rev-parse", "--verify", "-q", rev)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// linkObjects hardlinks every object file of src into dst, the way a local
// clone does, without setting up alternates.
func linkObjects(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if rel == filepath.Join("info", "alternates") {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		if _, err := os.Lstat(target); err == nil {
			return nil
		}
		return os.Link(path, target)
	})
}

type receiveSettings struct {
	ID      int64
	Ref     string
	Old     string
	Force   bool
	Cache   string
	Default string // tip of the default branch when the reservation was made
	Seed    string // commit GitHub has that the pushed commit builds on, or ""
}

// seedRef holds the extra advertised base. The hook only accepts updates to
// refs/gh-gate/<id>, so it cannot be changed by a push.
const seedRef = "refs/gh-gate-base/seed"

// seedReceive creates the receive repository of a push reservation. It holds
// the cache's objects and at most two refs: the destination's current tip and
// a base commit the agent named, so the advertisement discloses nothing else
// and uploads stay incremental. The caller holds the repository lock.
//
// The repository is built in a temporary sibling and renamed into place, so
// the served path never exists without its hook configuration.
func (s *Server) seedReceive(ctx context.Context, rs receiveSettings) error {
	final := s.receiveDir(rs.ID)
	dir := final + ".tmp"
	os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	if _, err := s.git(ctx, "", nil, nil, "init", "--bare", "-q", dir); err != nil {
		return err
	}
	if err := linkObjects(filepath.Join(rs.Cache, "objects"), filepath.Join(dir, "objects")); err != nil {
		return fmt.Errorf("seed objects: %w", err)
	}
	if rs.Old != "" {
		if _, err := s.git(ctx, dir, nil, nil, "update-ref", rs.Ref, rs.Old); err != nil {
			return err
		}
	}
	if rs.Seed != "" && rs.Seed != rs.Old {
		if _, err := s.git(ctx, dir, nil, nil, "update-ref", seedRef, rs.Seed); err != nil {
			return err
		}
	}
	settings := [][2]string{
		{"core.hooksPath", filepath.Join(s.cfg.StateDir, "hooks")},
		{"core.logAllRefUpdates", "false"},
		{"gc.auto", "0"},
		{"http.receivepack", "true"},
		{"http.uploadpack", "false"},
		{"http.getanyfile", "false"},
		{"receive.fsckObjects", "true"},
		{"receive.maxInputSize", strconv.FormatInt(s.cfg.MaxPackBytes, 10)},
		{"ghgate.reservation", strconv.FormatInt(rs.ID, 10)},
		{"ghgate.ref", rs.Ref},
		{"ghgate.old", rs.Old},
		{"ghgate.force", strconv.FormatBool(rs.Force)},
		{"ghgate.cache", rs.Cache},
		{"ghgate.default", rs.Default},
		{"ghgate.name", s.cfg.CommitName},
		{"ghgate.email", s.cfg.CommitEmail},
	}
	for _, kv := range settings {
		if _, err := s.git(ctx, dir, nil, nil, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	os.RemoveAll(final)
	return os.Rename(dir, final)
}

// gitFn runs git in a fixed repository.
type gitFn func(stdin io.Reader, args ...string) ([]byte, error)

func lines(b []byte) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// incomingCommits lists commits reachable from tip that are on no branch or
// tag of the repository as last fetched into the cache, newest first.
func incomingCommits(recv, cache gitFn, tip string) ([]string, error) {
	tips, err := cache(nil, "for-each-ref", "--format=%(objectname)")
	if err != nil {
		return nil, err
	}
	var present []string
	if t := lines(tips); len(t) > 0 {
		out, err := recv(strings.NewReader(strings.Join(t, "\n")+"\n"), "cat-file", "--batch-check=%(objectname) %(objecttype)")
		if err != nil {
			return nil, err
		}
		for _, l := range lines(out) {
			if f := strings.Fields(l); len(f) == 2 && f[1] != "missing" {
				present = append(present, "^"+f[0])
			}
		}
	}
	in := tip + "\n" + strings.Join(present, "\n") + "\n"
	out, err := recv(strings.NewReader(in), "rev-list", "--stdin")
	if err != nil {
		return nil, err
	}
	return lines(out), nil
}

// maxTagBytes bounds annotated tag objects that are checked and pushed;
// their content is read whole.
const maxTagBytes = 1 << 20

type identityProblem struct {
	Object string
	What   string
	Got    string
}

// checkIdentity returns the commits (and tag object) whose author, committer
// or tagger differ from the configured identity.
func checkIdentity(recv gitFn, commits []string, tagObject, name, email string) ([]identityProblem, error) {
	var problems []identityProblem
	want := fmt.Sprintf("%s <%s>", name, email)
	if len(commits) > 0 {
		out, err := recv(strings.NewReader(strings.Join(commits, "\n")+"\n"), "log", "--no-walk=unsorted", "--stdin",
			"--format=%H%x00%an <%ae>%x00%cn <%ce>")
		if err != nil {
			return nil, err
		}
		for _, l := range lines(out) {
			f := strings.Split(l, "\x00")
			if len(f) != 3 {
				continue
			}
			if f[1] != want {
				problems = append(problems, identityProblem{f[0], "author", f[1]})
			}
			if f[2] != want {
				problems = append(problems, identityProblem{f[0], "committer", f[2]})
			}
		}
	}
	if tagObject != "" {
		size, err := recv(nil, "cat-file", "-s", tagObject)
		if err != nil {
			return nil, err
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(string(size)), 10, 64); err != nil || n > maxTagBytes {
			return append(problems, identityProblem{tagObject, "tag object", fmt.Sprintf("%s bytes (at most %d)", strings.TrimSpace(string(size)), maxTagBytes)}), nil
		}
		out, err := recv(nil, "cat-file", "tag", tagObject)
		if err != nil {
			return nil, err
		}
		// Readers disagree on which of repeated headers counts, so each is
		// accepted once. A tag of a tag would carry inner tag objects whose
		// taggers are not checked here, so the tag must name a commit, and
		// the named object is checked rather than the type header alone.
		var taggers, types, objects []string
		for _, l := range strings.Split(string(out), "\n") {
			if l == "" {
				break
			}
			if rest, ok := strings.CutPrefix(l, "tagger "); ok {
				if i := strings.LastIndex(rest, ">"); i >= 0 {
					rest = rest[:i+1]
				}
				taggers = append(taggers, rest)
			}
			if rest, ok := strings.CutPrefix(l, "type "); ok {
				types = append(types, rest)
			}
			if rest, ok := strings.CutPrefix(l, "object "); ok {
				objects = append(objects, rest)
			}
		}
		target := ""
		if len(objects) == 1 {
			if t, err := recv(nil, "cat-file", "-t", objects[0]); err == nil {
				target = strings.TrimSpace(string(t))
			}
		}
		switch {
		case len(types) != 1 || types[0] != "commit" || len(objects) != 1 || target != "commit":
			problems = append(problems, identityProblem{tagObject, "tagged object", fmt.Sprintf("type headers %q naming a %s (must be one commit)", types, firstNonEmpty(target, "missing object"))})
		case len(taggers) == 0:
			problems = append(problems, identityProblem{tagObject, "tagger", "(none)"})
		case len(taggers) > 1:
			problems = append(problems, identityProblem{tagObject, "tagger", fmt.Sprintf("given %d times", len(taggers))})
		case taggers[0] != want:
			problems = append(problems, identityProblem{tagObject, "tagger", taggers[0]})
		}
	}
	return problems, nil
}

// workflowPathspec limits diffs to the workflow directory. It is literal, and
// diffs using it pass --no-renames so a move out of the directory still shows
// its deleted side; any output then means the directory is touched.
// Without a trailing slash it also matches a file or symlink named
// .github/workflows.
const workflowPathspec = ":(literal).github/workflows"

type identityError struct{ problems []identityProblem }

func (e *identityError) Error() string {
	var b strings.Builder
	b.WriteString("pushed commits do not carry the configured identity:")
	for _, p := range e.problems {
		fmt.Fprintf(&b, " %s %s is %s;", p.Object, p.What, p.Got)
	}
	return strings.TrimSuffix(b.String(), ";")
}

func emptyTree(recv gitFn) string {
	out, err := recv(strings.NewReader(""), "hash-object", "-t", "tree", "--stdin")
	if err != nil {
		return "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	}
	return strings.TrimSpace(string(out))
}

// analyzePush derives the pinned transition of an uploaded push from the
// receive repository.
func (s *Server) analyzePush(ctx context.Context, id, repoID int64, ref, old, newOID, defaultTip string) (Pinned, error) {
	dir := s.receiveDir(id)
	cacheDir := s.cacheDir(repoID)
	alt := []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(cacheDir, "objects")}
	recv := func(stdin io.Reader, args ...string) ([]byte, error) { return s.git(ctx, dir, alt, stdin, args...) }
	p := Pinned{Old: old, New: newOID, Tag: strings.HasPrefix(ref, "refs/tags/")}
	peeled, err := recv(nil, "rev-parse", "--verify", newOID+"^{commit}")
	if err != nil {
		return p, err
	}
	p.Peeled = strings.TrimSpace(string(peeled))
	cache := func(stdin io.Reader, args ...string) ([]byte, error) {
		return s.git(ctx, cacheDir, nil, stdin, args...)
	}
	if p.Commits, err = incomingCommits(recv, cache, p.Peeled); err != nil {
		return p, err
	}
	// The cache may have changed since the hook ran, so the pinned set is
	// validated again; it is what approval and grants act on.
	tagObject := ""
	if p.Tag && newOID != p.Peeled {
		// Only a tag object the cache confirms is already on GitHub skips the
		// tagger check.
		out, err := cache(strings.NewReader(newOID+"\n"), "cat-file", "--batch-check")
		if err != nil || strings.Contains(string(out), "missing") {
			tagObject = newOID
		}
	}
	problems, err := checkIdentity(recv, p.Commits, tagObject, s.cfg.CommitName, s.cfg.CommitEmail)
	if err != nil {
		return p, err
	}
	if len(problems) > 0 {
		return p, &identityError{problems}
	}
	if old != "" {
		out, err := recv(nil, "rev-parse", "--verify", old+"^{commit}")
		if err != nil {
			return p, err
		}
		oldPeeled := strings.TrimSpace(string(out))
		p.Base = oldPeeled
		if _, err := recv(nil, "merge-base", "--is-ancestor", oldPeeled, p.Peeled); err != nil || p.Tag && old != newOID {
			p.Force = true
		}
		if out, err := recv(nil, "rev-list", oldPeeled, "--not", p.Peeled); err == nil {
			p.Displaced = lines(out)
		}
	} else if defaultTip != "" {
		if out, err := recv(nil, "merge-base", p.Peeled, defaultTip); err == nil {
			p.Base = strings.TrimSpace(string(out))
		}
	}
	if len(p.Commits) > 0 {
		out, err := recv(strings.NewReader(strings.Join(p.Commits, "\n")+"\n"), "diff-tree", "--stdin", "-r", "-m", "--root",
			"--name-only", "--no-commit-id", "--no-renames", "-z", "--", workflowPathspec)
		if err != nil {
			return p, err
		}
		p.Workflows = len(out) > 0
	}
	base := p.Base
	if base == "" {
		base = emptyTree(recv)
	}
	out, err := recv(nil, "diff", "--name-only", "--no-renames", "-z", base, p.Peeled, "--", workflowPathspec)
	if err != nil {
		return p, err
	}
	p.Workflows = p.Workflows || len(out) > 0
	return p, nil
}

// pushResult is the parsed outcome of `git push --porcelain`.
type pushResult struct {
	Flag    byte // ' ', '+', '-', '*', '=', '!' or 0 when no status line was printed
	Summary string
	Output  string
}

func parsePorcelain(stdout, stderr string, ref string) pushResult {
	res := pushResult{Output: strings.TrimSpace(stderr)}
	for _, l := range strings.Split(stdout, "\n") {
		f := strings.SplitN(l, "\t", 3)
		if len(f) != 3 || len(f[0]) != 1 {
			continue
		}
		if _, to, ok := strings.Cut(f[1], ":"); ok && to == ref {
			res.Flag = f[0][0]
			res.Summary = f[2]
		}
	}
	return res
}

// pushRefused reports whether git's output shows that the remote refused the
// connection or the request, so nothing was written.
func pushRefused(stderr string) bool {
	for _, s := range []string{
		"The requested URL returned error: 4",
		"Could not resolve host",
		"Failed to connect",
		"Connection refused",
		"does not appear to be a git repository",
		"Repository not found",
		"Authentication failed",
	} {
		if strings.Contains(stderr, s) {
			return true
		}
	}
	return false
}

// gitPush pushes from dir to the repository's GitHub URL with a lease on the
// expected tip.
func (s *Server) gitPush(ctx context.Context, dir, fullName, ref, old, newOID string) (pushResult, error) {
	auth, err := s.gh.gitAuthEnv()
	if err != nil {
		return pushResult{}, err
	}
	args := []string{"--git-dir", dir, "push", "--porcelain", "--no-verify",
		"--force-with-lease=" + ref + ":" + old, s.gitURL(fullName), newOID + ":" + ref}
	cmd := exec.CommandContext(ctx, s.cfg.Git, args...)
	cmd.Env = gitEnv(auth)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	res := parsePorcelain(stdout.String(), stderr.String(), ref)
	if res.Flag == 0 && runErr != nil {
		return res, runErr
	}
	return res, nil
}

// showCommits renders incoming or displaced commits with their diffs.
func (s *Server) showCommits(ctx context.Context, id int64, commits []string, patch bool) string {
	if len(commits) == 0 {
		return ""
	}
	// The message is indented, so no line of it reads as a diff header.
	args := []string{"show", "--no-color", "--format=commit %H%n%w(0,4,4)%B"}
	if patch {
		args = append(args, "--patch")
	} else {
		args = append(args, "--stat")
	}
	out, err := s.git(ctx, s.receiveDir(id), nil, nil, append(args, commits...)...)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(out)
}

// tagObject returns the raw content of an annotated tag: its name, tagger
// and message.
func (s *Server) tagObject(ctx context.Context, id int64, oid string) string {
	dir := s.receiveDir(id)
	size, err := s.git(ctx, dir, nil, nil, "cat-file", "-s", oid)
	if err != nil {
		return "error: " + err.Error()
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(string(size)), 10, 64); err != nil || n > maxPreview {
		return fmt.Sprintf("[tag object of %s bytes, too large to show]", strings.TrimSpace(string(size)))
	}
	out, err := s.git(ctx, dir, nil, nil, "cat-file", "tag", oid)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(out)
}

func (s *Server) netDiff(ctx context.Context, id int64, base, tip string) string {
	dir := s.receiveDir(id)
	if base == "" {
		base = emptyTree(func(stdin io.Reader, args ...string) ([]byte, error) { return s.git(ctx, dir, nil, stdin, args...) })
	}
	out, err := s.git(ctx, dir, nil, nil, "diff", "--no-color", "--stat", "--patch", base, tip)
	if err != nil {
		return "error: " + err.Error()
	}
	return string(out)
}

// rangeDiff compares the commits of two push requests. The earlier request's
// objects are made visible through a per-process alternate.
func (s *Server) rangeDiff(ctx context.Context, prev, cur *request) string {
	rangeOf := func(p Pinned) string {
		if p.Base == "" {
			return p.Peeled
		}
		return p.Base + ".." + p.Peeled
	}
	env := []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(s.receiveDir(prev.ID), "objects")}
	out, err := s.git(ctx, s.receiveDir(cur.ID), env, nil, "range-diff", "--no-color", rangeOf(prev.Pinned), rangeOf(cur.Pinned))
	if err != nil {
		return "range-diff unavailable: " + err.Error()
	}
	return string(out)
}
