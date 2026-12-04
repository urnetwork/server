package model

// Packet authorization reads only the expiring Redis count and member deadlines.
// Committed lifecycle events maintain membership and a new member renews the pair
// for the maximum contract lifespan. Source initialization/repair is explicit.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"github.com/urnetwork/server"
)

const (
	ContractHoleTtl             = DefaultContractExpiration
	contractHoleMaximumTtl      = DefaultContractExpiration
	contractHoleReadinessMargin = ContractHoleTtl / 2
	contractHoleReplayTtl       = 60 * time.Second
	contractHoleEventLifetime   = server.TxPostCommitTimeout
	contractHoleRedisTimeout    = time.Second
	contractHoleSourceTimeout   = 5 * time.Second
	contractHoleMemberLimit     = 8192
)

var contractHoleCounter = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "urnetwork_contract_hole_operations_total",
	Help: "Redis contract-hole projection operations by bounded outcome",
}, []string{"outcome"})

func init() {
	for _, outcome := range []string{"read_positive", "read_zero", "read_missing", "read_error", "event_expired", "event_error",
		"event_create", "event_remove", "event_invalidate", "refresh_oversized", "refresh_published", "refresh_superseded", "refresh_error", "refresh_incomplete"} {
		contractHoleCounter.WithLabelValues(outcome)
	}
	prometheus.MustRegister(contractHoleCounter)
}

// Client identifiers, rather than network identifiers, name this unordered pair.
// Both directions and a self-pair share exactly one count and one membership set.
// The text is built without fmt: every lease read builds it, and fmt boxed
// both ids and ran its printer for them (CPUOPT7.md §12).
func contractHoleKeys(sourceClientId, destinationClientId server.Id) []string {
	if sourceClientId.Cmp(destinationClientId) > 0 {
		sourceClientId, destinationClientId = destinationClientId, sourceClientId
	}
	prefix := "contract-hole:v2:{" + sourceClientId.String() + ":" + destinationClientId.String() + "}:"
	return []string{prefix + "count", prefix + "members", prefix + "closed", prefix + "publication", prefix + "oversized"}
}

// Each member's score is its immutable deadline, or positive infinity for a
// legacy contract. Expiry removes membership atomically even between refreshes.
// A scalar without matching expiring membership carries no positive authority.
const contractHoleReadScript = `
local value = redis.call('GET', KEYS[1])
local ttl = redis.call('PTTL', KEYS[1])
if not value then return false end
if ttl == -1 or ttl > tonumber(ARGV[2]) then return redis.error_reply('invalid contract hole expiry') end
if ttl <= 0 then return false end
if value ~= '0' and not string.match(value, '^[1-9]%d*$') then return redis.error_reply('invalid contract hole count') end
local count = tonumber(value)
if not count or count > tonumber(ARGV[1]) then return redis.error_reply('invalid contract hole count') end
if count == 0 then return {0, ttl, '0'} end
local memberttl = redis.call('PTTL', KEYS[2])
if memberttl <= 0 or memberttl > tonumber(ARGV[2]) then return redis.error_reply('invalid contract hole member expiry') end
if redis.call('ZCARD', KEYS[2]) ~= count then return redis.error_reply('invalid contract hole membership') end
ttl = math.min(ttl, memberttl)
local now = redis.call('TIME')
local nowms = tonumber(now[1])*1000 + math.floor(tonumber(now[2])/1000)
local expired = redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', nowms)
if expired > 0 then count = redis.call('DECRBY', KEYS[1], expired) end
if count == 0 then
    redis.call('DEL', KEYS[1], KEYS[2])
    return {0, ttl, '0'}
end
local last = redis.call('ZREVRANGE', KEYS[2], 0, 0, 'WITHSCORES')
return {count, ttl, last[2]}
`

// Unknown carries no authorization evidence. A valid expiring zero is an
// explicit negative; lifecycle removal currently deletes zero rather than
// publishing such a marker, so a missing key remains ambiguous during rollout.
type ContractHoleStatus uint8

const (
	ContractHoleUnknown ContractHoleStatus = iota
	ContractHolePositive
	ContractHoleNegative
)

