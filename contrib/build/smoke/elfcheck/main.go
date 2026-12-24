// Command smoke_elfcheck validates a plugin bundle's ELF layout without readelf or ldd.
package main

import (
	"debug/elf"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var allowedSystem = []string{
	"libc.so.", "libm.so.", "libdl.so.", "libpthread.so.", "librt.so.",
	"libresolv.so.", "libutil.so.", "ld-linux-",
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "smoke_elfcheck: "+format+"\n", args...)
	os.Exit(1)
}

func isGlibcName(name string) bool {
	base := filepath.Base(name)
	for _, prefix := range allowedSystem {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	return false
}

func simpleName(name string) string {
	base := filepath.Base(name)
	return strings.TrimSuffix(base, " (0x0)")
}

func main() {
	engine := flag.String("engine", "", "expected engine name (voicego-engine-<engine>)")
	arch := flag.String("arch", "amd64", "target architecture (amd64 or arm64)")
	flag.Parse()
	if flag.NArg() != 1 {
		fail("usage: smoke_elfcheck [-engine NAME] [-arch amd64|arm64] BUNDLE_DIR")
	}
	var wantMachine elf.Machine
	var archLabel string
	switch *arch {
	case "amd64":
		wantMachine = elf.EM_X86_64
		archLabel = "x86-64"
	case "arm64", "aarch64":
		wantMachine = elf.EM_AARCH64
		archLabel = "aarch64"
	default:
		fail("unsupported arch %q (want amd64 or arm64)", *arch)
	}
	root := flag.Arg(0)
	absRoot, err := filepath.Abs(root)
	if err != nil {
		fail("abs: %v", err)
	}
	st, err := os.Lstat(absRoot)
	if err != nil || !st.IsDir() {
		fail("bundle root must be a directory: %s", root)
	}

	regular := map[string]string{} // basename -> relative path
	elfs := []string{}
	err = filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == absRoot {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("bundle contains symlink: %s", rel)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("bundle contains non-regular file: %s", rel)
		}
		base := filepath.Base(rel)
		if _, dup := regular[base]; dup {
			return fmt.Errorf("bundle contains duplicate basename: %s", base)
		}
		regular[base] = rel
		if strings.HasPrefix(base, "libc.so.") || strings.HasPrefix(base, "libm.so.") ||
			strings.HasPrefix(base, "libdl.so.") || strings.HasPrefix(base, "libpthread.so.") ||
			strings.HasPrefix(base, "librt.so.") || strings.HasPrefix(base, "libresolv.so.") ||
			strings.HasPrefix(base, "ld-linux-") {
			return fmt.Errorf("bundle must not ship glibc library: %s", rel)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		hdr := make([]byte, 4)
		n, _ := f.Read(hdr)
		f.Close()
		if n == 4 && string(hdr) == "\x7fELF" {
			elfs = append(elfs, rel)
		}
		return nil
	})
	if err != nil {
		fail("%v", err)
	}

	engineRel := ""
	if *engine != "" {
		want := "voicego-engine-" + *engine
		rel, ok := regular[want]
		if !ok {
			fail("missing engine binary %s", want)
		}
		engineRel = rel
	} else {
		for base, rel := range regular {
			if strings.HasPrefix(base, "voicego-engine-") {
				if engineRel != "" {
					fail("multiple engine binaries in bundle")
				}
				engineRel = rel
			}
		}
		if engineRel == "" {
			fail("no voicego-engine-* binary in bundle")
		}
	}
	info, err := os.Stat(filepath.Join(absRoot, engineRel))
	if err != nil {
		fail("stat engine: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		fail("engine binary is not executable: %s", engineRel)
	}
	if len(elfs) == 0 {
		fail("no ELF files in bundle")
	}
	sawEngine := false
	for _, rel := range elfs {
		path := filepath.Join(absRoot, filepath.FromSlash(rel))
		ef, err := elf.Open(path)
		if err != nil {
			fail("parse ELF %s: %v", rel, err)
		}
		if ef.Class != elf.ELFCLASS64 || ef.Machine != wantMachine {
			ef.Close()
			fail("%s is not an %s ELF", rel, archLabel)
		}
		runpaths, _ := ef.DynString(elf.DT_RUNPATH)
		rpaths, _ := ef.DynString(elf.DT_RPATH)
		ef.Close()
		if len(rpaths) != 0 {
			fail("%s must not use DT_RPATH: %v", rel, rpaths)
		}
		runpath := ""
		if len(runpaths) > 0 {
			runpath = runpaths[0]
		}
		if rel == engineRel {
			sawEngine = true
			if runpath != "$ORIGIN/lib:$ORIGIN" {
				fail("%s RUNPATH = %q, want $ORIGIN/lib:$ORIGIN", rel, runpath)
			}
		} else if runpath != "$ORIGIN" {
			fail("%s RUNPATH = %q, want $ORIGIN", rel, runpath)
		}
		ef, err = elf.Open(path)
		if err != nil {
			fail("reopen ELF %s: %v", rel, err)
		}
		needed, err := ef.ImportedLibraries()
		ef.Close()
		if err != nil {
			fail("read NEEDED %s: %v", rel, err)
		}
		for _, lib := range needed {
			name := simpleName(lib)
			if isGlibcName(name) {
				continue
			}
			if _, ok := regular[name]; !ok {
				fail("%s needs %s which is not bundled", rel, name)
			}
		}
	}
	if !sawEngine {
		fail("engine binary is not a valid %s ELF", archLabel)
	}
	for base, rel := range regular {
		if (strings.HasPrefix(base, "lib") && strings.Contains(base, ".so")) &&
			!contains(elfs, rel) {
			fail("shared library is not an ELF: %s", rel)
		}
	}
	fmt.Printf("ELFCHECK_OK engine=%s elfs=%d files=%d\n", engineRel, len(elfs), len(regular))
}

func contains(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
