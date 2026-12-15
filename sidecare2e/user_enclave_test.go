//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The real one-use network invite and the anchor carried in the fixture's
// startup data. Cloud credentials travel through a separate TLS connection.
type cloudIndexerFixtureInvite struct {
	AuthKey string                       `json:"invite"`
	Anchor  *sidecar.SidecarEnrollAnchor `json:"anchor"`
}

// Exercises ENC-5's hosted bootstrap and teardown. The fixture supplies cloud
// calls and startup metadata for the pending CloudSetup and cloud boot paths.
// The guest takes an ordinary indexer designation.
func TestE2eUserEnc5FakeCloudEnrollmentBoundary(t *testing.T) {
	runCloudIndexerFixture(t, false)
}

// ENC-5 exercises both private provider lifecycles and the admitted guest's
// production EVS mirror. Reopening the guest verifies the retained signed
// snapshot before its next sync.
func TestE2eUserEnc5(t *testing.T) {
	runCloudIndexerFixture(t, true)
}

func runCloudIndexerFixture(t *testing.T, checkMirror bool) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		capture := world.T3().Net().Capture()
		api := world.T3().Api()
		api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			if body := request.Body; body != nil {
				data, err := io.ReadAll(body)
				body.Close()
				if err != nil {
					return nil, err
				}
				request.Body = io.NopCloser(bytes.NewReader(data))
				capture.Add(sidecartest.PrivacyClassHandler, request.URL.Path, data)
			}
			for _, values := range request.Header {
				for _, value := range values {
					capture.Add(sidecartest.PrivacyClassHandler, request.URL.Path, []byte(value))
				}
			}
			return serve()
		})
		defer api.SetApiHook(nil)
		for _, offer := range []struct {
			cloud   string
			monthly int64
		}{
			{cloud: "gcp", monthly: 21_000_000_000},
			{cloud: "aws", monthly: 28_000_000_000},
		} {
			cloud := newCloudIndexerFixture(t, offer.cloud, offer.monthly, capture)
			exerciseCloudIndexerFixture(ctx, t, world, cloud, checkMirror)
		}
		if capture.ItemCount(sidecartest.PrivacyClassHandler) == 0 || capture.ItemCount(sidecartest.PrivacyClassLog) == 0 {
			t.Fatal("the cloud credential scan has no captured API requests or device logs")
		}
		for _, finding := range capture.Scan() {
			if strings.HasPrefix(finding.Needle, "cloud credential ") {
				t.Errorf("a fixture credential reached %s", finding.Class)
			}
		}
	})
}