// Missing or expired returns unknown with nil error. Malformed, unavailable or
// canceled returns unknown with its error. This reader never calls PostgreSQL,
// schedules source work or interprets the optional rollout fallback policy.
func ReadContractHole(ctx context.Context, sourceClientId, destinationClientId server.Id) (ContractHoleStatus, error) {
	status, _, err := ReadContractHoleLease(ctx, sourceClientId, destinationClientId)
	return status, err
}

// A positive lease ends no later than both Redis expiry and the last surviving
// contract. Measuring TTL from before I/O conservatively includes request time.
// Callers must also cap their own positive cache by this deadline.
func ReadContractHoleLease(ctx context.Context, sourceClientId, destinationClientId server.Id) (ContractHoleStatus, time.Time, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, contractHoleRedisTimeout)
	defer cancel()
	var values []any
	err := server.RedisWithDeadline(ctx, func(client server.RedisClient) error {
		var err error
		values, err = readContractHoleLeaseWithClient(ctx, client, contractHoleKeys(sourceClientId, destinationClientId))
		return err
	})
	if err != nil {
		if errors.Is(err, server.RedisNil) {
			contractHoleCounter.WithLabelValues("read_missing").Inc()
			return ContractHoleUnknown, time.Time{}, nil
		} else {
			contractHoleCounter.WithLabelValues("read_error").Inc()
		}
		return ContractHoleUnknown, time.Time{}, err
	}
	status, validUntil, err := contractHoleLease(values, started, time.Now())
	if err != nil {
		contractHoleCounter.WithLabelValues("read_error").Inc()
	} else if status == ContractHolePositive {
		contractHoleCounter.WithLabelValues("read_positive").Inc()
	} else if status == ContractHoleNegative {
		contractHoleCounter.WithLabelValues("read_zero").Inc()
	} else {
		contractHoleCounter.WithLabelValues("read_missing").Inc()
	}
	return status, validUntil, err
}

// The reply of contractHoleReadScript, or server.RedisNil for its false, with
// keys from contractHoleKeys.
//
// The read is one MULTI of plain reads, judged here as the script judges them
// (CPUOPT10 data 5). The script also deletes the members whose deadline has
// passed, and the count with them. When the MULTI sees such a member, the read
// runs the script instead, so every state gets the same writes and the same
// reply as from the script alone. Otherwise the script would have written
// nothing, and its reply is the one built here. TIME in the MULTI is the
// script's clock: the node of the keys, at the moment of the reads.
func readContractHoleLeaseWithClient(ctx context.Context, client server.RedisClient, keys []string) ([]any, error) {
	countKey, membersKey := keys[0], keys[1]
	var countCmd *redis.StringCmd
	var countTtlCmd, membersTtlCmd *redis.Cmd
	var membersCountCmd *redis.IntCmd
	var firstCmd, lastCmd *redis.ZSliceCmd
	var timeCmd *redis.TimeCmd
	client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		countCmd = pipe.Get(ctx, countKey)
		countTtlCmd = pipe.Do(ctx, "pttl", countKey)
		membersTtlCmd = pipe.Do(ctx, "pttl", membersKey)
		membersCountCmd = pipe.ZCard(ctx, membersKey)
		firstCmd = pipe.ZRangeWithScores(ctx, membersKey, 0, 0)
		lastCmd = pipe.ZRangeWithScores(ctx, membersKey, -1, -1)
		timeCmd = pipe.Time(ctx)
		return nil
	})

	value, err := countCmd.Result()
	if err != nil {
		// missing is server.RedisNil, as the script's false
		return nil, err
	}
	ttl, err := countTtlCmd.Int64()
	if err != nil {
		return nil, err
	}
	if ttl == -1 || ttl > contractHoleMaximumTtl.Milliseconds() {
		return nil, errors.New("invalid contract hole expiry")
	}
	if ttl <= 0 {
		return nil, server.RedisNil
	}
	if !contractHoleCountText(value) {
		return nil, errors.New("invalid contract hole count")
	}
	count, err := strconv.ParseInt(value, 10, 64)
	if err != nil || count > contractHoleMemberLimit {
		return nil, errors.New("invalid contract hole count")
	}
	if count == 0 {
		return []any{int64(0), ttl, "0"}, nil
	}
	membersTtl, err := membersTtlCmd.Int64()
	if err != nil {
		return nil, err
	}
	if membersTtl <= 0 || membersTtl > contractHoleMaximumTtl.Milliseconds() {
		return nil, errors.New("invalid contract hole member expiry")
	}
	membersCount, err := membersCountCmd.Result()
	if err != nil {
		return nil, err
	}
	if membersCount != count {
		return nil, errors.New("invalid contract hole membership")
	}
	ttl = min(ttl, membersTtl)
	now, err := timeCmd.Result()
	if err != nil {
		return nil, err
	}
	first, err := firstCmd.Result()
	if err != nil {
		return nil, err
	}
	last, err := lastCmd.Result()
	if err != nil {
		return nil, err
	}
	if len(first) != 1 || len(last) != 1 {
		return nil, errors.New("invalid contract hole membership")
	}
	if first[0].Score <= float64(now.UnixMilli()) {
		// the script deletes expired members, and maybe the pair
		return client.Eval(ctx, contractHoleReadScript, keys[:2], contractHoleMemberLimit, contractHoleMaximumTtl.Milliseconds()).Slice()
	}
	// the score as text, which parses to the same float as the script's text
	return []any{count, ttl, strconv.FormatFloat(last[0].Score, 'g', -1, 64)}, nil
}

