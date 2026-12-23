package hostcompat

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testELF builds a minimal little-endian ELF64 with optional banner and
// .gnu.version_d definitions. It is a fixture for the pure-Go parser.
func testELF(t *testing.T, arch string, banner string, versions ...string) []byte {
	t.Helper()
	machine := uint16(62) // EM_X86_64
	if arch == "arm64" {
		machine = 183
	}
	strtab := []byte{0}
	addStr := func(s string) uint32 {
		off := uint32(len(strtab))
		strtab = append(strtab, []byte(s)...)
		strtab = append(strtab, 0)
		return off
	}
	addStr("")
	var verdef []byte
	if len(versions) > 0 {
		offs := make([]uint32, len(versions))
		for i, v := range versions {
			offs[i] = addStr(v)
		}
		entrySize := 20 + 8
		for i, off := range offs {
			next := uint32(0)
			if i+1 < len(offs) {
				next = uint32(entrySize)
			}
			e := make([]byte, entrySize)
			binary.LittleEndian.PutUint16(e[0:], 1)
			binary.LittleEndian.PutUint16(e[2:], 0)
			binary.LittleEndian.PutUint16(e[4:], uint16(i+1))
			binary.LittleEndian.PutUint16(e[6:], 1)
			binary.LittleEndian.PutUint32(e[8:], 0)
			binary.LittleEndian.PutUint32(e[12:], 20)
			binary.LittleEndian.PutUint32(e[16:], next)
			binary.LittleEndian.PutUint32(e[20:], off)
			binary.LittleEndian.PutUint32(e[24:], 0)
			verdef = append(verdef, e...)
		}
	}
	shstr := []byte{0}
	addSh := func(s string) uint32 {
		off := uint32(len(shstr))
		shstr = append(shstr, []byte(s)...)
		shstr = append(shstr, 0)
		return off
	}
	nVer := addSh(".gnu.version_d")
	nDyn := addSh(".dynstr")
	nSh := addSh(".shstrtab")
	const ehsize = 64
	const shentsize = 64
	nSections := uint16(4)
	off := uint64(ehsize)
	verOff := off
	off += uint64(len(verdef))
	dynOff := off
	off += uint64(len(strtab))
	shstrOff := off
	off += uint64(len(shstr))
	if rem := off % 8; rem != 0 {
		off += 8 - rem
	}
	shoff := off
	body := make([]byte, 0, int(shoff)+int(nSections)*shentsize+len(banner))
	hdr := make([]byte, ehsize)
	copy(hdr, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0})
	binary.LittleEndian.PutUint16(hdr[16:], 3) // ET_DYN
	binary.LittleEndian.PutUint16(hdr[18:], machine)
	binary.LittleEndian.PutUint32(hdr[20:], 1)
	binary.LittleEndian.PutUint64(hdr[40:], shoff)
	binary.LittleEndian.PutUint16(hdr[52:], ehsize)
	binary.LittleEndian.PutUint16(hdr[54:], 56)
	binary.LittleEndian.PutUint16(hdr[58:], shentsize)
	binary.LittleEndian.PutUint16(hdr[60:], nSections)
	binary.LittleEndian.PutUint16(hdr[62:], 3)
	body = append(body, hdr...)
	body = append(body, verdef...)
	body = append(body, strtab...)
	body = append(body, shstr...)
	for uint64(len(body)) < shoff {
		body = append(body, 0)
	}
	addSection := func(name uint32, typ uint32, secOff, size uint64, link uint32) {
		sh := make([]byte, shentsize)
		binary.LittleEndian.PutUint32(sh[0:], name)
		binary.LittleEndian.PutUint32(sh[4:], typ)
		binary.LittleEndian.PutUint64(sh[24:], secOff)
		binary.LittleEndian.PutUint64(sh[32:], size)
		binary.LittleEndian.PutUint32(sh[40:], link)
		binary.LittleEndian.PutUint64(sh[48:], 1)
		body = append(body, sh...)
	}
	addSection(0, 0, 0, 0, 0)
	addSection(nVer, 0x6ffffffd, verOff, uint64(len(verdef)), 2)
	addSection(nDyn, 3, dynOff, uint64(len(strtab)), 0)
	addSection(nSh, 3, shstrOff, uint64(len(shstr)), 0)
	body = append(body, []byte(banner)...)
	return body
}

