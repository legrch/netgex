//go:build darwin

package socket

import (
	"errors"
	"io/fs"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	supported = true
	pathLimit = len(unix.RawSockaddrUnix{}.Path)
)

func credentials(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var peer *unix.Xucred
	var failed error
	err = raw.Control(func(fd uintptr) {
		peer, failed = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	})
	if joined := errors.Join(err, failed); joined != nil {
		return 0, joined
	}
	if peer.Version != 0 { // XUCRED_VERSION
		return 0, errors.New("credentials of an unknown version")
	}
	return peer.Uid, nil
}

func owner(info fs.FileInfo) (uint32, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}
