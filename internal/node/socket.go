package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/double12gzh/xtwin/pkg/errcode"
	"github.com/double12gzh/xtwin/pkg/logger"
)

const (
	unixSocketProbeTimeout = 200 * time.Millisecond
	unixSocketDialTimeout  = 5 * time.Second
)

// ServeUnixSocket runs XTwin's controlled NDJSON-RPC 2.0 host over a local Unix domain socket
// with strict 0600 permissions, symlink containment, peer UID verification, and detached task retention.
func ServeUnixSocket(ctx context.Context, socketPath string, opts ServerOptions) error {
	if !unixPeerCredSupported {
		return errcode.ErrConfigInvalid.WithMsg("unix domain socket host requires darwin or linux")
	}
	resolvedSock, err := resolveSafeSocketPath(ctx, socketPath, true)
	if err != nil {
		return err
	}

	serverCtx, cancelServer := context.WithCancel(ctx)
	defer cancelServer()

	srv, err := buildServer(serverCtx, "unix", opts)
	if err != nil {
		return err
	}
	defer srv.tasks.CloseAndWait()

	lc := &net.ListenConfig{}
	ln, err := lc.Listen(serverCtx, "unix", resolvedSock)
	if err != nil {
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed listening on unix socket %q", resolvedSock)).Wrap(err)
	}
	if chmodErr := os.Chmod(resolvedSock, 0o600); chmodErr != nil {
		_ = ln.Close()
		_ = os.Remove(resolvedSock)
		return errcode.ErrInternal.WithMsg(fmt.Sprintf("failed setting 0600 permissions on unix socket %q", resolvedSock)).Wrap(chmodErr)
	}
	sockInfo, statErr := os.Lstat(resolvedSock)
	if statErr != nil || sockInfo.Mode()&os.ModeSocket == 0 || sockInfo.Mode().Perm() != 0o600 {
		_ = ln.Close()
		_ = os.Remove(resolvedSock)
		return errcode.ErrSecurityHighRisk.WithMsg(fmt.Sprintf("unix socket %q failed post-bind mode/permission verification", resolvedSock)).Wrap(errcode.ErrEffectRejected)
	}
	defer func() {
		_ = ln.Close()
		if curInfo, err := os.Lstat(resolvedSock); err == nil && os.SameFile(sockInfo, curInfo) {
			_ = os.Remove(resolvedSock)
		}
	}()

	expectedUID := uint32(os.Geteuid())
	var connWG sync.WaitGroup

	go func() {
		<-serverCtx.Done()
		_ = ln.Close()
	}()

	for {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			if serverCtx.Err() != nil || errors.Is(acceptErr, net.ErrClosed) {
				break
			}
			logger.Warn(serverCtx, "unix socket accept error", zap.String("error", logger.RedactSecrets(acceptErr.Error())))
			continue
		}
		uc, ok := conn.(*net.UnixConn)
		if !ok {
			_ = conn.Close()
			continue
		}
		if peerErr := verifyUnixConnPeerUID(uc, expectedUID); peerErr != nil {
			logger.Warn(serverCtx, "rejected unauthorized unix socket peer",
				zap.String("socket", resolvedSock),
				zap.String("error", logger.RedactSecrets(peerErr.Error())),
			)
			_ = conn.Close()
			continue
		}
		connWG.Add(1)
		go func(c net.Conn) {
			defer connWG.Done()
			srv.serveConn(serverCtx, c)
		}(uc)
	}

	connWG.Wait()
	return nil
}

func (s *stdioServer) serveConn(serverCtx context.Context, conn net.Conn) {
	defer func() { _ = conn.Close() }()

	connCtx, cancelConn := context.WithCancel(serverCtx)
	defer cancelConn()

	lineCh := make(chan string, 16)
	go func() {
		defer close(lineCh)
		defer cancelConn()
		scanner := bufio.NewScanner(conn)
		scanner.Buffer(make([]byte, 0, 64*1024), maxRPCLineBytes)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			select {
			case lineCh <- line:
			case <-serverCtx.Done():
				return
			}
		}
	}()

	enc := json.NewEncoder(conn)
	enc.SetEscapeHTML(false)

	for {
		select {
		case <-serverCtx.Done():
			return
		case line, ok := <-lineCh:
			if !ok {
				return
			}
			var req rpcRequest
			if jErr := json.Unmarshal([]byte(line), &req); jErr != nil {
				if wErr := enc.Encode(rpcResponse{
					JSONRPC: "2.0",
					Error:   &rpcError{Code: rpcErrParse, Message: "parse error"},
				}); wErr != nil {
					return
				}
				continue
			}
			resp := s.dispatch(connCtx, req)
			if wErr := enc.Encode(resp); wErr != nil {
				return
			}
		}
	}
}

func dialVerifiedUnixSocket(ctx context.Context, rawPath string) (net.Conn, error) {
	if !unixPeerCredSupported {
		return nil, errcode.ErrConfigInvalid.WithMsg("unix domain socket client requires darwin or linux")
	}
	resolvedSock, err := resolveSafeSocketPath(ctx, rawPath, false)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: unixSocketDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", resolvedSock)
	if err != nil {
		return nil, err
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, errcode.ErrSecurityHighRisk.WithMsg("dialed connection is not a unix socket").Wrap(errcode.ErrEffectRejected)
	}
	if peerErr := verifyUnixConnPeerUID(uc, uint32(os.Geteuid())); peerErr != nil {
		_ = conn.Close()
		return nil, peerErr
	}
	return uc, nil
}

