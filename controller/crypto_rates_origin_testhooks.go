//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Routes a private integration child's coin rates to its own fixture (computetest.FakeCryptoRates).

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"

	"github.com/urnetwork/server"
)

// Coinbase's exchange rates at a loopback origin, which server's own client would only ask over https.
type loopbackCoinbaseRates struct {
	origin string
}

// Coinbase's own page and form, over http.
func (self *loopbackCoinbaseRates) FetchExchangeRates(ctx context.Context, currencyTicker string) (*CoinbaseExchangeRatesResults, error) {
	response, err := server.HttpGetRequireStatusOk(ctx, fmt.Sprintf("%s/v2/exchange-rates?currency=%s", self.origin, url.QueryEscape(currencyTicker)),
		func(header http.Header) { header.Set("Accept", "application/json") },
		server.ResponseJsonObject[*CoinbaseResponse[*CoinbaseExchangeRatesResults]])
	if err != nil {
		return nil, err
	}
	return response.Data, nil
}

// Reads every coin's rate from origin, Kraken's, CoinGecko's and Coinbase's pages, until the caller restores the
// sources. Kept answers are forgotten both ways.
func Testing_UseLoopbackCryptoRates(origin string) (func(), error) {
	parsed, err := url.Parse(origin)
	if err != nil {
		return nil, errors.New("the rates fixture must have a valid loopback origin")
	}
	addr, err := netip.ParseAddrPort(parsed.Host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Port() == 0 || parsed.Scheme != "http" || parsed.User != nil || parsed.Path != "" ||
		parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("the rates fixture requires an HTTP loopback address and port")
	}
	kraken, coingecko, coinbase := cryptoKrakenBaseUrl, cryptoCoingeckoBaseUrl, NewCoinbaseClient()
	cryptoKrakenBaseUrl, cryptoCoingeckoBaseUrl = origin, origin
	SetCoinbaseClient(&loopbackCoinbaseRates{origin: origin})
	cryptoRates.reset()
	return func() {
		cryptoKrakenBaseUrl, cryptoCoingeckoBaseUrl = kraken, coingecko
		SetCoinbaseClient(coinbase)
		cryptoRates.reset()
	}, nil
}
