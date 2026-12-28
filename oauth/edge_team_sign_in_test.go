//go:build sidecar_pending

package oauth

// A sign-in that a team's IdP gave, at the origins of the same person's other team (refuseEdgeTeamSignIn, edge_login.go;
// DESIGN.md section 7.6), which needs MG6's tables.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The team removed the IdP after the sign-in: it still serves that team's origins alone, and does not become the
// person's own, which serves those of every team they are in.
func TestASignInOfARemovedIdpServesItsTeamsOriginsAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalNetworkId, userId := server.NewId(), server.NewId()
		suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[24:32]
		model.Testing_CreateNetwork(ctx, personalNetworkId, fmt.Sprintf("edge-owner-%s", suffix), userId)
		personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: userId})
		create := func(name string) *model.CreateNetworkTeamResult {
			t.Helper()
			created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: fmt.Sprintf("%s-%s", name, suffix)}, personal)
			if err != nil || created.Error != nil {
				t.Fatalf("team-create: %v %+v", err, created)
			}
			return created
		}
		// neither team has an IdP by now
		team, other := create("edge-team"), create("edge-other")
		visitor := func(viaIdp bool) *AuthorizingUser {
			credential := session.NewByJwt(*team.NetworkId, userId, "edge-team", false, false)
			credential.MemberId, credential.TeamSso = team.MemberId, viaIdp
			return &AuthorizingUser{UserId: userId, NetworkId: *team.NetworkId, AuthTime: server.NowUtc(), edgeCredential: credential}
		}
		for _, at := range []struct {
			what      string
			networkId server.Id
			viaIdp    bool
			want      error
		}{
			{"the person's own at the team's origin", *team.NetworkId, false, nil},
			{"the person's own at the other team's", *other.NetworkId, false, nil},
			{"the IdP's at the team's origin", *team.NetworkId, true, nil},
			{"the IdP's at the other team's", *other.NetworkId, true, ErrEdgeVisitorRefused},
		} {
			if _, err := edgeMemberSignIn(ctx, at.networkId, visitor(at.viaIdp)); !errors.Is(err, at.want) {
				t.Errorf("%s: %v, want %v", at.what, err, at.want)
			}
		}
	})
}
