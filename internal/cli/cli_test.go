package cli

import (
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseInterspersed(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	force := fs.Bool("force", false, "")
	why := fs.String("why", "", "")
	pos, err := parse(fs, []string{"owner/repo", "--why", "because", "HEAD:main", "--force"})
	if err != nil || !*force || *why != "because" || !reflect.DeepEqual(pos, []string{"owner/repo", "HEAD:main"}) {
		t.Fatalf("%v %v %v %q", pos, err, *force, *why)
	}
}

func TestAttachToBody(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	os.WriteFile(filepath.Join(dir, "a.png"), []byte("png"), 0o644)
	os.WriteFile(filepath.Join(dir, "b#1.gif"), []byte("gif"), 0o644)
	files, err := loadAttachments([]string{"a.png#Alt [x]", "b#1.gif"})
	if err != nil {
		t.Fatal(err)
	}
	if files[0].alt != "Alt [x]" || files[1].alt != "b#1" {
		t.Fatalf("alts %q %q", files[0].alt, files[1].alt)
	}
	got := attachToBody("inline `![x](a.png)` and ![y](<./a.png> \"t\") and [link](https://e.com/a.png)", "", files)
	want := "inline `![x](a.png)` and ![y](gh-gate-attachment:0 \"t\") and [link](https://e.com/a.png)\n\n![b#1](gh-gate-attachment:1)"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if got := attachToBody("", "", files[:1]); got != `![Alt \[x\]](gh-gate-attachment:0)` {
		t.Fatalf("empty body: %s", got)
	}
}
