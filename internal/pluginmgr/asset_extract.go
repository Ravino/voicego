package pluginmgr

import (
	"archive/tar"
	"bufio"
	"compress/bzip2"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"voicego/internal/configedit"
	"voicego/internal/pluginmgr/archive"
)

// assetArchiveLimits bounds one asset archive. Tests may lower the limits;
// production extraction always uses defaultAssetArchiveLimits().
type assetArchiveLimits struct {
	maxFile         int64
	maxTotal        int64
	maxCompressed   int64
	maxFiles        int
	maxDirs         int
	maxEntries      int
	maxDecompressed int64
}

func defaultAssetArchiveLimits() assetArchiveLimits {
	return assetArchiveLimits{
		maxFile:       MaxAssetFileSize,
		maxTotal:      MaxAssetExtractedSize,
		maxCompressed: MaxAssetArchiveSize,
		maxFiles:      archive.MaxFiles,
		maxDirs:       archive.MaxFiles,
		maxEntries:    archive.MaxFiles * 2,
		// Extracted files plus tar headers/PAX metadata and trailing padding.
		maxDecompressed: MaxAssetExtractedSize + 64<<20,
	}
}

// normalize guards callers that build a partial limits struct: a zero cap
// must never disable a bomb guard.
func (l assetArchiveLimits) normalize() assetArchiveLimits {
	d := defaultAssetArchiveLimits()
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

// AssetExtraction describes a verified, staged asset bundle.
type AssetExtraction struct {
	// Dir is the private staging directory containing the bundle at its root.
	Dir     string `json:"dir"`
	Files   int    `json:"files"`
	Bytes   int64  `json:"bytes"`
	Wrapped bool   `json:"wrapped"`
}

type assetTarEntry struct {
	name  string
	isDir bool
}

type assetCountingReader struct {
	r io.Reader
	n int64
}

func (c *assetCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// assetDecompressedLimiter enforces a global cap on bytes returned by the
// decompressor (tar headers, PAX metadata, file bodies and padding alike). It
// reads at most one byte past the cap so an exact-length stream still sees EOF.
type assetDecompressedLimiter struct {
	r        io.Reader
	max      int64
	n        int64
	exceeded bool
}

func (c *assetDecompressedLimiter) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.exceeded {
		return 0, validationf("asset archive decompressed size exceeds limit %d", c.max)
	}
	remaining := c.max - c.n
	if remaining < 0 {
		c.exceeded = true
		return 0, validationf("asset archive decompressed size exceeds limit %d", c.max)
	}
	if int64(len(p)) > remaining+1 {
		p = p[:remaining+1]
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.n > c.max {
		c.exceeded = true
		return 0, validationf("asset archive decompressed size exceeds limit %d", c.max)
	}
	return n, err
}

func (c *assetDecompressedLimiter) limitError() error {
	return validationf("asset archive decompressed size exceeds limit %d", c.max)
}

func openAssetArchive(archivePath string, maxCompressed int64) (*os.File, error) {
	fi, err := os.Lstat(archivePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, wrapErr(configedit.ExitOperational, "extract", err, "stat asset archive %s", archivePath)
		}
		return nil, wrapErr(configedit.ExitOperational, "extract", err, "stat asset archive %s", archivePath)
	}
	if !fi.Mode().IsRegular() {
		return nil, validationf("asset archive %s is not a regular file", archivePath)
	}
	if fi.Size() > maxCompressed {
		return nil, validationf("asset archive compressed size %d exceeds limit %d", fi.Size(), maxCompressed)
	}
	f, err := os.OpenFile(archivePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, wrapErr(configedit.ExitOperational, "extract", err, "open asset archive %s", archivePath)
	}
	return f, nil
}

// walkAssetArchive validates every member of a asset archive and optionally
// invokes visit for each regular file (with a reader) or directory (nil
// reader). It rejects unsafe paths, links, special files, unsafe modes,
// duplicates, size/count bombs, corrupt streams and trailing data.
func walkAssetArchive(archivePath, format string, lim assetArchiveLimits, visit func(hdr *tar.Header, name string, r io.Reader) error) ([]assetTarEntry, error) {
	if !validAssetFormat(format) {
		return nil, validationf("unsupported asset archive format %q", format)
	}
	lim = lim.normalize()
	f, err := openAssetArchive(archivePath, lim.maxCompressed)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// Buffer compressed reads so gzip's ReadByte does not issue one read
	// syscall per byte; the buffer also retains any bytes appended after the
	// compressed stream for the trailing-data check below.
	br := bufio.NewReaderSize(f, 64<<10)
	var decomp io.Reader
	var closeDecomp func() error
	switch format {
	case AssetFormatTarGz:
		gz, gerr := gzip.NewReader(br)
		if gerr != nil {
			if errors.Is(gerr, io.EOF) || errors.Is(gerr, io.ErrUnexpectedEOF) {
				return nil, validationf("asset archive has a truncated or empty gzip stream: %v", gerr)
			}
			return nil, validationf("asset archive has an invalid gzip stream: %v", gerr)
		}
		gz.Multistream(false)
		decomp = gz
		closeDecomp = gz.Close
	case AssetFormatTarBz2:
		decomp = bzip2.NewReader(br)
		closeDecomp = func() error { return nil }
	}
	defer closeDecomp()
	limReader := &assetDecompressedLimiter{r: decomp, max: lim.maxDecompressed}
	tr := tar.NewReader(limReader)

	seenAll := map[string]bool{}
	seenFiles := map[string]bool{}
	neededDirs := map[string]bool{}
	knownDirs := map[string]bool{}
	var entries []assetTarEntry
	var files, dirs, entryCount int
	var total int64

	addDir := func(name string) error {
		if knownDirs[name] {
			return nil
		}
		if len(knownDirs) >= lim.maxDirs {
			return validationf("asset archive has more than %d directories", lim.maxDirs)
		}
		knownDirs[name] = true
		return nil
	}
	checkParents := func(name string, isFile bool) error {
		for parent := path.Dir(name); parent != "." && parent != "/"; parent = path.Dir(parent) {
			if seenFiles[parent] {
				return validationf("asset archive path %q is both a file and a directory", parent)
			}
		}
		if isFile && neededDirs[name] {
			return validationf("asset archive path %q is both a file and a directory", name)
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
				return nil, validationf("asset archive is corrupt or truncated: %v", nerr)
			}
			return nil, validationf("asset archive read header: %v", nerr)
		}
		if hdr == nil {
			return nil, validationf("asset archive header is nil")
		}
		entryCount++
		if entryCount > lim.maxEntries {
			return nil, validationf("asset archive has more than %d entries", lim.maxEntries)
		}
		if hdr.Mode&0o7000 != 0 {
			return nil, validationf("asset archive member %q has forbidden special mode bits %04o", hdr.Name, hdr.Mode&0o7777)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			name, perr := archive.ValidatePath(hdr.Name, false)
			if perr != nil {
				return nil, validationf("asset archive: %v", perr)
			}
			if seenAll[name] {
				return nil, validationf("asset archive has duplicate entry %q", name)
			}
			if err := checkParents(name, true); err != nil {
				return nil, err
			}
			seenAll[name] = true
			seenFiles[name] = true
			files++
			if files > lim.maxFiles {
				return nil, validationf("asset archive has more than %d files", lim.maxFiles)
			}
			if hdr.Size < 0 || hdr.Size > lim.maxFile {
				return nil, validationf("asset archive file %q size %d exceeds per-file limit %d", name, hdr.Size, lim.maxFile)
			}
			total += hdr.Size
			if total > lim.maxTotal {
				return nil, validationf("asset archive extracted size exceeds limit %d", lim.maxTotal)
			}
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm != 0o644 && perm != 0o755 {
				return nil, validationf("asset archive file %q has unsupported mode %04o (only 0644/0755 allowed)", name, perm)
			}
			entries = append(entries, assetTarEntry{name: name})
			cr := &assetCountingReader{r: tr}
			if visit != nil {
				if verr := visit(hdr, name, cr); verr != nil {
					if limReader.exceeded {
						return nil, limReader.limitError()
					}
					return nil, verr
				}
			}
			if cr.n > hdr.Size {
				return nil, validationf("asset archive file %q overran its declared size %d", name, hdr.Size)
			}
			if rest := hdr.Size - cr.n; rest > 0 {
				copied, derr := io.Copy(io.Discard, io.LimitReader(tr, rest))
				if limReader.exceeded {
					return nil, limReader.limitError()
				}
				if derr != nil {
					return nil, validationf("asset archive file %q is corrupt: %v", name, derr)
				}
				if copied != rest {
					return nil, validationf("asset archive file %q is truncated (got %d of %d bytes)", name, cr.n+copied, hdr.Size)
				}
			}
		case tar.TypeDir:
			name, perr := archive.ValidatePath(hdr.Name, true)
			if perr != nil {
				return nil, validationf("asset archive: %v", perr)
			}
			dirs++
			if dirs > lim.maxDirs {
				return nil, validationf("asset archive has more than %d directories", lim.maxDirs)
			}
			if seenAll[name] {
				return nil, validationf("asset archive has duplicate entry %q", name)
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
				return nil, validationf("asset archive directory %q has unsupported mode %04o (only 0755/0700 allowed)", name, perm)
			}
			if hdr.Size != 0 {
				return nil, validationf("asset archive directory %q has non-zero size", name)
			}
			entries = append(entries, assetTarEntry{name: name, isDir: true})
			if visit != nil {
				if verr := visit(hdr, name, nil); verr != nil {
					return nil, verr
				}
			}
		case tar.TypeLink, tar.TypeSymlink:
			return nil, validationf("asset archive member %q is a link (not allowed)", hdr.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return nil, validationf("asset archive member %q is a special file (not allowed)", hdr.Name)
		default:
			return nil, validationf("asset archive member %q has unsupported type %d", hdr.Name, hdr.Typeflag)
		}
	}

	// Standard tar writers pad after the two zero end blocks (GNU tar rounds
	// the archive up to its blocking factor), so drained padding must be
	// zero-filled; any non-zero byte after the tar end marker is rejected.
	// Reading to EOF also makes gzip/bzip2 verify their trailer checksums.
	if err := drainAssetTarPadding(limReader); err != nil {
		if limReader.exceeded {
			return nil, limReader.limitError()
		}
		return nil, err
	}
	// No compressed bytes may follow the single compressed stream.
	var one [1]byte
	if _, rerr := br.Read(one[:]); rerr != io.EOF {
		if rerr == nil {
			return nil, validationf("asset archive has trailing data after the compressed stream")
		}
		return nil, validationf("asset archive trailing data check failed: %v", rerr)
	}
	return entries, nil
}

// maxAssetTarPadding bounds the all-zero padding accepted after the tar end
// marker. GNU tar pads to a 10 KiB record by default; 1 MiB leaves headroom
// for other blocking factors while keeping a decompression-bomb tail bounded.
const maxAssetTarPadding = 1 << 20

func drainAssetTarPadding(r io.Reader) error {
	var buf [32 * 1024]byte
	var total int64
	for {
		n, err := r.Read(buf[:])
		for i := 0; i < n; i++ {
			if buf[i] != 0 {
				return validationf("asset archive contains trailing data after the tar end marker")
			}
		}
		total += int64(n)
		if total > maxAssetTarPadding {
			return validationf("asset archive has more than %d bytes of trailing padding after the tar end marker", int64(maxAssetTarPadding))
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return validationf("asset archive compressed stream ended unexpectedly: %v", err)
			}
			return validationf("asset archive trailing data check failed: %v", err)
		}
	}
}

