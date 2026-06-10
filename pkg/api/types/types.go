// Package types holds the shared, hand-written Go types that the in-process
// sink and transport contracts (pkg/api/sink, pkg/api/transport) need but that
// are NOT part of the engine gRPC wire.
//
// CANONICAL-HOME DECISION (SPEC_V2 §1.4, ARCHITECTURE_V2.md "Shared contracts"):
//
//   - Anything that crosses the engine gRPC boundary has its canonical home in
//     the proto-generated package pkg/api/engine/v1 (enginev1): the PCMFormat
//     ENUM, Voice, Language, Capabilities, SharingMode, AudioChunk, etc. Those
//     are wire types; the generated Go structs are authoritative and this
//     package does NOT redefine them.
//
//   - This package is the canonical home for the shared types the in-process
//     interfaces use that do NOT travel the engine wire:
//
//   - SampleFormat — the PCM sample encoding (S16LE / F32LE), the Go-native
//     mirror of the proto PCMFormat enum and of the FROZEN
//     engine.SampleFormat. It carries SampleFormat <-> enginev1.PCMFormat
//     conversions so the two never drift.
//
//   - PCMFormat — the full byte-layout descriptor (rate + channels +
//     encoding) the sink pins/negotiates at Open. The proto PCMFormat is
//     only the encoding; on the wire the rate/channels ride each AudioChunk
//     (SPEC_V2 §1.5), so this richer struct is host-side-only and lives
//     here, not in the proto.
//
// Naming note: the proto enum is enginev1.PCMFormat (encoding only); the
// host-side descriptor is types.PCMFormat (rate+channels+encoding). They share
// a name because both answer "what PCM format?" at different layers — the proto
// at the per-sample level, this struct at the stream-config level. They never
// appear in the same scope (proto is wire, this is in-process sink config), and
// the conversion path runs through SampleFormat, so there is no ambiguity. This
// mirrors the existing internal/sink.PCMFormat struct shape exactly, so the
// 4.5 sink rewire to pkg/api is a type-substitution, not a reshape.
package types

import (
	"fmt"

	enginev1 "voicego/pkg/api/engine/v1"
)

// SampleFormat enumerates the raw little-endian PCM sample encodings engines
// emit and sinks consume. It is the Go-native mirror of the proto PCMFormat
// enum (enginev1.PCMFormat) and of the FROZEN internal engine.SampleFormat;
// the iota values match engine.SampleFormat (FormatS16LE=0, FormatF32LE=1) so
// the 4.x rewire is a 1:1 substitution.
type SampleFormat uint8

const (
	// FormatS16LE is signed 16-bit little-endian PCM (espeak, espeak-ng,
	// rhvoice). Zero value.
	FormatS16LE SampleFormat = iota
	// FormatF32LE is IEEE-754 32-bit little-endian float PCM (piper native).
	FormatF32LE
)

// String renders the encoding for logs and diagnostics.
func (f SampleFormat) String() string {
	switch f {
	case FormatS16LE:
		return "s16le"
	case FormatF32LE:
		return "f32le"
	default:
		return fmt.Sprintf("SampleFormat(%d)", uint8(f))
	}
}

// BytesPerSample returns the byte width of one sample in this encoding (2 for
// S16LE, 4 for F32LE). Returns 0 for an unknown encoding so callers can detect
// a format they do not understand (SPEC_V2 §1.4: reject unknown formats rather
// than misinterpret bytes).
func (f SampleFormat) BytesPerSample() int {
	switch f {
	case FormatS16LE:
		return 2
	case FormatF32LE:
		return 4
	default:
		return 0
	}
}

// Valid reports whether f is a known sample encoding.
func (f SampleFormat) Valid() bool {
	switch f {
	case FormatS16LE, FormatF32LE:
		return true
	default:
		return false
	}
}

// SampleFormatFromProto converts a wire PCMFormat enum (enginev1.PCMFormat,
// the encoding the engine tags each AudioChunk with) to the host-side
// SampleFormat. ok is false for an enum value the host does not understand, so
// the host can treat the chunk as a synth failure (SPEC_V2 §1.4) rather than
// misinterpret the bytes.
func SampleFormatFromProto(p enginev1.PCMFormat) (f SampleFormat, ok bool) {
	switch p {
	case enginev1.PCMFormat_PCM_S16LE:
		return FormatS16LE, true
	case enginev1.PCMFormat_PCM_F32LE:
		return FormatF32LE, true
	default:
		return 0, false
	}
}

// ToProto converts a host-side SampleFormat to the wire PCMFormat enum. It
// returns enginev1.PCMFormat_PCM_S16LE for an unknown value (the zero/safe
// encoding); callers that need to detect an unknown encoding should check
// SampleFormat.Valid first.
func (f SampleFormat) ToProto() enginev1.PCMFormat {
	switch f {
	case FormatS16LE:
		return enginev1.PCMFormat_PCM_S16LE
	case FormatF32LE:
		return enginev1.PCMFormat_PCM_F32LE
	default:
		return enginev1.PCMFormat_PCM_S16LE
	}
}

// PCMFormat is the full byte-layout descriptor of a PCM stream: sample rate,
// channel count, and per-sample encoding. It is the host-side stream-config
// type the sink pins/negotiates at Open (mirrors the FROZEN
// internal/sink.PCMFormat struct shape exactly). On the engine wire the rate
// and channels ride each AudioChunk (SPEC_V2 §1.5, §2.1) rather than being
// pinned, so this richer struct is in-process-only and is NOT a proto message.
type PCMFormat struct {
	// SampleRate is the PCM sample rate in Hz.
	SampleRate int
	// Channels is the channel count (1 = mono; all current engines).
	Channels int
	// SampleFormat is the per-sample encoding.
	SampleFormat SampleFormat
}

// String renders the format for logs and diagnostics.
func (p PCMFormat) String() string {
	return fmt.Sprintf("%dHz/%dch/%s", p.SampleRate, p.Channels, p.SampleFormat)
}

// Valid reports whether the format is internally consistent (positive rate,
// positive channel count, known encoding).
func (p PCMFormat) Valid() bool {
	return p.SampleRate > 0 && p.Channels > 0 && p.SampleFormat.Valid()
}
