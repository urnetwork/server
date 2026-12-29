//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The Owner who alone can still sign in to a team that takes no sign-in but its IdP's.
package sidecare2e

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// TEAM-9 where the team requires its IdP. Ana made Ben an Owner before, and he has never signed in through it, so her
// account's deletion is refused with what helps there and not with "make another member an Owner", which she did. Once
// Ben has signed in through it her account goes, and the team stays his.
func TestE2eUserTeam9OwnerThroughIdp(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := qualifyUserTeam(t, "TEAM-9", 1, "")
	closing := newCaseClose(t, "TEAM-9", nil)
	closing.leaveOut("the case signs people in and ends an account; what the team's own setup sends is no step of it", sidecartest.CaseCheckMoney)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.CaseClose = closing
		})
		defer world.Close()
		defer space.Close()
		// the provider sends each sign-in back to this world's api
		t.Setenv("WARP_DOMAIN", strings.TrimPrefix(world.apiOrigin(), "https://api."))
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "ana"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 60
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "open Ana's team", err, nil)
		}
		ana, laptop := team.Owner, team.Owner.Devices()[0]
		if ana.PersonalNetworkId != team.NetworkId {
			t.Fatal("Ana's own network did not become the team")
		}

		person, err := world.NewPerson(ctx, "ben")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, ana, laptop, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		bearer, secret, _ := strings.Cut(invite.Link, "#")
		closing.Plant(closing.currentCapture(), "the invitation's half after the #", secret)
		closing.Screens().Showed("Ben's phone", "the invitation", invite.Link)
		closing.Screens().Says("Ben's phone", "the invitation", bearer)
		ben, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, laptop, ben); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		benLaptop := userTeamIdpAdmitDevice(t, ctx, team, ben, invite)
		if _, err := team.ChangeRole(ctx, laptop, ben, bridge.MemberRole_MEMBER_ROLE_OWNER); err != nil {
			t.Fatalf("Ana makes Ben an Owner: %v", err)
		}
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleOwner); err != nil {
			t.Fatal(err)
		}

		oidc := newUserTeamIdp(t, world)
		oidc.connectProvider(ctx, t, team)
		oidc.signInOwner(t, ctx, team)
		var required model.NetworkIdpChangeResult
		userTeamIdpApi(t, ctx, world, http.MethodPost, "/network/sso-required", ana.Root,
			&model.NetworkSsoRequiredArgs{Required: true}, http.StatusOK, &required)
		if required.Error != nil || required.Idp == nil || !required.Idp.SsoRequired {
			t.Fatalf("Ana could not require her team's IdP: %v", required.Error)
		}

		// from her phone, which shows the server's reason alone for a code it does not know
		deletes := func(api *sdk.Api, callback sdk.NetworkDeleteCallback) {
			api.NetworkDelete(callback)
		}
		refusal := callUserTeam9Deletion(ctx, t, space, ana, deletes)
		if refusal.Error == nil || refusal.Error.Code != "last_team_idp_owner" || refusal.Error.TeamNetworkId != team.NetworkId.String() ||
			refusal.Error.TeamNetworkName != team.networkName || !strings.Contains(refusal.Error.Message, `"`+team.networkName+`"`) ||
			strings.Contains(refusal.Error.Message, "Make another member Owner") {
			t.Fatalf("the refusal of the one Owner who signed in through the IdP: %+v", refusal.Error)
		}
		const screen, shown = "Ana's phone", "the deletion of her account"
		closing.Screens().Showed(screen, shown, refusal.Error.Message)
		closing.Screens().Says(screen, shown, "Have another Owner sign in through it")
		if model.GetNetworkUser(ctx, ana.UserId) == nil || model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Fatal("the refused deletion took Ana's account or her team")
		}
		if row := model.GetNetworkMember(ctx, server.Id(ana.MemberId)); row == nil || row.Role != model.NetworkMemberRoleOwner {
			t.Fatal("the refused deletion took Ana's role")
		}
		qualification.checkpoint(t, world, userTeamApi)

		if err := oidc.issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "ben", Subject: "synthetic-ben-subject", Email: "ben@" + userTeamIdpStaffDomain}); err != nil {
			t.Fatal(err)
		}
		signedIn := oidc.signIn(t, ctx, "ben", person.PersonalRoot)
		if !signedIn.Linked {
			t.Fatalf("Ben's first sign-in through the provider did not link him: %v", signedIn.Error)
		}
		oidc.assertCredential(t, ctx, team, ben, signedIn)
		team.Retire(laptop)
		if err := laptop.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatalf("Ana closes her laptop: %v", err)
		}
		// her own network became the team, so the deletion has none of hers to close, bill or name
		deleted := callUserTeam9Deletion(ctx, t, space, ana, deletes)
		if deleted.Error != nil || deleted.DeletedNetworkId != "" || model.GetNetworkUser(ctx, ana.UserId) != nil {
			t.Fatalf("Ana's deletion once Ben had signed in through the provider named network %q: %+v", deleted.DeletedNetworkId, deleted.Error)
		}
		if row := model.GetNetworkMember(ctx, server.Id(ben.MemberId)); model.IsNetworkDeleted(ctx, team.NetworkId) || row == nil || row.Role != model.NetworkMemberRoleOwner {
			t.Fatal("the team did not stay with Ben, its Owner")
		}
		requireUserTeam2Account(t, ctx, world, "Bearer "+signedIn.ByJwt, person.UserId)

		client := benLaptop.Follower().Client()
		if err := client.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		closing.expect(&caseNetwork{
			network: team.T3Network, client: client,
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: userTeam1Ana, benLaptop.Sidecar().Identity().SidecarId: "Ben's laptop"},
			statements: []string{
				"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				// Ben is made an Owner
				"admin_set by Ana's laptop",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
