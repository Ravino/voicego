package testutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TmpRoot returns the active project scratch root for test helpers:
// a per-run TMPDIR supplied by scripts/with_test_tmp.sh (when it lives under
// the configured test root), an explicit VOICEGO_TEST_TMP_ROOT /
// TEST_TMP_ROOT override, an explicit caller TMPDIR, or <module root>/tmp.
//
// The selected path is validated with the same fail-closed rules as
// scripts/with_test_tmp.sh: every existing ancestor must be owned by root or
// the current user and must not be group/world writable (a root-owned sticky
// directory such as /tmp is allowed only as a strict ancestor), and the final
// existing path must be owned by the current user. A missing root is created
// 0700 only when its nearest existing parent is private to the current user.
// It never silently falls back to root /tmp or another shared directory.
func TmpRoot(tb testing.TB) string {
	tb.Helper()
	root, err := resolveTmpRoot(ModuleRoot(tb), os.Getenv)
	if err != nil {
		tb.Fatalf("testutil: %v", err)
	}
	return root
}

// resolveTmpRoot selects and prepares the scratch root without touching the
// process environment. It is split out from TmpRoot so tests can exercise
// the fail-closed decisions without terminating the test binary.
func resolveTmpRoot(moduleRoot string, getenv func(string) string) (string, error) {
	explicit := strings.TrimSpace(getenv("VOICEGO_TEST_TMP_ROOT"))
	source := "VOICEGO_TEST_TMP_ROOT"
	if explicit == "" {
		explicit = strings.TrimSpace(getenv("TEST_TMP_ROOT"))
		source = "TEST_TMP_ROOT"
	}
	tmpdir := strings.TrimSpace(getenv("TMPDIR"))

	candidate := ""
	switch {
	case explicit != "":
		candidate = explicit
		if tmpdir != "" && scratchPathWithin(tmpdir, explicit) {
			candidate = tmpdir
			source = "TMPDIR"
		}
	case tmpdir != "":
		candidate = tmpdir
		source = "TMPDIR"
	default:
		candidate = filepath.Join(moduleRoot, "tmp")
		source = "project default (<module>/tmp)"
	}

	root, err := prepareScratchRoot(candidate)
	if err != nil {
		return "", fmt.Errorf(
			"refusing unsafe test scratch root %q from %s: %w; set TEST_TMP_ROOT to a private user-owned 0700 directory or unset TMPDIR",
			candidate, source, err,
		)
	}
	return root, nil
}

func scratchPathWithin(child, parent string) bool {
	childCanon, err := canonicalScratchPath(child)
	if err != nil {
		return false
	}
	parentCanon, err := canonicalScratchPath(parent)
	if err != nil {
		return false
	}
	return pathWithin(childCanon, parentCanon)
}

func canonicalScratchPath(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("empty path")
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", err
	}
	canon := canonicalPath(abs)
	if canon == "" {
		return "", fmt.Errorf("cannot resolve %q", raw)
	}
	return canon, nil
}

func prepareScratchRoot(raw string) (string, error) {
	canon, err := canonicalScratchPath(raw)
	if err != nil {
		return "", err
	}
	if err := validateScratchPath(canon); err != nil {
		return "", err
	}

	_, statErr := os.Lstat(canon)
	missing := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !missing {
		return "", fmt.Errorf("stat %s: %w", canon, statErr)
	}
	if err := os.MkdirAll(canon, 0o700); err != nil {
		return "", fmt.Errorf("create %s: %w", canon, err)
	}
	if missing {
		if err := os.Chmod(canon, 0o700); err != nil {
			return "", fmt.Errorf("set owner-only mode on %s: %w", canon, err)
		}
	}
	// Re-validate after creation to catch a path component replaced by a
	// symlink or made shared between the check and mkdir.
	if err := validateScratchPath(canon); err != nil {
		return "", err
	}
	return canon, nil
}

func validateScratchPath(canon string) error {
	if !filepath.IsAbs(canon) {
		return fmt.Errorf("%s is not absolute", canon)
	}
	if filepath.Clean(canon) == string(filepath.Separator) {
		return errors.New("refusing filesystem root \"/\"")
	}

	euid := uint32(os.Geteuid())
	parts := strings.Split(strings.TrimPrefix(filepath.Clean(canon), string(filepath.Separator)), string(filepath.Separator))
	prefix := string(filepath.Separator)
	nearestExisting := ""
	nearestUID := uint32(0)
	nearestMode := os.FileMode(0)
	sawExisting := false
	sawMissing := false

	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		prefix = filepath.Join(prefix, part)
		last := i == len(parts)-1

		fi, err := os.Lstat(prefix)
		if errors.Is(err, os.ErrNotExist) {
			sawMissing = true
			continue
		}
		if err != nil {
			return fmt.Errorf("stat %s: %w", prefix, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			// canonicalScratchPath resolves existing symlinks; a symlink
			// remaining here is dangling or was introduced by a race.
			return fmt.Errorf("%s is a symlink", prefix)
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", prefix)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("cannot read owner of %s", prefix)
		}
		uid := st.Uid
		perm := fi.Mode().Perm()

		if uid != euid && uid != 0 {
			return fmt.Errorf("%s is owned by uid %d, want root or current uid %d", prefix, uid, euid)
		}
		if perm&0o022 != 0 {
			rootStickyAncestor := !last && uid == 0 && fi.Mode()&os.ModeSticky != 0
			if !rootStickyAncestor {
				return fmt.Errorf("%s is group/world writable (mode %04o)", prefix, perm)
			}
		}
		if last && uid != euid {
			return fmt.Errorf("%s is owned by uid %d, want current uid %d", prefix, uid, euid)
		}

		nearestExisting = prefix
		nearestUID = uid
		nearestMode = fi.Mode()
		sawExisting = true
	}

	if !sawExisting {
		return fmt.Errorf("no existing parent directory for %s", canon)
	}
	if sawMissing {
		// Creating a missing scratch root under a shared directory (notably
		// /tmp) would bypass the target-owner rule and let tests write
		// outside the project scratch root. Require a private user-owned
		// nearest existing parent.
		if nearestUID != euid {
			return fmt.Errorf(
				"cannot create missing root: nearest existing parent %s is owned by uid %d, want current uid %d",
				nearestExisting, nearestUID, euid,
			)
		}
		if nearestUID == 0 && nearestMode&os.ModeSticky != 0 && nearestMode.Perm()&0o022 != 0 {
			return fmt.Errorf("cannot create missing root under shared sticky directory %s", nearestExisting)
		}
	}

	// The nearest existing directory must be writable and searchable by its
	// owner (which is the current user after the checks above).
	perm := nearestMode.Perm()
	if perm&0o200 == 0 || perm&0o100 == 0 {
		return fmt.Errorf("%s is not writable/searchable (mode %04o)", nearestExisting, perm)
	}
	return nil
}
