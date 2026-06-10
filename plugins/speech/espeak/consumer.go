package espeak

import (
	"time"

	"voicego/internal/engine"
)

// pollInterval is the cadence at which the consumer goroutine wakes
// to poll the per-request ringbuffer. 1 ms cadence keeps first-chunk
// latency well inside SPEC §13's 30 ms p99 budget while staying off
// the busy-loop CPU profile. See DESIGN_PHASE2.md §2.6.
const pollInterval = 1 * time.Millisecond

// consume is the per-request consumer goroutine. One per active
// Synthesize call. Per DESIGN_PHASE2.md §2.2 row 2 / §6 row 2.
//
// Spawned by engineImpl.Synthesize after the serializer has signalled
// readiness. The chunk buffer is borrowed from engineImpl.chunkBufPool
// and returned in defer.
//
// Stop:
//   - eos signal from the producer AND ringbuffer empty → normal
//     exit. out chan closed via defer; consumerDone signalled.
//   - cmd.ctx.Done → exit. out chan closed via defer; consumerDone
//     signalled. Any unread bytes in the ringbuffer are abandoned;
//     the watchdog will fire espeak_Cancel to unblock the
//     serializer's synchronize.
//
// Observation point: the for-select inside the loop.
func (e *engineImpl) consume(cmd *synthCmd, bufPtr *[]byte) {
	defer func() { cmd.consumerDone <- struct{}{} }()
	defer close(cmd.out)
	defer e.chunkBufPool.Put(bufPtr)

	buf := *bufPtr

	// handleCh is buffered 1 and the serializer sent the handle
	// before signalling readyErr, so this receive returns
	// immediately in the success path. The ctx.Done branch covers
	// the ctx-cancel-races-Synthesize edge.
	var h synthHandle
	select {
	case h = <-cmd.handleCh:
	case <-cmd.ctx.Done():
		// Drain handleCh defensively so the pool channel is empty.
		<-cmd.handleCh
		return
	}
	if h == nil {
		return
	}

	timer := e.timerPool.Get().(*time.Timer)
	defer func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		e.timerPool.Put(timer)
	}()

	for {
		n := h.read(buf)
		if n > 0 {
			chunk := engine.AudioChunk{PCM: buf[:n]}
			select {
			case cmd.out <- chunk:
			case <-cmd.ctx.Done():
				return
			}
		}
		if h.eos() && h.empty() {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(pollInterval)
		select {
		case <-timer.C:
		case <-cmd.ctx.Done():
			return
		}
	}
}
