// Package engine (import path voicego/pkg/sdk/engine, conventionally aliased
// `enginesdk`) is the helper SDK a voicego engine-plugin author builds on
// (SPEC_V2 §4.5). It hides ALL of the go-plugin server boilerplate so a plugin
// main() reduces to roughly:
//
//	func main() { enginesdk.Serve(myImpl) }
//
// The SDK owns: the magic-cookie + ProtocolVersion handshake config (single-
// sourced from pkg/api/engine/v1 so it can never drift from the host), reading
// and delivering the VOICEGO_PLUGIN_CONFIG path/bytes to the impl before serve
// (SPEC_V2 §4.6), serving the gRPC EngineService with panic-recovery and
// error-normalisation interceptors, signal handling + clean shutdown, the
// dev-only standalone mode (VOICEGO_ENGINE_STANDALONE env or WithStandalone,
// §9.2), and the debug-build gRPC reflection (§9.1, build tag debug_grpc).
//
// Two ways to author a plugin:
//
//  1. Implement enginev1.EngineServiceServer directly and pass it to Serve.
//     Full control over the gRPC surface (and the streaming Synthesize loop).
//
//  2. Implement the thinner Engine interface (this package) and wrap it with
//     Adapt — the SDK adapts it to gRPC, applies the default chunker (§2.2) so
//     PCM is re-framed to the 20–40 ms target sizing, and plumbs index marks.
//     A third-party author then implements only the synth callback.
//
// SDK semver (SPEC_V2 §4.5) is recorded in Version and surfaced to the host as
// EngineInfo.sdk_version (diagnostics only; negotiation uses protocol_version /
// protocol_minor, not this string).
package engine

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"

	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"

	enginev1 "voicego/pkg/api/engine/v1"
)

// Version is the SDK semver (ADR-0007 §2.3). SDK MAJOR matches protocol MAJOR
// (1); SDK MINOR tracks the protocol minor targeted plus additive Go API; SDK
// PATCH is bug fixes. It is reported to the host as EngineInfo.sdk_version for
// diagnostics only and is NOT used in version negotiation.
const Version = "1.3.0"

// StandaloneEnv, when set to a non-empty value in the plugin's env, puts Serve
// into the dev-only standalone mode (SPEC_V2 §9.2): the magic-cookie gate is
// skipped and the server binds a known local address so a developer can drive
// it with grpcurl. Equivalent to WithStandalone. The SDK does NOT parse a
// --standalone CLI flag; a plugin that wants one must pass WithStandalone(addr)
// itself (the in-tree stub does). Standalone mode logs a loud warning and is
// never used in the packaged service path.
const StandaloneEnv = "VOICEGO_ENGINE_STANDALONE"

// configEnv is the env var by which the host hands a plugin its own config path
// (SPEC_V2 §4.6). Single-sourced from the contract package.
const configEnv = enginev1.PluginConfigEnv

// options holds the resolved Serve configuration.
type options struct {
	logger     *slog.Logger
	standalone bool
	// standaloneAddr is the host:port the standalone listener binds. Empty =>
	// the SDK default (127.0.0.1:7700, matching the §9.3 grpcurl examples).
	standaloneAddr string
}

// Option configures Serve.
type Option func(*options)

// WithLogger sets the slog.Logger the SDK uses for its own diagnostics. If
// unset, the SDK uses LoggerFromEnv("") (honouring VOICEGO_PLUGIN_LOG_LEVEL /
// VOICEGO_PLUGIN_LOG_FORMAT, defaulting to info/text on stderr captured at call
// time — before Serve, because go-plugin's server redirects os.Stderr). The
// host supervisor owns the child's stderr pipe and relays those lines into
// host slog (SPEC_V2 §4.2).
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.logger = l
		}
	}
}

// WithStandalone forces standalone mode on (SPEC_V2 §9.2) regardless of the
// StandaloneEnv env var. addr is the listen address ("" => 127.0.0.1:7700).
func WithStandalone(addr string) Option {
	return func(o *options) {
		o.standalone = true
		if addr != "" {
			o.standaloneAddr = addr
		}
	}
}

const defaultStandaloneAddr = "127.0.0.1:7700"

// ErrNoConfig is returned by ConfigPath when VOICEGO_PLUGIN_CONFIG is unset.
// The host omits VOICEGO_PLUGIN_CONFIG when [[engines.engine]].config is empty
// (ADR-0007 §2.6), so a plugin with optional config should treat ErrNoConfig as
// "use built-in defaults". The SDK does NOT treat an unset/missing config as
// fatal on its own; surfacing init failure is the impl's job, via a
// handshake/GetInfo/Validate failure (SPEC_V2 §4.6 step 4).
var ErrNoConfig = errors.New("enginesdk: VOICEGO_PLUGIN_CONFIG is not set")

// ConfigPath returns the path the host handed this plugin via
// VOICEGO_PLUGIN_CONFIG (SPEC_V2 §4.6). It does NOT read or parse the file —
// voicegod never opens it and the SDK keeps that property; the plugin owns its
// config schema entirely (§5.2). Returns ErrNoConfig if unset (including when
// the host omits the variable for a config-less [[engines.engine]] entry).
//
// A plugin's init (load data files, init the TTS lib) should run BEFORE Serve so
// an init failure prevents the handshake from ever completing (the process
// exits / never serves → the host sees a failed handshake, §4.6 step 4).
func ConfigPath() (string, error) {
	p := os.Getenv(configEnv)
	if p == "" {
		return "", ErrNoConfig
	}
	return p, nil
}

