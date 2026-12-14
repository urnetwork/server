//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userEnc6VerdictScheme = "enc6-fixture-verdict"
	userEnc6AllowedTdx    = "recorded fixture TDX approval"
	userEnc6AllowedSnp    = "recorded fixture SNP approval"
	userEnc6Refused       = "recorded fixture policy refusal"
	userEnc6BeforeUpdate  = "Sam's acknowledged rehearsal plan before the image update.\n"
	userEnc6DuringUpdate  = "Sam's acknowledged rehearsal update while the replacement starts.\n"
)

var errUserEnc6EvidenceRefused = errors.New("fixture attestation was refused")
var errUserEnc6StoreStillHeld = errors.New("move the store before deleting its holder")

// ENC-6 exercises native device approval, signed indexer state and retained sealed objects through the private socket
// stack. The cloud adapter, recorded attestation verdicts and disk handoff are fixture inputs where the SDK wizard,
// enclave admission and storage migration are pending.
func TestE2eUserEnc6(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatal("the private cloud lifecycle fixture requires a namespace with only loopback up")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		settings.KeyResyncInterval = time.Second
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		for _, cloud := range []string{"gcp", "aws"} {
			exerciseUserEnc6Cloud(ctx, t, world, cloud)
		}
	})
}

// A VM offered by one of the test accounts and the recorded verdict the account replays.
type userEnc6Launch struct {
	enclaveId          sidecar.Id
	incarnation        uint64
	shape, image, vmId string
	verdict            string
	deleteVm           bool
}

func (self userEnc6Launch) script() computetest.FakeEnclaveVmScript {
	vm := &computeservice.ComputeVm{VmId: self.vmId, State: computeservice.ComputeVmRunning}
	steps := []computetest.FakeEnclaveVmStep{
		{Operation: computetest.FakeEnclaveStatus, Vm: vm},
		{Operation: computetest.FakeEnclaveEvidence, Evidence: &computeservice.ComputeEvidence{
			Scheme: userEnc6VerdictScheme, Document: []byte(self.verdict),
		}},
	}
	if self.deleteVm {
		steps = append(steps,
			computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveDelete},
			computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveStatus, Vm: &computeservice.ComputeVm{
				VmId: self.vmId, State: computeservice.ComputeVmDeleted,
			}},
		)
	}
	return computetest.FakeEnclaveVmScript{
		Match: computetest.FakeEnclaveVmMatch{
			EnclaveId: self.enclaveId, Incarnation: self.incarnation, ShapeId: self.shape, ImageVersion: self.image,
		},
		Vm: vm, Steps: steps,
	}
}

