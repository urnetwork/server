package model

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// The heartbeat read as it was before CPUOPT10 connect 7: a GET, then an
// EXPIRE of a record that could be read. Kept to compare with.
func getResidentForClientGetThenExpire(ctx context.Context, clientId server.Id, ttl time.Duration) (resident *NetworkClientResident) {
	server.Redis(ctx, func(r server.RedisClient) {
		key := residentKey(clientId)
		cmd := r.Get(ctx, key)
		residentBytes, _ := cmd.Bytes()
		resident, _ = loadResident(residentBytes)
		if resident != nil && 0 < ttl {
			r.Expire(ctx, key, ttl)
		}
	})
	return
}

// The renewal sends the same number of seconds that the old EXPIRE sent, as
// EX, for every ttl. The commands are built in a pipeline that never runs, so
// this needs no Redis.
func TestResidentRenewalSendsTheExpireSeconds(t *testing.T) {
	client := redis.NewClient(&redis.Options{
		Addr: "192.0.2.1:6379",
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("resident renewal pipeline test forbids dialing")
		},
	})
	defer client.Close()
	pipe := client.Pipeline()
	ctx := context.Background()

	ttls := []time.Duration{
		time.Nanosecond, time.Millisecond, 999 * time.Millisecond, time.Second,
		time.Second + time.Nanosecond, 1500 * time.Millisecond, 75 * time.Second, 300 * time.Second,
		300*time.Second + 999*time.Millisecond, time.Hour,
	}
	// a fixed seed so that a failure repeats (test only)
	random := rand.New(rand.NewPCG(20261204, 17))
	for range 2000 {
		ttls = append(ttls, time.Duration(1+random.Int64N(int64(2*time.Hour))))
	}
	for _, ttl := range ttls {
		expireArgs := pipe.Expire(ctx, "k", ttl).Args()
		getExArgs := pipe.GetEx(ctx, "k", residentRenewal(ttl)).Args()
		if len(expireArgs) != 3 || len(getExArgs) != 4 {
			t.Fatalf("ttl=%s expire=%v getex=%v", ttl, expireArgs, getExArgs)
		}
		if getExArgs[2] != "ex" || !reflect.DeepEqual(expireArgs[2], getExArgs[3]) {
			t.Fatalf("ttl=%s expire=%v getex=%v", ttl, expireArgs, getExArgs)
		}
	}
	pipe.Discard()
}

// One stored state of a resident key, made the same way for each read.
type residentKeyState struct {
	value []byte
	// a hash in place of the string
	hash bool
	// the absolute expiry in Unix ms, or 0 for none
	expireTimeMs int64
}

func setResidentKeyState(t testing.TB, ctx context.Context, key string, state residentKeyState) {
	server.Redis(ctx, func(r server.RedisClient) {
		if err := r.Del(ctx, key).Err(); err != nil {
			t.Fatalf("del: %v", err)
		}
		switch {
		case state.hash:
			if err := r.HSet(ctx, key, "f", "v").Err(); err != nil {
				t.Fatalf("hset: %v", err)
			}
		case state.value != nil:
			if err := r.Set(ctx, key, state.value, 0).Err(); err != nil {
				t.Fatalf("set: %v", err)
			}
		default:
			return
		}
		if 0 < state.expireTimeMs {
			if err := r.Do(ctx, "pexpireat", key, state.expireTimeMs).Err(); err != nil {
				t.Fatalf("pexpireat: %v", err)
			}
		}
	})
}

// What a reader of the key sees afterwards: its type, its value and its
// expiry, both as an absolute time and as the time left.
type residentKeyObservation struct {
	keyType      string
	value        string
	expireTimeMs int64
	ttlMs        int64
}

func observeResidentKey(t testing.TB, ctx context.Context, key string) residentKeyObservation {
	var observation residentKeyObservation
	server.Redis(ctx, func(r server.RedisClient) {
		var err error
		observation.keyType, err = r.Type(ctx, key).Result()
		if err != nil {
			t.Fatalf("type: %v", err)
		}
		if observation.keyType == "string" {
			observation.value, err = r.Get(ctx, key).Result()
			if err != nil {
				t.Fatalf("get: %v", err)
			}
		}
		observation.expireTimeMs, err = r.Do(ctx, "pexpiretime", key).Int64()
		if err != nil {
			t.Fatalf("pexpiretime: %v", err)
		}
		observation.ttlMs, err = r.Do(ctx, "pttl", key).Int64()
		if err != nil {
			t.Fatalf("pttl: %v", err)
		}
	})
	return observation
}