// ConfigBytes is a convenience that reads the VOICEGO_PLUGIN_CONFIG file and
// returns its raw bytes for the plugin to parse with its own TOML/JSON/etc.
// parser. The SDK does not parse it (SPEC_V2 §4.6, §5.2). Returns ErrNoConfig
// if the env var is unset, or a wrapped os error if the file cannot be read.
func ConfigBytes() ([]byte, error) {
	p, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("enginesdk: reading %s=%q: %w", configEnv, p, err)
	}
	return b, nil
}

func defaultLogger() *slog.Logger {
	return LoggerFromEnv("")
}

// Serve runs the engine plugin server (SPEC_V2 §4.5). It blocks until the
// process is told to exit (go-plugin closes the connection, or, in standalone
// mode, a SIGINT/SIGTERM arrives, or — under go-plugin — the host's Kill()).
//
// impl is the gRPC EngineServiceServer implementation. Authors who prefer the
// thinner Engine interface should pass Adapt(myEngine) here.
//
// Boilerplate Serve handles (so the plugin main() does not):
//   - the magic-cookie + ProtocolVersion handshake (enginev1.Handshake()),
//   - selecting gRPC mode (not net/rpc) so streaming Synthesize works,
//   - debug-build gRPC reflection (build tag debug_grpc, §9.1),
//   - the dev-only standalone serve mode (§9.2),
//   - clean shutdown on signal in standalone mode.
//
// The plugin's own config (VOICEGO_PLUGIN_CONFIG, §4.6) is the impl's
// responsibility to read (via ConfigPath/ConfigBytes) BEFORE calling Serve, so
// init failures fail the handshake. Serve does not read it.
func Serve(impl enginev1.EngineServiceServer, opts ...Option) {
	o := &options{logger: defaultLogger(), standaloneAddr: defaultStandaloneAddr}
	if os.Getenv(StandaloneEnv) != "" {
		o.standalone = true
	}
	for _, fn := range opts {
		fn(o)
	}

	o.logger.Debug("engine plugin serving",
		"standalone", o.standalone,
		"sdk_version", Version)

	// Inject the Serve logger into an Adapt wrapper so recovered RPC panics are
	// logged through the configured logger.
	if a, ok := impl.(*adapter); ok {
		a.logger = o.logger
	}

	if o.standalone {
		serveStandalone(impl, o)
		return
	}

	// Normal go-plugin serve path: the host spawned us with the magic cookie in
	// env. go-plugin validates the cookie, prints the handshake line, and serves
	// the gRPC EngineService until the host closes the connection or Kill()s us.
	plugin.Serve(&plugin.ServeConfig{
		HandshakeConfig: enginev1.Handshake(),
		Plugins: plugin.PluginSet{
			enginev1.PluginName: &enginev1.GRPCPlugin{Impl: impl},
		},
		GRPCServer: func(serverOpts []grpc.ServerOption) *grpc.Server {
			s := grpc.NewServer(serverOptions(serverOpts, o.logger)...)
			registerReflection(s) // no-op unless built with -tags debug_grpc (§9.1)
			return s
		},
		Logger: newHCLogAdapter(o.logger),
	})
}

// serveStandalone runs the plugin as a plain gRPC server on a known local
// address WITHOUT the go-plugin magic-cookie gate (SPEC_V2 §9.2). Dev-only:
// faithful reproduction of the spawned behaviour (same impl, same config env)
// but reachable directly by grpcurl. Logs a loud warning.
func serveStandalone(impl enginev1.EngineServiceServer, o *options) {
	o.logger.Warn("engine plugin running in STANDALONE mode (dev only; magic-cookie gate skipped)",
		"addr", o.standaloneAddr)

	lis, err := listenStandalone(o.standaloneAddr)
	if err != nil {
		o.logger.Error("standalone listen failed", "addr", o.standaloneAddr, "err", err)
		os.Exit(1)
	}

	s := grpc.NewServer(serverOptions(nil, o.logger)...)
	enginev1.RegisterEngineServiceServer(s, impl)
	registerReflection(s)

	// Goroutine: signal watcher.
	//   owner:       serveStandalone (this call).
	//   stop signal: SIGINT/SIGTERM, OR the serve loop returning (which closes
	//                the listener, unblocking Serve and making this goroutine's
	//                GracefulStop a no-op).
	//   observation: the WaitGroup join below; the channel is buffered so the
	//                signal package never blocks delivering.
	var wg sync.WaitGroup
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-sigCh
		o.logger.Info("standalone shutdown signal received; stopping")
		s.GracefulStop()
	}()

	// Serve blocks until GracefulStop (above) or a fatal listener error.
	if err := s.Serve(lis); err != nil {
		o.logger.Error("standalone serve ended", "err", err)
	}
	signal.Stop(sigCh)
	close(sigCh) // unblock the signal goroutine if it never received a signal
	wg.Wait()
}
