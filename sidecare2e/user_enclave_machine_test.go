//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// ENC-1: a private machine for a person's agents, from its create to its delete, over the world of
// user_enclave_world_test.go. The provider is Cathedral's stand-in, whose rooms prove no TEE report; the reference
// provider's machines stand in for what reads one.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userEncEgressCard = "egress_change"
	userEncDirectCard = "enclave_egress_direct"
	userEncPackage    = "parsecheck"
)

// The outside of an enclave's container: a package mirror, which the image's apt-get here installs from, and a git host
// with one repo.
type userEncOutside struct {
	mirror string
	repo   string
}

// Stands up the mirror and the git host, and gives the image a package manager that reads this mirror alone.
func newUserEncOutside(ctx context.Context, t testing.TB, room *userImportRoom) *userEncOutside {
	t.Helper()
	self := &userEncOutside{mirror: filepath.Join(t.TempDir(), "mirror"), repo: filepath.Join(t.TempDir(), "harbor.git")}
	files := map[string]string{
		filepath.Join(self.mirror, userEncPackage): "#!/bin/sh\ngrep -c case \"$1\"\n",
		// the image's own package manager, over this mirror alone
		room.path("bin/apt-get"): fmt.Sprintf("#!/bin/sh\nset -e\n[ \"$1\" = install ]\nfor name; do :; done\ncp %q/\"$name\" %q/\"$name\"\nchmod 755 %q/\"$name\"\necho \"Setting up $name\"\n",
			self.mirror, room.path("bin"), room.path("bin")),
	}
	if err := os.MkdirAll(self.mirror, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, text := range files {
		if err := os.WriteFile(file, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	seed := filepath.Join(t.TempDir(), "seed")
	self.git(ctx, t, "", "init", "--quiet", "--bare", "--initial-branch=main", self.repo)
	self.git(ctx, t, "", "init", "--quiet", "--initial-branch=main", seed)
	if err := os.WriteFile(filepath.Join(seed, "parser.txt"), []byte("case one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	self.git(ctx, t, seed, "add", "parser.txt")
	self.git(ctx, t, seed, "commit", "--quiet", "-m", "The parser")
	self.git(ctx, t, seed, "push", "--quiet", self.repo, "main")
	return self
}

// Runs git as Dana, outside of every enclave.
func (self *userEncOutside) git(ctx context.Context, t testing.TB, dir string, args ...string) string {
	t.Helper()
	command := exec.CommandContext(ctx, "git", append([]string{"-c", "user.name=Dana", "-c", "user.email=dana@mail.example"}, args...)...)
	command.Dir = dir
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

// Dana's machine for her agents: she creates it at her terminal and approves on her phone, works in it over SSH and
// through its agent, changes its internet three times, stops, starts and removes it, and her desk's agent asks for a
// second one and for its removal. She pays for each second either ran, once.
func TestE2eUserEnc1(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-1", "fake-provider")
	closing := newCaseClose(t, "ENC-1", nil)
	settings := newUserEncSettings("dana-enc1")
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Models, settings.Timeout = newUserTeeEnclaves(t), userEncWideModels(), 9*time.Minute
	settings.ChargeInterval, settings.ProviderHourNanoUsd = time.Second, 30_000_000_000
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, second, exit = "atlas-bench", "night-bench", "kitchen"
		world.public.expectImportWindows(closing)
		desk, rooms, meter := world.desk, world.enclaves.rooms, newUserImportMeter(t, world.userImportRoomWorld)
		// the bot tab's first run, which opens the repo her agents share: an enclave may not (DESIGN-COMPUTE §20.4)
		world.registerAgents(ctx, t)

		// 1. She sees what there is and what it costs. Not now on the provider's disclosure leaves nothing behind.
		if offers := desk.mustRun(ctx, "enclave", "create", "--machines"); !strings.Contains(offers, sidecar.EnclaveProviderCathedral+"  "+enclaveWorldShape) ||
			!strings.Contains(offers, "unattested") || !strings.Contains(offers, "$36.00 an hour") {
			t.Errorf("the machines on offer read\n%s", offers)
		}
		notNow := desk.cli.converse(ctx, []userFlAnswer{{question: "type ", until: "for Not now: ", reply: "later"}},
			"enclave", "create", name, "--shape="+enclaveWorldShape, "--provider="+sidecar.EnclaveProviderCathedral)
		if notNow.err == nil || len(rooms.all()) != 0 || len(userEncCards(t, desk.app)) != 0 {
			t.Fatalf("a create whose disclosure Dana left ended with %v and %d rooms\n%s", notNow.err, len(rooms.all()), notNow.output)
		}
		room, shown := world.create(ctx, t, name, false, "--egress=auto")
		target := room.at()
		world.expectRoomEnds(closing, room)
		for _, words := range []string{sidecar.EnclaveCathedralBadge, "$36.00 an hour", "No month reserved.", "incarnation 1 started"} {
			if !strings.Contains(shown, words) {
				t.Errorf("the create does not say %q:\n%s", words, shown)
			}
		}
		card := world.takeCards(t, userImportCreateCard)[0]
		for _, words := range []string{name, sidecar.EnclaveCathedralBadge} {
			if !strings.Contains(card.Text, words) {
				t.Errorf("the phone's card does not say %q:\n%s", words, card.Text)
			}
		}
		identity := desk.core.Identity()
		for label, private := range map[string]string{"name": name, "network id": sidecar.EvsKeyId(identity.NetworkId), "device id": sidecar.EvsKeyId(identity.SidecarId)} {
			if bytes.Contains(room.room.body, []byte(private)) {
				t.Errorf("the provider read the enclave's %s", label)
			}
		}
		userEncShowed(closing, "phone", "the create's card", card.Text, map[string]string{"enclave's name on its card": name})
		world.requireHostKey(ctx, t, room)
		// her desk shows it running at its price, in the app and the terminal, and her phone lists it too
		if card := world.awaitShown(ctx, t, name, "running"); card.Badge != sidecar.EnclaveCathedralBadge || card.HourNanoUsd != world.enclaves.hourNanoUsd() || card.Egress != "auto" {
			t.Errorf("the desk shows %+v", card)
		}
		if printed := desk.mustRun(ctx, "enclave", "ls"); !strings.Contains(printed, name) || !strings.Contains(printed, "incarnation 1, running") {
			t.Errorf("ur enclave ls prints\n%s", printed)
		} else {
			userEncShowed(closing, "laptop", "ur enclave ls", printed, map[string]string{"enclave's name": name})
		}
		if card := userEncCards(t, world.phone.app)[name]; card == nil || card.EnclaveId != target.EnclaveId || card.Provider != sidecar.EnclaveProviderCathedral {
			t.Errorf("the phone lists %+v", card)
		}
		edge := world.openEdge(ctx, t, room)
		if routed, open := edge.passes(t); !routed || open {
			t.Errorf("under auto the enclave's default route is the overlay's %t and its host open %t", routed, open)
		}

		// Over SSH: a command of hers in the agents' container, her shell, and one of root's outside it after its own
		// warning, for which she unlocks her desk. The key was registered with the enclave, so no terminal ever asks about
		// it.
		world.measure(ctx, t, room)
		par15RegisterSsh(t, ctx, desk.core)
		world.reach(ctx, t, room, desk.core)
		prompt := "$ "
		if os.Getuid() == 0 {
			prompt = "# "
		}
		const rootCommand = "echo iris-$((40+2)); pwd"
		unlock := &userDeskUnlock{}
		desk.daemon.SetPersonUnlock(unlock)
		unlocked := unlock.logsIn(name, rootCommand)
		sessions := map[string]*userFlTerminal{
			"command": desk.cli.converse(ctx, []userFlAnswer{{question: "Connect as agent to", reply: "y"}}, "ssh", name, "echo orchid-$((40+2)); pwd"),
			"shell": desk.cli.converseSized(ctx, &pty.Winsize{Rows: 40, Cols: 100}, []userFlAnswer{{question: "Connect as agent to", reply: "y"},
				{until: prompt, reply: "echo lily-$((40+2)) >lily; cat lily"}, {until: prompt, reply: "exit"}}, "enclave", "ssh", name),
			"root": desk.cli.converse(ctx, []userFlAnswer{{question: "Root can change the measured guest outside the agents’ container.", reply: "y"}},
				"ssh", "--user=root", name, rootCommand),
		}
		unlocked()
		for session, word := range map[string]string{"command": "orchid-42", "shell": "lily-42", "root": "iris-42"} {
			ended := sessions[session]
			if ended.err != nil || !strings.Contains(ended.output, word) {
				t.Errorf("Dana's %s in the enclave: %v\n%s", session, ended.err, ended.output)
			}
			for _, asked := range []string{"authenticity", "fingerprint"} {
				if strings.Contains(strings.ToLower(ended.output), asked) {
					t.Errorf("Dana's %s asked her to trust a host key:\n%s", session, ended.output)
				}
			}
		}
		if text, err := os.ReadFile(room.path("lily")); err != nil || strings.TrimSpace(string(text)) != "lily-42" {
			t.Errorf("her shell worked outside the container: %q, %v", text, err)
		}
		if ran := room.system.rootRuns(); len(ran) != 1 || !strings.Contains(sessions["root"].output, room.system.guest) {
			t.Errorf("root ran %v\n%s", ran, sessions["root"].output)
		}
		declined := desk.cli.converse(ctx, []userFlAnswer{{question: "Connect as root to", reply: "n"}}, "ssh", "--user=root", name, "echo iris-again")
		if declined.err == nil || len(room.system.rootRuns()) != 1 {
			t.Errorf("root ran without Dana: %v, %v", declined.err, room.system.rootRuns())
		}
		// a yes that is typed is not hers yet: whoever types it, her desk asks her, and she turns this one down
		typed := desk.cli.converse(ctx, []userFlAnswer{{question: "Connect as root to", reply: "y"}}, "ssh", "--user=root", name, "echo iris-again")
		if typed.err == nil || !strings.Contains(typed.output, "no login as root") || len(room.system.rootRuns()) != 1 || len(unlock.unasked()) != 1 {
			t.Errorf("root ran on a typed yes alone: %v, %v, asked %q\n%s", typed.err, room.system.rootRuns(), unlock.unasked(), typed.output)
		}

		// Its agent, from her phone, installs a package and pushes a repo, in the container alone.
		outside := newUserEncOutside(ctx, t, room)
		const build, pushed, canary = "Marigold canary: check the parser and push its fix.", "The fix is pushed.", "case two of the tansy canary"
		phone := world.manage(ctx, t, room, name)
		builder := phone.launch(ctx, t, "builder")
		if err := phone.model.Script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: build}, parDeskCall(t, "install", "bash", map[string]any{"command": "apt-get install -y " + userEncPackage})),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "install"}, parDeskCall(t, "push", "bash", map[string]any{"command": fmt.Sprintf(
				"set -e; git clone --quiet %q harbor; cd harbor; echo %q >>parser.txt; %s parser.txt; "+
					"git -c user.name=builder -c user.email=builder@mail.example commit --quiet -am 'Another case'; git push --quiet origin HEAD:main; git rev-parse HEAD",
				outside.repo, canary, userEncPackage)})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "push"}, pushed),
		)...); err != nil {
			t.Fatal(err)
		}
		turn := phone.ask(ctx, t, builder, build)
		if installed := readUserEncShell(t, turn, "install"); installed.ExitCode == nil || *installed.ExitCode != 0 || !strings.Contains(installed.Stdout, "Setting up "+userEncPackage) {
			t.Errorf("the agent's install answered %+v", installed)
		}
		push := readUserEncShell(t, turn, "push")
		lines := strings.Fields(push.Stdout)
		if push.ExitCode == nil || *push.ExitCode != 0 || len(lines) != 2 || lines[0] != "2" || turn.answer != pushed {
			t.Fatalf("the agent's push answered %+v, and then %q", push, turn.answer)
		}
		if ran := room.system.rootRuns(); len(ran) != 1 {
			t.Errorf("the agent reached the guest outside its container: %v", ran)
		}
		runId := phone.run(t, builder).Id()
		phone.check(t)
		world.unmeasure(ctx, t, room)

		// 2. Its internet: an exit of hers, none, and direct with its warning, each signed on her phone. The room's own
		// table and routes pass what each mode says and no mail in any.
		world.source.nameExit(exit, world.phone.app.Core().Identity().SidecarId)
		for _, change := range []struct {
			mode, was, effective, card string
			routed, open               bool
		}{
			{mode: exit, was: "auto", effective: "exits", card: userEncEgressCard, routed: true},
			{mode: "none", was: "exits", effective: "none", card: userEncEgressCard},
			{mode: "direct", was: "none", effective: "direct", card: userEncDirectCard, open: true},
		} {
			if change.mode == "direct" {
				// what the enclave read while offline could leave with it, so the desk refuses before it asks anyone
				world.source.reportTainted(true)
				refused := desk.cli.converse(ctx, nil, "enclave", "egress", name, change.mode)
				if refused.err == nil || !strings.Contains(refused.output, "took untrusted input while offline") {
					t.Errorf("direct after untrusted input: %v\n%s", refused.err, refused.output)
				}
				world.source.reportTainted(false)
			}
			_, done := world.approved(ctx, t, change.card, sdk.SidecarDecisionApprove, "Change egress from "+change.was+" to "+change.mode,
				"enclave", "egress", name, change.mode)
			if done.err != nil {
				t.Fatalf("change the egress to %s: %v\n%s", change.mode, done.err, done.output)
			}
			if warned := strings.Contains(done.output, "Direct reaches the internet from the enclave's own address. Its provider can observe connection metadata."); warned != (change.mode == "direct") {
				t.Errorf("the change to %s warned of the provider's address %t", change.mode, warned)
			}
			var state *sidecar.EnclaveEgressState
			awaitPassiveVaultT3(t, ctx, "the enclave's egress to be "+change.effective, func(step context.Context) (bool, error) {
				current, _, err := world.source.egress.Current(step, target.EnclaveId)
				state = current
				return err == nil && string(current.Mode) == change.effective, step.Err()
			})
			if applied := world.applyEgress(ctx, t, room, edge.plan); *applied != *state {
				t.Errorf("the enclave applied %+v, wanted %+v", applied, state)
			}
			if routed, open := edge.passes(t); routed != change.routed || open != change.open {
				t.Errorf("under %s the enclave's default route is the overlay's %t and its host open %t", change.mode, routed, open)
			}
		}

		// Stopped, it is gone from its provider and from her network, and started again it is another machine.
		if stopped := desk.cli.converse(ctx, []userFlAnswer{{question: "Stop " + name, reply: "y"}}, "enclave", "stop", name); stopped.err != nil {
			t.Fatalf("stop the enclave: %v\n%s", stopped.err, stopped.output)
		}
		world.sponsor.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		<-room.room.done
		if row := world.sponsor.row(ctx, target.SidecarId); row.GetRevokedAt() == 0 || room.room.state() != "deleted" || !room.room.revokedFirst {
			t.Errorf("the stopped room is %s, revoked first %t, its device revoked at %d", room.room.state(), room.room.revokedFirst, row.GetRevokedAt())
		}
		if card := world.awaitShown(ctx, t, name, "stopped"); card.Incarnation != 1 {
			t.Errorf("the stopped enclave shows as %+v", card)
		}
		var started *userFlTerminal
		world.makeOwn(func() {
			started = desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval for this launch?", reply: "y"}}, "enclave", "start", name)
		})
		if started.err != nil || !strings.Contains(started.output, "incarnation 2 started") {
			t.Fatalf("start the enclave: %v\n%s\n%s", started.err, started.output, rooms.describe())
		}
		again := world.ownRoom(ctx, t, name, world.running(ctx, t, name))
		world.expectRoomEnds(closing, again)
		if next := again.at(); next.EnclaveId != target.EnclaveId || next.Incarnation != 2 || next.SidecarId == target.SidecarId || again.room.key == room.room.key {
			t.Fatalf("the start gave %+v after %+v", next, target)
		}
		if err := edge.plan.Apply(ctx, &sidecar.EnclaveEgressState{Mode: sidecar.EnclaveEgressNone}); err != nil {
			t.Fatal(err)
		}

		// Her desk's agent asks for a second machine and later for its removal, and each waits for her. It may name no
		// login of its own over SSH.
		const ask, done, clear, cleared = "Get the bench a second machine.", "The second machine runs.", "The night is over: remove it.", "It is gone."
		scout := desk.newAgent(ctx, "scout", sidecar.AgentToolWorkPlan, "enclave_list", "enclave_create", "enclave_delete", "ssh_exec")
		made := len(rooms.all())
		desk.script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: ask}, parDeskCall(t, "root", "ssh_exec", map[string]any{"host": name, "command": "id", "user": "root"})),
			parDeskCalls(&computetest.ScriptedMatch{ToolCallId: "root"}, parDeskCall(t, "create", "enclave_create",
				map[string]any{"name": second, "shape": enclaveWorldShape, "provider": sidecar.EnclaveProviderCathedral})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "create"}, "It waits for you."),
			parDeskCalls(&computetest.ScriptedMatch{UserText: "Your call create"}, parDeskCall(t, "list", "enclave_list", map[string]any{})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "list"}, done),
		)...)
		asked := desk.prompt(ctx, scout, ask)
		if refused := asked.call(t, "root"); !refused.failed {
			t.Errorf("an agent chose root: %s", refused.text)
		}
		if len(asked.parked) != 1 || len(rooms.all()) != made {
			t.Fatalf("the agent's create parked %d calls and made %d rooms", len(asked.parked), len(rooms.all())-made)
		}
		world.makeOwn(func() {
			asked = world.decide(ctx, scout, asked.parked[0], sdk.SidecarDecisionApprove, func(item *sdk.SidecarApprovalItem, request *userToolAsked) {
				if request.action.GetKind() != uint32(sidecar.SidecarActionEnclaveCreate) || request.action.GetEnclave().GetName() != "" || !strings.Contains(item.Text, second) {
					t.Errorf("the agent's create asked for %+v:\n%s", request.action, item.Text)
				}
				userEncShowed(closing, "phone", "the agent's request", item.Text, map[string]string{"second enclave's name": second})
			})
		})
		if told := userEncPromptOf(desk.model.ScriptedModel, "Your call create"); !strings.Contains(told, "it was approved and ran") || asked.answer != done ||
			!strings.Contains(asked.call(t, "list").text, second) {
			t.Fatalf("the agent's machine: it was told %q, and then said %q\n%s", told, asked.answer, rooms.describe())
		}
		night := world.ownRoom(ctx, t, second, world.running(ctx, t, second))
		world.expectRoomEnds(closing, night)
		// her bill below shows its time, and a machine that ran for no whole second is charged nothing
		world.enclaves.awaitTwoSecondsRun(ctx, world.sponsor, night.at())
		desk.script(userToolPlanned(t,
			parDeskCalls(&computetest.ScriptedMatch{UserText: clear}, parDeskCall(t, "delete", "enclave_delete", map[string]any{"name": second})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "delete"}, "That waits for you too."),
			parDeskText(&computetest.ScriptedMatch{UserText: "Your call delete"}, cleared),
		)...)
		asked = desk.prompt(ctx, scout, clear)
		if len(asked.parked) != 1 || night.room.state() != "running" {
			t.Fatalf("the agent's removal parked %d calls, its room %s", len(asked.parked), night.room.state())
		}
		asked = world.decide(ctx, scout, asked.parked[0], sdk.SidecarDecisionApprove, func(item *sdk.SidecarApprovalItem, request *userToolAsked) {
			if request.action.GetKind() != uint32(sidecar.SidecarActionEnclaveDelete) || !bytes.Equal(request.action.GetEnclave().GetEnclaveId(), night.at().EnclaveId.Bytes()) {
				t.Errorf("the agent's removal asked for %+v:\n%s", request.action, item.Text)
			}
		})
		if told := userEncPromptOf(desk.model.ScriptedModel, "Your call delete"); !strings.Contains(told, "it was approved and ran") || asked.answer != cleared {
			t.Fatalf("the agent's removal: it was told %q, and then said %q", told, asked.answer)
		}
		world.requireGone(ctx, t, night)

		// She removes her own, which leaves no device, room, settings, hold or card.
		world.takeCards(t, userImportCreateCard)
		if removed := desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval to remove " + name, reply: "y"}}, "enclave", "rm", name); removed.err != nil ||
			!strings.Contains(removed.output, "removed enclave "+target.EnclaveId.String()) {
			t.Fatalf("remove the enclave: %v\n%s", removed.err, removed.output)
		}
		world.takeCards(t, userImportDeleteCard)
		world.requireGone(ctx, t, again)
		if row := world.sponsor.row(ctx, again.at().SidecarId); row.GetRevokedAt() == 0 {
			t.Error("the removed enclave's device is still admitted")
		}
		if printed := desk.mustRun(ctx, "enclave", "ls"); !strings.Contains(printed, "no saved enclaves") || len(rooms.all()) != 3 {
			t.Errorf("%d rooms were made, and ur enclave ls prints\n%s", len(rooms.all()), printed)
		}
		if head := outside.git(ctx, t, outside.repo, "rev-parse", "main"); head != lines[1] || !strings.Contains(outside.git(ctx, t, outside.repo, "show", "main:parser.txt"), canary) {
			t.Errorf("the repo holds %s, and the agent pushed %s", head, lines[1])
		}

		// Her commands and her agents' all went over the rooms' own SSH. Cathedral's exec channel, which the disclosure she
		// read names as a risk, is never used, so it has no disclosure of its own to show (DESIGN-COMPUTE §11.3).
		if others := rooms.otherCalls(); len(others) != 0 {
			t.Errorf("the provider was asked for %v", others)
		}

		// Every second of each machine is charged once, and none after its end.
		at := world.computeLedgerWorld.clock.Now()
		windows := map[string][]*computeservice.EnclaveRunWindow{name: {meter.window(ctx, t, target), meter.window(ctx, t, again.at())}, second: {meter.window(ctx, t, night.at())}}
		for _, ran := range windows {
			for _, window := range ran {
				if window.RunningUntil.IsZero() {
					t.Fatalf("the broker has no end of a removed machine's time: %+v", window)
				}
				if at.Before(window.RunningUntil) {
					at = window.RunningUntil
				}
			}
		}
		for _, later := range []time.Duration{time.Second, 10 * time.Second} {
			reading := at.Add(later)
			meter.run(ctx, t, reading)
			bills := []*userImportBill{{enclaveId: target.EnclaveId, name: name}, {enclaveId: night.at().EnclaveId, name: second}}
			for _, bill := range bills {
				for _, window := range windows[bill.name] {
					bill.seconds += userImportSeconds(window, reading)
				}
			}
			meter.requireBills(ctx, t, bills...)
		}

		// The phone still reads what the agent did in the machine that is gone.
		if qualification.Chaos {
			interruptUserModelVault(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId, "before ENC-1's signed read")
			qualification.AddFaults(1)
		}
		world.requireHistory(ctx, t, runId, canary)
		userEncShowed(closing, "phone", "the agent's history", world.historyText(ctx, t, runId), map[string]string{"prompt": "Marigold canary", "line of her file": "tansy canary"})
		world.finishClose(ctx, t, closing, room, again, night)
		qualification.Complete()
	})
}

