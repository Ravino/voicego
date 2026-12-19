package main

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// phaseDeadline returns min(parent.Deadline, now+budget, now+remaining-reserve)
// as a child context. remaining is measured from now to parent's deadline when
// parent has one; if parent has no deadline, now+budget caps the phase. A
// non-positive budget yields an already-expired deadline.
func phaseDeadline(parent context.Context, now time.Time, budget, futureReserves time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	deadline := now.Add(budget)
	if budget <= 0 {
		deadline = now
	}
	if dl, ok := parent.Deadline(); ok {
		if dl.Before(deadline) {
			deadline = dl
		}
		if reserved := dl.Add(-futureReserves); reserved.Before(deadline) {
			deadline = reserved
		}
	}
	return context.WithDeadline(parent, deadline)
}

// shutdownActions are the per-phase shutdown entry points. Every action must
// initiate teardown synchronously and honour ctx (returning promptly when ctx
// is already expired while still issuing cancellations / group SIGKILLs).
type shutdownActions struct {
	stopAccepting      func()
	drainSessions      func(ctx context.Context) error
	shutdownSessions   func(ctx context.Context) error
	drainDispatcher    func(ctx context.Context) error
	shutdownDispatcher func(ctx context.Context) error
	shutdownEngines    func(ctx context.Context) error
	closeSinks         func(ctx context.Context) error
	stopAux            func(ctx context.Context) error
}

// shutdownAll drives the phased shutdown sequence with per-phase budgets
// derived from grace while never waiting past the caller ctx deadline.
//
// Phase budgets (fractions of grace, defaults in parentheses):
//
//	0 stop accepting   non-blocking
//	1 session drain   20% grace
//	2 dispatcher      40% grace, reserves 35% engine + sinkReserve
//	3 engines         remaining - sinkReserve
//	4 sink close      remaining
//	5 auxiliary       remaining
//
// sinkReserve = max(500ms, 10% grace).
func shutdownAll(ctx context.Context, grace time.Duration, logger *slog.Logger, act shutdownActions) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	start := time.Now()
	g := grace
	if g < 0 {
		g = 0
	}
	overall, overallCancel := context.WithDeadline(ctx, start.Add(g))
	defer overallCancel()

	sessionBudget := g * 20 / 100
	dispatcherBudget := g * 40 / 100
	engineReserve := g * 35 / 100
	sinkReserve := g * 10 / 100
	if sinkReserve < 500*time.Millisecond {
		sinkReserve = 500 * time.Millisecond
	}

	ok := true
	runPhase := func(name string, fn func() error) {
		pStart := time.Now()
		var err error
		if fn != nil {
			err = fn()
		}
		dur := time.Since(pStart)
		errStr := ""
		if err != nil {
			ok = false
			errStr = err.Error()
		}
		logger.Info("voicegod: shutdown phase",
			slog.String("phase", name),
			slog.Float64("duration_ms", float64(dur)/float64(time.Millisecond)),
			slog.String("err", errStr))
	}

	// Phase 0: stop accepting (non-blocking).
	runPhase("0_stop_accepting", func() error {
		if act.stopAccepting != nil {
			act.stopAccepting()
		}
		return nil
	})

	// Phase 1: session drain.
	runPhase("1_session_drain", func() error {
		now := time.Now()
		pctx, cancel := phaseDeadline(overall, now, sessionBudget, g-sessionBudget)
		defer cancel()
		var errs []error
		if act.drainSessions != nil {
			errs = append(errs, act.drainSessions(pctx))
		}
		if act.shutdownSessions != nil {
			errs = append(errs, act.shutdownSessions(pctx))
		}
		return errors.Join(errs...)
	})

	// Phase 2: dispatcher drain + worker join.
	runPhase("2_dispatcher_drain", func() error {
		now := time.Now()
		pctx, cancel := phaseDeadline(overall, now, dispatcherBudget, engineReserve+sinkReserve)
		defer cancel()
		var errs []error
		if act.drainDispatcher != nil {
			errs = append(errs, act.drainDispatcher(pctx))
		}
		if act.shutdownDispatcher != nil {
			errs = append(errs, act.shutdownDispatcher(pctx))
		}
		return errors.Join(errs...)
	})

	// Phase 3: engine supervisor shutdown (keeps sinkReserve for phase 4).
	runPhase("3_engine_shutdown", func() error {
		now := time.Now()
		pctx, cancel := phaseDeadline(overall, now, g, sinkReserve)
		defer cancel()
		if act.shutdownEngines != nil {
			return act.shutdownEngines(pctx)
		}
		return nil
	})

	// Phase 4: close sinks after workers and engines (SPEC §3 order).
	runPhase("4_sink_close", func() error {
		now := time.Now()
		pctx, cancel := phaseDeadline(overall, now, g, 0)
		defer cancel()
		if act.closeSinks != nil {
			return act.closeSinks(pctx)
		}
		return nil
	})

	// Phase 5: auxiliary stop (metrics, pprof, TLS, serve join).
	runPhase("5_auxiliary", func() error {
		now := time.Now()
		pctx, cancel := phaseDeadline(overall, now, g, 0)
		defer cancel()
		if act.stopAux != nil {
			return act.stopAux(pctx)
		}
		return nil
	})

	total := time.Since(start)
	logger.Info("voicegod: stopped",
		slog.Float64("total_ms", float64(total)/float64(time.Millisecond)),
		slog.Bool("phases_ok", ok))
	return ok
}
