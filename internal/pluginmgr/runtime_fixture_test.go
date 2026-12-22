package pluginmgr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"voicego/internal/runtime"
)

const (
	rtTestPID   = 424242
	rtTestStart = uint64(987654321)
	rtTestBoot  = "11111111-2222-3333-4444-555555555555"
	rtTestExe   = "/usr/bin/voicegod"
)

func procStatLine(pid int, comm string, start uint64) string {
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[19] = fmt.Sprintf("%d", start)
	return fmt.Sprintf("%d (%s) %s\n", pid, comm, strings.Join(fields, " "))
}

// writeProcFixture creates a fake /proc tree entry matching runtime.RuntimeFile
// verification rules.
func writeProcFixture(t *testing.T, procRoot string, pid int, boot, exe string, start uint64, uid int) {
	t.Helper()
	bootPath := filepath.Join(procRoot, "sys", "kernel", "random", "boot_id")
	requireNoError(t, os.MkdirAll(filepath.Dir(bootPath), 0o755), "mkdir boot_id dir")
	requireNoError(t, os.WriteFile(bootPath, []byte(boot+"\n"), 0o644), "write boot_id")
	pidDir := filepath.Join(procRoot, fmt.Sprintf("%d", pid))
	requireNoError(t, os.RemoveAll(pidDir), "remove stale pid dir")
	requireNoError(t, os.MkdirAll(pidDir, 0o755), "mkdir pid dir")
	requireNoError(t, os.Symlink(exe, filepath.Join(pidDir, "exe")), "symlink exe")
	requireNoError(t, os.WriteFile(filepath.Join(pidDir, "stat"), []byte(procStatLine(pid, "voicegod", start)), 0o644), "write stat")
	body := fmt.Sprintf("Name:\tvoicegod\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	requireNoError(t, os.WriteFile(filepath.Join(pidDir, "status"), []byte(body), 0o644), "write status")
}

// writeRuntimeFixture writes a runtime file and matching proc fixture for
// e.procRoot/e.paths.RuntimeFile(). The caller should set manager EUID to
// os.Geteuid().
func (e *testEnv) writeRuntimeFixture(t *testing.T, gen uint64) *runtime.RuntimeFile {
	t.Helper()
	uid := os.Geteuid()
	writeProcFixture(t, e.procRoot, rtTestPID, rtTestBoot, rtTestExe, rtTestStart, uid)
	rt := &runtime.RuntimeFile{
		SchemaVersion:  runtime.SchemaVersion,
		PID:            rtTestPID,
		Exe:            rtTestExe,
		StartTimeTicks: rtTestStart,
		BootID:         rtTestBoot,
		UID:            uid,
		ConfigPath:     e.rootPath,
		ConfigDigest:   "sha256:0000",
		Generation:     gen,
		StartedAt:      e.baseTime.Add(-time.Minute),
		UpdatedAt:      e.baseTime,
		Transport:      runtime.Transport{UnixSocket: filepath.Join(e.parent, "rt.sock")},
	}
	requireNoError(t, runtime.WriteRuntimeFile(e.paths.RuntimeFile(), rt), "write runtime file")
	return rt
}

func verifiedManager(e *testEnv, adjust ...func(*Options)) *Manager {
	e.t.Helper()
	uid := os.Geteuid()
	opts := []func(*Options){func(o *Options) { o.EUID = uid }}
	opts = append(opts, adjust...)
	return e.manager(opts...)
}

func (e *testEnv) trashRoot() string {
	return filepath.Join(e.pluginsRoot(), ".trash")
}

func (e *testEnv) trashEntries(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(e.trashRoot())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read trash root: %v", err)
	}
	var names []string
	for _, ent := range entries {
		names = append(names, ent.Name())
	}
	return names
}
