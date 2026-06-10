// Package enginev1 holds the canonical voicego v2 engine plugin gRPC contract
// and its generated Go bindings (SPEC_V2 §1).
//
// Regenerate the *.pb.go files from engine.proto with:
//
//	go generate ./pkg/api/engine/...
//
// Requires protoc on PATH plus protoc-gen-go and protoc-gen-go-grpc (install
// with `go install google.golang.org/protobuf/cmd/protoc-gen-go@latest` and
// `go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest`; ensure
// $(go env GOPATH)/bin is on PATH). The generated files are committed.
package enginev1

//go:generate protoc --proto_path=. --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative engine.proto
