package controller

// The wallets the pay-in sweep spends from (payin_sweep.go): a spending zecd,
// whose week of ZEC goes to our pinned exchange deposit address, and a
// spending monero-wallet-rpc, whose week of XMR goes to the swap venue. They
// speak the dialects of the rail's view-only daemons (crypto_pay_zcash.go,
// crypto_pay_monero.go) through the rail's RPC client, which never logs or
// returns the credentials or the url. A send the daemon answers with an error
// is a refusal: nothing was sent. Any other failure leaves the outcome
// unknown, and the sweep never sends it again on its own: it looks the send up
// in the wallet's own history (FindSend) instead.
//
// What a wallet calls spendable is what one send can carry, its network fee
// paid. monero-wallet-rpc takes the fee out of the output, so that is its
// unlocked balance. zecd pays the ZIP-317 fee on top of the amount and refuses
// to take it out (zecd 0.9.0 answers subtractfeefromamount with -8), so the
// spending zecd keeps a bound on the fee back.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// zecd proves a send's shielded spends before it answers, which for a week of
// notes may take minutes. A run of the task is abandoned after 10 minutes.
const payinZecSendTimeout = 8 * time.Minute

// ZIP-317: a send pays 5,000 zatoshi for each logical action, at least two.
const payinZecMarginalFee = 5_000

// payinZecFeeBound bounds the ZIP-317 fee of a send that spends up to notes
// notes: one action a note, and eight more for the transparent output, the
// change, and the padding of each shielded pool's bundle. It is never less
// than the fee.
func payinZecFeeBound(notes int) uint64 {
	return payinZecMarginalFee * uint64(notes+8)
}

// How far before its journal a send's history time may read: a block's time
// can trail the moment its transaction was made.
const payinSweepHistorySlack = 3 * time.Hour

// How many of zecd's latest history entries a lookup reads: weeks of pay-ins.
const payinZecHistoryCount = 1000

// payinZcashWallet is a spending zecd, in bitcoind's JSON-RPC dialect.
type payinZcashWallet struct {
	rpc *cryptoRpcClient
	// sends wait for zecd's proofs
	sendRpc *cryptoRpcClient
}

func newPayinZcashWallet(settings *payinSweepRpc) *payinZcashWallet {
	sendSettings := DefaultCryptoRpcSettings()
	sendSettings.CallTimeout = payinZecSendTimeout
	return &payinZcashWallet{
		rpc:     newCryptoRpcClient(settings.RpcUrl, settings.User, settings.Password, cryptoRpcAuthBasic, "1.0", DefaultCryptoRpcSettings()),
		sendRpc: newCryptoRpcClient(settings.RpcUrl, settings.User, settings.Password, cryptoRpcAuthBasic, "1.0", sendSettings),
	}
}

var _ payinSweepWallet = (*payinZcashWallet)(nil)

// payinZecBase8 is a ZEC amount (8 decimals) in zatoshi, which are 1e-8 units.
func payinZecBase8(amount json.Number) (uint64, error) {
	return payinSweepUnits8(amount.String())
}

// Spendable is the spendable balance at the wallet's confirmations, less a
// bound on the fee of a send that spends every unspent note.
func (self *payinZcashWallet) Spendable(ctx context.Context) (uint64, error) {
	var balance json.Number
	if err := self.rpc.call(ctx, "getbalance", []any{}, &balance); err != nil {
		return 0, err
	}
	total, err := payinZecBase8(balance)
	if err != nil {
		return 0, err
	}
	// every unspent note, confirmed or not: the most a send can spend
	var notes []json.RawMessage
	if err := self.rpc.call(ctx, "listunspent", []any{0}, &notes); err != nil {
		return 0, err
	}
	fee := payinZecFeeBound(len(notes))
	if total <= fee {
		return 0, nil
	}
	return total - fee, nil
}

