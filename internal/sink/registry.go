package sink

// The sink registry mirrors the engine registry. Plugin packages compiled
// into the voicegod binary call Register from their init() to advertise
// their Plugin. Lookup/Names are read-only and safe for concurrent callers
// after init() completes.
//
// Concurrency model: Go serialises package init() so Register calls happen
// before any goroutine that could observe them. After init(), Lookup and
// Names are read-only. A sync.RWMutex on top of a plain map is therefore
// sufficient and the only writes (Register) are during init().

import "sync"

var (
	registryMu sync.RWMutex
	registry   = make(map[string]Plugin)
)

// Register adds a Plugin to the global sink registry under name. Panics on
// duplicate name — duplicate registration is programmer error (two
// compiled-in plugins claiming the same name) and MUST crash the process
// before main runs.
func Register(name string, plugin Plugin) {
	if plugin == nil {
		panic("sink: Register called with nil plugin for " + name)
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[name]; exists {
		panic("sink: duplicate Register for " + name)
	}
	registry[name] = plugin
}

// Lookup returns the Plugin registered under name. ok is false when no
// plugin has been registered.
func Lookup(name string) (Plugin, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	p, ok := registry[name]
	return p, ok
}

// Names returns the list of registered sink names. Order is not stable
// across calls; callers that need stability MUST sort.
func Names() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	return out
}
