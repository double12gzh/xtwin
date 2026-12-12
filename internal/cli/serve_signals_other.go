//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd

package cli

import "os"

func notifyMaintenanceSignal(_ chan<- os.Signal) {}

func stopMaintenanceSignal(_ chan<- os.Signal) {}

func notifyReloadSignal(_ chan<- os.Signal) {}

func stopReloadSignal(_ chan<- os.Signal) {}
