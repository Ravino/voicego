package configedit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"voicego/internal/tomlspan"
)

func listStateDir(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func tempsInDir(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var names []string
	for _, e := range ents {
		if isVoicegoTempName(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestApplyDryRunPreconditionAndValidation(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	id, err := f.applyOpts(cs, ApplyOptions{DryRun: true})
	if err != nil || id != "" {
		t.Fatalf("DryRun = %q, %v", id, err)
	}
	if string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatal("DryRun modified root")
	}
	if exists(f.paths.CTLJournal()) || len(listStateDir(t, f.paths.BackupsCTLDir())) != 0 {
		t.Fatal("DryRun left journal or backup")
	}

	// Content drift is a conflict.
	drifted := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	testWrite(t, f.rootPath, []byte(strings.Replace(f.rootText, `"info"`, `"warn"`, 1)), 0o600)
	_, err = f.applyOpts(drifted, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "config changed since validation")
	f.resetFiles()

	// Mode drift is a conflict.
	modeCS := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	if err := os.Chmod(f.rootPath, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = f.applyOpts(modeCS, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "mode changed since validation")
	f.resetFiles()

	// Disappearing target is a conflict.
	existCS := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	if err := os.Remove(f.rootPath); err != nil {
		t.Fatal(err)
	}
	_, err = f.applyOpts(existCS, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "existence changed since validation")
	f.resetFiles()

	// Replacing the target with a symlink is rejected as unsafe.
	linkCS := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	target := filepath.Join(f.base, "elsewhere.toml")
	testWrite(t, target, []byte(f.rootText), 0o600)
	if err := os.Remove(f.rootPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.rootPath); err != nil {
		t.Fatal(err)
	}
	_, err = f.applyOpts(linkCS, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "resolved path changed")
	_ = os.Remove(f.rootPath)
	f.resetFiles()

	// A valid apply creates a backup and consumes the journal.
	okCS := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	id, err = f.applyOpts(okCS, ApplyOptions{Command: "voicego ctl config set"})
	if err != nil || id == "" {
		t.Fatalf("Apply = %q, %v", id, err)
	}
	if exists(f.paths.CTLJournal()) {
		t.Fatal("journal left after successful apply")
	}
	backups, err := f.svc.Backups(ctx)
	if err != nil || len(backups) != 1 || backups[0].ID != id || backups[0].Command != "voicego ctl config set" {
		t.Fatalf("Backups = %+v, %v", backups, err)
	}
	if !strings.Contains(string(testRead(t, f.rootPath)), `log_level = "debug"`) {
		t.Fatal("root not updated")
	}

	// Reusing a transaction id conflicts.
	dup := f.plan(Edit{Selector: "server.log_level", Value: "warn"})
	dup.ID = id
	_, err = f.applyOpts(dup, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "transaction id already used")
	if string(testRead(t, f.rootPath)) == string(testRead(t, f.rootPath)) {
		// Root must still be the debug config after the conflict.
		if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
			t.Fatal("conflicting apply changed root")
		}
	}
}

func TestPrepareChangeSetValidation(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	valid := func() *ChangeSet {
		return &ChangeSet{
			ID: "tx-1",
			Files: []FileChange{{
				LogicalPath:  f.rootPath,
				ResolvedPath: f.rootPath,
				Existed:      true,
				Mode:         0o600,
				Before:       []byte(f.rootText),
				After:        []byte(f.rootText),
				AfterExists:  true,
			}},
		}
	}
	cases := []struct {
		name string
		mut  func(*ChangeSet)
		exit int
		msg  string
	}{
		{"nil change set", nil, ExitValidation, "nil change set"},
		{"empty id", func(cs *ChangeSet) { cs.ID = "" }, ExitValidation, "no transaction id"},
		{"invalid id", func(cs *ChangeSet) { cs.ID = "../bad" }, ExitValidation, "invalid transaction/backup id"},
		{"missing paths", func(cs *ChangeSet) { cs.Files[0].LogicalPath = ""; cs.Files[0].ResolvedPath = "" }, ExitValidation, "missing logical or resolved"},
		{"relative", func(cs *ChangeSet) { cs.Files[0].ResolvedPath = "rel.toml" }, ExitValidation, "absolute"},
		{"noncanonical", func(cs *ChangeSet) { cs.Files[0].ResolvedPath = "/a/../b.toml" }, ExitValidation, "non-canonical"},
		{"root path", func(cs *ChangeSet) { cs.Files[0].LogicalPath = "/" }, ExitValidation, "non-canonical"},
		{"duplicate resolved", func(cs *ChangeSet) { cs.Files = append(cs.Files, cs.Files[0]) }, ExitValidation, "duplicate target path"},
		{"unsafe target mode", func(cs *ChangeSet) { cs.Files[0].Mode = 0o666 }, ExitConflict, "unsafe target mode"},
		{"unsafe write mode", func(cs *ChangeSet) { cs.Files[0].WriteMode = 0o664 }, ExitConflict, "unsafe write mode"},
		{"delete with after", func(cs *ChangeSet) { cs.Files[0].Delete = true }, ExitValidation, "also has after bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "nil change set" {
				_, err := f.svc.Apply(ctx, nil, ApplyOptions{})
				wantExit(t, err, tc.exit)
				wantErrContains(t, err, tc.msg)
				return
			}
			cs := valid()
			tc.mut(cs)
			_, err := f.svc.Apply(ctx, cs, ApplyOptions{})
			wantExit(t, err, tc.exit)
			wantErrContains(t, err, tc.msg)
		})
	}
	if string(testRead(t, f.rootPath)) != f.rootText {
		t.Fatal("invalid change sets modified root")
	}
}

func TestApplyFailpointsAndRecovery(t *testing.T) {
	ctx := context.Background()

	t.Run("before-backup", func(t *testing.T) {
		f := newTestFixture(t)
		f.svc.Failpoint = failAt(StepBeforeBackup)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		_, err := f.applyOpts(cs, ApplyOptions{})
		wantExit(t, err, ExitOperational)
		wantErrContains(t, err, "before backup")
		if exists(f.paths.CTLJournal()) || exists(f.paths.BackupsCTLDir()) {
			t.Fatal("failpoint before backup left state")
		}
		if string(testRead(t, f.rootPath)) != f.rootText {
			t.Fatal("root changed before backup failpoint")
		}

		f.svc.Failpoint = crashAt(StepBeforeBackup)
		_, err = f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		events, err := f.svc.Reconcile(ctx)
		if err != nil || len(events) != 0 {
			t.Fatalf("Reconcile = %+v, %v", events, err)
		}
	})

	t.Run("after-backup", func(t *testing.T) {
		f := newTestFixture(t)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		f.svc.Failpoint = failAt(StepAfterBackup)
		_, err := f.applyOpts(cs, ApplyOptions{})
		wantExit(t, err, ExitOperational)
		wantErrContains(t, err, "after backup")
		if entries := listStateDir(t, f.paths.BackupsCTLDir()); len(entries) != 0 {
			t.Fatalf("non-simulated after-backup left backups: %v", entries)
		}
		f.svc.Failpoint = crashAt(StepAfterBackup)
		_, err = f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		if entries := listStateDir(t, f.paths.BackupsCTLDir()); len(entries) != 1 {
			t.Fatalf("crash after-backup backups = %v", entries)
		}
		if string(testRead(t, f.rootPath)) != f.rootText {
			t.Fatal("root changed at after-backup crash")
		}
		events, err := f.svc.Reconcile(ctx)
		if err != nil || len(events) != 0 {
			t.Fatalf("Reconcile = %+v, %v", events, err)
		}
	})

	t.Run("after-temps-cleans-parents", func(t *testing.T) {
		f := newTestFixture(t)
		newPath := filepath.Join(f.base, "new", "nested", "seed.toml")
		cs := f.plan(Edit{Op: OpSeedFile, Path: newPath, Content: []byte("a = 1\n")})
		f.svc.Failpoint = failAt(StepAfterTemps)
		_, err := f.applyOpts(cs, ApplyOptions{})
		if err == nil {
			t.Fatal("expected failpoint error")
		}
		if tempsInDir(t, filepath.Dir(newPath)) != nil {
			t.Fatal("temp left after non-simulated after-temps")
		}
		if exists(filepath.Join(f.base, "new")) {
			t.Fatal("created parent directories not cleaned")
		}
		if entries := listStateDir(t, f.paths.BackupsCTLDir()); len(entries) != 0 {
			t.Fatalf("backup left after non-simulated after-temps: %v", entries)
		}

		f2 := newTestFixture(t)
		cs2 := f2.plan(Edit{Selector: "server.log_level", Value: "debug"})
		f2.svc.Failpoint = crashAt(StepAfterTemps)
		_, err = f2.applyOpts(cs2, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		confDir := filepath.Dir(f2.rootPath)
		if temps := tempsInDir(t, confDir); len(temps) == 0 {
			t.Fatal("no temp left by after-temps crash")
		}
		events, err := f2.svc.Reconcile(ctx)
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if len(tempsInDir(t, confDir)) != 0 {
			t.Fatal("orphan temp not cleaned")
		}
		found := false
		for _, ev := range events {
			if ev.Action == "removed-temp" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing removed-temp event: %+v", events)
		}
	})

	t.Run("after-journal-prepared-rollback", func(t *testing.T) {
		f := newTestFixture(t)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"}, Edit{Selector: "endpoint.null.custom", Value: 1})
		f.svc.Failpoint = crashAt(StepAfterJournalPrepared)
		_, err := f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		if !exists(f.paths.CTLJournal()) {
			t.Fatal("PREPARED journal missing after crash")
		}
		j, err := readJournalFile(f.paths.CTLJournal())
		if err != nil || j.State != JournalPrepared {
			t.Fatalf("journal = %+v, %v", j, err)
		}
		if string(testRead(t, f.rootPath)) != f.rootText || string(testRead(t, f.outPath)) != f.outText {
			t.Fatal("targets changed before rename")
		}
		events, err := f.svc.Reconcile(ctx)
		if err != nil || len(events) == 0 || events[0].Action != "rolled-back" || events[0].ID != cs.ID {
			t.Fatalf("Reconcile = %+v, %v", events, err)
		}
		if exists(f.paths.CTLJournal()) {
			t.Fatal("journal not removed after rollback")
		}
		if temps := tempsInDir(t, filepath.Dir(f.rootPath)); len(temps) != 0 {
			t.Fatalf("temps left after rollback: %v", temps)
		}
		if string(testRead(t, f.rootPath)) != f.rootText {
			t.Fatal("root changed during prepared rollback")
		}
		// Backup is kept by Reconcile for rollback evidence.
		if _, err := os.Stat(filepath.Join(f.paths.BackupsCTLDir(), cs.ID)); err != nil {
			t.Fatalf("backup not kept: %v", err)
		}

		// Non-simulated failure at the same stage rolls back and cleans up.
		f.resetFiles()
		f.svc.Failpoint = failAt(StepAfterJournalPrepared)
		cs = f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		_, err = f.applyOpts(cs, ApplyOptions{})
		if err == nil {
			t.Fatal("expected failure")
		}
		if exists(f.paths.CTLJournal()) {
			t.Fatal("journal left after inline rollback")
		}
		if string(testRead(t, f.rootPath)) != f.rootText {
			t.Fatal("root changed after inline rollback")
		}
	})

	t.Run("per-file-before-and-after-rename", func(t *testing.T) {
		f := newTestFixture(t)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"}, Edit{Selector: "endpoint.null.custom", Value: 1})
		if len(cs.Files) != 2 || cs.Files[len(cs.Files)-1].ResolvedPath != f.rootPath {
			t.Fatalf("expected root last, got %+v", cs.Files)
		}
		first := cs.Files[0].ResolvedPath
		second := cs.Files[1].ResolvedPath

		f.svc.Failpoint = crashAt("before-rename:" + second)
		_, err := f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		if string(testRead(t, first)) == f.outText || string(testRead(t, second)) != f.rootText {
			t.Fatal("expected first file renamed and root untouched")
		}
		events, err := f.svc.Reconcile(ctx)
		if err != nil || len(events) == 0 || events[0].Action != "rolled-back" {
			t.Fatalf("Reconcile = %+v, %v", events, err)
		}
		if string(testRead(t, first)) != f.outText || string(testRead(t, second)) != f.rootText {
			t.Fatal("rollback did not restore first file")
		}

		// Per-file after-rename crash with inline rollback on non-simulated error.
		f.resetFiles()
		cs = f.plan(Edit{Selector: "server.log_level", Value: "debug"}, Edit{Selector: "endpoint.null.custom", Value: 1})
		first = cs.Files[0].ResolvedPath
		second = cs.Files[1].ResolvedPath
		f.svc.Failpoint = crashAt("after-rename:" + first)
		_, err = f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		if string(testRead(t, first)) == f.outText {
			t.Fatal("first file not renamed at crash")
		}
		if _, err := f.svc.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if string(testRead(t, first)) != f.outText {
			t.Fatal("after-rename rollback did not restore")
		}

		f.resetFiles()
		cs = f.plan(Edit{Selector: "server.log_level", Value: "debug"}, Edit{Selector: "endpoint.null.custom", Value: 1})
		first = cs.Files[0].ResolvedPath
		second = cs.Files[1].ResolvedPath
		f.svc.Failpoint = failAt("after-rename:" + first)
		_, err = f.applyOpts(cs, ApplyOptions{})
		if err == nil {
			t.Fatal("expected failure")
		}
		if exists(f.paths.CTLJournal()) {
			t.Fatal("journal left after inline per-file rollback")
		}
		if string(testRead(t, first)) != f.outText || string(testRead(t, second)) != f.rootText {
			t.Fatal("inline per-file rollback failed")
		}
	})

	t.Run("after-renames-rollback-restores-and-removes-created", func(t *testing.T) {
		f := newTestFixture(t)
		newPath := filepath.Join(filepath.Dir(f.rootPath), "created.toml")
		delPath := filepath.Join(filepath.Dir(f.rootPath), "deleted.toml")
		delText := []byte("# old scratch file\nx = 1\n")
		testWrite(t, delPath, delText, 0o640)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		cs.Files = append(cs.Files,
			FileChange{LogicalPath: newPath, ResolvedPath: newPath, Existed: false, Mode: 0o600, After: []byte("a = 1\n"), AfterExists: true},
			FileChange{LogicalPath: delPath, ResolvedPath: delPath, Existed: true, Mode: 0o640, Before: delText, Delete: true},
		)
		f.svc.Failpoint = crashAt(StepAfterRenames)
		_, err := f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		if !exists(newPath) || exists(delPath) {
			t.Fatal("crash after renames did not create/delete targets")
		}
		if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
			t.Fatal("root not updated at after-renames crash")
		}
		events, err := f.svc.Reconcile(ctx)
		if err != nil || len(events) == 0 || events[0].Action != "rolled-back" {
			t.Fatalf("Reconcile = %+v, %v", events, err)
		}
		if exists(newPath) {
			t.Fatal("rollback did not remove created file")
		}
		if got := string(testRead(t, delPath)); got != string(delText) {
			t.Fatalf("rollback deleted file = %q", got)
		}
		if fileMode(t, delPath) != 0o640 {
			t.Fatalf("rollback mode = %04o", fileMode(t, delPath))
		}
		if string(testRead(t, f.rootPath)) != f.rootText {
			t.Fatal("rollback did not restore root")
		}
	})

	t.Run("after-journal-committed", func(t *testing.T) {
		f := newTestFixture(t)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		f.svc.Failpoint = crashAt(StepAfterJournalCommitted)
		_, err := f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		j, err := readJournalFile(f.paths.CTLJournal())
		if err != nil || j.State != JournalCommitted {
			t.Fatalf("journal = %+v, %v", j, err)
		}
		events, err := f.svc.Reconcile(ctx)
		if err != nil || len(events) == 0 || events[0].Action != "committed" || events[0].ID != cs.ID {
			t.Fatalf("Reconcile = %+v, %v", events, err)
		}
		if exists(f.paths.CTLJournal()) {
			t.Fatal("COMMITTED journal not removed")
		}
		if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
			t.Fatal("committed target was rolled back")
		}
	})

	t.Run("after-journal-removed", func(t *testing.T) {
		f := newTestFixture(t)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		f.svc.Failpoint = crashAt(StepAfterJournalRemoved)
		id, err := f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) || id != cs.ID {
			t.Fatalf("Apply = %q, %v", id, err)
		}
		if exists(f.paths.CTLJournal()) {
			t.Fatal("journal exists after after-journal-removed crash")
		}
		if !strings.Contains(string(testRead(t, f.rootPath)), `"debug"`) {
			t.Fatal("target not committed")
		}
		events, err := f.svc.Reconcile(ctx)
		if err != nil || len(events) != 0 {
			t.Fatalf("Reconcile = %+v, %v", events, err)
		}
	})

	t.Run("rollback-failpoint-keeps-journal", func(t *testing.T) {
		f := newTestFixture(t)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		f.svc.Failpoint = func(step string) error {
			switch step {
			case "after-rename:" + f.rootPath:
				return errors.New("injected rename failure")
			case StepRollback:
				return errors.New("injected rollback failure")
			}
			return nil
		}
		_, err := f.applyOpts(cs, ApplyOptions{})
		wantExit(t, err, ExitOperational)
		wantErrContains(t, err, "rollback failed")
		if !exists(f.paths.CTLJournal()) {
			t.Fatal("journal not kept after rollback failure")
		}
		if _, err := os.Stat(filepath.Join(f.paths.BackupsCTLDir(), cs.ID)); err != nil {
			t.Fatalf("backup not kept: %v", err)
		}
		f.svc.Failpoint = nil
		if _, err := f.svc.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile after rollback failure: %v", err)
		}
		if string(testRead(t, f.rootPath)) != f.rootText {
			t.Fatal("root not restored by recovery")
		}

		f.resetFiles()
		cs = f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		f.svc.Failpoint = func(step string) error {
			switch step {
			case "after-rename:" + f.rootPath:
				return errors.New("injected rename failure")
			case StepRollback:
				return ErrSimulatedCrash
			}
			return nil
		}
		_, err = f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("rollback crash error = %v", err)
		}
		if !exists(f.paths.CTLJournal()) {
			t.Fatal("journal removed on simulated rollback crash")
		}
	})

	t.Run("rollback-conflict-leaves-journal", func(t *testing.T) {
		f := newTestFixture(t)
		cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
		f.svc.Failpoint = crashAt(StepAfterRenames)
		_, err := f.applyOpts(cs, ApplyOptions{})
		if !errors.Is(err, ErrSimulatedCrash) {
			t.Fatalf("crash error = %v", err)
		}
		unknown := "log_level = \"unknown\"\n"
		testWrite(t, f.rootPath, []byte(unknown), 0o600)
		_, err = f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "conflicts with current files")
		if !exists(f.paths.CTLJournal()) {
			t.Fatal("journal removed after conflict")
		}
		if string(testRead(t, f.rootPath)) != unknown {
			t.Fatal("conflicting target was modified")
		}
	})
}

