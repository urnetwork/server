// A contract settles at once in its sender's final only when the receiver has
// counted at least as much as the sender. A receiver that has counted less may
// have a report to make: it is asked for its final, and the contract settles
// with that report, or at the expiry sweep or its deadline without it
// (settleContractWithOptions, CLIENTCLOSE.md section 1).
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

const (
	receiverReportTestCheckpoint = ByteCount(1024)
	receiverReportTestRest       = ByteCount(3072)
	receiverReportTestFinal      = receiverReportTestCheckpoint + receiverReportTestRest
	receiverReportTestSize       = 32 * Mib
)

// Checks how many receivers behind a sender's final were asked, and how many
// contracts ended with one, since the last check.
type receiverReportTestCounters struct {
	asked   uint64
	expired uint64
}

func (self *receiverReportTestCounters) require(t testing.TB, stage string, wantAsked, wantExpired uint64) {
	t.Helper()
	asked, expired := contractReceiverBehindAskedCounter.ConfirmedCount(), contractReceiverBehindExpiredCounter.ConfirmedCount()
	if asked-self.asked != wantAsked || expired-self.expired != wantExpired {
		t.Errorf("%s: counted %d receivers asked and %d contracts expired, want %d and %d", stage, asked-self.asked, expired-self.expired, wantAsked, wantExpired)
	}
	self.asked, self.expired = asked, expired
}

func newReceiverReportTestCounters() *receiverReportTestCounters {
	return &receiverReportTestCounters{
		asked:   contractReceiverBehindAskedCounter.ConfirmedCount(),
		expired: contractReceiverBehindExpiredCounter.ConfirmedCount(),
	}
}

// What a test's contracts moved: from the payer's grant, to the payee's network
// and into the week's usage.
type receiverReportTestTotals struct {
	charged ByteCount
	earned  ByteCount
	week    ByteCount
}

// A payer and a provider in networks of their own, and one network with both.
type receiverReportTestFixture struct {
	netEscrowOrderingTestFixture
	start         time.Time
	freeNetworkId server.Id
	freeOriginId  server.Id
	freeProvider  server.Id
}

func newReceiverReportTestFixture(t testing.TB, ctx context.Context) *receiverReportTestFixture {
	t.Helper()
	self := &receiverReportTestFixture{
		start:                        server.NowUtc(),
		netEscrowOrderingTestFixture: newContractChargeTestFixture(t, ctx),
		freeNetworkId:                server.NewId(),
		freeOriginId:                 server.NewId(),
		freeProvider:                 server.NewId(),
	}
	testingCreatePaymentClient(ctx, self.freeNetworkId, self.freeOriginId)
	Testing_CreateDevice(ctx, self.freeNetworkId, server.NewId(), self.freeProvider, "synthetic-free-provider", "synthetic")
	return self
}

// One contract and its two ends.
type receiverReportTestContract struct {
	id         server.Id
	senderId   server.Id
	receiverId server.Id
	// what a use of it charges and earns: nothing for a free contract
	paid bool
}

// The kinds of contracts a report can settle.
var receiverReportTestKinds = []string{"redis reservation", "legacy reservation", "companion", "free"}

func (self *receiverReportTestFixture) create(t testing.TB, ctx context.Context, kind string) receiverReportTestContract {
	t.Helper()
	switch kind {
	case "redis reservation":
		return receiverReportTestContract{id: createRedisAdmissionTest(ctx, self.netEscrowOrderingTestFixture, receiverReportTestSize).ContractId,
			senderId: self.sourceId, receiverId: self.destinationId, paid: true}
	case "legacy reservation":
		escrow, posts := createNetEscrowOrderingTestContract(ctx, self.netEscrowOrderingTestFixture, receiverReportTestSize)
		server.RunPosts(ctx, posts...)
		return receiverReportTestContract{id: escrow.ContractId, senderId: self.sourceId, receiverId: self.destinationId, paid: true}
	case "companion":
		// the provider sends it, and the origin's payer receives and pays it
		companion, err := CreateCompanionTransferEscrow(ctx, self.destinationNetworkId, self.destinationId,
			self.sourceNetworkId, self.sourceId, receiverReportTestSize, time.Hour)
		if err != nil || companion == nil {
			t.Fatalf("the companion was not created: %v", err)
		}
		return receiverReportTestContract{id: companion.ContractId, senderId: self.destinationId, receiverId: self.sourceId, paid: true}
	case "free":
		id, err := CreateContractNoEscrow(ctx, self.freeNetworkId, self.freeOriginId, self.freeNetworkId, self.freeProvider, receiverReportTestSize)
		if err != nil {
			t.Fatal(err)
		}
		return receiverReportTestContract{id: id, senderId: self.freeOriginId, receiverId: self.freeProvider}
	}
	t.Fatalf("no such contract: %s", kind)
	return receiverReportTestContract{}
}