// The new read returns the same resident as the old GET then EXPIRE and
// leaves the key the same, over many generated states: missing keys, records
// in both formats, records that cannot be read, empty values, a hash in the
// key's place, with and without an expiry, for every kind of ttl.
func TestResidentHeartbeatMatchesGetThenExpire(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// a fixed seed so that a failure repeats (test only)
		random := rand.New(rand.NewPCG(20261204, 23))

		newResident := func(clientId server.Id) *NetworkClientResident {
			resident := &NetworkClientResident{
				ClientId:        clientId,
				InstanceId:      server.NewId(),
				ResidentId:      server.NewId(),
				ResidentHost:    fmt.Sprintf("host-%d", random.IntN(8)),
				ResidentService: "connect",
				ResidentBlock:   fmt.Sprintf("g%d", random.IntN(5)),
			}
			for range random.IntN(4) {
				resident.ResidentInternalPorts = append(resident.ResidentInternalPorts, 5000+random.IntN(1000))
			}
			return resident
		}
		ttls := []time.Duration{0, -time.Second, 500 * time.Millisecond, time.Second, 1500 * time.Millisecond, 300 * time.Second}

		for i := range 600 {
			clientId := server.NewId()
			key := residentKey(clientId)

			var state residentKeyState
			switch random.IntN(7) {
			case 0:
				// missing
			case 1:
				state.value = encodeNetworkClientResident(NetworkClientResidentFormatGob, newResident(clientId))
			case 2:
				state.value = encodeNetworkClientResident(NetworkClientResidentFormatTyped, newResident(clientId))
			case 3:
				// cannot be read: random bytes
				value := make([]byte, 1+random.IntN(64))
				for j := range value {
					value[j] = byte(random.IntN(256))
				}
				state.value = value
			case 4:
				// cannot be read: a record cut short
				value := encodeNetworkClientResident(NetworkClientResidentFormat(random.IntN(2)), newResident(clientId))
				state.value = value[:1+random.IntN(len(value)-1)]
			case 5:
				state.value = []byte{}
			case 6:
				state.hash = true
			}
			if random.IntN(4) != 0 {
				// far enough ahead that it cannot pass during the comparison
				state.expireTimeMs = time.Now().Add(10*time.Minute + time.Duration(random.IntN(3600))*time.Second).UnixMilli()
			}
			ttl := ttls[random.IntN(len(ttls))]

			setResidentKeyState(t, ctx, key, state)
			oldResident := getResidentForClientGetThenExpire(ctx, clientId, ttl)
			oldObservation := observeResidentKey(t, ctx, key)

			setResidentKeyState(t, ctx, key, state)
			newResident := GetResidentForClient(ctx, clientId, ttl)
			newObservation := observeResidentKey(t, ctx, key)

			if !reflect.DeepEqual(oldResident, newResident) {
				t.Fatalf("[%d]resident old=%+v new=%+v", i, oldResident, newResident)
			}
			if oldObservation.keyType != newObservation.keyType || oldObservation.value != newObservation.value {
				t.Fatalf("[%d]key old=%+v new=%+v", i, oldObservation, newObservation)
			}
			renewed := oldResident != nil && 0 < ttl
			if renewed {
				// both renew to the same seconds from the moment of their read
				renewalMs := residentRenewal(ttl).Milliseconds()
				for _, observation := range []residentKeyObservation{oldObservation, newObservation} {
					if observation.ttlMs <= renewalMs-2000 || renewalMs < observation.ttlMs {
						t.Fatalf("[%d]renewal=%dms old=%+v new=%+v", i, renewalMs, oldObservation, newObservation)
					}
				}
			} else if oldObservation.expireTimeMs != newObservation.expireTimeMs {
				// not renewed: the same absolute expiry, or none
				t.Fatalf("[%d]expiry old=%+v new=%+v", i, oldObservation, newObservation)
			}
		}
	})
}

type residentRoundTripContextKey struct{}

// Counts the round trips of calls whose context carries the counter. The
// setup of a connection that a call dials (HELLO, SELECT, CLIENT) runs with
// the call's context and is not counted.
type residentRoundTripCounter struct {
	roundTrips atomic.Int64
	stateLock  sync.Mutex
	// the names of the commands counted, for a failure's message
	names []string
}

func (self *residentRoundTripCounter) count(cmds []redis.Cmder) {
	self.roundTrips.Add(1)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	group := []string{}
	for _, cmd := range cmds {
		group = append(group, cmd.Name())
	}
	self.names = append(self.names, strings.Join(group, "+"))
}