func writeFixture(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProbeWithOptionsFixture(t *testing.T) {
	root := t.TempDir()
	libc := testELF(t, "amd64", "GNU C Library (Debian GLIBC 2.36-9) release version 2.36.")
	libstc := testELF(t, "amd64", "", "GLIBCXX_3.4.21", "GLIBCXX_3.4.30", "CXXABI_1.3")
	writeFixture(t, root, "lib/x86_64-linux-gnu/libc.so.6", libc)
	writeFixture(t, root, "lib/x86_64-linux-gnu/libstdc++.so.6", libstc)
	writeFixture(t, root, "etc/os-release", []byte("ID=debian\nVERSION_ID=12\nPRETTY_NAME=\"Debian 12\"\n"))
	p, err := ProbeWithOptions(Options{
		Root: root, GOOS: "linux", GOARCH: "amd64", KernelRelease: "6.6.12-amd64",
		LibcPaths:     []string{"/lib/x86_64-linux-gnu/libc.so.6"},
		GLIBCXXPaths:  []string{"/lib/x86_64-linux-gnu/libstdc++.so.6"},
		OSReleasePath: "/etc/os-release",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.LibcType != "glibc" || p.LibcVersion != "2.36" {
		t.Fatalf("libc = %q %q", p.LibcType, p.LibcVersion)
	}
	if p.GLIBCXXMax != "3.4.30" {
		t.Fatalf("glibcxx = %q", p.GLIBCXXMax)
	}
	if p.Kernel != "6.6.12" {
		t.Fatalf("kernel = %q", p.Kernel)
	}
	if p.Distro == nil || p.Distro.ID != "debian" || p.Distro.VersionID != "12" {
		t.Fatalf("distro = %+v", p.Distro)
	}
	desc := p.Describe()
	if !strings.Contains(desc, "glibc 2.36") || !strings.Contains(desc, "glibcxx 3.4.30") || !strings.Contains(desc, "kernel 6.6.12") {
		t.Fatalf("Describe = %q", desc)
	}
}

func TestProbeGLIBCXXFromVersionDefs(t *testing.T) {
	root := t.TempDir()
	// Banner-less libc with GLIBC_2.31 definition only.
	writeFixture(t, root, "libc.so.6", testELF(t, "amd64", "", "GLIBC_2.17", "GLIBC_2.31"))
	writeFixture(t, root, "libstdc++.so.6", testELF(t, "amd64", "", "GLIBCXX_3.4", "GLIBCXX_3.4.29"))
	p, err := ProbeWithOptions(Options{
		Root: root, GOARCH: "amd64", KernelRelease: "5.10.0",
		LibcPaths: []string{"libc.so.6"}, GLIBCXXPaths: []string{"libstdc++.so.6"},
		OSReleasePath: "missing-os-release",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.LibcVersion != "2.31" || p.GLIBCXXMax != "3.4.29" {
		t.Fatalf("unexpected profile: %+v", p)
	}
	if p.Distro != nil {
		t.Fatalf("expected no distro, got %+v", p.Distro)
	}
}

func TestProbeGLIBCXXFollowsTrustedCandidateSymlink(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "lib/x86_64-linux-gnu/libc.so.6", testELF(t, "amd64", "GNU C Library release version 2.36"))
	writeFixture(t, root, "lib/x86_64-linux-gnu/libstdc++.so.6.0.30", testELF(t, "amd64", "", "GLIBCXX_3.4", "GLIBCXX_3.4.30"))
	link := filepath.Join(root, "lib/x86_64-linux-gnu/libstdc++.so.6")
	if err := os.Symlink("libstdc++.so.6.0.30", link); err != nil {
		t.Fatal(err)
	}
	if got, err := ProbeGLIBCXXFile(link, "amd64"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("direct symlink probe = %q, %v", got, err)
	}
	p, err := ProbeWithOptions(Options{
		Root: root, GOOS: "linux", GOARCH: "amd64", KernelRelease: "6.6.12",
		LibcPaths: []string{"/lib/x86_64-linux-gnu/libc.so.6"}, GLIBCXXPaths: []string{"/lib/x86_64-linux-gnu/libstdc++.so.6"},
		OSReleasePath: "missing",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.GLIBCXXMax != "3.4.30" {
		t.Fatalf("glibcxx = %q, issues = %+v", p.GLIBCXXMax, p.Issues)
	}
}

func TestProbeLibcFollowsTrustedCandidateSymlinkChain(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "usr/lib/x86_64-linux-gnu/libc-2.31.so", testELF(t, "amd64", "GNU C Library (Debian GLIBC 2.31-13) release version 2.31"))
	writeFixture(t, root, "usr/lib/x86_64-linux-gnu/libstdc++.so.6.0.30", testELF(t, "amd64", "", "GLIBCXX_3.4", "GLIBCXX_3.4.30"))
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "lib/x86_64-linux-gnu")
	if err := os.Symlink("libc-2.31.so", filepath.Join(dir, "libc.so.6.real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("libc.so.6.real", filepath.Join(dir, "libc.so.6")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("libstdc++.so.6.0.30", filepath.Join(dir, "libstdc++.so.6")); err != nil {
		t.Fatal(err)
	}
	libcLink := filepath.Join(dir, "libc.so.6")
	if got, err := ProbeLibcFile(libcLink, "amd64"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("direct symlink probe = %q, %v", got, err)
	}
	p, err := ProbeWithOptions(Options{
		Root: root, GOOS: "linux", GOARCH: "amd64", KernelRelease: "6.6.12",
		LibcPaths:     []string{"/lib/x86_64-linux-gnu/libc.so.6"},
		GLIBCXXPaths:  []string{"/lib/x86_64-linux-gnu/libstdc++.so.6"},
		OSReleasePath: "missing",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.LibcType != "glibc" || p.LibcVersion != "2.31" {
		t.Fatalf("libc = %q %q, issues = %+v", p.LibcType, p.LibcVersion, p.Issues)
	}
	if p.GLIBCXXMax != "3.4.30" {
		t.Fatalf("glibcxx = %q, issues = %+v", p.GLIBCXXMax, p.Issues)
	}
}

func TestProbeEmptyRootAllowsStockAbsoluteSymlinks(t *testing.T) {
	// With an empty Root the probe must treat the host filesystem root as
	// "/", not the process working directory. Stock distributions ship
	// /lib/<triple>/libc.so.6 as a symlink into /usr/lib/<triple>/; the
	// resolved target must not be rejected as escaping a "." root.
	base := t.TempDir()
	dir := filepath.Join(base, "lib", "x86_64-linux-gnu")
	writeFixture(t, base, "lib/x86_64-linux-gnu/libc.so.6.real", testELF(t, "amd64", "GNU C Library release version 2.36"))
	writeFixture(t, base, "lib/x86_64-linux-gnu/libstdc++.so.6.0.30", testELF(t, "amd64", "", "GLIBCXX_3.4", "GLIBCXX_3.4.30"))
	if err := os.Symlink(filepath.Join(base, "lib/x86_64-linux-gnu/libc.so.6.real"), filepath.Join(dir, "libc.so.6")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "lib/x86_64-linux-gnu/libstdc++.so.6.0.30"), filepath.Join(dir, "libstdc++.so.6")); err != nil {
		t.Fatal(err)
	}
	p, err := ProbeWithOptions(Options{
		GOOS: "linux", GOARCH: "amd64", KernelRelease: "6.6.12",
		LibcPaths:     []string{filepath.Join(dir, "libc.so.6")},
		GLIBCXXPaths:  []string{filepath.Join(dir, "libstdc++.so.6")},
		MuslDirs:      []string{filepath.Join(base, "none")},
		OSReleasePath: filepath.Join(base, "missing"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.LibcType != "glibc" || p.LibcVersion != "2.36" {
		t.Fatalf("libc = %q %q, issues = %+v", p.LibcType, p.LibcVersion, p.Issues)
	}
	if p.GLIBCXXMax != "3.4.30" {
		t.Fatalf("glibcxx = %q, issues = %+v", p.GLIBCXXMax, p.Issues)
	}
}

func TestProbeLibcRejectsUnsafeSymlinkTargets(t *testing.T) {
	const rel = "lib/x86_64-linux-gnu/libc.so.6"
	probe := func(t *testing.T, root string) *HostProfile {
		t.Helper()
		p, err := ProbeWithOptions(Options{
			Root: root, GOOS: "linux", GOARCH: "amd64", KernelRelease: "6.6.12",
			LibcPaths: []string{"/" + rel}, MuslDirs: []string{"none"}, OSReleasePath: "missing",
		})
		if err != nil {
			t.Fatal(err)
		}
		if p.LibcType != "unknown" {
			t.Fatalf("libc = %q %q", p.LibcType, p.LibcVersion)
		}
		return p
	}

	t.Run("escapes root", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		real := writeFixture(t, outside, "libc.so.6", testELF(t, "amd64", "GNU C Library release version 2.31"))
		link := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		p := probe(t, root)
		issue, ok := p.Unresolved[FieldLibc]
		if !ok || !strings.Contains(issue.Reason, "escapes probe root") {
			t.Fatalf("missing escape issue: %+v", p.Issues)
		}
	})

	t.Run("symlink loop", func(t *testing.T) {
		root := t.TempDir()
		link := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("libc.so.6", link); err != nil {
			t.Fatal(err)
		}
		p := probe(t, root)
		issue, ok := p.Unresolved[FieldLibc]
		if !ok || !strings.Contains(issue.Reason, "too many links") {
			t.Fatalf("missing loop issue: %+v", p.Issues)
		}
	})

	t.Run("oversized target", func(t *testing.T) {
		root := t.TempDir()
		real := writeFixture(t, root, "lib/x86_64-linux-gnu/libc-2.31.so", []byte{0})
		if err := os.Truncate(real, (256<<20)+1); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("libc-2.31.so", filepath.Join(root, rel)); err != nil {
			t.Fatal(err)
		}
		p := probe(t, root)
		issue, ok := p.Unresolved[FieldLibc]
		if !ok || !strings.Contains(issue.Reason, "unreasonable ELF size") {
			t.Fatalf("missing size issue: %+v", p.Issues)
		}
	})
}

func TestProbeMissingFieldsAreIssues(t *testing.T) {
	root := t.TempDir()
	p, err := ProbeWithOptions(Options{Root: root, KernelRelease: "not-a-kernel", LibcPaths: []string{"nope.so"}, MuslDirs: []string{"none"}, OSReleasePath: "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if p.LibcType != "unknown" || p.LibcVersion != "" || p.Kernel != "" || p.GLIBCXXMax != "" {
		t.Fatalf("profile = %+v", p)
	}
	if err := p.Unresolved[FieldLibc]; err.Field != FieldLibc {
		t.Fatalf("missing libc issue: %+v", p.Unresolved)
	}
	if p.Unresolved[FieldKernel].Field != FieldKernel {
		t.Fatalf("missing kernel issue: %+v", p.Unresolved)
	}
	if !strings.Contains(p.Describe(), "libc unknown") || !strings.Contains(p.Describe(), "kernel unknown") {
		t.Fatalf("Describe = %q", p.Describe())
	}
}

func TestProbeMuslDetection(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, root, "lib/ld-musl-x86_64.so.1", []byte("musl"))
	p, err := ProbeWithOptions(Options{Root: root, KernelRelease: "6.1.0", LibcPaths: []string{"none.so"}, MuslDirs: []string{"/lib"}, OSReleasePath: "missing"})
	if err != nil {
		t.Fatal(err)
	}
	if p.LibcType != "musl" || p.LibcVersion != "" {
		t.Fatalf("profile = %+v", p)
	}
	if _, bad := p.Unresolved[FieldLibc]; bad {
		t.Fatalf("musl probe should not record missing libc issue")
	}
}

func TestProbeRejectsSymlinkAndWrongArch(t *testing.T) {
	root := t.TempDir()
	real := writeFixture(t, root, "real.so", testELF(t, "amd64", "GNU C Library release version 2.36"))
	link := filepath.Join(root, "link.so")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ProbeLibcFile(link, "amd64"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlink error = %v", err)
	}
	if _, err := ProbeGLIBCXXFile(link, "amd64"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("glibcxx symlink error = %v", err)
	}
	wrong := writeFixture(t, root, "arm.so", testELF(t, "arm64", "GNU C Library release version 2.36"))
	if _, err := ProbeLibcFile(wrong, "amd64"); err == nil || !strings.Contains(err.Error(), "does not match host architecture") {
		t.Fatalf("arch error = %v", err)
	}
	if _, err := ProbeWithOptions(Options{GOOS: "darwin", GOARCH: "amd64"}); err == nil {
		t.Fatal("expected unsupported OS error")
	} else {
		var ue *UnsupportedHostError
		if !errors.As(err, &ue) {
			t.Fatalf("error type = %T", err)
		}
	}
	if _, err := ProbeWithOptions(Options{GOOS: "linux", GOARCH: "386"}); err == nil {
		t.Fatal("expected unsupported arch error")
	}
}

func TestParseHostRequirements(t *testing.T) {
	valid := []string{
		`{"os":"any","arch":"any"}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"glibc","min_version":"2.31"},"kernel_min":"5.10","bundled_libs":["libpiper.so"]}`,
		`{"os":"linux","arch":"arm64","glibcxx_max":"3.4.29","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.36"},"kernel_min":"6.1.0"}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"musl","min_version":"1.2"}}`,
	}
	for _, raw := range valid {
		if _, err := ParseHostRequirements([]byte(raw)); err != nil {
			t.Errorf("valid %s: %v", raw, err)
		}
	}
	// Duplicate bundled_libs key is rejected by strict? ensure semantic rejection.
	valid[1] = `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["libpiper.so"],"libc":{"type":"glibc","min_version":"2.31"},"kernel_min":"5.10"}`
	if _, err := ParseHostRequirements([]byte(valid[1])); err != nil {
		t.Errorf("valid native: %v", err)
	}
	invalid := []string{
		``,
		`{}`,
		`{"os":"any","arch":"any","libc":{"type":"glibc","min_version":"2.31"}}`,
		`{"os":"linux","arch":"any","glibcxx_max":null,"bundled_libs":[]}`,
		`{"os":"linux","arch":"amd64","bundled_libs":[]}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":"3.4.29","bundled_libs":[],"extra":true}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":"3.4.29","bundled_libs":[]} trailing`,
		`{"os":"windows","arch":"amd64","glibcxx_max":null,"bundled_libs":[]}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":"bad","bundled_libs":[]}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"glibc","min_version":"2"}}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"uclibc","min_version":"1.0"}}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"kernel_min":"x"}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["libc.so.6"]}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["../evil.so"]}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":["libx.so","libx.so"]}`,
		`{"os":"linux","arch":"amd64","glibcxx_max":"3.4.29","bundled_libs":[],"libc":{"type":"musl","min_version":"1.2"}}`,
	}
	for _, raw := range invalid {
		_, err := ParseHostRequirements([]byte(raw))
		if err == nil {
			t.Errorf("expected error for %s", raw)
			continue
		}
		if !errors.Is(err, ErrInvalidRequirements) {
			t.Errorf("error for %s is not typed: %v", raw, err)
		}
	}
}

func req(t *testing.T, raw string) HostRequirements {
	t.Helper()
	r, err := ParseHostRequirements([]byte(raw))
	if err != nil {
		t.Fatalf("requirement %s: %v", raw, err)
	}
	return r
}

func TestSelectArtifactOldestCompatible(t *testing.T) {
	host := HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36", GLIBCXXMax: "3.4.30", Kernel: "6.6.12"}
	cands := []ArtifactCandidate{
		{Variant: "new-glibc", HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.30","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.39"}}`)},
		{Variant: "old-glibc", HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.29","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.31"},"kernel_min":"5.10"}`)},
		{Variant: "middle-glibc", HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.30","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.36"},"kernel_min":"6.1"}`)},
		{Variant: "arm", HostRequirements: req(t, `{"os":"linux","arch":"arm64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"glibc","min_version":"2.17"}}`)},
		{Variant: "data", HostRequirements: req(t, `{"os":"any","arch":"any"}`)},
	}
	sel, err := SelectArtifact("model", host, cands)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Chosen == nil || sel.Chosen.Variant != "data" {
		t.Fatalf("chosen = %+v", sel.Chosen)
	}
	if sel.ChosenID != "data" {
		t.Fatalf("ChosenID = %q", sel.ChosenID)
	}
	var selected int
	var rejected []string
	for _, r := range sel.Rejected {
		if r.Selected {
			selected++
			if r.Variant != "data" {
				t.Errorf("selected rejection variant = %s", r.Variant)
			}
		} else {
			rejected = append(rejected, r.Variant)
			if len(r.Unmet) == 0 {
				t.Errorf("rejection %s missing unmet", r.Variant)
			}
		}
	}
	if selected != 1 {
		t.Fatalf("selected count = %d", selected)
	}
	if len(rejected) != 4 {
		t.Fatalf("rejected = %v", rejected)
	}
	// Tie-break by catalog order.
	cands = []ArtifactCandidate{
		{Variant: "b", Order: 2, HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"glibc","min_version":"2.31"}}`)},
		{Variant: "a", Order: 1, HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"glibc","min_version":"2.31"}}`)},
	}
	sel, err = SelectArtifact("model", host, cands)
	if err != nil || sel.Chosen.Variant != "a" {
		t.Fatalf("tie break chosen = %+v err=%v", sel, err)
	}
}

func TestSelectArtifactDeterministicVersionOrdering(t *testing.T) {
	host := HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36", GLIBCXXMax: "3.4.30", Kernel: "6.6.12"}
	cands := []ArtifactCandidate{
		{Variant: "glibc-236", HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.30","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.36"}}`)},
		{Variant: "glibc-231", HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.30","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.31"}}`)},
		{Variant: "glibc-231-kernel-low", HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.30","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.31"},"kernel_min":"5.4"}`)},
	}
	sel, err := SelectArtifact("x", host, cands)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Chosen.Variant != "glibc-231" {
		t.Fatalf("chosen = %s (expected oldest with no kernel floor)", sel.Chosen.Variant)
	}
}

func TestSelectArtifactFailureDiagnostics(t *testing.T) {
	host := HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.31", GLIBCXXMax: "3.4.25", Kernel: "5.10"}
	cands := []ArtifactCandidate{
		{Variant: "needs-new", HostRequirements: req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.30","bundled_libs":[],"libc":{"type":"glibc","min_version":"2.36"},"kernel_min":"6.1"}`)},
		{Variant: "wrong-arch", HostRequirements: req(t, `{"os":"linux","arch":"arm64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"glibc","min_version":"2.17"}}`)},
	}
	sel, err := SelectArtifact("model", host, cands)
	if err == nil {
		t.Fatal("expected selection error")
	}
	if !errors.Is(err, ErrNoCompatibleArtifact) {
		t.Fatalf("unwrap: %v", err)
	}
	var se *SelectionError
	if !errors.As(err, &se) {
		t.Fatalf("error type %T", err)
	}
	if se.AssetID != "model" || len(se.Rejected) != 2 {
		t.Fatalf("selection error = %+v", se)
	}
	msg := se.Error()
	for _, want := range []string{"linux/amd64", "glibc 2.31", "glibcxx 3.4.25", "kernel 5.10", "needs-new", "requires glibc >= 2.36", "requires >= 3.4.30", "requires >= 6.1", "wrong-arch", "requires arm64"} {
		if !strings.Contains(msg, want) {
			t.Errorf("diagnostic %q missing %q", msg, want)
		}
	}
	if sel.Chosen != nil {
		t.Fatalf("unexpected chosen: %+v", sel.Chosen)
	}
}

func TestUnmetConstraintsUnknownHostFieldsFailClosed(t *testing.T) {
	// Unknown libc fails a libc requirement.
	reqLibc := req(t, `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"libc":{"type":"glibc","min_version":"2.31"}}`)
	unmet := UnmetConstraints(HostProfile{OS: "linux", Arch: "amd64", LibcType: "unknown", GLIBCXXMax: "", Kernel: ""}, reqLibc)
	if len(unmet) != 1 || !strings.Contains(unmet[0], "host libc is unknown") {
		t.Fatalf("unmet = %v", unmet)
	}
	// Unknown glibcxx fails with the exact fixed diagnostic.
	reqGX := req(t, `{"os":"linux","arch":"amd64","glibcxx_max":"3.4.29","bundled_libs":[]}`)
	unmet = UnmetConstraints(HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.31"}, reqGX)
	if len(unmet) != 1 || unmet[0] != "glibcxx: requires >= 3.4.29, host libstdc++ version is unknown" {
		t.Fatalf("unmet = %v", unmet)
	}
	// Unknown kernel fails a kernel requirement.
	reqK := req(t, `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[],"kernel_min":"5.10"}`)
	unmet = UnmetConstraints(HostProfile{OS: "linux", Arch: "amd64"}, reqK)
	if len(unmet) != 1 || !strings.Contains(unmet[0], "host kernel is unknown") {
		t.Fatalf("unmet = %v", unmet)
	}
	// Data artifact needs no host fields.
	data := req(t, `{"os":"any","arch":"any"}`)
	if u := UnmetConstraints(HostProfile{}, data); len(u) != 0 {
		t.Fatalf("data unmet = %v", u)
	}
	// Unknown os/arch fail closed for native.
	native := req(t, `{"os":"linux","arch":"amd64","glibcxx_max":null,"bundled_libs":[]}`)
	unmet = UnmetConstraints(HostProfile{}, native)
	if len(unmet) != 2 || !strings.Contains(unmet[0], "host is unknown") || !strings.Contains(unmet[1], "host is unknown") {
		t.Fatalf("unmet = %v", unmet)
	}
	if !bytes.Contains([]byte(native.OS), []byte("linux")) {
		t.Fatal("unreachable")
	}
}

func TestValidateAndSelectRejectIncompleteStructLiterals(t *testing.T) {
	// Data literals need no mandatory presence fields.
	if err := ValidateHostRequirements(HostRequirements{OS: "any", Arch: "any"}); err != nil {
		t.Fatalf("data literal rejected: %v", err)
	}
	// A data literal with extra non-nil values is rejected.
	if err := ValidateHostRequirements(HostRequirements{OS: "any", Arch: "any", BundledLibs: []string{}}); err == nil ||
		!strings.Contains(err.Error(), "only os and arch") {
		t.Fatalf("data literal extra fields error = %v", err)
	}
	// Native literals cannot bypass mandatory glibcxx_max/bundled_libs.
	if err := ValidateHostRequirements(HostRequirements{OS: "linux", Arch: "amd64"}); err == nil ||
		!strings.Contains(err.Error(), "glibcxx_max is required") {
		t.Fatalf("native literal missing both error = %v", err)
	}
	if err := ValidateHostRequirements(HostRequirements{OS: "linux", Arch: "amd64", BundledLibs: []string{}}); err == nil ||
		!strings.Contains(err.Error(), "glibcxx_max is required") {
		t.Fatalf("native literal missing glibcxx error = %v", err)
	}
	gx := "3.4.29"
	if err := ValidateHostRequirements(HostRequirements{OS: "linux", Arch: "amd64", GLIBCXXMax: &gx}); err == nil ||
		!strings.Contains(err.Error(), "bundled_libs is required") {
		t.Fatalf("native literal missing bundled error = %v", err)
	}
	// A literal with explicit mandatory values is accepted; an empty pointer
	// represents glibcxx_max null without requiring a field-presence map.
	valid := HostRequirements{OS: "linux", Arch: "amd64", GLIBCXXMax: &gx, BundledLibs: []string{}}
	if err := ValidateHostRequirements(valid); err != nil {
		t.Fatalf("valid native literal rejected: %v", err)
	}

	host := HostProfile{OS: "linux", Arch: "amd64", LibcType: "glibc", LibcVersion: "2.36", GLIBCXXMax: "3.4.30", Kernel: "6.6.12"}
	// Mutable slice ensures the literal path, not a parsed field map, is used.
	badCand := ArtifactCandidate{Variant: "literal-missing", HostRequirements: HostRequirements{OS: "linux", Arch: "amd64"}}
	sel, err := SelectArtifact("model", host, []ArtifactCandidate{badCand})
	if err == nil || !errors.Is(err, ErrNoCompatibleArtifact) || sel.Chosen != nil {
		t.Fatalf("incomplete literal selected: sel=%+v err=%v", sel, err)
	}
	var se *SelectionError
	if !errors.As(err, &se) || len(se.Rejected) != 1 || len(se.Rejected[0].Unmet) != 1 ||
		!strings.Contains(se.Rejected[0].Unmet[0], "invalid host_requirements") ||
		!strings.Contains(se.Rejected[0].Unmet[0], "glibcxx_max is required") {
		t.Fatalf("incomplete literal rejection = %+v err=%v", se, err)
	}
	sel, err = SelectArtifact("model", host, []ArtifactCandidate{badCand, {Variant: "valid", HostRequirements: valid}})
	if err != nil || sel.Chosen == nil || sel.Chosen.Variant != "valid" {
		t.Fatalf("valid literal not chosen: sel=%+v err=%v", sel, err)
	}
}
