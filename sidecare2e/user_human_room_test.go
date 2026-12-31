//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A command with a private input in Dana's own enclave build1 (DESIGN-COMPUTE §37.16), by ur bash --enclave and MCP's
// enclave_exec: from her terminal, and from an agent of her recorded Claude Code session. The device that asks is the
// one with her dialog and her presence check (QD-2000), so the stock ur here talks to a daemon over her app's own core.
//
// The enclave is the room of user_enclave_world_test.go on the reference provider's measured machine, and the command
// runs there as user_import_room_private_test.go says, which isolates it from nothing.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

const (
	userHumanRoomName = "build1"
	// What ur bash says at a terminal before a command that asks for nothing in the dialog.
	userHumanRoomConfirm = "Confirm this one command [y/N] "
	// How a redacted value begins in what a command prints.
	userHumanRoomMarker = "[REDACTED:"
)

// Dana's enclave, the device she asks from and its dialog.
type userHumanRoom struct {
	*userEncWorld
	dana    *userHumanWorld
	dialog  *userHumanDialog
	harness *userRecordHarness
	room    *userImportRoom
	relay   *userTeeRelay
	// what no store, log or transcript may hold, by what it is
	values  map[string]string
	closing *caseClose
}

// Opens a person with build1 measured, running and reached from their app, where their dialog is.
func runUserHumanRoom(t *testing.T, caseId, name string, run func(ctx context.Context, t testing.TB, dana *userHumanRoom)) {
	t.Helper()
	executable, err := filepath.EvalSymlinks(os.Getenv("UR_START3_CLI"))
	if err != nil || !filepath.IsAbs(executable) || filepath.Base(executable) != "ur" {
		t.Skip("requires UR_START3_CLI to name the built ur")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	person := newUserHumanAuthenticator(t)
	closing := newCaseClose(t, caseId, nil)
	settings := newUserEncSettings(name)
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Models = newUserTeeEnclaves(t), userEncWideModels()
	settings.Private, settings.Presence = true, person
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		app, computer := world.phone.app.Core(), world.network.Owner()
		world.public.expectImportWindows(closing)
		self := &userHumanRoom{userEncWorld: world, closing: closing, values: map[string]string{}, dana: &userHumanWorld{closing: closing,
			world: world.World, phone: world.phone, owner: computer, vaultId: world.vaultId, person: person, record: world.phoneRecord,
			privacy: world.T3().Net().Capture()}}
		self.dana.registerPresence(ctx, t)
		self.dana.enrolledAsks = person.askedCount()
		self.dialog = self.dana.openDialog(t)
		self.harness = newUserRecordHarnessOn(ctx, t, executable,
			newUserRestoreWorktree(ctx, t, git, map[string]string{"package.json": "{\"name\":\"demo-package\"}\n"}), git, app, computer.Settings)
		self.harness.startAllowance = userHumanWait
		binder := self.harness.server.Binder()
		if err := self.harness.cli.daemon.RegisterMethod(self.harness.cli.daemon.HumanBashMethod(computer.Settings.Ingest,
			func(ctx context.Context, core *sidecar.Sidecar, pid int) (*sidecar.Id, error) {
				return binder.RunForPid(ctx, core, pid)
			},
			binder.AgentForPid)); err != nil {
			t.Fatal(err)
		}

		self.room, _ = world.create(ctx, t, userHumanRoomName, false)
		world.openEdge(ctx, t, self.room)
		world.measure(ctx, t, self.room)
		par15RegisterSsh(t, ctx, app)
		self.relay = world.reach(ctx, t, self.room, app)
		world.expectRoomEnds(closing, self.room)
		// her app follows what her desk wrote of the enclave and of its provider's notice
		if _, err := app.ConfigFollower().Client().WaitFor(ctx, world.desk.core.ConfigFollower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		if listed, err := world.phone.app.Disclosures(); err != nil || !strings.Contains(listed, strconv.Quote(par15RoomDisclosure)) {
			t.Fatalf("her app shows no notice of her enclave's provider: %v, %s", err, listed)
		}
		if err := world.phone.app.AckDisclosure(par15RoomDisclosure); err != nil {
			t.Fatalf("Continue on her app: %v", err)
		}
		defer func() {
			if t.Failed() {
				t.Logf("the relay carried %s", self.relay.told())
			}
		}()
		run(ctx, t, self)
		world.requirePrivate(t, self.values)
		self.endCase(ctx, t)
	})
}

