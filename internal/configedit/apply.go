package configedit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"voicego/internal/tomlspan"
)

// Apply validates cs, takes the mutation lock, reconciles pending journals,
// verifies target preconditions and commits the change set atomically. It
// returns the backup directory basename created for the transaction.
func (s *Service) Apply(ctx context.Context, cs *ChangeSet, opts ApplyOptions) (BackupID, error) {
	if s == nil {
		return "", errf(ExitOperational, "apply", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "apply", err, "context")
	}
	lock, err := s.acquireServiceLock(0)
	if err != nil {
		return "", err
	}
	defer lock.Release()
	if _, err := s.reconcileLocked(ctx, !opts.SkipPluginReconcile); err != nil {
		return "", err
	}
	return s.applyLocked(ctx, cs, opts)
}

// ApplyLocked performs the same transaction while the caller already holds the
// mutation lock (plugin manager nested-lock helper, report §8.7). It never
// re-acquires the lock or invokes the plugin journal reconciler; a pending ctl
// journal is still reconciled first.
func (s *Service) ApplyLocked(ctx context.Context, cs *ChangeSet, opts ApplyOptions) (BackupID, error) {
	if s == nil {
		return "", errf(ExitOperational, "apply", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "apply", err, "context")
	}
	if _, err := s.reconcileLocked(ctx, false); err != nil {
		return "", err
	}
	return s.applyLocked(ctx, cs, opts)
}

