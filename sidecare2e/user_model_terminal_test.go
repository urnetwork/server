//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-2 through a native CLI and the actual model routes, process client,
// daemon methods and recorders. The confined subprocess scripts its answers.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

const (
	userModelTerminalInstance = "model-terminal"
	userModelTerminalAgent    = "dana-terminal"
	userModelTerminalLibrary  = "lib-terminal-fixture.so"
	userModelTerminalBytes    = "Pinned synthetic desktop engine library.\n"
	userModelTerminalRead     = "Read the terminal workspace note."
	userModelTerminalNote     = "Private MODEL-2 workspace result."
	userModelTerminalAnswer   = "I read the terminal workspace note."
	userModelTerminalRetry    = "Recover the local terminal answer."
	userModel2AfterTool       = "after the terminal tool answer"
	userModel2AfterRetry      = "after the confined engine replacement"
	userModel2AfterSpend      = "after the zero-spend check"
)

// The local terminal's model download, answer, tool, restart and gateway call
// all use the same pinned model. The engine reaches no socket and no file but
// its own, a second model waits for the memory the first holds, and an
// independent enrolled account sees no spend.
func TestE2eUserModel2(t *testing.T) {
	qualification := readUserModel2Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	requireUserSdkFixture(t)
	executable := os.Getenv("UR_START3_CLI")
	if executable == "" {
		t.Skip("requires the native CLI in UR_START3_CLI")
	}
	if !filepath.IsAbs(executable) {
		t.Fatal("the CLI's path must be absolute")
	}
	// The engine is this test binary, started as TestUserModelEngineFixture.
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	closing := newUserModelClose(t, "MODEL-2", "the case reads Dana's ledger account untouched by her local answers (checkUserModelTerminalAccount)", userModelSaved)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		mirror, traffic := newUserModelTerminalMirror(ctx, t, world)
		devices := 1
		if qualification != nil && qualification.chaos {
			devices = 2
		}
		network := world.addNetwork(ctx, "dana-terminal-model", devices, func(_ string, settings *sidecar.SidecarSettings) {
			world.configureDevice("dana-terminal-model", settings)
			settings.Attest.FetchBaseUrls = nil
			settings.Harness.RetryCount = 1
			settings.Harness.RetryBase = time.Millisecond
		})
		owner := network.Owner()
		running := owner.Sidecar()
		if _, err := owner.EvsClient(); err != nil {
			t.Fatal(err)
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, network, vaultId)
		// a chat opens only under a claim in the vault its device records to, and seals its entries there
		record, _ := bindUserModel2Record(t, owner)
		if err := record.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the terminal's signed vault stream: %v", err)
		}
		var vaultRead *userModel2VaultRead
		if devices == 2 {
			vaultRead = newUserModel2VaultRead(ctx, t, network, vaultId)
		}
		cutEvsAt := func(checkpoint string, agent sidecar.HarnessAgent) {
			if vaultRead != nil && checkpoint == qualification.checkpoint {
				vaultRead.interrupt(ctx, t, world.World, agent, checkpoint)
				qualification.faults++
			}
		}
		world.awaitApiProjection(ctx, owner)
		world.awaitCaller(ctx, owner)
		identity := running.Identity()
		world.paidLot(ctx, identity.NetworkId, directFixtureFunding)
		world.ledger.allowNetwork(identity.NetworkId)
		account := world.client(owner)
		// Read from the ledger, so the device itself asks the broker for nothing before the end of the case.
		before, err := computeledger.ComputeBalanceOf(world.env, ctx, world.computeLedgerWorld.settings, identity.NetworkId)
		if err != nil || before.BalanceNanoUsd != directFixtureFunding || before.HeldNanoUsd != 0 {
			t.Fatalf("Dana's funded starting account: %+v, %v", before, err)
		}

		terminal, daemon, engineDirectory, replaceEngine := newUserModelTerminal(t, ctx, world, running, executable, helper)
		output, err := terminal.command(ctx, executable, "models", "pull", userLocalModel).CombinedOutput()
		if err != nil || !bytes.Contains(output, []byte(userLocalModel+" is on this device")) {
			t.Fatalf("pull the desktop model and engine: %v\n%s", err, output)
		}
		closing.ran("laptop", "models pull "+userLocalModel, output)
		closing.plant(userModelAsked, userModelTerminalRead)
		closing.plant("a workspace note", userModelTerminalNote)
		if mirror.indexes.Load() != 1 || traffic.chunks.Load() != int64(mirror.index.ChunkCount()) || traffic.libraries.Load() != 1 || mirror.credentials.Load() != 0 {
			t.Fatalf("the verified model pull read %d indexes, %d chunks, %d libraries, and attached credentials %d times",
				mirror.indexes.Load(), traffic.chunks.Load(), traffic.libraries.Load(), mirror.credentials.Load())
		}
		t.Log("the native CLI retrieved and checked the model's index, chunks and desktop library")

		pid := inferUserModelTerminal(t, ctx, terminal, "Answer at the local terminal.")
		if asked := traffic.brokerRequests(); len(asked) != 0 {
			t.Fatalf("ur infer asked the compute broker for %v for an explicit local model", asked)
		}
		harness, appEvents, app, closeReadView, toolAgent := openUserModelTerminalHarness(t, ctx, terminal, running, userModelTerminalAgent)
		if output := harness(userModelTerminalRead); !strings.Contains(output, userModelTerminalAnswer) || !strings.Contains(output, userModelTerminalNote) {
			t.Fatalf("the terminal did not show the model's workspace answer: %s", output)
		} else {
			closing.ran("laptop", "harness "+userModelTerminalRead, []byte(output))
		}
		readRunId := toolAgent.Run().Id()
		awaitUserModelTerminalEvents(t, ctx, appEvents, userModelTerminalAnswer, true, false)
		closeReadView()
		cutEvsAt(userModel2AfterTool, toolAgent)
		// Open a fresh Harness run against the same already loaded engine.
		recovery, recoveryEvents, _, closeRecoveryView, _ := openUserModelTerminalHarness(t, ctx, terminal, running, "dana-terminal-recovery")
		if output := recovery(userModelTerminalRetry); !strings.Contains(output, userModelTerminalRetry) || !strings.Contains(output, "retrying, attempt 1 of 1") {
			t.Fatalf("the terminal did not show the recovered answer: %s", output)
		} else {
			closing.ran("laptop", "harness", []byte(output))
		}
		awaitUserModelTerminalEvents(t, ctx, recoveryEvents, userModelTerminalRetry, false, true)
		closeRecoveryView()
		replacementPid := inferUserModelTerminal(t, ctx, terminal, "The daemon kept serving the local model.")
		if replacementPid == pid {
			t.Fatal("the daemon reused the terminated engine process")
		}
		t.Log("the terminal and remote SDK saw the same tool result and the Harness retried once on the replacement engine")
		cutEvsAt(userModel2AfterRetry, toolAgent)

		runUserModelTerminalGateway(t, ctx, daemon, running, owner.Settings, replacementPid)
		checkUserModelEngineReach(t, ctx, terminal, replacementPid, mirror.index.FileSha256(), engineDirectory)
		shareUserModelTerminalMemory(t, ctx, terminal)
		if asked := traffic.brokerRequests(); len(asked) != 0 || mirror.inferenceRequests.Load() != 0 ||
			world.authorizeCount.Load() != 0 || world.signer.sign.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatalf("local terminal, Harness or gateway inference contacted the compute broker or provider: %v", asked)
		}

		library := filepath.Join(engineDirectory, userModelTerminalLibrary)
		if err := os.WriteFile(library, bytes.Repeat([]byte{0}, len(userModelTerminalBytes)), 0600); err != nil {
			t.Fatal(err)
		}
		replaceEngine()
		output, err = runUserCliWithoutTty(terminal.command(ctx, executable, "infer", "--model="+userLocalModel, "Check the changed library."))
		if err == nil || !bytes.Contains(output, []byte("engine_failed")) || !bytes.Contains(output, []byte("is not the file its SHA-256 names")) || bytes.Contains(output, []byte("echo:")) {
			t.Fatalf("the desktop helper did not reject the changed library before generating: %v\n%s", err, output)
		}
		closing.ran("laptop", "infer --model="+userLocalModel, output)
		if asked := traffic.brokerRequests(); len(asked) != 0 || traffic.chunks.Load() != int64(mirror.index.ChunkCount()) || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the changed helper's library triggered remote inference or another model download: %v", asked)
		}
		checkUserModelTerminalAccount(t, ctx, account, before)
		t.Log("the gateway answered on the replacement engine, the changed library was refused, and the ledger remained untouched")
		cutEvsAt(userModel2AfterSpend, toolAgent)

		output, err = terminal.command(ctx, executable, "models", "settings", "--json").CombinedOutput()
		settings := &sidecar.InferModelsSettings{}
		if err != nil || json.Unmarshal(output, settings) != nil || settings.Unreadable {
			t.Fatalf("the daemon did not answer its model settings after the engine lifecycle: %v\n%s", err, output)
		}

		// A complete catalog is permitted to ask what is available remotely.
		// Keep that lookup outside the inference observation window.
		output, err = terminal.command(ctx, executable, "models", "--local", "--json").CombinedOutput()
		listing := &sidecar.InferModelsListing{}
		if err != nil || json.Unmarshal(output, listing) != nil || len(listing.Entries) != 2 {
			t.Fatalf("the native model list did not show its local models: %v\n%s", err, output)
		}
		index := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == userLocalModel })
		if index < 0 {
			t.Fatalf("the native model list lacks %s: %s", userLocalModel, output)
		}
		entry := listing.Entries[index]
		if entry.Name != userLocalModel || !entry.Signed || entry.Local == nil || entry.Local.State != sidecar.InferPullFileWhole || entry.Local.ByteCount != mirror.index.ByteCount() {
			t.Fatalf("the pulled model's terminal listing: %+v", entry)
		}
		raw, err := app.Models().Catalog()
		models := &sidecar.InferModelsListing{}
		if err != nil || json.Unmarshal([]byte(raw), models) != nil || models.Recommended != entry.Name {
			t.Fatalf("the same downloaded model in the desktop SDK: %v", err)
		}
		if len(traffic.brokerRequests()) == 0 {
			t.Fatal("the fixture did not observe the charge history and spend view Dana read")
		}
		if qualification != nil {
			qualification.finish(t, world.World)
		}
		requireUserModelRuns(ctx, t, running, readRunId)
		closing.Screens().Says("laptop", userModelTerminalView, userLocalModel+" is on this device", userModelTerminalAnswer, "retrying, attempt 1 of 1")
		closing.Screens().Says("laptop", userModelTerminalView, "engine_failed", "is not the file its SHA-256 names")
		closing.finish(ctx, t)
	})
}

