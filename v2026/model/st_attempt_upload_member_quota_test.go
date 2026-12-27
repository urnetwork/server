// A batch is charged once per member, whole or not at all, and a charge covers
// a bounded number of attempts at that member's exact request. Real Redis
// executes the script.
package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/server/v2026"
)

func stAttemptUploadTestMembers(names ...string) [][sha256.Size]byte {
	members := make([][sha256.Size]byte, len(names))
	for index, name := range names {
		members[index] = sha256.Sum256([]byte(name))
	}
	return members
}

// One deployment's budget on a clock the test owns.
type stAttemptUploadMemberTest struct {
	t          testing.TB
	client     server.RedisClient
	deployment StDeploymentKey
	budget     StAttemptUploadBudget
	now        int64
}

func (self *stAttemptUploadMemberTest) reserve(accountId server.Id, attempts int, names ...string) error {
	self.t.Helper()
	return reserveStAttemptUploadMembersWithClient(self.t.Context(), self.client, stAttemptUploadQuotaKeys(self.deployment, accountId), stAttemptUploadMemberKeys(self.deployment, accountId, stAttemptUploadTestMembers(names...)), attempts, 8, self.budget, self.now)
}

// The account's requests counter, "" before its first charge.
func (self *stAttemptUploadMemberTest) charges(accountId server.Id) string {
	self.t.Helper()
	values, err := self.client.HGetAll(self.t.Context(), stAttemptUploadQuotaKeys(self.deployment, accountId)[1]).Result()
	if err != nil {
		self.t.Fatal(err)
	}
	return values["requests"]
}

func (self *stAttemptUploadMemberTest) want(accountId server.Id, err error, charges string, step string) {
	self.t.Helper()
	if err != nil {
		self.t.Fatalf("%s: %v", step, err)
	}
	if found := self.charges(accountId); found != charges {
		self.t.Fatalf("%s: %s charges, want %s", step, found, charges)
	}
}

func runStAttemptUploadMemberTest(t *testing.T, accountCharges uint64, run func(test *stAttemptUploadMemberTest)) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		server.RedisDoOnce(t.Context(), func(client server.RedisClient) {
			run(&stAttemptUploadMemberTest{t: t, client: client, deployment: StDeploymentKey(server.NewId().String()), now: 7200,
				budget: StAttemptUploadBudget{RequestsPerHour: 1000, BytesPerHour: 8000, AccountRequestsPerHour: accountCharges, AccountBytesPerHour: 8 * accountCharges}})
		})
	})
}

// 2026-12-21: a failed census of 96 clients was charged again in full by its
// one retry, and the hour's budget went to a read that never succeeded.
func TestStAttemptUploadMembersAreChargedOnceForAFailedBatchAndItsRetry(t *testing.T) {
	runStAttemptUploadMemberTest(t, 100, func(test *stAttemptUploadMemberTest) {
		account := server.NewId()
		test.want(account, test.reserve(account, 2, "a", "b", "c"), "3", "first attempt")
		test.want(account, test.reserve(account, 2, "a", "b", "c"), "3", "whole retry")
		// A charge covers its two attempts and no more: replaying one batch
		// spends the budget like any other work.
		test.want(account, test.reserve(account, 2, "a", "b", "c"), "6", "third attempt")
		test.want(account, test.reserve(account, 2, "a", "b", "c"), "6", "fourth attempt")
	})
}

func TestStAttemptUploadMembersAreChargedOnceAcrossSmallerParts(t *testing.T) {
	runStAttemptUploadMemberTest(t, 100, func(test *stAttemptUploadMemberTest) {
		account := server.NewId()
		test.want(account, test.reserve(account, 2, "a", "b", "c"), "3", "refused whole")
		test.want(account, test.reserve(account, 2, "a", "b"), "3", "first part")
		test.want(account, test.reserve(account, 2, "c", "d"), "4", "second part with a new member")
	})
}

// Covers nothing but the exact member of the exact account that paid.
func TestStAttemptUploadMemberChargeCoversOnlyItsOwnRequest(t *testing.T) {
	runStAttemptUploadMemberTest(t, 100, func(test *stAttemptUploadMemberTest) {
		account, other := server.NewId(), server.NewId()
		test.want(account, test.reserve(account, 2, "a"), "1", "first account")
		test.want(other, test.reserve(other, 2, "a"), "1", "same request, other account")
		test.want(account, test.reserve(account, 2, "a with a fresh nonce"), "2", "fresh nonce")
		// The plain reservation of an artifact upload has no members.
		test.want(account, reserveStAttemptUploadWithClient(t.Context(), test.client, stAttemptUploadQuotaKeys(test.deployment, account), 8, test.budget, test.now), "3", "plain upload")
	})
}

// A batch that does not fit charges nothing, so what is left of the hour still
// admits smaller work; a paid attempt is admitted in a spent hour.
func TestStAttemptUploadMembersThatDoNotFitChargeNothing(t *testing.T) {
	runStAttemptUploadMemberTest(t, 4, func(test *stAttemptUploadMemberTest) {
		account := server.NewId()
		test.want(account, test.reserve(account, 2, "a", "b"), "2", "fits")
		var limited interface{ RetryAfterSeconds() int }
		if err := test.reserve(account, 2, "c", "d", "e"); !errors.As(err, &limited) || limited.RetryAfterSeconds() != 3600 {
			t.Fatalf("a batch past the hour's budget: %v", err)
		}
		test.want(account, nil, "2", "refused batch")
		test.want(account, test.reserve(account, 2, "c", "d"), "4", "smaller batch")
		if err := test.reserve(account, 2, "a", "f"); !errors.As(err, &limited) {
			t.Fatalf("a paid member carried an unpaid one past the budget: %v", err)
		}
		test.want(account, test.reserve(account, 2, "a", "b"), "4", "paid retry in a spent hour")
		if err := test.reserve(account, 2, "a", "b"); !errors.As(err, &limited) {
			t.Fatalf("a third attempt was free: %v", err)
		}
	})
}

