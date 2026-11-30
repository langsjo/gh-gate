package server

import (
	"strings"
	"testing"
)

func TestPatchLinesSyntaxHighlighting(t *testing.T) {
	patch := strings.Join([]string{
		"diff --git a/server.go b/server.go",
		"index 1111111..2222222 100644",
		"--- a/server.go",
		"+++ b/server.go",
		"@@ -1,5 +1,6 @@",
		" package main",
		" /* multi-line",
		"-   old comment */",
		"+   new comment */",
		"-func old() { return }",
		"+func greet() string { return \"<script>alert(1)</script>\" }",
		"+const count = 42",
		"diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml",
		"--- /dev/null",
		"+++ b/.github/workflows/ci.yml",
		"@@ -0,0 +1,2 @@",
		"+name: CI",
		"+runs-on: ubuntu-latest",
		"diff --git a/a.txt b/a.txt",
		"--- /dev/null",
		"+++ b/a.txt",
		"@@ -0,0 +1 @@",
		"+plain text",
	}, "\n")

	lines := patchLines(patch)

	var sawKeyword, sawString, sawNumber, sawYAMLTag, sawMultiLineComment, sawEscapedScript, sawPlain bool
	for _, l := range lines {
		s := string(l.HTML)
		if strings.Contains(s, `<script>`) {
			t.Fatalf("unescaped script tag in highlighted line: %s", s)
		}
		if l.Class == "add hl" && strings.Contains(s, `<span class="tok-kw">func</span>`) {
			sawKeyword = true
		}
		if l.Class == "add hl" && strings.Contains(s, `<span class="tok-str">&#34;&lt;script&gt;alert(1)&lt;/script&gt;&#34;</span>`) {
			sawString = true
			sawEscapedScript = true
		}
		if l.Class == "add hl" && strings.Contains(s, `<span class="tok-num">42</span>`) {
			sawNumber = true
		}
		if l.Class == "add hl" && strings.Contains(s, `<span class="tok-tag">name</span>`) {
			sawYAMLTag = true
		}
		if l.Class == "add hl" && strings.Contains(s, `<span class="tok-com">`) && strings.Contains(s, `new comment */`) {
			sawMultiLineComment = true
		}
		if l.Class == "add" && l.HTML == "" && l.Text == "+plain text" {
			sawPlain = true
		}
	}
	if !sawKeyword {
		t.Error("expected highlighted Go keyword in added line")
	}
	if !sawString || !sawEscapedScript {
		t.Error("expected HTML-escaped highlighted Go string literal")
	}
	if !sawNumber {
		t.Error("expected highlighted numeric literal")
	}
	if !sawYAMLTag {
		t.Error("expected highlighted YAML key")
	}
	if !sawMultiLineComment {
		t.Error("expected multi-line comment state preserved across hunk lines")
	}
	if !sawPlain {
		t.Error("expected plain .txt file to remain unhighlighted")
	}
}

