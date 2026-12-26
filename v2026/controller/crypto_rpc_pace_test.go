package controller

// The pace of the hosted chain readers (crypto_rpc_pace.go): the time between
// calls, a refused read's waits, the reason an error names, and the Solana
// chain leg going on where its last run stopped. The times are synctest's:
// nothing sleeps.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The readers' paces as the server runs them, taken before init replaces them.
var (
	productionCryptoRpcPaceSettings          = cryptoRpcPaceSettingsFunc
	productionCryptoReconcileRpcPaceSettings = cryptoReconcileRpcPaceSettingsFunc
	productionCryptoScanRpcPaceSettings      = cryptoScanRpcPaceSettingsFunc
)

// The other tests of this package read their fakes without a pause: no call
// is spaced and a refused read is sent again at once. A test of the pace
// itself puts the server's settings back (useProductionCryptoRpcPaces).
func init() {
	unpaced := func() *CryptoRpcPaceSettings {
		settings := DefaultCryptoRpcPaceSettings()
		settings.CallInterval = 0
		settings.RateLimitDelay = 0
		return settings
	}
	cryptoRpcPaceSettingsFunc = unpaced
	cryptoReconcileRpcPaceSettingsFunc = unpaced
	cryptoScanRpcPaceSettingsFunc = unpaced
}

// The readers' paces are the server's until the test ends.
func useProductionCryptoRpcPaces(t testing.TB) {
	previousPace := cryptoRpcPaceSettingsFunc
	previousReconcile := cryptoReconcileRpcPaceSettingsFunc
	previousScan := cryptoScanRpcPaceSettingsFunc
	cryptoRpcPaceSettingsFunc = productionCryptoRpcPaceSettings
	cryptoReconcileRpcPaceSettingsFunc = productionCryptoReconcileRpcPaceSettings
	cryptoScanRpcPaceSettingsFunc = productionCryptoScanRpcPaceSettings
	t.Cleanup(func() {
		cryptoRpcPaceSettingsFunc = previousPace
		cryptoReconcileRpcPaceSettingsFunc = previousReconcile
		cryptoScanRpcPaceSettingsFunc = previousScan
	})
}

// A Solana RPC that serves perSecond calls in any second and answers the
// others with 429; a call takes answerTime. It answers every reference with no
// transactions, and refuses a read of a failing one.
type pacedTestSolanaRpc struct {
	answerTime time.Duration
	perSecond  int
	// the reads served until the source refuses everything; 0 serves all
	allowance int
	// references whose reads always fail
	failing map[string]bool

	callTimes []time.Time
	refused   int
	// the references read, in order
	read []string
}

func (self *pacedTestSolanaRpc) call(ctx context.Context, method string, params any, result any) error {
	now := time.Now()
	self.callTimes = append(self.callTimes, now)
	inSecond := 0
	for _, callTime := range self.callTimes {
		if now.Sub(callTime) < time.Second {
			inSecond += 1
		}
	}
	time.Sleep(self.answerTime)
	if self.perSecond < inSecond || 0 < self.allowance && self.allowance <= len(self.read) {
		self.refused += 1
		return &cryptoRpcStatusError{Method: method, StatusCode: http.StatusTooManyRequests, undecodable: true}
	}
	if method != "getSignaturesForAddress" {
		return fmt.Errorf("synthetic: unexpected method %s", method)
	}
	reference := params.([]any)[0].(string)
	if self.failing[reference] {
		return &cryptoRpcError{Method: method, Code: -32000, Message: "synthetic failure"}
	}
	self.read = append(self.read, reference)
	return nil
}

func pacedTestReferences(count int) []string {
	references := []string{}
	for i := range count {
		references = append(references, solanaSyntheticReference(fmt.Sprintf("paced-%d", i)))
	}
	return references
}

