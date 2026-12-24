package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"voicego/internal/configedit"
	"voicego/internal/pluginmgr/archive"
)

// errDownloadStalled marks a transfer aborted because the response body made
// no progress within the idle-progress limit.
var errDownloadStalled = errors.New("download stalled")

const (
	// defaultDownloadIdleTimeout bounds how long a remote asset body may stop
	// making progress before the transfer is aborted.
	defaultDownloadIdleTimeout = 60 * time.Second
	// defaultDownloadMinTimeout is the total transfer budget floor for any
	// asset, allowing for connection setup and small files.
	defaultDownloadMinTimeout = 5 * time.Minute
	// defaultDownloadBytesPerSecond is the guaranteed minimum sustained rate
	// used to scale the total transfer budget with the pinned asset size.
	defaultDownloadBytesPerSecond = 64 << 10
)

// defaultDownloadTimeout returns the total transfer budget for an asset of
// expectedSize bytes. It grows with size so large models are not cut off by a
// fixed wall-clock limit while trickling transfers still terminate.
func defaultDownloadTimeout(expectedSize int64) time.Duration {
	if expectedSize < 0 {
		expectedSize = 0
	}
	transfer := time.Duration(expectedSize/defaultDownloadBytesPerSecond) * time.Second
	return defaultDownloadMinTimeout + transfer
}

// DownloadPhase identifies a lifecycle event delivered to a
// DownloadProgressFunc.
type DownloadPhase int

const (
	// DownloadPhaseStart is emitted once before the transfer begins.
	DownloadPhaseStart DownloadPhase = iota
	// DownloadPhaseProgress is emitted as bytes are read from the source.
	DownloadPhaseProgress
	// DownloadPhaseComplete is emitted after the verified bytes are published.
	DownloadPhaseComplete
	// DownloadPhaseFailed is emitted when a started transfer fails.
	DownloadPhaseFailed
)

// DownloadProgress reports progress for a single download. Total is the
// expected size in bytes, or 0 when unknown. Every started download emits
// DownloadPhaseStart followed by zero or more DownloadPhaseProgress events
// and exactly one terminal DownloadPhaseComplete or DownloadPhaseFailed event.
type DownloadProgress struct {
	Label string
	Phase DownloadPhase
	Bytes int64
	Total int64
}

// DownloadProgressFunc receives synchronous progress events from the
// downloading goroutine. It should render or record progress quickly and must
// not block or panic; transfer errors are returned by DownloadAsset.
type DownloadProgressFunc func(DownloadProgress)

// DownloadOptions configures asset resolution and the download cache.
type DownloadOptions struct {
	HTTPClient *http.Client
	// Dir overrides the download cache directory (normally
	// $XDG_CACHE_HOME/voicego/downloads).
	Dir     string
	Offline bool
	Getenv  func(string) string
	// Timeout overrides the total transfer budget. Zero selects the
	// size-scaled default.
	Timeout time.Duration
	// IdleTimeout bounds how long the response body may go without delivering
	// data. Zero selects defaultDownloadIdleTimeout.
	IdleTimeout time.Duration
	// Label names the download in progress events. Empty derives a label from
	// the asset URL basename or short hash.
	Label string
	// Progress, when non-nil, receives transfer progress events.
	Progress DownloadProgressFunc
}

