//go:build darwin || linux || freebsd || openbsd || netbsd

package cli

import (
	"os"
	"os/signal"
	"syscall"
)

func notifyMaintenanceSignal(ch chan<- os.Signal) {
	if ch == nil {
		return
	}
	signal.Notify(ch, syscall.SIGUSR1)
}

func stopMaintenanceSignal(ch chan<- os.Signal) {
	if ch == nil {
		return
	}
	signal.Stop(ch)
}

func notifyReloadSignal(ch chan<- os.Signal) {
	if ch == nil {
		return
	}
	signal.Notify(ch, syscall.SIGHUP)
}

func stopReloadSignal(ch chan<- os.Signal) {
	if ch == nil {
		return
	}
	signal.Stop(ch)
}
