//go:build sidecar_pending

package computet3

// searchsigner's payee screen and float on the private stores (SRCH-M13-05, SRCH-M13-06; DESIGN-COMPUTE §21.5, §21.8,
// §14.5): compute_sanctions_list's rows in search_signer_screen replaced whole by a good fetch, kept through a failed
// one and deleted with a list the settings drop, a restarted signer's screen loading them and refusing a listed payee;
// and the float's reads of search_signer_nonce and the day's check on PostgreSQL 18, with computetest.FakeBase as Base.
// The sidecar repository's tests run the same steps against MG-S1 in memory.

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A list the test sets.
type t3SearchList struct {
	name      string
	addresses []sidecar.WebSearchAddress
	err       error
}

func (self *t3SearchList) Name() string {
	return self.name
}

func (self *t3SearchList) Fetch(ctx context.Context) (*searchsigner.SearchListFetch, error) {
	if self.err != nil {
		return nil, self.err
	}
	return &searchsigner.SearchListFetch{Addresses: slices.Clone(self.addresses)}, nil
}

// A funder that keeps every withdrawal it made, idempotent by key.
type t3SearchFunder struct {
	withdrawals []*searchsigner.SearchFloatWithdrawalState
}

func (self *t3SearchFunder) Withdraw(ctx context.Context, request *searchsigner.SearchFloatWithdrawal) (*searchsigner.SearchFloatWithdrawalState, error) {
	for _, withdrawal := range self.withdrawals {
		if withdrawal.Key == request.Key {
			return withdrawal, nil
		}
	}
	withdrawal := &searchsigner.SearchFloatWithdrawalState{Key: request.Key, Amount: request.Amount, Status: searchsigner.SearchFloatWithdrawalPending}
	self.withdrawals = append(self.withdrawals, withdrawal)
	return withdrawal, nil
}

func (self *t3SearchFunder) Withdrawals(ctx context.Context, since time.Time) ([]*searchsigner.SearchFloatWithdrawalState, error) {
	return slices.Clone(self.withdrawals), nil
}

// The screen's rows a list holds.
func (self *t3SearchSigner) screenRows(source string) int64 {
	return self.t3.queryInt(`SELECT count(*) FROM search_signer_screen WHERE source = $1`, source)
}

// The screen's rows replaced, kept and deleted on PostgreSQL, a restarted signer screening by them; the float's minute
// totals and the day's check on MG-S1's tables.
func TestSearchSignerScreenAndFloatOnT3(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		world := newT3SearchSigner(t3)
		defer world.base.Close()
		listed := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "listed").Address())
		other := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "other").Address())
		listA := &t3SearchList{name: "list_a", addresses: []sidecar.WebSearchAddress{listed, other}}
		listB := &t3SearchList{name: "list_b", addresses: []sidecar.WebSearchAddress{other}}
		funder := &t3SearchFunder{}
		world.host.Screen = nil
		world.host.ListSources = []searchsigner.SearchListSource{listA, listB}
		world.host.FloatFunder = funder
		world.start()
		facilitator := computetest.NewFakeEvmKey("searchsigner t3", "facilitator")
		if err := world.signer.AddFacilitator(t3.ctx, sidecar.WebSearchAddress(facilitator.Address())); err != nil {
			t.Fatal(err)
		}
		world.settle()

		if _, err := world.signer.FetchLists(t3.ctx); err != nil {
			t.Fatal(err)
		}
		if a, b := world.screenRows("list_a"), world.screenRows("list_b"); a != 2 || b != 1 {
			t.Fatalf("the screen holds %d and %d rows", a, b)
		}
		listA.addresses = []sidecar.WebSearchAddress{listed}
		listB.err = errors.New("down")
		if _, err := world.signer.FetchLists(t3.ctx); err == nil {
			t.Fatal("a pass with a list down answered no error")
		}
		if a, b := world.screenRows("list_a"), world.screenRows("list_b"); a != 1 || b != 1 {
			t.Fatalf("after a replacement and a failure the screen holds %d and %d rows", a, b)
		}
		world.host.ListSources = []searchsigner.SearchListSource{listA}
		world.start()
		if _, err := world.signer.FetchLists(t3.ctx); err != nil {
			t.Fatal(err)
		}
		if b := world.screenRows("list_b"); b != 0 {
			t.Fatalf("a list the settings dropped kept %d rows", b)
		}
		// a restart loads the rows at its start
		world.start()
		if response, _ := world.sign("listed", "listed", listed); response.GetRefusal() != protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_PAYEE_REFUSED ||
			string(response.GetPayee()) != string(listed[:]) {
			t.Fatalf("a listed payee answered %s", response.GetRefusal())
		}

		// one search at 12:00, settled through the facilitator and answered: the window of 14:00 refills it
		payTo := sidecar.WebSearchAddress(computetest.NewFakeEvmKey("searchsigner t3", "payee").Address())
		_, authorization := world.sign("one", "one", payTo)
		if authorization == nil {
			t.Fatal("a payee off the lists was refused")
		}
		world.clock.Advance(5 * time.Second)
		world.submit(facilitator.Address(), authorization)
		world.clock.Advance(5 * time.Minute)
		world.base.Mine(1)
		if result := world.settle(); result.SettledCount != 1 {
			t.Fatalf("the pass made %+v", result)
		}
		reports, err := world.signer.Reports(t3.ctx)
		if err != nil || len(reports.GetReports()) != 1 {
			t.Fatalf("reported %v (%v)", reports, err)
		}
		if err := world.signer.Answer(t3.ctx, &protocol.SearchSignerAnswers{Answers: []*protocol.SearchSignerAnswer{
			{Ticket: reports.GetReports()[0].GetTicket(), Answer: protocol.SearchReportAnswer_SEARCH_REPORT_ANSWER_CHARGED},
		}}); err != nil {
			t.Fatal(err)
		}
		world.base.Fund(computetest.FakeEvmAddress(world.payer), big.NewInt(20_000))
		world.clock.AdvanceTo(time.Date(2026, 11, 29, 14, 10, 0, 0, time.UTC))
		refill, err := world.signer.Refill(t3.ctx)
		if err != nil || refill.DailyRate != 10_000 || refill.Balance != 10_000 || refill.Withdrawn != 10_000 || len(funder.withdrawals) != 1 {
			t.Fatalf("the refill came to %+v (%v), the funder holding %d", refill, err, len(funder.withdrawals))
		}
		// what the pass read is what an operator is told
		state, err := searchsigner.NewSearchSignerOperator(t3.db, world.clock).State(t3.ctx)
		if err != nil || state.Payer != world.payer || state.FloatBalance != 10_000 || !state.FloatTime.Equal(world.clock.Now()) {
			t.Fatalf("the operator reads %+v (%v)", state, err)
		}

		// the next day at 04:00 the day balances on PostgreSQL's rows
		world.clock.AdvanceTo(time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC))
		world.base.Mine(1)
		world.settle()
		check, err := world.signer.CheckDay(t3.ctx, time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
		if err != nil || !check.Done || check.Unbalanced || check.ChainCount != 1 || check.SettledCount != 1 {
			t.Fatalf("the day's check came to %+v (%v)", check, err)
		}
	})
}
