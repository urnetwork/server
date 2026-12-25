//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAR-15 on Community: Dana's phone runs her agent while the NAS that holds her network's store is off (R-HARN-13). The
// store, its holder and the phone are the variant world's, and her tablet, another device, says what landed.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The file the run writes, and the times the case allows.
const (
	par15StorePath = "plan.md"
	// where the seed may restart the NAS once more
	par15StoreCuts = 3
	// past the 45 seconds a peer may be silent and the dial after them
	par15StoreSilence = 90 * time.Second
	// past the 30 seconds before a device dials a holder that was just away again, and the dial after them
	par15StoreRedial = 90 * time.Second
)

// Dana's phone, the NAS that holds her network's store, and the tablet that reads what landed.
type par15Store struct {
	world   *userVariantWorld
	run     *userVariantRun
	closing *caseClose
	repoId  *sdk.Id
	tablet  *sidecar.Sidecar
	// the saves the store refused as they were made, before it went off, which the phone's queue still tells of
	refusedBefore int
	// when the NAS last went off, and for how long it was
	offAt   time.Time
	awayFor time.Duration
}

// The NAS goes off, and the phone learns it: only the store's holder answers a fresh read. The first read may still go out
// on a stream the NAS left, which the phone gives up once its peer has been silent for that long.
func (self *par15Store) away(ctx context.Context, t testing.TB) {
	t.Helper()
	self.offAt = time.Now()
	self.world.Nas.Stop()
	self.awaitAway(ctx, t)
}

// Waits until the phone's app knows that the NAS is off, as one opened meanwhile finds out.
func (self *par15Store) awaitAway(ctx context.Context, t testing.TB) {
	t.Helper()
	repo := self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	offlineCtx, cancel := context.WithTimeout(ctx, par15StoreSilence)
	defer cancel()
	for {
		_, err := repo.ReadHead(offlineCtx, &sidecar.EvsReadArgs{Path: par15StorePath, Fresh: true, NoWait: true}, io.Discard)
		if errors.Is(err, sidecar.ErrEvsHolderOffline) {
			return
		}
		if !errors.Is(err, sidecar.ErrSocketReset) {
			t.Fatalf("a fresh read with the NAS off answered %v", err)
		}
	}
}

// The NAS comes back, and the store answers from it again.
func (self *par15Store) back(ctx context.Context, t testing.TB) {
	t.Helper()
	self.world.Nas.Start(ctx, t)
	self.world.Nas.AwaitStorage(ctx, t, self.world.mode())
	self.awayFor = time.Since(self.offAt)
}

// How long a device that nobody waits at may take to find the NAS that came back. Each wait before it dials the holder
// again is twice the one before, so the one the NAS came back in is no longer than it was away and the first of them.
func (self *par15Store) redial() time.Duration {
	return par15StoreRedial + min(self.awayFor, sidecar.DefaultSidecarStorageSettings().HolderRetryMaxInterval)
}

// With chaos, the NAS goes off and comes back once more, where the seed picks.
func (self *par15Store) cut(ctx context.Context, t testing.TB, at uint64) {
	t.Helper()
	if !self.run.Chaos || self.run.Seed%par15StoreCuts != at {
		return
	}
	self.away(ctx, t)
	self.back(ctx, t)
	self.run.AddFaults(1)
}

// Waits until each device, which nobody waits at, has found the NAS that came back: a fresh read answers from it again.
func (self *par15Store) found(ctx context.Context, t testing.TB, cores ...*sidecar.Sidecar) {
	t.Helper()
	for _, core := range cores {
		repo := core.EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
		awaitPassiveVaultWithinT3(t, ctx, self.redial(), "a device to find the NAS again", func(ctx context.Context) (bool, error) {
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: par15StorePath, Fresh: true}, io.Discard)
			if errors.Is(err, sidecar.ErrEvsHolderOffline) || errors.Is(err, sidecar.ErrSocketReset) || ctx.Err() != nil {
				return false, nil
			}
			return err == nil, err
		})
	}
}

