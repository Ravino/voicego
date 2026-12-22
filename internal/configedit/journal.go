package configedit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"voicego/internal/tomlspan"
)

const (
	journalSchemaVersion = 1
	backupRetention      = 20
)

func afterExists(fc FileChange) bool {
	return !fc.Delete && (fc.AfterExists || len(fc.After) > 0 || fc.PostSHA256 != "")
}

func postSHA(fc FileChange) string {
	if afterExists(fc) {
		return tomlspan.SHA256Hex(fc.After)
	}
	return ""
}

func preSHA(fc FileChange) string {
	if fc.Existed {
		return tomlspan.SHA256Hex(fc.Before)
	}
	return ""
}

func normalizeChangeSet(cs *ChangeSet) {
	for i := range cs.Files {
		fc := &cs.Files[i]
		fc.PreSHA256 = preSHA(*fc)
		fc.PostSHA256 = postSHA(*fc)
		if fc.Mode == 0 {
			fc.Mode = 0o600
		}
		fc.ModeString = tomlspan.ModeString(fc.Mode)
		if fc.WriteMode == 0 {
			fc.WriteMode = fc.Mode
		}
		fc.AfterExists = afterExists(*fc)
	}
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func newTransactionID(now time.Time) (string, error) {
	r, err := randomHex(3)
	if err != nil {
		return "", err
	}
	return now.UTC().Format("20060102T150405Z") + "-" + r, nil
}

func writeJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return tomlspan.WriteFileAtomic(path, data, 0o600)
}

func (s *Service) writeJournal(j *Journal) error {
	dir := filepath.Dir(s.paths().CTLJournal())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	if err := writeJSONAtomic(s.paths().CTLJournal(), j); err != nil {
		return fmt.Errorf("write journal: %w", err)
	}
	return nil
}

func readJournalFile(path string) (*Journal, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var j Journal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf("invalid journal JSON: %w", err)
	}
	if j.SchemaVersion != journalSchemaVersion {
		return nil, fmt.Errorf("unsupported journal schema_version %d", j.SchemaVersion)
	}
	if j.State != JournalPrepared && j.State != JournalCommitted {
		return nil, fmt.Errorf("invalid journal state %q", j.State)
	}
	if j.ID == "" {
		return nil, errors.New("journal missing id")
	}
	return &j, nil
}

func readBackupManifest(backupDir string) (*BackupManifest, error) {
	data, err := os.ReadFile(filepath.Join(backupDir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m BackupManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("invalid backup manifest JSON: %w", err)
	}
	if m.SchemaVersion != journalSchemaVersion {
		return nil, fmt.Errorf("unsupported backup manifest schema_version %d", m.SchemaVersion)
	}
	for i, e := range m.Entries {
		if e.Existed {
			if _, err := safeBackupFile(backupDir, e.BackupFile); err != nil {
				return nil, fmt.Errorf("entry %d: %w", i, err)
			}
		}
	}
	return &m, nil
}

// safeBackupFile validates a manifest backup_file value and returns the path
// inside backupDir.
func safeBackupFile(backupDir, rel string) (string, error) {
	if rel == "" {
		return "", errors.New("missing backup_file")
	}
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) || clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe backup_file %q", rel)
	}
	path := filepath.Join(backupDir, clean)
	relCheck, err := filepath.Rel(backupDir, path)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe backup_file %q", rel)
	}
	return path, nil
}

