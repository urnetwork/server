//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M13-06: one web search from the device's tool to the network's charge (DESIGN-COMPUTE §21).

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Everything the broker's process has counted, as its /metrics would answer.
func searchProcessMetrics() ([]byte, error) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	for _, family := range families {
		body.WriteString(family.String())
		body.WriteByte('\n')
	}
	return body.Bytes(), nil
}

// How often this process paged for kind.
func searchBrokerAlarms(t testing.TB, kind string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	count := 0.0
	for _, family := range families {
		if family.GetName() != "urnetwork_compute_alarms_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "kind" && label.GetValue() == kind {
					count += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return count
}

// Requires the broker's refusal of a raw authorization request.
func requireSearchBrokerRefusal(t testing.TB, what string, err error, code string, reason string) *sidecar.ComputeServiceError {
	t.Helper()
	var refusal *sidecar.ComputeServiceError
	if !errors.As(err, &refusal) || refusal.Code != code || refusal.Reason != reason {
		t.Fatalf("%s: the broker answered %v, want %s (%s)", what, err, code, reason)
	}
	return refusal
}

// Finalizes what is mined, lets the signer and the broker finish it, and books what was charged.
func (self *computeSearchWorld) finishSearches(ctx context.Context, wantBooked int, networkIds ...sidecar.Id) {
	self.t.Helper()
	self.finalize()
	self.awaitAnswered(ctx)
	if booked := self.bookNetworks(ctx, networkIds...); booked != wantBooked {
		self.t.Fatalf("%d charges were booked, want %d", booked, wantBooked)
	}
}

// Moves the clock past every open authorization's window and lets the chain say none of them was used.
func (self *computeSearchWorld) lapseSearches(ctx context.Context) {
	self.t.Helper()
	settings := sidecar.DefaultWebSearchSettings()
	self.clock.Advance(settings.WindowAfter + 2*settings.AuthorizationGrain)
	self.base.Mine(1)
	self.finalize()
	self.awaitAnswered(ctx)
}

// A person's first search waits for the gateway's disclosure and the network's clause, and until both stand nothing of it
// leaves the device. The next one is offered a price,
// admitted, signed for the device's own nonce, paid and served, and the network is charged once, when Base has
// finalized the payment. The broker holds the offer to the policy's ceiling and the catalog's price, and the network to
// its budgets, its day and its rate. Outcomes reach the broker as an hour's counts of every network together, and no
// word of a search reaches its log or its metrics.
func TestComputeSearchEndToEnd(t *testing.T) {
	// a process of its own writes its log to files, which the scan reads
	if !inComputeTlsChild(t) {
		return
	}
	logDir := prepareComputePrivacyLogs(t)
	runComputeSearchCase(t, 15*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		device := world.addSearchDevices(ctx, "search-owner", 1)[0]
		networkId := device.networkId()
		world.publishClause()

		// The disclosure comes before a byte leaves, the clause before anything is held.
		var disclosure *sidecar.DisclosureRequiredError
		if answer, err := device.search(ctx, "an observatory before the disclosure"); !errors.As(err, &disclosure) || disclosure.Id != "search:parallel" || disclosure.Version != 1 {
			t.Fatalf("a search before the disclosure answered %+v, %v", answer, err)
		}
		if requests := world.parallel.Requests(); len(requests) != 0 {
			t.Fatalf("%d requests reached the gateway before the disclosure", len(requests))
		}
		device.acknowledge(ctx)
		// the device reads the clause first and shows it, and the broker holds nothing for a device that asks all the same
		var required *sidecar.WebSearchTermsError
		if err := device.requireRefused(ctx, "an observatory before the clause", sidecar.WebSearchCodeTermsRequired); !errors.As(err, &required) ||
			required.Terms == nil || required.Terms.WebSearchClause == nil || required.Terms.WebSearchClause.Version != 1 {
			t.Fatalf("a search before the clause showed no terms: %v", err)
		}
		if _, err := device.authorize(ctx, searchFixtureAmount); searchRefusalReason(err) != computeservice.ComputeSearchOffReasonClause {
			t.Fatalf("an authorization before the clause was refused with %v", err)
		}
		if requests := world.parallel.Requests(); len(requests) != 0 {
			t.Fatalf("a search before the clause left %d requests at the gateway, the last %+v", len(requests), requests[len(requests)-1])
		}
		world.requireCount(ctx, "operations before the clause", 0, `SELECT count(*) FROM compute_op`)
		world.acceptClause(ctx, device)

		// One served search: a 402, then the same connection pays exactly what was offered for the device's own nonce.
		minute := world.nextMinute()
		answer := device.requireSearch(ctx, "the first served observatory")
		payment := answer.Stub.Payments[0]
		requests := world.parallel.Requests()
		if len(requests) != 2 || requests[0].Payment != nil || requests[0].Status != http.StatusPaymentRequired || requests[0].Offer == nil ||
			requests[1].Payment == nil || requests[1].Status != http.StatusOK || requests[0].ConnectionId != requests[1].ConnectionId {
			t.Fatalf("the served search made %d requests: %+v", len(requests), requests)
		}
		paid := requests[1].Payment.Authorization
		if paid.From != computetest.FakeEvmAddress(world.line.Payer) || paid.To.ChecksumHex() != requests[0].Offer.PayTo && paid.To.Hex() != requests[0].Offer.PayTo ||
			paid.Value.Uint64() != searchFixtureAmount || hex.EncodeToString(paid.Nonce[:]) != payment.Nonce ||
			paid.ValidAfter != uint64(minute.Add(-time.Minute).Unix()) || paid.ValidBefore != uint64(minute.Add(2*time.Minute).Unix()) {
			t.Fatalf("the payment %+v does not match the offer %+v for the minute %s", paid, requests[0].Offer, minute)
		}
		if op := device.op(ctx, payment); op.State != computemodel.ComputeOpStateOpen || op.HoldNanoUsd != searchFixturePrice || !op.StartTime.Equal(minute) {
			t.Fatalf("the paid search is held as %+v", op)
		}
		device.requireBalance(ctx, "paid and not final", 0, searchFixturePrice)

		// Mined is not final: passes that read the chain before its finalized head moves count nothing.
		passes := func() float64 {
			return world.metrics.Value("urnetwork_compute_signer_job_passes_total", searchsigner.SearchSignerJobSettle, "ok")
		}
		mined := passes()
		world.driveUntil(ctx, "two settlement passes over the unfinalized block", func() (bool, error) { return mined+2 <= passes(), nil })
		world.requireSignerDay(ctx, minute, 1, 0, 0, 0)
		device.requireBalance(ctx, "mined and not final", 0, searchFixturePrice)
		world.finishSearches(ctx, 1, networkId)
		device.requireBalance(ctx, "final", searchFixturePrice, 0)
		world.requireSignerDay(ctx, minute, 1, 1, 1, 0)
		charges := world.chargesByOperation(ctx, device.device)
		if len(charges) != 1 {
			t.Fatalf("one search made %d charges", len(charges))
		}
		for _, charge := range charges {
			if charge.Kind != sidecar.ComputeChargeKindWebSearch || charge.AmountNanoUsd != searchFixturePrice || charge.Units.Searches != 1 ||
				hex.EncodeToString(charge.SubjectRef.Bytes()) != payment.RequestId || charge.AgentId == nil || *charge.AgentId != device.agentId || !charge.StartTime.Equal(minute) {
				t.Fatalf("the search was charged as %+v", charge)
			}
		}

		// The ceiling and the catalog's price each bound an offer a device should never have taken.
		_, err := device.authorize(ctx, 2*searchFixtureAmount)
		requireSearchBrokerRefusal(t, "past the ceiling", err, string(computeservice.ComputeRefusalInvalid), computeservice.ComputeSearchInvalidReasonCeiling)
		_, err = device.authorize(ctx, searchFixtureAmount+searchFixtureAmount/5)
		requireSearchBrokerRefusal(t, "past the catalog's price", err, string(computeservice.ComputeRefusalInvalid), computeservice.ComputeSearchInvalidReasonPrice)

		// The agent's own daily budget is one unit short of a search. Another agent's is not. The room is another call's
		// open hold, which may come back, so the search is told to wait.
		filler := world.holdAgentBudget(ctx, device, device.agentId, world.settings.DefaultAgentDayNanoUsd-2*searchFixturePrice+1)
		if reason := searchRefusalReason(device.requireRefused(ctx, "an observatory past the agent's budget", sidecar.WebSearchCodeInsufficientQuota)); reason != sidecar.InferQuotaReasonHeld {
			t.Fatalf("a search past the room an open call left in the agent's budget was refused for %q", reason)
		}
		if _, err := device.searchAs(ctx, sidecar.NewId(), "an observatory for another agent"); err != nil {
			t.Fatalf("another agent's search met the first agent's budget: %v", err)
		}
		if state, err := computeledger.ComputeRelease(world.env, ctx, world.settings, networkId, filler); err != nil || state != computeledger.ComputeReleaseReleased {
			t.Fatalf("release the filler hold: %s, %v", state, err)
		}
		device.requireSearch(ctx, "an observatory within the agent's budget")

		// The network's day: three searches stand, so a cap of three takes no fourth until a review lifts it.
		searchCap := int64(3)
		if _, err := computeledger.ComputeSetSearchCapOverride(world.env, ctx, world.settings, networkId, &searchCap); err != nil {
			t.Fatal(err)
		}
		world.nextMinute()
		world.nextMinute()
		refusal := requireSearchBrokerRefusal(t, "past the day's cap", device.requireRefused(ctx, "an observatory past the day", sidecar.WebSearchCodeRateLimited),
			string(computeservice.ComputeRefusalRateLimited), computeservice.ComputeSearchRateLimitedReasonDay)
		if untilMidnight := minute.Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(world.clock.Now()); refusal.RetryAfter < untilMidnight-time.Minute || untilMidnight+time.Minute < refusal.RetryAfter {
			t.Fatalf("the day's cap asks to come back in %s, midnight is in %s", refusal.RetryAfter, untilMidnight)
		}
		if _, err := computeledger.ComputeSetSearchCapOverride(world.env, ctx, world.settings, networkId, nil); err != nil {
			t.Fatal(err)
		}
		world.finishSearches(ctx, 2, networkId)
		device.requireBalance(ctx, "after the day's cap", 3*searchFixturePrice, 0)

		// The payer's window takes ten searches a second, and the network's rate two a second after its burst of twenty:
		// ten, ten and the four its rate earned back in the two seconds between.
		world.nextMinute()
		world.nextMinute()
		admitted := []int{}
		for second := range 3 {
			count := 0
			for {
				_, err := device.authorize(ctx, searchFixtureAmount)
				if err == nil {
					count += 1
					continue
				}
				reason := computeservice.ComputeSearchRateLimitedReasonGlobal
				if second == 2 {
					reason = computeservice.ComputeSearchRateLimitedReasonRate
				}
				requireSearchBrokerRefusal(t, "past the rate", err, string(computeservice.ComputeRefusalRateLimited), reason)
				break
			}
			admitted = append(admitted, count)
			world.clock.Advance(time.Second)
		}
		if admitted[0] != 10 || admitted[1] != 10 || admitted[2] != 4 {
			t.Fatalf("three seconds admitted %v searches, want 10, 10 and 4", admitted)
		}
		device.requireBalance(ctx, "at the rate's limit", 3*searchFixturePrice, 24*searchFixturePrice)
		world.lapseSearches(ctx)
		device.requireBalance(ctx, "after unused authorizations lapsed", 3*searchFixturePrice, 0)

		// Another agent has spent the same share of its day. That room does not come back before midnight.
		spender := sidecar.NewId()
		world.spendAgentBudget(ctx, device, spender, world.settings.DefaultAgentDayNanoUsd-searchFixturePrice+1)
		if _, err := device.searchAs(ctx, spender, "an observatory past the spent budget"); sidecar.WebSearchErrorCode(err) != sidecar.WebSearchCodeInsufficientQuota || searchRefusalReason(err) != sidecar.InferQuotaReasonBudget {
			t.Fatalf("a search past the agent's spent budget answered %v", err)
		}

		// Outcomes ride the next authorization of each network's device and reach the store as one hour's counts.
		world.requireSearchOutcomeHours(ctx, device)
		world.requireNoSearchText(ctx, logDir)
	})
}