// Puts a program of the enclave's image in build1.
func (self *userHumanRoom) program(t testing.TB, name string, script string) {
	t.Helper()
	if err := os.WriteFile(self.room.path("bin/"+name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// One ur command of Dana's own that runs while she answers its dialog.
func (self *userHumanRoom) start(ctx context.Context, answers []userFlAnswer, args ...string) <-chan *userFlTerminal {
	done := make(chan *userFlTerminal, 1)
	go func() { done <- self.harness.cli.converse(ctx, answers, args...) }()
	return done
}

// The dialog of command, held to what it says of where the value goes. Nothing runs before she answers.
func (self *userHumanRoom) requireDialog(ctx context.Context, t testing.TB, before int, tool string, command string, kind string, label string) *sdk.SidecarHumanInputSnapshot {
	t.Helper()
	shown := self.dialog.await(ctx, t)
	file := self.file(ctx, t, userHumanRoomName)
	if shown.Tool != tool || shown.Call != command || shown.Destination != userHumanRoomName || shown.Provider != file.Provider ||
		shown.Label != file.Label || shown.Egress == "" || !shown.Tainted || !shown.InEnclave || shown.DestinationFlag != "" {
		t.Errorf("the dialog of %s's %q shows %+v, the enclave is %s (%s)", tool, command, shown, file.Provider, file.Label)
	}
	self.closing.Screens().Says("phone", "a private dialog", command, label)
	if shown.Fields.Len() != 1 || shown.Fields.Get(0).Kind != kind || shown.Fields.Get(0).Label != label {
		t.Fatalf("the dialog asks for %+v, want the %s %q", shown.Fields, kind, label)
	}
	if ran := len(self.room.system.privates()); ran != before {
		t.Fatalf("%d commands ran in the enclave before Dana answered, want %d", ran, before)
	}
	return shown
}

// The one command that ran since before, which the enclave's daemon gave its value on a descriptor alone.
func (self *userHumanRoom) requireRan(t testing.TB, before int, words string, value string) *userImportRoomPrivate {
	t.Helper()
	ran := self.room.system.privates()
	if len(ran) != before+1 {
		t.Fatalf("%d private commands ran in the enclave, want %d", len(ran), before+1)
	}
	last := ran[before]
	line := strings.Join(last.argv, " ")
	if !strings.Contains(line, words) || strings.ContainsAny(line, "⟦⟧") || value != "" && !strings.Contains(line, "/dev/fd/3") {
		t.Errorf("the enclave ran %q, want %q with the value's descriptor", line, words)
	}
	if last.uid != sidecar.DefaultEnclaveContainerSettings().PrivateUid {
		t.Errorf("the command ran as the user %d", last.uid)
	}
	for _, started := range self.room.system.started() {
		if strings.Contains(started.command, words) {
			t.Errorf("the agents' container ran the private command itself: %q", started.command)
		}
	}
	return last
}

// The database client of build1's image: it holds its answer until the test lets it, so the command is there to look at.
const userHumanPsql = `#!/bin/sh
printf '%%s\n' "$*" >>%[1]q/psql.log
i=0
while [ ! -e %[1]q/psql.go ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done
[ "$(printf %%s "$PGPASSWORD" | sha256sum | cut -d' ' -f1)" = "$(cat %[1]q/psql.sum)" ] || { echo "password authentication failed" >&2; exit 2; }
echo "1 row"
`

// Dana's own ur bash --enclave at her laptop's terminal. A command that asks for nothing is confirmed there, one with a password
// at the dialog, and build1 runs each with the value on a descriptor and in no argument list or environment. What it
// prints of the value is redacted before the terminal shows it, as written and as base64 (HUMAN-2's ur bash). Cancel
// runs nothing.
func TestE2eUserHuman5(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-5")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "HUMAN-5", "dana-human5", func(ctx context.Context, t testing.TB, dana *userHumanRoom) {
		system := dana.room.system
		declined := dana.harness.cli.converse(ctx, []userFlAnswer{{question: "Run in your enclave, where your agents work:", until: userHumanRoomConfirm, reply: "n"}}, "bash", "--enclave", "echo thistle-$((40+2))")
		if declined.err == nil || strings.Contains(declined.output, "thistle-42") || len(system.privates()) != 0 {
			t.Fatalf("a command Dana declined: %v, %d ran\n%s", declined.err, len(system.privates()), declined.output)
		}
		confirmed := dana.harness.cli.converse(ctx, []userFlAnswer{{question: "Run in your enclave, where your agents work:", until: userHumanRoomConfirm, reply: "y"}}, "bash", "--enclave", "echo thistle-$((40+2))")
		if confirmed.err != nil || !strings.Contains(confirmed.output, "Run in your enclave, where your agents work:") || !strings.Contains(confirmed.output, "thistle-42") {
			t.Fatalf("a command Dana confirmed: %v\n%s", confirmed.err, confirmed.output)
		}
		dana.requireRan(t, 0, "echo thistle", "")
		dana.dialog.requireNone(t)

		const password = "synthetic-orchard-27-gate"
		dana.values["the database password"] = password
		gates := t.TempDir()
		dana.program(t, "psql", fmt.Sprintf(userHumanPsql, gates))
		userRestoreWriteFile(t, gates, "psql.sum", userHumanSha256(password))
		const query = `PGPASSWORD="$(cat ⟦ask:password:Database⟧)" psql -h db -c "select 1"`
		asked := dana.start(ctx, nil, "bash", "--enclave", query)
		shown := dana.requireDialog(ctx, t, 1, "ur bash", query, "password", "Database")
		stock.outage(ctx, t, dana.dana, func() { dana.dialog.submit(t, shown, userHumanUse{}, password) })
		userRecoveryWait(ctx, t, "the database client in build1", func() (bool, error) {
			_, err := os.Stat(filepath.Join(gates, "psql.log"))
			return err == nil, nil
		})
		ran := dana.requireRan(t, 1, "psql -h db", password)
		// ur hands the value over on the descriptor alone. PGPASSWORD in psql's own environment is Dana's command's doing
		if slices.ContainsFunc(ran.env, func(variable string) bool { return strings.Contains(variable, password) }) {
			t.Error("the environment the command was started with holds the password")
		}
		if line, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(ran.process), "cmdline")); err != nil || strings.Contains(string(line), password) {
			t.Errorf("the command's argument list holds the password, or cannot be read: %v", err)
		}
		// the agents' container, whose commands see its files, holds it in none of them
		if found, err := dana.room.exec(ctx, nil, "/bin/sh", "-c", "grep -rl "+password+" . || true"); err != nil || strings.TrimSpace(found) != "" {
			t.Errorf("an agent's command found the password in the container: %q, %v", found, err)
		}
		userRestoreWriteFile(t, gates, "psql.go", "")
		if answer := <-asked; answer.err != nil || strings.TrimSpace(answer.output) != "1 row" {
			t.Fatalf("ur bash --enclave ended with %v\n%s", answer.err, answer.output)
		}

		const token = "synthetic-harbor-token-91"
		dana.values["the echoed token"] = token
		dana.values["the echoed token's base64"] = base64.StdEncoding.EncodeToString([]byte(token))
		const echo = `cat ⟦ask:token:Registry⟧; echo; base64 -w0 <⟦ask:token:Registry⟧; echo; echo done`
		asked = dana.start(ctx, nil, "bash", "--enclave", echo)
		dana.dialog.submit(t, dana.requireDialog(ctx, t, 2, "ur bash", echo, "token", "Registry"), userHumanUse{}, token)
		answer := <-asked
		lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(answer.output, "\r", "")), "\n")
		if answer.err != nil || len(lines) != 3 || lines[2] != "done" || strings.Contains(answer.output, token) ||
			strings.Contains(answer.output, dana.values["the echoed token's base64"]) || !strings.HasPrefix(lines[0], userHumanRoomMarker) || !strings.HasPrefix(lines[1], userHumanRoomMarker) {
			t.Fatalf("the echoes of the token print %v\n%q", answer.err, answer.output)
		}
		dana.requireRan(t, 2, "base64 -w0", token)

		asked = dana.start(ctx, nil, "bash", "--enclave", echo)
		dana.dialog.cancel(t, dana.requireDialog(ctx, t, 3, "ur bash", echo, "token", "Registry"))
		if answer := <-asked; answer.err == nil || !strings.Contains(answer.output, "declined") || len(system.privates()) != 3 {
			t.Fatalf("a dialog Dana cancelled: %v, %d ran\n%s", answer.err, len(system.privates()), answer.output)
		}
		stock.pass()
	})
}

