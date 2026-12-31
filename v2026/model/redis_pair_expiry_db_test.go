// A key that names a user together with a provider or with a contract expires
// within three days, whenever it is written, so that a backup can leave out who
// uses whom by leaving out what expires soon.
package model

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/urnetwork/server/v2026"
)

// The longest a key may live that names a user with a provider or a contract.
// The longest-lived is a hosted proxy's settings (proxyDeviceConfigMirrorTtl).
const redisPairKeyMaxTtl = 3 * 24 * time.Hour

type redisTestKey struct {
	name string
	// the key's name and everything it holds
	content []byte
	// negative for a key that never expires
	ttl time.Duration
}

// Every key of the test's Redis, whole.
func readRedisTestKeys(t testing.TB, ctx context.Context) (keys []*redisTestKey) {
	t.Helper()
	var stateLock sync.Mutex
	readNode := func(ctx context.Context, r redis.Cmdable) error {
		for cursor := uint64(0); ; {
			names, next, err := r.Scan(ctx, cursor, "*", 1000).Result()
			if err != nil {
				return err
			}
			for _, name := range names {
				content, err := readRedisTestKey(ctx, r, name)
				if err != nil {
					return err
				}
				ttl, err := r.PTTL(ctx, name).Result()
				if err != nil {
					return err
				}
				func() {
					stateLock.Lock()
					defer stateLock.Unlock()
					keys = append(keys, &redisTestKey{name: name, content: content, ttl: ttl})
				}()
			}
			if next == 0 {
				return nil
			}
			cursor = next
		}
	}
	server.Redis(ctx, func(r server.RedisClient) {
		if cluster, ok := r.(*redis.ClusterClient); ok {
			server.Raise(cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
				return readNode(ctx, node)
			}))
		} else {
			server.Raise(readNode(ctx, r))
		}
	})
	return
}

func readRedisTestKey(ctx context.Context, r redis.Cmdable, name string) ([]byte, error) {
	kind, err := r.Type(ctx, name).Result()
	if err != nil {
		return nil, err
	}
	values := []string{name}
	var read []string
	switch kind {
	case "none":
		// it expired since the scan
	case "string":
		var value string
		value, err = r.Get(ctx, name).Result()
		read = []string{value}
	case "hash":
		var fields map[string]string
		fields, err = r.HGetAll(ctx, name).Result()
		for field, value := range fields {
			read = append(read, field, value)
		}
	case "set":
		read, err = r.SMembers(ctx, name).Result()
	case "zset":
		read, err = r.ZRange(ctx, name, 0, -1).Result()
	case "list":
		read, err = r.LRange(ctx, name, 0, -1).Result()
	default:
		// a kind this test cannot read is one it cannot speak for
		return nil, fmt.Errorf("a key of an unread kind: %s %s", kind, name)
	}
	if err != nil && err != redis.Nil {
		return nil, err
	}
	return []byte(strings.Join(append(values, read...), "\n")), nil
}

// Whether the key names one of ids, as text, as its bytes or as their hex.
func (self *redisTestKey) names(ids ...server.Id) bool {
	for _, id := range ids {
		if bytes.Contains(self.content, []byte(id.String())) || bytes.Contains(self.content, id.Bytes()) ||
			bytes.Contains(self.content, []byte(hex.EncodeToString(id.Bytes()))) {
			return true
		}
	}
	return false
}

// While a user has contracts, over a stream and back, and after some of them
// closed, no key names the user, their network, balance or hosted proxy
// together with a provider or a contract for longer than redisPairKeyMaxTtl.
// The test sees the keys that do name them, or it would prove nothing.
func TestRedisKeysThatNameAPairExpireWithinThreeDays(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		// random ids: a small one could be found by chance in bytes beside a zero id
		userNetworkId, userId, providerNetworkId, providerId := server.NewId(), server.NewId(), server.NewId(), server.NewId()
		middleId, middleNetworkId, proxyId := server.NewId(), server.NewId(), server.NewId()
		addContractPayoutTestClients(ctx, map[server.Id]server.Id{userId: userNetworkId, providerId: providerNetworkId, middleId: middleNetworkId})
		balance := addContractPayoutTestBalance(ctx, userNetworkId, 1_000_000)
		create := func() server.Id {
			escrow, err := CreateTransferEscrow(ctx, userNetworkId, userId, providerNetworkId, providerId, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			return escrow.ContractId
		}

		open, closed, streamed := create(), create(), create()
		streamId := AddToStream(ctx, streamed, userId, providerId, []server.Id{middleId})
		returned, _, err := CreateCompanionContract(ctx, providerNetworkId, providerId, userNetworkId, userId, 10_000, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		for _, clientId := range []server.Id{userId, providerId} {
			if err := CloseContract(ctx, closed, clientId, 700, false); err != nil {
				t.Fatal(err)
			}
		}
		SetProxyWindowIdentities(ctx, proxyId, []*ProxyWindowClientIdentity{{ClientId: userId, DestinationIds: []server.Id{providerId}}})
		config, err := json.Marshal(&ProxyDeviceConfig{
			ProxyDeviceConnection: ProxyDeviceConnection{ProxyId: proxyId, ClientId: userId},
			InitialDeviceState:    &ProxyDeviceState{Location: UniqueExitPinnedLocation(providerId, "us")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !setProxyDeviceConfigMirror(ctx, proxyId, config, server.NowUtc()) {
			t.Fatal("the proxy's settings were not written")
		}
		if err := applyContractHoleEvent(ctx, open, userId, providerId, "create", server.NowUtc().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}

		seen := map[string]bool{}
		for _, key := range readRedisTestKeys(t, ctx) {
			if !key.names(userId, userNetworkId, balance.BalanceId, proxyId) ||
				!key.names(providerId, providerNetworkId, middleId, middleNetworkId, open, closed, streamed, returned, streamId) {
				continue
			}
			for _, family := range []string{"contract-hole:", "}s2_", "{escrow_", "{pwi_", "{pd_"} {
				if strings.Contains(key.name, family) {
					seen[family] = true
				}
			}
			if key.ttl <= 0 || redisPairKeyMaxTtl < key.ttl {
				t.Errorf("a key that names a user with a provider or a contract, %s, expires in %v", key.name, key.ttl)
			}
		}
		if len(seen) != 5 {
			t.Fatalf("the test saw only %v name a pair", seen)
		}
	})
}
