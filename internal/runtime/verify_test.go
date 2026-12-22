package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testBootID     = "11111111-2222-3333-4444-555555555555"
	testPID        = 4242
	testStartTicks = uint64(987654321)
)

func writeModeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func TestReadVerified(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "runtime.json")
	writeModeFile(t, valid, `{"schema_version":1,"pid":123}`, 0o600)
	rt, err := ReadVerified(valid, os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified valid 0600: %v", err)
	}
	if rt.PID != 123 || rt.SchemaVersion != 1 {
		t.Fatalf("ReadVerified valid = %+v", rt)
	}
	if err := os.Chmod(valid, 0o644); err != nil {
		t.Fatalf("chmod 0644: %v", err)
	}
	if _, err := ReadVerified(valid, os.Geteuid()); err != nil {
		t.Fatalf("ReadVerified valid 0644: %v", err)
	}

	euid := os.Geteuid()
	if _, err := ReadVerified(valid, euid+1); !errors.Is(err, ErrUnsafeRuntimeFile) {
		t.Fatalf("owner mismatch error = %v, want ErrUnsafeRuntimeFile", err)
	}
	if _, err := ReadVerified(valid, -1); !errors.Is(err, ErrVerifyProcess) {
		t.Fatalf("negative euid error = %v, want ErrVerifyProcess", err)
	}
	if _, err := ReadVerified("", euid); !errors.Is(err, ErrInvalidRuntime) {
		t.Fatalf("empty path error = %v, want ErrInvalidRuntime", err)
	}
	if _, err := ReadVerified(filepath.Join(dir, "missing.json"), euid); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing error = %v, want fs.ErrNotExist", err)
	}

	for _, mode := range []os.FileMode{0o660, 0o602, 0o666} {
		bad := filepath.Join(dir, fmt.Sprintf("mode-%o.json", mode))
		writeModeFile(t, bad, `{"schema_version":1}`, mode)
		if _, err := ReadVerified(bad, euid); !errors.Is(err, ErrUnsafeRuntimeFile) {
			t.Errorf("mode %04o error = %v, want ErrUnsafeRuntimeFile", mode, err)
		}
	}

	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "runtime.json")
	if err := os.Symlink(valid, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := ReadVerified(link, euid); !errors.Is(err, ErrUnsafeRuntimeFile) {
		t.Fatalf("symlink error = %v, want ErrUnsafeRuntimeFile", err)
	}
	subdir := filepath.Join(dir, "as-dir")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := ReadVerified(subdir, euid); !errors.Is(err, ErrUnsafeRuntimeFile) {
		t.Fatalf("directory error = %v, want ErrUnsafeRuntimeFile", err)
	}

	malformed := filepath.Join(dir, "malformed.json")
	writeModeFile(t, malformed, "{not json", 0o600)
	if _, err := ReadVerified(malformed, euid); !errors.Is(err, ErrInvalidRuntime) {
		t.Fatalf("malformed error = %v, want ErrInvalidRuntime", err)
	}
	for _, schema := range []int{0, 2} {
		p := filepath.Join(dir, fmt.Sprintf("schema-%d.json", schema))
		writeModeFile(t, p, fmt.Sprintf(`{"schema_version":%d}`, schema), 0o600)
		if _, err := ReadVerified(p, euid); !errors.Is(err, ErrUnsupportedSchema) {
			t.Errorf("schema %d error = %v, want ErrUnsupportedSchema", schema, err)
		}
	}

	oversize := filepath.Join(dir, "oversize.json")
	big := `{"schema_version":1,"pad":"` + strings.Repeat("a", maxRuntimeFileBytes+1) + `"}`
	writeModeFile(t, oversize, big, 0o600)
	if _, err := ReadVerified(oversize, euid); !errors.Is(err, ErrInvalidRuntime) {
		t.Fatalf("oversize error = %v, want ErrInvalidRuntime", err)
	}
}

func procStatLineRaw(pid int, comm, start string) string {
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"
	fields[19] = start
	return fmt.Sprintf("%d (%s) %s\n", pid, comm, strings.Join(fields, " "))
}

