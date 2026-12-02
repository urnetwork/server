//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/work"
)

const (
	mixedLedgerPackCredits = 10
	mixedLedgerInitial     = 12 * computeLedgerCredit
	mixedLedgerSpend       = 3 * computeLedgerCredit
	mixedLedgerPromotion   = 2 * computeLedgerCredit
	mixedLedgerCap         = 8 * computeLedgerCredit
)

// A Stripe checkout, promo redemption and signed budget approval advance
// while a registered compute_settle job is still running. Each schedule
// loses a broker reply. The interrupted one also loses one network's Redis
// projection during a native compute block stop and start.
func TestComputeMixedLedgerActivityAcrossBrokerRestart(t *testing.T) {
	var listener net.Listener
	var port string
	var tlsConfig *tls.Config
	prepareChild := func() {
		prepareComputePrivacyLogs(t)
		tlsConfig = computeBudgetTLS(t)
	}
	newWorld := func(t testing.TB) *computeLedgerWorld {
		preparedListener, preparedPort := listenForComputeBudget(t)
		t.Cleanup(func() { preparedListener.Close() })
		listener, port = preparedListener, preparedPort
		return newComputeLedgerWorldOnDomain(t, net.JoinHostPort(computeBudgetDomain, port))
	}
	runComputeLedgerStripeTestWithWorld(t, prepareChild, newWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		var route atomic.Pointer[computeBudgetRoute]
		server := startComputeBudgetTLS(listener, tlsConfig, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next := route.Load()
			if next == nil {
				http.NotFound(w, r)
				return
			}
			next.ServeHTTP(w, r)
		}))
		defer server.Close()

		buyers := computeBurstBuyers{}
		checkout := world.buyer(ctx, "mixed-control-checkout")
		disruptedCheckout := world.buyer(ctx, "mixed-interrupted-checkout")
		for _, network := range []*WorldNetwork{checkout, disruptedCheckout} {
			buyers[sidecar.Id(network.NetworkId)] = true
		}
		computeledger.RegisterComputeSpendableService("integration-stripe-mixed", buyers)

		authority := net.JoinHostPort(computeBudgetHost, port)
		control := world.runMixedLedgerSchedule(ctx, "control", checkout, authority, &route, false)
		interrupted := world.runMixedLedgerSchedule(ctx, "interrupted", disruptedCheckout, authority, &route, true)
		if interrupted != control {
			world.t.Fatalf("mixed ledger after restart = %+v, uninterrupted control = %+v", interrupted, control)
		}
		for _, metric := range []string{"POST /v1/checkout/sessions", "POST /v1/payment_intents/{id}/capture"} {
			if got := world.stripe.RequestCount(metric); got != 2 {
				world.t.Fatalf("%s ran %d times across the two signed checkout flows, want 2", metric, got)
			}
		}
	})
}

type mixedLedgerBalance struct {
	available, balance, held, promo int64
	version                         uint64
	state                           sidecar.ComputeAccountState
}

func mixedLedgerBalanceOf(balance *sidecar.ComputeBalance) mixedLedgerBalance {
	return mixedLedgerBalance{
		available: balance.AvailableNanoUsd, balance: balance.BalanceNanoUsd, held: balance.HeldNanoUsd,
		promo: balance.PromoNanoUsd, version: balance.Version, state: balance.State,
	}
}

type mixedLedgerResult struct {
	purchase, charged                        mixedLedgerBalance
	purchased, seedRemaining, promoRemaining int64
	spend, draw, approvedCap                 int64
}

