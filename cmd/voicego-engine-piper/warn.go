package main

import (
	"fmt"
	"runtime"
)

// warnSuboptimalConfig surfaces operator-config choices that silently defeat
// the round-2 latency work. Both checks are WARN, not FAIL: the engine still
// starts. Logged once, at handshake time.
func (e *piperEngine) warnSuboptimalConfig() {
	if e.cfg.voiceLRUCap < defaultVoiceLRUCap {
		e.logger.Warn(
			fmt.Sprintf("piper: voice_lru_cap=%d defeats latency optimisation — recommend >=%d; lang-switch will reload model on every voice change",
				e.cfg.voiceLRUCap, defaultVoiceLRUCap),
			"voice_lru_cap", e.cfg.voiceLRUCap,
			"recommended", defaultVoiceLRUCap,
		)
	}
	numCPU := runtime.NumCPU()
	if e.cfg.numThreads < numCPU/2 {
		e.logger.Warn(
			fmt.Sprintf("piper: num_threads=%d underutilises CPU (have %d cores); P5 default is %d for i7-1355U-class hybrid; set to %d or num_cpu/2 for fast first-chunk",
				e.cfg.numThreads, numCPU, defaultNumThreads, defaultNumThreads),
			"num_threads", e.cfg.numThreads,
			"num_cpu", numCPU,
			"recommended", defaultNumThreads,
		)
	}
}
