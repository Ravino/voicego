// Package archive implements the bounded, safe .tar.gz extractor for plugin
// bundles (ADR-0017 report §8.6). It accepts only regular files and explicit
// directories, rejects traversal, links, special files, duplicates, unsafe
// modes, size/count bombs and trailing data, and verifies every extracted file
// against expected SHA-256, size and mode before making it visible.
package archive

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// Hard limits from report §8.1/§8.6.
const (
	MaxCompressedSize = 256 << 20
	MaxExtractedSize  = 2 << 30
	MaxFiles          = 4096
	MaxSingleFileSize = 512 << 20
	MaxPathLength     = 1024
	MaxPathComponent  = 255
	ManifestName      = "plugin.json"
	SignatureName     = "plugin.json.sig"
)

// ErrInvalid marks structural or manifest-verification failures (exit 3).
// Filesystem I/O failures are returned without this wrapper (exit 1).
var ErrInvalid = errors.New("invalid plugin archive")

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// ExpectedFile is one manifest-listed file or a special metadata file.
type ExpectedFile struct {
	SHA256 string
	Size   int64
	Mode   os.FileMode
}

// Special is the contents of plugin.json and optional plugin.json.sig read
// during the trust-inspection pass.
type Special struct {
	Manifest      []byte
	Signature     []byte
	HasManifest   bool
	HasSignature  bool
	ManifestMode  os.FileMode
	SignatureMode os.FileMode
}

