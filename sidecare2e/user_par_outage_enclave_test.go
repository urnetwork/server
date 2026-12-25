//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-15's ssh_exec: a laptop that holds no ssh runs a command in its enclave.

package sidecare2e

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's enclave, and the notice of its provider that she reads before her agent uses it.
const (
	par15RoomName       = "build1"
	par15RoomDisclosure = "enclave:" + string(computeservice.ComputeProviderIdReference)
)

// The routes and the packet filter of an enclave's machine, which keep what its daemon's own plan sets.
type par15RoomEdge struct {
	stateLock sync.Mutex
	listing   string
	routed    bool
}

// See sidecar.EnclaveEgressTun.
func (self *par15RoomEdge) SetDefaultEgress(_ context.Context, on bool) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.routed = on
	return nil
}

// See sidecar.EnclaveFirewallSystem: the script's table, past its create and delete lines.
func (self *par15RoomEdge) Apply(_ context.Context, script string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listing = strings.SplitN(script, "\n", 3)[2]
	return nil
}

// See sidecar.EnclaveFirewallSystem.
func (self *par15RoomEdge) List(context.Context, string, string) (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.listing == "" {
		return "", sidecar.ErrEnclaveFirewallAbsent
	}
	return self.listing, nil
}

// Applies the network settings Dana launched the room with, as its daemon does before it serves: the room takes no
// command while it can't say what a command could reach.
func (self *par15RoomEdge) install(ctx context.Context, t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	self.installMode(ctx, t, core, sidecar.EnclaveEgressAuto)
}

// Applies one egress mode by the daemon's own plan.
func (self *par15RoomEdge) installMode(ctx context.Context, t testing.TB, core *sidecar.Sidecar, mode sidecar.EnclaveEgressMode) {
	t.Helper()
	firewall := sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: self})
	if err := firewall.Install(ctx, &sidecar.EnclaveFirewallPlan{TunInterface: "ur-ur", Mode: sidecar.EnclaveEgressNone}); err != nil {
		t.Fatal(err)
	}
	plan, err := sidecar.NewEnclaveEgressPlan(&sidecar.EnclaveEgressPlanArgs{Tun: self, Firewall: firewall})
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Apply(ctx, &sidecar.EnclaveEgressState{Mode: mode}); err != nil {
		t.Fatal(err)
	}
	remove, err := core.InstallWebFetchEnclaveEgress(plan)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
}

// Has the daemon of the one room launched from here on follow its sponsor's egress, as ur's own does, and answers it
// once the room's daemon starts.
func par15FollowEgress(t testing.TB, world *userImportRoomWorld) <-chan *enclaveRoomEgress {
	started := make(chan *enclaveRoomEgress, 1)
	world.enclaves.extension.daemon = func(ctx context.Context, room *enclaveRoom, enclaveId sidecar.Id, args *sidecar.EnclaveDaemonArgs) error {
		egress, err := newEnclaveRoomEgress(ctx, room, enclaveId, args)
		if err != nil {
			return err
		}
		remove, err := room.guest.Sidecar().InstallWebFetchEnclaveEgress(egress.edge.plan)
		if err != nil {
			return err
		}
		t.Cleanup(remove)
		started <- egress
		return nil
	}
	return started
}

// What each of the two logged of the sessions between them, which no run prints.
func par15SshLogs(world *userImportRoomWorld, ends ...*sidecart3.T3Sidecar) string {
	lines := []string{}
	for _, end := range ends {
		for _, body := range world.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+end.Name) {
			if line := strings.TrimSpace(string(body)); strings.Contains(line, "[ssh]") {
				lines = append(lines, end.Name+" "+line)
			}
		}
	}
	return strings.Join(lines, "\n")
}

