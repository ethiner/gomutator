package main

import "runtime/debug"

// devVersion is the version of a build that has neither -ldflags nor a module version.
const devVersion = "0.0.0-dev"

// version may be overridden with -ldflags "-X main.version=..." at release time. Otherwise main
// replaces it with the module version recorded in the binary (resolveVersion).
var version = devVersion

// resolveVersion returns the version to report. set is the value of version after linking, and
// read is debug.ReadBuildInfo. A value set with -ldflags wins. Otherwise the module version is used,
// which go install path@version records (go build in a Git checkout records one derived from the
// commit). Without either, it is devVersion.
func resolveVersion(set string, read func() (*debug.BuildInfo, bool)) string {
	if set != "" && set != devVersion {
		return set
	}
	if bi, ok := read(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return devVersion
}
