package version

import "fmt"

// Version and Commit are injected at build time via -ldflags.
var (
	Version = "dev"
	Commit  = ""
)

// DefaultRepo is the default GitHub repository used by `dflink update`.
const DefaultRepo = "mmmmmcree/dflink"

// String formats the version string for display.
func String() string {
	v := Version
	if v == "" {
		v = "dev"
	}
	if Commit != "" {
		return fmt.Sprintf("%s (commit %s)", v, Commit)
	}
	return v
}
