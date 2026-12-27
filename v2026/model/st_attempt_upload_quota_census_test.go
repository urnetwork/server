// How many reads of a bound-client census one budget hour admits, through the
// real Redis script with an explicit clock. A read charges every client once
// for the POST with the whole census and, when that POST's RPC work is refused,
// once more for the envelopes that replace it. A read can't be continued in the
// next hour: its first refusal discards the whole read.
package model

import (
	"errors"
	"testing"

	"github.com/urfoundation/sn/v2026/protocol"
	"github.com/urnetwork/server/v2026"
)

// One client's charge for one POST.
const stClientKeyCensusChargeBytes = uint64(protocol.MaxClientKeyHistoryResponseBytes)

// A census's reads in one account's budget, hour by hour.
type stClientKeyCensusHours struct {
	budget StAttemptUploadBudget
	keys   []string
}

// Charges one read of the census in the hour that starts at hourSeconds, and
// reports whether every charge was admitted. A refusal must carry the rest of
// the hour.
func (self *stClientKeyCensusHours) read(t testing.TB, client server.RedisClient, charges int, hourSeconds int64) bool {
	t.Helper()
	for range charges {
		err := reserveStAttemptUploadWithClient(t.Context(), client, self.keys, stClientKeyCensusChargeBytes, self.budget, hourSeconds+600)
		if err == nil {
			continue
		}
		var limited interface{ RetryAfterSeconds() int }
		if !errors.As(err, &limited) || limited.RetryAfterSeconds() != 3000 {
			t.Fatalf("a charge failed other than by the hour's budget: %v", err)
		}
		return false
	}
	return true
}

// Runs one case with empty counters.
func stClientKeyCensusTest(t *testing.T, budget StAttemptUploadBudget, run func(t testing.TB, client server.RedisClient, hours *stClientKeyCensusHours)) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		hours := &stClientKeyCensusHours{budget: budget, keys: stAttemptUploadQuotaKeys(StDeploymentKey(server.NewId().String()), server.NewId())}
		server.RedisDoOnce(tb.Context(), func(client server.RedisClient) {
			run(tb, client, hours)
		})
	})
}

// 38 clients with one charge each are refused in every hour of a day by a
// budget of 32 charges: a later hour starts over and stops at the same client.
func TestStClientKeyCensusOf38NeverFitsA32ChargeHour(t *testing.T) {
	budget := StAttemptUploadBudget{RequestsPerHour: 4096, BytesPerHour: 1024 * 1024 * 1024, AccountRequestsPerHour: 1024, AccountBytesPerHour: 32 * stClientKeyCensusChargeBytes}
	stClientKeyCensusTest(t, budget, func(t testing.TB, client server.RedisClient, hours *stClientKeyCensusHours) {
		for hour := int64(0); hour < 24; hour += 1 {
			if hours.read(t, client, 38, 3600*(hour+2)) {
				t.Fatalf("hour %d admitted 38 clients in 32 charges", hour)
			}
		}
	})
}

// The raised budget admits a read of 38 clients that is posted twice, 76
// charges, three times in one hour, and refuses the fourth.
func TestStClientKeyCensusOf38FitsTheRaisedBudgetThreeTimesAnHour(t *testing.T) {
	budget := StAttemptUploadBudget{RequestsPerHour: 4096, BytesPerHour: 4 * 1024 * 1024 * 1024, AccountRequestsPerHour: 1024, AccountBytesPerHour: 2 * 1024 * 1024 * 1024}
	stClientKeyCensusTest(t, budget, func(t testing.TB, client server.RedisClient, hours *stClientKeyCensusHours) {
		charges := 38 * protocol.MaxClientKeyObservationReservationAttempts
		for read := range 3 {
			if !hours.read(t, client, charges, 7200) {
				t.Fatalf("read %d of 38 clients was refused", read)
			}
		}
		if hours.read(t, client, charges, 7200) {
			t.Fatal("a fourth read of 38 clients passed 256 charges")
		}
		if !hours.read(t, client, charges, 10800) {
			t.Fatal("the next hour refused a read of 38 clients")
		}
	})
}

// 128 clients posted twice are exactly the raised budget's 256 charges, so
// within two hours one full read fits whatever the first hour already held.
func TestStClientKeyCensusOf128FitsTheRaisedBudgetOnceAnHour(t *testing.T) {
	budget := StAttemptUploadBudget{RequestsPerHour: 4096, BytesPerHour: 4 * 1024 * 1024 * 1024, AccountRequestsPerHour: 1024, AccountBytesPerHour: 2 * 1024 * 1024 * 1024}
	stClientKeyCensusTest(t, budget, func(t testing.TB, client server.RedisClient, hours *stClientKeyCensusHours) {
		charges := 128 * protocol.MaxClientKeyObservationReservationAttempts
		if !hours.read(t, client, 1, 7200) {
			t.Fatal("an empty hour refused one charge")
		}
		if hours.read(t, client, charges, 7200) {
			t.Fatal("an hour with a charge in it admitted 256 more")
		}
		if !hours.read(t, client, charges, 10800) {
			t.Fatal("a fresh hour refused a read of 128 clients")
		}
	})
}

// The deployment's 4 GiB hold two accounts at their full 2 GiB.
func TestStClientKeyCensusRaisedBudgetHoldsTwoAccounts(t *testing.T) {
	budget := StAttemptUploadBudget{RequestsPerHour: 4096, BytesPerHour: 4 * 1024 * 1024 * 1024, AccountRequestsPerHour: 1024, AccountBytesPerHour: 2 * 1024 * 1024 * 1024}
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		deployment := StDeploymentKey(server.NewId().String())
		server.RedisDoOnce(tb.Context(), func(client server.RedisClient) {
			for range 2 {
				hours := &stClientKeyCensusHours{budget: budget, keys: stAttemptUploadQuotaKeys(deployment, server.NewId())}
				if !hours.read(tb, client, 256, 7200) {
					tb.Fatal("an account was refused within its own budget")
				}
			}
			third := &stClientKeyCensusHours{budget: budget, keys: stAttemptUploadQuotaKeys(deployment, server.NewId())}
			if third.read(tb, client, 1, 7200) {
				tb.Fatal("a third account passed the deployment's budget")
			}
		})
	})
}
