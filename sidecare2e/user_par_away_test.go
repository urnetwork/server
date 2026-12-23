//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAR-5's store holder that is away. It runs in the variants' world (user_variant_world_test.go): Dana's network is on
// Community, her NAS, a stock `ur`, holds its store, and her laptop and phone are apps in this process.
package sidecare2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's agent asks for a note her phone wrote while the NAS that holds it is off. The read becomes a job at the
// limit, the agent goes on, and the note reaches it once the NAS is back. The laptop's claim on the run is the release's:
// on Community a run goes on while its store's holder is away (QD-2094).
func TestE2eUserPar5HolderAway(t *testing.T) {
	const name = "away"
	stock := readUserParStock(t, "PAR-5")
	t.Cleanup(func() { stock.report(t) })
	closing := openParClose(t, "PAR-5", "the run's model is the laptop's own, and the hosted store, which a balance pays for, was asked nothing",
		"the phone opens the run's signed record on the NAS and finds each read, job and result in it (checkRecord)")
	e2eTestEnv().Run(t, func(t testing.TB) {
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{
			Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)},
		})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop = false
		variant := newUserVariantWorld(t, settings)
		desk := &userParDesk{settings: defaultUserParDeskSettings(), stock: stock, random: stock.rand(), world: variant.World, space: variant.Space, model: model, stores: privacy.Capture}
		ctx, cancel := variant.World.StepContext(t.Context(), desk.settings.CaseTimeout)
		defer cancel()

		// Dana's repo of notes, which each of her devices may read
		phone, laptop := variant.Phone.app, variant.AddPhone(ctx, t).app
		created := userVariantResult(ctx, t, "create the notes", func(callback sdk.SidecarResultCallback) {
			phone.GetEvs().CreateRepo("general", "notes", false, callback)
		})
		notesId, err := sdk.ParseId(created)
		if err != nil {
			t.Fatal(err)
		}
		variant.Grant(ctx, t, notesId, variant.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		repoId, err := sidecar.IdFromBytes(notesId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		desk.vaultId = awaitWorldMemberVault(ctx, t, laptop.Core().ConfigFollower(), variant.Network.MemberId())
		machine := openUserParAwayLaptop(ctx, t, desk, laptop)
		agent := machine.open(ctx, t, "dana-notes", userParDeskModelName(name))
		builder := &userParBuilder{userParAgent: agent, ctx: ctx, desk: desk, repoId: repoId, jobCallIds: map[string]bool{}}

		// a run with an added outage loses the NAS twice
		rounds, read := 1, []string{}
		if stock.chaos {
			rounds = 2
		}
		for round := 1; round <= rounds; round++ {
			path, text := fmt.Sprintf("note-%d.md", round), privacy.Capture.CanaryText(fmt.Sprintf("what Dana's phone wrote %d", round))
			userVariantResult(ctx, t, "write a note on the phone", func(callback sdk.SidecarResultCallback) {
				phone.GetEvs().Write(notesId, path, []byte(text+"\n"), "", callback)
			})
			builder.testHolderAway(t, variant.Nas, round, path, text)
			read = append(read, text)
			// the phone writes the next note, and reads the record at the end
			awaitUserParStoreBack(ctx, t, phone.Core(), repoId, variant.Nas)
			if 1 < round {
				stock.cuts++
			}
		}

		runId := agent.Run().Id()
		builder.checkMeter(t)
		agent.finish(t)
		userBot4PublishHistory(ctx, t, machine.core, machine.writer)
		desk.reader = prepareUserBotFileRecord(ctx, t, phone.Core())
		builder.checkRecord(t, machine.record(ctx, t, runId, builder.model))
		if remaining := model.Remaining(); remaining != 0 {
			t.Fatalf("the script kept %d turns no request took", remaining)
		}
		if calls := append(variant.Ingress.Calls("", "evs", ""), variant.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's content reached the hosted store: %+v", calls)
		}
		closing.parRunShown(t, "laptop", "the agent's run", agent.feed.shown(), read...)
		closing.keepsItsOwnStore(variant.Network, []sidecar.Id{variant.Nas.Binding.SidecarId, laptop.Core().Identity().SidecarId, phone.Core().Identity().SidecarId},
			repoId, desk.vaultId)
		privacy.Check(ctx, t)
		closing.finish(ctx, t)
		stock.completed = true
	})
}

