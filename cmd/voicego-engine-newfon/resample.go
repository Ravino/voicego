//go:build !linux || !newfon_real || !cgo

package main

import (
	"errors"
	"fmt"
	"math"
	"sync"
)

const (
	resampleTaps          = 96
	resampleHalf          = resampleTaps / 2
	resamplePhases        = 512
	resampleKaiserBeta    = 8.6
	maxResamplerOutFrames = 2048
)

// resampler converts a stream of mono int16 frames from one sample rate to
// another. process emits frames as soon as they are determined; flush emits
// the filtered tail once at natural end of stream. emit receives a slice that
// is reused after emit returns.
type resampler interface {
	process(input []int16, emit func([]int16) error) error
	flush(emit func([]int16) error) error
}

// newResampler builds a streaming band-limited resampler from inRate to
// outRate. Equal rates return an exact identity resampler.
func newResampler(inRate, outRate uint32) (resampler, error) {
	if inRate == 0 || outRate == 0 {
		return nil, errors.New("resampler: sample rates must be positive")
	}
	if inRate == outRate {
		return identityResampler{}, nil
	}
	table := getSincTable(inRate, outRate)
	return &sincResampler{
		table:    table,
		inRate:   int64(inRate),
		outRate:  int64(outRate),
		maxChunk: maxResamplerOutFrames,
		nextOut:  0,
		bufStart: 0,
		totalIn:  0,
		flushed:  false,
	}, nil
}

// warmResampler precomputes the filter for inRate -> outRate. Errors are
// ignored because callers validate rates before warming.
func warmResampler(inRate, outRate uint32) {
	if inRate == 0 || outRate == 0 || inRate == outRate {
		return
	}
	getSincTable(inRate, outRate)
}

type identityResampler struct{}

func (identityResampler) process(input []int16, emit func([]int16) error) error {
	if len(input) == 0 {
		return nil
	}
	return emit(input)
}

func (identityResampler) flush(func([]int16) error) error { return nil }

type sincTableKey struct {
	inRate, outRate uint32
}

var sincTables sync.Map // map[sincTableKey]*sincTable

type sincTable struct {
	// coeffs holds (resamplePhases+1) rows of resampleTaps coefficients.
	coeffs []float32
}

func getSincTable(inRate, outRate uint32) *sincTable {
	key := sincTableKey{inRate: inRate, outRate: outRate}
	if cached, ok := sincTables.Load(key); ok {
		return cached.(*sincTable)
	}
	table := buildSincTable(inRate, outRate)
	actual, _ := sincTables.LoadOrStore(key, table)
	return actual.(*sincTable)
}

func buildSincTable(inRate, outRate uint32) *sincTable {
	// 0.9 of the lower Nyquist frequency leaves a transition band for the
	// 96-tap Kaiser window while keeping passband ripple well below 0.1 dB.
	fc := 0.45 * float64(min(inRate, outRate)) / float64(inRate)
	half := float64(resampleHalf)
	i0Beta := besselI0(resampleKaiserBeta)
	coeffs := make([]float32, (resamplePhases+1)*resampleTaps)
	row := make([]float64, resampleTaps)
	for phase := 0; phase <= resamplePhases; phase++ {
		frac := float64(phase) / float64(resamplePhases)
		var sum float64
		for k := 0; k < resampleTaps; k++ {
			j := float64(k - (resampleHalf - 1))
			u := j - frac
			var value float64
			if math.Abs(u) <= half {
				arg := 2 * fc * u
				sinc := 1.0
				if arg != 0 {
					x := math.Pi * arg
					sinc = math.Sin(x) / x
				}
				winArg := u / half
				win := besselI0(resampleKaiserBeta*math.Sqrt(1-winArg*winArg)) / i0Beta
				value = 2 * fc * sinc * win
			}
			row[k] = value
			sum += value
		}
		// Normalise each fractional phase to exact DC gain 1.
		base := phase * resampleTaps
		if sum != 0 {
			scale := 1 / sum
			for k, v := range row {
				coeffs[base+k] = float32(v * scale)
			}
		}
	}
	return &sincTable{coeffs: coeffs}
}

func besselI0(x float64) float64 {
	half := x / 2
	halfSquared := half * half
	sum := 1.0
	term := 1.0
	for k := 1; k < 128; k++ {
		term *= halfSquared / float64(k*k)
		sum += term
		if term < sum*1e-16 {
			break
		}
	}
	return sum
}

type sincResampler struct {
	table    *sincTable
	inRate   int64
	outRate  int64
	maxChunk int

	buf      []float64 // absolute indices [bufStart, totalIn)
	bufStart int64
	totalIn  int64
	nextOut  int64

	outBuf  []int16
	flushed bool
}