// A retry just past the hour is still the paid one, and the new hour starts
// without a charge for it.
func TestStAttemptUploadMemberRetryIsCoveredAcrossTheHour(t *testing.T) {
	runStAttemptUploadMemberTest(t, 4, func(test *stAttemptUploadMemberTest) {
		account := server.NewId()
		test.now = 7199
		test.want(account, test.reserve(account, 2, "a", "b"), "2", "end of the hour")
		test.now = 7200
		test.want(account, test.reserve(account, 2, "a", "b"), "2", "retry in the next hour")
		test.want(account, test.reserve(account, 2, "c"), "1", "first charge of the next hour")
	})
}

// Simultaneous retries of one paid request cannot share its one covered attempt.
func TestStAttemptUploadMemberCoverHasOneAtomicWinner(t *testing.T) {
	runStAttemptUploadMemberTest(t, 1, func(test *stAttemptUploadMemberTest) {
		account := server.NewId()
		test.want(account, test.reserve(account, 2, "a"), "1", "first attempt")
		results := make([]error, 8)
		var joined sync.WaitGroup
		for index := range results {
			joined.Go(func() { results[index] = test.reserve(account, 2, "a") })
		}
		joined.Wait()
		admitted := 0
		for _, err := range results {
			var limited interface{ RetryAfterSeconds() int }
			if err == nil {
				admitted += 1
			} else if !errors.As(err, &limited) {
				t.Fatal(err)
			}
		}
		if admitted != 1 {
			t.Fatalf("%d of %d simultaneous retries were covered by one charge", admitted, len(results))
		}
	})
}

// A malformed member state refuses before any write.
func TestStAttemptUploadMembersRejectCorruptionBeforeEitherWrite(t *testing.T) {
	runStAttemptUploadMemberTest(t, 100, func(test *stAttemptUploadMemberTest) {
		for _, value := range []string{"0", "-1", "1.5", "2", "many"} {
			account := server.NewId()
			key := stAttemptUploadMemberKeys(test.deployment, account, stAttemptUploadTestMembers("a"))[0]
			if err := test.client.Set(t.Context(), key, value, 0).Err(); err != nil {
				t.Fatal(err)
			}
			if err := test.reserve(account, 2, "a", "b"); err == nil || test.charges(account) != "" {
				t.Fatalf("member state %q: %v with %q charges", value, err, test.charges(account))
			}
		}
	})
}

// Members live in the counters' cluster slot, and their state outlives neither
// the hour that the cover is for nor the counters.
func TestStAttemptUploadMemberKeysShareOneSlotAndExpire(t *testing.T) {
	runStAttemptUploadMemberTest(t, 100, func(test *stAttemptUploadMemberTest) {
		account := server.NewId()
		counters := stAttemptUploadQuotaKeys(test.deployment, account)
		keys := stAttemptUploadMemberKeys(test.deployment, account, stAttemptUploadTestMembers("a", "b"))
		slot := counters[0][:strings.IndexByte(counters[0], '}')+1]
		for _, key := range keys {
			if !strings.HasPrefix(key, slot) || strings.Count(key, "{") != 1 {
				t.Fatalf("member key %q left the counters' slot %q", key, slot)
			}
		}
		if keys[0] == keys[1] || !reflect.DeepEqual(keys, stAttemptUploadMemberKeys(test.deployment, account, stAttemptUploadTestMembers("a", "b"))) {
			t.Fatal("member keys are not one per member")
		}
		if err := test.reserve(account, 2, "a", "b"); err != nil {
			t.Fatal(err)
		}
		for _, key := range keys {
			if ttl, err := test.client.TTL(t.Context(), key).Result(); err != nil || ttl <= 0 || ttl.Seconds() > 3600 {
				t.Fatalf("member state lives %s, %v", ttl, err)
			}
		}
		if err := test.reserve(account, 2, "a"); err != nil {
			t.Fatal(err)
		}
		if exists, err := test.client.Exists(t.Context(), keys...).Result(); err != nil || exists != 1 {
			t.Fatalf("%d member states after one cover was used up, %v", exists, err)
		}
	})
}

// Nothing malformed acquires a Redis client.
func TestStAttemptUploadMembersRejectInvalidBeforeRedis(t *testing.T) {
	t.Parallel()
	budget := stAttemptUploadTestBudget()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, err := range map[string]error{
		"no member":        ReserveStAttemptUploadMembers(t.Context(), "test", server.NewId(), nil, 2, 1, budget),
		"too many members": ReserveStAttemptUploadMembers(t.Context(), "test", server.NewId(), make([][sha256.Size]byte, StAttemptUploadMaximumMembers+1), 2, 1, budget),
		"no attempt":       ReserveStAttemptUploadMembers(t.Context(), "test", server.NewId(), stAttemptUploadTestMembers("a"), 0, 1, budget),
		"one member twice": ReserveStAttemptUploadMembers(t.Context(), "test", server.NewId(), stAttemptUploadTestMembers("a", "b", "a"), 2, 1, budget),
		"no account":       ReserveStAttemptUploadMembers(t.Context(), "test", server.Id{}, stAttemptUploadTestMembers("a"), 2, 1, budget),
		"canceled":         ReserveStAttemptUploadMembers(canceled, "test", server.NewId(), stAttemptUploadTestMembers("a"), 2, 1, budget),
	} {
		if err == nil {
			t.Errorf("%s was admitted", name)
		}
	}
}
