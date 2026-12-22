//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Human-only input as Dana meets it: her agent asks for a password, a token or a code by a stand-in, and ur's own
// dialog on her phone takes the value to its call alone.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What stands between the enclave legs of HUMAN-1 to HUMAN-5 and a run: the product has the prompt, its approval, the
// filled command text and the redacted output (sidecar/human_bash.go), and nothing that runs the command.
const userHumanEnclaveRunnerMissing = "requires the enclave's runner for a command with a stand-in: no production type implements " +
	"sidecar.HumanEnclaveHost, so nothing seals the value to the enclave's ReaderKey, hands it over on an fd or runs the command " +
	"as its own sandbox user (DESIGN-COMPUTE 37.16)"

// HUMAN-1 asks for a command in Dana's enclave build1.
func TestE2eUserHuman1(t *testing.T) {
	t.Skip("HUMAN-1 " + userHumanEnclaveRunnerMissing)
}

// One service_call's arguments with a JSON body.
func userHumanCall(t testing.TB, method, path string, body map[string]string) string {
	t.Helper()
	arguments := map[string]any{"connection": userHumanConnection, "method": method, "path": path}
	if body != nil {
		arguments["body"] = body
	}
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// One turn of the scripted agent that makes a single tool call.
func userHumanToolTurn(match *computetest.ScriptedMatch, id, name, arguments string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: arguments}},
		Usage: &sidecar.InferUsage{}}
}

// One turn of the scripted agent that ends with words.
func userHumanTextTurn(match *computetest.ScriptedMatch, text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Match: match, Text: []string{text}, Usage: &sidecar.InferUsage{}}
}

