//go:build jack_real

// Package jack2 backend selected by the jack_real build tag. Requires
// libjack-jackd2-dev + libsamplerate0-dev (pkg-config --exists jack
// samplerate).
//
// CGO justification: see package doc in jack2.go and PHASE2_AUDIO_NOTES.md
// §3.1. JACK + libsamplerate have no pure-Go equivalents that meet the
// SPEC §13 latency budget.
package jack2

// #cgo pkg-config: jack samplerate
// #include <jack/jack.h>
// #include <jack/ringbuffer.h>
// #include <samplerate.h>
// #include <stdint.h>
// #include <stdlib.h>
// #include <string.h>
// #include <stdatomic.h>
// #include <time.h>
//
// // voicego_jack_ctx is the per-Sink context the process callback owns.
// // The callback is registered via jack_set_process_callback with this
// // pointer as user data; from the RT thread we touch only the lock-free
// // ringbuffer + one _Atomic uint64_t underrun counter + an _Atomic int
// // active gate + a memset on the port buffers.
// // NO Go runtime entry; NO allocation; NO syscall.
// //
// // JACK_RT_BUG.md redesign (2026-05-25): the former drained_frames
// // counter is GONE. Drain no longer compares a cumulative consumed-frame
// // counter against a per-utterance written total (that model returned
// // early on utterance 2+ because the RT idle-discard's bump persisted
// // across utterances). Drain now polls jack_ringbuffer_read_space() from
// // the writer goroutine instead — so the RT thread no longer maintains
// // any consumed-frame counter at all.
// typedef struct {
//     jack_ringbuffer_t *rb;            // SPSC; writer = Go, reader = RT
//     jack_port_t       *port_l;
//     jack_port_t       *port_r;
//     _Atomic uint64_t   underruns;      // periods that had to silence-pad
//     _Atomic int        active;         // 1 while the Go writer is streaming
// } voicego_jack_ctx;
//
// // voicego_jack_process is the pure-C process callback. Invoked by
// // jackd's SCHED_FIFO RT thread every period (~21 ms at p=1024@48k).
// //
// // SPSC contract (JACK_RT_BUG.md fix, 2026-05-24): this thread is the
// // SOLE reader of ctx->rb. It mutates ONLY the ringbuffer READ pointer
// // (via jack_ringbuffer_read / jack_ringbuffer_read_advance). The Go
// // writer goroutine is the SOLE producer and mutates ONLY the WRITE
// // pointer (jack_ringbuffer_write). NOTHING — not this callback, not the
// // writer — ever calls jack_ringbuffer_reset while the client is
// // activated: reset rewrites BOTH pointers with no barrier and racing it
// // against this live reader corrupts the glibc malloc arena. Discard of a
// // cancelled utterance's tail happens HERE, on the read side, under the
// // active gate (see the active==0 branch below).
// //
// // Contract:
// //   - active==1 (streaming): read up to nframes*8 bytes (stereo float32)
// //     from rb, de-interleave into the two ports, memset-silence + count
// //     an underrun on a short read.
// //   - active==0 (idle / cancelled): the writer has stopped producing and
// //     logically abandoned whatever is still queued. Drain & DISCARD the
// //     residual by advancing the read pointer over everything available
// //     (jack_ringbuffer_read_advance — read-pointer-only, SPSC-legal),
// //     memset-silence both ports, and DO NOT count an underrun (idle
// //     silence is expected, not a glitch — the active-gating that removed
// //     the post-speech WARN spam). The discard advances ONLY the read
// //     pointer; it bumps no counter (JACK_RT_BUG.md redesign: there is no
// //     longer a drained_frames counter to bump — the bump was the dead
// //     cross-utterance accumulator that broke multi-utterance Drain).
// //   - Returns 0 always; non-zero would tell jackd to deactivate us.
// static int voicego_jack_process(jack_nframes_t nframes, void *arg) {
//     voicego_jack_ctx *ctx = (voicego_jack_ctx *)arg;
//     float *out_l = (float *)jack_port_get_buffer(ctx->port_l, nframes);
//     float *out_r = (float *)jack_port_get_buffer(ctx->port_r, nframes);
//     size_t want_bytes = (size_t)nframes * 8u; // stereo float32
//     // Acquire-load the active gate once. Paired with the writer's
//     // release-store in voicego_jack_set_active: an acquire here that
//     // observes active==0 is guaranteed to also observe every write the
//     // writer made before its release-store, so we never see a torn view
//     // of the ringbuffer state relative to the active transition.
//     int active = atomic_load_explicit(&ctx->active, memory_order_acquire);
//
//     // Idle / cancelled: discard any residual on the READ side and
//     // silence the ports. This is the SPSC-legal replacement for the old
//     // jack_ringbuffer_reset-on-cancel (which mutated the write pointer
//     // from the writer thread and corrupted the heap — JACK_RT_BUG.md).
//     if (!active) {
//         size_t avail = jack_ringbuffer_read_space(ctx->rb);
//         if (avail > 0) {
//             // Read-pointer-only advance: SPSC-legal for the sole reader.
//             // No counter bump — drained_frames is gone (JACK_RT_BUG.md
//             // redesign); Drain reads read_space directly instead.
//             jack_ringbuffer_read_advance(ctx->rb, avail);
//         }
//         memset(out_l, 0, (size_t)nframes * sizeof(float));
//         memset(out_r, 0, (size_t)nframes * sizeof(float));
//         return 0;
//     }
//
//     // Use a stack scratch buffer sized for one period. 1024 stereo
//     // float32 frames = 8 KiB — safely within the 8 MiB default stack
//     // jackd gives RT threads (jackd2 default; verified on Debian 13).
//     // For very large nframes (>4096) jackd would also have an issue,
//     // but our owner uses 1024 and JACK's nframes is bounded by
//     // jack_get_buffer_size which we read at Open time.
//     float scratch[2 * 4096];
//     if (nframes > 4096) {
//         // Defensive: bail by memset-silencing both ports. We do not
//         // touch the ringbuffer on this branch so writer keeps its
//         // data; logging happens later via the underrun counter.
//         memset(out_l, 0, want_bytes / 2);
//         memset(out_r, 0, want_bytes / 2);
//         // active==1 here (idle was handled above), so this genuine
//         // fault always counts.
//         atomic_fetch_add_explicit(&ctx->underruns, 1, memory_order_relaxed);
//         return 0;
//     }
//     size_t got = jack_ringbuffer_read(ctx->rb, (char *)scratch, want_bytes);
//     size_t got_frames = got / 8u;
//     // De-interleave got_frames stereo samples into out_l / out_r.
//     for (size_t i = 0; i < got_frames; i++) {
//         out_l[i] = scratch[2 * i + 0];
//         out_r[i] = scratch[2 * i + 1];
//     }
//     if (got_frames < (size_t)nframes) {
//         size_t pad = (size_t)nframes - got_frames;
//         memset(&out_l[got_frames], 0, pad * sizeof(float));
//         memset(&out_r[got_frames], 0, pad * sizeof(float));
//         // active==1 here: a short read while streaming is a genuine
//         // underrun. The idle case (active==0) was handled above and
//         // never reaches this branch, so no gating check is needed.
//         atomic_fetch_add_explicit(&ctx->underruns, 1, memory_order_relaxed);
//     }
//     // No drained_frames bump (JACK_RT_BUG.md redesign): the RT thread's
//     // read of the ringbuffer already advanced the read pointer, which is
//     // what jack_ringbuffer_read_space() (Drain's barrier) observes. The
//     // old cumulative consumed-frame counter is gone.
//     return 0;
// }
//
// // voicego_jack_set_callback wraps jack_set_process_callback with our
// // C function symbol — keeping the cgo Go side free of function-pointer
// // gymnastics. arg is the voicego_jack_ctx*.
// static int voicego_jack_set_callback(jack_client_t *client, void *arg) {
//     return jack_set_process_callback(client, voicego_jack_process, arg);
// }
//
// // voicego_jack_alloc_ctx allocates the per-Sink context on the C
// // heap. Returned pointer must be freed via voicego_jack_free_ctx after
// // jack_client_close.
// static voicego_jack_ctx *voicego_jack_alloc_ctx(void) {
//     voicego_jack_ctx *ctx = (voicego_jack_ctx *)calloc(1, sizeof(*ctx));
//     return ctx;
// }
//
// static void voicego_jack_free_ctx(voicego_jack_ctx *ctx) {
//     if (ctx) free(ctx);
// }
//
// // voicego_jack_client_open wraps the variadic jack_client_open so cgo
// // can call it with a fixed signature. We always use JackNoStartServer
// // and never pass server_name; if either becomes configurable we add
// // another wrapper.
// static jack_client_t *voicego_jack_client_open(const char *name,
//                                                jack_status_t *status) {
//     return jack_client_open(name, JackNoStartServer, status);
// }
//
// // voicego_jack_read_underruns atomically reads and zeroes the underrun
// // counter. Called from the Go monitor goroutine.
// static uint64_t voicego_jack_read_underruns(voicego_jack_ctx *ctx) {
//     return atomic_exchange_explicit(&ctx->underruns, 0,
//                                     memory_order_acq_rel);
// }
//
// // voicego_jack_read_space returns the bytes currently queued in the
// // ringbuffer waiting for the RT thread to consume. This is Drain's
// // ringbuffer-empty barrier (JACK_RT_BUG.md redesign). It is SPSC-safe to
// // call from the Go writer goroutine: jack_ringbuffer_read_space caches
// // the writer pointer (moved only by the writer) and atomically loads the
// // read pointer (moved only by the RT thread, with libjack's barrier).
// static size_t voicego_jack_read_space(voicego_jack_ctx *ctx) {
//     return jack_ringbuffer_read_space(ctx->rb);
// }
//
// // voicego_jack_set_active sets the streaming gate the RT callback
// // consults before counting an underrun. Called from the Go writer
// // goroutine: 1 at stream start, 0 after Drain completes.
// static void voicego_jack_set_active(voicego_jack_ctx *ctx, int active) {
//     atomic_store_explicit(&ctx->active, active, memory_order_release);
// }
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"unsafe"

	"voicego/internal/sink"
)

