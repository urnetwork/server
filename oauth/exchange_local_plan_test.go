//go:build sidecar_pending

package oauth

// The exchange over api's own rows of the plan (model.NetworkLogLocal; D-TEAM-38, the owner's decision of 2026-12-22):
// a Pro network whose store is its own devices' has Community's rules from its first device on, and one that a compute
// plan or a Team hosts keeps the admission check.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

func TestExchangeProOnItsOwnDevicesChecksNoAdmission(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		// no network here has posted an entry to api
		defer model.Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) { return false, nil })()
		if !model.GetNetworkStoragePlan(ctx, server.NewId()).PlanRules {
			t.Fatal("this binary does not link the plans' tables")
		}
		for _, c := range []struct {
			name  string
			plan  func(networkId server.Id, balanceId server.Id)
			local bool
		}{
			{name: "Pro with no compute plan", plan: func(networkId server.Id, balanceId server.Id) {}, local: true},
			{name: "Pro on a compute plan", plan: func(networkId server.Id, balanceId server.Id) {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `
						INSERT INTO compute_tier (network_id, tier, market, market_ref, period_start, period_end, state, update_time)
						VALUES ($1, $2, $3, 'exchange-plan', $4, $5, $6, $4)
					`, networkId, int16(sidecarmodel.ComputeTierLevelPro), int16(sidecarmodel.ComputeMarketStripe),
						now.Add(-time.Hour), now.Add(30*24*time.Hour), int16(sidecarmodel.ComputeTierStateActive)))
				})
			}},
			{name: "a Team", plan: func(networkId server.Id, balanceId server.Id) {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET tier = 'team' WHERE balance_id = $1`, balanceId))
				})
			}},
		} {
			self := newExchangeFixture(t)
			// the plan's own rows decide, through the rule the exchange runs with
			self.community(t, func() (bool, bool, error) { return model.NetworkLogLocal(ctx, self.networkId) }, false)
			balance := &model.TransferBalance{
				NetworkId:             self.networkId,
				StartTime:             now.Add(-time.Hour),
				EndTime:               now.Add(30 * 24 * time.Hour),
				StartBalanceByteCount: 1024,
				BalanceByteCount:      1024,
				Pro:                   true,
			}
			model.AddTransferBalance(ctx, balance)
			c.plan(self.networkId, balance.BalanceId)
			model.UpdateProNetwork(ctx, self.networkId)

			source := &countingSource{}
			restore := SetExchangeScopeSource(source)
			for _, audience := range []string{"sockets", "dns", "certs", "mail"} {
				result, err := Exchange(ctx, self.args(audience, ""))
				if !c.local {
					requireExchangeRefused(t, c.name+": "+audience, err, ErrInvalidGrant)
					continue
				}
				if err != nil {
					t.Fatalf("%s: %s: %v", c.name, audience, err)
				}
				claims, err := newTestServiceTokenVerifier(t).Verify(result.AccessToken, audience)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, claims.ClientId, self.clientId)
				connect.AssertEqual(t, claims.ProjVersion, uint64(0))
				connect.AssertEqual(t, claims.MemberId == nil, true)
			}
			hostedErr := ErrInvalidGrant
			if c.local {
				hostedErr = ErrInvalidTarget
			}
			for _, audience := range []string{"evs", "gkm"} {
				_, err := Exchange(ctx, self.args(audience, ""))
				requireExchangeRefused(t, c.name+": "+audience, err, hostedErr)
			}
			asked := 6
			if c.local {
				asked = 0
			}
			if got := source.count(); got != asked {
				t.Fatalf("%s: the admission source was asked %d times, want %d", c.name, got, asked)
			}
			restore()
		}
	})
}
