//go:build sidecar_pending

package controller

// POST /auth/network-switch (network_invite_controller.go; TEAM-M6-04, §7.5), which needs MG6: a person's own
// credential buys one for another network it signs in to, honoring the target's sign-in rule.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A person's personal network and a session of its credential.
func testSwitchPersonalNetwork(t testing.TB, ctx context.Context, label string) (server.Id, server.Id, *session.ClientSession) {
	t.Helper()
	networkId := server.NewId()
	userId := server.NewId()
	name := fmt.Sprintf("%s-%s", label, strings.ToLower(networkId.String()[28:]))
	model.Testing_CreateNetwork(ctx, networkId, name, userId)
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: name})
	return networkId, userId, clientSession
}

// Switching across networks: from the person's own network into its team, as the team's member; never into a
// network it has no sign-in to, nor its own network again; a client token switches nothing; an SSO-required team
// refuses a switch, since no other network's credential came through its IdP; and a credential that did opens no other.
func TestNetworkSwitchAcrossNetworks(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId, personal := testSwitchPersonalNetwork(t, ctx, "switch-person")
		strangerNetworkId, _, _ := testSwitchPersonalNetwork(t, ctx, "switch-stranger")

		teamName := fmt.Sprintf("switch-team-%s", strings.ReplaceAll(server.NewId().String(), "-", "")[24:32])
		created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: teamName}, personal)
		if err != nil || created.Error != nil || created.NetworkId == nil {
			t.Fatalf("team-create: %v %+v", err, created)
		}

		switched, err := NetworkSwitch(&NetworkSwitchArgs{NetworkId: *created.NetworkId}, personal)
		connect.AssertEqual(t, err, nil)
		if switched.Error != nil {
			t.Fatalf("the switch: %+v", switched.Error)
		}
		connect.AssertEqual(t, *switched.NetworkId, *created.NetworkId)
		connect.AssertEqual(t, *switched.MemberId, *created.MemberId)
		connect.AssertEqual(t, switched.Role, model.NetworkMemberRoleOwner)
		byJwt, err := session.ParseByJwt(ctx, switched.ByJwt)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, byJwt.NetworkId, *created.NetworkId)
		connect.AssertEqual(t, byJwt.UserId, userId)
		connect.AssertEqual(t, *byJwt.MemberId, *created.MemberId)
		connect.AssertEqual(t, strings.Contains(switched.String()+switched.GoString(), switched.ByJwt), false)

		// and back to its own network, from the team's credential
		team := session.Testing_CreateClientSession(ctx, byJwt)
		back, err := NetworkSwitch(&NetworkSwitchArgs{NetworkId: personalNetworkId}, team)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, back.Error == nil && *back.NetworkId == personalNetworkId && back.MemberId == nil, true)
		// but not from one the team's IdP signed, which would let the IdP into its members' own networks
		viaIdp, err := session.ParseByJwt(ctx, switched.ByJwt)
		connect.AssertEqual(t, err, nil)
		viaIdp.TeamSso = true
		back, err = NetworkSwitch(&NetworkSwitchArgs{NetworkId: personalNetworkId}, session.Testing_CreateClientSession(ctx, viaIdp))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, back.ByJwt, "")
		connect.AssertEqual(t, back.Error.Message, networkSwitchTeamIdpMessage)

		refused, err := NetworkSwitch(&NetworkSwitchArgs{NetworkId: strangerNetworkId}, personal)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refused.Error.Message, networkSwitchNoAccessMessage)
		refused, err = NetworkSwitch(&NetworkSwitchArgs{NetworkId: personalNetworkId}, personal)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refused.Error.Message, networkSwitchSameMessage)

		clientId := server.NewId()
		client := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: userId, ClientId: &clientId})
		if _, err := NetworkSwitch(&NetworkSwitchArgs{NetworkId: *created.NetworkId}, client); err == nil {
			t.Fatal("a client token switched networks")
		}

		apiKey, err := model.CreateApiKey(&model.CreateApiKeyArgs{Name: "switch fixture"}, personal)
		if err != nil || apiKey == nil || apiKey.Error != nil || apiKey.ApiKey == "" {
			t.Fatal("could not create the test API key")
		}
		req := httptest.NewRequest(http.MethodPost, "/auth/code-create", nil)
		req.Header.Set("Authorization", "Bearer "+apiKey.ApiKey)
		keySession, err := session.NewClientSessionFromRequest(req)
		if err != nil {
			t.Fatal("could not create the test request session")
		}
		defer keySession.Cancel()
		if err := keySession.Auth(req); err != nil {
			t.Fatal("could not authenticate the test API key")
		}
		loginSession := session.Testing_CreateClientSession(ctx, nil)
		defer loginSession.Cancel()
		for _, creator := range []*session.ClientSession{personal, keySession} {
			code, err := model.AuthCodeCreate(&model.AuthCodeCreateArgs{DurationMinutes: 5}, creator)
			if err != nil || code == nil || code.Error != nil || code.AuthCode == "" {
				t.Fatal("could not create the test auth code")
			}
			login, err := model.AuthCodeLogin(&model.AuthCodeLoginArgs{AuthCode: code.AuthCode}, loginSession)
			if err != nil || login == nil || login.Error != nil || login.ByJwt == "" {
				t.Fatal("could not redeem the test auth code")
			}
			credential, err := session.ParseByJwt(ctx, login.ByJwt)
			if err != nil || credential == nil || (credential.ApiKeyId != nil) != creator.ApiKeyAuthenticated {
				t.Fatal("the login did not preserve the expected key provenance")
			}
			if credential.ApiKeyId != nil && *credential.ApiKeyId != apiKey.Id {
				t.Fatal("the login named a different API key")
			}
			switched, err := NetworkSwitch(&NetworkSwitchArgs{NetworkId: *created.NetworkId}, loginSession.WithByJwt(credential))
			if creator.ApiKeyAuthenticated {
				if switched != nil || err == nil || err.Error() != fmt.Sprintf("%d %s", http.StatusForbidden, networkSwitchCredentialMessage) {
					t.Fatal("the API key's auth-code login did not receive the switch refusal")
				}
			} else if err != nil || switched == nil || switched.Error != nil || switched.NetworkId == nil || *switched.NetworkId != *created.NetworkId {
				t.Fatal("the person's auth-code login could not switch to its team")
			}
		}

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = true WHERE network_id = $1`, *created.NetworkId))
		})
		refused, err = NetworkSwitch(&NetworkSwitchArgs{NetworkId: *created.NetworkId}, personal)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refused.Error.Message, model.ErrNetworkSsoRequired.Error())
	})
}
