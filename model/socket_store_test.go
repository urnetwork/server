package model

// T3 for the sockets store (SOCK-M5-04) on the private test Redis: sidecartest.RunSocketStoreSuite,
// which also holds the Lua pick to PickSocketListeners pick for pick, then what only a real Redis shows:
// one script per Pick, field ttls, trimming, pair ttls, and every key in a §2.8 row. The test Redis is
// one node, so §22.4's three-master run waits on T3's cluster (TEST-M1-08); the slot rule is checked on
// every script's keys in socket_store_crossslot_test.go.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
)

// A store on clock with the suite's settings.
func testSocketStore(clock sidecar.Clock, settings *socketsservice.SocketStoreSettings) *SocketStore {
	return NewSocketStore(clock, &SocketStoreSettings{Store: settings, CallTimeout: 10 * time.Second})
}

// The store as the suite runs it, with its hook: a client's set ends as its real-time ttl ends it.
type testSuiteSocketStore struct {
	*SocketStore
}

var _ sidecartest.SocketStoreSuiteHooks = (*testSuiteSocketStore)(nil)

// See sidecartest.SocketStoreSuiteHooks.
func (self *testSuiteSocketStore) LapseClientSet(ctx context.Context, clientId connect.Id) error {
	return self.redis(ctx, func(client server.RedisClient) error {
		return client.Del(ctx, socketClientSetKey(clientId)).Err()
	})
}

// A random id.
func testSocketStoreId() connect.Id {
	return connect.Id(sidecar.NewId())
}

// A registration with §9.5's defaults on a token path.
func testSocketStoreRegistration() *sidecar.SocketRegistration {
	listenId := testSocketStoreId()
	token := testSocketStoreId()
	return &sidecar.SocketRegistration{
		NameToken:  token[:],
		SealedName: bytes.Repeat([]byte{0x5a}, 152),
		ListenId:   &listenId,
		Protocol:   "tcp",
		Weight:     100,
		MaxStreams: 256,
		Serving:    true,
		Claim:      []byte("synthetic claim"),
	}
}

// Every key in the test's Redis db.
func testSocketStoreKeys(t testing.TB, ctx context.Context) []string {
	t.Helper()
	keys := []string{}
	server.Redis(ctx, func(client server.RedisClient) {
		cursor := uint64(0)
		for {
			page, next, err := client.Scan(ctx, cursor, "*", 1000).Result()
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, page...)
			if next == 0 {
				return
			}
			cursor = next
		}
	})
	return keys
}

func TestSocketStorePassesItsSuite(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		sidecartest.RunSocketStoreSuite(t, func(clock sidecar.Clock, settings *socketsservice.SocketStoreSettings) socketsservice.SocketStore {
			return &testSuiteSocketStore{SocketStore: testSocketStore(clock, settings)}
		})
	})
}

// §22.5 and QD-2052. Pick applies the verified reports and selects listeners in one group script.
// The full Find, including its lease read, is counted in socketshost.
func TestSocketStorePickIsOneScript(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := testSocketStore(clock, socketsservice.DefaultSocketStoreSettings())
		networkId := testSocketStoreId()
		listenerId := testSocketStoreId()
		registration := testSocketStoreRegistration()
		ticketKey := bytes.Repeat([]byte{0x3a}, sidecar.SocketTicketKeyByteCount)
		// two listeners, since the half-group cap lets no report exclude the only one
		other := testSocketStoreRegistration()
		other.NameToken = registration.NameToken
		otherListenId := testSocketStoreId()
		other.ListenId = &otherListenId
		for _, page := range []*socketsservice.SocketStorePage{
			{NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 1, Registrations: []*sidecar.SocketRegistration{registration}, TicketKeys: [][]byte{ticketKey}},
			{NetworkId: networkId, ListenerClientId: testSocketStoreId(), SetVersion: 1, Registrations: []*sidecar.SocketRegistration{other}},
		} {
			if _, err := store.ApplyPage(ctx, page); err != nil {
				t.Fatal(err)
			}
		}
		scripts := []string{}
		store.scriptCallback = func(name string, keys []string) {
			scripts = append(scripts, name)
		}
		pick, err := store.Pick(ctx, &socketsservice.SocketStorePickRequest{
			NetworkId:       networkId,
			NameKey:         registration.NameKey(),
			DialerClientId:  testSocketStoreId(),
			DialerNetworkId: networkId,
			Reports:         []*socketsservice.SocketStoreReport{{ListenerClientId: listenerId, ListenId: *registration.ListenId, TicketKey: ticketKey}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if pick.Outcome != socketsservice.SocketPickFound || pick.ExclusionCount != 1 {
			t.Fatalf("pick %+v", pick)
		}
		if len(scripts) != 1 || scripts[0] != "pick" {
			t.Fatalf("a Pick ran %v", scripts)
		}
	})
}

// Everything a key holds, by its type, as bytes a scan can search: a value read back, never a DUMP, whose
// encoding may compress what it holds.
func testSocketStoreContents(t testing.TB, ctx context.Context, key string) [][]byte {
	t.Helper()
	contents := [][]byte{}
	server.Redis(ctx, func(client server.RedisClient) {
		keyType, err := client.Type(ctx, key).Result()
		if err != nil {
			t.Fatal(err)
		}
		values := []string{}
		switch keyType {
		case "string":
			value, err := client.Get(ctx, key).Result()
			if err != nil {
				t.Fatal(err)
			}
			values = append(values, value)
		case "hash":
			fieldValues, err := client.HGetAll(ctx, key).Result()
			if err != nil {
				t.Fatal(err)
			}
			for field, value := range fieldValues {
				values = append(values, field, value)
			}
		case "zset":
			members, err := client.ZRangeWithScores(ctx, key, 0, -1).Result()
			if err != nil {
				t.Fatal(err)
			}
			for _, member := range members {
				values = append(values, fmt.Sprint(member.Member), fmt.Sprint(member.Score))
			}
		case "set":
			members, err := client.SMembers(ctx, key).Result()
			if err != nil {
				t.Fatal(err)
			}
			values = append(values, members...)
		case "list":
			members, err := client.LRange(ctx, key, 0, -1).Result()
			if err != nil {
				t.Fatal(err)
			}
			values = append(values, members...)
		case "none":
		default:
			t.Fatalf("a key of type %s", keyType)
		}
		for _, value := range values {
			contents = append(contents, []byte(value))
		}
	})
	return contents
}

// §9.7's affinity key lives for the request alone (sock-2, SOCK-M6-01): after keyed Picks, which reach the
// group's listeners that opted in, no key the test's Redis holds, and nothing any key holds, carries the key's
// bytes or a listener's score under it.
func TestSocketStoreKeepsNoAffinityKey(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := testSocketStore(clock, socketsservice.DefaultSocketStoreSettings())
		networkId := testSocketStoreId()
		nameToken := testSocketStoreId()
		listenerIds := []connect.Id{}
		for range 3 {
			registration := testSocketStoreRegistration()
			registration.NameToken = nameToken[:]
			registration.Affinity = true
			// loads that five picks leave below the bound, so the key stays on its listener
			registration.Inflight = 50
			listenerId := testSocketStoreId()
			listenerIds = append(listenerIds, listenerId)
			if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
				NetworkId:        networkId,
				ListenerClientId: listenerId,
				SetVersion:       1,
				Registrations:    []*sidecar.SocketRegistration{registration},
			}); err != nil {
				t.Fatal(err)
			}
		}
		affinityKey := []byte("affinity-key-canary-6f3a91c2")
		primaries := map[connect.Id]bool{}
		for range 5 {
			pick, err := store.Pick(ctx, &socketsservice.SocketStorePickRequest{
				NetworkId:       networkId,
				NameKey:         nameToken[:],
				DialerClientId:  testSocketStoreId(),
				DialerNetworkId: networkId,
				AffinityKey:     affinityKey,
			})
			if err != nil || pick.Outcome != socketsservice.SocketPickFound {
				t.Fatalf("a keyed pick: %+v, %v", pick, err)
			}
			primaries[pick.Primary.Candidate.ListenerClientId] = true
		}
		if len(primaries) != 1 {
			t.Fatalf("one key reached %d listeners", len(primaries))
		}
		needles := [][]byte{affinityKey}
		for _, listenerId := range listenerIds {
			score := socketsservice.SocketAffinityScore(affinityKey, listenerId)
			needles = append(needles, score[:], []byte(hex.EncodeToString(score[:])))
		}
		keys := testSocketStoreKeys(t, ctx)
		if len(keys) == 0 {
			t.Fatal("the store holds no key, so the scan read nothing")
		}
		for _, key := range keys {
			for _, needle := range needles {
				if bytes.Contains([]byte(key), needle) {
					t.Errorf("the key %s holds the affinity key or a score", key)
				}
				for _, content := range testSocketStoreContents(t, ctx, key) {
					if bytes.Contains(content, needle) {
						t.Errorf("%s holds the affinity key or a score", key)
					}
				}
			}
		}
	})
}

