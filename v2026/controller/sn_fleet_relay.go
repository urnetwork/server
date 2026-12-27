package controller

// The relay of the Top 200 claim: it pays for fleets within the device limit, so a
// casual miner's claim costs them no gas (BTEASY.md question 15), sends the one top-up
// (question 16) and sends a device's Leave. It holds its own keys, which own nothing
// else. They can't redirect anything: a binding is signed by the hotkey and the client,
// a revocation by the client, and a top-up pays only the coldkey it names.
//
// With no key configured, or too little in it, nothing is sent and nothing is lost: the
// rows wait. Each transaction's signed bytes are saved before it's sent, so a restart
// settles it from its receipt or sends the same bytes again, and nothing new goes out
// from a key until its earlier transaction is settled.
//
// The keys are hot, so what one transaction can take from a key is capped where it is
// signed, whatever queued it: only the top-up key sends value, at most the largest
// top-up the queue can make, and only to the chain's transfer precompile. A row over
// that fails before anything is signed, and saved bytes over it are never sent again
// (factury security/PQ-H7-CHAIN-2026-12.md, item 17).

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/v2026/miner/onchain"
	"github.com/urnetwork/glog/v2026"
	sdkprotocol "github.com/urnetwork/sdk/v2026/sn/protocol"
	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

const (
	// the vault file of the relay's keys. Absent means no relay
	snFleetRelayVaultResource = "sn-fleet-relay.yml"
	// one pass's work: each transaction waits for finality
	snFleetRelayPassLimit = 16
)

// The relayer's tunables.
type snFleetRelaySettings struct {
	// nothing is sent above this gas price, in wei: 4 times today's 5 gwei
	MaxGasPriceWei *big.Int
	// a key below this balance, in wei, is treated as not funded: about 3 binds at the
	// gas price limit
	MinBalanceWei *big.Int
	// how long a funded key's reads hold, so a burst of requests reads once
	AvailableTtl time.Duration
	// the most value one transaction may carry from each key, in wei. A key not named
	// here sends no value at all
	KeyMaxValueWeis map[string]*big.Int
	// about what one binding uses, for how many the binding key can still pay
	BindGas uint64
}

func defaultSnFleetRelaySettings() *snFleetRelaySettings {
	return &snFleetRelaySettings{
		MaxGasPriceWei: big.NewInt(20_000_000_000),
		MinBalanceWei:  big.NewInt(16_000_000_000_000_000),
		AvailableTtl:   time.Minute,
		KeyMaxValueWeis: map[string]*big.Int{
			// the largest top-up the queue makes (snFleetTopUpAmount): the burn ceiling,
			// the fee quote's ceiling and the deposit the account keeps, 0.0150005 TAO.
			// Bindings and leaves carry no value
			model.SnFleetAutoRelayKeyTopUp: new(big.Int).Mul(
				new(big.Int).SetUint64(uint64(sdkprotocol.FleetClaimMaxBurnRao)+snFleetRegisterMaxFeeRao+snFleetTopUpDepositRao),
				big.NewInt(snFleetTopUpWeiPerRao),
			),
		},
		BindGas: 300_000,
	}
}

// Why a transaction from fromKey that pays value to to can't be signed or sent, or ""
// when it can: value over the key's limit, or value to anything but the transfer
// precompile, which pays only the coldkey a top-up names.
func (self *snFleetRelaySettings) valueRefusal(fromKey string, to *common.Address, value *big.Int) string {
	if value == nil || value.Sign() < 0 {
		return "the value can't be read"
	}
	if value.Sign() == 0 {
		return ""
	}
	most := self.KeyMaxValueWeis[fromKey]
	if most == nil || 0 < value.Cmp(most) {
		return fmt.Sprintf("a value of %s wei is over the %s key's limit", value, fromKey)
	}
	if to == nil || *to != snFleetTopUpPrecompile {
		return "value is paid only through the transfer precompile"
	}
	return ""
}

