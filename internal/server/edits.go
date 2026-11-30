package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/langsjo/gh-gate/internal/api"
)

// Limits on files offered for editing. Every offered file is embedded in the
// request page, and unedited ones may be posted back with the decision.
const (
	maxEditFile  = 128 << 10
	maxEditFiles = 1 << 20 // total over all offered files
)

// editField is an agent-written text field the owner can change. Edits of
// text the gate posts itself can be approved; edits of pushed commits and
// files can only be sent back to the agent with a denial.
type editField struct {
	Name      string // api.Field* constant
	Commit    string // FieldMessage: the commit
	Path      string // FieldFile: the file
	Label     string
	Value     string // as submitted by the agent
	Multiline bool
	Checkbox  bool // Value is "true" or "false"
	Hint      string
}

// FormName is the decision-form field that carries the owner's version.
func (f editField) FormName() string {
	switch {
	case f.Commit != "":
		return "edit_" + f.Name + "_" + f.Commit
	case f.Path != "":
		// Paths may hold characters that browsers rewrite in field names.
		sum := sha256.Sum256([]byte(f.Path))
		return "edit_" + f.Name + "_" + hex.EncodeToString(sum[:16])
	}
	return "edit_" + f.Name
}

// Approvable reports whether the gate can carry out an edit of the field.
// Pushed commits are the agent's; the gate does not rewrite them.
func (f editField) Approvable() bool { return approvableField(f.Name) }

func approvableField(name string) bool { return name != api.FieldMessage && name != api.FieldFile }

// Rows is the textarea height for the field.
func (f editField) Rows() int {
	switch f.Name {
	case api.FieldMessage:
		return 6
	case api.FieldFile:
		return min(max(strings.Count(f.Value, "\n")+1, 6), 24)
	}
	return 12
}

// LineNumbers is the gutter text of a file editor.
func (f editField) LineNumbers() string {
	n := strings.Count(f.Value, "\n") + 1
	if strings.HasSuffix(f.Value, "\n") {
		n--
	}
	var sb strings.Builder
	for i := 1; i <= max(n, 1); i++ {
		sb.WriteString(strconv.Itoa(i))
		sb.WriteByte('\n')
	}
	return sb.String()
}

