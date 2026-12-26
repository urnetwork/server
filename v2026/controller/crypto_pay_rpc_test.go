package controller

// The daemon client's connections (crypto_pay_wallet.go), against a local
// JSON-RPC daemon behind a fake relay. A relay in front of a wallet daemon
// closes a connection that sat idle past its own timeout, and the client may
// not see it go; and the daemon behind the relay admits only so many
// connections, which every relayed connection shares. Each test builds its
// wallets as the scanner, the refill and the reconcile do
// (cryptoWalletForAsset). Hermetic: 127.0.0.1 listeners and synthetic
// credentials only.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/model"
)

const fakeRelayedUser = "synthetic-user"
const fakeRelayedPassword = "synthetic-password"

// fakeRelayDrop is what the relay does with the next request on a connection.
type fakeRelayDrop int

const (
	fakeRelayPass fakeRelayDrop = iota
	// the relay closed the connection while it sat idle, and the client did
	// not see it: the request goes nowhere, and the connection closes (EOF)
	fakeRelayLostClose
	// the same, and the connection resets, as a host that no longer knows the
	// connection answers
	fakeRelayLostReset
	// the request reaches the daemon, which acts on it; the answer is lost
	// with the connection
	fakeRelayLostAnswer
)

// fakeRelayedDaemon is a JSON-RPC wallet daemon as the client reaches it
// through a TCP relay:
//   - digest auth with the nonce and its counter kept per TCP connection, as
//     monero-wallet-rpc does: a request authorized under a nonce its
//     connection was never given is challenged again. Or basic auth, as zecd;
//   - with maxConns, the daemon admits that many open connections and closes
//     any other one unanswered as soon as it is accepted (monero-wallet-rpc's
//     cap per address, which every relayed connection shares);
//   - dropOpen makes the relay drop every open connection without a word to
//     the client;
//   - failNext makes the relay fail a method's next requests, each on its own
//     connection whether new or kept alive: unanswered, or with an HTTP status.
type fakeRelayedDaemon struct {
	t        testing.TB
	auth     cryptoRpcAuth
	answers  map[string]string
	maxConns int
	server   *httptest.Server
	// signalled, coalesced, whenever a connection closes
	closed chan struct{}

	stateLock sync.Mutex
	open      map[*fakeRelayedConn]bool
	accepted  int
	refused   int
	calls     map[string]int
	// method -> how the relay fails its next requests, in order
	failures map[string][]fakeRelayedFailure
	// method -> its requests the relay failed (failNext)
	failed map[string]int
	// requests that went out on a dropped connection
	lost int
	// digest: requests authorized under a nonce their connection was never
	// given
	foreignNonces int
	nonces        int
}

type fakeRelayedConnKey struct{}

func newFakeRelayedDaemon(t testing.TB, auth cryptoRpcAuth, maxConns int, answers map[string]string) *fakeRelayedDaemon {
	daemon := &fakeRelayedDaemon{
		t:        t,
		auth:     auth,
		answers:  answers,
		maxConns: maxConns,
		closed:   make(chan struct{}, 1),
		open:     map[*fakeRelayedConn]bool{},
		calls:    map[string]int{},
		failures: map[string][]fakeRelayedFailure{},
		failed:   map[string]int{},
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(daemon.serve))
	server.Listener = &fakeRelayedListener{Listener: server.Listener, daemon: daemon}
	server.Config.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
		return context.WithValue(ctx, fakeRelayedConnKey{}, conn)
	}
	server.Start()
	t.Cleanup(server.Close)
	daemon.server = server
	return daemon
}

// fakeRelayedListener admits connections up to the daemon's cap.
type fakeRelayedListener struct {
	net.Listener
	daemon *fakeRelayedDaemon
}

func (self *fakeRelayedListener) Accept() (net.Conn, error) {
	for {
		conn, err := self.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if admitted := self.daemon.admit(conn); admitted != nil {
			return admitted, nil
		}
	}
}

// fakeRelayedConn is one admitted connection and its digest state.
type fakeRelayedConn struct {
	net.Conn
	daemon    *fakeRelayedDaemon
	closeOnce sync.Once
	// guarded by the daemon's stateLock
	nonce string
	nc    int64
	drop  fakeRelayDrop
}

func (self *fakeRelayedConn) Close() error {
	err := self.Conn.Close()
	self.closeOnce.Do(func() {
		self.daemon.stateLock.Lock()
		delete(self.daemon.open, self)
		self.daemon.stateLock.Unlock()
		select {
		case self.daemon.closed <- struct{}{}:
		default:
		}
	})
	return err
}