// realBackend is the libjack-backed jackHandle. Concurrent access:
//   - writeStereo + writeSpace + readSpace: writer goroutine only.
//     None of these touch the ringbuffer READ pointer — that is the RT
//     thread's exclusive domain. readSpace only READS the read pointer
//     (via jack_ringbuffer_read_space), which is the SPSC-legal drain
//     barrier (JACK_RT_BUG.md redesign): the writer never mutates the read
//     side, so polling read_space cannot race the RT reader.
//   - readUnderruns: monitor goroutine only.
type realBackend struct {
	client *C.jack_client_t
	cctx   *C.voicego_jack_ctx
	portL  *C.jack_port_t
	portR  *C.jack_port_t
	ach    sink.AchievedParams
	logger *slog.Logger

	// silence is a C-heap buffer of one period of interleaved stereo
	// float32 zeros, allocated once at Open. prefillSilence writes from
	// it into the ringbuffer at stream start so the prefill path does
	// not allocate. silenceCap is its size in stereo frames.
	silence    *C.char
	silenceCap int

	closeOnce sync.Once
}

// defaultOpenBackend opens a JACK client + SRC state following the
// DESIGN_PHASE2.md §4 sequence.
func defaultOpenBackend(ctx context.Context, cfg extraConfig, pcm sink.PCMFormat, logger *slog.Logger) (jackHandle, resampler, error) {
	_ = ctx

	// 1. Open the jack client. Try JackUseExactName first; fall back to
	//    a suffixed name on JackNameNotUnique.
	cname := C.CString(cfg.ClientName)
	defer C.free(unsafe.Pointer(cname))
	var status C.jack_status_t
	client := C.voicego_jack_client_open(cname, &status)
	if client == nil {
		return nil, nil, fmt.Errorf("%w: status=0x%x", ErrClientOpenFailed, uint32(status))
	}

	// 2. Allocate per-Sink context for the C process callback.
	cctx := C.voicego_jack_alloc_ctx()
	if cctx == nil {
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: calloc voicego_jack_ctx returned NULL", ErrOpenFailed)
	}

	// 3. Register output ports.
	cportL := C.CString("out_1")
	defer C.free(unsafe.Pointer(cportL))
	cportR := C.CString("out_2")
	defer C.free(unsafe.Pointer(cportR))
	ctype := C.CString("32 bit float mono audio") // JACK_DEFAULT_AUDIO_TYPE expanded
	defer C.free(unsafe.Pointer(ctype))

	portL := C.jack_port_register(client, cportL, ctype, C.JackPortIsOutput, 0)
	if portL == nil {
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: out_1", ErrPortRegisterFailed)
	}
	portR := C.jack_port_register(client, cportR, ctype, C.JackPortIsOutput, 0)
	if portR == nil {
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: out_2", ErrPortRegisterFailed)
	}
	cctx.port_l = portL
	cctx.port_r = portR

	// 4. Allocate the SPSC ringbuffer sized to RingbufferPeriods *
	//    period * stereoBytesPerFrame.
	rate := int(C.jack_get_sample_rate(client))
	period := int(C.jack_get_buffer_size(client))
	if rate <= 0 || period <= 0 {
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: invalid jack params rate=%d period=%d", ErrOpenFailed, rate, period)
	}
	ringSize := period * cfg.RingbufferPeriods * stereoBytesPerFrame
	rb := C.jack_ringbuffer_create(C.size_t(ringSize))
	if rb == nil {
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: size=%d", ErrRingbufferAllocFailed, ringSize)
	}
	// mlock so the RT thread never page-faults reading it.
	if rc := C.jack_ringbuffer_mlock(rb); rc != 0 && logger != nil {
		logger.Warn("jack ringbuffer mlock failed", "rc", int(rc))
	}
	cctx.rb = rb

	// 5. Register the process callback.
	if rc := C.voicego_jack_set_callback(client, unsafe.Pointer(cctx)); rc != 0 {
		C.jack_ringbuffer_free(rb)
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: jack_set_process_callback rc=%d", ErrOpenFailed, int(rc))
	}

	// 6. Activate.
	if rc := C.jack_activate(client); rc != 0 {
		C.jack_ringbuffer_free(rb)
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: rc=%d", ErrActivateFailed, int(rc))
	}

	// 7. Auto-connect. Failures log WARN but do NOT fail Open
	//    (operator may wire via qjackctl).
	connectPort(client, cfg.ClientName, "out_1", cfg.Ports[0], logger)
	connectPort(client, cfg.ClientName, "out_2", cfg.Ports[1], logger)

	// 8. Build the libsamplerate state. SRC scratch buffers are sized
	//    for the worst-case Write chunk (MaxChunkFrames mono input
	//    samples) and allocated once in C memory — see srcResampler.
	r, err := newSRCResampler(pcm.SampleRate, rate, cfg.MaxChunkFrames)
	if err != nil {
		C.jack_deactivate(client)
		C.jack_ringbuffer_free(rb)
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, err
	}

	ach := sink.AchievedParams{
		PeriodFrames: period,
		// libjack does not expose nperiods; the owner runs `-n 3`.
		// Document this approximation in the package comment.
		BufferFrames:    period * 3,
		SampleRate:      rate,
		Channels:        2, // we fan to stereo
		BackendResample: false,
	}

	// 9. Allocate the one-period stereo-silence buffer (Fix C pre-fill).
	//    calloc gives zeroed memory == float32 0.0 == silence. Allocated
	//    once so prefillSilence never allocates on the stream-start path.
	silenceBytes := C.size_t(period) * C.size_t(stereoBytesPerFrame)
	silence := (*C.char)(C.calloc(1, silenceBytes))
	if silence == nil {
		r.close()
		C.jack_deactivate(client)
		C.jack_ringbuffer_free(rb)
		C.voicego_jack_free_ctx(cctx)
		C.jack_client_close(client)
		return nil, nil, fmt.Errorf("%w: calloc silence buffer (%d bytes)", ErrOpenFailed, int(silenceBytes))
	}

	return &realBackend{
		client:     client,
		cctx:       cctx,
		portL:      portL,
		portR:      portR,
		ach:        ach,
		logger:     logger,
		silence:    silence,
		silenceCap: period,
	}, r, nil
}