// normalize maps a value to the form it is compared in. Browsers submit
// textarea line breaks as CRLF and turn lone CRs into line breaks. Git strips
// trailing blank lines from commit messages, so they do not count as a change
// there.
func (f editField) normalize(v string) string {
	v = strings.ReplaceAll(strings.ReplaceAll(v, "\r\n", "\n"), "\r", "\n")
	if !f.Multiline {
		// Single-line inputs drop line breaks from their value.
		v = strings.ReplaceAll(v, "\n", "")
	}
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
	draft := editField{Name: api.FieldDraft, Label: "Draft", Value: strconv.FormatBool(p.Draft != nil && *p.Draft), Checkbox: true}
	body := editField{Name: api.FieldBody, Label: "Body (Markdown)", Value: str(p.Body), Multiline: true}
	if len(r.Attachments) > 0 {
		body.Hint = "Attachments are referenced as " + api.AttachmentScheme + "N; removing a reference leaves that attachment unposted."
	}
	// A tag object names its commit, so nothing under a tag is offered for
	// editing.
	var pushed []editField
	if r.pushes() && !r.Pinned.Tag && r.Pinned.Peeled != "" {
		recv := s.recvGit(ctx, r, nil)
		msgs, err := commitMessages(recv, r.Pinned.Commits)
		if err != nil {
			return nil, err
		}
		for _, c := range r.Pinned.Commits {
			msg, ok := msgs[c]
			if !ok {
				continue
			}
			f := editField{Name: api.FieldMessage, Commit: c, Label: "Commit message", Multiline: true}
			f.Value = f.normalize(msg)
			pushed = append(pushed, f)
		}
		files, err := editableFiles(recv, r.Pinned.Base, r.Pinned.Peeled)
		if err != nil {
			return nil, err
		}
		pushed = append(pushed, files...)
	}
	switch r.Kind {
	case api.KindPush:
		return pushed, nil
	case api.KindPRCreate:
		return append([]editField{title, body, draft}, pushed...), nil
	case api.KindIssueCreate:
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

// recvGit runs git in the receive repository of push r, which sees the
// repository cache's objects too. env adds variables.
func (s *Server) recvGit(ctx context.Context, r *request, env []string) gitFn {
	env = append([]string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(s.cacheDir(r.RepoID), "objects")}, env...)
	dir := s.receiveDir(r.ID)
	return func(stdin io.Reader, args ...string) ([]byte, error) { return s.git(ctx, dir, env, stdin, args...) }
}

// editableFiles returns the regular text files that differ between base
// and tip, with their content at tip, in path order, within the size limits.
// Files with mixed or lone-CR line endings are left out, since the editor
// would rewrite their unchanged lines.
func editableFiles(recv gitFn, base, tip string) ([]editField, error) {
	if base == "" {
		base = emptyTree(recv)
	}
	out, err := recv(nil, "diff", "--raw", "-z", "--no-renames", "--no-abbrev", base, tip)
	if err != nil {
		return nil, err
	}
	var files []editField
	var oids []string
	parts := bytes.Split(out, []byte{0})
	for i := 0; i+1 < len(parts); i += 2 {
		// :old-mode new-mode old-oid new-oid status NUL path NUL
		meta := strings.Fields(strings.TrimPrefix(string(parts[i]), ":"))
		if len(meta) != 5 || meta[4] == "D" || (meta[1] != "100644" && meta[1] != "100755") {
			continue
		}
		path := string(parts[i+1])
		files = append(files, editField{Name: api.FieldFile, Path: path, Label: path, Multiline: true})
		oids = append(oids, meta[3])
	}
	if len(oids) == 0 {
		return nil, nil
	}
	// Sizes come first, so only blobs within the limits are read.
	out, err = recv(strings.NewReader(strings.Join(oids, "\n")+"\n"), "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return nil, err
	}
	sizes := lines(out)
	if len(sizes) != len(oids) {
		return nil, fmt.Errorf("cat-file returned %d of %d sizes", len(sizes), len(oids))
	}
	total := 0
	var keep []int
	var keepOIDs []string
	for i, sz := range sizes {
		n, err := strconv.Atoi(sz)
		if err != nil || n > maxEditFile || total+n > maxEditFiles {
			continue
		}
		total += n
		keep = append(keep, i)
		keepOIDs = append(keepOIDs, oids[i])
	}
	objs, err := catBatch(recv, keepOIDs)
	if err != nil {
		return nil, err
	}
	var editable []editField
	for k, i := range keep {
		data := objs[k]
		crlf := bytes.Count(data, []byte("\r\n"))
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 ||
			bytes.Count(data, []byte("\r")) != crlf || crlf > 0 && crlf != bytes.Count(data, []byte("\n")) {
			continue
		}
		f := files[i]
		f.Value = string(data)
		editable = append(editable, f)
	}
	return editable, nil
}

// catBatch returns the contents of objects, in order.
func catBatch(recv gitFn, oids []string) ([][]byte, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	out, err := recv(strings.NewReader(strings.Join(oids, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	objs := make([][]byte, 0, len(oids))
	for len(out) > 0 {
		nl := bytes.IndexByte(out, '\n')
		if nl < 0 {
			return nil, fmt.Errorf("truncated cat-file output")
		}
		f := strings.Fields(string(out[:nl]))
		if len(f) != 3 {
			return nil, fmt.Errorf("unexpected cat-file output %q", out[:nl])
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || nl+1+size > len(out) {
			return nil, fmt.Errorf("unexpected cat-file output %q", out[:nl])
		}
		objs = append(objs, out[nl+1:nl+1+size])
		out = out[min(nl+2+size, len(out)):]
	}
	if len(objs) != len(oids) {
		return nil, fmt.Errorf("cat-file returned %d of %d objects", len(objs), len(oids))
	}
	return objs, nil
}

// commitMessages returns the raw messages of commits. Commits whose message
// is not UTF-8, or that declare another encoding, are left out: the editor
// would show them garbled.
func commitMessages(recv gitFn, commits []string) (map[string]string, error) {
	objs, err := catBatch(recv, commits)
	if err != nil {
		return nil, err
	}
	msgs := make(map[string]string, len(commits))
	for i, obj := range objs {
		header, msg, _ := bytes.Cut(obj, []byte("\n\n"))
		if !utf8.Valid(msg) || !utf8Encoding(header) {
			continue
		}
		msgs[commits[i]] = string(msg)
	}
	return msgs, nil
}

// utf8Encoding reports whether a commit header declares no encoding or UTF-8.
func utf8Encoding(header []byte) bool {
	for _, l := range bytes.Split(header, []byte("\n")) {
		if enc, ok := bytes.CutPrefix(l, []byte("encoding ")); ok {
			e := strings.ToLower(string(enc))
			return e == "utf-8" || e == "utf8"
		}
	}
	return true
}

// patchIDs maps each of commits that changes files to its stable patch id.
func patchIDs(recv gitFn, commits []string) (map[string]string, error) {
	ids := map[string]string{}
	if len(commits) == 0 {
		return ids, nil
	}
	log, err := recv(strings.NewReader(strings.Join(commits, "\n")+"\n"), "log", "--stdin", "--no-walk=unsorted",
		"-p", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--format=commit %H")
	if err != nil {
		return nil, err
	}
	out, err := recv(bytes.NewReader(log), "patch-id", "--stable")
	if err != nil {
		return nil, err
	}
	for _, l := range lines(out) {
		if f := strings.Fields(l); len(f) == 2 {
			ids[f[1]] = f[0]
		}
	}
	return ids, nil
}

// approvableEdits returns the owner's edits on an approve form, refusing
// edits the gate cannot carry out.
func (s *Server) approvableEdits(ctx context.Context, r *request, form url.Values) ([]api.Edit, error) {
	edits, err := s.parseEdits(ctx, r, form)
	if err != nil {
		return nil, err
	}
	for _, e := range edits {
		if !approvableField(e.Field) {
			return nil, errf(400, "the gate does not rewrite pushed commits, so %s cannot be approved: deny the request to send your edits to the agent, or clear them to approve", editName(e))
		}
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
		raw := vs[0]
		if f.Checkbox {
			// An unchecked box submits only the hidden "false" before it.
			raw = vs[len(vs)-1]
			if raw != "true" && raw != "false" {
				return nil, errf(400, "%s must be true or false", f.Name)
			}
		}
		// Browsers never submit line breaks from single-line inputs.
		if !f.Multiline && strings.ContainsAny(raw, "\r\n") {
			return nil, errf(400, "%s must be a single line", f.Name)
		}
		v := f.normalize(raw)
		if v == f.normalize(f.Value) {
			continue
		}
		name := editName(api.Edit{Field: f.Name, Commit: f.Commit, Path: f.Path})
		if strings.Contains(v, "\x00") {
			return nil, errf(400, "%s contains NUL", name)
		}
		switch {
		case f.Name == api.FieldTitle && strings.TrimSpace(v) == "":
			return nil, errf(400, "title cannot be empty")
		case f.Name == api.FieldMessage && strings.TrimSpace(v) == "":
			return nil, errf(400, "%s cannot be empty", name)
		case f.Name == api.FieldBody && r.Kind == api.KindComment && strings.TrimSpace(v) == "":
			return nil, errf(400, "comment body cannot be empty")
		case f.Name == api.FieldFile && len(v) > 4*maxEditFile:
			return nil, errf(400, "%s is too large", name)
		}
		if f.Name == api.FieldBody {
			for _, m := range rePlaceholder.FindAllStringSubmatch(v, -1) {
				if i, err := strconv.Atoi(m[1]); err != nil || i >= len(r.Attachments) {
					return nil, errf(400, "body references attachment %s, which the request does not have", m[0])
				}
			}
		}
		// A file keeps its CRLF line endings.
		if f.Name == api.FieldFile && strings.Contains(f.Value, "\r\n") {
			v = strings.ReplaceAll(v, "\n", "\r\n")
		}
		submitted := f.Value
		if f.Name != api.FieldFile {
			submitted = f.normalize(f.Value)
		}
		edits = append(edits, api.Edit{Field: f.Name, Commit: f.Commit, Path: f.Path, Submitted: submitted, Edited: v})
	}
	return edits, nil
}

// requestedPatch returns the file edits among edits as a diff against the
// pushed commit of r.
func (s *Server) requestedPatch(ctx context.Context, r *request, edits []api.Edit) (string, error) {
	var files []api.Edit
	for _, e := range edits {
		if e.Field == api.FieldFile {
			files = append(files, e)
		}
	}
	if len(files) == 0 {
		return "", nil
	}
	tmp, err := os.MkdirTemp("", "gh-gate-edit-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	recv := s.recvGit(ctx, r, []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")})
	tip := r.Pinned.Peeled
	if _, err := recv(nil, "read-tree", tip); err != nil {
		return "", err
	}
	for _, e := range files {
		mode, _ := regularFile(recv, tip, e.Path)
		if mode == "" {
			return "", fmt.Errorf("%s is not a regular file at %s", e.Path, tip)
		}
		blob, err := recv(strings.NewReader(e.Edited), "hash-object", "-w", "--stdin")
		if err != nil {
			return "", err
		}
		if _, err := recv(nil, "update-index", "--cacheinfo", mode, strings.TrimSpace(string(blob)), e.Path); err != nil {
			return "", err
		}
	}
	tree, err := recv(nil, "write-tree")
	if err != nil {
		return "", err
	}
	out, err := recv(nil, "diff", "--no-color", "--no-renames", "--no-ext-diff", tip, strings.TrimSpace(string(tree)))
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// regularFile returns the mode and blob id of path at commit when it is a
// regular file, and empty strings otherwise.
func regularFile(recv gitFn, commit, path string) (mode, oid string) {
	out, err := recv(nil, "ls-tree", "-z", commit, "--", ":(literal)"+path)
	if err != nil {
		return "", ""
	}
	// mode SP type SP oid TAB path NUL
	meta, name, ok := strings.Cut(strings.TrimSuffix(string(out), "\x00"), "\t")
	f := strings.Fields(meta)
	if !ok || name != path || len(f) != 3 || f[1] != "blob" || (f[0] != "100644" && f[0] != "100755") {
		return "", ""
	}
	return f[0], f[2]
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// requestedCheck says whether a revision made one change the owner asked
// for when denying the request it revises. Unknown, when set, says why the
// change could not be checked.
type requestedCheck struct {
	Label   string
	Done    bool
	Unknown string
}

// checkRequested compares a revision with the changes requested on prev.
// A requested commit message counts as made when an incoming commit of the
// revision with the same changes as the commit it was requested for (by
// patch id) carries it, so reordered, swapped or unrelated commits do not
// count. Without such a commit, the commit at the same position counts when
// both requests push as many commits. A requested file counts as made when the revision's tip holds
// exactly that content as a regular file.
func (s *Server) checkRequested(ctx context.Context, prev, cur *request) []requestedCheck {
	if prev.State != api.StateDenied || len(prev.Edits) == 0 || !sameTarget(prev, cur) {
		return nil
	}
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	norm := func(field, v string) string { return editField{Name: field, Multiline: true}.normalize(v) }
	// objects says why the pushed objects of r cannot be read, or "".
	objects := func(r *request, whose string) string {
		switch {
		case !r.pushes():
			return whose + " pushes no commits"
		case r.State == api.StateReserved:
			return whose + " is waiting for its upload"
		case r.Pinned.Peeled == "":
			return whose + " ended before its upload"
		}
		if _, err := os.Stat(s.receiveDir(r.ID)); err != nil {
			return "the objects " + whose + " pushed are no longer kept"
		}
		return ""
	}
	// prevIDs and curIDs map incoming commits to patch ids; curMsgs maps the
	// revision's incoming commits to their normalized messages.
	var prevIDs, curIDs, curMsgs map[string]string
	msgsWhy := ""
	if slices.ContainsFunc(prev.Edits, func(e api.Edit) bool { return e.Field == api.FieldMessage }) {
		if msgsWhy = objects(cur, "the revision"); msgsWhy == "" {
			msgsWhy = objects(prev, "the denied request")
		}
		if msgsWhy == "" {
			var err error
			prevIDs, err = patchIDs(s.recvGit(ctx, prev, nil), prev.Pinned.Commits)
			recv := s.recvGit(ctx, cur, nil)
			if err == nil {
				curIDs, err = patchIDs(recv, cur.Pinned.Commits)
			}
			if err == nil {
				curMsgs, err = commitMessages(recv, cur.Pinned.Commits)
			}
			if err != nil {
				msgsWhy = "the commits cannot be read"
			}
		}
	}
	var out []requestedCheck
	for _, e := range prev.Edits {
		c := requestedCheck{Label: editName(e)}
		switch e.Field {
		case api.FieldMessage:
			c.Label += ": " + firstLine(e.Edited)
			if c.Unknown = msgsWhy; c.Unknown != "" {
				break
			}
			// Commits without changes, such as merges, have no patch id.
			var match []string
			if id := prevIDs[e.Commit]; id != "" {
				for _, rc := range cur.Pinned.Commits {
					if curIDs[rc] == id {
						match = append(match, rc)
					}
				}
			}
			// A commit amended with other changes too is matched by its
			// position when both requests push as many commits, unless the
			// commit there has the changes of another commit of prev.
			if i := slices.Index(prev.Pinned.Commits, e.Commit); len(match) == 0 && i >= 0 && len(prev.Pinned.Commits) == len(cur.Pinned.Commits) {
				if rc := cur.Pinned.Commits[i]; curIDs[rc] == "" || !slices.ContainsFunc(prev.Pinned.Commits, func(pc string) bool { return prevIDs[pc] == curIDs[rc] }) {
					match = []string{rc}
				}
			}
			if len(match) == 0 {
				c.Unknown = "no incoming commit of the revision has the same changes"
			}
			for _, rc := range match {
				if m, ok := curMsgs[rc]; ok && norm(e.Field, m) == e.Edited {
					c.Done = true
				}
			}
		case api.FieldFile:
			if c.Unknown = objects(cur, "the revision"); c.Unknown != "" {
				break
			}
			recv := s.recvGit(ctx, cur, nil)
			want, err := recv(strings.NewReader(e.Edited), "hash-object", "--stdin")
			_, got := regularFile(recv, cur.Pinned.Peeled, e.Path)
			c.Done = err == nil && got != "" && strings.TrimSpace(string(want)) == got
		case api.FieldTitle:
			c.Done = str(cur.Payload.Title) == e.Edited
		case api.FieldBody:
			// A PR edit without a body leaves the body as it is.
			c.Done = !(cur.Kind == api.KindPREdit && cur.Payload.Body == nil) && norm(e.Field, str(cur.Payload.Body)) == e.Edited
		// A rebase merge makes no merge commit to carry them.
		case api.FieldDraft:
			c.Done = strconv.FormatBool(cur.Payload.Draft != nil && *cur.Payload.Draft) == e.Edited
		case api.FieldCommitTitle:
			c.Done = cur.Payload.Method != "rebase" && cur.Payload.CommitTitle == e.Edited
		case api.FieldCommitMessage:
			c.Done = cur.Payload.Method != "rebase" && norm(e.Field, cur.Payload.CommitMessage) == e.Edited
		}
		out = append(out, c)
	}
	return out
}

// sameTarget reports whether two requests of one kind act on the same
// repository and the same branch, PR or issue.
func sameTarget(a, b *request) bool {
	if a.Kind != b.Kind || a.RepoID != b.RepoID {
		return false
	}
	switch a.Kind {
	case api.KindPush:
		return a.Payload.Ref == b.Payload.Ref && a.Payload.Delete == b.Payload.Delete
	case api.KindPRCreate:
		return a.Payload.Head == b.Payload.Head && a.Payload.Base != nil && b.Payload.Base != nil && *a.Payload.Base == *b.Payload.Base
	case api.KindIssueCreate:
		return true
	}
	return a.Payload.Number == b.Payload.Number
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	return l
}

// editName names the field an edit changes.
func editName(e api.Edit) string {
	switch e.Field {
	case api.FieldMessage:
		return "message of commit " + shortSHA(e.Commit)
	case api.FieldFile:
		return "file " + e.Path
	}
	return e.Field
}

// editNames lists the edited fields for the audit log.
func editNames(edits []api.Edit) string {
	names := make([]string, len(edits))
	for i, e := range edits {
		names[i] = editName(e)
	}
	return strings.Join(names, ", ")
}
