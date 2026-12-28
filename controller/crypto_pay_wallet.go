package controller

// The wallet daemons behind the crypto payment rail
// (mmm/ZCASH-CONTRACT.md §3.4, mmm/ZCASH.md §4.4).
//
// Each scanned coin has one daemon holding only a viewing key:
// monero-wallet-rpc restored view-only, and zecd watch-only from the unified
// full viewing key. Neither can spend. The server talks to them through one
// interface, so the scanner, the address refill and the reconcile legs are
// written once and tested against an in-memory fake.
//
// Only the taskworker calls a daemon. A client request never does: addresses
// come from the pre-derived pool, and status is read from Postgres.

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// cryptoWallet is one coin's view-only wallet daemon.
type cryptoWallet interface {
	// a fresh receive address for an invoice; label is the pool's own name
	// for it, never user data
	NewAddress(ctx context.Context, label string) (address string, index uint64, err error)
	// every incoming transfer (pool and confirmed) at or above minHeight, plus
	// the wallet's own height
	IncomingSince(ctx context.Context, minHeight uint64) (receipts []*cryptoWalletReceipt, walletHeight uint64, err error)
	// one transaction's incoming outputs, for re-verification; found = false
	// when the wallet no longer has it
	Transaction(ctx context.Context, txId string) (receipts []*cryptoWalletReceipt, found bool, err error)
	// the wallet's height, the node's height and the network's best known
	// height, for the lag check
	Heights(ctx context.Context) (walletHeight uint64, nodeHeight uint64, networkHeight uint64, err error)
}

// cryptoWalletReceipt is what the daemon reports one transaction paid one of
// the wallet's addresses: every output of the transaction to that address,
// summed (monero-wallet-rpc already sums them per subaddress; zecd lists each
// output, and the client sums them per diversifier index).
type cryptoWalletReceipt struct {
	TxId string
	// xmr: "<major>.<minor>" (the subaddress); zec: the diversifier index, or
	// "t:<vout>" for a transparent output
	OutputKey string
	// the address as the daemon reports it (zecd: the single receiver that
	// was paid, not necessarily the unified address handed out)
	Address string
	// the index that identifies the address in the wallet: the Monero
	// subaddress minor index in account 0, the Zcash diversifier index. nil
	// when the payment reached no address of ours that an index names (another
	// Monero account, a transparent output)
	AddressIndex *uint64
	AmountAtomic uint64
	// 0 while in the mempool
	BlockHeight   uint64
	Confirmations uint64
	// nonzero: the output is time-locked, and never counted
	UnlockTime uint64
	// the daemon flagged the transaction as a double spend
	DoubleSpend bool
	// zec: the pool the output landed in (orchard, sapling, transparent);
	// "" for xmr
	Pool string
	// the block's time, or when the daemon first saw a mempool transfer
	Timestamp time.Time
	// the payment's senders, for sanctions screening (mmm/BTCPAY.md §17.3):
	// a Bitcoin payment's input addresses, an ETH transfer's sender and its
	// transaction's origin, a SOL transfer's source, a TAO transfer's origin.
	// "" is a sender the chain does not name (an input without an address),
	// which cannot be screened. nil for Monero and Zcash, which are shielded.
	Senders []string
	// set by a reader that holds this payment for an operator whatever it
	// pays (a TAO transfer of a shape the rail does not credit,
	// model.CryptoReviewReasonTransferShape): a new receipt is recorded in
	// review with this reason
	ReviewReason string
}

// A per-address coin's chain reader (ETH through Alchemy, SOL through
// Helius): no daemon of ours knows every invoice address, so the scanner
// names the addresses in play to read before each scan, and IncomingSince
// and Transaction report only transfers to addresses the pool holds; the
// scan's sweep reads every other issued address (cryptoWalletSweeper,
// crypto_pay_sweep.go). Bitcoin and TAO are not ones: their readers read
// every block and look every issued address up themselves
// (crypto_pay_bitcoin.go, crypto_pay_bittensor.go).
type cryptoWalletWatched interface {
	SetWatched(addresses []*model.CryptoPaymentWatchedAddress)
}

