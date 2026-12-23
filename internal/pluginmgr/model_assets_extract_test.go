package pluginmgr

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"voicego/internal/configedit"
)

type modelTarSpec struct {
	Name     string
	Mode     int64
	Typeflag byte
	Linkname string
	Body     []byte
}

func validBundleEntries() []modelTarSpec {
	return []modelTarSpec{
		{Name: "model.onnx", Mode: 0o644, Typeflag: tar.TypeReg, Body: []byte("onnx")},
		{Name: "tokens.txt", Mode: 0o644, Typeflag: tar.TypeReg, Body: []byte("tokens")},
		{Name: "espeak-ng-data", Mode: 0o755, Typeflag: tar.TypeDir},
		{Name: "espeak-ng-data/voice", Mode: 0o644, Typeflag: tar.TypeReg, Body: []byte("espeak")},
	}
}

func wrappedBundleEntries(prefix string) []modelTarSpec {
	out := []modelTarSpec{{Name: prefix, Mode: 0o755, Typeflag: tar.TypeDir}}
	for _, e := range validBundleEntries() {
		e.Name = prefix + "/" + e.Name
		out = append(out, e)
	}
	return out
}

func makeModelTar(t *testing.T, specs []modelTarSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, s := range specs {
		tf := s.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     s.Name,
			Mode:     s.Mode,
			Typeflag: tf,
			Linkname: s.Linkname,
		}
		if tf == tar.TypeReg || tf == tar.TypeRegA {
			hdr.Size = int64(len(s.Body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s (%v): %v", s.Name, tf, err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write(s.Body); err != nil {
				t.Fatalf("tar body %s: %v", s.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	return buf.Bytes()
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func makeModelTarGz(t *testing.T, specs []modelTarSpec) []byte {
	t.Helper()
	return gzipBytes(t, makeModelTar(t, specs))
}

func writeModelArchive(t *testing.T, data []byte, format string) string {
	t.Helper()
	ext := ".tar.gz"
	if format == ModelAssetFormatTarBz2 {
		ext = ".tar.bz2"
	}
	p := filepath.Join(t.TempDir(), "model"+ext)
	writeTestFile(t, p, data, 0o644)
	return p
}

// rawTarHeader builds a single 512-byte USTAR header for size-limit tests
// where writing the declared payload would be impractical.
func rawTarHeader(name string, mode int64, size int64, typeflag byte) []byte {
	var hdr [512]byte
	copy(hdr[0:100], name)
	oct := func(off, width int, v int64) {
		s := fmt.Sprintf("%0*o\x00", width-1, v)
		copy(hdr[off:off+width], s)
	}
	oct(100, 8, mode)
	oct(108, 8, 0)
	oct(116, 8, 0)
	oct(124, 12, size)
	oct(136, 12, 0)
	for i := 148; i < 156; i++ {
		hdr[i] = ' '
	}
	hdr[156] = typeflag
	copy(hdr[257:265], "ustar\x0000")
	sum := 0
	for _, b := range hdr {
		sum += int(b)
	}
	copy(hdr[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return hdr[:]
}

func readExtracted(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, rel))
	requireNoError(t, err, "read extracted "+rel)
	return string(data)
}

func assertExtractionDirShape(t *testing.T, dir string) {
	t.Helper()
	if got := readExtracted(t, dir, "model.onnx"); got != "onnx" {
		t.Fatalf("model.onnx = %q", got)
	}
	if got := readExtracted(t, dir, "tokens.txt"); got != "tokens" {
		t.Fatalf("tokens.txt = %q", got)
	}
	if got := readExtracted(t, dir, "espeak-ng-data/voice"); got != "espeak" {
		t.Fatalf("espeak-ng-data/voice = %q", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, "espeak-ng-data")); err != nil || !fi.IsDir() {
		t.Fatalf("espeak-ng-data dir missing: %v %v", fi, err)
	}
}

func TestExtractModelArchiveTarGz(t *testing.T) {
	t.Run("flat bundle", func(t *testing.T) {
		archivePath := writeModelArchive(t, makeModelTarGz(t, validBundleEntries()), ModelAssetFormatTarGz)
		stageParent := t.TempDir()
		ext, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
		requireNoError(t, err, "extract flat bundle")
		if ext.Wrapped || ext.Files != 3 || ext.Bytes != int64(len("onnx")+len("tokens")+len("espeak")) {
			t.Fatalf("extraction = %+v", ext)
		}
		if fi, err := os.Stat(ext.Dir); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("stage dir mode: %v %v", fi, err)
		}
		if fi, err := os.Stat(filepath.Join(ext.Dir, "model.onnx")); err != nil || fi.Mode().Perm() != 0o644 {
			t.Fatalf("model.onnx mode: %v %v", fi, err)
		}
		if fi, err := os.Stat(filepath.Join(ext.Dir, "espeak-ng-data")); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("espeak-ng-data mode: %v %v", fi, err)
		}
		assertExtractionDirShape(t, ext.Dir)
		if err := ValidateModelBundleLayout(ext.Dir); err != nil {
			t.Fatalf("ValidateModelBundleLayout: %v", err)
		}
	})

	t.Run("single top-level directory unwrap", func(t *testing.T) {
		archivePath := writeModelArchive(t, makeModelTarGz(t, wrappedBundleEntries("voice-bundle")), ModelAssetFormatTarGz)
		stageParent := t.TempDir()
		ext, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
		requireNoError(t, err, "extract wrapped bundle")
		if !ext.Wrapped || ext.Files != 3 {
			t.Fatalf("extraction = %+v", ext)
		}
		if pathExists(filepath.Join(ext.Dir, "voice-bundle")) {
			t.Fatal("wrapper directory was not unwrapped")
		}
		assertExtractionDirShape(t, ext.Dir)
	})

	t.Run("executable file mode and private directory mode", func(t *testing.T) {
		specs := []modelTarSpec{
			{Name: "model.onnx", Mode: 0o644, Body: []byte("onnx")},
			{Name: "tokens.txt", Mode: 0o644, Body: []byte("tokens")},
			{Name: "helper", Mode: 0o755, Body: []byte("#!/bin/sh\n")},
			{Name: "espeak-ng-data", Mode: 0o700, Typeflag: tar.TypeDir},
			{Name: "espeak-ng-data/voice", Mode: 0o644, Body: []byte("espeak")},
		}
		archivePath := writeModelArchive(t, makeModelTarGz(t, specs), ModelAssetFormatTarGz)
		ext, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, t.TempDir())
		requireNoError(t, err, "extract with modes")
		if fi, err := os.Stat(filepath.Join(ext.Dir, "helper")); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("helper mode: %v %v", fi, err)
		}
		if fi, err := os.Stat(filepath.Join(ext.Dir, "espeak-ng-data")); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("espeak-ng-data mode: %v %v", fi, err)
		}
	})
}