func (self *computeLedgerStripeFixture) runMixedLedgerSchedule(parent context.Context, name string, buyer *WorldNetwork, authority string,
	next *atomic.Pointer[computeBudgetRoute], interrupt bool) mixedLedgerResult {
	t := self.t
	t.Helper()
	ctx, cancel := context.WithCancel(parent)

	// Join the three request workers before the private World closes.
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
		next.Store(nil)
	}()

	charged := self.addNetwork(ctx, "mixed-"+name+"-charged", 2, self.configureDevice)
	networkId := sidecar.Id(charged.NetworkId)
	buyerId := sidecar.Id(buyer.NetworkId)
	buyerClient := self.client(buyer.Owner())
	chargedClient := self.client(charged.Owner())
	seed := self.paidLot(ctx, networkId, mixedLedgerInitial)
	promo := self.promo(ctx, mixedLedgerPromotion)
	approval := newComputeBudgetApproval(ctx, self.computeLedgerWorld, charged)
	agent := sidecar.NewId()
	action, approvalId := approval.approve(ctx, &sidecar.ComputeBudgetRaiseArgs{
		AgentId: &agent, Period: "day", CurrentNanoUsd: 5 * computeLedgerCredit,
		AmountNanoUsd: mixedLedgerCap, Summary: "Raise the test agent's daily budget",
	}, 0)
	settlement := self.settleInference(ctx, charged.Owner(), mixedLedgerSpend)
	ledgerTime := self.clock.Now()

	// Checkout refreshes an existing projection. Warm the empty buyer through
	// the real rebuild so this case can also verify the unrelated cache survives.
	if _, err := computeledger.ComputeRebuild(self.env, ctx, self.settings, buyerId, self.inferenceBudgets); err != nil {
		t.Fatalf("%s: warm the buyer's ledger projection: %v", name, err)
	}
	self.checkMixedBuyerProjection(ctx, buyerId, 0)

	job := work.RegisteredJob(work.ComputeJobSettle)
	if job == nil {
		t.Fatal("compute_settle is absent from the stock job registry")
	}
	shard := computemodel.ComputeOpShard(self.settings, networkId)
	net := self.t3.Net()
	barriers := net.Barriers()
	bookSite := sidecartest.BarrierSite("compute_book.commit.after", "shard:"+strconv.Itoa(int(shard)))
	bookActor := net.Actors().Actor(ctx, "mixed-"+name+"-settlement")
	if err := barriers.Arm(bookSite, bookActor.Name(), 0); err != nil {
		t.Fatal(err)
	}
	bookRun := barriers.Start(bookActor, func() error {
		_, err := job.Run(bookActor.Context(), work.ComputeSettleJobArgs(shard))
		return err
	})
	defer func() {
		bookActor.Kill()
		barriers.AbandonHeld(bookActor.Name())
		<-bookRun.Ended()
	}()
	if err := barriers.AwaitHeldOrEnded(ctx, bookSite, bookActor.Name(), bookRun); err != nil {
		t.Fatalf("%s: wait for the settlement commit: %v", name, err)
	}

	// Hold the broker's actual response outside its server so the block
	// can finish draining. Both schedules replay the same approved action.
	replyReached, releaseReply := make(chan struct{}), make(chan struct{})
	route := &computeBudgetRoute{
		authority: authority,
		upstream:  &worldLb{block: self.Block(worldBlockComputeLedger)},
		beforeLostReply: func(request context.Context) {
			close(replyReached)
			select {
			case <-releaseReply:
			case <-request.Done():
			case <-ctx.Done():
			}
		},
	}
	next.Store(route)
	start, paid, redeemed, raised := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var purchaseIntent string
	var redemption *sidecar.ComputeRedemption
	var first *sidecar.SidecarOutcome
	var purchaseErr, promoErr, raiseErr error
	workers.Go(func() {
		defer close(paid)
		<-start
		purchaseIntent, purchaseErr = self.pay(ctx, buyerClient, &sidecar.ComputeCheckoutArgs{PackCredits: mixedLedgerPackCredits}, "mixed-"+name)
	})
	workers.Go(func() {
		defer close(redeemed)
		<-start
		redemption, promoErr = chargedClient.Redeem(ctx, promo.Code)
	})
	workers.Go(func() {
		defer close(raised)
		<-start
		first, raiseErr = approval.run(ctx, action)
	})
	close(start)
	select {
	case <-ctx.Done():
		t.Fatalf("%s: wait for a committed budget raise: %v", name, ctx.Err())
	case <-raised:
		t.Fatalf("%s: the native effect returned before a successful broker reply: %+v, %v", name, first, raiseErr)
	case <-replyReached:
	}
	<-paid
	<-redeemed
	if purchaseErr != nil || promoErr != nil || redemption == nil || redemption.CreditNanoUsd != mixedLedgerPromotion {
		t.Fatalf("%s: concurrent checkout and redeem: %v, %v, %+v", name, purchaseErr, promoErr, redemption)
	}
	requireComputeBudgetRaiseCount(ctx, t, self.env, networkId, 1)
	t.Logf("%s: signed checkout, redemption and broker budget claim reached storage while compute_settle awaited projection", name)

	agentBudgetKey := computemodel.ComputeBudgetKey(networkId, agent)
	effectKey := sidecar.ApprovalEffectKey(approvalId, action.ActionId(approvalId))
	keyHash := sha256.Sum256([]byte(base64.RawURLEncoding.EncodeToString(effectKey[:])))
	firstSent := route.presentations()
	if len(firstSent) != 1 || firstSent[0].keyHash != keyHash {
		t.Fatalf("%s: the first broker presentation did not use the approved effect key", name)
	}
	row := requireComputeBudgetRaiseResult(ctx, t, self.env, firstSent[0].answer, computemodel.ComputeBudgetRaise{
		ApprovalId: approvalId, EffectKey: computemodel.ComputeBudgetRaiseEffectKeyId(effectKey), NetworkId: networkId,
		SubjectId: agent, Period: computemodel.ComputeBudgetPeriodDay, AmountNanoUsd: mixedLedgerCap, CreateTime: ledgerTime,
	})
	requireComputePrivacyBudgetCap(ctx, t, self.env, agentBudgetKey, row)
	expectedBalance := mixedLedgerInitial - mixedLedgerSpend + mixedLedgerPromotion
	buyerProjection := self.checkMixedBuyerProjection(ctx, buyerId, mixedLedgerPackCredits*computeLedgerCredit)
	if interrupt {
		self.evictMixedLedgerProjection(ctx, charged, buyerId, buyerProjection, agentBudgetKey)
	}
	close(releaseReply)
	if err := barriers.Release(sidecartest.ActorBarrierSite(bookActor.Name(), bookSite)); err != nil {
		t.Fatalf("%s: release settlement: %v", name, err)
	}
	<-raised
	<-bookRun.Ended()
	var refusal *sidecar.ComputeServiceError
	if raiseErr != nil || first == nil || first.State != sidecar.ApprovalOutcomeUncertain ||
		!errors.As(first.Err, &refusal) || refusal.Status != http.StatusBadGateway || bookRun.Err() != nil {
		t.Fatalf("%s: lost budget reply or compute_settle failed: %+v, %v, %v", name, first, raiseErr, bookRun.Err())
	}

	if interrupt {
		if err := self.Start(worldBlockComputeLedger); err != nil {
			self.FailProgress(t, "restart the native compute block", err, nil)
		}
		hold, err := self.holdInference(ctx, charged.Owner(), expectedBalance+1)
		if err != nil || hold == nil || hold.Admitted || hold.Refusal == nil || hold.Refusal.Reason != computeledger.ComputeRefusalBalance {
			t.Fatalf("admission after restart did not rebuild and refuse overspend: %+v, %v", hold, err)
		}
		requireComputePrivacyBudgetCap(ctx, t, self.env, agentBudgetKey, row)
	}
	retry, err := approval.run(ctx, action)
	if err != nil || retry == nil || retry.State != sidecar.ApprovalOutcomeDone || retry.Err != nil {
		t.Fatalf("%s: native budget retry: %+v, %v", name, retry, err)
	}
	requireComputeBudgetRaiseCount(ctx, t, self.env, networkId, 1)
	sent := route.presentations()
	if len(sent) != 2 || sent[0].keyHash != keyHash || sent[1].keyHash != keyHash ||
		!bytes.Equal(sent[0].answer, retry.EffectRef) || !bytes.Equal(sent[1].answer, retry.EffectRef) {
		t.Fatalf("%s: wanted two matching broker successes under the one approved effect key", name)
	}
	requireComputePrivacyBudgetCap(ctx, t, self.env, agentBudgetKey, row)

	// The next registered tick must leave the prior charge and draw as-is.
	if _, err := job.Run(ctx, work.ComputeSettleJobArgs(shard)); err != nil {
		t.Fatalf("%s: replay compute_settle: %v", name, err)
	}
	self.checkCharge(purchaseIntent, mixedLedgerPackCredits*computeLedgerCredit, 0)
	return self.checkMixedLedger(ctx, buyerClient, chargedClient, seed, redemption, settlement, row)
}