// §9.5's leases are 45 s hash-field ttls on real Redis, the set's ttl 5 min, and the listing's field
// lives with the newest lease.
func TestSocketStoreLeasesAreFieldTtls(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		settings := socketsservice.DefaultSocketStoreSettings()
		store := testSocketStore(nil, settings)
		networkId := testSocketStoreId()
		listenerId := testSocketStoreId()
		registration := testSocketStoreRegistration()
		if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
			NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 1,
			Registrations: []*sidecar.SocketRegistration{registration},
		}); err != nil {
			t.Fatal(err)
		}
		groupKeys := socketGroupKeys(networkId, registration.NameKey())
		leaseMillis := settings.Lease.Milliseconds()
		server.Redis(ctx, func(client server.RedisClient) {
			for _, field := range []string{"m:" + socketHexId(listenerId), "r:" + socketHexId(listenerId), "v"} {
				ttls, err := client.HPTTL(ctx, groupKeys[0], field).Result()
				if err != nil {
					t.Fatal(err)
				}
				if len(ttls) != 1 || ttls[0] <= 0 || leaseMillis < ttls[0] {
					t.Errorf("%s's ttl %v, want at most %d ms", field, ttls, leaseMillis)
				}
			}
			if ttl, err := client.PTTL(ctx, groupKeys[1]).Result(); err != nil || ttl <= 0 || settings.Lease < ttl {
				t.Errorf("ix's ttl %v: %v", ttl, err)
			}
			if ttl, err := client.PTTL(ctx, socketClientSetKey(listenerId)).Result(); err != nil || ttl <= settings.Lease || settings.ClientSetTtl < ttl {
				t.Errorf("the set's ttl %v: %v", ttl, err)
			}
			ttls, err := client.HPTTL(ctx, socketNamesKey(networkId), string(registration.NameKey())).Result()
			if err != nil {
				t.Fatal(err)
			}
			if len(ttls) != 1 || ttls[0] <= 0 || leaseMillis < ttls[0] {
				t.Errorf("the listing field's ttl %v", ttls)
			}
		})
	})
}

// A Find trims the leases its clock has ended, with what they left in the group's hash.
func TestSocketStoreTrimsEndedLeases(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		settings := socketsservice.DefaultSocketStoreSettings()
		store := testSocketStore(clock, settings)
		networkId := testSocketStoreId()
		nameToken := testSocketStoreId()
		listenerIds := []connect.Id{testSocketStoreId(), testSocketStoreId()}
		for index, listenerId := range listenerIds {
			registration := testSocketStoreRegistration()
			registration.NameToken = nameToken[:]
			if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
				NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 1,
				Registrations: []*sidecar.SocketRegistration{registration},
			}); err != nil {
				t.Fatal(err)
			}
			if index == 0 {
				clock.Advance(settings.Lease / 2)
			}
		}
		// the first lease has ended and the second has not
		clock.Advance(settings.Lease / 2)
		pick, err := store.Pick(ctx, &socketsservice.SocketStorePickRequest{
			NetworkId: networkId, NameKey: nameToken[:], DialerClientId: testSocketStoreId(), DialerNetworkId: networkId,
		})
		if err != nil {
			t.Fatal(err)
		}
		if pick.Outcome != socketsservice.SocketPickFound || pick.Primary.Candidate.ListenerClientId != listenerIds[1] || pick.Backup != nil {
			t.Fatalf("pick %+v", pick)
		}
		groupKeys := socketGroupKeys(networkId, nameToken[:])
		server.Redis(ctx, func(client server.RedisClient) {
			members, err := client.ZRange(ctx, groupKeys[1], 0, -1).Result()
			if err != nil {
				t.Fatal(err)
			}
			if len(members) != 1 || members[0] != socketHexId(listenerIds[1]) {
				t.Errorf("ix holds %v", members)
			}
			exists, err := client.HExists(ctx, groupKeys[0], "m:"+socketHexId(listenerIds[0])).Result()
			if err != nil || exists {
				t.Errorf("the ended lease's record stayed: %v", err)
			}
		})
	})
}

// A pair's field ttl is the one the engine gave, and CreateContract's read finds it until removal.
func TestSocketStorePairTtlIsTheGrants(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		store := testSocketStore(nil, socketsservice.DefaultSocketStoreSettings())
		listenerId := testSocketStoreId()
		dialerId := testSocketStoreId()
		ttl := 10 * time.Second
		if wrote, _, err := store.SetServicePair(ctx, listenerId, dialerId, 1767323045000, ttl, 0); err != nil || !wrote {
			t.Fatalf("the pair: %v %v", wrote, err)
		}
		server.Redis(ctx, func(client server.RedisClient) {
			ttls, err := client.HPTTL(ctx, socketPairKey(listenerId), socketHexId(dialerId)).Result()
			if err != nil {
				t.Fatal(err)
			}
			if len(ttls) != 1 || ttls[0] <= 0 || ttl.Milliseconds() < ttls[0] {
				t.Errorf("the pair's ttl %v", ttls)
			}
		})
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		grantExpireMillis, found, err := GetSocketServicePair(readCtx, listenerId, dialerId)
		if err != nil || !found || grantExpireMillis != 1767323045000 {
			t.Fatalf("CreateContract's read: %d %v %v", grantExpireMillis, found, err)
		}
		if _, _, err := GetSocketServicePair(context.Background(), listenerId, dialerId); err == nil {
			t.Fatal("a read with no deadline answered")
		}
		if err := store.RemoveServicePairs(ctx, listenerId, 7); err != nil {
			t.Fatal(err)
		}
		if _, found, err := GetSocketServicePair(readCtx, listenerId, dialerId); err != nil || found {
			t.Fatalf("a removed pair: %v %v", found, err)
		}
		// the floor is the key's one field, with TombstoneTtl, and CreateContract never reads it as a pair
		server.Redis(ctx, func(client server.RedisClient) {
			fields, err := client.HKeys(ctx, socketPairKey(listenerId)).Result()
			if err != nil || len(fields) != 1 || fields[0] != "~f" {
				t.Errorf("the key after a removal holds %v: %v", fields, err)
			}
			ttls, err := client.HPTTL(ctx, socketPairKey(listenerId), "~f").Result()
			if err != nil || len(ttls) != 1 || ttls[0] <= 0 || (10*time.Minute).Milliseconds() < ttls[0] {
				t.Errorf("the floor's ttl %v: %v", ttls, err)
			}
		})
	})
}

