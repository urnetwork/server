//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// CTEST-M12-05 exercises the ledger through enrolled devices and the real API
// mounts. Test producers use the same ledger functions as payment adapters and
// metered compute services.

package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecart3"
)

const computeLedgerCredit = computemodel.ComputeCreditNanoUsd

// Supplies synthetic credentials to the real compute API's ledger key reader.
func (self *computeLedgerWorld) installLedgerKeys() {
	self.t.Helper()
	newKey := func() string {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			self.t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(key)
	}
	contents := fmt.Appendf(nil, "payer_hash_key: %s\npromo_hash_key: %s\n", newKey(), newKey())
	self.closes = append(self.closes, server.Vault.PushSimpleResource(controller.ComputeLedgerSecretsResourceName, contents))
}

// Creates a single-use code through the operator's ledger entry point.
func (self *computeLedgerWorld) promo(ctx context.Context, amount int64) *computeledger.ComputePromoCreated {
	self.t.Helper()
	created, err := computeledger.ComputeCreatePromo(self.env, ctx, self.settings, computeledger.ComputeRegisteredLedgerSecrets(), &computeledger.ComputePromoCreate{
		Campaign:       "integration",
		AmountNanoUsd:  amount,
		RedeemMaxCount: 1,
		LastDay:        self.clock.Now().AddDate(0, 0, 1),
		ForNetwork:     true,
		CreatedBy:      "test-operator",
		Reason:         "ledger fixture",
	})
	if err != nil {
		self.t.Fatalf("issue promotion: %v", err)
	}
	return created
}

// Seeds a paid lot by the real purchase-credit entry point without a store
// transaction; this is setup for the promotion and spend tests.
func (self *computeLedgerWorld) paidLot(ctx context.Context, networkId sidecar.Id, amount int64) *computemodel.ComputeLot {
	self.t.Helper()
	credited, err := computeledger.ComputeCreditLot(self.env, ctx, self.settings, &computeledger.ComputeCreditRequest{
		NetworkId:     networkId,
		Kind:          computemodel.ComputeLotKindPurchase,
		Market:        computemodel.ComputeMarketGooglePlay,
		MarketRef:     "integration-" + networkId.String(),
		AmountNanoUsd: amount,
	})
	if err != nil || !credited.Credited || !credited.Projected {
		self.t.Fatalf("seed paid lot: %+v, %v", credited, err)
	}
	return credited.Lot
}

// Retrying a promotion on another device credits one lot. A second code,
// another network, the daily limit and the exact lapse boundary are checked
// independently using the ledger's clock.
func TestComputePromoRedemptionRules(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		world.installLedgerKeys()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		network := world.addNetwork(ctx, "promo-owner", 2, nil)
		otherNetwork := world.addNetwork(ctx, "promo-other", 1, nil)
		owner := world.client(network.Owner())
		secondDevice := world.client(network.Clients[1])
		otherOwner := world.client(otherNetwork.Owner())
		amount := 3 * computeLedgerCredit
		first := world.promo(ctx, amount)
		second := world.promo(ctx, amount)
		expires := world.clock.Now().Add(world.settings.PromoLapse)
		redeemed, err := owner.Redeem(ctx, first.Code)
		if err != nil || redeemed.LotId == (sidecar.Id{}) || redeemed.CreditNanoUsd != amount || !redeemed.ExpireTime.Equal(expires) {
			t.Fatalf("first redemption: %+v, %v", redeemed, err)
		}
		retry, err := secondDevice.Redeem(ctx, first.Code)
		if err != nil || retry.LotId != redeemed.LotId || retry.CreditNanoUsd != amount || !retry.ExpireTime.Equal(expires) {
			t.Fatalf("the second device's retry: %+v, %v", retry, err)
		}
		_, err = owner.Redeem(ctx, second.Code)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalRedeemedRecently)
		_, err = otherOwner.Redeem(ctx, first.Code)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalCodeEnded)
		_, err = owner.Refund(ctx, redeemed.LotId)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalNotRefundable)

		world.paidLot(ctx, sidecar.Id(otherNetwork.NetworkId), world.settings.DailyLoadNanoUsd)
		_, err = otherOwner.Redeem(ctx, second.Code)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalDailyLimit)

		world.clock.Advance(world.settings.PromoRetryWindow + time.Millisecond)
		_, err = secondDevice.Redeem(ctx, first.Code)
		requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalCodeRedeemed)
		world.clock.AdvanceTo(expires.Add(-time.Millisecond))
		before, err := computeledger.ComputeLapsePromos(world.env, ctx, world.settings)
		if err != nil || before.LotCount != 0 {
			t.Fatalf("lapse just before expiry: %+v, %v", before, err)
		}
		balance, err := owner.Balance(ctx)
		if err != nil || balance.PromoNanoUsd != amount || balance.BalanceNanoUsd != amount || balance.Version != 1 {
			t.Fatalf("balance after retries and refusals: %+v, %v", balance, err)
		}
		world.clock.AdvanceTo(expires)
		lapsed, err := computeledger.ComputeLapsePromos(world.env, ctx, world.settings)
		if err != nil || lapsed.LotCount != 1 || lapsed.NetworkCount != 1 || lapsed.LapsedNanoUsd != amount {
			t.Fatalf("lapse at expiry: %+v, %v", lapsed, err)
		}
		balance, err = secondDevice.Balance(ctx)
		if err != nil || balance.PromoNanoUsd != 0 || balance.BalanceNanoUsd != 0 || balance.Version != 2 {
			t.Fatalf("balance after lapse: %+v, %v", balance, err)
		}
	})
}