// Each reader has its pace, with the values the server runs it at: the Solana
// legs of a reconcile run one together, spaced; each scan and the x402
// settlements one of their own, not spaced.
func TestEveryHostedChainReaderHasItsPace(t *testing.T) {
	useProductionCryptoRpcPaces(t)
	base := CryptoRpcPaceSettings{
		RateLimitRetryCount:    4,
		RateLimitDelay:         time.Second,
		RateLimitMaxDelay:      30 * time.Second,
		RateLimitMaxTotalDelay: time.Minute,
	}
	reconcile := base
	reconcile.CallInterval = 250 * time.Millisecond
	scan := base
	scan.RateLimitMaxTotalDelay = 5 * time.Minute

	paceOf := func(rpc cryptoRpcCaller) *cryptoRpcPace {
		t.Helper()
		paced, ok := rpc.(*pacedCryptoRpc)
		if !ok {
			t.Fatalf("a hosted chain reader without a pace: %T", rpc)
		}
		return paced.pace
	}
	settings := &cryptoWalletSettings{ChainRpcUrl: "https://synthetic.invalid"}
	assetConfig := &CryptoPayAssetConfig{Network: "synthetic"}
	connect.AssertEqual(t, *paceOf(newSolanaNativeWallet(settings, assetConfig).rpc).settings, scan)
	connect.AssertEqual(t, *paceOf(newEthereumWallet(settings, assetConfig).rpc).settings, scan)
	connect.AssertEqual(t, *paceOf(newBitcoinWallet(settings, assetConfig).rpc).settings, scan)

	reader := newX402ChainReader(func(network string) (string, error) { return "https://synthetic.invalid", nil }, DefaultCryptoRpcSettings())
	for _, network := range []string{X402NetworkBase, X402NetworkSolana} {
		client, err := reader.client(network)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *paceOf(client).settings, base)
	}

	run := solanaChainLegTestRun(false)
	first := run.solanaLegRpc(model.SubscriptionMarketSolana, "https://synthetic.invalid", nil)
	second := run.solanaLegRpc(model.SubscriptionMarketSolana, "https://synthetic.invalid", nil)
	connect.AssertEqual(t, *paceOf(first.rpc).settings, reconcile)
	connect.AssertEqual(t, paceOf(first.rpc) == paceOf(second.rpc), true)
	connect.AssertEqual(t, paceOf(first.rpc) == run.solanaRpcPace(), true)
}

// The leg reads every reference, newest first, a quarter second apart: a
// source that serves five calls a second refuses none of them. A run that
// read everything leaves no place.
func TestSolanaChainLegPacesItsReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		test := newSolanaChainLegTest(t)
		test.references = pacedTestReferences(12)
		rpc := &pacedTestSolanaRpc{answerTime: 20 * time.Millisecond, perSecond: 5}
		solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
		useProductionCryptoRpcPaces(t)

		startTime := time.Now()
		run := solanaChainLegTestRun(false)
		complete, err := reconcileSolanaChainReferences(run)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, complete, true)
		connect.AssertEqual(t, rpc.read, test.references)
		connect.AssertEqual(t, rpc.refused, 0)
		connect.AssertEqual(t, len(test.events), 0)
		connect.AssertEqual(t, time.Since(startTime), 11*250*time.Millisecond+20*time.Millisecond)
		connect.AssertEqual(t, test.checkpoint, (*solanaChainLegCheckpoint)(nil))
		connect.AssertEqual(t, run.budget, DefaultPaymentReconcileSettings().LegApiBudget-12)
	})
}

// A source slower than the pace: each read it answers with 429 waits and is
// sent again, every reference is read, and the refusals are no error events
// and no calls of the leg's budget.
func TestSolanaChainLegWaitsOutARefusedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		test := newSolanaChainLegTest(t)
		test.references = pacedTestReferences(12)
		rpc := &pacedTestSolanaRpc{answerTime: 20 * time.Millisecond, perSecond: 2}
		solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
		useProductionCryptoRpcPaces(t)

		run := solanaChainLegTestRun(false)
		complete, err := reconcileSolanaChainReferences(run)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, complete, true)
		connect.AssertEqual(t, rpc.read, test.references)
		connect.AssertEqual(t, 0 < rpc.refused, true)
		connect.AssertEqual(t, len(test.events), 0)
		connect.AssertEqual(t, run.storeResult(model.SubscriptionMarketSolana).Errors, 0)
		connect.AssertEqual(t, run.budget, DefaultPaymentReconcileSettings().LegApiBudget-12)
	})
}