// downloadLabelFromURL derives a compact progress label from a URL or path.
// hasURLScheme reports whether raw starts with a URI scheme followed by a
// colon, used to keep unparseable URLs out of the local-path fallback.
func hasURLScheme(raw string) bool {
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := raw[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

func downloadLabelFromURL(raw, fallback string) string {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		u, err := url.Parse(raw)
		switch {
		case err == nil && u.Scheme != "":
			// Derive URL labels only from the path so query strings and
			// userinfo are never exposed in progress output.
			if u.Path != "" {
				if base := path.Base(u.Path); base != "" && base != "." && base != "/" {
					return base
				}
			}
		case hasURLScheme(raw):
			// Unparseable URL: fall through to fallback rather than
			// treating the raw string as a local path.
		default:
			if base := filepath.Base(raw); base != "" && base != "." && base != string(filepath.Separator) {
				return base
			}
		}
	}
	if fallback = strings.TrimSpace(fallback); fallback != "" {
		return fallback
	}
	return "download"
}

func downloadLabel(asset CatalogAsset, opts DownloadOptions) string {
	if label := strings.TrimSpace(opts.Label); label != "" {
		return label
	}
	return downloadLabelFromURL(asset.URL, DescribeAssetShort(asset.SHA256))
}

// pluginDownloadLabel builds a compact label for a plugin bundle download.
func pluginDownloadLabel(engine, key, version string) string {
	name := strings.TrimSpace(engine)
	if name == "" {
		name = strings.TrimSpace(key)
	}
	if name == "" {
		name = "plugin"
	}
	if v := strings.TrimSpace(version); v != "" {
		name += " " + v
	}
	return name
}

// downloadProgressReader reports bytes read from the source, so progress
// advances even if a later write to the cache file fails.
type downloadProgressReader struct {
	r     io.Reader
	fn    DownloadProgressFunc
	label string
	total int64
	bytes int64
}

func (r *downloadProgressReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.bytes += int64(n)
		if r.fn != nil {
			r.fn(DownloadProgress{Label: r.label, Phase: DownloadPhaseProgress, Bytes: r.bytes, Total: r.total})
		}
	}
	return n, err
}

// idleTimeoutReader aborts a response body that makes no progress for the
// configured interval. Every successful read resets the timer.
type idleTimeoutReader struct {
	r       io.ReadCloser
	timeout time.Duration

	mu      sync.Mutex
	timer   *time.Timer
	stalled bool
	closed  bool
}

func newIdleTimeoutReader(r io.ReadCloser, timeout time.Duration) *idleTimeoutReader {
	it := &idleTimeoutReader{r: r, timeout: timeout}
	if timeout > 0 {
		it.timer = time.AfterFunc(timeout, it.onIdle)
	}
	return it
}

func (it *idleTimeoutReader) onIdle() {
	it.mu.Lock()
	if it.closed {
		it.mu.Unlock()
		return
	}
	it.stalled = true
	it.mu.Unlock()
	_ = it.r.Close()
}

func (it *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := it.r.Read(p)
	if n > 0 {
		it.mu.Lock()
		if !it.closed && it.timer != nil {
			it.timer.Reset(it.timeout)
		}
		it.mu.Unlock()
	}
	return n, err
}

func (it *idleTimeoutReader) Stalled() bool {
	it.mu.Lock()
	defer it.mu.Unlock()
	return it.stalled
}

func (it *idleTimeoutReader) Close() error {
	it.mu.Lock()
	it.closed = true
	if it.timer != nil {
		it.timer.Stop()
	}
	it.mu.Unlock()
	return it.r.Close()
}

func effectiveIdleTimeout(v time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return defaultDownloadIdleTimeout
}

// downloadRequestError converts a transfer failure into a clear, cancellable
// error distinguishing caller cancellation/deadline from the download budget.
func downloadRequestError(parentCtx, reqCtx context.Context, rawURL string, budget time.Duration, err error) error {
	if parentCtx != nil && parentCtx.Err() != nil {
		return wrapErr(configedit.ExitOperational, "download", parentCtx.Err(), "download %s: %v", rawURL, parentCtx.Err())
	}
	if reqCtx != nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
		return wrapErr(configedit.ExitOperational, "download", context.DeadlineExceeded, "download %s: timed out after %s", rawURL, budget)
	}
	return wrapErr(configedit.ExitOperational, "download", err, "download %s", rawURL)
}