// connectPort wires our local out_N port to a system playback port.
// Failures are non-fatal; the operator can connect manually.
func connectPort(client *C.jack_client_t, localClient, localPort, systemPort string, logger *slog.Logger) {
	// libjack may rename the client when the requested name is already taken
	// (unless JackUseExactName is passed). Always connect using the ACTUAL
	// client name libjack assigned; otherwise jack_connect silently fails and
	// playback is silent until manual wiring.
	actualClient := localClient
	if name := C.jack_get_client_name(client); name != nil {
		actualClient = C.GoString(name)
	}
	srcStr := actualClient + ":" + localPort
	csrc := C.CString(srcStr)
	defer C.free(unsafe.Pointer(csrc))
	cdst := C.CString(systemPort)
	defer C.free(unsafe.Pointer(cdst))
	if rc := C.jack_connect(client, csrc, cdst); rc != 0 && logger != nil {
		logger.Warn("jack_connect failed",
			"src", srcStr, "dst", systemPort, "rc", int(rc))
	}
}

func (b *realBackend) writeStereo(stereo []byte) int {
	if len(stereo) == 0 {
		return 0
	}
	return int(C.jack_ringbuffer_write(b.cctx.rb,
		(*C.char)(unsafe.Pointer(&stereo[0])),
		C.size_t(len(stereo))))
}

