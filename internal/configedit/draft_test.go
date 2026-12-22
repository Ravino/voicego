package configedit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDraftBasicModelAndNilSafety(t *testing.T) {
	f := newTestFixture(t)
	d := NewDraft(f.svc)
	if d.Service() != f.svc {
		t.Fatal("Service() mismatch")
	}
	if d.HasChanges() || len(d.Entries()) != 0 || len(d.Deletions()) != 0 || len(d.Overlay()) != 0 {
		t.Fatal("new draft not empty")
	}

	// Nil draft/service safety.
	var nilD *Draft
	if nilD.Service() != nil || nilD.HasChanges() || len(nilD.Entries()) != 0 || nilD.Deletions() != nil || len(nilD.Overlay()) != 0 {
		t.Fatal("nil draft reports state")
	}
	nilD.Reset(f.rootPath)
	nilD.Discard()
	if err := nilD.Set(f.rootPath, []byte("x")); err == nil {
		t.Fatal("nil draft Set succeeded")
	}
	if err := nilD.MarkDelete(f.rootPath); err == nil {
		t.Fatal("nil draft MarkDelete succeeded")
	}
	if b, err := nilD.Get(f.rootPath); err != nil || string(b) != f.rootText {
		t.Fatalf("nil draft Get = %q, %v", b, err)
	}
	if b, fromDraft, exists, err := nilD.Read(f.rootPath); err != nil || fromDraft || !exists || string(b) != f.rootText {
		t.Fatalf("nil draft Read = %q, %v, %v, %v", b, fromDraft, exists, err)
	}
	if _, err := nilD.ChangedPaths(); err == nil {
		t.Fatal("nil draft ChangedPaths succeeded")
	}
	if _, err := nilD.Diff(context.Background()); err == nil {
		t.Fatal("nil draft Diff succeeded")
	}
	if _, err := nilD.Plan(context.Background(), []Edit{{Selector: "server.log_level", Value: "debug"}}); err == nil {
		t.Fatal("nil draft Plan succeeded")
	}
	if _, err := nilD.StageEdits(context.Background(), []Edit{{Selector: "server.log_level", Value: "debug"}}); err == nil {
		t.Fatal("nil draft StageEdits succeeded")
	}
	if err := nilD.ApplyPlan(&ChangeSet{}); err == nil {
		t.Fatal("nil draft ApplyPlan succeeded")
	}
	if _, err := nilD.Save(context.Background(), ApplyOptions{}); err == nil {
		t.Fatal("nil draft Save succeeded")
	}
	diags := nilD.Validate(context.Background(), ValidateOptions{})
	if !diagsHaveError(diags) {
		t.Fatalf("nil draft Validate = %+v", diags)
	}
	diags = nilD.ValidateCandidate(context.Background(), f.rootPath, nil, ValidateOptions{})
	if !diagsHaveError(diags) {
		t.Fatalf("nil draft ValidateCandidate = %+v", diags)
	}
	if diags := d.Validate(context.Background(), ValidateOptions{}); diagsHaveError(diags) {
		t.Fatalf("fresh draft validation errors: %+v", diags)
	}

	// Path handling and clone isolation.
	if err := d.Set("", []byte("x")); err == nil {
		t.Fatal("Set empty path succeeded")
	}
	wantExit(t, func() error { _, err := d.Get(""); return err }(), ExitUsage)
	raw := filepath.Join(f.base, "dir", "..", "x.toml")
	if err := d.Set(raw, []byte("a = 1\n")); err != nil {
		t.Fatal(err)
	}
	clean := filepath.Join(f.base, "x.toml")
	if _, ok := d.Entries()[clean]; !ok {
		t.Fatalf("Set did not clean path: %+v", d.Entries())
	}
	got, err := d.Get(clean)
	if err != nil || string(got) != "a = 1\n" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	got[0] = 'z'
	got2, _ := d.Get(clean)
	if string(got2) != "a = 1\n" {
		t.Fatal("Get returned aliased slice")
	}
	ents := d.Entries()
	ents[clean][0] = 'y'
	delete(ents, clean)
	if _, ok := d.Entries()[clean]; !ok {
		t.Fatal("Entries returned aliased map")
	}
	ov := d.Overlay()
	ov[clean][0] = 'w'
	if b, _ := d.Get(clean); string(b) != "a = 1\n" {
		t.Fatal("Overlay returned aliased bytes")
	}

	// MarkDelete replaces candidate and vice versa.
	if err := d.MarkDelete(clean); err != nil {
		t.Fatal(err)
	}
	if len(d.Entries()) != 0 || len(d.Deletions()) != 1 || d.Deletions()[0] != clean {
		t.Fatalf("after MarkDelete entries=%v deletions=%v", d.Entries(), d.Deletions())
	}
	if _, ok := d.Overlay()[clean]; ok {
		t.Fatal("deleted file present in overlay")
	}
	if b, err := d.Get(clean); err != nil || b != nil {
		t.Fatalf("Get deleted = %q, %v", b, err)
	}
	gotB, fromDraft, exists, err := d.Read(clean)
	if err != nil || !fromDraft || exists || gotB != nil {
		t.Fatalf("Read deleted = %q, %v, %v, %v", gotB, fromDraft, exists, err)
	}
	if err := d.Set(clean, []byte("b = 2\n")); err != nil {
		t.Fatal(err)
	}
	if len(d.Deletions()) != 0 || len(d.Entries()) != 1 {
		t.Fatal("Set did not replace delete marker")
	}
	d.Reset(clean)
	if d.HasChanges() {
		t.Fatal("Reset left changes")
	}
	d.Set(clean, []byte("b = 2\n"))
	d.MarkDelete(filepath.Join(f.base, "second.toml"))
	d.Discard()
	if d.HasChanges() {
		t.Fatal("Discard left changes")
	}

	// Disk-backed Get/Read and missing files.
	if b, err := d.Get(f.rootPath); err != nil || string(b) != f.rootText {
		t.Fatalf("disk Get = %q, %v", b, err)
	}
	b, fromDraft, exists, err := d.Read(f.rootPath)
	if err != nil || fromDraft || !exists || string(b) != f.rootText {
		t.Fatalf("disk Read = %q, %v, %v, %v", b, fromDraft, exists, err)
	}
	missing := filepath.Join(f.base, "missing.toml")
	if b, err := d.Get(missing); err != nil || b != nil {
		t.Fatalf("missing Get = %q, %v", b, err)
	}
	if b, fromDraft, exists, err := d.Read(missing); err != nil || fromDraft || exists || b != nil {
		t.Fatalf("missing Read = %q, %v, %v, %v", b, fromDraft, exists, err)
	}
}

