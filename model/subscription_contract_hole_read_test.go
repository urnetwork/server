package model

// The lease read as a MULTI of plain reads (CPUOPT10 data 5) against the
// script it replaces, on real Redis.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server"
)

// The read as it was: the script alone.
func readContractHoleLeaseByScript(ctx context.Context, client server.RedisClient, keys []string) ([]any, error) {
	return client.Eval(ctx, contractHoleReadScript, keys[:2], contractHoleMemberLimit, contractHoleMaximumTtl.Milliseconds()).Slice()
}

// The count text the script's Lua pattern accepts, as a Go pattern.
var contractHoleCountPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func TestContractHoleCountTextMatchesTheScriptPattern(t *testing.T) {
	values := []string{"", "0", "00", "01", "1", "9", "10", "8192", "8193", "-1", "+1", " 1", "1 ", "1.5", "1e3", "a", "0x10", "١"}
	// a fixed seed so that a failure repeats (test only)
	random := rand.New(rand.NewPCG(20261204, 31))
	alphabet := "0123456789 +-.ea١"
	for range 20000 {
		n := random.IntN(7)
		var b strings.Builder
		for range n {
			b.WriteByte(alphabet[random.IntN(len(alphabet))])
		}
		values = append(values, b.String())
	}
	for _, value := range values {
		if contractHoleCountText(value) != contractHoleCountPattern.MatchString(value) {
			t.Fatalf("count text %q: %t", value, contractHoleCountText(value))
		}
	}
}

// One generated state of a pair's count and member keys.
type contractHoleReadState struct {
	// nil for missing
	count *string
	// a hash in place of the count
	countHash    bool
	countExpires int64
	// score by member; empty for missing
	members map[string]float64
	// a string in place of the members
	membersString  bool
	membersExpires int64
}

// Expiry as an absolute Unix ms, or 0 for none.
func setContractHoleReadState(t testing.TB, ctx context.Context, client server.RedisClient, keys []string, state contractHoleReadState) {
	if err := client.Del(ctx, keys[0], keys[1]).Err(); err != nil {
		t.Fatalf("del: %v", err)
	}
	expire := func(key string, expires int64) {
		if 0 < expires {
			if err := client.Do(ctx, "pexpireat", key, expires).Err(); err != nil {
				t.Fatalf("pexpireat: %v", err)
			}
		}
	}
	switch {
	case state.countHash:
		if err := client.HSet(ctx, keys[0], "f", "1").Err(); err != nil {
			t.Fatalf("hset: %v", err)
		}
		expire(keys[0], state.countExpires)
	case state.count != nil:
		if err := client.Set(ctx, keys[0], *state.count, 0).Err(); err != nil {
			t.Fatalf("set: %v", err)
		}
		expire(keys[0], state.countExpires)
	}
	switch {
	case state.membersString:
		if err := client.Set(ctx, keys[1], "x", 0).Err(); err != nil {
			t.Fatalf("set: %v", err)
		}
		expire(keys[1], state.membersExpires)
	case 0 < len(state.members):
		members := []redis.Z{}
		for member, score := range state.members {
			members = append(members, redis.Z{Score: score, Member: member})
		}
		if err := client.ZAdd(ctx, keys[1], members...).Err(); err != nil {
			t.Fatalf("zadd: %v", err)
		}
		expire(keys[1], state.membersExpires)
	}
}

// Everything a later reader of the two keys can see, but the time left.
type contractHoleKeyObservation struct {
	countType      string
	count          string
	countExpires   int64
	membersType    string
	members        []redis.Z
	membersExpires int64
}

func observeContractHoleKeys(t testing.TB, ctx context.Context, client server.RedisClient, keys []string) contractHoleKeyObservation {
	var observation contractHoleKeyObservation
	var err error
	if observation.countType, err = client.Type(ctx, keys[0]).Result(); err != nil {
		t.Fatalf("type: %v", err)
	}
	if observation.countType == "string" {
		if observation.count, err = client.Get(ctx, keys[0]).Result(); err != nil {
			t.Fatalf("get: %v", err)
		}
	}
	if observation.countExpires, err = client.Do(ctx, "pexpiretime", keys[0]).Int64(); err != nil {
		t.Fatalf("pexpiretime: %v", err)
	}
	if observation.membersType, err = client.Type(ctx, keys[1]).Result(); err != nil {
		t.Fatalf("type: %v", err)
	}
	if observation.membersType == "zset" {
		if observation.members, err = client.ZRangeWithScores(ctx, keys[1], 0, -1).Result(); err != nil {
			t.Fatalf("zrange: %v", err)
		}
	}
	if observation.membersExpires, err = client.Do(ctx, "pexpiretime", keys[1]).Int64(); err != nil {
		t.Fatalf("pexpiretime: %v", err)
	}
	return observation
}

