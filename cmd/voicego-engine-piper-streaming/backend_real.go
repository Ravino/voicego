//go:build piper_streaming_real

package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Real native backend for piper-streaming: direct ONNX Runtime C API for the
// split VITS encoder/decoder and a direct eSpeak NG call for phonemization.
// CGO lives only in ort.go, espeak_real.go and rpath_real.go(gated) so the
// default build links no native TTS or ONNX Runtime symbols.
//
// THREADING: engine.go serializes open/generate/close on its LockOSThread
// serializer goroutine (Reentrant=false). eSpeak carries a process-global
// mutex in espeak_real.go; the handle mutex is a defensive guard against a
// racing close() during shutdown.

func init() {
	defaultBackendCtor = func(logger *slog.Logger) backend {
		if logger == nil {
			logger = slog.Default()
		}
		return &realBackend{logger: logger}
	}
}

type realBackend struct {
	logger *slog.Logger
}

func (b *realBackend) version() string {
	return fmt.Sprintf("onnxruntime %s; %s", ortVersion(), espeakVersionString())
}

func (b *realBackend) open(spec openSpec) (handle, error) {
	if spec.Sidecar == nil || spec.Split == nil {
		return nil, fmt.Errorf("%w: bundle metadata missing for voice %s", ErrModelLoad, spec.VoiceName)
	}
	if spec.NumThreads < 1 {
		spec.NumThreads = 1
	}
	rate := spec.Sidecar.Audio.SampleRate
	if rate <= 0 || rate > 384000 {
		return nil, fmt.Errorf("%w: voice %s has invalid sample rate %d", ErrModelLoad, spec.VoiceName, rate)
	}
	if spec.Split.Model.HopLength != hopLength {
		return nil, fmt.Errorf("%w: voice %s hop_length %d != %d", ErrModelLoad, spec.VoiceName, spec.Split.Model.HopLength, hopLength)
	}
	if err := validateScheduleBudget(spec.Split.Streaming.ContextFrames); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrModelLoad, err)
	}
	espeakVoice := spec.Sidecar.Espeak.Voice
	if espeakVoice == "" {
		return nil, fmt.Errorf("%w: voice %s sidecar has empty espeak voice", ErrModelLoad, spec.VoiceName)
	}
	inf := spec.Sidecar.Inference
	if !saneFloat(inf.NoiseScale) || !saneFloat(inf.LengthScale) || !saneFloat(inf.NoiseW) ||
		inf.NoiseScale < 0 || inf.LengthScale <= 0 || inf.NoiseW < 0 {
		return nil, fmt.Errorf("%w: voice %s has invalid inference scales", ErrModelLoad, spec.VoiceName)
	}

	enc, err := ortOpenSession(spec.EncoderPath, spec.NumThreads)
	if err != nil {
		return nil, err
	}
	dec, err := ortOpenSession(spec.DecoderPath, spec.NumThreads)
	if err != nil {
		enc.close()
		return nil, err
	}

	channels, err := validateEncoderMeta(enc)
	if err != nil {
		enc.close()
		dec.close()
		return nil, fmt.Errorf("%w: voice %s encoder: %w", ErrModelLoad, spec.VoiceName, err)
	}
	if err := validateDecoderMeta(dec, channels); err != nil {
		enc.close()
		dec.close()
		return nil, fmt.Errorf("%w: voice %s decoder: %w", ErrModelLoad, spec.VoiceName, err)
	}

	if b.logger != nil {
		b.logger.Info("piper-streaming real: opened",
			"voice", spec.VoiceName,
			"encoder", spec.EncoderPath,
			"decoder", spec.DecoderPath,
			"sample_rate", rate,
			"hop_length", spec.Split.Model.HopLength,
			"latent_channels", channels,
			"context_frames", spec.Split.Streaming.ContextFrames,
			"num_threads", spec.NumThreads,
			"espeak_voice", espeakVoice)
	}
	return &realHandle{
		logger:       b.logger,
		voice:        spec.VoiceName,
		rate:         uint32(rate),
		encoder:      enc,
		decoder:      dec,
		channels:     channels,
		espeakVoice:  espeakVoice,
		dataDir:      spec.DataDir,
		noiseScale:   float32(inf.NoiseScale),
		lengthScale:  float32(inf.LengthScale),
		noiseW:       float32(inf.NoiseW),
		phonemeIDMap: spec.Sidecar.PhonemeIDMap,
	}, nil
}

func findMeta(metas []ortTensorMeta, name string) (ortTensorMeta, bool) {
	for _, m := range metas {
		if m.Name == name {
			return m, true
		}
	}
	return ortTensorMeta{}, false
}

