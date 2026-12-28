//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// See INTEGRATION.md, ENC-5. The phone lets in the one machine its serial console names (D-CORE-26): Sam says yes to a
// machine in one cloud and no to one in the other. The fake supplies the console and starts the guest, and the SDK's
// phone asks, decides and verifies as in the app; TestE2eUserEnc5 runs the wizard and the clouds' own calls.
func TestE2eEnc5SdkSerialApprovalBoundary(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t)
		defer world.Close()
		defer space.Close()
		for _, machine := range []struct {
			cloud, decision string
			monthly         int64
		}{
			{cloud: "gcp", decision: sdk.SidecarDecisionApprove, monthly: 21_000_000_000},
			{cloud: "aws", decision: sdk.SidecarDecisionDeny, monthly: 28_000_000_000},
		} {
			ctx, cancel := world.StepContext(t.Context(), 90*time.Second)
			defer cancel()
			cloud := newCloudIndexerFixture(t, machine.cloud, machine.monthly, world.T3().Net().Capture())
			exerciseEnc5SdkSerialApproval(ctx, t, world, space, cloud, machine.decision)
		}
	})
}

func exerciseEnc5SdkSerialApproval(ctx context.Context, t testing.TB, world *World, space *sdk.NetworkSpace, cloud *cloudIndexerFixture, decision string) {
	t.Helper()
	stackId := "sam-" + cloud.cloud + "-console"
	network, err := world.AddNetwork(ctx, "sam-"+cloud.cloud, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "sam", false, false).Testing_Sign()
	phone := openUserSdkPhoneWithRoot(ctx, t, space, root, sdk.SidecarComponentEvs)
	defer phone.close(t)
	phoneCore := phone.app.Core()
	phoneId := phoneCore.Identity()
	if phoneId == nil {
		t.Fatal("the enrolled SDK phone has no identity")
	}
	owner := network.Owner().Sidecar()
	phoneApproval, err := owner.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: phoneId.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: phoneId.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.DecideApproval(ctx, phoneApproval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatal(err)
	}
	phoneConfig, err := phoneCore.ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := phoneCore.Anchor()
	if err != nil {
		t.Fatal(err)
	}
	pin := phoneConfig.Pin()
	bootAnchor := &sidecar.SidecarEnrollAnchor{
		GenesisSha256: anchor.GenesisSha256, HeadVersion: pin.GetVersion(), HeadChain: pin.GetChain(),
	}
	laptopConfig := network.Clients[1].Follower().Client()
	witness := func() *sidecar.ConfigState {
		t.Helper()
		if err := laptopConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		return laptopConfig.State()
	}
	initialIds := witness().SidecarIds()
	slices.SortFunc(initialIds, sidecar.Id.Cmp)
	if len(initialIds) != 3 || !slices.Contains(initialIds, phoneId.SidecarId) {
		t.Fatal("the independent verifier did not start with the three expected devices")
	}

	t3 := world.T3()
	status, body, err := t3.Api().Call(ctx, http.MethodPost, "/network/auth-keys", "Bearer "+root,
		&model.CreateAuthKeyArgs{DurationSeconds: 300, MaxUses: 1})
	defer clear(body)
	var key model.CreateAuthKeyResult
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &key) != nil || key.AuthKey == "" || key.Error != nil {
		t.Fatalf("the ordinary guest invite was not issued (HTTP %d)", status)
	}
	startup, err := json.Marshal(cloudIndexerFixtureInvite{AuthKey: key.AuthKey, Anchor: bootAnchor})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(startup)
	cloud.request(ctx, t, cloud.setupToken, cloudIndexerFixtureRequest{Action: "create", StackId: stackId,
		Size: "fixture-small", Startup: startup}, http.StatusServiceUnavailable)
	if count, present := cloud.resources(); count != 1 || !present {
		t.Fatal("the fake console must belong to exactly one VM")
	}
	readSerial := func() *cloudIndexerFixtureSerial {
		t.Helper()
		reply := cloud.request(ctx, t, cloud.phoneToken, cloudIndexerFixtureRequest{Action: "serial", StackId: stackId}, http.StatusOK)
		if reply.Serial == nil {
			t.Fatal("the fake returned no serial snapshot")
		}
		return reply.Serial
	}
	notYet := readSerial()
	if id, err := phoneCore.OpenCloudIndexerAdmission(ctx, notYet.SidecarId, notYet.SafetyNumber); id != (sidecar.Id{}) || !errors.Is(err, sidecar.ErrCloudIndexerSerial) {
		t.Fatalf("empty console should not open an approval (error type %T)", err)
	}

	input, err := cloud.guestStartup()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(input)
	var invite cloudIndexerFixtureInvite
	if err := json.Unmarshal(input, &invite); err != nil {
		t.Fatal("read the fake guest's startup data")
	}
	guest, err := sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), stackId, t3.Api(), t3.Exchange(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	if err := guest.EnrollOnline(ctx, &sidecar.SidecarEnrollCredential{AuthKey: invite.AuthKey, Anchor: invite.Anchor}); err != nil {
		t.Fatalf("enroll the guest (error type %T)", err)
	}
	guestCore := guest.Sidecar()
	guestId := guestCore.Identity()
	guestNumber, err := guestCore.SafetyNumber()
	if guestId == nil || err != nil || guestNumber == "" || guestCore.Admitted() {
		t.Fatal("the fixture VM must report a genuinely enrolled but unadmitted identity")
	}
	replica, err := guestCore.OpenMemberReplica(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer replica.Close()
	// Another legitimate binding on the same account and network is not the VM.
	decoys, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	decoy := decoys[0].Sidecar()
	different := decoy.Identity()
	if err := decoy.TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatal(err)
	}
	differentNumber, err := decoy.SafetyNumber()
	if different == nil || different.SidecarId == guestId.SidecarId || differentNumber == guestNumber || err != nil || decoy.Admitted() {
		t.Fatal("the different identity control did not enroll independently")
	}

	// The ordinary GET actually served the guest's persisted binding. Mutate
	// only the signature in one reply, so its visible ID and key stay genuine.
	var corrupt atomic.Bool
	var lookedUp atomic.Int32
	var corrupted atomic.Int32
	path := "/sidecar/identity/" + guestId.SidecarId.String()
	// while set, api names only these two waiting devices to the member's others, and not one that enrolls later
	var namesTwo atomic.Bool
	named := []string{guestId.SidecarId.String(), different.SidecarId.String()}
	api := t3.Api()
	api.SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
		reply, err := serve()
		if err == nil && namesTwo.Load() && request.URL.Path == "/sidecar/sync/core" && reply.StatusCode == http.StatusOK {
			return enc5NamesOnly(reply, named)
		}
		if err != nil || request.Method != http.MethodGet || request.URL.Path != path || reply.StatusCode != http.StatusOK {
			return reply, err
		}
		lookedUp.Add(1)
		if !corrupt.Load() {
			return reply, nil
		}
		defer reply.Body.Close()
		var decoded controller.GetSidecarIdentityResult
		if json.NewDecoder(reply.Body).Decode(&decoded) != nil || len(decoded.Binding) == 0 {
			return nil, errors.New("the signed-binding refusal control could not decode its reply")
		}
		decoded.Binding[len(decoded.Binding)-1] ^= 1
		encoded, err := json.Marshal(&decoded)
		if err != nil {
			return nil, err
		}
		corrupted.Add(1)
		copy := *reply
		copy.Header = reply.Header.Clone()
		copy.Body = io.NopCloser(bytes.NewReader(encoded))
		copy.ContentLength = int64(len(encoded))
		copy.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
		return &copy, nil
	})
	defer api.SetApiHook(nil)

	pendingFor := func(app *sdk.Sidecar) []*sdk.SidecarApprovalItem {
		t.Helper()
		pending := app.GetApprovals().GetPending()
		if pending == nil {
			t.Fatal("the native app could not load pending approvals")
		}
		var matching []*sdk.SidecarApprovalItem
		for i := range pending.Len() {
			item := pending.Get(i)
			if item.Kind == sdk.SidecarApprovalKindAdmission && item.SidecarId != nil &&
				item.SidecarId.String() != phoneId.SidecarId.String() {
				matching = append(matching, item)
			}
		}
		return matching
	}
	// The phone asks about each device that waits by itself, the machine and the other alike (START-2). A serial console
	// says which of them is the machine, so what it names wrongly opens nothing and settles nothing.
	awaitPassiveVaultT3(t, ctx, "the phone to ask about both waiting devices", func(context.Context) (bool, error) {
		return len(pendingFor(phone.app)) == 2, nil
	})
	asked := func() []string {
		t.Helper()
		var rows []string
		for _, item := range pendingFor(phone.app) {
			rows = append(rows, item.ApprovalId.String()+" "+item.SidecarId.String()+" "+item.SafetyNumber)
		}
		slices.Sort(rows)
		return rows
	}
	waiting := asked()
	unchanged := func() {
		t.Helper()
		rows := witness().SidecarIds()
		slices.SortFunc(rows, sidecar.Id.Cmp)
		if !slices.Equal(rows, initialIds) || guestCore.Admitted() || decoy.Admitted() || replica.Evs() != nil {
			t.Fatal("an unconfirmed console appearance changed signed admission or guest access")
		}
	}
	propose := func(serial cloudIndexerFixtureSerial) (sidecar.Id, error) {
		t.Helper()
		cloud.guestSerial(serial)
		fromProvider := readSerial()
		return phoneCore.OpenCloudIndexerAdmission(ctx, fromProvider.SidecarId, fromProvider.SafetyNumber)
	}

	for _, control := range []struct {
		name   string
		serial cloudIndexerFixtureSerial
		mutate bool
	}{
		{name: "another enrolled ID", serial: cloudIndexerFixtureSerial{SidecarId: different.SidecarId, SafetyNumber: guestNumber}},
		{name: "another safety number", serial: cloudIndexerFixtureSerial{SidecarId: guestId.SidecarId, SafetyNumber: differentNumber}},
		{name: "uncanonical digits", serial: cloudIndexerFixtureSerial{SidecarId: guestId.SidecarId, SafetyNumber: "/" + guestNumber[1:]}},
		{name: "tampered signed binding", serial: cloudIndexerFixtureSerial{SidecarId: guestId.SidecarId, SafetyNumber: guestNumber}, mutate: true},
	} {
		corrupt.Store(control.mutate)
		id, err := propose(control.serial)
		corrupt.Store(false)
		if id != (sidecar.Id{}) || !errors.Is(err, sidecar.ErrCloudIndexerSerial) || !slices.Equal(asked(), waiting) {
			t.Fatalf("%s opened or changed a pending decision (error type %T)", control.name, err)
		}
		unchanged()
	}
	if corrupted.Load() != 1 {
		t.Fatal("the API's genuine signed binding was not replaced exactly once")
	}
	correct := cloudIndexerFixtureSerial{SidecarId: guestId.SidecarId, SafetyNumber: guestNumber}
	id, err := propose(correct)
	if err != nil || id == (sidecar.Id{}) {
		t.Fatalf("open a decision for only the serial-matched VM (error type %T)", err)
	}
	checkPending := func(app *sdk.Sidecar) *sdk.SidecarApprovalItem {
		t.Helper()
		items := pendingFor(app)
		at := slices.IndexFunc(items, func(item *sdk.SidecarApprovalItem) bool {
			return item.SidecarId.String() == guestId.SidecarId.String()
		})
		if len(items) != 2 || at < 0 || !slices.Equal(asked(), waiting) {
			t.Fatalf("the app lists %d decisions, want the matched VM's and the other device's, as before: %q", len(items), asked())
		}
		item := items[at]
		if item.ApprovalId == nil || item.ApprovalId.String() != id.String() ||
			item.SidecarId.String() != guestId.SidecarId.String() || item.SafetyNumber != guestNumber ||
			item.MemberId == nil || item.MemberId.String() != network.MemberId().String() ||
			item.Decisions == nil || !item.Decisions.Contains(sdk.SidecarDecisionApprove) {
			t.Fatal("the app did not show a confirmable decision with the exact matched identity and safety number")
		}
		return item
	}
	checkPending(phone.app)
	unchanged()

	reopen := func() {
		t.Helper()
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		phone.app = openUserSdkApp(t, phone)
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
		phoneCore = phone.app.Core()
		phoneConfig, err = phoneCore.ConfigFollower().WaitStanding(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if now := phone.app.GetSidecarId(); now == nil || now.String() != phoneId.SidecarId.String() {
			t.Fatal("the restarted app did not retain the enrolled phone identity")
		}
	}
	reopen()
	checkPending(phone.app)
	if openedAgain, err := propose(correct); err != nil || openedAgain != id {
		t.Fatalf("the app reopened a different approval (error type %T)", err)
	}
	item := checkPending(phone.app)
	unchanged()
	approvals := phone.app.GetApprovals()
	s12SdkResult(ctx, t, "decide on the serial-matched VM", func(callback sdk.SidecarResultCallback) {
		decideShownApproval(approvals, item, decision, callback)
	})
	// The decision was about the machine alone: the other device still waits for its own.
	onlyOther := func() bool {
		t.Helper()
		items := pendingFor(phone.app)
		return len(items) == 1 && items[0].SidecarId.String() == different.SidecarId.String()
	}
	if decision == sdk.SidecarDecisionDeny {
		checkDenied := func() {
			t.Helper()
			if reopened, err := propose(correct); reopened != (sidecar.Id{}) ||
				!errors.Is(err, sidecar.ErrCloudIndexerAdmissionDenied) || !onlyOther() {
				t.Fatalf("the identical matched VM returned a new approval after denial (error type %T)", err)
			}
			unchanged()
		}
		checkDenied()
		reopen()
		checkDenied()
		t.Log("The SDK app kept the explicit denial terminal after an identical serial replay and app reopen.")
		return
	}
	if _, err := guestCore.ConfigFollower().WaitStanding(ctx); err != nil || !guestCore.Admitted() || replica.Evs() == nil {
		t.Fatalf("the confirmed VM did not gain ordinary member access (error type %T)", err)
	}
	if err := phoneConfig.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	laptopState := witness()
	want := append(slices.Clone(initialIds), guestId.SidecarId)
	slices.SortFunc(want, sidecar.Id.Cmp)
	var exactDigest []byte
	for _, state := range []*sidecar.ConfigState{laptopState, phoneConfig.State()} {
		got := state.SidecarIds()
		slices.SortFunc(got, sidecar.Id.Cmp)
		row := state.SidecarRow(guestId.SidecarId)
		if !slices.Equal(got, want) || row == nil || len(row.GetAdmissionSha256()) != sha256.Size ||
			!worldAdmissionKeyEqual(state.IdentityKey(guestId.SidecarId), guestId.IdentityPublicKey) ||
			!bytes.Equal(row.GetMemberId(), network.MemberId().Bytes()) ||
			len(row.GetAdmissionSigners()) != 1 || !bytes.Equal(row.GetAdmissionSigners()[0], phoneId.SidecarId.Bytes()) {
			t.Fatal("an independent config reader did not verify exactly the intended admission and the phone's signature")
		}
		if exactDigest != nil && !bytes.Equal(exactDigest, row.GetAdmissionSha256()) {
			t.Fatal("the phone and laptop verified different signed admissions")
		}
		exactDigest = row.GetAdmissionSha256()
	}
	live := false
	if devices := approvals.GetDevices(); devices != nil {
		for i := range devices.Len() {
			device := devices.Get(i)
			if device.SidecarId != nil && device.SidecarId.String() == guestId.SidecarId.String() {
				live = device.State == sdk.SidecarDeviceLive
			}
		}
	}
	if !live || lookedUp.Load() < 4 {
		t.Fatalf("the SDK did not show the VM live with the expected genuine binding lookups (lookups %d)", lookedUp.Load())
	}
	if !onlyOther() || decoy.Admitted() || laptopState.SidecarRow(different.SidecarId) != nil {
		t.Fatal("the yes for the machine settled the other device's request too")
	}
	// A request that is open for the same device and key on other terms is not the machine's, though the serial fits: api
	// has yet to name this device, so the phone holds only what it was asked for here.
	namesTwo.Store(true)
	defer namesTwo.Store(false)
	others, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	limited := others[0].Sidecar()
	if err := limited.TrustFirstUse(anchor.GenesisSha256); err != nil {
		t.Fatal(err)
	}
	limitedId := limited.Identity()
	limitedNumber, err := limited.SafetyNumber()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := phoneCore.OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: limitedId.SidecarId, MemberId: network.MemberId(), IdentityPublicKey: limitedId.IdentityPublicKey,
		Capabilities: uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY),
	}); err != nil {
		t.Fatal("could not seed an existing ordinary decision with different terms")
	}
	before := asked()
	conflicting, err := propose(cloudIndexerFixtureSerial{SidecarId: limitedId.SidecarId, SafetyNumber: limitedNumber})
	if conflicting != (sidecar.Id{}) || !errors.Is(err, sidecar.ErrSidecarApprovalAuthority) || len(before) != 2 || !slices.Equal(asked(), before) ||
		limited.Admitted() || witness().SidecarRow(limitedId.SidecarId) != nil {
		t.Fatalf("the cloud workflow reused another pending decision's terms (error type %T)", err)
	}
	t.Log("The native SDK app reopened the one serial-matched decision and both devices verified its exact signed admission.")
}

// A core answer whose waiting devices are only those named, as api gives it before a newer device is bound.
func enc5NamesOnly(reply *http.Response, named []string) (*http.Response, error) {
	defer reply.Body.Close()
	answer := map[string]json.RawMessage{}
	if err := json.NewDecoder(reply.Body).Decode(&answer); err != nil {
		return nil, err
	}
	if rows, ok := answer["member_devices"]; ok {
		var devices []*controller.SidecarSyncCoreDeviceResult
		if err := json.Unmarshal(rows, &devices); err != nil {
			return nil, err
		}
		devices = slices.DeleteFunc(devices, func(device *controller.SidecarSyncCoreDeviceResult) bool {
			return !slices.Contains(named, device.SidecarId.String())
		})
		kept, err := json.Marshal(devices)
		if err != nil {
			return nil, err
		}
		answer["member_devices"] = kept
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	trimmed := *reply
	trimmed.Header = reply.Header.Clone()
	trimmed.Header.Set("Content-Length", strconv.Itoa(len(encoded)))
	trimmed.ContentLength = int64(len(encoded))
	trimmed.Body = io.NopCloser(bytes.NewReader(encoded))
	return &trimmed, nil
}
