// Package enginetest is the public conformance kit for voicego engine plugins
// (ADR-0007 §2.8.2, docs/PLUGIN_CONTRACT.md). It verifies an engine against the
// frozen v1.3 contract using only public packages and constants: no
// voicego/internal import, no running voicegod, no audio device and no daemon.
//
// Four entry points:
//
//	CheckServer(t, impl)       in-process gRPC server over bufconn; checks a raw
//	                           enginev1.EngineServiceServer.
//	CheckEngine(t, impl)       wraps a thin enginesdk.Engine with enginesdk.Adapt
//	                           and runs CheckServer.
//	CheckBinary(t, path, cfg)  black-box go-plugin client for a built
//	                           voicego-engine-<name> binary at path; cfg is the
//	                           optional VOICEGO_PLUGIN_CONFIG path ("" = omit).
//	CheckBinaryContext(ctx, opts, r)
//	                           test-independent form of CheckBinary with a
//	                           Reporter, CheckOptions (ExpectedEngine, Timeout,
//	                           Env, SkipExecution, ProbeText) and a returned
//	                           error; used by CLI conformance runners outside go
//	                           test.
//
// Checks performed (ADR-0007 §2.8.2, §2.11; ADR-0014): GetInfo identity,
// versions, capabilities, default format and default_punctuation canonicality;
// ListLanguages canonical/unique BCP-47; ListVoices naming, per-(canonical
// language, exact name) uniqueness, language membership, metadata and filter
// consistency;
// default_voice/default_language membership; Validate; Synthesize PCM chunk
// contract (known format, mono, rate > 0, frame alignment, constant format per
// utterance, mark/progress sanity, clean EOF, at least one PCM chunk); the
// Synthesize probe text is language-aware (ru* catalogs use a built-in Cyrillic
// phrase, others the English phrase; ProbeText overrides it); Cancel
// RPC safety for unknown/finished/in-flight IDs only when the engine advertises
// supports_cancel=true, plus stream-context cancellation, bounded termination
// and subsequent synthesis for every engine; Shutdown; and panic containment (a
// panic in an RPC handler is recovered and reported as a failure with the RPC
// name instead of crashing the test process).
//
// CheckServer and CheckEngine are used inside Go tests; CheckBinaryContext can
// be called from non-test tooling as well (ErrorCollector implements Reporter
// and returns the diagnostics as an error). In a Go test:
//
//	func TestConformance(t *testing.T) {
//		enginetest.CheckEngine(t, &myEngine{})
//	}
//
// Timeouts are generous enough for slow native engines while still bounding a
// hung RPC; the check fails with an actionable message naming the RPC, chunk
// number and offending value.
package enginetest
