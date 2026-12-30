//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-3's step 3 on the laptop alone: with the NAS off, its own agent reads what the laptop changed meanwhile. A run goes on
// while the store's holder is away, its reads from the device's cache and its queue, and a model that runs on the device needs
// nothing of the person's settings from the store (R-HARN-13, owner decision 1142). It is one run all along: Sam leaves it open,
// and once the laptop was switched off and on with the NAS away, the daemon takes it up again by itself when the store answers
// (DESIGN-COMPUTE 7.10, 24.7). Until then none starts there, which is decided and not built (20.5), and what waited waits on.
// TestE2eUserHome3 holds what an agent with a model elsewhere is told meanwhile, and TestE2eUserHome5 that a device started with
// the NAS off opens its own waiting change.
package sidecare2e

import (
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// the laptop's agent, by whose name Sam returns to its open run
	home3Reader = "sam-plans"
	home3AskFor = "Read me the plan"
	// what the terminal shows once it is in the run, whose id stands before it
	home3ReaderOpen = ". Type to prompt"
	// what ends the line of a run in ur harness runs that is open on the device asked
	home3RunOpenHere = ", open here"
	// Ctrl-D, after which the view says that the run stays open; /quit leaves without a word
	home3ReaderLeave = "\x04"
	// what a person is told of a store that another device of theirs holds and that is away
	home3HolderAway = "the store's holder is offline"
)

// Sam's laptop, whose own agent runs a model that the case scripts.
type home3LaptopReader struct {
	store   *home3Store
	model   *computetest.ScriptedModel
	closing *caseClose
	// the agent's run, once Sam opened it
	runId string
}

// Sam opens the agent's run at a terminal, the one that he left open where there is one, and asks for the plan; the agent reads
// the repo's file. He leaves with leave, after which the terminal shows left. Answers what the file's tool told the model. when
// names the visit in the prompt and the answer.
func (self *home3LaptopReader) visit(ctx context.Context, t testing.TB, when string, leave string, left string) string {
	t.Helper()
	laptop := self.store.laptop
	ask, answer, callId := home3AskFor+" "+when+".", "I have read it "+when+".", "read-"+strings.ReplaceAll(when, " ", "-")
	told := &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterToolCallId: callId}, Text: []string{answer}}
	if err := self.model.Script(&computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{AfterUserText: ask},
		ToolCalls: []*computetest.ScriptedToolCall{userParEvsRead(callId, sidecar.Id(self.store.repoId.Bytes()), home3Plan)}}, told); err != nil {
		t.Fatal(err)
	}
	args := []string{"harness", "--plain", "--agent=" + home3Reader}
	if self.runId == "" {
		args = append(args, "--model="+computetest.ScriptedModelDefaultName)
	}
	terminal := laptop.Terminal(ctx, t, args...)
	_, runId, named := strings.Cut(strings.TrimSuffix(terminal.Await(home3ReaderOpen), home3ReaderOpen), ", run ")
	if _, err := sidecar.ParseId(runId); !named || err != nil || self.runId != "" && runId != self.runId {
		t.Fatalf("%s the terminal is in run %q, and the agent's is %q: %v", when, runId, self.runId, err)
	}
	self.runId = runId
	terminal.Answer(ask)
	terminal.Await(answer)
	terminal.Answer(leave)
	terminal.Await(left)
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

// Reads the plan in the run and leaves it open, or closes it for good where last. The plan must be text, a change that waits
// for the NAS exactly where queued.
func (self *home3LaptopReader) reads(ctx context.Context, t testing.TB, when string, text string, queued bool, last bool) {
	t.Helper()
	leave, left := home3ReaderLeave, "the run stays open"
	if last {
		leave, left = "/close", ""
	}
	told := self.visit(ctx, t, when, leave, left)
	if !strings.Contains(told, strings.TrimSpace(text)) || strings.Contains(told, `"state":"queued"`) != queued {
		t.Fatalf("%s the laptop's own agent was told %q\n%s", when, told, self.store.laptop.recentLogs())
	}
}