// The native SOL scan reads its addresses one after the other without a pause,
// waits a refused read out, and ends with every address read.
func TestSolanaNativeScanWaitsOutARefusedRead(t *testing.T) {
	for _, c := range []struct {
		perSecond int
		refused   bool
		elapsed   time.Duration
	}{
		{perSecond: 1 << 20, refused: false, elapsed: 12 * 20 * time.Millisecond},
		{perSecond: 5, refused: true},
	} {
		synctest.Test(t, func(t *testing.T) {
			newSolanaChainLegTest(t)
			rpc := &pacedTestSolanaRpc{answerTime: 20 * time.Millisecond, perSecond: c.perSecond}
			solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
			useProductionCryptoRpcPaces(t)
			addresses := pacedTestReferences(12)
			watched := []*model.CryptoPaymentWatchedAddress{}
			for i, address := range addresses {
				watched = append(watched, &model.CryptoPaymentWatchedAddress{Address: address, AddressIndex: int64(i), Hot: true})
			}
			wallet := newSolanaNativeWallet(&cryptoWalletSettings{ChainRpcUrl: "https://synthetic.invalid"}, &CryptoPayAssetConfig{Network: "synthetic"})
			wallet.SetWatched(watched)
			startTime := time.Now()
			_, _, err := wallet.IncomingSince(context.Background(), 0)
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, rpc.read, addresses)
			connect.AssertEqual(t, 0 < rpc.refused, c.refused)
			if 0 < c.elapsed {
				connect.AssertEqual(t, time.Since(startTime), c.elapsed)
			}
		})
	}
}

// The receiver leg and the chain leg after it share the run's pace: the
// second leg's first read follows the first leg's last one a quarter second
// later, not at once.
func TestSolanaLegsOfARunShareThePace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		test := newSolanaChainLegTest(t)
		test.references = pacedTestReferences(2)
		rpc := &pacedTestSolanaRpc{perSecond: 10}
		solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
		useProductionCryptoRpcPaces(t)

		run := solanaChainLegTestRun(false)
		// the receiver leg's one read of the receiver's token accounts fails
		// here, as an error event
		reconcileSolanaReceivers(run)
		_, err := reconcileSolanaChainReferences(run)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(rpc.callTimes), 3)
		for i := 1; i < len(rpc.callTimes); i += 1 {
			connect.AssertEqual(t, rpc.callTimes[i].Sub(rpc.callTimes[i-1]), 250*time.Millisecond)
		}
	})
}

// Runs that each read a part of the list read all of it, one after the other:
// 10 references at 4 a run are all read after three runs, none a second time
// before each was read once, and the list then goes round again. References
// made meanwhile don't push the older ones back.
func TestSolanaChainLegReadsEveryReferenceWithinAKnownNumberOfRuns(t *testing.T) {
	const count = 10
	const perRun = 4
	const runs = 3
	test := newSolanaChainLegTest(t)
	references := pacedTestReferences(count)
	test.references = references

	read := map[string]int{}
	for run := 1; run <= runs; run += 1 {
		rpc := &pacedTestSolanaRpc{perSecond: 1 << 20, allowance: perRun}
		solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
		complete, err := reconcileSolanaChainReferences(solanaChainLegTestRun(false))
		if run < runs {
			connect.AssertEqual(t, err != nil, true)
			connect.AssertEqual(t, complete, false)
			connect.AssertEqual(t, rpc.read, references[(run-1)*perRun:run*perRun])
			connect.AssertEqual(t, test.checkpoint.Unread, count-perRun)
		}
		for _, reference := range rpc.read {
			read[reference] += 1
		}
	}
	for i, reference := range references {
		if read[reference] < 1 {
			t.Errorf("reference %d of %d was not read in %d runs of %d reads", i, count, runs, perRun)
		}
	}

	// from the start again, with two references made before every run: the
	// ones there at the start are still all read within three runs
	test.checkpoint = nil
	read = map[string]int{}
	made := 0
	for run := 1; run <= runs; run += 1 {
		rpc := &pacedTestSolanaRpc{perSecond: 1 << 20, allowance: perRun}
		solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
		previousListing := solanaChainOpenReferences
		newer := made
		solanaChainOpenReferences = func(connOwner server.PgConn, ctx context.Context, createdBefore time.Time, expiresAfter time.Time, after *model.OpenSolanaPaymentReference, limit int) []*model.OpenSolanaPaymentReference {
			// the newer ones sit above the others, whose times stay
			listed := solanaChainLegTestListing(references, after, limit)
			above := []*model.OpenSolanaPaymentReference{}
			for i := newer - 1; 0 <= i; i -= 1 {
				above = append(above, &model.OpenSolanaPaymentReference{
					PaymentReference: solanaSyntheticReference(fmt.Sprintf("made-meanwhile-%d", i)),
					CreateTime:       time.Date(2026, 11, 10, 17, 0, 1+i, 0, time.UTC),
				})
			}
			at := 0
			if after != nil {
				for at < len(listed) && listed[at].CreateTime.Before(after.CreateTime) {
					at += 1
				}
			}
			return slices.Insert(listed, at, above...)
		}
		reconcileSolanaChainReferences(solanaChainLegTestRun(false))
		solanaChainOpenReferences = previousListing
		for _, reference := range rpc.read {
			read[reference] += 1
		}
		made += 2
	}
	for i, reference := range references {
		if read[reference] < 1 {
			t.Errorf("with others made meanwhile, reference %d of %d was not read in %d runs of %d reads", i, count, runs, perRun)
		}
	}
}