// The same case with the stand-in in a request to Dana's own registry: the call is parked and the agent goes on, the
// phone shows exactly where the value goes, a submit without Dana's presence fills nothing, and the one with it fills
// the one request.
func TestE2eUserHuman1Service(t *testing.T) {
	const standIn = "⟦ask:password:Registry⟧"
	const note = "Ask Dana about the image tags.\n"
	runUserHuman(t, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		password := dana.privacy.CanaryText("registry password")
		login := userHumanCall(t, "POST", "/v1/login", map[string]string{"username": "dana", "password": standIn})
		notes, err := json.Marshal(map[string]string{"path": "notes.txt", "content": note})
		if err != nil {
			t.Fatal(err)
		}
		dialog := dana.openDialog(t)
		agent := dana.newAgent(ctx, t, "build-helper", []string{"service_call", "write"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Log in to my registry"}, "login", "service_call", login),
			userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "login"}, "notes", "write", string(notes)),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "notes"}, "I wrote my notes and wait for the login."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login"}, "again", "service_call", login),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "again"}, "I asked again."),
			userHumanTextTurn(&computetest.ScriptedMatch{UserText: "Your call again"}, "The registry took the login."),
		})
		if err := agent.view.Prompt(agent.agentId, "Log in to my registry."); err != nil {
			t.Fatal(err)
		}
		shown := dialog.await(ctx, t)
		calls := agent.awaitCalls(ctx, t, 3)
		if answer := userHumanLastMessage(t, calls[1]); !strings.Contains(answer, "your private input") ||
			!strings.Contains(answer, "This hasn't happened yet") {
			t.Fatalf("the parked call told the agent %s", answer)
		}
		if written, err := os.ReadFile(filepath.Join(userHumanWorkspace(t, dana.workspace), "notes.txt")); err != nil || string(written) != note {
			t.Fatalf("the agent did not go on with its other work while the call waited: %q, %v", written, err)
		}
		const call = "POST https://" + userHumanRegistryHost + "/v1/login\n" + `{"password":"` + standIn + `","username":"dana"}`
		if shown.Agent != agent.agentId || shown.Task != "Log in to my registry" || shown.Tool != "service_call" || shown.Call != call || shown.Tainted ||
			shown.Destination != "https://"+userHumanRegistryHost+":443" || shown.Warning != "" || !shown.CanSubmit || shown.PendingCount != 1 {
			t.Fatalf("the phone's private dialog: %+v", shown)
		}
		if shown.Fields.Len() != 1 {
			t.Fatalf("the phone asks for %d fields, want the one", shown.Fields.Len())
		}
		if field := shown.Fields.Get(0); field.Label != "Registry" || field.Kind != "password" || field.Saved || !field.CanUseForRun || !field.CanSave {
			t.Fatalf("the phone's private field: %+v", field)
		}
		if parked := agent.parked(t, "login"); len(parked) != 1 || parked[0].Parked.Row != "K-100" || len(dana.registry.taken("/v1/login")) != 0 {
			t.Fatalf("the waiting call: %+v, %d requests sent", parked, len(dana.registry.taken("/v1/login")))
		}

		dana.person.setRefuse(true)
		dialog.submit(t, shown, userHumanUse{}, password)
		if outcome := agent.awaitResumed(ctx, t, "login"); outcome != sidecar.HarnessParkedDenied {
			t.Fatalf("a submit without Dana's presence ended the call %q", outcome)
		}
		dana.person.setRefuse(false)
		shown = dialog.await(ctx, t)
		calls = agent.awaitCalls(ctx, t, 5)
		if answer := userHumanLastMessage(t, calls[3]); !strings.Contains(answer, "declined") || len(dana.registry.taken("/v1/login")) != 0 {
			t.Fatalf("the unapproved call told the agent %s and sent %d requests", answer, len(dana.registry.taken("/v1/login")))
		}
		asked := dana.person.askedCount()
		dialog.submit(t, shown, userHumanUse{}, password)
		if outcome := agent.awaitResumed(ctx, t, "again"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the approved call ended %q", outcome)
		}
		calls = agent.awaitCalls(ctx, t, 6)
		if answer := userHumanLastMessage(t, calls[5]); !strings.Contains(answer, "receipt-1") {
			t.Fatalf("the approved call told the agent %s", answer)
		}
		taken := dana.registry.taken("/v1/login")
		if len(taken) != 1 || taken[0].Body["password"] != password || taken[0].Body["username"] != "dana" ||
			taken[0].Host != userHumanRegistryHost || dana.person.askedCount() != asked+1 {
			t.Fatalf("the registry took %d logins after %d confirmations", len(taken), dana.person.askedCount()-asked)
		}
		dialog.requireNone(t)
		dana.captureAgent(t, agent)
		if agent.model.Remaining() != 0 {
			t.Fatal("the agent did not finish its task")
		}
		if err := agent.view.Close(agent.agentId); err != nil {
			t.Fatal(err)
		}
	})
}

// The agent's one workspace under the Harness's directory.
func userHumanWorkspace(t testing.TB, directory string) string {
	t.Helper()
	return checkUserBotFileWorkspace(t, directory, true)
}