func TestApplyFailpointAfterJournalRemovedNonSimulated(t *testing.T) {
	f := newTestFixture(t)
	cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	f.svc.Failpoint = failAt(StepAfterJournalRemoved)
	id, err := f.applyOpts(cs, ApplyOptions{})
	wantExit(t, err, ExitOperational)
	wantErrContains(t, err, "after journal removed")
	if id != cs.ID {
		t.Fatalf("id = %q, want %q", id, cs.ID)
	}
	if exists(f.paths.CTLJournal()) {
		t.Fatal("journal exists after non-simulated after-journal-removed")
	}
}

func TestApplyLockAndContextAndReconcileHooks(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()

	var nilSvc *Service
	_, err := nilSvc.Apply(ctx, &ChangeSet{}, ApplyOptions{})
	wantExit(t, err, ExitOperational)
	_, err = nilSvc.Reconcile(ctx)
	wantExit(t, err, ExitOperational)
	_, err = nilSvc.Backups()
	wantExit(t, err, ExitOperational)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	cs := f.plan(Edit{Selector: "server.log_level", Value: "debug"})
	_, err = f.svc.Apply(cancelled, cs, ApplyOptions{})
	wantExit(t, err, ExitOperational)
	wantErrContains(t, err, "context")
	_, err = f.svc.Reconcile(cancelled)
	wantExit(t, err, ExitOperational)

	// Holding the mutation lock makes Apply conflict.
	lock, err := AcquireLock(f.paths.MutationLock(), 0)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	_, err = f.svc.Apply(ctx, cs, ApplyOptions{})
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "another voicego operation is running")
	// Reconcile also needs the lock.
	_, err = f.svc.Reconcile(ctx)
	wantExit(t, err, ExitConflict)
	lock.Release()

	// Pending plugin journal blocks Reconcile without a reconciler.
	testMkdir(t, f.paths.StateDir(), 0o700)
	testWrite(t, f.paths.PluginJournal(), []byte("{}\n"), 0o600)
	_, err = f.svc.Reconcile(ctx)
	wantExit(t, err, ExitConflict)
	wantErrContains(t, err, "pending plugin transaction journal")

	// Apply with SkipPluginReconcile ignores the plugin journal and does not lock.
	f.svc.PluginReconcile = nil
	cs2 := f.plan(Edit{Selector: "endpoint.null.custom", Value: 2})
	if _, err := f.svc.Apply(ctx, cs2, ApplyOptions{SkipPluginReconcile: true}); err != nil {
		t.Fatalf("Apply SkipPluginReconcile: %v", err)
	}
	// ApplyLocked skips locking and reconciliation of plugin state as well.
	cs3 := f.plan(Edit{Selector: "endpoint.null.custom", Value: 3})
	id, err := f.svc.ApplyLocked(ctx, cs3, ApplyOptions{})
	if err != nil || id == "" {
		t.Fatalf("ApplyLocked = %q, %v", id, err)
	}

	// Plugin reconcile callback runs before ctl recovery and receives locked=true.
	f2 := newTestFixture(t)
	testMkdir(t, f2.paths.StateDir(), 0o700)
	testWrite(t, f2.paths.PluginJournal(), []byte("{}\n"), 0o600)
	// Synthetic committed ctl journal that needs recovery.
	j := &Journal{SchemaVersion: 1, State: JournalCommitted, ID: "txorder", CreatedAt: "2026-12-22T10:00:00Z", BackupDir: filepath.Join(f2.paths.BackupsCTLDir(), "txorder"), Entries: []JournalEntry{}}
	if err := f2.svc.writeJournal(j); err != nil {
		t.Fatal(err)
	}
	var order []string
	var lockedSeen bool
	f2.svc.PluginReconcile = func(ctx context.Context, locked bool) ([]RecoveryEvent, error) {
		lockedSeen = locked
		order = append(order, "plugin")
		return []RecoveryEvent{{Journal: f2.paths.PluginJournal(), Action: "committed", Message: "plugin"}}, nil
	}
	events, err := f2.svc.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile with plugin reconciler: %v", err)
	}
	if !lockedSeen {
		t.Error("PluginReconcile locked=false")
	}
	if len(order) != 1 || len(events) < 2 || events[0].Message != "plugin" || events[1].Action != "committed" {
		t.Fatalf("plugin ordering events = %+v", events)
	}
	if exists(f2.paths.CTLJournal()) {
		t.Fatal("ctl journal not removed")
	}

	// A plugin reconcile error aborts ctl recovery and propagates.
	j.State = JournalCommitted
	if err := f2.svc.writeJournal(j); err != nil {
		t.Fatal(err)
	}
	f2.svc.PluginReconcile = func(ctx context.Context, locked bool) ([]RecoveryEvent, error) {
		return nil, errors.New("plugin recovery failed")
	}
	_, err = f2.svc.Reconcile(ctx)
	wantExit(t, err, ExitOperational)
	wantErrContains(t, err, "plugin recovery failed")
	if !exists(f2.paths.CTLJournal()) {
		t.Fatal("ctl journal removed despite plugin reconcile failure")
	}
	// ReconcileLocked skips the outer lock but still calls the reconciler with locked=true.
	seenLocked := false
	f2.svc.PluginReconcile = func(ctx context.Context, locked bool) ([]RecoveryEvent, error) {
		seenLocked = locked
		return nil, nil
	}
	if _, err := f2.svc.ReconcileLocked(ctx); err != nil {
		t.Fatalf("ReconcileLocked: %v", err)
	}
	if !seenLocked {
		t.Error("ReconcileLocked plugin locked=false")
	}

	// ApplyLocked reconciles ctl state but not the plugin journal.
	f3 := newTestFixture(t)
	testMkdir(t, f3.paths.StateDir(), 0o700)
	testWrite(t, f3.paths.PluginJournal(), []byte("{}\n"), 0o600)
	called := false
	f3.svc.PluginReconcile = func(ctx context.Context, locked bool) ([]RecoveryEvent, error) {
		called = true
		return nil, nil
	}
	cs4 := f3.plan(Edit{Selector: "server.log_level", Value: "debug"})
	if _, err := f3.svc.ApplyLocked(ctx, cs4, ApplyOptions{}); err != nil {
		t.Fatalf("ApplyLocked with plugin journal: %v", err)
	}
	if called {
		t.Error("ApplyLocked called PluginReconcile")
	}
}