func (s *Service) applyLocked(ctx context.Context, cs *ChangeSet, opts ApplyOptions) (BackupID, error) {
	if cs == nil {
		return "", errf(ExitValidation, "apply", "nil change set")
	}
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "apply", err, "context")
	}
	work, err := prepareChangeSetForApply(cs)
	if err != nil {
		return "", err
	}
	if opts.Command != "" {
		work.Command = opts.Command
	}
	if len(work.Files) == 0 {
		// A no-op plan has nothing to validate, back up or rename.
		return "", nil
	}
	if opts.DryRun {
		if diags := s.Validate(ctx, work, ValidateOptions{Deep: opts.Deep}); hasFastErrorDiag(diags) && !opts.Force {
			return "", errorFromDiagnostics("apply", diags)
		}
		if err := s.verifyPreconditions(work); err != nil {
			return "", err
		}
		return "", nil
	}

	// Step 2: verify target preconditions before doing any disk writes.
	if err := s.verifyPreconditions(work); err != nil {
		return "", err
	}
	// Step 3: fast/deep validation against the candidate overlay.
	if diags := s.Validate(ctx, work, ValidateOptions{Deep: opts.Deep}); hasFastErrorDiag(diags) && !opts.Force {
		return "", errorFromDiagnostics("apply", diags)
	}
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "apply", err, "context")
	}

	// Deterministic rename order: non-root lexicographic resolved path, root
	// config last.
	ordered := orderedFiles(work, s.RootPath)

	if err := s.failpoint(StepBeforeBackup); err != nil {
		return "", applyFailpointError("before backup", err)
	}
	createdAt := work.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.now().UTC()
	}
	actorUID := s.actorUID(opts.ActorUID)
	backupDir, entries, err := s.createBackup(work, work.ID, createdAt.UTC().Format(timeRFC3339Nano), actorUID)
	if backupErrCode(err) {
		if errors.Is(err, os.ErrExist) {
			return "", &Error{Code: ExitConflict, Op: "apply", Msg: "transaction id already used: " + work.ID, Err: err}
		}
	}
	if err != nil {
		return "", wrapErr(ExitOperational, "apply", err, "create backup")
	}
	if err := s.failpoint(StepAfterBackup); err != nil {
		if isSimulatedCrash(err) {
			return "", err
		}
		_ = os.RemoveAll(backupDir)
		return "", applyFailpointError("after backup", err)
	}

	var temps []string
	var createdDirs []string
	entryIndex := make(map[string]int, len(entries))
	for i, e := range entries {
		entryIndex[e.ResolvedPath] = i
	}
	cleanupTemps := func(paths []string) {
		for _, p := range paths {
			if p == "" {
				continue
			}
			if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
				_ = os.Remove(p)
			}
		}
	}
	cleanupDirs := func() {
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = os.Remove(createdDirs[i]) // only succeeds when empty
		}
	}
	// rollback returns the final error to report: the original cause when
	// rollback completes, or a rollback/simulated-crash error otherwise.
	rollback := func(cause error) error {
		if isSimulatedCrash(cause) {
			return cause
		}
		if ferr := s.failpoint(StepRollback); ferr != nil {
			if isSimulatedCrash(ferr) {
				return ferr
			}
			return &Error{
				Code:  ExitOperational,
				Op:    "apply",
				Msg:   fmt.Sprintf("apply failed (%v); rollback failed (%v); journal and backup kept for recovery", cause, ferr),
				Err:   cause,
				Paths: []string{backupDir, s.paths().CTLJournal()},
			}
		}
		rerr := s.rollbackPrepared(work.ID, backupDir, entries, true)
		if rerr != nil {
			return &Error{
				Code:  ExitOperational,
				Op:    "apply",
				Msg:   fmt.Sprintf("apply failed (%v); rollback also failed (%v); journal and backup kept for recovery", cause, rerr),
				Err:   cause,
				Paths: []string{backupDir, s.paths().CTLJournal()},
			}
		}
		cleanupDirs()
		return cause
	}

	// Step 5: create parent directories (0700, fsync) and temp files.
	for _, fc := range ordered {
		if fc.Delete || !afterExists(fc) {
			continue
		}
		dirs, err := ensureParentDirs(filepath.Dir(fc.ResolvedPath))
		createdDirs = append(createdDirs, dirs...)
		if err != nil {
			return "", rollback(wrapErr(ExitOperational, "apply", err, "create parent directories for %s", fc.ResolvedPath))
		}
	}
	for _, fc := range ordered {
		if fc.Delete || !afterExists(fc) {
			continue
		}
		mode := fc.WriteMode
		if mode == 0 {
			mode = fc.Mode
		}
		if mode == 0 {
			mode = 0o600
		}
		if mode&0o022 != 0 {
			return "", rollback(errf(ExitConflict, "apply", "unsafe write mode %04o for %s", mode, fc.ResolvedPath))
		}
		tmp, err := tomlspan.WriteTempFile(fc.ResolvedPath, fc.After, mode)
		if err != nil {
			return "", rollback(wrapErr(ExitOperational, "apply", err, "write temp for %s", fc.ResolvedPath))
		}
		temps = append(temps, tmp)
		if idx, ok := entryIndex[fc.ResolvedPath]; ok {
			entries[idx].TmpPath = tmp
		}
	}
	tmpByResolved := make(map[string]string, len(ordered))
	for _, e := range entries {
		if e.TmpPath != "" {
			tmpByResolved[e.ResolvedPath] = e.TmpPath
		}
	}
	if err := s.failpoint(StepAfterTemps); err != nil {
		if isSimulatedCrash(err) {
			return "", err
		}
		cleanupTemps(temps)
		cleanupDirs()
		_ = os.RemoveAll(backupDir)
		return "", applyFailpointError("after temps", err)
	}

	journal := &Journal{
		SchemaVersion: journalSchemaVersion,
		State:         JournalPrepared,
		ID:            work.ID,
		CreatedAt:     createdAt.UTC().Format(timeRFC3339Nano),
		Command:       work.Command,
		BackupDir:     backupDir,
		Entries:       entries,
	}
	if err := s.writeJournal(journal); err != nil {
		// Roll back temps/backup/dirs; no visible target change occurred.
		_ = s.rollbackPrepared(work.ID, backupDir, entries, true)
		cleanupDirs()
		return "", wrapErr(ExitOperational, "apply", err, "write PREPARED journal")
	}
	if err := s.failpoint(StepAfterJournalPrepared); err != nil {
		if isSimulatedCrash(err) {
			return "", err
		}
		return "", rollback(err)
	}

	// Step 7: deterministic renames/removals, root last.
	if err := s.failpoint(StepBeforeRename); err != nil {
		if isSimulatedCrash(err) {
			return "", err
		}
		return "", rollback(err)
	}
	for _, fc := range ordered {
		resolved := fc.ResolvedPath
		if err := s.failpoint("before-rename:" + resolved); err != nil {
			if isSimulatedCrash(err) {
				return "", err
			}
			return "", rollback(err)
		}
		if fc.Delete || !afterExists(fc) {
			if err := os.Remove(resolved); err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", rollback(wrapErr(ExitOperational, "apply", err, "remove %s", resolved))
			}
			if err := tomlspan.SyncDir(filepath.Dir(resolved)); err != nil {
				return "", rollback(wrapErr(ExitOperational, "apply", err, "fsync %s", filepath.Dir(resolved)))
			}
		} else {
			tmp := tmpByResolved[resolved]
			if err := tomlspan.RenameReplace(tmp, resolved); err != nil {
				return "", rollback(wrapErr(ExitOperational, "apply", err, "rename %s", resolved))
			}
			temps = removeString(temps, tmp)
		}
		if err := s.failpoint("after-rename:" + resolved); err != nil {
			if isSimulatedCrash(err) {
				return "", err
			}
			return "", rollback(err)
		}
	}
	if err := s.failpoint(StepAfterRenames); err != nil {
		if isSimulatedCrash(err) {
			return "", err
		}
		return "", rollback(err)
	}

	// Step 8: COMMITTED journal, remove journal, prune backups.
	journal.State = JournalCommitted
	if err := s.writeJournal(journal); err != nil {
		return "", rollback(wrapErr(ExitOperational, "apply", err, "write COMMITTED journal"))
	}
	if err := s.failpoint(StepAfterJournalCommitted); err != nil {
		if isSimulatedCrash(err) {
			return "", err
		}
		// Targets are already committed; leave the COMMITTED journal for
		// recovery rather than rolling back a valid write.
		return "", applyFailpointError("after COMMITTED journal", err)
	}
	if err := os.Remove(s.paths().CTLJournal()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return work.ID, wrapErr(ExitOperational, "apply", err, "remove ctl journal")
	}
	_ = tomlspan.SyncDir(filepath.Dir(s.paths().CTLJournal()))
	if err := s.failpoint(StepAfterJournalRemoved); err != nil {
		if isSimulatedCrash(err) {
			return work.ID, err
		}
		return work.ID, applyFailpointError("after journal removed", err)
	}
	_ = s.pruneBackups()
	cleanupTemps(temps)
	return work.ID, nil
}

