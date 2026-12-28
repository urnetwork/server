//go:build sidecar_e2e && sidecar_localstack && sidecar_pending

package sidecart3

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The test's program plays the person of a device it holds, so the device takes a call of the test's own for theirs, and a
// program that the test starts for an agent stays the agent's.
func TestT3DeviceTellsTheTestsPersonFromAnAgentsProgram(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: true}).Run(t, func(tb testing.TB) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		world, err := NewT3World(tb, nil)
		if err != nil {
			tb.Fatal(err)
		}
		defer world.Close()
		network, err := world.AddNetwork(ctx, "a")
		if err != nil {
			tb.Fatal(err)
		}
		devices, err := network.AddSidecars(ctx, 1, nil)
		if err != nil {
			tb.Fatal(err)
		}
		core := devices[0].Sidecar()
		if under, err := core.HarnessAncestorKnown(ctx, os.Getpid()); err != nil || under {
			tb.Fatalf("the device takes the test's own call for an agent's: %t, %v", under, err)
		}

		agent := exec.CommandContext(ctx, "sleep", "600")
		agent.Env = append(os.Environ(), sidecar.AgentMarkEnvironment)
		if err := agent.Start(); err != nil {
			tb.Fatal(err)
		}
		defer func() {
			agent.Process.Kill()
			agent.Wait()
		}()
		if under, err := core.HarnessAncestorKnown(ctx, agent.Process.Pid); err != nil || !under {
			tb.Fatalf("the device takes an agent's program that the test started for the person's: %t, %v", under, err)
		}
	})
}