func (self *fakeRelayedDaemon) admit(conn net.Conn) *fakeRelayedConn {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if 0 < self.maxConns && self.maxConns <= len(self.open) {
		// over the cap: closed unanswered as soon as it is accepted
		self.refused += 1
		conn.Close()
		return nil
	}
	admitted := &fakeRelayedConn{Conn: conn, daemon: self}
	self.open[admitted] = true
	self.accepted += 1
	return admitted
}

func (self *fakeRelayedDaemon) serve(w http.ResponseWriter, r *http.Request) {
	conn := r.Context().Value(fakeRelayedConnKey{}).(*fakeRelayedConn)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	var request struct {
		Method string `json:"method"`
	}
	json.Unmarshal(body, &request)
	self.stateLock.Lock()
	drop := conn.drop
	var failure *fakeRelayedFailure
	if failures := self.failures[request.Method]; 0 < len(failures) {
		failure = &failures[0]
		self.failures[request.Method] = failures[1:]
		self.failed[request.Method] += 1
	}
	self.stateLock.Unlock()
	if failure != nil {
		// the relay fails it before the daemon sees it
		if failure.status == 0 {
			self.lose(w, conn, failure.reset)
			return
		}
		answer := failure.body
		if answer == "" {
			answer = "synthetic relay failure"
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(failure.status)
		io.WriteString(w, answer)
		return
	}
	if drop == fakeRelayLostClose || drop == fakeRelayLostReset {
		self.lose(w, conn, drop == fakeRelayLostReset)
		return
	}
	if !self.authorize(w, r, conn) {
		return
	}
	self.stateLock.Lock()
	self.calls[request.Method] += 1
	answer, ok := self.answers[request.Method]
	self.stateLock.Unlock()
	if drop == fakeRelayLostAnswer {
		self.lose(w, conn, false)
		return
	}
	if !ok {
		answer = `{"id":"0","jsonrpc":"2.0","error":{"code":-32601,"message":"Method not found"}}`
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, answer)
}

// lose ends the connection without an answer, its request read: a close
// (the client reads EOF), or with reset an RST.
func (self *fakeRelayedDaemon) lose(w http.ResponseWriter, conn *fakeRelayedConn, reset bool) {
	self.stateLock.Lock()
	self.lost += 1
	self.stateLock.Unlock()
	hijacked, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		self.t.Errorf("hijack: %s", err)
		return
	}
	if reset {
		if tcpConn, ok := conn.Conn.(*net.TCPConn); ok {
			tcpConn.SetLinger(0)
		}
	}
	hijacked.Close()
}

// authorize checks the request's credentials, or answers a 401 with a
// challenge of the connection's own.
func (self *fakeRelayedDaemon) authorize(w http.ResponseWriter, r *http.Request, conn *fakeRelayedConn) bool {
	authorization := r.Header.Get("Authorization")
	if self.auth == cryptoRpcAuthBasic {
		if authorization == "Basic "+basicAuthValue(fakeRelayedUser, fakeRelayedPassword) {
			return true
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="jsonrpc"`)
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	params := map[string]string{}
	if strings.HasPrefix(authorization, "Digest ") {
		for _, part := range splitCryptoDigestParams(authorization[len("Digest "):]) {
			if key, value, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
				params[key] = strings.Trim(value, `"`)
			}
		}
	}
	self.stateLock.Lock()
	if nonce, ok := params["nonce"]; ok {
		if nonce == conn.nonce {
			nc, err := strconv.ParseInt(params["nc"], 16, 64)
			ha1 := md5Hex(fakeRelayedUser + ":monero-rpc:" + fakeRelayedPassword)
			ha2 := md5Hex(r.Method + ":" + params["uri"])
			want := md5Hex(ha1 + ":" + nonce + ":" + params["nc"] + ":" + params["cnonce"] + ":auth:" + ha2)
			if err == nil && nc == conn.nc+1 && params["response"] == want {
				conn.nc = nc
				self.stateLock.Unlock()
				return true
			}
		} else {
			self.foreignNonces += 1
		}
	}
	self.nonces += 1
	conn.nonce = fmt.Sprintf("synthetic-nonce-%d", self.nonces)
	conn.nc = 0
	challenge := fmt.Sprintf(`Digest qop="auth",algorithm=MD5,realm="monero-rpc",nonce="%s",stale=false`, conn.nonce)
	self.stateLock.Unlock()
	w.Header().Add("WWW-Authenticate", challenge)
	w.WriteHeader(http.StatusUnauthorized)
	return false
}

