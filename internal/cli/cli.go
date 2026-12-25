// Package cli implements the gh-gate agent command.
package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/langsjo/gh-gate/internal/api"
	"github.com/langsjo/gh-gate/internal/textdiff"
)

// ExitRefused is returned when the gate refuses to create a request.
const ExitRefused = 65

const usage = `usage: gh-gate --url URL [--key-file FILE] <command> [flags]

API key lookup order: --key-file, the file at GH_GATE_KEY_FILE, then GH_GATE_KEY.
Create keys on the gate's API keys page.

Request commands (require --thread, --project, --why, --model;
optional --revises ID, --wait):
  push <owner/repo> <src>:<dst> [--force]     push a commit or tag; ":<dst>" deletes
  pr create <owner/repo> [--base B] [--head H] [--push [--force]] --title T [--body B | --body-file F] [--draft] [--attach FILE[#alt]]...
                 --head defaults to the current branch, --base to the repo's default branch;
                 --push stages and pushes the local head branch before opening the PR
  pr edit <owner/repo> <n> [--title T] [--body B | --body-file F] [--base B] [--close | --reopen] [--attach ...]
  pr edit <owner/repo> <n> --draft | --ready
  pr merge <owner/repo> <n> --method merge|squash|rebase [--commit-title T] [--commit-message M]
  issue create <owner/repo> --title T [--body B | --body-file F] [--attach ...]
  issue edit <owner/repo> <n> --body B | --body-file F [--attach ...]
  comment <owner/repo> <n> --body B | --body-file F [--attach ...]   (also: pr comment, issue comment)
  grant <kind> <target> --for DURATION [--allow-force] [--allow-delete] [--allow-workflows] [--allow-tags] [--allow-base-state]
        [--bind-thread] [--bind-project] [--bind-model]
        kinds: push [owner/repo[:branch]], pr-create, pr-edit, pr-draft, pr-merge,
        issue-create, issue-edit, comment, edit [owner/repo[#N]]
  grant <owner/repo> --allow ACTIONS --for DURATION [--branch B] [--number N]
        [--allow-force] [--allow-delete] [--allow-workflows] [--allow-tags] [--allow-base-state]
        [--bind-thread] [--bind-project] [--bind-model]
        ACTIONS: comma-separated list of push, pr-create, pr-edit, pr-draft, pr-merge,
        issue-create, issue-edit, comment (or "all")

Other commands:
  wait <id>      wait for the outcome
  status <id>    show current state
  patch <id>     print requested file changes from a denied push (for git apply)
  cancel <id>    cancel a pending request
  list           list your pending requests

Exit codes for wait / --wait: 0 done, 1 denied, 2 GitHub refused,
3 expired or cancelled, 4 outcome unknown (check GitHub before resubmitting).
Other: 64 usage error, 65 request refused, 69 gate unreachable.
`

type cli struct {
	url    string
	key    string
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	hc     *http.Client
}

type usageError string

func (e usageError) Error() string { return string(e) }

type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

// Main runs the CLI and returns the exit code.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// The agent API never redirects; following one could send the API key
	// to another scheme, port or host.
	hc := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("the gate answered with a redirect; check --url")
	}}
	c := &cli{stdin: stdin, stdout: stdout, stderr: stderr, hc: hc}
	keyFile := ""
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		a := args[0]
		switch {
		case a == "--url" || a == "-url":
			if len(args) < 2 {
				fmt.Fprint(stderr, usage)
				return api.ExitUsage
			}
			c.url, args = args[1], args[2:]
		case strings.HasPrefix(a, "--url="), strings.HasPrefix(a, "-url="):
			c.url, args = a[strings.Index(a, "=")+1:], args[1:]
		case a == "--key-file" || a == "-key-file":
			if len(args) < 2 {
				fmt.Fprint(stderr, usage)
				return api.ExitUsage
			}
			keyFile, args = args[1], args[2:]
		case strings.HasPrefix(a, "--key-file="), strings.HasPrefix(a, "-key-file="):
			keyFile, args = a[strings.Index(a, "=")+1:], args[1:]
		case a == "-h" || a == "--help":
			fmt.Fprint(stdout, usage)
			return 0
		default:
			fmt.Fprintf(stderr, "unknown flag %s\n%s", a, usage)
			return api.ExitUsage
		}
	}
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return api.ExitUsage
	}
	if c.url == "" {
		fmt.Fprintln(stderr, "gh-gate: --url is required")
		return api.ExitUsage
	}
	c.url = strings.TrimRight(c.url, "/")
	if args[0] != "help" {
		key, err := readKey(keyFile)
		if err != nil {
			fmt.Fprintf(stderr, "gh-gate: %v\n", err)
			return api.ExitUsage
		}
		c.key = key
	}
	err := c.run(args)
	var ue usageError
	var ee *exitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, "gh-gate: %s\n", ue)
		return api.ExitUsage
	case errors.As(err, &ee):
		if ee.msg != "" {
			fmt.Fprintf(stderr, "gh-gate: %s\n", ee.msg)
		}
		return ee.code
	default:
		fmt.Fprintf(stderr, "gh-gate: %v\n", err)
		return api.ExitTransport
	}
}

