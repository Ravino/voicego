package hostcompat

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// Probe issue fields.
const (
	FieldLibc    = "libc"
	FieldGLIBCXX = "glibcxx"
	FieldKernel  = "kernel"
	FieldArch    = "arch"
)

// ProbeIssue records why a host field could not be determined. Selection fails
// closed when an artifact needs that field.
type ProbeIssue struct {
	Field  string   `json:"field"`
	Reason string   `json:"reason"`
	Paths  []string `json:"paths,omitempty"`
}

// OSRelease is informational distro metadata from /etc/os-release. It never
// participates in artifact selection.
type OSRelease struct {
	ID         string `json:"id,omitempty"`
	VersionID  string `json:"version_id,omitempty"`
	PrettyName string `json:"pretty_name,omitempty"`
}

// HostProfile is the probed local host contract used for artifact selection.
type HostProfile struct {
	OS          string                `json:"os"`
	Arch        string                `json:"arch"`
	LibcType    string                `json:"libc_type"`
	LibcVersion string                `json:"libc_version,omitempty"`
	GLIBCXXMax  string                `json:"glibcxx_max,omitempty"`
	Kernel      string                `json:"kernel,omitempty"`
	Distro      *OSRelease            `json:"distro,omitempty"`
	Issues      []ProbeIssue          `json:"issues,omitempty"`
	Unresolved  map[string]ProbeIssue `json:"-"`
}

// Describe returns a compact one-line human-readable profile.
func (p HostProfile) Describe() string {
	var b strings.Builder
	if p.OS != "" {
		b.WriteString(p.OS)
	} else {
		b.WriteString("unknown-os")
	}
	b.WriteByte('/')
	if p.Arch != "" {
		b.WriteString(p.Arch)
	} else {
		b.WriteString("unknown-arch")
	}
	b.WriteString(", libc ")
	if p.LibcType == "" || p.LibcType == "unknown" {
		b.WriteString("unknown")
	} else {
		b.WriteString(p.LibcType)
		if p.LibcVersion != "" {
			b.WriteByte(' ')
			b.WriteString(p.LibcVersion)
		}
	}
	b.WriteString(", glibcxx ")
	if p.GLIBCXXMax == "" {
		b.WriteString("unknown")
	} else {
		b.WriteString(p.GLIBCXXMax)
	}
	b.WriteString(", kernel ")
	if p.Kernel == "" {
		b.WriteString("unknown")
	} else {
		b.WriteString(p.Kernel)
	}
	return b.String()
}

// UnsupportedHostError reports an unsupported OS/architecture.
type UnsupportedHostError struct {
	OS   string
	Arch string
	Msg  string
}

func (e *UnsupportedHostError) Error() string { return e.Msg }

// Options controls a probe. Empty fields use production defaults; Root
// prefixes all candidate filesystem paths and is used by fixture tests.
type Options struct {
	Root          string
	GOOS          string
	GOARCH        string
	KernelRelease string
	OSReleasePath string
	// LibcPaths, GLIBCXXPaths and MuslDirs override the default candidate
	// lists when non-nil (tests/fixtures).
	LibcPaths    []string
	GLIBCXXPaths []string
	MuslDirs     []string
}

var (
	defaultMu    sync.Mutex
	defaultProbe *HostProfile
	defaultErr   error
	defaultOnce  sync.Once
)

// Probe returns the cached production host profile. The probe only reads
// local files, parses ELF with debug/elf and calls uname(2); it never invokes
// external tools or cgo.
func Probe() (*HostProfile, error) {
	defaultOnce.Do(func() {
		defaultProbe, defaultErr = probe(Options{}, false)
	})
	if defaultErr != nil {
		return nil, defaultErr
	}
	cp := *defaultProbe
	cp.Issues = append([]ProbeIssue(nil), defaultProbe.Issues...)
	return &cp, nil
}

// ProbeWithOptions runs an uncached probe against injected roots/paths. It is
// intended for tests and fixture harnesses, not as a production override.
func ProbeWithOptions(opts Options) (*HostProfile, error) {
	return probe(opts, true)
}

