// SPDX-License-Identifier: AGPL-3.0-or-later

package dispatch

// segment.go — sentence-boundary splitting for the SPEAK text the
// dispatcher forwards to the engine plugin (BUG 2 mitigation,
// 2026-06-05). The owner-critical flat-review pattern from real Orca
// usage is: large blocks of text (KB-scale paragraphs) arrive as one
// SPEAK, the user interrupts mid-stream with the next-line key,
// another large block, interrupt again, and so on for minutes. Sending
// each block as a single multi-KB Synthesize keeps the CGo plugin
// (libespeak-ng / libespeak / RHVoice) busy in a long native call
// where ctx cancellation can NOT interrupt the C code mid-synthesis;
// the plugin's internal state then drifts under the cancel storm and
// eventually wedges (no further chunks emitted).
//
// Splitting the input by sentence boundaries and synthesising each
// segment as its own Synthesize call gives:
//   1. Much smaller native calls — the CGo state-corruption surface
//      drops in proportion to per-call duration.
//   2. Cancel becomes "drop pending segments + interrupt current" —
//      far less in-flight CGo work to abort, far less state to leak.
//   3. The bounded-Recv watchdog (3 s inter-chunk) is no longer at
//      risk of false-positive on legitimate long synth: each segment
//      finishes well within the deadline.
//
// SSIP event semantics MUST stay one-BEGIN / one-END per SPEAK; see
// process() — the BEGIN is emitted on the FIRST segment, the END on
// the LAST. Cancel still maps to one 703 CANCEL for the SPEAK as a
// whole — pending segments are dropped without emitting per-segment
// SSIP events.

import (
	"unicode"
	"voicego/internal/types"
)

// splitSentences cuts `text` into utterance-sized segments on sentence
// boundaries, with a soft size target so very long sentences still get
// split (some engines time out on multi-KB inputs).
//
// Boundaries: end-of-sentence punctuation (`. ! ? … 。 ！ ？`) followed
// by whitespace OR end-of-text. Multiple boundary chars in a row
// (e.g. `?!`) collapse to one cut. A boundary inside a number
// (`3.14`), URL, or common abbreviation is NOT a perfect signal — we
// accept the occasional over-split (a slightly shorter segment) as
// preferable to under-split (a wedge-prone monster segment). The cost
// of an over-split is a tiny gap between segments; the cost of an
// under-split is a wedged synthesis stalled for the recvDeadline.
//
// Heuristics:
//   - minSegmentBytes — segments shorter than this are merged with
//     the next (avoids a flood of single-word segments from a
//     fragmenty input). Smaller values increase responsiveness on
//     short ENGINE first-chunk latency; larger values reduce
//     per-segment overhead.
//   - maxSegmentBytes — even if no boundary is found, we cut here so
//     no engine sees more than this many bytes per call. Chosen well
//     below the empirical wedge threshold (~few KB) with room to
//     spare.
//
// Returns the empty slice for an empty / whitespace-only text. Never
// returns a slice with an empty / whitespace-only segment.
func splitSentences(text string) []string {
	const (
		minSegmentBytes = 60
		maxSegmentBytes = 500
	)
	if text == "" {
		return nil
	}

	runes := []rune(text)
	var out []string
	start := 0
	i := 0
	for i < len(runes) {
		r := runes[i]
		isBoundary := r == '.' || r == '!' || r == '?' || r == '…' ||
			r == '。' || r == '！' || r == '？'
		atEnd := i == len(runes)-1
		// Skip over any consecutive boundary runes so "?!" yields one cut.
		j := i
		if isBoundary {
			for j+1 < len(runes) && isBoundaryRune(runes[j+1]) {
				j++
			}
		}
		// Cut condition: boundary followed by whitespace OR end-of-text.
		cut := false
		if isBoundary {
			if atEnd || j == len(runes)-1 {
				cut = true
			} else if j+1 < len(runes) && unicode.IsSpace(runes[j+1]) {
				cut = true
			}
		}
		// Force a cut when the running segment crosses maxSegmentBytes
		// even without a boundary — wedge insurance.
		if !cut && byteLen(runes[start:i+1]) >= maxSegmentBytes {
			cut = true
			j = i
		}
		if cut {
			seg := strings_trim(runes[start : j+1])
			if seg != "" {
				if len(out) > 0 && byteLen(runes[start:j+1]) < minSegmentBytes {
					// merge tiny tail into the previous segment so we
					// don't emit single-word segments
					out[len(out)-1] = out[len(out)-1] + " " + seg
				} else {
					out = append(out, seg)
				}
			}
			start = j + 1
			i = j + 1
			// Skip leading whitespace of next segment
			for i < len(runes) && unicode.IsSpace(runes[i]) {
				start++
				i++
			}
			continue
		}
		i++
	}
	// Tail (no trailing boundary).
	if start < len(runes) {
		seg := strings_trim(runes[start:])
		if seg != "" {
			if len(out) > 0 && byteLen(runes[start:]) < minSegmentBytes {
				out[len(out)-1] = out[len(out)-1] + " " + seg
			} else {
				out = append(out, seg)
			}
		}
	}
	return out
}

