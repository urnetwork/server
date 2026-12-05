//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// REC-7's cloud workspaces use the native project installer, token-file
// enrollment, Record deposits and signed port grants. The vendor runs in a
// disposable fixture and both its HTTPS proxy and port listeners stay on loopback.
package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

const userCloudRecordTag = "cloud-coding"

// Dana checks in the installed project files, opens a tagged cloud run on
// her phone, and later allows a particular laptop TCP port for one hour.
func TestE2eUserRec7(t *testing.T) {
	requireUserSdkFixture(t)
	binary := os.Getenv("UR_START3_CLI")
	if binary == "" {
		t.Skip("requires a local ur binary in UR_START3_CLI")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("UR_START3_CLI must be an absolute path")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	// The installer recognizes its own executable as ur.
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil || filepath.Base(binary) != "ur" {
		t.Fatalf("UR_START3_CLI must point to the native executable named ur: %v", err)
	}
	stock := readUserRec7Schedule(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.KeyResyncInterval = time.Second
		})
		defer world.Close()
		defer space.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { stock.storeFaults.Add(1) })
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		setupCtx, finishSetup := userCloudRecordPhase(ctx, t, "prepare Dana's team, phone and private vault", time.Minute)
		defer finishSetup()
		settings := DefaultWorldTeamSettings()
		settings.Name = "cloud-record"
		settings.OwnerDeviceCount = 1
		settings.Tags = []string{userCloudRecordTag}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(setupCtx, settings)
		if err != nil {
			t.Fatalf("prepare Dana's team: %v", err)
		}
		tagId, ok := team.TagId(userCloudRecordTag)
		if !ok {
			t.Fatal("the private fixture did not declare the cloud-coding tag")
		}
		laptop := team.Owner.Devices()[0]
		phone := openUserSdkPhoneWithRoot(setupCtx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(setupCtx, t, laptop, phone.app)
		ownerEvs := laptop.Sidecar().EvsClient()
		if ownerEvs == nil {
			t.Fatal("Dana's laptop has no EVS replica")
		}
		vault, err := ownerEvs.CreateRepo(setupCtx, &sidecar.EvsCreateRepoArgs{
			Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &laptop.MemberId, Confirmed: true,
		})
		if err != nil {
			t.Fatalf("create Dana's hosted vault: %v", err)
		}
		vaultId := vault.RepoId()
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(setupCtx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow Dana's vault registration on the phone: %v", err)
		}
		ownerRecord := bindUserCloudRecordWriter(t, laptop.Sidecar(), laptop.Follower().Client())
		if err := ownerRecord.PrepareDirectWrites(setupCtx); err != nil {
			t.Fatalf("prepare Dana's direct record writer: %v", err)
		}
		phoneRecord, err := phone.app.Core().Record()
		phoneEvs := phone.app.Core().EvsClient()
		if err != nil || phoneEvs == nil || phone.app.GetEvs() == nil {
			t.Fatalf("open Dana's independent phone vault: %v", err)
		}
		const privatePath, privateText = "private.txt", "Dana's existing vault contents"
		privateWrite, err := vault.Write(setupCtx, &sidecar.EvsWriteArgs{Path: privatePath, Content: strings.NewReader(privateText), Size: int64(len(privateText))})
		if err != nil {
			t.Fatalf("put the known private file in Dana's own vault: %v", err)
		}
		for _, repo := range []*sidecar.EvsRepo{vault, phoneEvs.Repo(vaultId)} {
			awaitPassiveVaultT3(t, setupCtx, "an authorized device to verify the same private file the VM will request", func(readCtx context.Context) (bool, error) {
				var content bytes.Buffer
				read, err := repo.ReadHead(readCtx, &sidecar.EvsReadArgs{Path: privatePath, Fresh: true}, &content)
				if errors.Is(err, sidecar.ErrGkmKeyMissing) || errors.Is(err, sidecar.ErrGkmUnavailable) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				if read == nil || read.PushId != privateWrite.PushId || read.SignerSidecarId != laptop.Sidecar().Identity().SidecarId ||
					content.String() != privateText {
					return false, errors.New("the authorized vault read did not verify Dana's exact signed file")
				}
				return true, nil
			})
		}
		finishSetup()

		projectCtx, finishProject := userCloudRecordPhase(ctx, t, "install and commit the cloud project configuration", 25*time.Second)
		defer finishProject()
		project := newUserRestoreWorktree(projectCtx, t, git, map[string]string{"rehearsal.txt": "Rehearsal starts at seven.\n"})
		keyFile := filepath.Join(t.TempDir(), "cloud-key")
		author := newUserCloudRecordCli(t, binary, git, t.TempDir())
		installUserCloudRecordProject(projectCtx, t, author, project, keyFile, true)
		runUserCloudRecordGit(projectCtx, t, author, git, project, "add", "--all")
		runUserCloudRecordGit(projectCtx, t, author, git, project, "commit", "--quiet", "-m", "Record coding sessions in this project")
		commit := runUserCloudRecordGit(projectCtx, t, author, git, project, "rev-parse", "HEAD")
		committed := runUserCloudRecordGit(projectCtx, t, author, git, project, "archive", "HEAD")
		if bytes.Contains(committed, []byte("ur-authkey-")) || !bytes.Contains(committed, []byte(".claude/settings.json")) ||
			!bytes.Contains(committed, []byte(".mcp.json")) {
			t.Fatal("the project commit did not hold secret-free installed hooks and MCP")
		}
		finishProject()

		api := world.T3().Api()
		leases := make(chan userCiLeaseReply, 2)
		api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			reply, err := serve()
			if err != nil || request.Method != http.MethodPost || request.URL.Path != "/network/enroll" {
				return reply, err
			}
			defer reply.Body.Close()
			body, err := io.ReadAll(reply.Body)
			if err != nil {
				return nil, err
			}
			lease := userCiLeaseReply{status: reply.StatusCode}
			if reply.StatusCode == http.StatusOK {
				if err := json.Unmarshal(body, &lease.enrolled); err != nil {
					return nil, err
				}
			}
			select {
			case leases <- lease:
			default:
				return nil, errors.New("the cloud fixture observed an unexpected enrollment")
			}
			reply.Body = io.NopCloser(bytes.NewReader(body))
			return reply, nil
		})
		defer api.SetApiHook(nil)
		var gone atomic.Bool
		transport, proxy, allowed := newUserCloudRecordProxy(t, laptop.Settings, &gone)
		unlisted, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://unlisted-cloud.example/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if response, err := transport.RoundTrip(unlisted); err == nil {
			response.Body.Close()
			t.Fatal("the private proxy connected to an unlisted fixture host")
		}
		anchor, err := laptop.Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		enrollAnchor := &sidecar.SidecarEnrollAnchor{GenesisSha256: anchor.GenesisSha256}
		before, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil {
			t.Fatal(err)
		}

		start := func(sessionId string) *userCloudRecordVm {
			t.Logf("open the cloud workspace for %s", sessionId)
			connectCtx, finishConnect := userCloudRecordPhase(ctx, t, "clone the project and enroll from its committed startup hook", 40*time.Second)
			defer finishConnect()
			key := createUserCloudRecordKey(connectCtx, t, world, team, tagId)
			runner := startUserCiRunner(ctx, t, binary, laptop.Settings, transport, enrollAnchor)
			vm := newUserCloudRecordVm(connectCtx, t, runner, git, project, commit, keyFile, sidecar.Id(team.NetworkId))
			t.Cleanup(func() { vm.close(t) })
			if err := os.WriteFile(keyFile, []byte(key), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(keyFile) })
			vm.harness.writeTranscript(t, sessionId, userCloudRecordReply)
			output, err := runner.connect(connectCtx, keyFile, "REC7_FIXTURE_NOTE=ur-authkey-environment-canary")
			if err == nil || !strings.Contains(output, "environment") || bytes.Contains([]byte(output), []byte(key)) || len(leases) != 0 {
				t.Fatal("ur did not reject a key-shaped environment before enrollment")
			}
			if info, err := os.Stat(keyFile); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("the environment refusal did not preserve the private token file: %v", err)
			}
			vm.hook(connectCtx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "cloud-fixture"})
			if _, err := os.Stat(keyFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the committed SessionStart retained its token file: %v", err)
			}
			vm.lease = nextUserCiLease(connectCtx, t, leases)
			vm.identity = awaitUserCiIdentity(connectCtx, t, runner.core)
			if vm.lease.status != http.StatusOK || vm.lease.enrolled.Close == "" ||
				vm.lease.enrolled.ApprovalState != model.NetworkEnrollApprovalStatePending ||
				sidecar.Id(vm.lease.enrolled.ClientId) != vm.identity.ClientId || vm.identity.NetworkId != sidecar.Id(team.NetworkId) {
				t.Fatal("the committed hook did not mint the expected ephemeral team enrollment")
			}
			finishConnect()
			vm.admit(ctx, t, team, laptop, tagId, vaultId)
			workCtx, finishWork := userCloudRecordPhase(ctx, t, "refuse the existing vault read, then record the cloud work", 35*time.Second)
			defer finishWork()
			var private bytes.Buffer
			_, err = vm.replica.Evs().Repo(vaultId).ReadHead(workCtx, &sidecar.EvsReadArgs{Path: privatePath, Fresh: true}, &private)
			if !userCloudVaultReadScopeRefused(err) {
				t.Fatalf("the cloud sidecar did not receive a vault access refusal: %v", err)
			}
			if workCtx.Err() != nil || private.Len() != 0 {
				t.Fatal("the cloud sidecar received existing vault data")
			}
			t.Log("REC-7 the tagged VM's private-file read received a scope denial with zero bytes")
			// A repeated start after admission uses the same committed command.
			// The consumed token is absent and the real hook binds the same vendor session.
			vm.hook(workCtx, t, sessionId, "SessionStart", map[string]any{"source": "resume", "model": "cloud-fixture"})
			if len(leases) != 0 {
				t.Fatal("reopening the session tried to reuse the consumed key")
			}
			vm.work(workCtx, t, sessionId)
			vm.run = vm.harness.run(workCtx, t, sessionId)
			session := openUserRecordGitMcp(workCtx, t, vm.harness)
			tools, toolsErr := session.ListTools(workCtx, &mcpclient.ListToolsParams{})
			session.Close()
			if toolsErr != nil || tools == nil || len(tools.Tools) == 0 {
				t.Fatalf("the committed entry did not open the installed MCP catalog: %v", toolsErr)
			}
			transcript, err := os.ReadFile(vm.harness.transcriptPath(sessionId))
			if err != nil || bytes.Contains(transcript, []byte(key)) || bytes.Contains(committed, []byte(key)) {
				t.Fatalf("the cloud auth key reached the project or transcript: %v", err)
			}
			return vm
		}

		first := start("cloud-rehearsal")
		defer first.close(t)
		first.hook(ctx, t, "cloud-rehearsal", "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
		first.flush(ctx, t, ownerRecord, vaultId)
		firstTranscript := checkUserCloudRecord(ctx, t, phone.app.Core(), phoneRecord, first, vaultId, tagId, true)
		t.Log("REC-7 phone verified the completed VM's signed transcript and closing coverage")
		if stock.at(userRec7AfterCompletedRun) {
			stock.checkTranscript(ctx, t, world, phone.app.Core(), laptop.Sidecar().Identity(), first.identity, firstTranscript)
		}
		closeCtx, finishClose := userCloudRecordPhase(ctx, t, "close the completed cloud lease", 15*time.Second)
		defer finishClose()
		first.closeLease(closeCtx, t, transport, laptop.Settings.ApiUrl)
		finishClose()
		first.close(t)
		if active, err := worldNetworkActiveClientIds(ctx, team.NetworkId); err != nil || active[first.lease.enrolled.ClientId] || len(active) != len(before) {
			t.Fatalf("the normal cloud exit did not leave just Dana's enrolled clients: %v", err)
		}
		t.Log("REC-7 normally closed the first ephemeral lease")

		second := start("cloud-preview")
		defer second.close(t)
		if second.identity.SidecarId == first.identity.SidecarId || second.run.RunId == first.run.RunId {
			t.Fatal("a new cloud workspace reused a prior identity or record run")
		}
		// The cloud harness finishes its turn before asking for the preview
		// port. Stop tails the transcript while the VM and session stay live.
		second.hook(ctx, t, "cloud-preview", "Stop", map[string]any{"stop_hook_active": false})
		second.flush(ctx, t, ownerRecord, vaultId)
		secondTranscript := checkUserCloudRecord(ctx, t, phone.app.Core(), phoneRecord, second, vaultId, tagId, false)
		t.Log("REC-7 phone verified the live VM's signed transcript before its port grant")
		if stock.at(userRec7BeforePortGrant) {
			stock.checkTranscript(ctx, t, world, phone.app.Core(), laptop.Sidecar().Identity(), second.identity, secondTranscript)
		}
		checkUserCloudRecordPort(ctx, t, team, laptop, phone.app, phoneRecord, ownerRecord, second, vaultId)
		t.Log("REC-7 verified the phone-approved laptop port grant and its expiry")
		if active, err := worldNetworkActiveClientIds(ctx, team.NetworkId); err != nil || !active[second.lease.enrolled.ClientId] {
			t.Fatalf("the lease was absent before the abrupt VM stop: %v", err)
		}
		// The simulated vendor drops the VM without SessionEnd or a close POST.
		reapCtx, finishReap := userCloudRecordPhase(ctx, t, "drop the second workspace and reap its abandoned lease", 30*time.Second)
		defer finishReap()
		gone.Store(true)
		second.close(t)
		if active, err := worldNetworkActiveClientIds(ctx, team.NetworkId); err != nil || !active[second.lease.enrolled.ClientId] {
			t.Fatalf("the stopped VM sent a goodbye instead of leaving its lease: %v", err)
		}
		reap := model.DefaultNetworkClientLeaseSettings()
		reaped, err := model.ReapEphemeralClients(reapCtx, server.NowUtc().Add(reap.ReapAfter+time.Minute), nil, reap)
		if err != nil || reaped == nil || reaped.ReapedCount != 1 {
			t.Fatalf("the production reaper did not take the abandoned lease: %+v %v", reaped, err)
		}
		if active, err := worldNetworkActiveClientIds(ctx, team.NetworkId); err != nil || active[second.lease.enrolled.ClientId] || len(active) != len(before) {
			t.Fatalf("the abandoned cloud lease survived its idle bound: %v", err)
		}
		checkUserCloudRecord(ctx, t, phone.app.Core(), phoneRecord, second, vaultId, tagId, false)
		checkUserCloudRecordProxy(t, proxy, allowed, vaultId, first.identity, second.identity)
		t.Log("REC-7 phone verified the surviving cloud record and both tagged deposits after reaping")
		if stock.at(userRec7AfterLeaseReaped) {
			stock.checkTranscript(ctx, t, world, phone.app.Core(), laptop.Sidecar().Identity(), second.identity, secondTranscript)
		}
		if stock != nil {
			stock.completed = true
		}
	})
}

