package model

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"
)

// unique_exit.yml lists one or two distinct 32-byte secrets; anything else is
// refused, so no process keys exits differently from the others.
func TestUniqueExitKeySecretsDecode(t *testing.T) {
	a := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	b := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	short := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 31))

	secrets, err := decodeUniqueExitKeySecrets([]string{a})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(secrets), 1)
	secrets, err = decodeUniqueExitKeySecrets([]string{b, a})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, bytes.Equal(secrets[0], bytes.Repeat([]byte{2}, 32)), true)
	connect.AssertEqual(t, bytes.Equal(secrets[1], bytes.Repeat([]byte{1}, 32)), true)

	for _, refused := range [][]string{
		nil,
		{a, b, a},
		{a, a},
		{short},
		{"not base64"},
		{a, ""},
	} {
		if _, err := decodeUniqueExitKeySecrets(refused); err == nil {
			t.Fatalf("%v: decoded", refused)
		}
	}
}

// An address's keys are its key under each listed secret, the primary first,
// and the primary is what a single secret gives: adding a cutover's second
// secret changes no stored key.
func TestUniqueExitEgressKeysUnderEverySecret(t *testing.T) {
	oldSecret := bytes.Repeat([]byte{5}, 32)
	newSecret := bytes.Repeat([]byte{6}, 32)
	ip := netip.MustParseAddr("203.0.113.30")

	restore := Testing_SetUniqueExitKeySecret(oldSecret)
	oldKey := UniqueExitEgressKey(ip)
	connect.AssertEqual(t, len(UniqueExitEgressKeys(ip)), 1)
	restore()
	restore = Testing_SetUniqueExitKeySecret(newSecret)
	newKey := UniqueExitEgressKey(ip)
	restore()
	connect.AssertEqual(t, bytes.Equal(oldKey, newKey), false)

	restore = Testing_SetUniqueExitKeySecrets(oldSecret, newSecret)
	keys := UniqueExitEgressKeys(ip)
	connect.AssertEqual(t, len(keys), 2)
	connect.AssertEqual(t, bytes.Equal(keys[0], oldKey), true)
	connect.AssertEqual(t, bytes.Equal(keys[1], newKey), true)
	connect.AssertEqual(t, bytes.Equal(UniqueExitEgressKey(ip), oldKey), true)
	connect.AssertEqual(t, uniqueExitKeyIndex(keys, newKey), 1)
	connect.AssertEqual(t, uniqueExitKeyIndex(keys, []byte("other")), -1)
	restore()

	defer Testing_SetUniqueExitKeySecrets(newSecret, oldSecret)()
	connect.AssertEqual(t, bytes.Equal(UniqueExitEgressKey(ip), newKey), true)
	// an IPv6 address keeps its /64 under every secret
	v6 := UniqueExitEgressKeys(netip.MustParseAddr("2001:db8:7::1"))
	same := UniqueExitEgressKeys(netip.MustParseAddr("2001:db8:7::ffff"))
	connect.AssertEqual(t, bytes.Equal(v6[0], same[0]) && bytes.Equal(v6[1], same[1]), true)
}