func exerciseUserEnc6Cloud(ctx context.Context, t testing.TB, world *World, cloud string) {
	t.Helper()
	network, err := world.AddNetwork(ctx, "sam-confidential-"+cloud, 2, nil)
	if err != nil {
		t.Fatalf("admit Sam's two devices for %s: %v", cloud, err)
	}
	laptop, phone := network.Clients[0], network.Clients[1]
	storeId := sidecar.NewId()
	oldLaunch := userEnc6Launch{enclaveId: storeId, incarnation: 1, shape: cloud + "-snp",
		image: "fixture-image-1", vmId: cloud + "-store-1", verdict: userEnc6AllowedSnp, deleteVm: true}
	nextLaunch := userEnc6Launch{enclaveId: storeId, incarnation: 2, shape: cloud + "-snp",
		image: "fixture-image-2", vmId: cloud + "-store-2", verdict: userEnc6AllowedSnp}
	badLaunch := userEnc6Launch{enclaveId: sidecar.NewId(), incarnation: 1, shape: cloud + "-snp",
		image: "fixture-image-refused", vmId: cloud + "-refused", verdict: userEnc6Refused, deleteVm: true}
	agentLaunch := userEnc6Launch{enclaveId: sidecar.NewId(), incarnation: 1, shape: cloud + "-tdx",
		image: "fixture-image-1", vmId: cloud + "-agent", verdict: userEnc6AllowedTdx, deleteVm: true}
	shapes := []*computeservice.ComputeProviderShape{{
		ShapeId: oldLaunch.shape, Label: sidecar.ComputeLabelAp, VcpuCount: 2, HourNanoGamma: 31_000_000,
	}}
	scripts := []computetest.FakeEnclaveVmScript{oldLaunch.script(), nextLaunch.script(), badLaunch.script()}
	if cloud == "gcp" {
		shapes = append(shapes, &computeservice.ComputeProviderShape{
			ShapeId: agentLaunch.shape, Label: sidecar.ComputeLabelA1, VcpuCount: 2, HourNanoGamma: 37_000_000,
		})
		scripts = append(scripts, agentLaunch.script())
	}
	fake := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
		Catalog: &computeservice.ComputeProviderCatalog{GammaNanoUsd: 1_000_000_000, Shapes: shapes}, Scripts: scripts,
	})
	provider := computeservice.NewReferenceProvider(fake)
	catalog, err := provider.Catalog(ctx)
	calls := fake.Calls()
	if err != nil || catalog == nil || catalog.GammaNanoUsd != 1_000_000_000 || len(catalog.Shapes) != len(shapes) ||
		len(calls) != 1 || calls[0].Operation != computetest.FakeEnclaveCatalog {
		t.Fatalf("%s's initial plan did not show its shapes before creating anything: %v", cloud, err)
	}
	for i, shape := range catalog.Shapes {
		if shape == nil || shape.ShapeId != shapes[i].ShapeId || shape.Label != shapes[i].Label ||
			shape.HourNanoGamma != shapes[i].HourNanoGamma {
			t.Fatalf("%s's plan lost its shape, label or hourly estimate", cloud)
		}
	}

	badGuest, _, err := bootUserEnc6Guest(ctx, t, network, provider, badLaunch)
	if !errors.Is(err, errUserEnc6EvidenceRefused) {
		t.Fatalf("%s did not retain the recorded fixture refusal: %v", cloud, err)
	}
	badId := badGuest.Sidecar().Identity().SidecarId
	if err := phone.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("refresh the phone's config after the recorded refusal: %v", err)
	}
	refusalState := phone.Follower().VerifiedState()
	if refusalState == nil || badGuest.Sidecar().Admitted() || refusalState.Sidecar(badId) != nil {
		t.Fatal("the other device could not verify that the refused guest stayed outside the config")
	}
	deleteUserEnc6Vm(ctx, t, provider, badLaunch.vmId)
	network.Retire(badGuest)
	if err := badGuest.Sidecar().CloseAndWait(ctx); err != nil {
		t.Fatalf("stop the refused guest after provider deletion: %v", err)
	}

	if cloud == "gcp" {
		agent := approveUserEnc6Guest(ctx, t, network, provider, agentLaunch, sidecar.ComputeLabelA1)
		agentId := agent.Sidecar().Identity().SidecarId
		indexers, err := phone.Sidecar().Indexers()
		if err != nil || slices.ContainsFunc(indexers, func(indexer sidecar.ConfigIndexer) bool { return indexer.SidecarId == agentId }) {
			t.Fatalf("the approved agents' fixture became a storage indexer: %v", err)
		}
		revokeCloudIndexerFixtureDevice(ctx, t, laptop.Sidecar(), laptop.Follower().Client(), agentId)
		network.Retire(agent)
		deleteUserEnc6Vm(ctx, t, provider, agentLaunch.vmId)
		if err := agent.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatalf("stop the agents' guest after provider deletion: %v", err)
		}
	}

	old := approveUserEnc6Guest(ctx, t, network, provider, oldLaunch, sidecar.ComputeLabelAp)
	material := configureUserHomeStore(ctx, t, world, network, laptop, phone, old)
	tickets := userHomeStoreTicketKeys(ctx, t, world)
	designateUserEnc6Indexer(ctx, t, network, old)
	original, diskRoot := old.Sidecar().Identity(), t.TempDir()
	oldHolder := startUserHomeStoreHolder(ctx, t, world, old, laptop, phone, tickets, material.repoId, diskRoot)
	defer oldHolder.close(t)
	oldClient := newUserEnc6StoreClient(laptop, old)
	defer oldClient.CloseIdleConnections()

	beforeText := strings.Repeat(userEnc6BeforeUpdate, 1100)
	before := sealUserHomeStoreObject(t, material.laptopKey, beforeText)
	requireUserHomeStorePut(ctx, t, oldClient, before, http.StatusCreated)
	deleteCallsBefore := len(fake.Calls())
	disk := &userEnc6Disk{holderVmId: oldLaunch.vmId}
	if err := disk.delete(ctx, provider, oldLaunch.vmId); !errors.Is(err, errUserEnc6StoreStillHeld) || len(fake.Calls()) != deleteCallsBefore {
		t.Fatalf("%s accepted deletion of an active store holder: %v", cloud, err)
	}

	replacement := approveUserEnc6Guest(ctx, t, network, provider, nextLaunch, sidecar.ComputeLabelAp)
	replacementIdentity := replacement.Sidecar().Identity()
	if replacementIdentity.SidecarId == original.SidecarId {
		t.Fatal("the image update did not enroll a distinct replacement")
	}
	// The original remains the writer while the replacement enrolls and receives approval.
	duringText := strings.Repeat(userEnc6DuringUpdate, 1200)
	during := sealUserHomeStoreObject(t, material.phoneKey, duringText)
	oldPhoneClient := newUserEnc6StoreClient(phone, old)
	defer oldPhoneClient.CloseIdleConnections()
	requireUserHomeStorePut(ctx, t, oldPhoneClient, during, http.StatusCreated)
	requireUserHomeStoreDisk(ctx, t, oldHolder.store, before, during)
	requireUserHomeStoreContent(t, material.phoneKey, before, requireUserHomeStoreGet(ctx, t, oldPhoneClient, before), beforeText)

	// The same single-listener socket is withdrawn before the fixture attaches the existing disk to the replacement.
	oldHolder.close(t)
	offlineClient := newUserHomeStoreClient(laptop.Sidecar(), original)
	defer offlineClient.CloseIdleConnections()
	requireUserHomeStoreOffline(ctx, t, offlineClient, during)
	policy := fmt.Sprintf(`{"grants":[
		{"src":["sidecar:%s"],"dst":["sock:%s"],"allow":["listen"]},
		{"src":["sidecar:%s","sidecar:%s"],"dst":["sock:%s"],"allow":["dial"]}
	]}`, replacementIdentity.SidecarId, userHomeStoreSocket,
		laptop.Sidecar().Identity().SidecarId, phone.Sidecar().Identity().SidecarId, userHomeStoreSocket)
	if _, err := world.SaveAclPolicy(ctx, network, laptop, policy); err != nil {
		t.Fatalf("sign the replacement's socket grant: %v", err)
	}
	if err := world.StartSockets(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	if err := world.AwaitSockets(ctx, replacement, nil); err != nil {
		t.Fatal(err)
	}
	newHolder := startUserHomeStoreHolder(ctx, t, world, replacement, laptop, phone, tickets, material.repoId, diskRoot)
	defer newHolder.close(t)
	newClient := newUserEnc6StoreClient(phone, replacement)
	defer newClient.CloseIdleConnections()
	requireUserHomeStoreDisk(ctx, t, newHolder.store, before, during)
	requireUserHomeStoreContent(t, material.phoneKey, before, requireUserHomeStoreGet(ctx, t, newClient, before), beforeText)
	requireUserHomeStoreContent(t, material.phoneKey, during, requireUserHomeStoreGet(ctx, t, newClient, during), duringText)
	t.Logf("%s's replacement served both writes over its own socket before the original designation was retired", cloud)
	designateUserEnc6Indexer(ctx, t, network, replacement)
	if err := old.Sidecar().RetireIndexerScope(ctx, protocol.IndexerScope_INDEXER_SCOPE_NETWORK, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("retire the original verified indexer after the handoff: %v", err)
	}
	requireUserEnc6Indexer(ctx, t, laptop, replacementIdentity, true)
	disk.holderVmId = nextLaunch.vmId
	revokeCloudIndexerFixtureDevice(ctx, t, laptop.Sidecar(), laptop.Follower().Client(), original.SidecarId)
	network.Retire(old)
	if err := disk.delete(ctx, provider, oldLaunch.vmId); err != nil {
		t.Fatalf("%s did not release the former holder after the verified handoff: %v", cloud, err)
	}
	requireUserEnc6Deleted(ctx, t, provider, oldLaunch.vmId)
	if err := old.Sidecar().CloseAndWait(ctx); err != nil {
		t.Fatalf("stop the old guest after provider deletion: %v", err)
	}
	deleteCallsBefore = len(fake.Calls())
	if err := disk.delete(ctx, provider, nextLaunch.vmId); !errors.Is(err, errUserEnc6StoreStillHeld) || len(fake.Calls()) != deleteCallsBefore {
		t.Fatalf("%s no longer guarded the replacement holding the store: %v", cloud, err)
	}
	requireUserHomeStoreContent(t, material.phoneKey, before, requireUserHomeStoreGet(ctx, t, newClient, before), beforeText)
	requireUserHomeStoreContent(t, material.phoneKey, during, requireUserHomeStoreGet(ctx, t, newClient, during), duringText)
	t.Logf("%s's replacement served both acknowledged sealed writes from the same disk after the former holder was deleted", cloud)
}