// The SHA-256 of value in hex, which build1's programs check one by.
func userHumanSha256(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Opens Dana's recorded Claude Code session with ur's relay in it. The end is the caller's.
func (self *userHumanRoom) openSession(ctx context.Context, t testing.TB, sessionId string, prompt string) (*sidecar.RunFile, *mcpclient.ClientSession) {
	t.Helper()
	self.harness.install(ctx, t)
	self.harness.writeTranscript(t, sessionId, "Working on it.")
	self.harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	self.harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": prompt})
	relay := self.harness.openRelay(ctx, t)
	t.Cleanup(func() { relay.Close() })
	return self.harness.run(ctx, t, sessionId), relay
}

// Reads the session's run on the phone and answers its tool call's input and output as recorded.
func (self *userHumanRoom) recorded(ctx context.Context, t testing.TB, run *sidecar.RunFile, toolUseId string) (string, string) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.phoneRecord); err != nil {
		t.Fatalf("publish the session's record: %v", err)
	}
	reader := self.phoneRecord.Reader()
	if err := reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the session's record: %v", err)
	}
	for _, entry := range reader.Entries(self.vaultId) {
		if runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId()); err != nil || runId != run.RunId || entry.Kind() != sidecar.RecordKindToolCall {
			continue
		}
		body := &protocol.ToolCallBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		if body.GetToolUseId() == toolUseId {
			return string(body.GetInput()), string(body.GetOutput())
		}
	}
	t.Fatalf("the run %s records no call %s", run.RunId, toolUseId)
	return "", ""
}

