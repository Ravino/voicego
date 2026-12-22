package configedit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	enginehost "voicego/internal/plugin"
	"voicego/internal/tomlspan"
)

func writeManifest(t *testing.T, f *testFixture, id string, m *BackupManifest) string {
	t.Helper()
	dir := filepath.Join(f.paths.BackupsCTLDir(), id)
	testMkdir(t, dir, 0o700)
	if m.SchemaVersion == 0 {
		m.SchemaVersion = 1
	}
	if m.ID == "" {
		m.ID = id
	}
	if m.CreatedAt == "" {
		m.CreatedAt = "2026-12-22T10:00:00Z"
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	testWrite(t, filepath.Join(dir, "manifest.json"), b, 0o600)
	return dir
}

func TestRevertBasicDefaultAndMode(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	applyID := f.apply(Edit{Selector: "server.log_level", Value: "debug"})
	if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
		t.Fatal("apply did not update root")
	}

	// Dry run validates and writes nothing.
	if id, err := f.svc.Revert(ctx, applyID, ApplyOptions{DryRun: true}); err != nil || id != "" {
		t.Fatalf("Revert dry-run = %q, %v", id, err)
	}
	if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
		t.Fatal("dry-run revert modified root")
	}
	backups, err := f.svc.Backups(ctx)
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups after dry-run = %+v, %v", backups, err)
	}

	// Explicit backup restores pre-image and creates a new backup.
	revertID, err := f.svc.Revert(ctx, applyID, ApplyOptions{Command: "voicego ctl revert"})
	if err != nil || revertID == "" || revertID == applyID {
		t.Fatalf("Revert = %q, %v", revertID, err)
	}
	if string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatalf("revert did not restore root: %q", testRead(t, f.rootPath))
	}
	if fileMode(t, f.rootPath) != 0o600 {
		t.Fatalf("revert root mode = %04o", fileMode(t, f.rootPath))
	}
	backups, err = f.svc.Backups(ctx)
	if err != nil || len(backups) != 2 {
		t.Fatalf("backups after revert = %+v, %v", backups, err)
	}
	if backups[0].ID != revertID || backups[0].Command != "voicego ctl revert" {
		t.Fatalf("newest backup = %+v", backups[0])
	}
	if backups[1].ID != applyID {
		t.Fatalf("older backup = %+v", backups[1])
	}

	// Empty backup selects latest (the revert backup with debug pre-image).
	latestID, err := f.svc.Revert(ctx, "", ApplyOptions{})
	if err != nil || latestID == "" {
		t.Fatalf("Revert latest = %q, %v", latestID, err)
	}
	if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
		t.Fatal("latest revert did not restore debug state")
	}

	// Mode restoration from a backup entry.
	f2 := newTestFixture(t)
	testWrite(t, f2.enginePath, []byte("voice = \"en\"\n"), 0o640)
	f2.setEngineResolvers(map[string]EngineMetadata{
		"alpha": {Found: true, HasSchema: true, SchemaVersion: 1, Schema: pluginSchema(
			enginehost.PluginConfigField{Key: "voice", Type: "string"},
		)},
	})
	cs := f2.plan(Edit{Selector: "engine.alpha.voice", Value: "de"})
	id, err := f2.svc.Apply(ctx, cs, ApplyOptions{})
	if err != nil {
		t.Fatalf("Apply engine config: %v", err)
	}
	if fileMode(t, f2.enginePath) != 0o640 {
		t.Fatalf("apply changed mode to %04o", fileMode(t, f2.enginePath))
	}
	if _, err := f2.svc.Revert(ctx, id, ApplyOptions{}); err != nil {
		t.Fatalf("Revert engine config: %v", err)
	}
	if got := string(testRead(t, f2.enginePath)); got != "voice = \"en\"\n" {
		t.Fatalf("restored engine config = %q", got)
	}
	if fileMode(t, f2.enginePath) != 0o640 {
		t.Fatalf("restored mode = %04o", fileMode(t, f2.enginePath))
	}
}

