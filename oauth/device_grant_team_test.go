//go:build sidecar_pending

package oauth

// The device grant in a team (device_grant.go; TEAM-M6-08, D-TEAM-7), which needs MG6's tables: the admin token names
// the person's member_id, over production's store on the test's Redis (QD-830).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// In a team the admin token names the person's member_id, which the role gate reads, never the user; a person who is
// no live member of the team gets none.
func TestDeviceGrantNamesTheMemberInATeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installUrcliTest(t)
		SetDeviceAuthorizationStore(NewRedisDeviceAuthorizationStore(DefaultDeviceGrantSettings()))
		defer SetDeviceAuthorizationStore(nil)
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId := server.NewId(), server.NewId()
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[24:32]
		model.Testing_CreateNetwork(ctx, personalNetworkId, fmt.Sprintf("device-owner-%s", suffix), userId)
		personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: userId})
		team, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: fmt.Sprintf("device-team-%s", suffix)}, personal)
		if err != nil || team.Error != nil {
			t.Fatalf("team-create: %v %+v", err, team)
		}
		command := &sidecar.AdminCommand{Method: "POST", Path: "/network/member-remove", Body: []byte(`{"member_id":"` + server.NewId().String() + `"}`)}
		session.RegisterAdminCommandRoute("POST", "/network/member-remove")
		now := server.NowUtc()
		device := startTestDeviceLogin(t, ctx, command, now)
		user := &AuthorizingUser{UserId: userId, NetworkId: *team.NetworkId, AuthTime: server.NowUtc()}
		connect.AssertEqual(t, device.approve(ctx, user, DefaultDeviceGrantSettings()), nil)
		response, err := device.poll(ctx, now.Add(time.Minute), device.proof())
		connect.AssertEqual(t, err, nil)
		claims, err := VerifyAdminToken(response.AccessToken)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.MemberId, *team.MemberId)
		connect.AssertEqual(t, claims.Scope, UrcliScopeAll)

		stranger := startTestDeviceLogin(t, ctx, command, now)
		strangerUser := &AuthorizingUser{UserId: server.NewId(), NetworkId: *team.NetworkId, AuthTime: server.NowUtc()}
		connect.AssertEqual(t, stranger.approve(ctx, strangerUser, DefaultDeviceGrantSettings()), nil)
		if _, err := stranger.poll(ctx, now.Add(time.Minute), stranger.proof()); !errors.Is(err, ErrUnauthorizedUser) {
			t.Errorf("a person who is no member: %v", err)
		}
	})
}

// `ur login` and `ur login --device` reach a team that takes its provider's sign-in alone, through a person who signed in
// with it on the consent page: the token is theirs in the team, and it makes the one key their device enrolls with. The
// sign-in of their own that the same person has is no way there.
func TestLoginReachesATeamThatTakesItsProviderAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		installUrcliTest(t)
		SetDeviceAuthorizationStore(NewRedisDeviceAuthorizationStore(DefaultDeviceGrantSettings()))
		defer SetDeviceAuthorizationStore(nil)
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId := server.NewId(), server.NewId()
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[24:32]
		model.Testing_CreateNetwork(ctx, personalNetworkId, fmt.Sprintf("sso-owner-%s", suffix), userId)
		personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: userId})
		name := fmt.Sprintf("sso-team-%s", suffix)
		team, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: name}, personal)
		if err != nil || team.Error != nil {
			t.Fatalf("team-create: %v %+v", err, team)
		}
		// the team has the provider that it takes alone, and the person signed in through it
		server.Tx(ctx, func(tx server.PgTx) {
			idpId := server.NewId()
			server.RaisePgResult(tx.Exec(ctx,
				`INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, $3, $4, $5)`,
				idpId, *team.NetworkId, "https://idp.example", "synthetic-client", model.NetworkIdpClientAuthPrivateKeyJwt,
			))
			server.Raise(model.LinkIdpIdentityInTx(ctx, tx, idpId, "synthetic-subject", userId))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, *team.NetworkId))
			// the provider, which knows the person since they signed in with it
			idpId := server.NewId()
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth) VALUES ($1, $2, 'https://idp.example', 'synthetic-client', $3)`,
				idpId, *team.NetworkId, model.NetworkIdpClientAuthPrivateKeyJwt,
			))
			server.Raise(model.LinkIdpIdentityInTx(ctx, tx, idpId, "synthetic-subject", userId))
		})
		signIn := func(viaProvider bool) (*session.ByJwt, error) {
			credential := session.NewByJwt(*team.NetworkId, userId, name, false, false)
			credential.MemberId, credential.TeamSso = team.MemberId, viaProvider
			_, err := session.MintNetworkSession(ctx, credential, session.NetworkSsoSessionKind)
			return credential, err
		}
		if _, err := signIn(false); !session.IsTeamSsoRequired(err) {
			t.Fatalf("their own sign-in: %v", err)
		}
		page, err := signIn(true)
		if err != nil {
			t.Fatal(err)
		}

		device := startTestDeviceLogin(t, ctx, testUrcliCommand(), server.NowUtc())
		user := &AuthorizingUser{
			UserId: page.UserId, NetworkId: page.NetworkId, NetworkName: page.NetworkName, AuthTime: server.NowUtc(), CredentialTime: page.CreateTime,
			TeamIdp: true,
		}
		connect.AssertEqual(t, device.approve(ctx, user, DefaultDeviceGrantSettings()), nil)
		response, err := device.poll(ctx, server.NowUtc().Add(time.Minute), device.proof())
		connect.AssertEqual(t, err, nil)
		claims, err := VerifyAdminToken(response.AccessToken)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, claims.MemberId, *team.MemberId)

		request := newTestAdminRequest(t, device.login, response.AccessToken, testUrcliApiOrigin+"/network/auth-keys", string(testUrcliCommand().Body))
		clientSession, err := session.NewClientSessionFromRequest(request)
		connect.AssertEqual(t, err, nil)
		defer clientSession.Cancel()
		connect.AssertEqual(t, clientSession.Auth(request), nil)
		key, err := model.CreateAuthKey(&model.CreateAuthKeyArgs{DurationSeconds: 300, MaxUses: 1}, clientSession)
		if err != nil || key.Error != nil || key.AuthKey == "" {
			t.Fatalf("the device's key: %v %+v", err, key)
		}
	})
}