func isBoundaryRune(r rune) bool {
	switch r {
	case '.', '!', '?', '…', '。', '！', '？':
		return true
	}
	return false
}

func byteLen(rs []rune) int {
	n := 0
	for _, r := range rs {
		// UTF-8 byte count per rune.
		switch {
		case r < 0x80:
			n++
		case r < 0x800:
			n += 2
		case r < 0x10000:
			n += 3
		default:
			n += 4
		}
	}
	return n
}

func strings_trim(rs []rune) string {
	i := 0
	for i < len(rs) && unicode.IsSpace(rs[i]) {
		i++
	}
	j := len(rs)
	for j > i && unicode.IsSpace(rs[j-1]) {
		j--
	}
	return string(rs[i:j])
}

// dropBeginAndEndSink wraps an EventSink so OnBegin fires AT MOST ONCE
// and OnEnd fires AT MOST ONCE, regardless of how many per-segment
// streams call them. Used by process() to keep the SSIP wire
// 1-BEGIN-1-END contract under sentence-split synthesis (BUG 2 fix,
// 2026-06-05).
//
// OnCancel / OnError / OnIndexMark pass through verbatim — the wrapper
// only filters the lifecycle events that the segmentation duplicates.
// The wrapper is intentionally cheap (single bool flags, no lock):
// per-segment Synthesize is sequential within one process() call, so
// the writes / reads happen on the same goroutine.
type dropBeginAndEndSink struct {
	inner   EventSink
	begun   bool
	ended   bool
	emitEnd bool // set to true ONLY for the LAST segment
}

func (e *dropBeginAndEndSink) OnBegin(id types.MessageID) {
	if e.begun {
		return
	}
	e.begun = true
	e.inner.OnBegin(id)
}

func (e *dropBeginAndEndSink) OnEnd(id types.MessageID) {
	if !e.emitEnd || e.ended {
		return
	}
	e.ended = true
	e.inner.OnEnd(id)
}

func (e *dropBeginAndEndSink) OnCancel(id types.MessageID) {
	e.inner.OnCancel(id)
}

func (e *dropBeginAndEndSink) OnIndexMark(id types.MessageID, name string) {
	e.inner.OnIndexMark(id, name)
}

func (e *dropBeginAndEndSink) OnError(id types.MessageID, err error) {
	e.inner.OnError(id, err)
}

// PauseEventSink pass-through: pause/resume episodes are already deduplicated
// per message by the worker's requestPauseState, so forwarding is enough.
func (e *dropBeginAndEndSink) OnPause(id types.MessageID) {
	if ps, ok := e.inner.(PauseEventSink); ok {
		ps.OnPause(id)
	}
}

func (e *dropBeginAndEndSink) OnResume(id types.MessageID) {
	if ps, ok := e.inner.(PauseEventSink); ok {
		ps.OnResume(id)
	}
}
