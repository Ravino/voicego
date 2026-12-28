package pluginmgr

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// BenchmarkExtractAssetArchive measures extraction of a synthetic archive
// containing one large regular file, dominated by decompression, staging
// writes and fsync. VOICEGO_EXTRACT_BENCH_MB overrides the payload size in
// MiB (default 8). VOICEGO_EXTRACT_BENCH_INPUT points at an existing .tar.gz
// or .tar.bz2 asset archive instead (format inferred from the suffix);
// synthetic generation is skipped in that mode.
func BenchmarkExtractAssetArchive(b *testing.B) {
	dir := b.TempDir()
	var archivePath, format string
	var payloadSize int64
	if in := os.Getenv("VOICEGO_EXTRACT_BENCH_INPUT"); in != "" {
		archivePath = in
		if strings.HasSuffix(in, ".tar.bz2") {
			format = AssetFormatTarBz2
		} else {
			format = AssetFormatTarGz
		}
	} else {
		format = AssetFormatTarGz
		mb := 8
		if s := os.Getenv("VOICEGO_EXTRACT_BENCH_MB"); s != "" {
			v, err := strconv.Atoi(s)
			if err != nil || v <= 0 {
				b.Fatalf("invalid VOICEGO_EXTRACT_BENCH_MB=%q", s)
			}
			mb = v
		}
		archivePath = filepath.Join(dir, "large.tar.gz")
		f, err := os.Create(archivePath)
		if err != nil {
			b.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		payloadSize = int64(mb) << 20
		if err := tw.WriteHeader(&tar.Header{
			Name:     "large.bin",
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     payloadSize,
			ModTime:  time.Unix(1700000000, 0),
		}); err != nil {
			b.Fatal(err)
		}
		// Deterministic pseudo-random block keeps gzip decompression work
		// representative instead of a trivial long run of zeros.
		block := make([]byte, 1<<20)
		state := uint64(0x9e3779b97f4a7c15)
		for i := range block {
			state ^= state << 13
			state ^= state >> 7
			state ^= state << 17
			block[i] = byte(state)
		}
		for written := int64(0); written < payloadSize; {
			n := int64(len(block))
			if rem := payloadSize - written; rem < n {
				n = rem
			}
			if _, err := tw.Write(block[:n]); err != nil {
				b.Fatal(err)
			}
			written += n
		}
		if err := tw.Close(); err != nil {
			b.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			b.Fatal(err)
		}
		if err := f.Close(); err != nil {
			b.Fatal(err)
		}
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(fi.Size())/float64(1<<20), "archiveMiB")
	stageParent := filepath.Join(dir, "stage")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ext, err := ExtractAssetArchive(archivePath, format, stageParent)
		if err != nil {
			b.Fatal(err)
		}
		if payloadSize > 0 && (ext.Files != 1 || ext.Bytes != payloadSize) {
			b.Fatalf("extraction = %+v, want 1 file / %d bytes", ext, payloadSize)
		}
		if err := os.RemoveAll(ext.Dir); err != nil {
			b.Fatal(err)
		}
	}
}