// An attached agent's enclave_exec takes a stand-in as ur bash does: the dialog names the agent, the value goes to
// build1 alone, and the agent reads the redacted output.
func TestE2eUserHuman5EnclaveExec(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-5")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "HUMAN-5", "dana-human5x", func(ctx context.Context, t testing.TB, dana *userHumanRoom) {
		const token, command = "synthetic-lantern-token-58", `cat ⟦ask:token:Registry⟧; echo; echo logged in`
		dana.values["the registry token"] = token
		_, relay := dana.openSession(ctx, t, "dana-registry-session", "Log in to my registry.")
		type called struct {
			result *mcpclient.CallToolResult
			err    error
		}
		call := func(command string) <-chan called {
			done := make(chan called, 1)
			go func() {
				result, err := relay.CallTool(ctx, &mcpclient.CallToolParams{Name: "enclave_exec", Arguments: map[string]any{"enclave": userHumanRoomName, "command": command}})
				done <- called{result: result, err: err}
			}()
			return done
		}
		answered := call(command)
		shown := dana.requireDialog(ctx, t, 0, "enclave_exec", command, "token", "Registry")
		if shown.Agent != "claude" {
			t.Errorf("the dialog names %q as the asker", shown.Agent)
		}
		stock.outage(ctx, t, dana.dana, func() { dana.dialog.submit(t, shown, userHumanUse{}, token) })
		answer := <-answered
		if answer.err != nil || answer.result.IsError {
			t.Fatalf("enclave_exec with a stand-in: %v, %s", answer.err, userHumanRoomJson(t, answer.result))
		}
		text := userHumanRoomJson(t, answer.result)
		if strings.Contains(text, token) || !strings.Contains(text, "logged in") || !strings.Contains(text, userHumanRoomMarker) {
			t.Errorf("the agent reads %s", text)
		}
		dana.requireRan(t, 0, "echo logged in", token)

		answered = call(command)
		dana.dialog.cancel(t, dana.requireDialog(ctx, t, 1, "enclave_exec", command, "token", "Registry"))
		if answer := <-answered; answer.err == nil && !answer.result.IsError || len(dana.room.system.privates()) != 1 {
			t.Fatalf("a dialog Dana cancelled answered %s", userHumanRoomJson(t, answer.result))
		}
		stock.pass()
	})
}

