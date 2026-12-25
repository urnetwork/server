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

// A network made a team before it had a device, and not paid for, lets no device in: that device would begin the log at
// home, and the team could never be bought. Once it is paid, or where our servers hold its log already, one comes in.
func TestTeamStartsNoLogBeforeItIsPaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		defer Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: true})()
		defer testingSetTeamProConfig()()
		unpaid, lapsed, paid, withUs, personal := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
		for _, networkId := range []server.Id{unpaid, lapsed, paid, withUs, personal} {
			Testing_CreateNetwork(ctx, networkId, "team-unpaid-"+networkId.String(), server.NewId())
		}
		grant := func(networkId server.Id, start time.Time, end time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				_, err := AddTeamGrantInTx(ctx, tx, networkId, start, end, 0)
				server.Raise(err)
			})
		}
		server.Tx(ctx, func(tx server.PgTx) {
			for _, networkId := range []server.Id{unpaid, lapsed, paid, withUs} {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
			}
		})
		grant(lapsed, now.Add(-60*24*time.Hour), now.Add(-30*24*time.Hour))
		grant(paid, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		chain := sha256.Sum256([]byte("the team's log"))
		if _, err := AdvanceNetworkAclHead(ctx, withUs, 3, chain[:], false); err != nil {
			t.Fatal(err)
		}

		bind := func(networkId server.Id) SidecarBindOutcome {
			sidecarId := server.NewId()
			outcome, _ := BindSidecarIdentity(ctx, testSidecarBindingRecord(t, networkId, sidecarId, testSidecarKey(t), 1), now)
			if exists := sidecarIdentityExists(t, ctx, sidecarId); exists != (outcome == SidecarBindAppended) {
				t.Errorf("%s left an identity %t", outcome, exists)
			}
			return outcome
		}
		for _, first := range []struct {
			name      string
			networkId server.Id
			want      SidecarBindOutcome
		}{
			{name: "never paid", networkId: unpaid, want: SidecarBindTeamUnpaid},
			{name: "lapsed before its first device", networkId: lapsed, want: SidecarBindTeamUnpaid},
			{name: "paid", networkId: paid, want: SidecarBindAppended},
			{name: "its log with us", networkId: withUs, want: SidecarBindAppended},
			{name: "no team", networkId: personal, want: SidecarBindAppended},
		} {
			if outcome := bind(first.networkId); outcome != first.want {
				t.Errorf("%s: the first device answered %s, want %s", first.name, outcome, first.want)
			}
		}

		// the refused device cost the team nothing: it is still for sale, and comes in after the payment
		if err := NetworkPlanSaleCheck(ctx, unpaid, NetworkPlanSaleTeam); err != nil {
			t.Fatalf("the team after a refused device: %v", err)
		}
		grant(unpaid, now.Add(-time.Hour), now.Add(30*24*time.Hour))
		if outcome := bind(unpaid); outcome != SidecarBindAppended {
			t.Errorf("the first device after the payment answered %s", outcome)
		}
	})
}

// The buyer of a compute plan is told where the storage stays: with the network's own devices once they hold its log,
// and nothing before the rule that lets them is on.
func TestPlanStorageStaysHomeWithTheLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		noDevice, atHome := server.NewId(), server.NewId()
		for _, networkId := range []server.Id{noDevice, atHome} {
			Testing_CreateNetwork(ctx, networkId, "plan-home-"+networkId.String(), server.NewId())
		}
		testNetworkLogLocalSidecar(t, ctx, atHome, now.Add(-time.Hour))
		for _, rule := range []bool{false, true} {
			restore := Testing_SetNetworkLogLocalSettings(&NetworkLogLocalSettings{CommunityLocal: rule})
			for networkId, want := range map[server.Id]bool{noDevice: false, atHome: rule} {
				if stays, err := NetworkPlanStorageStaysHome(ctx, networkId); err != nil || stays != want {
					t.Errorf("the rule %t: stays %t, want %t, %v", rule, stays, want, err)
				}
			}
			restore()
		}
	})
}
