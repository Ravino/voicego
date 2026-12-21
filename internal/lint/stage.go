// Package lint implements deep configuration validation for voicego
// (ADR-0017 §5.5): config load + schema validation, plugin discovery and
// supervisor boot with staged engine configs, catalog/default checks, and
// engine-config schema validation helpers for plugin install/preflight.
//
// It deliberately imports only internal/config and internal/plugin (the
// engine host) plus the standard library; it never imports sinks, dispatch or
// transports and never binds a listener other than claiming an inherited
// systemd UNIX socket activation fd before engines spawn.
package lint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// ConfigStaging owns a unique 0700 directory under the configured work dir
// holding 0600 candidate config files. Staged files are removed by Close; the
// caller never points an engine at an operator-owned file while validating a
// candidate config.
type ConfigStaging struct {
	dir    string
	seq    int
	closed bool
}

// NewConfigStaging creates a fresh 0700 staging directory under workDir. An
// empty workDir selects $XDG_RUNTIME_DIR/voicego when available, else
// $XDG_STATE_HOME/voicego/tmp, else ~/.local/state/voicego/tmp, else a
// per-uid directory under os.TempDir(). The work dir itself must not be
// group- or world-writable and must be owned by the current user.
func NewConfigStaging(workDir string) (*ConfigStaging, error) {
	base, err := ResolveWorkDir(workDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, fmt.Errorf("create staging work dir %s: %w", base, err)
	}
	if err := checkPrivateDir(base); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(base, "voicego-lint-")
	if err != nil {
		return nil, fmt.Errorf("create staging dir under %s: %w", base, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("chmod staging dir %s: %w", dir, err)
	}
	if err := checkPrivateDir(dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &ConfigStaging{dir: dir}, nil
}

// ResolveWorkDir resolves the staging base directory without creating it.
func ResolveWorkDir(workDir string) (string, error) {
	if w := strings.TrimSpace(workDir); w != "" {
		if !filepath.IsAbs(w) {
			return "", fmt.Errorf("staging work dir %q must be an absolute path", w)
		}
		return filepath.Clean(w), nil
	}
	if rt := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); rt != "" && filepath.IsAbs(rt) && filepath.Clean(rt) != "/" {
		return filepath.Join(filepath.Clean(rt), "voicego"), nil
	}
	if st := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); st != "" && filepath.IsAbs(st) {
		return filepath.Join(filepath.Clean(st), "voicego", "tmp"), nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && filepath.IsAbs(home) {
		return filepath.Join(filepath.Clean(home), ".local", "state", "voicego", "tmp"), nil
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("voicego-%d", os.Geteuid()), "tmp"), nil
}

func checkPrivateDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("stat staging dir %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("staging dir %s is not a directory", dir)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("staging dir %s is a symlink", dir)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("staging dir %s is group/world writable (mode %04o)", dir, fi.Mode().Perm())
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("staging dir %s is not owned by the current user", dir)
	}
	return nil
}

// Dir returns the staging directory path (empty after Close).
func (s *ConfigStaging) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// StageEngineConfig stores candidate engine config bytes in a 0600 file named
// after engineName and returns its path.
func (s *ConfigStaging) StageEngineConfig(engineName string, data []byte) (string, error) {
	return s.stage("engine-"+engineName, ".toml", data)
}

// StageFile stores data in a 0600 file under the staging directory. prefix is
// sanitized to a single safe filename component; ext is appended verbatim.
func (s *ConfigStaging) StageFile(prefix, ext string, data []byte) (string, error) {
	return s.stage(prefix, ext, data)
}

func (s *ConfigStaging) stage(prefix, ext string, data []byte) (string, error) {
	if s == nil {
		return "", errors.New("staging is not initialized")
	}
	if s.closed {
		return "", errors.New("staging directory is closed")
	}
	if s.dir == "" {
		return "", errors.New("staging directory is not initialized")
	}
	s.seq++
	safe := sanitizeFilenameComponent(prefix)
	name := fmt.Sprintf("%s-%d%s", safe, s.seq, ext)
	path := filepath.Join(s.dir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create staged config %s: %w", name, err)
	}
	// Chmod is explicit so a restrictive/odd umask cannot widen or strip the
	// required 0600 mode.
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("chmod staged config %s: %w", name, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("write staged config %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", fmt.Errorf("close staged config %s: %w", name, err)
	}
	return path, nil
}

// Close removes the staging directory and every staged file. It is idempotent.
func (s *ConfigStaging) Close() error {
	if s == nil || s.closed {
		return nil
	}
	s.closed = true
	dir := s.dir
	s.dir = ""
	if dir == "" {
		return nil
	}
	return os.RemoveAll(dir)
}

func sanitizeFilenameComponent(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		out = "config"
	}
	if len(out) > 80 {
		out = out[:80]
	}
	return out
}

// StageEngineConfig is a one-shot helper for plugin preflight/conformance:
// it creates a private staging directory under workDir, writes candidate
// bytes to a 0600 TOML file, and returns the path plus an idempotent cleanup
// function that removes the directory. The caller must call cleanup when the
// conformance run finishes. No user config path is read or modified.
func StageEngineConfig(workDir, engineName string, data []byte) (path string, cleanup func(), err error) {
	st, err := NewConfigStaging(workDir)
	if err != nil {
		return "", nil, err
	}
	path, err = st.StageEngineConfig(engineName, data)
	if err != nil {
		_ = st.Close()
		return "", nil, err
	}
	var once sync.Once
	cleanup = func() {
		once.Do(func() { _ = st.Close() })
	}
	return path, cleanup, nil
}