func (b *realBackend) writeSpace() int {
	return int(C.jack_ringbuffer_write_space(b.cctx.rb))
}

// readSpace returns the bytes still queued for the RT thread. Drain's
// ringbuffer-empty barrier polls this from the writer goroutine; see the
// jackHandle.readSpace contract and serveDrain.
func (b *realBackend) readSpace() int {
	return int(C.voicego_jack_read_space(b.cctx))
}

func (b *realBackend) periodSleep() int64 {
	rate := b.ach.SampleRate
	if rate <= 0 {
		return int64(time.Millisecond)
	}
	return int64(time.Second) * int64(b.ach.PeriodFrames) / int64(rate)
}

func (b *realBackend) setActive(active bool) {
	v := C.int(0)
	if active {
		v = 1
	}
	C.voicego_jack_set_active(b.cctx, v)
}

// prefillSilence writes up to frames of stereo silence from the
// preallocated C silence buffer into the ringbuffer. Capped at one
// period (silenceCap); the writer only ever asks for one period at
// stream start. Returns the stereo frames actually written.
func (b *realBackend) prefillSilence(frames int) int {
	if frames <= 0 || b.silence == nil {
		return 0
	}
	if frames > b.silenceCap {
		frames = b.silenceCap
	}
	want := frames * stereoBytesPerFrame
	n := int(C.jack_ringbuffer_write(b.cctx.rb, b.silence, C.size_t(want)))
	return n / stereoBytesPerFrame
}