// Uses the authenticated socket selected for each actual request. A missing listener is retried only before the HTTP
// transport acquires its connection, so an accepted write, refusal, or interrupted body is never replayed here.
func newUserEnc6StoreClient(caller, holder *sidecart3.T3Device) *http.Client {
	client := newUserHomeStoreClient(caller.Sidecar(), holder.Sidecar().Identity())
	transport := client.Transport.(*http.Transport)
	dial := transport.DialContext
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		// Two ordinary registrar heartbeats fit inside this bound.
		wait, cancel := context.WithTimeout(ctx, 40*time.Second)
		defer cancel()
		tick := time.NewTicker(DefaultWorldTlsSettings().RetryInterval)
		defer tick.Stop()
		var lastErr error
		var sameName bool
		for {
			callerRing := caller.Sidecar().SocketKeyRing()
			holderRing := holder.Sidecar().SocketKeyRing()
			if callerRing != nil && holderRing != nil {
				callerPath, callerErr := callerRing.Current().TokenPath(userHomeStoreSocket)
				holderPath, holderErr := holderRing.Current().TokenPath(userHomeStoreSocket)
				if err := errors.Join(callerErr, holderErr); err != nil {
					return nil, fmt.Errorf("derive the store's verified socket name: %w", err)
				}
				sameName = bytes.Equal(callerPath, holderPath)
			} else {
				sameName = false
			}
			if sameName {
				conn, err := dial(wait, network, address)
				lastErr = err
				if err == nil {
					return conn, nil
				}
				if !errors.Is(err, sidecar.ErrSocketNoListener) && wait.Err() == nil {
					return nil, err
				}
			}
			select {
			case <-wait.Done():
				return nil, fmt.Errorf("%s did not reach %s's registered store (verified name agrees: %t, last dial: %v): %w",
					caller.Name, holder.Name, sameName, lastErr, wait.Err())
			case <-tick.C:
			}
		}
	}
	return client
}