func probe(opts Options, injected bool) (*HostProfile, error) {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	if goos != "linux" {
		return nil, &UnsupportedHostError{OS: goos, Arch: goarch, Msg: fmt.Sprintf("unsupported host OS %q (only linux is supported)", goos)}
	}
	if goarch != "amd64" && goarch != "arm64" {
		return nil, &UnsupportedHostError{OS: goos, Arch: goarch, Msg: fmt.Sprintf("unsupported host architecture %q (only amd64 and arm64 are supported)", goarch)}
	}
	root := opts.Root
	if injected && root == "" {
		// An empty Root means the production filesystem root "/", not the
		// process working directory. Using "." here would reject stock
		// absolute symlinks (for example /lib/.../libc.so.6 ->
		// /usr/lib/...) in the probe-root containment check.
		root = string(filepath.Separator)
	}
	multi := "x86_64-linux-gnu"
	if goarch == "arm64" {
		multi = "aarch64-linux-gnu"
	}
	profile := &HostProfile{OS: goos, Arch: goarch, LibcType: "unknown", Unresolved: map[string]ProbeIssue{}}

	libcPaths := opts.LibcPaths
	if libcPaths == nil {
		libcPaths = []string{
			"/lib/" + multi + "/libc.so.6",
			"/usr/lib/" + multi + "/libc.so.6",
			"/lib64/libc.so.6",
			"/usr/lib64/libc.so.6",
			"/usr/lib/libc.so.6",
			"/lib/libc.so.6",
		}
	}
	libcInfo, issues := probeLibcCandidates(root, libcPaths, goarch)
	if libcInfo.Type != "" {
		profile.LibcType = libcInfo.Type
		profile.LibcVersion = libcInfo.Version
	} else {
		muslDirs := opts.MuslDirs
		if muslDirs == nil {
			muslDirs = []string{"/lib", "/usr/lib", "/lib/" + multi, "/usr/lib/" + multi, "/lib64", "/usr/lib64"}
		}
		if path, found := findMusl(root, muslDirs); found {
			profile.LibcType = "musl"
			_ = path // musl has no glibc-style version banner; version stays unknown
		} else {
			reason := "no parseable libc.so.6 found"
			if len(issues) > 0 {
				reason = strings.Join(issues, "; ")
			}
			issue := ProbeIssue{Field: FieldLibc, Reason: reason, Paths: prefixedPaths(root, libcPaths)}
			profile.Unresolved[FieldLibc] = issue
			profile.Issues = append(profile.Issues, issue)
		}
	}

	if profile.LibcType == "glibc" {
		glibcxxPaths := opts.GLIBCXXPaths
		if glibcxxPaths == nil {
			glibcxxPaths = []string{
				"/usr/lib/" + multi + "/libstdc++.so.6",
				"/lib/" + multi + "/libstdc++.so.6",
				"/usr/lib64/libstdc++.so.6",
				"/lib64/libstdc++.so.6",
				"/usr/lib/libstdc++.so.6",
				"/lib/libstdc++.so.6",
			}
		}
		version, gxIssues := probeGLIBCXXCandidates(root, glibcxxPaths, goarch)
		if version != "" {
			profile.GLIBCXXMax = version
		} else {
			reason := "libstdc++.so.6 not found or has no GLIBCXX version definitions"
			if len(gxIssues) > 0 {
				reason = strings.Join(gxIssues, "; ")
			}
			issue := ProbeIssue{Field: FieldGLIBCXX, Reason: reason, Paths: prefixedPaths(root, glibcxxPaths)}
			profile.Unresolved[FieldGLIBCXX] = issue
			profile.Issues = append(profile.Issues, issue)
		}
	}

	kernel := opts.KernelRelease
	if kernel == "" {
		var uts syscall.Utsname
		if err := syscall.Uname(&uts); err != nil {
			issue := ProbeIssue{Field: FieldKernel, Reason: fmt.Sprintf("uname failed: %v", err)}
			profile.Unresolved[FieldKernel] = issue
			profile.Issues = append(profile.Issues, issue)
		} else {
			kernel = utsRelease(uts)
		}
	}
	if kernel != "" {
		if kv, err := parseKernelRelease(kernel); err == nil {
			profile.Kernel = kv.String()
		} else {
			issue := ProbeIssue{Field: FieldKernel, Reason: err.Error()}
			profile.Unresolved[FieldKernel] = issue
			profile.Issues = append(profile.Issues, issue)
		}
	}

	osrPath := opts.OSReleasePath
	if osrPath == "" {
		osrPath = "/etc/os-release"
	}
	if root != "" && root != "." {
		osrPath = filepath.Join(root, strings.TrimPrefix(osrPath, "/"))
	}
	if distro, err := readOSRelease(osrPath); err == nil {
		profile.Distro = distro
	}
	return profile, nil
}