type userModel2Qualification struct {
	seed       string
	chaos      bool
	checkpoint string
	faults     int
	completed  bool
}

func readUserModel2Qualification(t testing.TB) *userModel2Qualification {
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
		t.Fatal("MODEL-2 scheduling requires the fake-engine stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{userModel2AfterTool, userModel2AfterRetry, userModel2AfterSpend}
	return &userModel2Qualification{
		seed: seedText, chaos: chaos == "1", checkpoint: checkpoints[seed%uint64(len(checkpoints))],
	}
}

func (self *userModel2Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults || gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("MODEL-2 verified %d EVS outages, expected %d and the original GKM run", self.faults, wantFaults)
	}
	self.completed = true
}

func (self *userModel2Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("MODEL-2 did not complete the scheduled fake-engine journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MODEL-2","leg":"stack","variant":"fake-engine","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

type userModel2VaultRead struct {
	vaultId  sidecar.Id
	writerId sidecar.Id
	writer   *sidecar.SidecarRecord
	reader   *sidecar.SidecarRecord
	repo     *sidecar.EvsRepo
}

func newUserModel2VaultRead(ctx context.Context, t testing.TB, network *WorldNetwork, vaultId sidecar.Id) *userModel2VaultRead {
	t.Helper()
	owner, peer := network.Owner(), network.Clients[1]
	writerId, readerId := owner.Sidecar().Identity().SidecarId, peer.Sidecar().Identity().SidecarId
	auth := sidecar.NewRecordAuthView(peer.Follower().Client().State())
	memberId, admitted := auth.Member(readerId)
	if writerId == readerId || !admitted || memberId != owner.MemberId || !auth.Reads(vaultId, readerId) {
		t.Fatal("the separate device did not have its own signed access to Dana's vault")
	}
	writer, err := owner.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	reader, evs := bindUserModel2Record(t, peer)
	return &userModel2VaultRead{vaultId: vaultId, writerId: writerId, writer: writer, reader: reader, repo: evs.Repo(vaultId)}
}

// Opens the device's record on its member's vault, as its daemon does.
func bindUserModel2Record(t testing.TB, device *sidecart3.T3Device) (*sidecar.SidecarRecord, *sidecar.EvsClient) {
	t.Helper()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	record, err := device.Sidecar().Record()
	if err == nil {
		err = record.BindMemberReplica(device.Follower().Client(), evs)
	}
	if err != nil {
		t.Fatalf("bind the MODEL-2 vault on %s: %v", device.Name, err)
	}
	return record, evs
}

// The separately enrolled device identifies the signed answer and its exact
// local request before and after a real EVS outage on the fixture stores.
func (self *userModel2VaultRead) interrupt(ctx context.Context, t testing.TB, world *World, agent sidecar.HarnessAgent, checkpoint string) {
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatalf("publish the terminal's sealed run: %v", err)
	}
	entry := self.readSignedAnswer(ctx, t, agent)
	if len(entry.Copies) != 1 || entry.Copies[0] == nil {
		t.Fatal("the terminal call did not identify one signed EVS file")
	}
	source := entry.Copies[0]
	if source.Path == "" || source.Version == 0 || source.StreamSidecarId != self.writerId {
		t.Fatal("the terminal call did not identify the writer's original EVS path and commit")
	}
	var before bytes.Buffer
	baseline, err := self.repo.ReadHead(ctx, &sidecar.EvsReadArgs{
		RefName: sidecar.RecordStreamRefName(source.StreamSidecarId), Path: source.Path, Fresh: true,
	}, &before)
	if err != nil || baseline == nil || baseline.Path != source.Path || baseline.Version == 0 ||
		baseline.CommitVersion != source.Version || baseline.RefId == (sidecar.Id{}) || baseline.PushId == (sidecar.Id{}) ||
		baseline.GitOid == (sidecar.EvsGitOid{}) || baseline.SignerSidecarId != self.writerId {
		t.Fatalf("read the exact signed terminal call from EVS before the outage: %v", err)
	}
	signed, stored := &bridge.Signed{}, &protocol.RecordEntry{}
	if err := proto.Unmarshal(entry.SignedBytes, signed); err != nil || len(signed.GetSignature()) == 0 {
		t.Fatalf("decode the signed terminal call header: %v", err)
	}
	if err := proto.Unmarshal(before.Bytes(), stored); err != nil || !proto.Equal(stored.GetHeader(), signed) ||
		sidecar.RecordLeafHash(signed.GetBody()) != entry.Leaf {
		t.Fatalf("the EVS file did not carry the terminal's signed call header and leaf: %v", err)
	}
	args := &sidecar.EvsReadArgs{RefId: &baseline.RefId, Path: source.Path, Version: baseline.Version, Fresh: true}
	readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := self.repo.ReadVersion(window, args, &body)
		return info, body.Bytes(), err
	}

	block := world.Block(WorldBlockEvs)
	if block == nil || block.RunCount() != 1 {
		t.Fatal("MODEL-2 needs the original private EVS block")
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop private EVS %s: %v", checkpoint, err)
	}
	info, contents, err := readVersion()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(contents) != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable ||
		unavailable.Recorded || !unavailable.RefusesNothing() {
		t.Fatalf("the independent terminal vault read did not see EVS unavailable with zero bytes %s: %v", checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != 1 {
		t.Fatal("private EVS did not stay stopped through the independent read")
	}
	t.Logf("MODEL-2 the independent reader observed EVS unavailable %s", checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart private EVS on the same stores: %v", err)
	}
	info, contents, err = readVersion()
	if err != nil || info == nil || info.Path != baseline.Path || info.RefId != baseline.RefId || info.Version != baseline.Version ||
		info.CommitVersion != baseline.CommitVersion || info.PushId != baseline.PushId || info.SignerSidecarId != baseline.SignerSidecarId ||
		info.GitOid != baseline.GitOid || !bytes.Equal(contents, before.Bytes()) {
		t.Fatalf("the restarted EVS did not return the same signed terminal call on a fresh read: %v", err)
	}
	t.Logf("MODEL-2 the independent reader recovered the same signed local call %s on a fresh EVS read", checkpoint)
}

func (self *userModel2VaultRead) readSignedAnswer(ctx context.Context, t testing.TB, agent sidecar.HarnessAgent) *sidecar.RecordReadEntry {
	t.Helper()
	runId := agent.Run().Id()
	view, err := self.reader.SessionReader().Open(ctx, self.vaultId, runId)
	if err != nil {
		t.Fatalf("open the terminal tool run on the independent device: %v", err)
	}
	answerId := userBot4AnswerNode(t, view, userModelTerminalAnswer)
	answer, _ := view.Node(answerId)
	for _, call := range view.Calls {
		callContext := call.Body.GetContext()
		if !slices.ContainsFunc(callContext.GetOutputNodeIds(), func(id []byte) bool { return bytes.Equal(id, answerId[:]) }) {
			continue
		}
		entry, found := self.reader.Reader().Entry(self.vaultId, call.EntryId)
		if !found || entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 ||
			!bytes.Equal(entry.Header.Header.GetRunId(), runId[:]) || !bytes.Equal(entry.Header.Header.GetAgentId(), agent.Id().Bytes()) ||
			call.WriterSidecarId != self.writerId || answer.WriterSidecarId != self.writerId ||
			!bytes.Equal(answer.Body.GetParentNodeId(), callContext.GetInputNodeId()) ||
			call.Body.GetModel() != userLocalModel || call.Body.GetRoute() != sidecar.RecordModelCallRouteLocal || call.Body.GetReportedMicroUsd() != 0 {
			t.Fatal("the recovered terminal answer lacks the writer's signed, free local call")
		}
		rebuilt, err := sidecar.SessionRebuild(ctx, &sidecar.SessionRebuildArgs{Run: view, Call: call})
		if err != nil || rebuilt.Check != sidecar.SessionCheckVerified || !rebuilt.Exact || rebuilt.Request == nil {
			t.Fatalf("rebuild the exact signed terminal request: %v", err)
		}
		data, err := json.Marshal(rebuilt.Request)
		if err != nil || !bytes.Contains(data, []byte(userModelTerminalRead)) || !bytes.Contains(data, []byte(userModelTerminalNote)) {
			t.Fatalf("the signed request did not retain the terminal prompt and tool result: %v", err)
		}
		return entry
	}
	t.Fatal("the signed terminal tool answer had no corresponding local model call")
	return nil
}

// Counts network observations independently of the provider, ledger and CLI.
type userModelTerminalTraffic struct {
	chunks    atomic.Int64
	libraries atomic.Int64
	stateLock sync.Mutex
	broker    []string
}

// What the device asked the compute broker for, but for model files, counted
// apart, and the balance and the overruns, which an enrolled device reads
// together whenever it connects, whatever model it uses.
func (self *userModelTerminalTraffic) brokerRequests() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.broker)
}