func TestReconcileJournalValidationAndTempConflicts(t *testing.T) {
	ctx := context.Background()
	writeRaw := func(t *testing.T, f *testFixture, data []byte) {
		t.Helper()
		testMkdir(t, f.paths.StateDir(), 0o700)
		testWrite(t, f.paths.CTLJournal(), data, 0o600)
	}
	mustJSON := func(t *testing.T, j *Journal) []byte {
		t.Helper()
		b, err := json.Marshal(j)
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}

	t.Run("invalid journal files", func(t *testing.T) {
		f := newTestFixture(t)
		writeRaw(t, f, []byte("{not json"))
		_, err := f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "invalid ctl journal")

		writeRaw(t, f, mustJSON(t, &Journal{SchemaVersion: 2, State: JournalCommitted, ID: "x"}))
		_, err = f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "unsupported journal schema_version")

		writeRaw(t, f, mustJSON(t, &Journal{SchemaVersion: 1, State: "WEIRD", ID: "x"}))
		_, err = f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "invalid journal state")

		writeRaw(t, f, mustJSON(t, &Journal{SchemaVersion: 1, State: JournalCommitted, ID: ""}))
		_, err = f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "missing id")

		// Non-regular journal path.
		if err := os.Remove(f.paths.CTLJournal()); err != nil {
			t.Fatal(err)
		}
		testMkdir(t, f.paths.CTLJournal(), 0o700)
		_, err = f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "not a regular file")
	})

	t.Run("prepared journal validation", func(t *testing.T) {
		f := newTestFixture(t)
		testMkdir(t, f.paths.BackupsCTLDir(), 0o700)
		goodDir := filepath.Join(f.paths.BackupsCTLDir(), "tx1")
		testMkdir(t, goodDir, 0o700)
		base := func() *Journal {
			return &Journal{
				SchemaVersion: 1, State: JournalPrepared, ID: "tx1",
				BackupDir: goodDir,
				Entries:   []JournalEntry{{ResolvedPath: f.rootPath, LogicalPath: f.rootPath, Existed: true, Mode: "0600"}},
			}
		}
		write := func(j *Journal) {
			t.Helper()
			if err := f.svc.writeJournal(j); err != nil {
				t.Fatal(err)
			}
		}
		cases := []struct {
			name string
			mut  func(*Journal)
		}{
			{"invalid id", func(j *Journal) { j.ID = "../bad" }},
			{"invalid backup dir", func(j *Journal) { j.BackupDir = "relative" }},
			{"outside backup dir", func(j *Journal) { j.BackupDir = f.base }},
			{"missing backup dir", func(j *Journal) { j.BackupDir = filepath.Join(f.paths.BackupsCTLDir(), "missing") }},
			{"unsafe resolved", func(j *Journal) { j.Entries[0].ResolvedPath = "rel" }},
			{"duplicate resolved", func(j *Journal) { j.Entries = append(j.Entries, j.Entries[0]) }},
			{"unsafe logical", func(j *Journal) { j.Entries[0].LogicalPath = "rel" }},
			{"unsafe mode", func(j *Journal) { j.Entries[0].Mode = "not-a-mode" }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				j := base()
				tc.mut(j)
				write(j)
				_, err := f.svc.Reconcile(ctx)
				wantExit(t, err, ExitConflict)
				if !exists(f.paths.CTLJournal()) {
					t.Fatal("invalid journal was removed")
				}
			})
		}
		_ = os.Remove(f.paths.CTLJournal())
	})

	t.Run("prepared unsafe temp and unsafe backup preimage", func(t *testing.T) {
		f := newTestFixture(t)
		testMkdir(t, f.paths.BackupsCTLDir(), 0o700)
		goodDir := filepath.Join(f.paths.BackupsCTLDir(), "tx2")
		testMkdir(t, goodDir, 0o700)
		testMkdir(t, filepath.Join(goodDir, "files"), 0o700)

		// Target at post state so rollback would restore from backup.
		testWrite(t, f.rootPath, []byte("log_level = \"debug\"\n"), 0o600)
		post := tomlspan.SHA256Hex([]byte("log_level = \"debug\"\n"))
		pre := tomlspan.SHA256Hex([]byte(f.rootText))
		testWrite(t, filepath.Join(goodDir, "files", "0"), []byte(f.rootText), 0o600)
		j := &Journal{
			SchemaVersion: 1, State: JournalPrepared, ID: "tx2", BackupDir: goodDir,
			Entries: []JournalEntry{{
				LogicalPath: f.rootPath, ResolvedPath: f.rootPath, Existed: true,
				Mode: "0600", PreSHA256: pre, PostSHA256: post,
				BackupFile: "files/0", TmpPath: filepath.Join(f.base, "evil.tmp"),
			}},
		}
		if err := f.svc.writeJournal(j); err != nil {
			t.Fatal(err)
		}
		_, err := f.svc.Reconcile(ctx)
		wantExit(t, err, ExitOperational)
		wantErrContains(t, err, "unsafe or unexpected temp file")
		if !exists(f.paths.CTLJournal()) {
			t.Fatal("journal removed after unsafe temp")
		}

		// Valid temp path but missing/unsafe backup preimage.
		tmp := filepath.Join(filepath.Dir(f.rootPath), ".voicego.toml.voicego-tmp-01234567")
		testWrite(t, tmp, []byte("x"), 0o600)
		j.Entries[0].TmpPath = tmp
		testWrite(t, filepath.Join(goodDir, "files", "0"), []byte(f.rootText), 0o644)
		if err := f.svc.writeJournal(j); err != nil {
			t.Fatal(err)
		}
		_, err = f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "conflicts with current files")
		if string(testRead(t, f.rootPath)) != "log_level = \"debug\"\n" {
			t.Fatal("target changed during conflicting rollback")
		}

		// Fix the backup preimage permissions and content; rollback succeeds.
		testWrite(t, filepath.Join(goodDir, "files", "0"), []byte(f.rootText), 0o600)
		if err := f.svc.writeJournal(j); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if string(testRead(t, f.rootPath)) != f.rootText {
			t.Fatal("rollback did not restore preimage")
		}
		if exists(tmp) {
			t.Fatal("temp not removed by rollback")
		}
	})

	t.Run("committed unsafe temp path", func(t *testing.T) {
		f := newTestFixture(t)
		j := &Journal{
			SchemaVersion: 1, State: JournalCommitted, ID: "tx3",
			BackupDir: filepath.Join(f.paths.BackupsCTLDir(), "tx3"),
			Entries: []JournalEntry{{
				LogicalPath: f.rootPath, ResolvedPath: f.rootPath, Existed: true,
				Mode: "0600", PreSHA256: tomlspan.SHA256Hex([]byte(f.rootText)),
				PostSHA256: tomlspan.SHA256Hex([]byte(f.rootText)),
				TmpPath:    filepath.Join(f.base, "evil.tmp"),
			}},
		}
		if err := f.svc.writeJournal(j); err != nil {
			t.Fatal(err)
		}
		_, err := f.svc.Reconcile(ctx)
		wantExit(t, err, ExitConflict)
		wantErrContains(t, err, "unsafe temp path for committed transaction")
		if !exists(f.paths.CTLJournal()) {
			t.Fatal("journal removed despite unsafe temp path")
		}
	})
}

