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
//
// On a host without system protoc, the project-local toolchain (the `.toolchain`
// directory at the repository root) works — run from the repository root:
//
//	export PATH="$PWD/.toolchain/gopath/bin:$PWD/.toolchain/bin:$PATH"
//	go generate ./pkg/api/engine/...
//
// (protoc 29.3 and protoc-gen-go v1.36.10 are installed under .toolchain;
// protoc-gen-go-grpc v1.5.1 is the newest release compatible with Go 1.24.)
package enginev1

//go:generate protoc --proto_path=. --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative engine.proto