// A list longer than one run takes (solanaChainLegMaxIntents): the next run
// goes on behind it, and each reference is read once before any is read again.
func TestSolanaChainLegReadsMoreReferencesThanOneRunLists(t *testing.T) {
	test := newSolanaChainLegTest(t)
	test.references = pacedTestReferences(solanaChainLegMaxIntents + 10)
	rpc := &pacedTestSolanaRpc{perSecond: 1 << 20}
	solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
	for range 2 {
		complete, err := reconcileSolanaChainReferences(solanaChainLegTestRun(false))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, complete, true)
	}
	connect.AssertEqual(t, len(rpc.read), 2*solanaChainLegMaxIntents)
	connect.AssertEqual(t, rpc.read[:len(test.references)], test.references)
}

// References whose reads always fail: the run stops at them, the next starts
// with them and goes on behind them, and a run that then reads everything
// takes the place away. A dry run leaves the place as it is.
func TestSolanaChainLegGoesOnPastReferencesThatAlwaysFail(t *testing.T) {
	test := newSolanaChainLegTest(t)
	test.references = pacedTestReferences(12)
	failing := map[string]bool{}
	for _, reference := range test.references[4 : 4+solanaChainLegMaxConsecutiveFailures] {
		failing[reference] = true
	}
	runOnce := func(dryRun bool) (*pacedTestSolanaRpc, error) {
		rpc := &pacedTestSolanaRpc{perSecond: 1 << 20, failing: failing}
		solanaChainRpcFor = func(rpcUrl string) solanaChainRpc { return rpc }
		_, err := reconcileSolanaChainReferences(solanaChainLegTestRun(dryRun))
		return rpc, err
	}
	// the run stops at them, and the next starts with them
	rpc, err := runOnce(false)
	connect.AssertEqual(t, err != nil, true)
	connect.AssertEqual(t, rpc.read, test.references[:4])
	place := *test.checkpoint.After
	_, err = runOnce(true)
	connect.AssertEqual(t, err != nil, true)
	connect.AssertEqual(t, *test.checkpoint.After, place)
	// they fail again and are passed
	rpc, err = runOnce(false)
	connect.AssertEqual(t, err != nil, true)
	connect.AssertEqual(t, len(rpc.read), 0)
	rpc, err = runOnce(false)
	connect.AssertEqual(t, err != nil, true)
	connect.AssertEqual(t, rpc.read, slices.Concat(test.references[7:], test.references[:4]))
	// they answer again: everything is read, and no place is left
	failing = nil
	rpc, err = runOnce(false)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(rpc.read), 12)
	connect.AssertEqual(t, test.checkpoint.After, (*model.OpenSolanaPaymentReference)(nil))
	connect.AssertEqual(t, test.checkpoint.Unread, 0)
}

