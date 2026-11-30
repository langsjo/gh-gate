package server

import (
	"html"
	"html/template"
	"path"
	"strconv"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"

	"github.com/langsjo/gh-gate/internal/textdiff"
)

type diffLine struct {
	Class string        // "add", "del", "hunk", "meta", "commit", with optional " hl"
	Text  string        // plain text (auto-escaped by html/template)
	HTML  template.HTML // pre-escaped syntax-highlighted HTML
}

const (
	maxPreview       = 2 << 20
	maxHighlightHunk = 256 << 10
	maxHighlightLine = 4096
)

// patchLines splits git output into lines classified for display, applying
// server-side syntax highlighting to recognized source files inside hunks.
func patchLines(s string) []diffLine {
	truncated := false
	if len(s) > maxPreview {
		s, truncated = s[:maxPreview], true
	}
	raw := strings.Split(strings.TrimRight(s, "\n"), "\n")
	var out []diffLine
	var lexer chroma.Lexer
	inHunk := false
	// Remaining old and new line counts of the current hunk, from its
	// header. Counting keeps a deleted "-- x" or added "++ x" line, which
	// reads like a file header, inside the hunk. counted is false when the
	// header has no counts, such as a combined diff's "@@@".
	var oldLeft, newLeft int
	counted := false
	var hunk []string

	flush := func() {
		if len(hunk) == 0 {
			return
		}
		out = append(out, renderHunk(lexer, hunk)...)
		hunk = hunk[:0]
	}

	for _, l := range raw {
		if inHunk && counted && (oldLeft > 0 || newLeft > 0) {
			switch {
			case l == "" || l[0] == ' ':
				oldLeft, newLeft = oldLeft-1, newLeft-1
				hunk = append(hunk, l)
				continue
			case l[0] == '-' && oldLeft > 0:
				oldLeft--
				hunk = append(hunk, l)
				continue
			case l[0] == '+' && newLeft > 0:
				newLeft--
				hunk = append(hunk, l)
				continue
			}
		}
		if inHunk && !counted && isHunkLine(l) {
			hunk = append(hunk, l)
			continue
		}
		if inHunk && strings.HasPrefix(l, `\ `) {
			flush()
			out = append(out, diffLine{Class: "meta", Text: l})
			continue
		}
		flush()
		inHunk = false

		switch {
		case strings.HasPrefix(l, "commit "):
			lexer = nil
			out = append(out, diffLine{Class: "commit", Text: l})
		case strings.HasPrefix(l, "diff --git "):
			lexer = matchLexer(diffGitPath(l))
			out = append(out, diffLine{Class: "meta", Text: l})
		case strings.HasPrefix(l, "--- "):
			if p := headerPath(l[4:], "a/"); p != "" {
				if lx := matchLexer(p); lx != nil {
					lexer = lx
				}
			}
			out = append(out, diffLine{Class: "meta", Text: l})
		case strings.HasPrefix(l, "+++ "):
			if p := headerPath(l[4:], "b/"); p != "" {
				if lx := matchLexer(p); lx != nil {
					lexer = lx
				}
			}
			out = append(out, diffLine{Class: "meta", Text: l})
		case strings.HasPrefix(l, "@@"):
			inHunk = true
			oldLeft, newLeft, counted = hunkCounts(l)
			out = append(out, diffLine{Class: "hunk", Text: l})
		default:
			out = append(out, diffLine{Text: l})
		}
	}
	flush()
	if truncated {
		out = append(out, diffLine{Class: "meta", Text: "[output truncated]"})
	}
	return out
}

// diffCommit is one commit of git show output, or the whole of git diff
// output: header lines (commit metadata, message, stat) and the changed files.
type diffCommit struct {
	SHA    string // empty for git diff output
	Header []diffLine
	// For commits: the message, split into its first line and the rest,
	// and the --stat lines when the output has no patch.
	Title, Body string
	Stat        []string
	Add, Del    int // over all files
	Files       []diffFile
	// Edit is the commit's message as an editable field, on pending pushes.
	Edit *editField
}

// diffFile is the part of a patch for one file.
type diffFile struct {
	Path      string
	OldPath   string // set for renames and copies
	Status    string // "added", "deleted", "renamed", "copied", "mode changed" or empty
	Binary    bool
	Add, Del  int
	Lines     []diffLine
	Collapsed string // why the file starts collapsed; empty when it starts open
	Closed    bool   // starts collapsed without a note
	// Edit is the file's content as an editable field, on pending pushes.
	Edit *editField
}

