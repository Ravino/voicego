package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Verification sentinel errors. W2 maps them to ctl exit codes/messages; all
// errors returned by ReadVerified/VerifyProcess/SendReload wrap one of these.
var (
	ErrUnsafeRuntimeFile = errors.New("runtime: unsafe runtime file")
	ErrInvalidRuntime    = errors.New("runtime: invalid runtime file")
	ErrUnsupportedSchema = errors.New("runtime: unsupported schema_version")
	ErrVerifyProcess     = errors.New("runtime: process verification failed")
	ErrProcessNotRunning = errors.New("runtime: daemon process is not running")
	ErrProcessMismatch   = errors.New("runtime: daemon process identity mismatch")
)

// ReloadPollInterval is the WaitReload polling interval (ADR-0017 §7.6).
const ReloadPollInterval = 50 * time.Millisecond

// ReadVerified reads and safely decodes runtime.json schema 1:
//   - open O_NOFOLLOW ("runtime file must not be a symlink");
//   - require a regular file;
//   - reject group/world-writable files (mode & 0o022 != 0);
//   - require owner uid == euid;
//   - reject malformed JSON, files over 4 MiB, and schema_version != 1.
//
// Unknown JSON fields are ignored (forward compatibility).
func ReadVerified(path string, euid int) (*RuntimeFile, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: empty path", ErrInvalidRuntime)
	}
	if euid < 0 {
		return nil, fmt.Errorf("%w: invalid euid %d", ErrVerifyProcess, euid)
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%w: %s is a symlink", ErrUnsafeRuntimeFile, path)
		}
		return nil, fmt.Errorf("runtime: open %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("runtime: stat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrUnsafeRuntimeFile, path)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%w: %s has unsafe mode %04o", ErrUnsafeRuntimeFile, path, fi.Mode().Perm())
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("%w: %s: missing owner uid", ErrUnsafeRuntimeFile, path)
	}
	if int(st.Uid) != euid {
		return nil, fmt.Errorf("%w: %s owned by uid %d, want %d", ErrUnsafeRuntimeFile, path, st.Uid, euid)
	}
	data, err := readLimited(f)
	if err != nil {
		if strings.Contains(err.Error(), "exceeds") {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRuntime, err)
		}
		return nil, fmt.Errorf("runtime: read %s: %w", path, err)
	}
	var rt RuntimeFile
	if err := json.Unmarshal(data, &rt); err != nil {
		return nil, fmt.Errorf("%w: decode %s: %v", ErrInvalidRuntime, path, err)
	}
	if rt.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("%w: got %d, want %d", ErrUnsupportedSchema, rt.SchemaVersion, SchemaVersion)
	}
	return &rt, nil
}

// VerifyProcess verifies rt against the live /proc for the given euid:
// /proc/<pid>/exe equals rt.Exe, /proc/<pid>/stat starttime field 22 equals
// rt.StartTimeTicks, /proc/sys/kernel/random/boot_id equals rt.BootID,
// /proc/<pid> owner uid equals rt.UID == euid, and (when /proc/<pid>/status is
// available) its Uid real/effective fields also match rt.UID. On any mismatch
// no signal may be sent.
func VerifyProcess(rt *RuntimeFile, euid int) error {
	return VerifyProcessAt(rt, euid, "/proc")
}

