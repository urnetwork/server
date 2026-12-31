// The parts of a contract's record that name its user, and the switches that
// leave them out.
//
// A contract links two sides: the user's device, account, payer and balance,
// and the provider. Two switches cut that link step by step:
//   - side records (sideRecords): the rows beside a contract that outlive its
//     settlement name the provider alone. A sweep holds an id of its own in
//     place of the balance, a charged escrow row goes with its debit, and the
//     user's close report keeps neither the device nor its signed original;
//   - unlink at close (unlinkAtClose): the write that sets the outcome takes
//     the user out of the contract row.
//
// contract_user_cut holds the switches, one row that every process reads again
// within a cache's refresh interval (contract_tx_cache.go). Without a row, or
// where a column is NULL, the code's defaults apply. A switch decides what is
// written; both forms are always read, so switching one back loses nothing.
package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/server"
)

type ContractUserCut struct {
	SideRecords   bool
	UnlinkAtClose bool
}

// Side records are safe beside every release: nothing reads what they leave
// out. The unlink at the close needs every running process to read the form it
// writes, and the weekly settlement to have answered a whole week both ways, so
// an operator turns it on.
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
			coalesce(side_records, $1),
			coalesce(unlink_at_close, $2)
		FROM contract_user_cut
		WHERE singleton_id = 1
	`, cut.SideRecords, cut.UnlinkAtClose)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&cut.SideRecords, &cut.UnlinkAtClose))
		}
	})
	for name, on := range map[string]bool{"side_records": cut.SideRecords, "unlink_at_close": cut.UnlinkAtClose} {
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
	SideRecords   ContractUserCutSwitch
	UnlinkAtClose ContractUserCutSwitch
}

// Changes switches and returns all of them as they then are. Every process
// follows within a cache's refresh interval. Each step builds on the one before it,
// so a step cannot be on while the one before it is off.
func SetContractUserCut(ctx context.Context, change *ContractUserCutChange) (cut *ContractUserCut, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		var sideRecords, unlinkAtClose *bool
		server.RaisePgResult(tx.Exec(ctx, `LOCK TABLE contract_user_cut IN SHARE ROW EXCLUSIVE MODE`))
		result, err := tx.Query(ctx, `SELECT side_records, unlink_at_close FROM contract_user_cut WHERE singleton_id = 1`)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&sideRecords, &unlinkAtClose))
			}
		})
		var sideErr, unlinkErr error
		sideRecords, sideErr = change.SideRecords.apply(sideRecords)
		unlinkAtClose, unlinkErr = change.UnlinkAtClose.apply(unlinkAtClose)
		if returnErr = errors.Join(sideErr, unlinkErr); returnErr != nil {
			return
		}
		cut = DefaultContractUserCut()
		for _, field := range []struct {
			stored *bool
			value  *bool
		}{{sideRecords, &cut.SideRecords}, {unlinkAtClose, &cut.UnlinkAtClose}} {
			if field.stored != nil {
				*field.value = *field.stored
			}
		}
		if cut.UnlinkAtClose && !cut.SideRecords {
			cut, returnErr = nil, errors.New("the unlink at the close needs the side records")
			return
		}
		if cut.UnlinkAtClose {
			// Return traffic finds a closed contract only through the return
			// list then, the open and close sets copy parties of their own, and
			// a close without an answer keeps its names.
			var listComplete, setsKept, payersPublished bool
			server.Raise(tx.QueryRow(ctx, `
				SELECT
					EXISTS (SELECT 1 FROM contract_origin_linger_state WHERE singleton AND complete_time <= clock_timestamp() AT TIME ZONE 'UTC'),
					EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = 'transfer_contract'::regclass AND tgname = $1 AND NOT tgisinternal),
					EXISTS (SELECT 1 FROM st_measurement_networks)
			`, server.ContractHotCloseUpdateTriggerName).Scan(&listComplete, &setsKept, &payersPublished))
			if !listComplete || setsKept || !payersPublished {
				cut, returnErr = nil, fmt.Errorf("the unlink at the close needs the return list complete (%t), the contract open and close sets off (%t) and the measurement payers published (%t), without which no close has an answer", listComplete, !setsKept, payersPublished)
				return
			}
		}
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO contract_user_cut (singleton_id, side_records, unlink_at_close, update_time, unlink_at_close_time)
			VALUES (1, $1, $2, now() AT TIME ZONE 'UTC', CASE WHEN $3::boolean THEN now() AT TIME ZONE 'UTC' END)
			ON CONFLICT (singleton_id) DO UPDATE
			SET
				-- since when the unlink has been on without a break
				unlink_at_close_time = CASE WHEN $3::boolean THEN COALESCE(contract_user_cut.unlink_at_close_time, EXCLUDED.unlink_at_close_time) END,
				side_records = EXCLUDED.side_records,
				unlink_at_close = EXCLUDED.unlink_at_close,
				update_time = EXCLUDED.update_time
		`, sideRecords, unlinkAtClose, cut.UnlinkAtClose))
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

// contractNamelessId in a statement, of the uuid contractId and the text place.
func contractNamelessIdSql(use string, contractId string, place string) string {
	return fmt.Sprintf(`encode(substring(sha256(convert_to('%s', 'UTF8') || decode('00', 'hex') || uuid_send(%s) || convert_to(%s, 'UTF8')) FROM 1 FOR 16), 'hex')::uuid`,
		use, contractId, place)
}

const contractNamelessReporterUse = "close reporter"

// The client id of the user's close reports of one side of a contract.
func contractNamelessReporterId(contractId server.Id, party ContractParty) server.Id {
	return contractNamelessId(contractNamelessReporterUse, contractId, string(party))
}