func (b *realBackend) readUnderruns() uint64 {
	return uint64(C.voicego_jack_read_underruns(b.cctx))
}

func (b *realBackend) achieved() sink.AchievedParams { return b.ach }

func (b *realBackend) close() error {
	var err error
	b.closeOnce.Do(func() {
		if rc := C.jack_deactivate(b.client); rc != 0 {
			err = errors.Join(err, fmt.Errorf("jack_deactivate rc=%d", int(rc)))
		}
		if rc := C.jack_client_close(b.client); rc != 0 {
			err = errors.Join(err, fmt.Errorf("jack_client_close rc=%d", int(rc)))
		}
		// Ringbuffer + ctx freed AFTER client close so the RT thread
		// is guaranteed to have stopped before we yank its memory.
		C.jack_ringbuffer_free(b.cctx.rb)
		C.voicego_jack_free_ctx(b.cctx)
		if b.silence != nil {
			C.free(unsafe.Pointer(b.silence))
			b.silence = nil
		}
	})
	return err
}

// srcResampler wraps libsamplerate SRC_STATE for the real build.
//
// Allocation discipline (Fix B, real-hw underrun fix 2026-05-24): the
// SRC input and output float buffers live in C memory, allocated ONCE
// here via C.malloc and freed in close(). This means SRC_DATA.data_in
// and SRC_DATA.data_out point at C — not Go — memory, so:
//
//   - No runtime.Pinner: there are no Go pointers inside the SRC_DATA
//     struct that cgo's pointer rules would reject, so we don't need to
//     Pin/Unpin (which take runtime locks and can stall the writer past
//     the JACK period deadline → underrun).
//   - No per-call make([]float32, …): the previous code allocated the
//     int16→float scratch every process() call, inviting GC pressure on
//     the writer goroutine. Now the scratch is reused.
//
// The int16→float32 conversion (C.src_short_to_float_array) is allowed
// to take the caller's Go &inMono[0] as the SOURCE arg — cgo permits
// passing a Go pointer as a direct C-call argument; it just writes into
// the C destination buffer. The Go pointer never gets stored in a
// struct that crosses into C.
type srcResampler struct {
	state   *C.SRC_STATE
	ratio   C.double
	dstRate int // fixed output/device rate; ratio = dstRate / inputRate
	closeFn sync.Once

	// inBuf / outBuf are C-heap float32 buffers. inCap / outCap are
	// their capacities in float32 samples (mono). Sized at construction
	// for the worst-case Write chunk; never resized.
	inBuf  *C.float
	outBuf *C.float
	inCap  int
	outCap int
}