// Whether value is a count as the script's pattern `^[1-9]%d*$` or "0" accepts.
func contractHoleCountText(value string) bool {
	if value == "0" {
		return true
	}
	if len(value) == 0 || value[0] < '1' || '9' < value[0] {
		return false
	}
	for i := 1; i < len(value); i += 1 {
		if value[i] < '0' || '9' < value[i] {
			return false
		}
	}
	return true
}

// Redis and local time both bound a lease. An elapsed transport budget produces
// unknown; a known last member whose deadline passed is an explicit negative.
func contractHoleLease(values []any, started, now time.Time) (ContractHoleStatus, time.Time, error) {
	if len(values) != 3 {
		return ContractHoleUnknown, time.Time{}, errors.New("invalid contract hole lease")
	}
	count, countOk := values[0].(int64)
	ttl, ttlOk := values[1].(int64)
	last, lastOk := values[2].(string)
	if !countOk || !ttlOk || !lastOk || count < 0 || count > contractHoleMemberLimit || ttl <= 0 || ttl > contractHoleMaximumTtl.Milliseconds() {
		return ContractHoleUnknown, time.Time{}, errors.New("invalid contract hole lease")
	}
	if count == 0 {
		return ContractHoleNegative, time.Time{}, nil
	}
	expiration, err := strconv.ParseFloat(last, 64)
	if err != nil || math.IsNaN(expiration) || expiration <= 0 || (!math.IsInf(expiration, 1) && (expiration != math.Trunc(expiration) || expiration >= float64(math.MaxInt64))) {
		return ContractHoleUnknown, time.Time{}, errors.New("invalid contract hole member deadline")
	}
	validUntil := started.Add(time.Duration(ttl) * time.Millisecond)
	if !math.IsInf(expiration, 1) {
		deadline := time.UnixMilli(int64(expiration))
		if !now.Before(deadline) {
			return ContractHoleNegative, time.Time{}, nil
		}
		if deadline.Before(validUntil) {
			validUntil = deadline
		}
	}
	if !now.Before(validUntil) {
		return ContractHoleUnknown, time.Time{}, nil
	}
	return ContractHolePositive, validUntil, nil
}

// The final Redis-only policy refuses both negative and unknown observations.
// The resident separately owns any explicitly configured temporary bridge.
func HasOpenContractHole(ctx context.Context, sourceClientId, destinationClientId server.Id) bool {
	status, _ := ReadContractHole(ctx, sourceClientId, destinationClientId)
	return status == ContractHolePositive
}

