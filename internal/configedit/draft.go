package configedit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"voicego/internal/tomlspan"
)

// Draft is the interactive console draft model (report §4.6): a map of
// absolute file path to candidate bytes, initialized from disk on first edit.
// Unsaved changes live only in memory until Save runs one atomic multi-file
// Apply transaction.
type Draft struct {
	svc     *Service
	files   map[string][]byte
	deletes map[string]bool
}

// NewDraft creates an empty draft bound to svc.
func NewDraft(s *Service) *Draft {
	return &Draft{
		svc:     s,
		files:   make(map[string][]byte),
		deletes: make(map[string]bool),
	}
}

// Service returns the draft's service.
func (d *Draft) Service() *Service {
	if d == nil {
		return nil
	}
	return d.svc
}

func (d *Draft) ensure() error {
	if d == nil || d.svc == nil {
		return errf(ExitOperational, "draft", "nil draft or service")
	}
	if d.files == nil {
		d.files = make(map[string][]byte)
	}
	if d.deletes == nil {
		d.deletes = make(map[string]bool)
	}
	return nil
}

func draftKey(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errf(ExitUsage, "draft", "empty path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", wrapErr(ExitOperational, "draft", err, "resolve path %s", path)
	}
	return filepath.Clean(abs), nil
}

// Set stores candidate bytes for path (absolute, cleaned) in the draft,
// replacing any prior candidate or deletion marker.
func (d *Draft) Set(path string, data []byte) error {
	if err := d.ensure(); err != nil {
		return err
	}
	key, err := draftKey(path)
	if err != nil {
		return err
	}
	delete(d.deletes, key)
	d.files[key] = cloneBytes(data)
	return nil
}

// MarkDelete records a pending file deletion for path. The delete is applied
// as part of Save's atomic transaction.
func (d *Draft) MarkDelete(path string) error {
	if err := d.ensure(); err != nil {
		return err
	}
	key, err := draftKey(path)
	if err != nil {
		return err
	}
	delete(d.files, key)
	d.deletes[key] = true
	return nil
}

// Reset drops the draft candidate for path so the file reverts to disk state.
func (d *Draft) Reset(path string) {
	if d == nil {
		return
	}
	key, err := draftKey(path)
	if err != nil {
		return
	}
	delete(d.files, key)
	delete(d.deletes, key)
}

// Discard drops all draft changes.
func (d *Draft) Discard() {
	if d == nil {
		return
	}
	d.files = make(map[string][]byte)
	d.deletes = make(map[string]bool)
}

// HasChanges reports whether the draft holds any candidate entries (whether or
// not they differ from disk).
func (d *Draft) HasChanges() bool {
	return d != nil && (len(d.files) > 0 || len(d.deletes) > 0)
}

// Entries returns a copy of the draft candidate map (without deletions).
func (d *Draft) Entries() map[string][]byte {
	out := make(map[string][]byte)
	if d == nil {
		return out
	}
	for k, v := range d.files {
		out[k] = cloneBytes(v)
	}
	return out
}

