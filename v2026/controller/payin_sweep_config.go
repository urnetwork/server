package controller

// The weekly pay-in sweep's configuration (payin_sweep.go). Every treasury
// specific is in vault and is read here: which coins are swept, the pinned
// deposit addresses, the swap venue, the wallets that spend, the Coinbase key,
// the approval of the reviewed config, and the destination of the week's USDC,
// which is the demand USDC wallet's address from demand.yml. The code holds no
// address, amount or key.
//
// Every field has a default that works, so an empty payins.yml runs the sweep
// in shadow over every exchange coin (the owner's rule "Defaults that just
// work"). The shadow week starts on its own: the first Monday 00:00 UTC at or
// after the first run that reads the file, kept in the sweep's shadow state
// (payinSweepResolveStart). Going live still takes the owner's approval of
// the config as it then reads, its start included.
//
//	vault/<env>/payins.yml
//	payins:
//	  mode: shadow                  # shadow (the default) or live
//	  approved_config_sha256: ""    # bringyourctl payins approve-config prints it
//	  start: 2026-12-14T00:00:00Z   # optional, midnight UTC: pay-ins before this are never swept
//	  coins:                        # optional: every exchange coin is on unless enabled: false
//	    btc: {enabled: false}       # e.g. to leave BTC out
//	    eth: {weekly_cap_usd: 50}   # optional: the most a live week commits of the coin, in
//	                                # whole USD; absent: twice the shadow week
//	    zec:                        # a wallet coin's block turns it on
//	      coinbase_deposit_address: <our Coinbase ZEC deposit address>
//	      wallet: {rpc_url: ..., user: ..., password: ...}   # the spending zecd
//	    xmr:
//	      wallet: {rpc_url: ..., user: ..., password: ...}   # the spending monero-wallet-rpc
//	      venue:
//	        asb:
//	          monero_address: <the swap maker's Monero address>
//	          coinbase_btc_deposit_address: <our Coinbase BTC deposit address for its BTC>
//
//	vault/<env>/coinbase_payins.yml   # the pay-ins CDP key: view, trade and transfer
//	api:
//	  host: api.coinbase.com
//	  key_name: organizations/.../apiKeys/...
//	  private_key: -----BEGIN EC PRIVATE KEY-----...
//
// A missing payins.yml leaves the sweep idle. A missing coinbase_payins.yml
// keeps it in shadow, reading only what needs no key; with it, shadow also looks
// at the key (checkKey). The exchange cannot bind a key to one destination: the
// account's own address allowlist does, and it holds for every key. Errors name
// a field, never its value.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	payinSweepVaultResource         = "payins.yml"
	payinSweepCoinbaseVaultResource = "coinbase_payins.yml"
	payinSweepDemandVaultResource   = "demand.yml"
)

// The largest weekly cap a coin's block may name: a slip of a few digits is
// refused, not approved.
const payinSweepMaxWeeklyCapUsd = 1_000_000

// errPayinSweepNotConfigured: payins.yml is missing.
var errPayinSweepNotConfigured = errors.New("payin sweep is not configured")

// The coins the sweep knows, in the order it works on them. A coin's asset is
// its pay-in rail's; its product is where it, or what it becomes, is sold.
type payinSweepCoin struct {
	Name     string
	Asset    string
	Currency string
	Product  string
	// held in our own spend wallet, swept to the exchange weekly
	Wallet bool
}

var payinSweepCoins = []payinSweepCoin{
	{Name: "btc", Asset: model.CryptoAssetBtc, Currency: "BTC", Product: "BTC-USDC"},
	{Name: "eth", Asset: model.CryptoAssetEth, Currency: "ETH", Product: "ETH-USDC"},
	{Name: "sol", Asset: model.CryptoAssetSol, Currency: "SOL", Product: "SOL-USDC"},
	{Name: "tao", Asset: model.CryptoAssetTao, Currency: "TAO", Product: "TAO-USDC"},
	{Name: "usdc", Asset: model.CryptoAssetUsdcSolana, Currency: "USDC"},
	{Name: "zec", Asset: model.CryptoAssetZec, Currency: "ZEC", Product: "ZEC-USDC", Wallet: true},
	// XMR is swapped for BTC by the venue; its BTC sells on BTC-USDC
	{Name: "xmr", Asset: model.CryptoAssetXmr, Currency: "BTC", Product: "BTC-USDC", Wallet: true},
}