func assetArchiveUnwrapPrefix(entries []assetTarEntry) string {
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

func stripAssetPrefix(name string, prefix string, isDir bool) (string, bool, error) {
	if prefix == "" {
		return name, false, nil
	}
	if name == prefix {
		if !isDir {
			return "", false, validationf("asset archive layout conflicts with top-level directory %q", prefix)
		}
		return "", true, nil
	}
	rem, ok := strings.CutPrefix(name, prefix+"/")
	if !ok {
		return "", false, validationf("asset archive entry %q is outside top-level directory %q", name, prefix)
	}
	if _, err := archive.ValidatePath(rem, isDir); err != nil {
		return "", false, validationf("asset archive: %v", err)
	}
	return rem, false, nil
}

type assetLayoutSpec struct {
	Validator   string
	Kind        string // manifest asset kind id (e.g. "language", "voice")
	InstallPath string // catalog descriptor relative install_path
	Required    []string
	Forbidden   []string
}

var rhvoiceVoiceSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

const assetMetadataMaxBytes = 1 << 20

func validateAssetLayoutEntries(entries []assetTarEntry, prefix string, spec assetLayoutSpec) error {
	present := map[string]bool{}
	dirs := map[string]bool{}
	regular := 0
	for _, e := range entries {
		rem, skip, err := stripAssetPrefix(e.name, prefix, e.isDir)
		if err != nil {
			return err
		}
		if skip || rem == "" || rem == "." {
			continue
		}
		if e.isDir {
			dirs[rem] = true
			present[rem] = true
			for parent := path.Dir(rem); parent != "." && parent != ""; parent = path.Dir(parent) {
				dirs[parent] = true
				present[parent] = true
			}
		} else {
			regular++
			present[rem] = true
			for parent := path.Dir(rem); parent != "." && parent != ""; parent = path.Dir(parent) {
				dirs[parent] = true
				present[parent] = true
			}
		}
	}
	if err := validateAssetLayoutSpec(spec, present, dirs, regular, "asset archive layout"); err != nil {
		return err
	}
	return validateLayoutPatterns(present, dirs, spec.Required, spec.Forbidden)
}

// validateAssetLayoutSpec performs validator-specific path-only checks. The
// same rules run for archive pre-validation and extracted tree verification so
// that the two paths cannot drift; content checks are applied afterwards by
// validateAssetLayoutContent when the tree is on disk.
func validateAssetLayoutSpec(spec assetLayoutSpec, present, dirs map[string]bool, regular int, where string) error {
	switch spec.Validator {
	case "", "generic_tree":
		if regular == 0 {
			return validationf("%s: tree contains no files", where)
		}
	case "piper_vits":
		onnx := 0
		tokens := false
		espeak := false
		for rel := range present {
			if dirs[rel] {
				continue
			}
			if strings.HasSuffix(rel, ".onnx") && !strings.HasSuffix(rel, ".onnx.json") && !strings.Contains(rel, "/") {
				onnx++
			}
			if rel == "tokens.txt" {
				tokens = true
			}
		}
		espeak = dirs["espeak-ng-data"]
		if onnx != 1 {
			return validationf("%s: expected exactly one .onnx file at bundle root (found %d)", where, onnx)
		}
		if !tokens {
			return validationf("%s: missing tokens.txt at bundle root", where)
		}
		if !espeak {
			return validationf("%s: missing espeak-ng-data/ directory", where)
		}
	case "rhvoice_data":
		if err := validateRHVoiceLayout(spec, present, dirs, where); err != nil {
			return err
		}
	case "espeak_data":
		if err := validateESpeakDataLayout(spec, present, dirs, where); err != nil {
			return err
		}
	case "espeak_ng_data":
		if err := validateESpeakNGDataLayout(spec, present, dirs, where); err != nil {
			return err
		}
	default:
		return validationf("unknown asset layout validator %q", spec.Validator)
	}
	return nil
}

func assetLayoutRegular(present, dirs map[string]bool, rel string) bool {
	return present[rel] && !dirs[rel]
}

func assetLayoutRootGlobRegular(present, dirs map[string]bool, suffix string) int {
	n := 0
	for rel := range present {
		if dirs[rel] || strings.Contains(rel, "/") {
			continue
		}
		if strings.HasSuffix(rel, suffix) {
			n++
		}
	}
	return n
}

func assetLayoutHasRegularUnder(present, dirs map[string]bool, prefix string) bool {
	for rel := range present {
		if dirs[rel] {
			continue
		}
		if strings.HasPrefix(rel, prefix+"/") {
			return true
		}
	}
	return false
}

func validateRHVoiceLayout(spec assetLayoutSpec, present, dirs map[string]bool, where string) error {
	if spec.Kind != "language" && spec.Kind != "voice" {
		return validationf("%s: rhvoice_data requires asset kind language or voice (got %q)", where, spec.Kind)
	}
	if spec.InstallPath == "" {
		return validationf("%s: rhvoice_data requires an install_path", where)
	}
	if err := validateSafeInstallPath(spec.InstallPath); err != nil {
		return validationf("%s: rhvoice_data install_path %q is invalid: %v", where, spec.InstallPath, err)
	}
	parts := strings.Split(spec.InstallPath, "/")
	if len(parts) != 2 {
		return validationf("%s: rhvoice_data install_path %q must have two components", where, spec.InstallPath)
	}
	switch spec.Kind {
	case "language":
		if parts[0] != "languages" {
			return validationf("%s: rhvoice_data language install_path %q must be languages/<Lang>", where, spec.InstallPath)
		}
		requiredRoot := []string{"language.info", "phonemes.xml", "labelling.xml", "phrasing.dt", "pitch-mod.dt"}
		for _, rel := range requiredRoot {
			if !assetLayoutRegular(present, dirs, rel) {
				return validationf("%s: rhvoice_data language tree is missing required file %q", where, rel)
			}
		}
		if assetLayoutRootGlobRegular(present, dirs, ".fst") == 0 {
			return validationf("%s: rhvoice_data language tree requires at least one top-level *.fst file", where)
		}
		for _, rel := range []string{"voice.info", "voice.params", "16000", "24000"} {
			if present[rel] {
				return validationf("%s: rhvoice_data language tree contains forbidden path %q", where, rel)
			}
		}
	case "voice":
		if parts[0] != "voices" {
			return validationf("%s: rhvoice_data voice install_path %q must be voices/<slug>", where, spec.InstallPath)
		}
		slug := parts[1]
		if len(slug) > 128 || !rhvoiceVoiceSlugRE.MatchString(slug) {
			return validationf("%s: rhvoice_data voice install_path %q has an invalid slug", where, spec.InstallPath)
		}
		for _, rel := range []string{"voice.info", "voice.params"} {
			if !assetLayoutRegular(present, dirs, rel) {
				return validationf("%s: rhvoice_data voice tree is missing required file %q", where, rel)
			}
		}
		if !assetLayoutRegular(present, dirs, "16000/voice.data") && !assetLayoutRegular(present, dirs, "24000/voice.data") {
			return validationf("%s: rhvoice_data voice tree requires 16000/voice.data or 24000/voice.data", where)
		}
		for _, rel := range []string{"language.info", "phonemes.xml"} {
			if present[rel] {
				return validationf("%s: rhvoice_data voice tree contains forbidden path %q", where, rel)
			}
		}
		if assetLayoutRootGlobRegular(present, dirs, ".fst") > 0 {
			return validationf("%s: rhvoice_data voice tree contains forbidden top-level *.fst files", where)
		}
	}
	return nil
}

func validateESpeakDataLayout(spec assetLayoutSpec, present, dirs map[string]bool, where string) error {
	if spec.Kind != "data" {
		return validationf("%s: espeak_data requires asset kind data (got %q)", where, spec.Kind)
	}
	if spec.InstallPath == "" {
		return validationf("%s: espeak_data requires an install_path", where)
	}
	if err := validateSafeInstallPath(spec.InstallPath); err != nil {
		return validationf("%s: espeak_data install_path %q is invalid: %v", where, spec.InstallPath, err)
	}
	if strings.Contains(spec.InstallPath, "/") || !strings.HasSuffix(spec.InstallPath, "espeak-data") {
		return validationf("%s: espeak_data install_path %q must be a single component ending in espeak-data", where, spec.InstallPath)
	}
	for _, rel := range []string{"phondata", "phonindex", "phontab", "phondata-manifest", "intonations"} {
		if !assetLayoutRegular(present, dirs, rel) {
			return validationf("%s: espeak_data tree is missing required file %q", where, rel)
		}
	}
	if assetLayoutRootGlobRegular(present, dirs, "_dict") == 0 {
		return validationf("%s: espeak_data tree requires at least one top-level *_dict file", where)
	}
	if !dirs["voices"] || !assetLayoutHasRegularUnder(present, dirs, "voices") {
		return validationf("%s: espeak_data tree requires voices/ with at least one regular file", where)
	}
	if present["espeak-ng-data"] {
		return validationf("%s: espeak_data tree contains forbidden path %q", where, "espeak-ng-data")
	}
	return nil
}

func validateESpeakNGDataLayout(spec assetLayoutSpec, present, dirs map[string]bool, where string) error {
	if spec.Kind != "data" {
		return validationf("%s: espeak_ng_data requires asset kind data (got %q)", where, spec.Kind)
	}
	if spec.InstallPath == "" {
		return validationf("%s: espeak_ng_data requires an install_path", where)
	}
	if err := validateSafeInstallPath(spec.InstallPath); err != nil {
		return validationf("%s: espeak_ng_data install_path %q is invalid: %v", where, spec.InstallPath, err)
	}
	if spec.InstallPath != "espeak-ng-data" {
		return validationf("%s: espeak_ng_data install_path %q must be exactly espeak-ng-data", where, spec.InstallPath)
	}
	for _, rel := range []string{"phondata", "phonindex", "phontab", "phondata-manifest", "intonations"} {
		if !assetLayoutRegular(present, dirs, rel) {
			return validationf("%s: espeak_ng_data tree is missing required file %q", where, rel)
		}
	}
	if assetLayoutRootGlobRegular(present, dirs, "_dict") == 0 {
		return validationf("%s: espeak_ng_data tree requires at least one top-level *_dict file", where)
	}
	if !dirs["voices"] || !assetLayoutHasRegularUnder(present, dirs, "voices") {
		return validationf("%s: espeak_ng_data tree requires voices/ with at least one regular file", where)
	}
	for _, forbidden := range []string{"espeak-ng-data", "espeak-data"} {
		if present[forbidden] {
			return validationf("%s: espeak_ng_data tree contains forbidden path %q", where, forbidden)
		}
	}
	return nil
}

// validateAssetLayoutContent performs checks that need access to extracted
// file contents. Archive validation only has paths, so content checks run in
// the tree pass after extraction.
func validateAssetLayoutContent(dir string, spec assetLayoutSpec, present, dirs map[string]bool, regular int, where string) error {
	if err := validateAssetLayoutSpec(spec, present, dirs, regular, where); err != nil {
		return err
	}
	switch spec.Validator {
	case "rhvoice_data":
		return validateRHVoiceContent(dir, spec, where)
	case "espeak_data", "espeak_ng_data":
		return nil
	default:
		return nil
	}
}

func readAssetMetadataFile(dir, rel, where string) ([]byte, error) {
	full := filepath.Join(dir, filepath.FromSlash(rel))
	fi, err := os.Lstat(full)
	if err != nil {
		return nil, validationf("%s: cannot read %s: %v", where, rel, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, validationf("%s: %s is not a regular file", where, rel)
	}
	if fi.Size() > assetMetadataMaxBytes {
		return nil, validationf("%s: %s is too large (%d bytes)", where, rel, fi.Size())
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, validationf("%s: cannot read %s: %v", where, rel, err)
	}
	if len(data) > assetMetadataMaxBytes {
		return nil, validationf("%s: %s is too large", where, rel)
	}
	return data, nil
}

func parseAssetInfoKeys(data []byte, rel, where string) (map[string]string, error) {
	out := map[string]string{}
	lines := strings.Split(string(data), "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return nil, validationf("%s: %s line %d is not key=value", where, rel, i+1)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if key == "" {
			return nil, validationf("%s: %s line %d has an empty key", where, rel, i+1)
		}
		if _, dup := out[key]; dup {
			return nil, validationf("%s: %s has duplicate key %q", where, rel, key)
		}
		out[key] = val
	}
	return out, nil
}

func validateRHVoiceContent(dir string, spec assetLayoutSpec, where string) error {
	parts := strings.Split(spec.InstallPath, "/")
	if len(parts) != 2 {
		return validationf("%s: rhvoice_data install_path %q must have two components", where, spec.InstallPath)
	}
	switch spec.Kind {
	case "language":
		data, err := readAssetMetadataFile(dir, "language.info", where)
		if err != nil {
			return err
		}
		info, err := parseAssetInfoKeys(data, "language.info", where)
		if err != nil {
			return err
		}
		name := info["name"]
		if name == "" {
			return validationf("%s: language.info is missing name", where)
		}
		if _, ok := info["format"]; !ok {
			return validationf("%s: language.info is missing format", where)
		}
		if _, err := strconv.Atoi(info["format"]); err != nil {
			return validationf("%s: language.info format %q is not an integer", where, info["format"])
		}
		if name != parts[1] {
			return validationf("%s: language.info name %q does not match install path %q", where, name, spec.InstallPath)
		}
	case "voice":
		data, err := readAssetMetadataFile(dir, "voice.info", where)
		if err != nil {
			return err
		}
		info, err := parseAssetInfoKeys(data, "voice.info", where)
		if err != nil {
			return err
		}
		name := info["name"]
		if name == "" {
			return validationf("%s: voice.info is missing name", where)
		}
		if info["language"] == "" {
			return validationf("%s: voice.info is missing language", where)
		}
		if _, ok := info["format"]; !ok {
			return validationf("%s: voice.info is missing format", where)
		}
		if _, err := strconv.Atoi(info["format"]); err != nil {
			return validationf("%s: voice.info format %q is not an integer", where, info["format"])
		}
		if strings.ToLower(name) != parts[1] {
			return validationf("%s: voice.info name %q does not match install path %q", where, name, spec.InstallPath)
		}
	}
	return nil
}

func validateLayoutPatterns(present, dirs map[string]bool, required, forbidden []string) error {
	for _, pat := range required {
		if !assetTreeMatchesPattern(present, dirs, pat) {
			return validationf("asset archive layout: required path %q is missing", pat)
		}
	}
	for rel := range present {
		for _, pat := range forbidden {
			if assetPatternMatchesPath(pat, rel, dirs[rel]) {
				return validationf("asset archive layout: forbidden path %q is present (%q)", rel, pat)
			}
		}
	}
	return nil
}

func assetTreeMatchesPattern(present, dirs map[string]bool, pattern string) bool {
	dirOnly := strings.HasSuffix(pattern, "/")
	base := strings.TrimSuffix(pattern, "/")
	for rel := range present {
		if dirOnly && !dirs[rel] {
			continue
		}
		if assetPatternMatchesPath(base, rel, dirs[rel]) {
			return true
		}
	}
	// A directory pattern also matches any deeper entry under a matching dir.
	if dirOnly {
		for rel := range present {
			if dirs[rel] {
				continue
			}
			for parent := path.Dir(rel); parent != "." && parent != ""; parent = path.Dir(parent) {
				if dirs[parent] && assetPatternMatchesPath(base, parent, true) {
					return true
				}
			}
		}
	}
	return false
}

func assetPatternMatchesPath(pattern, rel string, isDir bool) bool {
	pPat := strings.Split(strings.TrimSuffix(pattern, "/"), "/")
	rParts := strings.Split(rel, "/")
	if len(pPat) != len(rParts) {
		return false
	}
	for i := range pPat {
		ok, err := path.Match(pPat[i], rParts[i])
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// ExtractAssetArchive verifies and extracts a asset archive into a new private
// staging directory under stageParent and returns it. When stageParent is
// empty it uses a voicego-owned directory under the XDG cache root (honoring
// an explicit absolute TMPDIR when usable) instead of os.TempDir(). The
// returned directory contains the Piper bundle at its root: a single
// wrapping top-level directory is unwrapped. On any failure the staging
// directory is removed and nothing is left behind.
func ExtractAssetArchive(archivePath, format, stageParent string) (*AssetExtraction, error) {
	return ExtractAssetArchiveWithLayout(archivePath, format, stageParent, assetLayoutSpec{Validator: "generic_tree"})
}

func ExtractAssetArchiveWithLayout(archivePath, format, stageParent string, spec assetLayoutSpec) (*AssetExtraction, error) {
	return extractAssetArchiveWithLimits(archivePath, format, stageParent, spec, defaultAssetArchiveLimits())
}

// extractAssetArchiveWithLimits validates and extracts an asset archive in a
// single decompression pass. Entries are written to the private staging
// directory under their archive paths while walkAssetArchive validates them;
// once the archive is fully verified, a single wrapping top-level directory
// (if any) is unwrapped by renaming its children to the staging root and the
// extracted tree is validated and fsynced. Any failure removes the whole
// staging directory, so nothing is left behind.
func extractAssetArchiveWithLimits(archivePath, format, stageParent string, spec assetLayoutSpec, lim assetArchiveLimits) (*AssetExtraction, error) {
	if !validAssetFormat(format) {
		return nil, validationf("unsupported asset archive format %q", format)
	}
	var total int64
	var stageDir string
	var err error
	if stageParent == "" {
		stageDir, err = newPrivateStagingDir(os.Getenv, defaultStagingDir(), ".voicego-asset-")
		if err != nil {
			return nil, wrapErr(configedit.ExitOperational, "extract", err, "create asset staging directory")
		}
	} else {
		if err := os.MkdirAll(stageParent, 0o700); err != nil {
			return nil, wrapErr(configedit.ExitOperational, "extract", err, "create asset staging parent %s", stageParent)
		}
		stageDir, err = os.MkdirTemp(stageParent, ".voicego-asset-*")
		if err != nil {
			return nil, wrapErr(configedit.ExitOperational, "extract", err, "create asset staging directory")
		}
		if err := os.Chmod(stageDir, 0o700); err != nil {
			_ = os.RemoveAll(stageDir)
			return nil, wrapErr(configedit.ExitOperational, "extract", err, "chmod asset staging directory")
		}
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
						return wrapErr(configedit.ExitOperational, "extract", err, "chmod asset directory %s", rel)
					}
				}
				continue
			}
			fi, lerr := os.Lstat(cur)
			if lerr == nil {
				if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
					return validationf("asset archive path component %s is not a real directory", cur)
				}
				createdDirs[cur] = true
				if explicit && i == len(parts)-1 {
					if err := os.Chmod(cur, mode); err != nil {
						return wrapErr(configedit.ExitOperational, "extract", err, "chmod asset directory %s", rel)
					}
				}
				continue
			}
			if !errors.Is(lerr, os.ErrNotExist) {
				return wrapErr(configedit.ExitOperational, "extract", lerr, "stat asset staging path %s", cur)
			}
			m := os.FileMode(0o755)
			if explicit && i == len(parts)-1 {
				m = mode
			}
			if merr := os.Mkdir(cur, m); merr != nil && !errors.Is(merr, os.ErrExist) {
				return wrapErr(configedit.ExitOperational, "extract", merr, "create asset directory %s", rel)
			}
			if cerr := os.Chmod(cur, m); cerr != nil {
				return wrapErr(configedit.ExitOperational, "extract", cerr, "chmod asset directory %s", rel)
			}
			createdDirs[cur] = true
		}
		return nil
	}

	entries, err := walkAssetArchive(archivePath, format, lim, func(hdr *tar.Header, name string, r io.Reader) error {
		perm := os.FileMode(hdr.Mode) & 0o777
		if r == nil {
			return ensureDir(name, perm, true)
		}
		relDir := path.Dir(name)
		if relDir == "." {
			relDir = ""
		}
		if derr := ensureDir(relDir, 0o755, false); derr != nil {
			return derr
		}
		full := filepath.Join(stageDir, filepath.FromSlash(name))
		if !strings.HasPrefix(full, stageDir+string(filepath.Separator)) {
			return validationf("asset archive file %q escapes staging directory", name)
		}
		f, oerr := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
		if oerr != nil {
			if errors.Is(oerr, os.ErrExist) {
				return validationf("asset archive duplicate or pre-existing target %q", name)
			}
			return wrapErr(configedit.ExitOperational, "extract", oerr, "create asset file %s", name)
		}
		written, werr := io.Copy(f, io.LimitReader(r, hdr.Size+1))
		if werr != nil {
			_ = f.Close()
			return validationf("asset archive file %q is corrupt: %v", name, werr)
		}
		if written != hdr.Size {
			_ = f.Close()
			return validationf("asset archive file %q size mismatch (got %d, expected %d)", name, written, hdr.Size)
		}
		if serr := f.Sync(); serr != nil {
			_ = f.Close()
			return wrapErr(configedit.ExitOperational, "extract", serr, "fsync asset file %s", name)
		}
		if cerr := f.Close(); cerr != nil {
			return wrapErr(configedit.ExitOperational, "extract", cerr, "close asset file %s", name)
		}
		if cerr := os.Chmod(full, perm); cerr != nil {
			return wrapErr(configedit.ExitOperational, "extract", cerr, "chmod asset file %s", name)
		}
		total += written
		return nil
	})
	if err != nil {
		cleanup()
		return nil, err
	}
	prefix := assetArchiveUnwrapPrefix(entries)
	if err := validateAssetLayoutEntries(entries, prefix, spec); err != nil {
		cleanup()
		return nil, err
	}
	if err := unwrapAssetStagePrefix(stageDir, prefix); err != nil {
		cleanup()
		return nil, err
	}
	var files int
	for _, e := range entries {
		if !e.isDir {
			files++
		}
	}
	if err := ValidateAssetTreeLayout(stageDir, spec); err != nil {
		cleanup()
		return nil, err
	}
	if err := syncAssetTree(stageDir); err != nil {
		cleanup()
		return nil, err
	}
	return &AssetExtraction{
		Dir:     stageDir,
		Files:   files,
		Bytes:   total,
		Wrapped: prefix != "",
	}, nil
}