func prefixedPaths(root string, paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, resolveRooted(root, p))
	}
	return out
}

func resolveRooted(root, p string) string {
	if root == "" || root == "." {
		return filepath.Clean(p)
	}
	return filepath.Join(root, strings.TrimPrefix(p, string(filepath.Separator)))
}

type libcInfo struct {
	Type    string
	Version string
}

func probeLibcCandidates(root string, paths []string, arch string) (libcInfo, []string) {
	var issues []string
	for _, cand := range paths {
		path := resolveRooted(root, cand)
		info, err := probeLibcCandidate(path, root, arch)
		if err == nil {
			return info, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			issues = append(issues, fmt.Sprintf("%s: %v", path, err))
		}
	}
	return libcInfo{}, issues
}

// probeLibcCandidate resolves a trusted system candidate path (stock
// Debian/Ubuntu ship libc.so.6 as a relative symlink) before opening the
// final regular file with O_NOFOLLOW and reading from that descriptor.
func probeLibcCandidate(path, root, goarch string) (libcInfo, error) {
	resolved, err := resolveTrustedCandidate(path, root)
	if err != nil {
		return libcInfo{}, err
	}
	return probeLibcFileResolved(path, resolved, goarch)
}

func probeGLIBCXXCandidates(root string, paths []string, arch string) (string, []string) {
	var issues []string
	for _, cand := range paths {
		path := resolveRooted(root, cand)
		v, err := probeGLIBCXXCandidate(path, root, arch)
		if err == nil {
			return v, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			issues = append(issues, fmt.Sprintf("%s: %v", path, err))
		}
	}
	return "", issues
}

// probeGLIBCXXCandidate resolves a trusted system candidate path (stock
// Debian/Ubuntu ship libstdc++.so.6 as a relative symlink) before opening the
// final regular file with O_NOFOLLOW and reading from that descriptor.
func probeGLIBCXXCandidate(path, root, goarch string) (string, error) {
	resolved, err := resolveTrustedCandidate(path, root)
	if err != nil {
		return "", err
	}
	_, f, err := openELFResolved(resolved, goarch)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return glibcxxMaxVersion(f)
}

func resolveTrustedCandidate(path, root string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if root != "" {
		absRoot, rerr := filepath.Abs(root)
		absResolved, aerr := filepath.Abs(resolved)
		if rerr != nil || aerr != nil {
			return "", fmt.Errorf("resolve candidate root: %v", err)
		}
		rel, rerr := filepath.Rel(absRoot, absResolved)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("symlink target %s escapes probe root %s", resolved, root)
		}
	}
	return resolved, nil
}

// ProbeLibcFile parses one libc.so.6 candidate and validates its ELF machine.
// Symlinks are rejected; system candidate probing resolves trusted distribution
// symlinks separately. A glibc banner is preferred; maximum GLIBC_2.N version
// definitions are the fallback. Musl files are identified by their path if no
// glibc markers exist.
func ProbeLibcFile(path, goarch string) (libcInfo, error) {
	data, f, err := openELF(path, goarch)
	if err != nil {
		return libcInfo{}, err
	}
	defer f.Close()
	return parseLibcELF(data, f, path)
}

