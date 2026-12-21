package types

// Priority is the host-side priority class passed as advisory metadata to
// sink streams (ADR-0016 StreamConfig.Priority). Its values mirror the
// dispatcher's internal priority enum (1 = highest); sinks must not use it to
// cancel other streams.
type Priority int

// Priority classes, ordered highest (1) to lowest (5).
const (
	PriorityImportant    Priority = 1
	PriorityMessage      Priority = 2
	PriorityText         Priority = 3
	PriorityNotification Priority = 4
	PriorityProgress     Priority = 5
)

// ClientID is an opaque host client identifier carried as advisory stream
// metadata (logging/routing hints only).
type ClientID uint64

// MessageID is an opaque host message identifier carried as advisory stream
// metadata (logging/routing hints only).
type MessageID uint64