// Notes a request that a use of a model sends the broker. The catalog's pages and the reads of the balance and the
// overruns come whatever model is used, so they are left out.
func (self *userModelTerminalTraffic) observeBroker(request *http.Request) {
	path := request.URL.Path
	if !strings.HasPrefix(path, "/v1/") && !strings.HasPrefix(path, "/compute/") ||
		strings.HasPrefix(path, "/compute/models/") ||
		request.Method == http.MethodGet && (path == "/compute/balance" || path == "/compute/overruns") {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.broker = append(self.broker, request.Method+" "+path)
}

// The stock API supplies model weights. The synthetic engine file is served
// beside them, pinned by the same local release manifest.
func newUserModelTerminalMirror(ctx context.Context, t testing.TB, world *directComputeWorld) (*userModelMirror, *userModelTerminalTraffic) {
	t.Helper()
	mirror := newUserModelMirror(ctx, t, world.World)
	traffic := &userModelTerminalTraffic{}
	const libraryPath = "/user-model-terminal-engine"
	digest := sha256.Sum256([]byte(userModelTerminalBytes))
	manifest := mirror.manifest()
	manifest.Engines = append(manifest.Engines, &sidecar.InferManifestEngine{
		Platform: runtime.GOOS + "/" + runtime.GOARCH, Version: "v0.19.1",
		Libraries: []*sidecar.InferManifestFile{{Name: userModelTerminalLibrary, Url: mirror.phoneApi + libraryPath,
			ByteCount: int64(len(userModelTerminalBytes)), Sha256: hex.EncodeToString(digest[:])}},
	})
	// A second model as large in memory as the first. The device holds one.
	second := mirror.files.seed(ctx, t, []byte(strings.Repeat("Second synthetic model bytes.\n", 512)))
	other := *manifest.Models[0]
	other.Model = userModelTerminalSecondPart
	other.Files = []*sidecar.InferManifestModelFile{{
		InferManifestFile: sidecar.InferManifestFile{
			Name: userModelTerminalSecondPart + ".litertlm", Url: mirror.phoneApi + userLocalModelPublisherPath,
			ByteCount: second.ByteCount(), Sha256: second.FileSha256(),
		},
		IndexSha256: second.IndexSha256(),
	}}
	manifest.Models = append(manifest.Models, &other)
	sidecar.UseInferReleaseManifestForTest(t, manifest)
	world.T3().Api().SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		if strings.HasPrefix(request.URL.Path, mirror.path+"/chunks/") {
			traffic.chunks.Add(1)
		}
		traffic.observeBroker(request)
		if request.URL.Path == libraryPath {
			traffic.libraries.Add(1)
			if request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
				mirror.credentials.Add(1)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
				ContentLength: int64(len(userModelTerminalBytes)), Body: io.NopCloser(strings.NewReader(userModelTerminalBytes))}, nil
		}
		return mirror.observe(request, serve)
	})
	return mirror, traffic
}

