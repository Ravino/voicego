package pluginmgr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"voicego/internal/configedit"
	"voicego/internal/pluginmgr/archive"
)

// DownloadOptions configures asset resolution and the download cache.
type DownloadOptions struct {
	HTTPClient *http.Client
	// Dir overrides the download cache directory (normally
	// $XDG_CACHE_HOME/voicego/downloads).
	Dir     string
	Offline bool
	Getenv  func(string) string
}

// DownloadAsset resolves a catalog asset into the download cache. It verifies
// the pinned SHA-256 and size while streaming, writes `<sha256>.part` and
// atomically renames it to `<sha256>`. A valid cached file is reused. It
// returns the cache path and whether the cache was hit.
func DownloadAsset(ctx context.Context, asset CatalogAsset, opts DownloadOptions) (string, bool, error) {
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
	dest := filepath.Join(dir, wantHash)
	if ok, verr := verifyCachedDownload(dest, wantHash, asset.Size); verr != nil {
		return "", false, verr
	} else if ok {
		return dest, true, nil
	}
	if opts.Offline {
		return "", false, operationalf("asset %s is not present in the download cache (%s) and --offline is set", wantHash, dest)
	}
	// Remove a corrupt cache entry before redownloading.
	if fi, lerr := os.Lstat(dest); lerr == nil {
		if fi.IsDir() {
			return "", false, operationalf("download cache path %s is a directory", dest)
		}
		if rerr := os.Remove(dest); rerr != nil {
			return "", false, wrapErr(configedit.ExitOperational, "download", rerr, "remove corrupt cached download %s", dest)
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return "", false, wrapErr(configedit.ExitOperational, "download", lerr, "stat download cache path %s", dest)
	}

	localPath, isLocal, lerr := CatalogAssetURL(asset)
	if lerr != nil {
		return "", false, validationf("asset %s URL: %v", wantHash, lerr)
	}
	part := dest + ".part"
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, wrapErr(configedit.ExitOperational, "download", err, "remove stale partial download")
	}
	out, oerr := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if oerr != nil {
		return "", false, wrapErr(configedit.ExitOperational, "download", oerr, "create partial download %s", part)
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(part)
	}

	var src io.ReadCloser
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
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, asset.URL, nil)
		if rerr != nil {
			cleanup()
			return "", false, validationf("asset URL %q: %v", asset.URL, rerr)
		}
		req.Header.Set("User-Agent", "voicego")
		resp, derr := client.Do(req)
		if derr != nil {
			cleanup()
			return "", false, wrapErr(configedit.ExitOperational, "download", derr, "download %s", asset.URL)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			_ = resp.Body.Close()
			cleanup()
			return "", false, operationalf("download %s: HTTP %d: %s", asset.URL, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if resp.ContentLength > asset.Size {
			_ = resp.Body.Close()
			cleanup()
			return "", false, validationf("download %s: response length %d exceeds pinned size %d", asset.URL, resp.ContentLength, asset.Size)
		}
		src = resp.Body
	}

	h := sha256.New()
	written, cerr := io.Copy(io.MultiWriter(out, h), io.LimitReader(src, asset.Size+1))
	closeErr := src.Close()
	if cerr != nil {
		cleanup()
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