// parse parses flags that may appear before, between or after positional
// arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usageError(err.Error())
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// optString records whether a string flag was given.
type optString struct {
	set bool
	v   string
}

func (o *optString) String() string     { return o.v }
func (o *optString) Set(v string) error { o.set, o.v = true, v; return nil }

type common struct {
	fields  api.Fields
	revises int64
	wait    bool
}

func (cm *common) register(fs *flag.FlagSet) {
	fs.StringVar(&cm.fields.Thread, "thread", "", "conversation or thread this work belongs to")
	fs.StringVar(&cm.fields.Project, "project", "", "project being worked on")
	fs.StringVar(&cm.fields.Why, "why", "", "why the action is needed")
	fs.StringVar(&cm.fields.Model, "model", "", "model making the request")
	fs.Int64Var(&cm.revises, "revises", 0, "id of a denied request this one revises")
	fs.BoolVar(&cm.wait, "wait", false, "wait for the outcome")
}

func (cm *common) check() error {
	f := cm.fields
	if f.Thread == "" || f.Project == "" || f.Why == "" || f.Model == "" {
		return usageError("--thread, --project, --why and --model are required")
	}
	return nil
}

type bodyFlags struct {
	body     optString
	bodyFile string
	attach   multiFlag
}

func (b *bodyFlags) register(fs *flag.FlagSet) {
	fs.Var(&b.body, "body", "body text (Markdown)")
	fs.StringVar(&b.bodyFile, "body-file", "", "read the body from a file (- for stdin)")
	fs.Var(&b.attach, "attach", "attach an image or video, FILE[#alt]; repeatable")
}

// resolve returns the body (nil when none was given) and the attachments.
func (b *bodyFlags) resolve(stdin io.Reader) (*string, []localFile, error) {
	if b.body.set && b.bodyFile != "" {
		return nil, nil, usageError("use --body or --body-file, not both")
	}
	var body *string
	dir := ""
	switch {
	case b.body.set:
		body = &b.body.v
	case b.bodyFile == "-":
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, nil, err
		}
		s := string(data)
		body = &s
	case b.bodyFile != "":
		data, err := os.ReadFile(b.bodyFile)
		if err != nil {
			return nil, nil, usageError(err.Error())
		}
		s := string(data)
		body, dir = &s, filepath.Dir(b.bodyFile)
	}
	if len(b.attach) == 0 {
		return body, nil, nil
	}
	files, err := loadAttachments(b.attach)
	if err != nil {
		return nil, nil, usageError(err.Error())
	}
	s := ""
	if body != nil {
		s = *body
	}
	s = attachToBody(s, dir, files)
	return &s, files, nil
}