// Reserves amount of agentId's daily budget on the device for another call.
func (self *computeSearchWorld) holdAgentBudget(ctx context.Context, device *searchFixtureDevice, agentId sidecar.Id, amount int64) sidecar.Id {
	self.t.Helper()
	identity := device.device.Sidecar().Identity()
	subjects := &computeledger.ComputeBudgetSubjects{NetworkId: identity.NetworkId, SidecarId: identity.SidecarId, AgentId: &agentId}
	lines, err := self.inferenceBudgets(ctx, subjects)
	if err != nil {
		self.t.Fatal(err)
	}
	hold, err := computeledger.ComputeHold(self.env, ctx, self.settings, &computeledger.ComputeHoldRequest{
		NetworkId: identity.NetworkId, Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee,
		SubjectRef: sidecar.NewId(), SidecarId: identity.SidecarId, AgentId: &agentId, Provider: 1,
		HoldNanoUsd: amount, ReserveNanoUsd: amount, Lines: lines, Budgets: self.inferenceBudgets,
	})
	if err != nil || !hold.Admitted {
		self.t.Fatalf("hold the agent's budget: %+v, %v", hold, err)
	}
	return hold.OpKey
}

// Charges agentId amount for one completed call on the device.
func (self *computeSearchWorld) spendAgentBudget(ctx context.Context, device *searchFixtureDevice, agentId sidecar.Id, amount int64) {
	self.t.Helper()
	opKey := self.holdAgentBudget(ctx, device, agentId, amount)
	now := self.clock.Now()
	answer, err := computeledger.ComputeSettle(self.env, ctx, self.settings, &computeledger.ComputeSettleRequest{
		NetworkId: device.networkId(), OpKey: opKey, Path: computemodel.ComputeHoldPathTee,
		Outcome: &computeledger.ComputeOutcome{
			Units: computemodel.ComputeUnits{InputTokens: 1000, OutputTokens: 1000}, AmountNanoUsd: amount, CostNanoUsd: amount / 2, EndTime: now, SettleTime: now,
		},
	})
	if err != nil || answer.State != computeledger.ComputeSettleSettled {
		self.t.Fatalf("settle the agent's call: %+v, %v", answer, err)
	}
}