// The native CLI uses a private daemon socket over the enrolled device.  The
// real pull and process client share the ordinary desktop engine directories.
func newUserModelTerminal(t testing.TB, ctx context.Context, world *directComputeWorld, running *sidecar.Sidecar, executable, helper string) (*userGatewayCli, *sidecar.Daemon, string, func()) {
	t.Helper()
	directory := t.TempDir()
	stateDirectory := filepath.Join(directory, "state", "ur", userModelTerminalInstance)
	files := sidecar.InferDesktopLocalDirectory(stateDirectory)
	engineDirectory, modelDirectory := sidecar.InferEngineDirectory(files), sidecar.InferModelDirectory(files)
	manifest, err := sidecar.InferReleaseManifest(sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{stateDirectory, engineDirectory, modelDirectory} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	device := &sidecar.InferDeviceCapabilities{Platform: runtime.GOOS + "/" + runtime.GOARCH, Class: sidecar.InferDeviceClassDesktop,
		MemoryByteCount: 8 * 1024 * 1024 * 1024, Accelerators: []sidecar.InferAccelerator{sidecar.InferAcceleratorCpu}}
	var engine *sidecar.InferEngineProcess
	pull, err := sidecar.NewInferPull(&sidecar.InferPullArgs{
		ApiUrl: world.T3().Api().Settings().ApiOrigin, Transport: world.T3().Api().Transport(), Manifest: manifest,
		EngineDirectory: engineDirectory, ModelDirectory: modelDirectory,
		Device: func(ctx context.Context) (*sidecar.InferDeviceCapabilities, error) { return engine.Capabilities(ctx) },
	})
	if err != nil {
		t.Fatal(err)
	}
	replaceEngine := func() {
		if engine != nil {
			engine.Close()
		}
		engine, err = sidecar.NewInferEngineProcess(&sidecar.InferEngineProcessArgs{
			HelperPath: helper, HelperArgs: []string{"-test.run=^TestUserModelEngineFixture$"},
			HelperEnv: []string{userModelEngineEnv + "=1"}, Manifest: manifest, Capabilities: device,
			StateDirectory: stateDirectory, EngineDirectory: engineDirectory, ModelDirectory: modelDirectory, Models: pull,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := running.SetInferLocalEngine(engine); err != nil {
			t.Fatal(err)
		}
	}
	replaceEngine()
	t.Cleanup(func() { engine.Close() })
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{Instance: userModelTerminalInstance, Home: directory,
		StateDirectory: stateDirectory, Version: sidecar.Version, SocketPath: filepath.Join(directory, "ur", userModelTerminalInstance+".sock"),
		Local: sidecar.DefaultSidecarSettings().LocalSettings})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	methods := append(sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx, Pull: pull}), daemon.HarnessMethods()...)
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the terminal daemon: %v", err)
		}
	})
	t.Setenv("XDG_RUNTIME_DIR", directory)
	return &userGatewayCli{executable: executable, home: directory, instance: userModelTerminalInstance, env: []string{
		"HOME=" + directory, "XDG_RUNTIME_DIR=" + directory, "XDG_STATE_HOME=" + filepath.Join(directory, "state"),
		"XDG_CONFIG_HOME=" + directory, "UR_INSTANCE=" + userModelTerminalInstance, "TERM=dumb",
	}}, daemon, engineDirectory, replaceEngine
}

