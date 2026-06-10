package enginehost

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// binaryPrefix is the FROZEN engine-binary naming prefix (SPEC_V2 §4.1,
// ARCHITECTURE_V2.md). The <name> is the suffix after it.
const binaryPrefix = "voicego-engine-"

// Default FHS search directories (SPEC_V2 §4.1), in order. plugin_dir (if set)
// is PREPENDED to these (D-V2-2), not a replacement.
const (
	fhsLibexec      = "/usr/libexec/voicego"
	fhsLocalLibexec = "/usr/local/libexec/voicego"
)

// Discovered is one engine binary found on the search path (SPEC_V2 §4.1).
type Discovered struct {
	// Name is the <name> suffix after "voicego-engine-" (e.g. "espeak-ng").
	Name string
	// Path is the absolute path to the executable binary.
	Path string
	// Dir is the search directory it was found in (for logging which dir won a
	// shadowing race).
	Dir string
}

// SearchDirs builds the resolved search order (SPEC_V2 §4.1, D-V2-2): pluginDir
// (if non-empty) PREPENDED, then the two FHS dirs. Duplicate entries (e.g.
// pluginDir == an FHS dir) are de-duplicated keeping first position.
func SearchDirs(pluginDir string) []string {
	dirs := make([]string, 0, 3)
	seen := make(map[string]struct{}, 3)
	add := func(d string) {
		if d == "" {
			return
		}
		if _, ok := seen[d]; ok {
			return
		}
		seen[d] = struct{}{}
		dirs = append(dirs, d)
	}
	add(pluginDir) // prepended: shadows same-named FHS binaries (first match wins)
	add(fhsLibexec)
	add(fhsLocalLibexec)
	return dirs
}

// ErrDuplicateInDir reports two binaries claiming the same <name> within a
// SINGLE search directory — a fatal config/install error (SPEC_V2 §5.3,
// mirroring the in-process duplicate-Register panic as a boot error). This is
// distinct from the cross-dir shadowing case, which is resolved silently
// (first dir wins, §4.1).
var ErrDuplicateInDir = errors.New("duplicate engine name in one search dir")

// Discover scans the resolved search dirs (SearchDirs(pluginDir)) for executable
// voicego-engine-<name> binaries and returns them keyed by <name> (SPEC_V2
// §4.1). Resolution rules:
//
//   - First match by <name> WINS across dirs: a binary in an earlier dir
//     (pluginDir, then /usr/libexec, then /usr/local/libexec) shadows a
//     same-named binary later (D-V2-2). The shadowed one is logged at debug.
//   - A missing search dir is not an error — it is skipped (logged at debug).
//   - A non-executable file matching the prefix is skipped (logged at debug):
//     SPEC §4.1 matches "executable files".
//   - A directory or a symlink RESOLVING to one is treated by its resolved mode;
//     a symlink to a regular executable is a valid candidate (the FHS-natural
//     case). The <name> comes from the entry name, not the link target.
//   - Two binaries with the SAME <name> in the SAME dir → ErrDuplicateInDir
//     (fatal; SPEC §5.3). Cross-dir collisions are NOT this error.
//
// Discovery is boot-time only (SPEC §4.1); callers run it once at startup.
func Discover(pluginDir string, logger *slog.Logger) (map[string]Discovered, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	out := make(map[string]Discovered)
	for _, dir := range SearchDirs(pluginDir) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				logger.Debug("engine search dir absent; skipping", "dir", dir)
				continue
			}
			// A present-but-unreadable dir (perms) is a real operator-visible
			// problem, but not fatal: log it and continue so other dirs still
			// resolve (consistent with the per-engine isolation philosophy).
			logger.Warn("engine search dir unreadable; skipping", "dir", dir, "err", err)
			continue
		}

		// Track names seen IN THIS DIR to catch same-dir duplicates (§5.3).
		seenInDir := make(map[string]string, len(entries))
		for _, e := range entries {
			name, ok := strings.CutPrefix(e.Name(), binaryPrefix)
			if !ok || name == "" {
				continue
			}
			full := filepath.Join(dir, e.Name())

			if !isExecutableFile(full) {
				logger.Debug("engine candidate not an executable file; skipping",
					"name", name, "path", full)
				continue
			}

			if prev, dup := seenInDir[name]; dup {
				return nil, fmt.Errorf("%w: %q both as %q and %q",
					ErrDuplicateInDir, name, prev, full)
			}
			seenInDir[name] = full

			if existing, shadowed := out[name]; shadowed {
				// Cross-dir shadow: earlier dir already won. Log and skip (§4.1).
				logger.Debug("engine shadowed by earlier search dir",
					"name", name, "winner", existing.Path, "shadowed", full)
				continue
			}
			out[name] = Discovered{Name: name, Path: full, Dir: dir}
			logger.Debug("engine discovered", "name", name, "path", full, "dir", dir)
		}
	}
	return out, nil
}

// isExecutableFile reports whether path resolves (following symlinks via Stat)
// to a regular file with at least one executable bit set (SPEC_V2 §4.1
// "executable files"). Anything else (dir, device, non-exec regular file,
// dangling symlink) returns false.
func isExecutableFile(path string) bool {
	fi, err := os.Stat(path) // Stat follows symlinks → symlink-to-exec is valid
	if err != nil {
		return false
	}
	if !fi.Mode().IsRegular() {
		return false
	}
	return fi.Mode().Perm()&0o111 != 0
}