// Starts Sam's two real member devices, provisions a fixture VM, has the
// guest spend its invite, and compares its serial output before approval.
func exerciseCloudIndexerFixture(ctx context.Context, t testing.TB, world *computeLedgerWorld, cloud *cloudIndexerFixture, checkMirror bool) {
	t.Helper()
	person, err := world.NewPerson(ctx, "sam-"+cloud.cloud)
	if err != nil {
		t.Fatal(err)
	}
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: person.Name, NetworkId: person.PersonalNetworkId, OwnerUserId: person.UserId,
		OwnerMemberId: sidecar.Id(person.UserId), Root: person.PersonalRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	devices, err := network.AddSidecars(ctx, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	phone, laptop := devices[0], devices[1]
	if err := network.Bootstrap(ctx, phone); err != nil {
		t.Fatal(err)
	}
	if err := network.Admit(ctx, devices[1:]); err != nil {
		t.Fatal(err)
	}
	world.awaitApiProjection(ctx, laptop)
	client := world.client(laptop)
	before, err := client.Balance(ctx)
	if err != nil || before == nil || before.BalanceNanoUsd != 0 || before.HeldNanoUsd != 0 {
		t.Fatalf("initial compute balance: %+v, %v", before, err)
	}
	plan := cloud.request(ctx, t, cloud.setupToken, cloudIndexerFixtureRequest{Action: "plan"}, http.StatusOK)
	if plan.Cloud != cloud.cloud || plan.MonthlyNanoUsd != cloud.monthlyNanoUsd || plan.Resource != nil {
		t.Fatalf("%s's read-only plan: %+v", cloud.cloud, plan)
	}
	if count, present := cloud.resources(); count != 0 || present {
		t.Fatalf("%s made resources during planning", cloud.cloud)
	}
	phoneCore := phone.Sidecar()
	anchor, err := phoneCore.Anchor()
	if err != nil || anchor == nil {
		t.Fatalf("read Sam's enrolled network anchor: %v", err)
	}
	pin := phone.Follower().Client().Pin()
	status, response, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/auth-keys", person.PersonalRoot, &model.CreateAuthKeyArgs{
		DurationSeconds: int64((5 * time.Minute) / time.Second), MaxUses: 1,
	})
	var invite model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(response, &invite) != nil || invite.AuthKey == "" || invite.Error != nil {
		t.Fatalf("create the one-use invite: HTTP %d, %v", status, err)
	}
	startup, err := json.Marshal(cloudIndexerFixtureInvite{
		AuthKey: invite.AuthKey,
		Anchor:  &sidecar.SidecarEnrollAnchor{GenesisSha256: anchor.GenesisSha256, HeadVersion: pin.GetVersion(), HeadChain: pin.GetChain()},
	})
	if err != nil {
		t.Fatal(err)
	}
	world.T3().Net().Capture().Add(sidecartest.PrivacyClassHandler, "cloud guest startup", startup)
	stackId := "sam-" + cloud.cloud + "-indexer"
	create := cloudIndexerFixtureRequest{Action: "create", StackId: stackId, Size: "fixture-small", Startup: startup}
	cloud.request(ctx, t, cloud.setupToken, create, http.StatusServiceUnavailable)
	created := cloud.request(ctx, t, cloud.setupToken, create, http.StatusOK).Resource
	if count, present := cloud.resources(); count != 1 || !present || created == nil || created.State != "running" ||
		created.VmId == "" || created.DiskId == "" || created.NetworkId == "" || created.InboundRules != 0 || created.BilledSeconds != 0 {
		t.Fatalf("%s's resumed create: %d applied creates, resource %+v", cloud.cloud, count, created)
	}
	trace := cloud.history()
	wantTrace := []cloudIndexerFixtureCall{
		{action: "plan", status: http.StatusOK},
		{action: "create", stackId: stackId, status: http.StatusServiceUnavailable},
		{action: "create", stackId: stackId, status: http.StatusOK},
	}
	if !slices.Equal(trace, wantTrace) {
		t.Fatalf("%s plan and create trace: %+v", cloud.cloud, trace)
	}
	second := create
	second.StackId += "-second"
	cloud.request(ctx, t, cloud.phoneToken, second, http.StatusForbidden)
	cloud.request(ctx, t, cloud.setupToken, second, http.StatusTooManyRequests)
	startup, err = cloud.guestStartup()
	if err != nil {
		t.Fatal(err)
	}
	var guestInvite cloudIndexerFixtureInvite
	if err := json.Unmarshal(startup, &guestInvite); err != nil {
		t.Fatal(err)
	}
	openGuest := func(name string) *sidecart3.T3Sidecar {
		t.Helper()
		t3 := world.T3()
		guest, err := sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), name, t3.Api(), t3.Exchange(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return guest
	}
	guest := openGuest(stackId)
	defer guest.Close()
	if err := guest.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{AuthKey: guestInvite.AuthKey, Anchor: guestInvite.Anchor}); err != nil {
		t.Fatalf("enroll the %s guest from its startup data: %v", cloud.cloud, err)
	}
	spent := openGuest(stackId + "-repeat")
	defer spent.Close()
	err = spent.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{AuthKey: guestInvite.AuthKey, Anchor: guestInvite.Anchor})
	var refused *sidecar.SidecarApiError
	if !errors.As(err, &refused) || refused.Status != http.StatusUnauthorized || refused.Code != model.NetworkEnrollCodeAuthKeyInvalid || spent.Sidecar().Identity() != nil {
		t.Fatalf("spend the %s invite again: %v", cloud.cloud, err)
	}
	guestCore := guest.Sidecar()
	guestIdentity := guestCore.Identity()
	number, err := guestCore.SafetyNumber()
	if err != nil || number == "" || guestIdentity == nil || guestCore.Admitted() {
		t.Fatalf("the %s guest before its approval: %v", cloud.cloud, err)
	}
	cloud.guestSerial(cloudIndexerFixtureSerial{SidecarId: guestIdentity.SidecarId, SafetyNumber: number})
	call := func(token, action string, want int) cloudIndexerFixtureReply {
		return cloud.request(ctx, t, token, cloudIndexerFixtureRequest{Action: action, StackId: stackId}, want)
	}
	serial := call(cloud.phoneToken, "serial", http.StatusOK).Serial
	if serial == nil || serial.SidecarId != guestIdentity.SidecarId || serial.SafetyNumber != number {
		t.Fatalf("%s's serial console names a different device", cloud.cloud)
	}
	replica, err := guestCore.OpenMemberReplica(ctx)
	if err != nil || replica == nil || replica.Evs() != nil {
		t.Fatalf("the %s guest's replica before approval: %v", cloud.cloud, err)
	}
	approvalId, err := phoneCore.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: serial.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: guestIdentity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := phoneCore.PendingApprovals()
	if err != nil || !slices.ContainsFunc(pending, func(item *sidecar.SidecarApprovalItem) bool {
		return item != nil && item.ApprovalId == approvalId && item.SidecarId != nil && *item.SidecarId == serial.SidecarId && item.SafetyNumber == serial.SafetyNumber
	}) {
		t.Fatalf("Sam's pending approval did not match the %s console: %v", cloud.cloud, err)
	}
	if err := phoneCore.DecideApproval(ctx, approvalId, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("admit the compared %s device: %v", cloud.cloud, err)
	}
	if _, err := guestCore.ConfigFollower().WaitStanding(ctx); err != nil || !guestCore.Admitted() || replica.Evs() == nil {
		t.Fatalf("the approved %s guest did not stand: %v", cloud.cloud, err)
	}
	scope := protocol.IndexerScope_INDEXER_SCOPE_NETWORK
	if err := guestCore.DesignateIndexer(ctx, scope, []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MIRROR}, false,
		guestCore.ConfigFollower().CurrentConfigKey, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("designate Sam's %s guest as an indexer: %v", cloud.cloud, err)
	}
	laptopCore := laptop.Sidecar()
	laptopConfig := laptop.Follower().Client()
	if err := laptopConfig.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	isIndexer := func() bool {
		indexers, err := laptopCore.Indexers()
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(indexers, func(indexer sidecar.ConfigIndexer) bool {
			return indexer.SidecarId == serial.SidecarId && indexer.Scope == scope
		})
	}
	if !isIndexer() {
		t.Fatalf("Sam's laptop did not see the %s indexer designation", cloud.cloud)
	}
	var mirror *userEnc5MirrorWitness
	if checkMirror {
		mirror = newUserEnc5MirrorWitness(ctx, t, network, phone, laptop, guestCore, replica)
	}
	cloud.clock.Advance(2 * time.Minute)
	stopped := call(cloud.phoneToken, "stop", http.StatusOK).Resource
	if stopped == nil || stopped.State != "stopped" || stopped.BilledSeconds != 120 || stopped.StopReason != "requested" {
		t.Fatalf("%s's requested stop: %+v", cloud.cloud, stopped)
	}
	if err := guestCore.CloseAndWait(ctx); err != nil || replica.Evs() != nil {
		t.Fatalf("the stopped %s guest still exposes a replica: %v", cloud.cloud, err)
	}
	cloud.clock.Advance(time.Minute)
	resize := cloudIndexerFixtureRequest{Action: "resize", StackId: stackId, Size: "fixture-large"}
	resized := cloud.request(ctx, t, cloud.phoneToken, resize, http.StatusOK).Resource
	if resized == nil || resized.Size != resize.Size || resized.DiskId != created.DiskId || resized.BilledSeconds != 120 {
		t.Fatalf("%s's resized indexer: %+v", cloud.cloud, resized)
	}
	started := call(cloud.phoneToken, "start", http.StatusOK).Resource
	if mirror != nil && (started == nil || started.State != "running" || started.VmId != created.VmId || started.DiskId != created.DiskId ||
		started.NetworkId != created.NetworkId || started.Size != resize.Size || started.BilledSeconds != stopped.BilledSeconds) {
		t.Fatalf("%s did not restart the same resized fixture stack: %+v", cloud.cloud, started)
	}
	if err := guest.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	guestCore = guest.Sidecar()
	replica, err = guestCore.OpenMemberReplica(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guestCore.ConfigFollower().WaitStanding(ctx); err != nil || !guestCore.Admitted() ||
		guestCore.Identity().SidecarId != serial.SidecarId || replica.Evs() == nil {
		t.Fatalf("the %s guest did not reopen with the same standing identity: %v", cloud.cloud, err)
	}
	if mirror != nil {
		mirror.reopen(ctx, t, guestCore, replica, laptop)
	}
	call(cloud.laptopToken, "status", http.StatusForbidden)
	call(cloud.phoneToken, "share-with-laptop", http.StatusOK)
	call(cloud.laptopToken, "status", http.StatusOK)
	cloud.request(ctx, t, cloud.laptopToken, cloudIndexerFixtureRequest{Action: "stop", StackId: "another-stack"}, http.StatusForbidden)
	revokeCloudIndexerFixtureDevice(ctx, t, laptopCore, laptopConfig, phoneCore.Identity().SidecarId)
	network.Retire(phone)
	call(cloud.laptopToken, "revoke-phone", http.StatusOK)
	call(cloud.phoneToken, "status", http.StatusForbidden)
	cloud.clock.Advance(time.Minute)
	cloud.stopForBilling()
	outage := call(cloud.laptopToken, "status", http.StatusOK).Resource
	if outage == nil || outage.State != "stopped" || outage.StopReason != "billing" || outage.BilledSeconds != 180 {
		t.Fatalf("%s's billing stop: %+v", cloud.cloud, outage)
	}
	if err := guestCore.CloseAndWait(ctx); err != nil || replica.Evs() != nil {
		t.Fatalf("the %s guest remains available after billing stopped it: %v", cloud.cloud, err)
	}
	if _, err := network.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_INDEXER_SET, &protocol.IndexerSet{
		SidecarId: serial.SidecarId.Bytes(), Scope: scope, Retire: true,
	}); err != nil || isIndexer() {
		t.Fatalf("retire the stopped %s indexer: %v", cloud.cloud, err)
	}
	revokeCloudIndexerFixtureDevice(ctx, t, laptopCore, laptopConfig, serial.SidecarId)
	call(cloud.laptopToken, "delete", http.StatusOK)
	call(cloud.laptopToken, "status", http.StatusNotFound)
	if count, present := cloud.resources(); count != 1 || present {
		t.Fatalf("%s did not tear down its single stack", cloud.cloud)
	}
	if _, err := cloud.guestStartup(); err == nil {
		t.Fatalf("%s still holds guest startup after deletion", cloud.cloud)
	}
	if mirror != nil {
		mirror.verifyRetained(ctx, t, laptop)
	}
	world.awaitApiProjection(ctx, laptop)
	after, err := client.Balance(ctx)
	if err != nil || after == nil || after.BalanceNanoUsd != before.BalanceNanoUsd || after.HeldNanoUsd != 0 || after.Version != before.Version {
		t.Fatalf("%s's billed VM changed the compute balance: %+v, %v", cloud.cloud, after, err)
	}
}