// Boot uses ordinary network enrollment. The existing provider fake serves only recorded verdict names in this
// fixture, never hardware evidence or credentials.
func bootUserEnc6Guest(ctx context.Context, t testing.TB, network *WorldNetwork, provider computeservice.ComputeProvider, launch userEnc6Launch) (*sidecart3.T3Device, sidecar.ComputeLabel, error) {
	t.Helper()
	vm, err := provider.CreateVm(ctx, &computeservice.ComputeVmSpec{EnclaveId: launch.enclaveId, Incarnation: launch.incarnation,
		ShapeId: launch.shape, ImageVersion: launch.image})
	if err != nil || vm == nil || vm.VmId != launch.vmId {
		t.Fatalf("create the configured cloud VM: %v", err)
	}
	status, err := provider.VmStatus(ctx, vm.VmId)
	if err != nil || status == nil || status.State != computeservice.ComputeVmRunning {
		t.Fatalf("the cloud VM did not boot: %v", err)
	}
	devices, err := network.T3Network.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Count: 1, Name: vm.VmId})
	if err != nil {
		t.Fatalf("enroll the cloud fixture's guest: %v", err)
	}
	report, err := provider.VmEvidence(ctx, vm.VmId, nil)
	if err != nil {
		t.Fatalf("read the cloud fixture's recorded verdict: %v", err)
	}
	if report == nil || report.Scheme != userEnc6VerdictScheme {
		t.Fatal("the cloud fixture did not supply its recorded verdict")
	}
	switch string(report.Document) {
	case userEnc6AllowedTdx:
		return devices[0], sidecar.ComputeLabelA1, nil
	case userEnc6AllowedSnp:
		return devices[0], sidecar.ComputeLabelAp, nil
	case userEnc6Refused:
		return devices[0], sidecar.ComputeLabelNone, errUserEnc6EvidenceRefused
	default:
		t.Fatal("the cloud fixture supplied an unknown verdict")
		return nil, sidecar.ComputeLabelNone, nil
	}
}