type userRec7Checkpoint string

const (
	userRec7AfterCompletedRun userRec7Checkpoint = "after-completed-cloud-run"
	userRec7BeforePortGrant   userRec7Checkpoint = "before-live-port-grant"
	userRec7AfterLeaseReaped  userRec7Checkpoint = "after-abandoned-lease-reaped"
)

type userRec7StockRun struct {
	seed        string
	checkpoint  userRec7Checkpoint
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserRec7Schedule(t testing.TB) *userRec7StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("REC-7 scheduling requires the hosted stack variant, a canonical decimal seed, and an explicit chaos mode")
	}
	stock := &userRec7StockRun{seed: seedText}
	if chaos == "1" {
		checkpoints := [...]userRec7Checkpoint{userRec7BeforePortGrant, userRec7AfterLeaseReaped, userRec7AfterCompletedRun}
		stock.checkpoint = checkpoints[seed%uint64(len(checkpoints))]
	}
	return stock
}

func (stock *userRec7StockRun) at(checkpoint userRec7Checkpoint) bool {
	return stock != nil && stock.checkpoint == checkpoint
}

func (stock *userRec7StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	chaos := stock.checkpoint != ""
	wantCuts := 0
	if chaos {
		wantCuts = 1
	}
	if storeFaults := stock.storeFaults.Load(); !stock.completed || stock.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("REC-7 completed=%t, verified %d EVS outages (want %d), and observed %d store fault plans",
			stock.completed, stock.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"REC-7","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, chaos, stock.cuts)
}

// The phone verifies the VM's saved signature inside the laptop's signed EVS
// copy and freshly reads that same file version across a private EVS restart.
func (stock *userRec7StockRun) checkTranscript(ctx context.Context, t testing.TB, world *World, phone *sidecar.Sidecar,
	owner, vm *sidecar.SidecarIdentity, entry *sidecar.RecordReadEntry) {
	t.Helper()
	phoneId := phone.Identity().SidecarId
	if phoneId == owner.SidecarId || phoneId == vm.SidecarId {
		t.Fatal("the cloud record recovery needs the independently admitted phone")
	}
	index := slices.IndexFunc(entry.Copies, func(copy *sidecar.RecordEntryCopy) bool {
		return copy.StreamSidecarId == owner.SidecarId
	})
	if index < 0 {
		t.Fatalf("the verified transcript never landed in Dana's own stream at %s", stock.checkpoint)
	}
	source := entry.Copies[index]
	if source.Path == "" || source.Version == 0 {
		t.Fatalf("the phone did not identify the transcript's EVS path and commit at %s", stock.checkpoint)
	}
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(entry.SignedBytes, signed); err != nil {
		t.Fatalf("open the VM's signed transcript header at %s: %v", stock.checkpoint, err)
	}
	phoneKey := phone.ConfigFollower().Client().State().IdentityKey(vm.SidecarId)
	if !bytes.Equal(phoneKey, vm.IdentityPublicKey) || !bytes.Equal(signed.GetSignerId(), vm.SidecarId.Bytes()) {
		t.Fatalf("the transcript signer did not match the phone's admitted VM at %s", stock.checkpoint)
	}
	if err := bridge.VerifySigned(signed, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER,
		bridge.SignedKeyAlgEd25519, phoneKey); err != nil {
		t.Fatalf("verify the transcript with the phone's independently pinned VM key at %s: %v", stock.checkpoint, err)
	}

	repo := phone.EvsClient().Repo(entry.LogId)
	var original bytes.Buffer
	before, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{
		RefName: sidecar.RecordStreamRefName(owner.SidecarId), Path: source.Path, Fresh: true,
	}, &original)
	if err != nil || before == nil || before.Path != source.Path || before.Version == 0 ||
		before.CommitVersion != source.Version || before.RefId == (sidecar.Id{}) ||
		before.PushId == (sidecar.Id{}) || before.GitOid == (sidecar.EvsGitOid{}) ||
		before.SignerSidecarId != owner.SidecarId || before.ClientId != owner.ClientId {
		t.Fatalf("verify the exact signed EVS copy of the cloud transcript at %s: %v", stock.checkpoint, err)
	}
	file := &protocol.RecordEntry{}
	if err := proto.Unmarshal(original.Bytes(), file); err != nil || !proto.Equal(file.GetHeader(), signed) ||
		sidecar.RecordLeafHash(signed.GetBody()) != entry.Leaf || len(file.GetSealedBody()) == 0 {
		t.Fatalf("the stored EVS copy did not carry the phone's verified cloud transcript at %s: %v", stock.checkpoint, err)
	}
	args := &sidecar.EvsReadArgs{RefId: &before.RefId, Path: before.Path, Version: before.Version, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, args, &body)
		return info, body.Bytes(), err
	}

	block := world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private hosted EVS at %s: %v", stock.checkpoint, err)
	}
	info, body, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see retryable EVS 503 with zero bytes at %s: %v", stock.checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != runs {
		t.Fatalf("EVS did not stay stopped during the phone's read at %s", stock.checkpoint)
	}
	t.Logf("REC-7 phone observed retryable EVS 503 with zero bytes at %s", stock.checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private hosted EVS on the same stores at %s: %v", stock.checkpoint, err)
	}
	if block.RunCount() != runs+1 {
		t.Fatalf("the owned EVS did not restart exactly once at %s", stock.checkpoint)
	}
	info, body, err = read()
	if err != nil || info == nil || info.Path != before.Path || info.RefId != before.RefId ||
		info.Version != before.Version || info.CommitVersion != before.CommitVersion || info.PushId != before.PushId ||
		info.SignerSidecarId != before.SignerSidecarId || info.ClientId != before.ClientId || info.GitOid != before.GitOid ||
		!bytes.Equal(body, original.Bytes()) {
		t.Fatalf("the phone did not recover the exact signed cloud transcript at %s: %v", stock.checkpoint, err)
	}
	stock.cuts++
	t.Logf("REC-7 phone recovered the exact VM-signed transcript after EVS restart at %s", stock.checkpoint)
}