// Tombstones outlive every admitted event. An old create cannot follow a close
// after its tombstone expires because the create's fixed deadline has expired.
// Mutation also cancels an in-flight source snapshot. Membership guards make
// duplicate and ambiguous Redis replies safe to replay within that deadline.
// Only a newly inserted member renews the live pair TTL. Duplicate creates and
// closes preserve it; each member's absolute deadline independently bounds use.
const contractHoleEventScript = `
local now = redis.call('TIME')
local nowms = tonumber(now[1])*1000 + math.floor(tonumber(now[2])/1000)
redis.call('DEL', KEYS[4])
redis.call('ZREMRANGEBYSCORE', KEYS[3], '-inf', nowms)
if ARGV[1] == 'invalidate' then
    redis.call('DEL', KEYS[1], KEYS[2])
    return 0
end
if ARGV[1] == 'oversized' then
    redis.call('SET', KEYS[5], '1', 'PX', ARGV[3])
    redis.call('DEL', KEYS[1], KEYS[2])
    return 0
end
local ttl = redis.call('PTTL', KEYS[2])
if ttl <= 0 then
    redis.call('DEL', KEYS[1], KEYS[2])
    ttl = tonumber(ARGV[3])
else
    local countttl = redis.call('PTTL', KEYS[1])
    if countttl > 0 then ttl = math.min(ttl, countttl) end
end
local expires = nowms + ttl
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', nowms)
local before = redis.call('ZCARD', KEYS[2])
if before > 0 then
    redis.call('SET', KEYS[1], before, 'KEEPTTL')
else
    redis.call('DEL', KEYS[1])
end
if ARGV[1] == 'create' then
    local deadline = ARGV[5]
    if (deadline == '+inf' or tonumber(deadline) > nowms) and not redis.call('GET', KEYS[5]) and not redis.call('ZSCORE', KEYS[3], ARGV[2]) then
        if before >= tonumber(ARGV[4]) and not redis.call('ZSCORE', KEYS[2], ARGV[2]) then
            redis.call('SET', KEYS[5], '1', 'PX', ARGV[3])
            redis.call('DEL', KEYS[1], KEYS[2])
            return 0
        end
        if redis.call('ZADD', KEYS[2], 'NX', deadline, ARGV[2]) == 1 then
            redis.call('INCR', KEYS[1])
            expires = math.max(expires, nowms + tonumber(ARGV[3]))
        end
    end
else
    redis.call('ZADD', KEYS[3], nowms + tonumber(ARGV[6]), ARGV[2])
    redis.call('PEXPIRE', KEYS[3], ARGV[6])
    if redis.call('ZREM', KEYS[2], ARGV[2]) == 1 then
        redis.call('DECR', KEYS[1])
    end
end
local count = redis.call('ZCARD', KEYS[2])
if count == 0 then
    redis.call('DEL', KEYS[1], KEYS[2])
else
    redis.call('PEXPIREAT', KEYS[1], expires)
    redis.call('PEXPIREAT', KEYS[2], expires)
end
return count
`

// Registers while the existing transaction owns the contract. Publication's
// fixed lifetime starts at confirmed commit and includes later post queueing.
// An expired callback stays discarded rather than reviving an old permission.
func contractHoleEventInTx(ctx context.Context, tx server.PgTx, contractId, sourceClientId, destinationClientId server.Id, operation string, expirationTime ...time.Time) {
	server.AddTxPostCommitAt(tx, "contract-hole:"+contractId.String(), func(committedAt time.Time) any {
		return contractHoleEventPost(ctx, contractId, sourceClientId, destinationClientId, operation, committedAt.Add(contractHoleEventLifetime), expirationTime...)()
	})
}

// The captured deadline, not the eventual execution time, owns event freshness.
func contractHoleEventPost(ctx context.Context, contractId, sourceClientId, destinationClientId server.Id, operation string, deadline time.Time, expirationTime ...time.Time) server.PostFunction {
	return func() any {
		if !time.Now().Before(deadline) {
			contractHoleCounter.WithLabelValues("event_expired").Inc()
			return nil
		}
		postCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
		defer cancel()
		if err := applyContractHoleEvent(postCtx, contractId, sourceClientId, destinationClientId, operation, expirationTime...); err != nil {
			contractHoleCounter.WithLabelValues("event_error").Inc()
		} else {
			contractHoleCounter.WithLabelValues("event_" + operation).Inc()
		}
		return nil
	}
}