const timeRFC3339Nano = "2006-01-02T15:04:05.999999999Z07:00"

func backupErrCode(err error) bool { return err != nil }

func applyFailpointError(stage string, err error) error {
	return &Error{Code: ExitOperational, Op: "apply", Msg: "failpoint " + stage, Err: err}
}

func removeString(xs []string, target string) []string {
	if target == "" {
		return xs
	}
	out := xs[:0]
	for _, x := range xs {
		if x != target {
			out = append(out, x)
		}
	}
	return out
}

// prepareChangeSetForApply copies cs and validates its structural invariants.
func prepareChangeSetForApply(cs *ChangeSet) (*ChangeSet, error) {
	work := &ChangeSet{
		ID:              cs.ID,
		CreatedAt:       cs.CreatedAt,
		Command:         cs.Command,
		Summary:         append([]string(nil), cs.Summary...),
		Warnings:        append([]string(nil), cs.Warnings...),
		RestartRequired: cs.RestartRequired,
		Overlay:         make(map[string][]byte, len(cs.Overlay)),
	}
	if work.ID == "" {
		return nil, errf(ExitValidation, "apply", "change set has no transaction id")
	}
	if !validBackupID(work.ID) {
		return nil, errf(ExitValidation, "apply", "invalid transaction/backup id %q", work.ID)
	}
	seenResolved := make(map[string]bool)
	seenLogical := make(map[string]bool)
	for i, fc := range cs.Files {
		if strings.TrimSpace(fc.LogicalPath) == "" || strings.TrimSpace(fc.ResolvedPath) == "" {
			return nil, errf(ExitValidation, "apply", "file change %d is missing logical or resolved path", i)
		}
		if !filepath.IsAbs(fc.LogicalPath) || !filepath.IsAbs(fc.ResolvedPath) {
			return nil, errf(ExitValidation, "apply", "file change %d paths must be absolute", i)
		}
		logical := filepath.Clean(fc.LogicalPath)
		resolved := filepath.Clean(fc.ResolvedPath)
		if logical != fc.LogicalPath || resolved != fc.ResolvedPath || logical == "/" || resolved == "/" {
			return nil, errf(ExitValidation, "apply", "file change %d has non-canonical path", i)
		}
		if seenResolved[resolved] || seenLogical[logical] {
			return nil, errf(ExitValidation, "apply", "duplicate target path in change set: %s", resolved)
		}
		seenResolved[resolved] = true
		seenLogical[logical] = true
		if fc.Mode&0o022 != 0 {
			return nil, errf(ExitConflict, "apply", "unsafe target mode %04o for %s", fc.Mode, logical)
		}
		if fc.WriteMode != 0 && fc.WriteMode&0o022 != 0 {
			return nil, errf(ExitConflict, "apply", "unsafe write mode %04o for %s", fc.WriteMode, logical)
		}
		if fc.Delete && len(fc.After) > 0 {
			return nil, errf(ExitValidation, "apply", "deleted target %s also has after bytes", logical)
		}
		c := fc
		c.LogicalPath = logical
		c.ResolvedPath = resolved
		c.Before = cloneBytes(fc.Before)
		c.After = cloneBytes(fc.After)
		if c.Mode == 0 {
			c.Mode = 0o600
		}
		work.Files = append(work.Files, c)
	}
	normalizeChangeSet(work)
	for k, v := range cs.Overlay {
		if k == "" {
			continue
		}
		work.Overlay[k] = cloneBytes(v)
	}
	for _, fc := range work.Files {
		if fc.Delete || !afterExists(fc) {
			delete(work.Overlay, fc.LogicalPath)
			delete(work.Overlay, fc.ResolvedPath)
			continue
		}
		work.Overlay[fc.LogicalPath] = cloneBytes(fc.After)
		work.Overlay[fc.ResolvedPath] = cloneBytes(fc.After)
	}
	return work, nil
}