func payinSweepCoinNamed(name string) (payinSweepCoin, bool) {
	for _, coin := range payinSweepCoins {
		if coin.Name == name {
			return coin, true
		}
	}
	return payinSweepCoin{}, false
}

type payinSweepRpcYaml struct {
	RpcUrl   string `yaml:"rpc_url"`
	User     string `yaml:"user"`
	Password string `yaml:"password"`
}

type payinSweepAsbYaml struct {
	MoneroAddress             string `yaml:"monero_address"`
	CoinbaseBtcDepositAddress string `yaml:"coinbase_btc_deposit_address"`
}

type payinSweepCoinYaml struct {
	// absent: on, for an exchange coin, and for a wallet coin whose block is
	// there
	Enabled *bool `yaml:"enabled"`
	// the most a live week commits of the coin, whole USD; absent: CapMultiple
	// times the shadow week. As written: the decoder would cut a fraction off
	WeeklyCapUsd           *string            `yaml:"weekly_cap_usd"`
	CoinbaseDepositAddress string             `yaml:"coinbase_deposit_address"`
	Wallet                 *payinSweepRpcYaml `yaml:"wallet"`
	Venue                  *struct {
		Asb *payinSweepAsbYaml `yaml:"asb"`
	} `yaml:"venue"`
}

type payinSweepYaml struct {
	Payins struct {
		Mode                 string                         `yaml:"mode"`
		ApprovedConfigSha256 string                         `yaml:"approved_config_sha256"`
		Start                string                         `yaml:"start"`
		Coins                map[string]*payinSweepCoinYaml `yaml:"coins"`
	} `yaml:"payins"`
}

// The spending wallet of a wallet coin, by its RPC.
type payinSweepRpc struct {
	RpcUrl   string
	User     string
	Password string
}

// The XMR swap venue: a maker of the trustless XMR-BTC swap that sells the XMR
// sent to its Monero address and whose BTC is withdrawn to our pinned Coinbase
// BTC deposit address.
type payinSweepAsb struct {
	MoneroAddress             string
	CoinbaseBtcDepositAddress string
}

type payinSweepConfig struct {
	Mode                 string
	ApprovedConfigSha256 string
	// zero until payinSweepResolveStart fills a start payins.yml does not name
	Start time.Time
	// the start is the one the sweep set at its first run
	StartAutomatic bool
	// the coins swept, by name
	Enabled map[string]bool
	// the weekly caps payins.yml names, micro-USD, by coin; a coin without one
	// has the shadow week's (loadCaps)
	WeeklyCapMicro map[string]int64
	// zec's Coinbase deposit address, the one place its sweep pays
	ZecDepositAddress string
	ZecWallet         *payinSweepRpc
	XmrWallet         *payinSweepRpc
	// nil: XMR has no venue and is held
	XmrAsb *payinSweepAsb
	// the demand USDC wallet's address, read from demand.yml
	Destination string
	// nil: no pay-ins key, so the sweep stays in shadow
	Coinbase *cryptoCoinbaseSettings
}

