package jack2

import apisink "voicego/pkg/api/sink"

// Device lifecycle event types reported asynchronously by the jack2 sink
// (supervision contract §3.1-§3.2). These are aliases to the shared
// pkg/api/sink event API, so jack2's events are the same types the
// dispatcher consumes through sink.EventSource.
type EventKind = apisink.EventKind

const (
	// EventUnknown is the zero value and must be ignored by consumers.
	EventUnknown = apisink.EventUnknown
	// EventDeviceLost: the backend lost its device/server (e.g. jackd
	// exited). The current handle is unusable; the owner must close it and
	// open a fresh instance. In-flight audio is lost.
	EventDeviceLost = apisink.EventDeviceLost
	// EventDeviceReset: the backend is still alive but its device geometry
	// changed (JACK sample-rate change). Same recovery as lost.
	EventDeviceReset = apisink.EventDeviceReset
)

// Event is one asynchronous device lifecycle notification.
type Event = apisink.Event
