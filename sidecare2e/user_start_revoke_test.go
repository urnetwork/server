//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A laptop previews a lost phone's revocation through the native CLI and can
// confirm through either the CLI or SDK. An independent app verifies removal.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// The same enrolled devices and signed vault back both revocation entry points.
func runUserHostedRevoke(t *testing.T) {
	t.Helper()
	closing := newCaseClose(t, "START-4", nil)
	qualification := newUserStart4Qualification(t)
	requireUserSdkFixture(t)
	binary := os.Getenv("UR_S5_NATIVE_BINARY")
	if binary == "" {
		t.Skip("set UR_S5_NATIVE_BINARY to the paired native ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("UR_S5_NATIVE_BINARY must be an absolute path")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			closing.join(settings)
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			settings.Blocks = append(settings.Blocks, WorldBlockSockets)
		})
		defer world.Close()
		defer space.Close()
		if qualification != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) { qualification.storeFaults.Add(1) })
		}
		// The socket key and ACL each need a new base at the real sequencer's pace.
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "dana-lost-phone", 1, nil)
		if err != nil {
			world.FailProgress(t, "open Dana's hosted network", err, nil)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		laptop := network.Owner()
		owner := laptop.Sidecar()
		components := []string{sdk.SidecarComponentEvs, sdk.SidecarComponentSockets}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, components...)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		observer := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, components...)
		defer observer.close(t)
		userFindAdmitPhone(ctx, t, laptop, observer.app)
		lost := phone.app.Core().Identity()
		survivor := owner.Identity()
		if lost == nil || survivor == nil || observer.app.Core().Identity().SidecarId == lost.SidecarId {
			t.Fatal("the lost phone and surviving reader must have independent fixture identities")
		}

		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		for _, app := range []*sdk.Sidecar{phone.app, observer.app} {
			if _, err := app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
				t.Fatalf("observe the signed repo registration: %v", err)
			}
		}
		sdkRepo, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		writer, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		repo := writer.Repo(repoId)
		const path = "notes.txt"
		const beforeLine = "Shared notes before Dana removed the lost phone"
		before := strings.Repeat(beforeLine+"\n", 2048)
		fixture := &evsFileModeRepo{writer: laptop, repo: repo}
		initial := fixture.write(t, ctx, path, before)
		phoneFiles := phone.app.GetEvs()
		witness := observer.app.GetEvs()
		for _, files := range []*sdk.SidecarEvs{phoneFiles, witness} {
			checkUserRevokeFile(t, readUserRevokeFile(ctx, t, files, sdkRepo, path), initial, survivor.SidecarId, before)
		}
		closing.Screens().Showed("lost phone", "note before the loss", string(readUserRevokeFile(ctx, t, phoneFiles, sdkRepo, path).Data))
		closing.Screens().Says("lost phone", "note before the loss", beforeLine)
		oldKey, err := laptop.Gkm.CurrentRepoKey(ctx, repoId)
		if err != nil || oldKey == nil || phone.app.Core().GkmHeldKey(repoId, oldKey.Generation()) == nil {
			t.Fatalf("the phone did not hold the pre-revocation generation: %v", err)
		}
		oldRef, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
		if err != nil {
			t.Fatal(err)
		}
		qualification.checkFile(ctx, t, world, userStart4BeforeRemoval, observer.app.Core(), repoId, oldRef,
			path, before, initial, survivor.SidecarId, lost.SidecarId)
		const wake = "fixture-revoke-phone-wake"
		s12SdkResult(ctx, t, "register the phone's wake token", func(callback sdk.SidecarResultCallback) {
			phone.app.SetPushToken(sdk.SidecarPushPlatformApns, wake, callback)
		})
		clientId := server.Id(lost.ClientId)
		wakeRow, err := model.GetPushToken(ctx, clientId)
		if err != nil || wakeRow == nil || wakeRow.Tombstone() {
			t.Fatalf("the phone did not have a registered wake token: %v", err)
		}
		api := world.T3().Api()
		clientCredential := api.ClientToken(lost.ClientId)
		claims, err := session.ParseByJwt(ctx, clientCredential)
		if err != nil || claims.ClientId == nil || *claims.ClientId != clientId || claims.IssuedAt == nil {
			t.Fatalf("the private phone lacks its own issued client credential: %v", err)
		}
		sockets := openUserStart4Sockets(ctx, t, world, network, phone.app, observer.app)
		defer sockets.close()
		approval := prepareUserStart4Approval(ctx, t, network, phone.app)
		defer approval.closeReplica()
		status, _, err := api.Call(ctx, http.MethodGet, "/network/config/projection?after=0", "Bearer "+clientCredential, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("the enrolled phone could not read its config before removal: HTTP %d, %v", status, err)
		}

		cli := newUserRevokeCli(ctx, t, binary, owner)
		defer cli.close(t)
		beforeTip, err := model.ConfigTip(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		cancelled := cli.terminal(ctx, t, lost.SidecarId, "n\n")
		if !strings.Contains(cancelled, "nothing changed") {
			t.Fatal("declining the displayed plan did not cancel revocation")
		}
		if tip, err := model.ConfigTip(ctx, network.NetworkId); err != nil || !proto.Equal(tip, beforeTip) {
			t.Fatalf("declining the plan changed the signed config: %v", err)
		}
		stopEffects := worldRunConfigLogEffects(world.T3().Context())
		defer stopEffects()
		appPosition, confirmedAt := confirmUserStart4Revoke(ctx, t, cli, owner, observer.app.Core().ConfigFollower().Client(), lost.SidecarId, beforeTip)
		config := laptop.Follower().Client()
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		row := config.State().Sidecar(lost.SidecarId)
		if row == nil || row.Row.GetRevokedAt() == 0 {
			t.Fatal("the signed config did not revoke the phone")
		}
		revokedAt := row.Row.GetRevokedAt()
		if appPosition != revokedAt {
			t.Fatalf("the laptop app reported entry %d for signed revocation %d", appPosition, revokedAt)
		}
		if _, err := observer.app.Core().ConfigFollower().Client().WaitFor(ctx, revokedAt); err != nil {
			t.Fatalf("the independent reader did not verify the signed revocation: %v", err)
		}
		if !userRevokeListed(observer.app, lost.SidecarId) {
			t.Fatal("the independent reader's device list does not show the phone revoked")
		}
		sockets.checkRevocation(ctx, t, confirmedAt.Add(90*time.Second), revokedAt)
		approval.checkRevocation(ctx, t, observer.app.Core().ConfigFollower().Client(), network.NetworkId)
		const afterLine = "Dana's new private notes after removing the phone"
		after := strings.Repeat(afterLine+"\n", 2048)
		latest := fixture.writeAfterRemoval(t, ctx, world, oldRef, path, after)
		key, err := worldKeysAwaitGeneration(ctx, laptop, repoId, oldKey.Generation()+1, defaultWorldKeysSettings())
		if err != nil || key.Cause() != sidecar.GkmCauseRemove || key.GroupId() != oldKey.GroupId() || key.Auth().GetVersion() < revokedAt ||
			bytes.Equal(key.Commitment(), oldKey.Commitment()) {
			t.Fatalf("the new file did not use a generation covering the signed revocation: %v", err)
		}
		chain := storedEvsRemovalChain(t, ctx, world, repoId, oldRef, survivor, latest, initial, key, revokedAt)
		if len(chain) != 1 || chain[0].header.Kind != protocol.EvsRecordKind_EVS_RECORD_CHECKPOINT {
			t.Fatal("the new write did not leave a signed checkpoint under the removal generation")
		}
		checkUserRevokeFile(t, awaitUserRevokeFile(ctx, t, witness, sdkRepo, path, latest), latest, survivor.SidecarId, after)
		t.Logf("the independent app verified commit %d under removal generation %d after signed revocation %d", latest.Version, key.Generation(), revokedAt)
		checkUserStart4Generation(ctx, t, owner, repoId, oldKey, key, lost.SidecarId, observer.app.Core().Identity().SidecarId)
		qualification.checkFile(ctx, t, world, userStart4AfterRotation, observer.app.Core(), repoId, oldRef,
			path, after, latest, survivor.SidecarId, lost.SidecarId)

		// The issuer's effects are independently visible in the signed record and
		// the wake row. Keep the lost profile and its old credential for refusal.
		checker := world.revocations()
		userRevokeWait(ctx, t, "the durable phone revocation and retired wake token", func() (bool, error) {
			rev, err := checker.Revocation(ctx, sidecar.Id(network.NetworkId), sidecar.RevocationKindSidecar, lost.SidecarId)
			if err != nil || rev == nil || !rev.Voids(claims.IssuedAt.Time) {
				return false, err
			}
			wake, err := model.GetPushToken(ctx, clientId)
			return err == nil && (wake == nil || wake.Tombstone()), err
		})
		status, _, err = api.Call(ctx, http.MethodPost, "/sidecar/push-token", "Bearer "+clientCredential,
			map[string]string{"platform": sdk.SidecarPushPlatformApns, "token": wake})
		if err != nil || status != http.StatusUnauthorized && status != http.StatusForbidden {
			t.Fatalf("the API did not reject the lost phone's old wake registration: HTTP %d, %v", status, err)
		}
		status, _, err = api.Call(ctx, http.MethodGet, "/network/config/projection?after=0", "Bearer "+clientCredential, nil)
		if err != nil || status != http.StatusUnauthorized && status != http.StatusForbidden {
			t.Fatalf("the API accepted a config read with the removed phone's enrolled credential: HTTP %d, %v", status, err)
		}
		assertUserRevokeFilesHeld(ctx, t, phoneFiles, sdkRepo, path)
		if phone.app.Core().GkmHeldKey(repoId, key.Generation()) != nil {
			t.Fatal("the lost phone received the generation covering its removal")
		}
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the lost app for restart: %v", err)
		}
		refreshStatus := make(chan int, 1)
		refreshAttempted := make(chan struct{}, 1)
		resumeRefresh := make(chan struct{})
		refreshCtx, stopRefreshWait := context.WithTimeout(ctx, 25*time.Second)
		defer stopRefreshWait()
		api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			isLostRefresh := false
			if request.Method == http.MethodGet && request.URL.Path == "/auth/refresh" {
				bearer, _ := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
				// Match the private fixture's profile. The real API decides admission.
				identity, parseErr := session.ParseByJwtUnverified(request.Context(), bearer)
				isLostRefresh = parseErr == nil && identity.ClientId != nil && *identity.ClientId == clientId
			}
			if isLostRefresh {
				select {
				case refreshAttempted <- struct{}{}:
				default:
				}
				select {
				case <-resumeRefresh:
				case <-request.Context().Done():
					return nil, request.Context().Err()
				case <-refreshCtx.Done():
					return nil, refreshCtx.Err()
				}
			}
			response, err := serve()
			if err == nil && isLostRefresh {
				select {
				case refreshStatus <- response.StatusCode:
				default:
				}
			}
			return response, err
		})
		defer api.SetApiHook(nil)
		phone.app = openUserSdkApp(t, phone)
		callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](refreshCtx)
		phone.app.Unlock("", callback)
		select {
		case <-refreshAttempted:
			if phone.app.Core().Admitted() {
				t.Fatal("the reopened lost profile regained admission while its refresh was disconnected")
			}
			close(resumeRefresh)
		case <-refreshCtx.Done():
			t.Fatalf("the lost profile made no refresh attempt during the private connection interruption: %v", refreshCtx.Err())
		}
		select {
		case result := <-results:
			if result.Error != nil || result.Result == nil || !result.Result.Ok {
				t.Fatalf("unlock the reopened lost profile: %v", result.Error)
			}
		case <-refreshCtx.Done():
			t.Fatal(refreshCtx.Err())
		}
		select {
		case status := <-refreshStatus:
			if status != http.StatusUnauthorized && status != http.StatusForbidden {
				t.Fatalf("the reopened lost profile's refresh returned HTTP %d", status)
			}
			t.Logf("the reopened lost profile's credential refresh was refused with HTTP %d", status)
		case <-refreshCtx.Done():
			t.Fatalf("no observed credential refresh from the reopened phone: %v", refreshCtx.Err())
		}
		if phone.app.Core().Admitted() {
			t.Fatal("the reopened profile recovered a standing admission")
		}
		assertUserRevokeFilesHeld(ctx, t, phone.app.GetEvs(), sdkRepo, path)
		last := readUserRevokeFile(ctx, t, witness, sdkRepo, path)
		checkUserRevokeFile(t, last, latest, survivor.SidecarId, after)
		closing.Screens().Showed("observer", "note", string(last.Data))
		closing.Screens().Says("observer", "note", afterLine)
		qualification.checkFile(ctx, t, world, userStart4AfterProfileReopen, observer.app.Core(), repoId, oldRef,
			path, after, latest, survivor.SidecarId, lost.SidecarId)
		if qualification != nil {
			qualification.finish(t, world)
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "note before the loss", beforeLine)
		closing.Plant(capture, "note after the loss", afterLine)
		closing.Screens().Showed("laptop", "revocation the person declined", cancelled)
		closing.Screens().Says("laptop", "revocation the person declined", lost.SidecarId.String(), "nothing changed")
		closing.Screens().Reads("observer", "devices", func(ctx context.Context) (string, error) {
			return casePersonDevices(observer.app)()
		})
		closing.Screens().Says("observer", "devices", casePersonDeviceLine(lost.SidecarId.String(), sdk.SidecarDeviceRevoked, false),
			casePersonDeviceLine(survivor.SidecarId.String(), sdk.SidecarDeviceLive, false))
		closing.expect(&caseNetwork{
			network: network.T3Network, client: config,
			deviceNames: map[sidecar.Id]string{
				survivor.SidecarId: "laptop", lost.SidecarId: "lost phone", observer.app.Core().Identity().SidecarId: "observer",
			},
			files: []*caseRepoFile{{repo: repo, path: path, versions: []*caseFileWrite{{"laptop", len(before)}, {"laptop", len(after)}}}},
			statements: []string{
				"sidecar_admit by laptop", "sidecar_admit by laptop", "repo_create by laptop", "repo_grant by laptop", "sidecar_revoke by laptop",
			},
		})
		closing.finish(ctx, t)
	})
}