func (c *cli) run(args []string) error {
	switch args[0] {
	case "push":
		return c.push(args[1:])
	case "pr":
		if len(args) < 2 {
			return usageError("pr needs create, edit, merge or comment")
		}
		switch args[1] {
		case "create":
			return c.prCreate(args[2:])
		case "edit":
			return c.prEdit(args[2:])
		case "merge":
			return c.prMerge(args[2:])
		case "comment":
			return c.comment(args[2:])
		}
		return usageError("unknown pr command " + args[1])
	case "issue":
		if len(args) < 2 {
			return usageError("issue needs create, edit or comment")
		}
		switch args[1] {
		case "create":
			return c.issueCreate(args[2:])
		case "edit":
			return c.issueEdit(args[2:])
		case "comment":
			return c.comment(args[2:])
		}
		return usageError("unknown issue command " + args[1])
	case "comment":
		return c.comment(args[1:])
	case "grant":
		return c.grant(args[1:])
	case "wait", "status", "patch", "cancel":
		if len(args) != 2 {
			return usageError(args[0] + " needs a request id")
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(args[1], "#"), 10, 64)
		if err != nil {
			return usageError("invalid request id")
		}
		switch args[0] {
		case "wait":
			return c.wait(id)
		case "status":
			var r api.Request
			if err := c.call("GET", fmt.Sprintf("/api/requests/%d", id), nil, "", &r); err != nil {
				return err
			}
			c.describe(&r)
			return nil
		case "patch":
			var r api.Request
			if err := c.call("GET", fmt.Sprintf("/api/requests/%d", id), nil, "", &r); err != nil {
				return err
			}
			if r.Patch == "" {
				return &exitError{1, fmt.Sprintf("request #%d has no requested file changes", id)}
			}
			fmt.Fprint(c.stdout, r.Patch)
			return nil
		default:
			var r api.Request
			if err := c.call("POST", fmt.Sprintf("/api/requests/%d/cancel", id), nil, "", &r); err != nil {
				return err
			}
			fmt.Fprintf(c.stdout, "request #%d cancelled\n", id)
			return nil
		}
	case "list":
		var rs []api.Request
		if err := c.call("GET", "/api/requests", nil, "", &rs); err != nil {
			return err
		}
		for _, r := range rs {
			fmt.Fprintf(c.stdout, "#%d\t%s\t%s\t%s\n", r.ID, r.State, r.Kind, r.Repo)
		}
		return nil
	case "help":
		fmt.Fprint(c.stdout, usage)
		return nil
	}
	return usageError("unknown command " + args[0])
}

// readKey returns the API key from keyFile, GH_GATE_KEY_FILE or GH_GATE_KEY.
func readKey(keyFile string) (string, error) {
	if keyFile == "" {
		keyFile = os.Getenv("GH_GATE_KEY_FILE")
	}
	key := os.Getenv("GH_GATE_KEY")
	if keyFile != "" {
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return "", fmt.Errorf("read API key: %w", err)
		}
		key = string(b)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", errors.New("API key is required: pass --key-file, or set GH_GATE_KEY_FILE or GH_GATE_KEY")
	}
	if strings.ContainsAny(key, "\r\n") {
		return "", errors.New("the API key must be a single line")
	}
	return key, nil
}

// gitAuth returns git options, and the environment entries they read, that
// send the API key as an HTTP header for requests to pushURL. The options
// have command-line precedence and are scoped to the exact upload URL, so
// other configuration cannot override them. Values go through --config-env:
// the key stays out of process listings, and git splits -c at the first "=",
// which a URL path may contain. The empty value first clears extra headers
// from other configuration, which could otherwise send a different
// Authorization header, and redirects are not followed.
func (c *cli) gitAuth(pushURL string) (args, env []string) {
	section := "http." + pushURL
	return []string{
		"--config-env=" + section + ".extraHeader=GH_GATE_GIT_EMPTY",
		"--config-env=" + section + ".extraHeader=GH_GATE_GIT_AUTH",
		"--config-env=" + section + ".followRedirects=GH_GATE_GIT_FALSE",
	}, []string{
		"GH_GATE_GIT_EMPTY=",
		"GH_GATE_GIT_AUTH=Authorization: Bearer " + c.key,
		"GH_GATE_GIT_FALSE=false",
	}
}

