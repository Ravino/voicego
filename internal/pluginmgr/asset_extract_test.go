package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"voicego/internal/configedit"
)

type rawTarEntry struct {
	hdr  tar.Header
	data []byte
}

func writeRawTarGz(t *testing.T, entries []rawTarEntry) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "asset.tar.gz")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.hdr
		if h.Name == "" {
			h.Name = "file.bin"
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if h.ModTime.IsZero() {
			h.ModTime = time.Unix(1700000000, 0)
		}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		h.Size = int64(len(e.data))
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("write tar header %q: %v", h.Name, err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatalf("write tar data %q: %v", h.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAssetExtractRejectsUnsafeArchives(t *testing.T) {
	cases := map[string][]rawTarEntry{
		"traversal":        {{hdr: tar.Header{Name: "../evil.bin"}, data: []byte("x")}},
		"absolute":         {{hdr: tar.Header{Name: "/tmp/evil.bin"}, data: []byte("x")}},
		"symlink":          {{hdr: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}},
		"hardlink":         {{hdr: tar.Header{Name: "link", Typeflag: tar.TypeLink, Linkname: "other"}}},
		"fifo":             {{hdr: tar.Header{Name: "pipe", Typeflag: tar.TypeFifo}}},
		"unsupported mode": {{hdr: tar.Header{Name: "file.bin", Mode: 0o666}, data: []byte("x")}},
		"setuid mode":      {{hdr: tar.Header{Name: "file.bin", Mode: 0o4755}, data: []byte("x")}},
		"duplicate": {
			{hdr: tar.Header{Name: "file.bin"}, data: []byte("a")},
			{hdr: tar.Header{Name: "file.bin"}, data: []byte("b")},
		},
		"file directory collision": {
			{hdr: tar.Header{Name: "dir"}, data: []byte("a")},
			{hdr: tar.Header{Name: "dir/file.bin"}, data: []byte("b")},
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			archive := writeRawTarGz(t, entries)
			_, err := ExtractAssetArchive(archive, AssetFormatTarGz, t.TempDir())
			assertExitCode(t, err, configedit.ExitValidation)
		})
	}
}

func TestAssetExtractLayoutAndLimits(t *testing.T) {
	t.Run("bzip2 fixture", func(t *testing.T) {
		raw, err := base64.StdEncoding.DecodeString("QlpoOTFBWSZTWYsyjJYAAHd7gMoAACBAA3eAAIB2J54QCAggAHQaSPUeSANAZHqeoJKJ6jQMgAAPt6h6EGzIQizmVJBnToEOTiULWE0HgYzASrguJ/SVNkwOKwRDMNu7Cgp4Jz9YM7vHMiID8XckU4UJCLMoyWA=")
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(t.TempDir(), "asset.tar.bz2")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		ext, err := ExtractAssetArchive(p, AssetFormatTarBz2, t.TempDir())
		if err != nil {
			t.Fatalf("extract bzip2 fixture: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(ext.Dir, "model.bin"))
		if err != nil || string(data) != "bz2-model" {
			t.Fatalf("bzip2 payload = %q, err = %v", data, err)
		}
	})

	t.Run("wrapper unwrap", func(t *testing.T) {
		p := writeRawTarGz(t, []rawTarEntry{
			{hdr: tar.Header{Name: "bundle", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "bundle/model.bin"}, data: []byte("model")},
		})
		ext, err := ExtractAssetArchive(p, AssetFormatTarGz, t.TempDir())
		if err != nil {
			t.Fatalf("extract wrapped archive: %v", err)
		}
		if !ext.Wrapped || ext.Files != 1 {
			t.Fatalf("extraction = %+v", ext)
		}
		if _, err := os.Stat(filepath.Join(ext.Dir, "model.bin")); err != nil {
			t.Fatalf("unwrapped path missing: %v", err)
		}
	})

	t.Run("empty generic tree rejected", func(t *testing.T) {
		p := writeRawTarGz(t, []rawTarEntry{{hdr: tar.Header{Name: "dir", Typeflag: tar.TypeDir, Mode: 0o755}}})
		_, err := ExtractAssetArchive(p, AssetFormatTarGz, t.TempDir())
		assertExitCode(t, err, configedit.ExitValidation)
	})

	t.Run("required and forbidden patterns", func(t *testing.T) {
		p := writeRawTarGz(t, []rawTarEntry{
			{hdr: tar.Header{Name: "model.onnx"}, data: []byte("x")},
			{hdr: tar.Header{Name: "tokens.txt"}, data: []byte("t")},
			{hdr: tar.Header{Name: "espeak-ng-data/phondata"}, data: []byte("p")},
		})
		spec := assetLayoutSpec{Validator: "piper_vits", Required: []string{"*.onnx", "espeak-ng-data/"}, Forbidden: []string{"*.tmp"}}
		ext, err := ExtractAssetArchiveWithLayout(p, AssetFormatTarGz, t.TempDir(), spec)
		if err != nil {
			t.Fatalf("valid layout: %v", err)
		}
		if err := ValidateAssetTreeLayout(ext.Dir, spec); err != nil {
			t.Fatalf("validate extracted tree: %v", err)
		}
		_, err = ExtractAssetArchiveWithLayout(p, AssetFormatTarGz, t.TempDir(), assetLayoutSpec{Validator: "piper_vits", Required: []string{"missing.bin"}})
		assertExitCode(t, err, configedit.ExitValidation)
		_, err = ExtractAssetArchiveWithLayout(p, AssetFormatTarGz, t.TempDir(), assetLayoutSpec{Validator: "piper_vits", Forbidden: []string{"*.txt"}})
		assertExitCode(t, err, configedit.ExitValidation)
	})

	t.Run("per-file and total limits", func(t *testing.T) {
		p := writeRawTarGz(t, []rawTarEntry{
			{hdr: tar.Header{Name: "a.bin"}, data: []byte("12345678")},
			{hdr: tar.Header{Name: "b.bin"}, data: []byte("12345678")},
		})
		_, err := extractAssetArchiveWithLimits(p, AssetFormatTarGz, t.TempDir(), assetLayoutSpec{Validator: "generic_tree"}, assetArchiveLimits{maxFile: 4})
		assertExitCode(t, err, configedit.ExitValidation)
		_, err = extractAssetArchiveWithLimits(p, AssetFormatTarGz, t.TempDir(), assetLayoutSpec{Validator: "generic_tree"}, assetArchiveLimits{maxTotal: 10})
		assertExitCode(t, err, configedit.ExitValidation)
	})

	t.Run("truncated and trailing gzip", func(t *testing.T) {
		p := writeRawTarGz(t, []rawTarEntry{{hdr: tar.Header{Name: "a.bin"}, data: []byte("data")}})
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		trunc := filepath.Join(t.TempDir(), "trunc.tar.gz")
		if err := os.WriteFile(trunc, raw[:len(raw)-4], 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = ExtractAssetArchive(trunc, AssetFormatTarGz, t.TempDir())
		assertExitCode(t, err, configedit.ExitValidation)

		trail := filepath.Join(t.TempDir(), "trail.tar.gz")
		if err := os.WriteFile(trail, append(append([]byte(nil), raw...), []byte("extra")...), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = ExtractAssetArchive(trail, AssetFormatTarGz, t.TempDir())
		assertExitCode(t, err, configedit.ExitValidation)
	})

	t.Run("single-pass wrapped and unwrapped extraction are equivalent", func(t *testing.T) {
		payload := []rawTarEntry{
			{hdr: tar.Header{Name: "sub", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: tar.Header{Name: "sub/data.bin", Mode: 0o644}, data: []byte("model-bytes")},
			{hdr: tar.Header{Name: "run.sh", Mode: 0o755}, data: []byte("#!/bin/sh\nexit 0\n")},
			{hdr: tar.Header{Name: "private", Typeflag: tar.TypeDir, Mode: 0o700}},
			{hdr: tar.Header{Name: "private/secret.bin", Mode: 0o644}, data: []byte("s3cr3t")},
		}
		wrapped := make([]rawTarEntry, 0, len(payload)+1)
		wrapped = append(wrapped, rawTarEntry{hdr: tar.Header{Name: "bundle", Typeflag: tar.TypeDir, Mode: 0o755}})
		for _, e := range payload {
			hdr := e.hdr
			hdr.Name = "bundle/" + hdr.Name
			wrapped = append(wrapped, rawTarEntry{hdr: hdr, data: e.data})
		}
		unwrappedExt, err := ExtractAssetArchive(writeRawTarGz(t, payload), AssetFormatTarGz, t.TempDir())
		if err != nil {
			t.Fatalf("extract unwrapped: %v", err)
		}
		wrappedExt, err := ExtractAssetArchive(writeRawTarGz(t, wrapped), AssetFormatTarGz, t.TempDir())
		if err != nil {
			t.Fatalf("extract wrapped: %v", err)
		}
		if unwrappedExt.Wrapped || !wrappedExt.Wrapped {
			t.Fatalf("Wrapped flags = %v/%v, want false/true", unwrappedExt.Wrapped, wrappedExt.Wrapped)
		}
		if unwrappedExt.Files != 3 || wrappedExt.Files != 3 || unwrappedExt.Bytes != wrappedExt.Bytes {
			t.Fatalf("extractions differ: %+v vs %+v", unwrappedExt, wrappedExt)
		}
		if _, err := os.Stat(filepath.Join(wrappedExt.Dir, "bundle")); !os.IsNotExist(err) {
			t.Fatalf("wrapper directory still present after unwrap (err=%v)", err)
		}
		tree := func(dir string) map[string]string {
			out := map[string]string{}
			if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, werr error) error {
				if werr != nil {
					return werr
				}
				rel, err := filepath.Rel(dir, p)
				if err != nil {
					return err
				}
				if rel == "." {
					return nil
				}
				fi, err := d.Info()
				if err != nil {
					return err
				}
				mode := fi.Mode().Perm()
				if d.IsDir() {
					out[filepath.ToSlash(rel)] = "dir:" + mode.String()
					return nil
				}
				data, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				out[filepath.ToSlash(rel)] = "file:" + mode.String() + ":" + string(data)
				return nil
			}); err != nil {
				t.Fatalf("walk %s: %v", dir, err)
			}
			return out
		}
		a, b := tree(unwrappedExt.Dir), tree(wrappedExt.Dir)
		if len(a) != len(b) {
			t.Fatalf("tree sizes differ: %v vs %v", a, b)
		}
		for rel, va := range a {
			if vb, ok := b[rel]; !ok || vb != va {
				t.Fatalf("tree entry %q differs: %q vs %q (present=%v)", rel, va, vb, ok)
			}
		}
	})

	t.Run("single-pass failure removes staging directory", func(t *testing.T) {
		parent := t.TempDir()
		// The first regular file is written during the pass; the later symlink
		// entry must reject the archive and remove the whole staging directory.
		bad := writeRawTarGz(t, []rawTarEntry{
			{hdr: tar.Header{Name: "a.bin"}, data: []byte("partial")},
			{hdr: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "a.bin"}},
		})
		_, err := ExtractAssetArchive(bad, AssetFormatTarGz, parent)
		assertExitCode(t, err, configedit.ExitValidation)
		if left, rerr := os.ReadDir(parent); rerr != nil || len(left) != 0 {
			t.Fatalf("staging leftovers after failed extraction: %v, err=%v", left, rerr)
		}

		// A total-size limit tripped by the second file also removes the
		// already-extracted first file.
		over := writeRawTarGz(t, []rawTarEntry{
			{hdr: tar.Header{Name: "a.bin"}, data: []byte("12345678")},
			{hdr: tar.Header{Name: "b.bin"}, data: []byte("12345678")},
		})
		_, err = extractAssetArchiveWithLimits(over, AssetFormatTarGz, parent, assetLayoutSpec{Validator: "generic_tree"}, assetArchiveLimits{maxTotal: 10})
		assertExitCode(t, err, configedit.ExitValidation)
		if left, rerr := os.ReadDir(parent); rerr != nil || len(left) != 0 {
			t.Fatalf("staging leftovers after limit failure: %v, err=%v", left, rerr)
		}
	})

	t.Run("decompressed size limit bounds streaming extraction", func(t *testing.T) {
		parent := t.TempDir()
		// 2 MiB of zeros compresses to a few KiB; the streaming limiter must
		// reject it at 1 MiB before materializing the whole payload.
		bomb := writeRawTarGz(t, []rawTarEntry{
			{hdr: tar.Header{Name: "zeros.bin"}, data: make([]byte, 2<<20)},
		})
		_, err := extractAssetArchiveWithLimits(bomb, AssetFormatTarGz, parent, assetLayoutSpec{Validator: "generic_tree"}, assetArchiveLimits{maxDecompressed: 1 << 20})
		assertExitCode(t, err, configedit.ExitValidation)
		if left, rerr := os.ReadDir(parent); rerr != nil || len(left) != 0 {
			t.Fatalf("staging leftovers after decompressed-limit failure: %v, err=%v", left, rerr)
		}
	})

	t.Run("validate tree rejects symlink and special file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.bin"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("a.bin", filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		_, _, _, err := computeAssetTreeDigest(dir)
		if err == nil {
			t.Fatal("digest accepted symlink")
		}
		if err := ValidateAssetTreeLayout(dir, assetLayoutSpec{Validator: "generic_tree"}); err == nil {
			t.Fatal("layout accepted symlink")
		}
		fifoDir := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(fifoDir, "pipe"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ValidateAssetTreeLayout(fifoDir, assetLayoutSpec{Validator: "generic_tree"}); err == nil {
			t.Fatal("layout accepted fifo")
		}
	})
}
