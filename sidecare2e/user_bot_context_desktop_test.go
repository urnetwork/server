//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-4 in the desktop app: the desk holds a conversation, and Dana finds and erases it in the app on her enrolled
// laptop, whose Harness is stock ur's own daemon.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The laptop's app, signed in as Dana, and the conversation it looks for.
type userBot4DesktopApp struct {
	laptop    *s5NativeUr
	app       *sdk.Sidecar
	view      *sdk.SidecarHarness
	networkId sidecar.Id
	memberId  sidecar.Id
	runId     sidecar.Id
}

// Opens the app on the socket of the laptop's daemon, on Dana's network as her sign-in chooses it.
func openUserBot4DesktopApp(t testing.TB, laptop *s5NativeUr, networkId, memberId, runId sidecar.Id) *userBot4DesktopApp {
	t.Helper()
	t.Setenv("XDG_RUNTIME_DIR", laptop.dir)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = "s5"
	chosenId, err := sdk.ParseId(networkId.String())
	if err != nil {
		t.Fatal(err)
	}
	app := sdk.NewSidecarRemoteOnNetworkForTest(t, settings, chosenId)
	view, err := app.NewHarness(`{}`)
	if err != nil {
		t.Fatalf("open the laptop's Harness from the desktop app: %v", err)
	}
	return &userBot4DesktopApp{laptop: laptop, app: app, view: view, networkId: networkId, memberId: memberId, runId: runId}
}

// The runs the app finds for query once the daemon has read the vault. A search reads what the laptop holds, and a run
// is held whole once it was opened there: with open, the conversation is opened where the search says it was not read.
func (self *userBot4DesktopApp) search(ctx context.Context, t testing.TB, query string, open bool) []sidecar.Id {
	t.Helper()
	runIds := []sidecar.Id{}
	awaitPassiveVaultT3(t, ctx, "the laptop's daemon to search Dana's vault", func(ctx context.Context) (bool, error) {
		raw, err := self.view.SearchRunsForMember(self.networkId.String(), self.memberId.String(), userBot4Json(t, map[string]string{"query": query}))
		if err != nil {
			return false, err
		}
		found := &sidecar.SessionSearchResult{}
		if err := json.Unmarshal([]byte(raw), found); err != nil {
			return false, err
		}
		runIds = runIds[:0]
		for _, run := range found.Runs {
			runIds = append(runIds, run.RunId)
		}
		if missed := found.Incomplete; missed != nil {
			if missed.HistoryUnavailable || missed.StoppedEarly {
				return false, nil
			}
			if open && (slices.Contains(missed.NotSearched, self.runId) || slices.Contains(missed.PartiallySearched, self.runId)) {
				if output, err := self.laptop.run(ctx, "harness", "show", self.runId.String(), "--call=1"); err != nil {
					return false, fmt.Errorf("ur harness show: %w\n%s", err, output)
				}
				return false, nil
			}
		}
		return true, nil
	})
	return runIds
}

// The runs the app lists.
func (self *userBot4DesktopApp) runs() ([]string, error) {
	raw, err := self.view.Runs(`{}`)
	if err != nil {
		return nil, err
	}
	sizes := &sidecar.SessionSizes{}
	if err := json.Unmarshal([]byte(raw), sizes); err != nil {
		return nil, err
	}
	runIds := []string{}
	for _, run := range sizes.Runs {
		runIds = append(runIds, run.RunId.String())
	}
	return runIds, nil
}