func sessionInputs(s *ortSession) ([]ortTensorMeta, error) {
	n := s.inputCount()
	out := make([]ortTensorMeta, 0, n)
	for i := 0; i < n; i++ {
		m, err := s.meta(false, i)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func sessionOutputs(s *ortSession) ([]ortTensorMeta, error) {
	n := s.outputCount()
	out := make([]ortTensorMeta, 0, n)
	for i := 0; i < n; i++ {
		m, err := s.meta(true, i)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func validateEncoderMeta(enc *ortSession) (int, error) {
	ins, err := sessionInputs(enc)
	if err != nil {
		return 0, err
	}
	outs, err := sessionOutputs(enc)
	if err != nil {
		return 0, err
	}
	if len(ins) != 3 {
		return 0, fmt.Errorf("expected 3 inputs [input,input_lengths,scales], got %d", len(ins))
	}
	in, ok := findMeta(ins, "input")
	if !ok || in.DType != ortTensorInt64 || in.Rank != 2 {
		return 0, fmt.Errorf("input 'input' must be int64 rank 2")
	}
	lenm, ok := findMeta(ins, "input_lengths")
	if !ok || lenm.DType != ortTensorInt64 || lenm.Rank != 1 {
		return 0, fmt.Errorf("input 'input_lengths' must be int64 rank 1")
	}
	sc, ok := findMeta(ins, "scales")
	if !ok || sc.DType != ortTensorFloat || sc.Rank != 1 || len(sc.Dims) != 1 || sc.Dims[0] != 3 {
		return 0, fmt.Errorf("input 'scales' must be float32 shape [3]")
	}
	// Static dimensions, when present, must be batch 1.
	if in.Dims[0] > 0 && in.Dims[0] != 1 {
		return 0, fmt.Errorf("input 'input' static batch %d != 1", in.Dims[0])
	}
	if lenm.Dims[0] > 0 && lenm.Dims[0] != 1 {
		return 0, fmt.Errorf("input 'input_lengths' static batch %d != 1", lenm.Dims[0])
	}
	z, ok := findMeta(outs, "z")
	if !ok || z.DType != ortTensorFloat || z.Rank != 3 {
		return 0, fmt.Errorf("output 'z' must be float32 rank 3 [batch,channels,frames]")
	}
	if z.Dims[0] > 0 && z.Dims[0] != 1 {
		return 0, fmt.Errorf("output 'z' static batch %d != 1", z.Dims[0])
	}
	if z.Dims[1] <= 0 || z.Dims[1] > 4096 {
		return 0, fmt.Errorf("output 'z' has unsupported latent channel dim %d", z.Dims[1])
	}
	return int(z.Dims[1]), nil
}

func validateDecoderMeta(dec *ortSession, channels int) error {
	ins, err := sessionInputs(dec)
	if err != nil {
		return err
	}
	outs, err := sessionOutputs(dec)
	if err != nil {
		return err
	}
	if len(ins) != 1 {
		return fmt.Errorf("expected 1 input [z], got %d", len(ins))
	}
	z, ok := findMeta(ins, "z")
	if !ok || z.DType != ortTensorFloat || z.Rank != 3 {
		return fmt.Errorf("input 'z' must be float32 rank 3 [batch,channels,frames]")
	}
	if z.Dims[1] > 0 && int(z.Dims[1]) != channels {
		return fmt.Errorf("input 'z' channels %d != encoder channels %d", z.Dims[1], channels)
	}
	if z.Dims[0] > 0 && z.Dims[0] != 1 {
		return fmt.Errorf("input 'z' static batch %d != 1", z.Dims[0])
	}
	if len(outs) < 1 || outs[0].DType != ortTensorFloat || outs[0].Rank < 1 {
		return fmt.Errorf("decoder has no float32 rank>=1 output")
	}
	return nil
}

type realHandle struct {
	logger       *slog.Logger
	voice        string
	rate         uint32
	encoder      *ortSession
	decoder      *ortSession
	channels     int
	espeakVoice  string
	dataDir      string
	noiseScale   float32
	lengthScale  float32
	noiseW       float32
	phonemeIDMap map[string][]int64

	mu     sync.Mutex
	closed bool
}

func (h *realHandle) sampleRate() uint32 { return h.rate }
func (h *realHandle) voiceName() string  { return h.voice }

func (h *realHandle) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	if h.encoder != nil {
		h.encoder.close()
		h.encoder = nil
	}
	if h.decoder != nil {
		h.decoder.close()
		h.decoder = nil
	}
}

func (h *realHandle) generate(ctx context.Context, text string, speed float32, emit func([]float32) bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.encoder == nil || h.decoder == nil {
		return fmt.Errorf("%w: voice %s handle closed", ErrClosed, h.voice)
	}
	if speed <= 0 {
		speed = 1
	}
	clauses, err := espeakPhonemize(h.espeakVoice, text, h.dataDir)
	if err != nil {
		return err
	}
	sentences, err := phonemizeSentences(clauses, h.phonemeIDMap)
	if err != nil {
		return err
	}
	baseLength := h.lengthScale / speed
	if !saneFloat(float64(baseLength)) || baseLength <= 0 {
		return fmt.Errorf("%w: invalid length scale", ErrSynth)
	}
	scales := [3]float32{h.noiseScale, baseLength, h.noiseW}
	for _, ids := range sentences {
		if len(ids) <= 2 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := h.generateSentence(ctx, ids, scales, emit); err != nil {
			return err
		}
	}
	return nil
}

func (h *realHandle) generateSentence(ctx context.Context, ids []int64, scales [3]float32, emit func([]float32) bool) error {
	z, err := h.encoder.runEncoder(ids, scales)
	if err != nil {
		return err
	}
	defer z.free()
	if err := ctx.Err(); err != nil {
		return err
	}
	if z.rank() != 3 {
		return fmt.Errorf("%w: encoder z rank %d != 3", ErrSynth, z.rank())
	}
	if z.dim(0) != 1 || int(z.dim(1)) != h.channels {
		return fmt.Errorf("%w: encoder z shape %v incompatible with channels %d", ErrSynth, z.dims(), h.channels)
	}
	totalFrames64 := z.dim(2)
	if totalFrames64 <= 0 {
		return nil
	}
	if totalFrames64 > int64(1<<24) || int64(h.channels)*totalFrames64 != int64(z.total()) {
		return fmt.Errorf("%w: encoder z has inconsistent shape %v total %d", ErrSynth, z.dims(), z.total())
	}
	totalFrames := int(totalFrames64)

	if useWholeDecode(totalFrames, h.rate) {
		return h.decodeWhole(ctx, z, totalFrames, emit)
	}
	return h.decodeWindowed(ctx, z, totalFrames, emit)
}

// decodeWhole runs the decoder once over all encoded frames and emits the
// resulting PCM. Used for utterances <= hybridThresholdSeconds where window
// seams would add latency without an audible benefit.
func (h *realHandle) decodeWhole(ctx context.Context, z *ortTensor, totalFrames int, emit func([]float32) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	out, err := h.decoder.runDecoder((*float32)(z.dataPtr()), h.channels, totalFrames)
	if err != nil {
		return err
	}
	defer out.free()
	if err := ctx.Err(); err != nil {
		return err
	}
	want := totalFrames * hopLength
	if out.total() != want {
		return fmt.Errorf("%w: decoder emitted %d samples for %d frames, want %d", ErrSynth, out.total(), totalFrames, want)
	}
	samples := out.copyOut(0, want)
	if !emit(samples) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	return nil
}

// decodeWindowed mirrors piper1-gpl/libpiper's adaptive chunked decode:
// decode [ctxStart, ctxEnd) with context on both sides and emit only
// [start, end), sizing the next window from decoder speed, buffered audio and
// the first chunk size.
func (h *realHandle) decodeWindowed(ctx context.Context, z *ortTensor, totalFrames int, emit func([]float32) bool) error {
	var state decodeState
	start := 0
	for start < totalFrames {
		if err := ctx.Err(); err != nil {
			return err
		}
		win := planWindow(&state, time.Now(), start, totalFrames)
		ctxFrames := win.ctxEnd - win.ctxStart
		if ctxFrames <= 0 || win.end <= win.start {
			return fmt.Errorf("%w: invalid decode window start=%d end=%d ctx=%d..%d total=%d",
				ErrSynth, win.start, win.end, win.ctxStart, win.ctxEnd, totalFrames)
		}
		zsrc := unsafeFloatSlice(z, 0, z.total())
		var input []float32
		if win.ctxStart == 0 && ctxFrames == totalFrames {
			input = zsrc
		} else {
			input = make([]float32, h.channels*ctxFrames)
			for c := 0; c < h.channels; c++ {
				srcOff := c*totalFrames + win.ctxStart
				dstOff := c * ctxFrames
				copy(input[dstOff:dstOff+ctxFrames], zsrc[srcOff:srcOff+ctxFrames])
			}
		}
		t0 := time.Now()
		out, err := h.decoder.runDecoder(&input[0], h.channels, ctxFrames)
		if err != nil {
			return err
		}
		decodeDur := time.Since(t0)
		firstDone := time.Now()
		if out.total() != ctxFrames*hopLength {
			total := out.total()
			out.free()
			return fmt.Errorf("%w: decoder emitted %d samples for %d context frames, want %d",
				ErrSynth, total, ctxFrames, ctxFrames*hopLength)
		}
		// Record schedule state before emitting: emitted audio is counted now,
		// while wall-clock elapsed grows during the synchronous emit loop.
		state.update(ctxFrames, decodeDur, win.end-win.start, h.rate, firstDone)
		// Trim leading context and trailing context: output frame offsets are
		// relative to ctxStart.
		leadFrames := win.start - win.ctxStart
		keepFrames := win.end - win.start
		offset := leadFrames * hopLength
		count := keepFrames * hopLength
		samples := out.copyOut(offset, count)
		out.free()
		if err := ctx.Err(); err != nil {
			return err
		}
		if !emit(samples) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return nil
		}
		start = win.end
	}
	return nil
}

// unsafeFloatSlice views the ORT-owned tensor buffer as a Go slice for the
// duration of the synchronous generate call. No Go pointer is stored in C.
func unsafeFloatSlice(t *ortTensor, offset, n int) []float32 {
	if n <= 0 {
		return nil
	}
	src := unsafeSliceFloat32(t.dataPtr(), t.total())
	return src[offset : offset+n]
}