// parsePayinSweepConfig reads payins.yml, the pay-ins key (nil when absent) and
// demand.yml's USDC wallet. Unknown fields are refused, and every refusal names
// the field, never its value. An empty payins.yml takes every default.
func parsePayinSweepConfig(payinsRaw []byte, coinbaseRaw []byte, demandRaw []byte) (*payinSweepConfig, error) {
	var y payinSweepYaml
	decoder := yaml.NewDecoder(bytes.NewReader(payinsRaw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&y); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s does not parse, or has a field it should not", payinSweepVaultResource)
	}
	p := y.Payins
	cfg := &payinSweepConfig{Enabled: map[string]bool{}, WeeklyCapMicro: map[string]int64{}}
	switch p.Mode {
	case "", model.PayinSweepModeShadow:
		cfg.Mode = model.PayinSweepModeShadow
	case model.PayinSweepModeLive:
		cfg.Mode = model.PayinSweepModeLive
	default:
		return nil, fmt.Errorf("%s: payins.mode is neither shadow nor live", payinSweepVaultResource)
	}
	cfg.ApprovedConfigSha256 = strings.ToLower(strings.TrimSpace(p.ApprovedConfigSha256))
	// absent: the sweep sets it at its first run (payinSweepResolveStart)
	if raw := strings.TrimSpace(p.Start); raw != "" {
		start, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, fmt.Errorf("%s: payins.start is not an RFC 3339 time", payinSweepVaultResource)
		}
		cfg.Start = start.UTC()
		// the retention unlink keeps a credited payment's times to the day, so
		// a start inside a day would lose the pay-ins of its own day that the
		// sweep already took in
		if !cfg.Start.Equal(cfg.Start.Truncate(24 * time.Hour)) {
			return nil, fmt.Errorf("%s: payins.start is not midnight UTC", payinSweepVaultResource)
		}
	}
	for name := range p.Coins {
		if _, ok := payinSweepCoinNamed(name); !ok {
			return nil, fmt.Errorf("%s: payins.coins.%s is not a coin the sweep knows", payinSweepVaultResource, name)
		}
	}
	var err error
	for _, known := range payinSweepCoins {
		name := known.Name
		coin, present := p.Coins[name]
		// an exchange coin is on unless its block turns it off; a wallet coin
		// is on when its block is there, unless the block turns it off
		on := !known.Wallet || present
		if coin != nil && coin.Enabled != nil {
			on = *coin.Enabled
		}
		if !on {
			continue
		}
		if coin == nil {
			coin = &payinSweepCoinYaml{}
		}
		cfg.Enabled[name] = true
		if coin.WeeklyCapUsd != nil {
			weeklyCapUsd, err := strconv.ParseInt(*coin.WeeklyCapUsd, 10, 64)
			if err != nil || weeklyCapUsd <= 0 || payinSweepMaxWeeklyCapUsd < weeklyCapUsd {
				return nil, fmt.Errorf("%s: payins.coins.%s.weekly_cap_usd is not a whole number between 1 and %d", payinSweepVaultResource, name, payinSweepMaxWeeklyCapUsd)
			}
			cfg.WeeklyCapMicro[name] = weeklyCapUsd * 1_000_000
		}
		rpc := func(field string, r *payinSweepRpcYaml) (*payinSweepRpc, error) {
			if r == nil {
				return nil, nil
			}
			if strings.TrimSpace(r.RpcUrl) == "" || r.User == "" || r.Password == "" {
				return nil, fmt.Errorf("%s: payins.coins.%s.wallet needs rpc_url, user and password", payinSweepVaultResource, field)
			}
			return &payinSweepRpc{RpcUrl: strings.TrimSpace(r.RpcUrl), User: r.User, Password: r.Password}, nil
		}
		switch name {
		case "zec":
			cfg.ZecDepositAddress = strings.TrimSpace(coin.CoinbaseDepositAddress)
			if cfg.ZecDepositAddress == "" {
				return nil, fmt.Errorf("%s: payins.coins.zec.coinbase_deposit_address is missing", payinSweepVaultResource)
			}
			if cfg.ZecWallet, err = rpc(name, coin.Wallet); err != nil {
				return nil, err
			}
		case "xmr":
			if cfg.XmrWallet, err = rpc(name, coin.Wallet); err != nil {
				return nil, err
			}
			if coin.Venue != nil && coin.Venue.Asb != nil {
				asb := &payinSweepAsb{
					MoneroAddress:             strings.TrimSpace(coin.Venue.Asb.MoneroAddress),
					CoinbaseBtcDepositAddress: strings.TrimSpace(coin.Venue.Asb.CoinbaseBtcDepositAddress),
				}
				if asb.MoneroAddress == "" || asb.CoinbaseBtcDepositAddress == "" {
					return nil, fmt.Errorf("%s: payins.coins.xmr.venue.asb needs monero_address and coinbase_btc_deposit_address", payinSweepVaultResource)
				}
				cfg.XmrAsb = asb
			}
		default:
			if coin.CoinbaseDepositAddress != "" || coin.Wallet != nil || coin.Venue != nil {
				return nil, fmt.Errorf("%s: payins.coins.%s takes only enabled and weekly_cap_usd", payinSweepVaultResource, name)
			}
		}
	}
	if len(cfg.Enabled) == 0 {
		return nil, fmt.Errorf("%s: payins.coins enables no coin", payinSweepVaultResource)
	}

	var demandYaml struct {
		UsdcWallet struct {
			Address string `yaml:"address"`
		} `yaml:"usdc_wallet"`
	}
	if len(demandRaw) == 0 || yaml.Unmarshal(demandRaw, &demandYaml) != nil || strings.TrimSpace(demandYaml.UsdcWallet.Address) == "" {
		return nil, fmt.Errorf("%s: usdc_wallet.address, the destination of the week's USDC, is missing", payinSweepDemandVaultResource)
	}
	cfg.Destination = strings.TrimSpace(demandYaml.UsdcWallet.Address)

	if len(coinbaseRaw) != 0 {
		var c struct {
			Api struct {
				Host       string `yaml:"host"`
				KeyName    string `yaml:"key_name"`
				PrivateKey string `yaml:"private_key"`
			} `yaml:"api"`
		}
		if yaml.Unmarshal(coinbaseRaw, &c) != nil || strings.TrimSpace(c.Api.Host) == "" || strings.TrimSpace(c.Api.KeyName) == "" || strings.TrimSpace(c.Api.PrivateKey) == "" {
			return nil, fmt.Errorf("%s: api.host, api.key_name and api.private_key are not all set", payinSweepCoinbaseVaultResource)
		}
		cfg.Coinbase = &cryptoCoinbaseSettings{Host: strings.TrimSpace(c.Api.Host), KeyName: strings.TrimSpace(c.Api.KeyName), PrivateKey: strings.TrimSpace(c.Api.PrivateKey)}
	}
	return cfg, nil
}