func probeLibcFileResolved(originalPath, resolvedPath, goarch string) (libcInfo, error) {
	data, f, err := openELFResolved(resolvedPath, goarch)
	if err != nil {
		return libcInfo{}, err
	}
	defer f.Close()
	return parseLibcELF(data, f, originalPath)
}

func parseLibcELF(data []byte, f *elf.File, path string) (libcInfo, error) {
	if banner := glibcBannerVersion(data); banner != "" {
		return libcInfo{Type: "glibc", Version: banner}, nil
	}
	names, err := versionDefs(f)
	if err == nil {
		var best Version
		bestStr := ""
		for _, name := range names {
			if !strings.HasPrefix(name, "GLIBC_") {
				continue
			}
			v, perr := ParseVersion(strings.TrimPrefix(name, "GLIBC_"))
			if perr != nil {
				continue
			}
			if bestStr == "" || CompareVersions(v, best) > 0 {
				best, bestStr = v, v.String()
			}
		}
		if bestStr != "" {
			return libcInfo{Type: "glibc", Version: bestStr}, nil
		}
	}
	if strings.Contains(filepath.Base(path), "ld-musl") {
		return libcInfo{Type: "musl"}, nil
	}
	return libcInfo{}, fmt.Errorf("no GNU C Library banner or GLIBC version definitions")
}

// ProbeGLIBCXXFile parses the maximum GLIBCXX_3.4.N version definition in an
// explicitly supplied libstdc++.so.6 ELF path. Symlinks are rejected; system
// candidate probing resolves trusted distribution symlinks separately.
func ProbeGLIBCXXFile(path, goarch string) (string, error) {
	_, f, err := openELF(path, goarch)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return glibcxxMaxVersion(f)
}

func glibcxxMaxVersion(f *elf.File) (string, error) {
	names, err := versionDefs(f)
	if err != nil {
		return "", err
	}
	var best Version
	bestStr := ""
	re := regexp.MustCompile(`^GLIBCXX_([0-9]+(?:\.[0-9]+){1,2})$`)
	for _, name := range names {
		m := re.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		v, perr := ParseVersion(m[1])
		if perr != nil {
			continue
		}
		if bestStr == "" || CompareVersions(v, best) > 0 {
			best, bestStr = v, v.String()
		}
	}
	if bestStr == "" {
		return "", fmt.Errorf("no GLIBCXX_3.4.N version definitions")
	}
	return bestStr, nil
}

func openELF(path, goarch string) ([]byte, *elf.File, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("not a regular file")
	}
	return openELFResolved(path, goarch)
}

// openELFResolved opens a resolved regular file without following a final
// symlink, validates the descriptor metadata and reads bounded content from
// that same descriptor.
func openELFResolved(path, goarch string) ([]byte, *elf.File, error) {
	fh, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("not a regular file")
		}
		return nil, nil, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("not a regular file")
	}
	if fi.Size() <= 0 || fi.Size() > 256<<20 {
		return nil, nil, fmt.Errorf("unreasonable ELF size %d", fi.Size())
	}
	data, err := io.ReadAll(io.LimitReader(fh, (256<<20)+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) != fi.Size() || len(data) == 0 || len(data) > 256<<20 {
		return nil, nil, fmt.Errorf("ELF changed while reading")
	}
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid ELF: %v", err)
	}
	want := elf.EM_X86_64
	if goarch == "arm64" {
		want = elf.EM_AARCH64
	}
	if f.Machine != want {
		_ = f.Close()
		return nil, nil, fmt.Errorf("ELF machine %v does not match host architecture %s", f.Machine, goarch)
	}
	return data, f, nil
}

var glibcBannerRE = regexp.MustCompile(`GNU C Library[^\x00\n]{0,240}?release version ([0-9]+(?:\.[0-9]+){1,3})`)

func glibcBannerVersion(data []byte) string {
	if m := glibcBannerRE.FindSubmatch(data); m != nil {
		if v, err := ParseVersion(string(m[1])); err == nil {
			return v.String()
		}
	}
	return ""
}

