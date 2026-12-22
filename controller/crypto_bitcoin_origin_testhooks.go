//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Routes a private integration child's Bitcoin rail to its own fixture (computetest.FakeBitcoinRail), and lets that
// child's minute pass on the invoice limit, which counts in the process's own time.

package controller

import (
	"errors"
	"net/netip"
	"net/url"
	"time"

	"github.com/urnetwork/server/model"
)

// Reads the Bitcoin chain and makes its deposit addresses at origin, with coinbase.yml's key, until the caller restores
// both. The vault's own settings take a chain source over https alone.
func Testing_UseLoopbackBitcoin(origin string) (func(), error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return nil, errors.New("the Bitcoin fixture must have a valid loopback origin")
	}
	addr, err := netip.ParseAddrPort(parsed.Host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || parsed.Scheme != "http" || parsed.User != nil || parsed.Path != "" ||
		parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("the Bitcoin fixture requires an HTTP loopback address and port")
	}
	settingsOf, coinbase := cryptoWalletSettingsFunc, cryptoCoinbaseBaseUrl
	cryptoWalletSettingsFunc = func(asset string) (*cryptoWalletSettings, error) {
		if asset != model.CryptoAssetBtc {
			return settingsOf(asset)
		}
		key, err := cryptoCoinbaseSettingsFromVault()
		if err != nil {
			return nil, err
		}
		return &cryptoWalletSettings{Asset: asset, ChainRpcUrl: origin, Coinbase: key}, nil
	}
	cryptoCoinbaseBaseUrl = func(string) string { return origin }
	resetCryptoCoinbaseAccounts()
	return func() {
		cryptoWalletSettingsFunc, cryptoCoinbaseBaseUrl = settingsOf, coinbase
		resetCryptoCoinbaseAccounts()
	}, nil
}

// Ends the current minute of every network's invoice limit, as waiting it out does.
func Testing_PassCryptoIntentMinute() {
	cryptoPayNetworkLimiter.stateLock.Lock()
	defer cryptoPayNetworkLimiter.stateLock.Unlock()
	cryptoPayNetworkLimiter.window = time.Time{}
}