// cryptoWalletChain is a block reader that keeps the chain it read with the
// coin's cursor (Bitcoin's block scanner): a complete scan writes it with the
// cursor in one write (model.SetCryptoScanCursorChainSuccessInConn), so the
// next scan, on whichever taskworker it runs, finds the fork point of a reorg
// from it. nil: nothing to keep.
type cryptoWalletChain interface {
	ScanChain() *model.CryptoScanChain
}

// cryptoWalletKeepsCredits is a reader whose credited payments stand whatever
// the chain does after (Bitcoin, mmm/BTCPAY.md §16.7: no credit is taken back
// over a reorg). The reconciler reports a credited payment such a reader no
// longer finds to an operator once, marks its receipt orphaned, and ends
// nothing.
type cryptoWalletKeepsCredits interface {
	KeepsCredits() bool
}

// cryptoWalletNamedAddress is a coin whose addresses are made for one invoice
// each: a Coinbase deposit address, created with the id of the invoice it
// will serve as its name (mmm/BTCPAY.md §17.2). The refill reserves the id.
type cryptoWalletNamedAddress interface {
	NewNamedAddress(ctx context.Context, name string) (address string, index uint64, err error)
}

// cryptoWalletIrreversible is a reader that reports only final transactions
// (TAO's finalized blocks, SOL's finalized commitment): what it reported once
// never leaves the chain, so the scanner and the reconciler never take a
// receipt it stopped reporting as gone.
type cryptoWalletIrreversible interface {
	Irreversible() bool
}

// cryptoWalletRegistrar is a coin whose new addresses are registered with
// its provider's webhook, a fast path only (ETH's Alchemy Address Activity).
// A failed registration never keeps an address from the pool: polling is the
// source of truth.
type cryptoWalletRegistrar interface {
	RegisterAddresses(ctx context.Context, addresses []string) error
}

// Zcash pools as the receipts name them.
const (
	cryptoZcashPoolOrchard     = "orchard"
	cryptoZcashPoolSapling     = "sapling"
	cryptoZcashPoolTransparent = "transparent"
)

// cryptoWalletFor is the daemon client for a coin. Replaceable only by tests,
// which run the scanner, the refill and the reconcile legs against a fake.
var cryptoWalletFor = func(asset string, settings *cryptoWalletSettings, assetConfig *CryptoPayAssetConfig) (cryptoWallet, error) {
	switch asset {
	case model.CryptoAssetXmr:
		return newMoneroWallet(settings, assetConfig), nil
	case model.CryptoAssetZec:
		return newZcashWallet(settings, assetConfig), nil
	case model.CryptoAssetBtc:
		return newBitcoinWallet(settings, assetConfig), nil
	case model.CryptoAssetEth:
		return newEthereumWallet(settings, assetConfig), nil
	case model.CryptoAssetSol:
		return newSolanaNativeWallet(settings, assetConfig), nil
	case model.CryptoAssetTao:
		return newBittensorWallet(settings, assetConfig), nil
	}
	return nil, fmt.Errorf("%s has no wallet daemon", asset)
}

// cryptoWalletForAsset builds the coin's daemon client from the vault.
func cryptoWalletForAsset(config *CryptoPayConfig, asset string) (cryptoWallet, *cryptoWalletSettings, error) {
	assetConfig := config.Asset(asset)
	if assetConfig == nil {
		return nil, nil, fmt.Errorf("%s is not configured", asset)
	}
	settings, err := cryptoWalletSettingsFunc(asset)
	if err != nil {
		return nil, nil, err
	}
	wallet, err := cryptoWalletFor(asset, settings, assetConfig)
	if err != nil {
		return nil, nil, err
	}
	return wallet, settings, nil
}