// Gets the generated text and the PID of the confined helper that served it.
func inferUserModelTerminal(t testing.TB, ctx context.Context, terminal *userGatewayCli, prompt string) int {
	t.Helper()
	return inferUserModelTerminalOn(t, ctx, terminal, userLocalModel, prompt)
}

// Has the terminal answer a prompt with a local model, and returns the process id of the engine that did.
func inferUserModelTerminalOn(t testing.TB, ctx context.Context, terminal *userGatewayCli, model string, prompt string) int {
	t.Helper()
	output, err := runUserCliWithoutTty(terminal.command(ctx, terminal.executable, "infer", "--model="+model, prompt))
	process, echoed, found := strings.Cut(strings.TrimSpace(string(output)), ": echo: ")
	pid, pidErr := strconv.Atoi(strings.TrimPrefix(process, "engine "))
	if err != nil || !found || pidErr != nil || pid <= 0 || echoed != prompt {
		t.Fatalf("the terminal did not stream a complete local answer: %v\n%s", err, output)
	}
	return pid
}

// Both views attach to the same native Harness agent. Its one configured tool
// is the local workspace reader, independent of the child's allowed files.
func openUserModelTerminalHarness(t testing.TB, ctx context.Context, terminal *userGatewayCli, running *sidecar.Sidecar, name string) (func(string) string, <-chan string, *sdk.Sidecar, func(), sidecar.HarnessAgent) {
	t.Helper()
	harness, err := running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	workspace := t.TempDir()
	harness.SetHost(userModelTerminalWorkspace(workspace))
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: userLocalModel, Tools: []string{"read"}})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := userOneWorkspace(userWorkspaceParent(t, running))
	if err != nil {
		t.Fatalf("the terminal agent did not open its private workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(opened, "terminal-note.txt"), []byte(userModelTerminalNote), 0600); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = userModelTerminalInstance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	view, err := app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	if id, err := view.NewAgent(fmt.Sprintf(`{"name":%q}`, name)); err != nil || id != agent.Id().String() {
		t.Fatalf("the desktop SDK did not attach to the same agent: %v", err)
	}
	events := make(chan string, 256)
	listener := view.AddListener(userModelHarnessListener(func(event string) {
		select {
		case events <- event:
		case <-ctx.Done():
		}
	}))
	t.Cleanup(listener.Close)
	return func(prompt string) string {
		t.Helper()
		// the line view, which shows the tool results and the retry beside the answer
		command := terminal.command(ctx, terminal.executable, "harness", "--plain", "--agent="+name)
		command.Stdin = strings.NewReader(prompt + "\n")
		output, err := runUserCliWithoutTty(command)
		if err != nil {
			t.Fatalf("Dana's terminal Harness: %v\n%s", err, output)
		}
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatal(err)
		}
		return string(output)
	}, events, app, listener.Close, agent
}

