//go:build darwin || linux || freebsd || openbsd || netbsd

package node

import (
	"os/exec"
	"syscall"
)

func configureDetachedTaskCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func taskProcessGroupID(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	return cmd.Process.Pid
}

func signalTaskProcessGroup(pgid int, sig syscall.Signal) {
	if pgid <= 0 {
		return
	}
	_ = syscall.Kill(-pgid, sig)
}

func terminateTaskProcessGroup(pgid int) {
	signalTaskProcessGroup(pgid, syscall.SIGTERM)
}

func forceKillTaskProcessGroup(pgid int) {
	signalTaskProcessGroup(pgid, syscall.SIGKILL)
}
