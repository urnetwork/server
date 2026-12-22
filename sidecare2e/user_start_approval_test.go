//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// START-2 verifies the signed admission on both devices, opens a pre-existing
// file on the laptop, and reads the laptop's signed file in the phone app.
func TestE2eUserStart2(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == userVariantStore {
		runUserStart2Store(t, newUserVariantRun(t, "START-2", userVariantStore))
		return
	}
	qualification := readUserStart2Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserStart2HostedSdkApproval(t, true, qualification)
}

// The hosted approval control retains the native enrollment and SDK flow.
func TestE2eUserStart2HostedSdkApproval(t *testing.T) {
	runUserStart2HostedSdkApproval(t, false, nil)
}

func runUserStart2HostedSdkApproval(t *testing.T, verifySignedJoin bool, qualification *userStart2Qualification) {
	t.Helper()
	closing := newCaseClose(t, "START-2", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		timeout := 2 * time.Minute
		if verifySignedJoin {
			// Two independent repo keys may arrive after the signed configuration.
			timeout = 3 * time.Minute
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()

		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			t.Fatalf("open Dana's existing hosted network: %v", err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatalf("give Dana's fixture its hosted plan: %v", err)
		}
		owner := network.Owner().Sidecar()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		phoneIdentity := phone.app.Core().Identity()
		phoneAdmission, err := owner.OpenAdmission(&sidecar.SidecarAdmissionRequest{
			SidecarId: phoneIdentity.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: phoneIdentity.IdentityPublicKey,
		})
		if err != nil {
			t.Fatalf("open the admission for Dana's signed-in phone: %v", err)
		}
		if err := owner.DecideApproval(ctx, phoneAdmission, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("admit Dana's signed-in phone: %v", err)
		}
		phoneFollower := phone.app.Core().ConfigFollower()
		if phoneFollower == nil {
			t.Fatal("the phone has no config follower")
		}
		phoneConfig, err := phoneFollower.WaitStanding(ctx)
		if err != nil {
			t.Fatalf("the phone did not verify its network: %v", err)
		}

		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("open Dana's shared repo: %v", err)
		}
		const savedPath = "saved-before-enrollment.txt"
		savedBody := []byte("Dana's note saved before adding the laptop\n")
		var saved *sidecar.EvsWriteResult
		if verifySignedJoin {
			original, err := network.Owner().EvsClient()
			if err != nil {
				t.Fatalf("open the existing device's verified file client: %v", err)
			}
			saved, err = original.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
				Path: savedPath, Content: bytes.NewReader(savedBody), Size: int64(len(savedBody)),
			})
			if err != nil || saved == nil || saved.Version == 0 || saved.PathVersion == 0 {
				t.Fatalf("acknowledge the original note before laptop enrollment: %v", err)
			}
		}
		devices, err := network.AddSidecars(ctx, 1, nil)
		if err != nil {
			t.Fatalf("enroll the laptop: %v", err)
		}
		laptop := devices[0].Sidecar()
		anchor, err := owner.Anchor()
		if err != nil {
			t.Fatalf("read the enrolled network's anchor: %v", err)
		}
		if err := laptop.TrustFirstUse(anchor.GenesisSha256); err != nil {
			t.Fatalf("anchor the laptop at Dana's network: %v", err)
		}
		laptopReplica, err := laptop.OpenMemberReplica(ctx)
		if err != nil {
			t.Fatalf("open the laptop's config follower: %v", err)
		}
		defer laptopReplica.Close()
		laptopIdentity := laptop.Identity()
		laptopNumber, err := laptop.SafetyNumber()
		if err != nil || laptopNumber == "" {
			t.Fatal("the laptop had no safety number")
		}

		// the request as the laptop's own post delivers it: the answer is Dana's
		if _, err := phone.app.Core().OpenAdmission(&sidecar.SidecarAdmissionRequest{
			SidecarId: laptopIdentity.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: laptopIdentity.IdentityPublicKey,
		}); err != nil {
			t.Fatalf("deliver the laptop's admission request to the phone: %v", err)
		}
		if laptop.Admitted() || laptopReplica.Evs() != nil {
			t.Fatal("the pending laptop already has access to member files")
		}
		if verifySignedJoin && laptop.GkmRepoKeyHeld(repoId) {
			t.Fatal("the pending laptop already holds the shared repo key")
		}

		dana := newCasePerson(closing, "dana", nil)
		request := dana.approve(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{laptopNumber},
		})
		if request.SidecarId == nil || request.SidecarId.String() != laptopIdentity.SidecarId.String() || request.SafetyNumber != laptopNumber {
			t.Fatal("the card Dana approved was not the laptop's, with its safety number")
		}
		laptopConfig, err := laptop.ConfigFollower().WaitStanding(ctx)
		if err != nil {
			t.Fatalf("the approved laptop did not verify its network: %v", err)
		}
		if err := phoneConfig.CatchUp(ctx); err != nil {
			t.Fatalf("the phone did not catch up to the admission: %v", err)
		}
		dana.sees(ctx, t, "phone", "devices", casePersonDevices(phone.app),
			casePersonDeviceLine(laptopIdentity.SidecarId.String(), sdk.SidecarDeviceLive, false),
			casePersonDeviceLine(phoneIdentity.SidecarId.String(), sdk.SidecarDeviceLive, true))

		writer := laptopReplica.Evs()
		if writer == nil {
			t.Fatal("the approved laptop had no member file client")
		}
		writeRepo := writer.Repo(repoId)
		if verifySignedJoin {
			var admissionDigest []byte
			for _, config := range []*sidecar.ConfigClient{phoneConfig, laptopConfig} {
				state := config.State()
				if state == nil {
					t.Fatal("an approved device has no verified configuration")
				}
				admission := state.SidecarRow(laptopIdentity.SidecarId)
				if admission == nil || admission.GetRevokedAt() != 0 || admission.GetParkedAt() != 0 ||
					!worldAdmissionKeyEqual(state.IdentityKey(laptopIdentity.SidecarId), laptopIdentity.IdentityPublicKey) ||
					!bytes.Equal(admission.GetMemberId(), network.MemberId().Bytes()) ||
					len(admission.GetAdmissionSha256()) != sha256.Size || len(admission.GetAdmissionSigners()) != 1 ||
					!bytes.Equal(admission.GetAdmissionSigners()[0], phoneIdentity.SidecarId.Bytes()) {
					t.Fatal("the verified configuration does not name the phone's single signed admission of the laptop")
				}
				if admissionDigest != nil && !bytes.Equal(admissionDigest, admission.GetAdmissionSha256()) {
					t.Fatal("the phone and laptop verified different signed admissions")
				}
				admissionDigest = admission.GetAdmissionSha256()
			}
			if appId := phone.app.GetSidecarId(); appId == nil || appId.String() != phoneIdentity.SidecarId.String() ||
				phoneIdentity.SidecarId == laptopIdentity.SidecarId {
				t.Fatal("the approving app did not retain its independent enrolled identity")
			}
			t.Log("The phone and laptop independently verified the phone's single signed admission.")
			userStart2ReadSignedFile(ctx, t, writeRepo, savedPath, savedBody, saved, owner.Identity().SidecarId)
			t.Logf("The laptop opened the previously acknowledged file at signed version %d after approval.", saved.Version)
			qualification.checkFile(ctx, t, world, userStart2LaptopReadsSaved,
				writeRepo, savedPath, savedBody, saved, owner.Identity().SidecarId)

			created, err := writer.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
				Kind: protocol.RepoKind_REPO_KIND_GENERAL, DisplayName: "Dana's laptop notebook", Confirmed: true,
			})
			if err != nil || created == nil {
				t.Fatalf("create a repo from the approved laptop: %v", err)
			}
			createdId := created.RepoId()
			grant, err := network.Grant(ctx, network.Owner(), createdId, phoneIdentity.SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
			if err != nil || grant == nil {
				t.Fatalf("grant Dana's phone the new repo's reader access: %v", err)
			}
			state, err := phoneConfig.WaitFor(ctx, grant.GetVersion())
			if err != nil {
				t.Fatalf("verify the laptop's repo and the reader grant on the phone: %v", err)
			}
			if state == nil || !state.OnChain(grant) {
				t.Fatalf("the phone did not verify the Owner's grant at config position %d", grant.GetVersion())
			}
			repo := state.Repo(createdId)
			if repo == nil || repo.GetKind() != protocol.RepoKind_REPO_KIND_GENERAL ||
				!slices.ContainsFunc(repo.GetAdmins(), func(admin *protocol.AclRepoAdminRow) bool {
					return admin.GetRemovedAt() == 0 && admin.GetAt() > 0 && admin.GetAt() < grant.GetVersion() &&
						bytes.Equal(admin.GetSidecarId(), laptopIdentity.SidecarId.Bytes()) &&
						bytes.Equal(admin.GetSigner(), laptopIdentity.SidecarId.Bytes())
				}) {
				t.Fatal("the phone's signed configuration does not show the laptop as the signing admin of its new repo")
			}
			if !slices.ContainsFunc(repo.GetGrants(), func(entry *protocol.AclRepoGrantRow) bool {
				return entry.GetAt() == grant.GetVersion() && entry.GetExpires() == 0 &&
					entry.GetRole() == protocol.RepoGrantRole_REPO_GRANT_ROLE_READER &&
					bytes.Equal(entry.GetSubject(), phoneIdentity.SidecarId.Bytes()) &&
					bytes.Equal(entry.GetSigner(), owner.Identity().SidecarId.Bytes())
			}) || !slices.Contains(state.RepoReaders(createdId), phoneIdentity.SidecarId) {
				t.Fatal("the phone's signed configuration does not contain the Owner's exact reader grant to this device")
			}
			writeRepo = created
		}
		const path = "welcome.txt"
		// The approval signs the admission, and the shared repo's key follows it in a wrap of its own. A read asks for the
		// key as a write does, so the laptop's own client says when it is there.
		userRecoveryWait(ctx, t, "the approved laptop's key to the repo it writes in", func() (bool, error) {
			_, err := writeRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, io.Discard)
			return !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing), err
		})
		body := []byte("Dana's second device")
		ack, err := writeRepo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(body), Size: int64(len(body))})
		if err != nil {
			t.Fatalf("write from the approved laptop: %v", err)
		}
		sdkRepo, err := sdk.ParseId(writeRepo.RepoId().String())
		if err != nil {
			t.Fatalf("read the shared repo's ID: %v", err)
		}
		if verifySignedJoin {
			if ack == nil || ack.Version == 0 || ack.PathVersion == 0 {
				t.Fatal("the laptop's write returned no acknowledged version")
			}
			phoneEvs := phone.app.Core().EvsClient()
			if phoneEvs == nil {
				t.Fatal("the approved phone did not retain its verified file client")
			}
			userStart2ReadSignedFile(ctx, t, phoneEvs.Repo(writeRepo.RepoId()), path, body, ack, laptopIdentity.SidecarId)
			qualification.checkFile(ctx, t, world, userStart2PhoneReadsNew,
				phoneEvs.Repo(writeRepo.RepoId()), path, body, ack, laptopIdentity.SidecarId)
		}
		callback, read := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
		phone.app.GetEvs().ReadHead(sdkRepo, path, callback)
		select {
		case answer := <-read:
			if answer.Error != nil || answer.Result == nil || !answer.Result.Ok || !bytes.Equal(answer.Result.Data, body) {
				t.Fatal("the phone could not read the approved laptop's file")
			}
			if verifySignedJoin {
				file := answer.Result
				if file.CommitVersion != int64(ack.Version) || file.Version != int64(ack.PathVersion) ||
					file.SignerSidecarId == nil || file.SignerSidecarId.String() != laptopIdentity.SidecarId.String() {
					t.Fatal("the phone app's signed file does not match the laptop's acknowledged new repo write")
				}
				t.Logf("The phone verified the Owner's exact grant and read the laptop's signed commit version %d through the SDK.", ack.Version)
			}
		case <-ctx.Done():
			t.Fatalf("wait for the phone's file read: %v", ctx.Err())
		}
		if qualification != nil {
			qualification.checkFile(ctx, t, world, userStart2LaptopReopensNew,
				writeRepo, path, body, ack, laptopIdentity.SidecarId)
			qualification.finish(t, world)
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "new note", string(body))
		closing.Screens().Showed("phone", "new note", string(body))
		closing.Screens().Says("phone", "new note", string(body))
		home := &caseNetwork{
			network: network.T3Network, client: phoneConfig,
			deviceNames: map[sidecar.Id]string{
				owner.Identity().SidecarId: "desktop", phoneIdentity.SidecarId: "phone", laptopIdentity.SidecarId: "laptop",
			},
			files: []*caseRepoFile{{repo: writeRepo, path: path, versions: []*caseFileWrite{{"laptop", len(body)}}}},
			statements: []string{
				"sidecar_admit by desktop", "repo_create by desktop", "repo_grant by desktop", "sidecar_admit by phone",
			},
		}
		if verifySignedJoin {
			savedRepo := writer.Repo(repoId)
			closing.Plant(capture, "saved note", string(savedBody))
			closing.Screens().Reads("laptop", "saved note", func(ctx context.Context) (string, error) {
				var content bytes.Buffer
				_, err := savedRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: savedPath, Fresh: true}, &content)
				return content.String(), err
			})
			closing.Screens().Says("laptop", "saved note", string(savedBody))
			home.files = append(home.files, &caseRepoFile{repo: savedRepo, path: savedPath, versions: []*caseFileWrite{{"desktop", len(savedBody)}}})
			home.statements = append(home.statements, "repo_create by laptop", "repo_grant by desktop")
		}
		closing.expect(home)
		closing.finish(ctx, t)
	})
}