// Revokes the device through a confirmed act on the surviving member device.
func revokeCloudIndexerFixtureDevice(ctx context.Context, t testing.TB, laptop *sidecar.Sidecar, config *sidecar.ConfigClient, deviceId sidecar.Id) {
	t.Helper()
	plan, err := laptop.PreviewDeviceRevoke(ctx, deviceId, "lost", time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	result, err := laptop.RevokeDevicePlan(ctx, plan.PlanId, nil, sidecar.SidecarActConfirmed, nil)
	if err != nil || result == nil || result.Entry == nil {
		t.Fatalf("revoke %s: %+v, %v", deviceId, result, err)
	}
	state, err := config.WaitFor(ctx, result.Entry.GetVersion())
	if err != nil || state == nil || state.Sidecar(deviceId) == nil || state.Sidecar(deviceId).Row.GetRevokedAt() == 0 {
		t.Fatalf("the verified config did not revoke %s: %v", deviceId, err)
	}
}

const userEnc5NotebookPath = "notebooks/indexer.txt"

type userEnc5MirrorWitness struct {
	repoId, refId sidecar.Id
	writer        *sidecar.SidecarIdentity
	firstClient   *sidecar.EvsClient
	designation   sidecar.ConfigIndexer
	head          *sidecar.EvsMirrorRef
	versions      []userEnc5NotebookVersion
}

type userEnc5NotebookVersion struct {
	ack       *sidecar.EvsWriteResult
	body      string
	statement []byte
}

// The laptop witnesses both the phone's signed admission and the guest's own
// sealed indexer designation before writing the first mirrored revision.
func newUserEnc5MirrorWitness(ctx context.Context, t testing.TB, network *sidecart3.T3Network, phone, laptop *sidecart3.T3Device,
	guest *sidecar.Sidecar, replica *sidecar.MemberReplica) *userEnc5MirrorWitness {
	t.Helper()
	identity := guest.Identity()
	phoneId, laptopId := phone.Sidecar().Identity().SidecarId, laptop.Sidecar().Identity().SidecarId
	if identity == nil || identity.SidecarId == phoneId || identity.SidecarId == laptopId || phoneId == laptopId {
		t.Fatal("the mirror requires separate admitted guest, approver, and writer identities")
	}
	designation := readUserEnc5Designation(ctx, t, laptop.Sidecar(), identity)
	state := laptop.Follower().VerifiedState()
	row := state.SidecarRow(identity.SidecarId)
	if row == nil || row.GetAdmittedAt() == 0 || row.GetAdmittedAt() >= designation.At || row.GetRevokedAt() != 0 ||
		!worldAdmissionKeyEqual(state.IdentityKey(identity.SidecarId), identity.IdentityPublicKey) || !bytes.Equal(row.GetMemberId(), phone.MemberId.Bytes()) ||
		len(row.GetAdmissionSigners()) != 1 || !bytes.Equal(row.GetAdmissionSigners()[0], phoneId.Bytes()) {
		t.Fatal("Sam's laptop did not verify the phone's exact guest admission before the mirror designation")
	}
	repo, err := network.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("create Sam's hosted notebook repo: %v", err)
	}
	pin, err := network.Grant(ctx, laptop, repo.RepoId(), identity.SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
	if err != nil {
		t.Fatalf("file the guest's confirmed notebook reader grant: %v", err)
	}
	if _, err := replica.Config().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("the guest did not follow the signed notebook grant: %v", err)
	}
	client := replica.Evs()
	witness := &userEnc5MirrorWitness{
		repoId: repo.RepoId(), writer: laptop.Sidecar().Identity(), firstClient: client, designation: designation,
	}
	witness.refId = waitUserEnc5MirrorRef(ctx, t, client.Repo(witness.repoId))
	witness.writeAndSync(ctx, t, repo, client, strings.Repeat("Sam's notebook before the requested stop.\n", 1600))
	return witness
}

