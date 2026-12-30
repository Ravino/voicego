//go:build !linux || !newfon_real || !cgo

package main

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	enginev1 "voicego/pkg/api/engine/v1"
)

// srContractToneSamples returns a deterministic 440 Hz int8 tone at the fixed
// 10 kHz Newfon core rate. Amplitude 100 yields roughly 25600 after S16
// scaling at volume 0.
func srContractToneSamples(frames int) []int8 {
	input16 := sineInput(frames, testCoreRate, 440, 100)
	samples := make([]int8, len(input16))
	for i, sample := range input16 {
		samples[i] = int8(sample)
	}
	return samples
}

func srContractToneBackend(samples []int8) *nfFakeBackend {
	fake := nfNewFakeBackend()
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
		return nfBlockStream(stream, samples, 200)
	}
	return fake
}

func srContractScaled(sample int8, volume int32) int16 {
	if volume < -100 {
		volume = -100
	} else if volume > 100 {
		volume = 100
	}
	value := int32(sample) * 256 * (100 + volume) / 100
	if value > math.MaxInt16 {
		return math.MaxInt16
	}
	if value < math.MinInt16 {
		return math.MinInt16
	}
	return int16(value)
}

// TestSampleRateContractDefaultsAndBounds pins the documented 8-96 kHz range,
// the 10 kHz default, removed interpolation keys with their migration hint,
// and the stream/resampler validation errors.
func TestSampleRateContractDefaultsAndBounds(t *testing.T) {
	cfg := defaultConfig()
	if cfg.SampleRate != 10000 || cfg.outputRate() != 10000 {
		t.Fatalf("default sample rate = %d (output %d), want 10000", cfg.SampleRate, cfg.outputRate())
	}
	parsed, err := parseConfig("")
	if err != nil {
		t.Fatalf("parseConfig empty: %v", err)
	}
	if parsed.SampleRate != 10000 || parsed.outputRate() != 10000 {
		t.Fatalf("parsed default sample rate = %d (output %d), want 10000", parsed.SampleRate, parsed.outputRate())
	}

	for _, rate := range []int{8000, 8001, 10000, 16000, 22050, 44100, 48000, 96000} {
		cfg, err := parseConfig("sample_rate = " + nfItoa(rate) + "\n")
		if err != nil {
			t.Errorf("parseConfig sample_rate %d: %v", rate, err)
			continue
		}
		if cfg.SampleRate != rate || cfg.outputRate() != uint32(rate) {
			t.Errorf("sample_rate %d: config=%d output=%d", rate, cfg.SampleRate, cfg.outputRate())
		}
	}
	for _, rate := range []int{7999, 96001, 0, -1, -8000} {
		_, err := parseConfig("sample_rate = " + nfItoa(rate) + "\n")
		if err == nil {
			t.Errorf("parseConfig sample_rate %d succeeded, want range error", rate)
			continue
		}
		msg := err.Error()
		if !strings.Contains(msg, "sample_rate") || !strings.Contains(msg, "8000") || !strings.Contains(msg, "96000") {
			t.Errorf("sample_rate %d error = %q, want range 8000..96000", rate, msg)
		}
	}

	for _, key := range []string{"interpolation_multiplier", "interpolation_algorithm"} {
		value := "2"
		if key == "interpolation_algorithm" {
			value = `"linear"`
		}
		_, err := parseConfig(key + " = " + value + "\n")
		if err == nil {
			t.Errorf("parseConfig %s succeeded, want removed-key error", key)
			continue
		}
		msg := err.Error()
		for _, want := range []string{key, "was removed", "sample_rate", "set sample_rate to the desired output rate"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s error = %q, want substring %q", key, msg, want)
			}
		}
	}

	sink := &nfSink{}
	ctx := context.Background()
	if _, err := newPCMStream(ctx, sink, 0, 0); err == nil || !strings.Contains(err.Error(), "output sample rate must be positive") {
		t.Errorf("newPCMStream rate 0 error = %v, want positive-rate error", err)
	}
	if _, err := newPCMStream(ctx, sink, (1<<20)+1, 0); err == nil || !strings.Contains(err.Error(), "unsupported sample rates") {
		t.Errorf("newPCMStream over-limit error = %v, want unsupported-rate error", err)
	}
	if _, err := newResampler(coreSampleRate, 0); err == nil || !strings.Contains(err.Error(), "sample rates must be positive") {
		t.Errorf("newResampler outRate 0 error = %v, want positive-rate error", err)
	}
	if err := validateResampleRates(coreSampleRate, 0); err == nil || !strings.Contains(err.Error(), "unsupported sample rates") {
		t.Errorf("validateResampleRates outRate 0 error = %v, want unsupported-rate error", err)
	}

	// A direct caller that bypasses config parsing is still rejected before
	// any PCM is written.
	badCfg := defaultConfig()
	badCfg.SampleRate = 0
	eng := nfEngineWithBackend(badCfg, nfNewFakeBackend())
	if err := eng.Synthesize(ctx, &enginev1.SynthRequest{Text: "да"}, sink); err == nil {
		t.Fatal("Synthesize with sample_rate 0 succeeded, want error")
	}
	if len(sink.snapshot()) != 0 {
		t.Fatal("Synthesize with sample_rate 0 wrote PCM")
	}
}

