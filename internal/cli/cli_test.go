package cli

import (
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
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

func TestReadKey(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.WriteFile(a, []byte("key-a\n"), 0o600)
	os.WriteFile(b, []byte("key-b\n"), 0o600)
	t.Setenv("GH_GATE_KEY", "key-env")
	t.Setenv("GH_GATE_KEY_FILE", b)
	for _, c := range []struct{ flag, want string }{{a, "key-a"}, {"", "key-b"}} {
		if got, err := readKey(c.flag); err != nil || got != c.want {
			t.Errorf("readKey(%q) = %q, %v; want %q", c.flag, got, err, c.want)
		}
	}
	t.Setenv("GH_GATE_KEY_FILE", "")
	if got, _ := readKey(""); got != "key-env" {
		t.Errorf("env key: %q", got)
	}
	t.Setenv("GH_GATE_KEY", "")
	if _, err := readKey(""); err == nil {
		t.Error("missing key accepted")
	}
}

func TestGitAuth(t *testing.T) {
	c := &cli{url: "https://gate.example/team=dev", key: "k"}
	args, env := c.gitAuth("https://gate.example/team=dev/r/1/o/r.git")
	sec := "http.https://gate.example/team=dev/r/1/o/r.git"
	want := []string{
		"--config-env=" + sec + ".extraHeader=GH_GATE_GIT_EMPTY",
		"--config-env=" + sec + ".extraHeader=GH_GATE_GIT_AUTH",
		"--config-env=" + sec + ".followRedirects=GH_GATE_GIT_FALSE",
	}
	wantEnv := []string{"GH_GATE_GIT_EMPTY=", "GH_GATE_GIT_AUTH=Authorization: Bearer k", "GH_GATE_GIT_FALSE=false"}
	if !reflect.DeepEqual(args, want) || !reflect.DeepEqual(env, wantEnv) {
		t.Fatalf("got %q %q", args, env)
	}
	// Git accepts the options for a URL containing "=".
	cmd := exec.Command("git", append(args, "config", "--get-urlmatch", "http.extraHeader", "https://gate.example/team=dev/r/1/o/r.git/info/refs")...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "Authorization: Bearer k" {
		t.Fatalf("git config: %v %q", err, out)
	}
}