func procStatLine(pid int, comm string, startTicks uint64) string {
	return procStatLineRaw(pid, comm, strconv.FormatUint(startTicks, 10))
}

type procFixture struct {
	root     string
	pidDir   string
	bootFile string
	exe      string
	rt       *RuntimeFile
	euid     int
}

func newProcFixture(t *testing.T) *procFixture {
	t.Helper()
	euid := os.Geteuid()
	root := t.TempDir()
	bootFile := filepath.Join(root, "sys", "kernel", "random", "boot_id")
	if err := os.MkdirAll(filepath.Dir(bootFile), 0o755); err != nil {
		t.Fatalf("mkdir boot dir: %v", err)
	}
	if err := os.WriteFile(bootFile, []byte(testBootID+"\n"), 0o644); err != nil {
		t.Fatalf("write boot_id: %v", err)
	}
	pidDir := filepath.Join(root, strconv.Itoa(testPID))
	if err := os.MkdirAll(pidDir, 0o755); err != nil {
		t.Fatalf("mkdir pid dir: %v", err)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	exe := filepath.Join(binDir, "voicegod")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake exe: %v", err)
	}
	if err := os.Symlink(exe, filepath.Join(pidDir, "exe")); err != nil {
		t.Fatalf("symlink exe: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "stat"), []byte(procStatLine(testPID, "voicegod", testStartTicks)), 0o644); err != nil {
		t.Fatalf("write stat: %v", err)
	}
	status := fmt.Sprintf("Name:\tvoicegod\nUid:\t%d\t%d\t%d\t%d\n", euid, euid, euid, euid)
	if err := os.WriteFile(filepath.Join(pidDir, "status"), []byte(status), 0o644); err != nil {
		t.Fatalf("write status: %v", err)
	}
	rt := &RuntimeFile{
		PID:            testPID,
		Exe:            exe,
		StartTimeTicks: testStartTicks,
		BootID:         testBootID,
		UID:            euid,
	}
	return &procFixture{root: root, pidDir: pidDir, bootFile: bootFile, exe: exe, rt: rt, euid: euid}
}

func TestVerifyProcessAt(t *testing.T) {
	f := newProcFixture(t)
	if err := VerifyProcessAt(f.rt, f.euid, f.root); err != nil {
		t.Fatalf("baseline VerifyProcessAt: %v", err)
	}
	// Empty procRoot defaults to /proc; pass a valid root instead to keep the
	// test hermetic, and verify optional status acceptance without status.
	if err := os.Remove(filepath.Join(f.pidDir, "status")); err != nil {
		t.Fatalf("remove status: %v", err)
	}
	if err := VerifyProcessAt(f.rt, f.euid, f.root); err != nil {
		t.Fatalf("VerifyProcessAt without status: %v", err)
	}

	t.Run("invalid inputs", func(t *testing.T) {
		if err := VerifyProcessAt(nil, f.euid, f.root); !errors.Is(err, ErrInvalidRuntime) {
			t.Fatalf("nil rt = %v, want ErrInvalidRuntime", err)
		}
		if err := VerifyProcessAt(f.rt, -1, f.root); !errors.Is(err, ErrVerifyProcess) {
			t.Fatalf("negative euid = %v, want ErrVerifyProcess", err)
		}
		badPID := *f.rt
		badPID.PID = 0
		if err := VerifyProcessAt(&badPID, f.euid, f.root); !errors.Is(err, ErrProcessNotRunning) {
			t.Fatalf("pid 0 = %v, want ErrProcessNotRunning", err)
		}
		wrongUID := *f.rt
		wrongUID.UID = f.euid + 1
		if err := VerifyProcessAt(&wrongUID, f.euid, f.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("runtime uid mismatch = %v, want ErrProcessMismatch", err)
		}
	})

	t.Run("boot id", func(t *testing.T) {
		sub := newProcFixture(t)
		wrongBoot := *sub.rt
		wrongBoot.BootID = "other-boot"
		if err := VerifyProcessAt(&wrongBoot, sub.euid, sub.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("boot mismatch = %v, want ErrProcessMismatch", err)
		}
		emptyBoot := *sub.rt
		emptyBoot.BootID = ""
		if err := VerifyProcessAt(&emptyBoot, sub.euid, sub.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("empty runtime boot = %v, want ErrProcessMismatch", err)
		}
		if err := os.WriteFile(sub.bootFile, []byte("\n"), 0o644); err != nil {
			t.Fatalf("write empty boot: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("empty proc boot = %v, want ErrProcessMismatch", err)
		}
		if err := os.Remove(sub.bootFile); err != nil {
			t.Fatalf("remove boot: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrVerifyProcess) {
			t.Fatalf("missing boot = %v, want ErrVerifyProcess", err)
		}
	})

	t.Run("pid directory", func(t *testing.T) {
		sub := newProcFixture(t)
		if err := os.RemoveAll(sub.pidDir); err != nil {
			t.Fatalf("remove pid dir: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrProcessNotRunning) {
			t.Fatalf("missing pid dir = %v, want ErrProcessNotRunning", err)
		}
		if err := os.WriteFile(sub.pidDir, []byte("file"), 0o644); err != nil {
			t.Fatalf("write pid path file: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrVerifyProcess) {
			t.Fatalf("pid path not dir = %v, want ErrVerifyProcess", err)
		}
		if os.Geteuid() == 0 {
			sub2 := newProcFixture(t)
			if err := os.Chown(sub2.pidDir, 65534, 65534); err != nil {
				t.Fatalf("chown pid dir: %v", err)
			}
			if err := VerifyProcessAt(sub2.rt, sub2.euid, sub2.root); !errors.Is(err, ErrProcessMismatch) {
				t.Fatalf("pid dir owner mismatch = %v, want ErrProcessMismatch", err)
			}
		}
	})

	t.Run("exe", func(t *testing.T) {
		sub := newProcFixture(t)
		wrongExe := *sub.rt
		wrongExe.Exe = filepath.Join(sub.root, "bin", "other")
		if err := VerifyProcessAt(&wrongExe, sub.euid, sub.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("exe mismatch = %v, want ErrProcessMismatch", err)
		}
		if err := os.Remove(filepath.Join(sub.pidDir, "exe")); err != nil {
			t.Fatalf("remove exe: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrProcessNotRunning) {
			t.Fatalf("missing exe = %v, want ErrProcessNotRunning", err)
		}

		// Recorded path containing a symlink resolves to the canonical exe.
		sub2 := newProcFixture(t)
		alias := filepath.Join(sub2.root, "alias-voicegod")
		if err := os.Symlink(sub2.exe, alias); err != nil {
			t.Fatalf("symlink alias: %v", err)
		}
		aliasRT := *sub2.rt
		aliasRT.Exe = alias
		if err := VerifyProcessAt(&aliasRT, sub2.euid, sub2.root); err != nil {
			t.Fatalf("symlinked recorded exe: %v", err)
		}

		// Linux appends " (deleted)" to /proc/<pid>/exe after the binary was
		// replaced on disk. The same recorded path is still this process.
		sub3 := newProcFixture(t)
		exeLink := filepath.Join(sub3.pidDir, "exe")
		if err := os.Remove(exeLink); err != nil {
			t.Fatalf("remove exe link: %v", err)
		}
		if err := os.Symlink(sub3.exe+procExeDeletedSuffix, exeLink); err != nil {
			t.Fatalf("symlink deleted exe: %v", err)
		}
		if err := VerifyProcessAt(sub3.rt, sub3.euid, sub3.root); err != nil {
			t.Fatalf("deleted-suffix exe: %v", err)
		}
		// The alias recording also matches a deleted canonical target.
		sub3Alias := filepath.Join(sub3.root, "alias-voicegod")
		if err := os.Symlink(sub3.exe, sub3Alias); err != nil {
			t.Fatalf("symlink sub3 alias: %v", err)
		}
		aliasDeleted := *sub3.rt
		aliasDeleted.Exe = sub3Alias
		if err := VerifyProcessAt(&aliasDeleted, sub3.euid, sub3.root); err != nil {
			t.Fatalf("deleted-suffix exe via recorded symlink: %v", err)
		}
		// A different executable reporting the suffix is still rejected.
		wrongDeleted := *sub3.rt
		wrongDeleted.Exe = filepath.Join(sub3.root, "bin", "other")
		if err := VerifyProcessAt(&wrongDeleted, sub3.euid, sub3.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("wrong deleted-suffix exe = %v, want ErrProcessMismatch", err)
		}
	})

	t.Run("stat", func(t *testing.T) {
		sub := newProcFixture(t)
		wrongTicks := *sub.rt
		wrongTicks.StartTimeTicks = testStartTicks + 1
		if err := VerifyProcessAt(&wrongTicks, sub.euid, sub.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("ticks mismatch = %v, want ErrProcessMismatch", err)
		}
		statPath := filepath.Join(sub.pidDir, "stat")
		for _, bad := range []string{
			"1 (x",
			"1 (x)",
			"1 (x) S 0 0\n",
			procStatLineRaw(testPID, "voicegod", "not-a-number"),
		} {
			if err := os.WriteFile(statPath, []byte(bad), 0o644); err != nil {
				t.Fatalf("write bad stat: %v", err)
			}
			if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrVerifyProcess) {
				t.Errorf("malformed stat %q = %v, want ErrVerifyProcess", bad, err)
			}
		}
		// comm with spaces and embedded ')' still parses field 22.
		commStat := procStatLine(testPID, "weird (proc) name", testStartTicks)
		if err := os.WriteFile(statPath, []byte(commStat), 0o644); err != nil {
			t.Fatalf("write comm stat: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); err != nil {
			t.Fatalf("comm with parens: %v", err)
		}
		if err := os.Remove(statPath); err != nil {
			t.Fatalf("remove stat: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrProcessNotRunning) {
			t.Fatalf("missing stat = %v, want ErrProcessNotRunning", err)
		}
	})

	t.Run("status", func(t *testing.T) {
		sub := newProcFixture(t)
		statusPath := filepath.Join(sub.pidDir, "status")
		for _, bad := range []string{
			"Name:\tvoicegod\n",
			"Uid:\t1000\n",
			"Uid:\tabc\tdef\n",
		} {
			if err := os.WriteFile(statusPath, []byte(bad), 0o644); err != nil {
				t.Fatalf("write bad status: %v", err)
			}
			if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrVerifyProcess) {
				t.Errorf("malformed status %q = %v, want ErrVerifyProcess", bad, err)
			}
		}
		other := sub.euid + 1
		mismatch := fmt.Sprintf("Name:\tvoicegod\nUid:\t%d\t%d\t%d\t%d\n", other, sub.euid, other, sub.euid)
		if err := os.WriteFile(statusPath, []byte(mismatch), 0o644); err != nil {
			t.Fatalf("write mismatch status: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrProcessMismatch) {
			t.Fatalf("status uid mismatch = %v, want ErrProcessMismatch", err)
		}
		if err := os.Remove(statusPath); err != nil {
			t.Fatalf("remove status: %v", err)
		}
		if err := os.Mkdir(statusPath, 0o755); err != nil {
			t.Fatalf("mkdir status: %v", err)
		}
		if err := VerifyProcessAt(sub.rt, sub.euid, sub.root); !errors.Is(err, ErrVerifyProcess) {
			t.Fatalf("status directory = %v, want ErrVerifyProcess", err)
		}
	})
}

func TestParseStartTimeTicksAndStatusUIDs(t *testing.T) {
	if got, err := parseStartTimeTicks([]byte(procStatLine(77, "my (weird) proc", 4242))); err != nil || got != 4242 {
		t.Fatalf("parseStartTimeTicks = %d, %v; want 4242", got, err)
	}
	for _, bad := range []string{
		"",
		"123",
		"123 (x)",
		"123 (x) ",
		"123 (x) S 0 0",
		procStatLineRaw(123, "x", "abc"),
		procStatLineRaw(123, "x", "-5"),
	} {
		if _, err := parseStartTimeTicks([]byte(bad)); err == nil {
			t.Errorf("parseStartTimeTicks(%q) succeeded", bad)
		}
	}

	for _, tc := range []struct {
		data   string
		real   int
		eff    int
		wantOK bool
	}{
		{"Name:\tfoo\nUid:\t1000\t1000\t1000\t1000\nGid:\t1000\n", 1000, 1000, true},
		{"Uid: 1000 1001 1002 1003\n", 1000, 1001, true},
		{"Name: foo\nUid:\t1000\n", 0, 0, false},
		{"Uid:\t1000\tx\n", 0, 0, false},
		{"Name: foo\n", 0, 0, false},
		{"Uid:\tabc\tdef\n", 0, 0, false},
	} {
		real, eff, ok := parseStatusUIDs([]byte(tc.data))
		if ok != tc.wantOK || (ok && (real != tc.real || eff != tc.eff)) {
			t.Errorf("parseStatusUIDs(%q) = %d,%d,%v; want %d,%d,%v",
				tc.data, real, eff, ok, tc.real, tc.eff, tc.wantOK)
		}
	}
}

func TestExeMatches(t *testing.T) {
	if !exeMatches("/usr/bin/voicegod", "/usr/bin/voicegod") {
		t.Fatalf("identical paths rejected")
	}
	if !exeMatches("/usr/bin/voicegod", "/usr/bin/./voicegod") {
		t.Fatalf("cleaned equal paths rejected")
	}
	if exeMatches("", "/usr/bin/voicegod") || exeMatches("/usr/bin/voicegod", "") {
		t.Fatalf("empty path accepted")
	}
	if exeMatches("/usr/bin/other", "/usr/bin/voicegod") {
		t.Fatalf("different paths accepted")
	}
	dir := t.TempDir()
	real := filepath.Join(dir, "voicegod")
	if err := os.WriteFile(real, []byte("x"), 0o755); err != nil {
		t.Fatalf("write real: %v", err)
	}
	link := filepath.Join(dir, "alias")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if !exeMatches(real, link) {
		t.Fatalf("symlinked recorded path rejected")
	}
	if exeMatches(link, real) {
		t.Fatalf("non-canonical proc exe accepted")
	}
	if !exeMatches(real+procExeDeletedSuffix, real) {
		t.Fatalf("deleted proc exe suffix rejected")
	}
	if exeMatches(filepath.Join(dir, "other")+procExeDeletedSuffix, real) {
		t.Fatalf("deleted suffix accepted for a different executable")
	}
}

func TestSendReloadRefusals(t *testing.T) {
	if err := SendReload(nil); !errors.Is(err, ErrInvalidRuntime) {
		t.Fatalf("SendReload(nil) = %v, want ErrInvalidRuntime", err)
	}
	zeroPID := &RuntimeFile{PID: 0, UID: os.Geteuid()}
	if err := SendReload(zeroPID); !errors.Is(err, ErrProcessNotRunning) {
		t.Fatalf("SendReload(pid 0) = %v, want ErrProcessNotRunning", err)
	}
	wrongBoot := &RuntimeFile{PID: os.Getpid(), UID: os.Geteuid(), BootID: "not-this-boot"}
	if err := SendReload(wrongBoot); !errors.Is(err, ErrProcessMismatch) {
		t.Fatalf("SendReload(wrong boot) = %v, want ErrProcessMismatch", err)
	}

	exe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		t.Fatalf("read /proc/self/exe: %v", err)
	}
	bootRaw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatalf("read boot_id: %v", err)
	}
	statData, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Fatalf("read /proc/self/stat: %v", err)
	}
	ticks, err := parseStartTimeTicks(statData)
	if err != nil {
		t.Fatalf("parse /proc/self/stat: %v", err)
	}
	self := &RuntimeFile{
		PID:            os.Getpid(),
		Exe:            exe,
		StartTimeTicks: ticks,
		BootID:         strings.TrimSpace(string(bootRaw)),
		UID:            os.Geteuid(),
	}
	err = SendReload(self)
	if !errors.Is(err, ErrProcessMismatch) || !strings.Contains(err.Error(), "calling process") {
		t.Fatalf("SendReload(self) = %v, want ErrProcessMismatch refusing self", err)
	}
}

func TestWaitReloadImmediateAndCopy(t *testing.T) {
	if ReloadPollInterval != 50*time.Millisecond {
		t.Fatalf("ReloadPollInterval = %s, want 50ms", ReloadPollInterval)
	}
	path := filepath.Join(t.TempDir(), RuntimeFileName)
	rec := &ReloadRecord{
		Generation:      3,
		Outcome:         OutcomeAccepted,
		Changed:         []string{TokenEnginesKept("a")},
		RestartRequired: []string{"server.log_level"},
	}
	rt := &RuntimeFile{
		Generation: 3,
		LastReload: rec,
	}
	if err := WriteRuntimeFile(path, rt); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := WaitReloadWithEUID(ctx, path, 2, time.Now(), os.Geteuid())
	if err != nil {
		t.Fatalf("WaitReloadWithEUID immediate: %v", err)
	}
	if got.Generation != 3 || got.Outcome != OutcomeAccepted {
		t.Fatalf("reload record = %+v", got)
	}
	if len(got.Changed) != 1 || got.Changed[0] != TokenEnginesKept("a") {
		t.Fatalf("reload changed = %v", got.Changed)
	}
	// Mutating the returned copy must not affect the file.
	got.Changed[0] = "mutated"
	gotFile, err := ReadVerified(path, os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified after mutate: %v", err)
	}
	if gotFile.LastReload.Changed[0] != TokenEnginesKept("a") {
		t.Fatalf("returned record was not a copy")
	}

	// WaitReload uses the current euid and nil context means Background.
	got2, err := WaitReload(ctx, path, 2, time.Now())
	if err != nil {
		t.Fatalf("WaitReload immediate: %v", err)
	}
	if got2.Generation != 3 {
		t.Fatalf("WaitReload generation = %d", got2.Generation)
	}
	got3, err := WaitReloadWithEUID(nil, path, 2, time.Now(), os.Geteuid())
	if err != nil {
		t.Fatalf("WaitReloadWithEUID(nil ctx): %v", err)
	}
	if got3.Generation != 3 {
		t.Fatalf("nil ctx generation = %d", got3.Generation)
	}
}

func TestWaitReloadPollsAndRetriesTransientMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), RuntimeFileName)
	dir := filepath.Dir(path)
	writeGen := func(gen uint64) error {
		return WriteRuntimeFile(path, &RuntimeFile{
			Generation: gen,
			LastReload: &ReloadRecord{Generation: gen, Outcome: OutcomeAccepted},
		})
	}
	if err := writeGen(1); err != nil {
		t.Fatalf("write gen 1: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		errc <- writeGen(2)
	}()
	start := time.Now()
	got, err := WaitReloadWithEUID(ctx, path, 1, time.Now(), os.Geteuid())
	if err != nil {
		t.Fatalf("WaitReloadWithEUID poll: %v", err)
	}
	if werr := <-errc; werr != nil {
		t.Fatalf("concurrent write: %v", werr)
	}
	if got.Generation != 2 {
		t.Fatalf("polled generation = %d, want 2", got.Generation)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("poll elapsed = %s", elapsed)
	}

	// Missing runtime.json is retried until the daemon writes it.
	missingPath := filepath.Join(dir, "late", RuntimeFileName)
	if err := os.MkdirAll(filepath.Dir(missingPath), 0o700); err != nil {
		t.Fatalf("mkdir late: %v", err)
	}
	errc2 := make(chan error, 1)
	go func() {
		time.Sleep(120 * time.Millisecond)
		errc2 <- WriteRuntimeFile(missingPath, &RuntimeFile{
			Generation: 5,
			LastReload: &ReloadRecord{Generation: 5, Outcome: OutcomeAcceptedWithWarnings},
		})
	}()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	got2, err := WaitReloadWithEUID(ctx2, missingPath, 4, time.Now(), os.Geteuid())
	if err != nil {
		t.Fatalf("WaitReloadWithEUID transient missing: %v", err)
	}
	if werr := <-errc2; werr != nil {
		t.Fatalf("late write: %v", werr)
	}
	if got2.Generation != 5 || got2.Outcome != OutcomeAcceptedWithWarnings {
		t.Fatalf("late record = %+v", got2)
	}
}

func TestWaitReloadTimeoutConditions(t *testing.T) {
	path := filepath.Join(t.TempDir(), RuntimeFileName)
	cases := []struct {
		name string
		rt   *RuntimeFile
		base uint64
	}{
		{
			name: "same generation",
			rt:   &RuntimeFile{Generation: 2, LastReload: &ReloadRecord{Generation: 2}},
			base: 2,
		},
		{
			name: "last reload nil",
			rt:   &RuntimeFile{Generation: 3},
			base: 2,
		},
		{
			name: "last reload generation mismatch",
			rt:   &RuntimeFile{Generation: 3, LastReload: &ReloadRecord{Generation: 2}},
			base: 2,
		},
		{
			name: "older generation",
			rt:   &RuntimeFile{Generation: 1, LastReload: &ReloadRecord{Generation: 1}},
			base: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := WriteRuntimeFile(path, tc.rt); err != nil {
				t.Fatalf("WriteRuntimeFile: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Millisecond)
			defer cancel()
			req := time.Date(2026, 12, 22, 10, 11, 12, 123456789, time.UTC)
			got, err := WaitReloadWithEUID(ctx, path, tc.base, req, os.Geteuid())
			if err == nil || got != nil {
				t.Fatalf("WaitReloadWithEUID = %+v, %v; want timeout", got, err)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("timeout error = %v, want DeadlineExceeded", err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("generation > %d", tc.base)) {
				t.Fatalf("timeout missing baseline: %v", err)
			}
			if !strings.Contains(err.Error(), req.Format(time.RFC3339Nano)) {
				t.Fatalf("timeout missing requestedAt: %v", err)
			}
		})
	}

	// Persistent missing runtime file reports the last read error.
	missing := filepath.Join(t.TempDir(), "absent", RuntimeFileName)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	_, err := WaitReloadWithEUID(ctx, missing, 9, time.Now(), os.Geteuid())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing timeout error = %v, want DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "last runtime read") || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("missing timeout error lacks last read: %v", err)
	}
}

func TestWaitReloadImmediateErrors(t *testing.T) {
	euid := os.Geteuid()
	dir := t.TempDir()
	valid := filepath.Join(dir, RuntimeFileName)
	if err := WriteRuntimeFile(valid, &RuntimeFile{Generation: 2, LastReload: &ReloadRecord{Generation: 2}}); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := WaitReloadWithEUID(ctx, "", 1, time.Now(), euid); !errors.Is(err, ErrInvalidRuntime) {
		t.Fatalf("empty path = %v, want ErrInvalidRuntime", err)
	}
	if _, err := WaitReloadWithEUID(ctx, valid, 1, time.Now(), -1); !errors.Is(err, ErrVerifyProcess) {
		t.Fatalf("negative euid = %v, want ErrVerifyProcess", err)
	}

	canceled, cancelFn := context.WithCancel(context.Background())
	cancelFn()
	if _, err := WaitReloadWithEUID(canceled, valid, 1, time.Now(), euid); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context = %v, want context.Canceled", err)
	}

	malformed := filepath.Join(dir, "malformed.json")
	writeModeFile(t, malformed, "{", 0o600)
	if _, err := WaitReloadWithEUID(ctx, malformed, 1, time.Now(), euid); !errors.Is(err, ErrInvalidRuntime) {
		t.Fatalf("malformed = %v, want ErrInvalidRuntime", err)
	}
	unsafeMode := filepath.Join(dir, "unsafe-mode.json")
	writeModeFile(t, unsafeMode, `{"schema_version":1}`, 0o666)
	if _, err := WaitReloadWithEUID(ctx, unsafeMode, 1, time.Now(), euid); !errors.Is(err, ErrUnsafeRuntimeFile) {
		t.Fatalf("unsafe mode = %v, want ErrUnsafeRuntimeFile", err)
	}
	symlink := filepath.Join(dir, "link.json")
	if err := os.Symlink(valid, symlink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := WaitReloadWithEUID(ctx, symlink, 1, time.Now(), euid); !errors.Is(err, ErrUnsafeRuntimeFile) {
		t.Fatalf("symlink = %v, want ErrUnsafeRuntimeFile", err)
	}
}
