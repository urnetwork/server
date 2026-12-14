//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// This ENC-5 companion exercises ordinary enrollment after an expiry sweep
// and a test-driven update of a fake VM's startup input. It does not drive the
// app's CloudSetup wizard or change the enrollment server's clock.
func TestE2eUserEnc5DelayedFirstBootEnrollmentBoundary(t *testing.T) {
	for _, offer := range []struct {
		cloud   string
		monthly int64
	}{{"gcp", 21_000_000_000}, {"aws", 28_000_000_000}} {
		t.Run(offer.cloud, func(t *testing.T) {
			// Run gives each provider a disposable PostgreSQL database and
			// Redis lease. The expiry sweep must not run against shared data.
			e2eTestEnv().Run(t, func(t testing.TB) {
				settings := DefaultWorldSettings()
				settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
				world := NewWorld(t, settings)
				defer world.Close()
				ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
				defer cancel()
				cloud := newCloudIndexerFixture(t, offer.cloud, offer.monthly, world.T3().Net().Capture())
				exerciseDelayedCloudIndexerEnrollment(ctx, t, world, cloud)
			})
		})
	}
}

func exerciseDelayedCloudIndexerEnrollment(ctx context.Context, t testing.TB, world *World, cloud *cloudIndexerFixture) {
	t.Helper()
	person, err := world.NewPerson(ctx, "sam-delayed-"+cloud.cloud)
	if err != nil {
		t.Fatal(err)
	}
	t3 := world.T3()
	network, err := t3.AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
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
	phoneCore := phone.Sidecar()
	anchor, err := phoneCore.Anchor()
	if err != nil || anchor == nil {
		t.Fatalf("read the member's enrollment anchor: %v", err)
	}
	pin := phone.Follower().Client().Pin()
	bootAnchor := &sidecar.SidecarEnrollAnchor{GenesisSha256: anchor.GenesisSha256, HeadVersion: pin.GetVersion(), HeadChain: pin.GetChain()}
	verified := func() *sidecar.ConfigState {
		t.Helper()
		follower := laptop.Follower()
		if err := follower.Client().CatchUp(ctx); err != nil {
			t.Fatalf("refresh the laptop's signed config: %v", err)
		}
		return follower.VerifiedState()
	}
	initialIds := []sidecar.Id{phoneCore.Identity().SidecarId, laptop.Sidecar().Identity().SidecarId}
	slices.SortFunc(initialIds, sidecar.Id.Cmp)
	if !slices.Equal(verified().SidecarIds(), initialIds) {
		t.Fatal("the signed config did not begin with only Sam's two devices")
	}
	activeClients := func() map[server.Id]bool {
		t.Helper()
		clients, err := worldNetworkActiveClientIds(ctx, network.NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		return clients
	}
	initialClients := activeClients()

	capture := t3.Net().Capture()
	mint := func(label string) model.CreateAuthKeyResult {
		t.Helper()
		status, body, err := t3.Api().Call(ctx, http.MethodPost, "/network/auth-keys", person.PersonalRoot, &model.CreateAuthKeyArgs{
			DurationSeconds: 300, MaxUses: 1,
		})
		defer clear(body)
		var key model.CreateAuthKeyResult
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &key) != nil ||
			key.Error != nil || key.AuthKeyId == nil || key.ExpireTime == nil {
			t.Fatalf("issue the %s invite: HTTP %d", label, status)
		}
		id, secret, err := model.ParseAuthKeyBearer(key.AuthKey)
		if err != nil || id != *key.AuthKeyId {
			t.Fatalf("the %s invite did not match its reported key ID", label)
		}
		capture.Forbid("ENC-5 "+label+" invite", []byte(key.AuthKey))
		capture.AddSecret("ENC-5 "+label+" invite secret", secret)
		clear(secret)
		return key
	}
	keyView := func(key model.CreateAuthKeyResult) *model.PublicNetworkAuthKey {
		t.Helper()
		status, body, err := t3.Api().Call(ctx, http.MethodGet, "/network/auth-keys", person.PersonalRoot, nil)
		var listed model.GetNetworkAuthKeysResult
		if err != nil || status != http.StatusOK || json.Unmarshal(body, &listed) != nil {
			t.Fatalf("list the invite metadata: HTTP %d", status)
		}
		for _, entry := range listed.AuthKeys {
			if entry != nil && entry.AuthKeyId == *key.AuthKeyId {
				return entry
			}
		}
		return nil
	}
	startup := func(key model.CreateAuthKeyResult) []byte {
		t.Helper()
		wire, err := json.Marshal(cloudIndexerFixtureInvite{AuthKey: key.AuthKey, Anchor: bootAnchor})
		if err != nil {
			t.Fatal("encode the guest startup input")
		}
		return wire
	}
	first := mint("original")
	stackId := "sam-" + cloud.cloud + "-delayed-indexer"
	call := func(action string) cloudIndexerFixtureReply {
		t.Helper()
		return cloud.request(ctx, t, cloud.phoneToken, cloudIndexerFixtureRequest{Action: action, StackId: stackId}, http.StatusOK)
	}
	create := cloudIndexerFixtureRequest{Action: "create", StackId: stackId, Size: "fixture-small", Startup: startup(first)}
	defer clear(create.Startup)
	cloud.request(ctx, t, cloud.setupToken, create, http.StatusServiceUnavailable)
	created := call("status").Resource
	if created == nil || created.VmId == "" || created.DiskId == "" || created.NetworkId == "" || created.State != "running" {
		t.Fatal("the first create did not furnish a VM, disk and network")
	}
	if view := keyView(first); view == nil || view.Uses != 0 || view.MaxUses != 1 || view.PreApproved || !view.ExpireTime.Equal(*first.ExpireTime) {
		t.Fatal("the first startup invite was not an unused, non-preapproved one-use key with its reported expiry")
	}
	// No T3 guest has booted yet. Use the production maintenance cutoff
	// past the reported expiry, rather than advancing the unrelated cloud
	// clock or waiting for the enrollment server's real clock to catch up.
	if removed := model.RemoveExpiredNetworkAuthKeys(ctx, first.ExpireTime.Add(time.Microsecond)); removed != 1 || keyView(first) != nil {
		t.Fatalf("the dedicated expiry sweep did not remove exactly the first startup key (removed %d)", removed)
	}
	guest, err := sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), stackId, t3.Api(), t3.Exchange(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	enrollFromStartup := func(key model.CreateAuthKeyResult) error {
		t.Helper()
		wire, err := cloud.guestStartup()
		if err != nil {
			t.Fatal(err)
		}
		defer clear(wire)
		var input cloudIndexerFixtureInvite
		if err := json.Unmarshal(wire, &input); err != nil || input.AuthKey != key.AuthKey || input.Anchor == nil {
			t.Fatal("guest startup did not contain the expected invite and anchor")
		}
		return guest.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{AuthKey: input.AuthKey, Anchor: input.Anchor})
	}
	guestCore := guest.Sidecar()
	err = enrollFromStartup(first)
	var refusal *sidecar.SidecarApiError
	if !errors.As(err, &refusal) || refusal.Status != http.StatusUnauthorized || refusal.Code != model.NetworkEnrollCodeAuthKeyInvalid ||
		guestCore.Identity() != nil || guestCore.Admitted() || !maps.Equal(activeClients(), initialClients) ||
		!slices.Equal(verified().SidecarIds(), initialIds) {
		t.Fatalf("first boot did not refuse the swept invite without adding a client or admitted identity (error type %T)", err)
	}

	replacement := mint("replacement")
	if *replacement.AuthKeyId == *first.AuthKeyId || replacement.AuthKey == first.AuthKey {
		t.Fatal("the replacement did not issue a distinct invite")
	}
	stopped := call("stop").Resource
	// The kept credential manages lifecycle only. The startup change belongs
	// to the provisioning grant, scoped to this existing stopped stack.
	probe := cloudIndexerFixtureRequest{Action: "replace-startup", StackId: stackId, Startup: []byte("{}")}
	cloud.request(ctx, t, cloud.phoneToken, probe, http.StatusForbidden)
	rewrite := cloudIndexerFixtureRequest{Action: "replace-startup", StackId: stackId, Startup: startup(replacement)}
	defer clear(rewrite.Startup)
	rewritten := cloud.request(ctx, t, cloud.setupToken, rewrite, http.StatusOK).Resource
	started := call("start").Resource
	if stopped == nil || stopped.State != "stopped" || rewritten == nil || *rewritten != *stopped || started == nil || *started != *created {
		t.Fatal("replacing the startup input changed the original VM, disk, network or other stack state")
	}
	wantTrace := []cloudIndexerFixtureCall{
		{action: "create", stackId: stackId, status: http.StatusServiceUnavailable},
		{action: "status", stackId: stackId, status: http.StatusOK},
		{action: "stop", stackId: stackId, status: http.StatusOK},
		{action: "replace-startup", stackId: stackId, status: http.StatusForbidden},
		{action: "replace-startup", stackId: stackId, status: http.StatusOK},
		{action: "start", stackId: stackId, status: http.StatusOK},
	}
	if count, present := cloud.resources(); count != 1 || !present || !slices.Equal(cloud.history(), wantTrace) {
		t.Fatal("the startup update did not retain exactly one committed stack with just one rewrite")
	}
	if err := enrollFromStartup(replacement); err != nil {
		t.Fatalf("enroll the original guest with the replacement invite (error type %T)", err)
	}
	identity := guestCore.Identity()
	number, err := guestCore.SafetyNumber()
	if err != nil || number == "" || identity == nil || identity.NetworkId != sidecar.Id(network.NetworkId) || guestCore.Admitted() {
		t.Fatal("the replacement did not enroll a still-unadmitted guest on Sam's network")
	}
	if initialClients[server.Id(identity.ClientId)] {
		t.Fatal("the replacement guest reused a client present before the first boot")
	}
	initialClients[server.Id(identity.ClientId)] = true
	if !maps.Equal(activeClients(), initialClients) || !slices.Equal(verified().SidecarIds(), initialIds) {
		t.Fatal("the replacement should add just the guest's client without admitting any device")
	}
	if view := keyView(replacement); view == nil || view.Uses != 1 || view.MaxUses != 1 || view.PreApproved {
		t.Fatal("the replacement did not spend its single ordinary enrollment")
	}

	cloud.guestSerial(cloudIndexerFixtureSerial{SidecarId: identity.SidecarId, SafetyNumber: number})
	serial := call("serial").Serial
	if serial == nil || serial.SidecarId != identity.SidecarId || serial.SafetyNumber != number {
		t.Fatal("the original VM's serial console did not identify the replacement-enrolled guest")
	}
	replica, err := guestCore.OpenMemberReplica(ctx)
	if err != nil || replica == nil || replica.Evs() != nil || guestCore.ConfigFollower() == nil {
		t.Fatalf("open the enrolled guest's replica before approval: %v", err)
	}
	approvalId, err := phoneCore.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: serial.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := phoneCore.PendingApprovals()
	if err != nil || !slices.ContainsFunc(pending, func(item *sidecar.SidecarApprovalItem) bool {
		return item != nil && item.ApprovalId == approvalId && item.SidecarId != nil && *item.SidecarId == serial.SidecarId && item.SafetyNumber == serial.SafetyNumber
	}) {
		t.Fatal("the pending approval did not match the original VM's console")
	}
	if err := phoneCore.DecideApproval(ctx, approvalId, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve the compared guest: %v", err)
	}
	if _, err := guestCore.ConfigFollower().WaitStanding(ctx); err != nil || !guestCore.Admitted() || replica.Evs() == nil {
		t.Fatalf("the confirmed guest did not stand: %v", err)
	}
	wantIds := append(initialIds, serial.SidecarId)
	slices.SortFunc(wantIds, sidecar.Id.Cmp)
	state := verified()
	row := state.SidecarRow(serial.SidecarId)
	if !slices.Equal(state.SidecarIds(), wantIds) || row == nil || row.GetAdmittedAt() == 0 || row.GetRevokedAt() != 0 ||
		!worldAdmissionKeyEqual(state.IdentityKey(serial.SidecarId), identity.IdentityPublicKey) || !bytes.Equal(row.GetMemberId(), network.MemberId().Bytes()) ||
		len(row.GetAdmissionSigners()) != 1 || !bytes.Equal(row.GetAdmissionSigners()[0], phoneCore.Identity().SidecarId.Bytes()) {
		t.Fatal("the second device did not verify exactly the compared guest's new admission signed by the phone")
	}

	call("delete")
	if count, present := cloud.resources(); count != 1 || present {
		t.Fatal("the fixture did not tear down its single stack")
	}
	guest.Close()
	world.Close()
	if capture.ItemCount(sidecartest.PrivacyClassLog) == 0 {
		t.Fatal("the invite scrub check captured no logs")
	}
	for _, finding := range capture.Scan() {
		if finding.Class == sidecartest.PrivacyClassLog && strings.HasPrefix(finding.Needle, "ENC-5 ") {
			t.Error("a startup invite reached captured logs")
		}
	}
	t.Log("the unused key was refused after the expiry sweep, and the unchanged stack's replacement-enrolled guest was the only new signed admission")
}
