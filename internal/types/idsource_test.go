package types_test

import (
	"sync"
	"testing"

	"voicego/internal/types"
)

func TestAtomicIDSourceMonotonicClient(t *testing.T) {
	src := types.NewAtomicIDSource()
	var last types.ClientID
	for range 100 {
		id := src.NextClientID()
		if id <= last {
			t.Fatalf("client id not monotonic: got %d after %d", id, last)
		}
		last = id
	}
}

func TestAtomicIDSourceMonotonicMessage(t *testing.T) {
	src := types.NewAtomicIDSource()
	var last types.MessageID
	for range 100 {
		id := src.NextMessageID()
		if id <= last {
			t.Fatalf("message id not monotonic: got %d after %d", id, last)
		}
		last = id
	}
}

// TestAtomicIDSourceUniqueParallelClient hammers 1000 parallel goroutines at
// NextClientID and asserts every returned ID is unique. Run under -race.
func TestAtomicIDSourceUniqueParallelClient(t *testing.T) {
	src := types.NewAtomicIDSource()
	const n = 1000

	var wg sync.WaitGroup
	ids := make([]types.ClientID, n)
	wg.Add(n)
	for i := range n {
		go func() {
			defer wg.Done()
			ids[i] = src.NextClientID()
		}()
	}
	wg.Wait()

	seen := make(map[types.ClientID]struct{}, n)
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate client id %d", id)
		}
		seen[id] = struct{}{}
	}
}

// TestAtomicIDSourceUniqueParallelMessage mirrors the client test for the
// message counter.
func TestAtomicIDSourceUniqueParallelMessage(t *testing.T) {
	src := types.NewAtomicIDSource()
	const n = 1000

	var wg sync.WaitGroup
	ids := make([]types.MessageID, n)
	wg.Add(n)
	for i := range n {
		go func() {
			defer wg.Done()
			ids[i] = src.NextMessageID()
		}()
	}
	wg.Wait()

	seen := make(map[types.MessageID]struct{}, n)
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate message id %d", id)
		}
		seen[id] = struct{}{}
	}
}

// TestAtomicIDSourceIndependentCounters asserts client and message counters
// are independent — incrementing one does not affect the other.
func TestAtomicIDSourceIndependentCounters(t *testing.T) {
	src := types.NewAtomicIDSource()
	c1 := src.NextClientID()
	m1 := src.NextMessageID()
	c2 := src.NextClientID()
	if c2 != c1+1 {
		t.Fatalf("client counter perturbed by message call: c1=%d c2=%d", c1, c2)
	}
	m2 := src.NextMessageID()
	if m2 != m1+1 {
		t.Fatalf("message counter perturbed by client call: m1=%d m2=%d", m1, m2)
	}
}