// DownloadAsset resolves a catalog asset into the download cache. It verifies
// the pinned SHA-256 and size while streaming into a unique per-download temp
// file, fsyncs, and atomically renames the verified bytes to `<sha256>`. A
// valid cached file is reused. It returns the cache path and whether the cache
// was hit.
func DownloadAsset(ctx context.Context, asset CatalogAsset, opts DownloadOptions) (dest string, hit bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	wantHash := strings.ToLower(strings.TrimSpace(asset.SHA256))
	rawHash, err := hex.DecodeString(wantHash)
	if err != nil || len(rawHash) != sha256.Size {
		return "", false, validationf("asset has invalid sha256 %q", asset.SHA256)
	}
	if asset.Size <= 0 || asset.Size > archive.MaxCompressedSize {
		return "", false, validationf("asset has invalid size %d", asset.Size)
	}
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		paths, perr := configedit.ResolvePathsFromEnv(opts.Getenv)
		if perr != nil {
			return "", false, wrapErr(configedit.ExitOperational, "download", perr, "resolve download cache directory")
		}
		dir = paths.DownloadsDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "create download cache directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "chmod download cache directory")
	}
	dest = filepath.Join(dir, wantHash)
	if ok, verr := verifyCachedDownload(dest, wantHash, asset.Size); verr != nil {
		return "", false, verr
	} else if ok {
		return dest, true, nil
	}
	if opts.Offline {
		return "", false, operationalf("asset %s is not present in the download cache (%s) and --offline is set", wantHash, dest)
	}
	// A corrupt regular cache entry is left in place and atomically replaced
	// by the verified temp file below; never remove a shared path another
	// downloader may be reading or racing to rename.
	if fi, lerr := os.Lstat(dest); lerr == nil {
		if fi.IsDir() {
			return "", false, operationalf("download cache path %s is a directory", dest)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", false, wrapErr(configedit.ExitOperational, "download", lerr, "stat download cache path %s", dest)
	}

	localPath, isLocal, lerr := CatalogAssetURL(asset)
	if lerr != nil {
		return "", false, validationf("asset %s URL: %v", wantHash, lerr)
	}
	// Unique per-download temp file: concurrent installers of the same hash
	// must never share, truncate, remove or rename each other's unverified
	// bytes. Only the verified output is published via atomic rename.
	out, oerr := os.CreateTemp(dir, "."+wantHash+".*.part")
	if oerr != nil {
		return "", false, wrapErr(configedit.ExitOperational, "download", oerr, "create partial download in %s", dir)
	}
	part := out.Name()
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(part)
	}

	label := downloadLabel(asset, opts)
	progress := &downloadProgressReader{fn: opts.Progress, label: label, total: asset.Size}
	if opts.Progress != nil {
		opts.Progress(DownloadProgress{Label: label, Phase: DownloadPhaseStart, Total: asset.Size})
		defer func() {
			phase := DownloadPhaseComplete
			if err != nil {
				phase = DownloadPhaseFailed
			}
			opts.Progress(DownloadProgress{Label: label, Phase: phase, Bytes: progress.bytes, Total: asset.Size})
		}()
	}
	var src io.ReadCloser
	var bodyReader *idleTimeoutReader
	var parentCtxForRead, reqCtxForRead context.Context
	var readBudget time.Duration
	if isLocal {
		fi, serr := os.Lstat(localPath)
		if serr != nil {
			cleanup()
			return "", false, wrapErr(configedit.ExitOperational, "download", serr, "stat asset %s", localPath)
		}
		if !fi.Mode().IsRegular() {
			cleanup()
			return "", false, validationf("asset %s is not a regular file", localPath)
		}
		f, ferr := os.OpenFile(localPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if ferr != nil {
			cleanup()
			return "", false, wrapErr(configedit.ExitOperational, "download", ferr, "open asset %s", localPath)
		}
		src = f
	} else {
		if err := validateFetchURL(asset.URL, true); err != nil {
			cleanup()
			return "", false, validationf("asset URL: %v", err)
		}
		client := opts.HTTPClient
		if client == nil {
			client = DefaultHTTPClient()
		}
		parentCtx := ctx
		budget := opts.Timeout
		if budget <= 0 {
			budget = defaultDownloadTimeout(asset.Size)
		}
		reqCtx, cancel := context.WithTimeout(parentCtx, budget)
		defer cancel()
		req, rerr := http.NewRequestWithContext(reqCtx, http.MethodGet, asset.URL, nil)
		if rerr != nil {
			cleanup()
			return "", false, validationf("asset URL %q: %v", asset.URL, rerr)
		}
		req.Header.Set("User-Agent", "voicego")
		resp, derr := client.Do(req)
		if derr != nil {
			cleanup()
			return "", false, downloadRequestError(parentCtx, reqCtx, asset.URL, budget, derr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			cleanup()
			return "", false, operationalf("download %s: HTTP %d", asset.URL, resp.StatusCode)
		}
		if resp.ContentLength > asset.Size {
			_ = resp.Body.Close()
			cleanup()
			return "", false, validationf("download %s: response length %d exceeds pinned size %d", asset.URL, resp.ContentLength, asset.Size)
		}
		idle := newIdleTimeoutReader(resp.Body, effectiveIdleTimeout(opts.IdleTimeout))
		src = idle
		bodyReader = idle
		reqCtxForRead = reqCtx
		parentCtxForRead = parentCtx
		readBudget = budget
	}

	progress.r = src
	var srcReader io.Reader = src
	if opts.Progress != nil {
		srcReader = progress
	}
	h := sha256.New()
	written, cerr := io.Copy(io.MultiWriter(out, h), io.LimitReader(srcReader, asset.Size+1))
	closeErr := src.Close()
	if cerr != nil {
		cleanup()
		if bodyReader != nil && bodyReader.Stalled() {
			return "", false, wrapErr(configedit.ExitOperational, "download", errDownloadStalled,
				"download %s: timed out: no data received for %s", asset.URL, effectiveIdleTimeout(opts.IdleTimeout))
		}
		if bodyReader != nil && (parentCtxForRead.Err() != nil || errors.Is(reqCtxForRead.Err(), context.DeadlineExceeded)) {
			return "", false, downloadRequestError(parentCtxForRead, reqCtxForRead, asset.URL, readBudget, cerr)
		}
		return "", false, wrapErr(configedit.ExitOperational, "download", cerr, "read asset %s", asset.URL)
	}
	if closeErr != nil {
		cleanup()
		return "", false, wrapErr(configedit.ExitOperational, "download", closeErr, "close asset %s", asset.URL)
	}
	if written != asset.Size {
		cleanup()
		return "", false, validationf("asset size mismatch: got %d bytes, expected %d", written, asset.Size)
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	if gotHash != wantHash {
		cleanup()
		return "", false, validationf("asset SHA-256 mismatch: got %s, expected %s", gotHash, wantHash)
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "fsync downloaded asset")
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(part)
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "close downloaded asset")
	}
	if err := os.Rename(part, dest); err != nil {
		_ = os.Remove(part)
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "activate downloaded asset")
	}
	if err := syncDir(dir); err != nil {
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "fsync download cache directory")
	}
	return dest, false, nil
}