// Resolves an inference operation's default budgets for admission and rebuild.
func (self *computeLedgerWorld) inferenceBudgets(_ context.Context, subjects *computeledger.ComputeBudgetSubjects) ([]*computemodel.ComputeBudgetLine, error) {
	return computemodel.ComputeDefaultBudgetLines(self.settings, &computemodel.ComputeBudgetCaller{
		SidecarId: subjects.SidecarId,
		AgentId:   subjects.AgentId,
	})
}

// Takes an inference hold through the ledger's normal admission and rebuild.
func (self *computeLedgerWorld) holdInference(ctx context.Context, device *sidecart3.T3Device, amount int64) (*computeledger.ComputeHoldAnswer, error) {
	identity := device.Sidecar().Identity()
	lines, err := self.inferenceBudgets(ctx, &computeledger.ComputeBudgetSubjects{SidecarId: identity.SidecarId})
	if err != nil {
		return nil, err
	}
	return computeledger.ComputeHold(self.env, ctx, self.settings, &computeledger.ComputeHoldRequest{
		NetworkId:      identity.NetworkId,
		Kind:           computemodel.ComputeChargeKindInference,
		Path:           computemodel.ComputeHoldPathTee,
		SubjectRef:     sidecar.NewId(),
		SidecarId:      identity.SidecarId,
		MemberId:       &device.MemberId,
		Provider:       1,
		HoldNanoUsd:    amount,
		ReserveNanoUsd: amount,
		Lines:          lines,
		Budgets:        self.inferenceBudgets,
	})
}

// Takes a real ledger hold and prepares its synthetic metered outcome.
func (self *computeLedgerWorld) prepareInference(ctx context.Context, device *sidecart3.T3Device, amount int64) (*computeledger.ComputeSettleRequest, error) {
	hold, err := self.holdInference(ctx, device, amount)
	if err != nil {
		return nil, err
	}
	if !hold.Admitted || hold.OpKey == (sidecar.Id{}) {
		return nil, fmt.Errorf("inference hold was not admitted: %+v", hold.Refusal)
	}
	return &computeledger.ComputeSettleRequest{
		NetworkId: device.Sidecar().Identity().NetworkId,
		OpKey:     hold.OpKey,
		Path:      computemodel.ComputeHoldPathTee,
		Budgets:   self.inferenceBudgets,
		Outcome: &computeledger.ComputeOutcome{
			Units:         computemodel.ComputeUnits{InputTokens: 100, OutputTokens: 20},
			AmountNanoUsd: amount,
			CostNanoUsd:   amount / 2,
			EndTime:       hold.StartTime,
			SettleTime:    hold.StartTime,
		},
	}, nil
}

// Reports an operation twice and checks the replay keeps its committed outcome.
func (self *computeLedgerWorld) reportInference(ctx context.Context, settlement *computeledger.ComputeSettleRequest, projected bool) error {
	for _, want := range []computeledger.ComputeSettleState{computeledger.ComputeSettleSettled, computeledger.ComputeSettleRepeat} {
		answer, err := computeledger.ComputeSettle(self.env, ctx, self.settings, settlement)
		if err != nil {
			return err
		}
		if answer.State != want || answer.Projected != projected || answer.Outcome == nil || answer.Outcome.AmountNanoUsd != settlement.Outcome.AmountNanoUsd {
			return fmt.Errorf("inference settlement returned %+v, want state %s, projected %t and amount %d", answer, want, projected, settlement.Outcome.AmountNanoUsd)
		}
	}
	return nil
}