// base64TarBz2Fixture is bzip2(ustar bundle with model.onnx, tokens.txt and
// espeak-ng-data/voice), generated offline; compress/bzip2 is read-only.
const base64TarBz2Fixture = "QlpoOTFBWSZTWdBkyiwAAH7fgMuAQAP/gAAEAQBur99AChggAJINJDTI0ADTQAGmQbUgptRkGj1NPUPSBoBw9ZXI/KmKcKxAlfFsiZaiE8Ng8kCTJDGNvXzqmWF1HAZxkBVVekQg4ZYMn83UkVvI5oyDogBLDAYtxxnp3z4I8fntQGA0/SoRCcNdUPVbBRISHFZEDlG9LyfKFLIF+LuSKcKEhoMmUWA="

func TestExtractModelArchiveTarBz2(t *testing.T) {
	data, err := base64.StdEncoding.DecodeString(base64TarBz2Fixture)
	requireNoError(t, err, "decode bz2 fixture")
	archivePath := writeModelArchive(t, data, ModelAssetFormatTarBz2)
	ext, err := ExtractModelArchive(archivePath, ModelAssetFormatTarBz2, t.TempDir())
	requireNoError(t, err, "extract bz2 fixture")
	if ext.Wrapped || ext.Files != 3 || ext.Bytes != 17 {
		t.Fatalf("extraction = %+v", ext)
	}
	if got := readExtracted(t, ext.Dir, "model.onnx"); got != "onnxdata" {
		t.Fatalf("model.onnx = %q", got)
	}
	if got := readExtracted(t, ext.Dir, "tokens.txt"); got != "tok" {
		t.Fatalf("tokens.txt = %q", got)
	}
	if got := readExtracted(t, ext.Dir, "espeak-ng-data/voice"); got != "espeak" {
		t.Fatalf("espeak-ng-data/voice = %q", got)
	}

	t.Run("trailing bzip data", func(t *testing.T) {
		bad := append(append([]byte(nil), data...), 0x00)
		archivePath := writeModelArchive(t, bad, ModelAssetFormatTarBz2)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarBz2, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})
	t.Run("corrupt bzip", func(t *testing.T) {
		bad := append([]byte(nil), data...)
		bad[len(bad)/2] ^= 0xff
		archivePath := writeModelArchive(t, bad, ModelAssetFormatTarBz2)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarBz2, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})
	t.Run("truncated bzip", func(t *testing.T) {
		archivePath := writeModelArchive(t, data[:len(data)-6], ModelAssetFormatTarBz2)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarBz2, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})
	t.Run("unsupported format", func(t *testing.T) {
		archivePath := writeModelArchive(t, data, ModelAssetFormatTarBz2)
		_, err := ExtractModelArchive(archivePath, "tar.xz", t.TempDir())
		assertExitCode(t, err, configedit.ExitValidation)
	})
}

