package work

import (
	"context"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The unlink job runs under a RunOnce key of its own, which a build before
// the unlink once final does not know, so a worker of such a build cannot
// take its first run during a deploy and push it back a day; the post of a
// task such a build scheduled hands the job to it.
func TestCryptoPaymentUnlinkRunsUnderItsOwnKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession := session.Testing_CreateClientSession(ctx, nil)
		// a RunOnce key is stored as its parts in JSON
		count := func(key string) (pending int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task WHERE run_once_key = $1`, task.RunOnce(key).String()).Scan(&pending))
			})
			return
		}

		server.Tx(ctx, func(tx server.PgTx) {
			ScheduleCryptoPaymentUnlink(clientSession, tx)
		})
		if count(cryptoPaymentUnlinkRunOnceKey) != 1 || count("crypto_payment_unlink") != 0 {
			t.Fatalf("the unlink job is scheduled under %d %s and %d crypto_payment_unlink", count(cryptoPaymentUnlinkRunOnceKey), cryptoPaymentUnlinkRunOnceKey, count("crypto_payment_unlink"))
		}

		// an older build's task hands the job over at its post
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(CryptoPaymentUnlinkPost(&CryptoPaymentUnlinkArgs{}, &CryptoPaymentUnlinkResult{}, clientSession, tx))
		})
		if count(cryptoPaymentUnlinkRunOnceKey) != 1 || count("crypto_payment_unlink") != 0 {
			t.Fatal("an older build's unlink task scheduled itself again")
		}
	})
}