// QD-656 on real Redis: a touch sets each pair's field ttl to the lesser of its grant's remaining life
// and EdgePairTtl, and drops one whose grant has ended.
func TestSocketStorePairTouchSetsFieldTtls(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		settings := socketsservice.DefaultSocketStoreSettings()
		store := testSocketStore(clock, settings)
		listenerId := testSocketStoreId()
		shortGrant := testSocketStoreId()
		longGrant := testSocketStoreId()
		ended := testSocketStoreId()
		nowMillis := uint64(clock.Now().UnixMilli())
		for _, pair := range []struct {
			dialerId          connect.Id
			grantExpireMillis uint64
		}{
			{dialerId: shortGrant, grantExpireMillis: nowMillis + uint64((5 * time.Minute).Milliseconds())},
			{dialerId: longGrant, grantExpireMillis: nowMillis + uint64((24 * time.Hour).Milliseconds())},
			{dialerId: ended, grantExpireMillis: nowMillis - 1},
		} {
			if _, _, err := store.SetServicePair(ctx, listenerId, pair.dialerId, pair.grantExpireMillis, time.Minute, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.TouchServicePairs(ctx, listenerId); err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(client server.RedisClient) {
			ttls, err := client.HPTTL(ctx, socketPairKey(listenerId), socketHexId(shortGrant), socketHexId(longGrant), socketHexId(ended)).Result()
			if err != nil || len(ttls) != 3 {
				t.Fatalf("ttls %v: %v", ttls, err)
			}
			if ttls[0] <= time.Minute.Milliseconds() || (5*time.Minute).Milliseconds() < ttls[0] {
				t.Errorf("the short grant's pair lives %d ms", ttls[0])
			}
			if ttls[1] <= (5*time.Minute).Milliseconds() || settings.EdgePairTtl.Milliseconds() < ttls[1] {
				t.Errorf("the long grant's pair lives %d ms", ttls[1])
			}
			// -2: no such field
			if ttls[2] != -2 {
				t.Errorf("an ended grant's pair lives %d ms", ttls[2])
			}
		})
	})
}

// QD-728 on real Redis (SOCK-M9-01): a ur/ pair is field <edge listener> of {svc_<sidecar dialer>} for the service's
// grant, 125 min for smtpedge, and the sidecar's own edge pairs' touch, which the same key takes, never shortens it,
// while it still renews a short edge pair; CreateContract's one read finds it under the sidecar.
func TestSocketStorePlatformPairOutlivesATouch(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		settings := socketsservice.DefaultSocketStoreSettings()
		store := testSocketStore(clock, settings)
		sidecarClientId := testSocketStoreId()
		edgeListenerId := testSocketStoreId()
		edgeDialerId := testSocketStoreId()
		nowMillis := uint64(clock.Now().UnixMilli())
		platformLife := 125 * time.Minute
		if wrote, _, err := store.SetServicePair(ctx, sidecarClientId, edgeListenerId, nowMillis+uint64(platformLife.Milliseconds()), platformLife, 0); err != nil || !wrote {
			t.Fatalf("the ur/ pair: %v %v", wrote, err)
		}
		if wrote, _, err := store.SetServicePair(ctx, sidecarClientId, edgeDialerId, nowMillis+uint64((24*time.Hour).Milliseconds()), time.Minute, 0); err != nil || !wrote {
			t.Fatalf("the edge pair: %v %v", wrote, err)
		}
		if err := store.TouchServicePairs(ctx, sidecarClientId); err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(client server.RedisClient) {
			ttls, err := client.HPTTL(ctx, socketPairKey(sidecarClientId), socketHexId(edgeListenerId), socketHexId(edgeDialerId)).Result()
			if err != nil || len(ttls) != 2 {
				t.Fatalf("ttls %v: %v", ttls, err)
			}
			if ttls[0] <= (120 * time.Minute).Milliseconds() {
				t.Errorf("a touch cut the ur/ pair to %d ms", ttls[0])
			}
			if ttls[1] <= time.Minute.Milliseconds() || settings.EdgePairTtl.Milliseconds() < ttls[1] {
				t.Errorf("the edge pair lives %d ms", ttls[1])
			}
		})
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if _, found, err := GetSocketServicePair(readCtx, sidecarClientId, edgeListenerId); err != nil || !found {
			t.Fatalf("CreateContract's read of the ur/ pair: %v %v", found, err)
		}
	})
}

// DESIGN-DETAILS 13.2.3 on real Redis: a removal's tombstone is a field of the group's hash with its
// ttl, and the hash outlives the group's last listener while it lives; a put that passes it clears it.
func TestSocketStoreTombstoneOutlivesItsGroup(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		settings := socketsservice.DefaultSocketStoreSettings()
		store := testSocketStore(clock, settings)
		networkId := testSocketStoreId()
		listenerId := testSocketStoreId()
		registration := testSocketStoreRegistration()
		if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
			NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 1, PolicyVersion: 3,
			Registrations: []*sidecar.SocketRegistration{registration},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RemoveEntries(ctx, networkId, socketsservice.SocketRemoveRefused, 4, []*socketsservice.SocketStoreEntryRef{
			{ListenerClientId: listenerId, NameKey: registration.NameKey()},
		}); err != nil {
			t.Fatal(err)
		}
		groupKeys := socketGroupKeys(networkId, registration.NameKey())
		field := "x:" + socketHexId(listenerId)
		server.Redis(ctx, func(client server.RedisClient) {
			fields, err := client.HKeys(ctx, groupKeys[0]).Result()
			if err != nil || len(fields) != 1 || fields[0] != field {
				t.Errorf("the group after its last listener holds %v: %v", fields, err)
			}
			if exists, err := client.Exists(ctx, groupKeys[1]).Result(); err != nil || exists != 0 {
				t.Errorf("ix stayed: %d %v", exists, err)
			}
			ttls, err := client.HPTTL(ctx, groupKeys[0], field).Result()
			if err != nil || len(ttls) != 1 || ttls[0] <= 0 || settings.TombstoneTtl.Milliseconds() < ttls[0] {
				t.Errorf("the tombstone's ttl %v: %v", ttls, err)
			}
		})
		if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
			NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 2, PolicyVersion: 4,
			Registrations: []*sidecar.SocketRegistration{registration},
		}); err != nil {
			t.Fatal(err)
		}
		server.Redis(ctx, func(client server.RedisClient) {
			if exists, err := client.HExists(ctx, groupKeys[0], field).Result(); err != nil || exists {
				t.Errorf("a put at the tombstone's position left it: %v", err)
			}
		})
	})
}