// TestSampleRateIdentityExactVolumes verifies that 10 kHz output is a bit-exact
// int8-to-S16 scaling path for volume 0, 100 and -100 with no resampler tail.
func TestSampleRateIdentityExactVolumes(t *testing.T) {
	input := []int8{127, -128, 1, -1, 64, -64, 100, -100, 0, 42, -77}
	for _, volume := range []int32{0, 100, -100} {
		t.Run("volume_"+nfItoa(int(volume)), func(t *testing.T) {
			cfg := defaultConfig()
			cfg.SampleRate = 10000
			fake := nfNewFakeBackend()
			fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
				return stream.writeInt8(input)
			}
			eng := nfEngineWithBackend(cfg, fake)
			sink := &nfSink{}
			req := &enginev1.SynthRequest{Text: "да", Volume: volume}
			if err := eng.Synthesize(context.Background(), req, sink); err != nil {
				t.Fatalf("volume %d: %v", volume, err)
			}
			chunks := nfAssertFormat(t, sink, 10000)
			if len(chunks) != 1 {
				t.Fatalf("chunks = %d, want 1 identity chunk", len(chunks))
			}
			if got := sink.allPCM(); len(got) != len(input)*2 {
				t.Fatalf("PCM bytes = %d, want %d", len(got), len(input)*2)
			}
			got := nfDecodePCM16(t, sink.allPCM())
			want := make([]int16, len(input))
			for i, sample := range input {
				want[i] = srContractScaled(sample, volume)
			}
			if !bytes.Equal(sink.allPCM(), srContractPCM16(want)) {
				t.Errorf("volume %d samples = %v, want %v", volume, got, want)
			}
		})
	}
}

func srContractPCM16(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, sample := range samples {
		out[2*i] = byte(uint16(sample))
		out[2*i+1] = byte(uint16(sample) >> 8)
	}
	return out
}

// TestSampleRateOutputDurationAndFrequency checks real output at all contract
// rates: exact frame count from duration, no duration drift, constant S16LE
// mono format, bounded chunks and the expected 440 Hz tone after resampling.
func TestSampleRateOutputDurationAndFrequency(t *testing.T) {
	const (
		coreSamples = 5000 // 0.5 s at 10 kHz
		inputDur    = 0.5
		toneHz      = 440.0
		amplitude   = 25600.0
	)
	input8 := srContractToneSamples(coreSamples)
	for _, rate := range []uint32{8000, 16000, 22050, 44100, 48000} {
		t.Run(nfItoa(int(rate)), func(t *testing.T) {
			cfg := defaultConfig()
			cfg.SampleRate = int(rate)
			eng := nfEngineWithBackend(cfg, srContractToneBackend(input8))
			sink := &nfSink{}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, sink); err != nil {
				t.Fatalf("rate %d: %v", rate, err)
			}
			chunks := nfAssertFormat(t, sink, rate)
			for i, chunk := range chunks {
				if frames := len(chunk.data) / 2; frames > maxResamplerOutFrames {
					t.Errorf("chunk %d frames = %d, want <= %d", i, frames, maxResamplerOutFrames)
				}
			}
			samples := nfDecodePCM16(t, sink.allPCM())
			wantFrames := expectedOutputFrames(coreSamples, coreSampleRate, rate)
			if int64(len(samples)) != wantFrames {
				t.Fatalf("frames = %d, want %d", len(samples), wantFrames)
			}
			if got, want := len(sink.allPCM()), len(samples)*2; got != want {
				t.Fatalf("PCM bytes = %d, want %d (2 bytes per frame)", got, want)
			}
			// Duration must come from output frames divided by the output
			// rate, within the single-frame rounding tolerance.
			duration := float64(len(samples)) / float64(rate)
			if math.Abs(duration-inputDur) > 1/float64(rate)+1e-9 {
				t.Errorf("duration = %.9fs, want %.9fs +/- one frame", duration, inputDur)
			}
			window := interiorWindow(samples, rate, 0.05, 0.1)
			amp := goertzelAmplitude(window, toneHz, float64(rate))
			if math.Abs(amp-amplitude) > amplitude*0.1 {
				t.Errorf("440 Hz amplitude = %.1f, want %.1f +/-10%%", amp, amplitude)
			}
			spurious := goertzelAmplitude(window, 1000, float64(rate))
			if spurious > amplitude*0.1 {
				t.Errorf("spurious 1000 Hz amplitude = %.1f, want <= %.1f", spurious, amplitude*0.1)
			}
		})
	}
}