func newSRCResampler(srcRate, dstRate, maxInFrames int) (*srcResampler, error) {
	if maxInFrames <= 0 {
		return nil, fmt.Errorf("%w: maxInFrames must be > 0, got %d", ErrSRCInitFailed, maxInFrames)
	}
	var cerr C.int
	// SRC_SINC_FASTEST, 1 channel (mono — fan-out happens after SRC).
	state := C.src_new(C.SRC_SINC_FASTEST, 1, &cerr)
	if state == nil {
		return nil, fmt.Errorf("%w: src_new error %d", ErrSRCInitFailed, int(cerr))
	}

	inCap := maxInFrames
	// Variant C: the input rate is per-utterance (setInputRate), so size the
	// output buffer for the WORST case — the lowest supported input rate,
	// which yields the largest upsampling ratio and the most output samples.
	// Using srcRate alone would underflow if a later utterance arrives at a
	// lower rate (e.g. open at 22050 then a 16000 engine), overrunning the
	// fixed C buffer. minSupportedInputRate bounds this once at Open; if the
	// open-time rate itself is lower still, honour it.
	worst := minSupportedInputRate
	if srcRate > 0 && srcRate < worst {
		worst = srcRate
	}
	outCap := maxOutSamples(maxInFrames, worst, dstRate)

	inBuf := (*C.float)(C.malloc(C.size_t(inCap) * C.size_t(unsafe.Sizeof(C.float(0)))))
	if inBuf == nil {
		C.src_delete(state)
		return nil, fmt.Errorf("%w: malloc SRC input buffer (%d samples)", ErrSRCInitFailed, inCap)
	}
	outBuf := (*C.float)(C.malloc(C.size_t(outCap) * C.size_t(unsafe.Sizeof(C.float(0)))))
	if outBuf == nil {
		C.free(unsafe.Pointer(inBuf))
		C.src_delete(state)
		return nil, fmt.Errorf("%w: malloc SRC output buffer (%d samples)", ErrSRCInitFailed, outCap)
	}

	return &srcResampler{
		state:   state,
		ratio:   C.double(dstRate) / C.double(srcRate),
		dstRate: dstRate,
		inBuf:   inBuf,
		outBuf:  outBuf,
		inCap:   inCap,
		outCap:  outCap,
	}, nil
}