// A stand-in outside the fields that take one fails its call before anyone is asked: a request's query, its path, and
// the text of a tool that declares no such field.
func TestE2eUserHuman1UndeclaredField(t *testing.T) {
	runUserHuman(t, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		const standIn = "⟦ask:password:Registry⟧"
		calls := []struct{ id, tool, arguments string }{
			{id: "query", tool: "service_call",
				arguments: `{"connection":"registry","method":"GET","path":"/v1/login","query":{"password":"` + standIn + `"}}`},
			{id: "path", tool: "service_call", arguments: `{"connection":"registry","method":"GET","path":"/v1/login/` + standIn + `"}`},
			{id: "file", tool: "write", arguments: `{"path":"login.txt","content":"` + standIn + `"}`},
		}
		turns := []*computetest.ScriptedTurn{}
		match := &computetest.ScriptedMatch{UserText: "Log in to my registry"}
		for _, call := range calls {
			turns = append(turns, userHumanToolTurn(match, call.id, call.tool, call.arguments))
			match = &computetest.ScriptedMatch{ToolCallId: call.id}
		}
		turns = append(turns, userHumanTextTurn(match, "None of these take a password."))
		dialog := dana.openDialog(t)
		agent := dana.newAgent(ctx, t, "build-helper", []string{"service_call", "write"}, turns)
		if err := agent.view.Prompt(agent.agentId, "Log in to my registry."); err != nil {
			t.Fatal(err)
		}
		asked := agent.awaitCalls(ctx, t, len(calls)+1)
		for index, call := range calls {
			if answer := userHumanLastMessage(t, asked[index+1]); !strings.Contains(answer, "malformed stand-in or unsupported field") {
				t.Errorf("the %s call told the agent %s", call.id, answer)
			}
			if parked := agent.parked(t, call.id); len(parked) != 0 {
				t.Errorf("the %s call waited on Dana: %+v", call.id, parked)
			}
		}
		dialog.requireNone(t)
		if _, err := os.Stat(filepath.Join(userHumanWorkspace(t, dana.workspace), "login.txt")); !os.IsNotExist(err) {
			t.Errorf("the refused write left a file: %v", err)
		}
		if dana.registry.total() != 0 || dana.person.askedCount() != dana.enrolledAsks {
			t.Fatalf("the refused calls reached the registry %d times and asked for Dana's presence %d times",
				dana.registry.total(), dana.person.askedCount()-dana.enrolledAsks)
		}
		dana.captureAgent(t, agent)
	})
}

// HUMAN-2 runs commands in Dana's enclave that print what they were given.
func TestE2eUserHuman2(t *testing.T) {
	t.Skip("HUMAN-2 " + userHumanEnclaveRunnerMissing)
}

// The same case with a careless registry: what it prints back as written or in base64 reaches the model as a marker,
// what it prints reversed reaches it whole, a later redact says which model read that, and the run's end keeps nothing.
func TestE2eUserHuman2Service(t *testing.T) {
	runUserHuman(t, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		password := dana.privacy.CanaryText("registry password")
		reversed := userHumanReversed(password)
		read := func(form string) string { return userHumanCall(t, "GET", "/v1/log/"+form, nil) }
		dialog := dana.openDialog(t)
		agent := dana.newAgent(ctx, t, "log-reader", []string{"service_call"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Log in and read the log"}, "login", "service_call",
				userHumanCall(t, "POST", "/v1/login-echo", map[string]string{"password": "⟦ask:password:Registry⟧"})),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "login"}, "I wait for the login."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login"}, "plain", "service_call", read("plain")),
			userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "plain"}, "base64", "service_call", read("base64")),
			userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "base64"}, "reversed", "service_call", read("reversed")),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "reversed"}, "I read the log."),
		})
		if err := agent.view.Prompt(agent.agentId, "Log in and read the log."); err != nil {
			t.Fatal(err)
		}
		shown := dialog.await(ctx, t)
		agent.awaitCalls(ctx, t, 2)
		dialog.submit(t, shown, userHumanUse{}, password)
		if outcome := agent.awaitResumed(ctx, t, "login"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the approved login ended %q", outcome)
		}
		calls := agent.awaitCalls(ctx, t, 6)
		for index, form := range map[int]string{2: "the login's receipt", 3: "the log as written", 4: "the log in base64"} {
			if answer := userHumanLastMessage(t, calls[index]); !strings.Contains(answer, "[REDACTED:") {
				t.Errorf("%s reached the model without a marker: %s", form, answer)
			}
		}
		if answer := userHumanLastMessage(t, calls[5]); !strings.Contains(answer, reversed) {
			t.Fatalf("the reversed echo did not reach the model as the registry printed it: %s", answer)
		}

		redactions := dana.phone.app.Redactions()
		if listed := userHumanRedactions(t, dana); len(listed.Entries) != 0 {
			t.Fatalf("a value for one run is on Dana's own list: %+v", listed.Entries)
		}
		userBot4Flush(ctx, t, dana.record)
		preview := &sidecar.RedactionPreview{}
		userRecoveryWait(ctx, t, "the model that read the reversed echo", func() (bool, error) {
			shown, err := redactions.Preview([]byte(reversed))
			if err != nil {
				return false, err
			}
			*preview = sidecar.RedactionPreview{}
			return json.Unmarshal([]byte(shown), preview) == nil && 0 < len(preview.Caveats), nil
		})
		caveat := preview.Caveats[0]
		if caveat.Sent.Kind != "model" || caveat.Sent.Model != computetest.ScriptedModelDefaultName || caveat.Sent.Label == "" || caveat.Notice == "" {
			t.Fatalf("the caveat for the reversed echo: %+v", caveat)
		}
		if _, err := redactions.Redact([]byte(reversed)); err != nil {
			t.Fatalf("redact the reversed echo: %v", err)
		}
		if listed := userHumanRedactions(t, dana); len(listed.Entries) != 1 {
			t.Fatalf("Dana's list holds %d values after she redacted one", len(listed.Entries))
		}

		dana.captureAgent(t, agent)
		if err := agent.view.Close(agent.agentId); err != nil {
			t.Fatal(err)
		}
		if listed := userHumanRedactions(t, dana); len(listed.Entries) != 1 {
			t.Fatalf("the run's end left %d values on Dana's list, want the one she redacted", len(listed.Entries))
		}
		dana.checkPrivate(ctx, t)

		// The registry still prints the password. A run that was never given it has nothing to match it with, so no hash
		// of it outlived the first run.
		next := dana.newAgent(ctx, t, "log-reader", []string{"service_call"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Read the log again"}, "plain", "service_call", read("plain")),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "plain"}, "I read it."),
		})
		if err := next.view.Prompt(next.agentId, "Read the log again."); err != nil {
			t.Fatal(err)
		}
		if answer := userHumanLastMessage(t, next.awaitCalls(ctx, t, 2)[1]); !strings.Contains(answer, password) {
			t.Fatalf("a later run still masks a value nobody saved: %s", answer)
		}
		dialog.requireNone(t)
	})
}