// A refused read is sent again after 1, 2, 4 and 8 seconds, or after the
// answer's Retry-After when that is longer. One asked to wait longer than the
// settings allow fails at once, and so does a call that is no read. A wait
// ends with its context.
func TestCryptoRpcPaceWaitsOutARefusedRead(t *testing.T) {
	for _, c := range []struct {
		name       string
		method     string
		retryAfter time.Duration
		refusals   int
		calls      int
		elapsed    time.Duration
		ok         bool
	}{
		{name: "once", method: "getSlot", refusals: 1, calls: 2, elapsed: time.Second, ok: true},
		{name: "three times", method: "getSlot", refusals: 3, calls: 4, elapsed: 7 * time.Second, ok: true},
		{name: "always", method: "getSlot", refusals: 100, calls: 5, elapsed: 15 * time.Second, ok: false},
		{name: "retry after", method: "getSlot", retryAfter: 5 * time.Second, refusals: 2, calls: 3, elapsed: 10 * time.Second, ok: true},
		{name: "retry after shorter than the delay", method: "getSlot", retryAfter: time.Millisecond, refusals: 1, calls: 2, elapsed: time.Second, ok: true},
		{name: "retry after too long", method: "getSlot", retryAfter: time.Hour, refusals: 1, calls: 1, elapsed: 0, ok: false},
		{name: "no read", method: "sendTransaction", refusals: 1, calls: 1, elapsed: 0, ok: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				startTime := time.Now()
				calls := 0
				err := newCryptoRpcPace(DefaultCryptoRpcPaceSettings()).do(context.Background(), c.method, func() error {
					calls += 1
					if calls <= c.refusals {
						return &cryptoRpcStatusError{Method: c.method, StatusCode: http.StatusTooManyRequests, RetryAfter: c.retryAfter}
					}
					return nil
				})
				connect.AssertEqual(t, err == nil, c.ok)
				connect.AssertEqual(t, calls, c.calls)
				connect.AssertEqual(t, time.Since(startTime), c.elapsed)
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		startTime := time.Now()
		calls := 0
		err := newCryptoRpcPace(DefaultCryptoRpcPaceSettings()).do(ctx, "getSlot", func() error {
			calls += 1
			return &cryptoRpcStatusError{Method: "getSlot", StatusCode: http.StatusTooManyRequests}
		})
		connect.AssertEqual(t, errors.Is(err, context.DeadlineExceeded), true)
		connect.AssertEqual(t, calls, 1)
		connect.AssertEqual(t, time.Since(startTime), 300*time.Millisecond)
	})
}

// A reader's waits have one limit together: with a Retry-After of 25 seconds
// two of them fit into a minute, and every refused read after them fails at
// once.
func TestCryptoRpcPaceLimitsItsWaitsTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pace := newCryptoRpcPace(DefaultCryptoRpcPaceSettings())
		calls := 0
		refuse := func() error {
			calls += 1
			return &cryptoRpcStatusError{Method: "getSlot", StatusCode: http.StatusTooManyRequests, RetryAfter: 25 * time.Second}
		}
		startTime := time.Now()
		connect.AssertEqual(t, pace.do(context.Background(), "getSlot", refuse) != nil, true)
		connect.AssertEqual(t, calls, 3)
		connect.AssertEqual(t, time.Since(startTime), 50*time.Second)
		for range 3 {
			connect.AssertEqual(t, pace.do(context.Background(), "getSlot", refuse) != nil, true)
		}
		connect.AssertEqual(t, calls, 6)
		connect.AssertEqual(t, time.Since(startTime), 50*time.Second)
	})
}

// A 429 is one whatever the client that read it and whatever its body; a 503
// and a JSON-RPC error with another status are none.
func TestCryptoRpcRateLimited(t *testing.T) {
	for _, c := range []struct {
		err     error
		wait    time.Duration
		limited bool
	}{
		{err: nil},
		{err: errors.New("synthetic")},
		{err: &cryptoRpcStatusError{Method: "getSlot", StatusCode: http.StatusTooManyRequests, RetryAfter: 2 * time.Second}, wait: 2 * time.Second, limited: true},
		{err: fmt.Errorf("a leg: %w", &cryptoRpcError{Method: "getSlot", Code: -32005, StatusCode: http.StatusTooManyRequests}), limited: true},
		{err: cryptoRpcHttpRefusal("getSignatureStatuses", &server.HttpStatusError{StatusCode: http.StatusTooManyRequests}), limited: true},
		{err: &cryptoRpcStatusError{Method: "getSlot", StatusCode: http.StatusServiceUnavailable}},
		{err: &cryptoRpcError{Method: "getSlot", Code: -32005, StatusCode: http.StatusOK}},
		{err: cryptoRpcHttpRefusal("getSignatureStatuses", &server.HttpStatusError{StatusCode: http.StatusBadGateway})},
	} {
		wait, limited := cryptoRpcRateLimited(c.err)
		if wait != c.wait || limited != c.limited {
			t.Errorf("%v: %s %t, want %s %t", c.err, wait, limited, c.wait, c.limited)
		}
	}
}