// versionDefs parses SHT_GNU_verdef (.gnu.version_d) using the linked string
// table and returns all version definition names.
func versionDefs(f *elf.File) ([]string, error) {
	sec := f.Section(".gnu.version_d")
	if sec == nil {
		return nil, fmt.Errorf("ELF has no .gnu.version_d section")
	}
	data, err := sec.Data()
	if err != nil {
		return nil, fmt.Errorf("read .gnu.version_d: %v", err)
	}
	if sec.Link == 0 || int(sec.Link) >= len(f.Sections) {
		return nil, fmt.Errorf(".gnu.version_d has no linked string table")
	}
	strData, err := f.Sections[sec.Link].Data()
	if err != nil {
		return nil, fmt.Errorf("read version string table: %v", err)
	}
	bo := f.ByteOrder
	if bo != binary.LittleEndian && bo != binary.BigEndian {
		bo = binary.LittleEndian
	}
	var names []string
	off := 0
	for i := 0; i < 100000; i++ {
		if off < 0 || off+20 > len(data) {
			return nil, fmt.Errorf("truncated .gnu.version_d")
		}
		ver := bo.Uint16(data[off:])
		if ver != 1 {
			return nil, fmt.Errorf("unsupported verdef version %d", ver)
		}
		cnt := int(bo.Uint16(data[off+6:]))
		aux := int(bo.Uint32(data[off+12:]))
		next := int(bo.Uint32(data[off+16:]))
		if aux <= 0 || off+aux > len(data) {
			return nil, fmt.Errorf("invalid verdef aux offset")
		}
		aoff := off + aux
		for j := 0; j < cnt; j++ {
			if aoff < 0 || aoff+8 > len(data) {
				return nil, fmt.Errorf("truncated verdef aux")
			}
			noff := int(bo.Uint32(data[aoff:]))
			anext := int(bo.Uint32(data[aoff+4:]))
			if noff >= 0 && noff < len(strData) {
				end := bytes.IndexByte(strData[noff:], 0)
				if end < 0 {
					end = len(strData) - noff
				}
				if end > 0 {
					names = append(names, string(strData[noff:noff+end]))
				}
			}
			if anext <= 0 {
				break
			}
			aoff += anext
		}
		if next == 0 {
			break
		}
		if next < 0 || off+next <= off {
			return nil, fmt.Errorf("invalid verdef next offset")
		}
		off += next
	}
	return names, nil
}

func findMusl(root string, dirs []string) (string, bool) {
	for _, d := range dirs {
		pattern := filepath.Join(resolveRooted(root, d), "ld-musl-*.so.1")
		matches, err := filepath.Glob(pattern)
		if err == nil && len(matches) > 0 {
			return matches[0], true
		}
	}
	return "", false
}

func parseKernelRelease(raw string) (Version, error) {
	s := strings.TrimSpace(raw)
	end := 0
	for end < len(s) {
		c := s[end]
		if (c >= '0' && c <= '9') || c == '.' {
			end++
			continue
		}
		break
	}
	base := strings.TrimRight(s[:end], ".")
	parts := strings.Split(base, ".")
	if len(parts) < 2 {
		return nil, fmt.Errorf("kernel release %q has no major.minor version", raw)
	}
	if len(parts) > 3 {
		parts = parts[:3]
	}
	for i, p := range parts {
		if p == "" {
			return nil, fmt.Errorf("kernel release %q has an empty component", raw)
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("kernel release %q is invalid", raw)
		}
		parts[i] = strconv.Itoa(n)
	}
	return ParseVersion(strings.Join(parts, "."))
}

func utsRelease(uts syscall.Utsname) string {
	var b []byte
	for _, c := range uts.Release {
		if c == 0 {
			break
		}
		b = append(b, byte(c))
	}
	return string(b)
}

func readOSRelease(path string) (*OSRelease, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > 1<<20 {
		return nil, fmt.Errorf("os-release too large")
	}
	out := &OSRelease{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			out.ID = v
		case "VERSION_ID":
			out.VersionID = v
		case "PRETTY_NAME":
			out.PrettyName = v
		}
	}
	return out, nil
}