func TestExtractModelArchiveAdversarial(t *testing.T) {
	base := func() []modelTarSpec {
		return append([]modelTarSpec(nil), validBundleEntries()...)
	}
	with := func(extra ...modelTarSpec) []modelTarSpec {
		return append(base(), extra...)
	}
	replace := func(name string, edit func(*modelTarSpec)) []modelTarSpec {
		specs := base()
		for i := range specs {
			if specs[i].Name == name {
				edit(&specs[i])
			}
		}
		return specs
	}
	tests := []struct {
		name  string
		specs []modelTarSpec
	}{
		{name: "parent traversal", specs: with(modelTarSpec{Name: "../evil", Mode: 0o644, Body: []byte("x")})},
		{name: "nested traversal", specs: with(modelTarSpec{Name: "dir/../../evil", Mode: 0o644, Body: []byte("x")})},
		{name: "absolute path", specs: with(modelTarSpec{Name: "/tmp/evil", Mode: 0o644, Body: []byte("x")})},
		{name: "symlink", specs: with(modelTarSpec{Name: "link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})},
		{name: "hardlink", specs: with(modelTarSpec{Name: "hard", Mode: 0o644, Typeflag: tar.TypeLink, Linkname: "model.onnx"})},
		{name: "char device", specs: with(modelTarSpec{Name: "dev", Mode: 0o600, Typeflag: tar.TypeChar})},
		{name: "block device", specs: with(modelTarSpec{Name: "blk", Mode: 0o600, Typeflag: tar.TypeBlock})},
		{name: "fifo", specs: with(modelTarSpec{Name: "fifo", Mode: 0o600, Typeflag: tar.TypeFifo})},
		{name: "setuid file", specs: replace("model.onnx", func(s *modelTarSpec) { s.Mode = 0o4755 })},
		{name: "setgid dir", specs: replace("espeak-ng-data", func(s *modelTarSpec) { s.Mode = 0o2755 })},
		{name: "world writable file mode", specs: replace("tokens.txt", func(s *modelTarSpec) { s.Mode = 0o666 })},
		{name: "private file mode", specs: replace("tokens.txt", func(s *modelTarSpec) { s.Mode = 0o600 })},
		{name: "world writable dir mode", specs: replace("espeak-ng-data", func(s *modelTarSpec) { s.Mode = 0o777 })},
		{name: "duplicate entry", specs: with(modelTarSpec{Name: "tokens.txt", Mode: 0o644, Body: []byte("dup")})},
		{name: "file and directory conflict", specs: with(modelTarSpec{Name: "conflict", Mode: 0o644, Body: []byte("x")}, modelTarSpec{Name: "conflict/child", Mode: 0o644, Body: []byte("y")})},
		{name: "directory with payload", specs: replace("espeak-ng-data", func(s *modelTarSpec) { s.Body = []byte("x") })},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// The directory-with-payload case needs a raw header; tar.Writer
			// ignores Body for non-regular types, so build it explicitly.
			var archive []byte
			if tc.name == "directory with payload" {
				raw := append(rawTarHeader("espeak-ng-data", 0o755, 4, tar.TypeDir), make([]byte, 512)...)
				tail := makeModelTar(t, base()[:2])
				// Place the malformed directory entry first, then the rest.
				var combined bytes.Buffer
				combined.Write(raw)
				combined.Write(tail)
				archive = gzipBytes(t, combined.Bytes())
			} else {
				archive = makeModelTarGz(t, tc.specs)
			}
			archivePath := writeModelArchive(t, archive, ModelAssetFormatTarGz)
			stageParent := t.TempDir()
			ext, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
			assertExitCode(t, err, configedit.ExitValidation)
			if ext != nil {
				t.Fatalf("unexpected extraction result: %+v", ext)
			}
			assertEmptyDir(t, stageParent)
		})
	}
}

func TestExtractModelArchiveTrailingZeroPadding(t *testing.T) {
	base := makeModelTar(t, validBundleEntries())
	// Standard tar writers may pad the archive out to a record boundary after
	// the two zero end blocks; all-zero padding is accepted.
	padded := append(append([]byte(nil), base...), make([]byte, 9*512)...)
	archivePath := writeModelArchive(t, gzipBytes(t, padded), ModelAssetFormatTarGz)
	ext, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, t.TempDir())
	requireNoError(t, err, "extract with zero padding")
	if ext.Files != 3 || ext.Bytes != int64(len("onnx")+len("tokens")+len("espeak")) {
		t.Fatalf("extraction = %+v", ext)
	}

	t.Run("zero padding then non-zero rejected", func(t *testing.T) {
		bad := append(append([]byte(nil), padded...), 0x01)
		archivePath := writeModelArchive(t, gzipBytes(t, bad), ModelAssetFormatTarGz)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})
	t.Run("non-zero trailing rejected", func(t *testing.T) {
		bad := append(append([]byte(nil), base...), 0x01)
		archivePath := writeModelArchive(t, gzipBytes(t, bad), ModelAssetFormatTarGz)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})
	t.Run("excessive zero padding rejected", func(t *testing.T) {
		bad := append(append([]byte(nil), base...), make([]byte, maxModelTarPadding+1)...)
		archivePath := writeModelArchive(t, gzipBytes(t, bad), ModelAssetFormatTarGz)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})
}

