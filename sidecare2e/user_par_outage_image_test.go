//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// PAR-15 in Dana's enclave: a command build1's image lacks fails its call, naming it, while the response's other calls
// answer and the run goes on to its end. Those read the clone: this enclave is not measured, so its Harness can't show
// which versions of a repo it may see, and evs_read refuses there.
func TestE2eUserPar15Image(t *testing.T) {
	const model, command = "builder", "terraform plan"
	closing := openParClose(t, "PAR-15", "the agent's model is the enclave's own, which nothing charges for", "the case reads the run's signed record back")
	container := newUserParContainer(t)
	args := &userParDeskArgs{Who: "dana", Build: container, Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}, World: closing.join}
	withUserParDesk(t, "PAR-15", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		notes := desk.canary("build1 plans the rollout")
		repoId := desk.build.source(ctx, t, map[string]string{"README.md": notes + "\n"})
		desk.build.clone(ctx, t, repoId, container.root)
		agent := desk.build.open(ctx, t, "dana-builder", userParDeskModelName(model))
		prompt, answer := desk.canary("Plan the rollout and read the notes."), desk.canary("There is no plan: build1 has no terraform.")
		script := desk.planned(t, agent.prompted(prompt, userParBash("rollout", command, ""), userParRead("notes", "README.md"), userParBash("cloned", "cat README.md", "")),
			agent.after("cloned", &computetest.ScriptedTurn{Text: []string{answer}}))
		from := agent.prompt(t, prompt)
		events := agent.settled(t, from)
		if call := userParCallOf(t, events, from, "rollout"); !strings.Contains(call.text, `"exit_code":127`) || !strings.Contains(call.text, "terraform: command not found") {
			t.Fatalf("the missing command answered %q", call.text)
		}
		for _, id := range []string{"notes", "cloned"} {
			if call := userParCallOf(t, events, from, id); call.failed || !strings.Contains(call.text, notes) {
				t.Fatalf("beside the missing command %s answered %q", id, call.text)
			}
		}
		desk.outage(ctx, t, repoId, "README.md")
		runId := agent.Run().Id()
		record := desk.recorded(ctx, t, runId, desk.build.record(ctx, t, runId, userParDeskModelName(model)))
		record.checkCalls(t, "rollout", "notes", "cloned")
		userParResults(t, script.request(t, 1), "rollout", "notes", "cloned")
		closing.parRunShown(t, par15Enclave, "the agent's run", events, notes, "terraform: command not found", answer)
		agent.finish(t)
		closing.finish(ctx, t)
	})
}