// Dana's own redactions as Settings shows them.
func userHumanRedactions(t testing.TB, dana *userHumanWorld) *sidecar.RedactionListView {
	t.Helper()
	encoded, err := dana.phone.app.Redactions().List()
	if err != nil {
		t.Fatal(err)
	}
	listed := &sidecar.RedactionListView{}
	if err := json.Unmarshal([]byte(encoded), listed); err != nil {
		t.Fatal(err)
	}
	return listed
}

// HUMAN-3 cancels a command in Sam's enclave.
func TestE2eUserHuman3(t *testing.T) {
	t.Skip("HUMAN-3 " + userHumanEnclaveRunnerMissing)
}

// Escape in the console has a takeover to leave only once the console opens one.
func TestE2eUserHuman3ConsoleEscape(t *testing.T) {
	t.Skip("HUMAN-3 requires the console's human-only takeover (DESIGN-UI.md CN11): cli/harness_console_privacy.go draws it, " +
		"and only its own unit tests call beginHuman, so a parked call never opens it in ur harness")
}

// The same case with a request: a dismissed dialog keeps its call waiting, Cancel ends one call and leaves the other
// and the run alone, and a stand-in cancelled twice is refused with no third dialog.
func TestE2eUserHuman3Service(t *testing.T) {
	const task = "Push my image to the registry"
	runUserHuman(t, func(ctx context.Context, t testing.TB, sam *userHumanWorld) {
		code := sam.privacy.CanaryText("push token")
		login := userHumanCall(t, "POST", "/v1/login", map[string]string{"password": "⟦ask:password:Registry⟧"})
		push := userHumanCall(t, "POST", "/v1/push", map[string]string{"password": "⟦ask:token:Push token⟧"})
		dialog := sam.openDialog(t)
		// Holds the agent's second call until the first one's dialog is open, so the dialogs wait in that order.
		second := userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "login-1"}, "push", "service_call", push)
		second.Stall = computetest.NewScriptedStall(0)
		agent := sam.newAgent(ctx, t, "build-helper", []string{"service_call", "write"}, []*computetest.ScriptedTurn{
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: task}, "login-1", "service_call", login),
			second,
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "push"}, "I wait for both."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login-1"}, "login-2", "service_call", login),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "login-2"}, "I asked once more."),
			userHumanTextTurn(&computetest.ScriptedMatch{UserText: "Your call push"}, "The push is done."),
			userHumanToolTurn(&computetest.ScriptedMatch{UserText: "Your call login-2"}, "login-3", "service_call", login),
			userHumanToolTurn(&computetest.ScriptedMatch{ToolCallId: "login-3"}, "notes", "write", `{"path":"notes.txt","content":"No login."}`),
			userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: "notes"}, "Sam declined the login, so I wrote that down."),
		})
		if err := agent.view.Prompt(agent.agentId, task+"."); err != nil {
			t.Fatal(err)
		}
		dialog.await(ctx, t)
		second.Stall.Release()
		agent.awaitCalls(ctx, t, 3)
		shown := dialog.awaitCount(ctx, t, 2)
		requireUserHumanLabel(t, shown, "Registry")
		dialog.view.Stop()
		if hidden := dialog.view.GetSnapshot(); hidden.CanSubmit {
			t.Fatal("a dismissed dialog still takes an answer")
		}
		dialog.view.Start()
		shown = dialog.awaitCount(ctx, t, 2)
		requireUserHumanLabel(t, shown, "Registry")
		if parked := agent.parked(t, "login-1"); len(parked) != 1 {
			t.Fatalf("dismissing the dialog ended its call: %+v", parked)
		}

		dialog.cancel(t, shown)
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
		shown = dialog.awaitCount(ctx, t, 2)
		requireUserHumanLabel(t, shown, "Push token")
		dialog.submit(t, shown, userHumanUse{}, code)
		if outcome := agent.awaitResumed(ctx, t, "push"); outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the call Sam approved ended %q", outcome)
		}
		agent.awaitCalls(ctx, t, 6)

		shown = dialog.await(ctx, t)
		requireUserHumanLabel(t, shown, "Registry")
		dialog.cancel(t, shown)
		if outcome := agent.awaitResumed(ctx, t, "login-2"); outcome != sidecar.HarnessParkedDenied {
			t.Fatalf("the second cancelled call ended %q", outcome)
		}
		calls = agent.awaitCalls(ctx, t, 9)
		third := userHumanTold(t, calls, "login-3")
		if !strings.Contains(third, "declined twice") || len(agent.parked(t, "login-3")) != 0 {
			t.Fatalf("the third ask told the agent %s and waited %d times", third, len(agent.parked(t, "login-3")))
		}
		dialog.requireNone(t)
		if written, err := os.ReadFile(filepath.Join(userHumanWorkspace(t, sam.workspace), "notes.txt")); err != nil || string(written) != "No login." {
			t.Fatalf("the run did not go on after its call was declined: %q, %v", written, err)
		}
		if taken := sam.registry.taken("/v1/push"); len(sam.registry.taken("/v1/login")) != 0 || len(taken) != 1 || taken[0].Body["password"] != code {
			t.Fatalf("the registry took %d logins and %d pushes, want none and the one Sam approved", len(sam.registry.taken("/v1/login")), len(taken))
		}
		if agent.model.Remaining() != 0 {
			t.Fatal("the agent did not finish its task")
		}
		sam.captureAgent(t, agent)
	})
}

