//go:build linux

package node

import (
	"fmt"
	"net"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/double12gzh/xtwin/pkg/errcode"
)

const unixPeerCredSupported = true

func fileOwnerUID(fi os.FileInfo) (uint32, bool) {
	if fi == nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return st.Uid, true
}

func verifyUnixConnPeerUID(conn *net.UnixConn, expectedUID uint32) error {
	if conn == nil {
		return errcode.ErrUnauthorized.WithMsg("missing unix socket connection")
	}
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return errcode.ErrUnauthorized.WithMsg("failed inspecting unix socket peer credentials").Wrap(err)
	}
	var (
		ucred  *unix.Ucred
		optErr error
	)
	if ctrlErr := rawConn.Control(func(fd uintptr) {
		ucred, optErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); ctrlErr != nil {
		return errcode.ErrUnauthorized.WithMsg("failed accessing unix socket descriptor").Wrap(ctrlErr)
	}
	if optErr != nil {
		return errcode.ErrUnauthorized.WithMsg("failed reading SO_PEERCRED from unix socket").Wrap(optErr)
	}
	if ucred == nil || ucred.Uid != expectedUID {
		gotUID := uint32(0)
		if ucred != nil {
			gotUID = ucred.Uid
		}
		return errcode.ErrUnauthorized.WithMsg(fmt.Sprintf("unix socket peer uid %d does not match expected uid %d", gotUID, expectedUID))
	}
	return nil
}
