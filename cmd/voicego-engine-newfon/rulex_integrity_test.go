//go:build linux && newfon && cgo

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	enginev1 "voicego/pkg/api/engine/v1"
	enginesdk "voicego/pkg/sdk/engine"
)

const riLOCPATHMarker = "/nonexistent-voicego-rulex-locpath"

func riWriteFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func riPseudorandom(n int) []byte {
	data := make([]byte, n)
	var state uint32 = 0x9e3779b9
	for i := range data {
		state = state*1664525 + 1013904223
		data[i] = byte(state >> 24)
	}
	return data
}

// riBundledLocaleSource locates a compiled ru_RU.KOI8-R locale directory from
// LOCPATH (when configured) or next to the real test database.
func riBundledLocaleSource(t *testing.T) string {
	t.Helper()
	dbPath := os.Getenv("NEWFON_RULEX_TEST_DB")
	if dbPath == "" {
		dbPath = filepath.Join(t.TempDir(), "rulex.db")
	}
	return nfNativeLocaleSource(dbPath)
}

// riInstallBundledLocale copies a compiled locale directory into
// <dir>/locale/ru_RU.KOI8-R so openRulex can exercise its bundled fallback
// even on hosts without the system locale.
func riInstallBundledLocale(t *testing.T, dir, source string) bool {
	t.Helper()
	if source == "" {
		return false
	}
	src := filepath.Join(source, rulexLocaleName)
	info, err := os.Stat(src)
	if err != nil || !info.IsDir() {
		return false
	}
	dst := filepath.Join(dir, "locale", rulexLocaleName)
	nfNativeCopyDir(t, src, dst)
	return true
}

func riSetLOCPATH(t *testing.T, value string) {
	t.Helper()
	oldValue, hadOld := os.LookupEnv("LOCPATH")
	if err := os.Setenv("LOCPATH", value); err != nil {
		t.Fatalf("set LOCPATH: %v", err)
	}
	t.Cleanup(func() {
		if hadOld {
			_ = os.Setenv("LOCPATH", oldValue)
		} else {
			_ = os.Unsetenv("LOCPATH")
		}
	})
}

