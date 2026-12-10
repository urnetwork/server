package controller

// The wallets the pay-in sweep spends from (payin_sweep.go): a spending zecd,
// whose week of ZEC goes to our pinned exchange deposit address, and a
// spending monero-wallet-rpc, whose week of XMR goes to the swap venue. They
// speak the dialects of the rail's view-only daemons (crypto_pay_zcash.go,
// crypto_pay_monero.go) through the rail's RPC client, which never logs or
// returns the credentials or the url. A send the daemon answers with an error
// is a refusal: nothing was sent. Any other failure leaves the outcome
// unknown, and the sweep never sends it again on its own. The network fee
// comes out of what is sent, so a wallet holding exactly the week's pay-ins
// can send them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// payinZcashWallet is a spending zecd, in bitcoind's JSON-RPC dialect.
type payinZcashWallet struct {
	rpc *cryptoRpcClient
}

func newPayinZcashWallet(settings *payinSweepRpc) *payinZcashWallet {
	return &payinZcashWallet{rpc: newCryptoRpcClient(settings.RpcUrl, settings.User, settings.Password, cryptoRpcAuthBasic, "1.0", DefaultCryptoRpcSettings())}
}

var _ payinSweepWallet = (*payinZcashWallet)(nil)

// payinZecBase8 is a ZEC amount (8 decimals) in zatoshi, which are 1e-8 units.
func payinZecBase8(amount json.Number) (uint64, error) {
	return payinSweepUnits8(amount.String())
}

func (self *payinZcashWallet) Spendable(ctx context.Context) (uint64, error) {
	var balance json.Number
	// the spendable balance at the wallet's trusted confirmations
	if err := self.rpc.call(ctx, "getbalance", []any{}, &balance); err != nil {
		return 0, err
	}
	return payinZecBase8(balance)
}

func (self *payinZcashWallet) Send(ctx context.Context, to string, base8 uint64) (string, error) {
	var txId string
	// address, amount, comment, comment_to, subtractfeefromamount
	err := self.rpc.call(ctx, "sendtoaddress", []any{to, json.Number(payinSweepDecimal(base8)), "", "", true}, &txId)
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