// dropOpen has the relay drop every open connection, unseen by the client,
// and returns how many it dropped.
func (self *fakeRelayedDaemon) dropOpen(drop fakeRelayDrop) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for conn := range self.open {
		conn.drop = drop
	}
	return len(self.open)
}

// How the relay fails one request (failNext): status 0 loses its connection
// unanswered, the client reading EOF (or with reset an RST); any other status
// is answered with body, a text when body is empty.
type fakeRelayedFailure struct {
	status int
	reset  bool
	body   string
}

// Has the relay fail the next requests of method, one failure each, in order.
func (self *fakeRelayedDaemon) failNext(method string, failures ...fakeRelayedFailure) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.failures[method] = append(self.failures[method], failures...)
}

// awaitOpen waits up to timeout until at most n connections are open, and
// returns how many are.
func (self *fakeRelayedDaemon) awaitOpen(n int, timeout time.Duration) int {
	deadline := time.After(timeout)
	for {
		self.stateLock.Lock()
		open := len(self.open)
		self.stateLock.Unlock()
		if open <= n {
			return open
		}
		select {
		case <-self.closed:
		case <-deadline:
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return len(self.open)
		}
	}
}

// fakeRelayedCounts is what the daemon saw.
type fakeRelayedCounts struct {
	accepted      int
	refused       int
	lost          int
	foreignNonces int
	calls         map[string]int
	// the requests the relay failed (failNext), by method
	failed map[string]int
}

func (self *fakeRelayedDaemon) counts() *fakeRelayedCounts {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	calls := map[string]int{}
	for method, count := range self.calls {
		calls[method] = count
	}
	failed := map[string]int{}
	for method, count := range self.failed {
		failed[method] = count
	}
	return &fakeRelayedCounts{
		accepted:      self.accepted,
		refused:       self.refused,
		lost:          self.lost,
		foreignNonces: self.foreignNonces,
		calls:         calls,
		failed:        failed,
	}
}

// The answers to the calls the tests make, in each daemon's dialect.
func fakeRelayedAnswers(asset string) map[string]string {
	if asset == model.CryptoAssetXmr {
		return map[string]string{
			// the block count: the wallet's top block is 2000
			"get_height":     `{"id":"0","jsonrpc":"2.0","result":{"height":2001}}`,
			"create_address": `{"id":"0","jsonrpc":"2.0","result":{"address":"8` + strings.Repeat("a", 94) + `","address_index":12}}`,
			"store":          `{"id":"0","jsonrpc":"2.0","result":{}}`,
			// no transfers: monero-wallet-rpc leaves the empty lists out
			"get_transfers": `{"id":"0","jsonrpc":"2.0","result":{}}`,
		}
	}
	return map[string]string{
		"getblockchaininfo":      `{"result":{"chain":"main","blocks":3000,"headers":3000},"error":null,"id":"0"}`,
		"z_getaddressforaccount": `{"result":{"account":0,"diversifier_index":7,"receiver_types":["sapling","orchard"],"address":"u1synthetic"},"error":null,"id":"0"}`,
		// no transactions
		"z_listtransactions": `{"result":[],"error":null,"id":"0"}`,
	}
}

// The wallet's height each coin's daemon answers.
var fakeRelayedWalletHeights = map[string]uint64{
	model.CryptoAssetXmr: 2000,
	model.CryptoAssetZec: 3000,
}

// cryptoRpcTestConfig points every coin's vault settings at the daemon and
// gives every client built rpcSettings, until the test ends. It returns a
// config with the wallet-daemon coins' default policy.
func cryptoRpcTestConfig(t testing.TB, daemon *fakeRelayedDaemon, rpcSettings *CryptoRpcSettings) *CryptoPayConfig {
	previousSettings := cryptoWalletSettingsFunc
	previousRpcSettings := cryptoRpcSettingsFunc
	cryptoWalletSettingsFunc = func(asset string) (*cryptoWalletSettings, error) {
		path := "/"
		if asset == model.CryptoAssetXmr {
			path = "/json_rpc"
		}
		return &cryptoWalletSettings{
			Asset:          asset,
			WalletRpcUrl:   daemon.server.URL + path,
			WalletRpcUser:  fakeRelayedUser,
			WalletRpcPass:  fakeRelayedPassword,
			PrimaryAddress: "4syntheticprimary",
		}, nil
	}
	cryptoRpcSettingsFunc = func() *CryptoRpcSettings {
		settings := *rpcSettings
		return &settings
	}
	t.Cleanup(func() {
		cryptoWalletSettingsFunc = previousSettings
		cryptoRpcSettingsFunc = previousRpcSettings
	})
	config := &CryptoPayConfig{}
	config.normalize()
	return config
}

