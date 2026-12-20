package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"sync/atomic"
	"time"

	"voicego/internal/config"
	"voicego/internal/dispatch"
	"voicego/internal/obshttp"
)

// wedgeProvider is the nil-safe snapshot source for /debug/wedge. The pointer
// is published after the dispatcher is constructed; before then the handler
// answers 503 not ready so an early probe never blocks on startup.
type wedgeProvider struct {
	streamsInFlight func() int64
	activeTriples   func() int
}

func newWedgeProvider(d *dispatch.Dispatcher) *wedgeProvider {
	if d == nil {
		return nil
	}
	return &wedgeProvider{
		streamsInFlight: d.StreamsInFlight,
		activeTriples:   d.ActiveTriplesPublic,
	}
}

// wedgeHandler serves the BUG 2 wedge diagnostic endpoint: one-shot snapshot
// of dispatcher counters used to localise a wedge. Returns 503 not ready until
// the dispatcher exists.
func wedgeHandler(cell *atomic.Pointer[wedgeProvider]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p *wedgeProvider
		if cell != nil {
			p = cell.Load()
		}
		if p == nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		var streams int64
		var triples int
		if p.streamsInFlight != nil {
			streams = p.streamsInFlight()
		}
		if p.activeTriples != nil {
			triples = p.activeTriples()
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "streams_in_flight=%d\n", streams)
		fmt.Fprintf(w, "active_triples=%d\n", triples)
	}
}

// newDebugMux builds the optional HTTP debug mux served on [server].pprof_addr:
// /debug/pprof/*, /debug/wedge and the deprecated /metrics alias (which shares
// the same cached metrics handler as the dedicated metrics_addr endpoint).
func newDebugMux(metricsHandler http.Handler, wedge http.HandlerFunc) *http.ServeMux {
	mux := http.NewServeMux()
	if metricsHandler != nil {
		mux.Handle("/metrics", metricsHandler)
	}
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	if wedge != nil {
		mux.HandleFunc("/debug/wedge", wedge)
	}
	return mux
}

// obsEndpoints holds the optional pre-bound pprof and metrics HTTP endpoints.
type obsEndpoints struct {
	pprof   *obshttp.Endpoint
	metrics *obshttp.Endpoint
}

// Shutdown stops both endpoints with per-endpoint bounded timeouts. Idempotent
// (each Endpoint.Shutdown is idempotent) and nil-safe.
func (o *obsEndpoints) Shutdown(ctx context.Context) error {
	if o == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var errs []error
	stop := func(name string, ep *obshttp.Endpoint) {
		if ep == nil {
			return
		}
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := ep.Shutdown(c); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	stop("pprof", o.pprof)
	stop("metrics", o.metrics)
	return errors.Join(errs...)
}

// startObservabilityEndpoints normalizes and synchronously pre-binds the
// configured observability endpoints. Empty addresses stay disabled (default).
// A bind failure is returned synchronously after shutting down any endpoint
// already started in this call, so an explicitly enabled endpoint is either
// listening or startup fails loudly. Non-loopback bindings log one WARN.
func startObservabilityEndpoints(
	ctx context.Context,
	serverCfg config.ServerSection,
	logger *slog.Logger,
	metricsHandler http.Handler,
	wedge http.HandlerFunc,
) (*obsEndpoints, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	pprofAddr, pprofExposed, err := config.NormalizeListenAddr(serverCfg.PprofAddr)
	if err != nil {
		return nil, fmt.Errorf("server.pprof_addr: %w", err)
	}
	metricsAddr, metricsExposed, err := config.NormalizeListenAddr(serverCfg.MetricsAddr)
	if err != nil {
		return nil, fmt.Errorf("server.metrics_addr: %w", err)
	}
	out := &obsEndpoints{}
	cleanup := func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = out.Shutdown(c)
	}

	if metricsAddr != "" {
		if metricsExposed {
			logger.Warn("voicegod: endpoint exposed beyond loopback",
				slog.String("endpoint", "metrics"),
				slog.String("addr", metricsAddr))
		}
		ep, startErr := obshttp.Start(ctx, obshttp.Options{
			Name:         "metrics",
			Addr:         metricsAddr,
			Handler:      metricsHandler,
			WriteTimeout: 10 * time.Second,
			Logger:       logger,
		})
		if startErr != nil {
			cleanup()
			return nil, fmt.Errorf("bind server.metrics_addr %s: %w", metricsAddr, startErr)
		}
		out.metrics = ep
	}

	if pprofAddr != "" {
		if pprofExposed {
			logger.Warn("voicegod: endpoint exposed beyond loopback",
				slog.String("endpoint", "pprof"),
				slog.String("addr", pprofAddr))
		}
		ep, startErr := obshttp.Start(ctx, obshttp.Options{
			Name:    "pprof",
			Addr:    pprofAddr,
			Handler: newDebugMux(metricsHandler, wedge),
			// Profiles (CPU/trace) can run for seconds: no write timeout.
			WriteTimeout: 0,
			Logger:       logger,
		})
		if startErr != nil {
			cleanup()
			return nil, fmt.Errorf("bind server.pprof_addr %s: %w", pprofAddr, startErr)
		}
		out.pprof = ep
	}
	return out, nil
}