func (r *sincResampler) position(n int64) (m, fracNum int64) {
	// Output sample n sits at input time n*inRate/outRate. m is the floor
	// input index and fracNum/outRate is the fractional offset.
	t := n * r.inRate
	return t / r.outRate, (t % r.outRate) * resamplePhases
}

func (r *sincResampler) sample(index int64) float64 {
	if index < 0 || index >= r.totalIn {
		return 0
	}
	offset := index - r.bufStart
	if offset < 0 || offset >= int64(len(r.buf)) {
		return 0
	}
	return r.buf[offset]
}

func (r *sincResampler) eval(m, fracNum int64) float64 {
	phaseRow := fracNum / r.outRate
	weight := float64(fracNum%r.outRate) / float64(r.outRate)
	if phaseRow >= resamplePhases {
		phaseRow = resamplePhases - 1
		weight = 1
	}
	base0 := int(phaseRow) * resampleTaps
	base1 := base0 + resampleTaps
	coeffs := r.table.coeffs
	index := m - int64(resampleHalf-1)
	var sum float64
	for k := 0; k < resampleTaps; k++ {
		x := r.sample(index + int64(k))
		if x == 0 {
			continue
		}
		c0 := float64(coeffs[base0+k])
		c1 := float64(coeffs[base1+k])
		sum += x * (c0 + (c1-c0)*weight)
	}
	return sum
}

func clampInt16(value float64) int16 {
	rounded := math.Round(value)
	if rounded > math.MaxInt16 {
		return math.MaxInt16
	}
	if rounded < math.MinInt16 {
		return math.MinInt16
	}
	return int16(rounded)
}

func (r *sincResampler) trim() {
	m, _ := r.position(r.nextOut)
	minNeeded := m - int64(resampleHalf-1)
	if minNeeded < 0 {
		minNeeded = 0
	}
	if minNeeded <= r.bufStart {
		return
	}
	drop := minNeeded - r.bufStart
	if drop > int64(len(r.buf)) {
		drop = int64(len(r.buf))
	}
	if drop <= 0 {
		return
	}
	remaining := copy(r.buf, r.buf[drop:])
	r.buf = r.buf[:remaining]
	r.bufStart += drop
}

func (r *sincResampler) emitChunk(emit func([]int16) error) error {
	if len(r.outBuf) == 0 {
		return nil
	}
	err := emit(r.outBuf)
	r.outBuf = r.outBuf[:0]
	return err
}

func (r *sincResampler) process(input []int16, emit func([]int16) error) error {
	if r.flushed {
		return errors.New("resampler: process called after flush")
	}
	if len(input) == 0 {
		return nil
	}
	oldLen := len(r.buf)
	if cap(r.buf) < oldLen+len(input) {
		grown := make([]float64, oldLen+len(input))
		copy(grown, r.buf)
		r.buf = grown
	} else {
		r.buf = r.buf[:oldLen+len(input)]
	}
	for i, sample := range input {
		r.buf[oldLen+i] = float64(sample)
	}
	r.totalIn += int64(len(input))
	if r.outBuf == nil {
		r.outBuf = make([]int16, 0, r.maxChunk)
	}
	for {
		m, fracNum := r.position(r.nextOut)
		if m+int64(resampleHalf) >= r.totalIn {
			break
		}
		r.outBuf = append(r.outBuf, clampInt16(r.eval(m, fracNum)))
		r.nextOut++
		if len(r.outBuf) >= r.maxChunk {
			if err := r.emitChunk(emit); err != nil {
				return err
			}
		}
	}
	r.trim()
	return r.emitChunk(emit)
}

func (r *sincResampler) flush(emit func([]int16) error) error {
	if r.flushed {
		return nil
	}
	r.flushed = true
	if r.outBuf == nil {
		r.outBuf = make([]int16, 0, r.maxChunk)
	}
	// Exact output length: round half up of totalIn * outRate / inRate.
	totalOut := (2*r.totalIn*r.outRate + r.inRate) / (2 * r.inRate)
	for r.nextOut < totalOut {
		m, fracNum := r.position(r.nextOut)
		r.outBuf = append(r.outBuf, clampInt16(r.eval(m, fracNum)))
		r.nextOut++
		if len(r.outBuf) >= r.maxChunk {
			if err := r.emitChunk(emit); err != nil {
				return err
			}
		}
	}
	return r.emitChunk(emit)
}

// Validate rate limits early so a misconfigured filter cannot cause huge
// allocations or overflow.
func validateResampleRates(inRate, outRate uint32) error {
	const maxRate = 1 << 20
	if inRate == 0 || outRate == 0 || inRate > maxRate || outRate > maxRate {
		return fmt.Errorf("resampler: unsupported sample rates %d -> %d", inRate, outRate)
	}
	return nil
}
