//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HUMAN-1 to HUMAN-4 in build1: an agent of Dana's own Harness writes a stand-in in a command of her enclave. The agent
// runs on her phone, which is where she is, and reaches build1 by ssh_exec, so the dialog opens on the phone (QD-2000;
// DESIGN-COMPUTE 37.16). The specs say bash: an agent that runs in build1 itself has no person at its device, and its
// bash refuses a stand-in.
package sidecare2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Opens an agent on Dana's phone whose model the room's release lists.
func (self *userHumanRoom) newAgent(ctx context.Context, t testing.TB, name string, tools []string, turns []*computetest.ScriptedTurn) *userHumanAgent {
	t.Helper()
	if self.dana.harness == nil {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: userEncWideModels()})
		if err != nil {
			t.Fatal(err)
		}
		if err := self.dana.phone.app.Core().SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		self.dana.workspace = t.TempDir()
		view, err := self.dana.phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, self.dana.workspace))
		if err != nil {
			t.Fatal(err)
		}
		self.dana.model, self.dana.modelName, self.dana.harness = model, computetest.ScriptedModelDefaultName, view
	}
	return self.dana.newAgent(ctx, t, name, tools, turns)
}

// ssh_exec's arguments for command in build1.
func userHumanRoomCall(t testing.TB, command string) string {
	t.Helper()
	encoded, err := json.Marshal(map[string]string{"host": userHumanRoomName, "command": command})
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// What the model was told of each call's own answer.
func userHumanRoomAnswers(t testing.TB, call *computetest.ScriptedCall) map[string]string {
	t.Helper()
	answers := map[string]string{}
	for _, message := range call.Request.Messages {
		if message.Role == sidecar.InferRoleTool {
			answers[message.ToolCallId] = message.Text()
		}
	}
	return answers
}

// The docker of build1's image. Its login takes the password from its input alone.
const userHumanDocker = `#!/bin/sh
printf '%%s\n' "$*" >>%[1]q/docker.log
[ "$1" = login ] || { echo "$1 done"; exit 0; }
[ "$(sha256sum | cut -d' ' -f1)" = "$(cat %[1]q/docker.sum)" ] || { echo "Error response from daemon: unauthorized" >&2; exit 1; }
echo "Login Succeeded"
`

// Puts docker in build1, whose registry takes password.
func (self *userHumanRoom) docker(t testing.TB, password string) {
	t.Helper()
	self.values["the registry password"] = password
	gates := t.TempDir()
	self.program(t, "docker", fmt.Sprintf(userHumanDocker, gates))
	userRestoreWriteFile(t, gates, "docker.sum", userHumanSha256(password))
}

const (
	userHumanRoomStandIn = "⟦ask:password:Registry⟧"
	userHumanRoomLogin   = "docker login registry.example --username dana --password-stdin < " + userHumanRoomStandIn
)

// The agent logs in to a registry from build1: its call is parked and it goes on, Dana's phone shows whose command it is
// and where the password goes, her Submit with her face is the call's one approval, and build1's docker reads the
// password from its input. The model, the app and the record hold the stand-in.
func TestE2eUserHuman1(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-1")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "dana-human1", func(ctx context.Context, t testing.TB, dana *userHumanRoom) {
		const password, note = "synthetic-registry-word-63", "Ask Dana about the image tags.\n"
		dana.docker(t, password)
		notes, err := json.Marshal(map[string]string{"path": "notes.txt", "content": note})
		if err != nil {
			t.Fatal(err)
		}
		agent := dana.newAgent(ctx, t, "build-helper", []string{"ssh_exec", "write"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Log in to my registry"}, "login", "ssh_exec", userHumanRoomCall(t, userHumanRoomLogin)),
			userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "login"}, "notes", "write", string(notes)),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "notes"}, "I wrote my notes and wait for the login."),
			userHumanTextTurn(&computetest.ScriptedMatch{UserText: "Your call login"}, "The registry took the login."),
		})
		if err := agent.view.Prompt(agent.agentId, "Log in to my registry."); err != nil {
			t.Fatal(err)
		}
		shown := dana.requireDialog(ctx, t, 0, "ssh_exec", userHumanRoomLogin, "password", "Registry")
		if shown.Agent != agent.agentId || shown.AgentName != "build-helper" || shown.Task != "Log in to my registry" || shown.PendingCount != 1 {
			t.Errorf("the dialog says %q (%s) asks for the task %q, %d waiting", shown.AgentName, shown.Agent, shown.Task, shown.PendingCount)
		}
		if field := shown.Fields.Get(0); field.CanUseForRun || !field.CanSave {
			t.Errorf("the dialog of a run that read the enclave's output offers %+v", field)
		}
		calls := agent.awaitCalls(ctx, t, 3)
		if answer := userHumanLastMessage(t, calls[1]); !strings.Contains(answer, "your private input") || !strings.Contains(answer, "This hasn't happened yet") {
			t.Fatalf("the parked call told the agent %s", answer)
		}
		if written, err := os.ReadFile(filepath.Join(userHumanWorkspace(t, dana.dana.workspace), "notes.txt")); err != nil || string(written) != note {
			t.Fatalf("the agent did not go on with its other work while the call waited: %q, %v", written, err)
		}
		if parked := agent.parked(t, "login"); len(parked) != 1 || parked[0].Parked.Row != "K-100" {
			t.Fatalf("the waiting call: %+v", parked)
		}

		stock.outage(ctx, t, dana.dana, func() {
			if still := dana.dialog.await(ctx, t); still.Version != shown.Version || len(dana.room.system.privates()) != 0 {
				t.Fatalf("the waiting dialog moved without Dana: %+v", still)
			}
		})
		asked := dana.dana.person.askedCount()
		dana.dialog.submit(t, shown, userHumanUse{}, password)
		if outcome := agent.awaitResumed(ctx, t, "login"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the answered call ended %q: %s", outcome, userHumanLastMessage(t, agent.awaitCalls(ctx, t, 4)[3]))
		}
		calls = agent.awaitCalls(ctx, t, 4)
		if answer := userHumanLastMessage(t, calls[3]); !strings.Contains(answer, "Login Succeeded") {
			t.Fatalf("the login told the agent %s", answer)
		}
		// her face is the one approval: no other card asks for the same command
		if again := dana.dana.person.askedCount() - asked; again != 1 {
			t.Errorf("Dana's presence was asked for %d times", again)
		}
		for _, line := range agent.events() {
			if strings.Contains(line, `"type":"approval`) {
				t.Errorf("the approved command asked for another approval: %s", line)
			}
		}
		dana.requireRan(t, 0, "--password-stdin < /dev/fd/3", password)
		dana.dialog.requireNone(t)

		if shown := strings.Join(agent.events(), "\n"); !strings.Contains(shown, userHumanRoomStandIn) || strings.Contains(shown, password) {
			t.Errorf("the app's view of the call:\n%s", shown)
		}
		agent.requireHumanInput(t, "login", sidecar.HarnessHumanInputAnswered, sidecar.HarnessHumanFilledTyped)
		text, inputs := dana.dana.recorded(ctx, t, agent)
		if !strings.Contains(text, userHumanRoomStandIn) || strings.Contains(text, password) || len(inputs) != 1 || inputs[0].CallId != "login" ||
			inputs[0].ToolName != "ssh_exec" || inputs[0].DeviceId != dana.dana.phone.app.Core().Identity().SidecarId || !inputs[0].Tainted {
			t.Errorf("the record keeps %d stand-ins:\n%s", len(inputs), text)
		}
		dana.dana.captureAgent(t, agent)
		stock.pass()
	})
}