// call performs an agent API call. Gate refusals become exitError with
// ExitRefused; transport problems are returned as plain errors.
func (c *cli) call(method, path string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequest(method, c.url+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e api.Error
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			return &exitError{ExitRefused, e.Error}
		}
		return fmt.Errorf("gate returned %s: %s", resp.Status, strings.TrimSpace(string(data)))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *cli) submit(cr *api.CreateRequest, files []localFile) (*api.Request, error) {
	var body bytes.Buffer
	ct := "application/json"
	if len(files) == 0 {
		json.NewEncoder(&body).Encode(cr)
	} else {
		for _, f := range files {
			cr.Attachments = append(cr.Attachments, api.Attachment{Name: f.name, Alt: f.alt})
		}
		mw := multipart.NewWriter(&body)
		w, _ := mw.CreateFormField("request")
		json.NewEncoder(w).Encode(cr)
		for i, f := range files {
			fw, _ := mw.CreateFormFile(fmt.Sprintf("file%d", i), f.name)
			fw.Write(f.data)
		}
		mw.Close()
		ct = mw.FormDataContentType()
	}
	var r api.Request
	if err := c.call("POST", "/api/requests", &body, ct, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// finishSubmit prints the new request, or waits for it.
func (c *cli) finishSubmit(r *api.Request, wait bool) error {
	if wait {
		return c.wait(r.ID)
	}
	if api.Final(r.State) {
		c.describe(r)
		if code := api.ExitCode(r.State); code != 0 {
			return &exitError{code, ""}
		}
		return nil
	}
	fmt.Fprintf(c.stdout, "request #%d %s; run: gh-gate wait %d\n", r.ID, r.State, r.ID)
	return nil
}

func (c *cli) wait(id int64) error {
	for {
		var r api.Request
		if err := c.call("GET", fmt.Sprintf("/api/requests/%d?wait=50", id), nil, "", &r); err != nil {
			var ee *exitError
			if errors.As(err, &ee) {
				return err
			}
			fmt.Fprintf(c.stderr, "gh-gate: %v; retrying\n", err)
			time.Sleep(5 * time.Second)
			continue
		}
		if !api.Final(r.State) {
			continue
		}
		c.describe(&r)
		if code := api.ExitCode(r.State); code != 0 {
			return &exitError{code, ""}
		}
		return nil
	}
}

func (c *cli) describe(r *api.Request) {
	c.describeState(r)
	c.describeEdits(r)
	if r.State == api.StateDenied {
		fmt.Fprintf(c.stdout, "To revise, submit a new request with --revises %d.\n", r.ID)
	}
}

// describeEdits prints the owner's edits as diffs from the submitted text:
// applied ones on an approved request, requested ones on a denied request.
func (c *cli) describeEdits(r *api.Request) {
	if len(r.Edits) == 0 {
		return
	}
	out := c.stdout
	if r.State == api.StateDenied {
		fmt.Fprintln(out, "Requested changes (- submitted, + requested):")
	} else {
		fmt.Fprintln(out, "Edited by the owner before approval (- submitted, + approved):")
	}
	messages := false
	for _, e := range r.Edits {
		switch e.Field {
		case api.FieldFile:
			// Shown below as the patch.
			continue
		case api.FieldMessage:
			messages = true
			fmt.Fprintf(out, "message of commit %s:\n", e.Commit)
		case api.FieldDraft:
			fmt.Fprintf(out, "draft: %s, not %s\n", e.Edited, e.Submitted)
			continue
		default:
			fmt.Fprintf(out, "%s:\n", e.Field)
		}
		d := textdiff.Unified(textdiff.Lines(e.Submitted, e.Edited), 3)
		for _, l := range strings.SplitAfter(d, "\n") {
			if l != "" {
				fmt.Fprint(out, "  "+l)
			}
		}
	}
	if messages {
		fmt.Fprintln(out, "Reword those commits to match (for example with git rebase -i).")
	}
	if r.Patch != "" {
		fmt.Fprintln(out, "file changes:")
		for _, l := range strings.SplitAfter(r.Patch, "\n") {
			if l != "" {
				fmt.Fprint(out, "  "+l)
			}
		}
		if !strings.HasSuffix(r.Patch, "\n") {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "Apply on top of the pushed commit and commit:\n  gh-gate patch %d | git apply\n", r.ID)
	}
}

func (c *cli) describeState(r *api.Request) {
	out := c.stdout
	switch r.State {
	case api.StateDone, api.StateNoop:
		if r.Kind == api.KindGrant && r.Grant != nil {
			fmt.Fprintf(out, "grant #%d created: %s\n", r.GrantID, describeGrant(r.Grant))
			for _, ch := range r.Changed {
				fmt.Fprintf(out, "changed by the owner: %s\n", ch)
			}
			return
		}
		fmt.Fprintf(out, "request #%d %s", r.ID, r.State)
		if r.ApprovedBy != "" {
			fmt.Fprintf(out, " (approved by %s)", r.ApprovedBy)
		}
		fmt.Fprintln(out)
		if r.URL != "" {
			fmt.Fprintln(out, r.URL)
		}
		if r.SHA != "" {
			fmt.Fprintln(out, r.SHA)
		}
		if r.Note != "" {
			fmt.Fprintf(out, "note: %s\n", r.Note)
		}
	case api.StateDenied:
		fmt.Fprintf(out, "request #%d denied", r.ID)
		if r.Reason != "" {
			fmt.Fprintf(out, ": %s", r.Reason)
		}
		fmt.Fprintln(out)
	case api.StateFailed:
		if r.ApprovedBy != "" {
			fmt.Fprintf(out, "request #%d approved by %s but failed: %s\n", r.ID, r.ApprovedBy, r.Error)
		} else {
			fmt.Fprintf(out, "request #%d failed: %s\n", r.ID, r.Error)
		}
	case api.StateUnknown:
		fmt.Fprintf(out, "request #%d outcome unknown: %s\n", r.ID, r.Error)
	default:
		fmt.Fprintf(out, "request #%d %s\n", r.ID, r.State)
		if r.Error != "" {
			fmt.Fprintln(out, r.Error)
		}
	}
}

func describeGrant(g *api.GrantTerms) string {
	var s string
	switch g.Kind {
	case api.GrantPush:
		s = fmt.Sprintf("pushes to %s in %s", g.Ref, g.Repo)
	case api.GrantComment:
		s = fmt.Sprintf("comments on %s#%d", g.Repo, g.Number)
	case api.GrantEdit:
		s = fmt.Sprintf("title/body edits of %s#%d", g.Repo, g.Number)
	default:
		s = fmt.Sprintf("%s in %s", g.Kind, g.Repo)
	}
	var opts []string
	if g.AllowForce {
		opts = append(opts, "force allowed")
	}
	if g.AllowDelete {
		opts = append(opts, "deletion allowed")
	}
	if g.AllowWorkflows {
		opts = append(opts, "workflow changes allowed")
	}
	for _, b := range [][2]string{{"thread", g.Thread}, {"project", g.Project}, {"model", g.Model}} {
		if b[1] != "" {
			opts = append(opts, fmt.Sprintf("%s=%q", b[0], b[1]))
		}
	}
	if len(opts) > 0 {
		s += " (" + strings.Join(opts, ", ") + ")"
	}
	return s + fmt.Sprintf(", for %s", time.Duration(g.DurationSeconds)*time.Second)
}

func gitOutput(args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func (c *cli) push(args []string) error {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	var cm common
	cm.register(fs)
	force := fs.Bool("force", false, "allow a non-fast-forward update")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageError("push needs <owner/repo> <src>:<dst>")
	}
	if err := cm.check(); err != nil {
		return err
	}
	src, dst, ok := strings.Cut(pos[1], ":")
	if !ok || dst == "" {
		return usageError("refspec must be <src>:<dst> or :<dst>")
	}
	del := src == ""
	if !strings.HasPrefix(dst, "refs/") {
		prefix := "refs/heads/"
		if !del {
			if full, err := gitOutput("rev-parse", "--symbolic-full-name", src); err == nil && strings.HasPrefix(full, "refs/tags/") {
				prefix = "refs/tags/"
			}
		}
		dst = prefix + dst
	}
	var oid string
	if !del {
		if oid, err = gitOutput("rev-parse", "--verify", src); err != nil {
			return usageError(err.Error())
		}
	}
	cr := &api.CreateRequest{Kind: api.KindPush, Repo: pos[0], Fields: cm.fields, Revises: cm.revises,
		Payload: api.Payload{Ref: dst, Force: *force, Delete: del}}
	if !del {
		cr.Bases = bases(oid)
	}
	r, err := c.submit(cr, nil)
	if err != nil {
		return err
	}
	if err := c.upload(r, oid); err != nil {
		return err
	}
	return c.finishSubmit(r, cm.wait)
}

// bases lists the first-parent ancestors of oid for CreateRequest.Bases.
// Without them the upload still works, only larger.
func bases(oid string) []string {
	out, err := gitOutput("rev-list", "--first-parent", fmt.Sprintf("--max-count=%d", api.MaxBases), oid+"^{commit}")
	if err != nil {
		return nil
	}
	return strings.Fields(out)
}

// upload sends oid to a reserved request and refreshes r. Requests that are
// not reserved are left as they are.
func (c *cli) upload(r *api.Request, oid string) error {
	if r.State != api.StateReserved {
		return nil
	}
	pushURL := c.url + r.PushURL
	authArgs, authEnv := c.gitAuth(pushURL)
	cmd := exec.Command("git", append(authArgs, "push", "--no-verify", pushURL, fmt.Sprintf("%s:refs/gh-gate/%d", oid, r.ID))...)
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), authEnv...)
	cmd.Stdout, cmd.Stderr = c.stderr, c.stderr
	if err := cmd.Run(); err != nil {
		c.call("POST", fmt.Sprintf("/api/requests/%d/cancel", r.ID), nil, "", nil)
		return &exitError{ExitRefused, fmt.Sprintf("upload to the gate failed (%v); reservation #%d cancelled", err, r.ID)}
	}
	if err := c.call("GET", fmt.Sprintf("/api/requests/%d", r.ID), nil, "", r); err != nil {
		return err
	}
	if r.State == api.StateReserved {
		return &exitError{ExitRefused, fmt.Sprintf("the gate did not register the upload for #%d", r.ID)}
	}
	return nil
}