func (self *payinZcashWallet) Send(ctx context.Context, to string, base8 uint64) (string, error) {
	var txId string
	// the address and the amount only: zecd pays the fee on top
	err := self.sendRpc.call(ctx, "sendtoaddress", []any{to, json.Number(payinSweepDecimal(base8))}, &txId)
	var refused *cryptoRpcError
	if errors.As(err, &refused) {
		return "", &errPayinSweepWalletRefused{Reason: fmt.Sprintf("sendtoaddress error %d", refused.Code)}
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(txId) == "" {
		return "", errors.New("zecd sendtoaddress: no transaction id")
	}
	return txId, nil
}

// FindSend reads zecd's latest history for a send entry of exactly base8 to
// to. Send entries carry the amount without the fee, negative, and an
// abandoned send (expired unmined) left nothing. A send's time is its block's,
// or when zecd made it.
func (self *payinZcashWallet) FindSend(ctx context.Context, to string, base8 uint64, since time.Time) (*payinSweepWalletSend, error) {
	var entries []struct {
		Address   string      `json:"address"`
		Category  string      `json:"category"`
		Amount    json.Number `json:"amount"`
		TxId      string      `json:"txid"`
		Time      int64       `json:"time"`
		Abandoned bool        `json:"abandoned"`
	}
	if err := self.rpc.call(ctx, "listtransactions", []any{"*", payinZecHistoryCount, 0}, &entries); err != nil {
		return nil, err
	}
	var failed *payinSweepWalletSend
	for _, entry := range entries {
		if entry.Category != "send" || entry.Address != to || strings.TrimSpace(entry.TxId) == "" {
			continue
		}
		amount, ok := strings.CutPrefix(strings.TrimSpace(entry.Amount.String()), "-")
		if !ok {
			continue
		}
		if units, err := payinSweepUnits8(amount); err != nil || units != base8 {
			continue
		}
		// an unmined send whose time zecd lost reads 0
		if entry.Time != 0 && entry.Time < since.Add(-payinSweepHistorySlack).Unix() {
			continue
		}
		if entry.Abandoned {
			failed = &payinSweepWalletSend{TxId: entry.TxId, Failed: true}
			continue
		}
		return &payinSweepWalletSend{TxId: entry.TxId}, nil
	}
	return failed, nil
}

// payinMoneroWallet is a spending monero-wallet-rpc, in JSON-RPC 2.0 with
// digest auth.
type payinMoneroWallet struct {
	rpc *cryptoRpcClient
}

func newPayinMoneroWallet(settings *payinSweepRpc) *payinMoneroWallet {
	return &payinMoneroWallet{rpc: newCryptoRpcClient(settings.RpcUrl, settings.User, settings.Password, cryptoRpcAuthDigest, "2.0", DefaultCryptoRpcSettings())}
}

var _ payinSweepWallet = (*payinMoneroWallet)(nil)

// XMR's atomic unit is the piconero, 1e-12: 1e4 of them make one 1e-8 unit.
const payinPiconeroPerBase8 = 10_000

func (self *payinMoneroWallet) Spendable(ctx context.Context) (uint64, error) {
	var balance struct {
		UnlockedBalance json.Number `json:"unlocked_balance"`
	}
	if err := self.rpc.call(ctx, "get_balance", map[string]any{"account_index": 0}, &balance); err != nil {
		return 0, err
	}
	piconero, ok := new(big.Int).SetString(balance.UnlockedBalance.String(), 10)
	if !ok || piconero.Sign() < 0 {
		if balance.UnlockedBalance == "" {
			return 0, nil
		}
		return 0, errors.New("monero get_balance: undecodable unlocked balance")
	}
	return payinSweepAtomicToBase8(piconero, 12), nil
}

// payinMoneroTransferParams sends base8 units to one address from the first
// account, the fee taken from the output.
func payinMoneroTransferParams(to string, base8 uint64) map[string]any {
	piconero := new(big.Int).Mul(new(big.Int).SetUint64(base8), big.NewInt(payinPiconeroPerBase8))
	return map[string]any{
		"destinations":              []map[string]any{{"amount": json.Number(piconero.String()), "address": to}},
		"account_index":             0,
		"priority":                  0,
		"subtract_fee_from_outputs": []int{0},
	}
}

func (self *payinMoneroWallet) Send(ctx context.Context, to string, base8 uint64) (string, error) {
	var answer struct {
		TxHash string `json:"tx_hash"`
	}
	err := self.rpc.call(ctx, "transfer", payinMoneroTransferParams(to, base8), &answer)
	var refused *cryptoRpcError
	if errors.As(err, &refused) {
		return "", &errPayinSweepWalletRefused{Reason: fmt.Sprintf("transfer error %d", refused.Code)}
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(answer.TxHash) == "" {
		return "", errors.New("monero transfer: no transaction hash")
	}
	return answer.TxHash, nil
}

// FindSend reads the first account's outgoing transfers (mined, pending, in
// the pool and failed) for one to to of exactly base8. The fee came out of its
// one output, so the output and the fee make the amount sent. The wallet keeps
// the destinations of the transfers it made.
func (self *payinMoneroWallet) FindSend(ctx context.Context, to string, base8 uint64, since time.Time) (*payinSweepWalletSend, error) {
	type transfer struct {
		TxId         string      `json:"txid"`
		Fee          json.Number `json:"fee"`
		Timestamp    int64       `json:"timestamp"`
		Destinations []struct {
			Address string      `json:"address"`
			Amount  json.Number `json:"amount"`
		} `json:"destinations"`
	}
	var answer struct {
		Out     []transfer `json:"out"`
		Pending []transfer `json:"pending"`
		Pool    []transfer `json:"pool"`
		Failed  []transfer `json:"failed"`
	}
	params := map[string]any{"out": true, "pending": true, "pool": true, "failed": true, "account_index": 0}
	if err := self.rpc.call(ctx, "get_transfers", params, &answer); err != nil {
		return nil, err
	}
	want := new(big.Int).Mul(new(big.Int).SetUint64(base8), big.NewInt(payinPiconeroPerBase8))
	matches := func(t transfer) bool {
		if strings.TrimSpace(t.TxId) == "" || t.Timestamp < since.Add(-payinSweepHistorySlack).Unix() {
			return false
		}
		fee, ok := new(big.Int).SetString(t.Fee.String(), 10)
		if !ok {
			fee = new(big.Int)
		}
		for _, destination := range t.Destinations {
			amount, ok := new(big.Int).SetString(destination.Amount.String(), 10)
			if !ok || destination.Address != to {
				continue
			}
			if amount.Cmp(want) == 0 || new(big.Int).Add(amount, fee).Cmp(want) == 0 {
				return true
			}
		}
		return false
	}
	for _, list := range [][]transfer{answer.Out, answer.Pending, answer.Pool} {
		for _, t := range list {
			if matches(t) {
				return &payinSweepWalletSend{TxId: t.TxId}, nil
			}
		}
	}
	for _, t := range answer.Failed {
		if matches(t) {
			return &payinSweepWalletSend{TxId: t.TxId, Failed: true}, nil
		}
	}
	return nil, nil
}
