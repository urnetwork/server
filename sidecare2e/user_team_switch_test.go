//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-1 once the invitation is taken: Ben has a network of his own on his phone, joins Ana's team from it and opens the
// team there, then goes back and forth. What becomes of his own network, its device and its files is §7.5's switch.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A phone signed in to one network at a time. As the app has it, each network has an instance and a state of its own
// beside the phone's one key store, and the phone keeps the person's sign-in beside its device's client.
type userTeam1Handset struct {
	world    *World
	keys     *s12SdkKeyStore
	stateDir string
	store    *sdk.AsyncLocalState

	// the network it is signed in to now
	phone *userSdkPhone
	root  string
}

func newUserTeam1Handset(t testing.TB, world *World) *userTeam1Handset {
	t.Helper()
	return &userTeam1Handset{
		world: world, keys: &s12SdkKeyStore{values: map[string]string{}}, stateDir: t.TempDir(), store: sdk.NewAsyncLocalState(t.TempDir()),
	}
}

func (self *userTeam1Handset) close(t testing.TB) {
	t.Helper()
	self.end(t)
	self.store.Close()
}

// Ends the app of the network it is in.
func (self *userTeam1Handset) end(t testing.TB) {
	t.Helper()
	if self.phone != nil {
		self.phone.close(t)
		self.phone.space.Close()
		self.phone = nil
	}
}

// Signs in to a network with root. The sign-in's device is a new client of it, under which the app enrolls the network's
// Sidecar by itself, as it does at the first sign-in.
func (self *userTeam1Handset) signIn(ctx context.Context, t testing.TB, networkId server.Id, root string) *sidecar.SidecarIdentity {
	t.Helper()
	self.root = strings.TrimPrefix(root, "Bearer ")
	if err := self.store.GetLocalState().SetByJwt(self.root); err != nil {
		t.Fatal(err)
	}
	space := newUserStart5EntryPhoneSpace(t, self.world)
	space.GetApi().SetByJwt(self.root)
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.Instance = strings.ReplaceAll(networkId.String(), "-", "")
	settings.StateDir = filepath.Join(self.stateDir, settings.Instance)
	if err := os.MkdirAll(settings.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settings.Components.Add(sdk.SidecarComponentEvs)
	self.phone = &userSdkPhone{
		device: signInUserSdkDevice(ctx, t, space, self.root), space: space, settings: settings, keyStore: self.keys,
		root: self.root,
	}
	space.GetApi().SetNetworkCredentialStore(self.store.GetLocalState())
	self.phone.app = openUserSdkApp(t, self.phone)
	self.phone.app.Team().SetApi(space.GetApi())
	s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { self.phone.app.Unlock("", callback) })
	enrollUserSdkPhone(ctx, t, self.phone)
	return self.phone.app.Core().Identity()
}

// The account's sign-out, as the app does it before it opens another network: the Sidecar closes with its state kept, and
// api removes the device's client, and with it the Sidecar's, and ends the session.
func (self *userTeam1Handset) signOut(ctx context.Context, t testing.TB) {
	t.Helper()
	phone := self.phone
	clientIds := []server.Id{server.Id(phone.device.GetClientId().Bytes()), server.Id(phone.app.Core().Identity().ClientId)}
	if err := phone.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("the sign-out closes the app's Sidecar: %v", err)
	}
	phone.app = nil
	callback, answers := connect.NewBlockingApiCallback[*sdk.SessionSignOutResult](ctx)
	phone.space.GetApi().SignOut(callback)
	select {
	case answer := <-answers:
		if answer.Error != nil || answer.Result == nil || !answer.Result.CredentialCleared {
			t.Fatalf("the sign-out answered %+v, %v", answer.Result, answer.Error)
		}
		if !answer.Result.ClientRemoved {
			// the app gives api a second for it and signs out all the same: a client left so is reaped in the end
			claims, err := connect.ParseByJwtUnverified(self.root)
			if err != nil {
				t.Fatal(err)
			}
			credential := session.NewByJwt(server.Id(claims.NetworkId), server.Id(claims.UserId), claims.NetworkName, false, false)
			removed, err := model.RemoveNetworkClient(&model.RemoveNetworkClientArgs{ClientId: clientIds[0]}, session.Testing_CreateClientSession(ctx, credential))
			if err != nil || removed.Error != nil {
				t.Fatalf("the signed-out phone's client is reaped: %+v, %v", removed, err)
			}
		}
	case <-ctx.Done():
		t.Fatalf("the sign-out did not answer: %v", ctx.Err())
	}
	for _, clientId := range clientIds {
		if model.GetNetworkClient(ctx, clientId) != nil {
			t.Errorf("client %s of the network the phone signed out of is still there", clientId)
		}
	}
	self.end(t)
}

