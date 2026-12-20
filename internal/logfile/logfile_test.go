package logfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func TestNewValidatesArgsAndPermissions(t *testing.T) {
	if _, err := New("", 10, 1); err == nil {
		t.Fatal("New empty path succeeded")
	}
	if _, err := New(filepath.Join(t.TempDir(), "x.log"), 0, 1); err == nil {
		t.Fatal("New maxBytes=0 succeeded")
	}
	if _, err := New(filepath.Join(t.TempDir(), "x.log"), 10, -1); err == nil {
		t.Fatal("New keep=-1 succeeded")
	}

	path := filepath.Join(t.TempDir(), "voicego.log")
	w, err := New(path, 1024, 3)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := w.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("mode = %o, want 0600", got)
	}
	if got := readFile(t, path); got != "hello\n" {
		t.Errorf("content = %q, want hello\\n", got)
	}

	// Pre-existing file with broader permissions is tightened and appended.
	existing := filepath.Join(t.TempDir(), "existing.log")
	if err := os.WriteFile(existing, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if err := os.Chmod(existing, 0o644); err != nil {
		t.Fatalf("chmod fixture: %v", err)
	}
	w2, err := New(existing, 1024, 3)
	if err != nil {
		t.Fatalf("New existing: %v", err)
	}
	if _, err := w2.Write([]byte("new\n")); err != nil {
		t.Fatalf("Write existing: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close existing: %v", err)
	}
	fi, err = os.Stat(existing)
	if err != nil {
		t.Fatalf("stat existing: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("existing mode = %o, want 0600", got)
	}
	if got := readFile(t, existing); got != "old\nnew\n" {
		t.Errorf("existing content = %q, want old\\nnew\\n", got)
	}
}

func TestNewRejectsNonRegularAndSymlink(t *testing.T) {
	t.Run("missing parent dir", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing", "x.log")
		if _, err := New(path, 10, 1); err == nil {
			t.Fatal("New with missing parent succeeded")
		}
	})

	t.Run("directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dir")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if _, err := New(path, 10, 1); err == nil {
			t.Fatal("New on directory succeeded")
		}
	})

	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target.log")
		if err := os.WriteFile(target, []byte("secret\n"), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		link := filepath.Join(dir, "link.log")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := New(link, 10, 1); err == nil {
			t.Fatal("New on symlink succeeded")
		}
		if got := readFile(t, target); got != "secret\n" {
			t.Errorf("symlink target modified: %q", got)
		}
	})

	t.Run("fifo", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pipe")
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Skipf("mkfifo unavailable: %v", err)
		}
		if _, err := New(path, 10, 1); err == nil {
			t.Fatal("New on fifo succeeded")
		}
	})
}

func TestRotationBySizeAndKeep(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicego.log")
	w, err := New(path, 40, 3)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()

	chunk := func(c string) string {
		return strings.Repeat(c, 25)
	}
	write := func(s string) {
		t.Helper()
		if n, err := w.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}

	write(chunk("a")) // active: a
	if got := readFile(t, path); got != chunk("a") {
		t.Fatalf("active after a = %q", got)
	}
	write(chunk("b")) // rotate: .1=a, active=b
	write(chunk("c")) // .2=a, .1=b, active=c
	write(chunk("d")) // .3=a, .2=b, .1=c, active=d
	write(chunk("e")) // .3=b, .2=c, .1=d, active=e (a pruned)

	want := map[string]string{
		path:        chunk("e"),
		path + ".1": chunk("d"),
		path + ".2": chunk("c"),
		path + ".3": chunk("b"),
	}
	for p, wantContent := range want {
		if got := readFile(t, p); got != wantContent {
			t.Errorf("%s = %q, want %q", filepath.Base(p), got, wantContent)
		}
	}
	if _, err := os.Stat(path + ".4"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s.4 exists (err=%v), want pruned", path, err)
	}
}

func TestRotationKeepZeroDiscardsOldFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicego.log")
	w, err := New(path, 20, 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("first-line-longer")); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if _, err := w.Write([]byte("second-line-long")); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if got := readFile(t, path); got != "second-line-long" {
		t.Errorf("active = %q, want second-line-long", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "voicego.log" {
		t.Errorf("dir entries = %v, want only active log file", entries)
	}
}

func TestRotationKeepOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicego.log")
	w, err := New(path, 10, 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	for _, s := range []string{"12345678", "abcdefgh", "ABCDEFGH"} {
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatalf("Write(%q): %v", s, err)
		}
	}
	if got := readFile(t, path); got != "ABCDEFGH" {
		t.Errorf("active = %q", got)
	}
	if got := readFile(t, path+".1"); got != "abcdefgh" {
		t.Errorf(".1 = %q", got)
	}
	if _, err := os.Stat(path + ".2"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".2 exists, want only one rotated generation")
	}
}

func TestExistingFileRotatesBeforeExceedingLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicego.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 30)), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	w, err := New(path, 40, 2)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := w.Write([]byte(strings.Repeat("y", 20))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := readFile(t, path+".1"); got != strings.Repeat("x", 30) {
		t.Errorf(".1 = %q, want pre-existing content", got)
	}
	if got := readFile(t, path); got != strings.Repeat("y", 20) {
		t.Errorf("active = %q, want new write", got)
	}
}

func TestConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicego.log")
	w, err := New(path, 128, 100)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const goroutines = 8
	const perGoroutine = 60
	errCh := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				line := fmt.Sprintf("g%02d-l%02d\n", g, i)
				if _, err := w.Write([]byte(line)); err != nil {
					errCh <- fmt.Errorf("write %q: %w", line, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("%v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var files []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "voicego.log") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	seen := map[string]int{}
	for _, f := range files {
		for _, line := range strings.Split(readFile(t, f), "\n") {
			if line != "" {
				seen[line]++
			}
		}
	}
	for g := 0; g < goroutines; g++ {
		for i := 0; i < perGoroutine; i++ {
			line := fmt.Sprintf("g%02d-l%02d", g, i)
			if seen[line] != 1 {
				t.Errorf("line %q seen %d times, want 1", line, seen[line])
			}
		}
	}
	if len(seen) != goroutines*perGoroutine {
		t.Errorf("unique lines = %d, want %d", len(seen), goroutines*perGoroutine)
	}
}

func TestWriteAndCloseErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "voicego.log")
	w, err := New(path, 1024, 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := w.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Write after Close err = %v, want os.ErrClosed", err)
	}

	// Underlying write failure is surfaced.
	path2 := filepath.Join(t.TempDir(), "voicego2.log")
	w2, err := New(path2, 1024, 1)
	if err != nil {
		t.Fatalf("New w2: %v", err)
	}
	w2.mu.Lock()
	if err := w2.f.Close(); err != nil {
		w2.mu.Unlock()
		t.Fatalf("close underlying: %v", err)
	}
	w2.mu.Unlock()
	if _, err := w2.Write([]byte("x")); err == nil {
		t.Error("Write with closed underlying file succeeded")
	}
	_ = w2.Close()
}

func TestRotationRejectsNonRegularTargets(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{
			name: "directory target",
			setup: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, "voicego.log.1"), 0o700); err != nil {
					t.Fatalf("mkdir target: %v", err)
				}
			},
		},
		{
			name: "symlink target",
			setup: func(t *testing.T, dir string) {
				if err := os.Symlink("/etc/passwd", filepath.Join(dir, "voicego.log.1")); err != nil {
					t.Fatalf("symlink target: %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "voicego.log")
			w, err := New(path, 10, 1)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer w.Close()
			if _, err := w.Write([]byte("12345678")); err != nil {
				t.Fatalf("initial Write: %v", err)
			}
			tc.setup(t, dir)
			if _, err := w.Write([]byte("abcdefgh")); err == nil {
				t.Fatal("Write triggering rotation to non-regular target succeeded")
			}
			if got := readFile(t, path); got != "12345678" {
				t.Errorf("active = %q, want original content preserved", got)
			}
			// Writer remains usable after a failed rotation once the target is
			// fixed (proves reopen path did not leave the handle nil).
			if err := os.Remove(filepath.Join(dir, "voicego.log.1")); err != nil {
				t.Fatalf("remove target: %v", err)
			}
			if _, err := w.Write([]byte("abcdefgh")); err != nil {
				t.Fatalf("Write after fixing target: %v", err)
			}
			if got := readFile(t, path); got != "abcdefgh" {
				t.Errorf("active after recovery = %q", got)
			}
			if got := readFile(t, path+".1"); got != "12345678" {
				t.Errorf(".1 after recovery = %q", got)
			}
		})
	}
}

