package engine

import (
	"crypto/sha512"
	"encoding/hex"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

// collect runs body against a chunker that records every emitted chunk.
func collect(body func(c *chunker) error) ([]*enginev1.AudioChunk, error) {
	var out []*enginev1.AudioChunk
	c := newChunker(func(ch *enginev1.AudioChunk) error {
		out = append(out, ch)
		return nil
	})
	err := body(c)
	return out, err
}

// TestChunkerFirstChunkAtMostOneTargetSlice asserts the SPEC_V2 §2.2 contract
// for the first chunk: it is emitted as soon as samples arrive (so the §10 ≤30
// ms first-chunk-latency clock stops on synth-start), but it is NEVER larger
// than one target slice — even if the engine handed the chunker a giant first
// buffer in a single WritePCM call (the piper VITS per-sentence pattern).
// Phase 4.14.2 closes the previous "first call flushes the WHOLE accumulated
// buf" bug at the source.
func TestChunkerFirstChunkAtMostOneTargetSlice(t *testing.T) {
	t.Parallel()
	target := chunkByteSize(22050, 1, enginev1.PCMFormat_PCM_S16LE)
	if target <= 0 {
		t.Fatalf("bad target %d", target)
	}
	// Sub-target first buffer: emits the whole sub-target slice as ONE chunk
	// (first-chunk-as-early-as-possible — bounded by what we have, not target).
	out, err := collect(func(c *chunker) error {
		return c.writePCM(make([]byte, 4), 22050, 1, enginev1.PCMFormat_PCM_S16LE)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("want 1 first chunk, got %d", len(out))
	}
	if got := len(out[0].GetPcm()); got != 4 {
		t.Errorf("sub-target first chunk pcm = %d bytes, want 4", got)
	}
	if got := out[0].GetSampleRate(); got != 22050 {
		t.Errorf("rate = %d, want 22050", got)
	}

	// Larger-than-target first buffer: first chunk MUST be capped at target,
	// the remainder MUST be sliced by the steady-state loop into target-sized
	// chunks (the 4.14.2 fix).
	const multiples = 5
	out, err = collect(func(c *chunker) error {
		return c.writePCM(make([]byte, multiples*target), 22050, 1, enginev1.PCMFormat_PCM_S16LE)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != multiples {
		t.Fatalf("want %d target-sized chunks, got %d", multiples, len(out))
	}
	for i, ch := range out {
		if got := len(ch.GetPcm()); got != target {
			t.Errorf("chunk %d pcm = %d bytes, want target %d", i, got, target)
		}
	}
}

// TestChunkerGiantFirstWritePCMSlicesToTarget is the regression test for the
// 4.14.1-class bug: an engine that hands the chunker a 200 KB+ first buffer
// (piper VITS per-sentence behaviour) MUST produce N target-sized slices on
// the wire, NOT one whole-blob AudioChunk that overruns downstream sink
// MaxChunkFrames defenses.
func TestChunkerGiantFirstWritePCMSlicesToTarget(t *testing.T) {
	t.Parallel()
	const rate uint32 = 22050
	target := chunkByteSize(rate, 1, enginev1.PCMFormat_PCM_S16LE)
	if target <= 0 {
		t.Fatalf("bad target %d", target)
	}
	// 200 KB+ giant first buffer.
	const giant = 220 * 1024
	if giant <= target {
		t.Fatalf("test invariant: giant (%d) must exceed target (%d)", giant, target)
	}
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM(make([]byte, giant), rate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	// Per-chunk cap: every on-the-wire chunk MUST be ≤ target. No oversize
	// (the bug allowed one whole-blob chunk).
	for i, ch := range out {
		if got := len(ch.GetPcm()); got > target {
			t.Errorf("chunk %d pcm = %d bytes, exceeds target %d (chunker regressed to whole-flush)", i, got, target)
		}
	}
	// Conservation: bytes on the wire == bytes written.
	var sum int
	for _, ch := range out {
		sum += len(ch.GetPcm())
	}
	if sum != giant {
		t.Errorf("emitted bytes = %d, want giant %d (data lost across slicing)", sum, giant)
	}
	// Slice count: full target-sized slices plus at most one tail.
	wantFull := giant / target
	tail := giant % target
	wantChunks := wantFull
	if tail > 0 {
		wantChunks++
	}
	if len(out) != wantChunks {
		t.Errorf("emitted %d chunks, want %d (full=%d tail=%d)", len(out), wantChunks, wantFull, tail)
	}
}

// TestChunkerSha512HexGiantFirstWrite is the deterministic-input regression
// for the 4.14.2 source-fix: a sha512-hex-derived synthetic PCM (no engine
// noise_scale dependency, byte-stable across runs) handed to the chunker in
// ONE WritePCM call MUST slice to target on the wire. This mirrors the
// real-data verification (sha512 hex SSIP through ALSA + JACK) at unit-test
// granularity so the contract is enforced by CI even when real plugins are
// not built.
func TestChunkerSha512HexGiantFirstWrite(t *testing.T) {
	t.Parallel()
	const rate uint32 = 22050
	target := chunkByteSize(rate, 1, enginev1.PCMFormat_PCM_S16LE)
	if target <= 0 {
		t.Fatalf("bad target %d", target)
	}
	// Build a deterministic ~256 KB PCM buffer by repeatedly hashing the
	// fixed seed "voicego-4_14_2" and concatenating the hex-encoded digests.
	// 128-byte digest hex-encodes to 256 bytes; we stack ≥ 256 KB so the
	// buffer comfortably exceeds the target many times over.
	seed := []byte("voicego-4_14_2")
	var buf []byte
	for len(buf) < 256*1024 {
		sum := sha512.Sum512(seed)
		dst := make([]byte, hex.EncodedLen(len(sum)))
		hex.Encode(dst, sum[:])
		buf = append(buf, dst...)
		seed = sum[:]
	}
	// Trim to an even byte count so it aligns to S16LE frames cleanly. (The
	// chunker does not enforce frame alignment itself; the sinks do. This
	// trim keeps the test focused on the chunker's slicing contract.)
	if len(buf)%2 != 0 {
		buf = buf[:len(buf)-1]
	}
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM(buf, rate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, ch := range out {
		if got := len(ch.GetPcm()); got > target {
			t.Errorf("chunk %d pcm = %d bytes, exceeds target %d (sha512-hex giant first-write regressed)", i, got, target)
		}
	}
	var sum int
	for _, ch := range out {
		sum += len(ch.GetPcm())
	}
	if sum != len(buf) {
		t.Errorf("emitted bytes = %d, want %d (data lost across sha512-hex slicing)", sum, len(buf))
	}
}

func TestChunkerReframesToTarget(t *testing.T) {
	t.Parallel()
	// After the first chunk, the chunker buffers and emits target-sized chunks.
	// target at 22050/1ch/S16LE ≈ 20ms = 441 frames * 2 = 882 bytes.
	target := chunkByteSize(22050, 1, enginev1.PCMFormat_PCM_S16LE)
	if target <= 0 {
		t.Fatalf("bad target %d", target)
	}
	out, err := collect(func(c *chunker) error {
		// First write: 2 bytes (sub-target, flushes as first chunk).
		if err := c.writePCM(make([]byte, 2), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		// Then push 3 full targets in one big buffer.
		if err := c.writePCM(make([]byte, 3*target), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	// 1 first chunk + 3 target chunks (no remainder at close — 3*target landed
	// on slice boundaries).
	if len(out) < 4 {
		t.Fatalf("want >=4 chunks, got %d", len(out))
	}
	// The steady-state chunks (after the first) should be target-sized.
	for i := 1; i < len(out); i++ {
		if got := len(out[i].GetPcm()); got != target {
			t.Errorf("chunk %d = %d bytes, want target %d", i, got, target)
		}
	}
}

func TestChunkerMarkOrdering(t *testing.T) {
	t.Parallel()
	// A mark flushes pending PCM first, then emits the event — causal order
	// (SPEC_V2 §2.4): PCM-before-mark.
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM(make([]byte, 8), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		if err := c.mark("m1"); err != nil {
			return err
		}
		if err := c.writePCM(make([]byte, 8), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	// Find the mark; assert at least one PCM chunk precedes it.
	markIdx := -1
	for i, ch := range out {
		if ch.GetMark() != nil {
			markIdx = i
			break
		}
	}
	if markIdx <= 0 {
		t.Fatalf("mark should follow at least one PCM chunk; chunks=%d markIdx=%d", len(out), markIdx)
	}
	if len(out[markIdx-1].GetPcm()) == 0 {
		t.Error("chunk before mark should carry PCM (causal order)")
	}
	if out[markIdx].GetMark().GetName() != "m1" {
		t.Errorf("mark name = %q, want m1", out[markIdx].GetMark().GetName())
	}
}

func TestChunkerFormatChangeFlushes(t *testing.T) {
	t.Parallel()
	// A format change flushes the pending buffer under the OLD format first
	// (each wire chunk is single-format, §2.1).
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM(make([]byte, 4), 22050, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		// switch to f32le at a new rate
		if err := c.writePCM(make([]byte, 4), 16000, 1, enginev1.PCMFormat_PCM_F32LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	var sawS16, sawF32 bool
	for _, ch := range out {
		switch ch.GetFormat() {
		case enginev1.PCMFormat_PCM_S16LE:
			sawS16 = true
			if ch.GetSampleRate() != 22050 {
				t.Errorf("s16 chunk rate = %d, want 22050", ch.GetSampleRate())
			}
		case enginev1.PCMFormat_PCM_F32LE:
			sawF32 = true
			if ch.GetSampleRate() != 16000 {
				t.Errorf("f32 chunk rate = %d, want 16000", ch.GetSampleRate())
			}
		}
	}
	if !sawS16 || !sawF32 {
		t.Errorf("want both formats emitted, sawS16=%v sawF32=%v", sawS16, sawF32)
	}
}

// TestChunkerContiguityAcrossSlices is the SRC-continuity-by-construction
// proof at the chunker layer: a buffer written in one large WritePCM versus
// the same buffer written in many small WritePCMs MUST end up as the same
// byte sequence on the emit side. This proves the chunker does not insert or
// drop bytes at slice seams — combined with the sink's "reset libsamplerate
// only when !w.streaming" gating (writer.go), it proves a multi-slice
// contiguous Write produces bit-identical SRC output to a single whole-chunk
// Write.
func TestChunkerContiguityAcrossSlices(t *testing.T) {
	t.Parallel()
	const rate uint32 = 22050
	target := chunkByteSize(rate, 1, enginev1.PCMFormat_PCM_S16LE)
	if target <= 0 {
		t.Fatalf("bad target %d", target)
	}
	const total = 7*882 + 113 // 7 full target slices + small tail
	src := make([]byte, total)
	for i := range src {
		src[i] = byte(i * 31)
	}
	// Whole-buffer write.
	wholeOut, err := collect(func(c *chunker) error {
		if err := c.writePCM(src, rate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	// Many small writes (engine-style trickle).
	slicedOut, err := collect(func(c *chunker) error {
		for off := 0; off < len(src); off += 37 {
			end := off + 37
			if end > len(src) {
				end = len(src)
			}
			if err := c.writePCM(src[off:end], rate, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
				return err
			}
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	concat := func(chunks []*enginev1.AudioChunk) []byte {
		var b []byte
		for _, ch := range chunks {
			b = append(b, ch.GetPcm()...)
		}
		return b
	}
	w := concat(wholeOut)
	s := concat(slicedOut)
	if len(w) != len(src) || len(s) != len(src) {
		t.Fatalf("byte counts differ: whole=%d sliced=%d src=%d", len(w), len(s), len(src))
	}
	for i := range src {
		if w[i] != src[i] || s[i] != src[i] {
			t.Fatalf("byte %d: src=%#x whole=%#x sliced=%#x", i, src[i], w[i], s[i])
		}
	}
}

func TestChunkByteSizeDegenerate(t *testing.T) {
	t.Parallel()
	if got := chunkByteSize(0, 1, enginev1.PCMFormat_PCM_S16LE); got != 0 {
		t.Errorf("zero rate should yield 0 target, got %d", got)
	}
	if got := chunkByteSize(22050, 1, enginev1.PCMFormat_PCM_F32LE); got <= 0 {
		t.Errorf("f32 target should be positive, got %d", got)
	}
}

// TestChunkerDegenerateFormatFlushesAll: when the target is 0 (e.g. zero
// sample rate), the chunker falls back to flushing every WritePCM whole.
// This existing path must keep working after the first-chunk fix.
func TestChunkerDegenerateFormatFlushesAll(t *testing.T) {
	t.Parallel()
	out, err := collect(func(c *chunker) error {
		if err := c.writePCM(make([]byte, 16), 0, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		if err := c.writePCM(make([]byte, 16), 0, 1, enginev1.PCMFormat_PCM_S16LE); err != nil {
			return err
		}
		return c.close()
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 {
		t.Fatalf("degenerate format: want 2 flush-all chunks, got %d", len(out))
	}
	for i, ch := range out {
		if got := len(ch.GetPcm()); got != 16 {
			t.Errorf("chunk %d pcm = %d bytes, want 16 (flush-all)", i, got)
		}
	}
}