// Commands that print the token they were given: as written and in base64 it reaches the model as a marker, and
// reversed, a form the redactor does not decode, as it was printed.
func TestE2eUserHuman2(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-2")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "dana-human2", func(ctx context.Context, t testing.TB, dana *userHumanRoom) {
		const token = "synthetic-copper-token-3817"
		dana.values["the registry token"] = token
		dana.values["the registry token's base64"] = base64.StdEncoding.EncodeToString([]byte(token))
		dana.program(t, "reversed", "#!/bin/sh\nawk '{ s = \"\"; for (i = length($0); i > 0; i--) s = s substr($0, i, 1); print s }'\n")
		echoes := []struct {
			id      string
			command string
			reads   string
		}{
			{id: "plain", command: "cat ⟦ask:token:Registry⟧"},
			{id: "encoded", command: "base64 -w0 < ⟦ask:token:Registry⟧"},
			{id: "backwards", command: "reversed < ⟦ask:token:Registry⟧", reads: userHumanReversed(token)},
		}
		turns := []*computetest.ScriptedTurn{}
		match := &computetest.ScriptedMatch{UserText: "Check my registry token"}
		for _, echo := range echoes {
			turns = append(turns, userHumanToolTurn(match, echo.id, "ssh_exec", userHumanRoomCall(t, echo.command)),
				userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: echo.id}, "I wait for Dana."))
			match = &computetest.ScriptedMatch{UserText: "Your call " + echo.id}
		}
		agent := dana.newAgent(ctx, t, "token-checker", []string{"ssh_exec"}, append(turns, userHumanTextTurn(match, "I checked it.")))
		if err := agent.view.Prompt(agent.agentId, "Check my registry token."); err != nil {
			t.Fatal(err)
		}
		for index, echo := range echoes {
			shown := dana.requireDialog(ctx, t, index, "ssh_exec", echo.command, "token", "Registry")
			agent.awaitCalls(ctx, t, 2*index+2)
			submit := func() { dana.dialog.submit(t, shown, userHumanUse{}, token) }
			if index == 0 {
				stock.outage(ctx, t, dana.dana, func() {
					if still := dana.dialog.await(ctx, t); still.Version != shown.Version {
						t.Fatalf("the waiting dialog moved without Dana: %+v", still)
					}
				})
			}
			submit()
			if outcome := agent.awaitResumed(ctx, t, echo.id); outcome != sidecar.HarnessParkedRan {
				t.Fatalf("%s ended %q", echo.id, outcome)
			}
			answer := userHumanLastMessage(t, agent.awaitCalls(ctx, t, 2*index+3)[2*index+2])
			if echo.reads != "" {
				if !strings.Contains(answer, echo.reads) {
					t.Errorf("%s did not reach the model as build1 printed it: %s", echo.id, answer)
				}
			} else if !strings.Contains(answer, "[REDACTED:redact:") {
				t.Errorf("%s reached the model without the run's marker: %s", echo.id, answer)
			}
			dana.requireRan(t, index, "/dev/fd/3", token)
		}
		text, inputs := dana.dana.recorded(ctx, t, agent)
		if len(inputs) != len(echoes) || strings.Count(text, "[REDACTED:redact:") < 2 {
			t.Errorf("the record keeps %d stand-ins:\n%s", len(inputs), text)
		}
		dana.dana.captureAgent(t, agent)
		if listed := userHumanRedactions(t, dana.dana); len(listed.Entries) != 0 {
			t.Errorf("a value for one call is on Dana's own list: %+v", listed.Entries)
		}
		stock.pass()
	})
}

