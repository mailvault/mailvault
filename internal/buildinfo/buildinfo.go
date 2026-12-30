// Package buildinfo says which build a binary is.
//
// A release stamps the version, commit and date into the binary with linker
// flags. A build nobody stamped, `go build` in a checkout or `go install` of
// a module version, still knows some of it: the Go toolchain embeds the
// module version and the commit it was built from. Resolve puts the two
// together, so both binaries answer the same way however they were built.
package buildinfo

import (
	"fmt"
	"runtime/debug"

	"github.com/guilhermebr/gox/pkg/buildinfo"
)

// Dev is the version of a build no release stamped.
const Dev = "dev"

// Info identifies a build. Commit and Date are empty when not known.
type Info struct {
	Version string
	Commit  string
	Date    string
}

// Resolve returns stamped with whatever it leaves unset filled in from the
// information the toolchain embedded in this binary.
func Resolve(stamped Info) Info {
	bi, _ := debug.ReadBuildInfo()
	return fill(stamped, bi)
}

// String is the build on one line, with "-" for what is not known.
func (i Info) String() string {
	return fmt.Sprintf("%s (commit %s, built %s)", i.Version, orDash(i.Commit), orDash(i.Date))
}

func fill(stamped Info, bi *debug.BuildInfo) Info {
	if stamped.Version == "" {
		stamped.Version = Dev
	}
	if placeholder(stamped.Commit) {
		stamped.Commit = ""
	}
	if placeholder(stamped.Date) {
		stamped.Date = ""
	}
	resolved := buildinfo.From(bi, buildinfo.Info{
		Version: stamped.Version, Commit: stamped.Commit, Date: stamped.Date,
	})
	return Info{Version: resolved.Version, Commit: resolved.Commit, Date: resolved.Date}
}

// placeholder reports whether v is one of the values a build variable holds
// when nothing set it: its declared default, or the default of the image's
// build argument.
func placeholder(v string) bool {
	return v == "" || v == "undefined" || v == "unknown"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
