package espeak

import "container/list"

// voiceCache is the LRU bookkeeping the engine maintains for "have we
// primed libespeak's voice tables for this name since startup". Per
// DESIGN_PHASE2.md §2.5 the cache does NOT own voice data — vanilla
// espeak keeps its loaded voices in process memory and switches by
// name. The cache tracks the LRU order so PoolSize bounds how many
// names we keep "warm" in the operator's mental model and so future
// engines that DO hold per-voice state can plug into the same shape.
//
// Mutual exclusion: voiceCache MUST be accessed only while the
// owning engineImpl holds e.mu. Per DESIGN_PHASE2.md §2.7 the voice
// cache mutex IS the serializer mutex — they cannot be two mutexes.
// voiceCache therefore carries no mutex itself; callers prove they
// own e.mu by typing one of the *Locked methods.
type voiceCache struct {
	cap     int
	order   *list.List // front = most recent; element values are *voiceEntry
	entries map[string]*list.Element
}

// voiceEntry is the per-name LRU node. lastUsed is informational —
// the LRU order lives in the list itself.
type voiceEntry struct {
	name string
}

// newVoiceCache constructs a cache with the given capacity. cap<=0
// is normalised to 1 (matching SPEC §6.1 default pool size).
func newVoiceCache(cap int) *voiceCache {
	if cap <= 0 {
		cap = 1
	}
	return &voiceCache{
		cap:     cap,
		order:   list.New(),
		entries: make(map[string]*list.Element, cap),
	}
}

// touchLocked records that `name` was used most recently. If the
// name is already in the cache it moves to the front; otherwise it
// is inserted and the LRU tail is evicted if cap is exceeded.
//
// Returns the evicted name (or "" if no eviction happened). Callers
// MUST hold the owning engineImpl.mu.
func (c *voiceCache) touchLocked(name string) string {
	if name == "" {
		return ""
	}
	if el, ok := c.entries[name]; ok {
		c.order.MoveToFront(el)
		return ""
	}
	var evicted string
	if c.order.Len() >= c.cap {
		back := c.order.Back()
		if back != nil {
			ent := back.Value.(*voiceEntry)
			evicted = ent.name
			c.order.Remove(back)
			delete(c.entries, ent.name)
		}
	}
	el := c.order.PushFront(&voiceEntry{name: name})
	c.entries[name] = el
	return evicted
}

// snapshotLocked returns the LRU order, front (most recent) first.
// Callers MUST hold the owning engineImpl.mu. Used by tests and
// debug introspection only — NOT on the hot path.
func (c *voiceCache) snapshotLocked() []string {
	out := make([]string, 0, c.order.Len())
	for el := c.order.Front(); el != nil; el = el.Next() {
		out = append(out, el.Value.(*voiceEntry).name)
	}
	return out
}
