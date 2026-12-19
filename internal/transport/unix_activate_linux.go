//go:build linux

package transport

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"syscall"
	"time"
)

// verifyActivatedSocketIdentity verifies that the inherited listening socket
// is the socket currently reachable at path.
//
// On Linux fstat(listener fd) returns the sockfs inode, which never equals
// lstat(path)'s filesystem inode. The kernel's unix_diag netlink interface
// exposes both the sockfs inode (udiag_ino) and the bound filesystem inode/device
// (UNIX_DIAG_VFS attribute); matching those against lstat(path) proves the
// inherited socket is the file at path (it fails if the path was unlinked, or
// replaced by another socket, even when the pathname string is identical).
// When the netlink diag socket is unavailable (e.g. a seccomp/address-family
// restriction), we fall back to /proc/net/unix path matching plus a duplicate
// pathname check.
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
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("socket activation: unsupported stat for %s", path)
	}
	var sockIno uint64
	haveIno := false
	rc, err := ln.SyscallConn()
	if err != nil {
		return fmt.Errorf("socket activation: listener control: %w", err)
	}
	if err := rc.Control(func(fd uintptr) {
		var fst syscall.Stat_t
		if fstatErr := syscall.Fstat(int(fd), &fst); fstatErr == nil {
			sockIno = uint64(fst.Ino)
			haveIno = true
		}
	}); err != nil {
		return fmt.Errorf("socket activation: listener control: %w", err)
	}
	if !haveIno {
		return fmt.Errorf("socket activation: cannot stat inherited listener")
	}

	// Primary: unix_diag VFS identity (exact filesystem inode match).
	vfsDev, vfsIno, found, derr := unixDiagVFSForSocket(sockIno, path)
	if derr == nil {
		if !found {
			return fmt.Errorf("socket activation: inherited fd is not a listening unix socket bound to %s", path)
		}
		// The filesystem inode number is the identity link: the bound
		// socket's dentry keeps the old inode alive, so a new socket at the
		// same path (or a renamed replacement) gets a different inode number.
		// Device numbers are not compared because unix_diag reports the
		// superblock device, which can differ from lstat's st_dev on
		// subvolume filesystems (e.g. btrfs).
		_ = vfsDev
		if uint64(vfsIno) != st.Ino {
			return fmt.Errorf("socket activation: inherited fd socket identity does not match %s (vfs_ino=%d want=%d; path was unlinked or replaced)",
				path, vfsIno, st.Ino)
		}
		return nil
	}
	if !errors.Is(derr, errDiagUnavailable) {
		return fmt.Errorf("socket activation: verify %s: %w", path, derr)
	}

	// Fallback when SOCK_DIAG is unavailable: /proc/net/unix path match and a
	// duplicate-listener check (a rebound path leaves two listening entries
	// with the same pathname because the unlinked socket keeps its name).
	return verifyViaProcNetUnix(sockIno, path)
}

var errDiagUnavailable = errors.New("unix_diag unavailable")

const (
	diagDiagByFamily = 20 // SOCK_DIAG_BY_FAMILY
	unixDiagName     = 0
	unixDiagVFS      = 1
	unixAcceptConn   = 0x10000
)

// unixDiagVFSForSocket queries the kernel unix_diag interface for the socket
// with sockfs inode sockIno. It returns the bound path's filesystem device and
// inode from UNIX_DIAG_VFS, requiring NAME to equal path.
func unixDiagVFSForSocket(sockIno uint64, path string) (dev, ino uint32, found bool, err error) {
	if sockIno > math.MaxUint32 {
		return 0, 0, false, nil
	}
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, syscall.NETLINK_INET_DIAG)
	if err != nil {
		if errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPROTONOSUPPORT) {
			return 0, 0, false, errDiagUnavailable
		}
		return 0, 0, false, err
	}
	defer syscall.Close(fd)
	if err := syscall.SetNonblock(fd, true); err != nil {
		return 0, 0, false, err
	}
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return 0, 0, false, err
	}
	// struct unix_diag_req: u8 family, u8 protocol, u16 pad, u32 states,
	// u32 ino, u32 show, u32 cookie[2] (24 bytes).
	ne := binary.NativeEndian
	req := make([]byte, 16+24)
	ne.PutUint32(req[0:4], uint32(len(req)))
	ne.PutUint16(req[4:6], diagDiagByFamily)
	ne.PutUint16(req[6:8], syscall.NLM_F_REQUEST|syscall.NLM_F_DUMP)
	ne.PutUint32(req[8:12], 1) // seq
	ne.PutUint32(req[12:16], 0)
	req[16] = syscall.AF_UNIX
	req[17] = 0
	ne.PutUint32(req[20:24], 0xffffffff) // all states
	ne.PutUint32(req[24:28], 0)          // all inodes
	ne.PutUint32(req[28:32], (1<<unixDiagName)|(1<<unixDiagVFS))
	sa := &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}
	if err := syscall.Sendto(fd, req, 0, sa); err != nil {
		if errors.Is(err, syscall.EAFNOSUPPORT) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
			return 0, 0, false, errDiagUnavailable
		}
		return 0, 0, false, err
	}

	wantIno := uint32(sockIno)
	buf := make([]byte, 64*1024)
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		n, _, rerr := syscall.Recvfrom(fd, buf, 0)
		if rerr != nil {
			if errors.Is(rerr, syscall.EAGAIN) || errors.Is(rerr, syscall.EWOULDBLOCK) {
				if time.Now().After(deadline) {
					return 0, 0, false, errors.New("unix_diag: timed out")
				}
				time.Sleep(time.Millisecond)
				continue
			}
			if errors.Is(rerr, syscall.EAFNOSUPPORT) || errors.Is(rerr, syscall.EPERM) || errors.Is(rerr, syscall.EACCES) {
				return 0, 0, false, errDiagUnavailable
			}
			return 0, 0, false, rerr
		}
		msgs, perr := syscall.ParseNetlinkMessage(buf[:n])
		if perr != nil {
			return 0, 0, false, perr
		}
		for _, m := range msgs {
			switch m.Header.Type {
			case syscall.NLMSG_DONE:
				return dev, ino, found, nil
			case syscall.NLMSG_ERROR:
				if len(m.Data) >= 4 {
					code := int32(ne.Uint32(m.Data[0:4]))
					if code == 0 {
						continue
					}
					serr := syscall.Errno(-code)
					if errors.Is(serr, syscall.EAFNOSUPPORT) || errors.Is(serr, syscall.EPERM) || errors.Is(serr, syscall.EACCES) || errors.Is(serr, syscall.EINVAL) {
						return 0, 0, false, errDiagUnavailable
					}
					return 0, 0, false, serr
				}
			case diagDiagByFamily:
				entryIno, entryName, entryDev, entryVFSIno, ok := parseUnixDiagMsg(m.Data)
				if !ok || entryIno != wantIno {
					continue
				}
				if entryName != path {
					return 0, 0, false, fmt.Errorf("unix_diag: inherited socket is bound to %q, want %q", entryName, path)
				}
				return entryDev, entryVFSIno, true, nil
			}
		}
	}
}