// A lease written before positions were kept, an m of twelve fields, reads as no sidecar at position
// 0 and set 0, is removed by any removal for cause, and is replaced whole by the next heartbeat.
func TestSocketStoreReadsALeaseWithoutPositions(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := testSocketStore(clock, socketsservice.DefaultSocketStoreSettings())
		networkId := testSocketStoreId()
		listenerId := testSocketStoreId()
		sidecarId := testSocketStoreId()
		registration := testSocketStoreRegistration()
		if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
			NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 5, PolicyVersion: 9, SidecarId: &sidecarId,
			Registrations: []*sidecar.SocketRegistration{registration},
		}); err != nil {
			t.Fatal(err)
		}
		groupKeys := socketGroupKeys(networkId, registration.NameKey())
		server.Redis(ctx, func(client server.RedisClient) {
			if err := client.HSet(ctx, groupKeys[0], "m:"+socketHexId(listenerId), socketRegistrationRecord(registration)).Err(); err != nil {
				t.Fatal(err)
			}
		})
		listeners, err := store.ListListeners(ctx, networkId, registration.NameKey())
		if err != nil {
			t.Fatal(err)
		}
		if len(listeners) != 1 || listeners[0].SidecarId != nil || listeners[0].PolicyVersion != 0 || listeners[0].SetVersion != 0 {
			t.Fatalf("an old lease: %+v", listeners)
		}
		result, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
			NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 6, PolicyVersion: 9, SidecarId: &sidecarId,
			Registrations: []*sidecar.SocketRegistration{registration},
		})
		if err != nil || result.Outcomes[0].PriorPolicyVersion != 0 {
			t.Fatalf("the next heartbeat: %+v %v", result, err)
		}
		listeners, err = store.ListListeners(ctx, networkId, registration.NameKey())
		if err != nil || len(listeners) != 1 || listeners[0].SidecarId == nil || *listeners[0].SidecarId != sidecarId || listeners[0].PolicyVersion != 9 || listeners[0].SetVersion != 6 {
			t.Fatalf("after the heartbeat: %+v %v", listeners, err)
		}
	})
}

