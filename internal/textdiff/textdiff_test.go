package textdiff

import "testing"

func TestUnified(t *testing.T) {
	a := "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten"
	b := "one\nTWO\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\neleven"
	got := Unified(Lines(a, b), 1)
	want := "@@ -1,3 +1,3 @@\n one\n-two\n+TWO\n three\n@@ -10 +10,2 @@\n ten\n+eleven\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := Unified(Lines(a, a), 3); got != "" {
		t.Fatalf("no changes: %q", got)
	}
	// Changes closer than 2*context share a hunk.
	got = Unified(Lines("a\nb\nc\nd", "A\nb\nc\nD"), 1)
	if want := "@@ -1,4 +1,4 @@\n-a\n+A\n b\n c\n-d\n+D\n"; got != want {
		t.Fatalf("merged hunk:\n%s", got)
	}
	// An empty side names the line before it.
	if got := Unified(Lines("a", "a\nb"), 0); got != "@@ -1,0 +2 @@\n+b\n" {
		t.Fatalf("insertion: %q", got)
	}
}