func number(s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
	if err != nil || n <= 0 {
		return 0, usageError("invalid number " + s)
	}
	return n, nil
}

func (c *cli) prCreate(args []string) error {
	fs := flag.NewFlagSet("pr create", flag.ContinueOnError)
	var cm common
	var bf bodyFlags
	cm.register(fs)
	bf.register(fs)
	base := fs.String("base", "", "base branch (defaults to repository default)")
	head := fs.String("head", "", "head branch or fork-owner:branch (defaults to current branch)")
	push := fs.Bool("push", false, "push the local head branch before creating the PR")
	force := fs.Bool("force", false, "with --push: allow a non-fast-forward update")
	title := fs.String("title", "", "title")
	draft := fs.Bool("draft", false, "open as draft")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageError("pr create needs <owner/repo>")
	}
	if err := cm.check(); err != nil {
		return err
	}
	if *title == "" {
		return usageError("--title is required")
	}
	if *force && !*push {
		return usageError("--force applies only with --push")
	}
	if *head == "" {
		// The full ref, since --short abbreviates to heads/<name> when a tag
		// shares the branch's name. Only git's newline is removed: a branch
		// name may end in other whitespace.
		out, err := exec.Command("git", "symbolic-ref", "-q", "HEAD").Output()
		branch, ok := strings.CutPrefix(strings.TrimSuffix(string(out), "\n"), "refs/heads/")
		if err != nil || !ok || branch == "" {
			return usageError("not on a branch; check out the head branch or name it with --head")
		}
		*head = branch
	}
	if *push && strings.Contains(*head, ":") {
		return usageError("--push only pushes to <owner/repo>, not to a fork")
	}
	body, files, err := bf.resolve(c.stdin)
	if err != nil {
		return err
	}
	p := api.Payload{Title: title, Body: body, Head: *head}
	if *base != "" {
		p.Base = base
	}
	if *draft {
		p.Draft = draft
	}
	cr := &api.CreateRequest{Kind: api.KindPRCreate, Repo: pos[0], Fields: cm.fields, Revises: cm.revises, Payload: p}
	var oid string
	if *push {
		if oid, err = gitOutput("rev-parse", "--verify", "refs/heads/"+*head+"^{commit}"); err != nil {
			return usageError(fmt.Sprintf("no local branch %s to push", *head))
		}
		cr.Payload.Ref, cr.Payload.Force = "refs/heads/"+*head, *force
		cr.Bases = bases(oid)
	}
	r, err := c.submit(cr, files)
	if err != nil {
		return err
	}
	if err := c.upload(r, oid); err != nil {
		return err
	}
	return c.finishSubmit(r, cm.wait)
}