// PAR-15 step 4's ssh_exec. Dana's laptop holds no ssh, and its agent runs a command in her enclave all the same: the
// Harness's own client reaches it, checks its evidence and its registered key, and brings the command's output back.
func TestE2eUserPar15Enclave(t *testing.T) {
	qualification := readUserToolQualification(t, "PAR-15")
	closing := newCaseClose(t, "PAR-15", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.ConfigureWorld = closing.join
	settings.Name, settings.Commands, settings.Measured = "dana-par15", true, newUserTeeEnclaves(t)
	settings.Disclosures = []*sidecar.ComputePolicyDisclosure{{Id: par15RoomDisclosure, Version: 1, GraceDays: 14, SinceMs: time.Now().Add(-time.Hour).UnixMilli(),
		Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en", Summary: "Synthetic text of the enclave's provider.",
			Exposed: []string{"What the enclave's provider could see."}, Private: []string{"What the enclave's provider can't see."}}}}}
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const note, prompt, answer = "Fennel canary", "Rosemary canary: check the parser on build1.", "The parser holds on build1."
		world.public.expectImportWindows(closing)
		world.readsNotice(t, userImportRoomProviderText)
		egress := par15FollowEgress(t, world)
		room := world.launchAgents(ctx, t, par15RoomName)
		settings.Measured.measure(ctx, t, world, room)
		world.readsNotice(t, par15RoomDisclosure)
		guest, desk := room.room.guest.Sidecar(), world.desk.core
		// she launched the room without naming its egress, and its daemon applies the default, URnetwork's own
		applied := <-egress
		awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the room to apply its egress", func(step context.Context) (bool, error) {
			mode, err := applied.mode()
			return err == nil && mode == sidecar.EnclaveEgressAuto, step.Err()
		})
		// the check Dana's image has and her laptop doesn't
		if err := os.WriteFile(room.path("bin/parsecheck"), []byte("#!/bin/sh\nread line\necho \"checked $line\"\necho \"one case skipped\" >&2\nexit 3\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		par15RegisterSsh(t, ctx, desk)
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: desk.Identity().SidecarId, enclave: guest.Identity().SidecarId}
		desk.UseEnclaveSshDialForTest(t, relay.dial)
		// no ssh, and nothing else, is installed on her laptop
		t.Setenv("PATH", t.TempDir())

		agent := world.desk.newAgent(ctx, "checker", sidecar.AgentToolWorkPlan, "ssh_exec")
		world.desk.script(userToolPlanned(t,
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{UserText: prompt}, ToolCalls: []*computetest.ScriptedToolCall{
				parDeskCall(t, "remote", "ssh_exec", map[string]any{"host": par15RoomName, "command": "parsecheck", "stdin": note + "\n", "cwd": "/work", "timeout": 60}),
			}},
			&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{ToolCallId: "remote"}, Text: []string{answer}},
		)...)
		turn := world.desk.prompt(ctx, agent, prompt)
		remote, result := turn.call(t, "remote"), &sidecar.SshExecResult{}
		if remote.failed {
			t.Fatalf("ssh_exec in %s answered %q, the relay carried %s\n%s", par15RoomName, remote.text, relay.told(),
				par15SshLogs(world, world.desk.device.T3Sidecar, room.room.guest))
		}
		want := sidecar.SshExecResult{Stdout: "checked " + note + "\n", Stderr: "one case skipped\n", ExitCode: 3}
		if err := json.Unmarshal(remote.details, result); err != nil || *result != want {
			t.Errorf("ssh_exec in %s answered %q (%v), wanted %+v; the relay carried %s", par15RoomName, remote.text, err, want, relay.told())
		}
		if turn.answer != answer || len(turn.parked) != 0 {
			t.Errorf("the run ended with %q and %d parked calls", turn.answer, len(turn.parked))
		}
		ran := 0
		for _, run := range room.system.started() {
			if strings.Contains(run.command, "parsecheck") {
				ran += 1
			}
		}
		if ran != 1 {
			t.Errorf("the enclave ran the command %d times", ran)
		}
		relay.stateLock.Lock()
		for _, flow := range relay.flows {
			flow.stateLock.Lock()
			if strings.Contains(flow.raw.String(), note) {
				t.Error("the relay read the command's output")
			}
			flow.stateLock.Unlock()
		}
		relay.stateLock.Unlock()

		runId := agent.Run().Id()
		if !agent.Run().Tainted() {
			t.Error("the enclave's output did not taint the run")
		}
		// her laptop sends a short run's record within DepositInterval, 5 min; it sends it now
		userBot4Flush(ctx, t, world.desk.record)
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		world.requireHistory(ctx, t, runId, note)

		// what she typed, what her agent sent the enclave and what it said are for her devices alone
		capture := closing.currentCapture()
		closing.Plant(capture, "a command's input", note)
		closing.Plant(capture, "a prompt", prompt)
		closing.Plant(capture, "an answer", answer)
		closing.Screens().Showed("laptop", "the agent's run", remote.text+"\n"+string(remote.details)+"\n"+turn.answer)
		closing.Screens().Says("laptop", "the agent's run", "checked "+note, "one case skipped", answer)
		closing.Screens().Showed("phone", "the run's history", world.historyText(ctx, t, runId))
		closing.Screens().Says("phone", "the run's history", prompt, note, answer)
		world.expectRoomEnds(closing, room)
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}
