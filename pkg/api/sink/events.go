package sink

// EventKind identifies an asynchronous device lifecycle change reported by a
// sink that implements EventSource. Kinds are additive; unknown kinds must be
// ignored by the consumer (forward compatibility).
type EventKind uint8

const (
	// EventUnknown is the zero value; consumers must ignore it.
	EventUnknown EventKind = 0
	// EventDeviceLost: the backend lost its device/server (e.g. jackd exited,
	// ALSA -ENODEV). The current handle is unusable; the owner must close it
	// and open a fresh instance. In-flight audio is lost.
	EventDeviceLost EventKind = 1
	// EventDeviceReset: the backend is still alive but its device geometry
	// changed in a way the current handle cannot serve (JACK sample-rate
	// change). Same recovery as lost, but Reason carries the new rate if known.
	EventDeviceReset EventKind = 2
)

// Event is one asynchronous device lifecycle notification.
type Event struct {
	Kind   EventKind
	Reason string // human-readable, bounded, for logs; optional
	// SampleRate is set for EventDeviceReset when the new device rate is known.
	SampleRate int
}

// EventSource is an optional, additive interface a Plugin may implement.
// Events returns a channel that carries asynchronous device events. The sink
// must:
//   - create the channel before Open and return the same channel on every call;
//   - send without blocking (buffered >= 1, coalesce duplicates);
//   - close the channel exactly once during Close, after no more events can be
//     sent (the consumer stops listening before calling Close);
//   - never allocate, log, or enter the Go runtime from an RT/C callback: the
//     callback only sets an atomic flag; a non-RT monitor goroutine emits.
//
// Receiving from a closed channel yields zero values: consumers must check ok
// and disable the select arm.
type EventSource interface {
	Events() <-chan Event
}