// Sam returns to the run where the laptop was started with the NAS off, and is told that the store is away: the daemon can't read
// what the run recorded, and no agent starts without the vault either (20.5, whose other rule is decided and not built).
func (self *home3LaptopReader) waits(ctx context.Context, t testing.TB) {
	t.Helper()
	terminal := self.store.laptop.Terminal(ctx, t, "harness", "--plain", "--agent="+home3Reader, "--model="+computetest.ScriptedModelDefaultName)
	words, err := terminal.End()
	if err == nil || !strings.Contains(words, home3HolderAway) || strings.Contains(words, home3ReaderOpen) {
		t.Fatalf("with the NAS off the restarted laptop's agent answers %v: %q\n%s", err, words, self.store.laptop.recentLogs())
	}
	self.closing.Screens().Showed("laptop", "the agent of the restarted laptop", terminal.screen())
	self.closing.Screens().Says("laptop", "the agent of the restarted laptop", home3HolderAway)
}

// Waits until the laptop's daemon has the run open.
func (self *home3LaptopReader) awaitOpen(ctx context.Context, t testing.TB) {
	t.Helper()
	listed := ""
	defer func() {
		if t.Failed() {
			t.Logf("the laptop lists its runs as %s\n%s", listed, self.store.laptop.recentLog())
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop's daemon to take the agent's run up again", func(ctx context.Context) (bool, error) {
		words, err := self.store.laptop.run(ctx, "harness", "runs")
		listed = words
		return err == nil && slices.ContainsFunc(strings.Split(words, "\n"), func(line string) bool {
			return strings.HasPrefix(line, self.runId) && strings.HasSuffix(line, home3RunOpenHere)
		}), nil
	})
}

// The laptop's agent reads its own waiting change with the NAS off. The laptop's restart meanwhile loses neither the change,
// which lands once, nor the open run, which reads on once the NAS is back.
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
		// the close looks for the plan too, in what each service heard, and at the laptop's own terminal
		plan := privacy.Canary("the plan") + "\n"
		if status := store.write(ctx, t, laptop, home3Plan, plan, 0); status != "written" {
			t.Fatalf("a write with the NAS on is %s", status)
		}
		// the vault that keeps the sessions is made by Sam's yes, while the NAS is there to hold it
		installHome1Harness(ctx, t, laptop)
		reader := &home3LaptopReader{store: store, model: model, closing: closing}
		reader.reads(ctx, t, "with the NAS on", plan, false, false)
		base := store.awaitRead(ctx, t, laptop, home3Plan, plan)

		nas.Stop()
		store.awaitLaptopAway(ctx, t)
		changed := plan + privacy.Canary("the laptop's line") + "\n"
		if status := store.write(ctx, t, laptop, home3Plan, changed, base.Version); status != "queued" {
			t.Fatalf("with the NAS off the laptop's plan is %s", status)
		}
		reader.reads(ctx, t, "with the NAS off", strings.TrimPrefix(changed, plan), true, false)

		laptop.Stop()
		laptop.Start(ctx, t)
		// a daemon that started says that its store's holder was not asked yet, until its first call finds the NAS away
		words, err := laptop.run(ctx, "storage", "status")
		if err != nil || !strings.Contains(words, ", offline") && !strings.Contains(words, ", not asked yet") || !strings.Contains(words, "queued:") {
			t.Fatalf("with the NAS off the restarted laptop's ur storage status says %q, %v", words, err)
		}
		reader.waits(ctx, t)
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the restarted laptop to say that the NAS is offline", func(ctx context.Context) (bool, error) {
			words, err := laptop.run(ctx, "storage", "status")
			return err == nil && strings.Contains(words, ", offline") && strings.Contains(words, "queued:"), nil
		})

		// the NAS is back, and has the change once, as the laptop's
		store.plugIn(ctx, t)
		store.laptopDelivered(ctx, t)
		reader.awaitOpen(ctx, t)
		reader.reads(ctx, t, "after the restart", strings.TrimPrefix(changed, plan), false, true)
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
