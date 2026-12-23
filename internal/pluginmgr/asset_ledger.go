package pluginmgr

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"voicego/internal/configedit"
)

// AssetLedgerPath returns the per-engine asset ledger path.
func AssetLedgerPath(paths configedit.Paths, engine string) string {
	return filepath.Join(paths.AssetLedgerDir(), engine+".json")
}

func validLedgerEngineName(engine string) bool {
	return engine != "" && engine != "." && engine != ".." && !strings.ContainsAny(engine, `/\`)
}

// LoadAssetLedger loads the per-engine asset ledger. Missing returns (nil,nil).
func LoadAssetLedger(paths configedit.Paths, engine string) (*AssetLedger, error) {
	if !validLedgerEngineName(engine) {
		return nil, validationf("invalid engine name for asset ledger: %q", engine)
	}
	p := AssetLedgerPath(paths, engine)
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, wrapErr(configedit.ExitOperational, "read", err, "stat asset ledger %s", p)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, validationf("asset ledger %s is not a regular file", p)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, validationf("asset ledger %s has unsafe permissions %04o", p, fi.Mode().Perm())
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "read", err, "read asset ledger %s", p)
	}
	var l AssetLedger
	if err := decodeAssetJSONStrict(data, &l); err != nil {
		return nil, validationf("asset ledger %s is not valid JSON: %v", p, err)
	}
	if l.SchemaVersion != AssetLedgerSchemaVersion {
		return nil, validationf("asset ledger %s has unsupported schema_version %d", p, l.SchemaVersion)
	}
	if l.Engine != engine {
		return nil, validationf("asset ledger %s belongs to engine %q, not %q", p, l.Engine, engine)
	}
	if l.Assets == nil {
		l.Assets = map[string]*AssetLedgerEntry{}
	}
	for id, e := range l.Assets {
		if e == nil {
			return nil, validationf("asset ledger %s has an empty entry for %q", p, id)
		}
		if e.ID != id {
			return nil, validationf("asset ledger %s entry key %q does not match id %q", p, id, e.ID)
		}
		if e.InstallPath != "" {
			if err := validateSafeInstallPath(e.InstallPath); err != nil {
				return nil, validationf("asset ledger %s entry %q has invalid install_path", p, id)
			}
		}
		if e.Path == "" {
			return nil, validationf("asset ledger %s entry %q has empty path", p, id)
		}
	}
	return &l, nil
}

// SaveAssetLedger writes the ledger atomically with 0600 permissions.
func SaveAssetLedger(paths configedit.Paths, l *AssetLedger) error {
	if l == nil || l.Engine == "" {
		return validationf("cannot save empty asset ledger")
	}
	if l.SchemaVersion == 0 {
		l.SchemaVersion = AssetLedgerSchemaVersion
	}
	p := AssetLedgerPath(paths, l.Engine)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "create asset ledger directory %s", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "set asset ledger directory permissions %s", dir)
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "encode asset ledger")
	}
	data = append(data, '\n')
	if err := atomicWriteFile(p, data, 0o600); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "write asset ledger %s", p)
	}
	return nil
}

// DeleteAssetLedger removes the per-engine asset ledger if present.
func DeleteAssetLedger(paths configedit.Paths, engine string) error {
	if !validLedgerEngineName(engine) {
		return validationf("invalid engine name for asset ledger: %q", engine)
	}
	p := AssetLedgerPath(paths, engine)
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapErr(configedit.ExitOperational, "delete", err, "delete asset ledger %s", p)
	}
	return nil
}

func cloneAssetLedger(l *AssetLedger, engine string) *AssetLedger {
	out := &AssetLedger{SchemaVersion: AssetLedgerSchemaVersion, Engine: engine, Assets: map[string]*AssetLedgerEntry{}}
	if l == nil {
		return out
	}
	out.SchemaVersion = l.SchemaVersion
	out.Engine = l.Engine
	if out.Engine == "" {
		out.Engine = engine
	}
	for id, e := range l.Assets {
		if e == nil {
			continue
		}
		cp := *e
		cp.InstallOptions = cloneAnyMap(e.InstallOptions)
		cp.Requires = append([]string(nil), e.Requires...)
		cp.Seeded = append([]AssetSeedRecord(nil), e.Seeded...)
		out.Assets[id] = &cp
	}
	return out
}

func cloneAnyMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneAssetEntry(e *AssetLedgerEntry) *AssetLedgerEntry {
	if e == nil {
		return nil
	}
	cp := *e
	cp.InstallOptions = cloneAnyMap(e.InstallOptions)
	cp.Requires = append([]string(nil), e.Requires...)
	cp.Seeded = append([]AssetSeedRecord(nil), e.Seeded...)
	return &cp
}

func normalizeAssetEntry(e *AssetLedgerEntry) *AssetLedgerEntry {
	cp := cloneAssetEntry(e)
	if cp == nil {
		return nil
	}
	if cp.Requires == nil {
		cp.Requires = []string{}
	}
	if cp.Seeded == nil {
		cp.Seeded = []AssetSeedRecord{}
	}
	if cp.InstallOptions == nil {
		cp.InstallOptions = map[string]any{}
	}
	return cp
}

func assetEntriesEqual(a, b *AssetLedgerEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	aj, ajerr := json.Marshal(normalizeAssetEntry(a))
	bj, bjerr := json.Marshal(normalizeAssetEntry(b))
	if ajerr != nil || bjerr != nil {
		return false
	}
	return bytes.Equal(aj, bj)
}

func assetLedgersEqual(a, b *AssetLedger) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.SchemaVersion != b.SchemaVersion || a.Engine != b.Engine || len(a.Assets) != len(b.Assets) {
		return false
	}
	for id, ae := range a.Assets {
		be, ok := b.Assets[id]
		if !ok || !assetEntriesEqual(ae, be) {
			return false
		}
	}
	return true
}

func upsertAssetLedgerEntry(l *AssetLedger, entry *AssetLedgerEntry) {
	if l.Assets == nil {
		l.Assets = map[string]*AssetLedgerEntry{}
	}
	cp := cloneAssetEntry(entry)
	cp.InstallOptions = normalizeAssetEntry(cp).InstallOptions
	cp.Requires = normalizeAssetEntry(cp).Requires
	cp.Seeded = normalizeAssetEntry(cp).Seeded
	l.Assets[entry.ID] = cp
}

func assetLedgerEntryForPath(l *AssetLedger, p string) *AssetLedgerEntry {
	if l == nil {
		return nil
	}
	clean := filepath.Clean(p)
	for _, e := range l.Assets {
		if e.Path != "" && filepath.Clean(e.Path) == clean {
			return e
		}
	}
	return nil
}

func markerFromAssetEntry(engine string, e *AssetLedgerEntry) AssetMarker {
	return AssetMarker{SchemaVersion: AssetLedgerSchemaVersion, Engine: engine, Entry: *cloneAssetEntry(e)}
}

func writeAssetMarker(dir, engine string, e *AssetLedgerEntry) error {
	data, err := json.MarshalIndent(markerFromAssetEntry(engine, e), "", "  ")
	if err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "encode asset marker")
	}
	data = append(data, '\n')
	p := filepath.Join(dir, AssetMarkerName)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o644)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "create asset marker %s", p)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return wrapErr(configedit.ExitOperational, "write", err, "write asset marker %s", p)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return wrapErr(configedit.ExitOperational, "write", err, "sync asset marker %s", p)
	}
	if err := f.Close(); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "close asset marker %s", p)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		return wrapErr(configedit.ExitOperational, "write", err, "chmod asset marker %s", p)
	}
	return nil
}

var errAssetMarkerConflict = errors.New("asset marker conflict")

func decodeAssetJSONStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return fmt.Errorf("unexpected trailing JSON data")
	} else if !errors.Is(err, io.EOF) {
		return fmt.Errorf("invalid trailing JSON data: %w", err)
	}
	return nil
}

func readAssetMarker(dir string) (AssetMarker, error) {
	p := filepath.Join(dir, AssetMarkerName)
	fi, err := os.Lstat(p)
	if err != nil {
		return AssetMarker{}, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return AssetMarker{}, validationf("asset marker %s is not a regular file", p)
	}
	if fi.Size() > 1<<20 {
		return AssetMarker{}, validationf("asset marker %s is too large", p)
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return AssetMarker{}, err
	}
	data, rerr := io.ReadAll(io.LimitReader(f, 1<<20+1))
	cerr := f.Close()
	if rerr != nil {
		return AssetMarker{}, rerr
	}
	if cerr != nil {
		return AssetMarker{}, cerr
	}
	if len(data) > 1<<20 {
		return AssetMarker{}, validationf("asset marker %s is too large", p)
	}
	var m AssetMarker
	if err := decodeAssetJSONStrict(data, &m); err != nil {
		return AssetMarker{}, fmt.Errorf("%w: asset marker %s is invalid: %v", errAssetMarkerConflict, p, err)
	}
	if m.SchemaVersion != AssetLedgerSchemaVersion {
		return AssetMarker{}, fmt.Errorf("%w: asset marker %s has unsupported schema_version %d", errAssetMarkerConflict, p, m.SchemaVersion)
	}
	return m, nil
}

// computeAssetTreeDigest hashes directory contents and permissions excluding
// the root marker. Symlinks and special files are rejected.
func computeAssetTreeDigest(root string) (string, int, int64, error) {
	h := sha256.New()
	files := 0
	var total int64
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected symlink: %s", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if rel == AssetMarkerName {
			if d.IsDir() || !info.Mode().IsRegular() {
				return fmt.Errorf("asset marker is not a regular file")
			}
			return nil
		}
		if d.IsDir() {
			fmt.Fprintf(h, "D %s %04o\n", rel, info.Mode().Perm())
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected non-regular file: %s", rel)
		}
		f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return err
		}
		if !fi.Mode().IsRegular() {
			_ = f.Close()
			return fmt.Errorf("unexpected non-regular file: %s", rel)
		}
		fmt.Fprintf(h, "F %s %04o %d\n", rel, fi.Mode().Perm(), fi.Size())
		n, cerr := io.Copy(h, f)
		closeErr := f.Close()
		if cerr != nil {
			return cerr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != fi.Size() {
			return fmt.Errorf("short read for %s", rel)
		}
		files++
		total += n
		return nil
	})
	if err != nil {
		return "", 0, 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), files, total, nil
}

type assetDirState struct {
	Exists     bool
	Managed    bool
	Valid      bool
	Modified   bool
	Conflict   bool
	Reason     string
	Entry      *AssetLedgerEntry
	TreeSHA256 string
	Files      int
	Bytes      int64
}

func inspectAssetDirState(target string, ledger *AssetLedger, engine string, installPath string) (assetDirState, error) {
	fi, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if entry := assetLedgerEntryForPath(ledger, target); entry != nil {
				return assetDirState{Managed: true, Reason: "asset directory is missing", Entry: entry}, nil
			}
			return assetDirState{}, nil
		}
		return assetDirState{}, wrapErr(configedit.ExitOperational, "read", err, "stat asset directory %s", target)
	}
	st := assetDirState{Exists: true}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		st.Reason = "path is not a real directory"
		if assetLedgerEntryForPath(ledger, target) != nil {
			st.Managed = true
			st.Conflict = true
			st.Entry = assetLedgerEntryForPath(ledger, target)
		}
		return st, nil
	}
	entry := assetLedgerEntryForPath(ledger, target)
	if entry == nil {
		st.Reason = "no asset ledger entry"
		return st, nil
	}
	st.Managed = true
	st.Entry = entry
	marker, merr := readAssetMarker(target)
	if merr != nil {
		if errors.Is(merr, errAssetMarkerConflict) {
			st.Conflict = true
			st.Reason = merr.Error()
			return st, nil
		}
		st.Modified = true
		if errors.Is(merr, os.ErrNotExist) {
			st.Reason = "asset marker is missing"
		} else if errors.Is(merr, os.ErrPermission) {
			return assetDirState{}, wrapErr(configedit.ExitOperational, "read", merr, "read asset marker in %s", target)
		} else {
			st.Reason = "asset marker is invalid: " + merr.Error()
		}
		return st, nil
	}
	if marker.Engine != engine || !assetEntriesEqual(&marker.Entry, entry) {
		st.Modified = true
		st.Reason = "asset marker does not match the asset ledger"
		return st, nil
	}
	digest, files, size, derr := computeAssetTreeDigest(target)
	if derr != nil {
		var ce *configedit.Error
		if errors.As(derr, &ce) && ce.Code == configedit.ExitOperational {
			return assetDirState{}, derr
		}
		st.Modified = true
		st.Reason = "asset files were modified: " + derr.Error()
		return st, nil
	}
	st.TreeSHA256, st.Files, st.Bytes = digest, files, size
	if digest != entry.TreeDigest || files != entry.Files || size != entry.Bytes {
		st.Modified = true
		st.Reason = "asset files were modified"
		return st, nil
	}
	st.Valid = true
	return st, nil
}

func assetDirStateStatus(st assetDirState) string {
	if st.Conflict {
		return AssetStateConflict
	}
	if !st.Exists {
		if st.Managed {
			return AssetStateMissing
		}
		return AssetStateAvailable
	}
	if !st.Managed {
		return AssetStateUnmanaged
	}
	if st.Modified || !st.Valid {
		return AssetStateModified
	}
	return AssetStateInstalled
}