// ----- JSON-RPC over HTTP, with digest (monero-wallet-rpc) or basic (zecd,
// zebrad) authentication -----
//
// Every scan, refill and reconcile run builds its own clients and drops them
// when it is done. A relay may stand between the server and a daemon: it
// closes a connection that sat idle past its own timeout, and the client does
// not always see that happen. The daemon behind it admits only so many
// connections, and every relayed connection counts against that limit
// (monero-wallet-rpc admits 25 from one address by default). So a client
// closes a kept-alive connection once it has been idle for IdleTimeout, which
// is shorter than any relay's timeout: no call goes out on a connection the
// relay closed, and a dropped client's connection is freed soon after its last
// call. When the kept-alive connection a read went out on turns out to be gone
// anyway, the read is sent again on a new connection (CryptoRpcSettings).
//
// A call that failed on the way, rather than in the daemon's answer, says so by
// its error: a cryptoRpcTransportError when its transport failed, a
// cryptoRpcStatusError when an HTTP status came back instead of a JSON-RPC
// answer. The payment reconciliation sends a read (cryptoRpcReadMethods) that
// failed either way, the status a 5xx, once more after a short wait
// (cryptoRpcTransientRead, payment_reconcile_retry.go). Nothing sends a call
// that may change the daemon twice: whatever its error, it is never transient.

// CryptoRpcSettings tunes cryptoRpcClient, the JSON-RPC client of the wallet
// daemons, their nodes and the chain readers.
type CryptoRpcSettings struct {
	// A call is abandoned after this long, its digest challenge and any resend
	// included. 60 s: the daemons answer slowly while they refresh
	// (monero-wallet-rpc serves one request at a time). Non-positive: only the
	// caller's context bounds a call.
	CallTimeout time.Duration
	// A new connection's TCP connect is abandoned after this long; the
	// server's HTTP default. Non-positive: only the system's own limit applies.
	ConnectTimeout time.Duration
	// A TLS handshake (the hosted chain readers) is abandoned after this long;
	// the server's HTTP default. Non-positive: no limit.
	TlsHandshakeTimeout time.Duration
	// A kept-alive connection idle this long is closed, not reused. 30 s: under
	// the idle timeout of any relay in front of a daemon (a TCP relay's is
	// often minutes, nginx's HTTP keep-alive is 75 s, and load balancers
	// commonly use 60 s). Non-positive: an idle connection stays open until the
	// far end closes it.
	IdleTimeout time.Duration
	// How many more times a read (cryptoRpcReadMethods) is sent, each time on a
	// new connection, when the kept-alive connection it went out on was gone:
	// closed or reset before any of the answer came back. 1: one new connection
	// replaces the one that was lost while idle. A call that may change the
	// daemon is always sent once. Non-positive: every call is sent once.
	RetryCount int
	// A daemon's answer is read up to this many bytes, and a longer one fails
	// the call. This bounds what a broken endpoint can make the taskworker
	// hold. Non-positive: no limit.
	MaxResponseBytes int
}

// A new instance on every call.
func DefaultCryptoRpcSettings() *CryptoRpcSettings {
	return &CryptoRpcSettings{
		CallTimeout:         60 * time.Second,
		ConnectTimeout:      server.DefaultHttpConnectTimeout,
		TlsHandshakeTimeout: server.DefaultHttpTlsTimeout,
		IdleTimeout:         30 * time.Second,
		RetryCount:          1,
		MaxResponseBytes:    64 * 1024 * 1024,
	}
}

// The clients' settings. Replaceable only by tests.
var cryptoRpcSettingsFunc = DefaultCryptoRpcSettings