func TestPatchLinesDeletedAndQuotedPaths(t *testing.T) {
	patch := strings.Join([]string{
		`diff --git "a/dir/my file.go" "b/dir/my file.go"`,
		`--- "a/dir/my file.go"`,
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-package gone",
	}, "\n")

	lines := patchLines(patch)
	found := false
	for _, l := range lines {
		if l.Class == "del hl" && strings.Contains(string(l.HTML), `<span class="tok-kw">package</span>`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected syntax highlighting for deleted quoted Go file, got %+v", lines)
	}
}

func TestPatchLinesSkipsOversizedLine(t *testing.T) {
	longLine := "+" + strings.Repeat("a", maxHighlightLine+10)
	patch := "diff --git a/big.js b/big.js\n--- /dev/null\n+++ b/big.js\n@@ -0,0 +1 @@\n" + longLine
	lines := patchLines(patch)
	last := lines[len(lines)-1]
	if last.Class != "add" || last.HTML != "" || last.Text != longLine {
		t.Fatalf("expected fallback to plain line for oversized line, got class=%q htmlLen=%d", last.Class, len(last.HTML))
	}
}

func TestPatchLinesHeaderLikeHunkLines(t *testing.T) {
	patch := strings.Join([]string{
		"diff --git a/q.zzz b/q.zzz",
		"--- a/q.zzz",
		"+++ b/q.zzz",
		"@@ -1,2 +1,2 @@",
		"--- drop table users",
		"+++ added",
		" select 1;",
		"diff --git a/r.txt b/r.txt",
	}, "\n")
	lines := patchLines(patch)
	classes := map[string]string{}
	for _, l := range lines {
		classes[l.Text] = strings.Fields(l.Class + " x")[0]
	}
	if classes["--- drop table users"] != "del" || classes["+++ added"] != "add" || classes["diff --git a/r.txt b/r.txt"] != "meta" {
		t.Fatalf("classes %v", classes)
	}
}

func TestPatchFiles(t *testing.T) {
	patch := strings.Join([]string{
		"commit aaaa",
		"Author:    A <a@example.com>",
		"",
		"    first",
		"    diff --git a/fake b/fake",
		"",
		" main.go | 2 +-",
		"diff --git a/main.go b/main.go",
		"index 1111111..2222222 100644",
		"--- a/main.go",
		"+++ b/main.go",
		"@@ -1,2 +1,2 @@",
		"--- not a header",
		"+diff --git a/x b/x",
		" package main",
		"diff --git a/old.txt b/new.txt",
		"similarity index 90%",
		"rename from old.txt",
		"rename to new.txt",
		"commit bbbb",
		"",
		"    second",
		"",
		"diff --git a/gone.txt b/gone.txt",
		"deleted file mode 100644",
		"--- a/gone.txt",
		"+++ /dev/null",
		"@@ -1 +0,0 @@",
		"-bye",
		"diff --git a/img.png b/img.png",
		"new file mode 100644",
		"Binary files /dev/null and b/img.png differ",
		"diff --git a/go.sum b/go.sum",
		"--- a/go.sum",
		"+++ b/go.sum",
		"@@ -1 +1 @@",
		"-x",
		"+y",
		`diff --git "a/sp ace\tq" "b/sp ace\tq"`,
		"old mode 100644",
		"new mode 100755",
	}, "\n")
	got := patchFiles(patch)
	if len(got) != 2 {
		t.Fatalf("%d commits", len(got))
	}
	type want struct {
		path, old, status string
		binary            bool
		add, del          int
		collapsed         string
	}
	check := func(c diffCommit, ws []want) {
		t.Helper()
		if len(c.Files) != len(ws) {
			t.Fatalf("files %+v", c.Files)
		}
		for i, w := range ws {
			f := c.Files[i]
			if f.Path != w.path || f.OldPath != w.old || f.Status != w.status || f.Binary != w.binary || f.Add != w.add || f.Del != w.del || f.Collapsed != w.collapsed {
				t.Errorf("file %d: %+v, want %+v", i, f, w)
			}
		}
	}
	// The commit message line resembling a file header stays in the header.
	if h := got[0].Header; len(h) != 7 || h[4].Text != "    diff --git a/fake b/fake" {
		t.Errorf("header %+v", h)
	}
	check(got[0], []want{
		{path: "main.go", add: 1, del: 1},
		{path: "new.txt", old: "old.txt", status: "renamed"},
	})
	check(got[1], []want{
		{path: "gone.txt", status: "deleted", del: 1},
		{path: "img.png", status: "added", binary: true},
		{path: "go.sum", add: 1, del: 1, collapsed: "lockfile"},
		{path: "sp ace\tq", status: "mode changed"},
	})
	for _, l := range got[0].Files[0].Lines {
		if strings.HasPrefix(l.Text, "+++ b/") || strings.HasPrefix(l.Text, "diff --git a/main.go") {
			t.Errorf("file header line kept: %q", l.Text)
		}
	}
}

func TestCommitHeader(t *testing.T) {
	h := []diffLine{{Text: "commit aaaa"}, {Text: "    Title"}, {Text: ""}, {Text: "    Body one"}, {Text: "    "}, {Text: "    Body two"}, {Text: ""}, {Text: " a.txt | 2 +-"}, {Text: " 1 file changed"}}
	title, body, stat := commitHeader(h)
	if title != "Title" || body != "Body one\n\nBody two" || len(stat) != 2 || stat[0] != " a.txt | 2 +-" {
		t.Fatalf("%q %q %q", title, body, stat)
	}
	if title, _, _ := commitHeader([]diffLine{{Text: "commit aaaa"}, {Text: ""}}); title != "(no message)" {
		t.Fatalf("empty message title %q", title)
	}
}
