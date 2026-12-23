//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// An import's Claude Code driven headless by its enclave's own Harness (DESIGN-COMPUTE 43.11). The program is the
// stand-in of sidecartest/importharness, a process of the room's container: this test binary under another name.

package sidecare2e

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/importharness"
)

const (
	// The name this test binary runs under as the stand-in Claude Code.
	userImportDrivenName = "ur-driven"
	// Where the stand-in keeps what it was sent, beside the container's programs.
	userImportDrivenFile = "driven.json"

	userImportDrivenCommand  = "/office-hours"
	userImportDrivenQuestion = "What are you building, linden?"
	userImportDrivenLast     = "I listed the orchard and left it as it was, hawthorn."
	userImportDrivenList     = "ls orchard"
	userImportDrivenRemove   = "rm -r orchard"
	// How long the room's Harness waits for an answer, in place of its ten minutes.
	userImportDrivenLimit = 20 * time.Second
)

// What the stand-in was started with, sent and answered.
type userImportDrivenKept struct {
	Argv      []string                  `json:"argv"`
	Messages  []string                  `json:"messages"`
	Decisions []*importharness.Decision `json:"decisions"`
}

// The test binary started under userImportDrivenName is the stand-in, before the testing package reads a flag.
func init() {
	if filepath.Base(os.Args[0]) != userImportDrivenName {
		return
	}
	program := &importharness.Program{Name: importharness.Claude,
		Commands: []*importharness.Command{{Name: "office-hours", About: "Asks about what you're building."}}, Script: userImportDrivenScript}
	code := program.Run(context.Background(), append([]string{importharness.Claude}, os.Args[1:]...), os.Stdin, os.Stdout)
	kept, err := json.Marshal(&userImportDrivenKept{Argv: program.Argv(), Messages: program.Messages(), Decisions: program.Decisions()})
	if err == nil {
		err = os.WriteFile(filepath.Join(filepath.Dir(os.Args[0]), userImportDrivenFile), kept, 0o600)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(code)
}

// One question, then two commands that each need the person.
func userImportDrivenScript(message string) []*importharness.Step {
	command := func(text string, output string) *importharness.Call {
		input, err := json.Marshal(map[string]string{"command": text})
		if err != nil {
			panic(err)
		}
		return &importharness.Call{Tool: "Bash", Input: input, Permission: true, Output: output}
	}
	if message != userImportDrivenCommand {
		return []*importharness.Step{{Fail: "the stand-in knows no such message"}}
	}
	return []*importharness.Step{
		{Say: "One thing first.", Ask: []*importharness.Question{{Question: userImportDrivenQuestion, Header: "Building", Options: []*importharness.Option{
			{Label: "An app", Description: "For phones"}, {Label: "A library", Description: "For other programs"}}}}},
		{Calls: []*importharness.Call{command(userImportDrivenList, "quince")}},
		{Calls: []*importharness.Call{command(userImportDrivenRemove, "")}},
		{Say: userImportDrivenLast},
	}
}

// Puts the stand-in in place of the room's claude and has the room's own Harness drive it.
func (self *userImportRoom) drive(ctx context.Context, t testing.TB, name string) sidecar.ProgramImportDriven {
	t.Helper()
	installed := self.sealedFiles(t)
	// the import's owner is asked anew before each message, and what it saw at Get has to stand
	check := func(ctx context.Context, step string) error {
		self.stateLock.Lock()
		payments, target := self.payments, self.target
		self.stateLock.Unlock()
		err := payments.Check(ctx)
		if err == nil {
			return nil
		}
		now, readErr := self.homeFiles(ctx)
		changed := []string{}
		for name := range now {
			if installed[name] != now[name] {
				changed = append(changed, name)
			}
		}
		for name := range installed {
			if _, found := now[name]; !found {
				changed = append(changed, name+" (gone)")
			}
		}
		slices.Sort(changed)
		seen, seenErr := self.observe(target, "")
		return fmt.Errorf("the import's owner refuses it %s: %w; files changed since Get: %q %v; it sees %+v %v", step, err, changed, readErr, seen, seenErr)
	}
	if err := check(ctx, "as Get left it"); err != nil {
		t.Fatal(err)
	}
	// the recorded harness, which this world types into, makes way
	self.endSession()
	if err := check(ctx, "with its recorded harness ended"); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, self.path("bin/"+userImportDrivenName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(self.path("bin/claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self.path("bin/claude"), []byte("#!/bin/sh\nexec \"${0%/*}/"+userImportDrivenName+"\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	self.room.guest.Settings.Harness.Driven.PromptTimeout = userImportDrivenLimit
	self.stateLock.Lock()
	install := self.install
	self.stateLock.Unlock()
	// the model this world's rooms run, which its import's gateway serves under the approved one's place
	_, model := self.world.importModels()
	driven, err := self.room.guest.Sidecar().ProgramImportDriver().StartImport(ctx, &sidecar.ProgramImportDriverStart{
		Name: name, Harness: sidecar.HarnessDrivenClaude, Model: model, Container: self.container, User: "1000:1000",
		Home: self.path("home"), Workspace: "/work", Environment: install.Environment,
		Check: func(ctx context.Context) error { return check(ctx, "before a message") },
	})
	if err != nil {
		t.Fatalf("start the import's harness: %v", err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			kept, err := os.ReadFile(self.path("bin/" + userImportDrivenFile))
			t.Logf("the import's harness was sent and answered: %s %v", kept, err)
		}
	})
	t.Cleanup(driven.Close)
	return driven
}

// Has the broker name who runs the import's enclave as Dana's settings do, once it moved to a measured machine: before
// each message its owner compares the two.
func (self *userImportRoomWorld) moveAtBroker(ctx context.Context, t testing.TB, room *userImportRoom) {
	t.Helper()
	enclaveId := room.at().EnclaveId
	store, err := self.desk.core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(ctx, enclaveId)
	if err != nil || read.File == nil {
		t.Fatalf("read the settings of the import's enclave: %+v, %v", read, err)
	}
	self.sponsor.stateLock.Lock()
	defer self.sponsor.stateLock.Unlock()
	if self.sponsor.moved == nil {
		self.sponsor.moved = map[sidecar.Id][2]string{}
	}
	self.sponsor.moved[enclaveId] = [2]string{read.File.Provider, read.File.Label}
}

// The digests of the files as Get sealed them.
func (self *userImportRoom) sealedFiles(t testing.TB) map[string]sidecar.ProgramSha256 {
	t.Helper()
	self.stateLock.Lock()
	archive := tar.NewReader(bytes.NewReader(self.archive))
	self.stateLock.Unlock()
	digests := map[string]sidecar.ProgramSha256{}
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return digests
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		digests[header.Name] = sha256.Sum256(data)
	}
}

// The digests of the files the import's owner compares with those.
func (self *userImportRoom) homeFiles(ctx context.Context) (map[string]sidecar.ProgramSha256, error) {
	files, err := (&userImportRoomGuest{room: self}).Configuration(ctx)
	digests := map[string]sidecar.ProgramSha256{}
	for name, data := range files {
		digests[name] = sha256.Sum256(data)
	}
	return digests, err
}

// What the stand-in was sent, once it has ended.
func (self *userImportRoom) drivenKept(t testing.TB) *userImportDrivenKept {
	t.Helper()
	data, err := os.ReadFile(self.path("bin/" + userImportDrivenFile))
	kept := &userImportDrivenKept{}
	if err == nil {
		err = json.Unmarshal(data, kept)
	}
	if err != nil {
		t.Fatalf("read what the import's harness was sent: %v", err)
	}
	return kept
}

// IMP-7: Dana talks to her import from her phone. Her command reaches its Claude Code as typed, its question and its
// permission prompts reach her, a permission is for that one act alone, and a prompt she leaves is denied at its limit.
func TestE2eUserImp7Driven(t *testing.T) {
	settings := newUserEncSettings("dana-imp7d")
	closing := newCaseClose(t, "IMP-7", nil)
	settings.ConfigureWorld = closing.join
	// the container's own user is not its root, as in a deployment
	settings.Measured, settings.Private, settings.Timeout = newUserTeeEnclaves(t), true, 8*time.Minute
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const stack = computetest.FakePackStack
		world.public.expectImportWindows(closing)
		world.registerAgents(ctx, t)
		room := world.get(ctx, t, stack, "stackpack/stackpack", "--harness", "claude")
		settings.Measured.measure(ctx, t, world, room)
		world.moveAtBroker(ctx, t, room)
		world.readsNotice(t, par15RoomDisclosure)
		world.applyEgress(ctx, t, room)
		core, app := room.room.guest.Sidecar(), world.phone.app
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: app.Core().Identity().SidecarId, enclave: core.Identity().SidecarId}
		app.Core().UseEnclaveSshDialForTest(t, relay.dial)

		// 1. the import is an agent of its own name in the enclave Dana's phone lists by that name
		driven := room.drive(ctx, t, stack)
		agent := driven.Agent()
		if about := driven.Commands()["/office-hours"]; about != "Asks about what you're building." {
			t.Errorf("the import lists /office-hours as %q", about)
		}
		phone := newUserBot5Device(ctx, t, app, sidecar.Id{})
		listed := userBot4Decode[sidecar.RemoteHarnessList](t, func() (string, error) { return phone.view.Harnesses(`{}`) })
		for _, entry := range listed.Harnesses {
			if entry.Name == stack {
				phone.harness = entry.Id
			}
		}
		if err := phone.view.Manage(phone.harness); err != nil {
			t.Fatalf("open %s from the phone as %q: %v, link states %v, relayed %s", stack, phone.harness, err, phone.shown(), relay.told())
		}
		listed = userBot4Decode[sidecar.RemoteHarnessList](t, func() (string, error) { return phone.view.Harnesses(`{"live":true}`) })
		if !slices.ContainsFunc(listed.Harnesses, func(entry *sidecar.RemoteHarnessListEntry) bool {
			return entry.Id == phone.harness && slices.ContainsFunc(entry.Agents, func(shown sidecar.HarnessManageAgent) bool { return shown.Id == agent.Id && shown.Name == stack })
		}) {
			t.Fatalf("the phone does not list the import's agent %s: %s", agent.Id, userBot4Json(t, listed))
		}
		agentId, runId := agent.Id.String(), agent.Run
		phone.watch(ctx, t, agentId)
		t.Cleanup(func() {
			if t.Failed() {
				phone.stateLock.Lock()
				defer phone.stateLock.Unlock()
				t.Logf("the phone was shown: %s", userBot4Json(t, phone.events))
			}
		})

		// 2. her command goes as typed; the harness's question is a card, and her answer goes back to it
		if err := phone.view.Prompt(agentId, userImportDrivenCommand); err != nil {
			t.Fatal(err)
		}
		asked := map[sidecar.Id]bool{}
		card := func(label string) *sidecar.HarnessQuestionRequest {
			t.Helper()
			var request *sidecar.HarnessQuestionRequest
			phone.await(ctx, t, label, func(events []*sidecar.HarnessEvent, _ []string) bool {
				settled := false
				for _, event := range events {
					if question := event.Question(); question != nil && !asked[question.Id] {
						request = question
					}
					settled = settled || event.Type == sidecar.HarnessEventAgentSettled
				}
				return request != nil || settled
			})
			if request == nil {
				t.Fatalf("the import's turn ended before %s", label)
			}
			asked[request.Id] = true
			if len(request.Questions) != 1 || !request.Tainted {
				t.Fatalf("%s is no one question of a tainted run: %+v", label, request)
			}
			return request
		}
		answer := func(request *sidecar.HarnessQuestionRequest, choice int) {
			t.Helper()
			if err := phone.view.RespondQuestion(agentId, runId.String(), userBot14Answer(t, request, sidecar.HarnessQuestionAnswer{Question: 0, Choices: []int{choice}})); err != nil {
				t.Fatalf("answer %q on the phone: %v", request.Questions[0].Question, err)
			}
		}
		question := card("the import's question")
		if question.Questions[0].Question != userImportDrivenQuestion {
			t.Errorf("the import asks %q", question.Questions[0].Question)
		}
		if !driven.Attached() {
			t.Error("the import does not know that Dana has its conversation open")
		}
		answer(question, 1)

		// 3. a permission shows the whole act, allowed this once or denied, and nothing for later
		permission := func(command string) *sidecar.HarnessQuestionRequest {
			t.Helper()
			request := card("the permission for " + command)
			labels := []string{}
			for _, option := range request.Questions[0].Options {
				labels = append(labels, option.Label)
			}
			if !slices.Equal(labels, []string{"Allow once", "Deny"}) || !strings.Contains(request.Questions[0].Options[0].Preview, command) {
				t.Fatalf("the permission for %q shows %+v", command, request.Questions[0])
			}
			return request
		}
		answer(permission(userImportDrivenList), 0)

		// 4. the second she leaves: at its limit it is denied, and the run says so and goes on
		permission(userImportDrivenRemove)
		phone.await(ctx, t, "the end of the import's turn", func(events []*sidecar.HarnessEvent, _ []string) bool {
			return slices.ContainsFunc(events, func(event *sidecar.HarnessEvent) bool { return event.Type == sidecar.HarnessEventAgentSettled })
		})
		shown := phone.messagesText(t)
		const denied = "Nobody answered within 20 seconds, so it was denied."
		for _, text := range []string{userImportDrivenCommand, userImportDrivenLast, denied} {
			if !strings.Contains(shown, text) {
				t.Errorf("the phone does not show %q of the import's turn:\n%s", text, shown)
			}
		}
		world.requireHistory(ctx, t, runId, userImportDrivenLast)

		driven.Close()
		select {
		case <-driven.Done():
		case <-ctx.Done():
			t.Fatal("the import's harness did not end")
		}
		kept := room.drivenKept(t)
		if !slices.Equal(kept.Messages, []string{userImportDrivenCommand}) {
			t.Errorf("the import's harness was sent %q", kept.Messages)
		}
		if decisions := kept.Decisions; len(decisions) != 3 || decisions[0].Answers[userImportDrivenQuestion] != "A library" ||
			!decisions[1].Allowed || decisions[2].Allowed || decisions[2].Why != denied {
			t.Errorf("the import's harness was answered %s", userBot4Json(t, decisions))
		}

		// what she typed and what it answered are for her devices alone
		capture := closing.currentCapture()
		closing.Plant(capture, "a question", userImportDrivenQuestion)
		closing.Plant(capture, "an answer", userImportDrivenLast)
		closing.Screens().Showed("phone", "the import's turn", shown)
		closing.Screens().Says("phone", "the import's turn", userImportDrivenCommand, userImportDrivenLast)
		world.finishClose(ctx, t, closing, room)
	})
}
