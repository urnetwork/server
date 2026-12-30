//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-1: an invitation opened in a desktop app, whose device its `ur` daemon runs.

package sidecare2e

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// TEAM-1's invitation opened in a desktop app, whose device is the one its `ur` daemon runs (§5.8, §7.5): the app keeps
// the link in its own store until the daemon has joined by it. An app that gave no store says the link was not kept, and
// Dee opens it again.
func TestE2eUserTeam1DesktopJoins(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-1", 2, "")
	closing := newCaseClose(t, "TEAM-1", nil)
	closing.leaveOut("the case enrolls one device and moves no file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the admission in the network's own log", sidecartest.CaseCheckRecord)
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
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "ana-studio", 1, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			world.FailProgress(t, "create Ana's team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		dee, err := world.NewPerson(ctx, "dee")
		if err != nil {
			t.Fatal(err)
		}
		invite := issueUserTeam1Invite(ctx, t, world, team, ana, dee, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		bearer, secret, _ := strings.Cut(invite.Link, "#")
		closing.Plant(closing.currentCapture(), "the invitation's half after the #", secret)
		closing.Screens().Showed("Dee's desktop", "the invitation", invite.Link)
		closing.Screens().Says("Dee's desktop", "the invitation", bearer)

		// Dee's desktop app, signed in to her own network, and the daemon beside it, which holds none.
		handles := *base
		handles.Network, handles.Credential = team.T3Network, strings.TrimPrefix(dee.PersonalRoot, "Bearer ")
		desktop := handles.NewNative(ctx, t, "desktop")
		app := openUserStartSelectionRemote(t, desktop.s5NativeUr)
		defer closeUserStartSelectionRemote(t, app)
		store := sdk.NewAsyncLocalState(t.TempDir())
		defer store.Close()
		if err := store.GetLocalState().SetByJwt(handles.Credential); err != nil {
			t.Fatal(err)
		}
		space := newUserStart5EntryPhoneSpace(t, world)
		defer space.Close()
		space.GetApi().SetByJwt(handles.Credential)
		space.GetApi().SetNetworkCredentialStore(store.GetLocalState())
		app.Team().SetApi(space.GetApi())
		if accepted := acceptUserTeam1Link(t, app, invite.Link); !accepted.Ok || accepted.InviteKept {
			t.Fatalf("an app with nowhere to keep the link: ok %t, kept %t, %s", accepted.Ok, accepted.InviteKept, accepted.Message)
		}
		keys := &s12SdkKeyStore{values: map[string]string{}}
		app.SetTeamJoinStore(keys)
		// api takes her yes and its answer is lost: the app says so, keeps no link, and she opens it once more
		if qualification.falls() {
			lost := qualification.put(t, world, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/network/member-invite-accept", Count: 1})
			unanswered := acceptUserTeam1Link(t, app, invite.Link)
			lost()
			if unanswered.Ok || unanswered.InviteKept || unanswered.Message == "" || userTeam1KeepsLink(keys, invite.Link) {
				t.Fatalf("Dee opens the link and no answer comes: ok %t, kept %t, %q", unanswered.Ok, unanswered.InviteKept, unanswered.Message)
			}
		}
		accepted := acceptUserTeam1Link(t, app, invite.Link)
		if !accepted.Ok || !accepted.InviteKept || accepted.NetworkId != team.NetworkId || !userTeam1KeepsLink(keys, invite.Link) {
			t.Fatalf("Dee opens the link again: ok %t, kept %t, %s", accepted.Ok, accepted.InviteKept, accepted.Message)
		}
		root := switchUserTeam1App(t, app, team, accepted)

		// The daemon joins on the app's word, and Ana's laptop, which made the link, asks her about it.
		teamSpace := newUserStart5EntryPhoneSpace(t, world)
		defer teamSpace.Close()
		device := newUserStartSelectionDesktop(ctx, t, teamSpace, root)
		defer closeUserStartSelectionDesktop(t, device)
		s12SdkResult(ctx, t, "join the team by the daemon", func(callback sdk.SidecarResultCallback) { app.EnrollWithDevice(device, callback) })
		joinedId, err := sidecar.ParseId(app.GetSidecarId().String())
		if err != nil {
			t.Fatal(err)
		}
		// the app has the team's sign-in now
		space.GetApi().SetByJwt(strings.TrimPrefix(root, "Bearer "))
		number := awaitUserTeam1Number(ctx, t, app, space.GetApi(), "Dee's desktop")
		if userTeam1KeepsLink(keys, invite.Link) {
			t.Error("the desktop app keeps the link its daemon joined by")
		}
		closing.Screens().Showed("Dee's desktop", "its number", number)
		closing.Screens().Says("Dee's desktop", "its number", number)
		observer := ana.Follower().Client()
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if state := observer.State(); state.Member(sidecar.Id(accepted.MemberId)) != nil || state.SidecarRow(joinedId) != nil {
			t.Fatal("Dee is in the team with nobody's yes")
		}
		// or api's answer to Ana's yes is lost: her laptop says that it is pending and posts it again, and it admits once
		if qualification.falls() {
			lost := qualification.put(t, world, userLostStatement(ana.Sidecar().Identity().ClientId))
			decideUserTeam1OnLaptop(ctx, t, ana.Sidecar(), number, joinedId, invite.Role, sidecar.ErrSidecarActPending)
			lost()
			userPostAgain(ctx, t, ana.Sidecar())
		} else {
			approveUserTeam1OnLaptop(ctx, t, ana.Sidecar(), number, joinedId, invite.Role)
		}
		userRecoveryWait(ctx, t, "Dee's desktop to find itself in the team", func() (bool, error) {
			return readUserTeam1Admission(t, app).Admitted, nil
		})
		if err := observer.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		row := observer.State().SidecarRow(joinedId)
		if row == nil || row.GetRevokedAt() != 0 || row.GetCapabilities() != uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED) ||
			string(row.GetMemberId()) != string(sidecar.Id(accepted.MemberId).Bytes()) {
			t.Fatalf("Dee's desktop stands in the team as %+v", row)
		}
		if role := observer.State().Member(sidecar.Id(accepted.MemberId)).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_MEMBER {
			t.Errorf("Dee joined as %s", role)
		}
		// she opened the link twice, and it let one device in
		const letIn = "device the link let in"
		closing.Effects().Did(letIn, joinedId.String())
		closing.Effects().Read(letIn, func(context.Context) (devices []string, err error) {
			state := observer.State()
			for _, sidecarId := range state.SidecarIds() {
				if string(state.SidecarRow(sidecarId).GetMemberId()) == string(sidecar.Id(accepted.MemberId).Bytes()) {
					devices = append(devices, sidecarId.String())
				}
			}
			return devices, nil
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
