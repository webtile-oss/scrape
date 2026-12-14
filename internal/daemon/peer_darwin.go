//go:build darwin

package daemon

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

// socketPeer dials socketPath and returns the process id and user id of the process that listens on it.
func socketPeer(socketPath string) (pid, uid int, err error) {
	conn, err := net.DialTimeout("unix", socketPath, peerDialTimeout)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = conn.Close() }()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, 0, fmt.Errorf("daemon: %s is not a unix connection", socketPath)
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var peerPID int
	var cred *unix.Xucred
	var pidErr, credErr error
	if err := raw.Control(func(fd uintptr) {
		peerPID, pidErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)   //nolint:gosec // G115: fd fits in int.
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED) //nolint:gosec // G115: fd fits in int.
	}); err != nil {
		return 0, 0, err
	}
	if pidErr != nil {
		return 0, 0, pidErr
	}
	if credErr != nil {
		return 0, 0, credErr
	}
	return peerPID, int(cred.Uid), nil
}

// processArgs returns the command line of pid from the kern.procargs2 sysctl: a 32-bit argc, the
// executable path, NUL padding, then argc NUL-terminated arguments.
func processArgs(pid int) ([]string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(raw) < 4 {
		return nil, fmt.Errorf("daemon: short kern.procargs2 for pid %d", pid)
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return nil, fmt.Errorf("daemon: malformed kern.procargs2 for pid %d", pid)
	}
	rest = bytes.TrimLeft(rest[i:], "\x00")
	args := make([]string, 0, argc)
	for len(args) < argc && len(rest) > 0 {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			args = append(args, string(rest))
			break
		}
		args = append(args, string(rest[:j]))
		rest = rest[j+1:]
	}
	return args, nil
}
