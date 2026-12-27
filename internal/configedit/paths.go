package configedit

import (
	"os"
	"path/filepath"
	"strings"
)

// Paths is the resolved XDG path layout for voicego (ADR-0017 report §2.1).
// It mirrors internal/plugin/discovery.go's XDG rules: relative or root ("/")
// XDG values are ignored in favour of the HOME fallback, and an absent or
// unusable HOME is an error.
type Paths struct {
	Home        string
	ConfigHome  string // $XDG_CONFIG_HOME
	DataHome    string // $XDG_DATA_HOME
	StateHome   string // $XDG_STATE_HOME
	CacheHome   string // $XDG_CACHE_HOME
	RuntimeBase string // $XDG_RUNTIME_DIR when usable, else ""
}

// ResolvePaths resolves the process XDG paths from the environment.
func ResolvePaths() (Paths, error) {
	return ResolvePathsFromEnv(os.Getenv)
}

// ResolvePathsFromEnv resolves the XDG paths from getenv. It is the single
// injection point used by tests for hermetic XDG roots.
func ResolvePathsFromEnv(getenv func(string) string) (Paths, error) {
	home := strings.TrimSpace(getenv("HOME"))
	if home == "" || home == "/" || !filepath.IsAbs(home) {
		return Paths{}, errf(ExitOperational, "paths", "HOME is missing or unusable (got %q)", home)
	}
	home = filepath.Clean(home)
	if home == "/" {
		return Paths{}, errf(ExitOperational, "paths", "HOME is missing or unusable (got %q)", strings.TrimSpace(getenv("HOME")))
	}
	xdg := func(name, fallback string) string {
		if v := strings.TrimSpace(getenv(name)); v != "" && filepath.IsAbs(v) && filepath.Clean(v) != "/" {
			return filepath.Clean(v)
		}
		return filepath.Join(home, fallback)
	}
	p := Paths{
		Home:       home,
		ConfigHome: xdg("XDG_CONFIG_HOME", ".config"),
		DataHome:   xdg("XDG_DATA_HOME", ".local/share"),
		StateHome:  xdg("XDG_STATE_HOME", ".local/state"),
		CacheHome:  xdg("XDG_CACHE_HOME", ".cache"),
	}
	if rt := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); rt != "" && filepath.IsAbs(rt) && filepath.Clean(rt) != "/" {
		p.RuntimeBase = filepath.Clean(rt)
	}
	return p, nil
}

// zero reports whether every root is empty.
func (p Paths) zero() bool {
	return p.Home == "" && p.ConfigHome == "" && p.DataHome == "" && p.StateHome == "" && p.CacheHome == ""
}

// withDefaults fills any missing roots from the process environment.
func (p Paths) withDefaults() (Paths, error) {
	if p.zero() {
		return ResolvePaths()
	}
	env, err := ResolvePaths()
	if err != nil {
		// Allow explicitly constructed complete Paths without a usable HOME.
		if p.ConfigHome == "" || p.DataHome == "" || p.StateHome == "" || p.CacheHome == "" {
			return Paths{}, err
		}
		return p, nil
	}
	if p.Home == "" {
		p.Home = env.Home
	}
	if p.ConfigHome == "" {
		p.ConfigHome = env.ConfigHome
	}
	if p.DataHome == "" {
		p.DataHome = env.DataHome
	}
	if p.StateHome == "" {
		p.StateHome = env.StateHome
	}
	if p.CacheHome == "" {
		p.CacheHome = env.CacheHome
	}
	if p.RuntimeBase == "" {
		p.RuntimeBase = env.RuntimeBase
	}
	return p, nil
}

// ConfigDir is $XDG_CONFIG_HOME/voicego.
func (p Paths) ConfigDir() string { return filepath.Join(p.ConfigHome, "voicego") }

// RootConfig is the default user root config file.
func (p Paths) RootConfig() string { return filepath.Join(p.ConfigDir(), "voicego.toml") }

// SystemRootConfig is the system root config file (/etc/voicego/voicego.toml).
func (p Paths) SystemRootConfig() string { return "/etc/voicego/voicego.toml" }

// EngineDirs returns the user and system engines.d directories in precedence
// order (user first).
func (p Paths) EngineDirs() []string {
	return []string{
		filepath.Join(p.ConfigDir(), "engines.d"),
		"/etc/voicego/engines.d",
	}
}

