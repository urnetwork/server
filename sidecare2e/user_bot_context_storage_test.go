//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// BOT-4's history share: context history that fills its share of the network's storage stops leaving the phone while
// everything else still lands, the app names the largest runs, and erasing one lets the rest go on.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const (
	// the storage of Dana's network, a few dozen runs' worth: a limit of its own, since a compute plan's hosted store has
	// none. The tenth of it that history leaves free holds the run that passed the cap, what the two after it write
	// that is no history (headers, transcripts, index files) and what the network keeps besides. Of 8 MiB these took the
	// whole tenth now and then, 838 KB, with the bodies held back as they should be, and left the person's file no room
	userBot4ShareByteCount = 12 * 1024 * 1024
	// how long the store gathers what it took before it reports it, so the count the app reads follows each run
	userBot4ShareUsageWindow = time.Second
	// how often a wait asks the app for her list, which reads from the store who has each run open: 20 times a second made
	// more reads than the world's recorder of the store's usage keeps
	userBot4ShareListInterval = 200 * time.Millisecond
	// the most runs the journey takes to fill it
	userBot4ShareRunCount = 64
	// each prompt's bytes
	userBot4SharePromptByteCount = 64 * 1024
	// the prompts of the runs before the warning, long, so that they fill the greater share in no more runs
	userBot4ShareFillPromptByteCount = 96 * 1024
	// the prompts of the runs after the warning, short, so that the run which passes the cap passes it by little: each run
	// past it still writes what is no history, its headers, its transcript and its index files, over 200 KB in the store
	userBot4ShareLastPromptByteCount = 16 * 1024
	// the prompt of a run past the share, short enough to stay in its node, so it waits on the phone whole
	userBot4ShareHeldPromptByteCount = 4 * 1024
	// the prompts of the run Dana later erases, and each one's bytes, more than any other run's
	userBot4ShareLargestCount           = 4
	userBot4ShareLargestPromptByteCount = 96 * 1024
	// a window that holds the largest run whole, so none of it is compacted
	userBot4ShareWindow = 256 * 1024
	userBot4ShareNote   = "The rehearsal key is with the stage manager.\n"
)

// One run's prompt: seeded words no compression shortens much, few enough to fit the phone's model.
func userBot4SharePrompt(random *rand.Rand, index int, byteCount int) string {
	data := make([]byte, byteCount/2)
	for i := range data {
		data[i] = byte(random.UintN(256))
	}
	return fmt.Sprintf("Keep rehearsal log %d: %s", index, hex.EncodeToString(data))
}

// One finished run of promptCount prompts of promptByteCount bytes each on the phone, closed.
func userBot4ShareRun(ctx context.Context, t testing.TB, harness *sidecar.Harness, view *sdk.SidecarHarness, model *computetest.ScriptedModel,
	random *rand.Rand, index int, promptCount int, promptByteCount int) sidecar.Id {
	t.Helper()
	// one tool: the list of all that a phone has is longer than a node (16 KiB), so past the share its text would be kept
	// by its hash and size too, and no call of a run rebuilt exactly (DESIGN-COMPUTE §24.5, §24.10)
	agentId, err := view.NewAgent(userBot4Json(t, map[string]any{"name": fmt.Sprintf("dana-log-%d", index), "model": bot4PhoneModel, "tools": []string{"read"}}))
	if err != nil {
		t.Fatal(err)
	}
	agent := userBot4Agent(t, harness, agentId)
	defer agent.Close()
	for range promptCount {
		if err := model.Script(userBot4Turn(bot4PhoneModel, fmt.Sprintf("Keep rehearsal log %d:", index), fmt.Sprintf("Log %d is kept.", index))); err != nil {
			t.Fatal(err)
		}
		if err := view.Prompt(agentId, userBot4SharePrompt(random, index, promptByteCount)); err != nil {
			t.Fatal(err)
		}
		userBot4Idle(ctx, t, agent)
	}
	if model.Remaining() != 0 {
		t.Fatalf("log %d did not reach the phone's model", index)
	}
	return agent.Run().Id()
}