func TestRevertCreationDeletionAndForce(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// New file creation revert deletes the created file.
	newPath := filepath.Join(f.base, "created", "file.toml")
	cs := f.plan(Edit{Op: OpSeedFile, Path: newPath, Content: []byte("a = 1\n")})
	createID, err := f.svc.Apply(ctx, cs, ApplyOptions{})
	if err != nil {
		t.Fatalf("Apply seed: %v", err)
	}
	if !exists(newPath) {
		t.Fatal("seed file not created")
	}
	if _, err := f.svc.Revert(ctx, createID, ApplyOptions{}); err != nil {
		t.Fatalf("Revert seed: %v", err)
	}
	if exists(newPath) {
		t.Fatal("revert did not delete created file")
	}

	// Deleted file revert restores contents and pre-mode.
	f2 := newTestFixture(t)
	delPath := filepath.Join(f2.base, "vanish.toml")
	delText := []byte("# vanish\nx = 1\n")
	testWrite(t, delPath, delText, 0o640)
	delCS := &ChangeSet{
		ID:        "del-tx-1",
		CreatedAt: time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC),
		Files: []FileChange{{
			LogicalPath: delPath, ResolvedPath: delPath, Existed: true,
			Mode: 0o640, Before: delText, Delete: true,
		}},
	}
	delID, err := f2.svc.Apply(ctx, delCS, ApplyOptions{})
	if err != nil {
		t.Fatalf("Apply delete: %v", err)
	}
	if exists(delPath) {
		t.Fatal("delete apply did not remove file")
	}
	if _, err := f2.svc.Revert(ctx, delID, ApplyOptions{}); err != nil {
		t.Fatalf("revert deleted file: %v", err)
	}
	if got := string(testRead(t, delPath)); got != string(delText) {
		t.Fatalf("restored deleted file = %q", got)
	}
	if fileMode(t, delPath) != 0o640 {
		t.Fatalf("restored deleted mode = %04o", fileMode(t, delPath))
	}

	// A missing target whose backup post-state existed is refused without
	// force and restored with force.
	fMissing := newTestFixture(t)
	missingID := fMissing.apply(Edit{Selector: "server.log_level", Value: "debug"})
	if err := os.Remove(fMissing.rootPath); err != nil {
		t.Fatal(err)
	}
	_, err = fMissing.svc.Revert(ctx, missingID, ApplyOptions{})
	wantExit(t, err, ExitValidation)
	wantErrContains(t, err, "is missing; validation failed")
	if _, err := fMissing.svc.Revert(ctx, missingID, ApplyOptions{Force: true}); err != nil {
		t.Fatalf("force revert missing: %v", err)
	}
	if string(testRead(t, fMissing.rootPath)) != fMissing.rootText {
		t.Fatal("force revert did not restore missing target")
	}

	// Changed target: conflict without force, force overwrites; unsafe mode
	// and symlink redirects are refused even with force.
	f3 := newTestFixture(t)
	applyID := f3.apply(Edit{Selector: "server.log_level", Value: "debug"})
	modified := strings.Replace(f3.rootText, `"info"`, `"warn"`, 1)
	testWrite(t, f3.rootPath, []byte(modified), 0o600)
	_, err = f3.svc.Revert(ctx, applyID, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "changed since backup")
	if _, err := f3.svc.Revert(ctx, applyID, ApplyOptions{Force: true}); err != nil {
		t.Fatalf("force revert: %v", err)
	}
	if string(testRead(t, f3.rootPath)) != f3.rootText {
		t.Fatal("force revert did not restore pre-image")
	}

	// Force is a no-op when the target already equals the pre-image.
	f4 := newTestFixture(t)
	id := f4.apply(Edit{Selector: "server.log_level", Value: "debug"})
	testWrite(t, f4.rootPath, []byte(f4.rootText), 0o600)
	beforeBackups, _ := f4.svc.Backups(ctx)
	gotID, err := f4.svc.Revert(ctx, id, ApplyOptions{Force: true})
	if err != nil || gotID != "" {
		t.Fatalf("force no-op revert = %q, %v", gotID, err)
	}
	afterBackups, _ := f4.svc.Backups(ctx)
	if len(afterBackups) != len(beforeBackups) {
		t.Fatalf("no-op revert created backup: %d -> %d", len(beforeBackups), len(afterBackups))
	}

	// Unsafe modes are refused even with force.
	f5 := newTestFixture(t)
	id5 := f5.apply(Edit{Selector: "server.log_level", Value: "debug"})
	if err := os.Chmod(f5.rootPath, 0o666); err != nil {
		t.Fatal(err)
	}
	_, err = f5.svc.Revert(ctx, id5, ApplyOptions{Force: true})
	wantExit(t, err, ExitValidation)
	wantErrContains(t, err, "unsafe mode")

	// A symlink redirect at the recorded resolved path is refused even with force.
	f6 := newTestFixture(t)
	id6 := f6.apply(Edit{Selector: "server.log_level", Value: "debug"})
	other := filepath.Join(f6.base, "redirect.toml")
	testWrite(t, other, []byte(f6.rootText), 0o600)
	if err := os.Remove(f6.rootPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, f6.rootPath); err != nil {
		t.Fatal(err)
	}
	_, err = f6.svc.Revert(ctx, id6, ApplyOptions{Force: true})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "resolves to")
	if string(testRead(t, other)) != f6.rootText {
		t.Fatal("revert wrote to symlink target")
	}
}