func TestDraftChangedPathsDiffAndDiffFor(t *testing.T) {
	f := newTestFixture(t)
	d := NewDraft(f.svc)
	ctx := context.Background()

	// Unchanged candidate and deletion of a missing file are not changes.
	if err := d.Set(f.rootPath, []byte(f.rootText)); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDelete(filepath.Join(f.base, "never.toml")); err != nil {
		t.Fatal(err)
	}
	paths, err := d.ChangedPaths()
	if err != nil || len(paths) != 0 {
		t.Fatalf("ChangedPaths = %v, %v", paths, err)
	}
	if diff, err := d.DiffFor(f.rootPath); err != nil || diff != "" {
		t.Fatalf("DiffFor unchanged = %q, %v", diff, err)
	}

	// Changed existing, new file and existing deletion, sorted by path.
	aPath := filepath.Join(f.base, "a.toml")
	zPath := filepath.Join(f.base, "z.toml")
	testWrite(t, aPath, []byte("old = 1\n"), 0o600)
	rootChanged := strings.Replace(f.rootText, `"info"`, `"warn"`, 1)
	if err := d.Set(f.rootPath, []byte(rootChanged)); err != nil {
		t.Fatal(err)
	}
	if err := d.Set(zPath, []byte("new = 2\n")); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkDelete(aPath); err != nil {
		t.Fatal(err)
	}
	paths, err = d.ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 || paths[0] != aPath || paths[1] != f.rootPath || paths[2] != zPath {
		t.Fatalf("ChangedPaths = %v", paths)
	}

	diff, err := d.Diff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "--- a"+aPath+"\n+++ b"+aPath+"\n") || !strings.Contains(diff, "-old = 1\n") {
		t.Fatalf("deletion diff missing:\n%s", diff)
	}
	if !strings.Contains(diff, "--- a"+f.rootPath+"\n+++ b"+f.rootPath+"\n") ||
		!strings.Contains(diff, "-log_level = \"info\"\n") || !strings.Contains(diff, "+log_level = \"warn\"\n") {
		t.Fatalf("root diff missing:\n%s", diff)
	}
	if !strings.Contains(diff, "+new = 2\n") {
		t.Fatalf("new-file diff missing:\n%s", diff)
	}
	if strings.Index(diff, "a"+aPath) > strings.Index(diff, "a"+f.rootPath) ||
		strings.Index(diff, "a"+f.rootPath) > strings.Index(diff, "a"+zPath) {
		t.Fatal("Diff output not sorted by path")
	}

	diffRoot, err := d.DiffFor(f.rootPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diffRoot, "+log_level = \"warn\"\n") || strings.Contains(diffRoot, zPath) {
		t.Fatalf("DiffFor root = %q", diffRoot)
	}
	diffNew, err := d.DiffFor(zPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diffNew, "@@ -0,0 +1,1 @@\n+new = 2\n") {
		t.Fatalf("DiffFor new = %q", diffNew)
	}
	diffDel, err := d.DiffFor(aPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diffDel, "-old = 1\n") || !strings.Contains(diffDel, "@@ -1,1 +0,0 @@") {
		t.Fatalf("DiffFor delete = %q", diffDel)
	}

	// No newline at end of file.
	nlPath := filepath.Join(f.base, "nl.txt")
	testWrite(t, nlPath, []byte("a"), 0o600)
	if err := d.Set(nlPath, []byte("b")); err != nil {
		t.Fatal(err)
	}
	diffNL, err := d.DiffFor(nlPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diffNL, "-a\n\\ No newline at end of file\n") ||
		!strings.Contains(diffNL, "+b\n\\ No newline at end of file\n") {
		t.Fatalf("no-newline diff = %q", diffNL)
	}

	// Distant changes produce multiple hunks.
	var oldLines, newLines strings.Builder
	for i := 0; i < 25; i++ {
		oldLines.WriteString("line " + string(rune('A'+i)) + "\n")
		if i == 1 || i == 23 {
			newLines.WriteString("changed " + string(rune('A'+i)) + "\n")
		} else {
			newLines.WriteString("line " + string(rune('A'+i)) + "\n")
		}
	}
	multiPath := filepath.Join(f.base, "multi.txt")
	testWrite(t, multiPath, []byte(oldLines.String()), 0o600)
	if err := d.Set(multiPath, []byte(newLines.String())); err != nil {
		t.Fatal(err)
	}
	diffMulti, err := d.DiffFor(multiPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(diffMulti, "@@ ") != 2 {
		t.Fatalf("multi-hunk diff:\n%s", diffMulti)
	}
	if diffEmpty := unifiedDiff(multiPath, []byte("x\n"), []byte("x\n")); diffEmpty != "" {
		t.Fatalf("unifiedDiff equal = %q", diffEmpty)
	}

	// Context cancellation.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = d.Diff(cancelled)
	wantExit(t, err, ExitOperational)
	wantErrContains(t, err, "context")
	_, err = d.ChangedPaths()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDraftValidateAndStageEdits(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	d := NewDraft(f.svc)

	// Invalid draft candidate is reported without touching disk.
	badRoot := strings.Replace(f.rootText, `"info"`, `"loud"`, 1)
	if err := d.Set(f.rootPath, []byte(badRoot)); err != nil {
		t.Fatal(err)
	}
	diags := d.Validate(ctx, ValidateOptions{})
	if !hasDiag(diags, SeverityError, "not in enum") {
		t.Fatalf("draft Validate = %+v", diags)
	}
	if string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatal("Validate wrote disk")
	}
	// ValidateCandidate overrides the draft path without mutating it.
	goodRoot := strings.Replace(f.rootText, `"info"`, `"warn"`, 1)
	diags = d.ValidateCandidate(ctx, f.rootPath, []byte(goodRoot), ValidateOptions{})
	if diagsHaveError(diags) {
		t.Fatalf("ValidateCandidate errors: %+v", diags)
	}
	if b, _ := d.Get(f.rootPath); string(b) != badRoot {
		t.Fatal("ValidateCandidate mutated draft")
	}
	// Invalid candidate path yields an error diagnostic.
	diags = d.ValidateCandidate(ctx, "", nil, ValidateOptions{})
	if !diagsHaveError(diags) {
		t.Fatalf("ValidateCandidate empty path = %+v", diags)
	}
	d.Discard()

	// Plan observes the draft as base overlay without modifying it.
	cs, err := d.StageEdits(ctx, []Edit{{Selector: "server.log_level", Value: "debug"}})
	if err != nil {
		t.Fatalf("StageEdits: %v", err)
	}
	if len(cs.Files) != 1 || cs.Files[0].LogicalPath != f.rootPath {
		t.Fatalf("stage change = %+v", cs.Files)
	}
	if !d.HasChanges() || string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatal("StageEdits did not stage in memory only")
	}
	// A second edit plans against the staged overlay, preserving the first.
	cs2, err := d.StageEdits(ctx, []Edit{
		{Selector: "server.log_format", Value: "json"},
		{Selector: "endpoint.null.custom", Value: 3},
	})
	if err != nil {
		t.Fatalf("second StageEdits: %v", err)
	}
	if len(cs2.Files) != 2 {
		t.Fatalf("second stage files = %+v", cs2.Files)
	}
	rootCand, _ := d.Get(f.rootPath)
	outCand, _ := d.Get(f.outPath)
	if !strings.Contains(string(rootCand), `log_level = "debug"`) ||
		!strings.Contains(string(rootCand), `log_format = "json"`) {
		t.Fatalf("staged root = %q", rootCand)
	}
	if !strings.Contains(string(outCand), "custom = 3") {
		t.Fatalf("staged endpoint = %q", outCand)
	}
	if string(testRead(t, f.rootPath)) != f.rootText || string(testRead(t, f.outPath)) != f.outText {
		t.Fatal("StageEdits wrote disk")
	}

	// Plan does not modify the draft; invalid edit leaves it intact.
	before := d.Entries()
	if _, err := d.Plan(ctx, []Edit{{Selector: "server.log_rotate_mb", Value: 25}}); err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(d.Entries()) != len(before) || string(d.Entries()[f.rootPath]) != string(before[f.rootPath]) {
		t.Fatal("Plan modified draft")
	}
	if _, err := d.StageEdits(ctx, []Edit{{Selector: "server.log_level", Value: "loud"}}); err == nil {
		t.Fatal("invalid StageEdits succeeded")
	}
	if string(d.Entries()[f.rootPath]) != string(before[f.rootPath]) {
		t.Fatal("failed StageEdits modified draft")
	}

	// ApplyPlan stages synthetic changes including deletion; nil is no-op.
	if err := d.ApplyPlan(nil); err != nil {
		t.Fatal(err)
	}
	newPath := filepath.Join(f.base, "staged-new.toml")
	delPath := filepath.Join(f.base, "staged-del.toml")
	testWrite(t, delPath, []byte("x = 1\n"), 0o600)
	if err := d.ApplyPlan(&ChangeSet{Files: []FileChange{
		{LogicalPath: newPath, ResolvedPath: newPath, After: []byte("n = 1\n"), AfterExists: true},
		{LogicalPath: delPath, ResolvedPath: delPath, Delete: true},
	}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := d.Get(newPath); string(b) != "n = 1\n" {
		t.Fatalf("ApplyPlan new = %q", b)
	}
	if _, _, exists, _ := d.Read(delPath); exists {
		t.Fatal("ApplyPlan delete left file visible")
	}
}

func TestDraftSaveSuccessDryRunAndFailure(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// Empty draft Save is a no-op.
	empty := NewDraft(f.svc)
	id, err := empty.Save(ctx, ApplyOptions{})
	if err != nil || id != "" {
		t.Fatalf("empty Save = %q, %v", id, err)
	}
	// Even with only unchanged candidates it is a no-op.
	empty.Set(f.rootPath, []byte(f.rootText))
	if id, err := empty.Save(ctx, ApplyOptions{}); err != nil || id != "" {
		t.Fatalf("unchanged Save = %q, %v", id, err)
	}

	// Dry-run leaves draft and disk untouched.
	d := NewDraft(f.svc)
	d.Set(f.rootPath, []byte(strings.Replace(f.rootText, `"info"`, `"warn"`, 1)))
	id, err = d.Save(ctx, ApplyOptions{DryRun: true})
	if err != nil || id != "" {
		t.Fatalf("dry-run Save = %q, %v", id, err)
	}
	if !d.HasChanges() || string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatal("dry-run Save mutated draft or disk")
	}

	// Success saves all staged files atomically and clears the draft.
	newPath := filepath.Join(f.base, "saved-extra.toml")
	delPath := filepath.Join(f.base, "saved-delete.toml")
	testWrite(t, delPath, []byte("old = 1\n"), 0o600)
	d.StageEdits(ctx, []Edit{{Selector: "server.log_level", Value: "debug"}})
	d.StageEdits(ctx, []Edit{{Selector: "endpoint.null.custom", Value: 7}})
	d.Set(newPath, []byte("extra = true\n"))
	d.MarkDelete(delPath)
	id, err = d.Save(ctx, ApplyOptions{Command: "custom draft save"})
	if err != nil || id == "" {
		t.Fatalf("Save = %q, %v", id, err)
	}
	if d.HasChanges() {
		t.Fatal("Save did not clear draft")
	}
	if !strings.Contains(string(testRead(t, f.rootPath)), `log_level = "debug"`) ||
		!strings.Contains(string(testRead(t, f.outPath)), "custom = 7") {
		t.Fatal("Save did not write staged changes")
	}
	if got := string(testRead(t, newPath)); got != "extra = true\n" {
		t.Fatalf("saved new file = %q", got)
	}
	if fileMode(t, newPath) != 0o600 {
		t.Fatalf("new file mode = %04o", fileMode(t, newPath))
	}
	if exists(delPath) {
		t.Fatal("Saved deletion left file")
	}
	backups, err := f.svc.Backups(ctx)
	if err != nil || len(backups) != 1 || backups[0].ID != id || backups[0].Command != "custom draft save" {
		t.Fatalf("backups = %+v, %v", backups, err)
	}

	// Mode preservation for an existing target.
	f2 := newTestFixture(t)
	if err := os.Chmod(f2.outPath, 0o640); err != nil {
		t.Fatal(err)
	}
	d2 := NewDraft(f2.svc)
	d2.Set(f2.outPath, []byte(f2.outText+"spare = 1\n"))
	if _, err := d2.Save(ctx, ApplyOptions{}); err != nil {
		t.Fatalf("Save existing: %v", err)
	}
	if fileMode(t, f2.outPath) != 0o640 {
		t.Fatalf("saved mode = %04o", fileMode(t, f2.outPath))
	}

	// Validation failure keeps the draft and writes nothing.
	f3 := newTestFixture(t)
	d3 := NewDraft(f3.svc)
	bad := strings.Replace(f3.rootText, `"info"`, `"loud"`, 1)
	if err := d3.Set(f3.rootPath, []byte(bad)); err != nil {
		t.Fatal(err)
	}
	_, err = d3.Save(ctx, ApplyOptions{})
	wantExit(t, err, ExitValidation)
	wantErrContains(t, err, "validation failed")
	if !d3.HasChanges() {
		t.Fatal("failed Save cleared draft")
	}
	if string(testRead(t, f3.rootPath)) != f3.rootText {
		t.Fatal("failed Save wrote disk")
	}
	if backups, _ := f3.svc.Backups(ctx); len(backups) != 0 {
		t.Fatalf("failed Save created backups: %+v", backups)
	}

	// Context cancellation fails Save but keeps the draft.
	d3.Set(f3.rootPath, []byte(strings.Replace(f3.rootText, `"info"`, `"warn"`, 1)))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = d3.Save(cancelled, ApplyOptions{})
	wantExit(t, err, ExitOperational)
	wantErrContains(t, err, "context")
	if !d3.HasChanges() {
		t.Fatal("cancelled Save cleared draft")
	}

	// Crash during Save keeps the draft and leaves a recoverable journal.
	f4 := newTestFixture(t)
	d4 := NewDraft(f4.svc)
	d4.Set(f4.rootPath, []byte(strings.Replace(f4.rootText, `"info"`, `"debug"`, 1)))
	d4.Set(f4.outPath, []byte(f4.outText+"custom = 1\n"))
	f4.svc.Failpoint = crashAt(StepAfterRenames)
	_, err = d4.Save(ctx, ApplyOptions{})
	if !errors.Is(err, ErrSimulatedCrash) {
		t.Fatalf("crash Save = %v", err)
	}
	if !d4.HasChanges() {
		t.Fatal("crashed Save cleared draft")
	}
	j, err := readJournalFile(f4.paths.CTLJournal())
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Entries) != 2 || j.Entries[len(j.Entries)-1].ResolvedPath != f4.rootPath {
		t.Fatalf("draft save journal order = %+v", j.Entries)
	}
	f4.svc.Failpoint = nil
	if _, err := f4.svc.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if string(testRead(t, f4.rootPath)) != f4.rootText || string(testRead(t, f4.outPath)) != f4.outText {
		t.Fatal("recovery did not restore pre-save state")
	}

	// Save command default is "draft save".
	f5 := newTestFixture(t)
	d5 := NewDraft(f5.svc)
	d5.Set(f5.rootPath, []byte(strings.Replace(f5.rootText, `"info"`, `"warn"`, 1)))
	saveID, err := d5.Save(ctx, ApplyOptions{})
	if err != nil {
		t.Fatalf("Save default command: %v", err)
	}
	backups, _ = f5.svc.Backups(ctx)
	if len(backups) != 1 || backups[0].ID != saveID {
		t.Fatalf("backups = %+v", backups)
	}
	rawManifest, err := os.ReadFile(filepath.Join(backups[0].Path, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest BackupManifest
	if err := json.Unmarshal(rawManifest, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Command != "draft save" {
		t.Fatalf("manifest command = %q", manifest.Command)
	}
}
