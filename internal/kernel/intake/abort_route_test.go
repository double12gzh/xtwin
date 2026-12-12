package intake

import (
	"testing"

	"github.com/double12gzh/xtwin/internal/config"
)

func TestRouterParsesAbortControlCommand(t *testing.T) {
	r := NewRouter(&config.Config{
		Roles:  config.RolesConfig{Default: "dev"},
		Agents: map[string]config.AgentConfig{"dev": {RoutePrefix: "/dev"}},
	})

	cases := []struct {
		text    string
		wantArg string
	}{
		{"/abort", ""},
		{"/abort dev", "dev"},
		{"  /ABORT   backend-dev  ", "backend-dev"},
	}
	for _, tc := range cases {
		res := r.Parse(tc.text)
		if res.Mode != RouteModeControl || res.Action != ActionAbort || res.Arg != tc.wantArg {
			t.Fatalf("Parse(%q) = %+v, want control action=%s arg=%q", tc.text, res, ActionAbort, tc.wantArg)
		}
	}
}