// §22.7's schema guard over what the store wrote: every key it leaves is in a family a §2.8 row names.
func TestSocketStoreKeysAreInTheirRows(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		store := testSocketStore(nil, socketsservice.DefaultSocketStoreSettings())
		networkId := testSocketStoreId()
		listenerId := testSocketStoreId()
		blinded := testSocketStoreRegistration()
		edge := testSocketStoreRegistration()
		edge.NameToken = nil
		edge.SealedName = nil
		edge.Name = "tls/443/blog"
		registrations := []*sidecar.SocketRegistration{blinded, edge}
		if bytes.Compare(edge.NameKey(), blinded.NameKey()) < 0 {
			registrations = []*sidecar.SocketRegistration{edge, blinded}
		}
		if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
			NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 1, Registrations: registrations,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Pick(ctx, &socketsservice.SocketStorePickRequest{
			NetworkId: networkId, NameKey: blinded.NameKey(), DialerClientId: testSocketStoreId(), DialerNetworkId: networkId,
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.SetServicePair(ctx, listenerId, testSocketStoreId(), 0, time.Minute, 0); err != nil {
			t.Fatal(err)
		}
		// a tombstone, a floor and a claim, so the guard reads every family's new fields
		if _, err := store.RemoveEntries(ctx, networkId, socketsservice.SocketRemoveRefused, 1, []*socketsservice.SocketStoreEntryRef{
			{ListenerClientId: listenerId, NameKey: edge.NameKey()},
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.RemoveServicePairs(ctx, testSocketStoreId(), 1); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.ClaimSweep(ctx, networkId, 1, time.Minute, nil); err != nil {
			t.Fatal(err)
		}
		guard, err := sidecartest.LoadSchemaGuard()
		if err != nil {
			t.Fatal(err)
		}
		keys := testSocketStoreKeys(t, ctx)
		socketKeys := []string{}
		for _, key := range keys {
			for _, prefix := range []string{"{sg_", "{svc_", "{sn_", "{sc_"} {
				if len(prefix) <= len(key) && key[:len(prefix)] == prefix {
					socketKeys = append(socketKeys, key)
				}
			}
		}
		if len(socketKeys) < 6 {
			t.Fatalf("the store left %d keys: %v", len(socketKeys), socketKeys)
		}
		findings, err := guard.CheckStores(ctx, &sidecartest.SchemaGuardStores{RedisKeys: socketKeys})
		if err != nil {
			t.Fatal(err)
		}
		for _, finding := range findings {
			t.Error(finding)
		}
	})
}

// m:'s record carries every field a registration has, whatever bytes its strings hold.
func TestSocketRegistrationRecordRoundTrips(t *testing.T) {
	listenId := testSocketStoreId()
	registration := &sidecar.SocketRegistration{
		Name:       "tls/443/blog",
		ListenId:   &listenId,
		Protocol:   "tcp;|,:",
		Version:    -3,
		Alpn:       []string{"h2", "a;b|c,d"},
		AppMode:    "raw",
		Weight:     1000,
		MaxStreams: 7,
		Exclusive:  true,
		Affinity:   true,
		Serving:    true,
		Draining:   true,
		Inflight:   5,
		Claim:      []byte{0, ';', '|', 1},
	}
	parsed, reportMillis, err := socketParseRegistrationRecord(socketRegistrationRecord(registration), "5;1767323045000")
	if err != nil {
		t.Fatal(err)
	}
	// and with the three lease fields a put appends
	sidecarId := testSocketStoreId()
	leaseRecord := socketRegistrationRecord(registration) + ";" + socketHexId(sidecarId) + ";18446744073709551615;9007199254740993"
	if _, _, err := socketParseRegistrationRecord(leaseRecord, ""); err != nil {
		t.Fatal(err)
	}
	if parsedSidecarId, policyVersion, setVersion, err := socketParseLeaseRecord(leaseRecord); err != nil ||
		parsedSidecarId == nil || *parsedSidecarId != sidecarId || policyVersion != 18446744073709551615 || setVersion != 9007199254740993 {
		t.Fatalf("the lease fields: %v %d %d %v", parsedSidecarId, policyVersion, setVersion, err)
	}
	if reportMillis != 1767323045000 || parsed.Name != registration.Name || *parsed.ListenId != listenId ||
		parsed.Protocol != registration.Protocol || parsed.Version != registration.Version ||
		len(parsed.Alpn) != 2 || parsed.Alpn[1] != registration.Alpn[1] || parsed.AppMode != registration.AppMode ||
		parsed.Weight != registration.Weight || parsed.MaxStreams != registration.MaxStreams ||
		!parsed.Exclusive || !parsed.Affinity || !parsed.Serving || !parsed.Draining || parsed.Inflight != 5 ||
		!bytes.Equal(parsed.Claim, registration.Claim) || parsed.NameToken != nil || parsed.SealedName != nil {
		t.Fatalf("parsed %+v", parsed)
	}
	if _, _, err := socketParseRegistrationRecord("too;few", ""); err == nil {
		t.Fatal("a malformed record parsed")
	}
}

// §9.8's record with store_genesis (D-SOCK-17): eighteen fields with the lease's three, as the script wrote it before
// the stated expiry, read back in Go; and every older shape still reads, fifteen meaning twelve and the lease's three,
// never fourteen and store_genesis. A count no shape has is refused.
func TestSocketStoreRecordCarriesStoreGenesis(t *testing.T) {
	listenId := testSocketStoreId()
	sidecarId := testSocketStoreId()
	genesis := bytes.Repeat([]byte{0xa7}, 32)
	registration := &sidecar.SocketRegistration{
		Name:           sidecar.SocketStoreName,
		ListenId:       &listenId,
		Protocol:       sidecar.SocketStoreProtocol,
		AppMode:        sidecar.SocketStoreAppModeIsland,
		Weight:         100,
		MaxStreams:     8,
		Serving:        true,
		Claim:          []byte("synthetic claim"),
		StoreGenesis:   genesis,
		CertifiedNames: []string{"a.example"},
	}
	lease := ";" + socketHexId(sidecarId) + ";7;3"
	record := socketRegistrationRecord(registration) + ";" + socketStoreGenesisField(registration) + lease
	if fieldCount := len(strings.Split(record, ";")); fieldCount != 18 {
		t.Fatalf("a record of %d fields", fieldCount)
	}
	parsed, _, err := socketParseRegistrationRecord(record, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(parsed.StoreGenesis, genesis) || len(parsed.CertifiedNames) != 1 || parsed.AppMode != registration.AppMode {
		t.Fatalf("parsed %+v", parsed)
	}
	if parsedSidecarId, policyVersion, setVersion, err := socketParseLeaseRecord(record); err != nil ||
		parsedSidecarId == nil || *parsedSidecarId != sidecarId || policyVersion != 7 || setVersion != 3 {
		t.Fatalf("the lease fields: %v %d %d %v", parsedSidecarId, policyVersion, setVersion, err)
	}
	// with no store_genesis, the field is empty and reads as nil
	registration.StoreGenesis = nil
	parsed, _, err = socketParseRegistrationRecord(socketRegistrationRecord(registration)+";"+lease, "")
	if err != nil || parsed.StoreGenesis != nil {
		t.Fatalf("no genesis: %+v %v", parsed, err)
	}
	// fifteen fields: twelve and the lease's three
	twelve := strings.Join(strings.Split(socketRegistrationRecord(registration), ";")[:12], ";")
	if parsedSidecarId, policyVersion, _, err := socketParseLeaseRecord(twelve + lease); err != nil ||
		parsedSidecarId == nil || *parsedSidecarId != sidecarId || policyVersion != 7 {
		t.Fatalf("a fifteen-field record: %v %v", parsedSidecarId, err)
	}
	if parsed, _, err := socketParseRegistrationRecord(twelve+lease, ""); err != nil || parsed.StoreGenesis != nil || parsed.CertifiedNames != nil {
		t.Fatalf("a fifteen-field record: %+v %v", parsed, err)
	}
	if _, _, err := socketParseRegistrationRecord(record+";;;extra", ""); err == nil {
		t.Fatal("a twenty-one-field record parsed")
	}
}

// §9.8's record with the stated expiry (D-TLS-16; QD-1576): nineteen fields with the lease's three, store_genesis and
// then the stated expiry, read back in Go, an empty field reading none; an eighteen-field m from before it reads none;
// and a stated field that is no positive decimal is refused.
func TestSocketStoreRecordCarriesTheStatedExpiry(t *testing.T) {
	listenId := testSocketStoreId()
	sidecarId := testSocketStoreId()
	stated := int64(1_767_323_045_000)
	registration := &sidecar.SocketRegistration{
		Name:              "tls/443/blog",
		ListenId:          &listenId,
		Protocol:          "tls",
		AppMode:           "http",
		Alpn:              []string{"h2"},
		Weight:            100,
		MaxStreams:        256,
		Serving:           true,
		Claim:             []byte("synthetic claim"),
		CertifiedNames:    []string{"a.example"},
		GrantExpireMillis: stated,
	}
	lease := ";" + socketHexId(sidecarId) + ";7;3"
	recordOf := func(statedField string) string {
		return socketRegistrationRecord(registration) + ";" + socketStoreGenesisField(registration) + ";" + statedField + lease
	}
	record := recordOf(socketStatedExpireField(registration))
	if fieldCount := len(strings.Split(record, ";")); fieldCount != 19 {
		t.Fatalf("a record of %d fields", fieldCount)
	}
	parsed, _, err := socketParseRegistrationRecord(record, "")
	if err != nil {
		t.Fatal(err)
	}
	if parsed.GrantExpireMillis != stated || parsed.StoreGenesis != nil || len(parsed.CertifiedNames) != 1 || parsed.Name != registration.Name {
		t.Fatalf("parsed %+v", parsed)
	}
	if parsedSidecarId, policyVersion, setVersion, err := socketParseLeaseRecord(record); err != nil ||
		parsedSidecarId == nil || *parsedSidecarId != sidecarId || policyVersion != 7 || setVersion != 3 {
		t.Fatalf("the lease fields: %v %d %d %v", parsedSidecarId, policyVersion, setVersion, err)
	}
	// none stated: the field is empty and reads none
	registration.GrantExpireMillis = 0
	if socketStatedExpireField(registration) != "" {
		t.Fatalf("none stated wrote %q", socketStatedExpireField(registration))
	}
	if parsed, _, err := socketParseRegistrationRecord(recordOf(""), ""); err != nil || parsed.GrantExpireMillis != 0 {
		t.Fatalf("none stated: %+v %v", parsed, err)
	}
	// an eighteen-field m, written before the stated expiry, reads none and keeps its lease fields
	eighteen := socketRegistrationRecord(registration) + ";" + socketStoreGenesisField(registration) + lease
	if parsed, _, err := socketParseRegistrationRecord(eighteen, ""); err != nil || parsed.GrantExpireMillis != 0 {
		t.Fatalf("an eighteen-field record: %+v %v", parsed, err)
	}
	if parsedSidecarId, policyVersion, _, err := socketParseLeaseRecord(eighteen); err != nil || parsedSidecarId == nil || *parsedSidecarId != sidecarId || policyVersion != 7 {
		t.Fatalf("an eighteen-field record's lease: %v %v", parsedSidecarId, err)
	}
	for _, bad := range []string{"x", "-5", "0", "1.5", "99999999999999999999"} {
		if _, _, err := socketParseRegistrationRecord(recordOf(bad), ""); err == nil {
			t.Fatalf("a stated field %q parsed", bad)
		}
	}
}

// §9.8's record with the lease's ticket_key (owner decision 821, D-SOCK-23): twenty fields with the lease's three,
// store_genesis, the stated expiry and then the key in hex, read back in Go beside every other field; an empty field
// and a nineteen-field m from before keys were kept read none; and a key that is no 32 bytes of hex is refused.
func TestSocketStoreRecordCarriesTheTicketKey(t *testing.T) {
	listenId := testSocketStoreId()
	sidecarId := testSocketStoreId()
	stated := int64(1_767_323_045_000)
	ticketKey := bytes.Repeat([]byte{0x5a}, sidecar.SocketTicketKeyByteCount)
	registration := &sidecar.SocketRegistration{
		Name:              "tls/443/blog",
		ListenId:          &listenId,
		Protocol:          "tls",
		AppMode:           "http",
		Weight:            100,
		MaxStreams:        256,
		Serving:           true,
		Claim:             []byte("synthetic claim"),
		GrantExpireMillis: stated,
	}
	lease := ";" + socketHexId(sidecarId) + ";7;3"
	recordOf := func(keyField string) string {
		return socketRegistrationRecord(registration) + ";" + socketStoreGenesisField(registration) + ";" +
			socketStatedExpireField(registration) + ";" + keyField + lease
	}
	record := recordOf(socketTicketKeyField(ticketKey))
	if fieldCount := len(strings.Split(record, ";")); fieldCount != 20 {
		t.Fatalf("a record of %d fields", fieldCount)
	}
	parsed, _, err := socketParseRegistrationRecord(record, "")
	if err != nil || parsed.GrantExpireMillis != stated || parsed.Name != registration.Name {
		t.Fatalf("parsed %+v %v", parsed, err)
	}
	if parsedKey, err := socketParseTicketKey(record); err != nil || !bytes.Equal(parsedKey, ticketKey) {
		t.Fatalf("the key %x, %v", parsedKey, err)
	}
	if parsedSidecarId, policyVersion, setVersion, err := socketParseLeaseRecord(record); err != nil ||
		parsedSidecarId == nil || *parsedSidecarId != sidecarId || policyVersion != 7 || setVersion != 3 {
		t.Fatalf("the lease fields: %v %d %d %v", parsedSidecarId, policyVersion, setVersion, err)
	}
	// none: an empty field, and a nineteen-field m from before keys were kept
	nineteen := socketRegistrationRecord(registration) + ";" + socketStoreGenesisField(registration) + ";" + socketStatedExpireField(registration) + lease
	for _, none := range []string{recordOf(""), nineteen} {
		if parsedKey, err := socketParseTicketKey(none); err != nil || parsedKey != nil {
			t.Fatalf("no key: %x, %v", parsedKey, err)
		}
		if parsedSidecarId, policyVersion, _, err := socketParseLeaseRecord(none); err != nil || parsedSidecarId == nil || *parsedSidecarId != sidecarId || policyVersion != 7 {
			t.Fatalf("no key's lease: %v %v", parsedSidecarId, err)
		}
	}
	for _, bad := range []string{"zz", hex.EncodeToString(ticketKey[:31]), hex.EncodeToString(append(bytes.Clone(ticketKey), 0x00))} {
		if _, err := socketParseTicketKey(recordOf(bad)); err == nil {
			t.Fatalf("a key field %q parsed", bad)
		}
	}
}

// What the group script writes for evs/store, read by Lua and Go alike: the stored m has twenty fields; a Find naming
// the holder is one script and picks it by the lease's sidecar, which the script's parse_m found past store_genesis,
// the stated expiry and the ticket_key; and the listeners page and ListListeners both read the genesis back. An old
// seventeen-field m and an eighteen-field one beside it still pick.
func TestSocketStoreStoreFindIsOneScript(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := testSocketStore(clock, socketsservice.DefaultSocketStoreSettings())
		networkId := testSocketStoreId()
		holders := []connect.Id{}
		geneses := map[connect.Id][]byte{}
		for index := range 3 {
			listenId := testSocketStoreId()
			holder := testSocketStoreId()
			genesis := bytes.Repeat([]byte{byte(index + 1)}, 32)
			registration := &sidecar.SocketRegistration{
				Name:         sidecar.SocketStoreName,
				ListenId:     &listenId,
				Protocol:     sidecar.SocketStoreProtocol,
				AppMode:      sidecar.SocketStoreAppModeIsland,
				Weight:       100,
				MaxStreams:   8,
				Serving:      true,
				Claim:        []byte("synthetic claim"),
				StoreGenesis: genesis,
			}
			if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
				NetworkId: networkId, ListenerClientId: holder, SetVersion: 1, PolicyVersion: 1, SidecarId: &holder,
				Registrations: []*sidecar.SocketRegistration{registration},
			}); err != nil {
				t.Fatal(err)
			}
			holders = append(holders, holder)
			geneses[holder] = genesis
		}
		groupKeys := socketGroupKeys(networkId, []byte(sidecar.SocketStoreName))
		server.Redis(ctx, func(client server.RedisClient) {
			for _, holder := range holders {
				m, err := client.HGet(ctx, groupKeys[0], "m:"+socketHexId(holder)).Result()
				if err != nil {
					t.Fatal(err)
				}
				if fieldCount := len(strings.Split(m, ";")); fieldCount != 20 {
					t.Fatalf("a stored m of %d fields", fieldCount)
				}
			}
			// the last holder's m as a seventeen-field m from before store_genesis, the stated expiry and the ticket_key
			field := "m:" + socketHexId(holders[2])
			m, err := client.HGet(ctx, groupKeys[0], field).Result()
			if err != nil {
				t.Fatal(err)
			}
			fields := strings.Split(m, ";")
			old := strings.Join(append(fields[:14:14], fields[17:]...), ";")
			if err := client.HSet(ctx, groupKeys[0], field, old).Err(); err != nil {
				t.Fatal(err)
			}
			// the middle holder's as an eighteen-field m from before the stated expiry and the ticket_key, which keeps
			// its genesis
			field = "m:" + socketHexId(holders[1])
			if m, err = client.HGet(ctx, groupKeys[0], field).Result(); err != nil {
				t.Fatal(err)
			}
			fields = strings.Split(m, ";")
			if fields[15] != "" {
				t.Fatalf("an evs/store m states %q", fields[15])
			}
			if err := client.HSet(ctx, groupKeys[0], field, strings.Join(append(fields[:15:15], fields[17:]...), ";")).Err(); err != nil {
				t.Fatal(err)
			}
		})
		delete(geneses, holders[2])
		for _, holder := range holders {
			scripts := []string{}
			store.scriptCallback = func(name string, keys []string) {
				scripts = append(scripts, name)
			}
			named := holder
			pick, err := store.Pick(ctx, &socketsservice.SocketStorePickRequest{
				NetworkId:       networkId,
				NameKey:         []byte(sidecar.SocketStoreName),
				DialerClientId:  testSocketStoreId(),
				DialerNetworkId: networkId,
				HolderSidecarId: &named,
			})
			store.scriptCallback = nil
			if err != nil {
				t.Fatal(err)
			}
			if len(scripts) != 1 || scripts[0] != "pick" {
				t.Fatalf("an evs/store Find ran %v", scripts)
			}
			if pick.Outcome != socketsservice.SocketPickFound || pick.Backup != nil || pick.Primary.Candidate.ListenerClientId != holder ||
				pick.Primary.Candidate.SidecarId == nil || *pick.Primary.Candidate.SidecarId != holder ||
				!bytes.Equal(pick.Primary.Registration.StoreGenesis, geneses[holder]) {
				t.Fatalf("a named holder's pick: %+v", pick)
			}
		}
		// every page to the end: a scan may stop with a cursor short of the group's last bucket once count is sampled,
		// its m fields all given, and the next page then comes back empty
		listed := map[connect.Id]bool{}
		cursor := ""
		for pageCount := 0; ; pageCount += 1 {
			if 100 < pageCount {
				t.Fatal("the pages never ended")
			}
			page, next, err := store.ListListenerPage(ctx, networkId, []byte(sidecar.SocketStoreName), cursor, 10)
			if err != nil {
				t.Fatal(err)
			}
			for index, listener := range page {
				if 0 < index && page[index-1].Candidate.ListenerClientId.Cmp(listener.Candidate.ListenerClientId) >= 0 {
					t.Fatal("a page out of order")
				}
				if listed[listener.Candidate.ListenerClientId] {
					t.Fatal("a lease listed twice")
				}
				listed[listener.Candidate.ListenerClientId] = true
				if !bytes.Equal(listener.Registration.StoreGenesis, geneses[listener.Candidate.ListenerClientId]) {
					t.Fatal("a listed lease's store_genesis")
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
		if len(listed) != len(holders) {
			t.Fatalf("%d listed of %d leases", len(listed), len(holders))
		}
		listeners, err := store.ListListeners(ctx, networkId, []byte(sidecar.SocketStoreName))
		if err != nil || len(listeners) != 3 {
			t.Fatalf("listeners %d %v", len(listeners), err)
		}
	})
}

// A listeners page bounds what one call examines: a group larger than count pages through its HSCAN batches by the
// cursor, each lease once, a malformed cursor refused.
func TestSocketStoreListenerPagesBatch(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := testSocketStore(clock, socketsservice.DefaultSocketStoreSettings())
		networkId := testSocketStoreId()
		registration := testSocketStoreRegistration()
		want := map[connect.Id]bool{}
		for range 7 {
			listenerId := testSocketStoreId()
			copied := *registration
			listenId := testSocketStoreId()
			copied.ListenId = &listenId
			if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
				NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 1, SidecarId: &listenerId,
				Registrations: []*sidecar.SocketRegistration{&copied},
			}); err != nil {
				t.Fatal(err)
			}
			want[listenerId] = true
		}
		seen := map[connect.Id]bool{}
		cursor := ""
		for pageCount := 0; ; pageCount += 1 {
			if 100 < pageCount {
				t.Fatal("the pages never ended")
			}
			page, next, err := store.ListListenerPage(ctx, networkId, registration.NameKey(), cursor, 2)
			if err != nil {
				t.Fatal(err)
			}
			if 2 < len(page) {
				t.Fatalf("a page of %d", len(page))
			}
			for _, listener := range page {
				if seen[listener.Candidate.ListenerClientId] || !want[listener.Candidate.ListenerClientId] {
					t.Fatal("a lease twice or another's")
				}
				seen[listener.Candidate.ListenerClientId] = true
			}
			if next == "" {
				break
			}
			cursor = next
		}
		if len(seen) != len(want) {
			t.Fatalf("%d of %d leases listed", len(seen), len(want))
		}
		for _, bad := range []string{"x", "1", "1:zz", "-1:"} {
			if _, _, err := store.ListListenerPage(ctx, networkId, registration.NameKey(), bad, 2); !errors.Is(err, socketsservice.ErrSocketStoreRequest) {
				t.Fatalf("cursor %q: %v", bad, err)
			}
		}
	})
}

