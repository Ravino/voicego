package configedit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"voicego/internal/tomlspan"
)

// Revert restores the pre-images recorded in a backup (default: the latest
// backup) through the same validation and journaled apply transaction. A new
// backup of the current state is created first; its ID is returned.
func (s *Service) Revert(ctx context.Context, backup BackupID, opts ApplyOptions) (BackupID, error) {
	if s == nil {
		return "", errf(ExitOperational, "revert", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "revert", err, "context")
	}
	lock, err := s.acquireServiceLock(0)
	if err != nil {
		return "", err
	}
	defer lock.Release()
	if _, err := s.reconcileLocked(ctx, !opts.SkipPluginReconcile); err != nil {
		return "", err
	}
	return s.revertLocked(ctx, backup, opts)
}

// RevertLocked is Revert for callers already holding the mutation lock and
// having reconciled the plugin journal.
func (s *Service) RevertLocked(ctx context.Context, backup BackupID, opts ApplyOptions) (BackupID, error) {
	if s == nil {
		return "", errf(ExitOperational, "revert", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "revert", err, "context")
	}
	if _, err := s.reconcileLocked(ctx, false); err != nil {
		return "", err
	}
	return s.revertLocked(ctx, backup, opts)
}

func (s *Service) revertLocked(ctx context.Context, backup BackupID, opts ApplyOptions) (BackupID, error) {
	backupID := string(backup)
	if backupID == "" {
		list, err := s.listBackups()
		if err != nil {
			return "", wrapErr(ExitOperational, "revert", err, "list backups")
		}
		if len(list) == 0 {
			return "", errf(ExitConflict, "revert", "no backups available to revert")
		}
		backupID = list[0].ID
	}
	if !validBackupID(backupID) {
		return "", errf(ExitConflict, "revert", "unknown backup id %q", backupID)
	}
	root := filepath.Clean(s.paths().BackupsCTLDir())
	backupDir := filepath.Join(root, backupID)
	dfi, derr := os.Lstat(backupDir)
	if derr != nil {
		if errors.Is(derr, os.ErrNotExist) {
			return "", errf(ExitConflict, "revert", "unknown backup id %q", backupID)
		}
		return "", wrapErr(ExitOperational, "revert", derr, "stat backup %s", backupDir)
	}
	if !dfi.IsDir() || dfi.Mode()&os.ModeSymlink != 0 {
		return "", &Error{Code: ExitConflict, Op: "revert", Msg: fmt.Sprintf("unknown or unsafe backup id %q", backupID), Paths: []string{backupDir}}
	}
	manifest, merr := readBackupManifest(backupDir)
	if merr != nil {
		return "", &Error{Code: ExitValidation, Op: "revert", Msg: fmt.Sprintf("invalid backup manifest for %s: %v", backupID, merr), Err: merr, Paths: []string{filepath.Join(backupDir, "manifest.json")}}
	}
	if len(manifest.Entries) == 0 {
		return "", &Error{Code: ExitValidation, Op: "revert", Msg: fmt.Sprintf("backup %s has no file entries", backupID), Paths: []string{filepath.Join(backupDir, "manifest.json")}}
	}

	seen := make(map[string]bool)
	type preparedEntry struct {
		entry      JournalEntry
		preBytes   []byte
		mode       os.FileMode
		afterBytes []byte
		afterExist bool
	}
	prepared := make([]preparedEntry, 0, len(manifest.Entries))
	for _, e := range manifest.Entries {
		if e.ResolvedPath == "" || !filepath.IsAbs(e.ResolvedPath) || filepath.Clean(e.ResolvedPath) != e.ResolvedPath || e.ResolvedPath == "/" {
			return "", &Error{Code: ExitValidation, Op: "revert", Msg: "backup manifest has unsafe resolved path", Paths: []string{e.ResolvedPath}}
		}
		if seen[e.ResolvedPath] {
			return "", &Error{Code: ExitValidation, Op: "revert", Msg: "backup manifest has duplicate resolved path", Paths: []string{e.ResolvedPath}}
		}
		seen[e.ResolvedPath] = true
		pe := preparedEntry{entry: e}
		if e.Existed {
			mode, err := parseModeString(e.Mode)
			if err != nil {
				return "", &Error{Code: ExitValidation, Op: "revert", Msg: fmt.Sprintf("backup entry for %s has invalid mode %q", e.ResolvedPath, e.Mode), Err: err, Paths: []string{e.ResolvedPath}}
			}
			data, err := readBackupPreimage(backupDir, e)
			if err != nil {
				return "", &Error{Code: ExitValidation, Op: "revert", Msg: fmt.Sprintf("backup preimage invalid for %s: %v", e.ResolvedPath, err), Err: err, Paths: []string{e.ResolvedPath}}
			}
			pe.preBytes = data
			pe.mode = mode
			pe.afterBytes = data
			pe.afterExist = true
		} else {
			pe.afterExist = false
		}
		prepared = append(prepared, pe)
	}

	cs := &ChangeSet{
		CreatedAt: s.now().UTC(),
		Command:   fmt.Sprintf("revert %s", backupID),
		Overlay:   make(map[string][]byte),
	}
	id, err := newTransactionID(cs.CreatedAt)
	if err != nil {
		return "", wrapErr(ExitOperational, "revert", err, "transaction id")
	}
	cs.ID = id
	if opts.Command != "" {
		cs.Command = opts.Command
	}

	for _, pe := range prepared {
		e := pe.entry
		resolved := filepath.Clean(e.ResolvedPath)
		t, ierr := tomlspan.InspectTarget(resolved)
		if ierr != nil {
			if errors.Is(ierr, tomlspan.ErrUnsafeTarget) {
				// Force still refuses unsafe modes, non-regular files and
				// broken symlinks.
				return "", &Error{Code: ExitValidation, Op: "revert", Msg: fmt.Sprintf("cannot revert unsafe target %s: %v", resolved, ierr), Err: ierr, Paths: []string{resolved}}
			}
			return "", wrapErr(ExitOperational, "revert", ierr, "inspect revert target %s", resolved)
		}
		if filepath.Clean(t.Resolved) != resolved {
			// The recorded resolved path now redirects through a symlink;
			// never write outside the recorded resolved path (even with force).
			return "", &Error{Code: ExitConflict, Op: "revert", Msg: fmt.Sprintf("recorded backup path %s now resolves to %s; refusing to write outside recorded paths", resolved, t.Resolved), Paths: []string{resolved, t.Resolved}}
		}
		curExists := t.Exists
		curHash := ""
		if curExists {
			curHash = t.SHA256
			if t.Mode.Perm()&0o022 != 0 {
				return "", &Error{Code: ExitValidation, Op: "revert", Msg: fmt.Sprintf("cannot revert target with unsafe mode %04o: %s", t.Mode.Perm(), resolved), Paths: []string{resolved}}
			}
		}
		postMatches := (e.PostSHA256 == "" && !curExists) || (e.PostSHA256 != "" && curExists && curHash == e.PostSHA256)
		preMatches := (e.PreSHA256 == "" && !curExists) || (e.PreSHA256 != "" && curExists && curHash == e.PreSHA256)

		// A file whose pre and post hashes are equal needs no restoration.
		if e.PreSHA256 == e.PostSHA256 && e.Existed == (e.PostSHA256 != "") {
			// Keep the entry out of the revert change set.
			continue
		}

		if !postMatches {
			if !opts.Force {
				if e.PostSHA256 != "" && !curExists {
					return "", &Error{Code: ExitValidation, Op: "revert", Msg: fmt.Sprintf("revert target %s is missing; validation failed (use --force to restore it)", resolved), Paths: []string{resolved}}
				}
				return "", &Error{Code: ExitConflict, Op: "revert", Msg: fmt.Sprintf("revert target %s changed since backup %s; use --force to overwrite", resolved, backupID), Paths: []string{resolved}}
			}
			// --force: if the target already equals the desired pre-image,
			// there is nothing to write.
			if pe.afterExist && preMatches {
				continue
			}
			if !pe.afterExist && !curExists {
				continue
			}
		} else {
			// Current equals the backup post-state. If it also equals the
			// desired pre-image there is nothing to do.
			if pe.afterExist && preMatches {
				continue
			}
			if !pe.afterExist && !curExists {
				continue
			}
		}

		fc := FileChange{
			LogicalPath:  resolved,
			ResolvedPath: resolved,
			Existed:      curExists,
			Mode:         t.Mode.Perm(),
			Before:       cloneBytes(t.Data),
		}
		if !curExists {
			fc.Mode = 0o600
		}
		if pe.afterExist {
			fc.After = cloneBytes(pe.afterBytes)
			fc.AfterExists = true
			fc.WriteMode = pe.mode
			// A newly restored file gets the recorded pre-mode; an existing
			// target is replaced with the recorded pre-mode as well.
			cs.Overlay[resolved] = cloneBytes(pe.afterBytes)
		} else {
			fc.Delete = true
		}
		cs.Files = append(cs.Files, fc)
	}
	if len(cs.Files) == 0 {
		return "", nil
	}
	sort.Slice(cs.Files, func(i, j int) bool {
		ri := filepath.Clean(cs.Files[i].LogicalPath) == filepath.Clean(s.RootPath)
		rj := filepath.Clean(cs.Files[j].LogicalPath) == filepath.Clean(s.RootPath)
		if ri != rj {
			return !ri
		}
		if cs.Files[i].ResolvedPath != cs.Files[j].ResolvedPath {
			return cs.Files[i].ResolvedPath < cs.Files[j].ResolvedPath
		}
		return cs.Files[i].LogicalPath < cs.Files[j].LogicalPath
	})
	normalizeChangeSet(cs)
	if err := ctx.Err(); err != nil {
		return "", wrapErr(ExitOperational, "revert", err, "context")
	}
	return s.applyLocked(ctx, cs, opts)
}
