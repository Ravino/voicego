//go:build linux && newfon && cgo

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/text/encoding/charmap"

	enginev1 "voicego/pkg/api/engine/v1"
)

func nfNativeNewEngine(t *testing.T, cfg config) *newfon {
	t.Helper()
	eng := newEngine(cfg)
	t.Cleanup(func() {
		if err := eng.Shutdown(context.Background()); err != nil {
			t.Errorf("engine Shutdown: %v", err)
		}
	})
	return eng
}

func nfNativeCaptureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	file, err := os.CreateTemp(t.TempDir(), "stderr-*")
	if err != nil {
		t.Fatalf("create stderr capture file: %v", err)
	}
	name := file.Name()
	os.Stderr = file
	defer func() {
		os.Stderr = old
		_ = file.Close()
	}()
	fn()
	if err := file.Close(); err != nil {
		t.Fatalf("close stderr capture file: %v", err)
	}
	os.Stderr = old
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read stderr capture file: %v", err)
	}
	return string(data)
}

func nfNativeRequireDBPath(t *testing.T) string {
	t.Helper()
	path := os.Getenv("NEWFON_RULEX_TEST_DB")
	if path == "" {
		t.Skip("NEWFON_RULEX_TEST_DB is not set; skipping real Rulex database test")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Skipf("NEWFON_RULEX_TEST_DB %q is unavailable: %v", path, err)
	}
	if info.IsDir() {
		t.Skipf("NEWFON_RULEX_TEST_DB %q is a directory", path)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Skipf("NEWFON_RULEX_TEST_DB %q is unreadable: %v", path, err)
	}
	_ = file.Close()
	return path
}

func nfNativeOpenTestRulex(t *testing.T) (*rulexDictionary, string) {
	t.Helper()
	path := nfNativeRequireDBPath(t)
	dict, err := openRulex(path)
	if err != nil {
		if errors.Is(err, errRulexLocale) {
			t.Skipf("%s locale unavailable, skipping real Rulex database test: %v", rulexLocaleName, err)
		}
		t.Fatalf("openRulex(%q): %v", path, err)
	}
	t.Cleanup(func() {
		if err := dict.Close(); err != nil {
			t.Errorf("dictionary Close: %v", err)
		}
	})
	return dict, path
}

func nfNativeCopyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func nfNativeCopyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0644)
	})
	if err != nil {
		t.Fatalf("copy directory %s to %s: %v", src, dst, err)
	}
}

func nfNativeLocaleSource(dictPath string) string {
	var candidates []string
	for _, dir := range filepath.SplitList(os.Getenv("LOCPATH")) {
		if dir != "" {
			candidates = append(candidates, dir)
		}
	}
	candidates = append(candidates, filepath.Join(filepath.Dir(dictPath), "locale"))
	for _, dir := range candidates {
		info, err := os.Stat(filepath.Join(dir, rulexLocaleName))
		if err == nil && info.IsDir() {
			return dir
		}
	}
	return ""
}

func nfNativeSynth(t *testing.T, eng *newfon, req *enginev1.SynthRequest) (*nfSink, error) {
	t.Helper()
	sink := &nfSink{}
	err := eng.Synthesize(context.Background(), req, sink)
	return sink, err
}

func nfNativeSynthPCM(t *testing.T, eng *newfon, req *enginev1.SynthRequest, wantRate uint32) []byte {
	t.Helper()
	sink, err := nfNativeSynth(t, eng, req)
	if err != nil {
		t.Fatalf("Synthesize(%q): %v", req.GetText(), err)
	}
	nfAssertFormat(t, sink, wantRate)
	return sink.allPCM()
}

func nfNativeAnyNonZero(samples []int16) bool {
	for _, sample := range samples {
		if sample != 0 {
			return true
		}
	}
	return false
}