// TestRulexIntegrityLocaleMissingGraceful covers the missing ru_RU.KOI8-R
// locale path: opening fails with errRulexLocale and a remediation hint,
// LOCPATH is restored, newBackend warns once and keeps synthesizing, and
// lookups fail soft without noisy warnings. On hosts where the system locale
// is installed this branch is skipped explicitly because glibc resolves it
// before the bundled candidates.
func TestRulexIntegrityLocaleMissingGraceful(t *testing.T) {
	dir := t.TempDir()
	corrupt := riWriteFile(t, dir, "corrupt.db", []byte("this is not an LMDB database"))
	riSetLOCPATH(t, riLOCPATHMarker)

	dict, err := openRulex(corrupt)
	if err == nil {
		if dict != nil {
			_ = dict.Close()
		}
		t.Fatal("openRulex accepted a corrupt database")
	}
	if dict != nil {
		t.Fatal("openRulex returned a dictionary together with an error")
	}
	if os.Getenv("LOCPATH") != riLOCPATHMarker {
		t.Fatalf("LOCPATH after openRulex = %q, want original marker %q", os.Getenv("LOCPATH"), riLOCPATHMarker)
	}
	if !errors.Is(err, errRulexLocale) {
		if errors.Is(err, errRulexDictionary) {
			t.Skipf("%s is installed on this host; locale-missing fallback cannot be reached: %v", rulexLocaleName, err)
		}
		t.Fatalf("openRulex locale error = %v, want errRulexLocale or errRulexDictionary", err)
	}
	msg := err.Error()
	for _, want := range []string{rulexLocaleName, "install the locale", "bundle it under locale/" + rulexLocaleName} {
		if !strings.Contains(msg, want) {
			t.Errorf("locale error %q missing %q", msg, want)
		}
	}

	cfg := defaultConfig()
	cfg.UseRulex = true
	cfg.RulexDictionary = corrupt
	var b backend
	warning := nfNativeCaptureStderr(t, func() {
		b = newBackend(cfg)
	})
	nb, ok := b.(*nativeBackend)
	if !ok {
		t.Fatalf("newBackend returned %T, want *nativeBackend", b)
	}
	if nb.rulex != nil {
		t.Fatal("newBackend opened Rulex despite missing locale")
	}
	lines := strings.Split(strings.TrimSpace(warning), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "Rulex disabled") ||
		!strings.Contains(lines[0], rulexLocaleName) || !strings.Contains(lines[0], "bundle it under locale/") {
		t.Fatalf("newBackend warning = %q, want one actionable Rulex disabled line", warning)
	}

	ctx := context.Background()
	var lookupWarn string
	lookupWarn = nfNativeCaptureStderr(t, func() {
		for _, word := range []string{"молоко", "a\x00b"} {
			pronunciation, found, lookupErr := b.lookup(ctx, word)
			if lookupErr != nil || found || pronunciation != "" {
				t.Errorf("fallback lookup(%q) = %q, %v, %v; want empty, false, nil", word, pronunciation, found, lookupErr)
			}
		}
	})
	if lookupWarn != "" {
		t.Errorf("fallback lookups emitted warning: %q", lookupWarn)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := b.lookup(canceled, "молоко"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fallback lookup error = %v, want context.Canceled", err)
	}

	eng := nfEngineWithBackend(cfg, b)
	info, err := eng.Info(ctx)
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetLibraryVersion() != nativeLibraryVersion {
		t.Fatalf("LibraryVersion = %q, want %q", info.GetLibraryVersion(), nativeLibraryVersion)
	}
	sink, err := nfNativeSynth(t, eng, &enginev1.SynthRequest{Text: "Молоко и корова."})
	if err != nil {
		t.Fatalf("Synthesize without locale: %v", err)
	}
	nfAssertFormat(t, sink, 10000)
	if !nfNativeAnyNonZero(nfDecodePCM16(t, sink.allPCM())) {
		t.Fatal("fallback synthesis produced silent PCM")
	}
	if err := eng.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := eng.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := b.shutdown(ctx); err != nil {
		t.Fatalf("backend shutdown: %v", err)
	}
}

// TestRulexIntegrityCorruptDatabaseMatrix exercises synthetic corrupt LMDB
// files, directory/missing/unreadable paths and a truncated real database.
// When a compiled locale is available it is copied next to the temporary
// databases so the LMDB open failure path is reached even on hosts without
// the system locale.
func TestRulexIntegrityCorruptDatabaseMatrix(t *testing.T) {
	dir := t.TempDir()
	source := riBundledLocaleSource(t)
	bundled := riInstallBundledLocale(t, dir, source)
	riSetLOCPATH(t, riLOCPATHMarker)

	unreadable := riWriteFile(t, dir, "unreadable.db", []byte("database"))
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatalf("chmod unreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0600) })
	if err := os.Mkdir(filepath.Join(dir, "directory.db"), 0700); err != nil {
		t.Fatalf("mkdir directory.db: %v", err)
	}

	type corruptCase struct {
		name      string
		path      string
		definite  bool // path validation must fail before locale resolution
		noLocale  bool
		allowOpen bool
	}
	cases := []corruptCase{
		{name: "empty", path: riWriteFile(t, dir, "empty.db", nil)},
		{name: "garbage", path: riWriteFile(t, dir, "garbage.db", []byte("this is not an LMDB database"))},
		{name: "zeros", path: riWriteFile(t, dir, "zeros.db", make([]byte, 4096))},
		{name: "random", path: riWriteFile(t, dir, "random.db", riPseudorandom(64*1024))},
		{name: "missing", path: filepath.Join(dir, "missing.db"), definite: true},
		{name: "directory", path: filepath.Join(dir, "directory.db"), definite: true},
		{name: "unreadable", path: unreadable, definite: true, noLocale: os.Geteuid() == 0},
	}
	if data, err := os.ReadFile(os.Getenv("NEWFON_RULEX_TEST_DB")); err == nil && len(data) > 100 {
		cases = append(cases, corruptCase{
			name: "truncated", path: riWriteFile(t, dir, "truncated.db", data[:100]), allowOpen: true,
		})
	}

	ctx := context.Background()
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if tc.noLocale {
				t.Skip("running as root: unreadable-file permission check is not enforceable")
			}
			dict, err := openRulex(tc.path)
			if err == nil {
				if !tc.allowOpen {
					if dict != nil {
						_ = dict.Close()
					}
					t.Fatalf("openRulex accepted corrupt case %s", tc.name)
				}
				if dict == nil {
					t.Fatal("openRulex returned nil dictionary and nil error")
				}
				_, _, lookupErr := dict.lookup(ctx, "молоко")
				if lookupErr != nil &&
					!errors.Is(lookupErr, errRulexSearch) &&
					!errors.Is(lookupErr, errRulexResult) &&
					!errors.Is(lookupErr, errRulexDictionary) {
					t.Errorf("lookup on truncated database: %v", lookupErr)
				}
				if closeErr := dict.Close(); closeErr != nil {
					t.Errorf("close truncated dictionary: %v", closeErr)
				}
				return
			}
			if dict != nil {
				t.Fatal("openRulex returned a dictionary together with an error")
			}
			if errors.Is(err, errRulexLocale) {
				if tc.definite {
					t.Fatalf("%s: path validation should fail before locale resolution: %v", tc.name, err)
				}
				if bundled {
					t.Fatalf("%s: bundled locale should have avoided locale error: %v", tc.name, err)
				}
				t.Logf("%s: %s unavailable; LMDB corruption path not reached: %v", tc.name, rulexLocaleName, err)
				return
			}
			if !errors.Is(err, errRulexDictionary) {
				t.Fatalf("%s: openRulex error = %v, want errRulexDictionary", tc.name, err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "rulex open") || !strings.Contains(msg, "dictionary") {
				t.Errorf("%s: error = %q, want rulex open dictionary diagnostic", tc.name, msg)
			}
			if tc.name == "directory" && !strings.Contains(msg, "directory") {
				t.Errorf("directory error = %q, want directory diagnostic", msg)
			}
		})
	}
	if got := os.Getenv("LOCPATH"); got != riLOCPATHMarker {
		t.Fatalf("LOCPATH after corrupt matrix = %q, want %q", got, riLOCPATHMarker)
	}
}

