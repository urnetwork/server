// The list of statements that take the users out of a backup's copy
// (backup_contract_user_schema.go), on a database with the switch in each state.
package server

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
)

// The function returns text and changes nothing, on every database: without a
// row, with the unlink off and with no time it lists nothing; with the unlink on
// it lists every statement in order, each naming the first contract id minted
// five minutes after the switch.
func TestBackupContractUserStatementsAreTextWithTheSwitchsTime(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		statements := func() (texts []string) {
			Db(ctx, func(conn PgConn) {
				result, err := conn.Query(ctx, `SELECT statement FROM backup_contract_user_statements() ORDER BY statement_order`)
				WithPgResult(result, err, func() {
					for result.Next() {
						var text string
						Raise(result.Scan(&text))
						texts = append(texts, text)
					}
				})
			})
			return
		}
		set := func(on any, switchTime any) {
			Tx(ctx, func(tx PgTx) {
				RaisePgResult(tx.Exec(ctx, `
					INSERT INTO contract_user_cut (singleton_id, unlink_at_close, unlink_at_close_time, update_time)
					VALUES (1, $1, $2, now() AT TIME ZONE 'UTC')
					ON CONFLICT (singleton_id) DO UPDATE SET unlink_at_close = EXCLUDED.unlink_at_close, unlink_at_close_time = EXCLUDED.unlink_at_close_time
				`, on, switchTime))
			})
		}
		switchTime := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
		connect.AssertEqual(t, len(statements()), 0)
		set(false, switchTime)
		connect.AssertEqual(t, len(statements()), 0)
		set(true, nil)
		connect.AssertEqual(t, len(statements()), 0)

		set(true, switchTime)
		texts := statements()
		connect.AssertEqual(t, len(texts), len(backupContractUserStatements))
		first := "'" + ContractIdFloor(switchTime.Add(5*time.Minute)).String() + "'"
		bound := 0
		for i, text := range texts {
			if strings.Contains(text, "%1$L") {
				t.Errorf("statement %d was not completed: %s", i, text)
			}
			if strings.Contains(backupContractUserStatements[i], "%1$L") {
				bound++
				if !strings.Contains(text, first) {
					t.Errorf("statement %d does not begin at %s: %s", i, first, text)
				}
			}
		}
		connect.AssertEqual(t, bound, 2)
	})
}
