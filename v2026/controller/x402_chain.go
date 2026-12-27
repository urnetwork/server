package controller

// Reads a broadcast x402 settlement's transaction on its chain, for the
// payment reconciler's settlement_pending leg
// (payment_reconcile_x402_pending.go).
//
// Read only, on the networks x402 quotes (x402_networks.go), through the
// chain sources and the JSON-RPC client the crypto rails use
// (crypto_pay_config.go, crypto_pay_wallet.go):
//   - base: the Alchemy JSON-RPC for Base mainnet, alchemy.yml
//     alchemy.base_endpoint, or built from alchemy.api_key. The source must
//     serve chain 8453 (eth_chainId). A transaction is final once its block is
//     at or below the finalized block, and its receipt's status says whether
//     it succeeded;
//   - solana: the Helius RPC, helius.yml helius.api_key. getSignatureStatuses
//     over the full history says whether the transaction landed, whether it
//     is finalized, and whether it failed.
//
// The transaction is the one the facilitator answered settlement_pending with
// for this payment, so a final, successful transaction is the payment: the
// trust X402Purchase grants on when the facilitator answers success. Errors
// name the method and the status only, never a key or a url
// (cryptoRpcClient).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// The state of a broadcast settlement's transaction on its chain.
type x402ChainState string

const (
	// final, and it succeeded: the payment moved
	x402ChainStateConfirmed x402ChainState = "confirmed"
	// final, and it failed: nothing moved
	x402ChainStateFailed x402ChainState = "failed"
	// in a block that is not final yet
	x402ChainStatePending x402ChainState = "pending"
	// the chain does not show it: not landed yet, dropped, or replaced
	x402ChainStateNotFound x402ChainState = "not_found"
	// the chain cannot be asked about it: a network with no chain source
	// here, or an id that is not a transaction of the network's form
	x402ChainStateUnknown x402ChainState = "unknown"
)

// Reads broadcast settlements on their chains.
type x402SettlementChainReader interface {
	// The transaction's state on network, or why its chain could not be read.
	settlementState(ctx context.Context, network string, transaction string) (x402ChainState, error)
}

// Makes the chain reader of one reconcile run. Replaceable only by tests,
// which never reach a chain.
var newX402SettlementChainReaderFunc = func() x402SettlementChainReader {
	return newX402ChainReader(x402ChainRpcUrlFromVault, cryptoRpcSettingsFunc())
}

// Base mainnet's EIP-155 chain id (8453), as eth_chainId answers it.
const x402BaseChainIdHex = "0x2105"

// The Alchemy JSON-RPC of Base mainnet, which the api key completes.
const x402AlchemyBaseRpcBaseUrl = "https://base-mainnet.g.alchemy.com/v2/"

