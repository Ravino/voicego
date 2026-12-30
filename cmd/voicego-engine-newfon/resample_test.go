//go:build !linux || !newfon_real || !cgo

package main

import (
	"errors"
	"math"
	"testing"
)

const testCoreRate = 10000

func expectedOutputFrames(inputFrames int64, inRate, outRate uint32) int64 {
	// round half up of inputFrames * outRate / inRate
	return (2*inputFrames*int64(outRate) + int64(inRate)) / (2 * int64(inRate))
}

func runResampler(t *testing.T, inRate, outRate uint32, input []int16, chunks []int) ([]int16, int) {
	t.Helper()
	resampler, err := newResampler(inRate, outRate)
	if err != nil {
		t.Fatal(err)
	}
	var output []int16
	maxChunk := 0
	emit := func(frames []int16) error {
		if len(frames) > maxChunk {
			maxChunk = len(frames)
		}
		output = append(output, frames...)
		return nil
	}
	offset := 0
	chunkIndex := 0
	for offset < len(input) {
		size := chunks[chunkIndex%len(chunks)]
		chunkIndex++
		if size <= 0 {
			size = 1
		}
		if offset+size > len(input) {
			size = len(input) - offset
		}
		if err := resampler.process(input[offset:offset+size], emit); err != nil {
			t.Fatalf("process: %v", err)
		}
		offset += size
	}
	if err := resampler.flush(emit); err != nil {
		t.Fatalf("flush: %v", err)
	}
	return output, maxChunk
}

func sineInput(frames int, rate float64, frequency, amplitude float64) []int16 {
	input := make([]int16, frames)
	for i := range input {
		input[i] = int16(math.Round(amplitude * math.Sin(2*math.Pi*frequency*float64(i)/rate)))
	}
	return input
}

func goertzelAmplitude(samples []int16, frequency, rate float64) float64 {
	n := len(samples)
	omega := 2 * math.Pi * frequency / rate
	coefficient := 2 * math.Cos(omega)
	var s0, s1, s2 float64
	for _, sample := range samples {
		s0 = float64(sample) + coefficient*s1 - s2
		s2 = s1
		s1 = s0
	}
	power := s1*s1 + s2*s2 - coefficient*s1*s2
	if power < 0 {
		power = 0
	}
	return 2 * math.Sqrt(power) / float64(n)
}

func interiorWindow(samples []int16, rate uint32, startSeconds, durationSeconds float64) []int16 {
	start := int(math.Round(startSeconds * float64(rate)))
	length := int(math.Round(durationSeconds * float64(rate)))
	if start < 0 {
		start = 0
	}
	if start+length > len(samples) {
		length = len(samples) - start
	}
	if start > len(samples) {
		start = len(samples)
	}
	return samples[start : start+length]
}

func TestResampleIdentityExact(t *testing.T) {
	input := make([]int16, 777)
	for i := range input {
		input[i] = int16((i*7919)%65536 - 32768)
	}
	output, _ := runResampler(t, 10000, 10000, input, []int{1, 17, 200, 63})
	if len(output) != len(input) {
		t.Fatalf("identity length = %d, want %d", len(output), len(input))
	}
	for i := range input {
		if output[i] != input[i] {
			t.Fatalf("identity sample %d = %d, want %d", i, output[i], input[i])
		}
	}
}

func TestResampleOutputCountsAndDuration(t *testing.T) {
	rates := []uint32{8000, 10000, 11025, 12345, 16000, 22050, 44100, 48000, 96000}
	inputFrames := 5000 // 0.5 s at 10 kHz
	input := sineInput(inputFrames, 10000, 440, 12000)
	for _, rate := range rates {
		output, maxChunk := runResampler(t, testCoreRate, rate, input, []int{200})
		wantLen := expectedOutputFrames(int64(inputFrames), testCoreRate, rate)
		if int64(len(output)) != wantLen {
			t.Errorf("rate %d: output frames = %d, want %d", rate, len(output), wantLen)
		}
		duration := float64(len(output)) / float64(rate)
		if math.Abs(duration-0.5) > 1.0/float64(rate)+1e-9 {
			t.Errorf("rate %d: duration = %.6f s, want 0.5 s", rate, duration)
		}
		if rate != testCoreRate && maxChunk > maxResamplerOutFrames {
			t.Errorf("rate %d: emitted chunk %d frames, max %d", rate, maxChunk, maxResamplerOutFrames)
		}
		window := interiorWindow(output, rate, 0.05, 0.4)
		at440 := goertzelAmplitude(window, 440, float64(rate))
		if dB := 20 * math.Log10(at440/12000); math.Abs(dB) > 0.5 {
			t.Errorf("rate %d: 440 Hz amplitude = %.1f (%.2f dB), want 12000", rate, at440, dB)
		}
		for _, other := range []float64{200, 880, 1500} {
			spurious := goertzelAmplitude(window, other, float64(rate))
			if spurious > at440*0.01 {
				t.Errorf("rate %d: spurious %.0f Hz amplitude %.1f vs 440 Hz %.1f", rate, other, spurious, at440)
			}
		}
	}
}

