// The parts of a contract's record that name its user, and the switch that
// leaves some of them out.
//
// A contract links two sides: the user's device, account, payer and balance,
// and the provider. One switch cuts a part of that link:
//   - side records (sideRecords): the rows beside a contract that outlive its
//     settlement name the provider alone. A sweep holds an id of its own in
//     place of the balance, a charged escrow row goes with its debit, and the
//     user's close report keeps neither the device nor its signed original.
//
// contract_user_cut holds the switch, one row that every process reads again
// within a cache's refresh interval (contract_tx_cache.go). Without a row, or
// where a column is NULL, the code's defaults apply. A switch decides what is
// written; both forms are always read, so switching it back loses nothing.
package model

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

type ContractUserCut struct {
	SideRecords bool
}

// Side records are safe beside every release: nothing reads what they leave
// out.
func DefaultContractUserCut() *ContractUserCut {
	return &ContractUserCut{
		SideRecords: true,
	}
}

var contractUserCuts = newContractTxCache(defaultContractTxCacheSettings(), readContractUserCut)

var contractUserCutSwitch = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "urnetwork_contract_user_cut_switch",
	Help: "The switches that keep a contract's user out of its record, as this process last read them: 1 on, 0 off.",
}, []string{"switch"})

func init() {
	prometheus.MustRegister(contractUserCutSwitch)
}

func readContractUserCut(ctx context.Context, query server.PgCanQuery) *ContractUserCut {
	cut := DefaultContractUserCut()
	result, err := query.Query(ctx, `
		SELECT
			coalesce(side_records, $1)
		FROM contract_user_cut
		WHERE singleton_id = 1
	`, cut.SideRecords)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&cut.SideRecords))
		}
	})
	for name, on := range map[string]bool{"side_records": cut.SideRecords} {
		value := 0.0
		if on {
			value = 1
		}
		contractUserCutSwitch.WithLabelValues(name).Set(value)
	}
	return cut
}

// The switches as the database has them now.
func GetContractUserCut(ctx context.Context) (cut *ContractUserCut) {
	server.Db(ctx, func(conn server.PgConn) {
		cut = readContractUserCut(ctx, conn)
	})
	return
}

// What an operator asks of one switch; empty leaves it as it is.
type ContractUserCutSwitch string

const (
	ContractUserCutOn  ContractUserCutSwitch = "on"
	ContractUserCutOff ContractUserCutSwitch = "off"
	// back to the code's own
	ContractUserCutDefault ContractUserCutSwitch = "default"
)

func (self ContractUserCutSwitch) apply(stored *bool) (*bool, error) {
	on, off := true, false
	switch self {
	case "":
		return stored, nil
	case ContractUserCutOn:
		return &on, nil
	case ContractUserCutOff:
		return &off, nil
	case ContractUserCutDefault:
		return nil, nil
	default:
		return nil, fmt.Errorf("a switch is on, off or default, not %q", string(self))
	}
}

type ContractUserCutChange struct {
	SideRecords ContractUserCutSwitch
}

// Changes the switch and returns it as it then is. Every process follows
// within a cache's refresh interval.
func SetContractUserCut(ctx context.Context, change *ContractUserCutChange) (cut *ContractUserCut, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		var sideRecords *bool
		server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE contract_user_cut IN SHARE ROW EXCLUSIVE MODE`))
		result, err := tx.Query(ctx, `SELECT side_records FROM contract_user_cut WHERE singleton_id = 1`)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&sideRecords))
			}
		})
		if sideRecords, returnErr = change.SideRecords.apply(sideRecords); returnErr != nil {
			return
		}
		cut = DefaultContractUserCut()
		if sideRecords != nil {
			cut.SideRecords = *sideRecords
		}
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO contract_user_cut (singleton_id, side_records, update_time)
			VALUES (1, $1, now() AT TIME ZONE 'UTC')
			ON CONFLICT (singleton_id) DO UPDATE
			SET
				side_records = EXCLUDED.side_records,
				update_time = EXCLUDED.update_time
		`, sideRecords))
	}, server.TxReadCommitted)
	return
}

// Forgets the switches this process read, for a test that sets them.
func Testing_ForgetContractUserCut() {
	contractUserCuts.forget()
}

// Which ends of a contract are its user: the usage origin's, and the other too
// when both are of one network, a user's own devices. A legacy direction says
// neither, and its rows keep what they always held.
func contractUserSides(sourceNetworkId server.Id, destinationNetworkId server.Id, usageOriginIsSource *bool) (source bool, destination bool) {
	if usageOriginIsSource == nil {
		return false, false
	}
	own := sourceNetworkId == destinationNetworkId
	return *usageOriginIsSource || own, !*usageOriginIsSource || own
}

// An id that stands where a row named the user: made from the contract and the
// row's place in it alone, so it says nothing the row does not, and writing the
// row again finds it.
func contractNamelessId(use string, contractId server.Id, place string) (id server.Id) {
	hash := sha256.New()
	hash.Write([]byte(use))
	hash.Write([]byte{0})
	hash.Write(contractId.Bytes())
	hash.Write([]byte(place))
	copy(id[:], hash.Sum(nil))
	return
}

// The client id of the user's close reports of one side of a contract.
func contractNamelessReporterId(contractId server.Id, party ContractParty) server.Id {
	return contractNamelessId("close reporter", contractId, string(party))
}
