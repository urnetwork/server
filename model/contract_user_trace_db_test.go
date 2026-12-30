// The keys of the contracts' user side and the users of closed contracts,
// searched for in the files a database leaves behind. A test's connection
// cannot read those, so a program beside the test does: it owns the closed
// instance, and this test hands it the names and the bytes to look for.
package model

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The folder that the test shares with the program that searches. Unset, the
// test is skipped.
const contractUserTraceDirEnv = "URNETWORK_CONTRACT_USER_TRACE_DIR"

// Leaves contracts of one user in every state, and live keys, in the database
// and Redis. The program finds in the folder:
//   - database: the database's name;
//   - users: the user's device, network, balance and second device, one a line,
//     which a file of destination-only contracts may not hold;
//   - secrets: every live key's bytes as hex, one a line, which nothing on disk
//     may hold but the key table's own file;
//   - ready: written last.
//
// It answers with done: "ok", or what it found.
func TestContractUserLeavesNoTraceInFiles(t *testing.T) {
	dir := os.Getenv(contractUserTraceDirEnv)
	if dir == "" {
		t.Skip("set " + contractUserTraceDirEnv + ", with the program that searches the instance's files beside it")
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		f := newBackupContractUserFixture(t, ctx)
		for _, keys := range []*contractUserKeyring{contractUserSealKeys, contractUserJudgeKeys} {
			if _, err := keys.sealKey(ctx); err != nil {
				t.Fatal(err)
			}
		}
		secrets := []string{}
		for _, key := range readTestContractUserKeys(t, ctx) {
			server.Raise(key.secret.use(func(secret []byte) error {
				secrets = append(secrets, hex.EncodeToString(secret))
				return nil
			}))
		}
		if len(secrets) < 2 {
			t.Fatalf("%d keys, want one to seal with and the judge's", len(secrets))
		}
		var database string
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT current_database()`).Scan(&database))
		})
		write := func(name string, lines ...string) {
			server.Raise(os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0644))
		}
		write("database", database)
		write("users", f.parties.userId.String(), f.parties.userNetworkId.String(), f.parties.balance.BalanceId.String(), f.ownId.String())
		write("secrets", secrets...)
		write("ready")

		// another program's work, which nothing here can signal
		deadline := time.Now().Add(20 * time.Minute)
		for {
			answer, err := os.ReadFile(filepath.Join(dir, "done"))
			if err == nil {
				if result := strings.TrimSpace(string(answer)); result != "ok" {
					t.Fatal(result)
				}
				return
			}
			if deadline.Before(time.Now()) {
				t.Fatalf("the program that searches gave no answer: %v", err)
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(200 * time.Millisecond):
			}
		}
	})
}