// Sam cancels the login twice and approves the push between: only the cancelled call fails, build1 runs nothing for it,
// the third ask is refused with no dialog, and the run goes on to its end.
func TestE2eUserHuman3(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-3")
	t.Cleanup(func() { stock.report(t) })
	const task = "Push my image to the registry"
	runUserHumanRoom(t, "sam-human3", func(ctx context.Context, t testing.TB, sam *userHumanRoom) {
		const token, push = "synthetic-push-token-2094", "docker push registry.example/demo:1 < ⟦ask:token:Push token⟧"
		sam.docker(t, "synthetic-unused-word")
		sam.values["the push token"] = token
		// holds the agent's second call until the first one's dialog is open, so the dialogs wait in that order
		second := userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "login-1"}, "push", "ssh_exec", userHumanRoomCall(t, push))
		second.Stall = computetest.NewScriptedStall(0)
		login := userHumanRoomCall(t, userHumanRoomLogin)
		agent := sam.newAgent(ctx, t, "build-helper", []string{"ssh_exec", "write"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: task}, "login-1", "ssh_exec", login),
			second,
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "push"}, "I wait for both."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login-1"}, "login-2", "ssh_exec", login),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "login-2"}, "I asked once more."),
			userHumanTextTurn(&computetest.ScriptedMatch{UserText: "Your call push"}, "The push is done."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login-2"}, "login-3", "ssh_exec", login),
			userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "login-3"}, "notes", "write", `{"path":"notes.txt","content":"No login."}`),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "notes"}, "Sam declined the login, so I wrote that down."),
		})
		if err := agent.view.Prompt(agent.agentId, task+"."); err != nil {
			t.Fatal(err)
		}
		sam.requireDialog(ctx, t, 0, "ssh_exec", userHumanRoomLogin, "password", "Registry")
		second.Stall.Release()
		agent.awaitCalls(ctx, t, 3)
		shown := sam.dialog.awaitCount(ctx, t, 2)
		requireUserHumanLabel(t, shown, "Registry")
		stock.outage(ctx, t, sam.dana, func() {
			if still := sam.dialog.await(ctx, t); still.Version != shown.Version {
				t.Fatalf("the waiting dialog moved without Sam: %+v", still)
			}
		})
		sam.dialog.cancel(t, shown)
		if outcome := agent.awaitResumed(ctx, t, "login-1"); outcome != sidecar.HarnessParkedDenied {
			t.Fatalf("the cancelled call ended %q", outcome)
		}
		calls := agent.awaitCalls(ctx, t, 5)
		if answer := userHumanLastMessage(t, calls[3]); !strings.Contains(answer, "Your call login-1") || !strings.Contains(answer, "declined") {
			t.Fatalf("the cancelled call told the agent %s", answer)
		}
		if parked := agent.parked(t, "push"); len(parked) != 1 {
			t.Fatalf("Cancel ended another call: %+v", parked)
		}
		shown = sam.dialog.awaitCount(ctx, t, 2)
		requireUserHumanLabel(t, shown, "Push token")
		sam.dialog.submit(t, shown, userHumanUse{}, token)
		if outcome := agent.awaitResumed(ctx, t, "push"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the call Sam approved ended %q", outcome)
		}
		agent.awaitCalls(ctx, t, 6)
		sam.requireRan(t, 0, "docker push registry.example/demo:1", token)

		shown = sam.dialog.await(ctx, t)
		requireUserHumanLabel(t, shown, "Registry")
		sam.dialog.cancel(t, shown)
		if outcome := agent.awaitResumed(ctx, t, "login-2"); outcome != sidecar.HarnessParkedDenied {
			t.Fatalf("the second cancelled call ended %q", outcome)
		}
		calls = agent.awaitCalls(ctx, t, 9)
		if third := userHumanTold(t, calls, "login-3"); !strings.Contains(third, "declined twice") || len(agent.parked(t, "login-3")) != 0 {
			t.Fatalf("the third ask told the agent %s and waited %d times", third, len(agent.parked(t, "login-3")))
		}
		sam.dialog.requireNone(t)
		if ran := sam.room.system.privates(); len(ran) != 1 {
			t.Fatalf("build1 ran %d private commands, want the push alone", len(ran))
		}
		if written, err := os.ReadFile(filepath.Join(userHumanWorkspace(t, sam.dana.workspace), "notes.txt")); err != nil || string(written) != "No login." {
			t.Fatalf("the run did not go on after its call was declined: %q, %v", written, err)
		}
		text, inputs := sam.dana.recorded(ctx, t, agent)
		ended := []string{}
		for _, input := range inputs {
			ended = append(ended, input.CallId+" "+string(input.State))
		}
		if strings.Join(ended, ", ") != "login-1 declined, push answered, login-2 declined" || !strings.Contains(text, "Your call login-2") {
			t.Fatalf("the record keeps %q", ended)
		}
		sam.dana.captureAgent(t, agent)
		stock.pass()
	})
}