// maxOpenFileLines is the number of changed lines above which a file starts
// collapsed.
const maxOpenFileLines = 400

// lockfiles are generated dependency lockfiles, which start collapsed.
var lockfiles = map[string]bool{
	"go.sum": true, "flake.lock": true, "package-lock.json": true, "yarn.lock": true,
	"pnpm-lock.yaml": true, "Cargo.lock": true, "poetry.lock": true, "uv.lock": true,
	"Gemfile.lock": true, "composer.lock": true, "bun.lock": true,
}

// patchFiles groups patchLines output by commit and file. Classification
// comes from patchLines, so header-like lines inside hunks never start a
// file. The "diff --git", "---" and "+++" lines are dropped because the file
// summary shows the path; other extended header lines, such as mode changes,
// are kept.
func patchFiles(s string) []diffCommit {
	var out []diffCommit
	var cur *diffCommit
	var f *diffFile
	inHeader := false
	for _, l := range patchLines(s) {
		if l.Class == "commit" || cur == nil {
			out = append(out, diffCommit{})
			cur, f = &out[len(out)-1], nil
			if l.Class == "commit" {
				if fs := strings.Fields(l.Text); len(fs) >= 2 {
					cur.SHA = fs[1]
				}
			}
		}
		if l.Class == "meta" && strings.HasPrefix(l.Text, "diff --git ") {
			cur.Files = append(cur.Files, diffFile{Path: diffGitPath(l.Text)})
			f, inHeader = &cur.Files[len(cur.Files)-1], true
			continue
		}
		if f == nil {
			cur.Header = append(cur.Header, l)
			continue
		}
		if l.Class == "hunk" {
			inHeader = false
		}
		if inHeader {
			if fileHeaderLine(f, l.Text) {
				continue
			}
		} else if strings.HasPrefix(l.Class, "add") {
			f.Add++
		} else if strings.HasPrefix(l.Class, "del") {
			f.Del++
		}
		f.Lines = append(f.Lines, l)
	}
	for i := range out {
		c := &out[i]
		if c.SHA != "" {
			c.Title, c.Body, c.Stat = commitHeader(c.Header)
		}
		for j := range out[i].Files {
			f := &out[i].Files[j]
			c.Add, c.Del = c.Add+f.Add, c.Del+f.Del
			switch {
			case strings.HasPrefix(f.Path, ".github/workflows/"):
			case lockfiles[path.Base(f.Path)]:
				f.Collapsed = "lockfile"
			case f.Add+f.Del > maxOpenFileLines:
				f.Collapsed = "large diff"
			}
		}
	}
	return out
}

// commitHeader splits the header of a commit in showCommits output: the
// "commit" line, the message indented by four spaces, and --stat lines.
func commitHeader(h []diffLine) (title, body string, stat []string) {
	var msg []string
	i := 1
	for ; i < len(h); i++ {
		l := h[i].Text
		if l != "" && !strings.HasPrefix(l, "    ") {
			break
		}
		msg = append(msg, strings.TrimPrefix(l, "    "))
	}
	for ; i < len(h); i++ {
		if h[i].Text != "" {
			stat = append(stat, h[i].Text)
		}
	}
	m := strings.Trim(strings.Join(msg, "\n"), "\n")
	title, body, _ = strings.Cut(m, "\n")
	if title == "" {
		title = "(no message)"
	}
	return title, strings.Trim(body, "\n"), stat
}

