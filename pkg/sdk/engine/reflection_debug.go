//go:build debug_grpc

package engine

import (
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
)

// registerReflection registers the gRPC server reflection service so grpcurl
// can introspect a running plugin without the .proto (SPEC_V2 §9.1). This file
// is compiled ONLY under the debug_grpc build tag; release builds use the
// no-op variant in reflection_release.go, so there is no introspection surface
// in production.
func registerReflection(s *grpc.Server) {
	reflection.Register(s)
}
