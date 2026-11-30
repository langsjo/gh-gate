package server

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/langsjo/gh-gate/internal/api"
)

// editField is an agent-written text field the owner can change. Edits of
// text the gate posts itself can be approved; edits of pushed commits can
// only be sent back to the agent with a denial.
type editField struct {
	Name      string // api.Field* constant
	Commit    string // FieldMessage: the commit
	Label     string
	Value     string // as submitted by the agent
	Multiline bool
	Hint      string
}

// FormName is the decision-form field that carries the owner's version.
func (f editField) FormName() string {
	if f.Commit != "" {
		return "edit_" + f.Name + "_" + f.Commit
	}
	return "edit_" + f.Name
}

// normalize maps a submitted value to the form it is compared and stored in.
// Browsers submit textarea line breaks as CRLF. Git strips trailing blank
// lines from commit messages, so they do not count as a change there.
func (f editField) normalize(v string) string {
	v = strings.ReplaceAll(v, "\r\n", "\n")
	if f.Name == api.FieldMessage {
		v = strings.TrimRight(v, " \t\n")
	}
	return v
}

// editableFields lists the fields of r the owner can edit. Edits of an
// existing PR or issue cover only the fields the agent set, so approving never
// touches a field the request leaves alone.
func (s *Server) editableFields(ctx context.Context, r *request) ([]editField, error) {
	p := r.Payload
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	title := editField{Name: api.FieldTitle, Label: "Title", Value: str(p.Title)}
	body := editField{Name: api.FieldBody, Label: "Body (Markdown)", Value: str(p.Body), Multiline: true}
	if len(r.Attachments) > 0 {
		body.Hint = "Attachments are referenced as " + api.AttachmentScheme + "N; removing a reference leaves that attachment unposted."
	}
	switch r.Kind {
	case api.KindPush:
		// A tag object names its commit, so commits under a tag are not
		// offered for rewording.
		if r.Pinned.Tag || r.Pinned.Delete || len(r.Pinned.Commits) == 0 {
			return nil, nil
		}
		msgs, err := s.commitMessages(ctx, s.receiveDir(r.ID), r.Pinned.Commits)
		if err != nil {
			return nil, err
		}
		out := make([]editField, 0, len(r.Pinned.Commits))
		for _, c := range r.Pinned.Commits {
			f := editField{Name: api.FieldMessage, Commit: c, Label: "Commit message", Multiline: true}
			f.Value = f.normalize(msgs[c])
			out = append(out, f)
		}
		return out, nil
	case api.KindPRCreate, api.KindIssueCreate:
		return []editField{title, body}, nil
	case api.KindPREdit:
		var out []editField
		if p.Title != nil {
			out = append(out, title)
		}
		if p.Body != nil {
			out = append(out, body)
		}
		return out, nil
	case api.KindIssueEdit, api.KindComment:
		return []editField{body}, nil
	case api.KindPRMerge:
		if p.Method == "rebase" {
			return nil, nil
		}
		return []editField{
			{Name: api.FieldCommitTitle, Label: "Merge commit title", Value: p.CommitTitle, Hint: "Empty uses GitHub's default."},
			{Name: api.FieldCommitMessage, Label: "Merge commit message", Value: p.CommitMessage, Multiline: true, Hint: "Empty uses GitHub's default."},
		}, nil
	}
	return nil, nil
}

// editsApprovable reports whether the gate can carry out r with the owner's
// edits. Pushed commits are the agent's; the gate does not rewrite them.
func editsApprovable(r *request) bool { return r.Kind != api.KindPush }

// approvableEdits returns the owner's edits on an approve form, refusing
// edits the gate cannot carry out.
func (s *Server) approvableEdits(ctx context.Context, r *request, form url.Values) ([]api.Edit, error) {
	edits, err := s.parseEdits(ctx, r, form)
	if err != nil {
		return nil, err
	}
	if len(edits) > 0 && !editsApprovable(r) {
		return nil, errf(400, "the gate does not rewrite pushed commits: deny the request to send your edits to the agent, or clear them to approve")
	}
	return edits, nil
}