// fileHeaderLine records what an extended header line says about f and
// reports whether the line is dropped from display.
func fileHeaderLine(f *diffFile, l string) bool {
	switch {
	case strings.HasPrefix(l, "--- "):
		if p := headerPath(l[4:], "a/"); p != "" && f.Status == "deleted" {
			f.Path = p
		}
		return true
	case strings.HasPrefix(l, "+++ "):
		if p := headerPath(l[4:], "b/"); p != "" {
			f.Path = p
		}
		return true
	case strings.HasPrefix(l, "new file mode "):
		f.Status = "added"
	case strings.HasPrefix(l, "deleted file mode "):
		f.Status = "deleted"
	case strings.HasPrefix(l, "rename from "), strings.HasPrefix(l, "copy from "):
		from, p, _ := strings.Cut(l, " from ")
		f.OldPath = unquoteGitPath(p, "")
		f.Status = map[string]string{"rename": "renamed", "copy": "copied"}[from]
	case strings.HasPrefix(l, "rename to "), strings.HasPrefix(l, "copy to "):
		_, p, _ := strings.Cut(l, " to ")
		f.Path = unquoteGitPath(p, "")
	case strings.HasPrefix(l, "old mode "):
		if f.Status == "" {
			f.Status = "mode changed"
		}
	case strings.HasPrefix(l, "Binary files "), l == "GIT binary patch":
		f.Binary = true
	}
	return false
}

// hunkCounts parses the line counts of a "@@ -a[,b] +c[,d] @@" header.
func hunkCounts(header string) (oldN, newN int, ok bool) {
	f := strings.Fields(header)
	if len(f) < 4 || f[0] != "@@" || f[3] != "@@" || !strings.HasPrefix(f[1], "-") || !strings.HasPrefix(f[2], "+") {
		return 0, 0, false
	}
	count := func(r string) (int, bool) {
		_, n, found := strings.Cut(r[1:], ",")
		if !found {
			return 1, true
		}
		v, err := strconv.Atoi(n)
		return v, err == nil && v >= 0
	}
	oldN, ok1 := count(f[1])
	newN, ok2 := count(f[2])
	return oldN, newN, ok1 && ok2
}

func isHunkLine(l string) bool {
	if l == "" {
		return true
	}
	switch l[0] {
	case ' ', '+', '-':
		if strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ ") {
			return false
		}
		return true
	}
	return false
}

func diffGitPath(l string) string {
	// Format: diff --git a/<old> b/<new> (paths may be C-quoted).
	rest := strings.TrimPrefix(l, "diff --git ")
	// Without a rename or copy both sides name the same path, so the header
	// splits at its midpoint even when the path contains " b/".
	if n := len(rest) - 1; n%2 == 0 {
		from, to := rest[:n/2], rest[n/2+1:]
		if rest[n/2] == ' ' {
			switch {
			case strings.HasPrefix(from, "a/") && strings.HasPrefix(to, "b/") && from[2:] == to[2:]:
				return to[2:]
			case strings.HasPrefix(from, `"a/`) && strings.HasPrefix(to, `"b/`) && from[3:] == to[3:]:
				return unquoteGitPath(to, "b/")
			}
		}
	}
	if strings.HasSuffix(rest, `"`) {
		if idx := strings.LastIndex(rest, ` "b/`); idx >= 0 {
			return unquoteGitPath(rest[idx+1:], "b/")
		}
	}
	if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
		return rest[idx+3:]
	}
	return ""
}

func headerPath(raw, prefix string) string {
	// Strip optional tab-separated timestamp.
	if i := strings.IndexByte(raw, '\t'); i >= 0 {
		raw = raw[:i]
	}
	if raw == "/dev/null" {
		return ""
	}
	return unquoteGitPath(raw, prefix)
}

func unquoteGitPath(p, prefix string) string {
	if len(p) >= 2 && p[0] == '"' && p[len(p)-1] == '"' {
		if u, err := strconv.Unquote(p); err == nil {
			p = u
		}
	}
	return strings.TrimPrefix(p, prefix)
}

func matchLexer(filename string) chroma.Lexer {
	if filename == "" {
		return nil
	}
	base := path.Base(filename)
	lx := lexers.Match(base)
	if lx == nil {
		lx = lexers.Match(filename)
	}
	if lx == nil {
		return nil
	}
	name := strings.ToLower(lx.Config().Name)
	if name == "plaintext" || name == "fallback" {
		return nil
	}
	return chroma.Coalesce(lx)
}