// Deletions returns a sorted list of paths marked for deletion.
func (d *Draft) Deletions() []string {
	if d == nil {
		return nil
	}
	out := make([]string, 0, len(d.deletes))
	for k := range d.deletes {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Overlay returns the draft merged over disk as a config.Overlay-compatible
// map (absolute logical paths; LoadWithOverlay normalizes keys). Deleted files
// are omitted.
func (d *Draft) Overlay() map[string][]byte {
	out := make(map[string][]byte)
	if d == nil {
		return out
	}
	for k, v := range d.files {
		out[k] = cloneBytes(v)
	}
	return out
}

// Get returns the merged view of path: draft bytes when a candidate (or empty
// deletion) exists, otherwise the current disk bytes. Missing files return
// (nil, nil).
func (d *Draft) Get(path string) ([]byte, error) {
	key, err := draftKey(path)
	if err != nil {
		return nil, err
	}
	if d != nil {
		if d.deletes[key] {
			return nil, nil
		}
		if b, ok := d.files[key]; ok {
			return cloneBytes(b), nil
		}
	}
	data, err := os.ReadFile(key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, wrapErr(ExitOperational, "draft", err, "read %s", key)
	}
	return data, nil
}

// Read is Get with explicit existence and draft-source information.
func (d *Draft) Read(path string) (data []byte, fromDraft, exists bool, err error) {
	key, kerr := draftKey(path)
	if kerr != nil {
		return nil, false, false, kerr
	}
	if d != nil {
		if d.deletes[key] {
			return nil, true, false, nil
		}
		if b, ok := d.files[key]; ok {
			return cloneBytes(b), true, true, nil
		}
	}
	b, rerr := os.ReadFile(key)
	if rerr != nil {
		if errors.Is(rerr, os.ErrNotExist) {
			return nil, false, false, nil
		}
		return nil, false, false, wrapErr(ExitOperational, "draft", rerr, "read %s", key)
	}
	return b, false, true, nil
}

// ChangedPaths returns sorted paths whose draft state differs from disk
// (content changes, new files and deletions).
func (d *Draft) ChangedPaths() ([]string, error) {
	changes, err := d.buildChanges(context.Background(), false)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(changes))
	for _, fc := range changes {
		out = append(out, fc.LogicalPath)
	}
	sort.Strings(out)
	return out, nil
}

// changedFile pairs a FileChange with its unified-diff text.
type changedFile struct {
	change FileChange
	diff   string
}

// Diff returns unified diffs for all changed files, sorted by path.
func (d *Draft) Diff(ctx context.Context) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "draft", err, "context")
	}
	changes, err := d.changedFiles(ctx)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, cf := range changes {
		b.WriteString(cf.diff)
	}
	return b.String(), nil
}

// DiffFor returns the unified diff for one path (empty when unchanged).
func (d *Draft) DiffFor(path string) (string, error) {
	key, err := draftKey(path)
	if err != nil {
		return "", err
	}
	fc, changed, err := d.changeFor(key)
	if err != nil {
		return "", err
	}
	if !changed {
		return "", nil
	}
	return unifiedDiff(key, oldBytes(fc), newBytes(fc)), nil
}

// Validate runs fast (or deep) validation on the draft merged over disk.
func (d *Draft) Validate(ctx context.Context, opts ValidateOptions) []Diagnostic {
	if d == nil || d.svc == nil {
		return []Diagnostic{{Severity: SeverityError, Message: "nil draft or service"}}
	}
	cs := &ChangeSet{Overlay: d.Overlay()}
	return d.svc.Validate(ctx, cs, opts)
}

// ValidateCandidate validates the draft with path temporarily replaced by
// data (used by the interactive `edit <selector>` flow). The draft itself is
// not modified.
func (d *Draft) ValidateCandidate(ctx context.Context, path string, data []byte, opts ValidateOptions) []Diagnostic {
	if d == nil || d.svc == nil {
		return []Diagnostic{{Severity: SeverityError, Message: "nil draft or service"}}
	}
	ov := d.Overlay()
	key, err := draftKey(path)
	if err != nil {
		return []Diagnostic{{Severity: SeverityError, Message: err.Error()}}
	}
	ov[key] = cloneBytes(data)
	return d.svc.Validate(ctx, &ChangeSet{Overlay: ov}, opts)
}

// Plan plans edits against the draft as the base overlay without modifying
// the draft. Call ApplyPlan to stage the resulting file changes.
func (d *Draft) Plan(ctx context.Context, edits []Edit) (*ChangeSet, error) {
	_, cs, err := d.plan(ctx, edits)
	return cs, err
}

func (d *Draft) plan(ctx context.Context, edits []Edit) (*Service, *ChangeSet, error) {
	if d == nil || d.svc == nil {
		return nil, nil, errf(ExitOperational, "draft", "nil draft or service")
	}
	cs, err := d.svc.PlanWithOptions(ctx, edits, PlanOptions{BaseOverlay: d.Overlay()})
	if err != nil {
		return nil, nil, err
	}
	return d.svc, cs, nil
}