func verifyCachedDownload(path, wantHash string, wantSize int64) (bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, wrapErr(configedit.ExitOperational, "download", err, "stat cached download %s", path)
	}
	if !fi.Mode().IsRegular() {
		return false, nil
	}
	if fi.Size() != wantSize {
		return false, nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, wrapErr(configedit.ExitOperational, "download", err, "open cached download %s", path)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, wantSize+1)); err != nil {
		return false, wrapErr(configedit.ExitOperational, "download", err, "hash cached download %s", path)
	}
	return hex.EncodeToString(h.Sum(nil)) == wantHash, nil
}

// VerifyLocalBundleHash checks that a local bundle matches an expected pinned
// hash and size (used when installing a previously downloaded cache file).
func VerifyLocalBundleHash(path, wantHash string, wantSize int64) error {
	ok, err := verifyCachedDownload(path, strings.ToLower(wantHash), wantSize)
	if err != nil {
		return err
	}
	if !ok {
		return validationf("local bundle %s does not match the expected SHA-256/size", path)
	}
	return nil
}

// DescribeAssetShort returns the first 12 hex characters for messages.
func DescribeAssetShort(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// FormatError is a small formatting helper for concise CLI diagnostics.
func FormatError(err error) string {
	if err == nil {
		return ""
	}
	var ce *configedit.Error
	if errors.As(err, &ce) {
		return ce.Error()
	}
	return fmt.Sprintf("%v", err)
}
