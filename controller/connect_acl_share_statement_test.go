//go:build sidecar_pending

package controller

// §8.11's share through CreateContract where the log of one of its networks, or of both, is on that network's own devices
// (owner decisions 816, 1593): api has no policy of that half, and goes by what an admin's device of it signed of the
// share. Run under -tags sidecar_pending, through .stack/server-test.sh.

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Leaves the network's policy with its own devices: api holds no head row of it.
func (self *aclGateTestNet) keepsItsLog() {
	self.t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, self.networkId))
	})
}

// A device of the network's owner, whose word on a share counts.
func (self *aclGateTestNet) ownersDevice() (sidecarId server.Id, clientId server.Id) {
	self.t.Helper()
	sidecarId = server.NewId()
	clientId = self.sidecarClient(sidecar.Id(sidecarId))
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, 'synthetic', 'active', $4)
			`,
			sidecarId,
			self.networkId,
			bytes.Repeat([]byte{3}, 32),
			server.NowUtc(),
		))
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				UPDATE network_client_owner
				SET owner_user_id = network.admin_user_id
				FROM network
				WHERE network_client_owner.client_id = $1 AND network.network_id = $2
			`,
			clientId,
			self.networkId,
		))
	})
	return
}

// The share's row between the pair, accepted, with no word on it.
func (self *aclShareTestPair) share(ctx context.Context) (shareId server.Id) {
	shareId = server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_bridge_share (
					share_id, network_id, invited_network_id, target_table, target_table_version, alias_table, alias_table_version, accept_status
				)
				VALUES ($1, $2, $3, '\x01', 1, '\x02', 1, 'active')
			`,
			shareId,
			self.x.networkId,
			self.y.networkId,
		))
	})
	return
}

// signer's word on the share: device has a part in it until end.
func (self *aclGateTestNet) says(shareId server.Id, given bool, signer server.Id, device sidecar.Id, end time.Time) {
	self.t.Helper()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				INSERT INTO network_bridge_share_statement (share_id, given, network_id, signer_sidecar_id, log_version, issue_time, statement)
				VALUES ($1, $2, $3, $4, 1, $5, '\x01')
			`,
			shareId,
			given,
			self.networkId,
			signer,
			server.NowUtc(),
		))
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				INSERT INTO network_bridge_share_device (share_id, given, sidecar_id, end_time)
				VALUES ($1, $2, $3, $4)
			`,
			shareId,
			given,
			server.Id(device),
			end,
		))
	})
}

// Whichever network's devices hold its log, the pair's contract is the share's once each such network has said so, and
// none of it before; a network whose log api holds needs no word. It ends as the word's end comes, as the device that
// said it goes, and as the share does.
func TestCreateContractAclShareGoesByEachNetworksWord(t *testing.T) {
	for name, home := range map[string][2]bool{"the giver's log at home": {true, false}, "the taker's log at home": {false, true}, "both logs at home": {true, true}} {
		t.Run(name, func(t *testing.T) {
			testingAclRun(t, func(t testing.TB, ctx context.Context) {
				states := sidecartest.NewFakeAclContractStates()
				pair := newAclShareTestPair(t, ctx, states)
				for at, net := range []*aclGateTestNet{pair.x, pair.y} {
					if home[at] {
						net.keepsItsLog()
					} else {
						net.install()
					}
				}
				testingAclContractGate(t, ctx, states)
				contract := func() *protocol.CreateContractResult { return testingAclCreateContract(t, ctx, pair.a, pair.b, false) }
				shared := func() bool {
					result := contract()
					return testingAclContractCreated(result) && result.Contract.ProvideMode == protocol.ProvideMode_FriendsAndFamily
				}

				if shared() {
					t.Fatal("a pair with no share")
				}
				shareId := pair.share(ctx)
				if shared() {
					t.Fatal("a share's row alone")
				}
				signers := map[*aclGateTestNet]server.Id{}
				for at, net := range []*aclGateTestNet{pair.x, pair.y} {
					if !home[at] {
						continue
					}
					if shared() {
						t.Fatal("one network's word stands for the other's")
					}
					signer, _ := net.ownersDevice()
					signers[net] = signer
					device := pair.sb
					if at == 1 {
						device = pair.sa
					}
					net.says(shareId, at == 0, signer, device, server.NowUtc().Add(time.Hour))
				}
				result := contract()
				if !testingAclContractCreated(result) || result.Contract.ProvideMode != protocol.ProvideMode_FriendsAndFamily {
					t.Fatalf("the share's contract: %+v", result)
				}
				if payer := testingAclContractPayer(t, ctx, result); payer != pair.y.networkId {
					t.Errorf("escrowed from %s, want the dialer's %s", payer, pair.y.networkId)
				}

				for net, signer := range signers {
					set := func(sql string, args ...any) {
						server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, sql, args...)) })
					}
					set(`UPDATE sidecar_identity SET status = 'revoked' WHERE sidecar_id = $1`, signer)
					if shared() {
						t.Errorf("the word of a device that is gone, x's %t", net == pair.x)
					}
					set(`UPDATE sidecar_identity SET status = 'active' WHERE sidecar_id = $1`, signer)
					given := net == pair.x
					set(`UPDATE network_bridge_share_device SET end_time = $3 WHERE share_id = $1 AND given = $2`, shareId, given, server.NowUtc().Add(-time.Second))
					if shared() {
						t.Errorf("a word whose end has come, x's %t", given)
					}
					set(`UPDATE network_bridge_share_device SET end_time = $3 WHERE share_id = $1 AND given = $2`, shareId, given, server.NowUtc().Add(time.Hour))
				}
				if !shared() {
					t.Fatal("the share no longer stands")
				}
				if err := model.EndNetworkBridgeShare(ctx, shareId, pair.y.networkId); err != nil {
					t.Fatal(err)
				}
				if shared() {
					t.Error("an ended share")
				}
			})
		})
	}
}