func (c *cli) prEdit(args []string) error {
	fs := flag.NewFlagSet("pr edit", flag.ContinueOnError)
	var cm common
	var bf bodyFlags
	cm.register(fs)
	bf.register(fs)
	var title, base optString
	fs.Var(&title, "title", "title")
	fs.Var(&base, "base", "base branch")
	closePR := fs.Bool("close", false, "close the PR")
	reopen := fs.Bool("reopen", false, "reopen the PR")
	draft := fs.Bool("draft", false, "convert to draft (separate request)")
	ready := fs.Bool("ready", false, "mark ready for review (separate request)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageError("pr edit needs <owner/repo> <number>")
	}
	if err := cm.check(); err != nil {
		return err
	}
	n, err := number(pos[1])
	if err != nil {
		return err
	}
	body, files, err := bf.resolve(c.stdin)
	if err != nil {
		return err
	}
	other := title.set || base.set || body != nil || *closePR || *reopen
	cr := &api.CreateRequest{Repo: pos[0], Fields: cm.fields, Revises: cm.revises}
	switch {
	case *draft || *ready:
		if (*draft && *ready) || other {
			return usageError("--draft and --ready are separate requests and cannot be combined with other edits")
		}
		cr.Kind, cr.Payload = api.KindPRDraft, api.Payload{Number: n, Draft: draft}
	default:
		if *closePR && *reopen {
			return usageError("use --close or --reopen, not both")
		}
		cr.Kind = api.KindPREdit
		cr.Payload = api.Payload{Number: n, Body: body}
		if title.set {
			cr.Payload.Title = &title.v
		}
		if base.set {
			cr.Payload.Base = &base.v
		}
		if *closePR || *reopen {
			st := "closed"
			if *reopen {
				st = "open"
			}
			cr.Payload.State = &st
		}
	}
	r, err := c.submit(cr, files)
	if err != nil {
		return err
	}
	return c.finishSubmit(r, cm.wait)
}