func validateSocketPathFormat(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("invalid unix socket path %q", raw))
	}
	if hasDotDotSegment(trimmed) {
		return "", errcode.ErrSecurityHighRisk.WithMsg("unix socket path traversal '..' is forbidden").Wrap(errcode.ErrEffectRejected)
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg("failed resolving unix socket path").Wrap(err)
	}
	cleanAbs := filepath.Clean(absPath)
	if isFilesystemRoot(cleanAbs) {
		return "", errcode.ErrParamInvalid.WithMsg("unix socket path '/' is forbidden")
	}
	return cleanAbs, nil
}

func validateSocketAncestors(cleanAbs string) error {
	if lfi, lErr := os.Lstat(cleanAbs); lErr == nil {
		if lfi.Mode()&os.ModeSymlink != 0 {
			return errcode.ErrSecurityHighRisk.WithMsg("unix socket path must not be a symlink").Wrap(errcode.ErrEffectRejected)
		}
	} else if !os.IsNotExist(lfiErrOrNil(lErr)) {
		return lErr
	}

	cur := filepath.Dir(cleanAbs)
	for !isFilesystemRoot(cur) {
		lfi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				parent := filepath.Dir(cur)
				if parent == cur {
					break
				}
				cur = parent
				continue
			}
			return err
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			if !isAllowedSystemSymlink(cur, lfi) {
				return errcode.ErrSecurityHighRisk.
					WithMsg(fmt.Sprintf("unix socket parent directory %q contains untrusted symlink", cur)).
					Wrap(errcode.ErrEffectRejected)
			}
		} else if !lfi.IsDir() {
			return errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unix socket ancestor %q is not a directory", cur))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return nil
}

func lfiErrOrNil(err error) error {
	return err
}

func isAllowedSystemSymlink(path string, fi os.FileInfo) bool {
	clean := filepath.Clean(path)
	if clean == "/tmp" || clean == "/var" || clean == "/var/run" {
		if uid, ok := fileOwnerUID(fi); ok && uid == 0 {
			return true
		}
	}
	return false
}

func resolveSafeSocketPath(ctx context.Context, raw string, forBind bool) (string, error) {
	cleanAbs, err := validateSocketPathFormat(raw)
	if err != nil {
		return "", err
	}
	if err := validateSocketAncestors(cleanAbs); err != nil {
		return "", err
	}

	parent := filepath.Dir(cleanAbs)
	if forBind {
		if mkErr := os.MkdirAll(parent, 0o700); mkErr != nil {
			return "", errcode.ErrInternal.WithMsg(fmt.Sprintf("failed creating unix socket directory %q", parent)).Wrap(mkErr)
		}
	}
	evalParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("failed resolving unix socket parent %q", parent)).Wrap(err)
	}
	parentInfo, err := os.Stat(evalParent)
	if err != nil || !parentInfo.IsDir() {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unix socket parent %q is not a directory", evalParent))
	}
	if perm := parentInfo.Mode().Perm(); perm&0o002 != 0 && parentInfo.Mode()&os.ModeSticky == 0 {
		return "", errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("unix socket parent directory %q is world-writable without sticky bit", evalParent)).
			Wrap(errcode.ErrEffectRejected)
	}

	resolved := filepath.Join(filepath.Clean(evalParent), filepath.Base(cleanAbs))
	if len(resolved) > maxUnixSocketPathLen {
		return "", errcode.ErrParamInvalid.WithMsg(fmt.Sprintf("unix socket path %q exceeds %d-byte limit", resolved, maxUnixSocketPathLen))
	}

	lfi, lErr := os.Lstat(resolved)
	if forBind {
		if lErr == nil {
			if lfi.Mode()&os.ModeSymlink != 0 {
				return "", errcode.ErrSecurityHighRisk.WithMsg("unix socket path must not be a symlink").Wrap(errcode.ErrEffectRejected)
			}
			if lfi.Mode()&os.ModeSocket == 0 {
				return "", errcode.ErrSecurityHighRisk.WithMsg("existing unix socket path is not a socket").Wrap(errcode.ErrEffectRejected)
			}
			if probeConn, pErr := (&net.Dialer{Timeout: unixSocketProbeTimeout}).DialContext(ctx, "unix", resolved); pErr == nil {
				_ = probeConn.Close()
				return "", errcode.ErrSlotLocked.WithMsg(fmt.Sprintf("unix socket %q is already in use", resolved))
			}
			if rmErr := os.Remove(resolved); rmErr != nil {
				return "", errcode.ErrInternal.WithMsg(fmt.Sprintf("failed removing stale unix socket %q", resolved)).Wrap(rmErr)
			}
		} else if !os.IsNotExist(lErr) {
			return "", lErr
		}
		return resolved, nil
	}

	if lErr != nil {
		return "", lErr
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return "", errcode.ErrSecurityHighRisk.WithMsg("unix socket path must not be a symlink").Wrap(errcode.ErrEffectRejected)
	}
	if lfi.Mode()&os.ModeSocket == 0 {
		return "", errcode.ErrSecurityHighRisk.WithMsg("target path is not a unix socket").Wrap(errcode.ErrEffectRejected)
	}
	if lfi.Mode().Perm()&0o077 != 0 {
		return "", errcode.ErrSecurityHighRisk.
			WithMsg(fmt.Sprintf("unix socket %q permissions %#o allow group/other access (require 0600)", resolved, lfi.Mode().Perm())).
			Wrap(errcode.ErrEffectRejected)
	}
	if ownerUID, ok := fileOwnerUID(lfi); ok && ownerUID != uint32(os.Geteuid()) {
		return "", errcode.ErrUnauthorized.
			WithMsg(fmt.Sprintf("unix socket %q owner uid %d does not match current uid %d", resolved, ownerUID, os.Geteuid()))
	}
	return resolved, nil
}