func TestActualRulexPronunciation(t *testing.T) {
	dict, path := nfNativeOpenTestRulex(t)
	ctx := context.Background()

	cases := map[string]string{
		"молоко": "молоко+",
		"корова": "коро+ва",
	}
	for word, want := range cases {
		got, found, err := dict.lookup(ctx, word)
		if err != nil || !found || got != want {
			t.Fatalf("lookup(%q) = %q, %v, %v; want %q, true, nil", word, got, found, err, want)
		}
		searched, err := dict.search(ctx, word)
		if err != nil || searched != want {
			t.Fatalf("search(%q) = %q, %v; want %q, nil", word, searched, err, want)
		}
	}
	missing := "молоковоз"
	got, found, err := dict.lookup(ctx, missing)
	if err != nil || found || got != "" {
		t.Fatalf("lookup(%q) = %q, %v, %v; want empty, false, nil", missing, got, found, err)
	}
	searched, err := dict.search(ctx, missing)
	if err != nil || searched != missing {
		t.Fatalf("search(%q) = %q, %v; want original word, nil", missing, searched, err)
	}

	cfg := defaultConfig()
	processed := processText("Молоко и корова. Мо́локо.", cfg)
	lookup := func(_ context.Context, word string) (string, bool, error) {
		return dict.lookup(ctx, word)
	}
	var encoded []byte
	for _, chunk := range sourceSegments(processed) {
		part, err := encodeChunk(chunk, cfg, lookup)
		if err != nil {
			t.Fatalf("encodeChunk(%q): %v", chunk, err)
		}
		encoded = append(encoded, part...)
	}
	decoded, err := charmap.KOI8R.NewDecoder().String(string(encoded))
	if err != nil {
		t.Fatalf("decode KOI8-R: %v", err)
	}
	const wantText = "молоко+ и коро+ва. Мо+локо."
	if decoded != wantText {
		t.Fatalf("Rulex text = %q, want %q", decoded, wantText)
	}

	cfg.UseRulex = true
	cfg.RulexDictionary = path
	withRulex := nfNativeNewEngine(t, cfg)
	plainCfg := defaultConfig()
	plain := nfNativeNewEngine(t, plainCfg)
	req := &enginev1.SynthRequest{Text: "Вот молоко и корова."}
	rulexPCM := nfNativeSynthPCM(t, withRulex, req, 10000)
	plainPCM := nfNativeSynthPCM(t, plain, req, 10000)
	if bytes.Equal(rulexPCM, plainPCM) {
		t.Fatal("Rulex synthesis produced the same PCM as plain synthesis")
	}
	if err := dict.Close(); err != nil {
		t.Fatalf("dictionary Close: %v", err)
	}
	if err := dict.Close(ctx); err != nil {
		t.Fatalf("second dictionary Close: %v", err)
	}
}

func TestRulexParseResult(t *testing.T) {
	valid := append([]byte{0xC1, 0xC2, 0xC3, '+'}, 0, 'x', 'y')
	got, err := parseRulexResult(valid)
	if err != nil {
		t.Fatalf("parse valid result: %v", err)
	}
	want, err := charmap.KOI8R.NewDecoder().String(string([]byte{0xC1, 0xC2, 0xC3, '+'}))
	if err != nil {
		t.Fatalf("decode expected value: %v", err)
	}
	if got != want {
		t.Fatalf("parseRulexResult = %q, want %q", got, want)
	}
	empty, err := parseRulexResult([]byte{0})
	if err != nil || empty != "" {
		t.Fatalf("parse empty result = %q, %v; want empty, nil", empty, err)
	}
	if _, err := parseRulexResult(nil); !errors.Is(err, errRulexResult) {
		t.Fatalf("parse nil buffer error = %v, want errRulexResult", err)
	}
	if _, err := parseRulexResult(bytes.Repeat([]byte{'a'}, 256)); !errors.Is(err, errRulexResult) {
		t.Fatalf("parse unterminated buffer error = %v, want errRulexResult", err)
	}
}

func TestRulexEncodeKey(t *testing.T) {
	encoded, err := encodeRulexKey("молоко")
	if err != nil {
		t.Fatalf("encodeRulexKey(молоко): %v", err)
	}
	want, err := charmap.KOI8R.NewEncoder().String("молоко")
	if err != nil {
		t.Fatalf("encode expected key: %v", err)
	}
	if encoded != want {
		t.Fatalf("encoded key = %q, want %q", encoded, want)
	}
	for _, word := range []string{"молоко😀", "молоко😀😀", "МОЛОКО"} {
		got, err := encodeRulexKey(word)
		if err != nil {
			t.Fatalf("encodeRulexKey(%q) error = %v, want ignored-unencodable/lowercase key", word, err)
		}
		if got != want {
			t.Fatalf("encodeRulexKey(%q) = %q, want %q", word, got, want)
		}
	}
	if _, err := encodeRulexKey(strings.Repeat("a", 50)); err != nil {
		t.Fatalf("50-byte key rejected: %v", err)
	}
	if _, err := encodeRulexKey(strings.Repeat("a", 50) + "😀"); err != nil {
		t.Fatalf("50-byte key plus ignored rune rejected: %v", err)
	}
	invalid := []string{
		"",
		"a\x00b",
		"😀",
		strings.Repeat("a", 51),
		strings.Repeat("а", 51),
	}
	for _, word := range invalid {
		if _, err := encodeRulexKey(word); !errors.Is(err, errRulexInvalidKey) {
			t.Fatalf("encodeRulexKey(%q) error = %v, want errRulexInvalidKey", word, err)
		}
	}
}

