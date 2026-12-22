package ctl

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"voicego/internal/configedit"
)

// unifiedDiff renders a line-oriented unified diff with three lines of
// context. It is self-contained (no external diff dependency) and mirrors the
// format used by configedit drafts.
func unifiedDiff(path string, oldData, newData []byte) string {
	if bytes.Equal(oldData, newData) {
		return ""
	}
	oldLines := splitDiffLines(oldData)
	newLines := splitDiffLines(newData)
	ops := diffOps(oldLines, newLines)
	type dline struct {
		kind      byte
		text      string
		oldLine   int
		newLine   int
		oldBefore int
		newBefore int
	}
	flat := make([]dline, 0, len(ops))
	oldPos, newPos := 1, 1
	for _, d := range ops {
		switch d.kind {
		case ' ':
			flat = append(flat, dline{' ', oldLines[d.oi], oldPos, newPos, oldPos, newPos})
			oldPos++
			newPos++
		case '-':
			flat = append(flat, dline{'-', oldLines[d.oi], oldPos, 0, oldPos, newPos})
			oldPos++
		case '+':
			flat = append(flat, dline{'+', newLines[d.ni], 0, newPos, oldPos, newPos})
			newPos++
		}
	}
	const ctxLines = 3
	var changeIdx []int
	for i := range flat {
		if flat[i].kind != ' ' {
			changeIdx = append(changeIdx, i)
		}
	}
	if len(changeIdx) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- a%s\n", path)
	fmt.Fprintf(&b, "+++ b%s\n", path)
	writeHunk := func(start, end int) {
		oldCount, newCount := 0, 0
		oldStart, newStart := 0, 0
		for k := start; k < end; k++ {
			switch flat[k].kind {
			case ' ':
				if oldStart == 0 {
					oldStart = flat[k].oldLine
				}
				if newStart == 0 {
					newStart = flat[k].newLine
				}
				oldCount++
				newCount++
			case '-':
				if oldStart == 0 {
					oldStart = flat[k].oldLine
				}
				oldCount++
			case '+':
				if newStart == 0 {
					newStart = flat[k].newLine
				}
				newCount++
			}
		}
		if oldCount == 0 {
			oldStart = flat[start].oldBefore - 1
			if oldStart < 0 {
				oldStart = 0
			}
		}
		if newCount == 0 {
			newStart = flat[start].newBefore - 1
			if newStart < 0 {
				newStart = 0
			}
		}
		fmt.Fprintf(&b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for k := start; k < end; k++ {
			b.WriteByte(flat[k].kind)
			b.WriteString(flat[k].text)
			if !strings.HasSuffix(flat[k].text, "\n") {
				b.WriteByte('\n')
				b.WriteString("\\ No newline at end of file\n")
			}
		}
	}
	groupStart := 0
	for gi := 1; gi <= len(changeIdx); gi++ {
		if gi < len(changeIdx) {
			gap := changeIdx[gi] - changeIdx[gi-1] - 1
			if gap <= 2*ctxLines {
				continue
			}
		}
		first := changeIdx[groupStart]
		last := changeIdx[gi-1]
		start := first - ctxLines
		if start < 0 {
			start = 0
		}
		end := last + ctxLines + 1
		if end > len(flat) {
			end = len(flat)
		}
		writeHunk(start, end)
		groupStart = gi
	}
	return b.String()
}

type diffOp struct {
	kind byte
	oi   int
	ni   int
}

func splitDiffLines(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	lines := strings.SplitAfter(string(data), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func diffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	prefix := 0
	for prefix < n && prefix < m && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < n-prefix && suffix < m-prefix && a[n-1-suffix] == b[m-1-suffix] {
		suffix++
	}
	am := a[prefix : n-suffix]
	bm := b[prefix : m-suffix]
	var out []diffOp
	for i := 0; i < prefix; i++ {
		out = append(out, diffOp{kind: ' ', oi: i, ni: i})
	}
	if len(am) > 0 || len(bm) > 0 {
		const maxCells = 4_000_000
		if len(am)*len(bm) > maxCells {
			for i := range am {
				out = append(out, diffOp{kind: '-', oi: prefix + i})
			}
			for j := range bm {
				out = append(out, diffOp{kind: '+', ni: prefix + j})
			}
		} else {
			dp := make([][]int32, len(am)+1)
			for i := range dp {
				dp[i] = make([]int32, len(bm)+1)
			}
			for i := len(am) - 1; i >= 0; i-- {
				for j := len(bm) - 1; j >= 0; j-- {
					if am[i] == bm[j] {
						dp[i][j] = dp[i+1][j+1] + 1
					} else if dp[i+1][j] >= dp[i][j+1] {
						dp[i][j] = dp[i+1][j]
					} else {
						dp[i][j] = dp[i][j+1]
					}
				}
			}
			i, j := 0, 0
			for i < len(am) && j < len(bm) {
				switch {
				case am[i] == bm[j]:
					out = append(out, diffOp{kind: ' ', oi: prefix + i, ni: prefix + j})
					i++
					j++
				case dp[i+1][j] >= dp[i][j+1]:
					out = append(out, diffOp{kind: '-', oi: prefix + i})
					i++
				default:
					out = append(out, diffOp{kind: '+', ni: prefix + j})
					j++
				}
			}
			for ; i < len(am); i++ {
				out = append(out, diffOp{kind: '-', oi: prefix + i})
			}
			for ; j < len(bm); j++ {
				out = append(out, diffOp{kind: '+', ni: prefix + j})
			}
		}
	}
	for k := 0; k < suffix; k++ {
		out = append(out, diffOp{kind: ' ', oi: n - suffix + k, ni: m - suffix + k})
	}
	return out
}

func changeSetDiff(cs *configedit.ChangeSet) string {
	if cs == nil {
		return ""
	}
	files := append([]configedit.FileChange(nil), cs.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].LogicalPath < files[j].LogicalPath })
	var b strings.Builder
	for _, fc := range files {
		path := fc.LogicalPath
		if path == "" {
			path = fc.ResolvedPath
		}
		if fc.Delete {
			b.WriteString(unifiedDiff(path, fc.Before, nil))
			continue
		}
		if !fc.AfterExists && len(fc.After) == 0 && fc.PostSHA256 == "" {
			continue
		}
		b.WriteString(unifiedDiff(path, fc.Before, fc.After))
	}
	return b.String()
}

func changeSetFiles(cs *configedit.ChangeSet) []string {
	if cs == nil {
		return nil
	}
	out := make([]string, 0, len(cs.Files))
	for _, fc := range cs.Files {
		p := fc.LogicalPath
		if p == "" {
			p = fc.ResolvedPath
		}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