func TestResamplePassbandRipple(t *testing.T) {
	cases := []struct {
		name    string
		outRate uint32
		maxFreq float64
	}{
		{"upsample 48k", 48000, 4000},
		{"downsample 8k", 8000, 3200},
	}
	frequencies := []float64{100, 500, 1000, 2000, 3000, 3200, 4000}
	for _, tc := range cases {
		for _, frequency := range frequencies {
			if frequency > tc.maxFreq {
				continue
			}
			input := sineInput(5000, 10000, frequency, 10000)
			output, _ := runResampler(t, testCoreRate, tc.outRate, input, []int{200})
			window := interiorWindow(output, tc.outRate, 0.05, 0.4)
			got := goertzelAmplitude(window, frequency, float64(tc.outRate))
			dB := 20 * math.Log10(got/10000)
			if math.Abs(dB) > 0.5 {
				t.Errorf("%s: %.0f Hz gain = %.3f dB, want within ±0.5 dB", tc.name, frequency, dB)
			}
		}
	}
}

func TestResampleAliasAndImageRejection(t *testing.T) {
	// 4500 Hz is above the 4 kHz output Nyquist for 10k -> 8k and aliases to
	// 3500 Hz; it must be attenuated by at least 60 dB.
	aliasInput := sineInput(5000, 10000, 4500, 20000)
	aliasOutput, _ := runResampler(t, testCoreRate, 8000, aliasInput, []int{200})
	aliasWindow := interiorWindow(aliasOutput, 8000, 0.05, 0.4)
	aliasAmplitude := goertzelAmplitude(aliasWindow, 3500, 8000)
	if dB := 20 * math.Log10(aliasAmplitude/20000); dB > -60 {
		t.Errorf("downsample alias at 3500 Hz = %.2f dB, want <= -60 dB", dB)
	}

	// Upsample 10k -> 48k: a 3000 Hz tone creates images at 7000 Hz and
	// 13000 Hz; the 7000 Hz image must be attenuated by at least 60 dB.
	imageInput := sineInput(5000, 10000, 3000, 10000)
	imageOutput, _ := runResampler(t, testCoreRate, 48000, imageInput, []int{200})
	imageWindow := interiorWindow(imageOutput, 48000, 0.05, 0.4)
	fundamental := goertzelAmplitude(imageWindow, 3000, 48000)
	image := goertzelAmplitude(imageWindow, 7000, 48000)
	if fundamental < 9000 {
		t.Errorf("upsample fundamental 3000 Hz amplitude = %.1f, want near 10000", fundamental)
	}
	if dB := 20 * math.Log10(image/fundamental); dB > -60 {
		t.Errorf("upsample image at 7000 Hz = %.2f dB, want <= -60 dB", dB)
	}
}

func TestResampleChunkingInvariance(t *testing.T) {
	input := make([]int16, 1234)
	for i := range input {
		value := 11000*math.Sin(2*math.Pi*313*float64(i)/10000) +
			6000*math.Sin(2*math.Pi*1777*float64(i)/10000)
		input[i] = int16(math.Round(value))
	}
	rates := []uint32{8000, 11025, 12345, 16000, 44100, 48000, 96000}
	chunkPatterns := [][]int{{1}, {17}, {200}, {3, 91, 1, 200, 7}}
	for _, rate := range rates {
		reference, _ := runResampler(t, testCoreRate, rate, input, []int{200})
		for _, pattern := range chunkPatterns {
			got, _ := runResampler(t, testCoreRate, rate, input, pattern)
			if len(got) != len(reference) {
				t.Fatalf("rate %d pattern %v: length %d != %d", rate, pattern, len(got), len(reference))
			}
			for i := range got {
				if got[i] != reference[i] {
					t.Fatalf("rate %d pattern %v: sample %d = %d != %d", rate, pattern, i, got[i], reference[i])
				}
			}
		}
	}
}

