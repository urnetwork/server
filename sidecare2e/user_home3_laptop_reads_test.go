//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-3's step 3 on the laptop alone: with the NAS off, its own agent reads what it changed meanwhile. A model that runs on
// the device needs nothing of the person's settings from the store, so it reads on from the device's cache and its queue
// (R-HARN-13), and a session that the person works on starts while the store doesn't answer (owner decision 1142), also once
// the laptop was switched off and on. TestE2eUserHome3 holds what an agent with a model elsewhere is told meanwhile.
package sidecare2e

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// the laptop's agent, which has a name so that each of its sessions is this one's
	home3Reader = "sam-plans"
	home3AskFor = "Read me the plan"
)

// Sam's laptop, whose own agent runs a model that the case scripts.
type home3LaptopReader struct {
	store   *home3Store
	model   *computetest.ScriptedModel
	closing *caseClose
}

// One session of the laptop's agent at a terminal: Sam asks for the plan, the agent reads the repo's file, and the session
// ends. Answers what the file's tool told the model. when names the session in the prompt and the answer.
func (self *home3LaptopReader) session(ctx context.Context, t testing.TB, when string) string {
	t.Helper()
	laptop := self.store.laptop
	ask, answer, callId := home3AskFor+" "+when+".", "I have read it "+when+".", "read-"+strings.ReplaceAll(when, " ", "-")
	told := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: callId}, Text: []string{answer}}
	if err := self.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: ask},
		ToolCalls: []*computetest.ScriptedToolCall{userParEvsRead(callId, sidecar.Id(self.store.repoId.Bytes()), home3Plan)}}, told); err != nil {
		t.Fatal(err)
	}
	terminal := laptop.Terminal(ctx, t, "harness", "--plain", "--agent="+home3Reader, "--model="+computetest.ScriptedModelDefaultName)
	terminal.Await("Type to prompt")
	terminal.Answer(ask)
	terminal.Await(answer)
	terminal.Answer("/close")
	if words, err := terminal.End(); err != nil {
		t.Fatalf("the laptop's session %s ended with %v: %q\n%s", when, err, words, laptop.recentLogs())
	}
	call := self.model.Took(told)
	if call == nil || self.model.Remaining() != 0 {
		t.Fatalf("the laptop's agent %s left %d turns of its script\n%s", when, self.model.Remaining(), laptop.recentLogs())
	}
	self.closing.Screens().Showed("laptop", "the session "+when, terminal.screen())
	self.closing.Screens().Says("laptop", "the session "+when, answer)
	return userParResults(t, call, callId)[0].Text()
}

// Reads the plan in a session of its own, which must be text, a change that waits for the NAS exactly where queued.
func (self *home3LaptopReader) reads(ctx context.Context, t testing.TB, when string, text string, queued bool) {
	t.Helper()
	told := self.session(ctx, t, when)
	if !strings.Contains(told, strings.TrimSpace(text)) || strings.Contains(told, `"state":"queued"`) != queued {
		t.Fatalf("%s the laptop's own agent was told %q\n%s", when, told, self.store.laptop.recentLogs())
	}
}

// The laptop reads its own waiting change with the NAS off, before and after a restart, and the change lands once.
func TestE2eUserHome3LaptopReadsOn(t *testing.T) {
	binary := os.Getenv(userSite3DeskBinaryEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur whose local model a case scripts via %s (testdata/native_model/build.sh)", userSite3DeskBinaryEnv)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	closing := openParClose(t, "HOME-3", "the agent's model is the laptop's own, and the hosted store, which a balance pays for, was asked nothing",
		"the NAS's own agent reads the plan that landed, and the case holds what each session read")
	t.Setenv(nativePublicTlsBinaryEnv, binary)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := home3Settings()
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("HOME-3"))
		defer cancel()
		world.SignUp(ctx, t)
		world.Laptop = world.openNative(ctx, t, userVariantLaptop)
		laptop := world.Laptop
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
		model := home2LaptopModel(ctx, t, laptop)
		designateHome3Nas(ctx, t, world)
		world.JoinNative(ctx, t, laptop)
		nas := world.Nas

		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		store := &home3Store{world: world, run: run, laptop: laptop, repoId: journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("repo name"))}
		plan := privacy.Capture.CanaryText("the plan") + "\n"
		if status := store.write(ctx, t, laptop, home3Plan, plan, 0); status != "written" {
			t.Fatalf("a write with the NAS on is %s", status)
		}
		// the vault that keeps the sessions is made by Sam's yes, while the NAS is there to hold it
		installHome1Harness(ctx, t, laptop)
		reader := &home3LaptopReader{store: store, model: model, closing: closing}
		reader.reads(ctx, t, "with the NAS on", plan, false)
		base := store.awaitRead(ctx, t, laptop, home3Plan, plan)

		nas.Stop()
		store.awaitLaptopAway(ctx, t)
		changed := plan + privacy.Capture.CanaryText("the laptop's line") + "\n"
		if status := store.write(ctx, t, laptop, home3Plan, changed, base.Version); status != "queued" {
			t.Fatalf("with the NAS off the laptop's plan is %s", status)
		}
		reader.reads(ctx, t, "with the NAS off", strings.TrimPrefix(changed, plan), true)

		laptop.Stop()
		laptop.Start(ctx, t)
		reader.reads(ctx, t, "after the restart", strings.TrimPrefix(changed, plan), true)
		if words, err := laptop.run(ctx, "storage", "status"); err != nil || !strings.Contains(words, ", offline") || !strings.Contains(words, "queued:") {
			t.Fatalf("with the NAS off the restarted laptop's ur storage status says %q, %v", words, err)
		}

		// the NAS is back, and has the change once, as the laptop's
		store.plugIn(ctx, t)
		store.laptopDelivered(ctx, t)
		landed := store.awaitRead(ctx, t, nas, home3Plan, changed)
		if landed.Version != base.Version+1 || landed.SignerId != laptop.Binding.SidecarId.String() {
			t.Errorf("the plan landed as version %d by %s, over version %d", landed.Version, landed.SignerId, base.Version)
		}
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's content reached the hosted store: %+v", calls)
		}
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{nas.Binding.SidecarId, laptop.Binding.SidecarId}, sidecar.Id(store.repoId.Bytes()))
		privacy.Check(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}
