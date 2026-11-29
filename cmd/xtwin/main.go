// Command xtwin is the unified pure-Go CLI for XTwin — a lightweight, pluggable AI Twin & Digital Workforce Hub.
package main

import (
	"os"

	"github.com/double12gzh/xtwin/internal/cli"
)

func main() {
	os.Exit(cli.Run())
}
