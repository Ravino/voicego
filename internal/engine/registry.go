package engine

// The engine registry is the ONE place voicego accepts init()-time side
// effects: plugin packages compiled into the voicegod binary call Register
// from their init() to advertise their Factory. Lookup/Names are read-only
// and safe for concurrent callers after init() completes.
//
// Concurrency model: Go serialises package init() so Register calls happen
// before any goroutine that could observe them. After init(), Lookup and
// Names are read-only. A sync.RWMutex on top of a plain map is therefore
// sufficient and the only writes (Register) are during init().

import "sync"

var (
	registryMu sync.RWMutex
	registry   = make(map[string]Factory)
)

// Register adds a Factory to the global engine registry under name. Panics
// on duplicate name — duplicate registration is programmer error (two
// compiled-in plugins claiming the same name) and MUST crash the process
// before main runs.
func Register(name string, factory Factory) {
	if factory == nil {
		panic("engine: Register called with nil factory for " + name)
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[name]; exists {
		panic("engine: duplicate Register for " + name)
	}
	registry[name] = factory
}

// Lookup returns the Factory registered under name. ok is false when no
// factory has been registered.
func Lookup(name string) (Factory, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	f, ok := registry[name]
	return f, ok
}

// Names returns the sorted-free list of registered engine names. Order is
// not stable across calls; callers that need stability MUST sort.
func Names() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	return out
}
