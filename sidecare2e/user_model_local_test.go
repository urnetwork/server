//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-1 at the native SDK boundary, with a synthetic bundled engine and a
// verified model from the private API's real model routes.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
)

// Downloads a recommended local model, interrupts it twice, and runs the
// downloaded model through the SDK Harness with no remote request or charge, in
// grace and in suspension, on an agent whose budgets fit no remote call.
// TestE2eUserModel1PastBudgets passes them. A run starts only under a vault
// claim (QD-1759, QD-2094), so the member's vault exists before the chat.
// TestE2eUserModel1ExistingVaultOffline has the chat that goes on offline.
func TestE2eUserModel1(t *testing.T) {
	qualification := readUserModel1Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	requireUserSdkFixture(t)
	closing := newUserModelClose(t, "MODEL-1", userModelFree, userModelRebuilt)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
		})
		defer world.Close()
		defer space.Close()

		env, err := core.NewEnv(world.T3().Host(), &core.Grants{Db: true})
		if err != nil {
			t.Fatal(err)
		}
		previous := operator.GlobalEnv()
		operator.SetGlobalEnv(env)
		defer operator.SetGlobalEnv(previous)
		apiHost := *world.T3().Host()
		for _, part := range controller.ApiRoutesInstallParts(&apiHost, &controller.ApiRoutesInstallDeps{
			Clusters: func(context.Context) (sidecar.BlobStore, func(), error) {
				return world.clusters(), func() {}, nil
			},
		}) {
			if part.Name == controller.InstallPartApiAuthorization {
				remove := part.Install(world.T3().Context())
				defer remove()
				break
			}
		}
		if controller.ApiAuthorizationCache() == nil {
			t.Fatal("the API did not install its verified authorization view")
		}
		privacy := closing.currentCapture()
		mirror := newUserModelMirror(ctx, t, world)
		gateUserModelStorage(t, world, mirror, privacy)

		network, err := world.AddNetwork(ctx, "sam-local-model", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		device := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer device.close(t)
		phone := device.app
		userFindAdmitPhone(ctx, t, network.Owner(), phone)
		(&computeLedgerWorld{World: world}).awaitApiProjection(ctx, network.Owner())
		modelConfig, err := phone.Core().MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		if read, err := modelConfig.Read(ctx); err != nil || read == nil || read.Source != sidecar.MemberHarnessConfigSourceMissing || read.VaultId != (sidecar.Id{}) {
			t.Fatalf("the new member does not have the default model policy before creating their first vault: %+v, %v", read, err)
		}

		host := &userLocalModelHost{
			index: mirror.index, memory: 8 * 1024 * 1024 * 1024,
			prompt: "Read my workspace note " + privacy.CanaryText("local prompt"),
			note:   "Private workspace notes " + privacy.CanaryText("local tool result"),
			second: "Can you still answer this? " + privacy.CanaryText("suspended prompt"),
		}
		phone.SetLocalInferenceHost(host)
		userModelRecommendation(t, phone, sidecar.InferPullFileAbsent, mirror.index.ByteCount())
		models := phone.Models()
		for _, available := range []int{1, 2, mirror.index.ChunkCount()} {
			link := mirror.attempt(available)
			done := userModelPull(t, ctx, models, link, available, available < mirror.index.ChunkCount())
			calls, cuts, altered := link.observed()
			switch available {
			case 1:
				if calls[0] != 1 || cuts == 0 || done.State != sidecar.InferPullFailed {
					t.Fatalf("first drop did not leave just its verified prefix: chunks=%v cuts=%d state=%s", calls, cuts, done.State)
				}
			case 2:
				if calls[0] != 0 || calls[1] != 1 || cuts == 0 || done.State != sidecar.InferPullFailed {
					t.Fatalf("second pull did not resume at chunk 1: chunks=%v cuts=%d state=%s", calls, cuts, done.State)
				}
			default:
				if !slices.Equal(calls, []int{0, 0, 2, 1}) || altered != 1 || done.State != sidecar.InferPullDone {
					t.Fatalf("the final pull did not refetch only the altered chunk: chunks=%v altered=%d state=%s", calls, altered, done.State)
				}
			}
			if available < mirror.index.ChunkCount() {
				userModelRecommendation(t, phone, sidecar.InferPullFilePart, mirror.index.ByteCount())
				refuseUserModelPart(ctx, t, phone, host)
			}
		}
		if mirror.indexes.Load() != 1 || mirror.publisherRequests.Load() != 0 || mirror.credentials.Load() != 0 || host.loads.Load() != 0 {
			t.Fatal("the app refetched the pinned index, sent model credentials, or loaded during the pull")
		}
		userModelRecommendation(t, phone, sidecar.InferPullFileWhole, mirror.index.ByteCount())
		t.Log("the SDK kept its verified 16 MiB chunks across two link cuts and retrieved the altered chunk again")

		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		if err := phone.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}

		workspace := t.TempDir()
		harness, err := phone.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, workspace))
		if err != nil {
			t.Fatal(err)
		}
		workspace = agentFoldersParent(t, phone.Core())
		agentId, err := harness.NewAgent(fmt.Sprintf(`{"name":"sam-local","model":%q,"tools":["read"],"budget":{"day":0.000000001,"month":0.000000001,"run":0.000000001}}`, userLocalModel))
		if err != nil {
			t.Fatal(err)
		}
		entries, err := agentFolders(workspace)
		if err != nil || len(entries) != 1 || !entries[0].IsDir() {
			t.Fatalf("the app did not create one private workspace: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workspace, entries[0].Name(), "note.txt"), []byte(host.note), 0600); err != nil {
			t.Fatal(err)
		}
		closing.hearChat(t, "phone", harness)
		coreHarness, err := phone.Core().Harness()
		if err != nil {
			t.Fatal(err)
		}
		id, err := sidecar.ParseId(agentId)
		if err != nil {
			t.Fatal(err)
		}
		agent, ok := coreHarness.Agent(id)
		if !ok {
			t.Fatal("the SDK did not open its core run")
		}
		runId := agent.Run().Id()
		events := make(chan string, 128)
		listener := harness.AddListener(userModelHarnessListener(func(event string) {
			select {
			case events <- event:
			case <-ctx.Done():
			}
		}))
		defer listener.Close()

		for _, turn := range []struct {
			state        computemodel.ComputeAccountState
			label        sidecar.ComputeAccountState
			prompt, text string
			tool         bool
		}{
			{computemodel.ComputeAccountStateGrace, sidecar.ComputeAccountStateGrace, host.prompt, "I read the workspace note.", true},
			{computemodel.ComputeAccountStateSuspended, sidecar.ComputeAccountStateSuspended, host.second, "I can still answer.", false},
		} {
			setUserModelBalance(ctx, t, env, network.NetworkId, turn.state)
			proveUserModelBalance(t, phone, turn.label)
			if err := harness.Prompt(agentId, turn.prompt); err != nil {
				t.Fatal(err)
			}
			turnCtx, stop := context.WithTimeout(ctx, 30*time.Second)
			awaitUserModelTurn(turnCtx, t, events, turn.text, host, turn.tool)
			stop()
			t.Logf("the phone completed its local turn in compute %s", turn.label)
			// The app reports the answer before the run flushes its durable journal.
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if host.loads.Load() != 1 || host.calls.Load() != 3 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the local chat used %d model loads, %d local calls and %d remote requests", host.loads.Load(), host.calls.Load(), mirror.inferenceRequests.Load())
		}
		checkUserModelSpend(t, phone)
		runs, err := phone.Core().Runs()
		if err != nil {
			t.Fatal(err)
		}
		saved, err := runs.Get(runId)
		if err != nil || saved == nil || saved.RunId != runId {
			t.Fatalf("the local run did not persist: %+v, %v", saved, err)
		}
		if len(saved.Gaps) != 0 {
			t.Fatalf("the local run's record has gaps: %v", saved.Gaps)
		}
		record, err := phone.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.Flush(ctx); err != nil {
			t.Fatalf("land the local run in the member's vault: %v", err)
		}
		// Sam closes the chat before the vault's outage below, which outlasts the claim an open one holds (QD-2094).
		if err := harness.Close(agentId); err != nil {
			t.Fatalf("close the local Harness agent: %v", err)
		}
		verifyUserModelVault(ctx, t, world, network, vaultId, runId, phone.Core().Identity().SidecarId, host, qualification)
		t.Log("the independent vault reader verified the full contexts and zero-cost local calls")
		if qualification != nil {
			qualification.finish(t, world)
		}
		closing.Screens().Says("phone", userModelChatView, "I read the workspace note.", "I can still answer.")
		closing.finish(ctx, t)
	})
}

