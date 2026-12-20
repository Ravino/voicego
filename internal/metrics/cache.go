package metrics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type cacheEntry struct {
	created time.Time
	body    []byte
}

// ExpositionCache renders the registry's Prometheus text exposition at most
// once per TTL (or per scrape when ttl == 0) and serves an immutable cached
// []byte to concurrent scrapes.
//
// Concurrency contract:
//   - a cache hit is lock-free and allocation-free (atomic.Pointer load only);
//   - refresh is single-flight; with ttl > 0, a caller that finds a refresh in
//     flight and has an older copy returns it immediately
//     (stale-while-revalidate), never waiting on the refresh;
//   - with ttl == 0 a concurrent scrape never receives an older copy: it waits
//     for the in-flight refresh and shares only the freshly produced body (or
//     renders itself if that refresh fails);
//   - a caller with no copy yet (first scrape) waits for the in-flight refresh
//     or renders inline once, honoring ctx cancellation.
//
// No history or persistence is kept: only the single current rendered body.
type ExpositionCache struct {
	reg *Registry
	ttl time.Duration
	now func() time.Time
	// render is an optional test hook; nil renders the registry.
	render func() []byte

	entry atomic.Pointer[cacheEntry]

	refreshMu sync.Mutex
	inFlight  chan struct{}
}

// NewExpositionCache constructs a cache for reg with the given TTL. ttl <= 0
// disables caching (each scrape renders current state, still single-flight).
func NewExpositionCache(reg *Registry, ttl time.Duration) *ExpositionCache {
	if ttl < 0 {
		ttl = 0
	}
	return &ExpositionCache{reg: reg, ttl: ttl, now: time.Now}
}

// TTL returns the configured cache TTL (0 means caching disabled).
func (c *ExpositionCache) TTL() time.Duration {
	if c == nil {
		return 0
	}
	return c.ttl
}

// Render returns the Prometheus exposition body, refreshing it when the cached
// copy is missing or older than the TTL. See the type comment for the
// single-flight and stale-while-revalidate behavior.
func (c *ExpositionCache) Render(ctx context.Context) ([]byte, error) {
	if c == nil {
		return nil, errors.New("metrics: nil exposition cache")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e := c.entry.Load(); e != nil && c.ttl > 0 && c.now().Sub(e.created) < c.ttl {
			return e.body, nil
		}

		c.refreshMu.Lock()
		if e := c.entry.Load(); e != nil && c.ttl > 0 && c.now().Sub(e.created) < c.ttl {
			c.refreshMu.Unlock()
			return e.body, nil
		}
		if wait := c.inFlight; wait != nil {
			prev := c.entry.Load()
			if c.ttl > 0 && prev != nil {
				// Stale-while-revalidate: never block behind a refresh when an
				// older copy exists.
				c.refreshMu.Unlock()
				return prev.body, nil
			}
			c.refreshMu.Unlock()
			select {
			case <-wait:
				// Share only the freshly produced copy. With ttl > 0 the waiter
				// had no copy (or its copy expired); with ttl == 0 a pre-existing
				// entry is stale by definition, so require a new entry pointer:
				// if the refresh failed, render inline instead of returning old
				// exposition.
				if e := c.entry.Load(); e != nil && e != prev &&
					(c.ttl <= 0 || c.now().Sub(e.created) < c.ttl) {
					return e.body, nil
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		wait := make(chan struct{})
		c.inFlight = wait
		c.refreshMu.Unlock()

		body, err := c.renderOnce()
		c.refreshMu.Lock()
		if err != nil {
			close(wait)
			c.inFlight = nil
			c.refreshMu.Unlock()
			return nil, err
		}
		// Publish the new entry and retire the in-flight marker atomically with
		// respect to waiters: a waiter that sees inFlight either holds
		// refreshMu before this block (and captures the old entry, so the new
		// pointer is recognized after wake) or after it (and starts/joins the
		// next refresh for ttl == 0, or hits the fresh check for ttl > 0).
		c.entry.Store(&cacheEntry{created: c.now(), body: body})
		close(wait)
		c.inFlight = nil
		c.refreshMu.Unlock()
		return body, nil
	}
}

func (c *ExpositionCache) renderOnce() (body []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("metrics: render panic: %v", p)
		}
	}()
	if c.render != nil {
		return c.render(), nil
	}
	var b strings.Builder
	b.Grow(8 << 10)
	if c.reg != nil {
		c.reg.writePrometheus(&b)
	}
	return []byte(b.String()), nil
}

// MetricsHandler serves the dedicated Prometheus endpoint: exact path
// /metrics, GET and HEAD only, Prometheus text 0.0.4 content type, and 404 for
// every other path (no pprof, no healthz).
type MetricsHandler struct {
	cache *ExpositionCache
}

// prometheusContentTypeValue is the immutable header value slice shared by
// responses so the cached scrape path performs no allocation for the header.
var prometheusContentTypeValue = []string{prometheusContentType}

func setPrometheusContentType(w http.ResponseWriter) {
	h := w.Header()
	if v := h["Content-Type"]; len(v) == 1 && v[0] == prometheusContentType {
		return
	}
	h["Content-Type"] = prometheusContentTypeValue
}

// NewMetricsHandler wraps cache as an http.Handler for either the dedicated
// metrics_addr listener or the deprecated /metrics alias on pprof_addr (both
// share the same cache).
func NewMetricsHandler(cache *ExpositionCache) *MetricsHandler {
	return &MetricsHandler{cache: cache}
}

func (h *MetricsHandler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/metrics" {
		http.NotFound(w, req)
		return
	}
	method := req.Method
	if method != http.MethodGet && method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if method == http.MethodHead {
		// HEAD returns headers only and does not trigger a refresh.
		setPrometheusContentType(w)
		w.WriteHeader(http.StatusOK)
		return
	}
	if h.cache == nil {
		http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
		return
	}
	body, err := h.cache.Render(req.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
		return
	}
	setPrometheusContentType(w)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
