package types_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestPublicImportBoundary enforces ADR-0007 §2.3: public API/SDK/example
// packages and the shipped engine plugins must not import any voicego/internal
// package, so pkg/api and pkg/sdk stay extractable into a standalone module and
// third-party plugins never depend on host internals.
func TestPublicImportBoundary(t *testing.T) {
	root := moduleRoot(t)

	targets := []string{
		filepath.Join(root, "pkg", "api"),
		filepath.Join(root, "pkg", "sdk"),
		filepath.Join(root, "examples"),
	}
	engineDirs, err := filepath.Glob(filepath.Join(root, "cmd", "voicego-engine-*"))
	if err != nil {
		t.Fatalf("glob engine cmd dirs: %v", err)
	}
	targets = append(targets, engineDirs...)

	const forbidden = "voicego/internal/"
	fset := token.NewFileSet()
	var violations []string
	scanned := 0

	for _, dir := range targets {
		info, err := os.Stat(dir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("stat %s: %v", dir, err)
		}
		if !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "vendor" || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") {
				return nil
			}
			src, err := os.ReadFile(path) //nolint:gosec // repo source file
			if err != nil {
				return err
			}
			f, err := parser.ParseFile(fset, path, src, parser.ImportsOnly)
			if err != nil {
				return err
			}
			scanned++
			for _, imp := range f.Imports {
				p, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				if p == strings.TrimSuffix(forbidden, "/") || strings.HasPrefix(p, forbidden) {
					rel, rerr := filepath.Rel(root, path)
					if rerr != nil {
						rel = path
					}
					violations = append(violations, rel+": imports "+p)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan %s: %v", dir, err)
		}
	}

	if scanned == 0 {
		t.Fatal("boundary scan found no Go files; module root detection is wrong")
	}
	if len(violations) > 0 {
		t.Fatalf("public boundary violated (voicego/internal import outside internal/):\n  %s",
			strings.Join(violations, "\n  "))
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above test directory")
		}
		dir = parent
	}
}
