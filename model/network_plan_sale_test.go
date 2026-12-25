//go:build sidecar_pending

package model

// Which plans are sold to a network whose own devices hold its log (network_plan_sale.go).

import (
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A Team is sold to no network whose devices hold its log, and a compute plan to none while the gates still ask for a
// log our servers hold. Both are sold to a network with no device yet, and to one whose log is with us.
func TestPlansSoldByWhoHoldsTheLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		noDevice, atHome, withUs := server.NewId(), server.NewId(), server.NewId()
		for _, networkId := range []server.Id{noDevice, atHome, withUs} {
			Testing_CreateNetwork(ctx, networkId, "plan-sale-"+networkId.String(), server.NewId())
		}
		testNetworkLogLocalSidecar(t, ctx, atHome, now.Add(-time.Hour))
		testNetworkLogLocalSidecar(t, ctx, withUs, now.Add(-time.Hour))
		chain := sha256.Sum256([]byte("with us"))
		if _, err := AdvanceNetworkAclHead(ctx, withUs, 3, chain[:], false); err != nil {
			t.Fatal(err)
		}
		for _, rule := range []bool{false, true} {
			restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: rule})
			for _, sale := range []struct {
				name      string
				networkId server.Id
				plan      NetworkPlanSale
				refused   bool
			}{
				{name: "a compute plan, no device", networkId: noDevice, plan: NetworkPlanSaleCompute},
				{name: "a Team, no device", networkId: noDevice, plan: NetworkPlanSaleTeam},
				{name: "a compute plan, the log at home", networkId: atHome, plan: NetworkPlanSaleCompute, refused: !rule},
				{name: "a Team, the log at home", networkId: atHome, plan: NetworkPlanSaleTeam, refused: true},
				{name: "a compute plan, the log with us", networkId: withUs, plan: NetworkPlanSaleCompute},
				{name: "a Team, the log with us", networkId: withUs, plan: NetworkPlanSaleTeam},
			} {
				err := NetworkPlanSaleCheck(ctx, sale.networkId, sale.plan)
				if errors.Is(err, ErrNetworkPlanSaleOwnStorage) != sale.refused || !sale.refused && err != nil {
					t.Errorf("%s, the rule %t: %v", sale.name, rule, err)
				}
			}
			restore()
		}
	})
}
