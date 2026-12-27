package pluginmgr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// stagingBaseCandidates returns the candidate parents for private install /
// extraction staging directories. An explicit absolute TMPDIR is honored
// first; otherwise, and as a fallback when TMPDIR is unusable, voicego uses
// its own directory under the XDG cache root (e.g. $XDG_CACHE_HOME/voicego/tmp)
// instead of os.TempDir(), so large catalog assets do not consume a small
// shared /tmp tmpfs.
func stagingBaseCandidates(getenv func(string) string, stagingDir string) []string {
	var bases []string
	if getenv != nil {
		if td := strings.TrimSpace(getenv("TMPDIR")); td != "" && filepath.IsAbs(td) && filepath.Clean(td) != "/" {
			bases = append(bases, filepath.Clean(td))
		}
	}
	if dir := strings.TrimSpace(stagingDir); dir != "" && filepath.IsAbs(dir) && filepath.Clean(dir) != "/" {
		bases = append(bases, filepath.Clean(dir))
	}
	if len(bases) == 0 {
		bases = append(bases, os.TempDir())
	}
	return bases
}

// newPrivateStagingDir creates a private 0700 temporary directory with prefix
// under the first usable staging base. Base creation/writability failures
// (for example an unwritable or non-directory TMPDIR) fall through to the next
// candidate; the caller owns cleanup of the returned directory.
func newPrivateStagingDir(getenv func(string) string, stagingDir, prefix string) (string, error) {
	var attempts []string
	for _, base := range stagingBaseCandidates(getenv, stagingDir) {
		if err := os.MkdirAll(base, 0o700); err != nil {
			attempts = append(attempts, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		info, err := os.Stat(base)
		if err == nil && !info.IsDir() {
			err = fmt.Errorf("not a directory")
		}
		if err != nil {
			attempts = append(attempts, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		dir, err := os.MkdirTemp(base, prefix)
		if err != nil {
			attempts = append(attempts, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			_ = os.RemoveAll(dir)
			attempts = append(attempts, fmt.Sprintf("%s: %v", base, err))
			continue
		}
		return dir, nil
	}
	return "", fmt.Errorf("no usable staging directory (%s)", strings.Join(attempts, "; "))
}

// newStagingDir creates a private temporary directory for plugin install,
// asset extraction or preview staging. Callers remove it on success/failure.
func (m *Manager) newStagingDir(prefix string) (string, error) {
	return newPrivateStagingDir(m.Getenv, m.Paths.StagingDir(), prefix)
}

// defaultStagingDir resolves the process XDG cache staging directory for
// standalone extraction helpers that have no Manager paths.
func defaultStagingDir() string {
	if cache, err := os.UserCacheDir(); err == nil && strings.TrimSpace(cache) != "" {
		return filepath.Join(cache, "voicego", "tmp")
	}
	return ""
}