// VerifyProcessAt is VerifyProcess with an injectable procfs root for tests
// (procRoot is normally "/proc"; fixtures place <pid>/exe, <pid>/stat,
// <pid>/status, sys/kernel/random/boot_id beneath it).
func VerifyProcessAt(rt *RuntimeFile, euid int, procRoot string) error {
	if rt == nil {
		return fmt.Errorf("%w: nil runtime file", ErrInvalidRuntime)
	}
	if euid < 0 {
		return fmt.Errorf("%w: invalid euid %d", ErrVerifyProcess, euid)
	}
	if procRoot == "" {
		procRoot = "/proc"
	}
	if rt.PID <= 0 {
		return fmt.Errorf("%w: invalid pid %d", ErrProcessNotRunning, rt.PID)
	}
	if rt.UID != euid {
		return fmt.Errorf("%w: runtime uid %d does not match euid %d", ErrProcessMismatch, rt.UID, euid)
	}

	// Boot id must match the current kernel boot: a runtime file from a
	// previous boot can otherwise alias a recycled PID/starttime pair.
	bootRaw, err := os.ReadFile(filepath.Join(procRoot, "sys", "kernel", "random", "boot_id"))
	if err != nil {
		return fmt.Errorf("%w: read boot_id: %v", ErrVerifyProcess, err)
	}
	bootID := strings.TrimSpace(string(bootRaw))
	if rt.BootID == "" || bootID == "" || rt.BootID != bootID {
		return fmt.Errorf("%w: boot_id mismatch", ErrProcessMismatch)
	}

	pidDir := filepath.Join(procRoot, strconv.Itoa(rt.PID))

	// /proc/<pid> directory owner uid must match the runtime uid.
	pidInfo, err := os.Stat(pidDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: pid %d does not exist", ErrProcessNotRunning, rt.PID)
		}
		return fmt.Errorf("%w: stat pid dir: %v", ErrVerifyProcess, err)
	}
	if !pidInfo.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrVerifyProcess, pidDir)
	}
	if pst, ok := pidInfo.Sys().(*syscall.Stat_t); ok {
		if int(pst.Uid) != rt.UID {
			return fmt.Errorf("%w: pid dir owner uid %d, want %d", ErrProcessMismatch, pst.Uid, rt.UID)
		}
	} else {
		return fmt.Errorf("%w: pid dir owner uid unavailable", ErrVerifyProcess)
	}

	// /proc/<pid>/exe must resolve to the recorded executable path.
	exeLink, err := os.Readlink(filepath.Join(pidDir, "exe"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: read pid exe: %v", ErrProcessNotRunning, err)
		}
		return fmt.Errorf("%w: read pid exe: %v", ErrVerifyProcess, err)
	}
	if !exeMatches(exeLink, rt.Exe) {
		return fmt.Errorf("%w: exe %q does not match recorded %q", ErrProcessMismatch, exeLink, rt.Exe)
	}

	// /proc/<pid>/stat field 22 (starttime ticks since boot) pins the process
	// instance against PID reuse.
	statData, err := os.ReadFile(filepath.Join(pidDir, "stat"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: read pid stat: %v", ErrProcessNotRunning, err)
		}
		return fmt.Errorf("%w: read pid stat: %v", ErrVerifyProcess, err)
	}
	startTicks, err := parseStartTimeTicks(statData)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrVerifyProcess, err)
	}
	if startTicks != rt.StartTimeTicks {
		return fmt.Errorf("%w: start_time_ticks %d does not match recorded %d",
			ErrProcessMismatch, startTicks, rt.StartTimeTicks)
	}

	// Optional /proc/<pid>/status Uid check (owner check above is authoritative
	// for procfs; status catches real/effective mismatches when present).
	statusData, err := os.ReadFile(filepath.Join(pidDir, "status"))
	if err == nil {
		uid, eff, ok := parseStatusUIDs(statusData)
		if !ok {
			return fmt.Errorf("%w: pid status has no Uid line", ErrVerifyProcess)
		}
		if uid != rt.UID || eff != rt.UID {
			return fmt.Errorf("%w: pid status uid %d/%d, want %d", ErrProcessMismatch, uid, eff, rt.UID)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: read pid status: %v", ErrVerifyProcess, err)
	}
	return nil
}

// procExeDeletedSuffix is what Linux appends to a /proc/<pid>/exe readlink
// target after the executable file was unlinked or replaced (for example by a
// package upgrade while the daemon is running). The process still runs the
// same recorded executable inode, so verification must accept the normalized
// target instead of treating an upgrade as an identity mismatch (ADR-0017
// §7.6: reloads must keep working after binary replacement).
const procExeDeletedSuffix = " (deleted)"

func exeMatches(linkTarget, recorded string) bool {
	if linkTarget == "" || recorded == "" {
		return false
	}
	// Trim the kernel's deleted marker only from the live /proc link, never
	// from the recorded path: a path that literally ends in " (deleted)" is
	// compared verbatim and cannot alias a different executable.
	got := filepath.Clean(strings.TrimSuffix(linkTarget, procExeDeletedSuffix))
	want := filepath.Clean(recorded)
	if got == want {
		return true
	}
	// /proc/<pid>/exe reports the canonical path. If the recorded path contains
	// a symlink, accept its resolved target as the same executable.
	if resolved, err := filepath.EvalSymlinks(want); err == nil && filepath.Clean(resolved) == got {
		return true
	}
	return false
}

func parseStartTimeTicks(data []byte) (uint64, error) {
	// Field 2 (comm) is parenthesized and may contain spaces or ')'. The last
	// ')' terminates comm; the next field is field 3 (state), so field 22
	// (starttime) is index 19 of the remaining whitespace-separated fields.
	idx := bytes.LastIndexByte(data, ')')
	if idx < 0 || idx+1 >= len(data) {
		return 0, errors.New("malformed /proc/<pid>/stat: missing comm terminator")
	}
	fields := strings.Fields(string(data[idx+1:]))
	const startTimeIndex = 22 - 3
	if len(fields) <= startTimeIndex {
		return 0, fmt.Errorf("malformed /proc/<pid>/stat: %d fields after comm", len(fields))
	}
	v, err := strconv.ParseUint(fields[startTimeIndex], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("malformed /proc/<pid>/stat starttime: %v", err)
	}
	return v, nil
}