func TestRevertBackupErrorsAndValidation(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// No backups.
	_, err := f.svc.Revert(ctx, "", ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "no backups available")

	// Invalid and unknown IDs.
	for _, id := range []string{"../bad", "missing"} {
		_, err = f.svc.Revert(ctx, id, ApplyOptions{})
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "unknown backup id")
	}

	// Symlink backup directory.
	outside := filepath.Join(f.base, "outside")
	testMkdir(t, outside, 0o700)
	testMkdir(t, f.paths.BackupsCTLDir(), 0o700)
	if err := os.Symlink(outside, filepath.Join(f.paths.BackupsCTLDir(), "linkbak")); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.Revert(ctx, "linkbak", ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "unknown or unsafe backup id")

	// Corrupt manifest and empty entries.
	badDir := filepath.Join(f.paths.BackupsCTLDir(), "badjson")
	testMkdir(t, badDir, 0o700)
	testWrite(t, filepath.Join(badDir, "manifest.json"), []byte("{bad"), 0o600)
	_, err = f.svc.Revert(ctx, "badjson", ApplyOptions{})
	wantExit(t, err, ExitValidation)
	wantErrContains(t, err, "invalid backup manifest")

	writeManifest(t, f, "empty", &BackupManifest{})
	_, err = f.svc.Revert(ctx, "empty", ApplyOptions{})
	wantExit(t, err, ExitValidation)
	wantErrContains(t, err, "has no file entries")

	// Unsafe entries in manifests.
	curHash := tomlspan.SHA256Hex([]byte(f.rootText))
	entryCases := []struct {
		name    string
		entry   JournalEntry
		backup  []byte
		backupM os.FileMode
		msg     string
		skipPre bool
	}{
		{name: "relative path", entry: JournalEntry{ResolvedPath: "rel", Existed: true, Mode: "0600", PreSHA256: curHash, BackupFile: "files/0"}, backup: []byte(f.rootText), backupM: 0o600, msg: "unsafe resolved path"},
		{name: "noncanonical path", entry: JournalEntry{ResolvedPath: "/a/../b", Existed: true, Mode: "0600", PreSHA256: curHash, BackupFile: "files/0"}, backup: []byte(f.rootText), backupM: 0o600, msg: "unsafe resolved path"},
		{name: "invalid mode", entry: JournalEntry{ResolvedPath: f.rootPath, Existed: true, Mode: "notmode", PreSHA256: curHash, BackupFile: "files/0"}, backup: []byte(f.rootText), backupM: 0o600, msg: "invalid mode"},
		{name: "preimage missing", entry: JournalEntry{ResolvedPath: f.rootPath, Existed: true, Mode: "0600", PreSHA256: curHash, BackupFile: "files/0"}, backupM: 0o600, msg: "preimage invalid", skipPre: true},
		{name: "preimage bad mode", entry: JournalEntry{ResolvedPath: f.rootPath, Existed: true, Mode: "0600", PreSHA256: curHash, BackupFile: "files/0"}, backup: []byte(f.rootText), backupM: 0o644, msg: "preimage invalid"},
		{name: "preimage hash mismatch", entry: JournalEntry{ResolvedPath: f.rootPath, Existed: true, Mode: "0600", PreSHA256: tomlspan.SHA256Hex([]byte("other")), BackupFile: "files/0"}, backup: []byte(f.rootText), backupM: 0o600, msg: "preimage invalid"},
	}
	for _, tc := range entryCases {
		t.Run(tc.name, func(t *testing.T) {
			id := "m-" + strings.ReplaceAll(tc.name, " ", "-")
			dir := writeManifest(t, f, id, &BackupManifest{Entries: []JournalEntry{tc.entry}})
			if !tc.skipPre {
				testWrite(t, filepath.Join(dir, "files", "0"), tc.backup, tc.backupM)
			}
			_, err := f.svc.Revert(ctx, id, ApplyOptions{Force: true})
			wantExit(t, err, ExitValidation)
			wantErrContains(t, err, tc.msg)
		})
	}

	// Duplicate resolved paths.
	dupEntry := JournalEntry{ResolvedPath: f.rootPath, LogicalPath: f.rootPath, Existed: true, Mode: "0600", PreSHA256: curHash, BackupFile: "files/0"}
	dupDir := writeManifest(t, f, "mdup", &BackupManifest{Entries: []JournalEntry{dupEntry, dupEntry}})
	testWrite(t, filepath.Join(dupDir, "files", "0"), []byte(f.rootText), 0o600)
	_, err = f.svc.Revert(ctx, "mdup", ApplyOptions{Force: true})
	wantExit(t, err, ExitValidation)
	wantErrContains(t, err, "duplicate resolved path")

	// Invalid candidate config fails validation during revert apply.
	f2 := newTestFixture(t)
	badPre := []byte(strings.Replace(f2.rootText, `log_level = "info"`, `log_level = "loud"`, 1))
	postHash := tomlspan.SHA256Hex([]byte(f2.rootText))
	invDir := writeManifest(t, f2, "invalid-candidate", &BackupManifest{Entries: []JournalEntry{{
		LogicalPath: f2.rootPath, ResolvedPath: f2.rootPath, Existed: true,
		Mode: "0600", PreSHA256: tomlspan.SHA256Hex(badPre), PostSHA256: postHash,
		BackupFile: "files/0",
	}}})
	testWrite(t, filepath.Join(invDir, "files", "0"), badPre, 0o600)
	_, err = f2.svc.Revert(ctx, "invalid-candidate", ApplyOptions{})
	wantExit(t, err, ExitValidation)
	wantErrContains(t, err, "validation failed")
	if string(testRead(t, f2.rootPath)) != f2.rootText {
		t.Fatal("invalid revert candidate modified root")
	}
}

