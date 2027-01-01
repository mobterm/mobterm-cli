package cli

import (
	"fmt"
	"sort"
	"strings"
)

// ACP supplies two complete file versions, not a patch. Bound line metadata
// separately from input bytes (a newline-only file can have millions of rows).
// No local file lookup or external diff command is involved.
func acpPatch(path string, old *string, next string, budget *int) workspaceBlock {
	action, previous := "add", ""
	if old != nil {
		action, previous = "update", *old
	}
	if *budget == 0 || len(previous)+len(next) > 8<<20 || strings.Count(previous, "\n")+strings.Count(next, "\n") > 200_000 {
		b := providerPatch(path, action, "", "", budget)
		b.Partial = true
		return b
	}
	before, after := patchLines(cleanTerminalText(previous)), patchLines(cleanTerminalText(next))
	return providerPatch(path, action, "", unifiedPatch(before, after), budget)
}

func patchLines(text string) []string {
	rows := strings.SplitAfter(text, "\n")
	if rows[len(rows)-1] == "" {
		rows = rows[:len(rows)-1]
	}
	return rows
}

type patchMatch struct{ a, b int }

// Use the longest increasing subsequence of lines with equal frequency in
// both files as anchors. Match repeated lines by occurrence number. This
// keeps the comparison linearithmic even for large, unrelated inputs.
func patchAnchors(a, b []string) []patchMatch {
	remaining := make(map[string]int, len(a))
	for _, line := range a {
		remaining[line]++
	}
	positions := make(map[string][]int, len(b))
	for i, line := range b {
		if _, ok := remaining[line]; ok {
			remaining[line]--
			positions[line] = append(positions[line], i)
		}
	}
	var chain []patchMatch
	back := make([]patchMatch, len(a))
	for i, row := range a {
		matches := positions[row]
		if remaining[row] != 0 || len(matches) == 0 {
			continue
		}
		j := matches[0]
		positions[row] = matches[1:]
		k := sort.Search(len(chain), func(n int) bool { return chain[n].b >= j })
		if k > 0 {
			back[i] = chain[k-1]
		}
		if k == len(chain) {
			chain = append(chain, patchMatch{})
		}
		chain[k] = patchMatch{i, j}
	}
	for i := len(chain) - 1; i > 0; i-- {
		chain[i-1] = back[chain[i].a]
	}
	return chain
}

// Emit unified hunks around changed lines. Prefix/suffix matches in each
// gap keep repeated lines (blank lines, braces) out of the changed counts.
func unifiedPatch(a, b []string) string {
	var out strings.Builder
	write := func(prefix byte, lines []string) {
		for _, line := range lines {
			out.WriteByte(prefix)
			out.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				out.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	start := func(i, n int) int {
		if n == 0 {
			return i
		}
		return i + 1
	}
	type change struct{ first, last patchMatch }
	var changes []change
	var i, j int
	for _, m := range append(patchAnchors(a, b), patchMatch{len(a), len(b)}) {
		for i < m.a && j < m.b && a[i] == b[j] {
			i++
			j++
		}
		x, y := m.a, m.b
		for i < x && j < y && a[x-1] == b[y-1] {
			x--
			y--
		}
		if i < x || j < y {
			changes = append(changes, change{patchMatch{i, j}, patchMatch{x, y}})
		}
		i, j = m.a+1, m.b+1
	}
	const context = 3
	for len(changes) > 0 {
		first := changes[0].first
		n := 1
		for n < len(changes) && changes[n].first.a-changes[n-1].last.a <= 2*context {
			n++
		}
		last := changes[n-1].last
		before, after := min(first.a, context), min(len(a)-last.a, context)
		left, right := first.a-before, first.b-before
		source, dest := last.a+after-left, last.b+after-right
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", start(left, source), source, start(right, dest), dest)
		for _, c := range changes[:n] {
			write(' ', a[left:c.first.a])
			write('-', a[c.first.a:c.last.a])
			write('+', b[c.first.b:c.last.b])
			left = c.last.a
		}
		write(' ', a[left:last.a+after])
		changes = changes[n:]
	}
	return out.String()
}

// App Server sends raw file content in the diff field for add and delete.
// Prefix each source line, including lines that themselves look like headers.
func codexPatch(path, action, move, text string, budget *int) workspaceBlock {
	if text != "" && (action == "add" || action == "delete") {
		n := strings.Count(text, "\n")
		terminated := strings.HasSuffix(text, "\n")
		if !terminated {
			n++
		}
		prefix, header := "+", fmt.Sprintf("@@ -0,0 +1,%d @@\n", n)
		if action == "delete" {
			prefix, header = "-", fmt.Sprintf("@@ -1,%d +0,0 @@\n", n)
		}
		end := ""
		if !terminated {
			end = "\n\\ No newline at end of file\n"
		}
		size := len(header) + len(text) + n + len(end)
		limit := min(*budget, providerPatchLimit)
		// Limit the source as well as the formatted patch. A newline-only
		// file can double its size, even without a context header.
		if len(text) > limit {
			text = text[:limit]
			end = ""
		}
		body := header + prefix + strings.ReplaceAll(strings.TrimSuffix(text, "\n"), "\n", "\n"+prefix)
		if terminated {
			body += "\n"
		}
		b := providerPatch(path, action, move, body+end, budget)
		if size > limit {
			b.Partial, b.TotalBytes = true, size
		}
		return b
	}
	return providerPatch(path, action, move, text, budget)
}