// A private vault read can be refused at the EVS scope gate or earlier when
// the client asks OAuth for the GKM/EVS service token for that read.
func userCloudVaultReadScopeRefused(err error) bool {
	if sidecar.IsEvsRefusal(err, protocol.EvsRefusalCode_EVS_REFUSAL_SCOPE) {
		return true
	}
	var exchangeErr *sidecar.SidecarApiError
	return errors.As(err, &exchangeErr) && exchangeErr.Route == "POST /oauth/token" &&
		exchangeErr.Status == http.StatusBadRequest && exchangeErr.Code == "invalid_scope"
}

// Bounds operations inside a phase without shortening a device's lifetime.
func userCloudRecordPhase(ctx context.Context, t testing.TB, name string, limit time.Duration) (context.Context, context.CancelFunc) {
	t.Helper()
	t.Logf("REC-7 %s (up to %s)", name, limit)
	return context.WithTimeout(ctx, limit)
}

// Gives a native terminal an isolated state directory and a key-free environment.
func newUserCloudRecordCli(t testing.TB, binary, git, directory string) *userGatewayCli {
	t.Helper()
	for _, name := range []string{".claude", "ur/ci"} {
		if err := os.MkdirAll(filepath.Join(directory, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &userGatewayCli{executable: binary, home: directory, instance: "ci", env: []string{
		"HOME=" + directory, "XDG_RUNTIME_DIR=" + directory, "XDG_CONFIG_HOME=" + directory, "XDG_STATE_HOME=" + directory,
		"UR_INSTANCE=ci", "TERM=dumb", "PATH=" + filepath.Dir(git), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
	}}
}

// Runs Git only in the private checkout using the fixture's explicit identity.
func runUserCloudRecordGit(ctx context.Context, t testing.TB, cli *userGatewayCli, git, project string, args ...string) []byte {
	t.Helper()
	command := cli.command(ctx, git, append([]string{"-c", "user.name=Dana", "-c", "user.email=dana@cloud.example",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	command.Dir = project
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the private project Git command %s failed: %v", args[0], err)
	}
	return output
}

// Accepts the native installer's exact preview on behalf of the fixture owner.
// VM setup re-seals the same committed bytes in its own local state.
func installUserCloudRecordProject(ctx context.Context, t testing.TB, cli *userGatewayCli, project, keyFile string, preview bool) {
	t.Helper()
	command := cli.command(ctx, cli.executable, "install-harness", userRecordHarnessName, "--project", "--cloud-key-file="+keyFile)
	command.Dir = project
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	defer func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	var output bytes.Buffer
	var buffer [4096]byte
	confirmed := false
	for {
		n, err := terminal.Read(buffer[:])
		output.Write(buffer[:n])
		if !confirmed && strings.Contains(output.String(), "write these changes") {
			if preview {
				if !strings.Contains(output.String(), ".claude/settings.json") || !strings.Contains(output.String(), ".mcp.json") ||
					!strings.Contains(output.String(), "--token-file") || !strings.Contains(output.String(), "--ephemeral") {
					t.Fatal("the project installer did not preview the cloud hook and the MCP entry")
				}
				for _, path := range []string{".mcp.json", ".claude/settings.json"} {
					if _, err := os.Stat(filepath.Join(project, path)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("the project was modified before confirmation: %v", err)
					}
				}
			}
			if _, err := terminal.WriteString("y\n"); err != nil {
				t.Fatal(err)
			}
			confirmed = true
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
				t.Fatal(err)
			}
			break
		}
	}
	if err := command.Wait(); err != nil || !confirmed || !strings.Contains(output.String(), "its config is sealed") {
		t.Fatalf("the native cloud project installer did not seal the confirmed checkout: %v", err)
	}
}

// Projects the published service list onto the exact private HTTPS authorities
// of the T3 world. Keeping those origins intact lets OAuth judge the genuine
// resources and DPoP proofs. Both proxy connections verify TLS against the
// appropriate fixture CA, and the only target dial is the SDK loopback ingress.
func newUserCloudRecordProxy(t testing.TB, template *sidecar.SidecarSettings, gone *atomic.Bool) (http.RoundTripper, *sidecartest.InterceptingProxy, map[string]sidecar.SidecarHostService) {
	t.Helper()
	release, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	data, err := release.PublishedJson()
	if err != nil {
		t.Fatal(err)
	}
	var published struct {
		Version int `json:"version"`
		Hosts   []struct {
			Host string `json:"host"`
			Tcp  int    `json:"tcp"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(data, &published); err != nil || published.Version != 1 {
		t.Fatalf("read the release's published host list: %v", err)
	}
	publishedHosts := map[string]bool{}
	for _, entry := range published.Hosts {
		if entry.Tcp == 443 {
			publishedHosts[entry.Host] = true
		}
	}
	api, err := url.Parse(template.ApiUrl)
	if err != nil || api.Hostname() != "api.s12.localhost" || api.Port() == "" {
		t.Fatalf("the cloud proxy needs the SDK fixture's private TLS ingress: %v", err)
	}
	domain, err := server.Domain()
	if err != nil || api.Host != "api."+domain {
		t.Fatalf("the SDK ingress and OAuth exchange need the same private service domain: %v", err)
	}
	allowed := map[string]sidecar.SidecarHostService{}
	for service, origin := range map[sidecar.SidecarHostService]string{
		sidecar.SidecarHostServiceApi:  template.ApiUrl,
		sidecar.SidecarHostServiceAuth: template.AuthUrl,
		sidecar.SidecarHostServiceEvs:  template.EvsUrl,
		sidecar.SidecarHostServiceGkm:  template.GkmUrl,
	} {
		entry, ok := release.ServiceEntry(service)
		if !ok || !publishedHosts[entry.Host] {
			t.Fatalf("the published list omitted the cloud fixture's %s origin", service)
		}
		private, err := url.Parse(origin)
		if err != nil || private.Scheme != "https" || private.Hostname() != string(service)+".s12.localhost" ||
			private.Port() != api.Port() || private.User != nil || private.Path != "" || private.RawQuery != "" || private.Fragment != "" {
			t.Fatalf("invalid T3 origin for %s: %v", service, err)
		}
		allowed[private.Host] = service
	}
	rootPem, err := os.ReadFile(os.Getenv(connect.ExtraRootCAFileEnv))
	if err != nil {
		t.Fatalf("read the SDK loopback ingress certificate: %v", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(rootPem) {
		t.Fatal("the SDK loopback ingress has no trusted issuer")
	}
	target := net.JoinHostPort("127.0.0.1", api.Port())
	settings := sidecartest.DefaultInterceptingProxySettings()
	settings.TargetRoots = roots
	settings.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if _, ok := allowed[address]; !ok {
			return nil, errors.New("unlisted cloud proxy destination")
		}
		return (&net.Dialer{}).DialContext(ctx, network, target)
	}
	proxy, err := sidecartest.NewInterceptingProxy(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Close)
	proxyAddress, err := proxy.Listen()
	if err != nil {
		t.Fatal(err)
	}
	proxyUrl, err := url.Parse(proxyAddress)
	if err != nil {
		t.Fatal(err)
	}
	proxyRoots := x509.NewCertPool()
	proxyRoots.AddCert(proxy.Certificate())
	transport := &http.Transport{Proxy: http.ProxyURL(proxyUrl), TLSClientConfig: &tls.Config{
		RootCAs: proxyRoots, MinVersion: tls.VersionTLS12,
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return userCloudRecordRoundTripper(func(request *http.Request) (*http.Response, error) {
		if gone.Load() {
			return nil, errors.New("the cloud workspace is offline")
		}
		return transport.RoundTrip(request)
	}), proxy, allowed
}

// Carries the proxy transport with the fixture's online state.
type userCloudRecordRoundTripper func(*http.Request) (*http.Response, error)

// Relays one verified proxy ingress request.
func (self userCloudRecordRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

// Checks the projected HTTPS allowlist, enrollment, and an accepted deposit
// signed by each VM onto its own deposit ref in Dana's vault.
func checkUserCloudRecordProxy(t testing.TB, proxy *sidecartest.InterceptingProxy, allowed map[string]sidecar.SidecarHostService,
	vaultId sidecar.Id, identities ...*sidecar.SidecarIdentity) {
	t.Helper()
	identityByRef := map[sidecar.Id]*sidecar.SidecarIdentity{}
	for _, identity := range identities {
		identityByRef[sidecar.EvsDepositRefId(vaultId, identity.SidecarId)] = identity
	}
	deposits := map[sidecar.Id]bool{}
	var enroll, unlistedRefused bool
	for _, flow := range proxy.Flows() {
		if len(flow.ToTarget) == 0 {
			unlistedRefused = unlistedRefused || (flow.Target == "unlisted-cloud.example:443" && flow.Failure != "")
			continue
		}
		service, ok := allowed[flow.Target]
		if !ok {
			t.Fatal("the private proxy sent data outside its published destination list")
		}
		enroll = enroll || bytes.Contains(flow.ToTarget, []byte("POST /network/enroll "))
		if service == sidecar.SidecarHostServiceEvs {
			readUserCloudRecordProxyDeposits(flow, vaultId, identityByRef, deposits)
		}
	}
	if !enroll || !unlistedRefused || len(deposits) != len(identities) {
		t.Fatalf("the private proxy carried enrollment %v, accepted signed deposits from %d of %d cloud devices, and refused the unlisted host %v",
			enroll, len(deposits), len(identities), unlistedRefused)
	}
}

// Pairs complete HTTP/1.1 exchanges from one EVS proxy flow. A failed read,
// interrupted exchange, or unrelated push cannot satisfy the deposit check.
// No headers, credentials, or raw messages leave this function.
func readUserCloudRecordProxyDeposits(flow *sidecartest.InterceptedFlow, vaultId sidecar.Id,
	identityByRef map[sidecar.Id]*sidecar.SidecarIdentity, deposits map[sidecar.Id]bool) {
	requests := bufio.NewReader(bytes.NewReader(flow.ToTarget))
	replies := bufio.NewReader(bytes.NewReader(flow.FromTarget))
	pushPath := "/evs/v1/repos/" + sidecar.EvsKeyId(vaultId) + "/push"
	for {
		request, err := http.ReadRequest(requests)
		if err != nil {
			return
		}
		response, err := http.ReadResponse(replies, request)
		if err != nil {
			request.Body.Close()
			return
		}
		if request.Method != http.MethodPost || request.URL.Path != pushPath || response.StatusCode != http.StatusOK {
			_, requestErr := io.Copy(io.Discard, request.Body)
			_, responseErr := io.Copy(io.Discard, response.Body)
			request.Body.Close()
			response.Body.Close()
			if requestErr != nil || responseErr != nil {
				return
			}
			continue
		}
		pushBytes, requestErr := io.ReadAll(request.Body)
		replyBytes, responseErr := io.ReadAll(response.Body)
		request.Body.Close()
		response.Body.Close()
		if requestErr != nil || responseErr != nil {
			return
		}
		accepted := &protocol.EvsPushReply{}
		if err := proto.Unmarshal(replyBytes, accepted); err != nil || accepted.GetVersion() == 0 ||
			accepted.GetDepositHead().GetVersion() < accepted.GetVersion() || len(accepted.GetDepositHead().GetChain()) != 32 {
			continue
		}
		push := &protocol.EvsPushRequest{}
		if err := proto.Unmarshal(pushBytes, push); err != nil {
			continue
		}
		statement, err := sidecar.ParseEvsStatementFormat2(push.GetStatement())
		if err != nil {
			continue
		}
		sealed := statement.Push
		refId, err := sidecar.IdFromBytes(sealed.GetRefId())
		identity := identityByRef[refId]
		if err == nil && identity != nil && bytes.Equal(sealed.GetRepoId(), vaultId.Bytes()) &&
			protocol.EvsRefKind(sealed.GetRefKind()) == protocol.EvsRefKind_EVS_REF_DEPOSIT &&
			sealed.GetFlags()&uint32(protocol.EvsPushFlag_EVS_PUSH_CONSUME) == 0 &&
			bytes.Equal(sealed.GetOwnerSidecarId(), identity.SidecarId.Bytes()) &&
			bytes.Equal(sealed.GetSignerSidecarId(), identity.SidecarId.Bytes()) &&
			bytes.Equal(sealed.GetClientId(), identity.ClientId.Bytes()) && statement.Verify(identity.IdentityPublicKey) == nil {
			deposits[refId] = true
		}
	}
}

// Creates one genuine, short-lived fixture key for one tagged cloud VM.
func createUserCloudRecordKey(ctx context.Context, t testing.TB, world *World, team *WorldTeam, tagId sidecar.Id) string {
	t.Helper()
	status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/auth-keys", team.Owner.Root, &model.CreateAuthKeyArgs{
		Tags: []string{hex.EncodeToString(tagId.Bytes())}, DurationSeconds: int64(time.Hour / time.Second), MaxUses: 1, Ephemeral: true,
	})
	var key model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(answer, &key) != nil || key.AuthKey == "" || key.Error != nil {
		t.Fatalf("mint the scoped one-use cloud enrollment key: HTTP %d, %v", status, err)
	}
	return key.AuthKey
}

// One throwaway vendor VM, backed by its own memory-only daemon and local
// checkout. All calls from the harness go through the installed stock commands.
type userCloudRecordVm struct {
	runner   *userCiRunner
	harness  *userRecordHarness
	ingest   *mcp.Ingest
	identity *sidecar.SidecarIdentity
	replica  *sidecar.MemberReplica
	writer   *sidecar.SidecarRecord
	lease    userCiLeaseReply
	run      *sidecar.RunFile
	closed   bool
}

// Opens a fresh checkout, keeps its committed bytes intact during local seal
// setup, and attaches the production MCP catalog to the runner's native socket.
func newUserCloudRecordVm(ctx context.Context, t testing.TB, runner *userCiRunner, git, project string, commit []byte, keyFile string, networkId sidecar.Id) *userCloudRecordVm {
	t.Helper()
	cli := newUserCloudRecordCli(t, runner.binary, git, runner.dir)
	cloudProject := filepath.Join(runner.dir, "checkout")
	runUserCloudRecordGit(ctx, t, cli, git, runner.dir, "clone", "--quiet", "--no-hardlinks", "--", project, cloudProject)
	installUserCloudRecordProject(ctx, t, cli, cloudProject, keyFile, false)
	if after := runUserCloudRecordGit(ctx, t, cli, git, cloudProject, "rev-parse", "HEAD"); !bytes.Equal(after, commit) {
		t.Fatal("VM setup checked out a different commit")
	}
	if after := runUserCloudRecordGit(ctx, t, cli, git, cloudProject, "status", "--porcelain"); len(after) != 0 {
		t.Fatal("VM-local sealing changed the committed project or added files")
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	var relay struct {
		McpServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	for path, target := range map[string]any{".claude/settings.json": &settings, ".mcp.json": &relay} {
		data, err := os.ReadFile(filepath.Join(cloudProject, path))
		if err != nil || json.Unmarshal(data, target) != nil {
			t.Fatalf("read the committed %s in the cloud checkout: %v", path, err)
		}
	}
	hookCommands := map[string]string{}
	for event, matchers := range settings.Hooks {
		for _, matcher := range matchers {
			for _, hook := range matcher.Hooks {
				if command := hook.Command; command != "" {
					if hookCommands[event] != "" {
						t.Fatalf("the installer gave the %s event multiple commands", event)
					}
					hookCommands[event] = command
				}
			}
		}
	}
	start := mcp.HarnessCloudStartCommand(cli.executable, keyFile, cli.instance, hookCommands["UserPromptSubmit"])
	if hookCommands["UserPromptSubmit"] == "" || hookCommands["SessionStart"] != start {
		t.Fatal("the committed SessionStart did not order stock token-file connect before the stock hook")
	}
	serverEntry := relay.McpServers["ur"]
	if serverEntry.Command != cli.executable || len(serverEntry.Args) == 0 || serverEntry.Args[0] != "mcp" {
		t.Fatal("the committed MCP entry does not open the native relay")
	}
	if mcp.HarnessCloudEnvironmentHoldsKey(cli.env) {
		t.Fatal("VM setup inserted a key into the environment inherited by the harness")
	}
	if err := runner.daemon.AddSidecar(networkId, runner.core); err != nil {
		t.Fatal(err)
	}
	settingsMcp := mcp.NewMcpServerSettings(sidecar.DefaultSidecarSettings(), sidecar.Version)
	mcpServer := mcp.NewMcpServer(mcp.DaemonOf(runner.daemon), settingsMcp)
	if err := runner.daemon.RegisterMode(sidecar.DaemonModeMcp, mcpServer.Serve); err != nil {
		t.Fatal(err)
	}
	for _, method := range mcpServer.DaemonMethods() {
		if err := runner.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	hashes := mcp.NewHarnessConfigHashes(&mcp.HarnessConfigHashesArgs{StateDirectory: filepath.Join(runner.dir, "ur", "ci"),
		Executable: func() (string, error) { return runner.binary, nil }, Ingest: settingsMcp.Ingest})
	changed, err := hashes.Check(ctx, userRecordHarnessName, cloudProject)
	if err != nil || changed {
		t.Fatalf("the installed cloud project failed its native config seal: %v", err)
	}
	mcpServer.Binder().SetConfigCheck(hashes.Check)
	points := mcp.NewRestorePoints(&mcp.RestorePointsArgs{Clock: settingsMcp.Clock, Ingest: settingsMcp.Ingest, Git: git})
	ingest := mcp.NewIngest(&mcp.IngestArgs{Server: mcpServer, Restore: points, Home: runner.dir, Record: sidecar.DefaultSidecarSettings().Record})
	mcp.NewDaemonMcpCatalog(mcpServer, ingest).Install(mcpServer)
	return &userCloudRecordVm{runner: runner, ingest: ingest, harness: &userRecordHarness{
		cli: cli, project: cloudProject, config: userRecordInstalledConfig{hookCommands: hookCommands, relay: serverEntry.Command, relayArgs: serverEntry.Args},
	}}
}

// Gives this ephemeral client exactly one signed tag admission. The
// sponsor's existing vault automatically admits deposits without a read key.
func (self *userCloudRecordVm) admit(ctx context.Context, t testing.TB, team *WorldTeam, laptop *sidecart3.T3Device, tagId, vaultId sidecar.Id) {
	t.Helper()
	admitCtx, finish := userCloudRecordPhase(ctx, t, "verify the tagged admission and deposit-only replica", 45*time.Second)
	defer finish()
	identity := self.identity
	pin, err := team.FileStatement(admitCtx, laptop, bridge.SignedType_SIGNED_SIDECAR_ADMIT, &protocol.SidecarAdmit{
		NetworkId: identity.NetworkId.Bytes(), SidecarId: identity.SidecarId.Bytes(), IdentityPublicKey: identity.IdentityPublicKey,
		IdentityAlg: "ed25519", TagIds: [][]byte{tagId.Bytes()}, Ephemeral: true, NotAfter: time.Now().Add(2 * time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatalf("Dana signs the VM's ephemeral admission: %v", err)
	}
	replica, err := self.runner.core.OpenMemberReplica(ctx)
	if err != nil {
		t.Fatalf("open the cloud workspace's member replica: %v", err)
	}
	self.replica = replica
	follower := self.runner.core.ConfigFollower()
	config, err := follower.WaitStanding(admitCtx)
	if err != nil {
		t.Fatalf("the cloud configuration did not stand through the private proxy: %v (%+v)", err, follower.Status())
	}
	state, err := config.WaitFor(admitCtx, pin.GetVersion())
	if err != nil {
		t.Fatalf("the cloud replica did not apply its signed admission: %v", err)
	}
	row := state.SidecarRow(identity.SidecarId)
	_, leaf := state.LeafRank(identity.SidecarId)
	if row == nil || !row.GetEphemeral() || len(row.GetTagIds()) != 1 || !bytes.Equal(row.GetTagIds()[0], tagId.Bytes()) ||
		len(row.GetMemberId()) != 0 || !bytes.Equal(row.GetSponsor(), laptop.MemberId.Bytes()) || leaf {
		t.Fatal("the verified cloud device is not Dana's one-tag ephemeral non-leaf")
	}
	if replica.Evs() == nil {
		t.Fatal("the verified cloud admission did not open its deposit client")
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	subject := sidecar.AclSidecarSubject(identity.SidecarId)
	rights := acl.EvsAccess(subject, vaultId, sidecar.AclTokenAudienceEvs, time.Now()).Rights
	if !rights.Has(sidecar.AclEvsDeposit) || rights.Has(sidecar.AclEvsRead) || rights.Has(sidecar.AclEvsWrite) {
		t.Fatal("the tagged cloud sidecar's vault authority is not deposit-only")
	}
	holders, err := sidecar.KeyHolders(state, vaultId, time.Now())
	if err != nil || slices.ContainsFunc(holders, func(holder sidecar.GkmHolder) bool {
		return bytes.Equal(holder.Id, identity.SidecarId.Bytes())
	}) {
		t.Fatalf("Dana's vault granted a reader key to the ephemeral writer: %v", err)
	}
	// The native recorder reconciles the writable Team directory before its
	// first direct capture. The VM opens that signed generation through GKM resync.
	directoryId := team.DirectoryId()
	if directoryId == vaultId || state.Repo(directoryId).GetKind() != protocol.RepoKind_REPO_KIND_DIRECTORY ||
		!acl.EvsAccess(subject, directoryId, sidecar.AclTokenAudienceEvs, time.Now()).Rights.Has(sidecar.AclEvsRead|sidecar.AclEvsWrite) ||
		!slices.Contains(state.RepoReaders(directoryId), identity.SidecarId) {
		t.Fatal("the signed Team directory did not admit the tagged VM as a readable direct writer")
	}
	const directoryGeneration = 1
	directoryKey := laptop.Sidecar().GkmHeldKey(directoryId, directoryGeneration)
	if directoryKey == nil || directoryKey.RepoId() != directoryId || directoryKey.GroupId() == (sidecar.Id{}) ||
		directoryKey.Generation() != directoryGeneration || len(directoryKey.Commitment()) == 0 ||
		!state.OnChain(directoryKey.Auth()) {
		t.Fatal("Dana's laptop did not hold the signed Team directory's original generation")
	}
	core := self.runner.core
	awaitPassiveVaultT3(t, admitCtx, "the tagged VM to open the signed Team directory generation", func(context.Context) (bool, error) {
		key := core.GkmHeldKey(directoryId, directoryGeneration)
		if key == nil {
			return false, nil
		}
		if key.RepoId() != directoryId || !proto.Equal(key.GenHead(), directoryKey.GenHead()) ||
			!proto.Equal(key.Auth(), directoryKey.Auth()) {
			return false, errors.New("the tagged VM opened a different Team directory generation")
		}
		return true, nil
	})
	if core.GkmRepoKeyHeld(vaultId) {
		t.Fatal("the tagged VM opened a reader key for Dana's deposit-only vault")
	}
	t.Log("REC-7 the tagged VM opened the signed Team directory generation in its native keychain")

	self.writer = bindUserCloudRecordWriter(t, core, config)
	if err := self.writer.PrepareDirectWrites(admitCtx); err != nil {
		t.Fatalf("reconcile the tagged VM's native record writer after the directory delivery: %v", err)
	}
	self.harness.runs, err = core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	t.Log("REC-7 the native recorder reconciled the tagged VM's authorized direct streams")
}

// Binds the same verified EVS replica the daemon's record uses.
func bindUserCloudRecordWriter(t testing.TB, core *sidecar.Sidecar, config *sidecar.ConfigClient) *sidecar.SidecarRecord {
	t.Helper()
	writer, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.BindMemberReplica(config, core.EvsClient()); err != nil {
		t.Fatal(err)
	}
	return writer
}

// Replays the committed compound hook as supplied by the local vendor stub.
// The other events are plain native hook commands from the same settings.
func (self *userCloudRecordVm) hook(ctx context.Context, t testing.TB, sessionId, event string, fields map[string]any) {
	t.Helper()
	if event != "SessionStart" {
		self.harness.hook(ctx, t, sessionId, event, fields)
		return
	}
	data, err := json.Marshal(map[string]any{
		"session_id": sessionId, "cwd": self.harness.project, "hook_event_name": event, "permission_mode": "default",
		"transcript_path": self.harness.transcriptPath(sessionId), "source": fields["source"], "model": fields["model"],
	})
	if err != nil {
		t.Fatal(err)
	}
	hookCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	command := self.harness.cli.command(hookCtx, "/bin/sh", "-c", self.harness.config.hookCommands[event])
	command.Dir, command.Stdin = self.harness.project, bytes.NewReader(data)
	if output, err := command.CombinedOutput(); err != nil || len(output) != 0 {
		t.Fatalf("the committed cloud hook did not finish silently: %v (%d output bytes)", err, len(output))
	}
}

const userCloudRecordPrompt = "Record the rehearsal plan in the cloud workspace."
const userCloudRecordReply = "The rehearsal plan is ready for review."

// Scripted vendor work produces a real recorded transcript, prompt and edit.
func (self *userCloudRecordVm) work(ctx context.Context, t testing.TB, sessionId string) {
	t.Helper()
	self.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": userCloudRecordPrompt})
	const content = "Rehearsal confirmed for seven.\n"
	edit := map[string]any{"tool_name": "Write", "tool_use_id": "cloud-rehearsal-edit",
		"tool_input": map[string]any{"file_path": filepath.Join(self.harness.project, "rehearsal.txt"), "content": content}}
	self.hook(ctx, t, sessionId, "PreToolUse", edit)
	userRestoreWriteFile(t, self.harness.project, "rehearsal.txt", content)
	self.hook(ctx, t, sessionId, "PostToolUse", edit)
	userRestoreCheckFile(t, self.harness.project, "rehearsal.txt", content)
}

// Flushes the cloud's deposit, then lets the owner verify and re-slot it.
func (self *userCloudRecordVm) flush(ctx context.Context, t testing.TB, ownerRecord *sidecar.SidecarRecord, vaultId sidecar.Id) {
	t.Helper()
	ctx, finish := userCloudRecordPhase(ctx, t, "land the cloud deposits and re-slot them in Dana's vault", 35*time.Second)
	defer finish()
	if err := self.writer.Flush(ctx); err != nil {
		t.Fatalf("seal the cloud workspace's deposits: %v", err)
	}
	if err := ownerRecord.Ingester().Ingest(ctx, vaultId); err != nil {
		t.Fatalf("verify the sponsored deposits in Dana's vault: %v", err)
	}
	if err := ownerRecord.Flush(ctx); err != nil {
		t.Fatalf("publish Dana's ingested copies: %v", err)
	}
}

// Checks independently verified hook entries and the writer's signed cloud
// classification on the phone. The closing hook supplies observed coverage.
func checkUserCloudRecord(ctx context.Context, t testing.TB, phone *sidecar.Sidecar, record *sidecar.SidecarRecord,
	vm *userCloudRecordVm, vaultId, tagId sidecar.Id, ended bool) *sidecar.RecordReadEntry {
	t.Helper()
	ctx, finish := userCloudRecordPhase(ctx, t, "read and verify the cloud run on Dana's phone", 25*time.Second)
	defer finish()
	if err := phone.ConfigFollower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("read the cloud admission on the independent phone: %v", err)
	}
	row := phone.ConfigFollower().Client().State().SidecarRow(vm.identity.SidecarId)
	if row == nil || !row.GetEphemeral() || len(row.GetTagIds()) != 1 || !bytes.Equal(row.GetTagIds()[0], tagId.Bytes()) {
		t.Fatal("the independent phone cannot identify the signed record writer as the tagged cloud device")
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("sync the hosted vault's verified record on the independent phone: %v", err)
	}
	var prompt, edit, coverage bool
	var transcript *sidecar.RecordReadEntry
	entryDescriptions := []string{}
	for _, entry := range reader.Entries(vaultId) {
		header := entry.Header.Header
		if !bytes.Equal(header.GetRunId(), vm.run.RunId.Bytes()) {
			continue
		}
		kind := entry.Kind()
		source := sidecar.RecordSource(header.GetSource())
		description := fmt.Sprintf("%s source=%s seq=%d entry=%s writer=%s state=%s signed=%t body_bytes=%d copies=%d",
			kind, source, header.GetSeq(), entry.EntryId, hex.EncodeToString(header.GetWriterSidecarId()), entry.State,
			len(entry.SignedBytes) != 0, len(entry.Body), len(entry.Copies))
		entryDescriptions = append(entryDescriptions, description)
		if bytes.Contains(entry.Body, []byte("ur-authkey-")) {
			t.Fatalf("the phone read an auth key in a cloud run entry (%s)", description)
		}
		switch kind {
		case sidecar.RecordKindContext, sidecar.RecordKindTranscript, sidecar.RecordKindToolCall, sidecar.RecordKindCoverage:
			if !bytes.Equal(header.GetWriterSidecarId(), vm.identity.SidecarId.Bytes()) || len(entry.SignedBytes) == 0 ||
				entry.State != sidecar.RecordEntryLive || entry.BodyInvalid {
				t.Fatalf("the phone did not verify the cloud writer's evidence (%s)", description)
			}
		}
		switch kind {
		case sidecar.RecordKindContext:
			contextBody := &protocol.ContextBody{}
			prompt = prompt || (proto.Unmarshal(entry.Body, contextBody) == nil && source == sidecar.RecordSourceHook &&
				contextBody.GetHarness() == userRecordHarnessName &&
				slices.Contains(contextBody.GetPrompts(), userCloudRecordPrompt))
		case sidecar.RecordKindTranscript:
			body := &protocol.TranscriptBody{}
			if transcript == nil && proto.Unmarshal(entry.Body, body) == nil && source == sidecar.RecordSourceHook &&
				body.GetLineCount() == 1 && bytes.Contains(body.GetLines(), []byte(userCloudRecordReply)) {
				transcript = entry
			}
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			edit = edit || (proto.Unmarshal(entry.Body, body) == nil && source == sidecar.RecordSourceHook &&
				body.GetToolName() == "Write" && body.GetToolUseId() == "cloud-rehearsal-edit")
		case sidecar.RecordKindCoverage:
			body := &protocol.Coverage{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || source != sidecar.RecordSourceObserved ||
				!bytes.Equal(body.GetRunId(), vm.run.RunId.Bytes()) || body.GetHarness() != userRecordHarnessName ||
				!slices.Contains(body.GetSources(), sidecar.RecordCoverageSourceTranscript) {
				t.Fatalf("the phone did not verify closing coverage of the transcript (%s)", description)
			}
			coverage = true
		}
	}
	if !prompt || transcript == nil || !edit || coverage != ended {
		t.Fatalf("run %s: phone read prompt=%t transcript=%t edit=%t closing_coverage=%t (expected closing_coverage=%t) from entries [%s]",
			vm.run.RunId, prompt, transcript != nil, edit, coverage, ended, strings.Join(entryDescriptions, " | "))
	}
	return transcript
}

// Submits the native close capability over the same constrained proxy.
func (self *userCloudRecordVm) closeLease(ctx context.Context, t testing.TB, transport http.RoundTripper, api string) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/sidecar/close", strings.NewReader(self.lease.enrolled.Close))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "text/plain")
	response, err := transport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("the VM close did not reap its hosted lease: HTTP %d", response.StatusCode)
	}
}

// Drops the local daemon and its recorder once. After the proxy has been
// disconnected, local cleanup has no way to send a goodbye.
func (self *userCloudRecordVm) close(t testing.TB) {
	t.Helper()
	if self.closed {
		return
	}
	self.closed = true
	self.runner.close(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	self.ingest.Close(ctx)
}

// Asks through the native grant filer, verifies the exact request independently
// on Dana's phone, spends its SDK-signed decision and restricts the private
// loopback port service with the laptop's verified inbound ACL.
func checkUserCloudRecordPort(ctx context.Context, t testing.TB, team *WorldTeam, laptop *sidecart3.T3Device, phone *sdk.Sidecar,
	phoneRecord, ownerRecord *sidecar.SidecarRecord, vm *userCloudRecordVm, vaultId sidecar.Id) {
	t.Helper()
	ctx, finish := userCloudRecordPhase(ctx, t, "approve, activate and expire the exact laptop port grant", 55*time.Second)
	defer finish()
	core := vm.runner.core
	follower := core.ConfigFollower()
	config := follower.Client()
	engine := follower.AclEngine()
	receiver := laptop.Follower().AclEngine()
	if config == nil || engine == nil || receiver == nil {
		t.Fatal("the port request requires both devices' verified ACLs")
	}
	subject := sidecar.AclSidecarSubject(vm.identity.SidecarId)
	var nowMillis atomic.Int64
	now := time.Now().Truncate(time.Millisecond)
	nowMillis.Store(now.UnixMilli())
	service, port := newUserCloudRecordPort(t, receiver, subject, &nowMillis)
	sibling, siblingPort := newUserCloudRecordPort(t, receiver, subject, &nowMillis)
	if port == siblingPort {
		t.Fatal("the fixture requires two distinct private ports")
	}
	checkUserCloudRecordPortResponse(ctx, t, service, http.StatusForbidden)
	checkUserCloudRecordPortResponse(ctx, t, sibling, http.StatusForbidden)

	laptopId := laptop.Sidecar().Identity().SidecarId
	tag := "tag:" + userCloudRecordTag
	policy, err := json.Marshal(map[string]any{
		"tagOwners": map[string][]string{tag: {"autogroup:admin"}},
		"requests": []map[string]any{{
			"src": []string{tag}, "dst": []string{"sidecar:" + laptopId.String()},
			"allow": []string{"dial"}, "approver": []string{"autogroup:sponsor"}, "maxExpiry": "1h", "evidence": []string{"device"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	policyPin, err := team.SaveAclPolicy(ctx, laptop, string(policy))
	if err != nil {
		t.Fatal(err)
	}
	state, err := config.WaitFor(ctx, policyPin.GetVersion())
	if err != nil {
		t.Fatal(err)
	}
	configRepoId, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	acl, err := state.Acl()
	if err != nil {
		t.Fatal(err)
	}
	for _, audience := range []sidecar.AclTokenAudience{sidecar.AclTokenAudienceEvs, sidecar.AclTokenAudienceGkm} {
		rights := acl.EvsAccess(subject, configRepoId, audience, time.Now()).Rights
		if !rights.Has(sidecar.AclEvsRead) || rights.Has(sidecar.AclEvsWrite) || rights.Has(sidecar.AclEvsAdmin) {
			t.Fatal("the tagged VM must keep read-only access to the network config repo")
		}
	}
	gate, remove, err := core.InstallApprovalGate(&sidecar.ApprovalGateSources{
		Grants: engine,
		States: func() (sidecar.ApprovalStates, error) {
			if follower.Client() != config || config.Fork() != nil {
				return nil, sidecar.ErrApprovalNoState
			}
			return sidecar.NewConfigApprovalStates(config.State(), false, follower.AclLocal())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	filer := sidecar.NewAclGrantFiler(core, engine)
	unregister := filer.Register()
	defer unregister()
	if _, err := gate.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	portName := strconv.Itoa(port)
	destination := "sidecar:" + hex.EncodeToString(laptopId.Bytes())
	portDestination := destination + ":tcp:" + portName
	now = time.Now().Truncate(time.Millisecond)
	deadline := now.Add(time.Hour).UnixMilli()
	nowMillis.Store(now.UnixMilli())
	base := &protocol.CanonicalAction{Kind: uint32(sidecar.SidecarActionForward)}
	portRequest := &sidecar.AclGrantRequest{
		Subject: vm.identity.SidecarId, GrantDst: []string{destination}, GrantAllow: []string{"dial"}, ExpiresMs: deadline,
		Detail: &protocol.CanonicalActionDetail{TargetPort: uint32(port), GrantDst: []string{portDestination}},
	}
	canonical, err := filer.Action(ctx, base, portRequest, now)
	if errors.Is(err, sidecar.ErrGkmNotWriter) {
		// Prepare only the VM's exact request on its sponsor's config writer.
		// The VM still files the request and can spend only the phone's decision.
		t.Log("the tagged VM cannot seal the port detail directly; the sponsor's laptop prepares the exact request")
		canonical, err = sidecar.NewAclGrantFiler(laptop.Sidecar(), receiver).Action(ctx, base, portRequest, now)
	}
	if err != nil || canonical == nil || canonical.Action.GetExpiresMillis() != deadline ||
		!bytes.Equal(canonical.Action.GetSubject(), vm.identity.SidecarId.Bytes()) ||
		!slices.Equal(canonical.Action.GetGrantDst(), []string{destination}) ||
		!slices.Equal(canonical.Action.GetGrantAllow(), []string{"dial"}) {
		t.Fatalf("build an exact one-hour request for the laptop's port: %v", err)
	}
	newAction := func() *sidecar.SidecarAction {
		t.Helper()
		action, err := sidecar.NewSidecarAction(canonical, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, &vm.run.RunId, nil)
		if err != nil {
			t.Fatal(err)
		}
		action.Effect = filer.Effect(canonical)
		return action
	}
	err = core.Authorize(ctx, newAction(), nil)
	var pending *sidecar.ApprovalPendingError
	if !errors.As(err, &pending) {
		t.Fatalf("the next cloud run's port request did not wait for Dana: %v", err)
	}
	checkUserCloudRecordPortResponse(ctx, t, service, http.StatusForbidden)
	vm.flush(ctx, t, ownerRecord, vaultId)
	t.Log("REC-7 the VM flushed its port approval deposit and the laptop completed vault ingestion")
	request := awaitUserCloudPortApprovalRequest(ctx, t, phoneRecord, vaultId, pending.ApprovalId, vm.identity.SidecarId)
	if !bytes.Equal(request.Action.Bytes, canonical.Bytes) ||
		!bytes.Equal(request.Request.GetRunId(), vm.run.RunId.Bytes()) ||
		!bytes.Equal(request.Request.GetRequesterSidecarId(), vm.identity.SidecarId.Bytes()) {
		t.Fatal("the independently verified request did not bind the second VM, run, and grant")
	}
	detail, err := phone.Core().OpenActionDetail(request.Action)
	if err != nil || detail.GetTargetPort() != uint32(port) || !slices.Equal(detail.GetGrantDst(), []string{portDestination}) {
		t.Fatalf("the phone's sealed request detail did not identify the exact laptop port: %v", err)
	}
	t.Log("REC-7 the phone verified the VM's signed port request and exact laptop destination")
	approvals := phone.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, pending.ApprovalId)
	if shown.Kind != sdk.SidecarApprovalKindRequest || shown.Channel != "device" {
		t.Fatal("the phone did not present the signed port request to Dana")
	}
	t.Log("REC-7 the phone's SDK presented the exact port request")
	s12SdkResult(ctx, t, "approve the cloud preview port on Dana's phone", func(callback sdk.SidecarResultCallback) {
		approvals.Decide(shown.ApprovalId, sdk.SidecarDecisionApprove, callback)
	})
	t.Log("REC-7 the phone's SDK accepted Dana's port decision")
	if err := phoneRecord.Flush(ctx); err != nil {
		t.Fatalf("publish the phone's signed port decision: %v", err)
	}
	decision, err := ownerRecord.Approvals().Decision(ctx, pending.ApprovalId)
	if err != nil || decision == nil || !decision.Binds(request) || !bytes.Equal(decision.Signed.GetSignerId(), phone.Core().Identity().SidecarId.Bytes()) {
		t.Fatalf("the signed SDK decision did not bind the exact original port request: %v", err)
	}
	t.Log("REC-7 the laptop verified the phone's signed decision against the original port request")
	// Return the same signed decision to the requester without granting it
	// read access to the vault. The native spend verifies it and files GrantActivate.
	action := newAction()
	if err := core.Authorize(ctx, action, decision.Signed); err != nil {
		t.Fatalf("activate the one-hour port grant with the exact signed decision: %v", err)
	}
	expectedGrant := sidecar.AclGrantId(pending.ApprovalId, canonical.PayloadSha256())
	if action.Outcome == nil || action.Outcome.State != sidecar.ApprovalOutcomeDone || !bytes.Equal(action.Outcome.EffectRef, expectedGrant[:]) {
		t.Fatal("the native port grant spend did not return its activated grant ID")
	}
	t.Log("REC-7 the VM activated the exact signed port grant")
	inbound := &sidecar.AclInbound{Source: subject, IpProtocol: 6, Port: uint32(port)}
	awaitPassiveVaultT3(t, ctx, "Dana's verified laptop ACL to hold the signed port grant", func(context.Context) (bool, error) {
		at := time.Now()
		allowed := receiver.AllowInbound(inbound, at)
		return allowed.Allowed && allowed.Rule != nil && bytes.Equal(allowed.Rule.GetRuleId(), action.Outcome.EffectRef) &&
			allowed.Rule.GetPortsLimited() && allowed.Rule.GetExpires() == deadline, nil
	})
	nowMillis.Store(time.Now().UnixMilli())
	checkUserCloudRecordPortResponse(ctx, t, service, http.StatusOK)
	checkUserCloudRecordPortResponse(ctx, t, sibling, http.StatusForbidden)
	nowMillis.Store(deadline + sidecar.DefaultAclEngineSettings().ClockSkew.Milliseconds() + 1)
	checkUserCloudRecordPortResponse(ctx, t, service, http.StatusForbidden)
	checkUserCloudRecordPortResponse(ctx, t, sibling, http.StatusForbidden)
}

// Waits for the phone's own verified pending view to contain the submitted
// request before asking the SDK to present it. Pending syncs its record logs.
func awaitUserCloudPortApprovalRequest(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord,
	vaultId, approvalId, writerId sidecar.Id) *sidecar.StoredApprovalRequest {
	t.Helper()
	approvals := record.Approvals()
	for {
		if err := ctx.Err(); err != nil {
			t.Fatalf("Dana's phone did not see the VM's signed port request: %v", err)
		}
		pacing := connect.NewPacedReconnect(100 * time.Millisecond)
		requests, err := approvals.Pending(ctx)
		if err != nil {
			t.Fatalf("read the pending signed port request on Dana's phone: %v", err)
		}
		for _, row := range requests {
			if row.Request != nil && row.Request.ApprovalId() == approvalId &&
				row.LogId == vaultId && row.WriterSidecarId == writerId {
				if row.Refused != nil {
					t.Fatalf("Dana's phone refused the VM's exact signed port request: %v", row.Refused)
				}
				return row.Request
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("Dana's phone did not see the VM's signed port request: %v", ctx.Err())
		case <-pacing.After():
		}
	}
}

// Runs a private TCP listener behind the actual inbound policy check for its
// bound port. The caller controls only the fixture's evaluation time.
func newUserCloudRecordPort(t testing.TB, receiver *sidecar.AclEngine, subject sidecar.AclSubject, nowMillis *atomic.Int64) (*httptest.Server, int) {
	t.Helper()
	service := httptest.NewUnstartedServer(nil)
	port := service.Listener.Addr().(*net.TCPAddr).Port
	service.Config.Handler = http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		allowed := receiver.AllowInbound(&sidecar.AclInbound{Source: subject, IpProtocol: 6, Port: uint32(port)}, time.UnixMilli(nowMillis.Load()))
		if !allowed.Allowed {
			response.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(response, "Dana's private cloud preview")
	})
	service.StartTLS()
	t.Cleanup(service.Close)
	return service, port
}

// Reads identifiable fixture bytes only while the precise grant allows them.
func checkUserCloudRecordPortResponse(ctx context.Context, t testing.TB, service *httptest.Server, status int) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, service.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := service.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1024))
	if err != nil || response.StatusCode != status || (string(body) == "Dana's private cloud preview") != (status == http.StatusOK) {
		t.Fatalf("private port returned HTTP %d, expected %d: %v", response.StatusCode, status, err)
	}
}
