package metrics

import (
	"os"
	"runtime"
	"runtime/debug"
	rmetrics "runtime/metrics"
	"strconv"
)

// BuildInfo is the static build/runtime identity exposed as
// voicegod_build_info. It is captured once at registry construction (and
// version may be overridden once by main via SetBuildInfo before Serve).
type BuildInfo struct {
	Version     string
	GoVersion   string
	GoOS        string
	GoArch      string
	VCSRevision string
	VCSModified string
}

// PauseCounts holds successful client pause-gate transitions by action.
type PauseCounts struct {
	Pause  uint64
	Resume uint64
}

// readBuildInfoStatic captures the process build info once. Version defaults
// to "devel"; main overrides it with server.Version for the shipped binary.
func readBuildInfoStatic() BuildInfo {
	bi := BuildInfo{
		Version:   "devel",
		GoVersion: runtime.Version(),
		GoOS:      runtime.GOOS,
		GoArch:    runtime.GOARCH,
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			bi.Version = v
		}
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				bi.VCSRevision = s.Value
			case "vcs.modified":
				bi.VCSModified = s.Value
			}
		}
	}
	return bi
}

// SetBuildInfo overrides the build_info version label once at startup (main
// passes server.Version so the endpoint matches X-CAPABILITIES). Subsequent
// calls update the stored copy atomically; nil-safe.
func (r *Registry) SetBuildInfo(version string) {
	if r == nil {
		return
	}
	base := r.buildInfo.Load()
	var bi BuildInfo
	if base != nil {
		bi = *base
	} else {
		bi = readBuildInfoStatic()
	}
	if version != "" {
		bi.Version = version
	}
	r.buildInfo.Store(&bi)
}

// PauseTransition records one successful client pause-gate state transition:
// it adjusts the active-paused gauge and increments the matching pause/resume
// counter. Unmatched resumes are ignored defensively so the gauge can never
// become negative. Nil-safe.
func (r *Registry) PauseTransition(paused bool) {
	if r == nil {
		return
	}
	if paused {
		r.pauseActive.Add(1)
		r.pauseTotal[0].Inc()
		return
	}
	for {
		cur := r.pauseActive.v.Load()
		if cur <= 0 {
			return
		}
		if r.pauseActive.v.CompareAndSwap(cur, cur-1) {
			r.pauseTotal[1].Inc()
			return
		}
	}
}

// sampleRuntimeMetrics reads the Go runtime and process memory gauges. It uses
// runtime/metrics fixed descriptors (no runtime.ReadMemStats STW) and is only
// called from Snapshot, i.e. on a cache refresh / periodic log snapshot, never
// on a hot path.
func sampleRuntimeMetrics() (goroutines int64, heapAlloc, gcCycles, rss uint64) {
	var samples [3]rmetrics.Sample
	samples[0].Name = "/sched/goroutines:goroutines"
	samples[1].Name = "/memory/classes/heap/objects:bytes"
	samples[2].Name = "/gc/cycles/total:gc-cycles"
	rmetrics.Read(samples[:])
	if samples[0].Value.Kind() == rmetrics.KindUint64 {
		goroutines = int64(samples[0].Value.Uint64())
	}
	if samples[1].Value.Kind() == rmetrics.KindUint64 {
		heapAlloc = samples[1].Value.Uint64()
	}
	if samples[2].Value.Kind() == rmetrics.KindUint64 {
		gcCycles = samples[2].Value.Uint64()
	}
	return goroutines, heapAlloc, gcCycles, residentMemoryBytes()
}

// residentMemoryBytes reads the process RSS from /proc/self/statm (field 2,
// resident pages). Returns 0 when unavailable (non-Linux, restricted procfs).
func residentMemoryBytes() uint64 {
	if runtime.GOOS != "linux" {
		return 0
	}
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	// statm: size resident shared text lib data dt (all in pages).
	i := 0
	skipField := func() {
		for i < len(data) && data[i] == ' ' {
			i++
		}
		for i < len(data) && data[i] != ' ' && data[i] != '\n' {
			i++
		}
	}
	skipField() // size
	for i < len(data) && data[i] == ' ' {
		i++
	}
	start := i
	for i < len(data) && data[i] >= '0' && data[i] <= '9' {
		i++
	}
	if start == i {
		return 0
	}
	pages, err := strconv.ParseUint(string(data[start:i]), 10, 64)
	if err != nil {
		return 0
	}
	return pages * uint64(os.Getpagesize())
}