func TestRulexNilAndClosedObjects(t *testing.T) {
	ctx := context.Background()
	var nilDict *rulexDictionary
	if err := nilDict.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
	if _, _, err := nilDict.lookup(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
		t.Fatalf("nil lookup error = %v, want errRulexClosed", err)
	}
	if _, err := nilDict.search(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
		t.Fatalf("nil search error = %v, want errRulexClosed", err)
	}
	zero := &rulexDictionary{}
	for _, dict := range []*rulexDictionary{zero} {
		if err := dict.Close(); err != nil {
			t.Fatalf("zero Close: %v", err)
		}
		if err := dict.Close(ctx); err != nil {
			t.Fatalf("second zero Close: %v", err)
		}
		if _, _, err := dict.lookup(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
			t.Fatalf("zero lookup error = %v, want errRulexClosed", err)
		}
		if _, err := dict.search(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
			t.Fatalf("zero search error = %v, want errRulexClosed", err)
		}
	}

	var nilBackend *nativeBackend
	if pronunciation, found, err := nilBackend.lookup(ctx, "молоко"); err != nil || found || pronunciation != "" {
		t.Fatalf("nil backend lookup = %q, %v, %v; want empty, false, nil", pronunciation, found, err)
	}
	if err := nilBackend.shutdown(ctx); err != nil {
		t.Fatalf("nil backend shutdown: %v", err)
	}
	backend := &nativeBackend{cfg: defaultConfig()}
	if err := backend.shutdown(nil); err != nil {
		t.Fatalf("backend shutdown nil ctx: %v", err)
	}
	if err := backend.shutdown(ctx); err != nil {
		t.Fatalf("second backend shutdown: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := nilBackend.lookup(canceled, "молоко"); !errors.Is(err, context.Canceled) {
		t.Fatalf("nil backend canceled lookup error = %v, want context.Canceled", err)
	}
}

func TestRulexOpenRejectsInvalidPaths(t *testing.T) {
	if _, err := openRulex(""); !errors.Is(err, errRulexDictionary) {
		t.Fatalf("openRulex(empty) error = %v, want errRulexDictionary", err)
	}
	dir := t.TempDir()
	if _, err := openRulex(dir); !errors.Is(err, errRulexDictionary) {
		t.Fatalf("openRulex(directory) error = %v, want errRulexDictionary", err)
	}
	missing := filepath.Join(dir, "missing.db")
	if _, err := openRulex(missing); !errors.Is(err, errRulexDictionary) {
		t.Fatalf("openRulex(missing) error = %v, want errRulexDictionary", err)
	}
}

func TestRulexCorruptOrTruncatedDatabase(t *testing.T) {
	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(emptyPath, nil, 0600); err != nil {
		t.Fatalf("write empty db: %v", err)
	}
	garbagePath := filepath.Join(dir, "garbage.db")
	if err := os.WriteFile(garbagePath, []byte("this is not an LMDB database"), 0600); err != nil {
		t.Fatalf("write garbage db: %v", err)
	}
	ctx := context.Background()

	for name, path := range map[string]string{"empty": emptyPath, "garbage": garbagePath} {
		t.Run(name, func(t *testing.T) {
			dict, err := openRulex(path)
			if errors.Is(err, errRulexLocale) {
				t.Skipf("%s locale unavailable: %v", rulexLocaleName, err)
			}
			if err == nil {
				if dict != nil {
					_ = dict.Close()
				}
				t.Fatalf("openRulex accepted %s database", name)
			}
			if !errors.Is(err, errRulexDictionary) {
				t.Fatalf("openRulex(%s) error = %v, want errRulexDictionary", path, err)
			}
		})
	}

	if envPath := os.Getenv("NEWFON_RULEX_TEST_DB"); envPath != "" {
		data, err := os.ReadFile(envPath)
		if err == nil && len(data) > 100 {
			t.Run("truncated", func(t *testing.T) {
				truncated := filepath.Join(dir, "truncated.db")
				if err := os.WriteFile(truncated, data[:100], 0600); err != nil {
					t.Fatalf("write truncated db: %v", err)
				}
				dict, err := openRulex(truncated)
				if err != nil {
					if errors.Is(err, errRulexLocale) {
						t.Skipf("%s locale unavailable: %v", rulexLocaleName, err)
					}
					if !errors.Is(err, errRulexDictionary) {
						t.Fatalf("openRulex(truncated) error = %v, want errRulexDictionary", err)
					}
					return
				}
				if dict == nil {
					t.Fatal("openRulex(truncated) returned nil dictionary and nil error")
				}
				_, _, lookupErr := dict.lookup(ctx, "молоко")
				if lookupErr != nil &&
					!errors.Is(lookupErr, errRulexSearch) &&
					!errors.Is(lookupErr, errRulexResult) &&
					!errors.Is(lookupErr, errRulexDictionary) {
					t.Fatalf("lookup on truncated database: %v", lookupErr)
				}
				if err := dict.Close(); err != nil {
					t.Fatalf("close truncated dictionary: %v", err)
				}
			})
		}
	}
}

func TestRulexLifecycle(t *testing.T) {
	dict, _ := nfNativeOpenTestRulex(t)
	ctx := context.Background()

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := dict.lookup(canceled, "молоко"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lookup error = %v, want context.Canceled", err)
	}
	for _, word := range []string{"", "a\x00b", strings.Repeat("a", 51), "😀", "ъъъъъ"} {
		if _, _, err := dict.lookup(ctx, word); !errors.Is(err, errRulexInvalidKey) {
			t.Fatalf("lookup(%q) error = %v, want errRulexInvalidKey", word, err)
		}
	}

	const (
		searchers = 8
		closers   = 6
		loops     = 20
	)
	start := make(chan struct{})
	errCh := make(chan error, searchers+closers)
	var wg sync.WaitGroup
	for i := 0; i < searchers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < loops; j++ {
				pronunciation, found, err := dict.lookup(ctx, "молоко")
				if err == nil {
					if !found || pronunciation != "молоко+" {
						errCh <- fmt.Errorf("concurrent lookup = %q, %v, nil; want молоко+, true", pronunciation, found)
						return
					}
					continue
				}
				if !errors.Is(err, errRulexClosed) {
					errCh <- fmt.Errorf("concurrent lookup error = %v, want errRulexClosed", err)
					return
				}
				return
			}
		}()
	}
	for i := 0; i < closers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := dict.Close(ctx); err != nil {
				errCh <- fmt.Errorf("concurrent Close: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if err := dict.Close(); err != nil {
		t.Fatalf("Close after concurrent close: %v", err)
	}
	if err := dict.Close(ctx); err != nil {
		t.Fatalf("second Close after concurrent close: %v", err)
	}
	if _, _, err := dict.lookup(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
		t.Fatalf("lookup after Close error = %v, want errRulexClosed", err)
	}
	if _, err := dict.search(ctx, "молоко"); !errors.Is(err, errRulexClosed) {
		t.Fatalf("search after Close error = %v, want errRulexClosed", err)
	}

	backend := &nativeBackend{cfg: defaultConfig(), rulex: dict}
	if pronunciation, found, err := backend.lookup(ctx, "молоко"); err != nil || found || pronunciation != "" {
		t.Fatalf("backend lookup after Close = %q, %v, %v; want empty, false, nil", pronunciation, found, err)
	}
	if pronunciation, found, err := backend.lookup(ctx, "a\x00b"); err != nil || found || pronunciation != "" {
		t.Fatalf("backend invalid-key lookup = %q, %v, %v; want empty, false, nil", pronunciation, found, err)
	}
	shutdownErrs := make([]error, 8)
	for i := range shutdownErrs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			shutdownErrs[i] = backend.shutdown(ctx)
		}(i)
	}
	wg.Wait()
	for i, err := range shutdownErrs {
		if err != nil {
			t.Fatalf("backend shutdown %d: %v", i, err)
		}
	}
}

