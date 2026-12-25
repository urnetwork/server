//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The person's own machine in the CACHE cases: her Sidecar behind the daemon that `ur` and the desktop app both reach,
// and how she answers an agent's question there.

package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Dana's own machine: her enrolled Sidecar behind the daemon that `ur` and the desktop app both reach.
type cacheDesk struct {
	cli *userGatewayCli
	app *sdk.Sidecar
}

// Starts the daemon with its Harness's methods and methods, and opens the app on its socket. The daemon's own networks
// are what tell the app, Dana's, from a program an agent started.
func newCacheDesk(t testing.TB, ctx context.Context, executable string, running *sidecar.Sidecar, methods ...*sidecar.DaemonMethod) *cacheDesk {
	t.Helper()
	directory, err := os.MkdirTemp("", "ur-cache-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	const instance = "cache"
	home, stateRoot := filepath.Join(directory, "home"), filepath.Join(directory, "state")
	state := filepath.Join(stateRoot, "ur", instance)
	for _, path := range []string{home, state} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, Home: home, StateDirectory: state, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, "ur", instance+".sock"), Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close Dana's daemon: %v", err)
		}
	})
	identity := running.Identity()
	if err := daemon.AddSidecar(identity.NetworkId, running); err != nil {
		t.Fatal(err)
	}
	methods = append(slices.Concat(daemon.HarnessMethods(), methods), sidecar.DaemonEventsMethod(daemon.Events()), &sidecar.DaemonMethod{
		Name: "status",
		Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			status := running.Status()
			return map[string]any{"networks": []map[string]any{{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
			}}}, nil
		},
	})
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_RUNTIME_DIR", directory)
	appSettings := sdk.DefaultSidecarSettings()
	appSettings.Instance = instance
	app, err := sdk.NewSidecarRemote(nil, appSettings)
	if err != nil {
		t.Fatalf("open the desktop app on Dana's daemon: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := app.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close the desktop app: %v", err)
		}
	})
	userRecoveryWait(ctx, t, "the desktop app's network", func() (bool, error) {
		id := app.GetSidecarId()
		return id != nil && id.String() == identity.SidecarId.String(), nil
	})
	return &cacheDesk{app: app, cli: &userGatewayCli{executable: executable, home: home, instance: instance, env: []string{
		"HOME=" + home, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + stateRoot, "XDG_CONFIG_HOME=" + filepath.Join(directory, "config"),
		"UR_INSTANCE=" + instance, "PATH=" + filepath.Dir(executable), "TERM=dumb",
	}}}
}

// The arguments of an agent's one question to Dana, with two answers to choose from.
func cacheQuestionArguments(question string) string {
	arguments, _ := json.Marshal(map[string]any{"questions": []map[string]any{{
		"question": question, "header": "Arrangement", "options": []map[string]string{
			{"label": "First", "description": "The arrangement of the first rehearsal."},
			{"label": "Second", "description": "The arrangement of the second rehearsal."},
		},
	}}})
	return string(arguments)
}

// Dana answers the card her app shows for agent with its second choice.
func answerCacheQuestion(t testing.TB, view *sdk.SidecarHarness, agent sidecar.HarnessAgent, card *sidecar.HarnessQuestionRequest) {
	t.Helper()
	answer, err := json.Marshal(&sidecar.HarnessQuestionResponse{Id: card.Id, Answers: []sidecar.HarnessQuestionAnswer{{Question: 0, Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := view.RespondQuestion(agent.Id().String(), agent.Run().Id().String(), string(answer)); err != nil {
		t.Fatalf("answer in the app: %v", err)
	}
}