var (
	// an EVM transaction hash
	x402EvmTransactionPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)
	// base58, the length of a 64-byte Solana signature
	x402SolanaSignaturePattern = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{64,88}$`)
)

// The read-only chain source of a network x402 quotes, or why there is none.
// The error names the vault path, never a value.
func x402ChainRpcUrlFromVault(network string) (string, error) {
	switch network {
	case X402NetworkBase:
		resource, err := server.Vault.SimpleResource("alchemy.yml")
		if err != nil {
			return "", err
		}
		if endpoint, err := simpleResourceNonblankStringValue(resource, "alchemy", "base_endpoint"); err == nil {
			endpoint = strings.TrimSpace(endpoint)
			if !strings.HasPrefix(endpoint, "https://") {
				return "", errors.New("alchemy.yml: alchemy.base_endpoint is not an https url")
			}
			return endpoint, nil
		}
		apiKey, err := simpleResourceNonblankStringValue(resource, "alchemy", "api_key")
		if err != nil {
			return "", errors.New("alchemy.yml: alchemy.base_endpoint and alchemy.api_key are missing")
		}
		return x402AlchemyBaseRpcBaseUrl + strings.TrimSpace(apiKey), nil
	case X402NetworkSolana:
		apiKey, err := vaultNonblankString("helius.yml", "helius", "api_key")
		if err != nil {
			return "", err
		}
		return cryptoHeliusRpcBaseUrl + strings.TrimSpace(apiKey), nil
	}
	return "", fmt.Errorf("network %s has no chain source", network)
}

// Reads settlements through the networks' chain sources. It makes each
// network's client at its first read, checks the Base source's chain once and
// reads Base's finalized block once, so one reader serves one reconcile run.
// Not safe for concurrent use.
type x402ChainReader struct {
	rpcUrl   func(network string) (string, error)
	settings *CryptoRpcSettings
	clients  map[string]cryptoRpcCaller
	// the Base source was checked to serve Base mainnet
	baseChainChecked bool
	// the Base finalized block, once read
	baseFinalized     uint64
	baseFinalizedRead bool
}

func newX402ChainReader(rpcUrl func(network string) (string, error), settings *CryptoRpcSettings) *x402ChainReader {
	return &x402ChainReader{
		rpcUrl:   rpcUrl,
		settings: settings,
		clients:  map[string]cryptoRpcCaller{},
	}
}

// The client of a network's chain source, made at its first read.
func (self *x402ChainReader) client(network string) (cryptoRpcCaller, error) {
	if client, ok := self.clients[network]; ok {
		return client, nil
	}
	rpcUrl, err := self.rpcUrl(network)
	if err != nil {
		return nil, fmt.Errorf("%s chain source: %w", network, err)
	}
	// the providers' urls carry their keys: no Authorization header. A read
	// answered with 429 is sent again (crypto_rpc_pace.go)
	client := newPacedCryptoRpc(
		newCryptoRpcClient(rpcUrl, "", "", cryptoRpcAuthNone, "2.0", self.settings),
		newCryptoRpcPace(cryptoRpcPaceSettingsFunc()),
	)
	self.clients[network] = client
	return client, nil
}

func (self *x402ChainReader) settlementState(ctx context.Context, network string, transaction string) (x402ChainState, error) {
	switch network {
	case X402NetworkBase:
		if !x402EvmTransactionPattern.MatchString(transaction) {
			return x402ChainStateUnknown, nil
		}
		return self.baseState(ctx, transaction)
	case X402NetworkSolana:
		if !x402SolanaSignaturePattern.MatchString(transaction) {
			return x402ChainStateUnknown, nil
		}
		return self.solanaState(ctx, transaction)
	}
	return x402ChainStateUnknown, nil
}

// A Base transaction's state: its receipt, judged against the finalized
// block. A transaction with no receipt is not mined, or was reorged away.
func (self *x402ChainReader) baseState(ctx context.Context, transaction string) (x402ChainState, error) {
	client, err := self.client(X402NetworkBase)
	if err != nil {
		return "", err
	}
	if !self.baseChainChecked {
		var chainId string
		if err := client.call(ctx, "eth_chainId", []any{}, &chainId); err != nil {
			return "", err
		}
		if !strings.EqualFold(chainId, x402BaseChainIdHex) {
			return "", fmt.Errorf("the base chain source serves chain %s, not Base mainnet", chainId)
		}
		self.baseChainChecked = true
	}
	var receipt *ethereumTxReceipt
	if err := client.call(ctx, "eth_getTransactionReceipt", []any{transaction}, &receipt); err != nil {
		return "", err
	}
	if receipt == nil {
		return x402ChainStateNotFound, nil
	}
	blockNumber, err := cryptoHexUint64(receipt.BlockNumber)
	if err != nil {
		return "", fmt.Errorf("eth_getTransactionReceipt: block number: %w", err)
	}
	if !self.baseFinalizedRead {
		var finalizedBlock ethereumBlock
		if err := client.call(ctx, "eth_getBlockByNumber", []any{"finalized", false}, &finalizedBlock); err != nil {
			return "", err
		}
		finalized, err := cryptoHexUint64(finalizedBlock.Number)
		if err != nil {
			return "", fmt.Errorf("eth_getBlockByNumber: finalized block: %w", err)
		}
		self.baseFinalized = finalized
		self.baseFinalizedRead = true
	}
	if self.baseFinalized < blockNumber {
		return x402ChainStatePending, nil
	}
	switch strings.ToLower(receipt.Status) {
	case "0x1":
		return x402ChainStateConfirmed, nil
	case "0x0":
		return x402ChainStateFailed, nil
	}
	return "", fmt.Errorf("eth_getTransactionReceipt: unknown status %q", receipt.Status)
}

// getSignatureStatuses' answer, the fields read.
type x402SolanaSignatureStatuses struct {
	Value []*struct {
		Err                any     `json:"err"`
		ConfirmationStatus *string `json:"confirmationStatus"`
	} `json:"value"`
}

// A Solana transaction's state: its signature's status over the full history.
func (self *x402ChainReader) solanaState(ctx context.Context, transaction string) (x402ChainState, error) {
	client, err := self.client(X402NetworkSolana)
	if err != nil {
		return "", err
	}
	var statuses x402SolanaSignatureStatuses
	if err := client.call(
		ctx,
		"getSignatureStatuses",
		[]any{
			[]string{transaction},
			map[string]any{"searchTransactionHistory": true},
		},
		&statuses,
	); err != nil {
		return "", err
	}
	if len(statuses.Value) != 1 {
		return "", fmt.Errorf("getSignatureStatuses answered %d statuses for one signature", len(statuses.Value))
	}
	status := statuses.Value[0]
	if status == nil {
		return x402ChainStateNotFound, nil
	}
	if status.ConfirmationStatus == nil || *status.ConfirmationStatus != "finalized" {
		return x402ChainStatePending, nil
	}
	if status.Err != nil {
		return x402ChainStateFailed, nil
	}
	return x402ChainStateConfirmed, nil
}
