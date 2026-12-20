package engine

import (
	"fmt"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Default chunk sizing (SPEC_V2 §2.2): target 20–40 ms of audio per AudioChunk.
// We aim at the low end (≈20 ms) so the FIRST chunk satisfies the ≤30 ms
// first-chunk budget (§10) while still amortising per-chunk gRPC framing.
const (
	// targetChunkMillis is the nominal milliseconds of audio per emitted chunk.
	targetChunkMillis = 20
)

// formatBytesPerSample returns the byte width of one sample in format and
// whether format is a known v1.2 PCM encoding. Unknown formats are never
// coerced to S16LE (ADR-0007 §2.5).
func formatBytesPerSample(format enginev1.PCMFormat) (int, bool) {
	switch format {
	case enginev1.PCMFormat_PCM_S16LE:
		return 2, true
	case enginev1.PCMFormat_PCM_F32LE:
		return 4, true
	default:
		return 0, false
	}
}

// validatePCMChunk enforces the frozen v1.2 PCM payload contract (ADR-0007
// §2.5): known format, mono, positive sample rate, frame-aligned length.
func validatePCMChunk(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error {
	bps, ok := formatBytesPerSample(format)
	if !ok {
		return fmt.Errorf("enginesdk: unsupported PCM format %v (v1.2 accepts PCM_S16LE or PCM_F32LE)", format)
	}
	if channels != 1 {
		return fmt.Errorf("enginesdk: unsupported channel count %d (v1.2 requires mono channels=1)", channels)
	}
	if sampleRate == 0 {
		return fmt.Errorf("enginesdk: sample rate must be > 0")
	}
	frameBytes := int(channels) * bps
	if len(pcm)%frameBytes != 0 {
		return fmt.Errorf("enginesdk: PCM length %d is not frame-aligned (frame size %d bytes for %dch %s)",
			len(pcm), frameBytes, channels, format)
	}
	return nil
}

// chunkByteSize computes the target chunk size in bytes for the given stream
// format (SPEC_V2 §2.2). Returns 0 if the format is degenerate (invalid format,
// zero rate or channels) so callers can reject/normalise rather than defaulting
// unknown formats to S16LE.
func chunkByteSize(sampleRate, channels uint32, format enginev1.PCMFormat) int {
	if sampleRate == 0 || channels == 0 {
		return 0
	}
	bps, ok := formatBytesPerSample(format)
	if !ok {
		return 0
	}
	frames := int(sampleRate) * targetChunkMillis / 1000
	if frames <= 0 {
		return 0
	}
	return frames * int(channels) * bps
}

// chunkTargetBytes returns the flush target for a validated stream format.
// When the nominal 20 ms window rounds to zero frames (rates below 50 Hz for
// integer frame counts), fall back to one frame so low-rate engines still emit
// frame-aligned chunks (ADR-0007 §2.5) instead of a 1-byte misaligned target.
// Returns 0 only for degenerate input.
func chunkTargetBytes(sampleRate, channels uint32, format enginev1.PCMFormat) int {
	if size := chunkByteSize(sampleRate, channels, format); size > 0 {
		return size
	}
	if sampleRate == 0 || channels == 0 {
		return 0
	}
	bps, ok := formatBytesPerSample(format)
	if !ok {
		return 0
	}
	return int(channels) * bps
}

// emitFunc sends one fully-formed AudioChunk downstream (onto the gRPC stream).
// It returns the stream's error so the chunker stops promptly on cancel.
type emitFunc func(*enginev1.AudioChunk) error

// chunker re-frames the arbitrary-sized PCM buffers an Engine pushes into the
// §2.2 target chunk size and forwards each via emit. It also interleaves
// IndexMark / Progress events in causal order (§2.4): any event flushes the
// pending PCM first so the event arrives after the audio that precedes it.
//
// v1.2 strictness (ADR-0007 §2.5): every non-empty WritePCM is validated
// (known format, mono, rate > 0, frame-aligned) and one constant
// (sample_rate, channels, format) is required for the whole Synthesize call; a
// mid-utterance change returns an error before anything invalid reaches the
// stream.
//
// The chunker is NOT safe for concurrent use; the SDK drives it from a single
// Synthesize goroutine. It allocates one reusable buffer per Synthesize call;
// emitted chunks copy out of it (the gRPC codec takes ownership of the bytes it
// marshals, so the buffer must not be aliased across sends).
type chunker struct {
	emit emitFunc

	// Stream format of the current utterance, pinned by the first non-empty
	// WritePCM. Any later mismatch is a synth failure (ADR-0007 §2.5).
	rate       uint32
	channels   uint32
	format     enginev1.PCMFormat
	haveFormat bool

	buf        []byte // pending PCM not yet flushed
	target     int    // target flush size in bytes for the current format
	pcmFlushed bool   // whether any PCM chunk has been emitted yet (first-chunk rule)
}

func newChunker(emit emitFunc) *chunker {
	return &chunker{emit: emit}
}

// writePCM validates and appends pcm, then emits whole target-sized chunks.
// The first PCM chunk after any leading events emits IMMEDIATELY (even if
// smaller than target) — the §2.2 first-chunk-as-early-as-possible rule — and
// is capped at the target slice size, so first-chunk latency is bounded by
// synth-start (not fill) AND every on-the-wire AudioChunk respects the target.
// Leading Mark/Progress events do not count as a flushed PCM chunk (P2-3).
func (c *chunker) writePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error {
	if len(pcm) == 0 {
		return nil
	}
	if err := validatePCMChunk(pcm, sampleRate, channels, format); err != nil {
		return err
	}
	if !c.haveFormat {
		c.haveFormat = true
		c.rate, c.channels, c.format = sampleRate, channels, format
		c.target = chunkTargetBytes(sampleRate, channels, format)
	} else if sampleRate != c.rate || channels != c.channels || format != c.format {
		return fmt.Errorf(
			"enginesdk: PCM format changed mid-utterance: have %dHz/%dch/%s, got %dHz/%dch/%s",
			c.rate, c.channels, c.format, sampleRate, channels, format)
	}
	if c.target <= 0 {
		// Unreachable after validation (known format, mono, rate > 0); never
		// fall back to an unaligned 1-byte target.
		return fmt.Errorf("enginesdk: cannot compute chunk target for %dHz/%dch/%s", c.rate, c.channels, c.format)
	}

	c.buf = append(c.buf, pcm...)

	// First-chunk rule (SPEC_V2 §2.2): emit ONE target-sized slice as soon as
	// we have target bytes (or, if the engine handed us a sub-target buffer in
	// the very first WritePCM, emit that smaller slice so the first-chunk
	// latency clock stops on synth-start rather than fill). After the first
	// emit we drop into the steady-state slicing loop on the remainder, so a
	// huge first WritePCM (piper VITS hands a whole sentence at once) never
	// goes onto the wire as a single oversized AudioChunk — it is sliced just
	// like a steady-state buffer.
	if !c.pcmFlushed {
		first := c.target
		if first > len(c.buf) {
			first = len(c.buf)
		}
		if err := c.emitChunk(c.buf[:first]); err != nil {
			return err
		}
		c.buf = c.buf[first:]
	}
	// Steady state: emit whole target-sized chunks, keep the remainder buffered.
	for len(c.buf) >= c.target {
		if err := c.emitChunk(c.buf[:c.target]); err != nil {
			return err
		}
		c.buf = c.buf[c.target:]
	}
	return nil
}

// flush emits all pending PCM as one chunk (used before an event, and at
// end-of-stream). The pending buffer at these points is bounded by the target
// chunk size by construction, so flush carries the end-of-stream tail bytes
// (< target).
func (c *chunker) flush() error {
	if len(c.buf) == 0 {
		return nil
	}
	if err := c.emitChunk(c.buf); err != nil {
		return err
	}
	c.buf = c.buf[:0]
	return nil
}

// emitChunk copies pcm into a fresh AudioChunk and sends it. The copy is
// required: the gRPC codec marshals asynchronously relative to the chunker
// reusing c.buf, so the bytes must not be aliased. Emitting PCM marks the
// first-chunk rule satisfied.
func (c *chunker) emitChunk(pcm []byte) error {
	out := make([]byte, len(pcm))
	copy(out, pcm)
	c.pcmFlushed = true
	return c.emit(&enginev1.AudioChunk{
		Pcm:        out,
		SampleRate: c.rate,
		Channels:   c.channels,
		Format:     c.format,
	})
}

// mark flushes pending PCM then emits a pure-event IndexMark chunk at the
// current stream position (SPEC_V2 §2.4 causal order; §2.2 events sent
// immediately, not deferred). A leading mark does not disable the first-chunk
// early-flush rule for the first PCM that follows it.
func (c *chunker) mark(name string) error {
	if err := c.flush(); err != nil {
		return err
	}
	return c.emit(&enginev1.AudioChunk{
		Event: &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: name}},
	})
}

// progress flushes pending PCM then emits a pure-event Progress chunk.
func (c *chunker) progress(percent uint32) error {
	if err := c.flush(); err != nil {
		return err
	}
	return c.emit(&enginev1.AudioChunk{
		Event: &enginev1.AudioChunk_Progress{Progress: &enginev1.Progress{Percent: percent}},
	})
}

// close flushes any trailing PCM at end of Synthesize.
func (c *chunker) close() error {
	return c.flush()
}
