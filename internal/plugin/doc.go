// Package enginehost is voicegod's HOST-side integration with out-of-process
// engine plugins (SPEC_V2 §3, §4, §6). It owns:
//
//   - the go-plugin client binding for the EngineService contract (the host
//     dialer side; the shared GRPCPlugin binding lives in pkg/api/engine/v1),
//   - an ergonomic Engine CLIENT wrapping the generated EngineServiceClient
//     (GetInfo / ListLanguages / ListVoices / Validate / Synthesize streaming
//     receiver / Cancel / Shutdown) — what the dispatcher calls in 4.4,
//   - DISCOVERY of voicego-engine-<name> binaries (SPEC_V2 §4.1),
//   - the per-plugin lifecycle SUPERVISOR + state machine (SPEC_V2 §3): eager
//     spawn at boot, lazy first-use spawn, crash detection, exponential-backoff
//     restart, mark-DEAD, and graceful drain→Shutdown→exit→kill (§3, §6).
//
// PACKAGE-NAME NOTE: the directory is internal/plugin but the package is named
// `enginehost`, deliberately NOT `plugin`. The stdlib `plugin` package and the
// hashicorp `go-plugin` package (imported as `plugin`) both already claim that
// name; calling this one `plugin` too would force every importer to alias one
// of three things. `enginehost` reads as "the host side of the engine plugin
// boundary", which is exactly what it is. The directory keeps the conventional
// internal/plugin path the roadmap names.
//
// SCOPE (4.3): this package is built and tested STANDALONE against the stub
// engine (cmd/voicego-engine-stub). It is NOT yet wired into the SSIP
// dispatcher — that rewiring is 4.4. The supervisor exposes the primitives 4.4
// needs: KickSpawn (non-blocking, for the FROZEN 216-instant SET path) and
// EnsureReady (blocking until READY or the DEAD error, for the SPEAK path).
package enginehost