// The known recorded verdict gates the call into the existing signed approval path for a plain member device.
func approveUserEnc6Guest(ctx context.Context, t testing.TB, network *WorldNetwork, provider computeservice.ComputeProvider, launch userEnc6Launch, want sidecar.ComputeLabel) *sidecart3.T3Device {
	t.Helper()
	guest, label, err := bootUserEnc6Guest(ctx, t, network, provider, launch)
	if err != nil || label != want || guest.Sidecar().Admitted() {
		t.Fatalf("the guest lacked its recorded %s verdict before device approval: %v", want, err)
	}
	if err := network.Admit(ctx, []*sidecart3.T3Device{guest}); err != nil {
		t.Fatalf("approve the cloud guest by its own identity: %v", err)
	}
	identity := guest.Sidecar().Identity()
	state := network.Clients[1].Follower().VerifiedState()
	if state == nil {
		t.Fatal("Sam's other device has no verified config after the guest approval")
	}
	row := state.Sidecar(identity.SidecarId)
	if row == nil || row.Row.GetAdmittedAt() == 0 || !bytes.Equal(row.Row.GetIdentityPublicKey(), identity.IdentityPublicKey) {
		t.Fatal("Sam's other device did not verify the guest's signed admission")
	}
	t.Logf("%s's recorded fixture verdict selected %s for image %s", launch.vmId, label, launch.image)
	return guest
}

func designateUserEnc6Indexer(ctx context.Context, t testing.TB, network *WorldNetwork, holder *sidecart3.T3Device) {
	t.Helper()
	follower := holder.Follower()
	if err := holder.Sidecar().DesignateIndexer(ctx, protocol.IndexerScope_INDEXER_SCOPE_NETWORK,
		[]protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MIRROR}, false,
		follower.CurrentConfigKey, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("sign the ordinary indexer designation: %v", err)
	}
	requireUserEnc6Indexer(ctx, t, network.Clients[1], holder.Sidecar().Identity(), false)
}

// Each witness independently opens the sealed service list and binds it to the expected signer and network.
func requireUserEnc6Indexer(ctx context.Context, t testing.TB, witness *sidecart3.T3Device, identity *sidecar.SidecarIdentity, exclusive bool) {
	t.Helper()
	follower := witness.Follower()
	if err := follower.Client().CatchUp(ctx); err != nil {
		t.Fatalf("refresh the witness's signed indexer view: %v", err)
	}
	indexers, err := witness.Sidecar().Indexers()
	if err != nil {
		t.Fatalf("read the witness's signed indexer view: %v", err)
	}
	at := slices.IndexFunc(indexers, func(indexer sidecar.ConfigIndexer) bool {
		return indexer.SidecarId == identity.SidecarId
	})
	if at < 0 || (exclusive && len(indexers) != 1) {
		t.Fatal("the witness did not see the expected indexer designation after the transition")
	}
	indexer := indexers[at]
	if indexer.At == 0 || indexer.Signer != identity.SidecarId || indexer.NetworkId != identity.NetworkId ||
		indexer.Scope != protocol.IndexerScope_INDEXER_SCOPE_NETWORK {
		t.Fatal("the designation did not carry the holder's signed identity, network and scope")
	}
	services, err := indexer.OpenServices(follower.RepoKeyAt)
	if err != nil || !slices.Equal(services, []protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_MIRROR}) {
		t.Fatalf("the witness did not open exactly the MIRROR service: %v", err)
	}
}

type userEnc6Disk struct {
	holderVmId string
}

// The pending storage-migration UI is represented by this fixture's selected holder.
func (self *userEnc6Disk) delete(ctx context.Context, provider computeservice.ComputeProvider, vmId string) error {
	if vmId == self.holderVmId {
		return errUserEnc6StoreStillHeld
	}
	return provider.DeleteVm(ctx, vmId)
}

func deleteUserEnc6Vm(ctx context.Context, t testing.TB, provider computeservice.ComputeProvider, vmId string) {
	t.Helper()
	if err := provider.DeleteVm(ctx, vmId); err != nil {
		t.Fatalf("delete the cloud VM: %v", err)
	}
	requireUserEnc6Deleted(ctx, t, provider, vmId)
}

func requireUserEnc6Deleted(ctx context.Context, t testing.TB, provider computeservice.ComputeProvider, vmId string) {
	t.Helper()
	status, err := provider.VmStatus(ctx, vmId)
	if err != nil || status == nil || status.State != computeservice.ComputeVmDeleted {
		t.Fatalf("the provider did not show the VM deleted: %v", err)
	}
}
