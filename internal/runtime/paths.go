package runtime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Paths is the runtime-relevant subset of voicego's XDG paths. It mirrors the
// resolution rules used by internal/plugin/discovery.go and internal/configedit
// (whose internal types this package does not import, so runtime can stay a
// leaf dependency for both daemon and ctl):
//   - relative or root ("/") XDG values are ignored in favour of HOME fallback;
//   - an absent/unusable HOME is an error when a state fallback is needed;
//   - RuntimeBase is $XDG_RUNTIME_DIR when set to an absolute non-root path.
type Paths struct {
	Home        string
	ConfigHome  string
	DataHome    string
	StateHome   string
	CacheHome   string
	RuntimeBase string
}

// ResolvePaths resolves XDG paths from the process environment.
func ResolvePaths() (Paths, error) {
	return ResolvePathsFromEnv(os.Getenv)
}

// ResolvePathsFromEnv resolves XDG paths from getenv (test injection point).
func ResolvePathsFromEnv(getenv func(string) string) (Paths, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	home := cleanAbs(getenv("HOME"))
	if home == "" {
		return Paths{}, fmt.Errorf("runtime: HOME is missing or unusable (got %q)", strings.TrimSpace(getenv("HOME")))
	}
	xdg := func(name, fallback string) string {
		if v := cleanAbs(getenv(name)); v != "" {
			return v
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
	if rt := cleanAbs(getenv("XDG_RUNTIME_DIR")); rt != "" {
		p.RuntimeBase = rt
	}
	return p, nil
}

func cleanAbs(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || !filepath.IsAbs(v) {
		return ""
	}
	v = filepath.Clean(v)
	if v == "/" {
		return ""
	}
	return v
}

// RuntimeDir returns the preferred runtime-state directory path for these
// paths without creating or validating it: $XDG_RUNTIME_DIR/voicego when
// RuntimeBase is set, else $XDG_STATE_HOME/voicego/run. It returns "" if
// neither root is available. Callers that must handle an unusable
// XDG_RUNTIME_DIR should use ResolveRuntimeDir/ResolveRuntimeDirFromEnv.
func (p Paths) RuntimeDir() string {
	if p.RuntimeBase != "" {
		return filepath.Join(p.RuntimeBase, RuntimeDirName)
	}
	if p.StateHome != "" {
		return filepath.Join(p.StateHome, RuntimeDirName, "run")
	}
	return ""
}

// RuntimeFile returns the selected runtime.json path ("" if no runtime root).
func (p Paths) RuntimeFile() string {
	dir := p.RuntimeDir()
	if dir == "" {
		return ""
	}
	return RuntimeFilePath(dir)
}

// RuntimeFilePath returns dir/runtime.json.
func RuntimeFilePath(dir string) string {
	return filepath.Join(dir, RuntimeFileName)
}

// EnsureRuntimeDir creates dir (and parents) with mode 0700 and verifies that
// the final path is a real directory owned by the effective uid, tightening an
// existing directory to 0700. Symlinks / non-directories / foreign owners are
// rejected so status files and reload verification cannot be redirected.
func EnsureRuntimeDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("runtime: empty runtime dir")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("runtime: create runtime dir %s: %w", dir, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("runtime: stat runtime dir %s: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("runtime: %s is not a real directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("runtime: stat runtime dir %s: missing uid", dir)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("runtime: runtime dir %s owned by uid %d, want %d", dir, st.Uid, os.Geteuid())
	}
	if fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("runtime: chmod runtime dir %s 0700: %w", dir, err)
		}
	}
	return nil
}

// ResolveRuntimeDir determines and securely creates the daemon runtime
// directory from the process environment.
func ResolveRuntimeDir() (string, error) {
	return ResolveRuntimeDirFromEnv(os.Getenv)
}

// ResolveRuntimeDirFromEnv resolves $XDG_RUNTIME_DIR/voicego (0700) first; if
// XDG_RUNTIME_DIR is unset or that directory is unusable (cannot be created as
// a private real directory), it falls back to
// $XDG_STATE_HOME/voicego/run (0700; XDG_STATE_HOME defaults to
// $HOME/.local/state). It returns the created directory path.
func ResolveRuntimeDirFromEnv(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	var runtimeErr error
	if base := cleanAbs(getenv("XDG_RUNTIME_DIR")); base != "" {
		cand := filepath.Join(base, RuntimeDirName)
		if err := EnsureRuntimeDir(cand); err == nil {
			return cand, nil
		} else {
			runtimeErr = err
		}
	}
	stateHome := cleanAbs(getenv("XDG_STATE_HOME"))
	if stateHome == "" {
		home := cleanAbs(getenv("HOME"))
		if home == "" {
			if runtimeErr != nil {
				return "", fmt.Errorf("runtime: XDG_RUNTIME_DIR unusable (%v) and HOME is missing or unusable", runtimeErr)
			}
			return "", fmt.Errorf("runtime: HOME is missing or unusable")
		}
		stateHome = filepath.Join(home, ".local", "state")
	}
	cand := filepath.Join(stateHome, RuntimeDirName, "run")
	if err := EnsureRuntimeDir(cand); err != nil {
		if runtimeErr != nil {
			return "", fmt.Errorf("runtime: no usable runtime dir: XDG_RUNTIME_DIR/voicego: %v; state fallback: %w", runtimeErr, err)
		}
		return "", err
	}
	return cand, nil
}
