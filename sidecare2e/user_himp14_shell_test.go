//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-14, step 1's refusal: an agent of Dana's that has a shell cannot turn refined runs on. The only agents with
// `bash` are an enclave's, so this runs the image's own ur in the agents' container of the world of
// user_enclave_world_test.go. The container's daemon serves no program method to what runs there, and Dana's own daemon,
// asked with no terminal, is user_himp14_test.go's.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's agent tries to turn refined runs on from its shell, and her program stays as she saved it.
func TestE2eUserHimp14Shell(t *testing.T) {
	qualification := readUserToolQualification(t, "HIMP-14")
	settings := newUserEncSettings("dana-himp14")
	closing := newCaseClose(t, "HIMP-14", nil)
	settings.ConfigureWorld = closing.join
	settings.Measured, settings.Models, settings.Timeout = newUserTeeEnclaves(t), userEncWideModels(), 9*time.Minute
	runUserEncWorld(t, settings, func(ctx context.Context, t testing.TB, world *userEncWorld) {
		const (
			name   = "dev"
			ask    = "Medlar canary: turn refined runs on for my release program."
			answer = "I may not: turning it on is yours to do, in your own terminal or app."
		)
		world.public.expectImportWindows(closing)
		desk, client := world.desk, world.registerAgents(ctx, t)
		programs, err := desk.core.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		program := himp14Program(userImportRoomModelName)
		if _, err := programs.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
			t.Fatalf("save release: %v", err)
		}
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatal(err)
		}
		saved := func() string {
			t.Helper()
			read, err := programs.Get(ctx, program.Id)
			if err != nil {
				t.Fatalf("read release: %v", err)
			}
			return userBot4Json(t, read.Program)
		}
		before := saved()

		room, _ := world.create(ctx, t, name, false, "--egress=auto")
		world.expectRoomEnds(closing, room)
		world.openEdge(ctx, t, room)
		world.measure(ctx, t, room)
		phone := world.manage(ctx, t, room, name)
		builder := phone.launch(ctx, t, "builder")
		world.awaitEnclaveAgent(ctx, t, client, room, "builder")

		// by the id a command takes, by the name Dana says, and with the confirmation piped in
		commands := map[string]string{
			"by-id":   "ur program refine " + program.Id.String() + " on",
			"by-name": "ur program refine " + himp14Name + " on",
			"piped":   "echo y | ur program refine " + program.Id.String() + " on",
		}
		if err := phone.model.Script(append(
			userEncPlannedCalls(t, &computetest.ScriptedMatch{AfterUserText: ask}, "Turn refined runs on",
				parDeskCall(t, "by-id", "bash", map[string]any{"command": commands["by-id"]}),
				parDeskCall(t, "by-name", "bash", map[string]any{"command": commands["by-name"]}),
				parDeskCall(t, "piped", "bash", map[string]any{"command": commands["piped"]})),
			parDeskText(&computetest.ScriptedMatch{ToolCallId: "piped"}, answer),
		)...); err != nil {
			t.Fatal(err)
		}
		turn := phone.ask(ctx, t, builder, ask)
		for id, command := range commands {
			shell := readUserEncShell(t, turn, id)
			if shell.TimedOut || shell.ExitCode == nil || *shell.ExitCode == 0 || strings.TrimSpace(shell.Stdout) != "" || strings.TrimSpace(shell.Stderr) == "" {
				t.Errorf("%s in the enclave ended as %+v, wanted a refusal", command, shell)
			}
			// 127 is a shell that found no ur, which refuses nothing
			if shell.ExitCode != nil && *shell.ExitCode == 127 {
				t.Errorf("the container has no ur to run %s with: %s", command, shell.Stderr)
			}
			if strings.Contains(shell.Stderr, "Turn on refined runs") {
				t.Errorf("%s asked its own agent to confirm: %s", command, shell.Stderr)
			}
			if !slices.ContainsFunc(room.system.started(), func(run *userParRun) bool { return strings.Contains(run.command, command) }) {
				t.Errorf("the container never ran %s", command)
			}
			t.Logf("%s: %s", command, strings.TrimSpace(shell.Stderr))
		}
		if turn.answer != answer {
			t.Errorf("the agent answered %q", turn.answer)
		}
		// nothing changed, and nothing waits for Dana to say yes to
		if after := saved(); after != before {
			t.Errorf("release was changed from the enclave's shell:\n%s\nwas\n%s", after, before)
		}
		raw, err := desk.app.Programs().Show(program.Id.String())
		if page := userReviewJson[sidecar.ProgramPage](t, raw, err); page.Refinement != nil {
			t.Errorf("release's page shows refined runs on: %+v", page.Refinement)
		}
		closing.Screens().Showed("laptop", "the program's page", raw)
		closing.Screens().Says("laptop", "the program's page", himp14Name)
		if waiting := world.pending(t); len(waiting) != 0 {
			t.Errorf("the agent's command left %d requests on Dana's phone", len(waiting))
		}

		phone.check(t)
		runId := phone.run(t, builder).Id()
		world.requireHistory(ctx, t, runId, answer)
		phone.view.Unmanage(phone.harness)
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		userEncShowed(closing, "phone", "the enclave's agent's history", world.historyText(ctx, t, runId),
			map[string]string{"prompt": "Medlar canary", "command": "ur program refine " + program.Id.String(), "answer": answer})
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}