// Runs a hold and its reports without an intervening disruption.
func (self *computeLedgerWorld) settleInference(ctx context.Context, device *sidecart3.T3Device, amount int64) *computeledger.ComputeSettleRequest {
	self.t.Helper()
	settlement, err := self.prepareInference(ctx, device, amount)
	if err != nil {
		self.t.Fatalf("inference hold: %v", err)
	}
	// Redis stamps the hold even while the ledger's clock is frozen.
	self.clock.AdvanceTo(settlement.Outcome.EndTime)
	if err := self.reportInference(ctx, settlement, true); err != nil {
		self.t.Fatal(err)
	}
	return settlement
}

// Books the pending operations of a network's shard once.
func (self *computeLedgerWorld) book(ctx context.Context, networkId sidecar.Id, want int) {
	self.t.Helper()
	booked, err := computeledger.ComputeBook(self.env, ctx, self.settings, computemodel.ComputeOpShard(self.settings, networkId))
	if err != nil || booked.BookedCount != want {
		self.t.Fatalf("book compute charges: %+v, %v, want %d", booked, err, want)
	}
}

// Books what the networks' settled charges wait for, each of their shards once, and counts them. Networks can share a
// shard, so one network's pass may book another's.
func (self *computeLedgerWorld) bookNetworks(ctx context.Context, networkIds ...sidecar.Id) int {
	self.t.Helper()
	count := 0
	shards := map[int16]bool{}
	for _, networkId := range networkIds {
		shard := computemodel.ComputeOpShard(self.settings, networkId)
		if shards[shard] {
			continue
		}
		shards[shard] = true
		booked, err := computeledger.ComputeBook(self.env, ctx, self.settings, shard)
		if err != nil {
			self.t.Fatalf("book shard %d's compute charges: %v", shard, err)
		}
		count += booked.BookedCount
	}
	return count
}

// The Owner sees both members' settled charges, net of the Owner's refund. The
// invited Member sees only their own charges and cannot issue a refund. A tagged
// device cannot redeem an otherwise valid code.
func TestComputeSpendViewMatchesCharges(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		world.installLedgerKeys()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.OwnerDeviceCount = 1
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("create team: %v", err)
		}
		ownerDevice := team.Owner.Devices()[0]
		person, err := world.NewPerson(ctx, "compute-member")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, ownerDevice, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, person, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, ownerDevice, member); err != nil {
			t.Fatal(err)
		}
		devices, err := team.AddMemberDevices(ctx, member, invite, 1)
		if err != nil {
			t.Fatal(err)
		}
		tagged, err := team.AddTagged(ctx, ownerDevice, settings.Tags[0], 1)
		if err != nil {
			t.Fatal(err)
		}
		world.awaitApiProjection(ctx, tagged[0])
		memberDevice := devices[0]
		owner := world.client(ownerDevice)
		memberClient := world.client(memberDevice)
		amount := 20 * computeLedgerCredit
		lot := world.paidLot(ctx, sidecar.Id(team.NetworkId), amount)
		_, err = memberClient.Refund(ctx, lot.LotId)
		requireComputeRefusal(t, err, http.StatusForbidden, handler.ComputeApiRefusalRoleRequired)
		promo := world.promo(ctx, computeLedgerCredit)
		_, err = world.client(tagged[0]).Redeem(ctx, promo.Code)
		requireComputeRefusal(t, err, http.StatusForbidden, sidecar.ComputeRefusalMayNotBuy)

		ownerCharge := world.settleInference(ctx, ownerDevice, 2*computeLedgerCredit)
		memberCharge := world.settleInference(ctx, memberDevice, 3*computeLedgerCredit)
		networkId := sidecar.Id(team.NetworkId)
		world.book(ctx, networkId, 2)
		refund, err := computeledger.ComputeRefundCharge(world.env, ctx, world.settings, &computeledger.ComputeRefundChargeRequest{
			NetworkId: &networkId, ChargeId: ownerCharge.OpKey, AmountNanoUsd: computeLedgerCredit,
		})
		if err != nil || refund.Write == nil || !refund.Write.Written {
			t.Fatalf("book the Owner's refund: %+v, %v", refund, err)
		}
		world.book(ctx, networkId, 1)
		world.book(ctx, networkId, 0)
		balance, err := owner.Balance(ctx)
		if err != nil || balance.AvailableNanoUsd != amount-4*computeLedgerCredit || balance.HeldNanoUsd != 0 || balance.PromoNanoUsd != 0 {
			t.Fatalf("reconciled balance: %+v, %v", balance, err)
		}
		wantMember := sidecar.ComputeSpendFigures{AmountNanoUsd: 3 * computeLedgerCredit, Count: 1, Units: sidecar.ComputeUnits{InputTokens: 100, OutputTokens: 20}}
		wantOwner := sidecar.ComputeSpendFigures{AmountNanoUsd: computeLedgerCredit, RefundedNanoUsd: computeLedgerCredit, Count: 1, Units: wantMember.Units}
		ownerDays := map[string]sidecar.ComputeSpendFigures{
			ownerCharge.Outcome.EndTime.UTC().Format(time.DateOnly): {AmountNanoUsd: 2 * computeLedgerCredit, Count: 1, Units: wantOwner.Units},
		}
		refundDay := refund.Write.StartTime.UTC().Format(time.DateOnly)
		refundedDay := ownerDays[refundDay]
		refundedDay.AmountNanoUsd -= computeLedgerCredit
		refundedDay.RefundedNanoUsd += computeLedgerCredit
		ownerDays[refundDay] = refundedDay
		memberDays := map[string]sidecar.ComputeSpendFigures{memberCharge.Outcome.EndTime.UTC().Format(time.DateOnly): wantMember}
		ownerSpend := computeMemberSpend{total: wantOwner, days: ownerDays}
		memberSpend := computeMemberSpend{total: wantMember, days: memberDays}
		all, err := owner.Spend(ctx, sidecar.ComputeSpendByMember)
		if err != nil {
			t.Fatalf("read the Owner's spend: %v", err)
		}
		checkComputeSpend(t, all, sidecar.ComputeSpendFigures{
			AmountNanoUsd: 4 * computeLedgerCredit, RefundedNanoUsd: computeLedgerCredit, Count: 2,
			Units: sidecar.ComputeUnits{InputTokens: 200, OutputTokens: 40},
		}, map[sidecar.Id]computeMemberSpend{ownerDevice.MemberId: ownerSpend, member.MemberId: memberSpend})
		own, err := memberClient.Spend(ctx, sidecar.ComputeSpendByMember)
		if err != nil {
			t.Fatalf("read the Member's spend: %v", err)
		}
		checkComputeSpend(t, own, wantMember, map[sidecar.Id]computeMemberSpend{member.MemberId: memberSpend})
	})
}