// Executes one deduplicated lifecycle delta without any PostgreSQL operation.
func applyContractHoleEvent(ctx context.Context, contractId, sourceClientId, destinationClientId server.Id, operation string, expirationTime ...time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, contractHoleRedisTimeout)
	defer cancel()
	return server.RedisWithDeadline(ctx, func(client server.RedisClient) error {
		return client.Eval(ctx, contractHoleEventScript, contractHoleKeys(sourceClientId, destinationClientId),
			operation, contractId.String(), ContractHoleTtl.Milliseconds(), contractHoleMemberLimit, contractHoleExpirationScore(expirationTime...), contractHoleReplayTtl.Milliseconds()).Err()
	})
}

// An omitted deadline belongs only to the legacy cohort. New creation callers
// pass the same millisecond timestamp returned by their committed insert.
func contractHoleExpirationScore(expirationTime ...time.Time) string {
	if len(expirationTime) == 0 {
		return "+inf"
	}
	return strconv.FormatInt(expirationTime[0].UnixMilli(), 10)
}

// A new token supersedes an older snapshot. Lifecycle mutations remove it, so
// a refresh that read before a committed close cannot publish after its delta.
const contractHoleBeginRefreshScript = `
redis.call('SET', KEYS[4], ARGV[1], 'PX', ARGV[2])
return 1
`

// Installs one complete snapshot, never a partial page. Rebuild missing/drifted
// counters from membership before applying deltas. Removed members receive the
// same replay fence as a live close; authoritative reopened members clear it.
const contractHolePublishScript = `
if redis.call('GET', KEYS[4]) ~= ARGV[1] then return {0, 0} end
redis.call('DEL', KEYS[4], KEYS[5])
local now = redis.call('TIME')
local nowms = tonumber(now[1])*1000 + math.floor(tonumber(now[2])/1000)
redis.call('ZREMRANGEBYSCORE', KEYS[3], '-inf', nowms)
local wanted = {}
for i = 3, #ARGV, 2 do
    local deadline = ARGV[i+1]
    if deadline == '+inf' or tonumber(deadline) > nowms then wanted[ARGV[i]] = deadline end
end
local before = redis.call('ZRANGE', KEYS[2], 0, -1)
redis.call('SET', KEYS[1], #before)
for _, member in ipairs(before) do
    if not wanted[member] then
        redis.call('ZREM', KEYS[2], member)
        redis.call('DECR', KEYS[1])
        redis.call('ZADD', KEYS[3], nowms + tonumber(ARGV[2]), member)
    end
end
for member, deadline in pairs(wanted) do
    redis.call('ZREM', KEYS[3], member)
    if redis.call('ZADD', KEYS[2], deadline, member) == 1 then redis.call('INCR', KEYS[1]) end
end
local count = redis.call('ZCARD', KEYS[2])
if count == 0 then
    redis.call('DEL', KEYS[1], KEYS[2])
else
    redis.call('PEXPIRE', KEYS[1], ARGV[2])
    redis.call('PEXPIRE', KEYS[2], ARGV[2])
end
redis.call('PEXPIRE', KEYS[3], ARGV[2])
return {1, count}
`

// Keep both directional branches independently indexable and count self-pairs
// once. A checkpoint may resume the same contract and therefore remains open.
// A meaningful final party close revokes before deferred financial settlement;
// empty/null party metadata does not constitute a close.
const contractHoleMembersSql = `
SELECT contract_id, expiration_time FROM (
    SELECT contract_id, expiration_time FROM transfer_contract AS contract
    WHERE (CASE WHEN contract.outcome IS NULL THEN contract.dispute = false ELSE false END)
      AND source_id = $1 AND destination_id = $2
      AND (expiration_time IS NULL OR expiration_time > statement_timestamp() AT TIME ZONE 'UTC')
      AND NOT EXISTS (
          SELECT 1 FROM contract_close AS close WHERE close.contract_id = contract.contract_id
            AND (NOT COALESCE(close.checkpoint, false) AND COALESCE(close.party, '') <> '') OFFSET 0
      )
    UNION ALL
    SELECT contract_id, expiration_time FROM transfer_contract AS contract
    WHERE $1 <> $2
      AND (CASE WHEN contract.outcome IS NULL THEN contract.dispute = false ELSE false END)
      AND source_id = $2 AND destination_id = $1
      AND (expiration_time IS NULL OR expiration_time > statement_timestamp() AT TIME ZONE 'UTC')
      AND NOT EXISTS (
          SELECT 1 FROM contract_close AS close WHERE close.contract_id = contract.contract_id
            AND (NOT COALESCE(close.checkpoint, false) AND COALESCE(close.party, '') <> '') OFFSET 0
      )
) AS eligible LIMIT $3
`