func TestRotationReopenFailureRetriesAndRecovers(t *testing.T) {
	for _, keep := range []int{0, 1} {
		t.Run(fmt.Sprintf("keep=%d", keep), func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "logs")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			path := filepath.Join(dir, "voicego.log")
			w, err := New(path, 10, keep)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer w.Close()
			if _, err := w.Write([]byte("12345678")); err != nil {
				t.Fatalf("initial Write: %v", err)
			}
			// Removing the parent makes the rotation reopen fail (ENOENT).
			if err := os.RemoveAll(dir); err != nil {
				t.Fatalf("remove parent: %v", err)
			}
			if _, err := w.Write([]byte("abcdefgh")); err == nil {
				t.Fatal("rotating Write with removed parent succeeded")
			}
			// Subsequent Writes must report the reopen failure, not a
			// misleading os.ErrClosed, and must not mark the writer closed.
			for i := 0; i < 3; i++ {
				_, err := w.Write([]byte("retry"))
				if err == nil {
					t.Fatal("Write with missing parent succeeded")
				}
				if errors.Is(err, os.ErrClosed) {
					t.Fatalf("Write with missing parent err = %v, must not be os.ErrClosed", err)
				}
				if !strings.Contains(err.Error(), "reopen") {
					t.Fatalf("Write with missing parent err = %v, want reopen context", err)
				}
			}
			// Restoring the parent lets the next Write reopen and resume.
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatalf("recreate parent: %v", err)
			}
			if n, err := w.Write([]byte("recovered")); err != nil || n != len("recovered") {
				t.Fatalf("Write after recovery = %d, %v", n, err)
			}
			if got := readFile(t, path); got != "recovered" {
				t.Errorf("active after recovery = %q, want recovered", got)
			}
			if err := w.Close(); err != nil {
				t.Fatalf("Close after recovery: %v", err)
			}
			if _, err := w.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
				t.Errorf("Write after Close err = %v, want os.ErrClosed", err)
			}
		})
	}
}

func TestRotationReopenFailureThenClose(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "logs")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(dir, "voicego.log")
	w, err := New(path, 10, 1)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("initial Write: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove parent: %v", err)
	}
	if _, err := w.Write([]byte("abcdefgh")); err == nil {
		t.Fatal("rotating Write with removed parent succeeded")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close after failed reopen: %v", err)
	}
	if _, err := w.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Write after Close err = %v, want os.ErrClosed", err)
	}
}

func TestRotationKeepZeroLeavesPreexistingRotatedFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "voicego.log")
	for suffix, content := range map[string]string{".1": "older-one\n", ".2": "older-two\n"} {
		if err := os.WriteFile(path+suffix, []byte(content), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", suffix, err)
		}
	}
	w, err := New(path, 10, 0)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("12345678")); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if _, err := w.Write([]byte("abcdefgh")); err != nil {
		t.Fatalf("Write 2 (rotate): %v", err)
	}
	if got := readFile(t, path); got != "abcdefgh" {
		t.Errorf("active = %q, want abcdefgh", got)
	}
	if got := readFile(t, path+".1"); got != "older-one\n" {
		t.Errorf(".1 = %q, want pre-existing content preserved", got)
	}
	if got := readFile(t, path+".2"); got != "older-two\n" {
		t.Errorf(".2 = %q, want pre-existing content preserved", got)
	}
	if _, err := os.Stat(path + ".3"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".3 exists (err=%v), want no new rotated file with keep=0", err)
	}
}
