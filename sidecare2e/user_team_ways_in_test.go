//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-3's ways into a team as Ben, an Admin, meets them on his own devices: keys he makes on his phone's Team screen,
// a phone, two managed laptops and a server that wait on his phone, a laptop nobody manages that carries a copy of the
// management profile, and an enclave he sponsors.
//
// The addresses a role's range gives its devices are in user_team_own_role_test.go; here a device's address is held to
// the team's block and to its services' /24. What a pre-approved key admits by itself, and when it no longer does, is in
// user_team_enrollment_test.go.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Every device that asks waits on Ben's phone, which shows the safety number the device shows. He admits the first by
// itself and three more at one go, and declines the laptop that carries a copied profile, which then holds nothing.
func TestE2eUserTeam3EveryWayInWaitsForBen(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-3", 2, "")
	closing := newCaseClose(t, "TEAM-3", nil)
	closing.leaveOut("the case enrolls devices and moves no file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads who signed each admission in the network's own log", sidecartest.CaseCheckRecord)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: the case makes keys, enrolls devices and answers them"
	e2eTestEnv().Run(t, func(t testing.TB) {
		variant := DefaultUserVariantSettings(userVariantHosted)
		variant.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		variant.Configure = append(variant.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		base := newUserVariantBase(t, variant)
		world := base.World
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "managed-team", 1, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create the team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		ben, invite := userTeam3Admin(ctx, t, world, team, ana)
		defer invite.invite.Erase()
		desks, err := team.AddMemberDevices(ctx, ben, invite, 1)
		if err != nil {
			t.Fatal(err)
		}
		phone, closePhone := openUserDecTeamPhone(ctx, t, world, strings.TrimPrefix(ben.Root, "Bearer "))
		defer closePhone()
		// Ben's own first device admits his phone, so the phone speaks for him from then on
		userFindAdmitPhone(ctx, t, desks[0], phone.app)
		phoneId := phone.app.Core().Identity().SidecarId

		// 1. He makes the keys on his phone. Each is shown in that one answer.
		keys := map[string]model.CreateAuthKeyResult{}
		for _, each := range []struct {
			name string
			uses int
		}{{"the QR code", 1}, {"the management profile", 3}, {"the server's key", 1}} {
			keys[each.name] = userTeam3KeyInTheApp(t, phone.app, each.uses)
			userTeam3AssertKeyView(ctx, t, world, ben, keys[each.name], 0, false)
		}
		phone.app.Team().Refresh()
		if shown, err := phone.app.Team().State(); err != nil {
			t.Error(err)
		} else {
			for name, key := range keys {
				if _, secret, _ := strings.Cut(strings.TrimPrefix(key.AuthKey, "ur-authkey-"), "-"); secret == "" || strings.Contains(shown, secret) {
					t.Errorf("Ben's Team screen still shows %s", name)
				}
			}
		}

		anchor, err := ana.Sidecar().Anchor()
		if err != nil {
			t.Fatal(err)
		}
		pin := ana.Follower().Client().Pin()
		enrollAnchor := &sidecar.SidecarEnrollAnchor{GenesisSha256: anchor.GenesisSha256, HeadVersion: pin.GetVersion(), HeadChain: pin.GetChain()}
		waiting := map[string]*sidecart3.T3Sidecar{
			"the new phone":         userTeam3Enroll(ctx, t, world, team, "new-phone", keys["the QR code"].AuthKey, enrollAnchor),
			"the first laptop":      userTeam3Enroll(ctx, t, world, team, "managed-laptop-one", keys["the management profile"].AuthKey, enrollAnchor),
			"the second laptop":     userTeam3Enroll(ctx, t, world, team, "managed-laptop-two", keys["the management profile"].AuthKey, enrollAnchor),
			"the unmanaged machine": userTeam3Enroll(ctx, t, world, team, "unmanaged-machine", keys["the management profile"].AuthKey, enrollAnchor),
		}
		// the server is a stock ur, whose administrator pastes the key at its shell
		handles := *base
		handles.Network, handles.Credential = team.T3Network, strings.TrimPrefix(ben.Root, "Bearer ")
		rack := handles.NewNative(ctx, t, "server")
		userRecoveryWait(ctx, t, "ur connect --token on the server", func() (bool, error) {
			words, err := rack.run(ctx, "connect", "--token="+keys["the server's key"].AuthKey)
			if err != nil && strings.Contains(words, "keychain locked") {
				// the new profile's daemon has not seen its keychain open yet, and sent nothing
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("%w\n%s", err, words)
			}
			return true, nil
		})
		rack.Binding = readUserStartSelectionBinding(ctx, t, rack.s5NativeUr, team.NetworkId, "the team")

		// 2. Ben's phone lists each device that waits. Nothing in the team changes before he answers.
		numbers := map[string]string{}
		for name, device := range waiting {
			numbers[name] = awaitUserTeam3Device(ctx, t, phone.app, device.Sidecar().Identity().SidecarId)
			shown, err := device.Sidecar().SafetyNumber()
			if err != nil || shown != numbers[name] {
				t.Fatalf("%s shows the safety number %q, %v, and Ben's phone %q", name, shown, err, numbers[name])
			}
			closing.Screens().Showed("ben's phone", "the number of "+name, numbers[name])
			closing.Screens().Says("ben's phone", "the number of "+name, shown)
		}
		numbers["the server"] = awaitUserTeam3Device(ctx, t, phone.app, rack.Binding.SidecarId)
		observer := ana.Follower().Client()
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		for name, device := range waiting {
			if device.Sidecar().Admitted() || observer.State().SidecarRow(device.Sidecar().Identity().SidecarId) != nil {
				t.Errorf("%s is in the team before Ben answered", name)
			}
		}

		// 3. One by itself, then the managed laptops and the server together, and no for the copied profile.
		person := newCasePerson(closing, "ben", nil)
		card := func(name string) *casePersonCard {
			return &casePersonCard{Kind: sdk.SidecarApprovalKindAdmission, Reads: []string{numbers[name]}}
		}
		// A chaos run loses api's answer to the first yes, or to one of the three after it. His phone tells him that it is
		// signed and goes again, and each device is let in once.
		first := userLostStatement(phone.app.Core().Identity().ClientId)
		one := qualification.disturb(t, world, first)
		person.approve(ctx, t, "ben's phone", phone.app, card("the new phone"))
		one()
		together := []string{"the first laptop", "the second laptop", "the server"}
		second := first
		second.Nth = 2
		among := qualification.disturb(t, world, second)
		answers := make(chan error, len(together))
		for _, name := range together {
			go func() {
				_, err := person.decide(ctx, "ben's phone", phone.app, card(name), sdk.SidecarDecisionApprove)
				if err != nil {
					err = fmt.Errorf("%s: %w", name, err)
				}
				answers <- err
			}()
		}
		for range together {
			if err := <-answers; err != nil {
				t.Errorf("Ben admits several at one go: %v", err)
			}
		}
		among()
		if told := person.heard(); len(told) != qualification.wantFaults() || slices.ContainsFunc(told, func(words string) bool { return !strings.Contains(words, "its post goes again until it lands") }) {
			t.Errorf("Ben's phone tells him %q of his four answers, and api lost %d", told, qualification.wantFaults())
		}
		userPostAgain(ctx, t, phone.app.Core())
		person.decline(ctx, t, "ben's phone", phone.app, card("the unmanaged machine"))
		if t.Failed() {
			t.FailNow()
		}

		// 4. Each admitted device stands on Ben's phone's signature, with an address of its own.
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		admitted := []*sidecart3.T3Sidecar{waiting["the new phone"], waiting["the first laptop"], waiting["the second laptop"]}
		for _, device := range admitted {
			userTeam3ObserveAdmission(ctx, t, observer, device, phoneId, ben.MemberId, sidecar.Id{})
		}
		serverRow := observer.State().SidecarRow(rack.Binding.SidecarId)
		if serverRow == nil || serverRow.GetRevokedAt() != 0 || len(serverRow.GetAdmissionSigners()) != 1 || !slices.Equal(serverRow.GetAdmissionSigners()[0], phoneId.Bytes()) {
			t.Fatalf("the server's admission does not carry Ben's phone's signature: %v", serverRow)
		}
		rack.AwaitConfig(ctx, t, serverRow.GetAdmittedAt())
		userTeam3Addresses(ctx, t, ana, admitted...)
		userTeam3ServerAddress(ctx, t, closing, rack)
		if words := rack.Terminal(ctx, t, "admin", "delegations").Finish(); !strings.Contains(words, "no Delegation") {
			t.Errorf("ur admin delegations in a team that delegated nothing: %q", words)
		}

		// 5. The unmanaged machine keeps a client that reaches nothing, and the spent profile and QR code enroll nobody.
		userTeam3HoldsNothing(ctx, t, world, observer, waiting["the unmanaged machine"])
		userTeam3AssertKeyView(ctx, t, world, ben, keys["the management profile"], 3, false)
		userTeam3AssertKeyView(ctx, t, world, ben, keys["the server's key"], 1, false)
		userTeam3RefusedEnrollment(ctx, t, world, team, "spent-profile", keys["the management profile"].AuthKey)
		userTeam3RefusedEnrollment(ctx, t, world, team, "spent-qr", keys["the QR code"].AuthKey)

		closing.leaveOut("each key's uses and each admission are read where they land", sidecartest.CaseCheckOnce)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: observer,
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "Ana's laptop", desks[0].Sidecar().Identity().SidecarId: "Ben's desk", phoneId: "Ben's phone",
				admitted[0].Sidecar().Identity().SidecarId: "the new phone", admitted[1].Sidecar().Identity().SidecarId: "the first laptop",
				admitted[2].Sidecar().Identity().SidecarId: "the second laptop", rack.Binding.SidecarId: "the server",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: []string{
				"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "admin_set by Ana's laptop",
				"sidecar_admit by Ana's laptop", "sidecar_admit by Ben's desk",
				"sidecar_admit by Ben's phone", "sidecar_admit by Ben's phone", "sidecar_admit by Ben's phone", "sidecar_admit by Ben's phone",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// A key Ben makes on his phone's Team screen, as its one answer shows it.
func userTeam3KeyInTheApp(t testing.TB, app *sdk.Sidecar, uses int) model.CreateAuthKeyResult {
	t.Helper()
	answer, err := app.Team().CreateAuthKey(fmt.Sprintf(`{"duration_seconds":600,"max_uses":%d}`, uses))
	made := userDecTeamAct(t, "Ben's new key", answer, err)
	keyId, idErr := server.ParseId(made.AuthKeyId)
	if !made.Ok || made.AuthKey == "" || idErr != nil {
		t.Fatalf("the app made no key: code %q, %s, %v", made.Code, made.Message, idErr)
	}
	return model.CreateAuthKeyResult{AuthKeyId: &keyId, AuthKey: made.AuthKey}
}

// The safety number a member's app shows for a device that waits to be let in. The app lists the device by itself, once
// api names it among the member's.
func awaitUserTeam3Device(ctx context.Context, t testing.TB, app *sdk.Sidecar, sidecarId sidecar.Id) string {
	t.Helper()
	number := ""
	userRecoveryWait(ctx, t, "the waiting device "+sidecarId.String()+" on the member's phone", func() (bool, error) {
		pending := app.GetApprovals().GetPending()
		if pending == nil {
			return false, nil
		}
		for index := range pending.Len() {
			if item := pending.Get(index); item.Kind == sdk.SidecarApprovalKindAdmission && item.SidecarId != nil && item.SidecarId.String() == sidecarId.String() {
				number = item.SafetyNumber
			}
		}
		return number != "", nil
	})
	return number
}

// `ur tun ip` on the server: its administrator may not take an address of the team's services, and takes one beside them.
func userTeam3ServerAddress(ctx context.Context, t testing.TB, closing *caseClose, rack *userVariantNative) {
	t.Helper()
	words, err := rack.run(ctx, "tun", "ip")
	if err != nil {
		t.Fatalf("ur tun ip: %v\n%s", err, words)
	}
	line := regexp.MustCompile(`(?m)^block\s+(\S+)$`).FindStringSubmatch(words)
	if line == nil {
		t.Fatalf("ur tun ip names no block:\n%s", words)
	}
	block, err := netip.ParsePrefix(line[1])
	if err != nil {
		t.Fatal(err)
	}
	first := block.Masked().Addr().As4()
	service, own := first, first
	service[3], own[2], own[3] = 53, own[2]+1, 7
	if words, err := rack.run(ctx, "tun", "ip", netip.AddrFrom4(service).String()); err == nil {
		t.Errorf("the server took an address of the team's services:\n%s", words)
	} else if !strings.Contains(words+err.Error(), "holds the network's services") {
		t.Errorf("ur tun ip refused an address of the team's services without saying so: %v\n%s", err, words)
	}
	address := netip.AddrFrom4(own).String()
	if words, err := rack.run(ctx, "tun", "ip", address); err != nil || !strings.Contains(words, address) {
		t.Fatalf("the server claims %s: %v\n%s", address, err, words)
	}
	userRecoveryWait(ctx, t, "the server's own address", func() (bool, error) {
		words, err := rack.run(ctx, "tun", "ip")
		if err != nil {
			return false, err
		}
		shown := regexp.MustCompile(`(?m)^address\s+(\S+)$`).FindStringSubmatch(words)
		if shown == nil || shown[1] != address {
			return false, nil
		}
		closing.Screens().Showed("the server", "ur tun ip", words)
		closing.Screens().Says("the server", "ur tun ip", address)
		return true, nil
	})
}

// A device Ben declined has no row in the team, opens no files, and gets no scope of the team's config.
func userTeam3HoldsNothing(ctx context.Context, t testing.TB, world *World, observer *sidecar.ConfigClient, device *sidecart3.T3Sidecar) {
	t.Helper()
	core := device.Sidecar()
	state := observer.State()
	if core.Admitted() || state.SidecarRow(core.Identity().SidecarId) != nil {
		t.Errorf("%s is in the team Ben kept it out of", device.Name)
	}
	if replica, err := core.OpenMemberReplica(ctx); err != nil || replica == nil || replica.Evs() != nil {
		t.Errorf("%s opens the team's files: %v", device.Name, err)
	}
	config, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	scope := "repo:" + config.String() + ":r"
	for _, block := range []string{WorldBlockEvs, WorldBlockGkm} {
		if _, granted, err := core.GrantedServiceToken(ctx, world.T3().Api().ServiceOrigin(block), []string{scope}); err == nil && slices.Contains(granted, scope) {
			t.Errorf("%s holds %s's scope of the team's config", device.Name, block)
		}
	}
}

// An enclave Ben launches from his laptop once he read its provider's disclosure and approved it on his phone joins the
// team as a device of his own: admitted by his laptop's signature, on his account, with none of his authority, at an
// address beside the services'.
func TestE2eUserTeam3EnclaveJoinsUnderBen(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-3", 2, computeBudgetChildEnv)
	// the child has the world, and the parent nothing to close
	if os.Getenv(computeBudgetChildEnv) == strconv.Itoa(os.Getppid()) {
		closing := newCaseClose(t, "TEAM-3", nil)
		closing.settings.Privacy.NoCanaryReason = "nobody writes anything: no agent runs in the enclave"
		closing.leaveOut("the case launches one enclave, whose cost ENC-1 reads", sidecartest.CaseCheckMoney)
		closing.leaveOut("the case reads who signed the admission in the network's own log", sidecartest.CaseCheckRecord)
		closing.leaveOut("Ben launches from his laptop's core, and ENC-1 reads the enclave's screens", sidecartest.CaseCheckScreen)
	}
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "managed-team", 1, nil
		// the rules a network starts with
		settings.Grants = []string{
			`{"src": ["autogroup:member", "autogroup:untagged"], "dst": ["*"], "allow": ["*"]}`,
			`{"src": ["autogroup:member"], "dst": ["evs:*"], "allow": ["write", "admin"]}`,
			`{"src": ["autogroup:member"], "dst": ["compute:search"], "allow": ["query"]}`,
			`{"src": ["autogroup:member"], "dst": ["compute:enclave"], "allow": ["create"]}`,
		}
		settings.SidecarLimits["config_bases_per_min"] = 6000
		settings.OwnerDeviceSettings = world.configureEnclaveDevice
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		ana := team.Owner.Devices()[0]
		ben, invite := userTeam3Admin(ctx, t, world.World, team, ana)
		defer invite.invite.Erase()
		devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: ben.Root, MemberId: ben.MemberId, Count: 2, Name: "ben", Settings: world.configureEnclaveDevice})
		if err != nil {
			t.Fatal(err)
		}
		if err := team.AdmitMemberDevices(ctx, ben, invite, devices); err != nil {
			t.Fatal(err)
		}
		laptop := newUserTeam3Sponsor(ctx, world, team, devices)

		// the provider's disclosure comes first, on the laptop Ben launches from
		spec := laptop.newSpec("ben-bench")
		if _, err := laptop.launch(ctx, spec); !errors.Is(err, sidecar.ErrDisclosureRequired) {
			t.Fatalf("a launch before the provider's disclosure: %v", err)
		}
		laptop.acknowledge(ctx)
		// api's answer to the admission Ben's laptop signs is lost: it posts the same one again, and one enclave joins by it
		admitting := qualification.disturb(t, world.World, userLostStatement(devices[0].Sidecar().Identity().ClientId))
		target := laptop.mustLaunch(ctx, spec)
		admitting()
		userPostAgain(ctx, t, devices[0].Sidecar())

		observer := ana.Follower().Client()
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		state := observer.State()
		row := state.SidecarRow(target.SidecarId)
		admission, ok := sidecar.ConfigRowEnclaveAdmission(row)
		laptopId := devices[0].Sidecar().Identity().SidecarId
		if !ok || admission.MemberId != ben.MemberId || len(row.GetAdmissionSigners()) != 1 || !slices.Equal(row.GetAdmissionSigners()[0], laptopId.Bytes()) {
			t.Fatalf("Ana reads the enclave's admission as %+v", row)
		}
		acl, err := state.Acl()
		if err != nil {
			t.Fatal(err)
		}
		if !acl.ConfigSigner(laptopId, ben.MemberId) || acl.ConfigSigner(target.SidecarId, ben.MemberId) {
			t.Error("the enclave holds the authority of its sponsor's devices")
		}
		// it took its own address as it started, and Ana gives Ben's laptop another
		userTeam3AssignAddresses(ctx, t, ana, laptopId)
		requireUserTeam3DeviceAddress(ctx, t, ana, laptopId, target.SidecarId)
		clients, err := worldNetworkActiveClientIds(ctx, team.NetworkId)
		if err != nil || len(clients) != 4 {
			t.Errorf("the team has %d clients, want Ana's, Ben's two and the enclave's: %v", len(clients), err)
		}

		// leaving ends it as any device of Ben's: Ana's signed removal of him takes the enclave with his devices
		qualification.removeMember(ctx, t, world.World, team, team.Owner, ana, ben)
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if observer.State().SidecarRow(target.SidecarId).GetRevokedAt() == 0 {
			t.Error("the enclave outlived its sponsor's membership")
		}

		closing := caseCloseRunning.Load()
		const admitted = "enclave Ben's laptop admitted"
		closing.Effects().Did(admitted, target.SidecarId.String())
		closing.Effects().Read(admitted, func(context.Context) (enclaves []string, err error) {
			state := observer.State()
			for _, sidecarId := range state.SidecarIds() {
				row := state.SidecarRow(sidecarId)
				if _, ok := sidecar.ConfigRowEnclaveAdmission(row); ok && slices.ContainsFunc(row.GetAdmissionSigners(), func(signer []byte) bool { return slices.Equal(signer, laptopId.Bytes()) }) {
					enclaves = append(enclaves, sidecarId.String())
				}
			}
			return enclaves, nil
		})
		// the enclave enrolled by a key api made for it, which stands in the answer that made it and the request that spent it
		capture := world.T3().Net().Capture()
		if err := errors.Join(
			capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api response body"),
			capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api request body"),
			closing.expectRemovedAuthKeys(1, "the enclave's spent key, which Ben's launch made, went with his membership"),
		); err != nil {
			t.Fatal(err)
		}
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Ben's two devices as an enclave's sponsor: the laptop launches and the phone decides.
func newUserTeam3Sponsor(ctx context.Context, world *computeEnclaveWorld, team *WorldTeam, devices []*sidecart3.T3Device) *enclaveSponsor {
	world.t.Helper()
	networkId := sidecar.Id(team.NetworkId)
	world.paidLot(ctx, networkId, 20*computeLedgerCredit)
	last := devices[len(devices)-1]
	world.awaitApiProjection(ctx, last)
	callers, standings := func() (*sidecar.AclGateCache, *model.NetworkAbuseGate) {
		world.brokerLock.Lock()
		defer world.brokerLock.Unlock()
		return world.callers, world.standings
	}()
	world.awaitProjection(ctx, "broker", callers, last)
	world.awaitStanding(ctx, standings, networkId)
	approval := newComputeBudgetApproval(ctx, world.computeLedgerWorld, &WorldNetwork{T3Network: team.T3Network, Clients: devices})
	return world.newSponsor(ctx, approval.requester, approval.approver, approval.records[0], approval.records[1], approval.gate)
}

// The admin's laptop reads an address of the team's devices for each of ids, no two the same, from the signed log.
func requireUserTeam3DeviceAddress(ctx context.Context, t testing.TB, admin *sidecart3.T3Device, ids ...sidecar.Id) {
	t.Helper()
	follower := admin.Follower()
	held := map[uint32]sidecar.Id{}
	userRecoveryWait(ctx, t, "the devices' addresses in the team's log", func() (bool, error) {
		state, head, _, err := follower.Client().ReadMemberView(ctx)
		if err != nil {
			return false, err
		}
		rows, err := sidecar.NewBridgeLedgerHeadRows(head, nil)
		if err != nil {
			return false, err
		}
		ledger, err := sidecar.OpenBridgeLedger(rows, &sidecar.BridgeLedgerReader{State: state, RepoKeyAt: follower.RepoKeyAt})
		if err != nil {
			return false, err
		}
		clear(held)
		for _, id := range ids {
			address := ledger.Address(id)
			if address == nil {
				return false, nil
			}
			held[address.HostBits] = id
		}
		return true, nil
	})
	if len(held) != len(ids) {
		t.Errorf("%d devices share %d addresses", len(ids), len(held))
	}
	for bits, id := range held {
		// the block's lower half is the devices', and its first /24 the services'
		if bits < 1<<8 || 1<<15 <= bits {
			t.Errorf("%s holds the address %d.%d of the block, which is no device's", id, bits>>8, bits&0xff)
		}
	}
}
