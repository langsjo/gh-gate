package server

import "strings"

type diffLine struct {
	Class string // "add", "del", "hunk", "meta" or ""
	Text  string
}

const maxPreview = 2 << 20

// patchLines splits git output into lines classified for display.
func patchLines(s string) []diffLine {
	truncated := false
	if len(s) > maxPreview {
		s, truncated = s[:maxPreview], true
	}
	var out []diffLine
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		c := ""
		switch {
		case strings.HasPrefix(l, "+++ "), strings.HasPrefix(l, "--- "), strings.HasPrefix(l, "diff --git "):
			c = "meta"
		case strings.HasPrefix(l, "commit "):
			c = "commit"
		case strings.HasPrefix(l, "+"):
			c = "add"
		case strings.HasPrefix(l, "-"):
			c = "del"
		case strings.HasPrefix(l, "@@"):
			c = "hunk"
		}
		out = append(out, diffLine{c, l})
	}
	if truncated {
		out = append(out, diffLine{"meta", "[output truncated]"})
	}
	return out
}

// diffText returns a line diff of a and b.
func diffText(a, b string) []diffLine {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	if len(al)*len(bl) > 4_000_000 {
		var out []diffLine
		for _, l := range al {
			out = append(out, diffLine{"del", "-" + l})
		}
		for _, l := range bl {
			out = append(out, diffLine{"add", "+" + l})
		}
		return out
	}
	// lcs[i][j] is the LCS length of al[i:] and bl[j:].
	lcs := make([][]int, len(al)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(bl)+1)
	}
	for i := len(al) - 1; i >= 0; i-- {
		for j := len(bl) - 1; j >= 0; j-- {
			if al[i] == bl[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var out []diffLine
	i, j := 0, 0
	for i < len(al) || j < len(bl) {
		switch {
		case i < len(al) && j < len(bl) && al[i] == bl[j]:
			out = append(out, diffLine{"", " " + al[i]})
			i++
			j++
		case j < len(bl) && (i == len(al) || lcs[i][j+1] >= lcs[i+1][j]):
			out = append(out, diffLine{"add", "+" + bl[j]})
			j++
		default:
			out = append(out, diffLine{"del", "-" + al[i]})
			i++
		}
	}
	return out
}