// A run that read an enclave's output is asked for each push, and its dialog offers no reuse for the run. A value Dana
// saves is bound to build1, a later run's calls each confirm it on her phone, and erasing it ends that.
func TestE2eUserHuman4(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-4")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "dana-human4", func(ctx context.Context, t testing.TB, dana *userHumanRoom) {
		const password = "synthetic-registry-word-4471"
		dana.docker(t, password)
		const asked = "docker login registry.example --username dana --password-stdin < ⟦ask:password:registry⟧"
		const saved = "docker login registry.example --username dana --password-stdin < ⟦secret:registry⟧"
		ran := 0
		// Plays one run that makes command count times, each answered by submit, then ends it.
		run := func(name, command string, count int, submit func(index int)) {
			t.Helper()
			turns := []*computetest.ScriptedTurn{}
			match := &computetest.ScriptedMatch{UserText: "Log in to my registry"}
			ids := []string{}
			for index := range count {
				id := fmt.Sprintf("%s-%d", name, index)
				ids = append(ids, id)
				turns = append(turns, userHumanToolTurn(match, id, "ssh_exec", userHumanRoomCall(t, command)),
					userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: id}, "I wait for Dana."))
				match = &computetest.ScriptedMatch{UserText: "Your call " + id}
			}
			agent := dana.newAgent(ctx, t, name, []string{"ssh_exec"}, append(turns, userHumanTextTurn(match, "All done.")))
			if err := agent.view.Prompt(agent.agentId, "Log in to my registry."); err != nil {
				t.Fatal(err)
			}
			for index, id := range ids {
				dana.dialog.await(ctx, t)
				agent.awaitCalls(ctx, t, 2*index+2)
				submit(index)
				if outcome := agent.awaitResumed(ctx, t, id); outcome != sidecar.HarnessParkedRan {
					t.Fatalf("%s ended %q", id, outcome)
				}
				answer := userHumanLastMessage(t, agent.awaitCalls(ctx, t, 2*index+3)[2*index+2])
				if !strings.Contains(answer, "Login Succeeded") {
					t.Fatalf("%s told the agent %s", id, answer)
				}
				dana.requireRan(t, ran, "--password-stdin < /dev/fd/3", password)
				ran += 1
			}
			dana.dialog.requireNone(t)
			dana.dana.captureAgent(t, agent)
			if err := agent.view.Close(agent.agentId); err != nil {
				t.Fatal(err)
			}
		}
		run("first", asked, 2, func(index int) {
			shown := dana.requireDialog(ctx, t, ran, "ssh_exec", asked, "password", "registry")
			if field := shown.Fields.Get(0); field.CanUseForRun || !field.CanSave {
				t.Fatalf("the dialog offers %+v", field)
			}
			if index == 0 {
				dana.dialog.requireRefused(t, shown, userHumanUse{run: true}, password)
				stock.outage(ctx, t, dana.dana, func() {
					if still := dana.dialog.await(ctx, t); still.Version != shown.Version {
						t.Fatalf("the waiting dialog moved without Dana: %+v", still)
					}
				})
			}
			dana.dialog.submit(t, shown, userHumanUse{save: index == 1}, password)
		})
		kept := dana.dana.savedSecrets(t)
		if len(kept) != 1 || kept[0].Name != "registry" || kept[0].Kind != "password" || kept[0].Destination.Origin != userHumanRoomName ||
			kept[0].Destination.EnclaveId == (sidecar.Id{}) || kept[0].Destination.IncarnationId == (sidecar.Id{}) {
			t.Fatalf("the saved secrets Settings lists: %+v", kept)
		}
		if listed := userHumanRedactions(t, dana.dana); len(listed.Entries) != 1 || listed.Entries[0].State != sidecar.RedactionStateRedact {
			t.Fatalf("the saved value is not on Dana's list as redact: %+v", listed.Entries)
		}
		run("second", saved, 2, func(int) {
			shown := dana.dialog.await(ctx, t)
			if shown.Fields.Len() != 1 || !shown.Fields.Get(0).Saved || shown.Fields.Get(0).Label != "registry" || shown.Destination != userHumanRoomName {
				t.Fatalf("the confirmation shows %+v of %+v", shown, shown.Fields.Get(0))
			}
			dana.dialog.submit(t, shown, userHumanUse{}, "")
		})
		shown, err := json.Marshal(dana.dana.savedSecrets(t)[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := dana.dana.phone.app.Redactions().EraseSavedSecret(string(shown)); err != nil {
			t.Fatalf("erase the saved secret: %v", err)
		}
		agent := dana.newAgent(ctx, t, "third", []string{"ssh_exec"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Log in to my registry"}, "erased", "ssh_exec", userHumanRoomCall(t, saved)),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "erased"}, "It is gone."),
		})
		if err := agent.view.Prompt(agent.agentId, "Log in to my registry."); err != nil {
			t.Fatal(err)
		}
		if answer := userHumanRoomAnswers(t, agent.awaitCalls(ctx, t, 2)[1])["erased"]; strings.Contains(answer, "Login Succeeded") ||
			!strings.Contains(answer, sidecar.ErrHumanInputUnavailable.Error()) || len(dana.room.system.privates()) != ran {
			t.Fatalf("an erased secret told the agent %q, %d ran", answer, len(dana.room.system.privates()))
		}
		dana.dialog.requireNone(t)
		dana.dana.captureAgent(t, agent)
		stock.pass()
	})
}