func TestRulexBundledLocaleFallback(t *testing.T) {
	dbPath := nfNativeRequireDBPath(t)
	source := nfNativeLocaleSource(dbPath)
	if source == "" {
		t.Skipf("no bundled %s locale directory available", rulexLocaleName)
	}
	dir := t.TempDir()
	dictCopy := filepath.Join(dir, "rulex.db")
	nfNativeCopyFile(t, dbPath, dictCopy)
	localeDir := filepath.Join(dir, "locale")
	nfNativeCopyDir(t, filepath.Join(source, rulexLocaleName), filepath.Join(localeDir, rulexLocaleName))

	const marker = "/nonexistent-voicego-locpath"
	oldValue, hadOld := os.LookupEnv("LOCPATH")
	if err := os.Setenv("LOCPATH", marker); err != nil {
		t.Fatalf("set LOCPATH: %v", err)
	}
	defer func() {
		if hadOld {
			_ = os.Setenv("LOCPATH", oldValue)
		} else {
			_ = os.Unsetenv("LOCPATH")
		}
	}()

	cfg := defaultConfig()
	cfg.UseRulex = true
	cfg.RulexDictionary = dictCopy
	var b backend
	warning := nfNativeCaptureStderr(t, func() {
		b = newBackend(cfg)
	})
	if warning != "" {
		t.Fatalf("unexpected warning opening bundled dictionary: %s", strings.TrimSpace(warning))
	}
	t.Cleanup(func() {
		if err := b.shutdown(context.Background()); err != nil {
			t.Errorf("backend shutdown: %v", err)
		}
	})
	nb, ok := b.(*nativeBackend)
	if !ok || nb.rulex == nil {
		t.Fatalf("bundled locale fallback did not open dictionary: %#v", b)
	}
	pronunciation, found, err := b.lookup(context.Background(), "молоко")
	if err != nil || !found || pronunciation != "молоко+" {
		t.Fatalf("lookup via bundled locale = %q, %v, %v; want молоко+, true, nil", pronunciation, found, err)
	}
	if got := os.Getenv("LOCPATH"); got != marker {
		t.Fatalf("LOCPATH after bundled locale resolution = %q, want %q", got, marker)
	}
	if err := b.shutdown(context.Background()); err != nil {
		t.Fatalf("backend shutdown: %v", err)
	}
}

