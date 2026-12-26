//go:build sidecar_pending

package controller

import (
	"net/http"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// This binary doesn't link api, which registers the check for its process, so a test puts its own here.
var (
	testBuyGrantOnce sync.Once
	testBuyGrant     func(caller *handler.ComputeApiCaller) bool
)

// One member and their device as the checkout's rights read them.
type testBuyGrantState struct {
	memberId  sidecar.Id
	sidecarId sidecar.Id
}

func (self *testBuyGrantState) SidecarRow(sidecarId sidecar.Id) *bridge.SidecarRow {
	if sidecarId != self.sidecarId {
		return nil
	}
	return &bridge.SidecarRow{SidecarId: sidecarId.Bytes(), MemberId: self.memberId.Bytes()}
}

func (self *testBuyGrantState) Member(memberId sidecar.Id) *bridge.MemberRow {
	if memberId != self.memberId {
		return nil
	}
	return &bridge.MemberRow{MemberId: memberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER}
}

func (self *testBuyGrantState) GivenRights(memberId sidecar.Id) sidecar.MemberRights { return 0 }

func (self *testBuyGrantState) Consented(sidecarId sidecar.Id) bool { return true }

// A Member's rule for compute:buy ends after their checkout began and before Stripe took the payment. The payment is
// credited to the network, once, and the checkout route refuses their next one.
func TestAPaymentBegunUnderABuyRuleIsCreditedAfterTheRuleEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		compute := newTestComputeStripeEnv(tb)
		networkId, _ := compute.network()
		view := sidecartest.NewFakeAclView()
		memberId := view.AddMember(bridge.MemberRole_MEMBER_ROLE_MEMBER)
		state := &testBuyGrantState{memberId: memberId, sidecarId: view.AddDevice(memberId)}
		group, ends := sidecar.NewId(), compute.clock.Now().Add(10*time.Minute)
		acl, err := sidecar.NewAclState(&protocol.AclRows{
			HasDocument: true,
			Atoms:       []*protocol.AclAtom{{Atom: group.Bytes(), MemberIds: [][]byte{memberId.Bytes()}}},
			Rules: []*protocol.AclRule{{RuleId: sidecar.NewId().Bytes(), SrcAtoms: [][]byte{group.Bytes()}, Expires: ends.UnixMilli(),
				Targets: []*protocol.AclTarget{{ComputeResource: protocol.AclComputeResource_ACL_COMPUTE_RESOURCE_BUY}},
				Actions: []uint32{uint32(protocol.AclAction_ACL_ACTION_BUY)}}},
		}, view)
		if err != nil {
			tb.Fatal(err)
		}
		testBuyGrantOnce.Do(func() {
			handler.RegisterComputeBuyGrant(func(caller *handler.ComputeApiCaller) bool { return testBuyGrant != nil && testBuyGrant(caller) })
		})
		testBuyGrant = func(caller *handler.ComputeApiCaller) bool {
			return caller.NetworkId == operator.Id(networkId) && handler.ComputeApiBuyGranted(state, acl, caller, compute.clock.Now())
		}
		defer func() { testBuyGrant = nil }()
		caller, err := handler.NewComputeApiSidecarCaller(state, networkId, state.sidecarId)
		if err != nil {
			tb.Fatal(err)
		}
		if !caller.MayBuy() {
			tb.Fatal("a Member the rule names may not buy")
		}
		session := compute.checkout(&sidecarcontroller.ComputeCheckoutRequest{NetworkId: networkId, MemberId: *caller.MemberId, Credits: 50})

		compute.clock.Advance(20 * time.Minute)
		if caller.MayBuy() {
			tb.Fatal("the rule lets them buy after its end")
		}
		intentId := compute.fake.pay(session.SessionId, "fp_synthetic_rule_ended")
		compute.deliver(compute.fake.intentEvent("payment_intent.amount_capturable_updated", intentId))
		for range 2 {
			compute.deliver(compute.fake.intentEvent("payment_intent.succeeded", intentId))
		}
		if lot := compute.lot(intentId); lot == nil || lot.NetworkId != operator.Id(networkId) || lot.AmountNanoUsd != 50*model.ComputeCreditNanoUsd {
			tb.Fatalf("the payment begun under the rule credited %+v", lot)
		}
		for _, route := range handler.ComputeApiRoutes(nil) {
			if route.Method != http.MethodPost || route.Path != "/compute/checkout" {
				continue
			}
			calls := compute.fake.callTotal()
			if answer := route.Serve(compute.ctx, caller, nil, []byte(`{"credits":50}`)); answer.Status != http.StatusForbidden || compute.fake.callTotal() != calls {
				tb.Fatalf("a new checkout after the rule's end answered %d %s", answer.Status, answer.Body)
			}
			return
		}
		tb.Fatal("no checkout route")
	})
}