// The exact lifetime and UTC-day figures expected for one member.
type computeMemberSpend struct {
	total sidecar.ComputeSpendFigures
	days  map[string]sidecar.ComputeSpendFigures
}

// Checks the lifetime and daily figures and the exact set of member rows.
func checkComputeSpend(t testing.TB, spend *sidecar.ComputeSpendView, total sidecar.ComputeSpendFigures, members map[sidecar.Id]computeMemberSpend) {
	t.Helper()
	if len(spend.Lines) != 1 || spend.Lines[0].Kind != sidecar.ComputeChargeKindInference ||
		*spend.AllTotal != total || *spend.Lines[0].Total != total || spend.HeldNanoUsd != 0 ||
		computeSpendWindowTotal(spend.AllDays) != total {
		t.Fatalf("spend totals: %+v, want %+v", spend.AllTotal, total)
	}
	rows := spend.Lines[0].Rows
	if len(rows) != len(members) {
		t.Fatalf("spend has %d member rows, want %d", len(rows), len(members))
	}
	for _, row := range rows {
		if row.Row.MemberId == nil {
			t.Fatal("member breakdown includes the network's own line")
		}
		member := *row.Row.MemberId
		want, ok := members[member]
		if !ok || *row.Row.Total != want.total {
			t.Fatalf("spend for member %s: %+v, want %+v", member, row.Row.Total, want.total)
		}
		for index, day := range spend.Days {
			if got := *row.Row.Days[index]; got != want.days[day] {
				t.Fatalf("spend for member %s on %s: %+v, want %+v", member, day, got, want.days[day])
			}
		}
		delete(members, member)
	}
}

// Checks daily sums independently of whether the run straddles UTC midnight.
func computeSpendWindowTotal(days []*sidecar.ComputeSpendFigures) sidecar.ComputeSpendFigures {
	var total sidecar.ComputeSpendFigures
	for _, day := range days {
		total.AmountNanoUsd += day.AmountNanoUsd
		total.RefundedNanoUsd += day.RefundedNanoUsd
		total.Count += day.Count
		total.Units.InputTokens += day.Units.InputTokens
		total.Units.OutputTokens += day.Units.OutputTokens
		total.Units.CachedTokens += day.Units.CachedTokens
		total.Units.Seconds += day.Units.Seconds
		total.Units.EgressBytes += day.Units.EgressBytes
		total.Units.Searches += day.Units.Searches
	}
	return total
}
