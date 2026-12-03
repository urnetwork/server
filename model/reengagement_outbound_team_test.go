//go:build sidecar_pending

package model

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

// Whether the reader behind a network has a team now: the network is itself
// a team, or its admin holds a membership in one, a pending one included. A
// personal network whose admin is in no team has none. With MG6 linked the
// store answers.
func TestNetworkHasTeam(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		if !server.SidecarMg6Linked() {
			t.Fatal("a sidecar_pending binary links MG6")
		}
		network := func(name string) (server.Id, server.Id) {
			networkId, userId := server.NewId(), server.NewId()
			Testing_CreateNetwork(ctx, networkId, "synthetic-team-"+name+"-"+networkId.String(), userId)
			return networkId, userId
		}
		teamNetwork, _ := network("team")
		member, memberUser := network("member")
		pending, pendingUser := network("pending")
		alone, _ := network("alone")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, teamNetwork))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member (member_id, network_id, user_id, role) VALUES ($1, $2, $3, 'member')`, server.NewId(), teamNetwork, memberUser))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member (member_id, network_id, user_id, role, pending) VALUES ($1, $2, $3, 'member', true)`, server.NewId(), teamNetwork, pendingUser))
		})
		for _, c := range []struct {
			networkId server.Id
			want      bool
		}{
			{teamNetwork, true},
			{member, true},
			{pending, true},
			{alone, false},
		} {
			hasTeam, ok := NetworkHasTeam(ctx, c.networkId)
			if !ok || hasTeam != c.want {
				t.Errorf("%s: team %t (answered %t), want %t", c.networkId, hasTeam, ok, c.want)
			}
		}
	})
}