// TestSampleRateStubBackendAllRates runs the default stub backend through the
// engine at every non-identity contract rate and checks duration, tone and
// per-request format consistency. Native builds skip this waveform test.
func TestSampleRateStubBackendAllRates(t *testing.T) {
	base := newEngine(defaultConfig())
	if !nfIsStubBackend(base) {
		t.Skip("native backend build: stub waveform contract test skipped")
	}
	const (
		coreSamples = 5000 // 50 KOI8-R bytes * 100 stub samples per byte
		inputDur    = 0.5
		stubToneHz  = 220.0
	)
	text := strings.Repeat("а", 50)
	for _, rate := range []int{8000, 16000, 22050, 44100, 48000} {
		t.Run(nfItoa(rate), func(t *testing.T) {
			cfg := defaultConfig()
			cfg.SampleRate = rate
			eng := newEngine(cfg)
			sink := &nfSink{}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: text}, sink); err != nil {
				t.Fatalf("rate %d: %v", rate, err)
			}
			chunks := nfAssertFormat(t, sink, uint32(rate))
			for i, chunk := range chunks {
				if frames := len(chunk.data) / 2; frames > maxResamplerOutFrames {
					t.Errorf("chunk %d frames = %d, want <= %d", i, frames, maxResamplerOutFrames)
				}
			}
			samples := nfDecodePCM16(t, sink.allPCM())
			wantFrames := expectedOutputFrames(coreSamples, coreSampleRate, uint32(rate))
			if int64(len(samples)) != wantFrames {
				t.Fatalf("frames = %d, want %d", len(samples), wantFrames)
			}
			duration := float64(len(samples)) / float64(rate)
			if math.Abs(duration-inputDur) > 1/float64(rate)+1e-9 {
				t.Errorf("duration = %.9fs, want %.9fs", duration, inputDur)
			}
			window := interiorWindow(samples, uint32(rate), 0.05, 0.1)
			amp := goertzelAmplitude(window, stubToneHz, float64(rate))
			if math.Abs(amp-25600) > 25600*0.1 {
				t.Errorf("220 Hz amplitude = %.1f, want ~25600", amp)
			}
			spurious := goertzelAmplitude(window, 440, float64(rate))
			if spurious > amp*0.1 {
				t.Errorf("440 Hz spurious amplitude = %.1f, expected tone %.1f", spurious, amp)
			}
		})
	}
}

func srContractRunPattern(t *testing.T, rate uint32, input7 []int8, pattern []int, single bool) (*nfSink, []nfSinkChunk) {
	t.Helper()
	cfg := defaultConfig()
	cfg.SampleRate = int(rate)
	fake := nfNewFakeBackend()
	fake.synthesizeFn = func(_ context.Context, _ config, _ int, _ [][]byte, _ *enginev1.SynthRequest, stream *pcmStream) error {
		if single {
			return stream.writeInt8(input7)
		}
		return nfBlockStreamPattern(stream, input7, pattern)
	}
	eng := nfEngineWithBackend(cfg, fake)
	sink := &nfSink{}
	if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, sink); err != nil {
		t.Fatalf("rate %d: %v", rate, err)
	}
	chunks := nfAssertFormat(t, sink, rate)
	if rate != coreSampleRate {
		for i, chunk := range chunks {
			if frames := len(chunk.data) / 2; frames > maxResamplerOutFrames {
				t.Errorf("rate %d chunk %d frames = %d, want <= %d", rate, i, frames, maxResamplerOutFrames)
			}
		}
	}
	return sink, chunks
}