// The test-owned workspace lives outside the helper's engine and model paths.
type userModelTerminalWorkspace string

// See HarnessHost.
func (self userModelTerminalWorkspace) WorkspaceDirectory() string { return string(self) }

// See HarnessHost.
func (self userModelTerminalWorkspace) Mobile() bool { return false }

// See HarnessHost.
func (self userModelTerminalWorkspace) Foreground() bool { return true }

// Reads the desktop SDK's copy of the typed terminal events for this turn.
func awaitUserModelTerminalEvents(t testing.TB, ctx context.Context, events <-chan string, text string, usingTool bool, retry bool) {
	t.Helper()
	answer, tool := false, false
	starts, ends := 0, 0
	for {
		select {
		case line := <-events:
			event := &sidecar.HarnessEvent{}
			if err := json.Unmarshal([]byte(line), event); err != nil {
				t.Fatal(err)
			}
			switch event.Type {
			case sidecar.HarnessEventMessageEnd:
				message := event.Message()
				answer = answer || message != nil && message.Role() == sidecar.HarnessPiRoleAssistant && strings.Contains(message.Text(), text)
			case sidecar.HarnessEventToolExecutionEnd:
				var name string
				var failed bool
				event.Decode("toolName", &name)
				event.Decode("isError", &failed)
				tool = name == "read" && !failed && strings.Contains(line, userModelTerminalNote)
			case sidecar.HarnessEventAutoRetryStart:
				starts += 1
			case sidecar.HarnessEventAutoRetryEnd:
				var success bool
				event.Decode("success", &success)
				if success {
					ends += 1
				}
			case sidecar.HarnessEventAgentSettled:
				var aborted bool
				event.Decode("aborted", &aborted)
				if aborted || !answer || tool != usingTool || retry && (starts != 1 || ends != 1) || !retry && (starts != 0 || ends != 0) {
					t.Fatalf("the desktop SDK saw answer=%t tool=%t retries=%d/%d aborted=%t", answer, tool, starts, ends, aborted)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("wait for the desktop SDK's Harness events: %v", ctx.Err())
		}
	}
}

// A local harness sends the same model name to the ordinary gateway recorder
// and router. The replay confirms that it reached the post-crash engine.
func runUserModelTerminalGateway(t testing.TB, ctx context.Context, daemon *sidecar.Daemon, running *sidecar.Sidecar, settings *sidecar.SidecarSettings, pid int) {
	t.Helper()
	processes := sidecartest.NewFakeProcessTable(sidecar.RealClock{})
	mcpSettings := mcp.NewMcpServerSettings(settings, sidecar.Version)
	mcpSettings.Processes = processes
	ports := sidecar.DefaultGatewaySettings()
	ports.PortFirst, ports.PortLast = 51000, 59000
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: t.TempDir(), Settings: ports, Processes: processes})
	defer gateway.Close()
	router, err := running.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	hosts := &gatewaySessionNetwork{Sidecar: running, router: router}
	gateway.SetHosts(hosts)
	gateway.SetRunBinder(mcp.NewMcpServer(mcp.DaemonOf(daemon), mcpSettings).Binder().GatewayRunBinder())
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts})})
	defer fronts.Close()
	_, token := mintGatewaySession(t, ctx, gateway, processes, "terminal-codex")
	const prompt = "Answer the gateway on this local model."
	request := &gatewaySessionRequest{
		url:   "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gateway.Status().Port)) + "/v1/responses",
		token: token.Token, session: "terminal-local-model", key: "terminal-turn",
		body: fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"store":false,"stream":true}`, userLocalModel, prompt),
	}
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	reply := request.send(ctx, client, nil)
	if reply.err != nil || reply.status != http.StatusOK || !bytes.Contains(reply.body, []byte("response.completed")) ||
		!bytes.Contains(reply.body, []byte(fmt.Sprintf("engine %d: echo: %s", pid, prompt))) {
		t.Fatalf("the gateway did not stream the same local model: HTTP %d, %v\n%s", reply.status, reply.err, reply.body)
	}
}

// The account, charge listing and spend view all use the real compute API.
func checkUserModelTerminalAccount(t testing.TB, ctx context.Context, account *sidecar.ComputeClient, before *computeledger.ComputeBalanceState) {
	t.Helper()
	balance, err := account.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != before.BalanceNanoUsd || balance.AvailableNanoUsd != before.AvailableNanoUsd ||
		balance.HeldNanoUsd != 0 || int64(balance.Version) != before.Version {
		t.Fatalf("local calls changed the funded balance: %+v, %v", balance, err)
	}
	charges, err := account.Charges(ctx, "")
	if err != nil || len(charges.Charges) != 0 {
		t.Fatalf("local calls appeared in charge history: %+v, %v", charges, err)
	}
	spend, err := account.Spend(ctx, sidecar.ComputeSpendByModel)
	if err != nil || spend.FirstChargeDay != "" || spend.HeldNanoUsd != 0 || spend.AllTotal.Count != 0 || spend.AllTotal.AmountNanoUsd != 0 {
		t.Fatalf("local calls appeared in the spend view: %+v, %v", spend, err)
	}
}