func TestReconcileOrphanTemps(t *testing.T) {
	ctx := context.Background()
	confDir := func(f *testFixture) string { return filepath.Dir(f.rootPath) }

	t.Run("owned orphan removed without journal", func(t *testing.T) {
		f := newTestFixture(t)
		tmp := filepath.Join(confDir(f), ".voicego.toml.voicego-tmp-00abcdef")
		testWrite(t, tmp, []byte("x"), 0o600)
		unrelated := filepath.Join(confDir(f), ".voicego.toml.voicego-tmp-short")
		testWrite(t, unrelated, []byte("x"), 0o600)
		events, err := f.svc.Reconcile(ctx)
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if exists(tmp) {
			t.Fatal("orphan temp not removed")
		}
		if !exists(unrelated) {
			t.Fatal("non-matching file removed")
		}
		found := false
		for _, ev := range events {
			if ev.Action == "removed-temp" && ev.Paths[0] == tmp {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing removed-temp event: %+v", events)
		}
	})

	t.Run("journal cutoff skips newer temps", func(t *testing.T) {
		f := newTestFixture(t)
		tmp := filepath.Join(confDir(f), ".voicego.toml.voicego-tmp-11abcdef")
		testWrite(t, tmp, []byte("x"), 0o600)
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(tmp, old, old); err != nil {
			t.Fatal(err)
		}
		j := &Journal{SchemaVersion: 1, State: JournalCommitted, ID: "txold", BackupDir: filepath.Join(f.paths.BackupsCTLDir(), "txold"), Entries: []JournalEntry{}}
		if err := f.svc.writeJournal(j); err != nil {
			t.Fatal(err)
		}
		newer := time.Now()
		if err := os.Chtimes(tmp, newer, newer); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f.paths.CTLJournal(), old, old); err != nil {
			t.Fatal(err)
		}
		if _, err := f.svc.Reconcile(ctx); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !exists(tmp) {
			t.Fatal("newer orphan temp removed despite journal cutoff")
		}
		// Without a journal, the remaining orphan is removed.
		if _, err := f.svc.Reconcile(ctx); err != nil {
			t.Fatalf("second Reconcile: %v", err)
		}
		if exists(tmp) {
			t.Fatal("orphan temp not removed on second reconcile")
		}
	})

	t.Run("unsafe directory and entries left", func(t *testing.T) {
		f := newTestFixture(t)
		// Group-writable config directory makes all orphan candidates conflict.
		if err := os.Chmod(confDir(f), 0o770); err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(confDir(f), ".voicego.toml.voicego-tmp-22abcdef")
		testWrite(t, tmp, []byte("x"), 0o600)
		events, err := f.svc.Reconcile(ctx)
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !exists(tmp) {
			t.Fatal("temp in group-writable dir removed")
		}
		conflict := false
		for _, ev := range events {
			if ev.Action == "conflict" && len(ev.Paths) == 1 && ev.Paths[0] == tmp {
				conflict = true
			}
		}
		if !conflict {
			t.Fatalf("missing conflict event: %+v", events)
		}
		// Restore a safe directory and verify symlink/non-regular conflicts.
		f2 := newTestFixture(t)
		dir2 := confDir(f2)
		sym := filepath.Join(dir2, ".voicego.toml.voicego-tmp-33abcdef")
		if err := os.Symlink(f.rootPath, sym); err != nil {
			t.Fatal(err)
		}
		sub := filepath.Join(dir2, ".voicego.toml.voicego-tmp-44abcdef")
		testMkdir(t, sub, 0o700)
		events, err = f2.svc.Reconcile(ctx)
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !exists(sym) || !exists(sub) {
			t.Fatal("symlink or non-regular temp removed")
		}
		conflicts := 0
		for _, ev := range events {
			if ev.Action == "conflict" {
				conflicts++
			}
		}
		if conflicts != 2 {
			t.Fatalf("conflicts = %d, events = %+v", conflicts, events)
		}
	})
}