// unwrapAssetStagePrefix moves the children of a single wrapping top-level
// directory (already extracted under stageDir/prefix) up to stageDir and
// removes the now-empty wrapper. Renames stay on one filesystem, so this
// costs metadata operations only and never re-reads the compressed archive.
func unwrapAssetStagePrefix(stageDir, prefix string) error {
	if prefix == "" {
		return nil
	}
	prefixDir := filepath.Join(stageDir, filepath.FromSlash(prefix))
	children, err := os.ReadDir(prefixDir)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "extract", err, "read asset archive top-level directory %s", prefix)
	}
	for _, child := range children {
		src := filepath.Join(prefixDir, child.Name())
		dst := filepath.Join(stageDir, child.Name())
		if _, lerr := os.Lstat(dst); lerr == nil {
			return validationf("asset archive layout conflicts with top-level directory %q", prefix)
		} else if !errors.Is(lerr, os.ErrNotExist) {
			return wrapErr(configedit.ExitOperational, "extract", lerr, "stat asset staging path %s", dst)
		}
		if rerr := os.Rename(src, dst); rerr != nil {
			return wrapErr(configedit.ExitOperational, "extract", rerr, "unwrap asset archive top-level directory %s", prefix)
		}
	}
	if rerr := os.Remove(prefixDir); rerr != nil {
		return wrapErr(configedit.ExitOperational, "extract", rerr, "remove asset archive top-level directory %s", prefix)
	}
	return nil
}