func (c *cli) prMerge(args []string) error {
	fs := flag.NewFlagSet("pr merge", flag.ContinueOnError)
	var cm common
	cm.register(fs)
	method := fs.String("method", "", "merge, squash or rebase")
	ctitle := fs.String("commit-title", "", "merge commit title")
	cmsg := fs.String("commit-message", "", "merge commit message")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageError("pr merge needs <owner/repo> <number>")
	}
	if err := cm.check(); err != nil {
		return err
	}
	n, err := number(pos[1])
	if err != nil {
		return err
	}
	r, err := c.submit(&api.CreateRequest{Kind: api.KindPRMerge, Repo: pos[0], Fields: cm.fields, Revises: cm.revises,
		Payload: api.Payload{Number: n, Method: *method, CommitTitle: *ctitle, CommitMessage: *cmsg}}, nil)
	if err != nil {
		return err
	}
	return c.finishSubmit(r, cm.wait)
}

func (c *cli) issueCreate(args []string) error {
	fs := flag.NewFlagSet("issue create", flag.ContinueOnError)
	var cm common
	var bf bodyFlags
	cm.register(fs)
	bf.register(fs)
	title := fs.String("title", "", "title")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageError("issue create needs <owner/repo>")
	}
	if err := cm.check(); err != nil {
		return err
	}
	if *title == "" {
		return usageError("--title is required")
	}
	body, files, err := bf.resolve(c.stdin)
	if err != nil {
		return err
	}
	r, err := c.submit(&api.CreateRequest{Kind: api.KindIssueCreate, Repo: pos[0], Fields: cm.fields, Revises: cm.revises,
		Payload: api.Payload{Title: title, Body: body}}, files)
	if err != nil {
		return err
	}
	return c.finishSubmit(r, cm.wait)
}

func (c *cli) bodyRequest(name, kind string, args []string) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	var cm common
	var bf bodyFlags
	cm.register(fs)
	bf.register(fs)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageError(name + " needs <owner/repo> <number>")
	}
	if err := cm.check(); err != nil {
		return err
	}
	n, err := number(pos[1])
	if err != nil {
		return err
	}
	body, files, err := bf.resolve(c.stdin)
	if err != nil {
		return err
	}
	if body == nil {
		return usageError("--body or --body-file is required")
	}
	r, err := c.submit(&api.CreateRequest{Kind: kind, Repo: pos[0], Fields: cm.fields, Revises: cm.revises,
		Payload: api.Payload{Number: n, Body: body}}, files)
	if err != nil {
		return err
	}
	return c.finishSubmit(r, cm.wait)
}

func (c *cli) issueEdit(args []string) error {
	return c.bodyRequest("issue edit", api.KindIssueEdit, args)
}
func (c *cli) comment(args []string) error { return c.bodyRequest("comment", api.KindComment, args) }

