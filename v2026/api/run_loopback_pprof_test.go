package api

// The api's start serves the loopback pprof listener (internal/loopbackpprof)
// as run.go wires it: from before readiness to after the drain, only when
// RunOptions.LoopbackPprof asks and API_PPROF does not turn it off. A start
// that is not ready runs without a database.

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof/loopbackpproftest"
	"github.com/urnetwork/server/v2026/router"
)

func setApiLoopbackPprofTestEnv(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"WARP_ENV": "test", "WARP_VERSION": "2026.9.4+1037600680",
		"WARP_HOST": "synthetic-host", "WARP_SERVICE": "api", "WARP_BLOCK": "g1",
		"WARP_HOST_IPV4": "127.0.0.1", "WARP_HOST_IPV6": "", "WARP_PORTS": "8080:8080",
	} {
		t.Setenv(key, value)
	}
	t.Cleanup(router.SetWarpStatusReady)
}

// The listener serves from before readiness to after the HTTP drain,
// publishing its port in the default registry the stats push gathers, and
// is closed when the start returns.
func TestRunServesLoopbackPprofUntilItReturns(t *testing.T) {
	setApiLoopbackPprofTestEnv(t)
	t.Setenv(loopbackpprof.Api.EnvName(), "")
	port := 0
	err := runWithDependencies(context.Background(), RunOptions{Port: 8080, LoopbackPprof: true},
		func(context.Context) error {
			port = loopbackpproftest.Port(t, loopbackpprof.Api, prometheus.DefaultGatherer)
			return errors.New("the test's readiness failure")
		},
		func(context.Context) func() {
			t.Error("a start that is not ready published a metrics cohort")
			return func() {}
		},
		func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
			if published := loopbackpproftest.Port(t, loopbackpprof.Api, prometheus.DefaultGatherer); published == 0 || published != port {
				t.Errorf("the listener's port %d while serving, %d at readiness", published, port)
			}
			if !loopbackpproftest.ServesHeapProfile(port) {
				t.Error("no heap profile was served while serving")
			}
			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if port == 0 {
		t.Fatal("no pprof port was published before readiness")
	}
	if published := loopbackpproftest.Port(t, loopbackpprof.Api, prometheus.DefaultGatherer); published != 0 {
		t.Fatalf("the pprof port %d is still published after the start returned", published)
	}
	if loopbackpproftest.Accepts(port) {
		t.Fatal("the pprof port accepts after the start returned")
	}
}

// Without RunOptions.LoopbackPprof, as a process composing several services
// runs the api, or with the kill switch, the start binds no listener and
// still serves.
func TestRunWithoutLoopbackPprofServesNone(t *testing.T) {
	setApiLoopbackPprofTestEnv(t)
	for _, c := range []struct {
		loopbackPprof bool
		killSwitch    string
	}{
		{loopbackPprof: false, killSwitch: ""},
		{loopbackPprof: true, killSwitch: "0"},
	} {
		t.Setenv(loopbackpprof.Api.EnvName(), c.killSwitch)
		served := false
		err := runWithDependencies(context.Background(), RunOptions{Port: 8080, LoopbackPprof: c.loopbackPprof},
			func(context.Context) error {
				return errors.New("the test's readiness failure")
			},
			func(context.Context) func() {
				return func() {}
			},
			func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
				served = true
				if published := loopbackpproftest.Port(t, loopbackpprof.Api, prometheus.DefaultGatherer); published != 0 {
					t.Errorf("LoopbackPprof %t with API_PPROF=%q published port %d", c.loopbackPprof, c.killSwitch, published)
				}
				return nil
			},
		)
		if err != nil || !served {
			t.Fatalf("LoopbackPprof %t with API_PPROF=%q: served %t, %v", c.loopbackPprof, c.killSwitch, served, err)
		}
	}
}
