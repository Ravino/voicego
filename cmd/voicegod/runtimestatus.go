package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"voicego/internal/config"
	enginehost "voicego/internal/plugin"
	goruntime "voicego/internal/runtime"
	"voicego/internal/server"
)

// runtimeState is the mutable, reload-owned portion of runtime.json. The
// process identity and runtime directory are fixed for the daemon lifetime.
type runtimeState struct {
	digest     string
	dropinDirs []string
	searchDirs []string
	generation uint64
	transport  goruntime.Transport
	lastReload *goruntime.ReloadRecord
}

// runtimeStatus serializes runtime.json writes for one daemon process. The
// writer is advisory status only: failures are logged and never fatal to the
// daemon. Close removes the file only when it still belongs to this process
// identity (pid + start_time_ticks).
type runtimeStatus struct {
	mu     sync.Mutex
	logger *slog.Logger

	path       string
	pid        int
	exe        string
	startTicks uint64
	bootID     string
	uid        int
	startedAt  time.Time

	configPath string
	state      runtimeState
	engines    func() []enginehost.EngineStatus
	closed     bool
	// held defers runtime.json publication until Publish is called. Startup
	// holds writes so identity is not externally discoverable before reload
	// handling is active and listeners are ready.
	held bool
}

// newRuntimeStatus resolves this process's identity and runtime directory. It
// returns nil (with a warning) when identity or the runtime directory cannot be
// established, so status never prevents the daemon from starting.
func newRuntimeStatus(
	logger *slog.Logger,
	configPath string,
	loaded *config.Loaded,
	engines func() []enginehost.EngineStatus,
) *runtimeStatus {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	exe, ticks, bootID, uid, err := currentProcessIdentity()
	if err != nil {
		logger.Warn("voicegod: runtime status disabled: process identity unavailable",
			slog.String("err", err.Error()))
		return nil
	}
	dir, err := goruntime.ResolveRuntimeDir()
	if err != nil {
		logger.Warn("voicegod: runtime status disabled: runtime directory unavailable",
			slog.String("err", err.Error()))
		return nil
	}
	st := &runtimeStatus{
		logger:     logger,
		path:       goruntime.RuntimeFilePath(dir),
		pid:        os.Getpid(),
		exe:        exe,
		startTicks: ticks,
		bootID:     bootID,
		uid:        uid,
		startedAt:  time.Now().UTC(),
		configPath: configPath,
		engines:    engines,
	}
	if loaded != nil {
		st.state = runtimeState{
			digest:     loaded.Digest(),
			dropinDirs: append([]string(nil), loaded.DropInDirs...),
			searchDirs: enginehost.SearchDirs(loaded.Root.Engines.PluginDir),
		}
	}
	return st
}

// currentProcessIdentity reads /proc/self/exe, field 22 of /proc/self/stat,
// the kernel boot id and the effective uid for runtime.json identity fields.
func currentProcessIdentity() (exe string, ticks uint64, bootID string, uid int, err error) {
	exe, err = os.Readlink("/proc/self/exe")
	if err != nil {
		return "", 0, "", 0, fmt.Errorf("read /proc/self/exe: %w", err)
	}
	if exe == "" {
		return "", 0, "", 0, errors.New("empty /proc/self/exe")
	}
	statData, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return "", 0, "", 0, fmt.Errorf("read /proc/self/stat: %w", err)
	}
	ticks, err = parseProcStartTicks(statData)
	if err != nil {
		return "", 0, "", 0, err
	}
	bootRaw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", 0, "", 0, fmt.Errorf("read boot_id: %w", err)
	}
	bootID = strings.TrimSpace(string(bootRaw))
	if bootID == "" {
		return "", 0, "", 0, errors.New("empty boot_id")
	}
	uid = os.Geteuid()
	return exe, ticks, bootID, uid, nil
}

func parseProcStartTicks(data []byte) (uint64, error) {
	idx := bytes.LastIndexByte(data, ')')
	if idx < 0 || idx+1 >= len(data) {
		return 0, errors.New("malformed /proc/self/stat: missing comm terminator")
	}
	fields := strings.Fields(string(data[idx+1:]))
	const startTimeIndex = 22 - 3
	if len(fields) <= startTimeIndex {
		return 0, fmt.Errorf("malformed /proc/self/stat: %d fields after comm", len(fields))
	}
	v, err := strconv.ParseUint(fields[startTimeIndex], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("malformed /proc/self/stat starttime: %w", err)
	}
	return v, nil
}

// Hold defers runtime.json writes until Publish. State updates continue to
// accumulate in memory. Idempotent.
func (s *runtimeStatus) Hold() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.held = true
	s.mu.Unlock()
}

// Publish ends Hold and writes the current state. It is a no-op on a closed
// status. Idempotent.
func (s *runtimeStatus) Publish() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.held = false
	s.writeLocked()
}