// The dialog shown asks for label alone.
func requireUserHumanLabel(t testing.TB, shown *sdk.SidecarHumanInputSnapshot, label string) {
	t.Helper()
	if shown.Fields.Len() != 1 || shown.Fields.Get(0).Label != label {
		t.Fatalf("the dialog asks for %+v, want %s", shown.Fields.Get(0), label)
	}
}

// HUMAN-4 logs in from Dana's enclave.
func TestE2eUserHuman4(t *testing.T) {
	t.Skip("HUMAN-4 " + userHumanEnclaveRunnerMissing)
}

// The same case with requests: a value for the run fills its later calls and no other run's, a one-time code fills one
// call alone, and a saved value asks once a run, only for its own destination, until it is erased.
func TestE2eUserHuman4Service(t *testing.T) {
	runUserHuman(t, func(ctx context.Context, t testing.TB, dana *userHumanWorld) {
		password, code, other := dana.privacy.CanaryText("registry password"), dana.privacy.CanaryText("one-time code"), dana.privacy.CanaryText("mirror password")
		const asked, saved = "⟦ask:password:registry⟧", "⟦secret:registry⟧"
		dialog := dana.openDialog(t)
		sent := []userHumanTaken{}
		// Plays one run whose calls, one after another, each send a stand-in in their body, then ends it.
		run := func(name string, steps []*userHumanStep) {
			t.Helper()
			turns := []*computetest.ScriptedTurn{}
			match := &computetest.ScriptedMatch{UserText: "Push my images"}
			for index, step := range steps {
				step.id = fmt.Sprintf("%s-%d", name, index)
				turns = append(turns, userHumanToolTurn(match, step.id, "service_call", userHumanCall(t, "POST", "https://"+step.host+"/v1/push", map[string]string{"password": step.standIn})))
				if step.answer != nil {
					turns = append(turns, userHumanTextTurn(&computetest.ScriptedMatch{ToolCallId: step.id}, "I wait for Dana."))
					match = &computetest.ScriptedMatch{UserText: "Your call " + step.id}
				} else {
					match = &computetest.ScriptedMatch{ToolCallId: step.id}
				}
			}
			turns = append(turns, userHumanTextTurn(match, "All done."))
			agent := dana.newAgent(ctx, t, name, []string{"service_call"}, turns)
			if err := agent.view.Prompt(agent.agentId, "Push my images."); err != nil {
				t.Fatal(err)
			}
			rested := 0
			for _, step := range steps {
				rested += 1
				if step.answer != nil {
					// the agent has said it waits, and nothing was sent before Dana answered
					rested += 1
					shown := dialog.await(ctx, t)
					agent.awaitCalls(ctx, t, rested)
					dana.registry.requireTaken(t, sent...)
					step.answer(shown)
					if outcome := agent.awaitResumed(ctx, t, step.id); outcome != sidecar.HarnessParkedRan {
						t.Fatalf("%s: the answered call ended %q", step.id, outcome)
					}
				}
				if step.refused == "" {
					sent = append(sent, userHumanTaken{host: step.host, value: step.value})
				}
			}
			calls := agent.awaitCalls(ctx, t, len(turns))
			dana.registry.requireTaken(t, sent...)
			for _, step := range steps {
				if step.refused != "" && !strings.Contains(userHumanTold(t, calls, step.id), step.refused) {
					t.Fatalf("%s told the agent %s", step.id, userHumanTold(t, calls, step.id))
				}
				if step.answer == nil && len(agent.parked(t, step.id)) != 0 {
					t.Fatalf("%s asked Dana again", step.id)
				}
			}
			dialog.requireNone(t)
			dana.captureAgent(t, agent)
			if err := agent.view.Close(agent.agentId); err != nil {
				t.Fatal(err)
			}
		}
		// Dana's answer to a dialog that asks for the one field, warning included.
		answer := func(host, value string, use userHumanUse, field sdk.SidecarHumanInputField, warning string) func(*sdk.SidecarHumanInputSnapshot) {
			return func(shown *sdk.SidecarHumanInputSnapshot) {
				t.Helper()
				if shown.Destination != "https://"+host+":443" {
					t.Fatalf("the dialog says the value goes to %s, want %s", shown.Destination, host)
				}
				if shown.Fields.Len() != 1 || *shown.Fields.Get(0) != field || shown.Warning != warning {
					t.Fatalf("the dialog asks for %+v with the warning %q, want %+v with %q", shown.Fields.Get(0), shown.Warning, field, warning)
				}
				dialog.submit(t, shown, use, value)
			}
		}
		typed := sdk.SidecarHumanInputField{Label: "registry", Kind: "password", CanUseForRun: true, CanSave: true}
		once := sdk.SidecarHumanInputField{Label: "Code", Kind: "code"}
		confirm := sdk.SidecarHumanInputField{Label: "registry", Saved: true}

		run("first", []*userHumanStep{
			{host: userHumanRegistryHost, standIn: asked, value: password, answer: answer(userHumanRegistryHost, password, userHumanUse{run: true}, typed, "")},
			{host: userHumanRegistryHost, standIn: asked, value: password},
			{host: userHumanRegistryHost, standIn: asked, value: password},
			{host: userHumanRegistryHost, standIn: "⟦ask:code:Code⟧", value: code, answer: answer(userHumanRegistryHost, code, userHumanUse{}, once, "")},
			{host: userHumanRegistryHost, standIn: "⟦ask:code:Code⟧", value: code, answer: answer(userHumanRegistryHost, code, userHumanUse{}, once, "")},
		})
		if listed := dana.savedSecrets(t); len(listed) != 0 {
			t.Fatalf("a value for one run, or a code, was saved: %+v", listed)
		}
		run("second", []*userHumanStep{
			{host: userHumanRegistryHost, standIn: asked, value: password, answer: answer(userHumanRegistryHost, password, userHumanUse{save: true}, typed, "")},
		})
		kept := dana.savedSecrets(t)
		if len(kept) != 1 || kept[0].Name != "registry" || kept[0].Kind != "password" || kept[0].LastUsedAtMs != 0 ||
			kept[0].Destination.Origin != "https://"+userHumanRegistryHost+":443" {
			t.Fatalf("the saved secrets Settings lists: %+v", kept)
		}
		if listed := userHumanRedactions(t, dana); len(listed.Entries) != 1 || listed.Entries[0].State != sidecar.RedactionStateRedact {
			t.Fatalf("the saved value is not on Dana's list as redact: %+v", listed.Entries)
		}
		run("third", []*userHumanStep{
			{host: userHumanRegistryHost, standIn: saved, value: password, answer: answer(userHumanRegistryHost, "", userHumanUse{}, confirm, "")},
			{host: userHumanRegistryHost, standIn: saved, value: password},
			{host: userHumanOtherHost, standIn: saved, value: other, answer: answer(userHumanOtherHost, other, userHumanUse{}, typed,
				"Your saved registry is for https://"+userHumanRegistryHost+":443 and is not used here.")},
		})
		kept = dana.savedSecrets(t)
		if len(kept) != 1 || kept[0].LastUsedAtMs < kept[0].SavedAtMs {
			t.Fatalf("the used secret Settings lists: %+v", kept)
		}
		shown, err := json.Marshal(kept[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := dana.phone.app.Redactions().EraseSavedSecret(string(shown)); err != nil {
			t.Fatalf("erase the saved secret: %v", err)
		}
		if listed := dana.savedSecrets(t); len(listed) != 0 {
			t.Fatalf("Settings lists the erased secret: %+v", listed)
		}
		run("fourth", []*userHumanStep{{host: userHumanRegistryHost, standIn: saved, refused: "human-only input was not approved"}})
		if listed := userHumanRedactions(t, dana); len(listed.Entries) != 1 {
			t.Fatalf("erasing the secret changed Dana's redactions: %+v", listed.Entries)
		}
	})
}

// One call of a HUMAN-4 run: what it sends, and what Dana does if it asks her.
type userHumanStep struct {
	id      string
	host    string
	standIn string
	value   string
	answer  func(shown *sdk.SidecarHumanInputSnapshot)
	refused string
}

// HUMAN-5 runs ur bash in Dana's enclave.
func TestE2eUserHuman5(t *testing.T) {
	t.Skip("HUMAN-5 " + userHumanEnclaveRunnerMissing)
}

// An agent's enclave_exec has the same runner to wait for.
func TestE2eUserHuman5EnclaveExec(t *testing.T) {
	t.Skip("HUMAN-5 " + userHumanEnclaveRunnerMissing + "; MCP's enclave_exec refuses a command with a stand-in until it has one")
}