type snFleetRelayKeysFile struct {
	BindingKey string `yaml:"binding_key"`
	TopUpKey   string `yaml:"top_up_key"`
}

// snFleetRelayer sends one queued transaction. What's durable is the model's: Send records
// the signed bytes through the model before they go out.
type snFleetRelayer interface {
	// a funded key stands behind this kind of payment
	Available(ctx context.Context, fromKey string) bool
	// signs and sends a queued row and waits for it. An error leaves the row queued
	// or, once its bytes were saved, sent
	Send(ctx context.Context, relay *model.SnFleetAutoRelay) (status string, relayError string, err error)
	// settles a sent row from its receipt, or sends its saved bytes again
	Settle(ctx context.Context, relay *model.SnFleetAutoRelay) (status string, relayError string, err error)
}

// The relayer: a variable so tests can supply their own.
var snFleetRelayerFn = func() snFleetRelayer {
	return snFleetCoreRelayerInstance()
}

type snFleetCoreRelayer struct {
	keys     map[string]*ecdsa.PrivateKey
	settings *snFleetRelaySettings
	// signs and sends a transaction, and reads a key's nonce floor: the chain's and the
	// model's, replaced in tests
	submit     func(ctx context.Context, params onchain.SubmitParams, hooks onchain.SubmitHooks) (*types.Receipt, error)
	nonceFloor func(ctx context.Context, deploymentKey model.StDeploymentKey, fromAddress string) uint64
	// records the signed bytes, false when the row is no longer queued: the model's
	saveSent func(ctx context.Context, relayId server.Id, fromAddress string, nonce uint64, txHash string, raw []byte) bool

	stateLock sync.Mutex
	available map[string]bool
	expiry    time.Time
}

func newSnFleetCoreRelayer(keys map[string]*ecdsa.PrivateKey, settings *snFleetRelaySettings) *snFleetCoreRelayer {
	return &snFleetCoreRelayer{
		keys:       keys,
		settings:   settings,
		submit:     onchain.SubmitWithHooks,
		nonceFloor: model.GetSnFleetAutoRelayNonceFloor,
		saveSent:   model.SetSnFleetAutoRelaySent,
	}
}

var snFleetCoreRelayerInstance = sync.OnceValue(func() *snFleetCoreRelayer {
	return newSnFleetCoreRelayer(snFleetRelayKeysFromVault(), defaultSnFleetRelaySettings())
})

func snFleetParseRelayKey(value string) *ecdsa.PrivateKey {
	value = strings.TrimPrefix(strings.TrimSpace(value), "0x")
	if value == "" {
		return nil
	}
	key, err := crypto.HexToECDSA(value)
	if err != nil {
		// the key's text stays out of the log
		glog.Infof("[sn]fleet relay: a key in %s can't be read\n", snFleetRelayVaultResource)
		return nil
	}
	return key
}

// The relay's keys. A missing file or a key it doesn't hold is a relay that sends nothing.
func snFleetRelayKeysFromVault() (keys map[string]*ecdsa.PrivateKey) {
	keys = map[string]*ecdsa.PrivateKey{}
	defer func() {
		if recovered := recover(); recovered != nil {
			keys = map[string]*ecdsa.PrivateKey{}
		}
	}()
	resource, err := server.Vault.SimpleResource(snFleetRelayVaultResource)
	if err != nil {
		return keys
	}
	var file snFleetRelayKeysFile
	if err := yaml.Unmarshal(resource.Bytes(), &file); err != nil {
		return keys
	}
	if key := snFleetParseRelayKey(file.BindingKey); key != nil {
		keys[model.SnFleetAutoRelayKeyBinding] = key
	}
	if key := snFleetParseRelayKey(file.TopUpKey); key != nil {
		keys[model.SnFleetAutoRelayKeyTopUp] = key
	}
	return keys
}

