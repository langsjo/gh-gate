// Package textdiff computes line diffs of short texts such as titles and
// Markdown bodies.
package textdiff

import (
	"fmt"
	"strings"
)

// Op is the kind of a diff line.
type Op byte

const (
	Equal  Op = ' '
	Delete Op = '-'
	Insert Op = '+'
)

// Line is one line of a diff.
type Line struct {
	Op   Op
	Text string
}

// maxCells bounds the LCS table. Larger inputs are reported as a deletion of
// all of a followed by an insertion of all of b.
const maxCells = 4_000_000

// Lines returns a line diff that turns a into b.
func Lines(a, b string) []Line {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	// Unchanged leading and trailing lines are matched directly, so a small
	// edit of a long text stays within maxCells.
	pre := 0
	for pre < len(al) && pre < len(bl) && al[pre] == bl[pre] {
		pre++
	}
	suf := 0
	for suf < len(al)-pre && suf < len(bl)-pre && al[len(al)-1-suf] == bl[len(bl)-1-suf] {
		suf++
	}
	out := make([]Line, 0, len(al)+len(bl))
	for _, l := range al[:pre] {
		out = append(out, Line{Equal, l})
	}
	out = append(out, middle(al[pre:len(al)-suf], bl[pre:len(bl)-suf])...)
	for _, l := range al[len(al)-suf:] {
		out = append(out, Line{Equal, l})
	}
	return out
}

func middle(al, bl []string) []Line {
	if len(al)*len(bl) > maxCells {
		out := make([]Line, 0, len(al)+len(bl))
		for _, l := range al {
			out = append(out, Line{Delete, l})
		}
		for _, l := range bl {
			out = append(out, Line{Insert, l})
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
	var out []Line
	i, j := 0, 0
	for i < len(al) || j < len(bl) {
		switch {
		case i < len(al) && j < len(bl) && al[i] == bl[j]:
			out = append(out, Line{Equal, al[i]})
			i++
			j++
		case i < len(al) && (j == len(bl) || lcs[i+1][j] >= lcs[i][j+1]):
			out = append(out, Line{Delete, al[i]})
			i++
		default:
			out = append(out, Line{Insert, bl[j]})
			j++
		}
	}
	return out
}

// Unified formats d as unified-diff hunks, each with up to context unchanged
// lines around its changes. It returns "" when d has no changes.
func Unified(d []Line, context int) string {
	var sb strings.Builder
	for start := 0; start < len(d); {
		// Find the next change.
		first := start
		for first < len(d) && d[first].Op == Equal {
			first++
		}
		if first == len(d) {
			break
		}
		// Extend the hunk while the gap between changes is at most 2*context.
		last := first
		for k := first + 1; k < len(d); k++ {
			if d[k].Op != Equal {
				if k-last-1 > 2*context {
					break
				}
				last = k
			}
		}
		lo, hi := max(first-context, start), min(last+context+1, len(d))
		// Line numbers before the hunk.
		aLine, bLine := 1, 1
		for _, l := range d[:lo] {
			if l.Op != Insert {
				aLine++
			}
			if l.Op != Delete {
				bLine++
			}
		}
		var aCount, bCount int
		for _, l := range d[lo:hi] {
			if l.Op != Insert {
				aCount++
			}
			if l.Op != Delete {
				bCount++
			}
		}
		fmt.Fprintf(&sb, "@@ -%s +%s @@\n", hunkRange(aLine, aCount), hunkRange(bLine, bCount))
		for _, l := range d[lo:hi] {
			sb.WriteByte(byte(l.Op))
			sb.WriteString(l.Text)
			sb.WriteByte('\n')
		}
		start = hi
	}
	return sb.String()
}

func hunkRange(line, count int) string {
	if count == 0 {
		// An empty range names the line before it, as in diff -u.
		return fmt.Sprintf("%d,0", line-1)
	}
	if count == 1 {
		return fmt.Sprint(line)
	}
	return fmt.Sprintf("%d,%d", line, count)
}