func nfBlockStreamPattern(stream *pcmStream, samples []int8, pattern []int) error {
	offset := 0
	index := 0
	for offset < len(samples) {
		size := pattern[index%len(pattern)]
		index++
		if size <= 0 {
			size = 1
		}
		end := offset + size
		if end > len(samples) {
			end = len(samples)
		}
		if err := stream.writeInt8(samples[offset:end]); err != nil {
			return err
		}
		offset = end
	}
	return nil
}

// TestSampleRateChunkBoundariesAndConstantFormat checks that backend chunk
// boundaries do not alter resampled output and that every chunk of a request
// keeps one constant rate/channels/format.
func TestSampleRateChunkBoundariesAndConstantFormat(t *testing.T) {
	input8 := srContractToneSamples(5000)
	patterns := []struct {
		name    string
		pattern []int
		single  bool
	}{
		{"block200", []int{200}, false},
		{"irregular", []int{1, 7, 13, 51, 200, 3, 333}, false},
		{"single", nil, true},
	}
	for _, rate := range []uint32{8000, 10000, 16000, 22050, 44100, 48000} {
		t.Run(nfItoa(int(rate)), func(t *testing.T) {
			baseline, baseChunks := srContractRunPattern(t, rate, input8, patterns[0].pattern, false)
			baselinePCM := append([]byte(nil), baseline.allPCM()...)
			wantFrames := expectedOutputFrames(int64(len(input8)), coreSampleRate, rate)
			if int64(len(nfDecodePCM16(t, baselinePCM))) != wantFrames {
				t.Fatalf("baseline frames = %d, want %d", len(nfDecodePCM16(t, baselinePCM)), wantFrames)
			}
			if len(baseChunks) == 0 {
				t.Fatal("baseline produced no chunks")
			}
			for _, tc := range patterns[1:] {
				sink, chunks := srContractRunPattern(t, rate, input8, tc.pattern, tc.single)
				if len(chunks) == 0 {
					t.Fatalf("%s: no chunks", tc.name)
				}
				if !bytes.Equal(sink.allPCM(), baselinePCM) {
					t.Errorf("%s: output differs from block200 baseline", tc.name)
				}
				// Identity accepts a single backend block as-is; bounded
				// chunks are a resampler guarantee.
				if rate == coreSampleRate && tc.single && len(chunks) != 1 {
					t.Errorf("identity single block chunks = %d, want 1", len(chunks))
				}
			}
		})
	}
}

// TestSampleRateConcurrentRequestsAndEngines verifies independent requests do
// not leak sample rates or formats across shared engines or concurrent
// per-rate engines.
func TestSampleRateConcurrentRequestsAndEngines(t *testing.T) {
	const coreSamples = 2000
	input8 := srContractToneSamples(coreSamples)
	rates := []uint32{8000, 10000, 22050, 48000}
	wantFrames := make(map[uint32]int64, len(rates))
	for _, rate := range rates {
		wantFrames[rate] = expectedOutputFrames(coreSamples, coreSampleRate, rate)
	}

	// One shared engine, many concurrent requests at the same configured rate.
	sharedCfg := defaultConfig()
	sharedCfg.SampleRate = 22050
	sharedEng := nfEngineWithBackend(sharedCfg, srContractToneBackend(input8))
	const perEngine = 6
	var wg sync.WaitGroup
	errCh := make(chan error, len(rates)*perEngine*2)
	for i := 0; i < perEngine; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sink := &nfSink{}
			if err := sharedEng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, sink); err != nil {
				errCh <- err
				return
			}
			if err := srContractCheckSink(sink, 22050, wantFrames[22050]); err != nil {
				errCh <- err
			}
		}()
	}
	for _, rate := range rates {
		for i := 0; i < perEngine; i++ {
			rate := rate
			wg.Add(1)
			go func() {
				defer wg.Done()
				cfg := defaultConfig()
				cfg.SampleRate = int(rate)
				eng := nfEngineWithBackend(cfg, srContractToneBackend(input8))
				sink := &nfSink{}
				if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да"}, sink); err != nil {
					errCh <- err
					return
				}
				if err := srContractCheckSink(sink, rate, wantFrames[rate]); err != nil {
					errCh <- err
				}
			}()
		}
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func srContractCheckSink(sink *nfSink, wantRate uint32, wantFrames int64) error {
	chunks := sink.snapshot()
	if len(chunks) == 0 {
		return errors.New("no PCM chunks")
	}
	total := 0
	for i, chunk := range chunks {
		if chunk.rate != wantRate {
			return errors.New("chunk " + nfItoa(i) + " rate mismatch")
		}
		if chunk.channels != 1 || chunk.format != enginev1.PCMFormat_PCM_S16LE {
			return errors.New("chunk " + nfItoa(i) + " format mismatch")
		}
		if len(chunk.data) == 0 || len(chunk.data)%2 != 0 {
			return errors.New("chunk " + nfItoa(i) + " invalid byte length")
		}
		total += len(chunk.data) / 2
	}
	if int64(total) != wantFrames {
		return errors.New("frames mismatch: got " + nfItoa(total) + ", want " + nfItoa(int(wantFrames)))
	}
	return nil
}

