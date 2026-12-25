// Package api defines the JSON types exchanged between the gh-gate CLI and the
// agent API of gh-gate-server.
package api

import "time"

// Request kinds.
const (
	KindPush        = "push"
	KindPRCreate    = "pr-create"
	KindPREdit      = "pr-edit"
	KindPRDraft     = "pr-draft"
	KindPRMerge     = "pr-merge"
	KindIssueCreate = "issue-create"
	KindIssueEdit   = "issue-edit"
	KindComment     = "comment"
	KindGrant       = "grant"
)

// Request states.
const (
	StateReserved  = "reserved"  // push waiting for its upload
	StatePending   = "pending"   // waiting for a decision
	StateExecuting = "executing" // claimed; GitHub calls in progress
	StateDone      = "done"
	StateNoop      = "noop" // approved; the destination already held the result
	StateDenied    = "denied"
	StateFailed    = "failed"  // approved; GitHub or a pre-flight check refused
	StateUnknown   = "unknown" // the outcome was not recorded; the call may have reached GitHub
	StateExpired   = "expired"
	StateCancelled = "cancelled"
)

// Exit codes of `gh-gate wait`.
const (
	ExitDone      = 0
	ExitDenied    = 1
	ExitFailed    = 2
	ExitExpired   = 3
	ExitUnknown   = 4
	ExitUsage     = 64
	ExitTransport = 69
)

// Grant kinds (legacy single-action values for GrantTerms.Kind).
const (
	GrantPush        = "push"
	GrantComment     = "comment"
	GrantEdit        = "edit"
	GrantPRCreate    = "pr-create"
	GrantIssueCreate = "issue-create"
)

// GrantActions lists all request kinds a grant can authorize, in display order.
var GrantActions = []string{
	KindPush,
	KindPRCreate,
	KindPREdit,
	KindPRDraft,
	KindPRMerge,
	KindIssueCreate,
	KindIssueEdit,
	KindComment,
}

// Final reports whether a state is terminal.
func Final(state string) bool {
	switch state {
	case StateDone, StateNoop, StateDenied, StateFailed, StateUnknown, StateExpired, StateCancelled:
		return true
	}
	return false
}

// ExitCode maps a final state to the exit code of `gh-gate wait`.
func ExitCode(state string) int {
	switch state {
	case StateDone, StateNoop:
		return ExitDone
	case StateDenied:
		return ExitDenied
	case StateFailed:
		return ExitFailed
	case StateExpired, StateCancelled:
		return ExitExpired
	default:
		return ExitUnknown
	}
}

// Fields are written by the agent. The gate shows them as untrusted and never
// bases a decision on them, except for optional grant bindings.
type Fields struct {
	Thread  string `json:"thread"`
	Project string `json:"project"`
	Why     string `json:"why"`
	Model   string `json:"model"`
}

// Payload holds the agent-supplied parameters of a request. Which fields apply
// depends on the kind; nil pointers mean "not changed" for edits.
type Payload struct {
	// push, and pr-create that pushes its head branch first
	Ref    string `json:"ref,omitempty"` // full destination ref, refs/heads/... or refs/tags/...; pr-create: refs/heads/<head>
	Force  bool   `json:"force,omitempty"`
	Delete bool   `json:"delete,omitempty"`

	// PRs, issues, comments
	Number int     `json:"number,omitempty"`
	Title  *string `json:"title,omitempty"`
	Body   *string `json:"body,omitempty"`
	Base   *string `json:"base,omitempty"`
	Head   string  `json:"head,omitempty"`
	Draft  *bool   `json:"draft,omitempty"` // pr-create: open as draft; pr-draft: true converts to draft, false marks ready
	State  *string `json:"state,omitempty"` // pr-edit: open or closed

	// pr-merge
	Method        string `json:"method,omitempty"`
	CommitTitle   string `json:"commit_title,omitempty"`
	CommitMessage string `json:"commit_message,omitempty"`

	// grant
	Grant *GrantTerms `json:"grant,omitempty"`
}