// approvalHash is the SHA-256 of what decides where money goes and how much:
// the start, the coins, the weekly caps payins.yml names, the pinned
// addresses, the venue, the destination and the key's name. Wallet RPCs and secrets are not in it. A live run needs payins.yml's
// approved_config_sha256 to equal it, so any change to these is a new review.
func (self *payinSweepConfig) approvalHash() string {
	coins := []string{}
	for name := range self.Enabled {
		coins = append(coins, name)
	}
	slices.Sort(coins)
	canonical := map[string]any{
		"schema":              "urnetwork-payin-sweep-approval-v1",
		"start":               self.Start.UTC().Format(time.RFC3339),
		"coins":               coins,
		"zec_deposit_address": self.ZecDepositAddress,
		"destination":         self.Destination,
	}
	if len(self.WeeklyCapMicro) != 0 {
		canonical["weekly_cap_micro"] = self.WeeklyCapMicro
	}
	if self.XmrAsb != nil {
		canonical["xmr_asb_monero_address"] = self.XmrAsb.MoneroAddress
		canonical["xmr_asb_coinbase_btc_deposit_address"] = self.XmrAsb.CoinbaseBtcDepositAddress
	}
	if self.Coinbase != nil {
		canonical["coinbase_key_name"] = self.Coinbase.KeyName
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// payinSweepVaultBytes reads one vault file; nil when it is absent. Tests
// replace it.
var payinSweepVaultBytes = func(name string) ([]byte, error) {
	resource, err := server.Vault.SimpleResource(name)
	if err != nil {
		return nil, nil
	}
	return resource.BytesE()
}

// payinSweepConfigFromVault reads the sweep's config, or errPayinSweepNotConfigured
// when payins.yml is absent.
func payinSweepConfigFromVault() (*payinSweepConfig, error) {
	payinsRaw, err := payinSweepVaultBytes(payinSweepVaultResource)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", payinSweepVaultResource, err)
	}
	if len(payinsRaw) == 0 {
		return nil, errPayinSweepNotConfigured
	}
	coinbaseRaw, err := payinSweepVaultBytes(payinSweepCoinbaseVaultResource)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", payinSweepCoinbaseVaultResource, err)
	}
	demandRaw, err := payinSweepVaultBytes(payinSweepDemandVaultResource)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", payinSweepDemandVaultResource, err)
	}
	return parsePayinSweepConfig(payinsRaw, coinbaseRaw, demandRaw)
}

