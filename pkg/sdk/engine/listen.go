package engine

import (
	"fmt"
	"net"
)

// listenStandalone opens a TCP listener for standalone dev mode (SPEC_V2 §9.2).
// TCP (not a unix socket) so the §9.3 grpcurl examples (`-plaintext
// localhost:7700`) work unchanged.
func listenStandalone(addr string) (net.Listener, error) {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("enginesdk: standalone listen on %q: %w", addr, err)
	}
	return lis, nil
}
