package pluginmgr

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"voicego/internal/configedit"
)

const (
	// LedgerSchemaVersion is the plugin ledger schema version.
	LedgerSchemaVersion = 1
	// PluginJournalSchemaVersion is the plugin transaction journal schema.
	PluginJournalSchemaVersion = 1
)

// Ledger status values.
const (
	LedgerStatusActive  = "active"
	LedgerStatusPending = "pending"
	LedgerStatusBroken  = "broken"
)

// Plugin journal operation and state values (report §8.7).
const (
	OpInstall  = "install"
	OpUpdate   = "update"
	OpRemove   = "remove"
	OpRollback = "rollback"

	OpAssetInstall = "asset-install"
	OpAssetUpdate  = "asset-update"
	OpAssetRemove  = "asset-remove"

	JournalStateStaged     = "STAGED"
	JournalStateActivating = "ACTIVATING"
	JournalStateFinalizing = "FINALIZING"
)

// LedgerSource records provenance for an installed version.
type LedgerSource struct {
	URL       string `json:"url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Size      int64  `json:"size,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Variant   string `json:"variant,omitempty"`
	LocalFile string `json:"local_file,omitempty"`
}

// VersionRecord is one installed version entry in the ledger.
type VersionRecord struct {
	Variant        string            `json:"variant,omitempty"`
	Signed         bool              `json:"signed"`
	KeyID          string            `json:"key_id,omitempty"`
	Source         LedgerSource      `json:"source"`
	InstalledAt    string            `json:"installed_at,omitempty"`
	Files          map[string]string `json:"files,omitempty"`
	ManifestSHA256 string            `json:"manifest_sha256,omitempty"`
}

// Ledger is $XDG_STATE_HOME/voicego/plugins/<name>.json schema 1.
type Ledger struct {
	SchemaVersion         int                       `json:"schema_version"`
	Engine                string                    `json:"engine"`
	Active                string                    `json:"active,omitempty"`
	Previous              string                    `json:"previous,omitempty"`
	Versions              map[string]*VersionRecord `json:"versions"`
	DropInPath            string                    `json:"dropin_path,omitempty"`
	DropInSHA256          string                    `json:"dropin_sha256,omitempty"`
	ConfigPath            string                    `json:"config_path,omitempty"`
	ConfigSeeded          bool                      `json:"config_seeded,omitempty"`
	ConfigSHA256AtInstall string                    `json:"config_sha256_at_install,omitempty"`
	Status                string                    `json:"status,omitempty"`
}

// PluginJournal is $XDG_STATE_HOME/voicego/plugin-journal.json schema 1,
// documented in report §8.7. Fields beyond the documented schema are additive
// recovery details that make crash reconciliation deterministic.
type PluginJournal struct {
	SchemaVersion       int               `json:"schema_version"`
	ID                  string            `json:"id,omitempty"`
	Op                  string            `json:"op"`
	State               string            `json:"state"`
	CreatedAt           string            `json:"created_at"`
	UpdatedAt           string            `json:"updated_at,omitempty"`
	Engine              string            `json:"engine"`
	TargetVersion       string            `json:"target_version,omitempty"`
	OldVersion          string            `json:"old_version,omitempty"`
	OldPrevious         string            `json:"old_previous,omitempty"`
	StagingDir          string            `json:"staging_dir,omitempty"`
	VersionDir          string            `json:"version_dir,omitempty"`
	SymlinkPath         string            `json:"symlink_path,omitempty"`
	OldSymlinkTarget    string            `json:"old_symlink_target,omitempty"`
	NewSymlinkTarget    string            `json:"new_symlink_target,omitempty"`
	ConfigBackupID      string            `json:"config_backup_id,omitempty"`
	ConfigEntriesHashes map[string]string `json:"config_entries_hashes,omitempty"`
	DropInCreated       bool              `json:"dropin_created,omitempty"`
	ConfigSeeded        bool              `json:"config_seeded,omitempty"`
	DropInRemoved       bool              `json:"dropin_removed,omitempty"`
	Purge               bool              `json:"purge,omitempty"`
	TrashDir            string            `json:"trash_dir,omitempty"`

	// Additive recovery details.
	DropInPath         string   `json:"dropin_path,omitempty"`
	ConfigPath         string   `json:"config_path,omitempty"`
	DropInBefore       []byte   `json:"dropin_before,omitempty"`
	DropInExisted      bool     `json:"dropin_existed,omitempty"`
	DropInAfter        []byte   `json:"dropin_after,omitempty"`
	DropInAfterExisted bool     `json:"dropin_after_existed,omitempty"`
	ConfigBefore       []byte   `json:"config_before,omitempty"`
	ConfigExisted      bool     `json:"config_existed,omitempty"`
	ConfigAfter        []byte   `json:"config_after,omitempty"`
	ConfigAfterExisted bool     `json:"config_after_existed,omitempty"`
	OldLedger          *Ledger  `json:"old_ledger,omitempty"`
	NewLedger          *Ledger  `json:"new_ledger,omitempty"`
	TrashDirs          []string `json:"trash_dirs,omitempty"`

	// Additional recovery details for remove/update reuse.
	TrashMoves        map[string]string `json:"trash_moves,omitempty"`
	VersionDirCreated bool              `json:"version_dir_created,omitempty"`
	DropInModeBefore  uint32            `json:"dropin_mode_before,omitempty"`
	ConfigModeBefore  uint32            `json:"config_mode_before,omitempty"`
	// ConfigIntermediate captures a config state written by an earlier stage
	// of a combined fresh-install transaction before asset seeds were applied.
	ConfigIntermediate        []byte `json:"config_intermediate,omitempty"`
	ConfigIntermediateExisted bool   `json:"config_intermediate_existed,omitempty"`

	// Generic asset transaction details. Asset trees are committed through
	// sibling staging/backup moves and an asset ledger update; recovery checks
	// marker and tree-digest equality before deleting or restoring anything.
	AssetTxn         bool               `json:"asset_txn,omitempty"`
	AssetOp          string             `json:"asset_op,omitempty"`
	AssetPending     bool               `json:"asset_pending,omitempty"`
	OldAssetLedger   *AssetLedger       `json:"old_asset_ledger,omitempty"`
	NewAssetLedger   *AssetLedger       `json:"new_asset_ledger,omitempty"`
	AssetStagingDirs []string           `json:"asset_staging_dirs,omitempty"`
	AssetTargetDirs  []string           `json:"asset_target_dirs,omitempty"`
	AssetBackupDirs  []string           `json:"asset_backup_dirs,omitempty"`
	AssetRootDirs    []string           `json:"asset_root_dirs,omitempty"`
	AssetTrashDirs   []string           `json:"asset_trash_dirs,omitempty"`
	AssetMoves       []AssetJournalMove `json:"asset_moves,omitempty"`
}

