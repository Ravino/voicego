package dispatch

import (
	"errors"
	"fmt"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"voicego/internal/types"
	enginev1 "voicego/pkg/api/engine/v1"
	apitypes "voicego/pkg/api/types"
)

// grpcCodeCancelled mirrors codes.Cancelled so triple.go can branch on a
// CANCELLED status without importing google.golang.org/grpc/codes directly.
const grpcCodeCancelled = codes.Canceled

// ErrInvalidPCM reports a Synthesize data-chunk contract violation (ADR-0007
// §2.5): unknown sample format enum, non-mono channel count, zero sample rate,
// misaligned PCM length, or a mid-utterance (rate, channels, format) change.
// The host rejects the chunk before touching the sink and surfaces a terminal
// post-admission failure (text 703 CANCELED; binary id-carrying 502).
var ErrInvalidPCM = errors.New("dispatch: invalid PCM chunk")

// grpcStatus extracts the gRPC status code from a stream error (SPEC_V2 §1.6).
// ok=false when err carries no gRPC status (a non-RPC error). A nil err yields
// codes.OK.
func grpcStatus(err error) (codes.Code, bool) {
	st, ok := status.FromError(err)
	if !ok {
		return codes.Unknown, false
	}
	return st.Code(), true
}

// parseChunkFormat strictly validates a non-empty PCM chunk's wire format
// against the v1.2 contract (ADR-0007 §2.5): format enum in {S16LE, F32LE},
// channels == 1, sample_rate > 0, and a frame-aligned PCM payload. There are
// no silent defaults: unknown enum values and zero fields are errors.
func parseChunkFormat(chunk *enginev1.AudioChunk) (apitypes.PCMFormat, error) {
	f, ok := apitypes.SampleFormatFromProto(chunk.GetFormat())
	if !ok {
		return apitypes.PCMFormat{}, fmt.Errorf("%w: unknown format enum %d", ErrInvalidPCM, int32(chunk.GetFormat()))
	}
	ch := int(chunk.GetChannels())
	if ch != 1 {
		return apitypes.PCMFormat{}, fmt.Errorf("%w: channels=%d (mono required)", ErrInvalidPCM, ch)
	}
	rate := chunk.GetSampleRate()
	if rate == 0 {
		return apitypes.PCMFormat{}, fmt.Errorf("%w: sample_rate must be > 0", ErrInvalidPCM)
	}
	bytesPerFrame := ch * f.BytesPerSample()
	if n := len(chunk.GetPcm()); n%bytesPerFrame != 0 {
		return apitypes.PCMFormat{}, fmt.Errorf("%w: pcm length %d not aligned to %d-byte frames", ErrInvalidPCM, n, bytesPerFrame)
	}
	return apitypes.PCMFormat{
		SampleRate:   int(rate),
		Channels:     ch,
		SampleFormat: f,
	}, nil
}

// validateChunkFormat checks a non-empty chunk against the utterance-pinned
// format. The first PCM chunk pins (rate, channels, format); every later chunk
// in the same Synthesize call must match exactly (ADR-0007 §2.5).
func validateChunkFormat(chunk *enginev1.AudioChunk, pinned *apitypes.PCMFormat, hasPinned *bool) (apitypes.PCMFormat, error) {
	f, err := parseChunkFormat(chunk)
	if err != nil {
		return apitypes.PCMFormat{}, err
	}
	if !*hasPinned {
		*pinned = f
		*hasPinned = true
		return f, nil
	}
	if f != *pinned {
		return apitypes.PCMFormat{}, fmt.Errorf("%w: format changed within utterance from %s to %s", ErrInvalidPCM, pinned.String(), f.String())
	}
	return f, nil
}

// utteranceID builds the host-assigned, per-attempt synth utterance id that
// backs the engine-side Cancel RPC (SPEC_V2 §2.3, ADR-0007 §2.2 rule 6). The
// attempt suffix is unique per Synthesize call and is shared by that call and
// its matching Cancel, so a late fire-and-forget Cancel for an abandoned
// attempt can never match a resumed retry or a later segment of the same
// message.
func utteranceID(clientID types.ClientID, msgID types.MessageID, attempt uint64) string {
	return "u-" + strconv.FormatUint(uint64(clientID), 10) +
		"-" + strconv.FormatUint(uint64(msgID), 10) +
		"-" + strconv.FormatUint(attempt, 10)
}