// A relay in front of a wallet daemon closes a connection that sat idle past
// its timeout, and the client may not see it go: the next call goes out on
// the dead kept-alive connection and fails with EOF or a reset before any
// answer comes back. A read is sent once more, on a new connection that asks
// for a new digest challenge (monero-wallet-rpc keeps its nonce per
// connection). Before the fix the call failed, as the payment reconcile's
// Monero leg did ("get_height: transport: EOF").
func TestCryptoRpcResendsAReadTheRelayDropped(t *testing.T) {
	cases := []struct {
		asset      string
		auth       cryptoRpcAuth
		drop       fakeRelayDrop
		retryCount int
		resent     bool
	}{
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, fakeRelayLostClose, 1, true},
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, fakeRelayLostReset, 1, true},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, fakeRelayLostClose, 1, true},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, fakeRelayLostReset, 1, true},
		// a non-positive count sends every call once
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, fakeRelayLostClose, 0, false},
	}
	for _, c := range cases {
		daemon := newFakeRelayedDaemon(t, c.auth, 0, fakeRelayedAnswers(c.asset))
		rpcSettings := DefaultCryptoRpcSettings()
		rpcSettings.RetryCount = c.retryCount
		wallet, _, err := cryptoWalletForAsset(cryptoRpcTestConfig(t, daemon, rpcSettings), c.asset)
		connect.AssertEqual(t, err, nil)
		ctx := context.Background()

		// the first call opens the kept-alive connection
		walletHeight, _, _, err := wallet.Heights(ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, walletHeight, fakeRelayedWalletHeights[c.asset])

		// the relay drops it while it sits idle, unseen by the client
		connect.AssertEqual(t, daemon.dropOpen(c.drop), 1)
		walletHeight, _, _, err = wallet.Heights(ctx)
		counts := daemon.counts()
		connect.AssertEqual(t, counts.lost, 1)
		if !c.resent {
			if err == nil || !strings.Contains(err.Error(), "transport") {
				t.Errorf("%s with retry count %d: want the lost call's transport error, got %v", c.asset, c.retryCount, err)
			}
			connect.AssertEqual(t, counts.accepted, 1)
			continue
		}
		if err != nil {
			t.Errorf("%s after the relay dropped its connection (drop %d): %s", c.asset, c.drop, err)
			continue
		}
		connect.AssertEqual(t, walletHeight, fakeRelayedWalletHeights[c.asset])
		// sent once more on a new connection, which gave its own challenge
		connect.AssertEqual(t, counts.accepted, 2)
		connect.AssertEqual(t, counts.foreignNonces, 0)
	}
}

// A call that may change the daemon is never sent twice: when its answer is
// lost with its connection, the daemon may have acted on it (made a Monero
// subaddress, taken a Zcash diversifier). The call fails, and the caller's
// next run takes it from there.
func TestCryptoRpcNeverResendsAWriteThatWentOut(t *testing.T) {
	cases := []struct {
		asset  string
		auth   cryptoRpcAuth
		method string
	}{
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, "create_address"},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "z_getaddressforaccount"},
	}
	for _, c := range cases {
		daemon := newFakeRelayedDaemon(t, c.auth, 0, fakeRelayedAnswers(c.asset))
		wallet, _, err := cryptoWalletForAsset(cryptoRpcTestConfig(t, daemon, DefaultCryptoRpcSettings()), c.asset)
		connect.AssertEqual(t, err, nil)
		ctx := context.Background()
		_, _, _, err = wallet.Heights(ctx)
		connect.AssertEqual(t, err, nil)

		// the daemon acts on the call, and its answer is lost with the
		// connection
		connect.AssertEqual(t, daemon.dropOpen(fakeRelayLostAnswer), 1)
		_, _, err = wallet.NewAddress(ctx, cryptoPoolAddressLabel)
		if err == nil {
			t.Errorf("%s: %s succeeded though its answer was lost", c.asset, c.method)
		}
		counts := daemon.counts()
		connect.AssertEqual(t, counts.calls[c.method], 1)
		connect.AssertEqual(t, counts.accepted, 1)
	}
}

