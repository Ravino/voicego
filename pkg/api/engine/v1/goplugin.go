package enginev1

// go-plugin binding for the EngineService contract (SPEC_V2 §4.2, §4.5).
//
// This file lives in the CONTRACT package (enginev1) on purpose: both sides of
// the boundary need the identical binding, and neither side should re-derive
// the magic cookie / protocol-version handshake independently (they must match
// byte-for-byte or go-plugin refuses the connection).
//
//   - The HOST (voicegod supervisor, internal/plugin) uses GRPCClient to obtain
//     an EngineServiceClient from a dialed connection.
//   - A PLUGIN author (via pkg/sdk/engine) uses GRPCServer to register their
//     EngineServiceServer implementation onto the broker's grpc.Server.
//
// Both reference Handshake() so the cookie + ProtocolVersion are single-sourced
// from version.go.

import (
	"context"

	plugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
)

// PluginName is the go-plugin dispense key for the EngineService plugin. There
// is exactly one plugin kind per engine binary, so a single fixed key suffices
// (SPEC_V2 §4.2; go-plugin keys its PluginSet by this string).
const PluginName = "engine"

// Handshake is the shared go-plugin handshake config (SPEC_V2 §4.2, §4.4). The
// host sets MagicCookieKey=MagicCookieValue in the plugin's env; the plugin's
// server checks it. ProtocolVersion is the engine-contract MAJOR — go-plugin
// refuses to connect host↔plugin across a mismatched ProtocolVersion before any
// RPC (the first-line breaking-change guard, §4.4 axis 1).
//
// Both the host ClientConfig and the SDK ServeConfig embed this exact value, so
// a single edit to version.go re-pins both ends.
func Handshake() plugin.HandshakeConfig {
	return plugin.HandshakeConfig{
		ProtocolVersion:  uint(ProtocolVersion),
		MagicCookieKey:   MagicCookieKey,
		MagicCookieValue: MagicCookieValue,
	}
}

// GRPCPlugin is the go-plugin GRPCPlugin binding for EngineService. It carries
// the optional server-side Impl (set only on the plugin/SDK side; the host
// leaves it nil and uses GRPCClient only).
//
// It implements both plugin.Plugin and plugin.GRPCPlugin. The net/rpc methods
// (Server/Client) are intentionally unsupported: voicego engines are gRPC-only
// (SPEC_V2 §4.2 selects gRPC mode so the streaming Synthesize is available), and
// AllowedProtocols pins ProtocolGRPC, so go-plugin never reaches the net/rpc
// path.
type GRPCPlugin struct {
	plugin.NetRPCUnsupportedPlugin

	// Impl is the engine implementation served on the plugin side. The SDK sets
	// it before Serve; the host never sets it (host is client-only).
	Impl EngineServiceServer
}

// Ensure the binding satisfies the go-plugin GRPCPlugin interface at compile
// time (it embeds NetRPCUnsupportedPlugin for the net/rpc half of Plugin).
var _ plugin.GRPCPlugin = (*GRPCPlugin)(nil)

// GRPCServer registers the embedded EngineServiceServer implementation onto the
// broker-provided grpc.Server. Called by go-plugin on the PLUGIN side at serve
// time (SPEC_V2 §4.5 — the SDK wires this up so the author only supplies Impl).
func (p *GRPCPlugin) GRPCServer(_ *plugin.GRPCBroker, s *grpc.Server) error {
	RegisterEngineServiceServer(s, p.Impl)
	return nil
}

// GRPCClient returns an EngineServiceClient over the dialed connection. Called
// by go-plugin on the HOST side when the supervisor dispenses the plugin
// (SPEC_V2 §4.2). The returned interface{} is the generated EngineServiceClient;
// the host's engine client type-asserts and wraps it.
func (p *GRPCPlugin) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, c *grpc.ClientConn) (any, error) {
	return NewEngineServiceClient(c), nil
}
