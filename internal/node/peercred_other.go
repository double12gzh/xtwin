//go:build !darwin && !linux

package node

import (
	"net"
	"os"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const unixPeerCredSupported = false

func fileOwnerUID(_ os.FileInfo) (uint32, bool) {
	return 0, false
}

func verifyUnixConnPeerUID(_ *net.UnixConn, _ uint32) error {
	return errcode.ErrConfigInvalid.WithMsg("unix socket peer credential verification is unsupported on this OS")
}