// The JSON-RPC methods that only read. A call to one of them is sent again when
// the kept-alive connection it went out on was gone
// (CryptoRpcSettings.RetryCount), and the payment reconciliation sends one that
// failed on the way once more (cryptoRpcTransientRead). Any other method may
// change the daemon, and a request that went out may have been acted on before
// its answer was lost, so it is sent once: create_address and store
// (monero-wallet-rpc), set_subaddress_lookahead, and z_getaddressforaccount
// (zecd takes a new diversifier when no index is given).
var cryptoRpcReadMethods = map[string]bool{
	// monero-wallet-rpc
	"get_address":          true,
	"get_address_index":    true,
	"get_balance":          true,
	"get_height":           true,
	"get_transfer_by_txid": true,
	"get_transfers":        true,
	// monerod
	"get_info": true,
	// zecd, zebrad, and Bitcoin's JSON-RPC (Alchemy)
	"getbalance":         true,
	"getblock":           true,
	"getblockchaininfo":  true,
	"getblockcount":      true,
	"getblockhash":       true,
	"getrawtransaction":  true,
	"gettransaction":     true,
	"listtransactions":   true,
	"listunspent":        true,
	"z_listtransactions": true,
	// Ethereum and Base (Alchemy)
	"alchemy_getAssetTransfers": true,
	"eth_chainId":               true,
	"eth_getBlockByNumber":      true,
	"eth_getTransactionReceipt": true,
	// Solana (Helius)
	"getBlockTime":            true,
	"getGenesisHash":          true,
	"getSignatureStatuses":    true,
	"getSignaturesForAddress": true,
	"getSlot":                 true,
	"getTokenAccountsByOwner": true,
	"getTransaction":          true,
}

type cryptoRpcAuth int

const (
	cryptoRpcAuthBasic cryptoRpcAuth = iota
	cryptoRpcAuthDigest
	// a provider whose url carries its key (Alchemy, Helius): no
	// Authorization header
	cryptoRpcAuthNone
)

// cryptoRpcError is an error the daemon answered (not a transport failure).
type cryptoRpcError struct {
	Method  string
	Code    int
	Message string
	// the HTTP status it came with
	StatusCode int
	// how long the answer's Retry-After asks to wait, zero without one
	RetryAfter time.Duration
	// why the call was refused, for a 429 (cryptoRpcRefusalReason): our own
	// words, which its text has in place of the message
	reason string
}

// The call and the code, and why a 429 refused it, in our own words. The message
// can quote what the call asked for, a payer's address or transaction, so it is
// in no log (payment_refusal.go).
func (self *cryptoRpcError) Error() string {
	if self.StatusCode == http.StatusTooManyRequests {
		return fmt.Sprintf("%s: rpc error %d (http status %d: %s)", self.Method, self.Code, self.StatusCode, self.reason)
	}
	return fmt.Sprintf("%s: rpc error %d", self.Method, self.Code)
}

// cryptoRpcConnectionLostError is a request whose kept-alive connection was
// gone. The request went out on a connection reused from an earlier call, and
// the connection closed or reset before any of the answer came back: a relay
// or the daemon closed it while it sat idle, and the client did not see it.
// The daemon may still have acted on the request.
type cryptoRpcConnectionLostError struct {
	err error
}

func (self *cryptoRpcConnectionLostError) Error() string {
	return self.err.Error()
}

func (self *cryptoRpcConnectionLostError) Unwrap() error {
	return self.err
}

// A call whose transport failed: its connection could not be made, closed or
// reset, or the call timed out, before the whole answer came back, after any
// resend on a new connection (CryptoRpcSettings.RetryCount). The daemon may
// have acted on the request.
type cryptoRpcTransportError struct {
	// the call's JSON-RPC method
	Method string
	err    error
}

func (self *cryptoRpcTransportError) Error() string {
	return fmt.Sprintf("%s: transport: %s", self.Method, self.err)
}

func (self *cryptoRpcTransportError) Unwrap() error {
	return self.err
}

// An HTTP status other than 200 that came back instead of a JSON-RPC answer,
// from the daemon or from a relay or provider in front of it: a 503 queue-full
// text, a 502 from a relay, an html 404, a rate limit. A JSON-RPC error
// answered with an error status (zecd answers its rpc errors with 400, 404 or
// 500) is a cryptoRpcError, not this.
type cryptoRpcStatusError struct {
	// the call's JSON-RPC method
	Method     string
	StatusCode int
	// how long the answer's Retry-After asks to wait, zero without one
	RetryAfter time.Duration
	// the body was no JSON-RPC envelope at all
	undecodable bool
	// why the call was refused, for a 4xx (cryptoRpcRefusalReason): our own
	// words, never the body's
	reason string
}

