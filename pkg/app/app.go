// Package app exposes XTwin's public CLI launcher so external L3 Go SDK distributions
// can register custom plugins via pkg/sdk and compile a custom single binary without forking XTwin.
package app

import "github.com/double12gzh/xtwin/internal/cli"

// Run executes the XTwin CLI with all built-in, discovered, and pkg/sdk-registered plugins.
func Run() int {
	return cli.Run()
}
