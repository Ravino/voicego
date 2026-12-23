package configedit

import (
	"context"
	"log/slog"
	"os"
	"time"

	"voicego/internal/lint"
	enginehost "voicego/internal/plugin"
)

// Diagnostic is the structured validation finding shared with internal/lint.
type Diagnostic = lint.Diagnostic

// Severity aliases for callers that do not import internal/lint directly.
const (
	SeverityError   = lint.SeverityError
	SeverityWarning = lint.SeverityWarning
	SeverityInfo    = lint.SeverityInfo
)

// Op identifies a configedit edit operation.
type Op string

const (
	OpSet            Op = "set"
	OpUnset          Op = "unset"
	OpAddEngine      Op = "add-engine"
	OpRemoveEngine   Op = "remove-engine"
	OpEnableEngine   Op = "enable-engine"
	OpDisableEngine  Op = "disable-engine"
	OpAddEndpoint    Op = "add-endpoint"
	OpRemoveEndpoint Op = "remove-endpoint"
	OpSeedFile       Op = "seed-file"
	OpReplaceFile    Op = "replace-file"
	OpDeleteFile     Op = "delete-file"
	OpSeedKey        Op = "seed-key"
)

// EngineSpec describes an engine root entry edit.
type EngineSpec struct {
	Name         string
	Enabled      *bool
	Load         string
	Config       string
	Validate     string
	OutputModule string
}

// EndpointSpec describes an output endpoint edit.
type EndpointSpec struct {
	ID       string
	Kind     string // output "name" key (alsa, pipewire, jack2, null, ...)
	Template string // optional pre-rendered file contents; empty renders endpoint/name
	Extra    map[string]any
}

// Edit is one plan input. Selector is used by OpSet/OpUnset; Engine by the
// engine verbs; Endpoint by the endpoint verbs.
type Edit struct {
	Selector     string
	Op           Op
	Value        any
	Engine       *EngineSpec
	Endpoint     *EndpointSpec
	Name         string
	Path         string
	Content      []byte
	Force        bool
	Create       bool
	AllowNewKey  bool
	DeleteFile   bool
	ForceDefault string
	SeedTag      string
}

// FileChange is one file mutation in a ChangeSet. Existed and Mode describe
// the pre-apply target (Mode is the pre-apply mode; for a brand new file it is
// 0600). Delete marks a file removal; After is ignored then. WriteMode is the
// mode applied when the file is written (zero means Mode, or 0600 when new).
type FileChange struct {
	LogicalPath  string
	ResolvedPath string
	Existed      bool
	Mode         os.FileMode
	ModeString   string
	Before       []byte
	After        []byte
	AfterExists  bool
	Delete       bool
	WriteMode    os.FileMode
	PreSHA256    string
	PostSHA256   string
}

// SeedOutcome reports the result of one OpSeedKey edit.
type SeedOutcome struct {
	Tag      string
	Selector string
	Value    any
	Applied  bool
	Skipped  bool
	Reason   string
}

// ChangeSet is the complete plan for one atomic multi-file edit transaction.
type ChangeSet struct {
	ID              string
	CreatedAt       time.Time
	Command         string
	Files           []FileChange
	Summary         []string
	Warnings        []string
	RestartRequired bool
	Overlay         map[string][]byte
	SeedOutcomes    []SeedOutcome
}

// ApplyOptions tunes Apply/ApplyLocked.
type ApplyOptions struct {
	Deep                bool
	Force               bool // used by revert --force to bypass validation failures
	DryRun              bool
	ActorUID            int
	Command             string
	SkipPluginReconcile bool
}

// ValidateOptions configures Validate.
type ValidateOptions struct {
	Deep    bool
	Timeout time.Duration
	Logger  *slog.Logger
	WorkDir string
}

// PlanOptions tunes Plan.
type PlanOptions struct {
	BaseOverlay map[string][]byte
	ID          string
}

// EngineInfo is one row of engine list.
type EngineInfo struct {
	Name          string `json:"name"`
	Source        string `json:"source"` // root or drop-in
	SourcePath    string `json:"source_path,omitempty"`
	DropIn        bool   `json:"drop_in,omitempty"`
	Enabled       bool   `json:"enabled"`
	EnabledSet    bool   `json:"enabled_set,omitempty"`
	Load          string `json:"load,omitempty"`
	Config        string `json:"config,omitempty"`
	Validate      string `json:"validate,omitempty"`
	OutputModule  string `json:"output_module,omitempty"`
	SchemaVersion int    `json:"config_schema_version,omitempty"`
}

// EndpointInfo is one row of endpoint list/show.
type EndpointInfo struct {
	ID                  string         `json:"id"`
	Kind                string         `json:"kind"`
	Path                string         `json:"path"`
	ResolvedPath        string         `json:"resolved_path,omitempty"`
	Included            bool           `json:"included"`
	Exists              bool           `json:"exists"`
	Keys                map[string]any `json:"keys,omitempty"`
	DefaultOutputModule bool           `json:"default_output_module,omitempty"`
	EngineOverrides     []string       `json:"engine_overrides,omitempty"`
}