// A client that outlives the relay's idle timeout never sends a call on the
// connection the relay closed: it closes the connection itself once it has
// sat idle IdleTimeout, shorter than the relay's, and the next call opens a
// new one. Before the fix the connection stayed in the pool for as long as
// the far end kept it, and a call after the relay dropped it failed.
func TestCryptoRpcClosesAnIdleConnectionBeforeTheRelayDoes(t *testing.T) {
	cases := []struct {
		asset string
		auth  cryptoRpcAuth
	}{
		{model.CryptoAssetXmr, cryptoRpcAuthDigest},
		{model.CryptoAssetZec, cryptoRpcAuthBasic},
	}
	for _, c := range cases {
		daemon := newFakeRelayedDaemon(t, c.auth, 0, fakeRelayedAnswers(c.asset))
		rpcSettings := DefaultCryptoRpcSettings()
		// far past the gap between a digest challenge and the call it
		// authorizes on the same connection, even on a loaded host
		rpcSettings.IdleTimeout = 2 * time.Second
		// the idle timeout alone keeps the call from the dropped connection
		rpcSettings.RetryCount = 0
		wallet, _, err := cryptoWalletForAsset(cryptoRpcTestConfig(t, daemon, rpcSettings), c.asset)
		connect.AssertEqual(t, err, nil)
		ctx := context.Background()
		_, _, _, err = wallet.Heights(ctx)
		connect.AssertEqual(t, err, nil)

		if open := daemon.awaitOpen(0, 20*time.Second); open != 0 {
			t.Errorf("%s: the idle connection is still open", c.asset)
		}
		// the relay's own idle timeout passes: it drops what is still open
		daemon.dropOpen(fakeRelayLostClose)
		walletHeight, _, _, err := wallet.Heights(ctx)
		if err != nil {
			t.Errorf("%s after the relay's idle timeout: %s", c.asset, err)
			continue
		}
		connect.AssertEqual(t, walletHeight, fakeRelayedWalletHeights[c.asset])
		counts := daemon.counts()
		connect.AssertEqual(t, counts.lost, 0)
		connect.AssertEqual(t, counts.accepted, 2)
	}
}

// Every scan, refill and reconcile run builds its own wallet client and
// drops it when done. A dropped client's kept-alive connection is closed
// once it has sat idle IdleTimeout. Before the fix nothing closed it: a relay
// held each one until its own idle timeout (minutes), and a scan every 20 s
// made more of them than the daemon admits (monero-wallet-rpc: 25 from one
// address by default, and every relayed connection comes from the relay's).
// A run whose new connection was over the cap failed on its first call
// ("get_height: transport: EOF").
func TestCryptoRpcDroppedClientsFreeTheirConnections(t *testing.T) {
	const maxConns = 2
	cases := []struct {
		asset string
		auth  cryptoRpcAuth
	}{
		{model.CryptoAssetXmr, cryptoRpcAuthDigest},
		{model.CryptoAssetZec, cryptoRpcAuthBasic},
	}
	for _, c := range cases {
		daemon := newFakeRelayedDaemon(t, c.auth, maxConns, fakeRelayedAnswers(c.asset))
		rpcSettings := DefaultCryptoRpcSettings()
		// far past the gap between a digest challenge and the call it
		// authorizes on the same connection, even on a loaded host
		rpcSettings.IdleTimeout = 2 * time.Second
		config := cryptoRpcTestConfig(t, daemon, rpcSettings)
		ctx := context.Background()
		run := func() error {
			wallet, _, err := cryptoWalletForAsset(config, c.asset)
			if err != nil {
				return err
			}
			_, _, _, err = wallet.Heights(ctx)
			return err
		}

		// as many runs as the daemon admits connections, each dropping its
		// client when done
		for i := 0; i < maxConns; i += 1 {
			connect.AssertEqual(t, run(), nil)
		}
		if open := daemon.awaitOpen(0, 20*time.Second); open != 0 {
			t.Errorf("%s: %d dropped clients still hold their connections", c.asset, open)
		}
		// so the next run is admitted
		if err := run(); err != nil {
			t.Errorf("%s: the run after %d dropped clients: %s", c.asset, maxConns, err)
		}
		connect.AssertEqual(t, daemon.counts().refused, 0)
	}
}

