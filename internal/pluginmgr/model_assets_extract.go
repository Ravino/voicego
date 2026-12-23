package pluginmgr

import (
	"archive/tar"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"voicego/internal/configedit"
	"voicego/internal/pluginmgr/archive"
)

// modelArchiveLimits bounds one model archive. Tests may lower the limits;
// production extraction always uses defaultModelArchiveLimits().
type modelArchiveLimits struct {
	maxFile         int64
	maxTotal        int64
	maxCompressed   int64
	maxFiles        int
	maxDirs         int
	maxEntries      int
	maxDecompressed int64
}

func defaultModelArchiveLimits() modelArchiveLimits {
	return modelArchiveLimits{
		maxFile:       MaxModelFileSize,
		maxTotal:      MaxModelExtractedSize,
		maxCompressed: MaxModelArchiveSize,
		maxFiles:      archive.MaxFiles,
		maxDirs:       archive.MaxFiles,
		maxEntries:    archive.MaxFiles * 2,
		// Extracted files plus tar headers/PAX metadata and trailing padding.
		maxDecompressed: MaxModelExtractedSize + 64<<20,
	}
}

// normalize guards callers that build a partial limits struct: a zero cap
// must never disable a bomb guard.
func (l modelArchiveLimits) normalize() modelArchiveLimits {
	d := defaultModelArchiveLimits()
	if l.maxFile <= 0 {
		l.maxFile = d.maxFile
	}
	if l.maxTotal <= 0 {
		l.maxTotal = d.maxTotal
	}
	if l.maxCompressed <= 0 {
		l.maxCompressed = d.maxCompressed
	}
	if l.maxFiles <= 0 {
		l.maxFiles = d.maxFiles
	}
	if l.maxDirs <= 0 {
		l.maxDirs = d.maxDirs
	}
	if l.maxEntries <= 0 {
		l.maxEntries = d.maxEntries
	}
	if l.maxDecompressed <= 0 {
		l.maxDecompressed = d.maxDecompressed
	}
	return l
}

// ModelExtraction describes a verified, staged model bundle.
type ModelExtraction struct {
	// Dir is the private staging directory containing the bundle at its root.
	Dir     string `json:"dir"`
	Files   int    `json:"files"`
	Bytes   int64  `json:"bytes"`
	Wrapped bool   `json:"wrapped"`
}

type modelTarEntry struct {
	name  string
	isDir bool
}

type modelByteTracker struct {
	f   *os.File
	off int64
}

func (b *modelByteTracker) Read(p []byte) (int, error) {
	n, err := b.f.Read(p)
	b.off += int64(n)
	return n, err
}

func (b *modelByteTracker) ReadByte() (byte, error) {
	var one [1]byte
	for {
		n, err := b.f.Read(one[:])
		if n == 1 {
			b.off++
			return one[0], nil
		}
		if err != nil {
			return 0, err
		}
	}
}

type modelCountingReader struct {
	r io.Reader
	n int64
}

func (c *modelCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// modelDecompressedLimiter enforces a global cap on bytes returned by the
// decompressor (tar headers, PAX metadata, file bodies and padding alike). It
// reads at most one byte past the cap so an exact-length stream still sees EOF.
type modelDecompressedLimiter struct {
	r        io.Reader
	max      int64
	n        int64
	exceeded bool
}

func (c *modelDecompressedLimiter) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.exceeded {
		return 0, validationf("model archive decompressed size exceeds limit %d", c.max)
	}
	remaining := c.max - c.n
	if remaining < 0 {
		c.exceeded = true
		return 0, validationf("model archive decompressed size exceeds limit %d", c.max)
	}
	if int64(len(p)) > remaining+1 {
		p = p[:remaining+1]
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.max {
		c.exceeded = true
		return 0, validationf("model archive decompressed size exceeds limit %d", c.max)
	}
	return n, err
}

func (c *modelDecompressedLimiter) limitError() error {
	return validationf("model archive decompressed size exceeds limit %d", c.max)
}

func openModelArchive(archivePath string, maxCompressed int64) (*os.File, error) {
	fi, err := os.Lstat(archivePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, wrapErr(configedit.ExitOperational, "extract", err, "stat model archive %s", archivePath)
		}
		return nil, wrapErr(configedit.ExitOperational, "extract", err, "stat model archive %s", archivePath)
	}
	if !fi.Mode().IsRegular() {
		return nil, validationf("model archive %s is not a regular file", archivePath)
	}
	if fi.Size() > maxCompressed {
		return nil, validationf("model archive compressed size %d exceeds limit %d", fi.Size(), maxCompressed)
	}
	f, err := os.OpenFile(archivePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "extract", err, "open model archive %s", archivePath)
	}
	return f, nil
}