const (
	userStart2LaptopReadsSaved = "laptop-reads-saved-note"
	userStart2PhoneReadsNew    = "phone-reads-new-note"
	userStart2LaptopReopensNew = "laptop-reopens-new-note"
)

type userStart2Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	witnessed  bool
	faults     int
	completed  bool
}

func readUserStart2Qualification(t testing.TB) *userStart2Qualification {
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
		t.Fatal("START-2 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{userStart2LaptopReadsSaved, userStart2PhoneReadsNew, userStart2LaptopReopensNew}
	return &userStart2Qualification{
		seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1",
	}
}

// The seed selects a normal file read by an already admitted device. A full
// run keeps the fixture's EVS block down until that read sees a retryable 503.
func (self *userStart2Qualification) checkFile(ctx context.Context, t testing.TB, world *World,
	checkpoint string, repo *sidecar.EvsRepo, path string, body []byte, ack *sidecar.EvsWriteResult, signer sidecar.Id,
) {
	t.Helper()
	if self == nil || checkpoint != self.checkpoint {
		return
	}
	if self.witnessed {
		t.Fatal("START-2 reached its selected file read twice")
	}
	userStart2ReadSignedFile(ctx, t, repo, path, body, ack, signer)
	if self.chaos {
		block := world.Block(WorldBlockEvs)
		if block == nil || block.RunCount() != 1 {
			t.Fatal("START-2 needs the original private EVS block for the selected file read")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop the private EVS block: %v", err)
		}
		var received bytes.Buffer
		readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		file, err := repo.ReadHead(readCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: int64(len(body))}, &received)
		cancel()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if file != nil || received.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("START-2 %s did not see a retryable EVS 503 with no file bytes", checkpoint)
		}
		if _, available := block.Status(); available || block.RunCount() != 1 {
			t.Fatal("the private EVS block changed during the selected file read")
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart the private EVS block on its existing stores: %v", err)
		}
		if block.RunCount() != 2 {
			t.Fatal("the private EVS block did not start exactly one new run")
		}
		userStart2ReadSignedFile(ctx, t, repo, path, body, ack, signer)
		self.faults++
		t.Logf("START-2 %s saw the private EVS outage and recovered the same signed file", checkpoint)
	} else {
		t.Logf("START-2 %s verified the signed file", checkpoint)
	}
	self.witnessed = true
}

func (self *userStart2Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if !self.witnessed || self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults ||
		gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("START-2 selected read completed=%t with %d verified EVS outages, expected %d and the original GKM run",
			self.witnessed, self.faults, wantFaults)
	}
	self.completed = true
}

func (self *userStart2Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("START-2 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"START-2","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.faults)
}

// Signed configuration and delivery of an authorized repo key complete separately.
func userStart2ReadSignedFile(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, want []byte, ack *sidecar.EvsWriteResult, signer sidecar.Id) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		var received bytes.Buffer
		file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true, MaxByteCount: int64(len(want))}, &received)
		if err == nil {
			if file == nil || file.PushId != ack.PushId || file.CommitVersion != ack.Version || file.Version != ack.PathVersion ||
				file.SignerSidecarId != signer || !bytes.Equal(received.Bytes(), want) {
				t.Fatalf("the signed file %s did not match its acknowledged write at version %d", path, ack.Version)
			}
			return
		}
		if !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
			t.Fatalf("read the authorized file %s: %v", path, err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the admitted reader did not receive the repo key for %s: %v (%v)", path, err, ctx.Err())
		case <-poll.C:
		}
	}
}
