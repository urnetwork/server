//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
)

// Exposes the normal CLI control methods on an isolated socket for an enrolled device.
func newUserPay2Cli(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar) *userGatewayCli {
	t.Helper()
	return newUserPay2CliOf(t, ctx, executable, running, nil)
}

// newUserPay2Cli over compute, which says whose terminal it is: a person's own is told of the storage reserve, which an
// agent's balance leaves out.
func newUserPay2CliOf(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar, compute *sidecar.DaemonComputeBackends) *userGatewayCli {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-pay2-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	const instance = "pay-terms"
	home, stateRoot := filepath.Join(dir, "home"), filepath.Join(dir, "state")
	state := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{home, state} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: state, Version: sidecar.Version,
		SocketPath: filepath.Join(dir, "ur", instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the payment daemon: %v", err)
		}
	})
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	// What the desktop sdk reads of the daemon it finds beside the terminal's compute verbs.
	identity := running.Identity()
	status := &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		status := running.Status()
		return map[string]any{"networks": []map[string]any{{
			"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
			"state": status.State, "reason": status.Reason, "generation": status.Generation,
		}}}, nil
	}}
	methods := slices.Concat(sidecar.DaemonComputeMethods(compute), sidecar.DaemonComputeTermsMethods(nil),
		[]*sidecar.DaemonMethod{sidecar.DaemonEventsMethod(daemon.Events()), status})
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	return &userGatewayCli{daemon: daemon, executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + dir, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + filepath.Join(dir, "config"),
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}
}
