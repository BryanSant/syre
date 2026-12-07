package runbook

import (
	"fmt"
	"strings"
)

// diffMaxLines bounds the files UnifiedDiff compares line by line; larger ones are shown
// as removed whole and added whole.
const diffMaxLines = 4000

// diffContext is the unchanged lines shown around a change.
const diffContext = 3

type diffOp struct {
	op   byte // ' ', '-', '+'
	text string
}

// UnifiedDiff is the unified diff of a file from before to after ("" when they are
// equal), with diffContext lines of context.
func UnifiedDiff(path, before, after string) string {
	if before == after {
		return ""
	}
	a, b := splitLines(before), splitLines(after)
	ops := lineOps(a, b)
	var out strings.Builder
	fmt.Fprintf(&out, "--- a/%s\n+++ b/%s\n", path, path)
	writeHunks(&out, ops)
	return strings.TrimRight(out.String(), "\n")
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// lineOps is a shortest edit of a into b by longest common subsequence.
func lineOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	if n > diffMaxLines || m > diffMaxLines {
		out := make([]diffOp, 0, n+m)
		for _, s := range a {
			out = append(out, diffOp{'-', s})
		}
		for _, s := range b {
			out = append(out, diffOp{'+', s})
		}
		return out
	}
	lcs := make([][]int32, n+1)
	for i := range lcs {
		lcs[i] = make([]int32, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	out := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i] == b[j]:
			out = append(out, diffOp{' ', a[i]})
			i++
			j++
		case i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]):
			out = append(out, diffOp{'-', a[i]})
			i++
		default:
			out = append(out, diffOp{'+', b[j]})
			j++
		}
	}
	return out
}

func writeHunks(b *strings.Builder, ops []diffOp) {
	keep := make([]bool, len(ops))
	for i, op := range ops {
		if op.op != ' ' {
			for k := max(0, i-diffContext); k <= min(len(ops)-1, i+diffContext); k++ {
				keep[k] = true
			}
		}
	}
	oldLine, newLine := 1, 1
	for i := 0; i < len(ops); {
		if !keep[i] {
			if ops[i].op != '+' {
				oldLine++
			}
			if ops[i].op != '-' {
				newLine++
			}
			i++
			continue
		}
		startOld, startNew, oldCount, newCount := oldLine, newLine, 0, 0
		j := i
		for ; j < len(ops) && keep[j]; j++ {
			if ops[j].op != '+' {
				oldCount++
				oldLine++
			}
			if ops[j].op != '-' {
				newCount++
				newLine++
			}
		}
		fmt.Fprintf(b, "@@ -%d,%d +%d,%d @@\n", startOld, oldCount, startNew, newCount)
		for k := i; k < j; k++ {
			b.WriteByte(ops[k].op)
			b.WriteString(ops[k].text)
			b.WriteByte('\n')
		}
		i = j
	}
}
