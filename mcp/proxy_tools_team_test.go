//go:build sidecar_pending

package mcp

// proxy_release in a team, which needs MG6: an agent of one person's ends no proxy of another's (owner decision 1590).

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
)

func TestProxyReleaseEndsOnlyOnesOwnInATeam(t *testing.T) {
	defer Testing_SetMcpCatalogListed(true)()
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		restoreSigner, err := oauth.Testing_InstallSigner()
		connect.AssertEqual(t, err, nil)
		defer restoreSigner()
		serverUrl, cleanup := startTestServer(t)
		defer cleanup()
		ctx := context.Background()
		_, restoreSearch := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restoreSearch()
		defer model.Testing_SetSkuPrices(5, 10*model.Tib, nil)()

		scopes := []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch}
		_, networkId, ownerUserId := mintTestAccessToken(t, ctx, scopes)
		personal := session.NewLocalClientSession(ctx, "", session.NewByJwt(networkId, ownerUserId, "", false, false))
		defer personal.Cancel()
		teamName := fmt.Sprintf("release-team-%s", strings.ReplaceAll(server.NewId().String(), "-", "")[24:32])
		created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: teamName}, personal)
		if err != nil || created.Error != nil || created.NetworkId == nil {
			t.Fatalf("team-create: %v %+v", err, created)
		}
		teamNetworkId := *created.NetworkId
		// the member is a person with an account of their own, whose sign-in every new client asks for
		_, _, memberUserId := mintTestAccessToken(t, ctx, scopes)
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: teamNetworkId, UserId: memberUserId, Role: model.NetworkMemberRoleMember})
			server.Raise(err)
			now := server.NowUtc()
			_, err = model.AddTeamGrantInTx(ctx, tx, teamNetworkId, now.Add(-time.Hour), now.Add(30*24*time.Hour), 0)
			server.Raise(err)
		})
		agentOf := func(userId server.Id) *mcpsdk.ClientSession {
			accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
				UserId: userId, NetworkId: teamNetworkId, ClientId: "https://claude.ai/mcp", Audience: McpResource, Scopes: scopes,
			})
			if err != nil {
				t.Fatal(err)
			}
			return connectTestClientWithToken(t, ctx, serverUrl, accessToken)
		}
		owners, members := agentOf(ownerUserId), agentOf(memberUserId)
		defer owners.Close()
		defer members.Close()

		// neither the member's agent ends the Owner's proxy nor the Owner's the member's
		for _, test := range []struct {
			name         string
			makes, tries *mcpsdk.ClientSession
		}{{"the Owner's", owners, members}, {"the member's", members, owners}} {
			proxy := &ProxyCreateResult{}
			if result := callStructured(t, test.makes, "proxy_create", map[string]any{}, proxy); result.IsError {
				t.Fatalf("%s proxy: %s", test.name, resultText(result))
			}
			result := callStructured(t, test.tries, "proxy_release", map[string]any{"proxy_id": proxy.ProxyId}, nil)
			if !result.IsError || resultText(result) != MsgProxyNotFound {
				t.Errorf("%s proxy, by another's agent: %s", test.name, resultText(result))
			}
			if result := callStructured(t, test.makes, "proxy_release", map[string]any{"proxy_id": proxy.ProxyId}, nil); result.IsError {
				t.Errorf("%s proxy, by their own agent: %s", test.name, resultText(result))
			}
		}
	})
}
