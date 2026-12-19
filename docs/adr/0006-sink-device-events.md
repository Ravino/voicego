# ADR-0006: Optional sink device events and diagnostics

- **Status:** Accepted (implemented 2026-12-19)
- **Date:** 2026-12-20
- **Deciders:** architect (supervision contract §3), implemented by go-engineer / c-cpp-engineer / test-engineer
- **Supersedes:** None
- **Related:** `docs/reports/2026-12-19-architect-supervision-contract.md` §3, §10; `docs/reports/2026-12-19-reviewer-supervision.md`; ADR-0001 (output sink ownership); `pkg/api/sink/events.go`; `pkg/api/sink/sink.go`.

## 0. Changelog

- 2026-12-20 — Accepted. Defines the optional additive `sink.EventSource` interface and JACK2 device-loss/reset reporting, alongside the optional `sink.Diagnostics` underrun counter, and how the output arbiter recovers by reopening a fresh handle.

## 1. Context

The output arbiter (ADR-0001) already recovers when `Write`/`Drain` returns an error: it marks the handle broken, drops it and reopens on the next lease. That detects device loss only on the next write. Two cases need earlier or richer detection:

- **JACK server exit or sample-rate change between writes.** When `jackd` stops or restarts, the process callback stops receiving periods or the server changes rate; the next `Write` may block until a timeout instead of failing promptly. The arbiter and the client need early notification so the active lease fails fast and queued leases wait for a fresh handle.
- **Audio-health visibility.** Operators need underrun/xrun counts from the real ALSA/JACK backends without teaching the dispatcher every backend's internals.

The public `pkg/api/sink.Plugin` contract is versioned/additive; required methods must not change so existing sink factories, test fakes and third-party sinks stay valid.

## 2. Decision

### 2.1 Optional `EventSource` interface

Additive API in `pkg/api/sink/events.go`:

```go
type EventKind uint8
const (
    EventUnknown     EventKind = 0
    EventDeviceLost  EventKind = 1 // backend lost its device/server; handle unusable
    EventDeviceReset EventKind = 2 // device geometry changed (e.g. JACK sample rate)
)
type Event struct {
    Kind       EventKind
    Reason     string // human-readable, bounded, for logs; optional
    SampleRate int    // set for EventDeviceReset when the new rate is known
}
type EventSource interface { Events() <-chan Event }
```

Contract for implementations:

- Create the channel before `Open` and return the same channel on every call; buffer at least 1 and coalesce duplicate events.
- Send without blocking; never allocate, log or enter the Go runtime from an RT/C callback — the callback sets an atomic flag and a non-RT monitor goroutine emits.
- Close the channel exactly once during `Close`, after no more events can be sent (the consumer stops listening before calling `Close`).
- `EventKind` values are additive; consumers must ignore unknown kinds.
- Receiving from a closed channel yields zero values; consumers must check the `ok` result and disable the select arm.

`Caps.EventSource bool` is added (set true by `jack2`) so capability can be reported without a type assertion.

### 2.2 `jack2` backend (implemented; real-tag paths verified by compile/tests)

- The C shim records `jack_on_info_shutdown` (or `jack_on_shutdown` fallback) in atomic flags; a monitor goroutine polls the client status as a fallback and emits `EventDeviceLost` once when the server is gone and `EventDeviceReset` once with the new sample rate when the rate changes.
- `Write`/`Drain`/`Cancel` fail fast with `ErrDeviceLost` after loss/reset; writer stop avoids closing a channel a concurrent submit may use.
- `APIPlugin.Events()` returns the sink channel; `Info().Caps.EventSource = true`. Diagnostics (`Underruns() uint64`) is implemented separately via the optional `sink.Diagnostics` interface (ALSA and JACK), sampled by the arbiter on its 1 s tick, on lease release and once after handle `Close`.

### 2.3 Output arbiter behaviour (`internal/dispatch`)

- On `EventDeviceLost` or `EventDeviceReset` for the live handle, the arbiter marks the handle broken, revokes the active lease without calling into the dead backend, and fails that request as a normal post-admission failure (text `703`, binary id-carrying `502`/`503`).
- Queued lease waiters remain queued; the next grant reopens a fresh handle through `dispatch.Config.SinkFactory`. For a reset with a known `SampleRate`, the new handle opens at the new device rate.
- `EventUnknown`/unknown kinds are ignored. A closed `Events()` channel is treated as shutdown/teardown, not as a device loss (no false `lost` event).
- Each loss/reset emits one counter increment: `voicegod_sink_device_loss_total{module,kind="lost"|"reset"}` (also logged as `sink_device_loss_total` in snapshot metrics). Unknown modules/kinds are never invented; labels come from configured modules and fixed enum values.
- Residual audio is dropped with `sink.Cancel` before the next lease's first `Write`; a broken handle is never passed to `Cancel` when the backend is known dead.

## 3. Alternatives considered

- **Extend `pkg/api/sink.Plugin` with required event/health methods.** Rejected: breaks existing implementations and test fakes for an optional capability; optional type-asserted interfaces keep the API additive.
- **Poll only in the arbiter via `Write` failures.** Rejected: delays detection until the next write and cannot distinguish a sample-rate reset reliably; a sink-reported event is earlier and more accurate.
- **Emit events from the JACK RT callback directly.** Rejected: allocating, logging or blocking in the RT callback can cause dropouts or deadlocks; atomic flags + monitor goroutine keep the callback real-time safe.
- **Have the arbiter probe JACK/ALSA internals.** Rejected: violates the sink abstraction and couples arbitration to backend details.
- **Treat a closed event channel as device loss.** Rejected: `Close` closes the channel during normal teardown; doing so would emit false loss metrics and noisy logs.

## 4. Consequences

- Sink backends may optionally report asynchronous device loss/reset; sinks that do not implement `EventSource` keep the existing error-driven recovery unchanged.
- The arbiter's recovery is uniform with the existing broken-handle/backoff/reopen path; queued utterances survive a JACK server restart, while the active utterance fails once and is reported cleanly.
- `EventSource` and `Diagnostics` are additive API extensions since 2026-12; the minor-version note is in `pkg/api/sink/sink.go`.
- Real libjack callback timing and a live dummy-`jackd` restart remain unverified in the gate (only fake-handle/unit/stub coverage); this is an explicit risk to validate via `/live-test` before shipping RT-critical changes.
- ALSA reports loss through `Write`/`Drain` errors (device unplug/`ENODEV`) and implements `Diagnostics`; it does not implement `EventSource` (no native hotplug callback wired in this decision).

## 5. Metrics / how to validate

- API and fake-sink behaviour: `internal/dispatch/event_source_test.go` (active lease error/queued reopen on fresh handle, reset metric kind, closed channel no false loss, unknown kind ignored, buffered unread event on close), `internal/dispatch/underrun_metrics_test.go`.
- JACK backend: `plugins/output/jack2/events_test.go` (monitor emits `DeviceLost` once, writer fails fast, reset with new rate, no RT-callback work), `apisink_lifecycle_test.go`, `diagnostics_test.go`; real-tag compilation via `make gate`.
- ALSA: `plugins/output/alsa/diagnostics_test.go`, `apisink_lifecycle_test.go`.
- Metrics: `voicegod_sink_device_loss_total{module,kind}`, `voicegod_sink_underruns_total`, `voicegod_sink_opens_total`, `voicegod_sink_residual_cancels_total` in `internal/metrics` and `DESIGN_OBSERVABILITY.md` §3.
- Live verification: dummy JACK server stop/restart and a real JACK sample-rate change are `/live-test` follow-ups; never run against the production audio stack.
