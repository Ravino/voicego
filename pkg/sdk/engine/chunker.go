package engine

import (
	enginev1 "voicego/pkg/api/engine/v1"
)

// Default chunk sizing (SPEC_V2 §2.2): target 20–40 ms of audio per AudioChunk.
// We aim at the low end (≈20 ms) so the FIRST chunk satisfies the ≤30 ms
// first-chunk budget (§10) while still amortising per-chunk gRPC framing.
const (
	// targetChunkMillis is the nominal milliseconds of audio per emitted chunk.
	targetChunkMillis = 20
	// minChannels guards the byte-math when an engine reports 0 channels.
	minChannels = 1
)

// chunkByteSize computes the target chunk size in bytes for the given stream
// format (SPEC_V2 §2.2). Returns 0 if the format is degenerate (the chunker
// then flushes whatever it has on every WritePCM, never buffering).
func chunkByteSize(sampleRate, channels uint32, format enginev1.PCMFormat) int {
	if sampleRate == 0 {
		return 0
	}
	ch := int(channels)
	if ch < minChannels {
		ch = minChannels
	}
	bytesPerSample := 2 // S16LE
	if format == enginev1.PCMFormat_PCM_F32LE {
		bytesPerSample = 4
	}
	frames := int(sampleRate) * targetChunkMillis / 1000
	if frames <= 0 {
		return 0
	}
	return frames * ch * bytesPerSample
}

// emitFunc sends one fully-formed AudioChunk downstream (onto the gRPC stream).
// It returns the stream's error so the chunker stops promptly on cancel.
type emitFunc func(*enginev1.AudioChunk) error

// chunker re-frames the arbitrary-sized PCM buffers an Engine pushes into the
// §2.2 target chunk size and forwards each via emit. It also interleaves
// IndexMark / Progress events in causal order (§2.4): any event flushes the
// pending PCM first so the event arrives after the audio that precedes it.
//
// The chunker is NOT safe for concurrent use; the SDK drives it from a single
// Synthesize goroutine. It allocates one reusable buffer per Synthesize call;
// emitted chunks copy out of it (the gRPC codec takes ownership of the bytes it
// marshals, so the buffer must not be aliased across sends).
type chunker struct {
	emit emitFunc

	// Stream format of the currently-buffered PCM. A format change flushes the
	// pending buffer first (each chunk is single-format on the wire, §2.1).
	rate     uint32
	channels uint32
	format   enginev1.PCMFormat

	buf     []byte // pending PCM not yet flushed
	target  int    // target flush size in bytes for the current format (0 => flush-always)
	flushed bool   // whether any chunk has been emitted yet (first-chunk rule)
}

func newChunker(emit emitFunc) *chunker {
	return &chunker{emit: emit}
}

// writePCM appends pcm and emits whole target-sized chunks. The first call
// with any samples emits ONE chunk immediately (the §2.2 first-chunk-as-early-
// as-possible rule) capped at the target slice size, so first-chunk latency is
// bounded by synth-start (not fill) AND every on-the-wire AudioChunk respects
// the §2.2 target. The remainder of a huge first WritePCM is then sliced by
// the steady-state loop, never sent as a single oversized chunk.
func (c *chunker) writePCM(pcm []byte, sampleRate, channels uint32, format enginev1.PCMFormat) error {
	if len(pcm) == 0 {
		return nil
	}
	// A format/rate/channel change ends the current chunk run: flush the
	// pending buffer under the OLD format before switching (each AudioChunk is
	// single-format on the wire, §2.1).
	if len(c.buf) > 0 && (sampleRate != c.rate || channels != c.channels || format != c.format) {
		if err := c.flush(); err != nil {
			return err
		}
	}
	c.rate, c.channels, c.format = sampleRate, channels, format
	c.target = chunkByteSize(sampleRate, channels, format)

	c.buf = append(c.buf, pcm...)

	if c.target == 0 {
		// Degenerate format: never buffer, flush all.
		return c.flush()
	}

	// First-chunk rule (SPEC_V2 §2.2): emit ONE target-sized slice as soon as
	// we have target bytes (or, if the engine handed us a sub-target buffer in
	// the very first WritePCM, emit that smaller slice so the first-chunk
	// latency clock stops on synth-start rather than fill). After the first
	// emit we drop into the steady-state slicing loop on the remainder, so a
	// huge first WritePCM (piper VITS hands a whole sentence at once) never
	// goes onto the wire as a single oversized AudioChunk — it is sliced just
	// like a steady-state buffer. This is the §10 ≤30 ms first-chunk budget
	// (the smaller-than-target sub-buffer path) reconciled with the §2.2
	// target-chunk-size guarantee (the slice-the-rest path) at the source.
	if !c.flushed {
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

// flush emits all pending PCM as one chunk (used on a degenerate-format
// fall-through, a format change, before an event, and at end-of-stream).
// The pending buffer at these points is bounded by the target chunk size by
// construction (the steady-state slicing loop and the first-chunk rule both
// keep len(buf) < target on exit), so flush is not where the on-the-wire size
// guarantee comes from — it is where end-of-stream tail bytes < target land.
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
// reusing c.buf, so the bytes must not be aliased.
func (c *chunker) emitChunk(pcm []byte) error {
	out := make([]byte, len(pcm))
	copy(out, pcm)
	c.flushed = true
	return c.emit(&enginev1.AudioChunk{
		Pcm:        out,
		SampleRate: c.rate,
		Channels:   c.channels,
		Format:     c.format,
	})
}

// mark flushes pending PCM then emits a pure-event IndexMark chunk at the
// current stream position (SPEC_V2 §2.4 causal order; §2.2 events sent
// immediately, not deferred).
func (c *chunker) mark(name string) error {
	if err := c.flush(); err != nil {
		return err
	}
	c.flushed = true
	return c.emit(&enginev1.AudioChunk{
		Event: &enginev1.AudioChunk_Mark{Mark: &enginev1.IndexMark{Name: name}},
	})
}

// progress flushes pending PCM then emits a pure-event Progress chunk.
func (c *chunker) progress(percent uint32) error {
	if err := c.flush(); err != nil {
		return err
	}
	c.flushed = true
	return c.emit(&enginev1.AudioChunk{
		Event: &enginev1.AudioChunk_Progress{Progress: &enginev1.Progress{Percent: percent}},
	})
}

// close flushes any trailing PCM at end of Synthesize.
func (c *chunker) close() error {
	return c.flush()
}
