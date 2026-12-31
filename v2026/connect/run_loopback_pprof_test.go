package connect

// connect's start serves the loopback pprof listener (internal/loopbackpprof)
// as run.go wires it.

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof"
	"github.com/urnetwork/server/v2026/internal/loopbackpprof/loopbackpproftest"
	"github.com/urnetwork/server/v2026/router"
)

// connect's start serves the listener from before readiness to after its
// last listener returns, publishing its port in the default registry the
// stats push gathers. A start that is not ready runs without a database.
func TestRunServesLoopbackPprofUntilItReturns(t *testing.T) {
	setTestFrontRunEnv(t)
	t.Setenv(loopbackpprof.Connect.EnvName(), "")
	port := 0
	err := runWithDependencies(
		t.Context(),
		RunOptions{Port: 8081, WarpStatus: &router.WarpStatusState{}, PrivateHeapProfileTarget: "disabled", LoopbackPprof: true},
		func(context.Context) error {
			port = loopbackpproftest.Port(t, loopbackpprof.Connect, prometheus.DefaultGatherer)
			return fmt.Errorf("the test's readiness failure")
		},
		func(context.Context) func() {
			t.Error("a start that is not ready published a metrics cohort")
			return func() {}
		},
		func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
			if published := loopbackpproftest.Port(t, loopbackpprof.Connect, prometheus.DefaultGatherer); published == 0 || published != port {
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
	if published := loopbackpproftest.Port(t, loopbackpprof.Connect, prometheus.DefaultGatherer); published != 0 {
		t.Fatalf("the pprof port %d is still published after the start returned", published)
	}
	if loopbackpproftest.Accepts(port) {
		t.Fatal("the pprof port accepts after the start returned")
	}
}

// Without RunOptions.LoopbackPprof, or with the kill switch, connect's start
// binds no pprof listener and still serves.
func TestRunWithoutLoopbackPprofServesNone(t *testing.T) {
	setTestFrontRunEnv(t)
	for _, c := range []struct {
		loopbackPprof bool
		killSwitch    string
	}{
		{loopbackPprof: false, killSwitch: ""},
		{loopbackPprof: true, killSwitch: "0"},
	} {
		t.Setenv(loopbackpprof.Connect.EnvName(), c.killSwitch)
		served := false
		err := runWithDependencies(
			t.Context(),
			RunOptions{Port: 8081, WarpStatus: &router.WarpStatusState{}, PrivateHeapProfileTarget: "disabled", LoopbackPprof: c.loopbackPprof},
			func(context.Context) error {
				return fmt.Errorf("the test's readiness failure")
			},
			func(context.Context) func() {
				return func() {}
			},
			func(context.Context, string, http.Handler, bool, server.HttpServerOptions) error {
				served = true
				if published := loopbackpproftest.Port(t, loopbackpprof.Connect, prometheus.DefaultGatherer); published != 0 {
					t.Errorf("LoopbackPprof %t with CONNECT_PPROF=%q published port %d", c.loopbackPprof, c.killSwitch, published)
				}
				return nil
			},
		)
		if err != nil || !served {
			t.Fatalf("LoopbackPprof %t with CONNECT_PPROF=%q: served %t, %v", c.loopbackPprof, c.killSwitch, served, err)
		}
	}
}
