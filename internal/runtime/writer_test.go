package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteRuntimeFileAtomicAndPrivate(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "nested", "run")
	path := RuntimeFilePath(dir)
	rt := &RuntimeFile{
		SchemaVersion:  SchemaVersion,
		PID:            123,
		StartTimeTicks: 456,
		Engines:        []EngineRuntime{},
	}
	if err := WriteRuntimeFile(path, rt); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}
	di, err := os.Lstat(dir)
	if err != nil || !di.IsDir() || di.Mode().Perm() != 0o700 {
		t.Fatalf("runtime dir = %v, %v; want dir 0700", di, err)
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("runtime file = %v, %v; want regular 0600", fi, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != RuntimeFileName {
		t.Fatalf("runtime dir entries = %v, want only %s", entries, RuntimeFileName)
	}

	// Replacing an existing file is atomic and leaves no temp files.
	rt2 := *rt
	rt2.PID = 124
	if err := WriteRuntimeFile(path, &rt2); err != nil {
		t.Fatalf("WriteRuntimeFile replace: %v", err)
	}
	got, err := ReadVerified(path, os.Geteuid())
	if err != nil {
		t.Fatalf("ReadVerified replaced: %v", err)
	}
	if got.PID != 124 {
		t.Fatalf("replaced PID = %d, want 124", got.PID)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("temp files left after replace: %v", entries)
	}

	// Tightens an existing permissive directory to 0700.
	looseDir := filepath.Join(base, "loose")
	if err := os.MkdirAll(looseDir, 0o755); err != nil {
		t.Fatalf("mkdir loose: %v", err)
	}
	if err := os.Chmod(looseDir, 0o755); err != nil {
		t.Fatalf("chmod loose: %v", err)
	}
	if err := WriteRuntimeFile(filepath.Join(looseDir, RuntimeFileName), rt); err != nil {
		t.Fatalf("WriteRuntimeFile loose: %v", err)
	}
	li, err := os.Lstat(looseDir)
	if err != nil || li.Mode().Perm() != 0o700 {
		t.Fatalf("loose dir mode = %v, %v; want 0700", li, err)
	}

	// WriteRuntime ensures the dir and writes runtime.json.
	rtDir := filepath.Join(base, "via-write-runtime")
	if err := WriteRuntime(rtDir, rt); err != nil {
		t.Fatalf("WriteRuntime: %v", err)
	}
	if _, err := os.Stat(RuntimeFilePath(rtDir)); err != nil {
		t.Fatalf("WriteRuntime did not create runtime.json: %v", err)
	}
}

func TestWriteRuntimeFileErrorsAndCleanup(t *testing.T) {
	if err := WriteRuntimeFile("", &RuntimeFile{}); err == nil {
		t.Fatalf("empty path succeeded")
	}
	if err := WriteRuntimeFile(filepath.Join(t.TempDir(), RuntimeFileName), nil); err == nil {
		t.Fatalf("nil runtime succeeded")
	}
	if err := WriteRuntime("", &RuntimeFile{}); err == nil {
		t.Fatalf("WriteRuntime empty dir succeeded")
	}
	if err := WriteRuntimeFile(filepath.Join(t.TempDir(), RuntimeFileName), &RuntimeFile{SchemaVersion: 9}); err == nil {
		t.Fatalf("schema 9 succeeded")
	}

	// Rename failure over an existing directory removes the temp file.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	path := filepath.Join(dir, RuntimeFileName)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir blocking dir: %v", err)
	}
	if err := WriteRuntimeFile(path, &RuntimeFile{}); err == nil {
		t.Fatalf("rename over directory succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != RuntimeFileName {
		t.Fatalf("temp file not cleaned after rename failure: %v", entries)
	}
	if fi, err := os.Lstat(path); err != nil || !fi.IsDir() {
		t.Fatalf("blocking directory disturbed: %v %v", fi, err)
	}
}

func TestRemoveRuntimeFile(t *testing.T) {
	dir := t.TempDir()
	path := RuntimeFilePath(dir)
	rt := &RuntimeFile{SchemaVersion: SchemaVersion, PID: 321, StartTimeTicks: 654}
	if err := WriteRuntimeFile(path, rt); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}
	if removed, err := RemoveRuntimeFile(path, rt.PID+1, rt.StartTimeTicks); err != nil || removed {
		t.Fatalf("mismatched pid remove = %v, %v; want false, nil", removed, err)
	}
	if removed, err := RemoveRuntimeFile(path, rt.PID, rt.StartTimeTicks+1); err != nil || removed {
		t.Fatalf("mismatched ticks remove = %v, %v; want false, nil", removed, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("mismatched remove deleted file: %v", err)
	}
	if removed, err := RemoveRuntimeFile(path, rt.PID, rt.StartTimeTicks); err != nil || !removed {
		t.Fatalf("matching remove = %v, %v; want true, nil", removed, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("runtime file exists after remove: %v", err)
	}
	if removed, err := RemoveRuntimeFile(path, rt.PID, rt.StartTimeTicks); err != nil || removed {
		t.Fatalf("missing file remove = %v, %v; want false, nil", removed, err)
	}

	if err := WriteRuntime(dir, rt); err != nil {
		t.Fatalf("WriteRuntime: %v", err)
	}
	if removed, err := RemoveRuntime(dir, rt.PID, rt.StartTimeTicks); err != nil || !removed {
		t.Fatalf("RemoveRuntime = %v, %v; want true, nil", removed, err)
	}
	if removed, err := RemoveRuntime(dir, rt.PID, rt.StartTimeTicks); err != nil || removed {
		t.Fatalf("RemoveRuntime second remove = %v, %v; want false, nil", removed, err)
	}
	if _, err := RemoveRuntime("", rt.PID, rt.StartTimeTicks); err == nil {
		t.Fatalf("RemoveRuntime empty dir succeeded")
	}

	invalidPath := filepath.Join(t.TempDir(), RuntimeFileName)
	if err := os.WriteFile(invalidPath, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write invalid: %v", err)
	}
	if removed, err := RemoveRuntimeFile(invalidPath, 1, 2); err != nil || removed {
		t.Fatalf("invalid JSON remove = %v, %v; want false, nil", removed, err)
	}
	if data, err := os.ReadFile(invalidPath); err != nil || string(data) != "{not json" {
		t.Fatalf("invalid JSON file disturbed: %q %v", data, err)
	}
	if _, err := RemoveRuntimeFile(invalidPath, 0, 2); err == nil {
		t.Fatalf("invalid pid remove succeeded")
	}
	if _, err := RemoveRuntimeFile("", 1, 2); err == nil {
		t.Fatalf("empty path remove succeeded")
	}

	// Symlink and non-regular paths are refused and left untouched.
	target := filepath.Join(t.TempDir(), "target.json")
	if err := WriteRuntimeFile(target, rt); err != nil {
		t.Fatalf("write symlink target: %v", err)
	}
	link := filepath.Join(t.TempDir(), "runtime.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := RemoveRuntimeFile(link, rt.PID, rt.StartTimeTicks); !errors.Is(err, ErrUnsafeRuntimeFile) {
		t.Fatalf("symlink remove error = %v, want ErrUnsafeRuntimeFile", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink target removed: %v", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink disturbed: %v %v", fi, err)
	}
	dirPath := t.TempDir()
	if _, err := RemoveRuntimeFile(dirPath, rt.PID, rt.StartTimeTicks); !errors.Is(err, ErrUnsafeRuntimeFile) {
		t.Fatalf("directory remove error = %v, want ErrUnsafeRuntimeFile", err)
	}
	if fi, err := os.Lstat(dirPath); err != nil || !fi.IsDir() {
		t.Fatalf("directory remove disturbed: %v %v", fi, err)
	}
}

func TestRemoveRuntimeFileDoesNotRemoveOtherContent(t *testing.T) {
	dir := t.TempDir()
	path := RuntimeFilePath(dir)
	other := &RuntimeFile{SchemaVersion: SchemaVersion, PID: 11, StartTimeTicks: 22}
	if err := WriteRuntimeFile(path, other); err != nil {
		t.Fatalf("WriteRuntimeFile: %v", err)
	}
	removed, err := RemoveRuntimeFile(path, 11, 22)
	if err != nil || !removed {
		t.Fatalf("RemoveRuntimeFile = %v, %v", removed, err)
	}
	// RemoveRuntimeFile tolerates nil? It takes only path+ids; a runtime file
	// without start_time_ticks field decodes to 0 and matches 0.
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"pid":5}`), 0o600); err != nil {
		t.Fatalf("write unmatched: %v", err)
	}
	if removed, err := RemoveRuntimeFile(path, 5, 1); err != nil || removed {
		t.Fatalf("zero ticks remove = %v, %v; want false, nil", removed, err)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), `"pid":5`) {
		t.Fatalf("file with mismatched ticks modified: %q %v", data, err)
	}
}