// A key is usable while it holds enough and gas isn't priced above the ceiling. A read
// that fails is not usable.
func (self *snFleetRelaySettings) keyUsable(balanceWei *big.Int, gasPriceWei *big.Int) bool {
	return balanceWei != nil && gasPriceWei != nil &&
		0 <= balanceWei.Cmp(self.MinBalanceWei) &&
		gasPriceWei.Cmp(self.MaxGasPriceWei) <= 0
}

func (self *snFleetCoreRelayer) client(ctx context.Context) (*ethclient.Client, error) {
	cfg := stConfig()
	if cfg == nil || len(cfg.RpcUrls) == 0 {
		return nil, errors.New("the st subsystem has no rpc")
	}
	var failures []error
	for _, url := range cfg.RpcUrls {
		client, err := ethclient.DialContext(ctx, url)
		if err == nil {
			return client, nil
		}
		failures = append(failures, err)
	}
	return nil, errors.Join(failures...)
}

func (self *snFleetCoreRelayer) Available(ctx context.Context, fromKey string) bool {
	key := self.keys[fromKey]
	if key == nil {
		return false
	}
	now := server.NowUtc()
	self.stateLock.Lock()
	if now.Before(self.expiry) {
		if available, ok := self.available[fromKey]; ok {
			self.stateLock.Unlock()
			return available
		}
	}
	self.stateLock.Unlock()

	available := false
	callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
	defer cancel()
	if client, err := self.client(callCtx); err == nil {
		defer client.Close()
		balance, balanceErr := client.BalanceAt(callCtx, crypto.PubkeyToAddress(key.PublicKey), nil)
		price, priceErr := client.SuggestGasPrice(callCtx)
		if balanceErr == nil && priceErr == nil {
			available = self.settings.keyUsable(balance, price)
			snFleetRelayBalance.WithLabelValues(fromKey).Set(snFleetWeiToTao(balance))
			if fromKey == model.SnFleetAutoRelayKeyBinding {
				payment := new(big.Int).Mul(price, new(big.Int).SetUint64(self.settings.BindGas))
				snFleetRelayPayment.WithLabelValues(fromKey).Set(snFleetWeiToTao(payment))
			}
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.available == nil || !now.Before(self.expiry) {
		self.available = map[string]bool{}
		self.expiry = now.Add(self.settings.AvailableTtl)
	}
	self.available[fromKey] = available
	return available
}

func snFleetWeiToTao(wei *big.Int) float64 {
	value, _ := new(big.Float).Quo(new(big.Float).SetInt(wei), big.NewFloat(1e18)).Float64()
	return value
}

func (self *snFleetCoreRelayer) Send(ctx context.Context, relay *model.SnFleetAutoRelay) (string, string, error) {
	key := self.keys[relay.FromKey]
	cfg := stConfig()
	deploymentKey, ok := StDeploymentKey()
	if key == nil || cfg == nil || !ok {
		return model.SnFleetAutoRelayQueued, "", errors.New("the relay has no key")
	}
	value, parsed := new(big.Int).SetString(relay.ValueWei, 10)
	if !parsed {
		return model.SnFleetAutoRelayFailed, "the value can't be read", nil
	}
	to := common.HexToAddress(relay.ToAddress)
	if refusal := self.settings.valueRefusal(relay.FromKey, &to, value); refusal != "" {
		// a row the queue never makes: it fails here, before anything is signed
		glog.Errorf("[sn]fleet relay %s %s refused: %s\n", relay.Kind, relay.RelayId, refusal)
		snFleetRelayOverLimit.Inc()
		return model.SnFleetAutoRelayFailed, refusal, nil
	}
	if !self.Available(ctx, relay.FromKey) {
		return model.SnFleetAutoRelayQueued, "", errors.New("the relay's key isn't funded, or gas is over the limit")
	}
	from := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	saved := false
	receipt, err := self.submit(ctx, onchain.SubmitParams{
		Contract:   to,
		Rpcs:       cfg.RpcUrls,
		Key:        key,
		Calldata:   relay.Calldata,
		ChainID:    new(big.Int).SetUint64(cfg.ChainId),
		Value:      value,
		NonceFloor: self.nonceFloor(ctx, deploymentKey, from),
	}, onchain.SubmitHooks{
		Prepared: func(hash common.Hash, raw []byte) error {
			var signed types.Transaction
			if err := signed.UnmarshalBinary(raw); err != nil {
				return err
			}
			if !self.saveSent(ctx, relay.RelayId, from, signed.Nonce(), strings.ToLower(hash.Hex()), raw) {
				// the device left, the hotkey changed or the account went while this
				// was being signed. Nothing has been sent
				return errors.New("the row is no longer queued")
			}
			saved = true
			return nil
		},
	})
	switch {
	case err == nil && receipt != nil:
		return model.SnFleetAutoRelayDone, "", nil
	case err != nil && !saved && !snFleetRelayUnanswered(err) && strings.Contains(err.Error(), "preflight eth_call failed"):
		// the coordinator refused it, and no gas was spent: a stale commitment, a binding
		// that overlaps, a lost UID. It's tried again while it can still start
		// (RequeueSnFleetAutoRefusedBinds), and the next batch starts from what's on chain
		return model.SnFleetAutoRelayFailed, err.Error(), nil
	case err != nil && saved && strings.Contains(err.Error(), model.SnFleetAutoRelayReverted):
		return model.SnFleetAutoRelayFailed, err.Error(), nil
	case saved:
		return model.SnFleetAutoRelaySent, "", err
	default:
		return model.SnFleetAutoRelayQueued, "", err
	}
}

// Whether a call ended with no answer: a timeout, a worker that's stopping, or a broken
// connection. The sender reports that like a refusal, and the coordinator refused nothing.
func snFleetRelayUnanswered(err error) bool {
	var netErr net.Error
	var httpErr rpc.HTTPError
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &netErr) || errors.As(err, &httpErr)
}

func (self *snFleetCoreRelayer) Settle(ctx context.Context, relay *model.SnFleetAutoRelay) (string, string, error) {
	callCtx, cancel := context.WithTimeout(ctx, stCallTimeout)
	defer cancel()
	client, err := self.client(callCtx)
	if err != nil {
		return model.SnFleetAutoRelaySent, "", err
	}
	defer client.Close()
	receipt, err := client.TransactionReceipt(callCtx, common.HexToHash(relay.TxHash))
	if err == nil {
		return snFleetRelayReceiptStatus(receipt)
	}
	if !errors.Is(err, ethereum.NotFound) {
		return model.SnFleetAutoRelaySent, "", err
	}
	// never seen, or seen and dropped. Past its nonce it can never land
	if relay.Nonce != nil && relay.FromAddress != "" {
		latest, err := client.NonceAt(callCtx, common.HexToAddress(relay.FromAddress), nil)
		if err != nil {
			return model.SnFleetAutoRelaySent, "", err
		}
		if *relay.Nonce < latest {
			return model.SnFleetAutoRelayFailed, model.SnFleetAutoRelayNonceTaken, nil
		}
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(relay.RawTransaction); err != nil {
		return model.SnFleetAutoRelayFailed, "its saved bytes can't be read", nil
	}
	if refusal := self.settings.valueRefusal(relay.FromKey, signed.To(), signed.Value()); refusal != "" {
		// saved bytes the key's limit refuses are never sent again
		glog.Errorf("[sn]fleet relay %s %s not sent again: %s\n", relay.Kind, relay.RelayId, refusal)
		snFleetRelayOverLimit.Inc()
		return model.SnFleetAutoRelayFailed, refusal, nil
	}
	if err := client.SendTransaction(callCtx, &signed); err != nil && !strings.Contains(err.Error(), "already known") {
		return model.SnFleetAutoRelaySent, "", err
	}
	return model.SnFleetAutoRelaySent, "", nil
}

func snFleetRelayReceiptStatus(receipt *types.Receipt) (string, string, error) {
	if receipt == nil {
		return model.SnFleetAutoRelaySent, "", errors.New("no receipt")
	}
	if receipt.Status != types.ReceiptStatusSuccessful {
		return model.SnFleetAutoRelayFailed, model.SnFleetAutoRelayReverted, nil
	}
	return model.SnFleetAutoRelayDone, "", nil
}

// Why a queued top-up is no longer sent, or "". It can wait days for the key's funds, and
// what it was queued for may be over by then. An error leaves it queued.
func snFleetTopUpStale(ctx context.Context, cfg *StConfig, deploymentKey model.StDeploymentKey, relay *model.SnFleetAutoRelay, now time.Time) (string, error) {
	topUp := model.GetSnFleetAutoTopUp(ctx, deploymentKey, relay.NetworkId)
	if topUp == nil || topUp.RelayId != relay.RelayId {
		return "it isn't the network's top-up", nil
	}
	coldkey, result, _, err := snFleetTopUpColdkey(ctx, cfg, deploymentKey, relay.NetworkId, now)
	switch {
	case err != nil:
		return "", err
	case result == snFleetTopUpChain || result == snFleetTopUpUnavailable:
		return "", errors.New("the top-up can't be checked right now")
	case result != "":
		return "no longer due: " + result, nil
	case coldkey != topUp.Coldkey:
		return "the network's payout key changed", nil
	}
	return "", nil
}

// SnFleetAutoRelayStep works through the relay's open rows, oldest first. A row it can't
// settle stops the pass, so a key's transactions never go out of order.
func SnFleetAutoRelayStep(ctx context.Context) {
	if !snFleetAutoOpen() {
		return
	}
	cfg := stConfig()
	deploymentKey, ok := StDeploymentKey()
	if cfg == nil || !ok {
		return
	}
	relayer := snFleetRelayerFn()
	now := server.NowUtc()
	observeSnFleetRelayPass(ctx, deploymentKey, relayer, now)
	blocked := map[string]bool{}
	open := model.GetSnFleetAutoRelayOpen(ctx, deploymentKey, snFleetRelayPassLimit)
	snFleetRelayOpen.Set(float64(len(open)))
	for _, relay := range open {
		if blocked[relay.FromKey] {
			continue
		}
		var status, relayError string
		var err error
		switch {
		case relay.Status == model.SnFleetAutoRelaySent:
			status, relayError, err = relayer.Settle(ctx, relay)
		case relay.Kind == model.SnFleetAutoRelayTopUp:
			relayError, err = snFleetTopUpStale(ctx, cfg, deploymentKey, relay, now)
			if relayError != "" {
				status = model.SnFleetAutoRelayFailed
			} else if err == nil {
				status, relayError, err = relayer.Send(ctx, relay)
			}
		default:
			status, relayError, err = relayer.Send(ctx, relay)
		}
		if err != nil {
			// a key with no funds says so once a pass, for its rows to wait
			glog.Infof("[sn]fleet relay %s %s: %s\n", relay.Kind, relay.RelayId, err)
			blocked[relay.FromKey] = true
			continue
		}
		switch status {
		case model.SnFleetAutoRelayDone, model.SnFleetAutoRelayFailed:
			model.SetSnFleetAutoRelaySettled(ctx, relay.RelayId, status, relayError)
			snFleetRelaySettled.WithLabelValues(relay.Kind, status).Inc()
		default:
			// not yet: this key's later rows wait
			blocked[relay.FromKey] = true
		}
	}
}

// The calldata of a top-up: the chain's transfer precompile, transfer(bytes32).
func snFleetTopUpCalldata(coldkey [32]byte) ([]byte, error) {
	if coldkey == ([32]byte{}) {
		return nil, fmt.Errorf("a top-up names no coldkey")
	}
	calldata := crypto.Keccak256([]byte("transfer(bytes32)"))[:4]
	return append(calldata, coldkey[:]...), nil
}
