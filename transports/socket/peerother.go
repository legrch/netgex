//go:build !darwin && !linux

package socket

import (
	"errors"
	"io/fs"
	"net"
)

const (
	supported = false
	pathLimit = 0
)

func credentials(*net.UnixConn) (uint32, error) { return 0, errors.ErrUnsupported }

func owner(fs.FileInfo) (uint32, bool) { return 0, false }