func TestRulexUnavailableWarnsAndSynthesizes(t *testing.T) {
	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(emptyPath, nil, 0600); err != nil {
		t.Fatalf("write empty db: %v", err)
	}
	corruptPath := filepath.Join(dir, "corrupt.db")
	if err := os.WriteFile(corruptPath, []byte("corrupt"), 0600); err != nil {
		t.Fatalf("write corrupt db: %v", err)
	}
	cases := []struct {
		name    string
		use     bool
		path    string
		warning bool
	}{
		{name: "missing", use: true, path: filepath.Join(dir, "missing.db"), warning: true},
		{name: "empty", use: true, path: emptyPath, warning: true},
		{name: "corrupt", use: true, path: corruptPath, warning: true},
		{name: "disabled", use: false, path: filepath.Join(dir, "missing.db"), warning: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.UseRulex = tc.use
			cfg.RulexDictionary = tc.path
			var b backend
			warning := nfNativeCaptureStderr(t, func() {
				b = newBackend(cfg)
			})
			nb, ok := b.(*nativeBackend)
			if !ok {
				t.Fatalf("newBackend returned %T, want *nativeBackend", b)
			}
			if nb.rulex != nil {
				t.Fatal("Rulex dictionary was opened despite unavailable configuration")
			}
			if tc.warning {
				lines := strings.Split(strings.TrimSpace(warning), "\n")
				if len(lines) != 1 || !strings.Contains(lines[0], "Rulex disabled") {
					t.Fatalf("warning = %q, want one line containing Rulex disabled", warning)
				}
			} else if warning != "" {
				t.Fatalf("unexpected warning: %q", warning)
			}

			eng := nfEngineWithBackend(cfg, b)
			t.Cleanup(func() {
				if err := eng.Shutdown(context.Background()); err != nil {
					t.Errorf("engine Shutdown: %v", err)
				}
			})
			info, err := eng.Info(context.Background())
			if err != nil {
				t.Fatalf("Info: %v", err)
			}
			if info.GetLibraryVersion() != nativeLibraryVersion {
				t.Fatalf("LibraryVersion = %q, want %q", info.GetLibraryVersion(), nativeLibraryVersion)
			}
			validation, err := eng.Validate(context.Background(), &enginev1.ValidateRequest{Voice: voices[0].name, Language: languageCode})
			if err != nil || !validation.GetValid() {
				t.Fatalf("Validate = %v, %v; want valid", validation, err)
			}
			pcm := nfNativeSynthPCM(t, eng, &enginev1.SynthRequest{Text: "Молоко и корова."}, 10000)
			if len(pcm) == 0 {
				t.Fatal("synthesis without Rulex produced no PCM")
			}
			if err := eng.Shutdown(context.Background()); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			if err := eng.Shutdown(context.Background()); err != nil {
				t.Fatalf("second Shutdown: %v", err)
			}
		})
	}
}