func TestRevertNoOpAndMultiFileOrder(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	// A manifest whose pre and post hashes are equal is a no-op.
	pre := tomlspan.SHA256Hex([]byte(f.rootText))
	dir := writeManifest(t, f, "same", &BackupManifest{Entries: []JournalEntry{{
		LogicalPath: f.rootPath, ResolvedPath: f.rootPath, Existed: true,
		Mode: "0600", PreSHA256: pre, PostSHA256: pre, BackupFile: "files/0",
	}}})
	testWrite(t, filepath.Join(dir, "files", "0"), []byte(f.rootText), 0o600)
	id, err := f.svc.Revert(ctx, "same", ApplyOptions{})
	if err != nil || id != "" {
		t.Fatalf("same pre/post revert = %q, %v", id, err)
	}

	// Multi-file backup: revert writes non-root first and root last.
	cs := f.plan(
		Edit{Selector: "server.log_level", Value: "debug"},
		Edit{Selector: "endpoint.null.custom", Value: 1},
	)
	applyID, err := f.svc.Apply(ctx, cs, ApplyOptions{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	f.svc.Failpoint = crashAt(StepAfterRenames)
	_, err = f.svc.Revert(ctx, applyID, ApplyOptions{})
	if !errors.Is(err, ErrSimulatedCrash) {
		t.Fatalf("revert crash error = %v", err)
	}
	j, err := readJournalFile(f.paths.CTLJournal())
	if err != nil {
		t.Fatalf("journal: %v", err)
	}
	if len(j.Entries) != 2 || j.Entries[len(j.Entries)-1].ResolvedPath != f.rootPath {
		t.Fatalf("revert journal order = %+v", j.Entries)
	}
	f.svc.Failpoint = nil
	if _, err := f.svc.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
		t.Fatal("rollback of interrupted revert did not restore post-state")
	}
}

func TestRevertLockPluginAndContext(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	applyID := f.apply(Edit{Selector: "server.log_level", Value: "debug"})

	var nilSvc *Service
	_, err := nilSvc.Revert(ctx, applyID, ApplyOptions{})
	wantExit(t, err, ExitOperational)
	_, err = nilSvc.RevertLocked(ctx, applyID, ApplyOptions{})
	wantExit(t, err, ExitOperational)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = f.svc.Revert(cancelled, applyID, ApplyOptions{})
	wantExit(t, err, ExitOperational)
	wantErrContains(t, err, "context")

	// Lock is held: Revert waits/fails with conflict.
	lock, err := AcquireLock(f.paths.MutationLock(), 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.Revert(ctx, applyID, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	lock.Release()

	// Pending plugin journal blocks Revert unless skipped or already locked.
	testMkdir(t, f.paths.StateDir(), 0o700)
	testWrite(t, f.paths.PluginJournal(), []byte("{}\n"), 0o600)
	_, err = f.svc.Revert(ctx, applyID, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "pending plugin transaction journal")

	// RevertLocked skips plugin reconciliation and works without the lock.
	got, err := f.svc.RevertLocked(ctx, applyID, ApplyOptions{})
	if err != nil || got == "" {
		t.Fatalf("RevertLocked = %q, %v", got, err)
	}
	if string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatal("RevertLocked did not restore")
	}

	// Apply again and verify SkipPluginReconcile allows Revert.
	cs2 := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	applyID2, err := f.applyOpts(cs2, ApplyOptions{SkipPluginReconcile: true})
	if err != nil {
		t.Fatalf("Apply SkipPluginReconcile: %v", err)
	}
	if _, err := f.svc.Revert(ctx, applyID2, ApplyOptions{SkipPluginReconcile: true}); err != nil {
		t.Fatalf("Revert SkipPluginReconcile: %v", err)
	}
	if string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatal("skip-plugin revert did not restore")
	}
}