func TestExtractModelArchiveTrailingAndCorruptGzip(t *testing.T) {
	good := makeModelTarGz(t, validBundleEntries())
	tarBytes := makeModelTar(t, validBundleEntries())
	tests := []struct {
		name string
		data []byte
	}{
		{name: "trailing compressed byte", data: append(append([]byte(nil), good...), 0x00)},
		{name: "trailing concatenated gzip stream", data: append(append([]byte(nil), good...), gzipBytes(t, []byte("extra"))...)},
		{name: "trailing uncompressed data in gzip member", data: gzipBytes(t, append(append([]byte(nil), tarBytes...), []byte("extra")...))},
		{name: "truncated gzip", data: good[:len(good)-4]},
		{name: "corrupt gzip header", data: func() []byte {
			b := append([]byte(nil), good...)
			b[0] ^= 0xff
			return b
		}()},
		{name: "empty file", data: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			archivePath := writeModelArchive(t, tc.data, ModelAssetFormatTarGz)
			stageParent := t.TempDir()
			_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
			assertExitCode(t, err, configedit.ExitValidation)
			assertEmptyDir(t, stageParent)
		})
	}
}

func TestExtractModelArchiveWrongLayout(t *testing.T) {
	tests := []struct {
		name  string
		specs []modelTarSpec
	}{
		{name: "missing tokens", specs: []modelTarSpec{
			{Name: "model.onnx", Mode: 0o644, Body: []byte("onnx")},
			{Name: "espeak-ng-data/voice", Mode: 0o644, Body: []byte("espeak")},
		}},
		{name: "missing espeak data", specs: []modelTarSpec{
			{Name: "model.onnx", Mode: 0o644, Body: []byte("onnx")},
			{Name: "tokens.txt", Mode: 0o644, Body: []byte("tokens")},
		}},
		{name: "two onnx files", specs: append(validBundleEntries(), modelTarSpec{Name: "other.onnx", Mode: 0o644, Body: []byte("onnx2")})},
		{name: "onnx nested only", specs: []modelTarSpec{
			{Name: "sub/model.onnx", Mode: 0o644, Body: []byte("onnx")},
			{Name: "tokens.txt", Mode: 0o644, Body: []byte("tokens")},
			{Name: "espeak-ng-data/voice", Mode: 0o644, Body: []byte("espeak")},
		}},
		{name: "empty archive", specs: nil},
		{name: "wrapper plus root file", specs: append(wrappedBundleEntries("bundle"), modelTarSpec{Name: "tokens.txt", Mode: 0o644, Body: []byte("tokens")})},
		{name: "espeak data regular file", specs: []modelTarSpec{
			{Name: "model.onnx", Mode: 0o644, Body: []byte("onnx")},
			{Name: "tokens.txt", Mode: 0o644, Body: []byte("tokens")},
			{Name: "espeak-ng-data", Mode: 0o644, Body: []byte("not a dir")},
		}},
		{name: "directory named onnx", specs: []modelTarSpec{
			{Name: "model.onnx", Mode: 0o755, Typeflag: tar.TypeDir},
			{Name: "tokens.txt", Mode: 0o644, Body: []byte("tokens")},
			{Name: "espeak-ng-data/voice", Mode: 0o644, Body: []byte("espeak")},
		}},
		{name: "onnx json is not onnx", specs: []modelTarSpec{
			{Name: "model.onnx.json", Mode: 0o644, Body: []byte("{}")},
			{Name: "tokens.txt", Mode: 0o644, Body: []byte("tokens")},
			{Name: "espeak-ng-data/voice", Mode: 0o644, Body: []byte("espeak")},
		}},
		{name: "wrapper mode unsupported", specs: func() []modelTarSpec {
			specs := wrappedBundleEntries("bundle")
			specs[0].Mode = 0o750
			return specs
		}()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			archivePath := writeModelArchive(t, makeModelTarGz(t, tc.specs), ModelAssetFormatTarGz)
			stageParent := t.TempDir()
			_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
			assertExitCode(t, err, configedit.ExitValidation)
			assertEmptyDir(t, stageParent)
		})
	}
}

