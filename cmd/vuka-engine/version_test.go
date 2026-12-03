package main

import (
	"runtime/debug"
	"strings"
	"testing"
)

// --version prints the engine's name and version and exits 0, needing no
// host socket.
func TestVersionFlag(t *testing.T) {
	for _, flag := range []string{"--version", "-version"} {
		out, err := engineCmd(t, flag).Output()
		if err != nil {
			t.Fatalf("%s: %v", flag, err)
		}
		if f := strings.Fields(string(out)); len(f) != 2 || f[0] != "vuka-engine" {
			t.Errorf("%s printed %q", flag, out)
		}
	}
}

func TestEngineVersion(t *testing.T) {
	for _, c := range []struct {
		bi   *debug.BuildInfo
		want string
	}{
		{nil, "(devel)"},
		{&debug.BuildInfo{Main: debug.Module{Path: webModule, Version: "v2.26.0"}}, "v2.26.0"},
		{&debug.BuildInfo{Main: debug.Module{Path: webModule, Version: "(devel)"}}, "(devel)"},
		{&debug.BuildInfo{Main: debug.Module{Path: "vuka-main", Version: "(devel)"}, Deps: []*debug.Module{{Path: webModule, Version: "v2.26.1-0.20261203000000-0123456789ab"}}}, "v2.26.1-0.20261203000000-0123456789ab"},
		{&debug.BuildInfo{Main: debug.Module{Path: "example.com/sdk"}, Deps: []*debug.Module{{Path: webModule, Version: "v2.25.0", Replace: &debug.Module{Version: "v2.26.0"}}}}, "v2.26.0"},
	} {
		if got := engineVersion(c.bi); got != c.want {
			t.Errorf("engineVersion(%+v) = %q, want %q", c.bi, got, c.want)
		}
	}
}