// AssetJournalMove records one prepared directory move for crash recovery.
type AssetJournalMove struct {
	Target  string `json:"target"`
	Staged  string `json:"staged,omitempty"`
	Backup  string `json:"backup,omitempty"`
	HadOld  bool   `json:"had_old,omitempty"`
	Removed bool   `json:"removed,omitempty"`
}

func ledgerPath(paths configedit.Paths, name string) string {
	return filepath.Join(paths.LedgerDir(), name+".json")
}

// LedgerExists reports whether a ledger file exists for name.
func LedgerExists(paths configedit.Paths, name string) bool {
	_, err := os.Lstat(ledgerPath(paths, name))
	return err == nil
}

// LoadLedger reads the ledger for name. The boolean is false when absent.
func LoadLedger(paths configedit.Paths, name string) (*Ledger, bool, error) {
	if !validEngineName(name) {
		return nil, false, validationf("invalid plugin name %q", name)
	}
	p := ledgerPath(paths, name)
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, wrapErr(configedit.ExitOperational, "ledger", err, "stat ledger %s", p)
	}
	if !fi.Mode().IsRegular() {
		return nil, false, conflictf("ledger %s is not a regular file", p)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, false, validationf("ledger %s has unsafe permissions %04o (want 0600)", p, fi.Mode().Perm())
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, false, wrapErr(configedit.ExitOperational, "ledger", err, "read ledger %s", p)
	}
	var l Ledger
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, false, validationf("ledger %s is invalid JSON: %v", p, err)
	}
	if l.SchemaVersion != LedgerSchemaVersion {
		return nil, false, validationf("ledger %s has unsupported schema_version %d", p, l.SchemaVersion)
	}
	if l.Engine == "" {
		l.Engine = name
	}
	if l.Engine != name {
		return nil, false, validationf("ledger %s is for engine %q, not %q", p, l.Engine, name)
	}
	if l.Versions == nil {
		l.Versions = map[string]*VersionRecord{}
	}
	return &l, true, nil
}

// SaveLedger atomically writes a 0600 ledger with fsync.
func SaveLedger(paths configedit.Paths, l *Ledger) error {
	if l == nil || !validEngineName(l.Engine) {
		return validationf("cannot save ledger with invalid engine")
	}
	if l.SchemaVersion == 0 {
		l.SchemaVersion = LedgerSchemaVersion
	}
	dir := paths.LedgerDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "ledger", err, "create ledger directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "ledger", err, "chmod ledger directory")
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return wrapErr(configedit.ExitOperational, "ledger", err, "encode ledger")
	}
	data = append(data, '\n')
	if err := atomicWriteFile(ledgerPath(paths, l.Engine), data, 0o600); err != nil {
		return wrapErr(configedit.ExitOperational, "ledger", err, "write ledger")
	}
	return nil
}