// setInputRate recomputes the SRC ratio for a new per-utterance input rate
// and resets the converter (Variant C). See the resampler.setInputRate
// contract. A non-positive rate is ignored so a degenerate caps value
// cannot zero the ratio.
func (r *srcResampler) setInputRate(inputRate int) {
	if inputRate > 0 && r.dstRate > 0 {
		r.ratio = C.double(r.dstRate) / C.double(inputRate)
	}
	r.reset()
}

func (r *srcResampler) process(inMono []int16, outMono []float32, endOfInput bool) (int, error) {
	// A zero-length input is only meaningful as a filter-tail flush
	// (endOfInput=true): libsamplerate emits its internal group-delay
	// samples (~10-20 at SRC_SINC_FASTEST) when fed end_of_input with no
	// new input. Without endOfInput an empty input is a genuine no-op.
	// (Fix 2, JACK_RT_BUG.md: serveDrain calls this on the normal stream-
	// end path so the last few ms of each utterance are not dropped.)
	if len(inMono) == 0 && !endOfInput {
		return 0, nil
	}
	if len(inMono) > r.inCap {
		return 0, fmt.Errorf("%w: input %d samples exceeds SRC input capacity %d",
			ErrSRCProcessFailed, len(inMono), r.inCap)
	}

	// int16 → float32 directly into the C input buffer. The source is
	// the caller's Go slice (allowed as a direct C-call arg); the dest
	// is C memory, so nothing Go-pointed is stored in SRC_DATA below.
	// Skip the conversion entirely on a pure flush (no input samples).
	if len(inMono) > 0 {
		C.src_short_to_float_array(
			(*C.short)(unsafe.Pointer(&inMono[0])),
			r.inBuf,
			C.int(len(inMono)),
		)
	}

	maxOut := len(outMono)
	if maxOut > r.outCap {
		maxOut = r.outCap
	}
	if maxOut <= 0 {
		return 0, fmt.Errorf("%w: output buffer has zero capacity", ErrSRCProcessFailed)
	}

	inFrames := len(inMono)
	inFloats := unsafe.Slice(r.inBuf, r.inCap)
	produced := 0
	consumed := 0

	// Stage 1: feed the input, looping on input_frames_used. When the output
	// buffer fills, src_process consumes only a prefix of the input and
	// reports it in input_frames_used; the old single-call code returned the
	// generated output and silently dropped the unconsumed remainder. We loop
	// until all input is consumed, and return an error if the caller's fixed
	// output buffer cannot hold the result (never truncate).
	for consumed < inFrames {
		remainingOut := maxOut - produced
		if remainingOut <= 0 {
			return produced, fmt.Errorf("%w: output buffer %d samples too small: consumed %d of %d input samples",
				ErrSRCProcessFailed, maxOut, consumed, inFrames)
		}
		// SRC_DATA points entirely at C memory → no Go pointers → no
		// runtime.Pinner needed.
		var data C.SRC_DATA
		data.data_in = &inFloats[consumed]
		data.input_frames = C.long(inFrames - consumed)
		data.data_out = r.outBuf
		data.output_frames = C.long(remainingOut)
		data.src_ratio = r.ratio
		data.end_of_input = 0

		if rc := C.src_process(r.state, &data); rc != 0 {
			return produced, fmt.Errorf("%w: rc=%d", ErrSRCProcessFailed, int(rc))
		}
		used := int(data.input_frames_used)
		gen := int(data.output_frames_gen)
		if used < 0 || used > inFrames-consumed {
			return produced, fmt.Errorf("%w: invalid input_frames_used=%d (remaining %d)",
				ErrSRCProcessFailed, used, inFrames-consumed)
		}
		if gen < 0 || gen > remainingOut {
			return produced, fmt.Errorf("%w: invalid output_frames_gen=%d (capacity %d)",
				ErrSRCProcessFailed, gen, remainingOut)
		}
		if gen == remainingOut {
			// The output buffer filled completely. libsamplerate may have
			// consumed all input yet still hold generated/pending output in
			// its internal buffer, so returning now would silently truncate
			// the chunk. Fail loud instead; the fixed scratch is sized for
			// the supported input floor so this only fires below it.
			return produced, fmt.Errorf("%w: output buffer %d samples saturated after %d of %d input samples",
				ErrSRCProcessFailed, maxOut, consumed+used, inFrames)
		}
		if gen > 0 {
			// Single copy from the C output buffer into the caller's reused Go
			// buffer. Zero-alloc (the destination is preallocated on the
			// writer); keeps mono→stereo reading from Go memory unchanged.
			copy(outMono[produced:produced+gen], unsafe.Slice((*float32)(unsafe.Pointer(r.outBuf)), gen))
			produced += gen
		}
		consumed += used
		if used == 0 && gen == 0 {
			return produced, fmt.Errorf("%w: src_process made no progress (consumed %d of %d input samples)",
				ErrSRCProcessFailed, consumed, inFrames)
		}
	}

	// Stage 2: flush the resampler's internal filter tail at end of stream.
	if endOfInput {
		for {
			remainingOut := maxOut - produced
			if remainingOut <= 0 {
				return produced, fmt.Errorf("%w: output buffer %d samples too small for SRC flush tail",
					ErrSRCProcessFailed, maxOut)
			}
			var data C.SRC_DATA
			data.data_in = r.inBuf
			data.input_frames = 0
			data.data_out = r.outBuf
			data.output_frames = C.long(remainingOut)
			data.src_ratio = r.ratio
			data.end_of_input = 1

			if rc := C.src_process(r.state, &data); rc != 0 {
				return produced, fmt.Errorf("%w: flush rc=%d", ErrSRCProcessFailed, int(rc))
			}
			gen := int(data.output_frames_gen)
			if gen < 0 || gen > remainingOut {
				return produced, fmt.Errorf("%w: invalid flush output_frames_gen=%d (capacity %d)",
					ErrSRCProcessFailed, gen, remainingOut)
			}
			if gen == 0 {
				break
			}
			copy(outMono[produced:produced+gen], unsafe.Slice((*float32)(unsafe.Pointer(r.outBuf)), gen))
			produced += gen
		}
	}

	return produced, nil
}