func TestNativeBackendMetadataAndVoices(t *testing.T) {
	eng := nfNativeNewEngine(t, defaultConfig())
	info, err := eng.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.GetLibraryVersion() != nativeLibraryVersion {
		t.Fatalf("LibraryVersion = %q, want %q", info.GetLibraryVersion(), nativeLibraryVersion)
	}
	if strings.Contains(strings.ToLower(info.GetLibraryVersion()), "stub") {
		t.Fatalf("native LibraryVersion %q contains stub", info.GetLibraryVersion())
	}
	if !info.GetCaps().GetReentrantSynthesis() {
		t.Fatal("native backend reported ReentrantSynthesis=false, want true")
	}
	outputs := make([][]byte, len(voices))
	for i, voice := range voices {
		req := &enginev1.SynthRequest{
			Text:  "Привет, это проверка голоса.",
			Voice: voice.name,
		}
		pcm := nfNativeSynthPCM(t, eng, req, 10000)
		if !nfNativeAnyNonZero(nfDecodePCM16(t, pcm)) {
			t.Fatalf("voice %s produced silent PCM", voice.name)
		}
		outputs[i] = pcm
	}
	for i := range outputs {
		for j := i + 1; j < len(outputs); j++ {
			if bytes.Equal(outputs[i], outputs[j]) {
				t.Fatalf("voices %s and %s produced identical PCM", voices[i].name, voices[j].name)
			}
		}
	}
	numeric := &enginev1.SynthRequest{Text: "В 2026 году 3.14 и 42."}
	pcm := nfNativeSynthPCM(t, eng, numeric, 10000)
	if !nfNativeAnyNonZero(nfDecodePCM16(t, pcm)) {
		t.Fatal("numeric text produced silent PCM")
	}
}

func TestNativeVolumeAppliedOnce(t *testing.T) {
	eng := nfNativeNewEngine(t, defaultConfig())
	text := "Молоко и корова."
	req := func(volume int32) *enginev1.SynthRequest {
		return &enginev1.SynthRequest{Text: text, Volume: volume}
	}
	neutral := nfNativeSynthPCM(t, eng, req(0), 10000)
	half := nfNativeSynthPCM(t, eng, req(-50), 10000)
	muted := nfNativeSynthPCM(t, eng, req(-100), 10000)

	baseSamples := nfDecodePCM16(t, neutral)
	halfSamples := nfDecodePCM16(t, half)
	mutedSamples := nfDecodePCM16(t, muted)
	if len(halfSamples) != len(baseSamples) {
		t.Fatalf("-50 volume frames = %d, want %d", len(halfSamples), len(baseSamples))
	}
	if len(mutedSamples) != len(baseSamples) {
		t.Fatalf("-100 volume frames = %d, want %d", len(mutedSamples), len(baseSamples))
	}
	for i := range baseSamples {
		if int32(halfSamples[i])*2 != int32(baseSamples[i]) {
			t.Fatalf("sample %d: -50 volume %d is not half of neutral %d", i, halfSamples[i], baseSamples[i])
		}
		if mutedSamples[i] != 0 {
			t.Fatalf("sample %d: -100 volume sample %d, want 0", i, mutedSamples[i])
		}
	}
}

func TestNativeOutputRatesAndDuration(t *testing.T) {
	text := "Молоко и корова. Привет, мир!"
	rates := []int{8000, 10000, 12345, 48000, 96000}
	var baseDuration float64
	for _, rate := range rates {
		cfg := defaultConfig()
		cfg.SampleRate = rate
		eng := nfNativeNewEngine(t, cfg)
		pcm := nfNativeSynthPCM(t, eng, &enginev1.SynthRequest{Text: text}, uint32(rate))
		if !nfNativeAnyNonZero(nfDecodePCM16(t, pcm)) {
			t.Fatalf("rate %d produced silent PCM", rate)
		}
		samples := nfDecodePCM16(t, pcm)
		duration := float64(len(samples)) / float64(rate)
		if rate == 10000 {
			baseDuration = duration
		}
		if baseDuration > 0 && math.Abs(duration-baseDuration) > 0.002 {
			t.Fatalf("rate %d duration %.6fs differs from 10 kHz duration %.6fs by more than 2 ms", rate, duration, baseDuration)
		}
	}
}

