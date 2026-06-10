package jack2

// Drain implementation lives in two layers:
//
//  1. writer.serveDrain (writer.go) is the BARRIER. It runs inside the
//     writer goroutine. Because the writer dequeues cmdCh strictly in
//     order and runs each command to completion (synchronous cmd.done
//     handshake), every Sink.Write for the utterance has ALREADY been
//     SRC'd + pushed to the ring before the drain command is dequeued —
//     the drain command is itself the queue-flush sentinel. serveDrain
//     then flushes the SRC filter tail, polls jack_ringbuffer_read_space()
//     until the RT thread has physically consumed every queued byte
//     (read_space == 0), and finally waits ~2 JACK periods so the last
//     consumed period reaches the hardware DAC. A per-utterance playout
//     deadline guards a wedged jackd (wrapped ErrDrainTimeout).
//
//  2. jack2Sink.Drain (jack2.go) submits the drain cmd through the
//     writer, then sleeps drain_fudge_ms wall-clock on the caller's
//     goroutine (NOT the writer). The fudge absorbs residual jackd jitter
//     beyond the trailing-period settle. Architect §4.6 default = 20 ms
//     (matches owner's p=1024@48k ≈ 21 ms). Operator-tunable.
//
// JACK_RT_BUG.md "Drain early-return" REDESIGN (2026-05-25):
//
//	The cumulative drained_frames counter was architecturally broken in
//	multi-utterance flow. The discard-on-idle in the RT callback (from the
//	UAF fix) bumped drained_frames by the discarded frames, and that bump
//	PERSISTED across utterances. Each utterance's writtenFinal was local;
//	the cumulative drained_frames (prior utterances + discards) ended up
//	>> utterance N+1's writtenFinal, so Drain saw drained>=writtenFinal
//	immediately, returned early, and the next RT-callback cycle's
//	idle-discard cut the real audio. Symptom on hardware: phrase 1 plays
//	fully; phrases 2..N return END in ~390 ms with silence. Three patches
//	over the counter all passed stub tests and all failed on hardware.
//
//	The counter model is wrong. The redesign uses a ringbuffer-empty
//	barrier: jack_ringbuffer_read_space() is the authoritative source of
//	truth and is SPSC-safe to read from the writer goroutine (writer
//	pointer cached, read pointer atomic with libjack's memory barrier).
//	read_space == 0 means the RT thread consumed every byte. There is NO
//	cumulative counter, so per-utterance state is naturally fresh — the
//	idle-discard advancing the read pointer between utterances simply makes
//	read_space reach 0 sooner, which is correct. The trailing-period wait
//	covers JACK's internal output buffer; the deadline guards a wedged
//	jackd. The per-utterance utterFrames tally (writer.utterFrames, reset
//	at stream start) feeds ONLY the deadline (utteranceDur), never the
//	barrier — it is per-utterance, so it never carries stale frames.
//
// SRC group delay (~10-20 samples = ~0.4 ms at 48 kHz via
// SRC_SINC_FASTEST) is flushed into the ring before the poll loop, so the
// barrier accounts for it exactly (the flushed tail must be consumed for
// read_space to reach 0) rather than dropping it.