// TestSampleRateCatalogConsistency verifies the advertised voice catalog
// sample rate matches every WritePCM call for each configured rate.
func TestSampleRateCatalogConsistency(t *testing.T) {
	rates := []int{8000, 10000, 16000, 22050, 44100, 48000, 96000}
	input8 := srContractToneSamples(400)
	for _, rate := range rates {
		t.Run(nfItoa(rate), func(t *testing.T) {
			cfg := defaultConfig()
			cfg.SampleRate = rate
			eng := nfEngineWithBackend(cfg, srContractToneBackend(input8))
			for _, lang := range []string{"", "ru"} {
				voicesList, err := eng.Voices(context.Background(), lang)
				if err != nil {
					t.Fatalf("Voices(%q): %v", lang, err)
				}
				if len(voicesList) != 4 {
					t.Fatalf("Voices(%q) = %d voices, want 4", lang, len(voicesList))
				}
				for i, voice := range voicesList {
					if voice.GetSampleRate() != uint32(rate) {
						t.Errorf("Voices(%q)[%d] sample rate = %d, want %d", lang, i, voice.GetSampleRate(), rate)
					}
				}
			}
			sink := &nfSink{}
			if err := eng.Synthesize(context.Background(), &enginev1.SynthRequest{Text: "да", Voice: voices[0].name}, sink); err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			nfAssertFormat(t, sink, uint32(rate))
			samples := nfDecodePCM16(t, sink.allPCM())
			want := expectedOutputFrames(int64(len(input8)), coreSampleRate, uint32(rate))
			if int64(len(samples)) != want {
				t.Fatalf("frames = %d, want %d", len(samples), want)
			}
		})
	}
}

// BenchmarkSampleRateContractSynthesize measures end-to-end engine synthesis
// through the contract rates using a fake 10 kHz backend and a counting sink.
// The lower-level resampler and stream benchmarks live in
// resample_bench_test.go (BenchmarkResamplerUtterance,
// BenchmarkPCMStreamUtterance).
func BenchmarkSampleRateContractSynthesize(b *testing.B) {
	const coreSamples = 5000
	input8 := srContractToneSamples(coreSamples)
	for _, rate := range []uint32{8000, 10000, 22050, 44100, 48000} {
		rate := rate
		b.Run(rateLabel(rate), func(b *testing.B) {
			cfg := defaultConfig()
			cfg.SampleRate = int(rate)
			eng := nfEngineWithBackend(cfg, srContractToneBackend(input8))
			sink := &perfCountSink{}
			req := &enginev1.SynthRequest{Text: "да"}
			wantFrames := int(expectedOutputFrames(coreSamples, coreSampleRate, rate))
			b.SetBytes(int64(coreSamples * 2))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sink.writes = 0
				sink.frames = 0
				sink.maxChunk = 0
				sink.badRate = 0
				if err := eng.Synthesize(context.Background(), req, sink); err != nil {
					b.Fatal(err)
				}
				if sink.frames != wantFrames || sink.badRate != 0 {
					b.Fatalf("rate %d: frames=%d badRate=%d, want frames=%d", rate, sink.frames, sink.badRate, wantFrames)
				}
			}
			elapsed := b.Elapsed().Seconds() / float64(b.N)
			if elapsed > 0 {
				b.ReportMetric(float64(coreSamples*2)/1e6/elapsed, "audioMB/s")
			}
		})
	}
}