// Waits until no change of the phone's waits for the NAS, none of them refused since or in conflict.
func (self *par15Store) delivered(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.world.Phone.app.Core()
	evs := core.EvsClient()
	defer func() {
		if t.Failed() {
			status, err := evs.QueueStatus()
			t.Logf("the phone's queue is %+v, %v, and its storage %+v", status, err, core.StorageStatus())
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, self.redial(), "the phone's changes to reach the NAS", func(context.Context) (bool, error) {
		return evs.QueueCount() == 0, nil
	})
	if status, err := evs.QueueStatus(); err != nil || status.Conflicts != 0 || status.Refused != self.refusedBefore {
		t.Fatalf("the phone's queue ended as %+v, %v", status, err)
	}
}

// Waits until the tablet reads the plan at version with text, and holds its history to that many versions of the phone's.
func (self *par15Store) landed(ctx context.Context, t testing.TB, version uint64, text string) {
	t.Helper()
	repo, phoneId := self.tablet.EvsClient().Repo(sidecar.Id(self.repoId.Bytes())), self.world.Phone.app.Core().Identity().SidecarId
	args := &sidecar.EvsReadArgs{Path: par15StorePath, Fresh: true}
	var body bytes.Buffer
	var last error
	awaitPassiveVaultWithinT3(t, ctx, self.redial(), "the plan on the tablet", func(ctx context.Context) (bool, error) {
		body.Reset()
		var info *sidecar.EvsFileInfo
		if info, last = repo.ReadHead(ctx, args, &body); last != nil {
			return false, nil
		}
		return version <= info.Version, nil
	})
	if last != nil || body.String() != text {
		t.Fatalf("the tablet reads %q, %v", body.String(), last)
	}
	self.closing.Screens().Showed("the tablet", par15StorePath, body.String())
	self.closing.Screens().Says("the tablet", par15StorePath, text)
	history, err := repo.History(ctx, args)
	if err != nil || uint64(len(history.Versions)) != version || slices.ContainsFunc(history.Versions, func(row *sidecar.EvsHistoryVersion) bool {
		return row.SignerSidecarId != phoneId || row.Removed
	}) {
		t.Fatalf("the plan's history on the tablet is %+v, %v", history, err)
	}
}

// What an evs tool answers of a change that waits for the store's holder.
type par15Queued struct {
	Status  string `json:"status"`
	State   string `json:"state"`
	Version uint64 `json:"version"`
	QueueId string `json:"queue_id"`
	Content string `json:"content"`
}

// The answer of callId as the app shows it, which must be of a queued change.
func par15QueuedOf(t testing.TB, events []*sidecar.HarnessEvent, from int, callId string) *par15Queued {
	t.Helper()
	call := userParCallOf(t, events, from, callId)
	var envelope struct {
		Data par15Queued `json:"data"`
	}
	if err := json.Unmarshal([]byte(call.text), &envelope); call.failed || err != nil || envelope.Data.Status+envelope.Data.State != "queued" ||
		envelope.Data.QueueId == "" || envelope.Data.Version != 0 {
		t.Fatalf("%s with the NAS off answered %q", callId, call.text)
	}
	return &envelope.Data
}

// While the store's holder is away the run reads from the phone's cache, its writes queue, and it goes on to its end.
// Each write and the run's record land once when the holder is back.
func TestE2eUserPar15StoreAway(t *testing.T) {
	// the plan has one variant for PAR-15, and this Also of it takes a world of its own
	run := newUserVariantRun(t, "PAR-15", "default", userVariantStore)
	closing := openParClose(t, "PAR-15", "the run's model is the phone's own, and the hosted store, which a balance pays for, was asked nothing",
		"the tablet reads the run's signed record from the NAS")
	const name = "keeper"
	modelName := userParDeskModelName(name)
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{userParDeskModel(name, sidecar.HarnessStrengthStrong)}})
	if err != nil {
		t.Fatal(err)
	}
	parDeskExplain(t, model)
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop = false
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("PAR-15"))
		defer cancel()
		core := world.Phone.app.Core()
		store := &par15Store{world: world, run: run, closing: closing, tablet: world.AddPhone(ctx, t).app.Core()}

		monday, tuesday := privacy.Canary("The rehearsal is on Monday.")+"\n", privacy.Canary("The rehearsal is on Tuesday.")+"\n"
		wednesday := privacy.Canary("The rehearsal is on Wednesday.") + "\n"
		store.repoId, err = sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, store.repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		userVariantResult(ctx, t, "write the plan", func(callback sdk.SidecarResultCallback) {
			world.Phone.app.GetEvs().Write(store.repoId, par15StorePath, []byte(monday), "", callback)
		})
		vaultId := awaitWorldMemberVault(ctx, t, core.ConfigFollower(), world.Network.MemberId())
		store.landed(ctx, t, 1, monday)
		store.cut(ctx, t, 0)
		// both devices' records and the run's first read are taken with the store there
		store.found(ctx, t, core, store.tablet)

		desk := &userParDesk{settings: defaultUserParDeskSettings(), model: model, vaultId: vaultId}
		phone := &userParMachine{desk: desk, core: core, app: world.Phone.app, writer: prepareUserBotFileRecord(ctx, t, core)}
		desk.reader = prepareUserBotFileRecord(ctx, t, store.tablet)
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		if phone.harness, err = core.Harness(); err != nil {
			t.Fatal(err)
		}
		if phone.view, err = phone.app.NewHarness(`{}`); err != nil {
			t.Fatal(err)
		}
		agent, repoId := phone.open(ctx, t, "dana-planner", modelName), sidecar.Id(store.repoId.Bytes())

		// with the store there, the run reads the plan once, so the phone's cache holds it
		first := privacy.Canary("When is the rehearsal?")
		desk.script(t, agent.prompted(first, userParEvsRead("plan", repoId, par15StorePath)),
			agent.after("plan", &computetest.ScriptedTurn{Text: []string{"On Monday."}}))
		from := agent.prompt(t, first)
		if call := userParCallOf(t, agent.settled(t, from), from, "plan"); call.failed || !strings.Contains(call.text, strings.TrimSpace(monday)) {
			t.Fatalf("the plan reads %q", call.text)
		}
		store.cut(ctx, t, 1)

		// with the NAS off it reads the plan, moves it twice, the second on the first, and ends
		off := time.Now()
		store.away(ctx, t)
		second, answer := privacy.Canary("Move the rehearsal to Tuesday."), privacy.Canary("It waits for the NAS.")
		desk.planned(t, agent.prompted(second, userParEvsRead("cached", repoId, par15StorePath)),
			agent.after("cached", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{userParEvsWrite("move", repoId, par15StorePath, tuesday, 1)}}),
			agent.after("move", &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{userParEvsRead("moved", repoId, par15StorePath)}}),
			agent.after("moved", &computetest.ScriptedTurn{Text: []string{answer}}))
		from = agent.prompt(t, second)
		events := agent.settled(t, from)
		if call := userParCallOf(t, events, from, "cached"); call.failed || !strings.Contains(call.text, strings.TrimSpace(monday)) {
			t.Fatalf("with the NAS off the plan reads %q", call.text)
		}
		queued := par15QueuedOf(t, events, from, "move")
		if moved := par15QueuedOf(t, events, from, "moved"); moved.QueueId != queued.QueueId || !strings.Contains(moved.Content, strings.TrimSpace(tuesday)) {
			t.Fatalf("the waiting write reads back as %+v", moved)
		}

		// the app says what waits, and for whom, with no migration
		status := core.StorageStatus()
		if status.Queued == 0 || status.HolderReachable || status.Migrations != 0 || status.HolderId == nil || *status.HolderId != *world.Holder() {
			t.Fatalf("with the NAS off the storage shows %+v", status)
		}
		// the run goes on past the term of the claim on it, which the NAS can't renew (QD-2094)
		term := sidecar.DefaultHarnessSettings().SessionClaimDuration
		awaitPassiveVaultWithinT3(t, ctx, 2*term, "the NAS to have been off for longer than a claim on a run lasts", func(context.Context) (bool, error) {
			return term < time.Since(off), nil
		})
		third := privacy.Canary("No, to Wednesday.")
		desk.planned(t, agent.prompted(third, userParEvsCall("again", sidecar.HarnessToolEvsWrite, repoId, par15StorePath,
			fmt.Sprintf(`,"content":%q,"base_version":0,"base_queue_id":%q`, wednesday, queued.QueueId))),
			agent.after("again", &computetest.ScriptedTurn{Text: []string{answer}}))
		from = agent.prompt(t, third)
		if again := par15QueuedOf(t, agent.settled(t, from), from, "again"); again.QueueId == queued.QueueId {
			t.Fatal("the second write took the first one's place in the queue")
		}

		// the NAS comes back, and each change lands once, in order
		store.back(ctx, t)
		store.delivered(ctx, t)
		store.landed(ctx, t, 3, wednesday)
		store.cut(ctx, t, 2)
		// no other device took the session meanwhile, so it is the same run that answers now
		fourth, landed := privacy.Canary("Did it land?"), privacy.Canary("It did, on Wednesday.")
		desk.script(t, &computetest.ScriptedTurn{Match: &computetest.ScriptedMatch{Model: modelName, UserText: fourth}, Text: []string{landed}})
		from = agent.prompt(t, fourth)
		agent.settled(t, from)
		runId := agent.Run().Id()
		// a phone that first asked the NAS for its store's size while it was off keeps the run's texts until it asks again,
		// and with chaos the NAS may have been off once more just now, for the tablet that reads the signed run too
		store.found(ctx, t, core, store.tablet)
		userBot4PublishHistory(ctx, t, core, phone.writer)
		record := desk.recorded(ctx, t, runId, phone.record(ctx, t, runId, modelName))
		record.checkCalls(t, "plan", "cached", "move", "moved", "again")
		agent.finish(t)
		if remaining := model.Remaining(); remaining != 0 {
			t.Fatalf("the script kept %d turns no request took", remaining)
		}
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Fatalf("a Community network's content reached the hosted store: %+v", calls)
		}
		closing.parRunShown(t, "the phone", "the agent's run", agent.feed.shown(), first, second, third, fourth, answer, landed, strings.TrimSpace(wednesday))
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{world.Nas.Binding.SidecarId, core.Identity().SidecarId, store.tablet.Identity().SidecarId},
			repoId, vaultId)
		privacy.Check(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}