// Fails unless the key the room proves is the one its own incarnation registered, by which every device of Dana's
// dials it.
func (self *userEncWorld) requireHostKey(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	hostKey, err := room.room.hostKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keyId, client := sha256.Sum256(hostKey), self.desk.core.ConfigFollower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	registered := client.State().RegisteredKey(keyId[:])
	if registered == nil || !bytes.Equal(registered.GetSigner(), room.at().SidecarId.Bytes()) || !bytes.Equal(registered.GetPublicKey(), hostKey) {
		t.Fatalf("the room's host key in the config log: %+v", registered)
	}
}

// Providers that present another room's identity, a machine that never boots, a wrong image, another machine's report
// and a rewritten boot bundle. Each is refused and its machine destroyed, and nothing but Dana starts it again, three
// times at most.
func TestE2eUserEnc1BadProviders(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-1", "fake-provider")
	closing := newCaseClose(t, "ENC-1", nil)
	settings := newUserEncSettings("dana-enc1-bad")
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Timeout = newUserTeeEnclaves(t), 8*time.Minute
	settings.EnrollsNone = true
	settings.Broker = func(broker *computeservice.EnclaveOrchestratorSettings) {
		broker.Enclave.AttestingTimeout = 20 * time.Second
	}
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name = "doomed-bench"
		world.public.expectImportWindows(closing)
		desk, rooms, made := world.desk, world.enclaves.rooms, []*userImportRoom{}
		create := []string{"enclave", "create", name, "--shape=" + enclaveWorldShape, "--provider=" + sidecar.EnclaveProviderCathedral}
		approve := userFlAnswer{question: "Request approval for this launch?", reply: "y"}
		tries := sidecar.DefaultEnclaveSettings().TryMaxCount
		for try := 1; try <= tries; try += 1 {
			answers, args := []userFlAnswer{approve}, []string{"enclave", "start", name}
			if try == 1 {
				answers, args = []userFlAnswer{userEncDisclosed(), approve}, create
			}
			// the last machine is made and never boots; the others answer with another room's identity
			if try == tries {
				rooms.silence(1)
			} else {
				rooms.impersonate(1)
			}
			var failed *userFlTerminal
			world.makeOwn(func() { failed = desk.cli.converse(ctx, answers, args...) })
			if failed.err == nil || strings.Contains(failed.output, " started") {
				t.Fatalf("try %d ran a bad provider's machine: %v\n%s", try, failed.err, failed.output)
			}
			if count := len(rooms.all()); count != try {
				t.Fatalf("try %d brought the rooms to %d\n%s", try, count, failed.output)
			}
			file, room := world.file(ctx, t, name), rooms.all()[try-1]
			target := sidecar.EnclaveLifecycleTarget{EnclaveId: file.EnclaveId, Incarnation: uint64(try)}
			made = append(made, world.madeRoom(room, target))
			world.sponsor.awaitState(ctx, file.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_FAILED)
			awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the failed machine to be destroyed", func(step context.Context) (bool, error) {
				return room.state() == "deleted", step.Err()
			})
			if record := world.enclaves.record(ctx, desk.core.Identity().NetworkId, target); record == nil || !record.VmGone {
				t.Errorf("try %d at the broker: %+v", try, record)
			}
			if enrolled := room.guest.Sidecar().Identity(); enrolled != nil {
				t.Errorf("try %d's refused machine enrolled as %s", try, enrolled.SidecarId)
			}
			if saved := world.sponsor.saved(ctx, file.EnclaveId, uint64(try)); saved == nil || saved.Tries != try || saved.SidecarId != nil {
				t.Errorf("try %d in Dana's settings: %+v", try, saved)
			}
			world.awaitShown(ctx, t, name, "failed")
		}
		userEncRestartVaults(t, world.World, qualification)
		// the broker replaced none itself, and Dana's next start is refused before it asks her or her phone
		cards := len(world.takeCards(t, slices.Repeat([]string{userImportCreateCard}, tries)...))
		if refused := desk.cli.converse(ctx, nil, "enclave", "start", name); refused.err == nil || len(rooms.all()) != tries || cards != tries {
			t.Errorf("start %d ended with %v after %d rooms and %d cards\n%s", tries+1, refused.err, len(rooms.all()), cards, refused.output)
		}
		world.requireBadEvidenceRefused(ctx, t, world.file(ctx, t, name))
		userEncShowed(closing, "laptop", "ur enclave ls", desk.mustRun(ctx, "enclave", "ls"), map[string]string{"failed enclave's name": name})
		world.finishClose(ctx, t, closing, made...)
		qualification.Complete()
	})
}

