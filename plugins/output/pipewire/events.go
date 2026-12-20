package pipewire

import apisink "voicego/pkg/api/sink"

// Device lifecycle event types are aliases to the shared pkg/api/sink event
// API, so pipewire's events are the same types the dispatcher consumes
// through sink.EventSource.
type EventKind = apisink.EventKind

const (
	EventUnknown     = apisink.EventUnknown
	EventDeviceLost  = apisink.EventDeviceLost
	EventDeviceReset = apisink.EventDeviceReset
)

type Event = apisink.Event