func renderHunk(lexer chroma.Lexer, lines []string) []diffLine {
	if lexer == nil || !canHighlight(lines) {
		out := make([]diffLine, len(lines))
		for i, l := range lines {
			c := ""
			if strings.HasPrefix(l, "+") {
				c = "add"
			} else if strings.HasPrefix(l, "-") {
				c = "del"
			}
			out[i] = diffLine{Class: c, Text: l}
		}
		return out
	}

	var oldCode, newCode []string
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "+"):
			newCode = append(newCode, l[1:])
		case strings.HasPrefix(l, "-"):
			oldCode = append(oldCode, l[1:])
		case strings.HasPrefix(l, " "):
			oldCode = append(oldCode, l[1:])
			newCode = append(newCode, l[1:])
		default:
			oldCode = append(oldCode, "")
			newCode = append(newCode, "")
		}
	}

	oldHL := highlightCodeLines(lexer, oldCode)
	newHL := highlightCodeLines(lexer, newCode)

	out := make([]diffLine, len(lines))
	oi, ni := 0, 0
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "+"):
			out[i] = diffLine{Class: "add hl", HTML: template.HTML(`<span class="diff-sign">+</span>` + newHL[ni])}
			ni++
		case strings.HasPrefix(l, "-"):
			out[i] = diffLine{Class: "del hl", HTML: template.HTML(`<span class="diff-sign">-</span>` + oldHL[oi])}
			oi++
		case strings.HasPrefix(l, " "):
			out[i] = diffLine{Class: "hl", HTML: template.HTML(`<span class="diff-sign"> </span>` + newHL[ni])}
			oi++
			ni++
		default:
			out[i] = diffLine{Class: "hl", HTML: template.HTML(`<span class="diff-sign"> </span>`)}
			oi++
			ni++
		}
	}
	return out
}

func canHighlight(lines []string) bool {
	total := 0
	for _, l := range lines {
		if len(l) > maxHighlightLine {
			return false
		}
		total += len(l) + 1
		if total > maxHighlightHunk {
			return false
		}
	}
	return true
}

func highlightCodeLines(lexer chroma.Lexer, lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	it, err := lexer.Tokenise(nil, strings.Join(lines, "\n"))
	if err != nil {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = html.EscapeString(l)
		}
		return out
	}

	builders := make([]strings.Builder, len(lines))
	idx := 0
	for tok := it(); tok != chroma.EOF; tok = it() {
		if idx >= len(builders) {
			break
		}
		cls := tokenClass(tok.Type)
		parts := strings.Split(tok.Value, "\n")
		for i, part := range parts {
			if i > 0 {
				idx++
				if idx >= len(builders) {
					break
				}
			}
			if part == "" {
				continue
			}
			esc := html.EscapeString(part)
			if cls != "" {
				builders[idx].WriteString(`<span class="`)
				builders[idx].WriteString(cls)
				builders[idx].WriteString(`">`)
				builders[idx].WriteString(esc)
				builders[idx].WriteString(`</span>`)
			} else {
				builders[idx].WriteString(esc)
			}
		}
	}

	out := make([]string, len(lines))
	for i := range builders {
		out[i] = builders[i].String()
	}
	return out
}

func tokenClass(t chroma.TokenType) string {
	switch t {
	case chroma.KeywordType:
		return "tok-type"
	case chroma.NameFunction, chroma.NameFunctionMagic, chroma.NameClass, chroma.NameDecorator:
		return "tok-fn"
	case chroma.NameTag:
		return "tok-tag"
	case chroma.NameAttribute, chroma.NameBuiltin, chroma.NameBuiltinPseudo, chroma.NameConstant, chroma.NameNamespace:
		return "tok-attr"
	case chroma.NameVariable, chroma.NameVariableClass, chroma.NameVariableGlobal, chroma.NameVariableInstance, chroma.NameVariableMagic:
		return "tok-var"
	case chroma.OperatorWord:
		return "tok-kw"
	}
	switch t.SubCategory() {
	case chroma.LiteralString:
		return "tok-str"
	case chroma.LiteralNumber:
		return "tok-num"
	}
	switch t.Category() {
	case chroma.Comment:
		return "tok-com"
	case chroma.Keyword:
		return "tok-kw"
	case chroma.Operator:
		return "tok-op"
	}
	return ""
}

// diffText returns a line diff of a and b.
func diffText(a, b string) []diffLine {
	d := textdiff.Lines(a, b)
	out := make([]diffLine, len(d))
	for i, l := range d {
		out[i].Text = string(rune(l.Op)) + l.Text
		switch l.Op {
		case textdiff.Delete:
			out[i].Class = "del"
		case textdiff.Insert:
			out[i].Class = "add"
		}
	}
	return out
}
