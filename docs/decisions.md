# Architecture decisions

| Date | Decision | Reference |
|---|---|---|
| 2026-12-19 | Output sinks are owned per output module: Sprint 0 adds an exclusive per-module claim with claim-scoped terminal Cancel/Drain and close fencing; Sprint 1 replaces it with a per-module Output Arbiter (one device-executor goroutine owning the single sink handle, utterance leases, priority/aging, IMPORTANT preemption, residual-audio Cancel before next lease). | ADR-0001 `docs/adr/0001-output-sink-ownership.md` |
| 2026-12-19 | Per-triple queue is bounded by `queue_size` total pending (single mutex-protected five-lane queue, no unbounded lane drain), with aging (5 s/lane) and strict-higher per-triple preemption; STOP/CANCEL take `self`/`all`/client UID; `Enqueue` invokes an admission callback under the queue lock so `225` always precedes `701`/`702`/`703`/5xx for a message id. | ADR-0002 `docs/adr/0002-bounded-priority-queue.md` |