// EngineMetadata is the plugin metadata resolved for an engine by IDResolver.
type EngineMetadata struct {
	Found         bool
	Manifest      *enginehost.PluginManifest
	Schema        *enginehost.PluginConfigSchema // only schema version 1
	SchemaVersion int
	HasSchema     bool
	Template      []byte
	HasTemplate   bool
	Location      string
	LookupErr     error
	TemplateErr   error
	Warning       string
}

// IDResolver resolves per-engine plugin metadata (manifest config_schema and
// config template). The CLI and plugin manager inject their resolver; the
// default uses enginehost.DefaultManifestLookupOptions.
type IDResolver interface {
	ResolveEngineConfig(name string) EngineMetadata
}

// DefaultResolver resolves plugin manifests using Paths' XDG state/data roots.
type DefaultResolver struct {
	Options enginehost.ManifestLookupOptions
}

// ResolveEngineConfig implements IDResolver.
func (r DefaultResolver) ResolveEngineConfig(name string) EngineMetadata {
	opts := r.Options
	if opts.StateHome == "" && opts.DataHome == "" && opts.Prefix == "" && opts.CoreDirs == nil {
		def := enginehost.DefaultManifestLookupOptions()
		opts = def
	}
	return resolveEngineMetadata(name, opts)
}

// Failpoint step names. A FailpointFunc returning an error wrapping
// ErrSimulatedCrash aborts without rollback/cleanup to emulate process death.
const (
	StepBeforeBackup          = "before-backup"
	StepAfterBackup           = "after-backup"
	StepAfterTemps            = "after-temps"
	StepAfterJournalPrepared  = "after-journal-prepared"
	StepBeforeRename          = "before-rename"
	StepAfterRenames          = "after-renames"
	StepAfterJournalCommitted = "after-journal-committed"
	StepAfterJournalRemoved   = "after-journal-removed"
	StepRollback              = "rollback"
)

// ErrSimulatedCrash may be returned by a FailpointFunc to emulate a process
// crash at that point: no rollback and no cleanup is performed.
var ErrSimulatedCrash = errSimulatedCrash{}

type errSimulatedCrash struct{}

func (errSimulatedCrash) Error() string { return "configedit: simulated crash" }
func (errSimulatedCrash) Is(target error) bool {
	_, ok := target.(errSimulatedCrash)
	return ok
}

// FailpointFunc is the minimal crash-injection hook (W8a harness plugs in
// here). Returning an error fails the operation; ErrSimulatedCrash leaves the
// journal, backup and temps exactly as a killed process would.
type FailpointFunc func(step string) error

// PluginReconcileFunc reconciles the plugin manager journal before config
// recovery. It is supplied by the plugin manager (W6b).
type PluginReconcileFunc func(ctx context.Context, locked bool) ([]RecoveryEvent, error)

// RecoveryEvent describes one journal reconciliation action.
type RecoveryEvent struct {
	Journal string   `json:"journal"`
	ID      string   `json:"id,omitempty"`
	Action  string   `json:"action"` // rolled-back, committed, removed-temp, conflict
	Paths   []string `json:"paths,omitempty"`
	Message string   `json:"message,omitempty"`
}

// BackupID is a backup directory basename under backups/ctl.
type BackupID = string

// BackupInfo is one listed backup.
type BackupInfo struct {
	ID           string         `json:"id"`
	Path         string         `json:"path"`
	CreatedAt    time.Time      `json:"created_at"`
	CreatedAtRaw string         `json:"created_at_raw,omitempty"`
	Command      string         `json:"command,omitempty"`
	ActorUID     int            `json:"actor_uid,omitempty"`
	Entries      []JournalEntry `json:"entries,omitempty"`
}

// JournalState is PREPARED or COMMITTED.
type JournalState string

const (
	JournalPrepared  JournalState = "PREPARED"
	JournalCommitted JournalState = "COMMITTED"
)

// JournalEntry is one file record in the ctl journal and backup manifest.
// PostSHA256 empty means the post-state is absent (file deleted).
type JournalEntry struct {
	LogicalPath  string `json:"logical_path"`
	ResolvedPath string `json:"resolved_path"`
	Existed      bool   `json:"existed"`
	Mode         string `json:"mode"`
	PreSHA256    string `json:"pre_sha256"`
	PostSHA256   string `json:"post_sha256"`
	BackupFile   string `json:"backup_file,omitempty"`
	TmpPath      string `json:"tmp_path,omitempty"`
}

// Journal is $XDG_STATE_HOME/voicego/ctl-journal.json schema 1.
type Journal struct {
	SchemaVersion int            `json:"schema_version"`
	State         JournalState   `json:"state"`
	ID            string         `json:"id"`
	CreatedAt     string         `json:"created_at"`
	Command       string         `json:"command,omitempty"`
	BackupDir     string         `json:"backup_dir"`
	Entries       []JournalEntry `json:"entries"`
}

// BackupManifest is backups/ctl/<id>/manifest.json.
type BackupManifest struct {
	SchemaVersion int            `json:"schema_version"`
	ID            string         `json:"id,omitempty"`
	CreatedAt     string         `json:"created_at"`
	Command       string         `json:"command,omitempty"`
	ActorUID      int            `json:"actor_uid"`
	Entries       []JournalEntry `json:"entries"`
}