type userModel1Qualification struct {
	seed      uint64
	chaos     bool
	faults    int
	completed bool
}

func readUserModel1Qualification(t testing.TB) *userModel1Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "fake-engine" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("MODEL-1 scheduling requires the fake-engine stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userModel1Qualification{seed: seed, chaos: chaos == "1"}
}

// Waits until evs, another device's of the vault's person, holds the vault's key. The phone may have made the vault that
// stands, whose key it gives to their other devices once it has seen them (ErrRecordVaultKeyWaiting until then).
func awaitUserModelVaultKey(ctx context.Context, t testing.TB, evs *sidecar.EvsClient, vaultId sidecar.Id) {
	t.Helper()
	settings := defaultWorldKeysSettings()
	waitCtx, cancel := context.WithTimeout(ctx, settings.GenerationTimeout)
	defer cancel()
	tick := time.NewTicker(settings.GenerationPollInterval)
	defer tick.Stop()
	for {
		_, err := evs.Repo(vaultId).RefIdOf(waitCtx, sidecar.EvsMainRefName)
		if err == nil {
			return
		}
		if !errors.Is(err, sidecar.ErrRecordVaultKeyWaiting) && waitCtx.Err() == nil {
			t.Fatalf("the independent reader opens the member's vault: %v", err)
		}
		select {
		case <-tick.C:
		case <-waitCtx.Done():
			t.Fatalf("the independent reader waits for the member's vault's key: %v (last: %v)", waitCtx.Err(), err)
		}
	}
}