// Waits until the app shows the network's stored bytes as its store counts them: every byte the store took before this
// call among them, and behind by less than a run, since other writes go on.
func userBot4AwaitStored(ctx context.Context, t testing.TB, world *World, networkId server.Id, runs func() *sidecar.SessionSizes) *sidecar.SessionSizes {
	t.Helper()
	// the store reports what it took in windows, a segment's stored bytes no later than the octets that brought them
	// (§20.6), so its count holds the last run once it has reported all that has crossed it so far
	counted := connect.Id(networkId)
	crossedByteCount := world.evsUsage.TransferByteCount(counted)
	if err := worldAwaitEvsUsage(ctx, world.evsUsage, func() bool {
		reportedByteCount, _ := world.evsUsage.Reported(counted)
		return crossedByteCount <= reportedByteCount
	}); err != nil {
		t.Fatalf("the store did not report the last run's bytes: %v", err)
	}
	var sizes *sidecar.SessionSizes
	awaitPassiveVaultEveryT3(t, ctx, 30*time.Second, userBot4ShareListInterval, "the network's count of its storage in the app", func(ctx context.Context) (bool, error) {
		sizes = runs()
		stored, err := worldNetworkStoredByteCount(ctx, networkId)
		behind := stored - sizes.Caps.NetworkUsed
		return err == nil && !sizes.Caps.NetworkUsedEstimated && 0 <= behind && behind < userBot4SharePromptByteCount, err
	})
	return sizes
}

// The run was sent a prompt of promptByteCount bytes past the share, where a text that needs a blob of its own is kept
// by its hash and size alone and its run says so (DESIGN-COMPUTE §24.10). Its nodes left the phone like any others.
func userBot4ShareOmitted(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId, runId sidecar.Id, promptByteCount int) {
	t.Helper()
	run, err := record.SessionReader().Open(ctx, vaultId, runId)
	if err != nil {
		t.Fatalf("open the long run on the laptop: %v", err)
	}
	omitted := []uint64{}
	for _, node := range run.Nodes {
		if node.State != sidecar.RecordEntryLive || node.Body == nil || node.Invalid != nil {
			t.Fatalf("a node of the long run did not leave the phone: %v, %v", node.State, node.Invalid)
		}
		for _, part := range node.Body.GetParts() {
			if part.GetOmitted() {
				omitted = append(omitted, part.GetSize())
			}
		}
	}
	if len(run.Blobs) != 0 || !slices.Equal(omitted, []uint64{uint64(promptByteCount)}) {
		t.Errorf("the long run has %d blobs and omits texts of %d bytes, wanted its prompt of %d alone", len(run.Blobs), omitted, promptByteCount)
	}
	// its call is signed all the same, over a context that says what it cannot show (DESIGN-COMPUTE §24.10)
	if len(run.Calls) != 1 {
		t.Fatalf("the long run has %d signed model calls, wanted its one", len(run.Calls))
	}
	rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: run, Call: run.Calls[0]})
	if err != nil {
		t.Fatalf("rebuild the long run's call: %v", err)
	}
	if rebuilt.Check != sidecar.SessionCheckInexact || rebuilt.Exact || rebuilt.Fault != "" || rebuilt.Omitted != 1 || rebuilt.Request == nil ||
		!bytes.Equal(rebuilt.RequestSha256[:], rebuilt.CallSha256) {
		t.Fatalf("the long run's call rebuilt as %s, exact=%t, fault=%q, with %d omitted parts: %s", rebuilt.Check, rebuilt.Exact, rebuilt.Fault, rebuilt.Omitted, rebuilt.Why)
	}
	userBot4CallContains(t, rebuilt, []string{fmt.Sprintf("[omitted: %d, sha256 ", promptByteCount)}, nil)
	gaps := []string{}
	entries, _ := record.Reader().EntriesOfKinds(vaultId, 0, sidecar.RecordKindCoverage)
	for _, entry := range entries {
		coverage := &protocol.Coverage{}
		if err := proto.Unmarshal(entry.Body, coverage); err != nil {
			t.Fatalf("read a run's coverage: %v", err)
		}
		if bytes.Equal(coverage.GetRunId(), runId[:]) {
			gaps = append(gaps, coverage.GetGaps()...)
		}
	}
	if !slices.Contains(gaps, sidecar.RecordCoverageGapOversize) {
		t.Errorf("the long run's coverage does not say that its prompt was left out: %q", gaps)
	}
	if slices.ContainsFunc(gaps, func(gap string) bool { return strings.HasPrefix(gap, sidecar.RecordCoverageGapMissedEvent) }) {
		t.Errorf("the long run's coverage counts its signed call as missed: %q", gaps)
	}
}