// walkModelArchive validates every member of a model archive and optionally
// invokes visit for each regular file (with a reader) or directory (nil
// reader). It rejects unsafe paths, links, special files, unsafe modes,
// duplicates, size/count bombs, corrupt streams and trailing data.
func walkModelArchive(archivePath, format string, lim modelArchiveLimits, visit func(hdr *tar.Header, name string, r io.Reader) error) ([]modelTarEntry, error) {
	if !validModelAssetFormat(format) {
		return nil, validationf("unsupported model archive format %q", format)
	}
	lim = lim.normalize()
	f, err := openModelArchive(archivePath, lim.maxCompressed)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	tracker := &modelByteTracker{f: f}
	var decomp io.Reader
	var closeDecomp func() error
	switch format {
	case ModelAssetFormatTarGz:
		gz, gerr := gzip.NewReader(tracker)
		if gerr != nil {
			if errors.Is(gerr, io.EOF) || errors.Is(gerr, io.ErrUnexpectedEOF) {
				return nil, validationf("model archive has a truncated or empty gzip stream: %v", gerr)
			}
			return nil, validationf("model archive has an invalid gzip stream: %v", gerr)
		}
		gz.Multistream(false)
		decomp = gz
		closeDecomp = gz.Close
	case ModelAssetFormatTarBz2:
		decomp = bzip2.NewReader(tracker)
		closeDecomp = func() error { return nil }
	}
	defer closeDecomp()
	limReader := &modelDecompressedLimiter{r: decomp, max: lim.maxDecompressed}
	tr := tar.NewReader(limReader)

	seenAll := map[string]bool{}
	seenFiles := map[string]bool{}
	neededDirs := map[string]bool{}
	knownDirs := map[string]bool{}
	var entries []modelTarEntry
	var files, dirs, entryCount int
	var total int64

	addDir := func(name string) error {
		if knownDirs[name] {
			return nil
		}
		if len(knownDirs) >= lim.maxDirs {
			return validationf("model archive has more than %d directories", lim.maxDirs)
		}
		knownDirs[name] = true
		return nil
	}
	checkParents := func(name string, isFile bool) error {
		for parent := path.Dir(name); parent != "." && parent != "/"; parent = path.Dir(parent) {
			if seenFiles[parent] {
				return validationf("model archive path %q is both a file and a directory", parent)
			}
		}
		if isFile && neededDirs[name] {
			return validationf("model archive path %q is both a file and a directory", name)
		}
		for parent := path.Dir(name); parent != "." && parent != "/"; parent = path.Dir(parent) {
			if err := addDir(parent); err != nil {
				return err
			}
			neededDirs[parent] = true
		}
		return nil
	}

	for {
		hdr, nerr := tr.Next()
		if nerr == io.EOF {
			break
		}
		if nerr != nil {
			if limReader.exceeded {
				return nil, limReader.limitError()
			}
			if errors.Is(nerr, io.ErrUnexpectedEOF) {
				return nil, validationf("model archive is corrupt or truncated: %v", nerr)
			}
			return nil, validationf("model archive read header: %v", nerr)
		}
		if hdr == nil {
			return nil, validationf("model archive header is nil")
		}
		entryCount++
		if entryCount > lim.maxEntries {
			return nil, validationf("model archive has more than %d entries", lim.maxEntries)
		}
		if hdr.Mode&0o7000 != 0 {
			return nil, validationf("model archive member %q has forbidden special mode bits %04o", hdr.Name, hdr.Mode&0o7777)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			name, perr := archive.ValidatePath(hdr.Name, false)
			if perr != nil {
				return nil, validationf("model archive: %v", perr)
			}
			if seenAll[name] {
				return nil, validationf("model archive has duplicate entry %q", name)
			}
			if err := checkParents(name, true); err != nil {
				return nil, err
			}
			seenAll[name] = true
			seenFiles[name] = true
			files++
			if files > lim.maxFiles {
				return nil, validationf("model archive has more than %d files", lim.maxFiles)
			}
			if hdr.Size < 0 || hdr.Size > lim.maxFile {
				return nil, validationf("model archive file %q size %d exceeds per-file limit %d", name, hdr.Size, lim.maxFile)
			}
			total += hdr.Size
			if total > lim.maxTotal {
				return nil, validationf("model archive extracted size exceeds limit %d", lim.maxTotal)
			}
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm != 0o644 && perm != 0o755 {
				return nil, validationf("model archive file %q has unsupported mode %04o (only 0644/0755 allowed)", name, perm)
			}
			entries = append(entries, modelTarEntry{name: name})
			cr := &modelCountingReader{r: tr}
			if visit != nil {
				if verr := visit(hdr, name, cr); verr != nil {
					if limReader.exceeded {
						return nil, limReader.limitError()
					}
					return nil, verr
				}
			}
			if cr.n > hdr.Size {
				return nil, validationf("model archive file %q overran its declared size %d", name, hdr.Size)
			}
			if rest := hdr.Size - cr.n; rest > 0 {
				copied, derr := io.Copy(io.Discard, io.LimitReader(tr, rest))
				if limReader.exceeded {
					return nil, limReader.limitError()
				}
				if derr != nil {
					return nil, validationf("model archive file %q is corrupt: %v", name, derr)
				}
				if copied != rest {
					return nil, validationf("model archive file %q is truncated (got %d of %d bytes)", name, cr.n+copied, hdr.Size)
				}
			}
		case tar.TypeDir:
			name, perr := archive.ValidatePath(hdr.Name, true)
			if perr != nil {
				return nil, validationf("model archive: %v", perr)
			}
			dirs++
			if dirs > lim.maxDirs {
				return nil, validationf("model archive has more than %d directories", lim.maxDirs)
			}
			if seenAll[name] {
				return nil, validationf("model archive has duplicate entry %q", name)
			}
			if err := checkParents(name, false); err != nil {
				return nil, err
			}
			if err := addDir(name); err != nil {
				return nil, err
			}
			seenAll[name] = true
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm != 0o755 && perm != 0o700 {
				return nil, validationf("model archive directory %q has unsupported mode %04o (only 0755/0700 allowed)", name, perm)
			}
			if hdr.Size != 0 {
				return nil, validationf("model archive directory %q has non-zero size", name)
			}
			entries = append(entries, modelTarEntry{name: name, isDir: true})
			if visit != nil {
				if verr := visit(hdr, name, nil); verr != nil {
					return nil, verr
				}
			}
		case tar.TypeLink, tar.TypeSymlink:
			return nil, validationf("model archive member %q is a link (not allowed)", hdr.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return nil, validationf("model archive member %q is a special file (not allowed)", hdr.Name)
		default:
			return nil, validationf("model archive member %q has unsupported type %d", hdr.Name, hdr.Typeflag)
		}
	}

	// Standard tar writers pad after the two zero end blocks (GNU tar rounds
	// the archive up to its blocking factor), so drained padding must be
	// zero-filled; any non-zero byte after the tar end marker is rejected.
	// Reading to EOF also makes gzip/bzip2 verify their trailer checksums.
	if err := drainModelTarPadding(limReader); err != nil {
		if limReader.exceeded {
			return nil, limReader.limitError()
		}
		return nil, err
	}
	// No compressed bytes may follow the single compressed stream.
	var one [1]byte
	if _, rerr := tracker.Read(one[:]); rerr != io.EOF {
		if rerr == nil {
			return nil, validationf("model archive has trailing data after the compressed stream")
		}
		return nil, validationf("model archive trailing data check failed: %v", rerr)
	}
	return entries, nil
}

// maxModelTarPadding bounds the all-zero padding accepted after the tar end
// marker. GNU tar pads to a 10 KiB record by default; 1 MiB leaves headroom
// for other blocking factors while keeping a decompression-bomb tail bounded.
const maxModelTarPadding = 1 << 20

func drainModelTarPadding(r io.Reader) error {
	var buf [32 * 1024]byte
	var total int64
	for {
		n, err := r.Read(buf[:])
		for i := 0; i < n; i++ {
			if buf[i] != 0 {
				return validationf("model archive contains trailing data after the tar end marker")
			}
		}
		total += int64(n)
		if total > maxModelTarPadding {
			return validationf("model archive has more than %d bytes of trailing padding after the tar end marker", int64(maxModelTarPadding))
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return validationf("model archive compressed stream ended unexpectedly: %v", err)
			}
			return validationf("model archive trailing data check failed: %v", err)
		}
	}
}

