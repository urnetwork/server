package controller

// The pace of the hosted chain readers: the Solana reconcile's legs, native
// SOL, Ethereum, Bitcoin, and the x402 settlements.
//
// A paced reader (pacedCryptoRpc) starts its calls at least CallInterval
// apart. A read answered with HTTP 429 waits as long as the answer's
// Retry-After says, at least RateLimitDelay, doubled for each further refusal
// of the same read, and is sent again, up to RateLimitRetryCount times. A
// reader's waits together stay within RateLimitMaxTotalDelay; past it a
// refused read fails at once. A refused call was not served, so the resend is
// not the one retry of a failed store call (payment_reconcile_retry.go) and
// spends nothing of a leg's budget.
//
// The scans' calls are not spaced: a coin is on sale while its scan is recent
// (cryptoCursorFresh), so a scan takes no longer than its source makes it.
//
// A read made for a request that waits for its answer (solana_status_check.go)
// is not paced: it is one call or two, and its own limits bound it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The pace of one reader of a hosted chain source.
type CryptoRpcPaceSettings struct {
	// The shortest time from the start of one call to the start of the next.
	// Non-positive: calls are not spaced.
	CallInterval time.Duration
	// How many more times a read answered with HTTP 429 is sent. Non-positive:
	// it fails at once.
	RateLimitRetryCount int
	// The wait before the first resend; it doubles for each further one of the
	// same read. A longer Retry-After is waited out instead.
	RateLimitDelay time.Duration
	// A read its source asks to wait longer than this for fails at once.
	RateLimitMaxDelay time.Duration
	// The most one reader waits for refused reads, all of them together.
	// Non-positive: they are not sent again.
	RateLimitMaxTotalDelay time.Duration
}

// The pace of the x402 settlements' reads, and the values the other readers
// share. A new instance on every call.
func DefaultCryptoRpcPaceSettings() *CryptoRpcPaceSettings {
	return &CryptoRpcPaceSettings{
		// 1, 2, 4 and 8 seconds: a source counts its calls by the second or by
		// ten of them
		RateLimitRetryCount:    4,
		RateLimitDelay:         time.Second,
		RateLimitMaxDelay:      30 * time.Second,
		RateLimitMaxTotalDelay: time.Minute,
	}
}

// The pace the Solana legs of a reconcile run share. The run is hourly and
// nobody waits for it, so its calls are spaced.
func DefaultCryptoReconcileRpcPaceSettings() *CryptoRpcPaceSettings {
	settings := DefaultCryptoRpcPaceSettings()
	settings.CallInterval = 250 * time.Millisecond
	return settings
}

// The pace of the native SOL, Ethereum and Bitcoin scans. Every invoice of the
// coin waits for its scan, so one has half of its task's time for its waits.
func DefaultCryptoScanRpcPaceSettings() *CryptoRpcPaceSettings {
	settings := DefaultCryptoRpcPaceSettings()
	settings.RateLimitMaxTotalDelay = 5 * time.Minute
	return settings
}

// The readers' paces. Replaceable only by tests.
var (
	cryptoRpcPaceSettingsFunc          = DefaultCryptoRpcPaceSettings
	cryptoReconcileRpcPaceSettingsFunc = DefaultCryptoReconcileRpcPaceSettings
	cryptoScanRpcPaceSettingsFunc      = DefaultCryptoScanRpcPaceSettings
)

// One default-level report a minute per method whose reads are answered with
// HTTP 429.
var cryptoRpcRateLimitReports = newCryptoPayKeyedReport(time.Minute)

// cryptoRpcPace spaces the calls of one reader, or of several that share it.
// Safe for concurrent use.
type cryptoRpcPace struct {
	settings *CryptoRpcPaceSettings

	stateLock sync.Mutex
	// no call starts before it
	nextCallTime time.Time
	// the waits for refused reads so far (RateLimitMaxTotalDelay)
	rateLimitDelay time.Duration
}

func newCryptoRpcPace(settings *CryptoRpcPaceSettings) *cryptoRpcPace {
	return &cryptoRpcPace{settings: settings}
}

// Takes the next turn and waits for it. An error is ctx's end.
func (self *cryptoRpcPace) waitTurn(ctx context.Context) error {
	now := time.Now()
	var turnTime time.Time
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		turnTime = now
		if now.Before(self.nextCallTime) {
			turnTime = self.nextCallTime
		}
		self.nextCallTime = turnTime.Add(max(0, self.settings.CallInterval))
	}()
	delay := turnTime.Sub(now)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Starts no call for the next delay; false when the waits so far leave no room
// for it.
func (self *cryptoRpcPace) hold(delay time.Duration) bool {
	holdTime := time.Now().Add(delay)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.settings.RateLimitMaxTotalDelay < self.rateLimitDelay+delay {
		return false
	}
	self.rateLimitDelay += delay
	if self.nextCallTime.Before(holdTime) {
		self.nextCallTime = holdTime
	}
	return true
}