// The glob a live-names walk matches by is its prefix's own bytes and then anything: what HSCAN's MATCH reads as a
// pattern in a prefix is escaped.
func TestSocketStoreLiveNamesMatchIsThePrefixItself(t *testing.T) {
	for prefix, want := range map[string]string{
		"":          `*`,
		"tls/":      `tls/*`,
		"tls/443/":  `tls/443/*`,
		`a*b?[c]\d`: `a\*b\?\[c\]\\d*`,
	} {
		if got := socketMatchPrefix(prefix); got != want {
			t.Errorf("prefix %q matches by %q, want %q", prefix, got, want)
		}
	}
}

// A store whose live-names walk asks scanCount fields a step and whose reader takes at most maxCount names.
func testSocketStoreLiveNames(clock sidecar.Clock, scanCount int, maxCount int) *SocketStore {
	return NewSocketStore(clock, &SocketStoreSettings{
		Store:              socketsservice.DefaultSocketStoreSettings(),
		CallTimeout:        10 * time.Second,
		LiveNamesScanCount: scanCount,
		LiveNamesMaxCount:  maxCount,
	})
}

// One whole-set page of clientId's holding registrations, every entry of which must take its lease.
func testSocketStoreApplyWhole(t testing.TB, ctx context.Context, store *SocketStore, networkId connect.Id, clientId connect.Id, setVersion uint64, registrations ...*sidecar.SocketRegistration) {
	t.Helper()
	sorted := append([]*sidecar.SocketRegistration(nil), registrations...)
	sort.Slice(sorted, func(i int, j int) bool {
		return bytes.Compare(sorted[i].NameKey(), sorted[j].NameKey()) < 0
	})
	result, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
		NetworkId: networkId, ListenerClientId: clientId, SetVersion: setVersion, SidecarId: &clientId, Registrations: sorted,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stale {
		t.Fatal("a fresh page was stale")
	}
	for index, outcome := range result.Outcomes {
		if outcome.Taken {
			t.Fatalf("entry %d was taken", index)
		}
	}
}

