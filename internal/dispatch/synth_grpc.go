package dispatch

import (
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

// pcmFormatToSink maps the engine wire PCMFormat enum (SPEC_V2 §1.4) to the
// host-side SampleFormat the sink consumes. Only S16LE and F32LE exist on both
// sides; an unknown value defaults to S16LE (every current engine emits S16LE).
func pcmFormatToSink(f enginev1.PCMFormat) apitypes.SampleFormat {
	switch f {
	case enginev1.PCMFormat_PCM_F32LE:
		return apitypes.FormatF32LE
	default:
		return apitypes.FormatS16LE
	}
}

// chunkFormat derives the host-side PCMFormat from a wire AudioChunk. Under
// Variant C each chunk carries its OWN sample_rate/channels/format (SPEC_V2
// §2.1), so this is the authoritative per-stream input format the sink
// resamples from. Defaults mirror Phase 2: a missing/zero rate falls back to
// 22050 (the espeak-ng default) and a missing/zero channel count to mono.
func chunkFormat(chunk *enginev1.AudioChunk) apitypes.PCMFormat {
	rate := int(chunk.GetSampleRate())
	if rate <= 0 {
		rate = 22050
	}
	ch := int(chunk.GetChannels())
	if ch <= 0 {
		ch = 1
	}
	return apitypes.PCMFormat{
		SampleRate:   rate,
		Channels:     ch,
		SampleFormat: pcmFormatToSink(chunk.GetFormat()),
	}
}

// utteranceID builds the host-assigned, per-in-flight-synth utterance id that
// backs the engine-side Cancel RPC (SPEC_V2 §2.3). It is unique while the synth
// is in flight: (clientID, messageID) is unique per outstanding SPEAK. No
// allocation beyond the two-int format.
func utteranceID(clientID types.ClientID, msgID types.MessageID) string {
	return "u-" + strconv.FormatUint(uint64(clientID), 10) + "-" + strconv.FormatUint(uint64(msgID), 10)
}