// DeleteLedger removes the ledger for name.
func DeleteLedger(paths configedit.Paths, name string) error {
	p := ledgerPath(paths, name)
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapErr(configedit.ExitOperational, "ledger", err, "remove ledger %s", p)
	}
	if err := syncDir(paths.LedgerDir()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapErr(configedit.ExitOperational, "ledger", err, "sync ledger directory")
	}
	return nil
}

// ListLedgerNames returns sorted engine names that have ledgers.
func ListLedgerNames(paths configedit.Paths) ([]string, error) {
	entries, err := os.ReadDir(paths.LedgerDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, wrapErr(configedit.ExitOperational, "ledger", err, "list ledger directory")
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		names = append(names, strings.TrimSuffix(e.Name(), ".json"))
	}
	sort.Strings(names)
	return names, nil
}

// LedgerFileHashes converts a manifest's file table into ledger format
// ("sha256:<hex>").
func LedgerFileHashes(m *Manifest) map[string]string {
	out := make(map[string]string, len(m.Files))
	for rel, fe := range m.Files {
		out[rel] = "sha256:" + strings.ToLower(fe.SHA256)
	}
	return out
}

// ParseLedgerHash extracts the hex hash from a ledger files value.
func ParseLedgerHash(v string) string {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "sha256:") {
		return strings.TrimPrefix(v, "sha256:")
	}
	return v
}

// NowStamp returns an RFC3339 UTC timestamp for ledger/journal records.
func NowStamp(now func() time.Time) string {
	if now == nil {
		now = time.Now
	}
	return now().UTC().Format(time.RFC3339)
}

func newTxnID(now func() time.Time) string {
	if now == nil {
		now = time.Now
	}
	// Time-ordered random-ish id (configedit transaction ids are timestamp
	// based too; uniqueness within a process is enough for a single journal).
	t := now().UTC().Format("20060102T150405.000000000")
	return "plugin-" + strings.ReplaceAll(t, ".", "") + "-" + randomHex(6)
}

func writePluginJournal(paths configedit.Paths, j *PluginJournal) error {
	if j == nil {
		return errors.New("nil plugin journal")
	}
	if j.SchemaVersion == 0 {
		j.SchemaVersion = PluginJournalSchemaVersion
	}
	dir := paths.StateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "journal", err, "create state directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return wrapErr(configedit.ExitOperational, "journal", err, "chmod state directory")
	}
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return wrapErr(configedit.ExitOperational, "journal", err, "encode plugin journal")
	}
	data = append(data, '\n')
	if err := atomicWriteFile(paths.PluginJournal(), data, 0o600); err != nil {
		return wrapErr(configedit.ExitOperational, "journal", err, "write plugin journal")
	}
	return nil
}

func loadPluginJournal(paths configedit.Paths) (*PluginJournal, bool, error) {
	p := paths.PluginJournal()
	fi, err := os.Lstat(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, wrapErr(configedit.ExitOperational, "journal", err, "stat plugin journal")
	}
	if !fi.Mode().IsRegular() {
		return nil, false, conflictf("plugin journal %s is not a regular file", p)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, false, wrapErr(configedit.ExitOperational, "journal", err, "read plugin journal")
	}
	var j PluginJournal
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, false, conflictf("plugin journal %s is invalid JSON: %v", p, err)
	}
	if j.SchemaVersion != PluginJournalSchemaVersion {
		return nil, false, conflictf("plugin journal %s has unsupported schema_version %d", p, j.SchemaVersion)
	}
	if !validEngineName(j.Engine) {
		return nil, false, conflictf("plugin journal %s has invalid engine %q", p, j.Engine)
	}
	switch j.Op {
	case OpInstall, OpUpdate, OpRemove, OpRollback, OpAssetInstall, OpAssetUpdate, OpAssetRemove:
	default:
		return nil, false, conflictf("plugin journal %s has invalid op %q", p, j.Op)
	}
	if j.AssetTxn && !j.AssetPending && (j.AssetOp == "" || j.AssetOp == OpAssetInstall) && j.OldAssetLedger == nil && j.NewAssetLedger == nil {
		return nil, false, conflictf("plugin journal %s has incomplete asset transaction", p)
	}
	switch j.State {
	case JournalStateStaged, JournalStateActivating, JournalStateFinalizing:
	default:
		return nil, false, conflictf("plugin journal %s has invalid state %q", p, j.State)
	}
	return &j, true, nil
}

func removePluginJournal(paths configedit.Paths) error {
	p := paths.PluginJournal()
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return wrapErr(configedit.ExitOperational, "journal", err, "remove plugin journal")
	}
	return syncDir(paths.StateDir())
}

// fileSHA256Hex reads a regular file and returns its lowercase SHA-256.
func fileSHA256Hex(path string) (string, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if !fi.Mode().IsRegular() {
		return "", true, validationf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", true, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", true, err
	}
	return hex.EncodeToString(h.Sum(nil)), true, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "000000000000"
	}
	return hex.EncodeToString(b)
}