// The probe's key, its key under the cutover's other secret, and its count.
func testReadProbedEgressKeys(ctx context.Context, clientId server.Id) (key []byte, altKey []byte, stable int) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT egress_key, egress_key_alt, egress_key_stable_count
				FROM provider_egress_location
				WHERE client_id = $1
			`,
			clientId,
		).Scan(&key, &altKey, &stable))
	})
	return
}

func testExitProviderIp(providers []*testExitProvider, clientId server.Id) netip.Addr {
	for _, provider := range providers {
		if provider.clientId == clientId {
			return provider.ip
		}
	}
	return netip.Addr{}
}

// A key cutover moves no exit. The probe's count goes on through both phases;
// a strict exit pinned under the old secret is not held when its provider's
// probe turns to the new key: the sweep moves it to the new key, and a confirm
// under both keys matches and moves another one.
func TestUniqueExitKeyCutoverMovesStoredKeysWithoutHolding(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		// testUniqueExitEnv's secret
		oldSecret := bytes.Repeat([]byte{3}, 32)
		newSecret := bytes.Repeat([]byte{4}, 32)
		providers = testExitProviders(ctx, []string{"192.0.2.150", "192.0.2.151"}, 2)
		swept := newTestStrictExit(t, ctx, providers, "")
		confirmed := newTestStrictExit(t, ctx, providers, "")
		sweptIp := testExitProviderIp(providers, swept.provider)
		confirmedIp := testExitProviderIp(providers, confirmed.provider)

		// [old, new]: every stored key stays old, and the probe learns the new one
		restore := Testing_SetUniqueExitKeySecrets(oldSecret, newSecret)
		sweptKeys := UniqueExitEgressKeys(sweptIp)
		probedAt := server.NowUtc()
		SetProviderEgressKey(ctx, swept.provider, sweptIp, probedAt)
		key, altKey, stable := testReadProbedEgressKeys(ctx, swept.provider)
		connect.AssertEqual(t, bytes.Equal(key, sweptKeys[0]), true)
		connect.AssertEqual(t, bytes.Equal(altKey, sweptKeys[1]), true)
		connect.AssertEqual(t, stable, 3)
		connect.AssertEqual(t, bytes.Equal(swept.key, sweptKeys[0]), true)
		restore()

		// [new, old]: the probe stores the new key, the count goes on
		defer Testing_SetUniqueExitKeySecrets(newSecret, oldSecret)()
		newKey := UniqueExitEgressKey(sweptIp)
		connect.AssertEqual(t, bytes.Equal(newKey, sweptKeys[1]), true)
		for _, provider := range providers {
			SetProviderEgressKey(ctx, provider.clientId, provider.ip, probedAt.Add(time.Second))
		}
		key, altKey, stable = testReadProbedEgressKeys(ctx, swept.provider)
		connect.AssertEqual(t, bytes.Equal(key, newKey), true)
		connect.AssertEqual(t, bytes.Equal(altKey, sweptKeys[0]), true)
		connect.AssertEqual(t, stable, 4)

		// the device of one exit confirms under both keys first: a match, and
		// its exit moves to the new key
		confirmed.now = confirmed.now.Add(15 * time.Second)
		connect.AssertEqual(t, ConfirmProxyExitKeys(ctx, confirmed.proxy, confirmed.assignment, UniqueExitEgressKeys(confirmedIp), confirmed.now), ProxyExitConfirmMatch)
		confirmed.assertAssigned(t, ctx)
		connect.AssertEqual(t, bytes.Equal(loadLiveProxyExitAssignment(ctx, confirmed.proxy).EgressKey, UniqueExitEgressKey(confirmedIp)), true)

		// the sweep moves the other, still on the old key, and holds neither
		sweep := swept.sweep(ctx)
		connect.AssertEqual(t, sweep.HeldCount, 0)
		connect.AssertEqual(t, sweep.KeyUpdatedCount, 1)
		swept.assertAssigned(t, ctx)
		confirmed.assertAssigned(t, ctx)
		connect.AssertEqual(t, bytes.Equal(loadLiveProxyExitAssignment(ctx, swept.proxy).EgressKey, newKey), true)

		// a real address change still holds a strict exit
		otherIp := netip.MustParseAddr("192.0.2.152")
		connect.AssertEqual(t, ConfirmProxyExitKeys(ctx, swept.proxy, swept.assignment, UniqueExitEgressKeys(otherIp), swept.now.Add(15*time.Second)), ProxyExitConfirmChangedHeld)
	})
}

// During a cutover a farm's address is one address under either key: a
// network holding it under the old key gets no second exit on it from a
// provider whose probe stored the new key.
func TestUniqueExitKeyCutoverAllocatorHoldsAnAddressUnderEitherKey(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		var providers []*testExitProvider
		defer testUniqueExitEnv(t, func() []*testExitProvider { return providers })()
		signals := newTestExitSignals()
		defer signals.install()()
		oldSecret := bytes.Repeat([]byte{3}, 32)
		newSecret := bytes.Repeat([]byte{4}, 32)
		// two providers of one farm, then one elsewhere
		providers = testExitProviders(ctx, []string{"192.0.2.170", "192.0.2.170", "192.0.2.171"}, 2)
		networkId, userSession := testUniqueExitProNetwork(ctx)
		a := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		aExit := loadLiveProxyExitAssignment(ctx, a)
		connect.AssertEqual(t, aExit.ProviderClientId, providers[0].clientId)

		// [new, old]: the farm's other provider is probed again and stores the
		// new key, with the old one beside it
		defer Testing_SetUniqueExitKeySecrets(newSecret, oldSecret)()
		SetProviderEgressKey(ctx, providers[1].clientId, providers[1].ip, server.NowUtc())
		key, altKey, _ := testReadProbedEgressKeys(ctx, providers[1].clientId)
		connect.AssertEqual(t, bytes.Equal(key, aExit.EgressKey), false)
		connect.AssertEqual(t, bytes.Equal(altKey, aExit.EgressKey), true)

		b := *testAuthUniqueExitProxy(t, userSession, "").ClientId
		bExit := loadLiveProxyExitAssignment(ctx, b)
		connect.AssertEqual(t, bExit.ProviderClientId, providers[2].clientId)
		connect.AssertEqual(t, testDistinctKeys(testLiveExitKeys(ctx, networkId)), true)
	})
}