// createBackup creates backups/ctl/<id> with manifest.json and pre-image
// files, fsyncing each file and the backup directory.
func (s *Service) createBackup(cs *ChangeSet, id, createdAt string, actorUID int) (string, []JournalEntry, error) {
	root := s.paths().BackupsCTLDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", nil, fmt.Errorf("create backups dir: %w", err)
	}
	backupDir := filepath.Join(root, id)
	if err := os.Mkdir(backupDir, 0o700); err != nil {
		return "", nil, fmt.Errorf("create backup dir %s: %w", backupDir, err)
	}
	filesDir := filepath.Join(backupDir, "files")
	if err := os.Mkdir(filesDir, 0o700); err != nil {
		_ = os.RemoveAll(backupDir)
		return "", nil, fmt.Errorf("create backup files dir: %w", err)
	}
	entries := make([]JournalEntry, 0, len(cs.Files))
	for i, fc := range cs.Files {
		e := JournalEntry{
			LogicalPath:  fc.LogicalPath,
			ResolvedPath: fc.ResolvedPath,
			Existed:      fc.Existed,
			Mode:         tomlspan.ModeString(fc.Mode),
			PreSHA256:    fc.PreSHA256,
			PostSHA256:   fc.PostSHA256,
		}
		if fc.Existed {
			name := fmt.Sprintf("files/%d", i)
			path := filepath.Join(backupDir, filepath.FromSlash(name))
			if err := writeNewFile0600(path, fc.Before); err != nil {
				_ = os.RemoveAll(backupDir)
				return "", nil, fmt.Errorf("write backup file %s: %w", path, err)
			}
			e.BackupFile = name
		}
		entries = append(entries, e)
	}
	if err := tomlspan.SyncDir(filesDir); err != nil {
		_ = os.RemoveAll(backupDir)
		return "", nil, err
	}
	manifest := BackupManifest{
		SchemaVersion: journalSchemaVersion,
		ID:            id,
		CreatedAt:     createdAt,
		Command:       cs.Command,
		ActorUID:      actorUID,
		Entries:       entries,
	}
	if err := writeJSONAtomic(filepath.Join(backupDir, "manifest.json"), &manifest); err != nil {
		_ = os.RemoveAll(backupDir)
		return "", nil, fmt.Errorf("write backup manifest: %w", err)
	}
	if err := tomlspan.SyncDir(backupDir); err != nil {
		_ = os.RemoveAll(backupDir)
		return "", nil, err
	}
	return backupDir, entries, nil
}

func writeNewFile0600(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func validBackupID(id string) bool {
	if id == "" || id == "." || id == ".." || filepath.Base(id) != id || strings.ContainsAny(id, `/\`) {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// listBackups returns backups newest first.
func (s *Service) listBackups() ([]BackupInfo, error) {
	root := s.paths().BackupsCTLDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read backups dir: %w", err)
	}
	var out []BackupInfo
	for _, de := range entries {
		name := de.Name()
		if !de.IsDir() || !validBackupID(name) {
			continue
		}
		dir := filepath.Join(root, name)
		m, err := readBackupManifest(dir)
		if err != nil {
			// A directory without a valid manifest is not a ctl backup; leave
			// it alone but do not present it as valid.
			continue
		}
		created, _ := time.Parse(time.RFC3339Nano, m.CreatedAt)
		if created.IsZero() {
			created, _ = time.Parse(time.RFC3339, m.CreatedAt)
		}
		out = append(out, BackupInfo{
			ID:           name,
			Path:         dir,
			CreatedAt:    created,
			CreatedAtRaw: m.CreatedAt,
			Command:      m.Command,
			ActorUID:     m.ActorUID,
			Entries:      m.Entries,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

// Backups lists ctl backups newest first. When a context is supplied (the
// report §4.1 API), it follows the read-only lock policy and reconciles
// pending journals when possible, and honours cancellation.
func (s *Service) Backups(ctxs ...context.Context) ([]BackupInfo, error) {
	if s == nil {
		return nil, errf(ExitOperational, "backups", "nil service")
	}
	if len(ctxs) == 0 || ctxs[0] == nil {
		return s.listBackups()
	}
	ctx := ctxs[0]
	var out []BackupInfo
	err := s.viewLoaded(ctx, func() error {
		list, err := s.listBackups()
		if err != nil {
			return wrapErr(ExitOperational, "backups", err, "list backups")
		}
		out = list
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// pruneBackups removes all but the newest backupRetention valid ctl backup
// directories. It never removes entries with invalid manifests.
func (s *Service) pruneBackups() error {
	list, err := s.listBackups()
	if err != nil {
		return err
	}
	if len(list) <= backupRetention {
		return nil
	}
	root := s.paths().BackupsCTLDir()
	var firstErr error
	for _, b := range list[backupRetention:] {
		trimmed := filepath.Clean(b.Path)
		if filepath.Dir(trimmed) != filepath.Clean(root) || !validBackupID(b.ID) {
			continue
		}
		if err := os.RemoveAll(trimmed); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func parseModeString(s string) (os.FileMode, error) {
	if s == "" {
		return 0, errors.New("empty mode")
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid mode %q: %w", s, err)
	}
	mode := os.FileMode(v).Perm()
	if mode&0o022 != 0 {
		return 0, fmt.Errorf("unsafe mode %04o", mode)
	}
	return mode, nil
}
