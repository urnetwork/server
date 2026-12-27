//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The compute ledger of a case's networks (INTEGRATION.md 10.3's check 4), read once every block has stopped and booked
// what it held, as the transfer ledger is. An account's balance is what its lots were credited, less what lapsed or
// went back to a card, less every charge: the three stand in tables of their own, so one written without the others is
// a finding whatever the case says of its money.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
)

// One network's compute account as its tables hold it, in nanodollars.
type caseComputeAccount struct {
	// what its lots were credited, a reversed one's nothing, and what of that lapsed or went back to a card
	credited  int64
	givenBack int64
	// the lifetime sums of its charges, refunds taken off, by kind
	kindCharged map[string]int64
	balance     int64
	// operations that no charge and no release has ended, which hold part of the balance
	openCount int
	// its network is deleted and the ledger's daily pass took its balance and its charges' sums with it: only its lots
	// stay, which are financial records of their own
	retired bool
}

// What the balance comes to by the account's lots and charges.
func (self *caseComputeAccount) want() int64 {
	want := self.credited - self.givenBack
	for _, charged := range self.kindCharged {
		want -= charged
	}
	return want
}

// Every compute account of the world.
func caseComputeAccounts(ctx context.Context) (accounts map[server.Id]*caseComputeAccount, returnErr error) {
	accounts = map[server.Id]*caseComputeAccount{}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			// one statement, so that a charge is in all of the tables or in none
			result, err := conn.Query(ctx, `
				SELECT network_id, 'balance' AS what, 0::smallint AS kind, settled_nano_usd AS amount FROM compute_account
				UNION ALL
				SELECT network_id, 'credited', 0::smallint, SUM(amount_nano_usd)::bigint
					FROM compute_lot WHERE reversed_time IS NULL GROUP BY network_id
				UNION ALL
				SELECT network_id, 'given back', 0::smallint, SUM(COALESCE(lapsed_nano_usd, 0) + COALESCE(refunded_nano_usd, 0))::bigint
					FROM compute_lot WHERE reversed_time IS NULL GROUP BY network_id
				UNION ALL
				SELECT network_id, 'charged', kind, SUM(amount_nano_usd)::bigint FROM compute_charge_total GROUP BY network_id, kind
				UNION ALL
				SELECT network_id, 'open', 0::smallint, COUNT(*) FROM compute_op WHERE state = ANY($1) GROUP BY network_id
				UNION ALL
				SELECT DISTINCT network_id, 'retired', 0::smallint, 1::bigint FROM compute_lot
					WHERE NOT EXISTS (SELECT 1 FROM network WHERE network.network_id = compute_lot.network_id)
						AND NOT EXISTS (SELECT 1 FROM compute_account WHERE compute_account.network_id = compute_lot.network_id)
						AND NOT EXISTS (SELECT 1 FROM compute_charge_total WHERE compute_charge_total.network_id = compute_lot.network_id)
			`, []int16{int16(computemodel.ComputeOpStateOpen), int16(computemodel.ComputeOpStateSettled)})
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					var what string
					var kind int16
					var amount int64
					server.Raise(result.Scan(&networkId, &what, &kind, &amount))
					account := accounts[networkId]
					if account == nil {
						account = &caseComputeAccount{kindCharged: map[string]int64{}}
						accounts[networkId] = account
					}
					switch what {
					case "balance":
						account.balance = amount
					case "credited":
						account.credited = amount
					case "given back":
						account.givenBack = amount
					case "charged":
						account.kindCharged[computemodel.ComputeChargeKind(kind).String()] = amount
					case "open":
						account.openCount = int(amount)
					case "retired":
						account.retired = true
					}
				}
			})
		})
	}, func(err error) {
		returnErr = err
	})
	return accounts, returnErr
}

// The compute ledger of networks as the world left it, in nanodollars: a line "credits <network>" for what its lots
// were credited, "given back <network>" for what of them lapsed or was refunded to a card, and "<kind> <network>" for
// the charges of each kind, refunds taken off, such as "inference dana". An operation that nothing ended is a finding.
func (self *caseClose) computeLedger(networks ...*sidecart3.T3Network) *sidecartest.CaseLedger {
	return self.Ledgers().AddAfter("compute", "nanodollars", func(ctx context.Context) (*sidecartest.CaseLedgerState, error) {
		accounts, err := self.computeAccountsLeft()
		if err != nil {
			return nil, err
		}
		state := &sidecartest.CaseLedgerState{OpeningAmounts: map[string]int64{}, Amounts: map[string]int64{}}
		for _, network := range networks {
			account := accounts[network.NetworkId]
			if account == nil {
				// a network nobody credited has no account yet, and holds nothing
				account = &caseComputeAccount{}
			}
			if 0 < account.openCount {
				return nil, fmt.Errorf("%d operations of %s were neither charged nor released", account.openCount, network.Name)
			}
			state.OpeningAmounts[network.Name], state.Amounts[network.Name] = 0, account.balance
			line := func(what string, amount int64) {
				if amount != 0 {
					cause := what + " " + network.Name
					state.Lines = append(state.Lines, &sidecartest.CaseLedgerLine{Id: cause, Cause: cause, Account: network.Name, Amount: amount})
				}
			}
			line("credits", account.credited)
			line("given back", -account.givenBack)
			for _, kind := range slices.Sorted(maps.Keys(account.kindCharged)) {
				line(kind, -account.kindCharged[kind])
			}
		}
		return state, nil
	})
}

// The accounts as the stores held them once every device and block had closed.
func (self *caseClose) computeAccountsLeft() (map[server.Id]*caseComputeAccount, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.computeAccounts == nil && self.computeAccountsErr == nil {
		return nil, errors.New("the world has not closed")
	}
	return self.computeAccounts, self.computeAccountsErr
}

// Holds every compute account of the world to its own lots and charges. It stands among the surprises, so a case that
// leaves its money out, since it buys nothing or counts it in its steps, is held to it too.
func (self *caseClose) readComputeBooks(ctx context.Context) (*sidecartest.CaseReading, error) {
	reading := sidecartest.NewCaseReading()
	reading.Looked("compute ledger", 1)
	accounts, err := self.computeAccountsLeft()
	if err != nil {
		return nil, err
	}
	reading.Note("compute accounts", fmt.Sprint(len(accounts)))
	wrong, open, retired := []string{}, 0, 0
	for networkId, account := range accounts {
		open += account.openCount
		if account.retired {
			retired += 1
			continue
		}
		if want := account.want(); account.balance != want {
			wrong = append(wrong, fmt.Sprintf("network %s holds %d nanodollars, and its lots and charges come to %d", networkId, account.balance, want))
		}
	}
	reading.Note("compute operations left open", fmt.Sprint(open))
	reading.Note("compute accounts that went with their networks", fmt.Sprint(retired))
	slices.Sort(wrong)
	for _, each := range wrong {
		reading.Findf("%s", each)
	}
	return reading, nil
}