// A value as a method's JSON.
func userHumanRoomJson(t testing.TB, value any) string {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// The npm of build1's image. It knows its registry's code by its hash alone, so no file of its own holds one.
const userHumanRoomNpm = `#!/bin/sh
for otp in "$@"; do :; done
[ "$(printf %%s "$otp" | sha256sum | cut -d' ' -f1)" = "$(cat %[1]q/npm.sum)" ] || { echo "npm error code EOTP"; exit 1; }
echo "+ demo-package@1.0.0 with $otp"
`

// HUMAN-6: Sam's recorded Claude Code session publishes from build1 through ur bash --enclave in its own shell. The dialog opens on the
// device the session runs on and names the session's agent, the code goes to build1 alone, and the shell's output, the
// transcript and the record hold the stand-in and a marker. A cancelled one publishes nothing.
func TestE2eUserHuman6(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-6")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "HUMAN-6", "sam-human6", func(ctx context.Context, t testing.TB, sam *userHumanRoom) {
		const sessionId, code = "sam-publish-session", "synthetic-otp-402719"
		const inside = `npm publish --otp "$(cat ⟦ask:code:npm one-time code⟧)"`
		const command = `ur bash --enclave '` + inside + `'`
		sam.values["the npm one-time code"] = code
		gates := t.TempDir()
		sam.program(t, "npm", fmt.Sprintf(userHumanRoomNpm, gates))
		userRestoreWriteFile(t, gates, "npm.sum", userHumanSha256(code))
		run, _ := sam.openSession(ctx, t, sessionId, "Publish my package to npm.")
		// the session's own shell, whose output Claude Code reads: no terminal is there for a dialog to open in
		shell := func(toolUseId string) (map[string]any, <-chan *userFlTerminal) {
			tool := map[string]any{"tool_name": "Bash", "tool_use_id": toolUseId, "tool_input": map[string]any{"command": command}}
			sam.harness.hook(ctx, t, sessionId, "PreToolUse", tool)
			cmd := sam.harness.cli.command(ctx, "/bin/sh", "-c", command)
			cmd.Dir = sam.harness.project
			cmd.Env = append(cmd.Env[:len(cmd.Env):len(cmd.Env)], "PATH="+filepath.Dir(sam.harness.cli.executable)+":/usr/bin:/bin")
			done := make(chan *userFlTerminal, 1)
			go func() {
				output, err := cmd.CombinedOutput()
				done <- &userFlTerminal{output: string(output), err: err}
			}()
			return tool, done
		}
		tool, printed := shell("toolu_npm_publish")
		shown := sam.requireDialog(ctx, t, 0, "enclave_exec", inside, "code", "npm one-time code")
		if shown.Agent != "claude" {
			t.Errorf("the dialog names %q as the asker", shown.Agent)
		}
		if field := shown.Fields.Get(0); field.CanSave || field.CanUseForRun {
			t.Errorf("the dialog offers to keep a one-time code: %+v", field)
		}
		stock.outage(ctx, t, sam.dana, func() { sam.dialog.submit(t, shown, userHumanUse{}, code) })
		answer := <-printed
		if answer.err != nil || !strings.HasPrefix(answer.output, "+ demo-package@1.0.0 with "+userHumanRoomMarker) || strings.Contains(answer.output, code) {
			t.Fatalf("the session's shell shows %v\n%q", answer.err, answer.output)
		}
		sam.requireRan(t, 0, "npm publish --otp", code)
		tool["tool_response"] = answer.output
		sam.harness.hook(ctx, t, sessionId, "PostToolUse", tool)
		sam.harness.writeTranscript(t, sessionId, "I ran "+command+" and it printed "+answer.output)

		_, printed = shell("toolu_npm_again")
		sam.dialog.cancel(t, sam.requireDialog(ctx, t, 1, "enclave_exec", inside, "code", "npm one-time code"))
		if answer := <-printed; answer.err == nil || !strings.Contains(answer.output, "declined") || len(sam.room.system.privates()) != 1 {
			t.Fatalf("a dialog Sam cancelled: %v, %d ran\n%s", answer.err, len(sam.room.system.privates()), answer.output)
		}
		sam.harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		if input, output := sam.recorded(ctx, t, run, "toolu_npm_publish"); !strings.Contains(input, "⟦ask:code:npm one-time code⟧") ||
			strings.Contains(input+output, code) || !strings.Contains(output, "demo-package@1.0.0") {
			t.Errorf("the record holds %q and %q", input, output)
		}
		if transcript, err := os.ReadFile(sam.harness.transcriptPath(sessionId)); err != nil || strings.Contains(string(transcript), code) {
			t.Errorf("Claude Code's transcript holds the code: %v", err)
		}
		stock.pass()
	})
}
