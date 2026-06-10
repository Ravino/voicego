package types

import (
	"sync/atomic"
	"time"
)

// Phase 1D removed the package-level NewClientID / NewMessageID atomics and
// the DefaultSettings helper. ID generation is now IDSource-based (injected
// in cmd/voicegod via NewAtomicIDSource); defaults come from the TOML
// [defaults] block (see internal/config.DefaultsSection).

type Priority int

const (
	PriorityImportant    Priority = 1
	PriorityMessage      Priority = 2
	PriorityText         Priority = 3
	PriorityNotification Priority = 4
	PriorityProgress     Priority = 5
)

func (p Priority) String() string {
	switch p {
	case PriorityImportant:
		return "important"
	case PriorityMessage:
		return "message"
	case PriorityText:
		return "text"
	case PriorityNotification:
		return "notification"
	case PriorityProgress:
		return "progress"
	}
	return "unknown"
}

// Preempts returns true if a newly-arriving message of priority `pushed`
// should cause an already-running (or queued) message of priority `current`
// to be cancelled/dropped.
//
// Rules mirror speech-dispatcher's resolve_priorities() but expressed
// purely; see src/server/speaking.c ~lines 991–1041 of the upstream clone.
//
//	IMPORTANT    → preempts everything that isn't IMPORTANT
//	MESSAGE      → preempts NOTIFICATION, PROGRESS
//	TEXT         → preempts TEXT (self), NOTIFICATION, PROGRESS
//	NOTIFICATION → preempts NOTIFICATION (self)
//	PROGRESS     → preempts nothing
func Preempts(pushed, current Priority) bool {
	switch pushed {
	case PriorityImportant:
		return current != PriorityImportant
	case PriorityMessage:
		return current == PriorityNotification || current == PriorityProgress
	case PriorityText:
		return current == PriorityText || current == PriorityNotification || current == PriorityProgress
	case PriorityNotification:
		return current == PriorityNotification
	}
	return false
}

func ParsePriority(s string) (Priority, bool) {
	switch s {
	case "important":
		return PriorityImportant, true
	case "message":
		return PriorityMessage, true
	case "text":
		return PriorityText, true
	case "notification":
		return PriorityNotification, true
	case "progress":
		return PriorityProgress, true
	}
	return 0, false
}

type Punctuation int

const (
	PunctNone Punctuation = iota
	PunctSome
	PunctMost
	PunctAll
)

func (p Punctuation) String() string {
	switch p {
	case PunctNone:
		return "none"
	case PunctSome:
		return "some"
	case PunctMost:
		return "most"
	case PunctAll:
		return "all"
	}
	return "none"
}

func ParsePunctuation(s string) (Punctuation, bool) {
	switch s {
	case "none":
		return PunctNone, true
	case "some":
		return PunctSome, true
	case "most":
		return PunctMost, true
	case "all":
		return PunctAll, true
	}
	return 0, false
}

type MessageKind int

const (
	MsgSpeak MessageKind = iota
	MsgChar
	MsgKey
	MsgSoundIcon
)

type ClientID uint64
type MessageID uint64

// IDSource hands out monotonic, unique client and message identifiers.
// Implementations MUST be safe for concurrent use. main wires one instance
// and passes it to the listener; tests inject deterministic mocks.
type IDSource interface {
	// NextClientID returns the next unique ClientID.
	NextClientID() ClientID
	// NextMessageID returns the next unique MessageID.
	NextMessageID() MessageID
}

// atomicIDSource is the production IDSource backed by atomic counters.
type atomicIDSource struct {
	client  atomic.Int64
	message atomic.Int64
}

// NewAtomicIDSource returns a process-local IDSource whose counters are
// backed by atomic.Int64. Each instance starts at 1; counters are
// independent across instances.
func NewAtomicIDSource() IDSource { return &atomicIDSource{} }

func (s *atomicIDSource) NextClientID() ClientID {
	return ClientID(s.client.Add(1))
}

func (s *atomicIDSource) NextMessageID() MessageID {
	return MessageID(s.message.Add(1))
}

// WireSettings is the wire-shape settings struct decoded from SSIP SET
// commands. The dispatcher converts this to engine.SynthRequest via the
// per-engine Normalize. Renamed from Settings in Phase 1A.
type WireSettings struct {
	OutputModule string
	Sink         string // per-message audio sink override; "" = module default
	Language     string
	Voice        string
	VoiceType    string
	Rate         int
	Pitch        int
	PitchRange   int
	Volume       int
	Punctuation  Punctuation
	SpellingMode bool
	CapLetRecog  string
	SsmlMode     bool
	Pause        bool
}

// Message is the historical record of one queued SSIP utterance. Phase 1D
// keeps the type so server-side history bookkeeping (cmdHistory) can
// reuse it; the dispatcher itself no longer plumbs *Message — it works on
// dispatch.Request values built directly from session state.
type Message struct {
	ID         MessageID
	ClientID   ClientID
	ClientName string
	Priority   Priority
	Kind       MessageKind
	Text       string
	Settings   WireSettings
	EnqueuedAt time.Time

	// InBlock marks messages that arrived between a BLOCK BEGIN and BLOCK
	// END from the same client. They form an atomic group that the queue
	// won't preempt for self-priority arrivals. Higher-priority outside
	// messages can still preempt the whole block.
	InBlock bool
}

type EventKind int

const (
	EventBegin EventKind = iota
	EventEnd
	EventCancel
	EventPause
	EventResume
	EventIndexMark
)

type Event struct {
	Kind      EventKind
	MessageID MessageID
	ClientID  ClientID
	IndexMark string
}