// An edge registration of name with §9.5's defaults.
func testSocketStoreEdgeRegistration(name string) *sidecar.SocketRegistration {
	registration := testSocketStoreRegistration()
	registration.NameToken = nil
	registration.SealedName = nil
	registration.Name = name
	return registration
}

// Community's tls_endpoints reading on Redis (D-TLS-16, D-SOCK-19): the listing is a hash table HSCAN walks a few
// fields a step, and a walk of many steps counts every live tls/ name once, with its exclusions left out, the
// blinded names, another namespace's and another network's never counted, and a prefix's pattern bytes read as
// themselves. The model's reader lists the same names sorted, the system publish's among them, and refuses a network
// that holds more than its most rather than answer part of them. A lease that ended on the store's clock is not live,
// whatever Redis still holds of its field.
func TestSocketStoreLiveNamesWalkTheListingInSteps(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := testSocketStoreLiveNames(clock, 3, 64)
		networkId := testSocketStoreId()
		otherNetworkId := testSocketStoreId()
		firstClientId := testSocketStoreId()
		secondClientId := testSocketStoreId()
		want := []string{sidecar.SocketSystemPublishName}
		first := []*sidecar.SocketRegistration{
			testSocketStoreEdgeRegistration(sidecar.SocketSystemPublishName),
			testSocketStoreEdgeRegistration("smtp/25/mx"),
		}
		for index := range 40 {
			name := fmt.Sprintf("tls/443/host%02d", index)
			want = append(want, name)
			first = append(first, testSocketStoreEdgeRegistration(name))
		}
		// blinded names beside them, whose seals alone make the listing a hash table
		for range 24 {
			first = append(first, testSocketStoreRegistration())
		}
		testSocketStoreApplyWhole(t, ctx, store, networkId, firstClientId, 1, first...)
		testSocketStoreApplyWhole(t, ctx, store, otherNetworkId, testSocketStoreId(), 1, testSocketStoreEdgeRegistration("tls/443/elsewhere"))
		server.Redis(ctx, func(client server.RedisClient) {
			encoding, err := client.ObjectEncoding(ctx, socketNamesKey(networkId)).Result()
			if err != nil {
				t.Fatal(err)
			}
			if encoding != "hashtable" {
				t.Fatalf("the listing is a %s, which HSCAN answers in one step", encoding)
			}
			fieldCount, err := client.HLen(ctx, socketNamesKey(networkId)).Result()
			if err != nil || fieldCount != int64(len(first)) {
				t.Fatalf("the listing holds %d fields of %d, %v", fieldCount, len(first), err)
			}
		})
		slices.Sort(want)

		names, err := store.LiveTlsNames(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(names, want) {
			t.Fatalf("the reader lists %q, want %q", names, want)
		}
		for _, c := range []struct {
			prefix  string
			exclude []string
			count   int
		}{
			{prefix: "tls/", count: 41},
			{prefix: "tls/", exclude: []string{sidecar.SocketSystemPublishName}, count: 40},
			{prefix: "tls/", exclude: []string{sidecar.SocketSystemPublishName, "tls/443/host07", "tls/443/absent"}, count: 39},
			{prefix: "tls/443/host0", count: 10},
			{prefix: "smtp/", count: 1},
			{prefix: "tls/443/host1", exclude: want, count: 0},
			// pattern bytes are the prefix's own: no name holds them
			{prefix: "tls/44?/", count: 0},
			{prefix: "tls/*/host0", count: 0},
			{prefix: "tls/443/host[0-9]", count: 0},
			// every edge name of the network, and no blinded one
			{prefix: "", count: 42},
		} {
			count, err := store.CountLiveNames(ctx, networkId, c.prefix, c.exclude)
			if err != nil {
				t.Fatal(err)
			}
			if count != c.count {
				t.Errorf("prefix %q less %d exclusions: %d live names, want %d", c.prefix, len(c.exclude), count, c.count)
			}
		}
		if names, err := store.LiveTlsNames(ctx, otherNetworkId); err != nil || !slices.Equal(names, []string{"tls/443/elsewhere"}) {
			t.Fatalf("the other network lists %q, %v", names, err)
		}
		if names, err := store.LiveTlsNames(ctx, testSocketStoreId()); err != nil || len(names) != 0 {
			t.Fatalf("a network with no names lists %q, %v", names, err)
		}

		// the reader's most: at it the names are answered, and past it none is
		if names, err := testSocketStoreLiveNames(clock, 3, 41).LiveTlsNames(ctx, networkId); err != nil || len(names) != 41 {
			t.Fatalf("at its most the reader lists %d, %v", len(names), err)
		}
		if names, err := testSocketStoreLiveNames(clock, 3, 40).LiveTlsNames(ctx, networkId); !errors.Is(err, ErrSocketStoreTooManyLiveNames) || names != nil {
			t.Fatalf("past its most the reader lists %d, %v", len(names), err)
		}
		// the count has no most
		if count, err := testSocketStoreLiveNames(clock, 3, 1).CountLiveNames(ctx, networkId, "tls/", nil); err != nil || count != 41 {
			t.Fatalf("the count beside a most of 1: %d, %v", count, err)
		}

		// half a lease on, a second client holds one of the names and a new one; the first's leases then end on the
		// store's clock while Redis, on real time, still holds their fields
		lease := socketsservice.DefaultSocketStoreSettings().Lease
		clock.Advance(lease / 2)
		testSocketStoreApplyWhole(t, ctx, store, networkId, secondClientId, 1,
			testSocketStoreEdgeRegistration("tls/443/host07"), testSocketStoreEdgeRegistration("tls/8443/later"))
		if count, err := store.CountLiveNames(ctx, networkId, "tls/", nil); err != nil || count != 42 {
			t.Fatalf("a second holder of a name and a new name: %d live names, %v", count, err)
		}
		clock.Advance(lease - lease/2)
		names, err = store.LiveTlsNames(ctx, networkId)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(names, []string{"tls/443/host07", "tls/8443/later"}) {
			t.Fatalf("once the first client's leases end the reader lists %q", names)
		}
		if count, err := store.CountLiveNames(ctx, networkId, "tls/", []string{"tls/443/host07"}); err != nil || count != 1 {
			t.Fatalf("once the first client's leases end: %d live names, %v", count, err)
		}
	})
}