// The release program of build1's image, whose log is careless: it prints each value it was given in every form of
// userHumanLogForms, a form to a line.
const userHumanRelease = `#!/bin/sh
hexed() { od -An -v -tx1 | tr -d ' \n'; }
one=$(cat "$1") two=$(cat "$2") three=$(cat "$3") four=$(cat "$4")
for form in basic hex percent unicode html wide nested; do
  line="login ok"
  for value in "$one" "$two" "$three" "$four"; do
    case $form in
    basic) text=$(printf 'dana:%s' "$value" | base64 -w0) ;;
    hex) text=$(printf %s "$value" | hexed) ;;
    percent) text=$(printf %s "$value" | hexed | tr a-f A-F | sed 's/../%&/g') ;;
    unicode) text=$(printf %s "$value" | hexed | sed 's/../\\u00&/g') ;;
    html) text=$(printf %s "$value" | hexed | sed 's/../\&#x&;/g') ;;
    wide) text=$(printf %s "$value" | sed 's/./&\x00/g' | base64 -w0) ;;
    nested) text=$(printf %s "$value" | hexed | base64 -w0) ;;
    esac
    line="$line field=$text;"
  done
  printf '%s\n' "$line"
done
`

// The audit for the tools that reach build1: Dana answers one dialog of an agent's ssh_exec, one of her own ur bash and
// one of an attached session's enclave_exec with a value of every kind, a careless program there prints them back in
// every form the redactor decodes, and no model call, event, terminal, tool result, log line or record entry, nor
// anything URnetwork stores or serves, holds one.
func TestE2eUserHuman10Enclave(t *testing.T) {
	stock := readUserHumanStock(t, "HUMAN-10")
	t.Cleanup(func() { stock.report(t) })
	runUserHumanRoom(t, "dana-human10", func(ctx context.Context, t testing.TB, dana *userHumanRoom) {
		const command = "ship-image ⟦ask:password:Registry⟧ ⟦ask:token:Push token⟧ ⟦ask:code:One-time code⟧ ⟦ask:text:Release name⟧"
		privacy, typed := dana.dana.privacy, map[string]string{}
		for label, kind := range map[string]string{"Registry": "password", "Push token": "token", "One-time code": "code", "Release name": "text"} {
			typed[label] = privacy.CanaryText("typed " + kind)
			userHumanSeek(t, privacy, label, typed[label])
		}
		dana.program(t, "ship-image", userHumanRelease)
		// Dana answers tool's dialog, each field by its label.
		submit := func(tool string, before int) {
			t.Helper()
			shown := dana.dialog.await(ctx, t)
			if shown.Tool != tool || shown.Call != command || shown.Fields.Len() != len(typed) || len(dana.room.system.privates()) != before {
				t.Fatalf("the dialog of %s shows %+v, %d ran before it", tool, shown, len(dana.room.system.privates()))
			}
			input := sdk.NewSidecarPrivateInputs()
			defer input.Close()
			for index := range shown.Fields.Len() {
				if err := input.Add([]byte(typed[shown.Fields.Get(index).Label]), false, false); err != nil {
					t.Fatal(err)
				}
			}
			if err := dana.dialog.view.Submit(shown.Version, input); err != nil {
				t.Fatalf("submit the %d private fields of %s: %v", shown.Fields.Len(), tool, err)
			}
		}
		// What tool answered holds a marker for every value in every form.
		requireMarked := func(tool, answer string, before int) {
			t.Helper()
			if marked := strings.Count(answer, userHumanRoomMarker); marked < len(userHumanLogForms)*len(typed) {
				t.Errorf("%s answered with %d markers, want one for each of %d values in %d forms:\n%s", tool, marked, len(typed), len(userHumanLogForms), answer)
			}
			dana.requireRan(t, before, "ship-image /dev/fd/3 /dev/fd/4 /dev/fd/5 /dev/fd/6", typed["Registry"])
			privacy.Add(sidecartest.PrivacyClassMcp, "what "+tool+" answered", []byte(answer))
		}

		agent := dana.newAgent(ctx, t, "release-helper", []string{"ssh_exec"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Release the image"}, "release", "ssh_exec", userHumanRoomCall(t, command)),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "release"}, "I wait for Dana."),
			userHumanTextTurn(&computetest.ScriptedMatch{UserText: "Your call release"}, "The release is out."),
		})
		if err := agent.view.Prompt(agent.agentId, "Release the image."); err != nil {
			t.Fatal(err)
		}
		waiting := dana.dialog.await(ctx, t)
		agent.awaitCalls(ctx, t, 2)
		stock.outage(ctx, t, dana.dana, func() {
			if still := dana.dialog.await(ctx, t); still.Version != waiting.Version {
				t.Fatalf("the waiting dialog moved without Dana: %+v", still)
			}
		})
		submit("ssh_exec", 0)
		if outcome := agent.awaitResumed(ctx, t, "release"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the approved release ended %q", outcome)
		}
		requireMarked("ssh_exec", userHumanLastMessage(t, agent.awaitCalls(ctx, t, 3)[2]), 0)

		typedAtTerminal := dana.start(ctx, nil, "bash", command)
		submit("ur bash", 1)
		terminal := <-typedAtTerminal
		if terminal.err != nil {
			t.Fatalf("ur bash ended with %v\n%s", terminal.err, terminal.output)
		}
		requireMarked("ur bash", terminal.output, 1)

		_, relay := dana.openSession(ctx, t, "dana-release-session", "Release the image.")
		type called struct {
			result *mcpclient.CallToolResult
			err    error
		}
		answered := make(chan called, 1)
		go func() {
			result, err := relay.CallTool(ctx, &mcpclient.CallToolParams{Name: "enclave_exec", Arguments: map[string]any{"enclave": userHumanRoomName, "command": command}})
			answered <- called{result: result, err: err}
		}()
		submit("enclave_exec", 2)
		attached := <-answered
		if attached.err != nil || attached.result.IsError {
			t.Fatalf("enclave_exec: %v, %s", attached.err, userHumanRoomJson(t, attached.result))
		}
		requireMarked("enclave_exec", userHumanRoomJson(t, attached.result), 2)
		dana.dialog.requireNone(t)

		text, inputs := dana.dana.recorded(ctx, t, agent)
		if len(inputs) != 1 || inputs[0].State != sidecar.HarnessHumanInputAnswered || len(inputs[0].Fields) != len(typed) || !strings.Contains(text, command) {
			t.Errorf("the record of the agent's run keeps %d stand-ins:\n%s", len(inputs), text)
		}
		privacy.Add(sidecartest.PrivacyClassMcp, "the run as ur harness show prints it", []byte(text))
		dana.dana.captureAgent(t, agent)
		reader := dana.phoneRecord.Reader()
		if err := reader.Sync(ctx, dana.vaultId); err != nil {
			t.Fatalf("read the record: %v", err)
		}
		opened := 0
		for _, entry := range reader.Entries(dana.vaultId) {
			if len(entry.Body) != 0 {
				opened += 1
			}
			privacy.Add(sidecartest.PrivacyClassStore, fmt.Sprintf("record %s", entry.Kind()), slices.Concat(entry.Body, entry.Sealed, entry.SignedBytes))
		}
		if opened == 0 {
			t.Fatal("the phone's record opened none of its entries")
		}
		stock.pass()
	})
}