func TestBackupRetentionAndListing(t *testing.T) {
	f := newTestFixture(t)
	ctx := context.Background()
	testMkdir(t, f.paths.BackupsCTLDir(), 0o700)

	// Create 23 valid backups with distinct times plus one invalid directory.
	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 23; i++ {
		id := "bak-" + twoDigits(i)
		dir := filepath.Join(f.paths.BackupsCTLDir(), id)
		testMkdir(t, dir, 0o700)
		manifest := &BackupManifest{
			SchemaVersion: 1, ID: id,
			CreatedAt: baseTime.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
			Command:   "test",
			Entries:   []JournalEntry{{LogicalPath: f.rootPath, ResolvedPath: f.rootPath, Existed: true, Mode: "0600", PreSHA256: tomlspan.SHA256Hex([]byte(f.rootText)), BackupFile: "files/0"}},
		}
		b, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		testWrite(t, filepath.Join(dir, "manifest.json"), b, 0o600)
	}
	badDir := filepath.Join(f.paths.BackupsCTLDir(), "bad-manifest")
	testMkdir(t, badDir, 0o700)
	testWrite(t, filepath.Join(badDir, "manifest.json"), []byte("{bad"), 0o600)
	invalidName := filepath.Join(f.paths.BackupsCTLDir(), "not valid")
	testMkdir(t, invalidName, 0o700)

	backups, err := f.svc.Backups()
	if err != nil {
		t.Fatalf("Backups: %v", err)
	}
	if len(backups) != 23 {
		t.Fatalf("backups = %d, want 23", len(backups))
	}
	if backups[0].ID != "bak-22" || backups[len(backups)-1].ID != "bak-00" {
		t.Fatalf("order = %s .. %s", backups[0].ID, backups[len(backups)-1].ID)
	}
	if err := f.svc.pruneBackups(); err != nil {
		t.Fatalf("pruneBackups: %v", err)
	}
	backups, err = f.svc.Backups(ctx)
	if err != nil {
		t.Fatalf("Backups after prune: %v", err)
	}
	if len(backups) != backupRetention {
		t.Fatalf("backups after prune = %d, want %d", len(backups), backupRetention)
	}
	if backups[0].ID != "bak-22" || backups[len(backups)-1].ID != "bak-03" {
		t.Fatalf("pruned order = %s .. %s", backups[0].ID, backups[len(backups)-1].ID)
	}
	if !exists(badDir) || !exists(invalidName) {
		t.Fatal("invalid backup entries were pruned")
	}
}

func twoDigits(i int) string {
	if i < 10 {
		return "0" + string(rune('0'+i))
	}
	return string([]byte{byte('0' + i/10), byte('0' + i%10)})
}