func (c *cli) grant(args []string) error {
	fs := flag.NewFlagSet("grant", flag.ContinueOnError)
	var cm common
	cm.register(fs)
	var allow multiFlag
	fs.Var(&allow, "allow", "comma-separated actions to grant (or 'all')")
	branchFlag := fs.String("branch", "", "push: restrict to one branch (empty for any branch)")
	numFlag := fs.String("number", "", "numbered actions: restrict to one PR or issue number")
	dur := fs.Duration("for", 0, "how long the grant lasts, e.g. 2h")
	af := fs.Bool("allow-force", false, "push grants: also cover force pushes")
	ad := fs.Bool("allow-delete", false, "push grants: also cover deleting branches/tags")
	aw := fs.Bool("allow-workflows", false, "push grants: also cover .github/workflows/ changes")
	at := fs.Bool("allow-tags", false, "push grants: also cover tag pushes")
	ab := fs.Bool("allow-base-state", false, "pr-edit grants: also cover base branch and open/closed state")
	bt := fs.Bool("bind-thread", false, "only match requests with this --thread")
	bp := fs.Bool("bind-project", false, "only match requests with this --project")
	bm := fs.Bool("bind-model", false, "only match requests with this --model")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if err := cm.check(); err != nil {
		return err
	}
	if *dur <= 0 {
		return usageError("--for is required")
	}
	t := &api.GrantTerms{
		AllowForce:      *af,
		AllowDelete:     *ad,
		AllowWorkflows:  *aw,
		AllowTags:       *at,
		AllowBaseState:  *ab,
		DurationSeconds: int64(*dur / time.Second),
	}
	if *bt {
		t.Thread = cm.fields.Thread
	}
	if *bp {
		t.Project = cm.fields.Project
	}
	if *bm {
		t.Model = cm.fields.Model
	}
	var repo string
	if len(allow) > 0 {
		if len(pos) != 1 {
			return usageError("grant with --allow needs <owner/repo>")
		}
		repo = pos[0]
		for _, raw := range allow {
			for _, part := range strings.Split(raw, ",") {
				a := strings.TrimSpace(part)
				switch a {
				case "":
				case "all":
					t.Actions = append(t.Actions, api.GrantActions...)
				case api.GrantEdit:
					t.Actions = append(t.Actions, api.KindPREdit, api.KindIssueEdit)
				default:
					t.Actions = append(t.Actions, a)
				}
			}
		}
		if len(t.Actions) == 0 {
			return usageError("--allow needs at least one action")
		}
		if b := strings.TrimSpace(*branchFlag); b != "" {
			t.Ref = "refs/heads/" + strings.TrimPrefix(b, "refs/heads/")
		}
		if raw := strings.TrimSpace(*numFlag); raw != "" {
			n, err := number(raw)
			if err != nil {
				return err
			}
			t.Number = n
		}
	} else {
		if len(pos) != 2 {
			return usageError("grant needs <kind> <target>, or <owner/repo> --allow <actions>")
		}
		kind, target := pos[0], pos[1]
		if b := strings.TrimSpace(*branchFlag); b != "" {
			t.Ref = "refs/heads/" + strings.TrimPrefix(b, "refs/heads/")
		}
		if raw := strings.TrimSpace(*numFlag); raw != "" {
			n, err := number(raw)
			if err != nil {
				return err
			}
			t.Number = n
		}
		repo = target
		switch kind {
		case api.GrantPush:
			if r, branch, ok := strings.Cut(target, ":"); ok {
				if branch == "" {
					return usageError("push grant target is owner/repo or owner/repo:branch")
				}
				repo, t.Ref = r, "refs/heads/"+strings.TrimPrefix(branch, "refs/heads/")
			}
			if t.Ref != "" && !t.AllowTags {
				t.Kind = api.GrantPush
			} else {
				t.Actions = []string{api.KindPush}
			}
		case api.GrantComment:
			if r, num, ok := strings.Cut(target, "#"); ok {
				n, err := number(num)
				if err != nil {
					return err
				}
				repo, t.Number = r, n
			}
			if t.Number > 0 {
				t.Kind = api.GrantComment
			} else {
				t.Actions = []string{api.KindComment}
			}
		case api.GrantEdit:
			if r, num, ok := strings.Cut(target, "#"); ok {
				n, err := number(num)
				if err != nil {
					return err
				}
				repo, t.Number = r, n
			}
			if t.Number > 0 && !t.AllowBaseState {
				t.Kind = api.GrantEdit
			} else {
				t.Actions = []string{api.KindPREdit, api.KindIssueEdit}
			}
		case api.KindPREdit, api.KindPRDraft, api.KindPRMerge, api.KindIssueEdit:
			if r, num, ok := strings.Cut(target, "#"); ok {
				n, err := number(num)
				if err != nil {
					return err
				}
				repo, t.Number = r, n
			}
			t.Actions = []string{kind}
		case api.GrantPRCreate, api.GrantIssueCreate:
			t.Kind = kind
		default:
			return usageError("unknown grant kind " + kind)
		}
	}
	r, err := c.submit(&api.CreateRequest{Kind: api.KindGrant, Repo: repo, Fields: cm.fields, Revises: cm.revises,
		Payload: api.Payload{Grant: t}}, nil)
	if err != nil {
		return err
	}
	return c.finishSubmit(r, cm.wait)
}
