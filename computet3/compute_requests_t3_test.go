//go:build sidecar_pending

package computet3

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// TIER-13. A role change without a new device changes visibility. An
// upgrade clears covered requests without clearing the others or waiting
// for the requesting app. Each remaining field expires on its own clock.
func TestComputePlanRequestsFollowTheCurrentRoleAndPlan(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		now := time.Date(2027, time.January, 13, 12, 0, 0, 0, time.UTC)
		n := newComputeT3Clocked(t3, now)
		network, device, member := server.NewId(), server.NewId(), server.NewId()
		caller := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialSidecar, NetworkId: network, SidecarId: &device, MemberId: &member, Role: bridge.MemberRole_MEMBER_ROLE_MEMBER, NetworkTier: "free"}
		post := func(body string) error {
			_, err := handler.ComputeRequestHandler(n.env, t3.ctx, caller, &handler.ComputeApiRequest{Body: []byte(body)})
			return err
		}
		for _, input := range []string{`{"action":"body of my email"}`, `{"action":"model","prompt":"private"}`, `{"action":"model","member_id":"owner"}`} {
			if post(input) == nil {
				t.Fatal("accepted work or a forged identity")
			}
		}
		for _, input := range []string{`{"action":"model"}`, `{"action":"enclave"}`, `{"action":"model"}`} {
			if err := post(input); err != nil {
				t.Fatal(err)
			}
		}
		public, err := handler.ComputePublicTiersOf(n.env, t3.ctx, &model.ComputePriceList{})
		if err != nil {
			t.Fatal(err)
		}
		read := func(role bridge.MemberRole, size int) *sidecar.ComputeTiers {
			t.Helper()
			caller.Role = role
			result, err := handler.ComputePrivateTiersOf(n.env, t3.ctx, caller, public)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			answer := &sidecar.ComputeTiers{}
			if err := json.Unmarshal(data, answer); err != nil {
				t.Fatal(err)
			}
			if len(answer.Requests) != size {
				t.Fatalf("role %v received %d requests, want %d", role, len(answer.Requests), size)
			}
			return answer
		}
		if plan := read(bridge.MemberRole_MEMBER_ROLE_MEMBER, 0).NetworkPlan; plan != "community" {
			t.Fatalf("a Community network's plan is %q", plan)
		}
		// credit and the plans have an answer each
		computeT3SpendableOnce.Do(func() {
			controller.RegisterComputeSpendableService("computet3_test_spendable", computeT3SpendableSale)
		})
		for _, sale := range []struct{ credit, enclaves bool }{{}, {credit: true}, {credit: true, enclaves: true}} {
			if sale.credit {
				computeT3SpendableSale.open(network)
			}
			computeT3SpendableSale.enclaves(network, sale.enclaves)
			if tiers := read(bridge.MemberRole_MEMBER_ROLE_MEMBER, 0); tiers.CreditOpen != sale.credit || tiers.SalesOpen != sale.enclaves {
				t.Fatalf("with %+v: plans on sale %t, credit %t", sale, tiers.SalesOpen, tiers.CreditOpen)
			}
		}
		// a tier nobody read: the sheet is refused, and says no plan
		unread := *caller
		unread.NetworkTier = ""
		var refusal *handler.ComputeApiRefusal
		if answer, err := handler.ComputePrivateTiersOf(n.env, t3.ctx, &unread, public); answer != nil || !errors.As(err, &refusal) ||
			refusal.Status != http.StatusServiceUnavailable || refusal.Code != handler.ComputeApiRefusalUnavailable {
			t.Fatalf("a sheet with no tier read: %+v, %v", answer, err)
		}
		read(bridge.MemberRole_MEMBER_ROLE_OWNER, 2)
		read(bridge.MemberRole_MEMBER_ROLE_ADMIN, 0)
		read(bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 2)
		db, err := n.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		err = db.Tx(t3.ctx, func(tx operator.DbTx) error {
			return model.ComputeTierPutInTx(n.env, t3.ctx, tx, &model.ComputeTier{
				NetworkId: network, Tier: model.ComputeTierLevelMini, Market: model.ComputeMarketStripe,
				MarketRef: "sub_request", PeriodStart: now, PeriodEnd: now.AddDate(0, 1, 0), State: model.ComputeTierStateActive,
			}, now)
		})
		if err != nil {
			t.Fatal(err)
		}
		answer := read(bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 1)
		request := answer.Requests[0]
		if request.MemberId != member.String() || request.Action != "model" || request.Plan != "pro" || answer.Period.Tier != "mini" ||
			answer.NetworkPlan != "network_pro" {
			t.Fatal("wrong member, action, suggested plan or network plan")
		}
		n.clock.AdvanceTo(now.Add(time.Hour))
		caller.Role = bridge.MemberRole_MEMBER_ROLE_MEMBER
		if err := post(`{"action":"search"}`); err != nil {
			t.Fatal(err)
		}
		n.clock.AdvanceTo(now.Add(7 * 24 * time.Hour))
		if read(bridge.MemberRole_MEMBER_ROLE_OWNER, 1).Requests[0].Action != "search" {
			t.Fatal("refreshing a second field retained the first")
		}
		n.clock.AdvanceTo(now.Add(7*24*time.Hour + time.Hour))
		read(bridge.MemberRole_MEMBER_ROLE_OWNER, 0)
	})
}