// Has Dana's desk read the evidence of measured machines whose provider cheats, and of one that does not, on the boot
// bundles her three tries made.
func (self *userEncWorld) requireBadEvidenceRefused(ctx context.Context, t testing.TB, file *sidecar.EnclaveSettingsFile) {
	t.Helper()
	desk, measured := self.desk.core, self.settings.Measured
	if err := desk.InstallAttestCollateralEgressForTest(userTeeVendorRoute{net: measured.net}, measured.net.RootCAs()); err != nil {
		t.Fatal(err)
	}
	verifier, err := desk.EnclaveVerifier()
	if err != nil {
		t.Fatal(err)
	}
	bundle := func(index int) []byte { return file.Incarnations[index].Bootstrap }
	machine := func(index int) string {
		t.Helper()
		digest := sidecar.EnclaveBootstrapSha256(bundle(index))
		vm, err := measured.provider.CreateVm(ctx, &computeservice.ComputeVmSpec{EnclaveId: file.EnclaveId, Incarnation: file.Incarnations[index].Incarnation,
			ShapeId: enclaveWorldShape, ImageVersion: measured.image.Version, Bootstrap: bundle(index), BootstrapSha256: digest[:]})
		if err != nil {
			t.Fatal(err)
		}
		return vm.VmId
	}
	answer := func(vmId string, nonce []byte) *protocol.EnclaveEvidenceAnswer {
		t.Helper()
		guest, err := measured.provider.Guest(vmId)
		if err != nil {
			t.Fatal(err)
		}
		var answered *protocol.EnclaveEvidenceAnswer
		awaitPassiveVaultT3(t, ctx, "a measured machine's evidence", func(step context.Context) (bool, error) {
			if bootErr := guest.BootErr(); bootErr != nil {
				return false, bootErr
			}
			var err error
			answered, err = guest.Evidence(step, nonce)
			return err == nil, step.Err()
		})
		return answered
	}
	provider := string(computeservice.ComputeProviderIdReference)
	read := func(verifier *sidecar.EnclaveVerifier, nonce []byte, answered *protocol.EnclaveEvidenceAnswer) error {
		_, err := verifier.Verify(ctx, &sidecar.EnclaveVerifyArgs{Approved: &protocol.EnclaveFields{Provider: provider, EnclaveId: file.EnclaveId.Bytes()},
			Provider: provider, Bootstrap: bundle(0), Nonce: nonce, Answer: answered})
		return err
	}
	fresh := func() []byte {
		t.Helper()
		nonce, err := verifier.Nonce()
		if err != nil {
			t.Fatal(err)
		}
		return nonce
	}

	honest, other, nonce := machine(0), machine(1), fresh()
	good := answer(honest, nonce)
	if err := read(verifier, nonce, good); err != nil {
		t.Fatalf("the desk refuses an honest machine: %v", err)
	}
	refuse := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, sidecar.ErrEnclaveEvidenceRefused) {
			t.Errorf("the desk read %s and answered %v", label, err)
			return
		}
		t.Logf("%s is refused at the %s check", label, sidecar.EnclaveVerifyCheckOf(err))
	}
	refuse("the same report again", read(verifier, nonce, good))
	nonce = fresh()
	refuse("another machine's report", read(verifier, nonce, answer(other, nonce)))
	// the host hands the last machine a bundle that is not the one Dana's desk made for it
	measured.provider.RewriteBootstrap(func([]byte) []byte { return bundle(1) })
	swapped := machine(2)
	nonce = fresh()
	refuse("a machine on a rewritten boot bundle", func() error {
		_, err := verifier.Verify(ctx, &sidecar.EnclaveVerifyArgs{Approved: &protocol.EnclaveFields{Provider: provider, EnclaveId: file.EnclaveId.Bytes()},
			Provider: provider, Bootstrap: bundle(2), Nonce: nonce, Answer: answer(swapped, nonce)})
		return err
	}())
	measured.provider.RewriteBootstrap(nil)
	for label, fault := range map[string]computetest.FakeTeeFault{
		"a machine on a wrong image": computetest.FakeTeeFaultMeasurement, "a machine its host can debug": computetest.FakeTeeFaultDebug,
	} {
		if err := measured.provider.SetFaults(honest, fault); err != nil {
			t.Fatal(err)
		}
		nonce = fresh()
		refuse(label, read(verifier, nonce, answer(honest, nonce)))
	}
	if err := measured.provider.SetFaults(honest); err != nil {
		t.Fatal(err)
	}

	// The reference provider is the development one. A device whose policy is production's, which admits no such
	// provider, refuses even an honest machine of it.
	attest, err := desk.AttestVerifier()
	if err != nil {
		t.Fatal(err)
	}
	gate, err := desk.ComputePolicyGate()
	if err != nil {
		t.Fatal(err)
	}
	production, err := sidecar.NewEnclaveVerifier(&sidecar.EnclaveVerifierArgs{Attest: attest, Policy: func() (*sidecar.ComputePolicy, error) {
		policy, err := gate.PolicyCurrent()
		if err != nil {
			return nil, err
		}
		released := *policy
		released.Providers = slices.DeleteFunc(slices.Clone(policy.Providers), func(listed *sidecar.ComputePolicyProvider) bool { return listed.Id == provider })
		return &released, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	nonce = fresh()
	refuse("the development provider's machine under production's policy", read(production, nonce, answer(honest, nonce)))

	// A device judges machines by the newest policy it verified, up to that policy's own end. To make or start one it
	// needs a current freshness ticket too, so whoever withholds a newer policy keeps no revoked machine in use.
	clock := sidecartest.NewFakeClock(time.Now())
	late, err := self.enclaves.policy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.enclaves.signed, Clock: clock,
		Sources: []sidecar.ComputePolicySource{self.enclaves.tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := late.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	// one policy answers both of the verifier's reads, as on a device
	if attest, err = measured.evidence.Verifier(late.Gate.PolicyCurrent, nil); err != nil {
		t.Fatal(err)
	}
	ending, err := sidecar.NewEnclaveVerifier(&sidecar.EnclaveVerifierArgs{Attest: attest, Policy: late.Gate.PolicyCurrent})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := late.Gate.PolicyCurrent()
	if err != nil {
		t.Fatal(err)
	}
	nonce = fresh()
	if err := read(ending, nonce, answer(honest, nonce)); err != nil {
		t.Errorf("a device with a current policy refuses the honest machine: %v", err)
	}
	starts := []sidecar.ComputeRemoteOperation{sidecar.ComputeRemoteEnclaveCreate, sidecar.ComputeRemoteEnclaveStart}
	for _, operation := range starts {
		if err := late.Gate.RemoteWork(ctx, operation); err != nil {
			t.Errorf("a device with a current ticket may not %s: %v", operation, err)
		}
	}
	// past the end of the batch, whose tickets are all the host has
	clock.Advance(sidecar.DefaultAttestSettings().TicketBatchMaxLifetime + 24*time.Hour)
	for _, operation := range starts {
		err := late.Gate.RemoteWork(ctx, operation)
		if lapsed := (*sidecar.ComputeRemoteLapsedError)(nil); !errors.As(err, &lapsed) || lapsed.Reason != sidecar.ComputeRemoteLapseTicketExpired {
			t.Errorf("a device whose ticket lapsed answers %s with %v", operation, err)
		}
	}
	clock.Advance(policy.NotAfter().Sub(clock.Now()))
	nonce = fresh()
	ended := read(ending, nonce, answer(honest, nonce))
	if !errors.Is(ended, sidecar.ErrComputePolicyNotCurrent) {
		t.Errorf("a device whose policy ended answers %v", ended)
	}
	refuse("an honest machine once the policy ended", ended)

	// a guest answers a nonce once
	nonce = fresh()
	if err := read(verifier, nonce, answer(honest, nonce)); err != nil {
		t.Errorf("the honest machine no longer passes: %v", err)
	}
}

// Two people create an enclave of the same name at once. Each gets a machine of their own, on a key of its own, and
// sees no other.
func TestE2eUserEnc1TwoPeople(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-1", "fake-provider")
	closing := newCaseClose(t, "ENC-1", nil)
	settings := newUserEncSettings("dana-enc1-two")
	settings.ConfigureWorld = closing.join
	settings.Timeout = 7 * time.Minute
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name = "atlas-bench"
		world.public.expectImportWindows(closing)
		erin := world.addOwner(ctx, t, "erin-enc1")
		defer erin.phone.close(t)
		people := []*userEncWorld{world, erin}
		var shown []*userFlTerminal
		world.makeOwn(func() {
			running := []<-chan *userFlTerminal{}
			for _, person := range people {
				running = append(running, person.desk.cli.converseAside(ctx, []userFlAnswer{userEncDisclosed(), {question: "Request approval for this launch?", reply: "y"}},
					"enclave", "create", name, "--shape="+enclaveWorldShape, "--provider="+sidecar.EnclaveProviderCathedral))
			}
			for _, done := range running {
				shown = append(shown, <-done)
			}
		})
		userEncRestartVaults(t, world.World, qualification)
		seen, made := map[sidecar.Id]bool{}, []*userImportRoom{}
		for index, person := range people {
			if shown[index].err != nil {
				t.Fatalf("create %d of the two at once: %v\n%s\n%s", index+1, shown[index].err, shown[index].output, world.enclaves.rooms.describe())
			}
			room := world.ownRoom(ctx, t, name, person.running(ctx, t, name))
			target := room.at()
			made = append(made, room)
			world.expectRoomEnds(closing, room)
			person.requireHostKey(ctx, t, room)
			laptop := []string{"Dana's laptop", "Erin's laptop"}[index]
			userEncShowed(closing, laptop, "ur enclave ls", person.desk.mustRun(ctx, "enclave", "ls"), map[string]string{"enclave's name on " + laptop: name})
			cards := userEncCards(t, person.desk.app)
			if len(cards) != 1 || cards[name] == nil || cards[name].EnclaveId != target.EnclaveId || cards[name].State != "running" || seen[target.EnclaveId] {
				t.Errorf("person %d sees %+v, and runs %+v", index+1, cards[name], target)
			}
			seen[target.EnclaveId] = true
			// one's desk holds nothing of the other's
			if row := people[1-index].desk.core.ConfigFollower().Client().State().SidecarRow(target.SidecarId); row != nil {
				t.Errorf("the other person's network lists person %d's machine", index+1)
			}
		}
		if count := len(world.enclaves.rooms.all()); count != 2 {
			t.Errorf("two creates made %d rooms", count)
		}
		world.finishClose(ctx, t, closing, made...)
		qualification.Complete()
	})
}

// Adds a person with a network, a desk and a phone of their own, who creates enclaves at the same provider. Close the
// phone before the world ends.
func (self *userEncWorld) addOwner(ctx context.Context, t testing.TB, name string) *userEncWorld {
	t.Helper()
	person := self.addPerson(ctx, t, name)
	openUserEncCommands(t, person.desk)
	return &userEncWorld{userImportRoomWorld: person, source: self.sources[person.desk.core], sources: self.sources}
}

// Dana's phone approves a create and dies, and her desk finishes it. A create her desk leaves is never taken up where
// it stood: its machine ends, and her next start provisions another from the beginning (QD-1669, QD-1670).
func TestE2eUserEnc1PhoneDies(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-1", "fake-provider")
	closing := newCaseClose(t, "ENC-1", nil)
	settings := newUserEncSettings("dana-enc1-phone")
	settings.ConfigureWorld = closing.join
	settings.Timeout = 7 * time.Minute
	settings.Broker = func(broker *computeservice.EnclaveOrchestratorSettings) {
		broker.Enclave.AttestingTimeout = 20 * time.Second
	}
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name = "atlas-bench"
		world.public.expectImportWindows(closing)
		approve := userFlAnswer{question: "Request approval for this launch?", reply: "y"}
		between := func(run func(context.Context) error) {
			world.sponsor.stateLock.Lock()
			defer world.sponsor.stateLock.Unlock()
			world.sponsor.beforeBundle = run
		}
		// her desk leaves the first create once the machine is admitted, before any key of hers goes to it
		left := errors.New("the desk went to sleep")
		between(func(context.Context) error { return left })
		var ended *userFlTerminal
		world.makeOwn(func() {
			ended = world.desk.cli.converse(ctx, []userFlAnswer{userEncDisclosed(), approve}, "enclave", "create", name,
				"--shape="+enclaveWorldShape, "--provider="+sidecar.EnclaveProviderCathedral)
		})
		if ended.err == nil || len(world.enclaves.rooms.all()) != 1 {
			t.Fatalf("the create her desk left ended with %v\n%s", ended.err, ended.output)
		}
		file, first := world.file(ctx, t, name), world.enclaves.rooms.all()[0]
		leftRoom := world.madeRoom(first, sidecar.EnclaveLifecycleTarget{EnclaveId: file.EnclaveId, Incarnation: 1})
		world.sponsor.awaitState(ctx, file.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_FAILED)
		awaitPassiveVaultWithinT3(t, ctx, time.Minute, "the left machine to be destroyed", func(step context.Context) (bool, error) {
			return first.state() == "deleted", step.Err()
		})

		died := 0
		between(func(ctx context.Context) error {
			died += 1
			// the phone has signed the approval, and is never heard of again
			world.phone.app.Close()
			return nil
		})
		world.makeOwn(func() {
			ended = world.desk.cli.converse(ctx, []userFlAnswer{approve}, "enclave", "start", name)
		})
		if ended.err != nil || died != 1 || !strings.Contains(ended.output, "incarnation 2 started") {
			t.Fatalf("the create whose phone died %d times ended with %v\n%s\n%s", died, ended.err, ended.output, world.enclaves.rooms.describe())
		}
		room := world.ownRoom(ctx, t, name, world.running(ctx, t, name))
		if target := room.at(); target.Incarnation != 2 || target.EnclaveId != file.EnclaveId || room.room.key == first.key || len(world.enclaves.rooms.all()) != 2 {
			t.Errorf("the finished create is %+v, of %d rooms", target, len(world.enclaves.rooms.all()))
		}
		world.expectRoomEnds(closing, room)
		userEncRestartVaults(t, world.World, qualification)
		world.requireHostKey(ctx, t, room)
		world.awaitShown(ctx, t, name, "running")
		userEncShowed(closing, "laptop", "ur enclave ls", world.desk.mustRun(ctx, "enclave", "ls"), map[string]string{"enclave's name": name})
		world.finishClose(ctx, t, closing, leftRoom, room)
		qualification.Complete()
	})
}