// What the person does on Switch network: the app gets the other network's sign-in while it still has this one, signs
// out, and signs in with it.
func (self *userTeam1Handset) open(ctx context.Context, t testing.TB, networkId server.Id) *sidecar.SidecarIdentity {
	t.Helper()
	networks, err := self.phone.app.Team().Networks()
	if err != nil || !strings.Contains(networks, networkId.String()) {
		t.Fatalf("the phone's networks leave out %s: %s, %v", networkId, networks, err)
	}
	answer, err := self.phone.app.Team().SwitchNetwork(`{"network_id":"` + networkId.String() + `"}`)
	switched := &userTeam1Accepted{}
	if err != nil || json.Unmarshal([]byte(answer), switched) != nil || !switched.Ok || switched.ByJwt == "" || switched.NetworkId != networkId {
		t.Fatalf("the phone asks to open %s: ok %t, %s, %v", networkId, switched.Ok, switched.Message, err)
	}
	self.signOut(ctx, t)
	return self.signIn(ctx, t, networkId, switched.ByJwt)
}

// The network the phone is in stands, and the phone is in it with nobody asked: the device it was there, under the client
// of its new sign-in.
func (self *userTeam1Handset) requireSameDevice(ctx context.Context, t testing.TB, network string, before *sidecar.SidecarIdentity, devices int) {
	t.Helper()
	after := self.phone.app.Core().Identity()
	if after == nil || after.SidecarId != before.SidecarId || !bytes.Equal(after.IdentityPublicKey, before.IdentityPublicKey) {
		t.Fatalf("the phone came back to %s as another device: %+v, not %+v", network, after, before)
	}
	if after.ClientId == before.ClientId || after.Generation <= before.Generation {
		t.Errorf("the phone came back to %s on the client its sign-out removed: %+v", network, after)
	}
	config, err := self.phone.app.Core().ConfigFollower().WaitStanding(ctx)
	if err != nil {
		t.Fatalf("%s stands again: %v", network, err)
	}
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	if sidecarIds := config.State().SidecarIds(); len(sidecarIds) != devices || !slices.Contains(sidecarIds, before.SidecarId) {
		t.Errorf("%s has devices %s once the phone is back, want %d with %s", network, sidecarIds, devices, before.SidecarId)
	}
	if admission := readUserTeam1Admission(t, self.phone.app); !admission.Admitted || admission.Waiting || admission.SafetyNumber != "" {
		t.Errorf("the phone waits to be let in to %s again: %+v", network, admission)
	}
}

