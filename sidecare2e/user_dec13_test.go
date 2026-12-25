//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-13 (QD-1738, QD-1739, QD-1774, QD-1776): the hourly balance check pages below three days and the operator fills
// the account to seven, five and fourteen where a provider is paid by hand. A payment nobody recorded stops all of
// them, on the platform and at the isolated signer, until two operators clear that stop. The operators' steps are those
// of `sidecarctl compute chains`, which this binary cannot link.
package sidecare2e

import (
	"context"
	"math/big"
	"slices"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	// The life of an approval where one is left to lapse, in place of 24 hours.
	userDec13Window     = 5 * time.Second
	userDec13AlarmCount = "urnetwork_compute_alarms_total"
)

// DEC-13 from the balance check's first page to the two operators who clear the stop.
func TestE2eUserDec13(t *testing.T) {
	requireLoopbackOnly(t, "DEC-13's payment stop")
	run := newUserVariantRun(t, "DEC-13", "default")
	closing := newCaseClose(t, "DEC-13", nil)
	closing.leaveOut("the case counts each payment signed and made for Dana's searches after every step (requirePaid)", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case holds what Dana is charged to her answered searches (requireCharged)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the operators' acts stand in the stop's own two states, which the case reads after each, and Dana signs nothing but searches", sidecartest.CaseCheckRecord)
	const query = "what Dana searched for"
	closing.settings.Privacy.UnshownKindReasons[query] = "an answer lists what was found and not what was asked"
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		// the broker counts it at each read of the signer while a stop stands, so how often is the clock's
		if err := closing.Surprises().Expect("each strange payment stops them all until two operators clear it", sidecartest.CaseSurpriseAlarm,
			`\{kind=`+computeservice.ComputeAlarmChainStopped+`\} rose by [0-9]+$`, 1, 1); err != nil {
			t.Fatal(err)
		}
		// each pass with the signer's link down pages that the signer has not heard the decision
		if err := closing.Surprises().Expect("the case takes the signer's link down while a stop stands", sidecartest.CaseSurpriseAlarm,
			`\{kind=compute_chain_stop_delivery\} rose by [0-9]+$`, 1, 1); err != nil {
			t.Fatal(err)
		}
		// so does a pull of the signer's reports, whose ten seconds may or may not end while the link is down
		if err := closing.Surprises().Expect("the case takes the link down over which the broker pulls the signer's reports every ten seconds", sidecartest.CaseSurpriseAlarm,
			`\{kind=search_report_pull\} rose by [0-9]+$`, 0, 1); err != nil {
			t.Fatal(err)
		}
		for _, text := range append(userPay7Query().Queries, userPay7Query().Objective) {
			closing.Plant(closing.currentCapture(), query, text)
		}
		payer := newUserPay7Payer(ctx, world)
		caller := world.addCallers(ctx, "dana-payment-stop", 1)[0]
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		// the treasury's hours pass on a clock of its own
		ledger := *world.computeLedgerWorld
		ledger.clock = sidecartest.NewFakeClock(world.clock.Now())
		treasury, removeTreasury := newUserPay5Treasury(ctx, t, &ledger, computemodel.ComputeUtcDay(ledger.clock.Now()).AddDate(0, 0, 1))
		defer removeTreasury()
		stopped := &userDec13Stop{t: t, closing: closing, world: world, caller: caller, db: db, payer: payer, treasury: treasury,
			stop: computeservice.NewComputeChainStop(db), search: payer.admitSearch(ctx, caller), run: run}

		stopped.replenish(ctx)
		// every signature the operator made is on record, so the watch finds nothing
		stopped.watch(ctx, 0)
		stopped.requireSearch(ctx)

		// A thief of the treasury's coldkey moves its TAO while the broker cannot reach the signer.
		payer.cut.Store(true)
		coldkey, _ := treasury.config.MintColdkey()
		treasury.chain.Endow(coldkey, 3*computeservice.GammaRaoPerTao)
		if _, err := treasury.chain.StrangeTransfer(coldkey, treasury.chain.SyntheticAccount("dec-13 stranger"), computeservice.GammaRaoPerTao); err != nil {
			t.Fatal(err)
		}
		stopped.watch(ctx, 1)
		incident := stopped.status(ctx)
		if incident.Revision != 1 || incident.RecordedBy != "compute_chain_stop_watch" || incident.SignerRevision != 0 {
			t.Fatalf("the hourly watch recorded %+v", incident)
		}
		stopped.requirePaused(ctx, "in the hour of the strange payment", incident)
		stopped.requireSigner(ctx, 0, false)
		// neither process forgets its own state, and the signer is told once the link is back
		stopped.restart(ctx)
		stopped.requirePaused(ctx, "restarted with the link down", incident)
		stopped.requireSigner(ctx, 0, false)
		payer.cut.Store(false)
		stopped.awaitAcknowledged(ctx, 1)
		payer.requireRefused(ctx)
		payer.cut.Store(true)
		stopped.restart(ctx)
		stopped.requirePaused(ctx, "restarted once both were stopped", incident)
		stopped.requireSigner(ctx, 1, false)
		payer.requireRefused(ctx)
		payer.cut.Store(false)

		// 3. Every approval short of two operators' own for this stop, in time, leaves it standing.
		operators := newUserPayOperators(t, "operator-one", "operator-two")
		cleared := stopped.clear(ctx, operators, incident)
		stopped.requireSearch(ctx)

		// The same from the web search payer: its own watcher finds a transfer that no search made.
		payer.cut.Store(true)
		stranger := computetest.NewFakeEvmKey(t.Name(), "stranger").Address()
		if _, err := payer.base.Transfer(computetest.FakeEvmAddress(payer.address), stranger, big.NewInt(1)); err != nil {
			t.Fatal(err)
		}
		if result, err := payer.signer.Load().Watch(ctx); err != nil || !result.Stopped {
			t.Fatalf("the signer's watch answered %+v, %v", result, err)
		}
		if payer.metrics.Value(userDec13AlarmCount, searchsigner.SearchSignerAlarmPayerTransfer) == 0 {
			t.Fatal("the signer's watch paged nobody")
		}
		payer.requireRefused(ctx)
		stopped.restart(ctx)
		payer.requireRefused(ctx)
		stopped.requireSigner(ctx, 2, true)
		if state := stopped.status(ctx); state.Revision != 2 {
			t.Fatalf("the platform stopped with no word from the signer: %+v", state)
		}
		payer.cut.Store(false)
		stopped.awaitAcknowledged(ctx, 3)
		automatic := stopped.status(ctx)
		if automatic.RecordedBy != "searchsigner" || automatic.IncidentId == incident.IncidentId {
			t.Fatalf("the signer's incident is recorded as %+v", automatic)
		}
		stopped.requirePaused(ctx, "after the payer's strange transfer", automatic)
		payer.cut.Store(true)
		stopped.restart(ctx)
		stopped.requirePaused(ctx, "restarted with the payer's incident", automatic)
		stopped.requireSigner(ctx, 3, true)
		payer.cut.Store(false)

		// The first incident's approvals are of no use to this one. Two operators' new ones clear the platform's half, and
		// the payer's own incident stops it again until an operator has seen to the payer's key.
		roster := operators.roster("")
		for _, old := range cleared {
			stopped.refuse(ctx, "an approval of the incident before", roster, old, automatic)
		}
		stopped.approve(ctx, operators, automatic)
		stopped.awaitAcknowledged(ctx, 5)
		last := stopped.status(ctx)
		if last.RecordedBy != "searchsigner" || last.IncidentId == automatic.IncidentId {
			t.Fatalf("the payer's standing incident is recorded as %+v", last)
		}
		// the operator's restart, once settlement has passed the strange transfer
		payer.settle(ctx, 0)
		if err := payer.signer.Load().Restart(ctx); err != nil {
			t.Fatal(err)
		}
		stopped.approve(ctx, operators, last)
		stopped.awaitAcknowledged(ctx, 6)
		stopped.restart(ctx)
		stopped.requireSigner(ctx, 6, false)
		if state := stopped.status(ctx); state.Revision != 6 || state.SignerRevision != 6 {
			t.Fatalf("the platform after both sides cleared: %+v", state)
		}
		stopped.requireSearch(ctx)
		stopped.requireCharged(ctx)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Dana's searches, the treasury and the stop over both: the platform's row and the isolated signer's.
type userDec13Stop struct {
	t        testing.TB
	closing  *caseClose
	world    *directComputeWorld
	caller   *directComputeCaller
	db       operator.Db
	payer    *userPay7Payer
	treasury *userPay5Treasury
	stop     *computeservice.ComputeChainStop
	search   *sidecar.WebSearchClient
	// Dana's searches that were answered.
	paid int
	// loses the broker's answer to one of them in a chaos run
	run *userVariantRun
}

// The treasury's next hour begins, and its chain finalizes what that hour gives it time for.
func (self *userDec13Stop) hour() {
	self.treasury.hour++
	self.treasury.ledger.clock.AdvanceTo(self.treasury.start.Add(time.Duration(self.treasury.hour) * time.Hour))
	self.treasury.chain.CatchUp()
}

// 1. Balances at exactly the page's line and a nano-dollar under it, through the hourly check, and the operator's
// answer to each page.
func (self *userDec13Stop) replenish(ctx context.Context) {
	t, treasury := self.t, self.treasury
	t.Helper()
	engy, saygm, lium := computeservice.ComputeProviderIdEngy, computeservice.ComputeProviderIdSaygm, computeservice.ComputeProviderIdLium
	accounts := []struct {
		id      computeservice.ComputeProviderId
		daily   int64
		page    int64
		topUpTo int64
		// Its hours below the line. Engy's account opens there and the others come to it in the second hour.
		hours []int
	}{
		{id: engy, daily: computeLedgerCredit, page: 3, topUpTo: 7, hours: []int{1, 2}},
		{id: saygm, daily: 2 * computeLedgerCredit, page: 3, topUpTo: 7, hours: []int{2}},
		// paid by hand
		{id: lium, daily: computeLedgerCredit, page: 5, topUpTo: 14, hours: []int{2}},
	}
	charge := func(id computeservice.ComputeProviderId, nanoUsd int64) {
		t.Helper()
		if err := treasury.accounts[id].charge(nanoUsd); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range accounts[1:] {
		charge(account.id, treasury.accounts[account.id].held()-account.page*account.daily)
	}
	check := func() {
		t.Helper()
		self.hour()
		if err := treasury.run(ctx, work.ComputeJobProviderBalance); err != nil {
			t.Fatalf("hour %d balance check: %v", treasury.hour, err)
		}
		for _, account := range accounts {
			want := slices.Contains(account.hours, treasury.hour)
			if paged := treasury.metrics.Value(computeservice.ComputeProviderBalancePageMetric, string(account.id)) == 1; paged != want {
				t.Fatalf("hour %d with %d of %s's %d a day: paged %t, want %t", treasury.hour, treasury.accounts[account.id].held(), account.id, account.daily, paged, want)
			}
		}
	}
	check()
	for _, account := range accounts[1:] {
		charge(account.id, 1)
	}
	check()
	treasury.desk(ctx, 0)
	for _, account := range accounts {
		payments, target := treasury.paid[account.id], account.topUpTo*account.daily
		if len(payments) != 1 || payments[0].AmountNanoUsd != target-payments[0].heldBefore {
			t.Fatalf("the operator answered %s's page with %d payments, want one up to %d", account.id, len(payments), target)
		}
		least := target
		if payments[0].sitting != nil {
			// what the venue, the chain and the pool take of the sitting
			least -= payments[0].AmountNanoUsd * userPay5TopupLoss / 10_000
		}
		if held := treasury.accounts[account.id].held(); held < least || target < held {
			t.Fatalf("%s's account holds %d after its top-up, want %d days of %d", account.id, held, account.topUpTo, account.daily)
		}
	}
	check()
	for _, account := range accounts {
		if got := treasury.pagedHours[account.id]; !slices.Equal(got, account.hours) {
			t.Fatalf("%s paged in the hours %v, want %v", account.id, got, account.hours)
		}
	}
}

// The next hourly watch of the treasury's wallets pages pages times, and always about a stop.
func (self *userDec13Stop) watch(ctx context.Context, pages int) {
	t := self.t
	t.Helper()
	self.hour()
	clear(self.treasury.alarms)
	if err := self.treasury.run(ctx, work.ComputeJobChainStopWatch); err != nil {
		t.Fatal(err)
	}
	if self.treasury.alarms[computeservice.ComputeAlarmChainStopped] != pages || len(self.treasury.alarms) != min(pages, 1) {
		t.Fatalf("the wallet watch paged %v, want %d stops", self.treasury.alarms, pages)
	}
	if standing, err := self.stop.Standing(ctx); err != nil || standing != (0 < pages) {
		t.Fatalf("the wallet watch left the stop standing %t: %v", standing, err)
	}
}

// The stop as the operators' command reads it.
func (self *userDec13Stop) status(ctx context.Context) *computemodel.ComputeChainStopState {
	self.t.Helper()
	state, err := self.stop.Status(ctx)
	if err != nil || state == nil {
		self.t.Fatalf("read the platform's stop: %+v, %v", state, err)
	}
	return state
}

// Dana searches, once, and the gateway is paid once.
func (self *userDec13Stop) requireSearch(ctx context.Context) {
	t := self.t
	t.Helper()
	disturbed := self.run.Disturb(t, self.world.World, uint64(self.paid), 3, userLostBrokerAnswer(1, "/v1/search/authorize"))
	answer, err := self.search.Search(ctx, userPay7Query())
	disturbed()
	if err != nil || answer == nil || len(answer.Results) == 0 {
		t.Fatalf("Dana's search %d with payments running: %+v, %v", self.paid+1, answer, err)
	}
	for _, result := range answer.Results {
		self.closing.Screens().Showed("laptop", "a search", result.Title+" "+result.Url)
	}
	self.closing.Screens().Says("laptop", "a search", answer.Results[0].Url)
	self.paid++
	self.payer.requirePaid(ctx, self.paid)
	self.payer.settle(ctx, 1)
}

// Admission is closed: Dana's search is refused with nothing signed or paid for it, and so is the operator's top-up.
func (self *userDec13Stop) requirePaused(ctx context.Context, phase string, incident *computemodel.ComputeChainStopState) {
	t := self.t
	t.Helper()
	answer, err := self.search.Search(ctx, userPay7Query())
	if answer != nil || sidecar.WebSearchErrorCode(err) != sidecar.WebSearchCodePaused {
		t.Fatalf("%s: a search answered %+v, %v, want paused", phase, answer, err)
	}
	self.closing.Screens().Showed("laptop", "a search with payments stopped", err.Error())
	self.closing.Screens().Says("laptop", "a search with payments stopped", string(sidecar.WebSearchCodePaused))
	self.payer.requirePaid(ctx, self.paid)
	requireUserPayStopped(ctx, t, self.stop, self.treasury.config, incident)
}

// What the signer's own store holds: the last decision of the operators it was told, and an incident of its own.
func (self *userDec13Stop) requireSigner(ctx context.Context, revision int64, incident bool) {
	t := self.t
	t.Helper()
	held, own := int64(-1), false
	err := self.db.Tx(ctx, func(tx operator.DbTx) error {
		rows, err := tx.Query(ctx, `SELECT revision, EXISTS (SELECT 1 FROM search_signer_cursor WHERE name = 'stop') FROM search_signer_operator_stop`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := rows.Scan(&held, &own); err != nil {
				return err
			}
		}
		return rows.Err()
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly)
	if err != nil || held != revision || own != incident {
		t.Fatalf("the signer holds revision %d and an incident of its own %t, want %d and %t: %v", held, own, revision, incident, err)
	}
	if want := incident || revision%2 != 0; self.payer.signer.Load().Stopped() != want {
		t.Fatalf("the signer at revision %d with an incident of its own %t is stopped %t", held, own, !want)
	}
}

// The broker and the signer are new processes over their stores.
func (self *userDec13Stop) restart(ctx context.Context) {
	self.t.Helper()
	self.payer.restart(ctx)
	if err := self.world.Restart(worldBlockComputeLedger); err != nil {
		self.t.Fatal(err)
	}
	self.world.awaitBroker(ctx)
	self.world.awaitCaller(ctx, self.caller.device)
}

// Both sides hold revision, and the platform knows the signer does.
func (self *userDec13Stop) awaitAcknowledged(ctx context.Context, revision int64) {
	t := self.t
	t.Helper()
	userRecoveryWait(ctx, t, "both sides of the payment stop", func() (bool, error) {
		state, err := self.stop.Status(ctx)
		return err == nil && state.Revision == revision && state.SignerRevision == revision, err
	})
	if stopped := self.payer.signer.Load().Stopped(); stopped != (revision%2 != 0) {
		t.Fatalf("the signer acknowledged revision %d and is stopped %t", revision, stopped)
	}
}

// Refuses clear, which must change nothing of the standing stop.
func (self *userDec13Stop) refuse(ctx context.Context, name string, roster *computeservice.ComputeChainOperators, approval *computeservice.ComputeChainClear, incident *computemodel.ComputeChainStopState) {
	t := self.t
	t.Helper()
	before := self.status(ctx)
	if state, err := self.stop.Clear(ctx, roster, approval); err == nil {
		t.Errorf("%s was accepted: %+v", name, state)
	}
	if after := self.status(ctx); after.Revision != incident.Revision || after.IncidentId != incident.IncidentId || after.FirstBy != before.FirstBy || after.SecondBy != "" {
		t.Fatalf("%s changed the stop from %+v to %+v", name, before, after)
	}
}

// Refuses each approval that lacks something, then clears incident. The two approvals that cleared it are the answer.
func (self *userDec13Stop) clear(ctx context.Context, operators *userPayOperators, incident *computemodel.ComputeChainStopState) []*computeservice.ComputeChainClear {
	t := self.t
	t.Helper()
	roster, brief := operators.roster(""), operators.roster(userDec13Window.String())
	one, two := operators.names[0], operators.names[1]
	// one operator's keys do not make a second operator
	shared := "operators:\n" + operators.line(one, one) + operators.line(two, one)
	if keys, err := computeservice.ParseComputeChainOperators([]byte(shared)); err == nil {
		t.Errorf("a roster gave one key to two operators: %+v", keys)
	}
	first := operators.sign(one, incident.IncidentId, *incident.SetTime)
	unsigned := func(edit func(*computeservice.ComputeChainClear)) *computeservice.ComputeChainClear {
		approval := *first
		edit(&approval)
		return &approval
	}
	other := operators.sign(one, sidecar.NewId().String(), *incident.SetTime)
	// the stop has stood for longer than the brief window by now, or does before long
	userRecoveryWait(ctx, t, "the first approval to pass its window", func() (bool, error) {
		return userDec13Window < time.Since(*incident.SetTime), nil
	})
	for _, refused := range []struct {
		name     string
		roster   *computeservice.ComputeChainOperators
		approval *computeservice.ComputeChainClear
	}{
		{name: "an approval with no roster to check it", approval: first},
		{name: "an approval with no ML-DSA signature", roster: roster, approval: unsigned(func(approval *computeservice.ComputeChainClear) { approval.MldsaSignature = nil })},
		{name: "an approval with no SSH signature", roster: roster, approval: unsigned(func(approval *computeservice.ComputeChainClear) { approval.SshSignature = nil })},
		{name: "one operator's signatures under the other's name", roster: roster, approval: unsigned(func(approval *computeservice.ComputeChainClear) { approval.By = two })},
		{name: "an approval of another incident", roster: roster, approval: other},
		{name: "another incident's approval renamed to this one", roster: roster, approval: &computeservice.ComputeChainClear{By: one, Env: other.Env,
			IncidentId: incident.IncidentId, Signed: other.Signed, SshSignature: other.SshSignature, MldsaSignature: other.MldsaSignature}},
		{name: "an expired approval", roster: brief, approval: first},
		{name: "an approval from before the stop", roster: roster, approval: operators.sign(one, incident.IncidentId, incident.SetTime.Add(-time.Second))},
	} {
		self.refuse(ctx, refused.name, refused.roster, refused.approval, incident)
	}
	if state, err := self.stop.Clear(ctx, roster, first); err != nil || state.Revision != incident.Revision || state.FirstBy != one {
		t.Fatalf("the first operator's approval: %+v, %v", state, err)
	}
	self.refuse(ctx, "the first operator's approval, twice", roster, first, incident)
	self.refuse(ctx, "a second approval by the first operator", roster, operators.sign(one, incident.IncidentId, time.Now().UTC()), incident)
	// The first approval passes its window, so the second operator's is the first now, and the stop stands.
	second := operators.sign(two, incident.IncidentId, time.Now().UTC())
	if state, err := self.stop.Clear(ctx, brief, second); err != nil || state.Revision != incident.Revision || state.FirstBy != two || state.SecondBy != "" {
		t.Fatalf("an approval beside an expired one: %+v, %v", state, err)
	}
	self.requirePaused(ctx, "with one approval in time", incident)
	last := operators.sign(one, incident.IncidentId, time.Now().UTC())
	if state, err := self.stop.Clear(ctx, roster, last); err != nil || state.Revision != incident.Revision+1 || state.FirstBy != two || state.SecondBy != one {
		t.Fatalf("two operators' approvals: %+v, %v", state, err)
	}
	self.awaitAcknowledged(ctx, incident.Revision+1)
	self.requireSigner(ctx, incident.Revision+1, false)
	return []*computeservice.ComputeChainClear{second, last}
}

// Two operators approve incident's clear.
func (self *userDec13Stop) approve(ctx context.Context, operators *userPayOperators, incident *computemodel.ComputeChainStopState) {
	t := self.t
	t.Helper()
	roster := operators.roster("")
	for i, by := range operators.names {
		state, err := self.stop.Clear(ctx, roster, operators.sign(by, incident.IncidentId, time.Now().UTC()))
		if err != nil || state.Revision != incident.Revision+int64(i) {
			t.Fatalf("%s's approval: %+v, %v", by, state, err)
		}
	}
}

// Dana paid for her answered searches alone.
func (self *userDec13Stop) requireCharged(ctx context.Context) {
	t := self.t
	t.Helper()
	client := self.world.client(self.caller.device)
	userRecoveryWait(ctx, t, "the searches' settlement", func() (bool, error) {
		balance, err := client.Balance(ctx)
		return err == nil && balance.HeldNanoUsd == 0, err
	})
	self.world.book(ctx, self.caller.device.Sidecar().Identity().NetworkId, self.paid)
	want := directFixtureFunding - int64(self.paid)*userPay7SearchPrice
	if balance, err := client.Balance(ctx); err != nil || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want {
		t.Fatalf("Dana's wallet after %d searches is %+v, want %d: %v", self.paid, balance, want, err)
	}
}