func TestNativeRequestParametersChangePCM(t *testing.T) {
	eng := nfNativeNewEngine(t, defaultConfig())
	const text = "Молоко и корова."
	base := nfNativeSynthPCM(t, eng, &enginev1.SynthRequest{Text: text}, 10000)
	cases := []struct {
		name string
		req  *enginev1.SynthRequest
	}{
		{name: "rate-fast", req: &enginev1.SynthRequest{Text: text, Rate: 50}},
		{name: "rate-slow", req: &enginev1.SynthRequest{Text: text, Rate: -50}},
		{name: "pitch-low", req: &enginev1.SynthRequest{Text: text, Pitch: -50}},
		{name: "pitch-high", req: &enginev1.SynthRequest{Text: text, Pitch: 50}},
		{name: "range-low", req: &enginev1.SynthRequest{Text: text, PitchRange: -50}},
		{name: "range-high", req: &enginev1.SynthRequest{Text: text, PitchRange: 50}},
	}
	pcms := make([][]byte, len(cases))
	for i, tc := range cases {
		pcms[i] = nfNativeSynthPCM(t, eng, tc.req, 10000)
	}
	for i, tc := range cases {
		if bytes.Equal(pcms[i], base) {
			t.Fatalf("%s produced unchanged PCM", tc.name)
		}
	}
	if bytes.Equal(pcms[0], pcms[1]) {
		t.Fatal("opposite Rate requests produced identical PCM")
	}
	if bytes.Equal(pcms[2], pcms[3]) {
		t.Fatal("opposite Pitch requests produced identical PCM")
	}
	if bytes.Equal(pcms[4], pcms[5]) {
		t.Fatal("opposite PitchRange requests produced identical PCM")
	}
}

func TestNativeSynthesizeCancellationAndErrors(t *testing.T) {
	t.Run("canceled-before", func(t *testing.T) {
		eng := nfNativeNewEngine(t, defaultConfig())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sink := &nfSink{}
		err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: "Молоко и корова."}, sink)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize error = %v, want context.Canceled", err)
		}
		if len(sink.snapshot()) != 0 {
			t.Fatalf("canceled synthesis wrote %d chunks", len(sink.snapshot()))
		}
	})

	t.Run("cancel-on-first-write-10k", func(t *testing.T) {
		eng := nfNativeNewEngine(t, defaultConfig())
		ctx, cancel := context.WithCancel(context.Background())
		writes := 0
		sink := &nfSink{onWrite: func([]byte) error {
			writes++
			cancel()
			return nil
		}}
		err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: strings.Repeat("Молоко и корова. ", 30)}, sink)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize error = %v, want context.Canceled", err)
		}
		if writes != 1 {
			t.Fatalf("writes = %d, want 1", writes)
		}
		if frames := sink.totalFrames(); frames == 0 || frames > nativeBlockSamples {
			t.Fatalf("canceled output frames = %d, want 1..%d", frames, nativeBlockSamples)
		}
	})

	t.Run("cancel-on-first-write-48k", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.SampleRate = 48000
		eng := nfNativeNewEngine(t, cfg)
		ctx, cancel := context.WithCancel(context.Background())
		writes := 0
		sink := &nfSink{onWrite: func([]byte) error {
			writes++
			cancel()
			return nil
		}}
		err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: strings.Repeat("Молоко и корова. ", 30)}, sink)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Synthesize error = %v, want context.Canceled", err)
		}
		if writes != 1 {
			t.Fatalf("writes = %d, want 1", writes)
		}
		if frames := sink.totalFrames(); frames == 0 || frames > maxResamplerOutFrames {
			t.Fatalf("canceled resampled frames = %d, want 1..%d", frames, maxResamplerOutFrames)
		}
	})

	t.Run("sink-error", func(t *testing.T) {
		eng := nfNativeNewEngine(t, defaultConfig())
		sentinel := errors.New("sink write failure")
		sink := &nfSink{onWrite: func([]byte) error { return sentinel }}
		err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Молоко и корова."}, sink)
		if !errors.Is(err, sentinel) {
			t.Fatalf("Synthesize error = %v, want sink sentinel", err)
		}
		if len(sink.snapshot()) != 0 {
			t.Fatalf("sink error still recorded %d chunks", len(sink.snapshot()))
		}
	})

	t.Run("callback-panic", func(t *testing.T) {
		eng := nfNativeNewEngine(t, defaultConfig())
		sink := &nfSink{onWrite: func([]byte) error { panic("pcm boom") }}
		err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "Молоко и корова."}, sink)
		if err == nil || !strings.Contains(err.Error(), "newfon PCM callback panic") || !strings.Contains(err.Error(), "pcm boom") {
			t.Fatalf("Synthesize panic error = %v, want recovered callback panic", err)
		}
		if len(sink.snapshot()) != 0 {
			t.Fatalf("panicking sink recorded %d chunks", len(sink.snapshot()))
		}
	})

	t.Run("nil-stream-and-callback-args", func(t *testing.T) {
		b := newBackend(defaultConfig()).(*nativeBackend)
		err := b.synthesize(context.Background(), defaultConfig(), 0, [][]byte{[]byte("Молоко")}, &enginev1.SynthRequest{}, nil)
		if err == nil || !strings.Contains(err.Error(), "nil PCM stream") {
			t.Fatalf("synthesize nil stream error = %v, want nil PCM stream error", err)
		}
		if rc := newfonWritePCM(0, nil, 0); rc != 0 {
			t.Fatalf("newfonWritePCM(0, nil, 0) = %d, want 0", rc)
		}
		if rc := newfonWritePCM(0, nil, 1); rc != 1 {
			t.Fatalf("newfonWritePCM(0, nil, 1) = %d, want 1", rc)
		}
	})
}