// The totals so far, with every debit that waits applied.
func (self *receiverReportTestFixture) totals(t testing.TB, ctx context.Context) (totals receiverReportTestTotals) {
	t.Helper()
	if _, _, busy, err := flushTransferDebitBalance(ctx, self.balanceId); busy || err != nil {
		t.Fatalf("the debits were not applied: busy=%t err=%v", busy, err)
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT
			(SELECT start_balance_byte_count - balance_byte_count FROM transfer_balance WHERE balance_id=$1),
			(SELECT COALESCE(sum(payout_byte_count),0)::bigint FROM transfer_escrow_sweep WHERE network_id=$2)`,
			self.balanceId, self.destinationNetworkId).Scan(&totals.charged, &totals.earned))
	})
	usages, err := GetStEpochProviderUsage(ctx, self.start, self.start.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, usage := range usages {
		totals.week += ByteCount(usage.PayoutByteCount)
	}
	return
}

// Whether the contract settled, and what it moved.
type receiverReportTestEnd struct {
	settled bool
	receiverReportTestTotals
	// what the grant still reserves
	reserved ByteCount
}

// Reads what the contract moved since the totals before it.
func (self *receiverReportTestFixture) after(t testing.TB, ctx context.Context, contract receiverReportTestContract, before receiverReportTestTotals) (end receiverReportTestEnd) {
	t.Helper()
	totals := self.totals(t, ctx)
	end.charged = totals.charged - before.charged
	end.earned = totals.earned - before.earned
	end.week = totals.week - before.week
	end.reserved = Testing_NetEscrowByteCount(ctx, self.balanceId)
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT outcome IS NOT NULL FROM transfer_contract WHERE contract_id=$1`, contract.id).Scan(&end.settled))
	})
	return
}

// A contract that settled on these counts, once.
func (self receiverReportTestContract) settledAt(charged, week ByteCount) receiverReportTestEnd {
	end := receiverReportTestEnd{settled: true, receiverReportTestTotals: receiverReportTestTotals{charged: charged, earned: charged, week: week}}
	if !self.paid {
		end.charged, end.earned = 0, 0
	}
	return end
}

// A contract that has moved nothing and keeps its reservation.
func (self receiverReportTestContract) open() (end receiverReportTestEnd) {
	if self.paid {
		end.reserved = receiverReportTestSize
	}
	return
}

func (self receiverReportTestContract) report(clientId server.Id, byteCount ByteCount, checkpoint bool) ContractCloseReport {
	return ContractCloseReport{ReportId: server.NewId(), ContractId: self.id, ClientId: clientId, AckedByteCount: byteCount, Checkpoint: checkpoint}
}

// Sends a report with its id, or as an older client does without one.
func receiverReportTestSend(ctx context.Context, report ContractCloseReport, identified bool) error {
	if identified {
		_, err := CloseContractWithReport(ctx, report)
		return err
	}
	_, err := CloseClientContractUsage(ctx, report.ContractId, report.ClientId, report.AckedByteCount, report.Checkpoint)
	return err
}

func receiverReportTestMustSend(t testing.TB, ctx context.Context, report ContractCloseReport, identified bool) {
	t.Helper()
	if err := receiverReportTestSend(ctx, report, identified); err != nil {
		t.Fatalf("a report of %d bytes, checkpoint=%t, was refused: %v", report.AckedByteCount, report.Checkpoint, err)
	}
}

// Takes the receiver's close requests and checks whether they name the
// contract. The sender is never asked.
func requireReceiverReportTestAsked(t testing.TB, ctx context.Context, contract receiverReportTestContract, stage string, want bool) {
	t.Helper()
	wantContractIds := []server.Id{}
	if want {
		wantContractIds = append(wantContractIds, contract.id)
	}
	requests := TakeClientCloseRequests(ctx, contract.receiverId, 1024)
	if !slices.Equal(requests.ContractIds, wantContractIds) || len(requests.PeerIds) != 0 {
		t.Errorf("%s: the receiver was asked for %d contracts and %d peers, want its contract asked for: %t", stage, len(requests.ContractIds), len(requests.PeerIds), want)
	}
	if requests := TakeClientCloseRequests(ctx, contract.senderId, 1024); !requests.Empty() {
		t.Errorf("%s: the sender was asked to close", stage)
	}
}

