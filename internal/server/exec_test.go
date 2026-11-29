package server

import (
	"testing"

	"github.com/langsjo/gh-gate/internal/api"
)

func TestPushState(t *testing.T) {
	cases := []struct {
		stdout string
		want   string
	}{
		{"To x\n=\tabc:refs/heads/main\t[up to date]\nDone\n", api.StateNoop},
		{"To x\n \tabc:refs/heads/main\t1111..2222\nDone\n", api.StateDone},
		{"To x\n+\tabc:refs/heads/main\t1111...2222 (forced update)\nDone\n", api.StateDone},
		{"To x\n*\tabc:refs/heads/main\t[new branch]\nDone\n", api.StateDone},
		{"To x\n-\t:refs/heads/main\t[deleted]\nDone\n", api.StateDone},
		{"To x\n!\tabc:refs/heads/main\t[rejected] (stale info)\nDone\n", api.StateFailed},
		{"To x\n!\tabc:refs/heads/main\t[rejected] (fetch first)\nDone\n", api.StateFailed},
		{"To x\n!\tabc:refs/heads/main\t[remote rejected] (protected branch hook declined)\nDone\n", api.StateFailed},
		{"To x\n!\tabc:refs/heads/main\t[remote failure] (remote failed to report status)\nDone\n", api.StateUnknown},
		{"To x\n!\tabc:refs/heads/main\t[something new]\nDone\n", api.StateUnknown},
		{"To x\n", api.StateUnknown},
	}
	for _, c := range cases {
		if got := pushState(parsePorcelain(c.stdout, "", "refs/heads/main")); got != c.want {
			t.Errorf("%q: got %s, want %s", c.stdout, got, c.want)
		}
	}
}