func (self *cryptoRpcStatusError) Error() string {
	status := fmt.Sprintf("http status %d", self.StatusCode)
	if self.reason != "" {
		status = fmt.Sprintf("%s: %s", status, self.reason)
	}
	if self.undecodable {
		return fmt.Sprintf("%s: undecodable answer (%s)", self.Method, status)
	}
	return fmt.Sprintf("%s: %s", self.Method, status)
}

// Whether err is a read (cryptoRpcReadMethods) that failed on the way rather
// than in the daemon's answer: its transport failed, or a 5xx came back instead
// of a JSON-RPC answer. Sending it again changes nothing on the daemon, and may
// succeed. A call that may change the daemon is never one, however it failed;
// nor is a JSON-RPC error, a 4xx (a rate limit, a refused key), or a 200 that
// does not decode.
func cryptoRpcTransientRead(err error) bool {
	var transportErr *cryptoRpcTransportError
	if errors.As(err, &transportErr) {
		return cryptoRpcReadMethods[transportErr.Method]
	}
	var statusErr *cryptoRpcStatusError
	if errors.As(err, &statusErr) {
		return cryptoRpcReadMethods[statusErr.Method] &&
			http.StatusInternalServerError <= statusErr.StatusCode && statusErr.StatusCode <= 599
	}
	return false
}

// cryptoRpcClient calls one daemon. It never logs or returns the credentials
// or the url: errors name the method and the status only.
type cryptoRpcClient struct {
	url      string
	user     string
	password string
	auth     cryptoRpcAuth
	// "2.0" for monero-wallet-rpc and monerod, "1.0" for the bitcoind dialect
	// (zecd, zebrad)
	jsonRpcVersion string
	settings       *CryptoRpcSettings
	httpClient     *http.Client

	digestLock sync.Mutex
	digest     *cryptoDigestChallenge
	digestNc   int
}

func newCryptoRpcClient(rpcUrl string, user string, password string, auth cryptoRpcAuth, jsonRpcVersion string, settings *CryptoRpcSettings) *cryptoRpcClient {
	transport := &http.Transport{
		DialContext:         server.NewDialer(max(0, settings.ConnectTimeout)).DialContext,
		TLSHandshakeTimeout: max(0, settings.TlsHandshakeTimeout),
		IdleConnTimeout:     max(0, settings.IdleTimeout),
	}
	if auth == cryptoRpcAuthDigest {
		// monero-wallet-rpc keeps the digest nonce and its counter per TCP
		// connection, and serves one request at a time anyway: one pinned
		// keep-alive connection keeps the challenge valid between calls
		transport.MaxConnsPerHost = 1
		transport.MaxIdleConnsPerHost = 1
	}
	return &cryptoRpcClient{
		url:            rpcUrl,
		user:           user,
		password:       password,
		auth:           auth,
		jsonRpcVersion: jsonRpcVersion,
		settings:       settings,
		// the call's timeout bounds every request it makes
		httpClient: &http.Client{Transport: transport},
	}
}

type cryptoRpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// call makes one JSON-RPC call and decodes its result into result (nil to
// ignore it). A read whose kept-alive connection was gone is sent again, up
// to RetryCount times, each time on a new connection. Any other call is sent
// once. A failed transport is a *cryptoRpcTransportError, and an HTTP status
// in place of a JSON-RPC answer a *cryptoRpcStatusError.
func (self *cryptoRpcClient) call(ctx context.Context, method string, params any, result any) error {
	if 0 < self.settings.CallTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, self.settings.CallTimeout)
		defer cancel()
	}
	request := map[string]any{
		"jsonrpc": self.jsonRpcVersion,
		"id":      "0",
		"method":  method,
	}
	if params != nil {
		request["params"] = params
	}
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}

	response, err := self.post(ctx, method, body)
	for retry := 0; err != nil && retry < self.settings.RetryCount && cryptoRpcReadMethods[method]; retry += 1 {
		var lost *cryptoRpcConnectionLostError
		if !errors.As(err, &lost) || ctx.Err() != nil {
			break
		}
		if glog.V(1) {
			glog.Infof("[cryptopay]%s (its kept-alive connection was gone); sending it again on a new one\n", err)
		}
		// the new connection has no digest challenge yet
		self.clearDigestChallenge()
		response, err = self.post(ctx, method, body)
	}
	if err != nil {
		// a failed transport names its method already
		var transportErr *cryptoRpcTransportError
		if errors.As(err, &transportErr) {
			return transportErr
		}
		return fmt.Errorf("%s: %w", method, err)
	}
	// monero-wallet-rpc answers an rpc error with a 200; zecd with a 400, 404
	// or 500, and the same json envelope in the body. Anything that does not
	// decode as an envelope (a 503 queue-full text, an html 404) is the status.
	var rpcResponse cryptoRpcResponse
	statusError := func(undecodable bool) *cryptoRpcStatusError {
		statusErr := &cryptoRpcStatusError{
			Method:      method,
			StatusCode:  response.status,
			RetryAfter:  response.retryAfter,
			undecodable: undecodable,
		}
		if http.StatusBadRequest <= response.status && response.status < http.StatusInternalServerError {
			statusErr.reason = cryptoRpcRefusalReason(response.body)
		}
		return statusErr
	}
	decoder := json.NewDecoder(bytes.NewReader(response.body))
	decoder.UseNumber()
	if err := decoder.Decode(&rpcResponse); err != nil {
		if response.status != http.StatusOK {
			return statusError(true)
		}
		return fmt.Errorf("%s: undecodable answer (http status %d)", method, response.status)
	}
	if rpcResponse.Error != nil {
		rpcErr := &cryptoRpcError{
			Method:     method,
			Code:       rpcResponse.Error.Code,
			Message:    rpcResponse.Error.Message,
			StatusCode: response.status,
			RetryAfter: response.retryAfter,
		}
		if response.status == http.StatusTooManyRequests {
			rpcErr.reason = cryptoRpcRefusalReason(response.body)
		}
		return rpcErr
	}
	if response.status != http.StatusOK {
		return statusError(false)
	}
	if result == nil {
		return nil
	}
	resultDecoder := json.NewDecoder(bytes.NewReader(rpcResponse.Result))
	// amounts and indices stay exact: a json.Number field decodes as text
	resultDecoder.UseNumber()
	if err := resultDecoder.Decode(result); err != nil {
		return fmt.Errorf("%s: undecodable result: %w", method, err)
	}
	return nil
}

type cryptoRpcHttpResponse struct {
	status int
	body   []byte
	// how long its Retry-After asks to wait, zero without one
	retryAfter time.Duration
}

// Sends one call's request, answering a digest challenge when one comes back.
// method names the call in a failed transport's error.
func (self *cryptoRpcClient) post(ctx context.Context, method string, body []byte) (*cryptoRpcHttpResponse, error) {
	switch self.auth {
	case cryptoRpcAuthDigest:
		// with the challenge in hand, one round trip; a stale or missing one
		// costs a second
		if authorization, ok := self.digestAuthorization(http.MethodPost); ok {
			response, challenge, err := self.postOnce(ctx, method, body, authorization)
			if err != nil {
				return nil, err
			}
			if challenge == "" {
				return response, nil
			}
			self.setDigestChallenge(challenge)
		} else {
			response, challenge, err := self.postOnce(ctx, method, body, "")
			if err != nil {
				return nil, err
			}
			if challenge == "" {
				return response, nil
			}
			self.setDigestChallenge(challenge)
		}
		authorization, ok := self.digestAuthorization(http.MethodPost)
		if !ok {
			return nil, errors.New("unusable digest challenge")
		}
		response, challenge, err := self.postOnce(ctx, method, body, authorization)
		if err != nil {
			return nil, err
		}
		if challenge != "" {
			return nil, errors.New("digest authentication refused")
		}
		return response, nil
	case cryptoRpcAuthNone:
		response, challenge, err := self.postOnce(ctx, method, body, "")
		if err != nil {
			return nil, err
		}
		if challenge != "" {
			return nil, errors.New("the provider refused the key")
		}
		return response, nil
	default:
		response, challenge, err := self.postOnce(ctx, method, body, "Basic "+basicAuthValue(self.user, self.password))
		if err != nil {
			return nil, err
		}
		if challenge != "" {
			return nil, errors.New("basic authentication refused")
		}
		return response, nil
	}
}