// The receiver checkpointed, the sender went on in the same contract and ends
// first. The contract stays open and asks the receiver once, and the receiver's
// report of the rest settles it once, on the bytes both counted. A repeated
// report changes nothing.
func TestContractWaitsForTheReceiversMissingReport(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newReceiverReportTestFixture(t, ctx)
		// it stays open, so that companions have an origin
		f.create(t, ctx, "legacy reservation")
		originReserved := Testing_NetEscrowByteCount(ctx, f.balanceId)
		counters := newReceiverReportTestCounters()
		for _, kind := range receiverReportTestKinds {
			for _, form := range []struct {
				name           string
				identified     bool
				restCheckpoint bool
			}{
				{name: "a checkpoint", identified: true, restCheckpoint: true},
				{name: "a final", identified: true},
				// checkpoints without an id are only a lower bound of their sum,
				// so only a final adds to the one before
				{name: "a final without an id"},
			} {
				name := fmt.Sprintf("%s, the rest in %s", kind, form.name)
				contract := f.create(t, ctx, kind)
				before := f.totals(t, ctx)
				end := func() receiverReportTestEnd {
					t.Helper()
					end := f.after(t, ctx, contract, before)
					end.reserved -= originReserved
					return end
				}
				checkpoint := contract.report(contract.receiverId, receiverReportTestCheckpoint, true)
				final := contract.report(contract.senderId, receiverReportTestFinal, false)
				rest := contract.report(contract.receiverId, receiverReportTestRest, form.restCheckpoint)

				receiverReportTestMustSend(t, ctx, checkpoint, form.identified)
				requireReceiverReportTestAsked(t, ctx, contract, name+", after the checkpoint", false)
				receiverReportTestMustSend(t, ctx, final, form.identified)
				if got, want := end(), contract.open(); got != want {
					t.Errorf("%s, after the sender's final: %+v, want %+v", name, got, want)
					TakeClientCloseRequests(ctx, contract.receiverId, 1024)
					continue
				}
				requireReceiverReportTestAsked(t, ctx, contract, name+", after the sender's final", true)
				receiverReportTestMustSend(t, ctx, final, form.identified)
				if got, want := end(), contract.open(); got != want {
					t.Errorf("%s, after the repeated final: %+v, want %+v", name, got, want)
				}
				requireReceiverReportTestAsked(t, ctx, contract, name+", after the repeated final", false)

				receiverReportTestMustSend(t, ctx, rest, form.identified)
				want := contract.settledAt(receiverReportTestFinal, receiverReportTestFinal)
				if got := end(); got != want {
					t.Errorf("%s, after the rest: %+v, want %+v", name, got, want)
				}
				if form.identified {
					// exact retries are acknowledged
					for _, report := range []ContractCloseReport{checkpoint, final, rest} {
						receiverReportTestMustSend(t, ctx, report, true)
					}
				}
				// the receiver's answer to the request finds the contract settled
				if err := receiverReportTestSend(ctx, contract.report(contract.receiverId, 0, false), form.identified); !errors.Is(err, errContractAlreadySettled) {
					t.Errorf("%s: a report after the settlement: %v, want already settled", name, err)
				}
				if got := end(); got != want {
					t.Errorf("%s, after late reports: %+v, want %+v", name, got, want)
				}
				requireReceiverReportTestAsked(t, ctx, contract, name+", at the end", false)
				counters.require(t, name, 1, 0)
			}
		}
	})
}