func TestNativeSynthesizeConcurrentDeterministic(t *testing.T) {
	eng := nfNativeNewEngine(t, defaultConfig())
	texts := []string{
		"Молоко и корова.",
		"Привет, мир!",
		"Съешь же ещё этих мягких французских булок.",
	}
	type synthCase struct {
		voice string
		text  string
	}
	cases := make([]synthCase, 0, len(voices)*len(texts))
	for _, voice := range voices {
		for _, text := range texts {
			cases = append(cases, synthCase{voice: voice.name, text: text})
		}
	}
	baseline := make([][]byte, len(cases))
	for i, tc := range cases {
		req := &enginev1.SynthRequest{Voice: tc.voice, Text: tc.text}
		baseline[i] = nfNativeSynthPCM(t, eng, req, 10000)
	}

	for round := 0; round < 2; round++ {
		pcms := make([][]byte, len(cases))
		errs := make([]error, len(cases))
		var wg sync.WaitGroup
		for i, tc := range cases {
			wg.Add(1)
			go func(i int, tc synthCase) {
				defer wg.Done()
				sink := &nfSink{}
				req := &enginev1.SynthRequest{Voice: tc.voice, Text: tc.text}
				if err := eng.Synthesize(context.Background(), req, sink); err != nil {
					errs[i] = err
					return
				}
				pcms[i] = sink.allPCM()
			}(i, tc)
		}
		wg.Wait()
		for i, tc := range cases {
			if errs[i] != nil {
				t.Fatalf("round %d %s %q: %v", round, tc.voice, tc.text, errs[i])
			}
			if !bytes.Equal(pcms[i], baseline[i]) {
				t.Fatalf("round %d %s %q PCM differs from sequential baseline", round, tc.voice, tc.text)
			}
		}
	}
}

func TestNativeBackendShutdownIdempotent(t *testing.T) {
	b := newBackend(defaultConfig())
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = b.shutdown(context.Background())
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent shutdown %d: %v", i, err)
		}
	}
	if err := b.shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown after concurrent shutdown: %v", err)
	}
}

func TestNativeClampAndAdjustWire(t *testing.T) {
	clampCases := []struct {
		in   int32
		want int
	}{
		{-150, -100}, {-100, -100}, {-1, -1}, {0, 0}, {1, 1}, {100, 100}, {150, 100},
	}
	for _, tc := range clampCases {
		if got := clampWire(tc.in); got != tc.want {
			t.Fatalf("clampWire(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
	adjustCases := []struct {
		value      int32
		base, high int
		want       int
	}{
		{0, 30, 150, 30},
		{100, 30, 150, 150},
		{-100, 30, 150, 0},
		{50, 30, 150, 90},
		{-50, 50, 100, 25},
		{50, 50, 100, 75},
		{200, 30, 150, 150},
		{-200, 30, 150, 0},
	}
	for _, tc := range adjustCases {
		if got := adjustWire(tc.value, tc.base, tc.high); got != tc.want {
			t.Fatalf("adjustWire(%d, %d, %d) = %d, want %d", tc.value, tc.base, tc.high, got, tc.want)
		}
	}
}