// postOnce sends the request with the authorization given. challenge is the
// WWW-Authenticate value of a 401, "" otherwise. A failed transport is a
// *cryptoRpcTransportError naming method, and one whose kept-alive connection
// was gone is that inside a *cryptoRpcConnectionLostError.
func (self *cryptoRpcClient) postOnce(ctx context.Context, method string, body []byte, authorization string) (*cryptoRpcHttpResponse, string, error) {
	// whether the request went out on a reused connection, and whether any of
	// the answer came back; set by the transport's goroutines
	var reused atomic.Bool
	var answered atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			reused.Store(info.Reused)
		},
		GotFirstResponseByte: func() {
			answered.Store(true)
		},
	}
	request, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, self.url, bytes.NewReader(body))
	if err != nil {
		return nil, "", errors.New("invalid rpc url")
	}
	request.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		request.Header.Set("Authorization", authorization)
	}
	response, err := self.httpClient.Do(request)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			// the url can carry credentials; report only what failed
			err = urlErr.Err
		}
		// the connection went away under the request: closed (EOF) or reset by
		// the far end, or found broken when written. A timeout, a cancellation
		// or a refused dial is not that. net/http's error for a kept-alive
		// connection the server closed just as the request went out is not
		// exported, so it is matched by its text
		closed := errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
			err.Error() == "http: server closed idle connection"
		transportErr := &cryptoRpcTransportError{Method: method, err: err}
		if closed && reused.Load() && !answered.Load() {
			return nil, "", &cryptoRpcConnectionLostError{err: transportErr}
		}
		return nil, "", transportErr
	}
	defer response.Body.Close()
	var responseReader io.Reader = response.Body
	if 0 < self.settings.MaxResponseBytes {
		responseReader = io.LimitReader(response.Body, int64(self.settings.MaxResponseBytes)+1)
	}
	responseBody, err := io.ReadAll(responseReader)
	if err != nil {
		return nil, "", &cryptoRpcTransportError{Method: method, err: err}
	}
	if 0 < self.settings.MaxResponseBytes && self.settings.MaxResponseBytes < len(responseBody) {
		return nil, "", errors.New("answer too large")
	}
	if response.StatusCode == http.StatusUnauthorized {
		// monero-wallet-rpc offers two challenges, MD5 and MD5-sess; this
		// client answers the MD5 one
		challenges := response.Header.Values("WWW-Authenticate")
		challenge := "unauthorized"
		for _, candidate := range challenges {
			if _, ok := parseCryptoDigestChallenge(candidate); ok {
				challenge = candidate
				break
			}
		}
		if challenge == "unauthorized" && 0 < len(challenges) {
			challenge = challenges[0]
		}
		return nil, challenge, nil
	}
	return &cryptoRpcHttpResponse{
		status:     response.StatusCode,
		body:       responseBody,
		retryAfter: cryptoRpcRetryAfter(response.Header.Get("Retry-After"), time.Now()),
	}, "", nil
}

func basicAuthValue(user string, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
}

// ----- HTTP digest (RFC 7616, MD5, qop=auth), as monero-wallet-rpc speaks it -----

type cryptoDigestChallenge struct {
	realm     string
	nonce     string
	opaque    string
	qop       string
	algorithm string
}