// Dana's app on the laptop finds the desk's conversation by what was said in it, and searches for nobody but her. She
// erases it there: the app lists what goes, erases exactly that, and the conversation is gone from the desk too.
func TestE2eUserBot4DesktopApp(t *testing.T) {
	run := newUserVariantRun(t, "BOT-4", "hosted")
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "BOT-4's desktop app")
	closing := newCaseClose(t, "BOT-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		scripted := newUserBot4Model(t, false,
			userBot4Turn(bot4DeskModel, bot4CliPrompt, bot4CliAnswer), userBot4Turn(bot4DeskModel, bot4SecondPrompt, bot4SecondAnswer))
		sidecar.UseInferReleaseManifestForTest(t, scripted.Manifest())
		world, client := newUserBot4CliWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-desktop", 1, nil)
		if err != nil {
			world.FailProgress(t, "enroll Dana's desk", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("enable hosted vault storage: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, vaultId)
		desk := network.Owner().Sidecar()
		record := userBot4Record(t, desk)
		if err := record.BindMemberReplica(network.Owner().Follower().Client(), desk.EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := record.PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		agent, err := userBot4Harness(t, desk, scripted).NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-at-desk", Model: bot4DeskModel})
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()
		userBot4Prompt(ctx, t, agent, bot4CliPrompt)
		userBot4Prompt(ctx, t, agent, bot4SecondPrompt)
		userBot4ModelCalls(t, "the desk's conversation", scripted, 2)
		agent.Close()
		userBot4Flush(ctx, t, record)
		runId := agent.Run().Id()

		laptop, binding := bindUserBot4Laptop(ctx, t, world, client, network, binary)
		// before the world, whose api its daemon would go on asking
		defer laptop.close()
		app := openUserBot4DesktopApp(t, laptop, desk.Identity().NetworkId, network.MemberId(), runId)
		defer app.app.Close()
		// a chaos run loses evs's answer to what the app's erasure writes to the vault
		disturbed := run.Disturb(t, world, 0, 1, userLostPush(1, vaultId))
		app.eraseWhatItFinds(ctx, t, record, vaultId)
		disturbed()

		const listed = "conversation in the desktop app"
		closing.Effects().Did(listed, runId.String())
		closing.Effects().Read(listed, func(context.Context) ([]string, error) { return app.runs() })
		showUserBotAgents(closing, "desk", "the conversation", []string{bot4CliAnswer, bot4SecondAnswer}, bot4CliAnswer)
		plantUserBotWords(closing, map[string][]string{"an answer": {bot4CliAnswer, bot4SecondAnswer}})
		expectUserBotNetwork(closing, network, []string{bot4CliAnswer, bot4SecondAnswer},
			map[sidecar.Id]string{desk.Identity().SidecarId: "desk", binding.SidecarId: "laptop"},
			"repo_create(vault) by desk", "repo_create(agents) by desk", "repo_create(agent) by desk", "sidecar_admit by desk",
			// the laptop's own admin row of the vault, for the app's erasure (RECORD.md 8)
			"repo_admin by laptop")
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Dana searches in the app, reads what an erasure of the run would take, and erases that. record is the desk's, which
// reads what is left.
func (self *userBot4DesktopApp) eraseWhatItFinds(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, vaultId sidecar.Id) {
	t.Helper()
	// an answer's own words, which no other run and no prompt has
	if found := self.search(ctx, t, bot4CliAnswer, true); !slices.Equal(found, []sidecar.Id{self.runId}) {
		t.Fatalf("the app's search for the desk's answer finds the runs %v, want %s", found, self.runId)
	}
	if found := self.search(ctx, t, "harpsichord", true); len(found) != 0 {
		t.Fatalf("the app's search for a word nobody said finds the runs %v", found)
	}
	otherId := sidecar.NewId()
	if raw, err := self.view.SearchRunsForMember(self.networkId.String(), otherId.String(), userBot4Json(t, map[string]string{"query": bot4CliAnswer})); err == nil {
		t.Fatalf("the laptop's daemon searched for a member who is not enrolled on it, and answered %d bytes", len(raw))
	}
	if raw, err := self.view.SearchRunsForMember(otherId.String(), self.memberId.String(), userBot4Json(t, map[string]string{"query": bot4CliAnswer})); err == nil {
		t.Fatalf("the app searched on a network it is not signed in to, and answered %d bytes", len(raw))
	}

	plan := userBot4Decode[sidecar.SessionPrunePlan](t, func() (string, error) {
		return self.view.PrunePlan(userBot4Json(t, &sidecar.SessionPruneSpec{RunId: &self.runId, Scope: sidecar.RecordEraseRunContext}))
	})
	if plan.LogId != vaultId || len(plan.Items) == 0 || len(plan.Missing) != 0 || plan.Impact == nil ||
		slices.ContainsFunc(plan.Items, func(item *sidecar.SessionPruneItem) bool { return item.Erased }) {
		t.Fatalf("the app's list of what the erasure takes: %+v", plan)
	}
	// the list erases nothing
	checkUserBot4CliRun(ctx, t, record, vaultId, self.runId, sidecar.RecordEntryLive)
	entryIds := []sidecar.Id{}
	for _, item := range plan.Items {
		entryIds = append(entryIds, item.EntryId)
	}
	pruned := userBot4Decode[sidecar.SessionPruned](t, func() (string, error) {
		return self.view.Prune(userBot4Json(t, &sidecar.SessionPruneSpec{LogId: &plan.LogId, EntryIds: entryIds}))
	})
	slices.SortFunc(entryIds, func(a, b sidecar.Id) int { return a.Cmp(b) })
	slices.SortFunc(pruned.Erased, func(a, b sidecar.Id) int { return a.Cmp(b) })
	if pruned.LogId != vaultId || !slices.Equal(pruned.Erased, entryIds) || len(pruned.ErasureIds) == 0 {
		t.Fatalf("the app's erasure took %d entries of the %d it listed", len(pruned.Erased), len(entryIds))
	}
	checkUserBot4CliRun(ctx, t, record, vaultId, self.runId, sidecar.RecordEntryErased)
	if found := self.search(ctx, t, bot4CliAnswer, false); len(found) != 0 {
		t.Errorf("the app's search still finds the erased conversation in the runs %v", found)
	}
	t.Log("the desktop app found, listed and erased the run through stock ur's daemon")
}
