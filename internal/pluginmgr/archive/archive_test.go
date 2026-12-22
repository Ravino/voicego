package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type tarEntry struct {
	name     string
	mode     int64
	typeflag byte
	data     []byte
	linkname string
}

func writeTarGz(t *testing.T, entries []tarEntry, trailing []byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name: e.name, Mode: e.mode, Typeflag: tf, Size: int64(len(e.data)), Linkname: e.linkname,
		}
		if tf == tar.TypeDir {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write header %q: %v", e.name, err)
		}
		if tf == tar.TypeReg && len(e.data) > 0 {
			if _, err := tw.Write(e.data); err != nil {
				t.Fatalf("write body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	out := append(buf.Bytes(), trailing...)
	p := filepath.Join(t.TempDir(), "bundle.tar.gz")
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func wantArchiveInvalid(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", contains)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("error %v is not ErrInvalid", err)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Fatalf("error %q does not contain %q", err, contains)
	}
}

func TestValidatePath(t *testing.T) {
	good := []string{"a", "a/b", "dir/sub/file.txt", "voicego-engine-fake"}
	for _, p := range good {
		if got, err := ValidatePath(p, false); err != nil || got != p {
			t.Errorf("ValidatePath(%q) = %q, %v", p, got, err)
		}
	}
	if got, err := ValidatePath("dir/", true); err != nil || got != "dir" {
		t.Errorf("ValidatePath(dir/) = %q, %v", got, err)
	}
	bad := []string{"", "/abs", "../x", "a/../b", "a//b", "./a", "a/./b", `a\b`, "a\x00b", "a/b/", strings.Repeat("a", MaxPathComponent+1), strings.Repeat("a/", MaxPathLength/2+1) + "z"}
	for _, p := range bad {
		if _, err := ValidatePath(p, false); err == nil {
			t.Errorf("ValidatePath(%q) unexpectedly succeeded", p)
		}
	}
}

func TestReadSpecialValidAndEscapes(t *testing.T) {
	manifest := []byte(`{"schema_version":1}`)
	p := writeTarGz(t, []tarEntry{
		{name: "plugin.json", mode: 0o644, data: manifest},
		{name: "plugin.json.sig", mode: 0o644, data: []byte("sig")},
		{name: "sub", mode: 0o755, typeflag: tar.TypeDir},
		{name: "sub/file.txt", mode: 0o644, data: []byte("hi")},
	}, nil)
	sp, err := ReadSpecial(p)
	if err != nil {
		t.Fatal(err)
	}
	if !sp.HasManifest || string(sp.Manifest) != string(manifest) || !sp.HasSignature || string(sp.Signature) != "sig" {
		t.Fatalf("unexpected special: %+v", sp)
	}

	cases := []struct {
		name string
		ent  []tarEntry
		want string
	}{
		{"abs", []tarEntry{{name: "/etc/passwd", mode: 0o644}}, "absolute"},
		{"dotdot", []tarEntry{{name: "../escape", mode: 0o644}}, "unsafe"},
		{"symlink", []tarEntry{{name: "link", mode: 0o777, typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}}, "link"},
		{"hardlink", []tarEntry{{name: "link", mode: 0o644, typeflag: tar.TypeLink, linkname: "plugin.json"}}, "link"},
		{"fifo", []tarEntry{{name: "fifo", mode: 0o644, typeflag: tar.TypeFifo}}, "special"},
		{"dup", []tarEntry{{name: "plugin.json", mode: 0o644, data: []byte("a")}, {name: "plugin.json", mode: 0o644, data: []byte("b")}}, "duplicate"},
		{"badmode", []tarEntry{{name: "plugin.json", mode: 0o600, data: []byte("a")}}, "unsupported mode"},
		{"specialbits", []tarEntry{{name: "plugin.json", mode: 0o4644, data: []byte("a")}}, "special mode"},
		{"manifestmode", []tarEntry{{name: "plugin.json", mode: 0o755, data: []byte("a")}}, "mode 0644"},
		{"file-dir", []tarEntry{{name: "a", mode: 0o644, data: []byte("x")}, {name: "a/b", mode: 0o644, data: []byte("y")}}, "both a file and a directory"},
		{"missing", []tarEntry{{name: "x", mode: 0o644, data: []byte("x")}}, "missing plugin.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTarGz(t, tc.ent, nil)
			_, err := ReadSpecial(p)
			wantArchiveInvalid(t, err, tc.want)
		})
	}
}

func TestReadSpecialRejectsTrailingData(t *testing.T) {
	p := writeTarGz(t, []tarEntry{{name: "plugin.json", mode: 0o644, data: []byte("{}")}}, []byte("trailing"))
	_, err := ReadSpecial(p)
	wantArchiveInvalid(t, err, "trailing")
}

func TestReadSpecialFileCountLimit(t *testing.T) {
	entries := make([]tarEntry, 0, MaxFiles+2)
	entries = append(entries, tarEntry{name: "plugin.json", mode: 0o644, data: []byte("{}")})
	for i := 0; i < MaxFiles; i++ {
		entries = append(entries, tarEntry{name: filepath.ToSlash(filepath.Join("f", strings.Repeat("x", 8)+".txt")), mode: 0o644})
	}
	// Only one unique plugin.json; the loop fills past MaxFiles.
	p := writeTarGz(t, entries, nil)
	_, err := ReadSpecial(p)
	if err == nil || !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid for file count, got %v", err)
	}
}

func hashHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestExtractVerifiesAndWritesModes(t *testing.T) {
	bin := []byte("#!/bin/sh\necho hi\n")
	lic := []byte("license text\n")
	manifest := []byte(`{"schema_version":1}`)
	sig := []byte("signature-bytes")
	p := writeTarGz(t, []tarEntry{
		{name: "plugin.json", mode: 0o644, data: manifest},
		{name: "plugin.json.sig", mode: 0o644, data: sig},
		{name: "voicego-engine-demo", mode: 0o755, data: bin},
		{name: "LICENSE.txt", mode: 0o644, data: lic},
	}, nil)
	files := map[string]ExpectedFile{
		"voicego-engine-demo": {SHA256: hashHex(bin), Size: int64(len(bin)), Mode: 0o755},
		"LICENSE.txt":         {SHA256: hashHex(lic), Size: int64(len(lic)), Mode: 0o644},
	}
	special := map[string]ExpectedFile{
		ManifestName:  {SHA256: hashHex(manifest), Size: int64(len(manifest)), Mode: 0o644},
		SignatureName: {SHA256: hashHex(sig), Size: int64(len(sig)), Mode: 0o644},
	}
	specialBytes := map[string][]byte{ManifestName: manifest, SignatureName: sig}
	dest := t.TempDir()
	if err := Extract(p, dest, files, special, specialBytes); err != nil {
		t.Fatalf("Extract: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dest, "voicego-engine-demo"))
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("binary mode = %v, %v", fi.Mode(), err)
	}
	if fi.Mode()&0o022 != 0 {
		t.Fatalf("binary mode unexpectedly group/world writable: %v", fi.Mode())
	}
	fi, err = os.Stat(filepath.Join(dest, "LICENSE.txt"))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("license mode = %v, %v", fi.Mode(), err)
	}

	// Unlisted archive member is rejected without extracting it.
	extra := writeTarGz(t, []tarEntry{
		{name: "plugin.json", mode: 0o644, data: manifest},
		{name: "unexpected.txt", mode: 0o644, data: []byte("x")},
	}, nil)
	dest2 := t.TempDir()
	err = Extract(extra, dest2, map[string]ExpectedFile{}, special, nil)
	wantArchiveInvalid(t, err, "unlisted")

	// Missing expected file.
	dest3 := t.TempDir()
	err = Extract(p, dest3, files, special, specialBytes)
	if err != nil {
		t.Fatalf("second extraction unexpectedly failed: %v", err)
	}
	dest4 := t.TempDir()
	err = Extract(extra, dest4, files, special, specialBytes)
	wantArchiveInvalid(t, err, "unlisted")

	// Tampered content with same size fails hash.
	badBin := []byte("#!/bin/sh\necho XX\n")
	pBad := writeTarGz(t, []tarEntry{
		{name: "plugin.json", mode: 0o644, data: manifest},
		{name: "voicego-engine-demo", mode: 0o755, data: badBin},
		{name: "LICENSE.txt", mode: 0o644, data: lic},
	}, nil)
	dest5 := t.TempDir()
	err = Extract(pBad, dest5, files, special, map[string][]byte{ManifestName: manifest})
	wantArchiveInvalid(t, err, "SHA-256 mismatch")

	// Wrong mode in archive.
	pMode := writeTarGz(t, []tarEntry{
		{name: "plugin.json", mode: 0o644, data: manifest},
		{name: "voicego-engine-demo", mode: 0o644, data: bin},
		{name: "LICENSE.txt", mode: 0o644, data: lic},
	}, nil)
	dest6 := t.TempDir()
	err = Extract(pMode, dest6, files, special, map[string][]byte{ManifestName: manifest})
	wantArchiveInvalid(t, err, "mode 0644 does not match")
}

func TestExtractSpecialBytesMismatchAndNonEmptyDest(t *testing.T) {
	manifest := []byte(`{"schema_version":1}`)
	p := writeTarGz(t, []tarEntry{{name: "plugin.json", mode: 0o644, data: manifest}}, nil)
	special := map[string]ExpectedFile{
		ManifestName: {SHA256: hashHex(manifest), Size: int64(len(manifest)), Mode: 0o644},
	}
	dest := t.TempDir()
	specialBytes := map[string][]byte{ManifestName: []byte(`{"schema_version":2}`)}
	err := Extract(p, dest, map[string]ExpectedFile{}, special, specialBytes)
	wantArchiveInvalid(t, err, "bytes differ")

	// Non-directory destination.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Extract(p, file, map[string]ExpectedFile{}, special, nil); err == nil {
		t.Fatal("expected error for non-directory destination")
	}
}
