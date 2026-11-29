// Package version exposes compile-time build metadata injected via -ldflags.
package version

import (
	"fmt"
	"runtime"
)

// Variables injected at compile time via -ldflags.
var (
	Version   = "v0.1.0-dev"
	GitTag    = "none"
	GitCommit = "unknown"
	BuildTime = "unknown"
	BuildUser = "unknown"
)

// Info holds structured compilation and runtime metadata.
type Info struct {
	Version   string `json:"version"`
	GitTag    string `json:"git_tag"`
	GitCommit string `json:"git_commit"`
	BuildTime string `json:"build_time"`
	BuildUser string `json:"build_user"`
	GoVersion string `json:"go_version"`
	Platform  string `json:"platform"`
}

// Get returns the current binary's structured version information.
func Get() Info {
	tag := GitTag
	if tag == "" || tag == "none" {
		tag = "-"
	}
	return Info{
		Version:   Version,
		GitTag:    tag,
		GitCommit: GitCommit,
		BuildTime: BuildTime,
		BuildUser: BuildUser,
		GoVersion: runtime.Version(),
		Platform:  fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
	}
}