// DropInDirs returns the engines.d directories for a specific root config in
// loader order (user dir first, then the root-sibling directory when it
// differs), mirroring config.Load's candidate list.
func (p Paths) DropInDirs(rootPath string) []string {
	user := p.EngineDirs()[0]
	out := []string{user}
	if rootPath != "" {
		sibling := filepath.Join(filepath.Dir(filepath.Clean(rootPath)), "engines.d")
		if filepath.Clean(sibling) != filepath.Clean(user) {
			out = append(out, sibling)
		}
	}
	return out
}

// EngineConfigDir is $XDG_CONFIG_HOME/voicego/engines.
func (p Paths) EngineConfigDir() string { return filepath.Join(p.ConfigDir(), "engines") }

// EngineConfigPath is the per-engine plugin config path for name.
func (p Paths) EngineConfigPath(name string) string {
	return filepath.Join(p.EngineConfigDir(), name+".toml")
}

// AssetLedgerDir is $XDG_STATE_HOME/voicego/assets.
func (p Paths) AssetLedgerDir() string { return filepath.Join(p.StateDir(), "assets") }

// EngineDataDir is $XDG_DATA_HOME/voicego/engines/<engine>/data.
func (p Paths) EngineDataDir(engine string) string {
	return filepath.Join(p.DataHome, "voicego", "engines", engine, "data")
}

// PluginDataDir is $XDG_DATA_HOME/voicego/plugins.
func (p Paths) PluginDataDir() string { return filepath.Join(p.DataHome, "voicego", "plugins") }

// StateDir is $XDG_STATE_HOME/voicego.
func (p Paths) StateDir() string { return filepath.Join(p.StateHome, "voicego") }

// MutationLock is the single CLI/plugin mutation lock path.
func (p Paths) MutationLock() string { return filepath.Join(p.StateDir(), "mutation.lock") }

// BackupsDir is $XDG_STATE_HOME/voicego/backups (parent of ctl/).
func (p Paths) BackupsDir() string { return filepath.Join(p.StateDir(), "backups") }

// BackupsCTLDir is $XDG_STATE_HOME/voicego/backups/ctl.
func (p Paths) BackupsCTLDir() string { return filepath.Join(p.BackupsDir(), "ctl") }

// CTLJournal is the config transaction journal path.
func (p Paths) CTLJournal() string { return filepath.Join(p.StateDir(), "ctl-journal.json") }

// PluginJournal is the plugin transaction journal path.
func (p Paths) PluginJournal() string { return filepath.Join(p.StateDir(), "plugin-journal.json") }

// LedgerDir is $XDG_STATE_HOME/voicego/plugins.
func (p Paths) LedgerDir() string { return filepath.Join(p.StateDir(), "plugins") }

// TmpDir is $XDG_STATE_HOME/voicego/tmp (staged deep-lint configs).
func (p Paths) TmpDir() string { return filepath.Join(p.StateDir(), "tmp") }

// StagingDir is $XDG_CACHE_HOME/voicego/tmp: private temporary trees for
// plugin install, asset extraction and preview staging. Keeping this under the
// XDG cache avoids large catalog assets filling a small shared /tmp tmpfs.
func (p Paths) StagingDir() string { return filepath.Join(p.CacheHome, "voicego", "tmp") }

// DownloadsDir is $XDG_CACHE_HOME/voicego/downloads.
func (p Paths) DownloadsDir() string { return filepath.Join(p.CacheHome, "voicego", "downloads") }

// CatalogDir is $XDG_CACHE_HOME/voicego/catalog.
func (p Paths) CatalogDir() string { return filepath.Join(p.CacheHome, "voicego", "catalog") }

// RuntimeDir returns the directory holding runtime.json: $XDG_RUNTIME_DIR/voicego
// when usable, else the documented fallback $XDG_STATE_HOME/voicego/run.
func (p Paths) RuntimeDir() string {
	if p.RuntimeBase != "" {
		return filepath.Join(p.RuntimeBase, "voicego")
	}
	return filepath.Join(p.StateHome, "voicego", "run")
}

// RuntimeFile is the daemon runtime.json path.
func (p Paths) RuntimeFile() string { return filepath.Join(p.RuntimeDir(), "runtime.json") }

// CheckEUID enforces the euid 0 policy: ctl refuses root unless --config was
// given explicitly; plugin commands always refuse root.
func CheckEUID(explicitConfig bool) error {
	if os.Geteuid() == 0 && !explicitConfig {
		return errf(ExitUsage, "euid", "refusing to run as root without an explicit --config path")
	}
	return nil
}

// CheckPluginEUID enforces the plugin command euid policy (always refuse root).
func CheckPluginEUID() error {
	if os.Geteuid() == 0 {
		return errf(ExitUsage, "euid", "refusing to run plugin commands as root")
	}
	return nil
}
