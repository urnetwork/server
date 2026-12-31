// The sender's use report: a checkpoint of no bytes that says it goes on using
// the contract (connect transfer_contract_use_report.go). It holds off the
// expiry sweep and changes nothing else: a contract settles on the bytes it
// would settle on without one.
package model

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// What a contract ended as: its outcome, each party's retained count, and what
// was debited and paid for it.
func contractUseReportTestState(t testing.TB, ctx context.Context, contractId server.Id) (state string) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT concat_ws(' ',
			'outcome', COALESCE((SELECT outcome FROM transfer_contract WHERE contract_id=$1), 'none'),
			'source', (SELECT concat(used_transfer_byte_count, CASE WHEN checkpoint THEN ' open' ELSE ' final' END) FROM contract_close WHERE contract_id=$1 AND party=$2),
			'destination', (SELECT concat(used_transfer_byte_count, CASE WHEN checkpoint THEN ' open' ELSE ' final' END) FROM contract_close WHERE contract_id=$1 AND party=$3),
			'debits', (SELECT count(*) FROM transfer_debit_journal WHERE contract_id=$1),
			'debited', (SELECT COALESCE(sum(debit_byte_count),0) FROM transfer_debit_journal WHERE contract_id=$1),
			'paid', (SELECT COALESCE(sum(payout_byte_count),0) FROM transfer_escrow WHERE contract_id=$1))`,
			contractId, ContractPartySource, ContractPartyDestination).Scan(&state))
	})
	return
}

// Settled exactly once, on exactly the bytes both sides counted, whatever the
// order the reports arrive in: with the final right behind the use report,
// before it, both at once, each repeated, and with a receiver that reports
// before, between or after them.
func TestContractUseReportSettlesOnceOnTheSameBytes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		const capacity, used = ByteCount(40), ByteCount(31)

		type reports struct {
			use, laterUse, final, receiverCheckpoint, receiverFinal ContractCloseReport
		}
		newReports := func(contractId server.Id) *reports {
			report := func(clientId server.Id, byteCount ByteCount, checkpoint bool) ContractCloseReport {
				return ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: clientId, AckedByteCount: byteCount, Checkpoint: checkpoint}
			}
			return &reports{
				use:                report(f.sourceId, 0, true),
				laterUse:           report(f.sourceId, 0, true),
				final:              report(f.sourceId, used, false),
				receiverCheckpoint: report(f.destinationId, used, true),
				receiverFinal:      report(f.destinationId, used, false),
			}
		}
		send := func(report ContractCloseReport) {
			t.Helper()
			_, err := CloseContractWithReport(ctx, report)
			// a use report the final overtook is refused without an effect
			late := report.Checkpoint && report.ClientId == f.sourceId &&
				(errors.Is(err, ErrContractCloseReportClosed) || errors.Is(err, errContractAlreadySettled))
			if err != nil && !late {
				t.Fatalf("a report was refused: %v", err)
			}
		}

		contractCount := 0
		run := func(steps func(r *reports)) string {
			contract := createRedisAdmissionTest(ctx, f, capacity)
			contractCount += 1
			steps(newReports(contract.ContractId))
			state := contractUseReportTestState(t, ctx, contract.ContractId)
			flushRedisAdmissionTestDebits(t, ctx, f.balanceId, 1, 1)
			if reserved := Testing_NetEscrowByteCount(ctx, f.balanceId); reserved != 0 {
				t.Fatalf("the settled contract still reserves %d bytes", reserved)
			}
			if balance := GetActiveTransferBalanceByteCount(ctx, f.sourceNetworkId); balance != 1000-ByteCount(contractCount)*used {
				t.Fatalf("after %d contracts of %d bytes the payer has %d of 1000", contractCount, used, balance)
			}
			return state
		}

		for _, c := range []struct {
			name    string
			without func(r *reports)
			with    []func(r *reports)
		}{
			{
				name:    "receiver final",
				without: func(r *reports) { send(r.final); send(r.receiverFinal) },
				with: []func(r *reports){
					func(r *reports) { send(r.use); send(r.final); send(r.receiverFinal) },
					func(r *reports) { send(r.final); send(r.use); send(r.receiverFinal) },
					func(r *reports) { send(r.final); send(r.receiverFinal); send(r.use) },
					func(r *reports) { send(r.receiverFinal); send(r.use); send(r.final) },
					func(r *reports) {
						for _, report := range []ContractCloseReport{r.use, r.use, r.laterUse, r.use, r.final, r.final, r.laterUse, r.receiverFinal, r.receiverFinal, r.final, r.use} {
							send(report)
						}
					},
					func(r *reports) {
						var group sync.WaitGroup
						errs := make(chan error, 6)
						for _, report := range []ContractCloseReport{r.use, r.final, r.receiverFinal, r.use, r.final, r.receiverFinal} {
							group.Go(func() {
								if _, err := CloseContractWithReport(ctx, report); err != nil && !(report.Checkpoint &&
									(errors.Is(err, ErrContractCloseReportClosed) || errors.Is(err, errContractAlreadySettled))) {
									errs <- err
								}
							})
						}
						group.Wait()
						select {
						case err := <-errs:
							t.Fatalf("a concurrent report was refused: %v", err)
						default:
						}
					},
				},
			},
			{
				name:    "receiver checkpoint before the final",
				without: func(r *reports) { send(r.receiverCheckpoint); send(r.final) },
				with: []func(r *reports){
					func(r *reports) { send(r.use); send(r.receiverCheckpoint); send(r.final) },
					func(r *reports) { send(r.receiverCheckpoint); send(r.use); send(r.final) },
					func(r *reports) {
						send(r.use)
						send(r.receiverCheckpoint)
						send(r.laterUse)
						send(r.final)
						send(r.use)
					},
				},
			},
			{
				name:    "receiver checkpoint after the final",
				without: func(r *reports) { send(r.final); send(r.receiverCheckpoint) },
				with: []func(r *reports){
					func(r *reports) { send(r.use); send(r.final); send(r.receiverCheckpoint) },
					func(r *reports) { send(r.final); send(r.use); send(r.receiverCheckpoint); send(r.laterUse) },
				},
			},
		} {
			want := run(c.without)
			if expected := fmt.Sprintf("outcome settled source %d final destination %d final debits 1 debited %d", used, used, used); len(want) < len(expected) || want[:len(expected)] != expected {
				t.Fatalf("%s: without a use report the contract ended as %q, want %q", c.name, want, expected)
			}
			for i, with := range c.with {
				if got := run(with); got != want {
					t.Fatalf("%s, order %d: the contract ended as %q, without a use report as %q", c.name, i, got, want)
				}
			}
		}
	})
}

// The sweep ends a contract without a report since its cutoff, and leaves one
// whose sender reported its use after it, each time anew.
func TestContractUseReportHoldsOffTheSweep(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newNetEscrowOrderingTestFixture(t, ctx)
		silent := createRedisAdmissionTest(ctx, f, 40).ContractId
		used := createRedisAdmissionTest(ctx, f, 40).ContractId
		sweep := func(cutoff time.Time) int64 {
			t.Helper()
			count, err := ForceCloseOpenContractIds(ctx, cutoff, 10, 1, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			return count
		}
		for i, wantCount := range []int64{1, 0, 0} {
			time.Sleep(10 * time.Millisecond)
			cutoff := server.NowUtc()
			time.Sleep(10 * time.Millisecond)
			if applied, err := CloseContractWithReport(ctx, ContractCloseReport{ReportId: server.NewId(), ContractId: used, ClientId: f.sourceId, Checkpoint: true}); !applied || err != nil {
				t.Fatalf("use report %d: applied=%t err=%v", i, applied, err)
			}
			if count := sweep(cutoff); count != wantCount {
				t.Fatalf("sweep %d closed %d contracts, want %d", i, count, wantCount)
			}
			if outcome, _ := readContractCompletionTestState(t, ctx, silent); outcome == nil {
				t.Fatal("the sweep left the contract nobody reported")
			}
			if outcome, _ := readContractCompletionTestState(t, ctx, used); outcome != nil {
				t.Fatalf("sweep %d ended a contract its sender had just reported", i)
			}
		}
		if count := sweep(server.NowUtc().Add(time.Hour)); count != 1 {
			t.Fatalf("the sweep closed %d contracts once the sender was silent, want 1", count)
		}
	})
}

// A sender that went away after a use report has counted nothing, as one that
// never reported: the sweep and the deadline end both on the receiver's count,
// or on none.
func TestContractUseReportOfAVanishedSenderIsNoCount(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		const mib = ByteCount(1024 * 1024)
		f := netEscrowOrderingTestFixture{
			sourceNetworkId: server.NewId(), sourceId: server.NewId(),
			destinationNetworkId: server.NewId(), destinationId: server.NewId(),
		}
		testingCreatePaymentClient(ctx, f.sourceNetworkId, f.sourceId)
		testingCreatePaymentClient(ctx, f.destinationNetworkId, f.destinationId)
		// one grant for every contract below
		if err := AddBasicTransferBalance(ctx, f.sourceNetworkId, 1024*mib, server.NowUtc().Add(-time.Hour), server.NowUtc().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		end := func(useReport bool, atDeadline bool, receiver func(contractId server.Id) *ContractCloseReport) (string, string) {
			t.Helper()
			refused := "nothing"
			contractId := createRedisAdmissionTest(ctx, f, 40*mib).ContractId
			reports := []ContractCloseReport{}
			if useReport {
				reports = append(reports, ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: f.sourceId, Checkpoint: true})
			}
			if report := receiver(contractId); report != nil {
				reports = append(reports, *report)
			}
			for _, report := range reports {
				if _, err := CloseContractWithReport(ctx, report); err != nil {
					t.Fatal(err)
				}
			}
			if atDeadline {
				deadline := server.NowUtc()
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_contract SET expiration_time=$2 WHERE contract_id=$1`, contractId, deadline))
				})
				if _, err := CloseContractAtDeadline(ctx, contractId, deadline); err != nil {
					t.Fatal(err)
				}
			} else {
				count, err := ForceCloseOpenContractIds(ctx, server.NowUtc().Add(time.Hour), 10, 1, 0, 0)
				if count != 1 {
					t.Fatalf("the sweep closed %d contracts: %v", count, err)
				}
				if err != nil {
					// what the sweep refuses to pay out is told by its error
					refused = strings.ReplaceAll(err.Error(), contractId.String(), "the contract")
				}
			}
			usage := "gone"
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT COALESCE((SELECT concat_ws(' ', usage_unverified, provider_usage->>'byte_count', provider_usage->>'excluded_reason')
					FROM transfer_contract WHERE contract_id=$1), 'gone')`, contractId).Scan(&usage))
			})
			return contractUseReportTestState(t, ctx, contractId) + " refused " + refused, usage
		}
		receiverReport := func(byteCount ByteCount, checkpoint bool) func(contractId server.Id) *ContractCloseReport {
			return func(contractId server.Id) *ContractCloseReport {
				return &ContractCloseReport{ReportId: server.NewId(), ContractId: contractId, ClientId: f.destinationId, AckedByteCount: byteCount, Checkpoint: checkpoint}
			}
		}
		for _, c := range []struct {
			name     string
			used     ByteCount
			receiver func(contractId server.Id) *ContractCloseReport
		}{
			{name: "receiver silent", used: 0, receiver: func(server.Id) *ContractCloseReport { return nil }},
			{name: "receiver checkpoint", used: 30, receiver: receiverReport(30, true)},
			{name: "receiver final", used: 30, receiver: receiverReport(30, false)},
			// further from nothing than two counts may be apart
			{name: "receiver checkpoint past the tolerance", used: 20 * mib, receiver: receiverReport(20*mib, true)},
			{name: "receiver final past the tolerance", used: 20 * mib, receiver: receiverReport(20*mib, false)},
			// more than the contract holds: the sweep refuses to pay it out,
			// and the deadline pays what the contract holds
			{name: "receiver checkpoint past the contract", used: 160 * mib, receiver: receiverReport(160*mib, true)},
			{name: "receiver final past the contract", used: 160 * mib, receiver: receiverReport(160*mib, false)},
		} {
			for _, atDeadline := range []bool{false, true} {
				wantState, wantUsage := end(false, atDeadline, c.receiver)
				used := c.used
				if 40*mib < used {
					used = 0
					if atDeadline {
						used = 40 * mib
					}
				}
				if debited := fmt.Sprintf(" debited %d ", used); !strings.Contains(wantState, debited) {
					t.Fatalf("%s, at the deadline %t: without a use report the contract ended as %q, want%s", c.name, atDeadline, wantState, debited)
				}
				state, usage := end(true, atDeadline, c.receiver)
				if atDeadline {
					// the deadline keeps the parties' rows as they are
					state = strings.Replace(state, " source 0 open", " source", 1)
				}
				if state != wantState || usage != wantUsage {
					// both ways are told, so a rule missing in one is seen
					t.Errorf("%s, at the deadline %t: the contract ended as %q (%q), without a use report as %q (%q)", c.name, atDeadline, state, usage, wantState, wantUsage)
				}
			}
		}
	})
}