func errorFromDiagnostics(op string, diags []Diagnostic) *Error {
	msg := "validation failed"
	paths := []string{}
	for _, d := range diags {
		if d.Severity == SeverityError {
			if d.Path != "" {
				paths = append(paths, d.Path)
			}
			if d.Message != "" {
				msg = "validation failed: " + d.Message
				break
			}
		}
	}
	return &Error{Code: ExitValidation, Op: op, Msg: msg, Diagnostics: diags, Paths: paths}
}

func orderedFiles(cs *ChangeSet, rootPath string) []FileChange {
	files := make([]FileChange, len(cs.Files))
	copy(files, cs.Files)
	rootClean := filepath.Clean(rootPath)
	sort.SliceStable(files, func(i, j int) bool {
		ri := filepath.Clean(files[i].LogicalPath) == rootClean || filepath.Clean(files[i].ResolvedPath) == rootClean
		rj := filepath.Clean(files[j].LogicalPath) == rootClean || filepath.Clean(files[j].ResolvedPath) == rootClean
		if ri != rj {
			return !ri
		}
		if files[i].ResolvedPath != files[j].ResolvedPath {
			return files[i].ResolvedPath < files[j].ResolvedPath
		}
		return files[i].LogicalPath < files[j].LogicalPath
	})
	return files
}

// verifyPreconditions re-stats and re-reads every target and verifies that the
// resolved path, existence, mode and pre-hash match the ChangeSet.
func (s *Service) verifyPreconditions(cs *ChangeSet) error {
	for _, fc := range cs.Files {
		t, err := tomlspan.InspectTarget(fc.LogicalPath)
		if err != nil {
			if errors.Is(err, tomlspan.ErrUnsafeTarget) {
				return &Error{Code: ExitConflict, Op: "apply", Msg: fmt.Sprintf("config target changed or is unsafe since validation: %v", err), Paths: []string{fc.LogicalPath, fc.ResolvedPath}}
			}
			return wrapErr(ExitOperational, "apply", err, "inspect target %s", fc.LogicalPath)
		}
		if filepath.Clean(t.Resolved) != filepath.Clean(fc.ResolvedPath) {
			return &Error{Code: ExitConflict, Op: "apply", Msg: "config target resolved path changed since validation; re-run the edit", Paths: []string{fc.LogicalPath, fc.ResolvedPath, t.Resolved}}
		}
		if t.Exists != fc.Existed {
			return &Error{Code: ExitConflict, Op: "apply", Msg: "config target existence changed since validation; re-run the edit", Paths: []string{fc.LogicalPath}}
		}
		if fc.Existed {
			if t.Mode.Perm() != fc.Mode.Perm() {
				return &Error{Code: ExitConflict, Op: "apply", Msg: fmt.Sprintf("config target mode changed since validation (%04o != %04o); re-run the edit", t.Mode.Perm(), fc.Mode.Perm()), Paths: []string{fc.LogicalPath}}
			}
			if t.SHA256 != fc.PreSHA256 {
				return &Error{Code: ExitConflict, Op: "apply", Msg: "config changed since validation; re-run the edit", Paths: []string{fc.LogicalPath}}
			}
		}
	}
	return nil
}