func modelArchiveUnwrapPrefix(entries []modelTarEntry) string {
	top := map[string]bool{}
	fileAtTop := map[string]bool{}
	nested := false
	for _, e := range entries {
		first, _, hasSlash := strings.Cut(e.name, "/")
		if first == "" {
			continue
		}
		top[first] = true
		if hasSlash {
			nested = true
		} else if !e.isDir {
			fileAtTop[first] = true
		}
	}
	if len(top) != 1 || !nested {
		return ""
	}
	for name := range top {
		if !fileAtTop[name] {
			return name
		}
	}
	return ""
}

func stripModelPrefix(name string, prefix string, isDir bool) (string, bool, error) {
	if prefix == "" {
		return name, false, nil
	}
	if name == prefix {
		if !isDir {
			return "", false, validationf("model archive layout conflicts with top-level directory %q", prefix)
		}
		return "", true, nil
	}
	rem, ok := strings.CutPrefix(name, prefix+"/")
	if !ok {
		return "", false, validationf("model archive entry %q is outside top-level directory %q", name, prefix)
	}
	if _, err := archive.ValidatePath(rem, isDir); err != nil {
		return "", false, validationf("model archive: %v", err)
	}
	return rem, false, nil
}

func validateModelLayoutEntries(entries []modelTarEntry, prefix string) error {
	onnx := 0
	tokens := false
	espeak := false
	for _, e := range entries {
		rem, skip, err := stripModelPrefix(e.name, prefix, e.isDir)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		if !e.isDir && strings.HasSuffix(rem, ".onnx") && !strings.Contains(rem, "/") {
			onnx++
		}
		if !e.isDir && rem == "tokens.txt" {
			tokens = true
		}
		if e.isDir && rem == "espeak-ng-data" {
			espeak = true
		}
		if strings.HasPrefix(rem, "espeak-ng-data/") {
			espeak = true
		}
	}
	if onnx != 1 {
		return validationf("model archive layout: expected exactly one .onnx file at bundle root (found %d)", onnx)
	}
	if !tokens {
		return validationf("model archive layout: missing tokens.txt at bundle root")
	}
	if !espeak {
		return validationf("model archive layout: missing espeak-ng-data/ directory")
	}
	return nil
}

