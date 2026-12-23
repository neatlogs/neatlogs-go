package neatlogs

import (
	"runtime/debug"
	"strings"
)

// Version is the SDK version, reported as `neatlogs.sdk.version` on every span.
// It is the version of this module that the program was built with, as Go
// records it from the release tag. A build that replaces the module with a
// local directory has no version and reports "devel".
var Version = moduleVersion(debug.ReadBuildInfo)

func moduleVersion(read func() (*debug.BuildInfo, bool)) string {
	info, ok := read()
	if !ok || info == nil {
		return "devel"
	}
	var module *debug.Module
	if info.Main.Path == sdkModulePath {
		module = &info.Main
	}
	for _, dep := range info.Deps {
		if module == nil && dep != nil && dep.Path == sdkModulePath {
			module = dep
		}
	}
	if module != nil && module.Replace != nil {
		module = module.Replace
	}
	if module == nil || module.Version == "" || module.Version == "(devel)" {
		return "devel"
	}
	return strings.TrimPrefix(module.Version, "v")
}