// StageEdits plans edits against the current draft and stages all resulting
// file changes into the draft in one in-memory step.
func (d *Draft) StageEdits(ctx context.Context, edits []Edit) (*ChangeSet, error) {
	if err := d.ensure(); err != nil {
		return nil, err
	}
	cs, err := d.Plan(ctx, edits)
	if err != nil {
		return nil, err
	}
	if err := d.ApplyPlan(cs); err != nil {
		return nil, err
	}
	return cs, nil
}

// ApplyPlan stages a planned ChangeSet's after bytes (or deletions) into the
// draft. The ChangeSet is not applied to disk.
func (d *Draft) ApplyPlan(cs *ChangeSet) error {
	if err := d.ensure(); err != nil {
		return err
	}
	if cs == nil {
		return nil
	}
	for _, fc := range cs.Files {
		path := fc.LogicalPath
		if path == "" {
			path = fc.ResolvedPath
		}
		key, err := draftKey(path)
		if err != nil {
			return err
		}
		if fc.Delete || !afterExists(fc) {
			d.deletes[key] = true
			delete(d.files, key)
			continue
		}
		delete(d.deletes, key)
		d.files[key] = cloneBytes(fc.After)
	}
	return nil
}

// Save builds one ChangeSet for all changed draft files and applies it as a
// single atomic transaction. On success (and when not a dry run) the draft is
// cleared. On failure the draft is kept.
func (d *Draft) Save(ctx context.Context, opts ApplyOptions) (BackupID, error) {
	if d == nil || d.svc == nil {
		return "", errf(ExitOperational, "draft", "nil draft or service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	files, err := d.buildChanges(ctx, true)
	if err != nil {
		return "", err
	}
	if len(files) == 0 {
		return "", nil
	}
	now := d.svc.now().UTC()
	id, err := newTransactionID(now)
	if err != nil {
		return "", wrapErr(ExitOperational, "draft", err, "transaction id")
	}
	cs := &ChangeSet{
		ID:        id,
		CreatedAt: now,
		Command:   "draft save",
		Files:     files,
		Overlay:   make(map[string][]byte),
	}
	if opts.Command != "" {
		cs.Command = opts.Command
	}
	rootClean := filepath.Clean(d.svc.RootPath)
	for i := range cs.Files {
		fc := &cs.Files[i]
		if !fc.Delete && afterExists(*fc) {
			data := cloneBytes(fc.After)
			cs.Overlay[fc.ResolvedPath] = data
			if fc.LogicalPath != fc.ResolvedPath {
				cs.Overlay[fc.LogicalPath] = cloneBytes(data)
			}
		}
	}
	sort.Slice(cs.Files, func(i, j int) bool {
		ri := filepath.Clean(cs.Files[i].LogicalPath) == rootClean
		rj := filepath.Clean(cs.Files[j].LogicalPath) == rootClean
		if ri != rj {
			return !ri // root last
		}
		if cs.Files[i].ResolvedPath != cs.Files[j].ResolvedPath {
			return cs.Files[i].ResolvedPath < cs.Files[j].ResolvedPath
		}
		return cs.Files[i].LogicalPath < cs.Files[j].LogicalPath
	})
	normalizeChangeSet(cs)
	backup, err := d.svc.Apply(ctx, cs, opts)
	if err != nil {
		return "", err
	}
	if !opts.DryRun {
		d.Discard()
	}
	return backup, nil
}

func (d *Draft) changedFiles(ctx context.Context) ([]changedFile, error) {
	files, err := d.buildChanges(ctx, false)
	if err != nil {
		return nil, err
	}
	out := make([]changedFile, 0, len(files))
	for _, fc := range files {
		out = append(out, changedFile{
			change: fc,
			diff:   unifiedDiff(fc.LogicalPath, oldBytes(fc), newBytes(fc)),
		})
	}
	return out, nil
}

func oldBytes(fc FileChange) []byte {
	if !fc.Existed {
		return nil
	}
	return fc.Before
}

func newBytes(fc FileChange) []byte {
	if fc.Delete || !afterExists(fc) {
		return nil
	}
	return fc.After
}

func (d *Draft) changeFor(key string) (FileChange, bool, error) {
	changes, err := d.buildChanges(context.Background(), false)
	if err != nil {
		return FileChange{}, false, err
	}
	for _, fc := range changes {
		if fc.LogicalPath == key {
			return fc, true, nil
		}
	}
	return FileChange{}, false, nil
}

// buildChanges constructs FileChange entries comparing draft state with disk.
// It does not mutate the draft or service.
func (d *Draft) buildChanges(ctx context.Context, forSave bool) ([]FileChange, error) {
	if err := d.ensure(); err != nil {
		return nil, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, wrapErr(ExitOperational, "draft", err, "context")
		}
	}
	keys := make([]string, 0, len(d.files)+len(d.deletes))
	seen := make(map[string]bool)
	for k := range d.files {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for k := range d.deletes {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []FileChange
	for _, key := range keys {
		if err := checkDraftContext(ctx); err != nil {
			return nil, err
		}
		t, err := tomlspan.InspectTarget(key)
		if err != nil {
			if errors.Is(err, tomlspan.ErrUnsafeTarget) {
				return nil, errf(ExitConflict, "draft", "unsafe config target %s: %v", key, err)
			}
			return nil, wrapErr(ExitOperational, "draft", err, "inspect %s", key)
		}
		if d.deletes[key] {
			if !t.Exists {
				continue
			}
			fc := FileChange{
				LogicalPath:  key,
				ResolvedPath: t.Resolved,
				Existed:      true,
				Mode:         t.Mode.Perm(),
				ModeString:   tomlspan.ModeString(t.Mode.Perm()),
				Before:       cloneBytes(t.Data),
				Delete:       true,
			}
			out = append(out, fc)
			continue
		}
		cand, ok := d.files[key]
		if !ok {
			continue
		}
		if t.Exists && bytes.Equal(t.Data, cand) {
			if forSave {
				continue
			}
			// Even an identical candidate is not a change.
			continue
		}
		fc := FileChange{
			LogicalPath:  key,
			ResolvedPath: t.Resolved,
			Existed:      t.Exists,
			Mode:         t.Mode.Perm(),
			ModeString:   tomlspan.ModeString(t.Mode.Perm()),
			Before:       cloneBytes(t.Data),
			After:        cloneBytes(cand),
			AfterExists:  true,
		}
		if t.Exists {
			fc.WriteMode = t.Mode.Perm()
		} else {
			fc.Mode = 0o600
			fc.ModeString = tomlspan.ModeString(0o600)
			fc.WriteMode = 0o600
		}
		out = append(out, fc)
	}
	// Normalize hashes across the whole set.
	cs := &ChangeSet{Files: out}
	normalizeChangeSet(cs)
	return cs.Files, nil
}

func checkDraftContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return wrapErr(ExitOperational, "draft", err, "context")
	}
	return nil
}

// unifiedDiff renders a line-oriented unified diff with three lines of
// context. It is deliberately self-contained (no external diff dependency).
func unifiedDiff(path string, oldData, newData []byte) string {
	if bytes.Equal(oldData, newData) {
		return ""
	}
	oldLines := splitDiffLines(oldData)
	newLines := splitDiffLines(newData)
	ops := diffOps(oldLines, newLines)
	type dline struct {
		kind      byte // ' ', '-', '+'
		text      string
		oldLine   int // 1-based, 0 for '+'
		newLine   int // 1-based, 0 for '-'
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
		// Group changes whose context windows overlap/abut.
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
	kind byte // ' ', '-', '+'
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

// diffOps computes a shortest-edit-script line diff via LCS dynamic
// programming; configuration files are small, so O(n*m) is acceptable.
func diffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	// Trim common prefix/suffix to keep the table small for large files.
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
		// Guard against pathological memory for huge inputs.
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