// ensureParentDirs creates missing directories 0700 and fsyncs their parent
// directories, refusing symlinks and non-directories on the resolved path.
func ensureParentDirs(dir string) ([]string, error) {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("parent directory %s is not absolute", dir)
	}
	var components []string
	cur := dir
	for cur != "/" && cur != "." {
		components = append(components, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	for i, j := 0, len(components)-1; i < j; i, j = i+1, j-1 {
		components[i], components[j] = components[j], components[i]
	}
	var created []string
	for _, d := range components {
		fi, err := os.Lstat(d)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return created, fmt.Errorf("parent component %s is a symlink", d)
			}
			if !fi.IsDir() {
				return created, fmt.Errorf("parent component %s is not a directory", d)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return created, err
		}
		if err := os.Mkdir(d, 0o700); err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return created, fmt.Errorf("create directory %s: %w", d, err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			_ = os.Remove(d)
			return created, fmt.Errorf("chmod directory %s: %w", d, err)
		}
		created = append(created, d)
		parent := filepath.Dir(d)
		if parent != d {
			if err := tomlspan.SyncDir(parent); err != nil {
				return created, err
			}
		}
	}
	return created, nil
}

func validTempPathFor(resolved, tmp string) bool {
	if tmp == "" || resolved == "" {
		return false
	}
	cleanResolved := filepath.Clean(resolved)
	cleanTmp := filepath.Clean(tmp)
	if filepath.Dir(cleanTmp) != filepath.Dir(cleanResolved) {
		return false
	}
	prefix := "." + filepath.Base(cleanResolved) + ".voicego-tmp-"
	name := filepath.Base(cleanTmp)
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(name, prefix)
	if len(suffix) < 8 {
		return false
	}
	for _, r := range suffix {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
			return false
		}
	}
	return true
}

type rollbackAction struct {
	entry   JournalEntry
	restore bool
	remove  bool
	data    []byte
	mode    os.FileMode
}