func (self *computeLedgerStripeFixture) checkMixedBuyerProjection(ctx context.Context, buyerId sidecar.Id, amount int64) computemodel.ComputeProjection {
	self.t.Helper()
	projection, err := computemodel.ComputeProjectionRead(self.env, ctx, buyerId)
	if err != nil || projection == nil || !projection.Present || projection.Marked || projection.SettledNanoUsd != amount ||
		projection.UnsettledNanoUsd != 0 || projection.HoldsNanoUsd != 0 || projection.PromoNanoUsd != 0 {
		self.t.Fatalf("purchasing network projection for %d nanodollars: %+v, %v", amount, projection, err)
	}
	return *projection
}

func (self *computeLedgerStripeFixture) evictMixedLedgerProjection(ctx context.Context, charged *WorldNetwork, buyerId sidecar.Id,
	buyerProjection computemodel.ComputeProjection, agentBudgetKey string) {
	t := self.t
	t.Helper()
	chargedId := sidecar.Id(charged.NetworkId)
	before, err := computemodel.ComputeProjectionRead(self.env, ctx, chargedId)
	if err != nil || !before.Present || before.UnsettledNanoUsd != mixedLedgerSpend {
		t.Fatalf("expected a readable unbooked projection before eviction: %+v, %v", before, err)
	}
	if err := self.Stop(worldBlockComputeLedger); err != nil {
		self.FailProgress(t, "stop the native compute block with settlement in progress", err, nil)
	}
	if err := self.clearLedgerProjection(ctx, charged); err != nil {
		t.Fatal(err)
	}
	redis, err := self.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	if err := redis.Delete(ctx, []string{agentBudgetKey}); err != nil {
		t.Fatal(err)
	}
	agentFields, err := redis.HashGetAll(ctx, agentBudgetKey)
	if err != nil || len(agentFields) != 0 {
		t.Fatalf("interrupted budget key still has fields: %d, %v", len(agentFields), err)
	}
	gone, err := computemodel.ComputeProjectionRead(self.env, ctx, chargedId)
	if err != nil || gone.Present {
		t.Fatalf("interrupted projection after eviction: %+v, %v", gone, err)
	}
	bystander := self.checkMixedBuyerProjection(ctx, buyerId, buyerProjection.SettledNanoUsd)
	if bystander != buyerProjection {
		t.Fatalf("purchasing network projection changed during another network's eviction: before %+v, after %+v", buyerProjection, bystander)
	}
	t.Log("stopped the compute block and evicted only the charged network's projection and budget keys")
}