// Explicit source initialization/repair, never periodic or packet-owned work.
// A fixed member ceiling bounds Redis script work;
// an oversized pair loses its projection instead of receiving a partial count.
func refreshContractHole(ctx context.Context, sourceClientId, destinationClientId server.Id) (published bool, returnErr error) {
	ctx, cancel := context.WithTimeout(ctx, contractHoleSourceTimeout)
	defer cancel()
	keys := contractHoleKeys(sourceClientId, destinationClientId)
	token := server.NewId().String()
	if err := server.RedisWithDeadline(ctx, func(client server.RedisClient) error {
		return client.Eval(ctx, contractHoleBeginRefreshScript, keys, token, contractHoleSourceTimeout.Milliseconds()).Err()
	}); err != nil {
		return false, err
	}
	var members []contractHoleMember
	if recovered := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			rows, err := conn.Query(ctx, contractHoleMembersSql, sourceClientId, destinationClientId, contractHoleMemberLimit+1)
			server.WithPgResult(rows, err, func() {
				for rows.Next() {
					var member contractHoleMember
					server.Raise(rows.Scan(&member.ContractId, &member.ExpirationTime))
					members = append(members, member)
				}
			})
		}, server.OptNoRetry())
	}); recovered != nil {
		if err, ok := recovered.(error); ok {
			return false, fmt.Errorf("contract hole source read failed: %w", err)
		}
		return false, fmt.Errorf("contract hole source read failed: %v", recovered)
	}
	if len(members) > contractHoleMemberLimit {
		contractHoleCounter.WithLabelValues("refresh_oversized").Inc()
		return false, applyContractHoleEvent(ctx, server.Id{}, sourceClientId, destinationClientId, "oversized")
	}
	args := []any{token, ContractHoleTtl.Milliseconds()}
	for _, member := range members {
		expiration := "+inf"
		if member.ExpirationTime != nil {
			expiration = contractHoleExpirationScore(*member.ExpirationTime)
		}
		args = append(args, member.ContractId.String(), expiration)
	}
	var count int64
	err := server.RedisWithDeadline(ctx, func(client server.RedisClient) error {
		result, err := client.Eval(ctx, contractHolePublishScript, keys, args...).Slice()
		if err != nil {
			return err
		}
		if len(result) != 2 {
			return errors.New("invalid contract hole publication")
		}
		observed, observedOk := result[0].(int64)
		var countOk bool
		count, countOk = result[1].(int64)
		if !observedOk || !countOk || count < 0 || count > contractHoleMemberLimit {
			return errors.New("invalid contract hole publication")
		}
		published = observed == 1
		return nil
	})
	if err == nil {
		if published {
			contractHoleCounter.WithLabelValues("refresh_published").Inc()
		} else {
			contractHoleCounter.WithLabelValues("refresh_superseded").Inc()
		}
	}
	return published, err
}

// A nullable deadline identifies a pre-expiration contract without inventing a
// new lifespan. Source snapshots retain each new cohort's exact stored deadline.
type contractHoleMember struct {
	ContractId     server.Id
	ExpirationTime *time.Time
}

// Retained only to decode already-queued arguments from the retired task.
// No model page query or periodic source traversal remains.
type ContractHoleCursor struct {
	SourceClientId      server.Id `json:"source_client_id"`
	DestinationClientId server.Id `json:"destination_client_id"`
	CreateTime          time.Time `json:"create_time"`
	ContractId          server.Id `json:"contract_id"`
}
