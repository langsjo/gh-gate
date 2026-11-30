package server

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/langsjo/gh-gate/internal/api"
)

// editField is an agent-written text field the owner can change before
// approving.
type editField struct {
	Name      string // api.Field* constant
	Label     string
	Value     string // as submitted by the agent
	Multiline bool
	Hint      string
}

// FormName is the approve-form field that carries the owner's version.
func (f editField) FormName() string { return "edit_" + f.Name }

// editableFields lists the fields of r the owner can edit. Edits of an
// existing PR or issue cover only the fields the agent set, so approving never
// touches a field the request leaves alone.
func editableFields(r *request) []editField {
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
	case api.KindPRCreate, api.KindIssueCreate:
		return []editField{title, body}
	case api.KindPREdit:
		var out []editField
		if p.Title != nil {
			out = append(out, title)
		}
		if p.Body != nil {
			out = append(out, body)
		}
		return out
	case api.KindIssueEdit, api.KindComment:
		return []editField{body}
	case api.KindPRMerge:
		if p.Method == "rebase" {
			return nil
		}
		return []editField{
			{Name: api.FieldCommitTitle, Label: "Merge commit title", Value: p.CommitTitle, Hint: "Empty uses GitHub's default."},
			{Name: api.FieldCommitMessage, Label: "Merge commit message", Value: p.CommitMessage, Multiline: true, Hint: "Empty uses GitHub's default."},
		}
	}
	return nil
}

// parseEdits compares the approve form with r and returns the fields the
// owner changed. A field missing from the form is unchanged.
func parseEdits(r *request, form url.Values) ([]api.Edit, error) {
	var edits []api.Edit
	for _, f := range editableFields(r) {
		vs, ok := form[f.FormName()]
		if !ok || len(vs) == 0 {
			continue
		}
		// Browsers submit textarea line breaks as CRLF.
		v := strings.ReplaceAll(vs[0], "\r\n", "\n")
		if v == strings.ReplaceAll(f.Value, "\r\n", "\n") {
			continue
		}
		if strings.Contains(v, "\x00") {
			return nil, errf(400, "%s contains NUL", f.Name)
		}
		if !f.Multiline && strings.ContainsAny(v, "\r\n") {
			return nil, errf(400, "%s must be a single line", f.Name)
		}
		switch {
		case f.Name == api.FieldTitle && strings.TrimSpace(v) == "":
			return nil, errf(400, "title cannot be empty")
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
		edits = append(edits, api.Edit{Field: f.Name, Submitted: f.Value, Approved: v})
	}
	return edits, nil
}