func TestExtractModelArchiveCapsAndBomb(t *testing.T) {
	t.Run("default per-file cap", func(t *testing.T) {
		raw := append(rawTarHeader("huge.bin", 0o644, MaxModelFileSize+1, tar.TypeReg), make([]byte, 512)...)
		archivePath := writeModelArchive(t, gzipBytes(t, raw), ModelAssetFormatTarGz)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})

	t.Run("per-file cap lowered", func(t *testing.T) {
		archivePath := writeModelArchive(t, makeModelTarGz(t, []modelTarSpec{
			{Name: "big", Mode: 0o644, Body: []byte("123456")},
		}), ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxFile = 5
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})

	t.Run("total cap lowered", func(t *testing.T) {
		archivePath := writeModelArchive(t, makeModelTarGz(t, []modelTarSpec{
			{Name: "a", Mode: 0o644, Body: []byte("12345")},
			{Name: "b", Mode: 0o644, Body: []byte("1234")},
		}), ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxTotal = 8
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})

	t.Run("file count cap", func(t *testing.T) {
		archivePath := writeModelArchive(t, makeModelTarGz(t, []modelTarSpec{
			{Name: "a", Mode: 0o644, Body: []byte("1")},
			{Name: "b", Mode: 0o644, Body: []byte("2")},
		}), ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxFiles = 1
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})

	t.Run("compressed size cap", func(t *testing.T) {
		data := makeModelTarGz(t, validBundleEntries())
		archivePath := writeModelArchive(t, data, ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxCompressed = int64(len(data)) - 1
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})

	t.Run("high ratio bomb rejected by total cap", func(t *testing.T) {
		var specs []modelTarSpec
		for i := 0; i < 17; i++ {
			specs = append(specs, modelTarSpec{
				Name: fmt.Sprintf("zero-%02d.bin", i), Mode: 0o644,
				Body: make([]byte, 64<<10),
			})
		}
		archive := makeModelTarGz(t, specs)
		if int64(len(archive)) >= 1<<20 {
			t.Fatalf("bomb fixture not compressed enough: %d bytes", len(archive))
		}
		archivePath := writeModelArchive(t, archive, ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxTotal = 1 << 20
		lim.maxFiles = 100
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		assertEmptyDir(t, stageParent)
	})
}

func TestExtractModelArchiveEntryAndDirectoryFlood(t *testing.T) {
	t.Run("directory flood at default cap", func(t *testing.T) {
		lim := defaultModelArchiveLimits()
		specs := make([]modelTarSpec, 0, lim.maxDirs+1)
		for i := 0; i < lim.maxDirs+1; i++ {
			specs = append(specs, modelTarSpec{
				Name: fmt.Sprintf("d%05d", i), Mode: 0o755, Typeflag: tar.TypeDir,
			})
		}
		archivePath := writeModelArchive(t, makeModelTarGz(t, specs), ModelAssetFormatTarGz)
		stageParent := t.TempDir()
		_, err := ExtractModelArchive(archivePath, ModelAssetFormatTarGz, stageParent)
		assertExitCode(t, err, configedit.ExitValidation)
		if err == nil || !strings.Contains(err.Error(), "directories") {
			t.Fatalf("directory flood error = %v, want directory cap", err)
		}
		assertEmptyDir(t, stageParent)
	})

	t.Run("implicit parent directory cap", func(t *testing.T) {
		var specs []modelTarSpec
		for i := 0; i < 10; i++ {
			specs = append(specs, modelTarSpec{
				Name: fmt.Sprintf("d%02d/sub/file", i), Mode: 0o644, Body: []byte("x"),
			})
		}
		archivePath := writeModelArchive(t, makeModelTarGz(t, specs), ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxDirs = 5
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		if err == nil || !strings.Contains(err.Error(), "directories") {
			t.Fatalf("implicit directory flood error = %v, want directory cap", err)
		}
		assertEmptyDir(t, stageParent)
	})

	t.Run("entry count cap", func(t *testing.T) {
		archivePath := writeModelArchive(t, makeModelTarGz(t, validBundleEntries()), ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxEntries = 2
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		if err == nil || !strings.Contains(err.Error(), "entries") {
			t.Fatalf("entry flood error = %v, want entry cap", err)
		}
		assertEmptyDir(t, stageParent)
	})

	t.Run("PAX header flood counts toward decompressed cap", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		comment := strings.Repeat("P", 8192)
		for _, spec := range validBundleEntries() {
			tf := spec.Typeflag
			if tf == 0 {
				tf = tar.TypeReg
			}
			hdr := &tar.Header{
				Name:     spec.Name,
				Mode:     spec.Mode,
				Typeflag: tf,
			}
			if spec.Name == "tokens.txt" {
				hdr.Size = int64(len(spec.Body))
				hdr.Format = tar.FormatPAX
				hdr.PAXRecords = map[string]string{"comment": comment}
			}
			if serr := tw.WriteHeader(hdr); serr != nil {
				t.Fatalf("write PAX header %s: %v", spec.Name, serr)
			}
			if hdr.Size > 0 {
				if _, werr := tw.Write(spec.Body); werr != nil {
					t.Fatalf("write PAX body: %v", werr)
				}
			}
		}
		if cerr := tw.Close(); cerr != nil {
			t.Fatalf("close PAX tar: %v", cerr)
		}
		if cerr := gz.Close(); cerr != nil {
			t.Fatalf("close PAX gzip: %v", cerr)
		}
		archivePath := writeModelArchive(t, buf.Bytes(), ModelAssetFormatTarGz)
		lim := defaultModelArchiveLimits()
		lim.maxDecompressed = 2048
		stageParent := t.TempDir()
		_, err := extractModelArchiveWithLimits(archivePath, ModelAssetFormatTarGz, stageParent, lim)
		assertExitCode(t, err, configedit.ExitValidation)
		if err == nil || !strings.Contains(err.Error(), "decompressed size exceeds limit") {
			t.Fatalf("PAX flood error = %v, want decompressed cap", err)
		}
		assertEmptyDir(t, stageParent)
	})
}

func TestStripModelPrefixAndInstallTarget(t *testing.T) {
	if got, skip, err := stripModelPrefix("bundle/model.onnx", "bundle", false); err != nil || skip || got != "model.onnx" {
		t.Fatalf("strip nested = %q skip=%v err=%v", got, skip, err)
	}
	if _, skip, err := stripModelPrefix("bundle", "bundle", true); err != nil || !skip {
		t.Fatalf("strip root dir: skip=%v err=%v", skip, err)
	}
	if _, _, err := stripModelPrefix("bundle", "bundle", false); err == nil {
		t.Fatal("expected top-level file conflict")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}
	if _, _, err := stripModelPrefix("other/model.onnx", "bundle", false); err == nil {
		t.Fatal("expected outside-prefix error")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}
	if _, _, err := stripModelPrefix("bundle/../evil", "bundle", false); err == nil {
		t.Fatal("expected traversal error")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}

	modelsPath := filepath.Join(t.TempDir(), "models")
	m := &CatalogModelAsset{ID: "voice-a"}
	if target, err := ModelInstallTarget(modelsPath, m); err != nil || target != filepath.Join(modelsPath, "voice-a") {
		t.Fatalf("ModelInstallTarget default = %q, err=%v", target, err)
	}
	m.InstallPath = "custom"
	if target, err := ModelInstallTarget(modelsPath, m); err != nil || target != filepath.Join(modelsPath, "custom") {
		t.Fatalf("ModelInstallTarget custom = %q, err=%v", target, err)
	}
	for _, bad := range []CatalogModelAsset{
		{ID: "voice", InstallPath: "../escape"},
		{ID: "../escape"},
		{ID: "voice", InstallPath: "a/b"},
	} {
		bad := bad
		_, err := ModelInstallTarget(modelsPath, &bad)
		assertExitCode(t, err, configedit.ExitValidation)
	}
	if _, err := ModelInstallTarget("", m); err == nil {
		t.Fatal("empty models_path must fail")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}
	if _, err := ModelInstallTarget(modelsPath+"\x00", m); err == nil {
		t.Fatal("NUL models_path must fail")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}
	if _, err := ModelInstallTarget(modelsPath, nil); err == nil {
		t.Fatal("nil model must fail")
	} else {
		assertExitCode(t, err, configedit.ExitValidation)
	}
}

func makeValidBundleDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "model.onnx"), []byte("onnx"), 0o644)
	writeTestFile(t, filepath.Join(dir, "tokens.txt"), []byte("tokens"), 0o644)
	writeTestFile(t, filepath.Join(dir, "espeak-ng-data", "voice"), []byte("espeak"), 0o644)
	return dir
}

func TestValidateModelBundleLayout(t *testing.T) {
	dir := makeValidBundleDir(t)
	if err := ValidateModelBundleLayout(dir); err != nil {
		t.Fatalf("valid layout: %v", err)
	}

	t.Run("not a directory", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "file")
		writeTestFile(t, p, []byte("x"), 0o644)
		assertExitCode(t, ValidateModelBundleLayout(p), configedit.ExitValidation)
		assertExitCode(t, ValidateModelBundleLayout(filepath.Join(t.TempDir(), "missing")), configedit.ExitOperational)
	})
	t.Run("missing pieces", func(t *testing.T) {
		for _, rel := range []string{"model.onnx", "tokens.txt", "espeak-ng-data"} {
			d := makeValidBundleDir(t)
			if err := os.RemoveAll(filepath.Join(d, rel)); err != nil {
				t.Fatalf("remove %s: %v", rel, err)
			}
			assertExitCode(t, ValidateModelBundleLayout(d), configedit.ExitValidation)
		}
	})
	t.Run("two onnx", func(t *testing.T) {
		d := makeValidBundleDir(t)
		writeTestFile(t, filepath.Join(d, "second.onnx"), []byte("onnx"), 0o644)
		assertExitCode(t, ValidateModelBundleLayout(d), configedit.ExitValidation)
	})
	t.Run("espeak data is file", func(t *testing.T) {
		d := makeValidBundleDir(t)
		if err := os.RemoveAll(filepath.Join(d, "espeak-ng-data")); err != nil {
			t.Fatalf("remove espeak dir: %v", err)
		}
		writeTestFile(t, filepath.Join(d, "espeak-ng-data"), []byte("x"), 0o644)
		assertExitCode(t, ValidateModelBundleLayout(d), configedit.ExitValidation)
	})
	t.Run("symlink inside", func(t *testing.T) {
		d := makeValidBundleDir(t)
		if err := os.Symlink("/etc/passwd", filepath.Join(d, "espeak-ng-data", "link")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		assertExitCode(t, ValidateModelBundleLayout(d), configedit.ExitValidation)
	})
}
