package configedit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"voicego/internal/tomlspan"
)

// Reconcile acquires the mutation lock and reconciles pending plugin and ctl
// journals in the deterministic order required by report §4.4.
func (s *Service) Reconcile(ctx context.Context) ([]RecoveryEvent, error) {
	if s == nil {
		return nil, errf(ExitOperational, "recover", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	lock, err := s.acquireServiceLock(0)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	return s.reconcileLocked(ctx, true)
}

// ReconcileLocked reconciles journals while the caller already holds the
// mutation lock (plugin manager / CLI helper).
func (s *Service) ReconcileLocked(ctx context.Context) ([]RecoveryEvent, error) {
	if s == nil {
		return nil, errf(ExitOperational, "recover", "nil service")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.reconcileLocked(ctx, true)
}

// reconcileLocked assumes the mutation lock is held. When includePlugin is
// true the plugin journal is reconciled first through PluginReconcile or, if
// no reconciler is installed and a plugin journal is present, a conflict is
// reported before touching the ctl journal.
func (s *Service) reconcileLocked(ctx context.Context, includePlugin bool) ([]RecoveryEvent, error) {
	var events []RecoveryEvent
	if err := ctx.Err(); err != nil {
		return events, wrapErr(ExitOperational, "recover", err, "context")
	}
	cutoff, hadJournal := newestJournalTime(s)
	if includePlugin {
		if s.PluginReconcile != nil {
			pe, err := s.PluginReconcile(ctx, true)
			events = append(events, pe...)
			if err != nil {
				return events, err
			}
		} else if _, err := os.Lstat(s.paths().PluginJournal()); err == nil {
			return events, &Error{
				Code:  ExitConflict,
				Op:    "recover",
				Msg:   "pending plugin transaction journal must be reconciled before the config journal",
				Paths: []string{s.paths().PluginJournal()},
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return events, wrapErr(ExitOperational, "recover", err, "stat plugin journal")
		}
	}

	jpath := s.paths().CTLJournal()
	if fi, err := os.Lstat(jpath); err == nil {
		if !fi.Mode().IsRegular() {
			return events, &Error{Code: ExitConflict, Op: "recover", Msg: "ctl journal is not a regular file", Paths: []string{jpath}}
		}
		j, rerr := readJournalFile(jpath)
		if rerr != nil {
			return events, &Error{Code: ExitConflict, Op: "recover", Msg: fmt.Sprintf("invalid ctl journal: %v", rerr), Err: rerr, Paths: []string{jpath}}
		}
		if verr := validateJournalForRecovery(s, j); verr != nil {
			return events, verr
		}
		switch j.State {
		case JournalPrepared:
			if rerr := s.rollbackPrepared(j.ID, j.BackupDir, j.Entries, false); rerr != nil {
				// rollbackPrepared reports conflicts/errors with exact paths and
				// keeps the journal and backup in place.
				return events, rerr
			}
			paths := make([]string, 0, len(j.Entries))
			for _, e := range j.Entries {
				paths = append(paths, e.ResolvedPath)
			}
			events = append(events, RecoveryEvent{
				Journal: jpath,
				ID:      j.ID,
				Action:  "rolled-back",
				Paths:   paths,
				Message: fmt.Sprintf("recovered interrupted config transaction %s (rolled back)", j.ID),
			})
		case JournalCommitted:
			var tmpProblems []string
			for _, e := range j.Entries {
				if e.TmpPath == "" {
					continue
				}
				if !validTempPathFor(e.ResolvedPath, e.TmpPath) {
					tmpProblems = append(tmpProblems, e.TmpPath)
					continue
				}
				if fi, err := os.Lstat(e.TmpPath); err == nil && !fi.Mode().IsRegular() {
					tmpProblems = append(tmpProblems, e.TmpPath)
				}
			}
			if len(tmpProblems) > 0 {
				return events, &Error{Code: ExitConflict, Op: "recover", Msg: fmt.Sprintf("unsafe temp path for committed transaction %s; journal kept", j.ID), Paths: tmpProblems}
			}
			for _, e := range j.Entries {
				if e.TmpPath == "" {
					continue
				}
				if err := os.Remove(e.TmpPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return events, wrapErr(ExitOperational, "recover", err, "remove temp %s", e.TmpPath)
				}
				_ = tomlspan.SyncDir(filepath.Dir(e.TmpPath))
			}
			if err := os.Remove(jpath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return events, wrapErr(ExitOperational, "recover", err, "remove ctl journal %s", jpath)
			}
			_ = tomlspan.SyncDir(filepath.Dir(jpath))
			events = append(events, RecoveryEvent{
				Journal: jpath,
				ID:      j.ID,
				Action:  "committed",
				Message: fmt.Sprintf("recovered committed config transaction %s", j.ID),
			})
		default:
			return events, &Error{Code: ExitConflict, Op: "recover", Msg: fmt.Sprintf("invalid ctl journal state %q", j.State), Paths: []string{jpath}}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return events, wrapErr(ExitOperational, "recover", err, "stat ctl journal")
	}

	// Orphan temp cleanup: only exact .voicego-tmp-* names, regular files
	// owned by us, in user-owned directories, older than the newest journal
	// (or older than now when no journal existed). Anything else is reported,
	// never deleted blindly.
	if cutoff.IsZero() {
		cutoff = time.Now()
	}
	events = append(events, s.cleanupOrphanTemps(cutoff, hadJournal)...)
	return events, nil
}

func newestJournalTime(s *Service) (time.Time, bool) {
	var newest time.Time
	found := false
	for _, p := range []string{s.paths().CTLJournal(), s.paths().PluginJournal()} {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if !found || fi.ModTime().After(newest) {
			newest = fi.ModTime()
			found = true
		}
	}
	return newest, found
}

func validateJournalForRecovery(s *Service, j *Journal) error {
	if !validBackupID(j.ID) {
		return &Error{Code: ExitConflict, Op: "recover", Msg: fmt.Sprintf("journal has invalid transaction id %q", j.ID)}
	}
	if j.State == JournalPrepared {
		if j.BackupDir == "" || !filepath.IsAbs(j.BackupDir) {
			return &Error{Code: ExitConflict, Op: "recover", Msg: "PREPARED journal has invalid backup_dir", Paths: []string{s.paths().CTLJournal()}}
		}
		ctldir := filepath.Clean(s.paths().BackupsCTLDir())
		bd := filepath.Clean(j.BackupDir)
		if filepath.Dir(bd) != ctldir || !validBackupID(filepath.Base(bd)) {
			return &Error{Code: ExitConflict, Op: "recover", Msg: "PREPARED journal backup_dir is outside the ctl backup directory", Paths: []string{j.BackupDir}}
		}
		fi, err := os.Lstat(bd)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return &Error{Code: ExitConflict, Op: "recover", Msg: "PREPARED journal backup directory is missing or unsafe", Paths: []string{j.BackupDir}}
		}
	}
	seen := make(map[string]bool)
	for _, e := range j.Entries {
		if e.ResolvedPath == "" || !filepath.IsAbs(e.ResolvedPath) || filepath.Clean(e.ResolvedPath) != e.ResolvedPath || e.ResolvedPath == "/" {
			return &Error{Code: ExitConflict, Op: "recover", Msg: "journal entry has unsafe resolved_path", Paths: []string{e.ResolvedPath}}
		}
		if seen[e.ResolvedPath] {
			return &Error{Code: ExitConflict, Op: "recover", Msg: "journal contains duplicate resolved_path", Paths: []string{e.ResolvedPath}}
		}
		seen[e.ResolvedPath] = true
		if e.LogicalPath != "" && (!filepath.IsAbs(e.LogicalPath) || filepath.Clean(e.LogicalPath) != e.LogicalPath || e.LogicalPath == "/") {
			return &Error{Code: ExitConflict, Op: "recover", Msg: "journal entry has unsafe logical_path", Paths: []string{e.LogicalPath}}
		}
		if e.Mode != "" {
			if _, err := parseModeString(e.Mode); err != nil {
				return &Error{Code: ExitConflict, Op: "recover", Msg: fmt.Sprintf("journal entry has unsafe mode %q", e.Mode), Paths: []string{e.ResolvedPath}}
			}
		}
	}
	return nil
}

func isVoicegoTempName(name string) bool {
	if !strings.HasPrefix(name, ".") {
		return false
	}
	const marker = ".voicego-tmp-"
	idx := strings.LastIndex(name, marker)
	if idx <= 1 {
		return false
	}
	suffix := name[idx+len(marker):]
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

func fileOwnerUID(fi os.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return int(st.Uid), true
}

func (s *Service) cleanupOrphanTemps(cutoff time.Time, hadJournal bool) []RecoveryEvent {
	var events []RecoveryEvent
	dirs := s.orphanScanDirs()
	seenDirs := make(map[string]bool)
	for _, dir := range dirs {
		dir = filepath.Clean(dir)
		if dir == "" || dir == "." || dir == "/" || seenDirs[dir] {
			continue
		}
		seenDirs[dir] = true
		dfi, err := os.Lstat(dir)
		if err != nil || !dfi.IsDir() || dfi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		duid, ok := fileOwnerUID(dfi)
		if !ok {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		userDirOwned := duid == os.Geteuid() && dfi.Mode().Perm()&0o022 == 0
		for _, de := range entries {
			name := de.Name()
			if !isVoicegoTempName(name) {
				continue
			}
			path := filepath.Join(dir, name)
			fi, err := os.Lstat(path)
			if err != nil {
				continue
			}
			if !userDirOwned || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
				events = append(events, RecoveryEvent{
					Journal: s.paths().CTLJournal(),
					Action:  "conflict",
					Paths:   []string{path},
					Message: fmt.Sprintf("left orphan temp file %s (directory not owned by user or entry not a regular file)", path),
				})
				continue
			}
			uid, ok := fileOwnerUID(fi)
			if !ok || uid != os.Geteuid() {
				events = append(events, RecoveryEvent{
					Journal: s.paths().CTLJournal(),
					Action:  "conflict",
					Paths:   []string{path},
					Message: fmt.Sprintf("left orphan temp file %s (not owned by current user)", path),
				})
				continue
			}
			if !fi.ModTime().Before(cutoff) && hadJournal {
				continue
			}
			if err := os.Remove(path); err != nil {
				events = append(events, RecoveryEvent{
					Journal: s.paths().CTLJournal(),
					Action:  "conflict",
					Paths:   []string{path},
					Message: fmt.Sprintf("could not remove orphan temp file %s: %v", path, err),
				})
				continue
			}
			_ = tomlspan.SyncDir(dir)
			events = append(events, RecoveryEvent{
				Journal: s.paths().CTLJournal(),
				Action:  "removed-temp",
				Paths:   []string{path},
				Message: "removed orphan temp file " + path,
			})
		}
	}
	return events
}

// orphanScanDirs lists the user-owned config directories where voicego writes
// temporary files. It walks ConfigDir recursively (no symlinks, bounded depth)
// so endpoint files in subdirectories are covered.
func (s *Service) orphanScanDirs() []string {
	p := s.paths()
	var dirs []string
	add := func(d string) {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	add(filepath.Dir(s.RootPath))
	for _, d := range p.DropInDirs(s.RootPath) {
		add(d)
	}
	add(p.EngineConfigDir())
	base := p.ConfigDir()
	add(base)
	if fi, err := os.Lstat(base); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		_ = filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if path == base {
				return nil
			}
			rel, rerr := filepath.Rel(base, path)
			if rerr != nil {
				return nil
			}
			depth := strings.Count(filepath.ToSlash(rel), "/") + 1
			if depth > 4 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				add(path)
			}
			return nil
		})
	}
	return dirs
}