// The sweep's tunables. The defaults keep the liquidator's sale rates: each
// week's batch sells in even slices over the next week, maker first, with a
// bounded IOC for the rest.
type payinSweepSettings struct {
	// Journal write attempts per operator change under contention.
	StateWriteAttempts int
	// each week's batch sells in slices spread over this period
	SpreadPeriod time.Duration
	// at most this many slices of one coin in a batch
	MaxSlices int
	// a slice is worth at least MinSliceMicro and about MaxSliceMicro
	// micro-USDC at the bid; a batch worth less than the minimum waits
	MinSliceMicro int64
	MaxSliceMicro int64
	// how far a slice's start may fall into its share of the period, drawn
	// with crypto/rand for each slice, so the code does not tell when we sell;
	// 0 starts each slice at the start of its share
	SliceJitterFraction float64
	// slices of one coin start at least this far apart
	MinSliceGap time.Duration
	// how often a resting maker order is checked against the book
	RepriceInterval time.Duration
	// how long a maker order rests before an IOC takes the rest
	MakerTimeout time.Duration
	// how long after a cancel an order that still rests is canceled again
	CancelRetryInterval time.Duration
	// an IOC's limit is the bid less this fraction
	TakerTolerance float64
	// nothing is offered while the bid is further than this fraction below the
	// rail's rate for the coin
	MaxRateGap float64
	// IOCs per slice; what they leave waits for the next week
	MaxIocAttempts int
	// maker orders of a slice the exchange may refuse before the slice waits
	// for the next week
	MaxRefusals int
	// the least one weekly send carries; less waits for the next week
	MinSendMicro int64
	// left at the exchange beside a send, for the network fee it charges on top
	SendFeeReserveMicro int64
	// a journaled send that a later run finds nowhere, and that the exchange
	// then refuses, ends after this long
	SendRefusedAfter time.Duration
	// how long an order whose acceptance is unknown is looked for by its
	// client order id before the slice is planned afresh
	OrderRecoverAfter time.Duration
	// how often the pay-ins key is looked at once it passed, and until then
	KeyCheckInterval   time.Duration
	KeyRecheckInterval time.Duration
	// how a week's cap per coin relates to the shadow week's credited value
	CapMultiple int64
	// the run interval while an order or a send is in flight, and otherwise
	ActiveInterval time.Duration
	IdleInterval   time.Duration
}

func defaultPayinSweepSettings() *payinSweepSettings {
	return &payinSweepSettings{
		StateWriteAttempts: 5,
		SpreadPeriod:       7 * 24 * time.Hour,
		// two a day at most
		MaxSlices:     14,
		MinSliceMicro: 25 * 1_000_000,
		MaxSliceMicro: 2_000 * 1_000_000,
		// a slice may start anywhere in the first half of its share
		SliceJitterFraction: 0.5,
		// half the even interval of 14 slices a week
		MinSliceGap:         6 * time.Hour,
		RepriceInterval:     30 * time.Second,
		MaxRateGap:          0.03,
		MakerTimeout:        15 * time.Minute,
		CancelRetryInterval: 5 * time.Minute,
		TakerTolerance:      0.003,
		MaxIocAttempts:      3,
		MaxRefusals:         5,
		MinSendMicro:        25 * 1_000_000,
		// several times what a send on this network costs
		SendFeeReserveMicro: 1_000_000,
		SendRefusedAfter:    time.Hour,
		OrderRecoverAfter:   10 * time.Minute,
		KeyCheckInterval:    24 * time.Hour,
		KeyRecheckInterval:  time.Hour,
		// the owner's 2026-12-10 rule: twice the shadow week
		CapMultiple:    2,
		ActiveInterval: 30 * time.Second,
		IdleInterval:   5 * time.Minute,
	}
}