// Dana's laptop as one of the desk's computers: the app in this process, with the case's model on it.
func openUserParAwayLaptop(ctx context.Context, t testing.TB, desk *userParDesk, app *sdk.Sidecar) *userParMachine {
	t.Helper()
	machine := &userParMachine{desk: desk, core: app.Core(), app: app}
	machine.writer = prepareUserBotFileRecord(ctx, t, machine.core)
	if err := machine.core.SetInferLocalEngine(desk.model); err != nil {
		t.Fatal(err)
	}
	var err error
	if machine.harness, err = machine.core.Harness(); err != nil {
		t.Fatal(err)
	}
	if machine.view, err = app.NewHarness(`{}`); err != nil {
		t.Fatal(err)
	}
	desk.laptop = machine
	return machine
}

// The time the design gives a store that is back: a stream from before it went ends once its peer was silent for
// PeerSilenceTimeout (§6.7), and a device that took the store for away asks again after HolderRetryInterval.
func userParStoreBackLimit() time.Duration {
	return sidecar.DefaultSidecarProtocolSettings().PeerSilenceTimeout + sidecar.DefaultSidecarStorageSettings().HolderRetryInterval
}

// Waits until a device that saw the NAS go away reaches its store again. Each device asks on its own time, and a list of
// what the store holds now answers at once that the NAS is away.
func awaitUserParStoreBack(ctx context.Context, t testing.TB, core *sidecar.Sidecar, repoId sidecar.Id, nas *userVariantNative) {
	t.Helper()
	backCtx, cancel := context.WithTimeout(ctx, userParStoreBackLimit())
	defer cancel()
	if err := s5Wait(backCtx, func() error {
		_, err := core.EvsClient().Repo(repoId).List(backCtx, &sidecar.EvsReadArgs{Fresh: true})
		return err
	}); err != nil {
		t.Fatalf("the device does not reach the NAS that came back: %v\n%s", err, nas.recentLogs())
	}
}

// One read of path while the NAS is off, and its result once the NAS is back.
func (self *userParBuilder) testHolderAway(t testing.TB, nas *userVariantNative, round int, path, text string) {
	t.Helper()
	id := fmt.Sprintf("read-%d", round)
	prompt := fmt.Sprintf("Read note %d to me.", round)
	const waiting = "Your NAS is away. I'll read it to you when it is back."
	answer := fmt.Sprintf("Note %d is what your phone wrote.", round)
	self.desk.private(prompt, waiting, answer)
	script := self.desk.script(t, self.prompted(prompt, userParEvsRead(id, self.repoId, path)),
		self.after(id, &computetest.ScriptedTurn{Text: []string{waiting}}),
		self.told("Job result\n", &computetest.ScriptedTurn{Text: []string{answer}}))
	nas.Stop()
	from := self.prompt(t, prompt)
	job := self.awaitJob(t, from, id, "the read to become a job", userParJobStarted)
	events := self.settled(t, from)
	ended := userParIndex(events, from, sidecar.HarnessEventAgentSettled, "")
	view := readUserParJob[userParJobView](t, userParResults(t, script.request(t, 1), id)[0].Text())
	if view.Job != job.Job || strings.Contains(userParCallOf(t, events, from, id).text, text) {
		t.Fatalf("while the NAS was off, the read answered %+v", view)
	}
	self.awaitActivity(self.ctx, t, "the run to show the read as its running job", func(run *sidecar.HarnessRunActivity) bool {
		return len(run.Jobs) == 1 && run.Jobs[0].Id == job.Job && run.Jobs[0].Status == "running"
	})

	nas.Start(self.ctx, t)
	limit, back := userParStoreBackLimit(), time.Now()
	func() {
		defer func() {
			took := time.Since(back)
			t.Logf("the read had %s from the NAS's return", took.Round(time.Millisecond))
			if t.Failed() || limit/2 < took {
				t.Logf("the NAS came back so:\n%s", nas.recentLogs())
			}
		}()
		events = self.settledWithin(t, limit, ended+1)
	}()
	messages := userParJobMessages(t, script.request(t, 2), id)
	if len(messages) != 1 || messages[0].Job != job.Job || messages[0].Error || !strings.Contains(messages[0].Result, text) {
		t.Fatalf("the agent heard of the read as %+v", messages)
	}
	if !userParJobTold(events, from, id) {
		t.Fatal("the app did not show the note arrive")
	}
	self.awaitActivity(self.ctx, t, "the run to show no job", func(run *sidecar.HarnessRunActivity) bool { return len(run.Jobs) == 0 })
}