// A person's own network stays theirs when their phone opens a team, and the other way round: neither loses the device or
// a file, and coming back asks nobody.
func TestE2eUserTeam1SwitchesBack(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-1", 1, "")
	closing := newCaseClose(t, "TEAM-1", nil)
	closing.leaveOut("the case enrolls one phone and writes one small file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each admission in the networks' own logs", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
			settings.CaseClose = closing
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 6*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "ana-studio", 1, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create Ana's team", err, nil)
		}
		laptop := team.Owner.Devices()[0]

		// Ben's own network, on a plan, with the phone its first device and a note there.
		ben, err := world.NewPerson(ctx, "ben")
		if err != nil {
			t.Fatal(err)
		}
		// api enrolls Sidecars only in the networks it is told of (§7.4's preview), and this one the world did not make
		if _, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
			Name: "ben-home", NetworkId: ben.PersonalNetworkId, OwnerUserId: ben.UserId,
			OwnerMemberId: sidecar.Id(ben.UserId), Root: ben.PersonalRoot,
		}); err != nil {
			t.Fatal(err)
		}
		if err := worldNameHostedStore(ctx, ben.PersonalNetworkId, true); err != nil {
			t.Fatal(err)
		}
		handset := newUserTeam1Handset(t, world)
		defer handset.close(t)
		handset.signIn(ctx, t, ben.PersonalNetworkId, ben.PersonalRoot)
		// an app starts a network only as its person asks for it on the set-up page (owner decision 1148)
		(&userVariantWorld{Space: handset.phone.space, Credential: handset.root}).standAppOn(ctx, t, handset.phone, sidecar.StorageModeHosted)
		own := handset.phone.app.Core().Identity()
		const note = "the ladder is at Rosa's"
		repo, err := sdk.ParseId(userVariantResult(ctx, t, "make Ben's notes", func(callback sdk.SidecarResultCallback) {
			handset.phone.app.GetEvs().CreateRepo("general", "Ben's notes", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		// Ben's notes as the app he has open now reads them
		notes := func() *userDecPhone {
			return &userDecPhone{userSdkPhone: handset.phone, repoId: sidecar.Id(repo.Bytes()), note: note, sidecarId: own.SidecarId}
		}
		notes().write(ctx, t)
		notes().read(ctx, t)
		closing.Plant(closing.currentCapture(), "Ben's note", note)

		// He takes Ana's invitation there. Until he opens the team nothing changes, and the phone keeps the link.
		invite := issueUserTeam1Invite(ctx, t, world, team, laptop, ben, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		bearer, secret, _ := strings.Cut(invite.Link, "#")
		closing.Plant(closing.currentCapture(), "the invitation's half after the #", secret)
		closing.Screens().Showed("Ben's phone", "the invitation", invite.Link)
		closing.Screens().Says("Ben's phone", "the invitation", bearer)
		accepted := acceptUserTeam1Link(t, handset.phone.app, invite.Link)
		if !accepted.Ok || !accepted.InviteKept || accepted.NetworkId != team.NetworkId {
			t.Fatalf("Ben accepts: ok %t, %s, kept %t", accepted.Ok, accepted.Message, accepted.InviteKept)
		}
		notes().read(ctx, t)

		// He opens the team, where the phone is a new device that joins by the link, once Ana's laptop has let it in.
		joined := handset.open(ctx, t, team.NetworkId)
		if joined.SidecarId == own.SidecarId || bytes.Equal(joined.IdentityPublicKey, own.IdentityPublicKey) {
			t.Error("Ben's phone is the same device in both networks")
		}
		number := awaitUserTeam1Number(ctx, t, handset.phone.app, handset.phone.space.GetApi(), "Ben's phone")
		closing.Screens().Showed("Ben's phone", "its number", number)
		closing.Screens().Says("Ben's phone", "its number", number)
		approveUserTeam1OnLaptop(ctx, t, world, laptop, number, joined.SidecarId, invite.Role)
		userRecoveryWait(ctx, t, "Ben's phone to find itself in the team", func() (bool, error) {
			return readUserTeam1Admission(t, handset.phone.app).Admitted, nil
		})
		if _, err := handset.phone.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
			t.Fatalf("the team stands on Ben's phone: %v", err)
		}

		// Back in his own network, whose store may have restarted meanwhile, it is the device it was, and his note is there.
		qualification.checkpoint(t, world, WorldBlockEvs)
		handset.open(ctx, t, ben.PersonalNetworkId)
		handset.requireSameDevice(ctx, t, "Ben's own network", own, 1)
		notes().awaitKey(ctx, t)
		notes().read(ctx, t)
		closing.Screens().Showed("Ben's phone", "his note", note)
		closing.Screens().Says("Ben's phone", "his note", note)

		// The team kept its device meanwhile, and opening it again asks Ana nothing.
		if err := laptop.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if row := laptop.Follower().Client().State().SidecarRow(joined.SidecarId); row == nil || row.GetRevokedAt() != 0 {
			t.Errorf("the team dropped Ben's phone while he was in his own network: %+v", row)
		}
		handset.open(ctx, t, team.NetworkId)
		handset.requireSameDevice(ctx, t, "the team", joined, 2)
		if pending, err := laptop.Sidecar().PendingApprovals(); err != nil || len(pending) != 0 {
			t.Errorf("Ana is asked %d things about a phone she let in: %v", len(pending), err)
		}

		const letIn = "device the link let in"
		closing.Effects().Did(letIn, joined.SidecarId.String())
		closing.Effects().Read(letIn, func(context.Context) (devices []string, err error) {
			state := laptop.Follower().Client().State()
			for _, sidecarId := range state.SidecarIds() {
				if bytes.Equal(state.SidecarRow(sidecarId).GetMemberId(), sidecar.Id(accepted.MemberId).Bytes()) {
					devices = append(devices, sidecarId.String())
				}
			}
			return devices, nil
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
