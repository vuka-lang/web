package web

import (
	"strings"
	"testing"

	"github.com/vuka-lang/web/v2/config"
)

type shopSettings struct {
	Name  string
	Limit int
}

var shopConfig = config.Section("shopcfg", shopSettings{Limit: 5})

// Build reports a config problem with the rest, and an env file web reads
// at start is the env-file layer.
func TestBuildBootsConfig(t *testing.T) {
	envSandbox(t, map[string]string{".env": "SHOPCFG_NAME=from-file\n"})
	bootEnv(t)
	t.Cleanup(func() { config.Embed(nil) })
	config.Embed([]byte("[shopcfg]\nname = \"embedded\"\nlimit = 9\n"))
	if err := New(Only("none")).Build(); err != nil {
		t.Fatal(err)
	}
	if got := shopConfig.Get(); got.Name != "from-file" || got.Limit != 9 {
		t.Errorf("shopcfg = %+v", got)
	}
	if v, _ := config.Lookup("shopcfg.name"); v.Layer != config.DotEnv {
		t.Errorf("shopcfg.name from %s", v.Layer)
	}
	config.Embed([]byte("[shopcfg]\nlimt = 9\n"))
	err := New(Only("none")).Build()
	if err == nil || !strings.Contains(err.Error(), "vuka.toml (embedded):2: unknown key limt in [shopcfg]: did you mean limit?") {
		t.Errorf("Build: %v", err)
	}
}
