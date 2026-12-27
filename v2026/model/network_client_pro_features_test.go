package model

// SOCKS and WireGuard are Pro features, and pro.yml enforces them (config
// 66239cd, 2026-12-03). The proxy refuses them to a network without Pro when
// it connects (proxy TestProxyRefusesSocksAndWireguardToANetworkWithoutPro),
// and auth-client issues their credentials only to a network with Pro. A test
// that needs either gives its network Pro as a paid period gives it, a 0-byte
// Pro balance in its window; none turns enforcement off.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// A network without Pro that asks auth-client for a WireGuard proxy, with the
// plans as pro.yml ships them, is issued a proxy with neither a SOCKS url nor a
// WireGuard config. Given Pro as a paid period gives it, the same network's
// next proxy is issued both.
func TestAuthNetworkClientIssuesSocksAndWireguardOnlyToANetworkWithPro(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// the plans as pro.yml ships them, whatever pro.yml this process parsed
		c := Pro()
		free, pro, enforce := c.Free, c.Pro, c.EnforceFeatures
		c.Free.SocksProxy, c.Free.WireguardProxy = false, false
		c.Pro.SocksProxy, c.Pro.WireguardProxy = true, true
		c.EnforceFeatures = true
		defer func() {
			c.Free.SocksProxy, c.Free.WireguardProxy = free.SocksProxy, free.WireguardProxy
			c.Pro.SocksProxy, c.Pro.WireguardProxy = pro.SocksProxy, pro.WireguardProxy
			c.EnforceFeatures = enforce
		}()
		// one network creates two proxies within a minute
		defer Testing_LiftProxyClientLimits()()

		networkId, userSession := authClientTestNetwork(ctx, "test")
		authClientTestSeedProxyClientIpv4s(ctx)
		// every new WireGuard config has a secret, which a proxy host block
		// must be able to set
		Testing_AnnounceProxyWgSecretCapability(ctx, time.Hour)
		createProxy := func() *ProxyConfigResult {
			result, err := AuthNetworkClient(
				&AuthNetworkClientArgs{
					Description: "proxy",
					DeviceSpec:  "proxy",
					ProxyConfig: &ProxyConfig{
						EnableWg: true,
						InitialDeviceState: &ExtendedProxyDeviceState{
							ProxyDeviceState: ProxyDeviceState{Location: authClientTestBestAvailableLocation()},
						},
					},
				},
				userSession,
			)
			if err != nil || result.Error != nil || result.ProxyConfigResult == nil {
				t.Fatalf("could not create a proxy: %v %+v", err, result)
			}
			return result.ProxyConfigResult
		}

		withoutPro := createProxy()
		if withoutPro.SocksProxyUrl != "" || withoutPro.WgConfig != nil {
			t.Fatalf("a network without Pro was issued socks url %q, wireguard config %t", withoutPro.SocksProxyUrl, withoutPro.WgConfig != nil)
		}

		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(AddProTransferBalanceInTx(tx, ctx, networkId, 0, now.Add(-time.Hour), now.Add(24*time.Hour)))
		})
		if !UpdateProNetwork(ctx, networkId) {
			t.Fatal("the network has no Pro after its Pro balance")
		}
		withPro := createProxy()
		if withPro.SocksProxyUrl == "" || withPro.WgConfig == nil {
			t.Fatalf("a network with Pro was issued socks url %q, wireguard config %t", withPro.SocksProxyUrl, withPro.WgConfig != nil)
		}
	})
}