// A refused call's error names the status, the source's code and our words
// for its reason, and never its text: here every body quotes the request's
// url with a key in it. A 5xx's text stays as it was.
func TestCryptoRpcRefusalNamesItsReasonAndNoUrl(t *testing.T) {
	const key = "synthetic-key-0123456789"
	for _, c := range []struct {
		status     int
		body       string
		retryAfter string
		text       string
		wait       time.Duration
	}{
		{status: 429, body: "Too Many Requests for %s", text: "getSlot: undecodable answer (http status 429: rate limited)"},
		{status: 429, body: `{"error":"RATE_LIMIT_EXCEEDED","code":429,"details":"%s"}`, retryAfter: "2", text: "getSlot: undecodable answer (http status 429: code 429, rate limited)", wait: 2 * time.Second},
		{status: 429, body: `{"error":"max usage reached for %s"}`, text: "getSlot: undecodable answer (http status 429: plan used up)"},
		{status: 429, body: `{"result":null,"message":"%s"}`, text: "getSlot: http status 429: json without a reason"},
		{status: 429, body: "<html>%s</html>", text: "getSlot: undecodable answer (http status 429: html)"},
		{status: 429, body: "", text: "getSlot: undecodable answer (http status 429: empty body)"},
		{status: 403, body: "no: %s", text: "getSlot: undecodable answer (http status 403: text without a known reason)"},
		{status: 503, body: "the queue is full: %s", text: "getSlot: undecodable answer (http status 503)"},
	} {
		var url string
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			if c.retryAfter != "" {
				w.Header().Set("Retry-After", c.retryAfter)
			}
			w.WriteHeader(c.status)
			io.WriteString(w, strings.ReplaceAll(c.body, "%s", url))
		}))
		url = endpoint.URL + "/?api-key=" + key
		client := newCryptoRpcClient(url, "", "", cryptoRpcAuthNone, "2.0", DefaultCryptoRpcSettings())
		err := client.call(context.Background(), "getSlot", []any{}, nil)
		endpoint.Close()
		if err == nil || err.Error() != c.text {
			t.Errorf("status %d, body %q: %v, want %s", c.status, c.body, err, c.text)
			continue
		}
		if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "api-key") {
			t.Errorf("status %d: the error quotes the url", c.status)
		}
		if wait, _ := cryptoRpcRateLimited(err); wait != c.wait {
			t.Errorf("status %d: retry after %s, want %s", c.status, wait, c.wait)
		}
	}

	// a 429 with a JSON-RPC envelope whose message quotes the url, and one read
	// with the server's HTTP helpers: our words again
	const quoting = `{"jsonrpc":"2.0","id":"0","error":{"code":-32005,"message":"Too many requests for https://synthetic.invalid/?api-key=` + key + `"}}`
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, quoting)
	}))
	defer endpoint.Close()
	err := newCryptoRpcClient(endpoint.URL, "", "", cryptoRpcAuthNone, "2.0", DefaultCryptoRpcSettings()).call(context.Background(), "getSlot", []any{}, nil)
	connect.AssertEqual(t, err.Error(), "getSlot: rpc error -32005 (http status 429: code -32005, rate limited)")
	_, limited := cryptoRpcRateLimited(err)
	connect.AssertEqual(t, limited, true)

	err = cryptoRpcHttpRefusal("getSignatureStatuses", &server.HttpStatusError{StatusCode: http.StatusTooManyRequests, Status: "429 Too Many Requests", ResponseBody: quoting})
	connect.AssertEqual(t, err.Error(), "getSignatureStatuses: http status 429: code -32005, rate limited")
	other := &server.HttpStatusError{StatusCode: http.StatusBadGateway, Status: "502 Bad Gateway"}
	connect.AssertEqual(t, cryptoRpcHttpRefusal("getSignatureStatuses", other) == error(other), true)
	connect.AssertEqual(t, cryptoRpcHttpRefusal("getSignatureStatuses", nil), nil)
}

// A Retry-After in seconds or as a date; anything else asks for no wait.
func TestCryptoRpcRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 10, 18, 0, 0, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"":                     0,
		"3":                    3 * time.Second,
		" 3 ":                  3 * time.Second,
		"-3":                   0,
		"1.5":                  0,
		"99999999999999999999": 0,
		"soon":                 0,
		now.Add(time.Minute).Format(http.TimeFormat):  time.Minute,
		now.Add(-time.Minute).Format(http.TimeFormat): 0,
	} {
		connect.AssertEqual(t, cryptoRpcRetryAfter(value, now), want)
	}
}