// ValidateAssetTreeLayout checks an extracted tree against a validator and
// layout patterns; symlinks and special files are rejected everywhere.
func ValidateAssetTreeLayout(dir string, spec assetLayoutSpec) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return wrapErr(configedit.ExitOperational, "verify", err, "stat asset tree %s", dir)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return validationf("asset tree %s is not a real directory", dir)
	}
	present := map[string]bool{}
	dirs := map[string]bool{}
	regular := 0
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			return validationf("asset tree contains a symlink: %s", rel)
		}
		if d.IsDir() {
			present[rel] = true
			dirs[rel] = true
			return nil
		}
		if !d.Type().IsRegular() {
			return validationf("asset tree contains a non-regular file: %s", rel)
		}
		present[rel] = true
		regular++
		return nil
	})
	if err != nil {
		var ce *configedit.Error
		if errors.As(err, &ce) {
			return err
		}
		return wrapErr(configedit.ExitOperational, "verify", err, "walk asset tree %s", dir)
	}
	if err := validateAssetLayoutContent(dir, spec, present, dirs, regular, "asset tree layout"); err != nil {
		return err
	}
	return validateLayoutPatterns(present, dirs, spec.Required, spec.Forbidden)
}

// AssetInstallTarget resolves <root>/<install_path> for a managed asset.
func AssetInstallTarget(root, installPath string) (string, error) {
	if err := validateSafeInstallPath(installPath); err != nil {
		return "", err
	}
	base := strings.TrimSpace(root)
	if base == "" {
		return "", validationf("asset root is empty")
	}
	if strings.ContainsAny(base, "\x00") {
		return "", validationf("asset root contains a NUL byte")
	}
	base = filepath.Clean(base)
	target := filepath.Join(base, filepath.FromSlash(installPath))
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "." || rel == ".." || !filepath.IsLocal(rel) {
		return "", validationf("asset install path %q escapes root %q", installPath, root)
	}
	return target, nil
}

func syncAssetTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return validationf("unexpected symlink in extracted asset tree: %s", p)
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
			return wrapErr(configedit.ExitOperational, "extract", err, "fsync asset directory %s", dirs[i])
		}
	}
	return nil
}
