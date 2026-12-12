//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd

package node

import "os/exec"

func configureDetachedTaskCmd(_ *exec.Cmd) {}

func taskProcessGroupID(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	return cmd.Process.Pid
}

func terminateTaskProcessGroup(_ int) {}

func forceKillTaskProcessGroup(_ int) {}