// SetTransport updates the bound UNIX socket path reported in runtime.json.
func (s *runtimeStatus) SetTransport(t goruntime.Transport) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.state.transport = t
	s.mu.Unlock()
}

// SetActive replaces the reload-owned runtime state, then rewrites
// runtime.json. It preserves the transport bound earlier by SetTransport
// unless the incoming state supplies a socket path. A closed status ignores
// updates.
func (s *runtimeStatus) SetActive(state runtimeState) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	next := cloneRuntimeState(state)
	if next.transport.UnixSocket == "" {
		next.transport = s.state.transport
	}
	s.state = next
	if !s.held {
		s.writeLocked()
	}
}

// Write rewrites runtime.json from the current state.
func (s *runtimeStatus) Write() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.held {
		return
	}
	s.writeLocked()
}

func (s *runtimeStatus) writeLocked() {
	rf := &goruntime.RuntimeFile{
		SchemaVersion:    goruntime.SchemaVersion,
		PID:              s.pid,
		Exe:              s.exe,
		StartTimeTicks:   s.startTicks,
		BootID:           s.bootID,
		UID:              s.uid,
		ConfigPath:       s.configPath,
		ConfigDigest:     s.state.digest,
		LoadedDropinDirs: append([]string(nil), s.state.dropinDirs...),
		SearchDirs:       append([]string(nil), s.state.searchDirs...),
		Generation:       s.state.generation,
		StartedAt:        s.startedAt,
		UpdatedAt:        time.Now().UTC(),
		Transport:        s.state.transport,
		LastReload:       cloneReloadRecord(s.state.lastReload),
	}
	if s.engines != nil {
		statuses := s.engines()
		rf.Engines = make([]goruntime.EngineRuntime, 0, len(statuses))
		for _, st := range statuses {
			rf.Engines = append(rf.Engines, goruntime.EngineRuntime{
				Name:         st.Name,
				State:        st.State,
				PID:          st.PID,
				ResolvedPath: st.ResolvedPath,
				Load:         st.Load,
				OutputModule: st.OutputModule,
				Fingerprint:  st.Fingerprint,
			})
		}
	}
	if err := goruntime.WriteRuntimeFile(s.path, rf); err != nil {
		s.logger.Warn("voicegod: write runtime status",
			slog.String("path", s.path),
			slog.String("err", err.Error()))
	}
}

// Close disables further writes and best-effort removes runtime.json if it
// still carries this process's pid and start time.
func (s *runtimeStatus) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	removed, err := goruntime.RemoveRuntimeFile(s.path, s.pid, s.startTicks)
	if err != nil {
		s.logger.Warn("voicegod: remove runtime status",
			slog.String("path", s.path),
			slog.String("err", err.Error()))
		return
	}
	if removed {
		s.logger.Debug("voicegod: removed runtime status", slog.String("path", s.path))
	}
}

// Path returns the selected runtime.json path (empty on nil).
func (s *runtimeStatus) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

func cloneRuntimeState(in runtimeState) runtimeState {
	out := in
	out.dropinDirs = append([]string(nil), in.dropinDirs...)
	out.searchDirs = append([]string(nil), in.searchDirs...)
	out.lastReload = cloneReloadRecord(in.lastReload)
	return out
}

func cloneReloadRecord(r *goruntime.ReloadRecord) *goruntime.ReloadRecord {
	if r == nil {
		return nil
	}
	out := *r
	out.Changed = append([]string(nil), r.Changed...)
	out.Errors = append([]goruntime.Diagnostic(nil), r.Errors...)
	out.Warnings = append([]goruntime.Diagnostic(nil), r.Warnings...)
	out.RestartRequired = append([]string(nil), r.RestartRequired...)
	out.RestartRequiredFiles = append([]string(nil), r.RestartRequiredFiles...)
	return &out
}

// runtimeStateForLoaded builds the initial/reload runtime state for loaded.
func runtimeStateForLoaded(loaded *config.Loaded, generation uint64, transport goruntime.Transport, last *goruntime.ReloadRecord) runtimeState {
	state := runtimeState{
		generation: generation,
		transport:  transport,
		lastReload: last,
	}
	if loaded != nil {
		state.digest = loaded.Digest()
		state.dropinDirs = append([]string(nil), loaded.DropInDirs...)
		state.searchDirs = enginehost.SearchDirs(loaded.Root.Engines.PluginDir)
	}
	return state
}

// runtimeSocketPathFromTransports picks the bound UNIX transport address from
// server.Transports() for runtime.json. TCP-only daemons leave it empty.
func runtimeUnixSocket(infos []server.TransportInfo) string {
	for _, info := range infos {
		if info.Name == "unix" && filepath.IsAbs(info.Addr) {
			return info.Addr
		}
	}
	for _, info := range infos {
		if info.Name == "unix+tls" && filepath.IsAbs(info.Addr) {
			return info.Addr
		}
	}
	return ""
}
