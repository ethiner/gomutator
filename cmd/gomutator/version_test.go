package main

import (
	"runtime/debug"
	"testing"
)

func TestResolveVersion(t *testing.T) {
	module := func(v string) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{Main: debug.Module{Version: v}}, true
		}
	}
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	for _, tt := range []struct {
		name string
		set  string
		read func() (*debug.BuildInfo, bool)
		want string
	}{
		{"-ldflags wins over the module version", "v9.9.9", module("v0.1.1"), "v9.9.9"},
		{"-ldflags without build info", "v9.9.9", none, "v9.9.9"},
		{"module version", devVersion, module("v0.1.1"), "v0.1.1"},
		{"empty -ldflags value", "", module("v0.1.1"), "v0.1.1"},
		{"(devel)", devVersion, module("(devel)"), devVersion},
		{"no module version", devVersion, module(""), devVersion},
		{"no build info", devVersion, none, devVersion},
	} {
		if got := resolveVersion(tt.set, tt.read); got != tt.want {
			t.Errorf("%s: resolveVersion(%q) = %q, want %q", tt.name, tt.set, got, tt.want)
		}
	}
}