const (
	userStart4BeforeRemoval      = "before-removal"
	userStart4AfterRotation      = "after-removal-generation"
	userStart4AfterProfileReopen = "after-lost-profile-reopen"
)

type userStart4Qualification struct {
	checkpoint  string
	chaos       bool
	faults      int
	storeFaults atomic.Int64
	completed   bool
}

func newUserStart4Qualification(t *testing.T) *userStart4Qualification {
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
		t.Fatal("START-4 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{userStart4BeforeRemoval, userStart4AfterRotation, userStart4AfterProfileReopen}
	qualification := &userStart4Qualification{checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
	t.Cleanup(func() {
		if t.Failed() || t.Skipped() {
			return
		}
		if !qualification.completed {
			t.Fatal("START-4 did not complete the scheduled hosted journey")
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"START-4","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			leg, variant, seedText, qualification.chaos, qualification.faults)
	})
	return qualification
}

// Keeps the private EVS stopped until the separately enrolled reader sees the
// outage. The same reader verifies the acknowledged version after it returns.
func (self *userStart4Qualification) checkFile(ctx context.Context, t testing.TB, world *World, checkpoint string,
	reader *sidecar.Sidecar, repoId, refId sidecar.Id, path, body string, ack *sidecar.EvsWriteResult, signer, lost sidecar.Id,
) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint != checkpoint {
		return
	}
	identity, client := reader.Identity(), reader.EvsClient()
	if identity == nil || identity.SidecarId == signer || identity.SidecarId == lost || !reader.Admitted() || client == nil {
		t.Fatal("the EVS recovery reader needs its own live signed admission")
	}
	config := reader.ConfigFollower().Client()
	lostRow := config.State().SidecarRow(lost)
	if lostRow == nil {
		t.Fatal("the independent reader did not verify the selected phone's signed state")
	}
	repo := client.Repo(repoId)
	read := func() (*sidecar.EvsFileInfo, string, error) {
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var data strings.Builder
		info, err := repo.ReadVersion(readCtx, &sidecar.EvsReadArgs{
			RefId: &refId, Path: path, Version: ack.PathVersion, Fresh: true, MaxByteCount: int64(len(body)),
		}, &data)
		return info, data.String(), err
	}
	verifyFile := func() {
		t.Helper()
		info, content, err := read()
		if err != nil || info == nil || info.Path != path || info.RefId != refId || info.PushId != ack.PushId ||
			info.CommitVersion != ack.Version || info.Version != ack.PathVersion || info.SignerSidecarId != signer || content != body {
			t.Fatalf("the independent reader did not verify the acknowledged file %s: %v", checkpoint, err)
		}
	}
	verifyFile()
	evs := world.Block(WorldBlockEvs)
	if evs.RunCount() != 1 || self.faults != 0 {
		t.Fatal("START-4 needs its original private EVS run at the selected checkpoint")
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the owned EVS block %s: %v", checkpoint, err)
	}
	info, content, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if info != nil || content != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("the independent reader did not see a retryable EVS 503 with zero bytes %s: %v", checkpoint, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatal("the owned EVS block did not stay stopped until the independent reader saw the outage")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the owned EVS block on the same stores %s: %v", checkpoint, err)
	}
	if evs.RunCount() != 2 {
		t.Fatal("START-4 did not start exactly one replacement EVS run")
	}
	verifyFile()
	if err := config.CatchUp(ctx); err != nil || !proto.Equal(config.State().SidecarRow(lost), lostRow) {
		t.Fatalf("the surviving reader did not retain the same signed phone state %s: %v", checkpoint, err)
	}
	self.faults++
	t.Logf("START-4 %s witnessed a retryable EVS 503 and recovered the same signed file and phone state", checkpoint)
}

func (self *userStart4Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	if self.faults != wantFaults || self.storeFaults.Load() != 0 || world.Block(WorldBlockEvs).RunCount() != 1+wantFaults ||
		world.Block(WorldBlockGkm).RunCount() != 1 || world.Block(WorldBlockSockets).RunCount() != 1 {
		t.Fatalf("START-4 verified %d EVS stops, expected %d, alongside the original GKM and sockets runs and zero store faults",
			self.faults, wantFaults)
	}
	self.completed = true
}

// The app's ordinary file read returns the commit and author it verified.
func readUserRevokeFile(ctx context.Context, t testing.TB, files *sdk.SidecarEvs, repoId *sdk.Id, path string) *sdk.SidecarBytes {
	t.Helper()
	if files == nil {
		t.Fatal("the fixture device has no file view")
	}
	callback, answer := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
	files.ReadHead(repoId, path, callback)
	select {
	case result := <-answer:
		if result.Error != nil || result.Result == nil {
			t.Fatalf("read the app's file result: %v", result.Error)
		}
		return result.Result
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}

// The app's file once it shows ack's version: evs's cache learns of a push after its reply (§11.9), so an ordinary read
// may show the version before it for a moment.
func awaitUserRevokeFile(ctx context.Context, t testing.TB, files *sdk.SidecarEvs, repoId *sdk.Id, path string, ack *sidecar.EvsWriteResult) *sdk.SidecarBytes {
	t.Helper()
	var read *sdk.SidecarBytes
	userRecoveryWait(ctx, t, fmt.Sprintf("the app's file at version %d", ack.PathVersion), func() (bool, error) {
		read = readUserRevokeFile(ctx, t, files, repoId, path)
		return !read.Ok || int64(ack.PathVersion) <= read.Version, nil
	})
	return read
}

// Checks both the contents and the exact signed version of the writer's file.
func checkUserRevokeFile(t testing.TB, read *sdk.SidecarBytes, ack *sidecar.EvsWriteResult, signerId sidecar.Id, body string) {
	t.Helper()
	if !read.Ok || read.CommitVersion != int64(ack.Version) || read.Version != int64(ack.PathVersion) || read.SignerSidecarId == nil ||
		read.SignerSidecarId.String() != signerId.String() || string(read.Data) != body {
		t.Fatalf("the independent file view did not open commit %d by the surviving writer: %s", ack.Version, read.Code)
	}
}

// With no view the reopened profile has no file capability. A view retained
// across revocation must refuse both a read and a write.
func assertUserRevokeFilesHeld(ctx context.Context, t testing.TB, files *sdk.SidecarEvs, repoId *sdk.Id, path string) {
	t.Helper()
	if files == nil {
		return
	}
	if read := readUserRevokeFile(ctx, t, files, repoId, path); read.Ok || len(read.Data) != 0 {
		t.Fatal("the lost phone still read the file")
	}
	assertUserRevokeWriteRefused(ctx, t, files, repoId, path)
}

// A write from the device's file view is refused.
func assertUserRevokeWriteRefused(ctx context.Context, t testing.TB, files *sdk.SidecarEvs, repoId *sdk.Id, path string) {
	t.Helper()
	callback, answer := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	files.Write(repoId, path, []byte("Write attempted after removal\n"), sidecar.EvsVersioningOn, callback)
	select {
	case result := <-answer:
		if result.Error != nil || result.Result == nil || result.Result.Ok {
			t.Fatalf("the lost phone did not return a write refusal: %v", result.Error)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// An independent admitted SDK app reads the target's revocation in its device list.
func userRevokeListed(app *sdk.Sidecar, lost sidecar.Id) bool {
	list := app.GetApprovals().GetDevices()
	if list != nil {
		for i := range list.Len() {
			device := list.Get(i)
			if device.SidecarId != nil && device.SidecarId.String() == lost.String() {
				return device.State == sdk.SidecarDeviceRevoked
			}
		}
	}
	return false
}

// Waits for the independent server effects and device state observations.
func userRevokeWait(ctx context.Context, t testing.TB, description string, check func() (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 85*time.Second)
	defer cancel()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := check()
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", description, errors.Join(ctx.Err(), err))
		case <-ticker.C:
		}
	}
}

// A native ur process talks to its real device methods over a private daemon.
type userRevokeCli struct {
	binary string
	dir    string
	daemon *sidecar.Daemon
	done   <-chan error
}

// Lets connect log that a device still had something for who, a device that is gone or takes no stream, by its client. Only
// a device of who's network may have had something, by the clients that api has of it now and once every device has closed,
// and each for itself: up to three sequences that give up, and the handshake's a second time, as expectUserNetUnsent counts
// them.
func expectUserStartGone(t testing.TB, closing *caseClose, who string, clientId string) {
	t.Helper()
	const sequenceEnds, handshakeEnds = 4, 4
	goneId, err := server.ParseId(clientId)
	if err != nil {
		t.Fatalf("the client of %s: %v", who, err)
	}
	networkId, nowIds, err := worldClientNetworkClientIds(t.Context(), goneId)
	if err != nil || !slices.Contains(nowIds, goneId) {
		t.Fatalf("who may still have something for %s: %d clients of its network, %v", who, len(nowIds), err)
	}
	// read once every device has closed: at the close itself the world's database is gone
	var closedIds []server.Id
	closedErr := errors.New("the world never closed")
	func() {
		closing.stateLock.Lock()
		defer closing.stateLock.Unlock()
		closing.closedReads = append(closing.closedReads, func(ctx context.Context) {
			clientIds, err := worldNetworkClientIds(ctx, networkId)
			closing.stateLock.Lock()
			defer closing.stateLock.Unlock()
			closedIds, closedErr = clientIds, err
		})
	}()
	surprises := closing.Surprises()
	surprises.Collect(func(ctx context.Context) error {
		clientIds, err := func() ([]server.Id, error) {
			closing.stateLock.Lock()
			defer closing.stateLock.Unlock()
			return closedIds, closedErr
		}()
		if err != nil {
			return fmt.Errorf("who may still have had something for %s: %w", who, err)
		}
		senders := []string{}
		for _, id := range append(clientIds, nowIds...) {
			if sender := id.String(); id != goneId && !slices.Contains(senders, sender) {
				senders = append(senders, sender)
			}
		}
		if len(senders) == 0 {
			return fmt.Errorf("no other device could have had something for %s", who)
		}
		slices.Sort(senders)
		for _, sender := range senders {
			if err := surprises.Expect("the device "+sender+" still had something to send "+who, sidecartest.CaseSurpriseError,
				`\[s\]`+sender+`->\[\]\.\.\.`+clientId+` s\([0-9a-f-]+\) exit could not create contract\.$`, 0, sequenceEnds); err != nil {
				return err
			}
		}
		return surprises.Expect("a device waits its minute for "+who, sidecartest.CaseSurpriseError,
			`\[tls\](`+strings.Join(senders, "|")+`) client c=(true|false) `+clientId+caseHandshakeUnanswered, 0, handshakeEnds)
	})
}

// Hosts the fixture laptop in the shipped native daemon's control registry.
func newUserRevokeCli(ctx context.Context, t testing.TB, binary string, laptop *sidecar.Sidecar) *userRevokeCli {
	t.Helper()
	dir, err := os.MkdirTemp("", "ur-revoke-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	settings := sidecar.DefaultSidecarSettings()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Home: dir, Instance: "revoke", StateDirectory: dir, Version: sidecar.Version,
		SocketPath: filepath.Join(dir, "ur", "revoke.sock"), Local: settings.LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	cli := &userRevokeCli{binary: binary, dir: dir, daemon: daemon, done: done}
	if err := daemon.AddSidecar(laptop.Identity().NetworkId, laptop); err != nil {
		cli.close(t)
		t.Fatal(err)
	}
	for _, method := range append(sidecar.DaemonDevicesMethods(daemon), sidecar.DaemonApprovalListMethod(userPendingApprovals(laptop))) {
		if err := daemon.RegisterMethod(method); err != nil {
			cli.close(t)
			t.Fatal(err)
		}
	}
	return cli
}

// Ends the listener and joins its daemon before the hosted stores stop.
func (self *userRevokeCli) close(t testing.TB) {
	t.Helper()
	self.daemon.Close()
	if err := <-self.done; err != nil {
		t.Errorf("close the laptop's device listener: %v", err)
	}
}

// `ur arguments...` against this laptop's daemon.
func (self *userRevokeCli) command(ctx context.Context, arguments ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, self.binary, arguments...)
	command.Dir = self.dir
	command.Env = []string{"HOME=" + self.dir, "XDG_RUNTIME_DIR=" + self.dir, "XDG_CONFIG_HOME=" + self.dir, "XDG_STATE_HOME=" + self.dir, "UR_INSTANCE=revoke", "TERM=dumb"}
	return caseTyped(command)
}

// What ur devices revoke asks before it shows what goes, and where the person answers. A yes is the ordinary removal: what
// the device signed before it still counts. A device whose doings since don't count goes with a no and a time.
const (
	userRevokeAsks         = "Do you still have this device?"
	userRevokeAnswers      = "yes or no: "
	userRevokeAs           = " as an ordinary removal"
	userRevokeAsCompromise = " as compromise, from entry "
)

// A real terminal says that the person still has the device where it is asked, and gives their answer only after the
// exact device and confirmation prompt have both appeared.
func (self *userRevokeCli) terminal(ctx context.Context, t testing.TB, deviceId sidecar.Id, answer string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	command := self.command(ctx, "devices", "revoke", deviceId.String())
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	defer func() {
		command.Process.Kill()
		command.Wait()
	}()
	var output bytes.Buffer
	buffer := make([]byte, 4096)
	asked, answered := false, false
	for {
		n, readErr := terminal.Read(buffer)
		output.Write(buffer[:n])
		if !asked && bytes.Contains(output.Bytes(), []byte(userRevokeAnswers)) {
			if _, err := terminal.WriteString("yes\n"); err != nil {
				t.Fatal(err)
			}
			asked = true
		}
		if !answered && bytes.Contains(output.Bytes(), []byte("Revoke it?")) {
			if !bytes.Contains(output.Bytes(), []byte(deviceId.String()+userRevokeAs)) {
				t.Fatal("the displayed plan did not name the exact lost phone")
			}
			if _, err := terminal.WriteString(answer); err != nil {
				t.Fatal(err)
			}
			answered = true
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				t.Fatal(readErr)
			}
			break
		}
	}
	casePrinted(command, output.String())
	if err := command.Wait(); err != nil || !answered {
		t.Fatalf("the native revoke did not finish the terminal preview: %v\n%s", err, output.String())
	}
	return output.String()
}