func generateContractHoleReadState(random *rand.Rand, nowMs int64) contractHoleReadState {
	var state contractHoleReadState
	maximumMs := contractHoleMaximumTtl.Milliseconds()
	// an expiry well inside, at, or past the maximum, or none; never so close
	// to now that it can pass between the two reads of one comparison
	expires := func() int64 {
		switch random.IntN(8) {
		case 0:
			return 0
		case 1:
			return nowMs + maximumMs + 60_000 + random.Int64N(maximumMs)
		default:
			return nowMs + 10_000 + random.Int64N(maximumMs-20_000)
		}
	}
	memberCount := random.IntN(6)
	state.members = map[string]float64{}
	for i := range memberCount {
		var score float64
		switch random.IntN(6) {
		case 0:
			// expired
			score = float64(nowMs - 10_000 - random.Int64N(maximumMs))
		case 1:
			score = math.Inf(1)
		default:
			score = float64(nowMs + 10_000 + random.Int64N(maximumMs))
		}
		state.members[fmt.Sprintf("m%d", i)] = score
	}
	switch random.IntN(10) {
	case 0:
		// missing
	case 1:
		state.countHash = true
	case 2:
		values := []string{"broken", "-1", "-0", "01", "1.5", "+1", " 1", "1e0", "8193", "99999999999999999999999", "", "8192"}
		count := values[random.IntN(len(values))]
		state.count = &count
	case 3:
		// a count that disagrees with the members
		count := fmt.Sprintf("%d", memberCount+1+random.IntN(2))
		state.count = &count
	case 4:
		count := "0"
		state.count = &count
	default:
		count := fmt.Sprintf("%d", memberCount)
		state.count = &count
	}
	state.countExpires = expires()
	if random.IntN(12) == 0 {
		state.membersString = true
	}
	state.membersExpires = expires()
	return state
}

// Over many generated states, the MULTI read gives the script's reply (the
// time left within the time between the two reads) and leaves both keys as
// the script leaves them: the same members, count and expiry times.
func TestContractHoleLeaseReadMatchesTheScript(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		server.Redis(ctx, func(client server.RedisClient) {
			testContractHoleLeaseReadMatchesTheScript(t, ctx, client)
		})
	})
}

func testContractHoleLeaseReadMatchesTheScript(t testing.TB, ctx context.Context, client server.RedisClient) {
	// a fixed seed so that a failure repeats (test only)
	random := rand.New(rand.NewPCG(20261204, 37))
	outcomes := map[string]int{}
	for i := range 3000 {
		keys := contractHoleKeys(server.NewId(), server.NewId())
		nowMs := time.Now().UnixMilli()
		state := generateContractHoleReadState(random, nowMs)

		setContractHoleReadState(t, ctx, client, keys, state)
		oldValues, oldErr := readContractHoleLeaseByScript(ctx, client, keys)
		oldObservation := observeContractHoleKeys(t, ctx, client, keys)

		setContractHoleReadState(t, ctx, client, keys, state)
		newValues, newErr := readContractHoleLeaseWithClient(ctx, client, keys)
		newObservation := observeContractHoleKeys(t, ctx, client, keys)

		describe := func() string {
			return fmt.Sprintf("[%d]state=%+v count=%v old=%v,%v new=%v,%v", i, state, state.count, oldValues, oldErr, newValues, newErr)
		}
		switch {
		case oldErr == nil && newErr == nil:
			if len(oldValues) != 3 || len(newValues) != 3 {
				t.Fatalf("%s", describe())
			}
			if oldValues[0] != newValues[0] {
				t.Fatalf("count %s", describe())
			}
			oldTtl, oldOk := oldValues[1].(int64)
			newTtl, newOk := newValues[1].(int64)
			// the new read comes after the old, so it has at most as much time left
			if !oldOk || !newOk || newTtl > oldTtl || oldTtl-newTtl > 2000 {
				t.Fatalf("ttl %s", describe())
			}
			oldLast, oldOk := oldValues[2].(string)
			newLast, newOk := newValues[2].(string)
			if !oldOk || !newOk {
				t.Fatalf("last %s", describe())
			}
			// the same text, or text for the same score
			oldStatus, oldUntil, oldLeaseErr := contractHoleLease([]any{oldValues[0], oldTtl, oldLast}, time.UnixMilli(nowMs), time.UnixMilli(nowMs))
			newStatus, newUntil, newLeaseErr := contractHoleLease([]any{newValues[0], oldTtl, newLast}, time.UnixMilli(nowMs), time.UnixMilli(nowMs))
			if oldStatus != newStatus || !oldUntil.Equal(newUntil) || (oldLeaseErr == nil) != (newLeaseErr == nil) {
				t.Fatalf("lease %s", describe())
			}
			outcomes[fmt.Sprintf("reply count=%v", oldValues[0])] += 1
		case errors.Is(oldErr, server.RedisNil) || errors.Is(newErr, server.RedisNil):
			if !errors.Is(oldErr, server.RedisNil) || !errors.Is(newErr, server.RedisNil) {
				t.Fatalf("missing %s", describe())
			}
			outcomes["missing"] += 1
		case oldErr != nil && newErr != nil:
			// the script's own refusals have the same text; a command's error
			// on a key of another type is an error from both
			if strings.HasPrefix(newErr.Error(), "invalid contract hole") && oldErr.Error() != newErr.Error() {
				t.Fatalf("error %s", describe())
			}
			outcomes["error"] += 1
		default:
			t.Fatalf("%s", describe())
		}
		if !reflect.DeepEqual(oldObservation, newObservation) {
			t.Fatalf("keys old=%+v new=%+v %s", oldObservation, newObservation, describe())
		}
		client.Del(ctx, keys[0], keys[1])
	}
	t.Logf("outcomes %v", outcomes)
	for _, outcome := range []string{"missing", "error", "reply count=0"} {
		if outcomes[outcome] == 0 {
			t.Fatalf("no %s in %v", outcome, outcomes)
		}
	}
}

