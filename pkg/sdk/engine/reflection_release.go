//go:build !debug_grpc

package engine

import "google.golang.org/grpc"

// registerReflection is a no-op in release builds (SPEC_V2 §9.1): no gRPC
// reflection surface in production. The debug_grpc build tag swaps in the
// real registration (reflection_debug.go).
func registerReflection(_ *grpc.Server) {}
