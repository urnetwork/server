//go:build sidecar_pending

package model

import (
	"context"
	"testing"

	"github.com/urnetwork/server"
)

// A reader who turned the network into a team in place after the launch email
// is still found: the team's first Owner, whose member id is its user's, and
// not the owner of record or a member who joined later. A team its first Owner
// left has no reader any more.
func TestOutboundReaderEmailOfAConvertedNetwork(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, readerUserId := server.NewId(), server.NewId()
		readerEmail := Testing_CreateNetwork(ctx, networkId, "synthetic-outbound-converted-"+networkId.String(), readerUserId)
		joinerNetworkId, joinerUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, joinerNetworkId, "synthetic-outbound-joiner-"+joinerNetworkId.String(), joinerUserId)
		// the conversion's own writes (network_team_model.go)
		ownerOfRecordUserId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_user (user_id, user_name, auth_type) VALUES ($1, $2, $3)`, ownerOfRecordUserId, teamOwnerOfRecordUserName, AuthTypeTeamOwnerOfRecord))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET admin_user_id = $2 WHERE network_id = $1`, networkId, ownerOfRecordUserId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member (member_id, network_id, user_id, role) VALUES ($1, $2, $3, 'owner')`, server.NewId(), networkId, joinerUserId))
		})
		if got := GetOutboundReaderEmail(ctx, networkId); got != "" {
			t.Errorf("a team its first Owner is not in: %q", got)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_member (member_id, network_id, user_id, role) VALUES ($1, $2, $1, 'owner')`, readerUserId, networkId))
		})
		if got := GetOutboundReaderEmail(ctx, networkId); got != readerEmail {
			t.Errorf("the first Owner: %q, want %q", got, readerEmail)
		}
		// the reader, whatever role the team gave them since
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = 'member' WHERE member_id = $1`, readerUserId))
		})
		if got := GetOutboundReaderEmail(ctx, networkId); got != readerEmail {
			t.Errorf("the first Owner, a member now: %q, want %q", got, readerEmail)
		}
	})
}
