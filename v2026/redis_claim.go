package server

// A claim on one Redis key, for work that runs at most once per key while the
// key's record lives. The Redis records of API idempotency keys
// (router/idempotency_store.go) and of contract request ids
// (controller/connect_contract_create_request.go) both claim, record and give
// back through these calls, so they keep one rule. A caller claims the key
// with a value of its own before the work, one that carries a token no other
// caller has, then replaces its claim with the work's record, or gives the
// claim back. The replacement and the release compare the key's value with the
// caller's claim value first, so a caller whose claim ended, and was taken by
// another caller since, changes nothing.
//
// The record is also written where the key holds nothing: a claim that ended
// while its work still ran, or one whose reply was lost and that never
// landed, when no other caller has claimed the key since. The work ran, so
// its record answers the key's repeats. A value another caller wrote stays.
//
// A claim whose call failed may still have landed: the reply of a write
// that Redis applied can be lost, or arrive after its deadline. Its caller
// records under it after the work, or gives it back, so that a claim it never
// saw does not hold the key until the claim's timeout.
//
// Each call is one round trip under its caller's deadline (RedisWithDeadline,
// keeping a late reply on its connection) and returns a failure instead of
// raising it: the caller decides what an unavailable claim means. The keys,
// values and record formats are the caller's.

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

// Replaces the caller's claim with its record, or writes the record where
// the key holds nothing.
var redisClaimRecordScript = NewRedisScript("claim_record", `
local value = redis.call('GET', KEYS[1])
if value == ARGV[1] or value == false then
	redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
	return 1
end
return 0
`)

// Gives the caller's claim back.
var redisClaimReleaseScript = NewRedisScript("claim_release", `
if redis.call('GET', KEYS[1]) == ARGV[1] then
	return redis.call('DEL', KEYS[1])
end
return 0
`)

// Writes claimValue at key for claimTimeout unless the key holds a value, and
// returns the value that holds it otherwise: one SET NX GET. ctx must carry a
// deadline.
func RedisClaim(ctx context.Context, key string, claimValue []byte, claimTimeout time.Duration) (previous []byte, claimed bool, returnErr error) {
	returnErr = RedisWithDeadline(ctx, func(r RedisClient) error {
		value, err := r.SetArgs(ctx, key, claimValue, redis.SetArgs{
			Mode: "NX",
			TTL:  claimTimeout,
			Get:  true,
		}).Bytes()
		if errors.Is(err, redis.Nil) {
			claimed = true
			return nil
		}
		previous = value
		return err
	}, OptRedisKeepLateReplies())
	if returnErr != nil {
		return nil, false, returnErr
	}
	return
}

// Replaces the claim claimValue at key with value, for recordTimeout, or
// writes value where the key holds nothing. False when another value holds
// the key: the claim ended, and another caller's claim or record took it.
// ctx must carry a deadline.
func RedisRecordClaim(ctx context.Context, key string, claimValue []byte, value []byte, recordTimeout time.Duration) (bool, error) {
	var replaced int64
	err := RedisWithDeadline(ctx, func(r RedisClient) error {
		var err error
		replaced, err = redisClaimRecordScript.Run(ctx, r, []string{key}, claimValue, value, max(1, recordTimeout.Milliseconds())).Int64()
		return err
	}, OptRedisKeepLateReplies())
	return err == nil && replaced == 1, err
}

// Removes the claim claimValue at key. Nothing when the key no longer holds
// that claim. ctx must carry a deadline.
func RedisReleaseClaim(ctx context.Context, key string, claimValue []byte) error {
	return RedisWithDeadline(ctx, func(r RedisClient) error {
		return redisClaimReleaseScript.Run(ctx, r, []string{key}, claimValue).Err()
	}, OptRedisKeepLateReplies())
}