// The payment reconciliation's one retry of a daemon call
// (payment_reconcile_retry.go), through the wallets the reconcile builds and
// a relay that fails the call's first request: a read lost unanswered on a new
// connection (EOF, or a reset, which the client's own resend of a lost
// kept-alive connection does not cover) or answered with a 5xx is sent once
// more after one wait, and succeeds; the retry is one call of the budget. A
// 4xx, a JSON-RPC error, and every failure of a call that may change the
// daemon are sent once, with no wait. Before, every one of these failed at
// once, each the run's store error.
func TestPaymentReconcileRetriesOnlyTransientDaemonReads(t *testing.T) {
	readIncoming := func(ctx context.Context, wallet cryptoWallet) error {
		_, _, err := wallet.IncomingSince(ctx, 0)
		return err
	}
	newAddress := func(ctx context.Context, wallet cryptoWallet) error {
		_, _, err := wallet.NewAddress(ctx, cryptoPoolAddressLabel)
		return err
	}
	cases := []struct {
		asset   string
		auth    cryptoRpcAuth
		method  string
		failure fakeRelayedFailure
		call    func(context.Context, cryptoWallet) error
		retried bool
	}{
		// lost unanswered on a new connection: EOF, or a reset
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, "get_height", fakeRelayedFailure{}, readIncoming, true},
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, "get_height", fakeRelayedFailure{reset: true}, readIncoming, true},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "getblockchaininfo", fakeRelayedFailure{}, readIncoming, true},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "getblockchaininfo", fakeRelayedFailure{reset: true}, readIncoming, true},
		// a 5xx in place of an answer
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, "get_height", fakeRelayedFailure{status: http.StatusServiceUnavailable}, readIncoming, true},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "getblockchaininfo", fakeRelayedFailure{status: http.StatusBadGateway}, readIncoming, true},
		// a 4xx
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, "get_height", fakeRelayedFailure{status: http.StatusTooManyRequests}, readIncoming, false},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "getblockchaininfo", fakeRelayedFailure{status: http.StatusForbidden}, readIncoming, false},
		// a JSON-RPC error with a 500, as zecd answers one
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "getblockchaininfo", fakeRelayedFailure{
			status: http.StatusInternalServerError,
			body:   `{"result":null,"error":{"code":-28,"message":"synthetic warmup"},"id":"0"}`,
		}, readIncoming, false},
		// a call that may change the daemon, however it failed
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, "create_address", fakeRelayedFailure{}, newAddress, false},
		{model.CryptoAssetXmr, cryptoRpcAuthDigest, "create_address", fakeRelayedFailure{status: http.StatusServiceUnavailable}, newAddress, false},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "z_getaddressforaccount", fakeRelayedFailure{reset: true}, newAddress, false},
		{model.CryptoAssetZec, cryptoRpcAuthBasic, "z_getaddressforaccount", fakeRelayedFailure{status: http.StatusBadGateway}, newAddress, false},
	}
	for _, c := range cases {
		daemon := newFakeRelayedDaemon(t, c.auth, 0, fakeRelayedAnswers(c.asset))
		wallet, _, err := cryptoWalletForAsset(cryptoRpcTestConfig(t, daemon, DefaultCryptoRpcSettings()), c.asset)
		connect.AssertEqual(t, err, nil)
		daemon.failNext(c.method, c.failure)
		store := cryptoAssetMarket(c.asset)
		waits := []time.Duration{}
		run := paymentReconcileRetryTestRun(t, paymentReconcileRetryTestSettings(), store, 10, &waits)
		connect.AssertEqual(t, run.spend(store), true)

		_, err = paymentReconcileStoreCall(run, store, func() (bool, error) {
			return true, c.call(run.clientSession.Ctx, wallet)
		})
		counts := daemon.counts()
		connect.AssertEqual(t, counts.failed[c.method], 1)
		if c.retried {
			if err != nil || len(waits) != 1 || counts.calls[c.method] != 1 || run.budget != 8 {
				t.Errorf("%s %s %+v: err %v, %d waits, %d answered, budget %d; want one wait and the retry answered", c.asset, c.method, c.failure, err, len(waits), counts.calls[c.method], run.budget)
			}
			continue
		}
		if err == nil || len(waits) != 0 || counts.calls[c.method] != 0 || run.budget != 9 {
			t.Errorf("%s %s %+v: err %v, %d waits, %d answered, budget %d; want the first failure and no retry", c.asset, c.method, c.failure, err, len(waits), counts.calls[c.method], run.budget)
		}
	}
}