// Opens the signed service list on the observing device with its own config keys.
func readUserEnc5Designation(ctx context.Context, t testing.TB, observer *sidecar.Sidecar, identity *sidecar.SidecarIdentity) sidecar.ConfigIndexer {
	t.Helper()
	follower := observer.ConfigFollower()
	if err := follower.Client().CatchUp(ctx); err != nil {
		t.Fatalf("refresh the verified indexer designation: %v", err)
	}
	indexers, err := observer.Indexers()
	if err != nil || len(indexers) != 1 {
		t.Fatalf("read the one verified mirror designation: %v", err)
	}
	indexer := indexers[0]
	if indexer.SidecarId != identity.SidecarId || indexer.Signer != identity.SidecarId || indexer.NetworkId != identity.NetworkId ||
		indexer.At == 0 || indexer.Scope != protocol.IndexerScope_INDEXER_SCOPE_NETWORK {
		t.Fatal("the observer did not see the guest's own signed network designation")
	}
	services, err := indexer.OpenServices(follower.RepoKeyAt)
	if err != nil || !slices.Equal(services, []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MIRROR}) {
		t.Fatalf("the observer could not open exactly the signed MIRROR service: %v", err)
	}
	return indexer
}

// Config already includes the reader grant. Wait for the member replica's
// native GKM client to derive the main ref from the repo key it receives.
func waitUserEnc5MirrorRef(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) sidecar.Id {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	for {
		refId, err := repo.RefIdOf(ctx, nil)
		if err == nil {
			if refId == (sidecar.Id{}) {
				t.Fatal("the guest derived an empty notebook ref")
			}
			return refId
		}
		if !errors.Is(err, sidecar.ErrGkmUnavailable) && !errors.Is(err, sidecar.ErrGkmKeyMissing) {
			t.Fatalf("derive the notebook's main ref: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the guest did not obtain the notebook generation: %v", err)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (self *userEnc5MirrorWitness) writeAndSync(ctx context.Context, t testing.TB, writer *sidecar.EvsRepo, guest *sidecar.EvsClient, body string) {
	t.Helper()
	ack, err := writer.Write(ctx, &sidecar.EvsWriteArgs{
		Path: userEnc5NotebookPath, Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
		Content: strings.NewReader(body), Size: int64(len(body)),
	})
	expected := uint64(len(self.versions) + 1)
	if err != nil || ack == nil || ack.PushId == (sidecar.Id{}) || ack.Version != expected || ack.PathVersion != expected {
		t.Fatalf("commit Sam's notebook version %d: %v", expected, err)
	}
	entry := userEnc5NotebookVersion{ack: ack, body: body}
	self.readVersion(ctx, t, guest.Repo(self.repoId), entry)
	mirror, err := sidecar.NewEvsMirror(guest, self.repoId, nil)
	if err != nil {
		t.Fatalf("open the guest's production mirror: %v", err)
	}
	synced, err := mirror.Sync(ctx)
	if err != nil || synced == nil || synced.VersionCount != 1 || synced.MissingCount != 0 || len(synced.LowerRefIds) != 0 {
		t.Fatalf("mirror precisely notebook version %d: %+v, %v", expected, synced, err)
	}
	head, held, err := mirror.Store().Ref(self.refId)
	pin, pinned, pinErr := guest.Pins().Pin(self.repoId, self.refId)
	if err != nil || !held || head == nil || head.Version != expected || pinErr != nil || !pinned || pin == nil ||
		pin.Version != expected || pin.Chain != head.Chain || self.head != nil && self.head.Chain == head.Chain {
		t.Fatalf("the mirror did not reach the independently read signed head %d: %v, %v", expected, err, pinErr)
	}
	segments, err := mirror.Store().List(sidecar.EvsMirrorSegments, nil)
	if err != nil || len(segments) < int(expected) {
		t.Fatalf("the mirror did not hold the notebook's sealed checkpoints: %v", err)
	}
	self.head = head
	entry.statement = self.readMirrorStatement(ctx, t, guest, mirror.Store(), entry)
	self.versions = append(self.versions, entry)
}

func (self *userEnc5MirrorWitness) readVersion(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, entry userEnc5NotebookVersion) {
	t.Helper()
	var body bytes.Buffer
	info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{
		Path: userEnc5NotebookPath, RefId: &self.refId, Version: entry.ack.PathVersion, Fresh: true,
	}, &body)
	if err != nil || info == nil || info.RefId != self.refId || info.PushId != entry.ack.PushId || info.Version != entry.ack.PathVersion ||
		info.CommitVersion != entry.ack.Version || info.SignerSidecarId != self.writer.SidecarId || info.ClientId != self.writer.ClientId ||
		body.String() != entry.body {
		t.Fatalf("read Sam's exact signed notebook version %d: %v", entry.ack.Version, err)
	}
}

func (self *userEnc5MirrorWitness) readMirrorStatement(ctx context.Context, t testing.TB, client *sidecar.EvsClient,
	store *sidecar.EvsMirrorStore, entry userEnc5NotebookVersion) []byte {
	t.Helper()
	input, err := store.Open(sidecar.EvsMirrorStatementKey(self.refId, entry.ack.Version))
	if err != nil {
		t.Fatalf("open the saved signed notebook push: %v", err)
	}
	defer input.Close()
	limit := sidecar.DefaultEvsFormatSettings().StatementMaxByteCount
	wire, err := io.ReadAll(io.LimitReader(input, int64(limit)+1))
	if err != nil || len(wire) == 0 || len(wire) > limit {
		t.Fatalf("read the bounded signed notebook push: %v", err)
	}
	statement, err := client.Verifier().VerifyStatement(ctx, wire, self.repoId, self.refId)
	if err != nil || statement == nil || !bytes.Equal(statement.Push.GetPushId(), entry.ack.PushId.Bytes()) ||
		!bytes.Equal(statement.Push.GetSignerSidecarId(), self.writer.SidecarId.Bytes()) ||
		!bytes.Equal(statement.Push.GetClientId(), self.writer.ClientId.Bytes()) || statement.Push.GetBaseVersion()+1 != entry.ack.Version {
		t.Fatalf("the saved statement did not verify against Sam's exact push receipt: %v", err)
	}
	return wire
}

// The guest's new replica opens the old ref and authenticates its stored
// records and checkpoint before any call that could sync them again.
func (self *userEnc5MirrorWitness) reopen(ctx context.Context, t testing.TB, guest *sidecar.Sidecar, replica *sidecar.MemberReplica, laptop *sidecart3.T3Device) {
	t.Helper()
	designation := readUserEnc5Designation(ctx, t, guest, guest.Identity())
	if designation.At != self.designation.At || !bytes.Equal(designation.SealedServices, self.designation.SealedServices) ||
		!bytes.Equal(designation.Nonce, self.designation.Nonce) {
		t.Fatal("the reopened guest did not hold the original signed mirror designation")
	}
	client := replica.Evs()
	if client == nil || client == self.firstClient {
		t.Fatal("the restarted guest did not reopen the mirror through its new EVS client")
	}
	mirror, err := sidecar.NewEvsMirror(client, self.repoId, nil)
	if err != nil {
		t.Fatalf("reopen the kept production mirror: %v", err)
	}
	head, held, err := mirror.Store().Ref(self.refId)
	if err != nil || !held || head == nil || head.Version != self.head.Version || head.Chain != self.head.Chain {
		t.Fatalf("the restarted guest did not retain the exact mirror ref before syncing: %v", err)
	}
	checked, err := mirror.Check(ctx)
	if err != nil || checked == nil || checked.ObjectCount == 0 || len(checked.Failures) != 0 {
		t.Fatalf("the restarted guest could not authenticate the stored mirror history: %+v, %v", checked, err)
	}
	for _, entry := range self.versions {
		if wire := self.readMirrorStatement(ctx, t, client, mirror.Store(), entry); !bytes.Equal(wire, entry.statement) {
			t.Fatal("the reopened mirror did not retain the exact original signed push bytes")
		}
	}
	writer, err := laptop.EvsClient()
	if err != nil {
		t.Fatalf("reopen Sam's notebook writer after the provider resize: %v", err)
	}
	self.writeAndSync(ctx, t, writer.Repo(self.repoId), client, strings.Repeat("Sam's next notebook revision on the resized mirror.\n", 1600))
}

func (self *userEnc5MirrorWitness) verifyRetained(ctx context.Context, t testing.TB, laptop *sidecart3.T3Device) {
	t.Helper()
	if len(self.versions) != 2 {
		t.Fatal("the mirror must have one signed notebook push from each running period")
	}
	state := laptop.Follower().VerifiedState()
	row := state.SidecarRow(self.designation.SidecarId)
	if row == nil || row.GetRevokedAt() <= self.designation.At ||
		slices.ContainsFunc(state.Indexers(), func(indexer sidecar.ConfigIndexer) bool { return indexer.SidecarId == self.designation.SidecarId }) {
		t.Fatal("Sam's laptop did not verify the mirror's retirement and later signed revocation")
	}
	reader, err := laptop.EvsClient()
	if err != nil {
		t.Fatalf("open Sam's retained notebook after provider deletion: %v", err)
	}
	for _, entry := range self.versions {
		self.readVersion(ctx, t, reader.Repo(self.repoId), entry)
	}
	t.Logf("the approved cloud mirror reopened its signed head at version 1, reached version %d after resize, and left both signed revisions readable after removal", self.head.Version)
}