// ExtractModelArchive verifies and extracts a model archive into a new private
// staging directory under stageParent (os.TempDir when empty) and returns it.
// The returned directory contains the Piper bundle at its root: a single
// wrapping top-level directory is unwrapped. On any failure the staging
// directory is removed and nothing is left behind.
func ExtractModelArchive(archivePath, format, stageParent string) (*ModelExtraction, error) {
	return extractModelArchiveWithLimits(archivePath, format, stageParent, defaultModelArchiveLimits())
}

func extractModelArchiveWithLimits(archivePath, format, stageParent string, lim modelArchiveLimits) (*ModelExtraction, error) {
	entries, err := walkModelArchive(archivePath, format, lim, nil)
	if err != nil {
		return nil, err
	}
	prefix := modelArchiveUnwrapPrefix(entries)
	if err := validateModelLayoutEntries(entries, prefix); err != nil {
		return nil, err
	}
	var files int
	for _, e := range entries {
		if !e.isDir {
			files++
		}
	}
	var total int64
	if stageParent == "" {
		stageParent = os.TempDir()
	}
	if err := os.MkdirAll(stageParent, 0o700); err != nil {
		return nil, wrapErr(configedit.ExitOperational, "extract", err, "create model staging parent %s", stageParent)
	}
	stageDir, err := os.MkdirTemp(stageParent, ".voicego-model-*")
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "extract", err, "create model staging directory")
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, wrapErr(configedit.ExitOperational, "extract", err, "chmod model staging directory")
	}
	cleanup := func() { _ = os.RemoveAll(stageDir) }

	createdDirs := map[string]bool{stageDir: true}
	// explicit is true only when called for an archive directory entry; an
	// implicit parent created for a file must not change the mode of an
	// already-extracted explicit directory.
	ensureDir := func(rel string, mode os.FileMode, explicit bool) error {
		if rel == "" || rel == "." {
			return nil
		}
		cur := stageDir
		parts := strings.Split(rel, "/")
		for i, part := range parts {
			cur = filepath.Join(cur, part)
			if createdDirs[cur] {
				// An explicit directory entry may change the mode of a
				// directory previously created implicitly.
				if explicit && i == len(parts)-1 {
					if err := os.Chmod(cur, mode); err != nil {
						return wrapErr(configedit.ExitOperational, "extract", err, "chmod model directory %s", rel)
					}
				}
				continue
			}
			fi, lerr := os.Lstat(cur)
			if lerr == nil {
				if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
					return validationf("model archive path component %s is not a real directory", cur)
				}
				createdDirs[cur] = true
				if explicit && i == len(parts)-1 {
					if err := os.Chmod(cur, mode); err != nil {
						return wrapErr(configedit.ExitOperational, "extract", err, "chmod model directory %s", rel)
					}
				}
				continue
			}
			if !errors.Is(lerr, os.ErrNotExist) {
				return wrapErr(configedit.ExitOperational, "extract", lerr, "stat model staging path %s", cur)
			}
			m := os.FileMode(0o755)
			if explicit && i == len(parts)-1 {
				m = mode
			}
			if merr := os.Mkdir(cur, m); merr != nil && !errors.Is(merr, os.ErrExist) {
				return wrapErr(configedit.ExitOperational, "extract", merr, "create model directory %s", rel)
			}
			if cerr := os.Chmod(cur, m); cerr != nil {
				return wrapErr(configedit.ExitOperational, "extract", cerr, "chmod model directory %s", rel)
			}
			createdDirs[cur] = true
		}
		return nil
	}

	_, err = walkModelArchive(archivePath, format, lim, func(hdr *tar.Header, name string, r io.Reader) error {
		rel, skip, rerr := stripModelPrefix(name, prefix, r == nil)
		if rerr != nil {
			return rerr
		}
		if skip {
			return nil
		}
		perm := os.FileMode(hdr.Mode) & 0o777
		if r == nil {
			return ensureDir(rel, perm, true)
		}
		relDir := path.Dir(rel)
		if relDir == "." {
			relDir = ""
		}
		if derr := ensureDir(relDir, 0o755, false); derr != nil {
			return derr
		}
		full := filepath.Join(stageDir, filepath.FromSlash(rel))
		if !strings.HasPrefix(full, stageDir+string(filepath.Separator)) {
			return validationf("model archive file %q escapes staging directory", rel)
		}
		f, oerr := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
		if oerr != nil {
			if errors.Is(oerr, os.ErrExist) {
				return validationf("model archive duplicate or pre-existing target %q", rel)
			}
			return wrapErr(configedit.ExitOperational, "extract", oerr, "create model file %s", rel)
		}
		written, werr := io.Copy(f, io.LimitReader(r, hdr.Size+1))
		if werr != nil {
			_ = f.Close()
			return validationf("model archive file %q is corrupt: %v", rel, werr)
		}
		if written != hdr.Size {
			_ = f.Close()
			return validationf("model archive file %q size mismatch (got %d, expected %d)", rel, written, hdr.Size)
		}
		if serr := f.Sync(); serr != nil {
			_ = f.Close()
			return wrapErr(configedit.ExitOperational, "extract", serr, "fsync model file %s", rel)
		}
		if cerr := f.Close(); cerr != nil {
			return wrapErr(configedit.ExitOperational, "extract", cerr, "close model file %s", rel)
		}
		if cerr := os.Chmod(full, perm); cerr != nil {
			return wrapErr(configedit.ExitOperational, "extract", cerr, "chmod model file %s", rel)
		}
		total += written
		return nil
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := ValidateModelBundleLayout(stageDir); err != nil {
		cleanup()
		return nil, err
	}
	if err := syncModelTree(stageDir); err != nil {
		cleanup()
		return nil, err
	}
	return &ModelExtraction{
		Dir:     stageDir,
		Files:   files,
		Bytes:   total,
		Wrapped: prefix != "",
	}, nil
}

// ValidateModelBundleLayout checks that dir is a Piper voice bundle root:
// exactly one *.onnx file, tokens.txt and an espeak-ng-data/ directory, with
// no symlinks or special files anywhere in the tree.
func ValidateModelBundleLayout(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "verify", err, "stat model bundle %s", dir)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return validationf("model bundle %s is not a real directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "verify", err, "read model bundle %s", dir)
	}
	onnx := 0
	tokens := false
	espeak := false
	for _, de := range entries {
		name := de.Name()
		if de.Type()&os.ModeSymlink != 0 {
			return validationf("model bundle contains a symlink: %s", name)
		}
		info, ierr := de.Info()
		if ierr != nil {
			return wrapErr(configedit.ExitOperational, "verify", ierr, "stat model bundle entry %s", name)
		}
		switch {
		case info.Mode().IsRegular() && strings.HasSuffix(name, ".onnx") && !strings.HasSuffix(name, ".onnx.json"):
			onnx++
		case info.Mode().IsRegular() && name == "tokens.txt":
			tokens = true
		case info.IsDir() && name == "espeak-ng-data":
			espeak = true
		}
	}
	if onnx != 1 {
		return validationf("model bundle layout: expected exactly one .onnx file at bundle root (found %d)", onnx)
	}
	if !tokens {
		return validationf("model bundle layout: missing tokens.txt")
	}
	if !espeak {
		return validationf("model bundle layout: missing espeak-ng-data/ directory")
	}
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return validationf("model bundle contains a symlink: %s", p)
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return validationf("model bundle contains a non-regular file: %s", p)
		}
		return nil
	})
	if err != nil {
		var ce *configedit.Error
		if errors.As(err, &ce) {
			return err
		}
		return wrapErr(configedit.ExitOperational, "verify", err, "walk model bundle %s", dir)
	}
	return nil
}

// ModelInstallTarget resolves the validated destination
// <modelsPath>/<effective install_path> for a model asset.
func ModelInstallTarget(modelsPath string, model *CatalogModelAsset) (string, error) {
	if model == nil {
		return "", validationf("model asset is nil")
	}
	name := model.EffectiveInstallPath()
	if !validModelAssetComponent(name) {
		return "", validationf("model asset %q has an unsafe install_path %q", model.ID, name)
	}
	base := strings.TrimSpace(modelsPath)
	if base == "" {
		return "", validationf("models_path is empty")
	}
	if strings.ContainsAny(base, "\x00") {
		return "", validationf("models_path contains a NUL byte")
	}
	base = filepath.Clean(base)
	target := filepath.Join(base, name)
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "." || rel == ".." || !filepath.IsLocal(rel) || strings.ContainsRune(rel, filepath.Separator) {
		return "", validationf("model install path %q escapes models_path %q", name, modelsPath)
	}
	return target, nil
}

func syncModelTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return validationf("unexpected symlink in extracted model tree: %s", p)
		}
		if d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncDir(dirs[i]); err != nil {
			return wrapErr(configedit.ExitOperational, "extract", err, "fsync model directory %s", dirs[i])
		}
	}
	return nil
}