// Two networks' devices report what became of their searches with their next one. The hourly job moves the hour's counts
// into rows that name an hour and a class alone.
func (self *computeSearchWorld) requireSearchOutcomeHours(ctx context.Context, first *searchFixtureDevice) {
	self.t.Helper()
	second := self.addSearchers(ctx, "search-neighbor", 1)[0]
	self.clock.AdvanceTo(self.clock.Now().UTC().Truncate(time.Hour).Add(time.Hour + 5*time.Second))
	hour := self.clock.Now().UTC().Truncate(time.Hour)
	reported := map[computemodel.ComputeSearchOutcome]int64{}
	for _, device := range []*searchFixtureDevice{first, second} {
		before, _ := device.broker.admitted()
		self.parallel.Script(&computetest.FakeParallelStep{Outcome: computetest.FakeParallelUpstreamFailure})
		device.requireRefused(ctx, "an observatory the gateway fails", sidecar.WebSearchCodeProviderError)
		device.requireSearch(ctx, "an observatory after the failure")
		requests, _ := device.broker.admitted()
		for _, request := range requests[len(before):] {
			reported[computemodel.ComputeSearchOutcomeOk] += int64(request.GetOutcomes().GetOk())
			reported[computemodel.ComputeSearchOutcomeProviderError] += int64(request.GetOutcomes().GetProviderError())
			reported[computemodel.ComputeSearchOutcomeTimeout] += int64(request.GetOutcomes().GetTimeout())
			reported[computemodel.ComputeSearchOutcomeRefused] += int64(request.GetOutcomes().GetRefused())
		}
	}
	if reported[computemodel.ComputeSearchOutcomeProviderError] != 2 || reported[computemodel.ComputeSearchOutcomeOk] == 0 {
		self.t.Fatalf("the devices reported %v with their searches", reported)
	}
	job, err := computeservice.NewComputeSearchOutcomesJob(&computeservice.ComputeSearchOutcomesJobArgs{
		ComputeSearchJobArgs: computeservice.ComputeSearchJobArgs{Env: self.env, Clock: self.clock},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if moved, err := job.Run(ctx); err != nil || len(moved.Hours) != 0 && moved.Hours[len(moved.Hours)-1].Hour.Equal(hour) {
		self.t.Fatalf("the open hour's outcomes moved early: %+v, %v", moved, err)
	}
	self.clock.AdvanceTo(hour.Add(2 * time.Hour))
	if _, err := job.Run(ctx); err != nil {
		self.t.Fatalf("move the hour's outcomes: %v", err)
	}
	counts, err := computemodel.ComputeSearchOutcomeHourOf(self.env, ctx, hour)
	if err != nil {
		self.t.Fatal(err)
	}
	for _, outcome := range computemodel.ComputeSearchOutcomes {
		if counts[outcome] != reported[outcome] {
			self.t.Fatalf("the hour holds %v, the two networks' devices reported %v", counts, reported)
		}
	}
}

// No objective, query or excerpt of any search reached the broker's logs, its metrics, its rows or its Redis.
func (self *computeSearchWorld) requireNoSearchText(ctx context.Context, logDir string) {
	self.t.Helper()
	capture, report := captureComputePrivacyStores(ctx, self.t, logDir)
	metrics, err := searchProcessMetrics()
	if err != nil {
		self.t.Fatal(err)
	}
	capture.Add(sidecartest.PrivacyClassLog, "broker metrics", metrics)
	capture.Add(sidecartest.PrivacyClassLog, "broker service log", []byte(self.serviceLog.text()))
	for _, line := range self.metrics.Dump() {
		capture.Add(sidecartest.PrivacyClassLog, "signer metrics", []byte(line))
	}
	searched := map[string]bool{}
	for _, request := range self.parallel.Requests() {
		for _, text := range append([]string{request.Objective}, request.SearchQueries...) {
			if text != "" && !searched[text] {
				searched[text] = true
				capture.Forbid("a search's text", []byte(text))
			}
		}
	}
	if len(searched) == 0 {
		self.t.Fatal("the gateway received no text to look for")
	}
	marker := "compute search fixture marker " + sidecar.NewId().String()
	glog.Info(marker)
	capture.Forbid("process marker", []byte(marker))
	checkComputePrivacyStores(self.t, capture, report, "finished searches", map[string]computePrivacyWitness{
		"process marker": {class: sidecartest.PrivacyClassLog, source: "compute process log"},
	}, "compute_op", "compute_charge", "compute_search_outcome_hour", "search_signer_nonce")
}

// A device whose broker answers were lost asks again with the same bytes and gets the same authorization: one hold, one
// issue, one payment and one charge. The same request id naming another amount or another device is no retry.
func TestComputeSearchRetryGetsTheSameAuthorization(t *testing.T) {
	runComputeSearchCase(t, 10*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		devices := world.addSearchers(ctx, "search-retry", 2)
		device, other := devices[0], devices[1]
		minute := world.nextMinute()
		device.broker.loseAnswers(sidecar.DefaultWebSearchSettings().BrokerRetryCount)
		answer := device.requireSearch(ctx, "an observatory over a bad line")
		requests, answers := device.broker.admitted()
		if len(requests) != 1+sidecar.DefaultWebSearchSettings().BrokerRetryCount || len(answer.Stub.Payments) != 1 {
			t.Fatalf("the device asked %d times for %d payments", len(requests), len(answer.Stub.Payments))
		}
		for index := range requests {
			if !bytes.Equal(requests[index].GetSealedPayee(), requests[0].GetSealedPayee()) || !bytes.Equal(requests[index].GetRequestId(), requests[0].GetRequestId()) ||
				requests[index].GetAttempt() != 1 || !bytes.Equal(answers[index].GetSealedAuthorization(), answers[0].GetSealedAuthorization()) {
				t.Fatalf("retry %d did not repeat the first request and answer", index)
			}
		}
		device.requireBalance(ctx, "after the retries", 0, searchFixturePrice)
		world.requireCount(ctx, "operations for one search", 1, `SELECT count(*) FROM compute_op WHERE network_id = $1`, device.networkId())

		// Another amount or device under the same request id and attempt is refused and changes nothing.
		again := func(sender *searchFixtureDevice, amount uint64) error {
			request := requests[0]
			clone := &searchFixtureBroker{client: sender.broker.client}
			changed := cloneSearchRequest(request)
			changed.Amount = amount
			_, err := clone.Authorize(ctx, changed)
			return err
		}
		requireSearchBrokerRefusal(t, "another amount", again(device, searchFixtureAmount-1), string(computeservice.ComputeRefusalInvalid), computeservice.ComputeSearchInvalidReasonRetry)
		requireSearchBrokerRefusal(t, "another device", again(other, searchFixtureAmount), string(computeservice.ComputeRefusalInvalid), computeservice.ComputeSearchInvalidReasonRetry)
		if err := again(device, searchFixtureAmount); err != nil {
			t.Fatalf("an honest retry after the search was refused: %v", err)
		}
		world.requireSignerDay(ctx, minute, 1, 0, 0, 0)
		if settlements := world.parallel.Settlements(); len(settlements) != 1 {
			t.Fatalf("the gateway settled %d payments", len(settlements))
		}

		// Its ticket went with the signer's answer, and the ledger takes no second hold under a finished operation's key.
		world.finishSearches(ctx, 1, device.networkId())
		requireSearchBrokerRefusal(t, "a retry past its charge", again(device, searchFixtureAmount), string(computeservice.ComputeRefusalCapacity), computeservice.ComputeSearchCapacityReasonLedger)
		device.requireBalance(ctx, "after settlement", searchFixturePrice, 0)
		world.requireSignerDay(ctx, minute, 1, 1, 1, 0)
	})
}

// A search's rows live until the seventy-second hour after its minute and are gone by it. The day's and the lifetime's
// totals, which name no search, stay on the statement.
func TestComputeSearchRowsGoneAt72Hours(t *testing.T) {
	runComputeSearchCase(t, 10*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		device := world.addSearchers(ctx, "search-retention", 1)[0]
		networkId := device.networkId()
		minute := world.nextMinute()
		device.requireSearch(ctx, "an observatory to forget")
		world.finishSearches(ctx, 1, networkId)

		purge, err := computeservice.NewComputeSearchPurgeJob(&computeservice.ComputeSearchJobArgs{Env: world.env, Clock: world.clock})
		if err != nil {
			t.Fatal(err)
		}
		rows := func(phase string, want int64) {
			t.Helper()
			world.requireCount(ctx, phase+" operations", want, `SELECT count(*) FROM compute_op WHERE network_id = $1`, networkId)
			world.requireCount(ctx, phase+" charges", want, `SELECT count(*) FROM compute_charge WHERE network_id = $1`, networkId)
			world.requireCount(ctx, phase+" draws", want, `SELECT count(*) FROM compute_charge_lot`)
			if charges := world.chargesByOperation(ctx, device.device); int64(len(charges)) != want {
				t.Fatalf("%s: the device reads %d charges, want %d", phase, len(charges), want)
			}
			world.requireCount(ctx, phase+" day total", searchFixturePrice, `SELECT COALESCE(sum(amount_nano_usd), 0)::bigint FROM compute_charge_day WHERE network_id = $1 AND searches = 1`, networkId)
			world.requireCount(ctx, phase+" lifetime total", searchFixturePrice, `SELECT COALESCE(sum(amount_nano_usd), 0)::bigint FROM compute_charge_total WHERE network_id = $1 AND searches = 1`, networkId)
			statement, err := world.client(device.device).Statement(ctx, minute.Format("2006-01"))
			if err != nil || len(statement.Rows) != 1 || statement.Rows[0].Row.Units.Searches != 1 || statement.Rows[0].Row.Day != minute.Format(time.DateOnly) {
				t.Fatalf("%s: the statement reads %+v, %v", phase, statement, err)
			}
			device.requireBalance(ctx, phase, searchFixturePrice, 0)
		}
		world.clock.AdvanceTo(minute.Add(71*time.Hour + 54*time.Minute))
		if purged, err := purge.Run(ctx); err != nil || purged.SearchCount != 0 || purged.Retained {
			t.Fatalf("the purge at 71 h 54 min did %+v, %v", purged, err)
		}
		rows("at 71 h 54 min", 1)
		world.clock.AdvanceTo(minute.Add(72 * time.Hour))
		if purged, err := purge.Run(ctx); err != nil || purged.SearchCount != 1 {
			t.Fatalf("the purge at 72 h did %+v, %v", purged, err)
		}
		rows("at 72 h", 0)
		// the signer keeps an answered nonce a day past its window
		world.base.Mine(1)
		world.finalize()
		world.awaitSettled(ctx)
		world.requireCount(ctx, "the signer's authorizations at 72 h", 0, `SELECT count(*) FROM search_signer_nonce`)
	})
}