// ValidatePath checks a canonical relative POSIX path for a member. It rejects
// absolute paths, empty/./.. components, backslashes, NUL, overlong paths or
// components and duplicate separators.
func ValidatePath(name string, isDir bool) (string, error) {
	if isDir {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "" {
		return "", invalidf("empty member path")
	}
	if len(name) > MaxPathLength {
		return "", invalidf("member path too long (%d bytes): %q", len(name), name)
	}
	if strings.ContainsAny(name, "\\\x00") {
		return "", invalidf("member path contains forbidden characters: %q", name)
	}
	if strings.HasPrefix(name, "/") || filepath.IsAbs(name) {
		return "", invalidf("absolute member path: %q", name)
	}
	if name != path.Clean(name) {
		return "", invalidf("non-canonical member path: %q", name)
	}
	for _, comp := range strings.Split(name, "/") {
		if comp == "" || comp == "." || comp == ".." {
			return "", invalidf("unsafe member path component in %q", name)
		}
		if len(comp) > MaxPathComponent {
			return "", invalidf("member path component too long in %q", name)
		}
	}
	return name, nil
}

// byteTracker counts bytes consumed from the underlying file and implements
// io.ByteReader so compress/gzip does not add its own read-ahead buffer. That
// lets us detect bytes appended after the gzip member (a second stream or
// arbitrary trailing data).
type byteTracker struct {
	f   *os.File
	off int64
}

func (b *byteTracker) Read(p []byte) (int, error) {
	n, err := b.f.Read(p)
	b.off += int64(n)
	return n, err
}

func (b *byteTracker) ReadByte() (byte, error) {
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

func openBundle(bundlePath string) (*os.File, int64, error) {
	fi, err := os.Lstat(bundlePath)
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, invalidf("bundle %s is not a regular file", bundlePath)
	}
	if fi.Size() > MaxCompressedSize {
		return nil, 0, invalidf("bundle compressed size %d exceeds limit %d", fi.Size(), MaxCompressedSize)
	}
	f, err := os.OpenFile(bundlePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

// scanArchive runs visit for every archive member after validating headers and
// global limits. visit is called for regular files with a reader and for
// explicit directories with a nil reader. After tar EOF, the gzip stream must
// end cleanly and no trailing bytes may remain in the file.
func scanArchive(bundlePath string, visit func(hdr *tar.Header, name string, r io.Reader) error) error {
	f, _, err := openBundle(bundlePath)
	if err != nil {
		return err
	}
	defer f.Close()
	tracker := &byteTracker{f: f}
	gz, err := gzip.NewReader(tracker)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return invalidf("truncated or empty gzip stream: %v", err)
		}
		return invalidf("invalid gzip stream: %v", err)
	}
	gz.Multistream(false)
	defer gz.Close()
	tr := tar.NewReader(gz)

	seenFiles := map[string]bool{}
	seenAll := map[string]bool{}
	neededDir := map[string]bool{}
	var files int
	var total int64

	checkEntry := func(name string, isFile bool) error {
		for parent := path.Dir(name); parent != "." && parent != "/"; parent = path.Dir(parent) {
			if seenFiles[parent] {
				return invalidf("path %q is both a file and a directory", parent)
			}
		}
		if isFile && neededDir[name] {
			return invalidf("path %q is both a file and a directory", name)
		}
		for parent := path.Dir(name); parent != "." && parent != "/"; parent = path.Dir(parent) {
			neededDir[parent] = true
		}
		return nil
	}

	for {
		hdr, nerr := tr.Next()
		if nerr == io.EOF {
			break
		}
		if nerr != nil {
			if errors.Is(nerr, io.ErrUnexpectedEOF) || errors.Is(nerr, gzip.ErrHeader) || errors.Is(nerr, gzip.ErrChecksum) {
				return invalidf("corrupt archive: %v", nerr)
			}
			return invalidf("read archive header: %v", nerr)
		}
		if hdr == nil {
			return invalidf("archive header is nil")
		}
		if hdr.Mode&0o7000 != 0 {
			return invalidf("member %q has forbidden special mode bits %04o", hdr.Name, hdr.Mode&0o7777)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			name, perr := ValidatePath(hdr.Name, false)
			if perr != nil {
				return perr
			}
			if seenAll[name] {
				return invalidf("duplicate archive entry %q", name)
			}
			if err := checkEntry(name, true); err != nil {
				return err
			}
			seenAll[name] = true
			seenFiles[name] = true
			files++
			if files > MaxFiles {
				return invalidf("archive has more than %d files", MaxFiles)
			}
			if hdr.Size < 0 || hdr.Size > MaxSingleFileSize {
				return invalidf("file %q size %d exceeds per-file limit %d", name, hdr.Size, MaxSingleFileSize)
			}
			total += hdr.Size
			if total > MaxExtractedSize {
				return invalidf("archive extracted size exceeds limit %d", MaxExtractedSize)
			}
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm != 0o644 && perm != 0o755 {
				return invalidf("file %q has unsupported mode %04o (only 0644/0755 allowed)", name, perm)
			}
			if err := visit(hdr, name, tr); err != nil {
				return err
			}
		case tar.TypeDir:
			name, perr := ValidatePath(hdr.Name, true)
			if perr != nil {
				return perr
			}
			if seenAll[name] {
				return invalidf("duplicate archive entry %q", name)
			}
			if err := checkEntry(name, false); err != nil {
				return err
			}
			seenAll[name] = true
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm != 0o755 && perm != 0o700 {
				return invalidf("directory %q has unsupported mode %04o (only 0755/0700 allowed)", name, perm)
			}
			if hdr.Size != 0 {
				return invalidf("directory %q has non-zero size", name)
			}
			if err := visit(hdr, name, nil); err != nil {
				return err
			}
		case tar.TypeLink, tar.TypeSymlink:
			return invalidf("archive member %q is a link (not allowed)", hdr.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return invalidf("archive member %q is a special file (not allowed)", hdr.Name)
		default:
			return invalidf("archive member %q has unsupported type %d", hdr.Name, hdr.Typeflag)
		}
	}
	// tar.Reader returns EOF after the end-of-archive marker. Drain the gzip
	// member so the checksum is verified and detect extra uncompressed bytes.
	n, derr := io.Copy(io.Discard, io.LimitReader(gz, MaxExtractedSize+1))
	if derr != nil {
		return invalidf("archive gzip stream ended unexpectedly: %v", derr)
	}
	if n != 0 {
		return invalidf("archive contains %d trailing bytes after the tar end marker", n)
	}
	// Ensure the gzip member reached its end and no compressed trailing bytes
	// follow (for example a second gzip member or appended data).
	var one [1]byte
	if _, rerr := tracker.Read(one[:]); rerr != io.EOF {
		if rerr == nil {
			return invalidf("archive has trailing data after the gzip stream")
		}
		return invalidf("check trailing archive data: %v", rerr)
	}
	return nil
}

// ReadSpecial performs the safe inspection pass and returns plugin.json and
// plugin.json.sig bytes (if present). It rejects duplicate entries and any
// unsafe archive constructs before the caller verifies the manifest.
func ReadSpecial(bundlePath string) (*Special, error) {
	out := &Special{}
	err := scanArchive(bundlePath, func(hdr *tar.Header, name string, r io.Reader) error {
		if r == nil {
			return nil
		}
		switch name {
		case ManifestName, SignatureName:
			limit := int64(1 << 20)
			if name == SignatureName {
				limit = 256 << 10
			}
			if hdr.Size > limit {
				return invalidf("%s is too large (%d bytes)", name, hdr.Size)
			}
			data, rerr := io.ReadAll(io.LimitReader(r, limit+1))
			if rerr != nil {
				return invalidf("read %s: %v", name, rerr)
			}
			if int64(len(data)) != hdr.Size || int64(len(data)) > limit {
				return invalidf("%s size mismatch", name)
			}
			perm := os.FileMode(hdr.Mode) & 0o777
			if perm != 0o644 {
				return invalidf("%s must have mode 0644 (got %04o)", name, perm)
			}
			if name == ManifestName {
				out.Manifest = data
				out.HasManifest = true
				out.ManifestMode = perm
			} else {
				out.Signature = data
				out.HasSignature = true
				out.SignatureMode = perm
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !out.HasManifest {
		return nil, invalidf("archive is missing %s", ManifestName)
	}
	return out, nil
}

// Extract verifies and extracts every expected file into destDir (must exist
// and be empty/private). special holds expected plugin.json and optional
// plugin.json.sig entries; files holds manifest-listed files. Any unlisted
// member, missing file, hash/size/mode mismatch or unsafe path fails with
// ErrInvalid. Files are written 0600 with O_EXCL|O_NOFOLLOW, verified, then
// chmodded to the expected mode.
func Extract(bundlePath, destDir string, files map[string]ExpectedFile, special map[string]ExpectedFile, specialBytes map[string][]byte) error {
	if destDir == "" {
		return errors.New("archive: empty destination directory")
	}
	if fi, err := os.Lstat(destDir); err != nil {
		return err
	} else if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("archive: destination is not a directory")
	}
	expected := make(map[string]ExpectedFile, len(files)+len(special))
	for k, v := range files {
		expected[k] = v
	}
	for k, v := range special {
		expected[k] = v
	}
	seen := make(map[string]bool, len(expected))
	dirModes := map[string]os.FileMode{}
	createdDirs := map[string]bool{}

	ensureDir := func(rel string, mode os.FileMode) error {
		if rel == "" || rel == "." {
			return nil
		}
		cur := destDir
		parts := strings.Split(rel, "/")
		for i, part := range parts {
			cur = filepath.Join(cur, part)
			if createdDirs[cur] {
				continue
			}
			fi, lerr := os.Lstat(cur)
			if lerr == nil {
				if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
					return invalidf("path component %s is not a real directory", cur)
				}
				createdDirs[cur] = true
				continue
			}
			if !errors.Is(lerr, os.ErrNotExist) {
				return lerr
			}
			m := os.FileMode(0o755)
			if i == len(parts)-1 {
				if em, ok := dirModes[rel]; ok {
					m = em
				}
			}
			if merr := os.Mkdir(cur, m); merr != nil && !errors.Is(merr, os.ErrExist) {
				return merr
			}
			if cerr := os.Chmod(cur, m); cerr != nil {
				return cerr
			}
			createdDirs[cur] = true
		}
		return nil
	}

	// Pass 1: structural validation and explicit directory mode collection.
	if err := scanArchive(bundlePath, func(hdr *tar.Header, name string, r io.Reader) error {
		if r == nil {
			dirModes[name] = os.FileMode(hdr.Mode) & 0o777
			return nil
		}
		if _, ok := expected[name]; !ok {
			return invalidf("archive contains unlisted file %q", name)
		}
		return nil
	}); err != nil {
		return err
	}

	// Pass 2: extract and verify regular files.
	err := scanArchive(bundlePath, func(hdr *tar.Header, name string, r io.Reader) error {
		if r == nil {
			return ensureDir(name, dirModes[name])
		}
		exp, ok := expected[name]
		if !ok {
			return invalidf("archive contains unlisted file %q", name)
		}
		if seen[name] {
			return invalidf("duplicate archive entry %q", name)
		}
		perm := os.FileMode(hdr.Mode) & 0o777
		if perm != exp.Mode.Perm() {
			return invalidf("file %q mode %04o does not match expected %04o", name, perm, exp.Mode.Perm())
		}
		if hdr.Size != exp.Size {
			return invalidf("file %q size %d does not match expected %d", name, hdr.Size, exp.Size)
		}
		relDir := path.Dir(name)
		if relDir == "." {
			relDir = ""
		}
		if derr := ensureDir(relDir, 0o755); derr != nil {
			return derr
		}
		full := filepath.Join(destDir, filepath.FromSlash(name))
		if !strings.HasPrefix(full, destDir+string(filepath.Separator)) {
			return invalidf("file %q escapes destination", name)
		}
		f, oerr := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
		if oerr != nil {
			if errors.Is(oerr, os.ErrExist) {
				return invalidf("duplicate or pre-existing target %q", name)
			}
			return oerr
		}
		h := sha256.New()
		written, werr := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, exp.Size+1))
		if werr != nil {
			_ = f.Close()
			return werr
		}
		if written != exp.Size {
			_ = f.Close()
			return invalidf("file %q size mismatch (got %d, expected %d)", name, written, exp.Size)
		}
		if serr := f.Sync(); serr != nil {
			_ = f.Close()
			return serr
		}
		if cerr := f.Close(); cerr != nil {
			return cerr
		}
		gotHash := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(gotHash, exp.SHA256) {
			return invalidf("file %q SHA-256 mismatch (got %s, expected %s)", name, gotHash, exp.SHA256)
		}
		if sb, ok := specialBytes[name]; ok {
			disk, rerr := os.ReadFile(full)
			if rerr != nil {
				return rerr
			}
			if len(disk) != len(sb) || string(disk) != string(sb) {
				return invalidf("file %q bytes differ from verified metadata", name)
			}
		}
		if cerr := os.Chmod(full, exp.Mode.Perm()); cerr != nil {
			return cerr
		}
		seen[name] = true
		return nil
	})
	if err != nil {
		return err
	}
	for name := range expected {
		if !seen[name] {
			return invalidf("manifest-listed file %q is missing from the archive", name)
		}
	}
	// Apply explicit directory modes and fsync the tree bottom-up.
	for rel, mode := range dirModes {
		if err := ensureDir(rel, mode); err != nil {
			return err
		}
		full := filepath.Join(destDir, filepath.FromSlash(rel))
		if err := os.Chmod(full, mode); err != nil {
			return err
		}
	}
	return syncTree(destDir)
}

func syncTree(root string) error {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return invalidf("unexpected symlink in extracted tree: %s", p)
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
			return err
		}
	}
	return nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