// A group's hash is a hashtable, its m records longer than a listpack holds, and HSCAN gives it a bucket or a few a
// call. At a count of one, a bucket holding two leases is a batch larger than its page: the next page scans that same
// batch again past the last listener it gave, never the batch after it, so every lease lists, each once.
func TestSocketStoreListenerPagesAHashtablesBatches(t *testing.T) {
	testEnv := server.DefaultTestEnv()
	testEnv.Run(t, func(t testing.TB) {
		ctx := t.Context()
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		store := testSocketStore(clock, socketsservice.DefaultSocketStoreSettings())
		networkId := testSocketStoreId()
		registration := testSocketStoreRegistration()
		want := map[connect.Id]bool{}
		// two fields a lease, m and r, two hundred in a table of a few hundred buckets
		for range 100 {
			listenerId := testSocketStoreId()
			copied := *registration
			listenId := testSocketStoreId()
			copied.ListenId = &listenId
			if _, err := store.ApplyPage(ctx, &socketsservice.SocketStorePage{
				NetworkId: networkId, ListenerClientId: listenerId, SetVersion: 1, SidecarId: &listenerId,
				Registrations: []*sidecar.SocketRegistration{&copied},
			}); err != nil {
				t.Fatal(err)
			}
			want[listenerId] = true
		}
		groupKey := socketGroupKeys(networkId, registration.NameKey())[0]
		server.Redis(ctx, func(client server.RedisClient) {
			encoding, err := client.ObjectEncoding(ctx, groupKey).Result()
			if err != nil {
				t.Fatal(err)
			}
			if encoding != "hashtable" {
				t.Fatalf("the group's hash is a %s, not a hashtable", encoding)
			}
			// each lookup takes a step of an incremental rehash: settle any, so the scan's buckets hold still while
			// the pages run, as nothing writes the group between them
			absent := make([]string, 4096)
			for index := range absent {
				absent[index] = fmt.Sprintf("absent:%d", index)
			}
			if err := client.HMGet(ctx, groupKey, absent...).Err(); err != nil {
				t.Fatal(err)
			}
		})
		seen := map[connect.Id]bool{}
		// pages whose batch had more past them
		resumedCount := 0
		cursor := ""
		for pageCount := 0; ; pageCount += 1 {
			if 10000 < pageCount {
				t.Fatal("the pages never ended")
			}
			page, next, err := store.ListListenerPage(ctx, networkId, registration.NameKey(), cursor, 1)
			if err != nil {
				t.Fatal(err)
			}
			if 1 < len(page) {
				t.Fatalf("a page of %d", len(page))
			}
			for _, listener := range page {
				if seen[listener.Candidate.ListenerClientId] || !want[listener.Candidate.ListenerClientId] {
					t.Fatal("a lease twice or another's")
				}
				seen[listener.Candidate.ListenerClientId] = true
			}
			if next == "" {
				break
			}
			if _, after, _ := strings.Cut(next, ":"); after != "" {
				resumedCount += 1
			}
			cursor = next
		}
		if len(seen) != len(want) {
			t.Fatalf("%d of %d leases listed", len(seen), len(want))
		}
		// a hundred leases in a table of a few hundred buckets share one somewhere, all but surely
		if resumedCount == 0 {
			t.Fatal("no batch held more than its page")
		}
	})
}
