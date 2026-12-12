package server

// A claim on one Redis key, for work that runs at most once per key while the
// key's record lives, such as a contract request id
// (controller/connect_contract_create_request.go). A caller claims the key with
// a value of its own before the work, one that carries a token no other caller
// has, then replaces its claim with the work's record, or gives the claim
// back. The replacement and the release compare the key's value with the
// caller's claim value first, so a caller whose claim ended, and was taken by
// another caller since, changes nothing.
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

// Replaces the caller's claim with its record.
var redisClaimRecordScript = NewRedisScript("claim_record", `
if redis.call('GET', KEYS[1]) == ARGV[1] then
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

// Replaces the claim claimValue at key with value, for recordTimeout. False
// when the key no longer holds that claim: it ended, and may have been taken
// since. ctx must carry a deadline.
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