// Step 1's listener. Her agents' service in the container reaches no device until Dana maps it from her desktop's app
// and approves on her phone. That desktop publishes nothing of its own until she read what publishing means and
// confirmed its first list, and it publishes the enclave's never. The container and root's route are SCOPE-5's
// stand-ins (user_scope5_map_test.go).
func TestE2eUserEnc1MapsListener(t *testing.T) {
	qualification := newUserVariantRun(t, "ENC-1", "fake-provider")
	closing := newCaseClose(t, "ENC-1", nil)
	settings := newUserEncSettings("dana-enc1-listener")
	settings.ConfigureWorld = closing.join
	listens := func(device *sidecar.SidecarSettings) {
		device.Listeners = sidecar.DefaultListenersSettings()
		device.Listeners.PublishDelay, device.Listeners.PublishMinInterval = 100*time.Millisecond, time.Second
		device.Listeners.AskMinInterval, device.Listeners.AcknowledgmentRecheckInterval = 100*time.Millisecond, time.Second
	}
	settings.Timeout, settings.Computer, settings.Guest = 8*time.Minute, listens, listens
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const name, publish = "atlas-bench", "Publish this device's list to the network?"
		desk := world.desk
		world.public.expectImportWindows(closing)
		room, _ := world.create(ctx, t, name, false)
		world.expectRoomEnds(closing, room)
		userEncShowed(closing, "phone", "the create's card", world.takeCards(t, userImportCreateCard)[0].Text, map[string]string{"enclave's name on its card": name})
		world.requireHostKey(ctx, t, room)
		par15RegisterSsh(t, ctx, desk.core)
		device := room.at().SidecarId
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: desk.core.Identity().SidecarId, enclave: device}
		desk.core.UseEnclaveSshDialForTest(t, relay.dial)

		service, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		port := uint16(service.Addr().(*net.TCPAddr).Port)
		enclave := &userScope5Enclave{userEncWorld: world, closing: closing, room: room, core: room.room.guest.Sidecar()}
		end := enclave.serve(ctx, t, port)

		// Her desktop's first list waits for her: what publishing means, and then the list itself.
		laptop := openUserScope5Desktop(t, "laptop", desk)
		laptop.lists(ctx, t, laptop.id)
		laptop.requireWithheld(t, protocol.ListenersWithheld_LISTENERS_WITHHELD_DISCLOSURE)
		confirmed := laptop.cli.converse(ctx, []userFlAnswer{
			{question: "listeners:publish", until: "for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment}, {question: publish, reply: "y"},
		}, "listeners")
		shown, _, asked := strings.Cut(confirmed.output, publish)
		if confirmed.err != nil || !asked || !strings.Contains(shown, ":"+strconv.Itoa(int(laptop.port))) {
			t.Fatalf("the laptop's first list: %v\n%s", confirmed.err, confirmed.output)
		}
		laptop.awaitLists(ctx, t, "its own service", laptop.id, func(listed *sidecar.ListenersAppDevice) bool {
			return listed.Withheld == nil && slices.ContainsFunc(listed.Entries, func(entry *sidecar.ListenersAppEntry) bool { return entry.Port == uint32(laptop.port) })
		})

		// The agents' service is offered to her there, and it stands once her phone approved, not before.
		awaitPassiveVaultT3(t, ctx, "the container's service in Dana's list", func(step context.Context) (bool, error) {
			return userScope5Offered(enclave.listed(step, t), port), nil
		})
		if before := enclave.mapped(ctx, t); len(before) != 0 {
			t.Errorf("the enclave maps %v before she asked", before)
		}
		if err := enclave.mapIt(ctx, t, port, sdk.SidecarDecisionApprove); err != nil {
			t.Fatalf("map port %d: %v\n%s", port, err, strings.Join(room.system.rootRuns(), "\n"))
		}
		awaitPassiveVaultT3(t, ctx, "the map in the network's ledger", func(step context.Context) (bool, error) {
			return slices.Equal(enclave.mapped(step, t), []uint16{port}), nil
		})
		if ran := room.system.rootRuns(); len(ran) != 1 || !strings.Contains(ran[0], "ur bridge expose ") {
			t.Errorf("root ran %q, wanted her one map", ran)
		}

		end()
		userEncRestartVaults(t, world.World, qualification)
		if removed := desk.cli.converse(ctx, []userFlAnswer{{question: "Request approval to remove " + name, reply: "y"}}, "enclave", "rm", name); removed.err != nil {
			t.Fatalf("remove %s: %v\n%s", name, removed.err, removed.output)
		}
		world.takeCards(t, userImportDeleteCard)
		world.requireGone(ctx, t, room)
		world.finishClose(ctx, t, closing, room)
		qualification.Complete()
	})
}