// reset returns libsamplerate's SRC_STATE to its fresh, start-of-stream
// condition by calling src_reset. The previous utterance's drain ran
// src_process with end_of_input=1 (the flushResampler tail flush), which
// leaves the state machine in EOF mode: every later src_process for new
// input returns 0 output frames until the state is reset. src_reset clears
// libsamplerate's internal input buffer and moves the state machine back to
// fresh, so the next utterance resamples normally.
//
// It is idempotent: src_reset on an already-fresh state is harmless. Called
// once per utterance from the writer goroutine in the !streaming re-arm
// branch, BEFORE the first process() of the new stream — off the per-chunk
// hot path. It touches ONLY libsamplerate's internal state; it does NOT
// touch the JACK ringbuffer pointers (SPSC contract intact).
func (r *srcResampler) reset() {
	if r.state != nil {
		C.src_reset(r.state)
	}
}

func (r *srcResampler) close() {
	r.closeFn.Do(func() {
		if r.state != nil {
			C.src_delete(r.state)
			r.state = nil
		}
		if r.inBuf != nil {
			C.free(unsafe.Pointer(r.inBuf))
			r.inBuf = nil
		}
		if r.outBuf != nil {
			C.free(unsafe.Pointer(r.outBuf))
			r.outBuf = nil
		}
	})
}