// Makes one call of method in its turn, and sends a read answered with HTTP
// 429 again (see the file header). Its error is the last attempt's.
func (self *cryptoRpcPace) do(ctx context.Context, method string, call func() error) error {
	delay := max(0, self.settings.RateLimitDelay)
	for retry := 0; ; retry += 1 {
		if err := self.waitTurn(ctx); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
		err := call()
		retryAfter, limited := cryptoRpcRateLimited(err)
		if !limited || !cryptoRpcReadMethods[method] || self.settings.RateLimitRetryCount <= retry {
			return err
		}
		wait := max(delay, retryAfter)
		if self.settings.RateLimitMaxDelay < wait || !self.hold(wait) {
			return err
		}
		cryptoRpcRateLimitReports.report(method, func() {
			glog.Infof("[cryptopay]the chain source answered a read with 429; it is sent again in %s: %s\n", wait, err)
		})
		delay *= 2
	}
}

// cryptoRpcCaller is the JSON-RPC client a chain reader calls: cryptoRpcClient,
// one paced, or a test's fake.
type cryptoRpcCaller interface {
	call(ctx context.Context, method string, params any, result any) error
}

// pacedCryptoRpc calls rpc at pace.
type pacedCryptoRpc struct {
	rpc  cryptoRpcCaller
	pace *cryptoRpcPace
}

func newPacedCryptoRpc(rpc cryptoRpcCaller, pace *cryptoRpcPace) *pacedCryptoRpc {
	return &pacedCryptoRpc{rpc: rpc, pace: pace}
}

func (self *pacedCryptoRpc) call(ctx context.Context, method string, params any, result any) error {
	return self.pace.do(ctx, method, func() error {
		return self.rpc.call(ctx, method, params, result)
	})
}

var _ cryptoRpcCaller = (*cryptoRpcClient)(nil)
var _ cryptoRpcCaller = (*pacedCryptoRpc)(nil)

// Whether err is an HTTP 429, whatever its body, and how long its Retry-After
// asks to wait, zero without one.
func cryptoRpcRateLimited(err error) (retryAfter time.Duration, limited bool) {
	var statusErr *cryptoRpcStatusError
	if errors.As(err, &statusErr) {
		return statusErr.RetryAfter, statusErr.StatusCode == http.StatusTooManyRequests
	}
	var rpcErr *cryptoRpcError
	if errors.As(err, &rpcErr) {
		return rpcErr.RetryAfter, rpcErr.StatusCode == http.StatusTooManyRequests
	}
	return 0, false
}

// The error of a read of method made with the server's HTTP helpers
// (getSignatureStatuses): a 429 as the JSON-RPC client names it, since the
// helpers' own error holds the answer's body and says only its codes. Every
// other error is unchanged.
func cryptoRpcHttpRefusal(method string, err error) error {
	var httpErr *server.HttpStatusError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		return err
	}
	return &cryptoRpcStatusError{
		Method:     method,
		StatusCode: httpErr.StatusCode,
		reason:     cryptoRpcRefusalReason([]byte(httpErr.ResponseBody)),
	}
}

// A Retry-After's wait from now, in seconds or as a date; zero for none, one
// that is past or one that does not parse.
func cryptoRpcRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseUint(value, 10, 31); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if after, err := http.ParseTime(value); err == nil {
		return max(0, after.Sub(now))
	}
	return 0
}

// What a refusal's body may say, and our words for it.
var cryptoRpcRefusalPhrases = []struct {
	phrase string
	reason string
}{
	{phrase: "max usage", reason: "plan used up"},
	{phrase: "monthly capacity", reason: "plan used up"},
	{phrase: "monthly limit", reason: "plan used up"},
	{phrase: "out of credits", reason: "plan used up"},
	{phrase: "rate limit", reason: "rate limited"},
	{phrase: "rate_limit", reason: "rate limited"},
	{phrase: "too many requests", reason: "rate limited"},
	{phrase: "units per second", reason: "rate limited"},
}

// The longest part of a refusal's body that is read for its reason.
const cryptoRpcRefusalMaxBytes = 4096

// Why a provider refused a call, for an error's text: the body's JSON-RPC
// code and our own words for what it says, never the body's text, which could
// quote the request's url and the key in it. A body that says neither is
// named by its kind.
func cryptoRpcRefusalReason(body []byte) string {
	reasons := []string{}
	add := func(reason string) {
		for _, added := range reasons {
			if added == reason {
				return
			}
		}
		reasons = append(reasons, reason)
	}
	var envelope struct {
		Code  json.RawMessage `json:"code"`
		Error json.RawMessage `json:"error"`
	}
	isJson := json.Unmarshal(body, &envelope) == nil
	if isJson {
		var rpcError struct {
			Code json.RawMessage `json:"code"`
		}
		json.Unmarshal(envelope.Error, &rpcError)
		for _, code := range []json.RawMessage{rpcError.Code, envelope.Code} {
			if value, err := strconv.ParseInt(string(code), 10, 64); err == nil {
				add(fmt.Sprintf("code %d", value))
			}
		}
	}
	text := strings.ToLower(string(body[:min(len(body), cryptoRpcRefusalMaxBytes)]))
	for _, known := range cryptoRpcRefusalPhrases {
		if strings.Contains(text, known.phrase) {
			add(known.reason)
		}
	}
	if len(reasons) == 0 {
		switch {
		case strings.TrimSpace(text) == "":
			add("empty body")
		case isJson:
			add("json without a reason")
		case strings.Contains(text, "<html"):
			add("html")
		default:
			add("text without a known reason")
		}
	}
	return strings.Join(reasons, ", ")
}