func (self *residentRoundTripCounter) counted() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return strings.Join(self.names, " ")
}

func (self *residentRoundTripCounter) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (self *residentRoundTripCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if ctx.Value(residentRoundTripContextKey{}) == self && !redisConnectionSetupCommand(cmd) {
			self.count([]redis.Cmder{cmd})
		}
		return next(ctx, cmd)
	}
}

func (self *residentRoundTripCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if ctx.Value(residentRoundTripContextKey{}) == self && !redisConnectionSetupCommands(cmds) {
			self.count(cmds)
		}
		return next(ctx, cmds)
	}
}

// The saving: a heartbeat of a record that can be read is one round trip, and
// was two. This fails if the read goes back to a GET then an EXPIRE.
func TestResidentHeartbeatIsOneRoundTrip(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		counter := &residentRoundTripCounter{}
		server.Redis(context.Background(), func(r server.RedisClient) {
			r.AddHook(counter)
		})
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), residentRoundTripContextKey{}, counter))
		defer cancel()

		clientId := server.NewId()
		resident := &NetworkClientResident{
			ClientId:        clientId,
			InstanceId:      server.NewId(),
			ResidentId:      server.NewId(),
			ResidentHost:    "host-0",
			ResidentService: "connect",
			ResidentBlock:   "g1",
		}
		if !NominateResident(ctx, nil, resident, 300*time.Second) {
			t.Fatalf("not nominated")
		}

		roundTrips := func(read func()) int64 {
			before := counter.roundTrips.Load()
			read()
			return counter.roundTrips.Load() - before
		}
		if n := roundTrips(func() { getResidentForClientGetThenExpire(ctx, clientId, 300*time.Second) }); n != 2 {
			t.Fatalf("old round trips %d: %s", n, counter.counted())
		}
		var current *NetworkClientResident
		if n := roundTrips(func() { current = GetResidentForClient(ctx, clientId, 300*time.Second) }); n != 1 {
			t.Fatalf("round trips %d: %s", n, counter.counted())
		}
		if current == nil || current.ResidentId != resident.ResidentId {
			t.Fatalf("resident %+v", current)
		}
		// a read without renewal stays one GET
		if n := roundTrips(func() { GetResidentForClient(ctx, clientId, 0) }); n != 1 {
			t.Fatalf("round trips %d: %s", n, counter.counted())
		}
		// the rare record that cannot be read costs one more, to put its expiry back
		server.Redis(ctx, func(r server.RedisClient) {
			if err := r.Set(ctx, residentKey(clientId), []byte{0xff, 0x00}, 300*time.Second).Err(); err != nil {
				t.Fatalf("set: %v", err)
			}
		})
		before := counter.roundTrips.Load()
		if GetResidentForClient(ctx, clientId, 300*time.Second) != nil {
			t.Fatalf("an unreadable record was read")
		}
		if n := counter.roundTrips.Load() - before; n != 2 {
			t.Fatalf("round trips %d: %s", n, counter.counted())
		}
	})
}

// Measures the client side of one heartbeat, old and new, against the test
// Redis: the work that connect does per heartbeat. It asserts nothing.
func TestResidentHeartbeatClientCost(t *testing.T) {
	if testing.Short() {
		t.Skip("a measurement")
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId := server.NewId()
		resident := &NetworkClientResident{
			ClientId:        clientId,
			InstanceId:      server.NewId(),
			ResidentId:      server.NewId(),
			ResidentHost:    "host-0",
			ResidentService: "connect",
			ResidentBlock:   "g1",
		}
		if !NominateResident(ctx, nil, resident, 300*time.Second) {
			t.Fatalf("not nominated")
		}
		for _, c := range []struct {
			name string
			read func(context.Context, server.Id, time.Duration) *NetworkClientResident
		}{
			{name: "get-then-expire", read: getResidentForClientGetThenExpire},
			{name: "multi-getex", read: GetResidentForClient},
		} {
			var failed atomic.Bool
			result := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					if c.read(ctx, clientId, 300*time.Second) == nil {
						failed.Store(true)
					}
				}
			})
			if failed.Load() {
				t.Fatalf("%s: no resident", c.name)
			}
			t.Logf("%s: %d ns/op %d allocs/op %d B/op", c.name, result.NsPerOp(), result.AllocsPerOp(), result.AllocedBytesPerOp())
		}
	})
}