// parseEdits compares the decision form with r and returns the fields the
// owner changed. A field missing from the form is unchanged.
func (s *Server) parseEdits(ctx context.Context, r *request, form url.Values) ([]api.Edit, error) {
	fields, err := s.editableFields(ctx, r)
	if err != nil {
		return nil, err
	}
	var edits []api.Edit
	for _, f := range fields {
		vs, ok := form[f.FormName()]
		if !ok || len(vs) == 0 {
			continue
		}
		v := f.normalize(vs[0])
		if v == f.normalize(f.Value) {
			continue
		}
		name := f.Name
		if f.Commit != "" {
			name = "message of commit " + shortSHA(f.Commit)
		}
		if strings.Contains(v, "\x00") {
			return nil, errf(400, "%s contains NUL", name)
		}
		if !f.Multiline && strings.ContainsAny(v, "\r\n") {
			return nil, errf(400, "%s must be a single line", name)
		}
		switch {
		case f.Name == api.FieldTitle && strings.TrimSpace(v) == "":
			return nil, errf(400, "title cannot be empty")
		case f.Name == api.FieldMessage && strings.TrimSpace(v) == "":
			return nil, errf(400, "%s cannot be empty", name)
		case f.Name == api.FieldBody && r.Kind == api.KindComment && strings.TrimSpace(v) == "":
			return nil, errf(400, "comment body cannot be empty")
		}
		if f.Name == api.FieldBody {
			for _, m := range rePlaceholder.FindAllStringSubmatch(v, -1) {
				if i, err := strconv.Atoi(m[1]); err != nil || i >= len(r.Attachments) {
					return nil, errf(400, "body references attachment %s, which the request does not have", m[0])
				}
			}
		}
		edits = append(edits, api.Edit{Field: f.Name, Commit: f.Commit, Submitted: f.Value, Edited: v})
	}
	return edits, nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// commitMessages returns the raw messages of commits in the repository at dir.
func (s *Server) commitMessages(ctx context.Context, dir string, commits []string) (map[string]string, error) {
	msgs := make(map[string]string, len(commits))
	if len(commits) == 0 {
		return msgs, nil
	}
	out, err := s.git(ctx, dir, nil, strings.NewReader(strings.Join(commits, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	for len(out) > 0 {
		nl := bytes.IndexByte(out, '\n')
		if nl < 0 {
			return nil, fmt.Errorf("truncated cat-file output")
		}
		f := strings.Fields(string(out[:nl]))
		if len(f) != 3 || f[1] != "commit" {
			return nil, fmt.Errorf("unexpected cat-file output %q", out[:nl])
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || nl+1+size > len(out) {
			return nil, fmt.Errorf("unexpected cat-file output %q", out[:nl])
		}
		obj := out[nl+1 : nl+1+size]
		out = out[min(nl+2+size, len(out)):]
		if i := bytes.Index(obj, []byte("\n\n")); i >= 0 {
			msgs[f[0]] = string(obj[i+2:])
		} else {
			msgs[f[0]] = ""
		}
	}
	return msgs, nil
}

// requestedCheck says whether a revision made one change the owner asked
// for when denying the request it revises.
type requestedCheck struct {
	Label string
	Done  bool
}

// checkRequested compares a revision with the changes requested on prev.
// A requested commit message counts as made when any incoming commit of the
// revision carries it.
func (s *Server) checkRequested(ctx context.Context, prev, cur *request) []requestedCheck {
	if prev.State != api.StateDenied || len(prev.Edits) == 0 {
		return nil
	}
	var msgs map[string]bool
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	var out []requestedCheck
	for _, e := range prev.Edits {
		c := requestedCheck{Label: e.Field}
		switch e.Field {
		case api.FieldMessage:
			c.Label = fmt.Sprintf("message of commit %s: %s", shortSHA(e.Commit), firstLine(e.Edited))
			if msgs == nil {
				msgs = map[string]bool{}
				if m, err := s.commitMessages(ctx, s.receiveDir(cur.ID), cur.Pinned.Commits); err == nil {
					for _, v := range m {
						msgs[editField{Name: api.FieldMessage}.normalize(v)] = true
					}
				}
			}
			c.Done = msgs[e.Edited]
		case api.FieldTitle:
			c.Done = str(cur.Payload.Title) == e.Edited
		case api.FieldBody:
			c.Done = strings.ReplaceAll(str(cur.Payload.Body), "\r\n", "\n") == e.Edited
		case api.FieldCommitTitle:
			c.Done = cur.Payload.CommitTitle == e.Edited
		case api.FieldCommitMessage:
			c.Done = strings.ReplaceAll(cur.Payload.CommitMessage, "\r\n", "\n") == e.Edited
		}
		out = append(out, c)
	}
	return out
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

// editNames lists the edited fields for the audit log.
func editNames(edits []api.Edit) string {
	names := make([]string, len(edits))
	for i, e := range edits {
		names[i] = e.Field
		if e.Commit != "" {
			names[i] = "message of " + shortSHA(e.Commit)
		}
	}
	return strings.Join(names, ", ")
}