func parseStatusUIDs(data []byte) (realUID, effUID int, ok bool) {
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "Uid:"))
		if len(fields) < 2 {
			return 0, 0, false
		}
		u, err1 := strconv.Atoi(fields[0])
		e, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			return 0, 0, false
		}
		return u, e, true
	}
	return 0, 0, false
}

// SendReload delivers SIGHUP to the daemon described by rt. It verifies process
// identity first (VerifyProcess with the caller's euid) and never signals on
// mismatch, stale PID, boot-id mismatch, wrong exe/starttime/uid, or if the PID
// is the calling process. It uses syscall.Kill directly, never systemctl,
// pkill or killall.
func SendReload(rt *RuntimeFile) error {
	if rt == nil {
		return fmt.Errorf("%w: nil runtime file", ErrInvalidRuntime)
	}
	euid := os.Geteuid()
	if err := VerifyProcess(rt, euid); err != nil {
		return err
	}
	if rt.PID == os.Getpid() {
		return fmt.Errorf("%w: refusing to signal calling process pid %d", ErrProcessMismatch, rt.PID)
	}
	if err := syscall.Kill(rt.PID, syscall.SIGHUP); err != nil {
		return fmt.Errorf("runtime: send SIGHUP to pid %d: %w", rt.PID, err)
	}
	return nil
}

// WaitReload polls runtime.json every ReloadPollInterval until the daemon has
// completed a reload after baselineGen: runtime.generation > baselineGen and
// last_reload.generation == generation (ADR-0017 §7.6). It returns a copy of
// last_reload. The caller's context bounds the wait (--wait, default 10s).
// requestedAt is advisory (callers record when SIGHUP was sent); it is included
// in timeout diagnostics. Transient absence of runtime.json is retried;
// permission/schema/verification errors are returned immediately.
func WaitReload(ctx context.Context, rtPath string, baselineGen uint64, requestedAt time.Time) (*ReloadRecord, error) {
	return WaitReloadWithEUID(ctx, rtPath, baselineGen, requestedAt, os.Geteuid())
}

// WaitReloadWithEUID is WaitReload with an explicit euid for tests/embedded
// callers. euid is passed to ReadVerified for file owner checks.
func WaitReloadWithEUID(ctx context.Context, rtPath string, baselineGen uint64, requestedAt time.Time, euid int) (*ReloadRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if rtPath == "" {
		return nil, fmt.Errorf("%w: empty runtime path", ErrInvalidRuntime)
	}
	var lastReadErr error
	check := func() (*ReloadRecord, bool, error) {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		rt, err := ReadVerified(rtPath, euid)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				lastReadErr = err
				return nil, false, nil
			}
			return nil, false, err
		}
		lastReadErr = nil
		if rt.Generation > baselineGen && rt.LastReload != nil && rt.LastReload.Generation == rt.Generation {
			return cloneReloadRecord(rt.LastReload), true, nil
		}
		return nil, false, nil
	}
	if rec, done, err := check(); err != nil || done {
		if err != nil {
			return nil, waitError(ctx, baselineGen, requestedAt, err, lastReadErr)
		}
		return rec, nil
	}
	ticker := time.NewTicker(ReloadPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, waitError(ctx, baselineGen, requestedAt, ctx.Err(), lastReadErr)
		case <-ticker.C:
			rec, done, err := check()
			if err != nil {
				return nil, waitError(ctx, baselineGen, requestedAt, err, lastReadErr)
			}
			if done {
				return rec, nil
			}
		}
	}
}

func waitError(ctx context.Context, baselineGen uint64, requestedAt time.Time, cause, lastReadErr error) error {
	base := fmt.Errorf("runtime: wait for reload generation > %d (requested %s): %w",
		baselineGen, requestedAt.UTC().Format(time.RFC3339Nano), cause)
	if lastReadErr != nil {
		return fmt.Errorf("%w (last runtime read: %v)", base, lastReadErr)
	}
	return base
}

func cloneReloadRecord(r *ReloadRecord) *ReloadRecord {
	if r == nil {
		return nil
	}
	out := *r
	out.Changed = append([]string(nil), r.Changed...)
	out.Errors = append([]Diagnostic(nil), r.Errors...)
	out.Warnings = append([]Diagnostic(nil), r.Warnings...)
	out.RestartRequired = append([]string(nil), r.RestartRequired...)
	out.RestartRequiredFiles = append([]string(nil), r.RestartRequiredFiles...)
	return &out
}