type contractHoleCommandContextKey struct{}

// Records the round trips and command names of calls whose context carries it.
type contractHoleCommandRecorder struct {
	roundTrips atomic.Int64
	scripts    atomic.Int64
}

func (self *contractHoleCommandRecorder) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (self *contractHoleCommandRecorder) record(ctx context.Context, cmds []redis.Cmder) {
	if ctx.Value(contractHoleCommandContextKey{}) != self {
		return
	}
	self.roundTrips.Add(1)
	for _, cmd := range cmds {
		switch strings.ToLower(cmd.Name()) {
		case "eval", "evalsha", "eval_ro", "evalsha_ro":
			self.scripts.Add(1)
		}
	}
}

func (self *contractHoleCommandRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		self.record(ctx, []redis.Cmder{cmd})
		return next(ctx, cmd)
	}
}

func (self *contractHoleCommandRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		self.record(ctx, cmds)
		return next(ctx, cmds)
	}
}

// The saving: a read of a pair with no expired member runs no script and
// writes nothing, in one round trip. This fails if the read goes back to the
// script. A pair with an expired member runs the script, which deletes it.
func TestContractHoleLeaseReadRunsNoScriptWithNothingExpired(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		recorder := &contractHoleCommandRecorder{}
		server.Redis(t.Context(), func(client server.RedisClient) {
			client.AddHook(recorder)
		})
		ctx := context.WithValue(t.Context(), contractHoleCommandContextKey{}, recorder)
		source, destination := server.NewId(), server.NewId()
		keys := contractHoleKeys(source, destination)
		server.Raise(applyContractHoleEvent(ctx, server.NewId(), source, destination, "create", time.Now().Add(30*time.Minute)))
		server.Raise(applyContractHoleEvent(ctx, server.NewId(), source, destination, "create", time.Now().Add(40*time.Minute)))

		roundTrips, scripts := recorder.roundTrips.Load(), recorder.scripts.Load()
		status, _, err := ReadContractHoleLease(ctx, source, destination)
		if err != nil || status != ContractHolePositive {
			t.Fatalf("status=%v err=%v", status, err)
		}
		if n := recorder.roundTrips.Load() - roundTrips; n != 1 {
			t.Fatalf("round trips %d", n)
		}
		if n := recorder.scripts.Load() - scripts; n != 0 {
			t.Fatalf("scripts %d", n)
		}

		// one member's deadline passes: the next read deletes it, as the script did
		server.Redis(ctx, func(client server.RedisClient) {
			members, err := client.ZRangeWithScores(ctx, keys[1], 0, 0).Result()
			if err != nil || len(members) != 1 {
				t.Fatalf("members=%v err=%v", members, err)
			}
			server.Raise(client.ZAdd(ctx, keys[1], redis.Z{Score: float64(time.Now().Add(-time.Minute).UnixMilli()), Member: members[0].Member}).Err())
		})
		roundTrips, scripts = recorder.roundTrips.Load(), recorder.scripts.Load()
		status, _, err = ReadContractHoleLease(ctx, source, destination)
		if err != nil || status != ContractHolePositive {
			t.Fatalf("status=%v err=%v", status, err)
		}
		if n := recorder.roundTrips.Load() - roundTrips; n != 2 {
			t.Fatalf("round trips %d", n)
		}
		if n := recorder.scripts.Load() - scripts; n != 1 {
			t.Fatalf("scripts %d", n)
		}
		requireContractHoleCount(t, ctx, source, destination, 1)
	})
}