// Without the receiver's report the contract ends on what was reported: at
// the mean of the two counts, with the smaller one as its usage. That holds for
// a receiver that answers with nothing more, for the sweep after its quiet
// period, for a deadline that comes before it, and for reports without an id,
// whose checkpoints are only a lower bound.
func TestContractWithoutTheReceiversReportEndsOnTheReportedCounts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newReceiverReportTestFixture(t, ctx)
		f.create(t, ctx, "legacy reservation")
		originReserved := Testing_NetEscrowByteCount(ctx, f.balanceId)
		// the open origin is never due in a sweep: only contracts older than the
		// cutoff are, and each sweep's cutoff lies behind its own contract alone
		sweep := func(cutoff time.Time) int64 {
			t.Helper()
			count, err := ForceCloseOpenContractIds(ctx, cutoff, 100, 1, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			return count
		}
		setTimes := func(contract receiverReportTestContract, reported time.Time, expiration time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET create_time=$2,expiration_time=$3 WHERE contract_id=$1`, contract.id, reported, expiration))
				server.RaisePgResult(tx.Exec(ctx, `UPDATE contract_close SET close_time=$2 WHERE contract_id=$1`, contract.id, reported))
			}, server.TxReadCommitted)
		}
		const quiet = 12 * time.Minute
		ends := []struct {
			name    string
			expired uint64
			end     func(contract receiverReportTestContract)
		}{
			{name: "the receiver has nothing more", end: func(contract receiverReportTestContract) {
				receiverReportTestMustSend(t, ctx, contract.report(contract.receiverId, 0, false), true)
			}},
			{name: "the sweep", expired: 1, end: func(contract receiverReportTestContract) {
				now := server.NowUtc()
				setTimes(contract, now.Add(-quiet+time.Minute), now.Add(30*time.Minute))
				if count := sweep(now.Add(-quiet)); count != 0 {
					t.Errorf("the sweep closed %d contracts within the quiet period, want none", count)
				}
				setTimes(contract, now.Add(-quiet-time.Minute), now.Add(30*time.Minute))
				if count := sweep(now.Add(-quiet)); count != 1 {
					t.Errorf("the sweep closed %d contracts after the quiet period, want one", count)
				}
			}},
			{name: "the deadline in a sweep", expired: 1, end: func(contract receiverReportTestContract) {
				now := server.NowUtc()
				setTimes(contract, now.Add(-time.Minute), now)
				if count := sweep(now.Add(-quiet)); count != 1 {
					t.Errorf("the sweep closed %d contracts at the deadline, want one", count)
				}
			}},
			{name: "the deadline", expired: 1, end: func(contract receiverReportTestContract) {
				if _, err := ReconcileContractAtDeadline(ctx, contract.id, server.NowUtc()); err != nil {
					t.Error(err)
				}
			}},
		}
		counters := newReceiverReportTestCounters()
		for _, kind := range receiverReportTestKinds {
			for _, end := range ends {
				name := fmt.Sprintf("%s, %s", kind, end.name)
				contract := f.create(t, ctx, kind)
				before := f.totals(t, ctx)
				read := func() receiverReportTestEnd {
					t.Helper()
					got := f.after(t, ctx, contract, before)
					got.reserved -= originReserved
					return got
				}
				receiverReportTestMustSend(t, ctx, contract.report(contract.receiverId, receiverReportTestCheckpoint, true), true)
				receiverReportTestMustSend(t, ctx, contract.report(contract.senderId, receiverReportTestFinal, false), true)
				if got, want := read(), contract.open(); got != want {
					t.Errorf("%s, after the sender's final: %+v, want %+v", name, got, want)
					TakeClientCloseRequests(ctx, contract.receiverId, 1024)
					continue
				}
				requireReceiverReportTestAsked(t, ctx, contract, name+", after the sender's final", true)
				end.end(contract)
				want := contract.settledAt((receiverReportTestCheckpoint+receiverReportTestFinal)/2, receiverReportTestCheckpoint)
				if got := read(); got != want {
					t.Errorf("%s: %+v, want %+v", name, got, want)
				}
				if err := receiverReportTestSend(ctx, contract.report(contract.receiverId, receiverReportTestRest, true), true); !errors.Is(err, errContractAlreadySettled) {
					t.Errorf("%s: a report after the end: %v, want already settled", name, err)
				}
				if got := read(); got != want {
					t.Errorf("%s, after a late report: %+v, want %+v", name, got, want)
				}
				requireReceiverReportTestAsked(t, ctx, contract, name+", at the end", false)
				counters.require(t, name, 1, end.expired)
			}
		}

		// a second checkpoint without an id raises the bound to its own count,
		// which is still below the final
		contract := f.create(t, ctx, "redis reservation")
		before := f.totals(t, ctx)
		receiverReportTestMustSend(t, ctx, contract.report(contract.receiverId, receiverReportTestCheckpoint, true), false)
		receiverReportTestMustSend(t, ctx, contract.report(contract.senderId, receiverReportTestFinal, false), false)
		receiverReportTestMustSend(t, ctx, contract.report(contract.receiverId, receiverReportTestRest, true), false)
		got := f.after(t, ctx, contract, before)
		got.reserved -= originReserved
		if want := contract.open(); got != want {
			t.Errorf("checkpoints without an id: %+v, want %+v", got, want)
		}
		requireReceiverReportTestAsked(t, ctx, contract, "checkpoints without an id", true)
		if _, err := ReconcileContractAtDeadline(ctx, contract.id, server.NowUtc()); err != nil {
			t.Fatal(err)
		}
		got = f.after(t, ctx, contract, before)
		got.reserved -= originReserved
		if want := contract.settledAt((receiverReportTestRest+receiverReportTestFinal)/2, receiverReportTestRest); got != want {
			t.Errorf("checkpoints without an id, at the deadline: %+v, want %+v", got, want)
		}
		counters.require(t, "checkpoints without an id", 1, 1)

		// a sweep that ends two checkpoints writes both finals itself and asks
		// nobody for one
		contract = f.create(t, ctx, "redis reservation")
		before = f.totals(t, ctx)
		receiverReportTestMustSend(t, ctx, contract.report(contract.receiverId, receiverReportTestCheckpoint, true), true)
		receiverReportTestMustSend(t, ctx, contract.report(contract.senderId, receiverReportTestFinal, true), true)
		now := server.NowUtc()
		setTimes(contract, now.Add(-quiet-time.Minute), now.Add(30*time.Minute))
		if count := sweep(now.Add(-quiet)); count != 1 {
			t.Errorf("the sweep closed %d contracts with two checkpoints, want one", count)
		}
		got = f.after(t, ctx, contract, before)
		got.reserved -= originReserved
		if want := contract.settledAt((receiverReportTestCheckpoint+receiverReportTestFinal)/2, receiverReportTestCheckpoint); got != want {
			t.Errorf("two checkpoints in the sweep: %+v, want %+v", got, want)
		}
		requireReceiverReportTestAsked(t, ctx, contract, "two checkpoints in the sweep", false)
		counters.require(t, "two checkpoints in the sweep", 0, 0)
	})
}

// A receiver that has counted enough settles in the sender's final and is asked
// for nothing, as one whose final came first is. One further above the final
// than two counts may be apart is left to the expiry sweep, as before.
func TestContractSettlesInTheSendersFinalOnceTheReceiverCountedIt(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newReceiverReportTestFixture(t, ctx)
		f.create(t, ctx, "legacy reservation")
		originReserved := Testing_NetEscrowByteCount(ctx, f.balanceId)
		counters := newReceiverReportTestCounters()
		for _, kind := range receiverReportTestKinds {
			for _, c := range []struct {
				name     string
				receiver ByteCount
				final    bool
				settles  bool
			}{
				{name: "a checkpoint of as much", receiver: receiverReportTestFinal, settles: true},
				{name: "a checkpoint of a byte more", receiver: receiverReportTestFinal + 1, settles: true},
				{name: "a checkpoint of the tolerance more", receiver: receiverReportTestFinal + AcceptableTransfersByteDifference, settles: true},
				{name: "a checkpoint beyond the tolerance", receiver: receiverReportTestFinal + AcceptableTransfersByteDifference + 1},
				{name: "a final of less", receiver: receiverReportTestCheckpoint, final: true, settles: true},
				{name: "a final of as much", receiver: receiverReportTestFinal, final: true, settles: true},
			} {
				name := fmt.Sprintf("%s, %s", kind, c.name)
				contract := f.create(t, ctx, kind)
				before := f.totals(t, ctx)
				receiverReportTestMustSend(t, ctx, contract.report(contract.receiverId, c.receiver, !c.final), true)
				receiverReportTestMustSend(t, ctx, contract.report(contract.senderId, receiverReportTestFinal, false), true)
				want := contract.open()
				if c.settles {
					want = contract.settledAt((c.receiver+receiverReportTestFinal)/2, min(c.receiver, receiverReportTestFinal))
				}
				got := f.after(t, ctx, contract, before)
				got.reserved -= originReserved
				if got != want {
					t.Errorf("%s: %+v, want %+v", name, got, want)
				}
				requireReceiverReportTestAsked(t, ctx, contract, name, false)
				if !got.settled {
					if _, err := ReconcileContractAtDeadline(ctx, contract.id, server.NowUtc()); err != nil {
						t.Fatal(err)
					}
				}
			}
		}

		// the sender's final first: the receiver, which has reported nothing, is
		// asked once, and its checkpoints settle once they cover the final
		contract := f.create(t, ctx, "redis reservation")
		before := f.totals(t, ctx)
		for _, step := range []struct {
			name   string
			report ContractCloseReport
			asked  bool
			want   receiverReportTestEnd
		}{
			{name: "the sender's final", report: contract.report(contract.senderId, receiverReportTestFinal, false), asked: true, want: contract.open()},
			{name: "a first checkpoint", report: contract.report(contract.receiverId, receiverReportTestCheckpoint, true), want: contract.open()},
			{name: "a second checkpoint", report: contract.report(contract.receiverId, receiverReportTestRest, true),
				want: contract.settledAt(receiverReportTestFinal, receiverReportTestFinal)},
		} {
			receiverReportTestMustSend(t, ctx, step.report, true)
			got := f.after(t, ctx, contract, before)
			got.reserved -= originReserved
			if got != step.want {
				t.Errorf("the sender's final first, after %s: %+v, want %+v", step.name, got, step.want)
			}
			requireReceiverReportTestAsked(t, ctx, contract, "the sender's final first, after "+step.name, step.asked)
		}
		// a receiver without any report isn't counted as one behind
		counters.require(t, "receivers that are not behind", 0, 0)
	})
}

// The sender's final and the receiver's report of the rest arrive together and
// wait for the contract behind each other. In both orders the contract settles
// once, on the bytes both counted, and only a receiver whose report was still
// missing is asked for it.
func TestContractSettlesOnceWhenBothLastReportsArriveTogether(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newReceiverReportTestFixture(t, ctx)
		counters := newReceiverReportTestCounters()
		for _, restCheckpoint := range []bool{true, false} {
			for _, senderFirst := range []bool{true, false} {
				name := fmt.Sprintf("the rest in a checkpoint %t, the sender first %t", restCheckpoint, senderFirst)
				contract := f.create(t, ctx, "redis reservation")
				before := f.totals(t, ctx)
				receiverReportTestMustSend(t, ctx, contract.report(contract.receiverId, receiverReportTestCheckpoint, true), true)
				reports := []ContractCloseReport{
					contract.report(contract.senderId, receiverReportTestFinal, false),
					contract.report(contract.receiverId, receiverReportTestRest, restCheckpoint),
				}
				if !senderFirst {
					slices.Reverse(reports)
				}
				errs := make(chan error, len(reports))
				server.Tx(ctx, func(tx server.PgTx) {
					var holderPid int
					server.Raise(tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM transfer_contract WHERE contract_id=$1 FOR UPDATE`, contract.id).Scan(&holderPid))
					for index, report := range reports {
						go func() {
							var err error
							server.HandleError(func() { _, err = CloseContractWithReport(ctx, report) }, func(recovered error) { err = recovered })
							errs <- err
						}()
						// the first waits for this transaction, the second behind it
						waitForReceiverReportTestWaiters(t, ctx, holderPid, index+1)
					}
				}, server.TxReadCommitted, server.OptNoRetry())
				for range reports {
					if err := <-errs; err != nil {
						t.Errorf("%s: a report failed: %v", name, err)
					}
				}
				if got, want := f.after(t, ctx, contract, before), contract.settledAt(receiverReportTestFinal, receiverReportTestFinal); got != want {
					t.Errorf("%s: %+v, want %+v", name, got, want)
				}
				requireReceiverReportTestAsked(t, ctx, contract, name, senderFirst)
				if senderFirst {
					counters.require(t, name, 1, 0)
				} else {
					counters.require(t, name, 0, 0)
				}
			}
		}
	})
}

// Waits until this many sessions wait for a lock of the holder, or for one of
// a session that does.
func waitForReceiverReportTestWaiters(t testing.TB, ctx context.Context, holderPid int, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		var waiting int
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `WITH waiting AS MATERIALIZED (
					SELECT DISTINCT pid, pg_blocking_pids(pid) AS blocker_pids FROM pg_locks WHERE NOT granted
				) SELECT count(*) FROM waiting WHERE $1::int=ANY(blocker_pids) OR EXISTS (
					SELECT 1 FROM waiting AS ahead WHERE $1::int=ANY(ahead.blocker_pids) AND ahead.pid=ANY(waiting.blocker_pids))`,
				holderPid).Scan(&waiting))
		})
		if waiting == want {
			return
		}
		if deadline.Before(time.Now()) {
			t.Fatalf("%d sessions wait for the contract, want %d", waiting, want)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}