func TestResampleShortInputsAndFlush(t *testing.T) {
	for _, rate := range []uint32{8000, 11025, 48000, 96000} {
		for _, length := range []int{0, 1, 2, 47, 48, 49, 95, 96, 97} {
			input := make([]int16, length)
			for i := range input {
				input[i] = int16(1000 + i*17)
			}
			resampler, err := newResampler(testCoreRate, rate)
			if err != nil {
				t.Fatal(err)
			}
			var output []int16
			emit := func(frames []int16) error {
				output = append(output, frames...)
				return nil
			}
			if err := resampler.process(input, emit); err != nil {
				t.Fatal(err)
			}
			if err := resampler.flush(emit); err != nil {
				t.Fatal(err)
			}
			want := expectedOutputFrames(int64(length), testCoreRate, rate)
			if int64(len(output)) != want {
				t.Fatalf("rate %d length %d: output %d, want %d", rate, length, len(output), want)
			}
			// Flush is idempotent and emits nothing the second time.
			before := len(output)
			if err := resampler.flush(emit); err != nil {
				t.Fatal(err)
			}
			if len(output) != before {
				t.Fatalf("rate %d length %d: second flush emitted %d frames", rate, length, len(output)-before)
			}
			if err := resampler.process(input, emit); err == nil {
				t.Fatalf("rate %d length %d: process after flush succeeded", rate, length)
			}
		}
	}

	// Exact half-up rounding at output count 0.5.
	resampler, err := newResampler(2, 1)
	if err != nil {
		t.Fatal(err)
	}
	var output []int16
	emit := func(frames []int16) error {
		output = append(output, frames...)
		return nil
	}
	if err := resampler.process([]int16{1000}, emit); err != nil {
		t.Fatal(err)
	}
	if err := resampler.flush(emit); err != nil {
		t.Fatal(err)
	}
	if len(output) != 1 {
		t.Fatalf("half-up output frames = %d, want 1", len(output))
	}
}

func TestResampleBoundedChunksAndErrors(t *testing.T) {
	input := make([]int16, 10000)
	for i := range input {
		input[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/10000))
	}
	resampler, err := newResampler(testCoreRate, 96000)
	if err != nil {
		t.Fatal(err)
	}
	var output []int16
	maxChunk := 0
	emit := func(frames []int16) error {
		if len(frames) > maxChunk {
			maxChunk = len(frames)
		}
		output = append(output, frames...)
		return nil
	}
	if err := resampler.process(input, emit); err != nil {
		t.Fatal(err)
	}
	if err := resampler.flush(emit); err != nil {
		t.Fatal(err)
	}
	if maxChunk > maxResamplerOutFrames {
		t.Fatalf("largest emitted chunk = %d frames, want <= %d", maxChunk, maxResamplerOutFrames)
	}
	if int64(len(output)) != expectedOutputFrames(int64(len(input)), testCoreRate, 96000) {
		t.Fatalf("output frames = %d, want %d", len(output), expectedOutputFrames(int64(len(input)), testCoreRate, 96000))
	}

	// Sink/emit errors propagate from process and flush.
	sentinel := errors.New("emit failed")
	resampler, _ = newResampler(testCoreRate, 8000)
	if err := resampler.process(sineInput(2000, 10000, 440, 10000), func([]int16) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("process emit error = %v, want %v", err, sentinel)
	}
	resampler, _ = newResampler(testCoreRate, 48000)
	if err := resampler.process(sineInput(2000, 10000, 440, 10000), func([]int16) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := resampler.flush(func([]int16) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("flush emit error = %v, want %v", err, sentinel)
	}
}

func TestResampleDCGainAndClipping(t *testing.T) {
	for _, rate := range []uint32{8000, 44100, 96000} {
		for _, level := range []int16{1000, 30000, -30000} {
			input := make([]int16, 2000)
			for i := range input {
				input[i] = level
			}
			output, _ := runResampler(t, testCoreRate, rate, input, []int{200})
			window := interiorWindow(output, rate, 0.05, 0.1)
			if len(window) == 0 {
				t.Fatalf("rate %d: empty output window", rate)
			}
			for _, sample := range window {
				diff := int(sample) - int(level)
				if diff < -2 || diff > 2 {
					t.Fatalf("rate %d level %d: steady DC sample %d", rate, level, sample)
				}
			}
		}
	}

	// Full-scale-ish passband sine must not wrap; output stays within int16
	// and near the input amplitude.
	input := sineInput(4000, 10000, 440, 32000)
	output, _ := runResampler(t, testCoreRate, 48000, input, []int{200})
	window := interiorWindow(output, 48000, 0.05, 0.2)
	peak := 0
	for _, sample := range window {
		v := int(sample)
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
	}
	if peak > 32767 {
		t.Fatalf("unexpected peak %d", peak)
	}
	amplitude := goertzelAmplitude(window, 440, 48000)
	if math.Abs(amplitude-32000) > 32000*0.02 {
		t.Fatalf("full-scale sine amplitude = %.1f, want ~32000", amplitude)
	}
}

func TestResampleRejectsZeroRates(t *testing.T) {
	if _, err := newResampler(0, 10000); err == nil {
		t.Fatal("accepted zero input rate")
	}
	if _, err := newResampler(10000, 0); err == nil {
		t.Fatal("accepted zero output rate")
	}
}
