package server

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// The line of the setups that wait for a logical database, by when they asked,
// and the same setups by when they last looked.
const (
	testRedisLeaseLineKey = "urnetwork:server-test:redis-db-lease-line"
	testRedisLeaseLookKey = "urnetwork:server-test:redis-db-lease-look"
)

// One look of a waiting setup. It leases all the databases the setup wants at
// once where that many are free beyond what those ahead of it want, and else
// none. The databases that already carry the owner are the answer to a look
// whose response was lost. KEYS: the line, the looks, then the candidates'
// leases. ARGV: the owner, how many it wants, the lease's milliseconds, the
// milliseconds after which a setup that no longer looks has left the line, and
// when this one asked, empty at its first look. Answers when it asked, then the
// places among the candidates of what it leased.
const testRedisLeaseLookScript = `
	local time = redis.call("time")
	local now = time[1] * 1000000 + time[2]
	local wanted = tonumber(ARGV[2])
	local waiter = ARGV[2] .. ":" .. ARGV[1]
	local asked = now
	if ARGV[5] ~= "" then
		asked = tonumber(ARGV[5])
	end

	local answer = {asked}
	local free = {}
	for i = 3, #KEYS do
		local owner = redis.call("get", KEYS[i])
		if owner == ARGV[1] then
			answer[#answer + 1] = i - 3
		elseif not owner then
			free[#free + 1] = i
		end
	end

	if #answer == 1 then
		redis.call("zadd", KEYS[1], asked, waiter)
		redis.call("zadd", KEYS[2], now, waiter)
		for _, gone in ipairs(redis.call("zrangebyscore", KEYS[2], "-inf", now - ARGV[4] * 1000)) do
			redis.call("zrem", KEYS[1], gone)
			redis.call("zrem", KEYS[2], gone)
		end
		local ahead = 0
		for _, other in ipairs(redis.call("zrange", KEYS[1], 0, -1)) do
			if other == waiter then
				break
			end
			ahead = ahead + tonumber(string.match(other, "^%d+"))
		end
		if #free - ahead < wanted then
			return answer
		end
		for i = 1, wanted do
			redis.call("set", KEYS[free[i]], ARGV[1], "px", ARGV[3])
			answer[#answer + 1] = free[i] - 3
		end
	end
	redis.call("zrem", KEYS[1], waiter)
	redis.call("zrem", KEYS[2], waiter)
	return answer
`

// Takes a setup that gave up out of the line, with whatever a look whose
// response it never saw leased for it. KEYS as above; ARGV: the owner and how
// many it wants.
const testRedisLeaseLeaveScript = `
	redis.call("zrem", KEYS[1], ARGV[2] .. ":" .. ARGV[1])
	redis.call("zrem", KEYS[2], ARGV[2] .. ":" .. ARGV[1])
	for i = 3, #KEYS do
		if redis.call("get", KEYS[i]) == ARGV[1] then
			redis.call("del", KEYS[i])
		end
	end
	return 1
`

// One setup that waits in line for its logical databases.
type testRedisLeaseWaiter struct {
	client    *redis.Client
	lineKey   string
	lookKey   string
	leaseKeys []string
	owner     string
	count     int
	ttl       time.Duration
	goneAfter time.Duration
	// when it asked, in microseconds of Redis' clock; "" before its first look
	asked string
}

func (self *testRedisLeaseWaiter) keys() []string {
	return append([]string{self.lineKey, self.lookKey}, self.leaseKeys...)
}

// Answers the indexes in leaseKeys of the databases now leased, or none.
func (self *testRedisLeaseWaiter) look(ctx context.Context) ([]int, error) {
	answer, err := self.client.Eval(
		ctx,
		testRedisLeaseLookScript,
		self.keys(),
		self.owner,
		self.count,
		max(int64(1), self.ttl.Milliseconds()),
		max(int64(1), self.goneAfter.Milliseconds()),
		self.asked,
	).Int64Slice()
	if err != nil {
		return nil, err
	}
	if len(answer) != 1 && len(answer) != 1+self.count {
		return nil, fmt.Errorf("a look for %d redis test databases answered %v", self.count, answer)
	}
	self.asked = strconv.FormatInt(answer[0], 10)
	taken := []int{}
	for _, i := range answer[1:] {
		taken = append(taken, int(i))
	}
	return taken, nil
}

// Best effort: a setup that cannot leave is dropped from the line as gone.
func (self *testRedisLeaseWaiter) leave() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	self.client.Eval(ctx, testRedisLeaseLeaveScript, self.keys(), self.owner, self.count)
}

// Takes the next of the databases the fixture leased beside its own.
func (self *testEnvFixture) takeRedisInstanceLease(testName string) (*testRedisDbLease, error) {
	self.lock.Lock()
	defer self.lock.Unlock()
	if len(self.redisInstanceLeases) <= self.redisInstanceTakeCount {
		return nil, fmt.Errorf(
			"the environment of %s leased %d redis databases beside its own and all are taken: set TestEnv.RedisInstanceDbs",
			testName,
			len(self.redisInstanceLeases),
		)
	}
	lease := self.redisInstanceLeases[self.redisInstanceTakeCount]
	self.redisInstanceTakeCount += 1
	return lease, nil
}

// Hands the running test one of the logical databases its TestEnv leased for it, RedisInstanceDbs of them, empty: a
// stand-in for an instance a block keeps apart from the platform's, as the compute block's admissions and the search
// signer's ticket map are. Answers the contents its vault file would hold, for Vault.PushSimpleResource, and what gives
// the lease back, which the environment's end does too. Panics where none is left: a wait for one more would be a wait
// with a database in hand, for others that wait the same way.
func Testing_LeaseRedisDb(ctx context.Context, testName string) (vaultResource []byte, release func()) {
	depth := testEnvFixtureDepth()
	if depth == 0 {
		panic(fmt.Errorf("%s runs in no test environment", testName))
	}
	configuration, err := loadTestRedisLeaseConfiguration()
	Raise(err)
	lease, err := testEnvFixtureRegisteredAt(depth - 1).takeRedisInstanceLease(testName)
	Raise(err)
	release = sync.OnceFunc(func() {
		lease.release(context.WithoutCancel(ctx))
	})
	flushed := false
	defer func() {
		if !flushed {
			release()
		}
	}()
	options := &redis.Options{
		Addr:         configuration.redisAuthority,
		Password:     configuration.redisPassword,
		DB:           lease.db,
		DialTimeout:  5 * time.Second,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 5 * time.Second,
	}
	configureTestEnvRedisDial(currentTestEnvDialGuard(), options, NewDialer(options.DialTimeout).DialContext)
	client := redis.NewClient(options)
	defer client.Close()
	Raise(client.FlushDB(ctx).Err())
	flushed = true
	return fmt.Appendf(nil, "authority: %q\npassword: %q\ndb: %d\ncluster: false\n", configuration.redisAuthority, configuration.redisPassword, lease.db), release
}