// Attachment describes one file sent with a request. Bodies reference it as
// AttachmentPlaceholder(index).
type Attachment struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	Alt         string `json:"alt,omitempty"`
	Size        int64  `json:"size,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
}

// AttachmentScheme prefixes body references to attachments until they are
// uploaded and replaced by the asset URL.
const AttachmentScheme = "gh-gate-attachment:"

// CreateRequest is the body of POST /api/requests. With attachments it is
// sent as the "request" part of a multipart form whose file parts are named
// "file0", "file1", ... in the order of Attachments.
type CreateRequest struct {
	Kind        string       `json:"kind"`
	Repo        string       `json:"repo"`
	Fields      Fields       `json:"fields"`
	Revises     int64        `json:"revises,omitempty"`
	Payload     Payload      `json:"payload"`
	Attachments []Attachment `json:"attachments,omitempty"`
	// Bases lists commits the pushed commit builds on, newest first (at most
	// MaxBases). The gate advertises the newest one that GitHub already has,
	// so the upload only carries what is missing there. They are not part of
	// the reviewed request.
	Bases []string `json:"bases,omitempty"`
}

// MaxBases bounds CreateRequest.Bases.
const MaxBases = 100

// GrantTerms describe a standing approval scoped to one repository.
type GrantTerms struct {
	// Kind is the legacy single-action grant type ("push", "comment", "edit",
	// "pr-create", "issue-create"). Actions lists one or more request kinds
	// from GrantActions and takes precedence when non-empty.
	Kind           string   `json:"kind,omitempty"`
	Actions        []string `json:"actions,omitempty"`
	Repo           string   `json:"repo"`
	RepoID         int64    `json:"repo_id,omitempty"`
	Ref            string   `json:"ref,omitempty"`    // push: optional branch ref (refs/heads/...); empty means any branch
	Number         int      `json:"number,omitempty"` // numbered actions: optional PR/issue number; 0 means any
	AllowForce     bool     `json:"allow_force,omitempty"`
	AllowDelete    bool     `json:"allow_delete,omitempty"`
	AllowWorkflows bool     `json:"allow_workflows,omitempty"`
	AllowTags      bool     `json:"allow_tags,omitempty"`
	AllowBaseState bool     `json:"allow_base_state,omitempty"` // pr-edit: base branch and open/closed state
	// Optional bindings to agent-written fields; empty means unbound.
	Thread  string `json:"thread,omitempty"`
	Project string `json:"project,omitempty"`
	Model   string `json:"model,omitempty"`
	// Seconds the grant stays valid after it is created.
	DurationSeconds int64 `json:"duration_seconds"`
}

// EffectiveActions returns the normalized request kinds authorized by g in
// canonical order.
func (g *GrantTerms) EffectiveActions() []string {
	if g == nil {
		return nil
	}
	if len(g.Actions) > 0 {
		have := make(map[string]bool, len(g.Actions))
		for _, a := range g.Actions {
			have[a] = true
		}
		var out []string
		for _, a := range GrantActions {
			if have[a] {
				out = append(out, a)
			}
		}
		return out
	}
	switch g.Kind {
	case GrantPush:
		return []string{KindPush}
	case GrantComment:
		return []string{KindComment}
	case GrantEdit:
		return []string{KindPREdit, KindIssueEdit}
	case GrantPRCreate:
		return []string{KindPRCreate}
	case GrantIssueCreate:
		return []string{KindIssueCreate}
	}
	return nil
}

// HasAction reports whether g authorizes the given request kind.
func (g *GrantTerms) HasAction(kind string) bool {
	for _, a := range g.EffectiveActions() {
		if a == kind {
			return true
		}
	}
	return false
}

// HasPush reports whether g authorizes git pushes.
func (g *GrantTerms) HasPush() bool { return g.HasAction(KindPush) }

// HasNumbered reports whether g authorizes any action targeting a PR or issue number.
func (g *GrantTerms) HasNumbered() bool {
	for _, a := range g.EffectiveActions() {
		switch a {
		case KindPREdit, KindPRDraft, KindPRMerge, KindIssueEdit, KindComment:
			return true
		}
	}
	return false
}

// Request is the agent-facing view of a request.
type Request struct {
	ID         int64     `json:"id"`
	Kind       string    `json:"kind"`
	State      string    `json:"state"`
	Repo       string    `json:"repo"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	PushURL    string    `json:"push_url,omitempty"` // path relative to the gate URL, for reserved pushes
	ApprovedBy string    `json:"approved_by,omitempty"`
	Reason     string    `json:"reason,omitempty"` // owner's deny reason
	Error      string    `json:"error,omitempty"`
	URL        string    `json:"url,omitempty"`
	SHA        string    `json:"sha,omitempty"`
	Note       string    `json:"note,omitempty"`
	// Grant requests: the grant as created, and which terms the owner changed.
	GrantID int64       `json:"grant_id,omitempty"`
	Grant   *GrantTerms `json:"grant,omitempty"`
	Changed []string    `json:"changed,omitempty"`
	// The owner's edits. On an approved request they are what the gate sends
	// to GitHub instead of the submitted text; on a denied request they are
	// changes the owner asks for in a revision.
	Edits []Edit `json:"edits,omitempty"`
	// Patch holds the file changes the owner requested when denying a push,
	// as a diff against the pushed commit that git apply accepts.
	Patch string `json:"patch,omitempty"`
}

// Fields of a request the owner can edit before approving.
const (
	FieldTitle         = "title"
	FieldBody          = "body"
	FieldCommitTitle   = "commit_title"
	FieldCommitMessage = "commit_message"
	FieldDraft         = "draft"   // "true" or "false"
	FieldMessage       = "message" // message of a pushed commit
	FieldFile          = "file"    // content of a file at the pushed commit
)

// Edit is the owner's change to one text field.
type Edit struct {
	Field  string `json:"field"`
	Commit string `json:"commit,omitempty"` // FieldMessage: the commit
	Path   string `json:"path,omitempty"`   // FieldFile: the file
	// The texts before and after the edit. The agent API leaves them empty
	// for FieldFile; Request.Patch carries those changes.
	Submitted string `json:"submitted"`
	Edited    string `json:"edited"`
}

// Error is the JSON body of failed agent API calls.
type Error struct {
	Error string `json:"error"`
}