// parseUnixDiagMsg parses one unix_diag_msg and its attributes.
func parseUnixDiagMsg(data []byte) (sockIno uint32, name string, vfsDev, vfsIno uint32, ok bool) {
	if len(data) < 16 {
		return 0, "", 0, 0, false
	}
	ne := binary.NativeEndian
	sockIno = ne.Uint32(data[4:8])
	name = ""
	off := 16
	for off+4 <= len(data) {
		rlen := int(ne.Uint16(data[off : off+2]))
		rtype := ne.Uint16(data[off+2 : off+4])
		if rlen < 4 || off+rlen > len(data) {
			break
		}
		val := data[off+4 : off+rlen]
		switch rtype {
		case unixDiagName:
			name = strings.TrimRight(string(val), "\x00")
		case unixDiagVFS:
			if len(val) >= 8 {
				vfsIno = ne.Uint32(val[0:4])
				vfsDev = ne.Uint32(val[4:8])
			}
		}
		off += (rlen + 3) &^ 3
	}
	return sockIno, name, vfsDev, vfsIno, true
}

// verifyViaProcNetUnix is the fallback when unix_diag cannot be queried: the
// inherited sockfs inode must appear in /proc/net/unix under path, and no
// second listening socket may carry the same pathname.
func verifyViaProcNetUnix(sockIno uint64, path string) error {
	want := strings.TrimRight(path, "/")
	f, err := os.Open("/proc/net/unix")
	if err != nil {
		return fmt.Errorf("socket activation: open /proc/net/unix: %w", err)
	}
	defer f.Close()
	ino := fmt.Sprintf("%d", sockIno)
	found := false
	samePath := 0
	sc := bufio.NewScanner(f)
	first := true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}
		if fields[6] != ino {
			continue
		}
		rest := line
		for i := 0; i < 7; i++ {
			rest = strings.TrimLeft(rest, " \t")
			idx := strings.IndexAny(rest, " \t")
			if idx < 0 {
				rest = ""
				break
			}
			rest = rest[idx:]
		}
		bound := strings.TrimSpace(rest)
		if bound == path || bound == want {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("socket activation: inherited fd is not the socket at %s (path was unlinked or replaced)", path)
	}
	// Second pass: reject a rebound/replaced path (two listening sockets with
	// the same pathname).
	_, _ = f.Seek(0, 0)
	sc = bufio.NewScanner(f)
	first = true
	for sc.Scan() {
		line := sc.Text()
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 7 {
			continue
		}
		var flags uint64
		if _, serr := fmt.Sscanf(fields[3], "%x", &flags); serr != nil {
			continue
		}
		if flags&unixAcceptConn == 0 {
			continue
		}
		rest := line
		for i := 0; i < 7; i++ {
			rest = strings.TrimLeft(rest, " \t")
			idx := strings.IndexAny(rest, " \t")
			if idx < 0 {
				rest = ""
				break
			}
			rest = rest[idx:]
		}
		bound := strings.TrimSpace(rest)
		if bound == path || bound == want {
			samePath++
		}
	}
	if samePath > 1 {
		return fmt.Errorf("socket activation: multiple listening sockets share the path %s (path was rebound)", path)
	}
	return nil
}
