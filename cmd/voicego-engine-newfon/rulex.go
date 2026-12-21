//go:build linux && newfon && cgo

package main

/*
#define _GNU_SOURCE
#include <locale.h>
#include <stdlib.h>
#include <string.h>
#include <lexdb.h>

static inline locale_t newfon_new_rulex_locale(void) {
	return newlocale(LC_CTYPE_MASK | LC_COLLATE_MASK, "ru_RU.KOI8-R", (locale_t)0);
}

static inline RULEXDB *newfon_open_rulex(const char *path, locale_t locale) {
	if (path == NULL || locale == (locale_t)0)
		return NULL;
	locale_t previous = uselocale(locale);
	if (previous == (locale_t)0)
		return NULL;
	RULEXDB *db = rulexdb_open(path, RULEXDB_SEARCH);
	uselocale(previous);
	return db;
}

static inline int newfon_search_rulex(RULEXDB *db, const char *key, char *out,
				      size_t out_size, locale_t locale) {
	if (db == NULL || key == NULL || out == NULL ||
	    out_size < RULEXDB_BUFSIZE || locale == (locale_t)0)
		return RULEXDB_EPARM;
	locale_t previous = uselocale(locale);
	if (previous == (locale_t)0)
		return RULEXDB_EPARM;
	memset(out, 0, out_size);
	int rc = rulexdb_search(db, key, out, 0);
	uselocale(previous);
	return rc;
}

static inline void newfon_close_rulex(RULEXDB *db, locale_t locale) {
	if (db != NULL)
		rulexdb_close(db);
	if (locale != (locale_t)0)
		freelocale(locale);
}

static inline char *newfon_locpath_dup(void) {
	const char *value = getenv("LOCPATH");
	if (value == NULL)
		return NULL;
	return strdup(value);
}

static inline void newfon_locpath_set(const char *value) {
	if (value != NULL)
		setenv("LOCPATH", value, 1);
}

static inline void newfon_locpath_unset(void) {
	unsetenv("LOCPATH");
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/text/encoding/charmap"
	enginesdk "voicego/pkg/sdk/engine"
)

const rulexLocaleName = "ru_RU.KOI8-R"

// rulexState is the lifecycle state of a rulexDictionary.
//
// Transition table:
//
//	rulexClosed  -> rulexOpen     once, by openRulex after locale and DB setup
//	rulexOpen    -> rulexOpen     searches are admitted under mu while open
//	rulexOpen    -> rulexClosing  once, by Close under mu
//	rulexClosing -> rulexClosed   when cleanup ends or a Close deadline expires
//	rulexClosed  -> rulexClosed   terminal; searches are rejected
//
// Any other transition is invalid. A zero-value rulexDictionary starts closed.
// Once closing starts, cleanup continues in the background even if a Close
// caller's deadline expires; the state becomes closed immediately at that
// deadline and the remaining cleanup still releases the native resources.
type rulexState int

const (
	rulexClosed rulexState = iota
	rulexOpen
	rulexClosing
)

var (
	// errRulexClosed reports use of a dictionary that is closing or closed.
	errRulexClosed = errors.New("rulex dictionary is closed")
	// errRulexLocale reports an unavailable ru_RU.KOI8-R locale.
	errRulexLocale = errors.New("rulex locale " + rulexLocaleName + " is unavailable")
	// errRulexDictionary reports an unreadable or invalid Rulex dictionary.
	errRulexDictionary = errors.New("rulex dictionary is unavailable")
	// errRulexInvalidKey reports a word that cannot be looked up safely.
	errRulexInvalidKey = errors.New("rulex key is invalid")
	// errRulexSearch reports a failing Rulex C search.
	errRulexSearch = errors.New("rulex search failed")
	// errRulexResult reports a malformed result from the Rulex C library.
	errRulexResult = errors.New("rulex returned a malformed result")
)

// rulexError is a typed lifecycle/lookup error. Unwrap preserves errors.Is for
// the sentinel values above and for context cancellation.
type rulexError struct {
	op     string
	path   string
	detail string
	err    error
}

func (e *rulexError) Error() string {
	var b strings.Builder
	b.WriteString("rulex")
	if e.op != "" {
		b.WriteString(" ")
		b.WriteString(e.op)
	}
	if e.path != "" {
		fmt.Fprintf(&b, " %q", e.path)
	}
	if e.err != nil {
		b.WriteString(": ")
		b.WriteString(e.err.Error())
	}
	if e.detail != "" {
		b.WriteString(" (")
		b.WriteString(e.detail)
		b.WriteByte(')')
	}
	return b.String()
}

func (e *rulexError) Unwrap() error { return e.err }

// rulexLocaleMu serializes process-wide LOCPATH/newlocale resolution. The C
// environment is process-global even though each dictionary has its own pinned
// executor thread.
var rulexLocaleMu sync.Mutex

type rulexDictionary struct {
	mu           sync.Mutex
	closeOnce    sync.Once
	closeLogOnce sync.Once
	state        rulexState
	closeDone    chan struct{}
	closeErr     error

	// active counts admitted lookups until their SubmitValue call returns.
	// Close waits for it to reach zero before queuing the C close, so every
	// previously enqueued search stays ahead of close in executor FIFO order.
	active int
	idle   chan struct{}

	// The fields below are updated under mu and are only touched from the
	// pinned executor thread. They keep their original names for tests and
	// diagnostics.
	exec   *enginesdk.CGoExecutor
	db     *C.RULEXDB
	locale C.locale_t
	path   string

	// Test-only hooks substitute controllable operations on the pinned
	// executor thread. They are captured under mu alongside exec/db/locale.
	lookupHook func(context.Context, string) (string, bool, error)
	closeHook  func() error
}

// openRulex validates the dictionary file, resolves the ru_RU.KOI8-R locale,
// and opens the LMDB database in RULEXDB_SEARCH mode on a dedicated pinned OS
// thread. On any failure all partially acquired resources are released and the
// executor is stopped.
func openRulex(path string) (*rulexDictionary, error) {
	if path == "" {
		return nil, &rulexError{
			op: "open", err: errRulexDictionary, detail: "empty dictionary path",
		}
	}
	if err := checkRulexDictionaryFile(path); err != nil {
		return nil, err
	}
	dict := &rulexDictionary{exec: enginesdk.NewCGoExecutor(), path: path}
	if err := dict.exec.Start(); err != nil {
		return nil, &rulexError{
			op: "open", path: path, err: errRulexDictionary,
			detail: fmt.Sprintf("cannot start executor: %v", err),
		}
	}
	localeDirs := rulexLocaleCandidates(path)
	err := dict.exec.Submit(context.Background(), func() error {
		locale, err := resolveRulexLocale(localeDirs)
		if err != nil {
			return &rulexError{
				op: "open", path: path, err: localeErr(err),
				detail: fmt.Sprintf("cannot create %s locale; install the locale or bundle it under locale/%s next to the dictionary", rulexLocaleName, rulexLocaleName),
			}
		}
		filename := C.CString(path)
		defer C.free(unsafe.Pointer(filename))
		db := C.newfon_open_rulex(filename, locale)
		if db == nil {
			C.newfon_close_rulex(nil, locale)
			return &rulexError{
				op: "open", path: path, err: errRulexDictionary,
				detail: "cannot open LMDB dictionary for reading (file is missing, unreadable, truncated or corrupt)",
			}
		}
		dict.mu.Lock()
		dict.db = db
		dict.locale = locale
		dict.state = rulexOpen
		dict.mu.Unlock()
		return nil
	})
	if err != nil {
		// A successful Submit always leaves state open above. If Setup failed
		// before storing db/locale there is nothing on the executor to close.
		stopErr := dict.exec.Stop()
		if stopErr != nil {
			err = errors.Join(err, fmt.Errorf("rulex: stop executor after failed open: %w", stopErr))
		}
		dict.mu.Lock()
		dict.db = nil
		dict.locale = nil
		dict.state = rulexClosed
		dict.mu.Unlock()
		return nil, err
	}
	return dict, nil
}

func localeErr(err error) error {
	if errors.Is(err, errRulexLocale) {
		return err
	}
	return fmt.Errorf("%w: %v", errRulexLocale, err)
}

func checkRulexDictionaryFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return &rulexError{
			op: "open", path: path, err: errRulexDictionary,
			detail: fmt.Sprintf("cannot stat dictionary: %v", err),
		}
	}
	if info.IsDir() {
		return &rulexError{
			op: "open", path: path, err: errRulexDictionary,
			detail: "dictionary path is a directory, not an LMDB file",
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return &rulexError{
			op: "open", path: path, err: errRulexDictionary,
			detail: fmt.Sprintf("cannot read dictionary: %v", err),
		}
	}
	_ = file.Close()
	return nil
}

// rulexLocaleCandidates returns directories that may contain a bundled
// ru_RU.KOI8-R locale: the dictionary sibling locale directory, the plugin
// executable's locale directory, and the installed data sibling layout.
func rulexLocaleCandidates(dictPath string) []string {
	seen := make(map[string]bool)
	var dirs []string
	add := func(dir string) {
		if dir == "" {
			return
		}
		clean := filepath.Clean(dir)
		if !seen[clean] {
			seen[clean] = true
			dirs = append(dirs, clean)
		}
	}
	if dictPath != "" {
		add(filepath.Join(filepath.Dir(dictPath), "locale"))
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		add(filepath.Join(exeDir, "locale"))
		add(filepath.Join(exeDir, "..", "newfon", "locale"))
	}
	return dirs
}

// resolveRulexLocale runs on the pinned executor thread. It first asks glibc
// for the system locale, then tries each bundled locale parent by temporarily
// prepending it to LOCPATH. LOCPATH is restored after every attempt so global
// environment state is not retained after resolution.
func resolveRulexLocale(candidates []string) (C.locale_t, error) {
	rulexLocaleMu.Lock()
	defer rulexLocaleMu.Unlock()

	if locale := C.newfon_new_rulex_locale(); locale != nil {
		return locale, nil
	}
	oldValue := C.newfon_locpath_dup()
	if oldValue != nil {
		defer C.free(unsafe.Pointer(oldValue))
	}
	restore := func() {
		if oldValue == nil {
			C.newfon_locpath_unset()
			return
		}
		C.newfon_locpath_set(oldValue)
	}
	for _, parent := range candidates {
		if _, err := os.Stat(filepath.Join(parent, rulexLocaleName)); err != nil {
			continue
		}
		value := parent
		if oldValue != nil && C.GoString(oldValue) != "" {
			value = parent + string(os.PathListSeparator) + C.GoString(oldValue)
		}
		cvalue := C.CString(value)
		C.newfon_locpath_set(cvalue)
		C.free(unsafe.Pointer(cvalue))
		locale := C.newfon_new_rulex_locale()
		restore()
		if locale != nil {
			return locale, nil
		}
	}
	return nil, errRulexLocale
}

// parseRulexResult scans a bounded result buffer for the first NUL byte and
// decodes the KOI8-R prefix. It never reads past the supplied slice and rejects
// a buffer without a terminator instead of over-reading it.
func parseRulexResult(buffer []byte) (string, error) {
	n := 0
	for n < len(buffer) && buffer[n] != 0 {
		n++
	}
	if n == len(buffer) {
		return "", &rulexError{
			op: "search", err: errRulexResult,
			detail: fmt.Sprintf("result is not NUL-terminated within %d bytes", len(buffer)),
		}
	}
	pronunciation, err := charmap.KOI8R.NewDecoder().String(string(buffer[:n]))
	if err != nil {
		return "", &rulexError{
			op: "search", err: errRulexResult,
			detail: fmt.Sprintf("cannot decode KOI8-R result: %v", err),
		}
	}
	return pronunciation, nil
}

func encodeRulexKey(word string) (string, error) {
	switch {
	case word == "":
		return "", &rulexError{op: "search", err: errRulexInvalidKey, detail: "empty key"}
	case strings.IndexByte(word, 0) >= 0:
		return "", &rulexError{op: "search", err: errRulexInvalidKey, detail: "key contains NUL"}
	}
	// Match upstream Newfon: word.lower().encode("koi8-r", errors="ignore").
	// Runes outside KOI8-R are dropped rather than rejecting the lookup.
	word = strings.ToLower(word)
	encoded := make([]byte, 0, len(word))
	for _, r := range word {
		b, ok := charmap.KOI8R.EncodeRune(r)
		if !ok {
			continue
		}
		encoded = append(encoded, b)
	}
	switch {
	case len(encoded) == 0:
		return "", &rulexError{op: "search", err: errRulexInvalidKey, detail: "key encodes to empty string"}
	case strings.IndexByte(string(encoded), 0) >= 0:
		return "", &rulexError{op: "search", err: errRulexInvalidKey, detail: "encoded key contains NUL"}
	case len(encoded) > int(C.RULEXDB_MAX_KEY_SIZE):
		return "", &rulexError{
			op: "search", err: errRulexInvalidKey,
			detail: fmt.Sprintf("key is %d KOI8-R bytes, maximum is %d", len(encoded), int(C.RULEXDB_MAX_KEY_SIZE)),
		}
	}
	return string(encoded), nil
}

// lookup searches the dictionary and reports whether a pronunciation was
// found. Admission is counted under mu; Close waits for admitted lookups to
// finish their executor call before queuing the C close, and the executor's
// FIFO ordering keeps the database and locale alive for any C search that was
// already queued ahead of close. A canceled lookup can return context.Canceled
// before its already-submitted C search runs, but the active count and FIFO
// ordering still prevent close from running first.
func (d *rulexDictionary) lookup(ctx context.Context, word string) (string, bool, error) {
	if d == nil {
		return "", false, errRulexClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	key, err := encodeRulexKey(word)
	if err != nil {
		return "", false, err
	}
	d.mu.Lock()
	if d.state != rulexOpen || d.exec == nil ||
		(d.lookupHook == nil && (d.db == nil || d.locale == nil)) {
		d.mu.Unlock()
		return "", false, errRulexClosed
	}
	if err := ctx.Err(); err != nil {
		d.mu.Unlock()
		return "", false, err
	}
	exec, db, locale, hook := d.exec, d.db, d.locale, d.lookupHook
	d.active++
	d.mu.Unlock()
	defer d.releaseLookup()
	value, err := exec.SubmitValue(ctx, func() (any, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if hook != nil {
			pronunciation, found, err := hook(ctx, key)
			if err != nil {
				return nil, err
			}
			if !found {
				return nil, nil
			}
			return pronunciation, nil
		}
		input := C.CString(key)
		defer C.free(unsafe.Pointer(input))
		var result [C.RULEXDB_BUFSIZE]C.char
		rc := C.newfon_search_rulex(db, input, &result[0], C.size_t(len(result)), locale)
		switch rc {
		case C.RULEXDB_SUCCESS:
			raw := unsafe.Slice((*byte)(unsafe.Pointer(&result[0])), len(result))
			pronunciation, err := parseRulexResult(raw)
			if err != nil {
				return nil, err
			}
			return pronunciation, nil
		case C.RULEXDB_SPECIAL:
			// No exception, rule or prefix matched; the key is unchanged.
			return nil, nil
		case C.RULEXDB_EINVKEY:
			return nil, &rulexError{
				op: "search", err: errRulexInvalidKey,
				detail: "rulexdb_search rejected the key",
			}
		default:
			return nil, &rulexError{
				op: "search", err: errRulexSearch,
				detail: fmt.Sprintf("rulexdb_search returned %d", int(rc)),
			}
		}
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", false, ctxErr
		}
		return "", false, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", false, ctxErr
	}
	if value == nil {
		return "", false, nil
	}
	pronunciation, ok := value.(string)
	if !ok {
		return "", false, &rulexError{
			op: "search", err: errRulexResult,
			detail: "unexpected internal result type",
		}
	}
	return pronunciation, true, nil
}

// search preserves the historical helper contract: when no pronunciation is
// available the original word is returned. Malformed keys, C failures and
// cancellation return an error.
func (d *rulexDictionary) search(ctx context.Context, word string) (string, error) {
	pronunciation, found, err := d.lookup(ctx, word)
	if err != nil {
		return "", err
	}
	if !found {
		return word, nil
	}
	return pronunciation, nil
}

// releaseLookup drops one admitted lookup and wakes Close once the last
// in-flight lookup has returned from its SubmitValue call.
func (d *rulexDictionary) releaseLookup() {
	d.mu.Lock()
	d.active--
	if d.active == 0 && d.idle != nil {
		close(d.idle)
		d.idle = nil
	}
	d.mu.Unlock()
}

// Close releases the LMDB reader and locale on the pinned executor thread,
// then stops the executor. Cleanup runs once in the background so a wedged C
// lookup cannot make any Close/Shutdown caller wait past its context. Each
// call waits for cleanup bound by its context (or a default timeout if the
// context has no deadline); when that wait expires the dictionary immediately
// becomes closed and cleanup continues until the in-flight C calls return.
// Repeated and concurrent calls are safe, and a later call can observe the
// final cleanup result.
func (d *rulexDictionary) Close(contexts ...context.Context) error {
	if d == nil {
		return nil
	}
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	d.closeOnce.Do(d.startClose)
	done := d.closeDone
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return d.closeErr
	default:
	}

	waitCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, enginesdk.DefaultExecutorStopTimeout)
		defer cancel()
	}
	select {
	case <-done:
		return d.closeErr
	case <-waitCtx.Done():
		select {
		case <-done:
			return d.closeErr
		default:
		}
		closeErr := &rulexError{
			op: "close", path: d.path,
			err:    errors.Join(errRulexClosed, enginesdk.ErrExecutorStopTimeout, waitCtx.Err()),
			detail: "close deadline expired; state is closed and cleanup continues in the background until in-flight C calls return",
		}
		d.mu.Lock()
		d.state = rulexClosed
		d.mu.Unlock()
		d.closeLogOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "voicego-engine-newfon: Rulex %s\n", closeErr.Error())
		})
		return closeErr
	}
}

func (d *rulexDictionary) close() error {
	return d.Close()
}

// startClose performs the one-time state transition and launches cleanup. It
// detaches executor resources under mu so lookups are rejected immediately,
// then waits for admitted lookups before ordering C close behind them.
func (d *rulexDictionary) startClose() {
	d.mu.Lock()
	if d.state == rulexClosed && d.exec == nil && d.db == nil && d.locale == nil && d.closeHook == nil {
		done := make(chan struct{})
		close(done)
		d.closeDone = done
		d.mu.Unlock()
		return
	}
	d.state = rulexClosing
	exec, db, locale, closeHook := d.exec, d.db, d.locale, d.closeHook
	d.exec, d.db, d.locale, d.closeHook = nil, nil, nil, nil
	var idle <-chan struct{}
	if d.active > 0 {
		d.idle = make(chan struct{})
		idle = d.idle
	}
	done := make(chan struct{})
	d.closeDone = done
	path := d.path
	d.mu.Unlock()
	go d.finishClose(done, idle, exec, db, locale, closeHook, path)
}

// finishClose runs the native close on the pinned executor thread after all
// admitted lookups have returned from SubmitValue, then stops the executor.
// It is intentionally not bounded by any single Close caller's context: if a
// lookup is wedged the caller returns at its deadline while this goroutine
// keeps the C close queued behind the in-flight C call so resources are still
// released when that call eventually returns.
func (d *rulexDictionary) finishClose(done chan struct{}, idle <-chan struct{}, exec *enginesdk.CGoExecutor, db *C.RULEXDB, locale C.locale_t, closeHook func() error, path string) {
	var result error
	if idle != nil {
		<-idle
	}
	if exec != nil {
		if closeHook != nil || db != nil || locale != nil {
			if err := exec.Submit(context.Background(), func() error {
				if closeHook != nil {
					return closeHook()
				}
				C.newfon_close_rulex(db, locale)
				return nil
			}); err != nil {
				result = errors.Join(result, &rulexError{
					op: "close", path: path, err: errors.Join(errRulexClosed, err),
					detail: fmt.Sprintf("cannot run C close on executor: %v", err),
				})
			}
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), enginesdk.DefaultExecutorStopTimeout)
		err := exec.StopContext(stopCtx)
		cancel()
		if err != nil {
			result = errors.Join(result, &rulexError{
				op: "close", path: path, err: errors.Join(errRulexClosed, err),
				detail: "executor stop timed out after close task completed",
			})
		}
	}
	d.mu.Lock()
	d.state = rulexClosed
	d.mu.Unlock()
	d.closeErr = result
	if result != nil {
		d.closeLogOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "voicego-engine-newfon: Rulex cleanup failed: %s\n", result.Error())
		})
	}
	close(done)
}
