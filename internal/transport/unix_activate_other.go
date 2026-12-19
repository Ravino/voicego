//go:build !linux

package transport

import (
	"fmt"
	"os"
	"syscall"
)

func verifyActivatedSocketIdentity(ln interface {
	SyscallConn() (syscall.RawConn, error)
}, path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("socket activation: configured socket %s is missing: %w", path, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("socket activation: configured path %s is not a socket", path)
	}
	return nil
}