func (self *computeLedgerStripeFixture) checkMixedLedger(ctx context.Context, buyer, charged *sidecar.ComputeClient, seed *computemodel.ComputeLot,
	redemption *sidecar.ComputeRedemption, settlement *computeledger.ComputeSettleRequest, raise *computemodel.ComputeBudgetRaise) mixedLedgerResult {
	t := self.t
	t.Helper()
	const paid = mixedLedgerPackCredits * computeLedgerCredit
	const expected = mixedLedgerInitial - mixedLedgerSpend + mixedLedgerPromotion
	purchase, err := buyer.Balance(ctx)
	if err != nil || purchase == nil || purchase.AvailableNanoUsd != paid || purchase.BalanceNanoUsd != paid ||
		purchase.Version != 1 || purchase.PromoNanoUsd != 0 || purchase.HeldNanoUsd != 0 {
		t.Fatalf("checkout balance after signed webhook replay: %+v, %v", purchase, err)
	}
	balance, err := charged.Balance(ctx)
	if err != nil || balance == nil || balance.AvailableNanoUsd != expected || balance.BalanceNanoUsd != expected ||
		balance.PromoNanoUsd != mixedLedgerPromotion || balance.HeldNanoUsd != 0 || balance.Version != 3 {
		t.Fatalf("charged network balance after settlement and promotion: %+v, %v", balance, err)
	}
	// The concurrent checkout and redemption use the fixed ledger time of
	// the broker receipt. Earlier setup and the metered hold can have a
	// different UTC month when the schedule crosses midnight.
	activityMonth := raise.CreateTime.UTC().Format("2006-01")
	purchaseStatement, err := buyer.Statement(ctx, activityMonth)
	if err != nil || purchaseStatement == nil || len(purchaseStatement.Rows) != 0 || len(purchaseStatement.Lots) != 1 {
		t.Fatalf("checkout statement: %+v, %v", purchaseStatement, err)
	}
	purchased := purchaseStatement.Lots[0]
	if purchased == nil || purchased.Market != sidecar.ComputeMarketStripe || purchased.AmountNanoUsd != paid || purchased.RemainingNanoUsd != paid {
		t.Fatalf("checkout statement lot: %+v", purchased)
	}
	charges, err := charged.Charges(ctx, "")
	if err != nil || charges == nil || len(charges.Charges) != 1 || charges.NextCursor != "" ||
		charges.Charges[0] == nil || charges.Charges[0].Charge == nil {
		t.Fatalf("settled charge page after registered job retry: %+v, %v", charges, err)
	}
	charge := charges.Charges[0].Charge
	if charge.ChargeId != settlement.OpKey || charge.Kind != sidecar.ComputeChargeKindInference || charge.AmountNanoUsd != mixedLedgerSpend {
		t.Fatalf("settled charge after registered job retry: %+v", charge)
	}
	seedMonth := seed.CreateTime.UTC().Format("2006-01")
	chargeMonth := charge.StartTime.UTC().Format("2006-01")
	lotCounts := map[string]int{seedMonth: 1}
	lotCounts[activityMonth]++
	rowCounts := map[string]int{chargeMonth: 1}
	months := []string{seedMonth, activityMonth, chargeMonth}
	slices.Sort(months)
	lots := map[sidecar.Id]*sidecar.ComputeLotRow{}
	for _, month := range slices.Compact(months) {
		statement, err := charged.Statement(ctx, month)
		if err != nil || statement == nil || len(statement.Rows) != rowCounts[month] || len(statement.Lots) != lotCounts[month] {
			t.Fatalf("charged network statement for %s: %+v, %v", month, statement, err)
		}
		if month == chargeMonth {
			entry := statement.Rows[0]
			if entry == nil || entry.Row == nil || entry.Row.AmountNanoUsd != mixedLedgerSpend || entry.Row.Count != 1 {
				t.Fatalf("settled usage in the charged network's statement for %s: %+v", month, entry)
			}
		}
		for _, lot := range statement.Lots {
			if lot == nil || lot.CreateTime.UTC().Format("2006-01") != month {
				t.Fatalf("invalid lot in the charged network's statement for %s: %+v", month, lot)
			}
			lots[lot.LotId] = lot
		}
	}
	paidLot, promoLot := lots[seed.LotId], lots[redemption.LotId]
	if paidLot == nil || paidLot.AmountNanoUsd != mixedLedgerInitial || paidLot.RemainingNanoUsd != mixedLedgerInitial-mixedLedgerSpend ||
		promoLot == nil || promoLot.AmountNanoUsd != mixedLedgerPromotion || promoLot.RemainingNanoUsd != mixedLedgerPromotion {
		t.Fatalf("charged network's purchase and promo lots: %+v, %+v", paidLot, promoLot)
	}

	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	var drawAmount int64
	err = db.Tx(ctx, func(tx operator.DbTx) error {
		draws, err := computemodel.ComputeChargeDrawsInTx(self.env, ctx, tx, []operator.Id{settlement.OpKey})
		if err != nil {
			return err
		}
		rows := draws[settlement.OpKey]
		if len(rows) != 1 || rows[0].LotId != seed.LotId || rows[0].DrawIndex != 0 || rows[0].AmountNanoUsd != mixedLedgerSpend {
			return fmt.Errorf("settled charge did not draw exactly once from its original paid lot: %+v", rows)
		}
		drawAmount = rows[0].AmountNanoUsd
		return nil
	}, operator.DbReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	projection, err := computemodel.ComputeProjectionRead(self.env, ctx, settlement.NetworkId)
	if err != nil || !projection.Present || projection.Marked || projection.SettledNanoUsd != expected ||
		projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != 0 {
		t.Fatalf("settled projection after mixed activity: %+v, %v", projection, err)
	}
	return mixedLedgerResult{
		purchase: mixedLedgerBalanceOf(purchase), charged: mixedLedgerBalanceOf(balance), purchased: purchased.RemainingNanoUsd,
		seedRemaining: paidLot.RemainingNanoUsd, promoRemaining: promoLot.RemainingNanoUsd, spend: charge.AmountNanoUsd,
		draw: drawAmount, approvedCap: raise.AmountNanoUsd,
	}
}