// Holds the real fixture EVS block down until the enrolled vault reader sees
// the unavailable response through its ordinary authenticated read path.
func interruptUserModelVault(ctx context.Context, t testing.TB, world *World, reader *sidecar.SessionReader,
	vaultId, runId sidecar.Id, checkpoint string) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	if block == nil || block.RunCount() != 1 {
		t.Fatal("MODEL-1 needs the original private EVS block for the vault read")
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private EVS block %s: %v", checkpoint, err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	session, err := reader.Open(readCtx, vaultId, runId)
	cancel()
	var refusal *sidecar.RecordStreamRefusal
	if session != nil || !errors.As(err, &refusal) || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_UNAVAILABLE || refusal.Recorded {
		t.Fatalf("the enrolled reader did not see an unavailable EVS read %s: %v", checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != 1 {
		t.Fatal("the private EVS block changed before the reader observed the outage")
	}
	t.Logf("MODEL-1: the independent reader received EVS unavailable %s", checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private EVS block on its existing stores: %v", err)
	}
}

func (self *userModel1Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults || gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("MODEL-1 verified %d EVS interruptions, expected %d and the original GKM run", self.faults, wantFaults)
	}
	self.completed = true
}

func (self *userModel1Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("MODEL-1 did not complete the scheduled fake-engine journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MODEL-1","leg":"stack","variant":"fake-engine","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// The app's recommendation uses the real release catalog and reports local file state.
func userModelRecommendation(t testing.TB, phone *sdk.Sidecar, state sidecar.InferPullFileState, size int64) {
	t.Helper()
	models := phone.Models()
	if models == nil {
		t.Fatal("the app did not expose its models")
	}
	raw, err := models.Recommended()
	if err != nil {
		t.Fatal(err)
	}
	recommendation := &struct {
		Name  string                    `json:"name"`
		Model *sidecar.InferModelsEntry `json:"model"`
	}{}
	if err := json.Unmarshal([]byte(raw), recommendation); err != nil {
		t.Fatal(err)
	}
	model := recommendation.Model
	if recommendation.Name != userLocalModel || model == nil || model.Local == nil || !model.Signed ||
		model.Kind != sidecar.InferCatalogKindLocal || model.Label != sidecar.ComputeLabelLocal || model.Local.ByteCount != size || model.Local.State != state {
		t.Fatalf("the app's local recommendation at %s: %s", state, raw)
	}
	raw, err = models.Catalog()
	list := &sidecar.InferModelsListing{}
	if err != nil || json.Unmarshal([]byte(raw), list) != nil || list.Recommended != userLocalModel {
		t.Fatalf("the app's catalog did not recommend its bundled model: %v", err)
	}
	// Where Sam picks it, the row says that a chat stays on the device and costs nothing.
	raw, err = models.Picker(string(sidecar.PickerChat), true)
	picker := &sidecar.InferPicker{}
	if err != nil || json.Unmarshal([]byte(raw), picker) != nil {
		t.Fatalf("the app's model picker: %v, %s", err, raw)
	}
	if row := picker.Entry(userLocalModel); row == nil || !row.Local || !row.Free || row.Privacy != "on this device" || row.Price != "Local · free" || row.Acknowledge {
		t.Fatalf("the picker's row for the bundled model at %s: %s", state, raw)
	}
}

// Forwards the app's typed pull updates to the test.
type userModelPullListener func(string)

// The SDK supplies the ordinary pull status JSON.
func (self userModelPullListener) OnPull(line string) { self(line) }

// Waits for the real downloader's fsynced checkpoint before cutting the
// available link, then observes its terminal result.
func userModelPull(t testing.TB, ctx context.Context, models *sdk.SidecarModels, link *userModelPullLink, checkpoint int, failed bool) *sidecar.InferPullStatus {
	t.Helper()
	defer link.cutAfterCheckpoint()
	updates := make(chan string, 32)
	if err := models.Pull(userLocalModel, userModelPullListener(func(line string) {
		select {
		case updates <- line:
		case <-ctx.Done():
		}
	})); err != nil {
		t.Fatal(err)
	}
	gotCheckpoint := false
	for {
		select {
		case raw := <-updates:
			var status sidecar.InferPullStatus
			if err := json.Unmarshal([]byte(raw), &status); err != nil {
				t.Fatal(err)
			}
			if status.Progress != nil && status.Progress.DoneChunkCount >= checkpoint {
				gotCheckpoint = true
				if failed {
					link.cutAfterCheckpoint()
				}
			}
			if status.Ended() {
				if !gotCheckpoint || (failed && (status.State != sidecar.InferPullFailed ||
					status.Error == nil || status.Error.Code != string(sidecar.InferDownloadErrorUnavailable))) {
					t.Fatalf("pull ended outside its checkpoint or link failure: %+v", &status)
				}
				return &status
			}
		case <-ctx.Done():
			t.Fatalf("wait for the model download: %v", ctx.Err())
		}
	}
}

// The real app router reaches the host file gate, which must refuse every part.
func refuseUserModelPart(ctx context.Context, t testing.TB, phone *sdk.Sidecar, host *userLocalModelHost) {
	t.Helper()
	router, err := phone.Core().InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	events, err := router.Infer(ctx, &sidecar.InferRequest{
		Model: userLocalModel, Messages: []*sidecar.InferMessage{{Role: sidecar.InferRoleUser,
			Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: "Check model readiness"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for event := range events {
		if event.Kind == sidecar.InferEventError && event.Error != nil &&
			event.Error.Code == sidecar.InferErrorModelRefused && strings.Contains(event.Error.Message, "pull it first") &&
			host.loads.Load() == 0 && host.calls.Load() == 0 {
			return
		}
	}
	t.Fatal("the app did not refuse the partial model before loading it")
}

// Sets only the synthetic account's server-side status, leaving its balance
// and ledger at zero. The app reads the state through its usual balance view.
func setUserModelBalance(ctx context.Context, t testing.TB, env operator.Env, networkId server.Id, state computemodel.ComputeAccountState) {
	t.Helper()
	db, err := env.Db()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Db(ctx, func(conn operator.DbConn) error {
		_, err := conn.Exec(ctx, `
			INSERT INTO compute_account (network_id, settled_nano_usd, state, negative_floor_nano_usd, version, update_time)
			VALUES ($1, 0, $2, 0, 1, $3)
			ON CONFLICT (network_id) DO UPDATE
			SET state = excluded.state, version = compute_account.version + 1, update_time = excluded.update_time
		`, networkId, int16(state), time.Now().UTC())
		return err
	}, operator.DbReadWrite, operator.DbRetryNone); err != nil {
		t.Fatal(err)
	}
}

// Confirms the named unavailable remote state in the customer's SDK view.
func proveUserModelBalance(t testing.TB, phone *sdk.Sidecar, state sidecar.ComputeAccountState) {
	t.Helper()
	raw, err := phone.Compute().Balance()
	balance := &sidecar.ComputeBalance{}
	if err != nil || json.Unmarshal([]byte(raw), balance) != nil || balance.State != state || balance.AvailableNanoUsd != 0 {
		t.Fatalf("the app's balance did not show %s with zero available credit: %v, %s", state, err, raw)
	}
}

// Reports the actual SDK Harness events.
type userModelHarnessListener func(string)

// Every event comes from the SDK's own Harness subscription.
func (self userModelHarnessListener) OnEvent(line string) { self(line) }

// Checks the tool result and answer through the app listener, including settlement.
func awaitUserModelTurn(ctx context.Context, t testing.TB, events <-chan string, text string, host *userLocalModelHost, tool bool) {
	t.Helper()
	answer, read, said := false, false, ""
	for {
		select {
		case line := <-events:
			var event struct {
				Type     sidecar.HarnessEventType `json:"type"`
				ToolName string                   `json:"toolName"`
				IsError  bool                     `json:"isError"`
				Aborted  bool                     `json:"aborted"`
				// of agent_settled: why the turn ended
				StopReason   string `json:"stopReason"`
				ErrorMessage string `json:"errorMessage"`
				Message      struct {
					ErrorMessage string `json:"errorMessage"`
				} `json:"message"`
			}
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventUiRequest, sidecar.HarnessEventAutoRetryStart:
				t.Fatalf("the local turn requested recovery after %d loads and %d calls: %s", host.loads.Load(), host.calls.Load(), line)
			case sidecar.HarnessEventToolExecutionEnd:
				if event.ToolName != "read" || event.IsError || !strings.Contains(line, host.note) {
					t.Fatal("the workspace tool did not read the expected file")
				}
				read = true
			case sidecar.HarnessEventMessageEnd:
				answer = answer || strings.Contains(line, text)
				if event.Message.ErrorMessage != "" {
					said = event.Message.ErrorMessage
				}
			case sidecar.HarnessEventAgentSettled:
				if event.Aborted || !answer || read != tool {
					t.Fatalf("the local turn settled without its answer or tool result: answer=%t read=%t aborted=%t, its error %q; it stopped at %s, %q",
						answer, read, event.Aborted, said, event.StopReason, event.ErrorMessage)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("wait for the local Harness turn: %v", ctx.Err())
		}
	}
}

// Exercises the user's spend view after the phone reconnects.
func checkUserModelSpend(t testing.TB, phone *sdk.Sidecar) {
	t.Helper()
	raw, err := phone.Compute().Spend(`{"by":"model"}`)
	spend := &sidecar.ComputeSpend{}
	if err != nil || json.Unmarshal([]byte(raw), spend) != nil || spend.FirstChargeDay != "" || spend.HeldNanoUsd != 0 {
		t.Fatalf("the app's spend view did not stay empty: %v, %s", err, raw)
	}
	for _, line := range spend.Lines {
		if line == nil || line.Total == nil {
			continue
		}
		if line.Total.Count != 0 || line.Total.AmountNanoUsd != 0 || len(line.Rows) != 0 {
			t.Fatalf("the local model appeared in the spend ledger: %+v", line)
		}
	}
}

// Opens the phone's committed context on the other enrolled reader, verifies
// each request against its signed context hash and checks the local call cost.
func verifyUserModelVault(ctx context.Context, t testing.TB, world *World, network *WorldNetwork,
	vaultId, runId, writerId sidecar.Id, host *userLocalModelHost, qualification *userModel1Qualification) {
	t.Helper()
	owner := network.Owner()
	record, err := owner.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(owner.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
	awaitUserModelVaultKey(ctx, t, evs, vaultId)
	reader := record.SessionReader()
	var headers *sidecar.SessionRunView
	if qualification != nil && qualification.chaos {
		if owner.Sidecar().Identity().SidecarId == writerId {
			t.Fatal("the independent vault reader has the phone's writer identity")
		}
		checkpoint := "before reading the run headers"
		if qualification.seed%2 == 1 {
			headers, err = reader.Headers(ctx, vaultId, runId)
			if err != nil || headers == nil || len(headers.Calls) != 3 {
				t.Fatalf("the enrolled reader did not find the run's three call headers before the EVS outage: %v", err)
			}
			checkpoint = "after reading the run headers"
		}
		interruptUserModelVault(ctx, t, world, reader, vaultId, runId, checkpoint)
	}
	session, err := reader.Open(ctx, vaultId, runId)
	if err != nil || session == nil || len(session.Calls) != 3 {
		t.Fatalf("the independent vault reader did not open three local model calls: %v", err)
	}
	for i, call := range session.Calls {
		if headers != nil && (headers.Calls[i].EntryId != call.EntryId || headers.Calls[i].Seq != call.Seq) {
			t.Fatalf("vault call %d did not match its signed header from before the EVS outage", i+1)
		}
		if call.WriterSidecarId != writerId || call.Body == nil || call.Body.GetModel() != userLocalModel ||
			call.Body.GetRoute() != sidecar.RecordModelCallRouteLocal || call.Body.GetReportedMicroUsd() != 0 {
			t.Fatalf("vault call %d did not have the phone's local, free model provenance", i+1)
		}
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: session, Call: call})
		if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil {
			t.Fatalf("vault call %d lost its exact signed context: %v, %+v", i+1, err, rebuilt)
		}
		request, err := json.Marshal(rebuilt.Request)
		if err != nil || (i == 0 && !bytes.Contains(request, []byte(host.prompt))) ||
			(i == 1 && (!bytes.Contains(request, []byte(host.prompt)) || !bytes.Contains(request, []byte(host.note)))) ||
			(i == 2 && !bytes.Contains(request, []byte(host.second))) {
			t.Fatalf("vault call %d rebuilt a different request", i+1)
		}
	}
	if qualification != nil && qualification.chaos {
		qualification.faults++
		t.Log("MODEL-1: the independent reader verified the sealed phone run after private EVS restarted")
	}
}