// TIER-2. The device whose store holds the plan is answered to the members who may buy, and to no other. A Stripe
// plan has none, and a report about another subscription names none.
func TestComputeTiersNameTheStoresDeviceToBuyers(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		now := time.Date(2027, time.January, 13, 12, 0, 0, 0, time.UTC)
		n := newComputeT3Clocked(t3, now)
		network, phone, tablet, device, member := server.NewId(), server.NewId(), server.NewId(), server.NewId(), server.NewId()
		public, err := handler.ComputePublicTiersOf(n.env, t3.ctx, &model.ComputePriceList{})
		if err != nil {
			t.Fatal(err)
		}
		put := func(market model.ComputeMarket, ref string) {
			t.Helper()
			db, err := n.env.Db()
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Tx(t3.ctx, func(tx operator.DbTx) error {
				return model.ComputeTierPutInTx(n.env, t3.ctx, tx, &model.ComputeTier{
					NetworkId: network, Tier: model.ComputeTierLevelPro, Market: market, MarketRef: ref,
					PeriodStart: now, PeriodEnd: now.AddDate(0, 1, 0), State: model.ComputeTierStateActive,
				}, now)
			}); err != nil {
				t.Fatal(err)
			}
		}
		shown := func(role bridge.MemberRole, want *server.Id) {
			t.Helper()
			caller := &handler.ComputeApiCaller{Credential: handler.ComputeApiCredentialSidecar, NetworkId: network, SidecarId: &device, MemberId: &member, Role: role, NetworkTier: "pro"}
			result, err := handler.ComputePrivateTiersOf(n.env, t3.ctx, caller, public)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			answer := &sidecar.ComputeTiers{}
			if err := json.Unmarshal(data, answer); err != nil {
				t.Fatal(err)
			}
			period := answer.Period
			if period == nil || period.StoreDevice != "" || (period.StoreSidecarId == nil) != (want == nil) ||
				(want != nil && *period.StoreSidecarId != sidecar.Id(*want)) {
				t.Fatalf("%v is shown the period %+v, want the device %v", role, period, want)
			}
		}
		put(model.ComputeMarketAppStore, "2000000000000301")
		for _, report := range []struct {
			ref   string
			id    server.Id
			named bool
		}{
			{ref: "2000000000000999", id: tablet},
			{ref: "2000000000000301", id: phone, named: true},
			{ref: "2000000000000301", id: tablet},
		} {
			named, err := model.ComputeTierReport(n.env, t3.ctx, network, model.ComputeMarketAppStore, report.ref, report.id)
			if err != nil || named != report.named {
				t.Fatalf("the report of %s: %t, %v", report.ref, named, err)
			}
		}
		for role, want := range map[bridge.MemberRole]*server.Id{
			bridge.MemberRole_MEMBER_ROLE_OWNER: &phone, bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN: &phone,
			bridge.MemberRole_MEMBER_ROLE_ADMIN: nil, bridge.MemberRole_MEMBER_ROLE_MEMBER: nil,
		} {
			shown(role, want)
		}
		if _, err := model.ComputeTierReport(n.env, t3.ctx, network, model.ComputeMarketStripe, "sub_store", phone); err == nil {
			t.Fatal("Stripe's plan took a store's device")
		}
		put(model.ComputeMarketStripe, "sub_store")
		shown(bridge.MemberRole_MEMBER_ROLE_OWNER, nil)
	})
}