// Dana's history fills its share. The app warns and names the largest run, then history stops leaving the phone while
// the run still answers and other writes land. She erases that run. A hosted store counts erased bytes until it compacts
// (owner decision 247), so what was held back leaves once her storage grows.
func TestE2eUserBot4Storage(t *testing.T) {
	run := newUserVariantRun(t, "BOT-4", "hosted")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		model := newUserBot4WindowModel(t, true, userBot4ShareWindow)
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) { settings.EvsUsageWindow = userBot4ShareUsageWindow })
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		network := userStoreNetwork(ctx, t, world, 1)
		laptop := network.Owner()
		liftLimit, err := worldSetNetworkLimit(ctx, network.NetworkId, "storage", userBot4ShareByteCount)
		if err != nil {
			t.Fatal(err)
		}
		defer liftLimit()
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		phone := openUserSdkPhoneWithApp(ctx, t, space, root, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings, func(settings *sidecar.SidecarSettings) {
				settings.Session.CapCheckInterval = time.Second
				// so the phone sees her storage grow
				settings.Session.LimitReadInterval = time.Second
				settings.Harness.RetryCount = 1
			})
			if err != nil {
				t.Fatal(err)
			}
			return app
		}, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		core := phone.app.Core()
		repoId, err := sidecar.ParseId(userStoreCreateRepo(ctx, t, network, phone.app.GetEvs(), "rehearsal").String())
		if err != nil {
			t.Fatal(err)
		}
		// Dana's phone starts her history, so it administers the vault and may erase in it
		memberId := network.Owner().MemberId
		vaultId := awaitWorldMemberVault(ctx, t, core.ConfigFollower(), memberId)
		awaitWorldRepoKeys(t, ctx, world, network, repoId, vaultId)
		if _, err := core.ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		vaultKey, err := laptop.Gkm.CurrentRepoKey(ctx, vaultId)
		if err != nil || vaultKey == nil {
			t.Fatalf("read the vault's generation on the laptop: %v", err)
		}
		userBot4AwaitVaultGeneration(ctx, t, core, core.Identity().SidecarId, vaultId, vaultKey)
		record := prepareUserBotFileRecord(ctx, t, core)
		harness, view := userBot4Harness(t, core, model), userBot4PhoneView(t, phone.app)
		runs := func() *sidecar.SessionSizes {
			t.Helper()
			return userBot4Decode[sidecar.SessionSizes](t, func() (string, error) { return view.Runs(`{"by_size":true}`) })
		}

		// Dana works until the app warns. The first run is the largest. A chaos run loses evs's answer to a push of her
		// history, whose bytes count once, or below to her erasure
		filled := run.Disturb(t, world, 0, 2, userLostPush(1, vaultId))
		// a fixed seed, so that every run writes prompts of the same sizes
		random := rand.New(rand.NewPCG(4, 4))
		largestId := userBot4ShareRun(ctx, t, harness, view, model, random, 0, userBot4ShareLargestCount, userBot4ShareLargestPromptByteCount)
		index := 1
		sizes := runs()
		defer func() {
			if t.Failed() {
				t.Logf("after %d runs the history's caps were %+v", index, sizes.Caps)
			}
		}()
		filled()
		if sizes.Caps == nil || sizes.Caps.StorageLimit != userBot4ShareByteCount || sizes.Caps.Warning != "" || sizes.Caps.Capped() {
			t.Fatalf("one run already fills the history's share: %+v", sizes.Caps)
		}
		// each run waits for the app's count of the one before it, so that the store is never full before the app knows
		for ; sizes.Caps.Warning == "" && index < userBot4ShareRunCount; index += 1 {
			userBot4ShareRun(ctx, t, harness, view, model, random, index, 1, userBot4ShareFillPromptByteCount)
			userBot4Flush(ctx, t, record)
			sizes = userBot4AwaitStored(ctx, t, world, network.NetworkId, runs)
		}
		if sizes.Caps.Warning == "" || len(sizes.Largest) == 0 || sizes.Largest[0].RunId != largestId {
			t.Fatalf("after %d runs the app does not warn and name the largest: %+v, largest %+v", index, sizes.Caps, sizes.Largest)
		}
		// a hosted network counts erased bytes, so the app offers no expiry as the way to free room (DESIGN-COMPUTE §24.10)
		if sizes.Caps.Warning != sidecar.SessionCapNetwork || sizes.Caps.ExpiryNeed != 0 {
			t.Errorf("the app warns at the %s cap and offers to free %d bytes that the network would still count", sizes.Caps.Warning, sizes.Caps.ExpiryNeed)
		}
		for sizes = userBot4AwaitStored(ctx, t, world, network.NetworkId, runs); !sizes.Caps.Capped() && index < userBot4ShareRunCount; index += 1 {
			userBot4ShareRun(ctx, t, harness, view, model, random, index, 1, userBot4ShareLastPromptByteCount)
			userBot4Flush(ctx, t, record)
			sizes = userBot4AwaitStored(ctx, t, world, network.NetworkId, runs)
		}
		if !sizes.Caps.Capped() {
			t.Fatalf("%d runs did not fill the history's share: %+v", index, sizes.Caps)
		}

		// history stops here: the runs answer, their bodies wait on the phone, and every other write lands
		heldId := userBot4ShareRun(ctx, t, harness, view, model, random, index, 1, userBot4ShareHeldPromptByteCount)
		index += 1
		longIndex := index
		longId := userBot4ShareRun(ctx, t, harness, view, model, random, longIndex, 1, userBot4SharePromptByteCount)
		index += 1
		userBot4Flush(ctx, t, record)
		sizes = runs()
		if sizes.Caps.HeldBodyCount == 0 || sizes.Caps.HeldByteCount == 0 {
			t.Fatalf("a run past the share left the phone: %+v", sizes.Caps)
		}
		laptopRecord := prepareUserBotFileRecord(ctx, t, laptop.Sidecar())
		if err := laptopRecord.Reader().Sync(ctx, vaultId); err != nil {
			t.Fatal(err)
		}
		if plan, err := laptop.Sidecar().SessionContinue(); err != nil {
			t.Fatal(err)
		} else if _, err := plan.Plan(ctx, &sidecar.SessionContinueSpec{RunId: heldId, Model: bot4PhoneModel}); !errors.Is(err, sidecar.ErrSessionContinueUnheld) {
			t.Fatalf("the laptop continued a run whose history waits on the phone: %v", err)
		}
		if _, err := core.EvsClient().Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: "note.txt",
			Content: strings.NewReader(userBot4ShareNote), Size: int64(len(userBot4ShareNote))}); err != nil {
			t.Fatalf("a file stopped landing with the history: %v", err)
		}
		var note bytes.Buffer
		if _, err := laptop.Sidecar().EvsClient().Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "note.txt", Fresh: true}, &note); err != nil || note.String() != userBot4ShareNote {
			t.Fatalf("the laptop did not read the phone's file: %v", err)
		}

		// Dana erases the run the warning names, exactly as the app listed it
		if len(sizes.Largest) == 0 || sizes.Largest[0].RunId != largestId {
			t.Fatalf("past the share the app does not name the largest run: %+v", sizes.Largest)
		}
		full, largest := *sizes.Caps, *sizes.Largest[0]
		defer func() {
			if t.Failed() {
				t.Logf("the largest run was %+v, and before its erasure the caps were %+v", largest, full)
			}
		}()
		plan := userBot4Decode[sidecar.SessionPrunePlan](t, func() (string, error) {
			return view.PrunePlan(userBot4Json(t, &sidecar.SessionPruneSpec{RunId: &largestId}))
		})
		if plan.LogId != vaultId || len(plan.Items) == 0 || len(plan.Missing) != 0 || slices.ContainsFunc(plan.Items, func(item *sidecar.SessionPruneItem) bool { return item.Erased }) {
			t.Fatalf("the app's list of what the erasure takes: %+v", plan)
		}
		entryIds := []sidecar.Id{}
		for _, item := range plan.Items {
			entryIds = append(entryIds, item.EntryId)
		}
		pruning := run.Disturb(t, world, 1, 2, userLostPush(1, vaultId))
		pruned := userBot4Decode[sidecar.SessionPruned](t, func() (string, error) {
			return view.Prune(userBot4Json(t, &sidecar.SessionPruneSpec{LogId: &vaultId, EntryIds: entryIds}))
		})
		pruning()
		slices.SortFunc(entryIds, func(a, b sidecar.Id) int { return a.Cmp(b) })
		slices.SortFunc(pruned.Erased, func(a, b sidecar.Id) int { return a.Cmp(b) })
		if !slices.Equal(pruned.Erased, entryIds) || len(pruned.ErasureIds) == 0 {
			t.Fatalf("the erasure took %d entries of the %d listed", len(pruned.Erased), len(entryIds))
		}
		if sizes = runs(); !sizes.Caps.Capped() || sizes.Caps.HeldBodyCount == 0 {
			t.Fatalf("held history left for a store that still counts the erased bytes: %+v", sizes.Caps)
		}
		// Dana takes more storage
		if _, err := worldSetNetworkLimit(ctx, network.NetworkId, "storage", 2*userBot4ShareByteCount); err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultEveryT3(t, ctx, 30*time.Second, userBot4ShareListInterval, "the held history to leave the phone", func(ctx context.Context) (bool, error) {
			sizes = runs()
			if sizes.Caps.HeldBodyCount == 0 {
				return true, flushCaseRecord(ctx, record)
			}
			err := flushCaseRecord(ctx, record)
			// the erasure's own bytes may have filled the old storage, which the store holds the network to until it reads
			// the new one
			if refusal := (*sidecar.RecordStreamRefusal)(nil); errors.As(err, &refusal) && refusal.Code == protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_LIMIT {
				err = nil
			}
			return false, err
		})
		userBot4Rebuild(ctx, t, laptopRecord, vaultId, heldId, core.Identity().SidecarId, bot4PhoneModel, 1)
		userBot4ShareOmitted(ctx, t, laptopRecord, vaultId, longId, len(userBot4SharePrompt(random, longIndex, userBot4SharePromptByteCount)))

		// the erased run keeps its signed headers and nothing else (RECORD.md section 8), on the phone's list and the laptop
		headerByteCount := int64(0)
		for _, entryId := range entryIds {
			entry, ok := laptopRecord.Reader().Entry(vaultId, entryId)
			if !ok {
				t.Fatalf("the laptop lost the header of the erased entry %s", entryId)
			}
			if entry.State != sidecar.RecordEntryErased || len(entry.Body) != 0 || len(entry.Salt) != 0 {
				t.Errorf("the laptop still holds an erased entry of kind %d as %v, %d bytes of its body", entry.Kind(), entry.State, len(entry.Body))
			}
			if kind := entry.Kind(); kind == sidecar.RecordKindSessionEntry || kind == sidecar.RecordKindSessionBlob {
				headerByteCount += int64(len(entry.SignedBytes))
			}
		}
		at := slices.IndexFunc(sizes.Runs, func(run *sidecar.SessionRunSize) bool { return run.RunId == largestId })
		if at < 0 {
			t.Fatal("the app's list lost the erased run")
		}
		if left := sizes.Runs[at]; left.NodeCount != largest.NodeCount || left.BlobCount != largest.BlobCount ||
			left.ErasedCount != left.NodeCount+left.BlobCount || left.ByteCount() != headerByteCount {
			t.Errorf("the erased run still holds more than its headers' %d bytes: %+v", headerByteCount, left)
		}

		// the vault out of reach: the app says so and shows nothing partial
		spec := userBot4Json(t, &sidecar.SessionContinueSpec{RunId: heldId, Model: bot4PhoneModel})
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		text, err := view.ContinuePlan(spec)
		var refusal *sidecar.RecordStreamRefusal
		if text != "" || !errors.As(err, &refusal) || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_UNAVAILABLE {
			t.Fatalf("with the vault out of reach the app answered %q, %v", text, err)
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if plan := userBot4Decode[sidecar.SessionContinuePlan](t, func() (string, error) { return view.ContinuePlan(spec) }); plan.RunId != heldId || plan.Cut || plan.Live {
			t.Fatalf("the run after the vault's return: %+v", plan)
		}
		const erased = "erased conversation"
		closing.Effects().Did(erased, largestId.String())
		closing.Effects().Read(erased, func(context.Context) ([]string, error) {
			answer, err := view.Runs("{}")
			if err != nil {
				return nil, err
			}
			left := &sidecar.SessionSizes{}
			if err := json.Unmarshal([]byte(answer), left); err != nil {
				return nil, err
			}
			ids := []string{}
			for _, run := range left.Runs {
				if 0 < run.ErasedCount {
					ids = append(ids, run.RunId.String())
				}
			}
			return ids, nil
		})
		showUserBotOutput(closing, "phone", "the warning past the share", userBot4Json(t, full), full.Warning)
		showUserBotOutput(closing, "laptop", "the phone's note", note.String(), strings.TrimSpace(userBot4ShareNote))
		plantUserBotWords(closing, map[string][]string{"a file's text": {strings.TrimSpace(userBot4ShareNote)}})
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", core.Identity().SidecarId: "phone"},
			files: []*caseRepoFile{{repo: laptop.Sidecar().EvsClient().Repo(repoId), path: "note.txt",
				versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(userBot4ShareNote)}}}},
			// an agent for each log, each with a name of its own
			statements: slices.Concat([]string{"sidecar_admit by laptop", "repo_create by phone", "repo_grant by laptop",
				"repo_create(agents) by phone"}, slices.Repeat([]string{"repo_create(agent) by phone"}, index)),
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