// parseCryptoDigestChallenge reads a `Digest k="v", ...` challenge. ok =
// false for anything that is not a usable MD5 digest challenge.
func parseCryptoDigestChallenge(header string) (*cryptoDigestChallenge, bool) {
	header = strings.TrimSpace(header)
	if len(header) < 7 || !strings.EqualFold(header[:7], "digest ") {
		return nil, false
	}
	challenge := &cryptoDigestChallenge{}
	for _, part := range splitCryptoDigestParams(header[7:]) {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.Trim(strings.TrimSpace(value), `"`)
		switch key {
		case "realm":
			challenge.realm = value
		case "nonce":
			challenge.nonce = value
		case "opaque":
			challenge.opaque = value
		case "qop":
			// offered as a list; this client speaks auth
			for _, qop := range strings.Split(value, ",") {
				if strings.TrimSpace(qop) == "auth" {
					challenge.qop = "auth"
				}
			}
		case "algorithm":
			challenge.algorithm = value
		}
	}
	if challenge.nonce == "" {
		return nil, false
	}
	if challenge.algorithm != "" && !strings.EqualFold(challenge.algorithm, "MD5") {
		return nil, false
	}
	return challenge, true
}

// splitCryptoDigestParams splits on commas outside quotes.
func splitCryptoDigestParams(s string) []string {
	parts := []string{}
	quoted := false
	start := 0
	for i, r := range s {
		switch r {
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

func (self *cryptoRpcClient) setDigestChallenge(header string) {
	self.digestLock.Lock()
	defer self.digestLock.Unlock()
	if challenge, ok := parseCryptoDigestChallenge(header); ok {
		self.digest = challenge
		self.digestNc = 0
	} else {
		self.digest = nil
	}
}

// clearDigestChallenge forgets the challenge. A new connection has none
// (monero-wallet-rpc keeps it per connection), so its first request asks for
// one rather than answering another connection's.
func (self *cryptoRpcClient) clearDigestChallenge() {
	self.digestLock.Lock()
	defer self.digestLock.Unlock()
	self.digest = nil
	self.digestNc = 0
}

// digestAuthorization is the Authorization value for the next request under
// the current challenge, or ok = false without one.
func (self *cryptoRpcClient) digestAuthorization(method string) (string, bool) {
	self.digestLock.Lock()
	defer self.digestLock.Unlock()
	if self.digest == nil {
		return "", false
	}
	self.digestNc += 1
	requestUrl, err := url.Parse(self.url)
	if err != nil {
		return "", false
	}
	uri := requestUrl.RequestURI()
	return cryptoDigestAuthorization(self.digest, self.user, self.password, method, uri, self.digestNc, cryptoDigestCnonce()), true
}

// cryptoDigestAuthorization computes one digest Authorization value.
func cryptoDigestAuthorization(challenge *cryptoDigestChallenge, user string, password string, method string, uri string, nc int, cnonce string) string {
	ha1 := md5Hex(user + ":" + challenge.realm + ":" + password)
	ha2 := md5Hex(method + ":" + uri)
	ncText := fmt.Sprintf("%08x", nc)
	var response string
	if challenge.qop == "auth" {
		response = md5Hex(ha1 + ":" + challenge.nonce + ":" + ncText + ":" + cnonce + ":auth:" + ha2)
	} else {
		response = md5Hex(ha1 + ":" + challenge.nonce + ":" + ha2)
	}
	parts := []string{
		fmt.Sprintf(`username="%s"`, user),
		fmt.Sprintf(`realm="%s"`, challenge.realm),
		fmt.Sprintf(`nonce="%s"`, challenge.nonce),
		fmt.Sprintf(`uri="%s"`, uri),
		`algorithm=MD5`,
		fmt.Sprintf(`response="%s"`, response),
	}
	if challenge.qop == "auth" {
		parts = append(parts, `qop=auth`, fmt.Sprintf(`nc=%s`, ncText), fmt.Sprintf(`cnonce="%s"`, cnonce))
	}
	if challenge.opaque != "" {
		parts = append(parts, fmt.Sprintf(`opaque="%s"`, challenge.opaque))
	}
	return "Digest " + strings.Join(parts, ", ")
}

func md5Hex(value string) string {
	sum := md5.Sum([]byte(value))
	return hex.EncodeToString(sum[:])
}

func cryptoDigestCnonce() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