// rollbackPrepared reverses a PREPARED transaction: targets whose hash equals
// the post hash are restored from backups (or removed when they did not exist),
// targets still at the pre hash are left alone, and temp files are removed. It
// validates all entries before modifying any target, so a conflict leaves the
// filesystem untouched. On success it removes the journal (and the backup when
// removeBackup is true); on conflict or failure it keeps journal, backup and
// temps.
func (s *Service) rollbackPrepared(id, backupDir string, entries []JournalEntry, removeBackup bool) error {
	var conflicts []string
	var actions []rollbackAction
	for _, e := range entries {
		if e.ResolvedPath == "" || !filepath.IsAbs(e.ResolvedPath) {
			conflicts = append(conflicts, e.ResolvedPath)
			continue
		}
		t, err := tomlspan.InspectTarget(e.ResolvedPath)
		if err != nil {
			conflicts = append(conflicts, e.ResolvedPath)
			continue
		}
		curHash := ""
		if t.Exists {
			curHash = t.SHA256
		}
		post := e.PostSHA256
		pre := e.PreSHA256
		atPost := (post == "" && !t.Exists) || (post != "" && t.Exists && curHash == post)
		atPre := (pre == "" && !t.Exists) || (pre != "" && t.Exists && curHash == pre)
		if atPre && !atPost {
			continue
		}
		if !atPost {
			// Hash is neither pre nor post (or target state is unexpected):
			// never touch it.
			conflicts = append(conflicts, e.ResolvedPath)
			continue
		}
		if e.Existed {
			mode, merr := parseModeString(e.Mode)
			if merr != nil {
				conflicts = append(conflicts, e.ResolvedPath)
				continue
			}
			preBytes, berr := readBackupPreimage(backupDir, e)
			if berr != nil {
				conflicts = append(conflicts, e.ResolvedPath)
				continue
			}
			actions = append(actions, rollbackAction{entry: e, restore: true, data: preBytes, mode: mode})
		} else {
			actions = append(actions, rollbackAction{entry: e, remove: true})
		}
	}
	if len(conflicts) > 0 {
		return &Error{
			Code:  ExitConflict,
			Op:    "recover",
			Msg:   fmt.Sprintf("interrupted config transaction %s conflicts with current files; journal and backup kept", id),
			Paths: conflicts,
		}
	}
	// Validate temp paths before modifying targets so unsafe journal entries
	// cannot cause blind deletion.
	var tmpProblem []string
	for _, e := range entries {
		if e.TmpPath == "" {
			continue
		}
		if !validTempPathFor(e.ResolvedPath, e.TmpPath) {
			tmpProblem = append(tmpProblem, e.TmpPath)
			continue
		}
		if fi, err := os.Lstat(e.TmpPath); err == nil && !fi.Mode().IsRegular() {
			tmpProblem = append(tmpProblem, e.TmpPath)
		}
	}
	if len(tmpProblem) > 0 {
		return &Error{
			Code:  ExitOperational,
			Op:    "recover",
			Msg:   fmt.Sprintf("unsafe or unexpected temp file for transaction %s; journal and backup kept", id),
			Paths: tmpProblem,
		}
	}

	var failed []string
	for _, a := range actions {
		if a.remove {
			if err := os.Remove(a.entry.ResolvedPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				failed = append(failed, a.entry.ResolvedPath)
				continue
			}
			_ = tomlspan.SyncDir(filepath.Dir(a.entry.ResolvedPath))
			continue
		}
		if a.restore {
			if _, err := ensureParentDirs(filepath.Dir(a.entry.ResolvedPath)); err != nil {
				failed = append(failed, a.entry.ResolvedPath)
				continue
			}
			if err := tomlspan.WriteFileAtomic(a.entry.ResolvedPath, a.data, a.mode); err != nil {
				failed = append(failed, a.entry.ResolvedPath)
				continue
			}
		}
	}
	if len(failed) > 0 {
		return &Error{
			Code:  ExitOperational,
			Op:    "recover",
			Msg:   fmt.Sprintf("could not roll back all files for transaction %s; journal and backup kept", id),
			Paths: failed,
		}
	}
	for _, e := range entries {
		if e.TmpPath == "" {
			continue
		}
		if err := os.Remove(e.TmpPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return wrapErr(ExitOperational, "recover", err, "remove temp %s", e.TmpPath)
		}
		_ = tomlspan.SyncDir(filepath.Dir(e.TmpPath))
	}
	jpath := s.paths().CTLJournal()
	if err := os.Remove(jpath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapErr(ExitOperational, "recover", err, "remove journal %s", jpath)
	}
	_ = tomlspan.SyncDir(filepath.Dir(jpath))
	if removeBackup && backupDir != "" {
		root := filepath.Clean(s.paths().BackupsCTLDir())
		bd := filepath.Clean(backupDir)
		if filepath.Dir(bd) == root && validBackupID(filepath.Base(bd)) {
			_ = os.RemoveAll(bd)
		}
	}
	return nil
}

func readBackupPreimage(backupDir string, e JournalEntry) ([]byte, error) {
	path, err := safeBackupFile(backupDir, e.BackupFile)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode()&0o022 != 0 {
		return nil, fmt.Errorf("backup file %s is not a safe regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("backup file %s has unexpected permissions %04o", path, fi.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if e.PreSHA256 == "" || tomlspan.SHA256Hex(data) != e.PreSHA256 {
		return nil, fmt.Errorf("backup preimage hash mismatch for %s", e.ResolvedPath)
	}
	return data, nil
}
