// Package diff renders line-based diffs with bounded context.
package diff

import (
	"strings"
)

// Lines renders a unified line diff with " ", "-", "+" prefixes and up to
// context unchanged lines around each change hunk. Empty means no changes.
func Lines(oldText, newText string) string {
	oldLines := splitLines(oldText)
	newLines := splitLines(newText)
	if equal(oldLines, newLines) {
		return ""
	}
	ops := lcsOps(oldLines, newLines)
	var sb strings.Builder
	// Find changed indices.
	changed := make([]bool, len(ops))
	any := false
	for i, op := range ops {
		if op.kind != opEqual {
			changed[i] = true
			any = true
		}
	}
	if !any {
		return ""
	}
	const context = 2
	emitted := make([]bool, len(ops))
	for i := range ops {
		if !changed[i] {
			continue
		}
		lo := i - context
		if lo < 0 {
			lo = 0
		}
		hi := i + context
		if hi >= len(ops) {
			hi = len(ops) - 1
		}
		for j := lo; j <= hi; j++ {
			emitted[j] = true
		}
	}
	for i, op := range ops {
		if !emitted[i] {
			continue
		}
		switch op.kind {
		case opEqual:
			sb.WriteString("  " + op.text + "\n")
		case opDel:
			sb.WriteString("- " + op.text + "\n")
		case opAdd:
			sb.WriteString("+ " + op.text + "\n")
		}
	}
	return strings.TrimSuffix(sb.String(), "\n")
}

// SplitChunks splits text into chunks of at most limit runes on line
// boundaries, without losing content.
func SplitChunks(text string, limit int) []string {
	if len([]rune(text)) <= limit {
		return []string{text}
	}
	var chunks []string
	var cur strings.Builder
	n := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		l := len([]rune(line))
		if n+l > limit && cur.Len() > 0 {
			chunks = append(chunks, strings.TrimSuffix(cur.String(), "\n"))
			cur.Reset()
			n = 0
		}
		cur.WriteString(line)
		n += l
	}
	if cur.Len() > 0 {
		chunks = append(chunks, strings.TrimSuffix(cur.String(), "\n"))
	}
	return chunks
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n"), "\n")
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type opKind int

const (
	opEqual opKind = iota
	opDel
	opAdd
)

type op struct {
	kind opKind
	text string
}

// lcsOps computes the edit script via classic LCS dynamic programming.
// Wishlist sizes (<= 2000 code points) make this cheap.
func lcsOps(a, b []string) []op {
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var ops []op
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			ops = append(ops, op{opEqual, a[i]})
			i++
			j++
		} else if lcs[i+1][j] >= lcs[i][j+1] {
			ops = append(ops, op{opDel, a[i]})
			i++
		} else {
			ops = append(ops, op{opAdd, b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, op{opDel, a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, op{opAdd, b[j]})
	}
	return ops
}
