// Package obshttp starts the optional observability HTTP endpoints (pprof and
// Prometheus metrics) with synchronous bind, bounded HTTP timeouts, and
// graceful idempotent shutdown.
//
// Start calls net.Listen synchronously BEFORE launching the serving goroutine,
// so a bind failure is returned to the caller (fatal at startup for an
// explicitly enabled endpoint) and the "listening" INFO log carries the actual
// bound address (including the resolved port when addr used port 0).
package obshttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"voicego/internal/safego"
)

// Fixed HTTP server limits applied to every observability endpoint.
const (
	// ReadHeaderTimeout bounds reading request headers (slowloris guard).
	ReadHeaderTimeout = 5 * time.Second
	// ReadTimeout bounds reading an entire request (GET/HEAD have no body).
	ReadTimeout = 5 * time.Second
	// IdleTimeout bounds keep-alive idle connections.
	IdleTimeout = 30 * time.Second
	// MaxHeaderBytes bounds request header size (16 KiB).
	MaxHeaderBytes = 16 << 10
)

// Options configures one observability HTTP endpoint.
type Options struct {
	// Name is the endpoint name used in logs ("pprof" or "metrics").
	Name string
	// Addr is the normalized host:port listen address (config.NormalizeListenAddr).
	// Port 0 binds an ephemeral port; Endpoint.Addr reports the actual address.
	Addr string
	// Handler serves requests. Required.
	Handler http.Handler
	// ReadTimeout bounds reading an entire request. <= 0 selects the 5s
	// default.
	ReadTimeout time.Duration
	// WriteTimeout bounds response writes. 0 keeps WriteTimeout disabled (used
	// for pprof endpoints, where CPU/trace profiles can run for seconds);
	// metrics uses 10s.
	WriteTimeout time.Duration
	// IdleTimeout bounds keep-alive idle connections. <= 0 selects the 30s
	// default.
	IdleTimeout time.Duration
	// Logger receives the INFO "voicegod: <name> listening" line and any
	// post-start serving ERROR. nil discards logs.
	Logger *slog.Logger
}

// Endpoint is a running observability HTTP server.
type Endpoint struct {
	name   string
	logger *slog.Logger
	srv    *http.Server
	addr   string
	done   chan struct{}

	mu           sync.Mutex
	closed       bool
	shutdownDone chan struct{}
	shutdownErr  error
}

// Start binds opt.Addr synchronously and starts serving opt.Handler on a
// panic-recovered goroutine. A bind error is returned synchronously before any
// "listening" log line is emitted.
func Start(ctx context.Context, opt Options) (*Endpoint, error) {
	if opt.Handler == nil {
		return nil, errors.New("obshttp: nil handler")
	}
	if opt.Addr == "" {
		return nil, errors.New("obshttp: empty address")
	}
	if opt.Name == "" {
		opt.Name = "http"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", opt.Addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", opt.Addr, err)
	}
	addr := ln.Addr().String()
	readTimeout := opt.ReadTimeout
	if readTimeout <= 0 {
		readTimeout = ReadTimeout
	}
	idleTimeout := opt.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = IdleTimeout
	}
	srv := &http.Server{
		Handler:           opt.Handler,
		ReadHeaderTimeout: ReadHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      opt.WriteTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    MaxHeaderBytes,
	}
	e := &Endpoint{
		name:   opt.Name,
		logger: logger,
		srv:    srv,
		addr:   addr,
		done:   make(chan struct{}),
	}

	logger.Info("voicegod: "+opt.Name+" listening", slog.String("addr", addr))

	go func() {
		defer close(e.done)
		defer safego.Recover(logger, "voicegod."+opt.Name+"_server", nil)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Error("voicegod: "+opt.Name+" server",
				slog.String("addr", addr),
				slog.String("err", serveErr.Error()))
		}
	}()
	return e, nil
}

// Addr returns the actual bound listen address (host:port), including the
// resolved port when the configured address used port 0.
func (e *Endpoint) Addr() string {
	if e == nil {
		return ""
	}
	return e.addr
}

// Shutdown gracefully stops the HTTP server, bounded by ctx. It is idempotent;
// sequential repeated calls return the first shutdown result, and concurrent
// callers wait for the in-flight shutdown to complete (or their own ctx) before
// returning that result. On timeout/error the listener is force-closed so the
// port is released.
func (e *Endpoint) Shutdown(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.mu.Lock()
	if e.closed {
		done := e.shutdownDone
		e.mu.Unlock()
		select {
		case <-done:
			e.mu.Lock()
			err := e.shutdownErr
			e.mu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.closed = true
	e.shutdownDone = make(chan struct{})
	done := e.shutdownDone
	e.mu.Unlock()

	err := e.srv.Shutdown(ctx)
	if err != nil {
		_ = e.srv.Close()
		select {
		case <-e.done:
		case <-time.After(time.Second):
		}
	} else {
		select {
		case <-e.done:
		case <-ctx.Done():
			_ = e.srv.Close()
			err = ctx.Err()
			select {
			case <-e.done:
			case <-time.After(time.Second):
			}
		}
	}

	e.mu.Lock()
	e.shutdownErr = err
	e.mu.Unlock()
	close(done)
	return err
}