// TestRulexIntegrityConcurrentFailedOpen exercises repeated concurrent opens
// of missing and corrupt dictionaries to catch leaks, panics and data races
// in the failed-open cleanup path.
func TestRulexIntegrityConcurrentFailedOpen(t *testing.T) {
	dir := t.TempDir()
	source := riBundledLocaleSource(t)
	bundled := riInstallBundledLocale(t, dir, source)
	riSetLOCPATH(t, riLOCPATHMarker)

	garbage := riWriteFile(t, dir, "garbage.db", []byte("not an LMDB database"))
	empty := riWriteFile(t, dir, "empty.db", nil)
	missing := filepath.Join(dir, "missing.db")

	type target struct {
		path     string
		definite bool
	}
	targets := []target{
		{garbage, false},
		{empty, false},
		{missing, true},
	}

	const (
		workers = 8
		loops   = 3
	)
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		worker := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < loops; j++ {
				tc := targets[(worker+j)%len(targets)]
				dict, err := openRulex(tc.path)
				if err == nil {
					if dict == nil {
						errCh <- fmt.Errorf("worker %d: nil dictionary and nil error", worker)
						return
					}
					_ = dict.Close()
					continue
				}
				if dict != nil {
					_ = dict.Close()
					errCh <- fmt.Errorf("worker %d: dictionary returned with error %v", worker, err)
					return
				}
				if errors.Is(err, errRulexLocale) {
					if tc.definite || bundled {
						errCh <- fmt.Errorf("worker %d: unexpected locale error for %s: %v", worker, tc.path, err)
						return
					}
					continue
				}
				if !errors.Is(err, errRulexDictionary) {
					errCh <- fmt.Errorf("worker %d: unexpected error %v", worker, err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if got := os.Getenv("LOCPATH"); got != riLOCPATHMarker {
		t.Fatalf("LOCPATH after concurrent opens = %q, want %q", got, riLOCPATHMarker)
	}
}

// TestRulexIntegrityZeroValueLifecycleRace stresses nil and zero-value
// dictionary/backend lifecycle calls concurrently: Close stays idempotent,
// lookups classify canceled/closed/invalid states and nothing races or
// panics.
func TestRulexIntegrityZeroValueLifecycleRace(t *testing.T) {
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	var nilDict *rulexDictionary
	zero := &rulexDictionary{}
	var nilBackend *nativeBackend
	backend := &nativeBackend{cfg: defaultConfig()}

	const (
		workers = 8
		loops   = 40
	)
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		worker := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < loops; j++ {
				if _, _, err := nilDict.lookup(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
					errCh <- fmt.Errorf("worker %d: nil lookup = %v, want errRulexClosed", worker, err)
					return
				}
				if _, _, err := nilDict.lookup(canceled, "молоко"); !errors.Is(err, errRulexClosed) {
					errCh <- fmt.Errorf("worker %d: nil canceled lookup = %v, want errRulexClosed", worker, err)
					return
				}
				if _, err := nilDict.search(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
					errCh <- fmt.Errorf("worker %d: nil search = %v, want errRulexClosed", worker, err)
					return
				}
				if err := nilDict.Close(); err != nil {
					errCh <- fmt.Errorf("worker %d: nil Close = %v", worker, err)
					return
				}

				if _, _, err := zero.lookup(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
					errCh <- fmt.Errorf("worker %d: zero lookup = %v, want errRulexClosed", worker, err)
					return
				}
				if _, _, err := zero.lookup(ctx, ""); !errors.Is(err, errRulexInvalidKey) {
					errCh <- fmt.Errorf("worker %d: zero invalid lookup = %v, want errRulexInvalidKey", worker, err)
					return
				}
				if _, _, err := zero.lookup(canceled, "молоко"); !errors.Is(err, context.Canceled) {
					errCh <- fmt.Errorf("worker %d: zero canceled lookup = %v, want context.Canceled", worker, err)
					return
				}
				if _, err := zero.search(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
					errCh <- fmt.Errorf("worker %d: zero search = %v, want errRulexClosed", worker, err)
					return
				}
				if _, err := zero.search(ctx, ""); !errors.Is(err, errRulexInvalidKey) {
					errCh <- fmt.Errorf("worker %d: zero invalid search = %v, want errRulexInvalidKey", worker, err)
					return
				}
				if err := zero.Close(); err != nil {
					errCh <- fmt.Errorf("worker %d: zero Close = %v", worker, err)
					return
				}
				if err := zero.Close(ctx); err != nil {
					errCh <- fmt.Errorf("worker %d: zero Close(ctx) = %v", worker, err)
					return
				}

				for _, b := range []*nativeBackend{nilBackend, backend} {
					if pronunciation, found, err := b.lookup(ctx, "молоко"); err != nil || found || pronunciation != "" {
						errCh <- fmt.Errorf("worker %d: backend %p lookup = %q, %v, %v", worker, b, pronunciation, found, err)
						return
					}
					if _, _, err := b.lookup(ctx, "a\x00b"); err != nil {
						errCh <- fmt.Errorf("worker %d: backend invalid lookup = %v", worker, err)
						return
					}
					if _, _, err := b.lookup(canceled, "молоко"); !errors.Is(err, context.Canceled) {
						errCh <- fmt.Errorf("worker %d: backend canceled lookup = %v, want context.Canceled", worker, err)
						return
					}
					if err := b.shutdown(ctx); err != nil {
						errCh <- fmt.Errorf("worker %d: backend shutdown = %v", worker, err)
						return
					}
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// TestRulexIntegrityBackendLookupShutdownRace runs real dictionary lookups
// concurrently with backend shutdown, exercising the Close/lookup lock
// ordering and the fail-soft backend lookup contract under the race detector.
func TestRulexIntegrityBackendLookupShutdownRace(t *testing.T) {
	dict, _ := nfNativeOpenTestRulex(t)
	backend := &nativeBackend{cfg: defaultConfig(), rulex: dict}
	ctx := context.Background()
	canceled, cancel := context.WithCancel(ctx)
	cancel()

	const (
		searchers = 6
		closers   = 4
		loops     = 25
	)
	start := make(chan struct{})
	errCh := make(chan error, searchers+closers)
	var wg sync.WaitGroup
	for i := 0; i < searchers; i++ {
		worker := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			words := []string{"молоко", "корова", "молоковоз"}
			for j := 0; j < loops; j++ {
				word := words[(worker+j)%len(words)]
				pronunciation, found, err := backend.lookup(ctx, word)
				if err != nil {
					errCh <- fmt.Errorf("searcher %d lookup(%q): %v", worker, word, err)
					return
				}
				if found && pronunciation == "" {
					errCh <- fmt.Errorf("searcher %d lookup(%q) found empty pronunciation", worker, word)
					return
				}
				if !found && pronunciation != "" {
					errCh <- fmt.Errorf("searcher %d lookup(%q) not found but pronunciation %q", worker, word, pronunciation)
					return
				}
				if pronunciation, found, err := backend.lookup(ctx, "a\x00b"); err != nil || found || pronunciation != "" {
					errCh <- fmt.Errorf("searcher %d invalid lookup = %q, %v, %v", worker, pronunciation, found, err)
					return
				}
				if _, _, err := backend.lookup(canceled, word); !errors.Is(err, context.Canceled) {
					errCh <- fmt.Errorf("searcher %d canceled lookup = %v, want context.Canceled", worker, err)
					return
				}
			}
		}()
	}
	for i := 0; i < closers; i++ {
		worker := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := backend.shutdown(ctx); err != nil {
				errCh <- fmt.Errorf("closer %d shutdown: %v", worker, err)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if pronunciation, found, err := backend.lookup(ctx, "молоко"); err != nil || found || pronunciation != "" {
		t.Fatalf("lookup after shutdown = %q, %v, %v; want empty, false, nil", pronunciation, found, err)
	}
	if err := backend.shutdown(ctx); err != nil {
		t.Fatalf("shutdown after concurrent shutdown: %v", err)
	}
}

// riCloseWithin calls dict.Close in a goroutine and fails the test if the call
// does not return within limit, keeping a broken close implementation from
// hanging the test binary.
func riCloseWithin(t *testing.T, dict *rulexDictionary, ctx context.Context, limit time.Duration) (error, time.Duration) {
	t.Helper()
	resultCh := make(chan error, 1)
	start := time.Now()
	go func() {
		resultCh <- dict.Close(ctx)
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case err := <-resultCh:
		return err, time.Since(start)
	case <-timer.C:
		t.Fatalf("Close blocked for %s with caller context err=%v", limit, ctx.Err())
		return nil, limit
	}
}

// TestRulexCloseBoundedWithWedgedLookup reproduces the M1 scenario: a lookup
// is canceled and returns while its C call is still wedged on the pinned
// executor. Close with a short deadline must return promptly, mark the
// dictionary closed, and leave the C close ordered behind the wedged call so
// it runs once and the executor stops after the call is released.
func TestRulexCloseBoundedWithWedgedLookup(t *testing.T) {
	exec := enginesdk.NewCGoExecutor()
	if err := exec.Start(); err != nil {
		t.Fatalf("start executor: %v", err)
	}
	searchStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSearch := func() {
		releaseOnce.Do(func() { close(release) })
	}
	searchTID := make(chan int, 1)
	closeTID := make(chan int, 1)
	closeRan := make(chan struct{})
	var closeCalls atomic.Int32
	dict := &rulexDictionary{
		state: rulexOpen,
		exec:  exec,
		path:  "wedged.db",
		lookupHook: func(context.Context, string) (string, bool, error) {
			searchTID <- syscall.Gettid()
			close(searchStarted)
			<-release
			return "молоко+", true, nil
		},
		closeHook: func() error {
			if n := closeCalls.Add(1); n != 1 {
				return fmt.Errorf("close hook called %d times", n)
			}
			closeTID <- syscall.Gettid()
			close(closeRan)
			return nil
		},
	}
	t.Cleanup(func() {
		releaseSearch()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = dict.Close(waitCtx)
	})

	lookupCtx, cancelLookup := context.WithCancel(context.Background())
	defer cancelLookup()
	lookupResult := make(chan error, 1)
	go func() {
		_, _, err := dict.lookup(lookupCtx, "молоко")
		lookupResult <- err
	}()
	select {
	case <-searchStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("lookup did not enter the pinned executor hook")
	}
	searchThread := <-searchTID
	cancelLookup()
	select {
	case err := <-lookupResult:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled lookup error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled lookup did not return while the C hook was wedged")
	}

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	closeErr, elapsed := riCloseWithin(t, dict, shortCtx, 2*time.Second)
	cancelShort()
	if elapsed > time.Second {
		t.Fatalf("Close with short context took %s, want prompt return near deadline", elapsed)
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) {
		t.Fatalf("Close error = %v, want context.DeadlineExceeded", closeErr)
	}
	if !errors.Is(closeErr, errRulexClosed) || !errors.Is(closeErr, enginesdk.ErrExecutorStopTimeout) {
		t.Fatalf("Close error = %v, want errRulexClosed and ErrExecutorStopTimeout", closeErr)
	}
	if _, _, err := dict.lookup(context.Background(), "молоко"); !errors.Is(err, errRulexClosed) {
		t.Fatalf("lookup after timed-out Close error = %v, want errRulexClosed", err)
	}
	select {
	case <-closeRan:
		t.Fatal("close hook ran while the earlier lookup was still wedged")
	default:
	}

	secondCtx, cancelSecond := context.WithTimeout(context.Background(), 20*time.Millisecond)
	secondErr, _ := riCloseWithin(t, dict, secondCtx, 2*time.Second)
	cancelSecond()
	if !errors.Is(secondErr, context.DeadlineExceeded) || !errors.Is(secondErr, errRulexClosed) {
		t.Fatalf("second timed-out Close error = %v, want deadline and closed errors", secondErr)
	}

	releaseSearch()
	select {
	case <-closeRan:
	case <-time.After(2 * time.Second):
		t.Fatal("close hook did not run after the wedged lookup was released")
	}
	closeThread := <-closeTID
	if closeThread != searchThread {
		t.Fatalf("close hook ran on tid %d, lookup ran on tid %d; want same pinned thread", closeThread, searchThread)
	}
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("close hook calls = %d, want 1", got)
	}

	finalCtx, cancelFinal := context.WithTimeout(context.Background(), 4*time.Second)
	finalErr, _ := riCloseWithin(t, dict, finalCtx, 5*time.Second)
	cancelFinal()
	if finalErr != nil {
		t.Fatalf("Close after releasing wedged lookup = %v, want nil", finalErr)
	}
	if err := exec.Submit(context.Background(), func() error { return nil }); !errors.Is(err, enginesdk.ErrExecutorStopped) {
		t.Fatalf("executor Submit after Close = %v, want ErrExecutorStopped", err)
	}
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("close hook calls after final Close = %d, want 1", got)
	}
}

// TestRulexCloseOrdersAfterActiveLookup covers an uncanceled in-flight lookup:
// Close still returns at its deadline, the active lookup completes normally,
// and the C close runs once afterwards on the same pinned thread.
func TestRulexCloseOrdersAfterActiveLookup(t *testing.T) {
	exec := enginesdk.NewCGoExecutor()
	if err := exec.Start(); err != nil {
		t.Fatalf("start executor: %v", err)
	}
	searchStarted := make(chan struct{})
	searchReturned := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSearch := func() {
		releaseOnce.Do(func() { close(release) })
	}
	searchTID := make(chan int, 1)
	closeTID := make(chan int, 1)
	closeRan := make(chan struct{})
	var closeCalls atomic.Int32
	dict := &rulexDictionary{
		state: rulexOpen,
		exec:  exec,
		path:  "active.db",
		lookupHook: func(context.Context, string) (string, bool, error) {
			searchTID <- syscall.Gettid()
			close(searchStarted)
			<-release
			close(searchReturned)
			return "молоко+", true, nil
		},
		closeHook: func() error {
			if n := closeCalls.Add(1); n != 1 {
				return fmt.Errorf("close hook called %d times", n)
			}
			select {
			case <-searchReturned:
			default:
				return errors.New("close hook ran before the active lookup completed its search")
			}
			closeTID <- syscall.Gettid()
			close(closeRan)
			return nil
		},
	}
	t.Cleanup(func() {
		releaseSearch()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = dict.Close(waitCtx)
	})

	type lookupOutcome struct {
		pronunciation string
		found         bool
		err           error
	}
	lookupResult := make(chan lookupOutcome, 1)
	go func() {
		pronunciation, found, err := dict.lookup(context.Background(), "молоко")
		lookupResult <- lookupOutcome{pronunciation: pronunciation, found: found, err: err}
	}()
	select {
	case <-searchStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("lookup did not enter the pinned executor hook")
	}
	searchThread := <-searchTID

	shortCtx, cancelShort := context.WithTimeout(context.Background(), 40*time.Millisecond)
	closeErr, elapsed := riCloseWithin(t, dict, shortCtx, 2*time.Second)
	cancelShort()
	if elapsed > time.Second {
		t.Fatalf("Close with short context took %s, want prompt return near deadline", elapsed)
	}
	if !errors.Is(closeErr, context.DeadlineExceeded) || !errors.Is(closeErr, errRulexClosed) {
		t.Fatalf("Close error = %v, want deadline and closed errors", closeErr)
	}
	select {
	case <-closeRan:
		t.Fatal("close hook ran before the active lookup was released")
	default:
	}

	releaseSearch()
	select {
	case outcome := <-lookupResult:
		if outcome.err != nil || !outcome.found || outcome.pronunciation != "молоко+" {
			t.Fatalf("active lookup = %q, %v, %v; want молоко+, true, nil",
				outcome.pronunciation, outcome.found, outcome.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active lookup did not finish after release")
	}
	select {
	case <-closeRan:
	case <-time.After(2 * time.Second):
		t.Fatal("close hook did not run after active lookup finished")
	}
	closeThread := <-closeTID
	if closeThread != searchThread {
		t.Fatalf("close hook ran on tid %d, lookup ran on tid %d; want same pinned thread", closeThread, searchThread)
	}
	if got := closeCalls.Load(); got != 1 {
		t.Fatalf("close hook calls = %d, want 1", got)
	}

	finalCtx, cancelFinal := context.WithTimeout(context.Background(), 4*time.Second)
	finalErr, _ := riCloseWithin(t, dict, finalCtx, 5*time.Second)
	cancelFinal()
	if finalErr != nil {
		t.Fatalf("final Close = %v, want nil", finalErr)
	}
	if err := exec.Submit(context.Background(), func() error { return nil }); !errors.Is(err, enginesdk.ErrExecutorStopped) {
		t.Fatalf("executor Submit after Close = %v, want ErrExecutorStopped", err)
	}
}
