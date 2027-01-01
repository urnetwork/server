package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coinbase/cdp-sdk/go/auth"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
)

// The x402 facilitator: the CDP facilitator, and the x402 wire formats, v2 and
// v1.
//
// Stripe settles x402 mainnet payments through the Coinbase Developer Platform
// facilitator (docs.stripe.com/payments/machine/x402). Its x402 API lives
// under https://api.cdp.coinbase.com/platform/v2/x402: POST /verify, POST
// /settle and GET /supported, and it takes both protocol versions: the request
// body's x402Version says which one the payment and the requirements are
// written in (docs.cdp.coinbase.com api-reference x402-facilitator
// verify-payment: x402PaymentPayload is oneOf x402V2PaymentPayload and
// x402V1PaymentPayload). Every request authenticates with a CDP JWT, a bearer
// token signed by the CDP secret API key, valid for 120 s, whose `uris` claim
// scopes it to exactly one method, host and path. A token is minted for each
// request, the way the CDP SDKs do it (coinbase/x402
// go/legacy/pkg/coinbasefacilitator/cdp.go CreateAuthHeader, which calls
// github.com/coinbase/cdp-sdk/go/auth GenerateJWT, the package used here).

const (
	// verify and settle: settle waits for the chain
	x402FacilitatorTimeout = 30 * time.Second
	// /supported is fetched on the quote path, so it gets less
	x402SupportedTimeout = 10 * time.Second
	// the most of a facilitator answer that is read
	x402FacilitatorMaxBody = 1 << 20
)

// x402SettlementPending is the settle errorReason for a transaction the
// facilitator broadcast but could not confirm (specs/x402-specification-v2.md
// 9: non-terminal, "the transaction may still confirm on chain", and it MUST
// carry the broadcast transaction). CDP's x402SettleErrorReason enum has it.
const x402SettlementPending = "settlement_pending"

// x402FacilitatorConfigured reports whether the facilitator settings are
// filled in at all. x402ConfigProblem checks them properly at load; this is
// the floor every facilitator request checks again before any http.
func x402FacilitatorConfigured(c *X402Config) bool {
	return c.Facilitator.Url != "" && c.Facilitator.ApiKeyId != "" && c.Facilitator.ApiKeySecret != ""
}

var errX402FacilitatorNotConfigured = errors.New(
	"x402 facilitator is not configured (facilitator.url, facilitator.api_key_id, facilitator.api_key_secret)",
)

// x402FacilitatorEndpoint is the url of one facilitator endpoint ("/verify",
// "/settle", "/supported") under the configured base url.
func x402FacilitatorEndpoint(c *X402Config, endpoint string) (*url.URL, error) {
	endpointUrl, err := url.Parse(strings.TrimRight(c.Facilitator.Url, "/") + endpoint)
	if err != nil || endpointUrl.Scheme == "" || endpointUrl.Host == "" {
		return nil, errors.New("facilitator.url is not an absolute url")
	}
	return endpointUrl, nil
}

// x402FacilitatorAuthorization is the Authorization header for one facilitator
// request: a fresh CDP JWT for exactly this method, host and path.
//
// The SDK accepts both kinds of CDP secret API key: Ed25519 (the default,
// base64 of the 64-byte private key) and ECDSA (an "EC PRIVATE KEY" PEM). Its
// errors name what is wrong with a key, never the key.
func x402FacilitatorAuthorization(c *X402Config, method string, endpointUrl *url.URL) (string, error) {
	token, err := auth.GenerateJWT(auth.JwtOptions{
		KeyID:         c.Facilitator.ApiKeyId,
		KeySecret:     c.Facilitator.ApiKeySecret,
		RequestMethod: method,
		RequestHost:   endpointUrl.Host,
		RequestPath:   endpointUrl.Path,
	})
	if err != nil {
		return "", fmt.Errorf("could not sign the facilitator request: %w", err)
	}
	return "Bearer " + token, nil
}

// x402FacilitatorDo sends one request to the facilitator and returns the
// status and body of its answer. Only a failure to get an answer is an error
// here; the caller judges the status.
func x402FacilitatorDo(
	ctx context.Context,
	c *X402Config,
	method string,
	endpoint string,
	request any,
	timeout time.Duration,
) (int, []byte, error) {
	// Refuse before any http. Every entry point is behind X402Enabled(), and
	// the loader turns x402 off when these are blank, but this is the function
	// that VERIFIES AND SETTLES MONEY, so it does not rely on a caller having
	// checked. With a blank url the request would go out as a relative path
	// and fail with "unsupported protocol scheme", a confusing way to learn
	// that a payment was never settled.
	if !x402FacilitatorConfigured(c) {
		return 0, nil, errX402FacilitatorNotConfigured
	}
	endpointUrl, err := x402FacilitatorEndpoint(c, endpoint)
	if err != nil {
		return 0, nil, err
	}

	var body io.Reader
	if request != nil {
		requestBody, err := json.Marshal(request)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(requestBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpointUrl.String(), body)
	if err != nil {
		return 0, nil, err
	}
	if request != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	authorization, err := x402FacilitatorAuthorization(c, method, endpointUrl)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", authorization)

	client := server.NewHttpClient(timeout)
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()

	resBody, err := io.ReadAll(io.LimitReader(res.Body, x402FacilitatorMaxBody))
	if err != nil {
		return 0, nil, err
	}
	return res.StatusCode, resBody, nil
}

// x402FacilitatorAnswer is a decoded /verify or /settle answer.
type x402FacilitatorAnswer interface {
	// rejected reports whether the answer is the scheme's structured
	// rejection of the payment
	rejected() bool
	// pending reports whether the answer is a settlement the facilitator
	// broadcast but could not confirm
	pending() bool
}

func (self *X402VerifyResponse) rejected() bool {
	return !self.IsValid && self.InvalidReason != ""
}

func (self *X402VerifyResponse) pending() bool {
	return false
}

func (self *X402SettleResponse) rejected() bool {
	return !self.Success && self.ErrorReason != ""
}

func (self *X402SettleResponse) pending() bool {
	return !self.Success && self.ErrorReason == x402SettlementPending && self.Transaction != ""
}

// x402FacilitatorPost posts a verify or settle request and decodes the answer.
//
// A 2xx is the answer. So is a 400 that carries the scheme's rejection: CDP
// answers a payment it finds invalid with 400 and {isValid: false,
// invalidReason} from /verify, {success: false, errorReason} from /settle,
// which is a verdict on the payment rather than a failure to reach one. And so
// is a settle answer of any status that says settlement_pending with the
// broadcast transaction: the money may move, so it must not be mistaken for a
// failure to reach the facilitator (the reference facilitator client reads
// any non-200 with an errorReason as the settle's outcome, x402-foundation/x402
// go/http/facilitator_client.go settleHTTP). Anything else is an error naming
// the codes of the facilitator's answer, for the log and never for the agent.
func x402FacilitatorPost(ctx context.Context, path string, request any, answer x402FacilitatorAnswer) error {
	status, body, err := x402FacilitatorDo(ctx, X402(), http.MethodPost, path, request, x402FacilitatorTimeout)
	if err != nil {
		return err
	}
	if 200 <= status && status < 300 {
		return json.Unmarshal(body, answer)
	}
	if json.Unmarshal(body, answer) == nil && (answer.pending() || status == http.StatusBadRequest && answer.rejected()) {
		return nil
	}
	return x402FacilitatorRefusal(path, status, body)
}

// The error of an answer that is no verdict: its status, its codes and its ids.
// The rest of it can name the payer, and is in no log (payment_refusal.go).
func x402FacilitatorRefusal(path string, status int, body []byte) error {
	return fmt.Errorf("facilitator %s: %d %s", path, status, server.PaymentRefusalBodyText(body, ""))
}

// x402FacilitatorRequest is what we send to /verify and /settle: the agent's
// signed payment plus the exact terms we quoted, both in the payment's protocol
// version, so the facilitator can check the payment matches what we asked for
// (specs/x402-specification-v1.md 7.1, specs/x402-specification-v2.md 7.1).
// The payment is the decoded PaymentPayload object, not the header string; the
// requirements are always ours (X402Accept for v1, X402AcceptV2 for v2), never
// the terms the agent says it accepted.
type x402FacilitatorRequest struct {
	X402Version         int `json:"x402Version"`
	PaymentPayload      any `json:"paymentPayload"`
	PaymentRequirements any `json:"paymentRequirements"`
}

// x402PreparedPayment is one payment ready for the facilitator: decoded,
// matched to the terms we quoted, and with those terms to check it against.
type x402PreparedPayment struct {
	// A spend reservation must follow a pending transaction to reconciliation.
	trackedSpend bool
	version      int
	// our name for the network
	network string
	// the atomic amount of the asset, as quoted
	amount string
	// *x402PaymentPayload (v1) or *x402PaymentPayloadV2 (v2), as forwarded
	payload any
	// X402Accept (v1) or X402AcceptV2 (v2): ours
	requirements any
}

func (self *x402PreparedPayment) facilitatorRequest() *x402FacilitatorRequest {
	return &x402FacilitatorRequest{
		X402Version:         self.version,
		PaymentPayload:      self.payload,
		PaymentRequirements: self.requirements,
	}
}

// X402Verify asks the facilitator whether a signed x402 v1 payment (an
// X-PAYMENT header) is valid for v1 terms we quoted. Verify BEFORE settling so
// a bad payment costs nothing. A payment the facilitator rejects is an answer
// (IsValid false, with its reason), not an error.
func X402Verify(ctx context.Context, payment string, requirements X402Accept) (*X402VerifyResponse, error) {
	if !x402FacilitatorConfigured(X402()) {
		return nil, errX402FacilitatorNotConfigured
	}
	prepared, err := x402PrepareV1PaymentFor(payment, requirements)
	if err != nil {
		return nil, err
	}
	return x402Verify(ctx, prepared)
}

func x402Verify(ctx context.Context, prepared *x402PreparedPayment) (*X402VerifyResponse, error) {
	verifyResponse := &X402VerifyResponse{}
	if err := x402FacilitatorPost(ctx, "/verify", prepared.facilitatorRequest(), verifyResponse); err != nil {
		return nil, err
	}
	return verifyResponse, nil
}

// X402Settle moves the funds of a signed x402 v1 payment. Only call this after
// X402Verify succeeds, and only grant the entitlement after this succeeds. A
// settlement the facilitator rejects is an answer (Success false, with its
// reason), not an error.
func X402Settle(ctx context.Context, payment string, requirements X402Accept) (*X402SettleResponse, error) {
	if !x402FacilitatorConfigured(X402()) {
		return nil, errX402FacilitatorNotConfigured
	}
	prepared, err := x402PrepareV1PaymentFor(payment, requirements)
	if err != nil {
		return nil, err
	}
	return x402Settle(ctx, prepared)
}

// x402Settle settles a prepared payment. An answer of settlement_pending is
// asked again exactly once with the same request, the way the reference
// resource servers do (x402-foundation/x402 go/server.go
// settleWithPendingRetry): a facilitator that remembers the broadcast
// reconciles against it instead of broadcasting a second transaction. If that
// second ask cannot be made, the first answer stands.
func x402Settle(ctx context.Context, prepared *x402PreparedPayment) (*X402SettleResponse, error) {
	request := prepared.facilitatorRequest()
	settleResponse := &X402SettleResponse{}
	if err := x402FacilitatorPost(ctx, "/settle", request, settleResponse); err != nil {
		return nil, err
	}
	if !settleResponse.pending() {
		return settleResponse, nil
	}
	glog.Infof(
		"[x402]settle answered %s for tx %s on %s; asking once more\n",
		x402SettlementPending, settleResponse.Transaction, prepared.network,
	)
	retryResponse := &X402SettleResponse{}
	if err := x402FacilitatorPost(ctx, "/settle", request, retryResponse); err != nil {
		glog.Errorf("[x402]settle retry for pending tx %s failed: %s\n", settleResponse.Transaction, err)
		return settleResponse, nil
	}
	return retryResponse, nil
}

// ----- the payment the agent signed -----

// x402PaymentPayload is the x402 v1 PaymentPayload. The X-PAYMENT header
// carries it as base64 of its JSON (specs/x402-specification-v1.md 5.2,
// specs/transports-v1/http.md), and /verify and /settle take it as a JSON
// object (spec 7.1). Payload is the scheme's signed data (an EIP-3009
// authorization and its signature on EVM, a partially signed transaction on
// Solana), passed through as the client sent it.
type x402PaymentPayload struct {
	X402Version int             `json:"x402Version"`
	Scheme      string          `json:"scheme"`
	Network     string          `json:"network"`
	Payload     json.RawMessage `json:"payload"`
}

// x402PaymentPayloadV2 is the x402 v2 PaymentPayload
// (specs/x402-specification-v2.md 5.2): the terms the client chose
// (`accepted`), what it signed for them (`payload`) and, optionally, the
// resource it was told it pays for. The PAYMENT-SIGNATURE header carries it as
// base64 of its JSON (specs/transports-v2/http.md), and /verify and /settle
// take it as a JSON object.
//
// Each part is forwarded to the facilitator exactly as the client sent it.
// Its `extensions` are not: this server declares none, and a facilitator
// should not act on extension data we never offered.
type x402PaymentPayloadV2 struct {
	X402Version int             `json:"x402Version"`
	Resource    json.RawMessage `json:"resource,omitempty"`
	Accepted    json.RawMessage `json:"accepted"`
	Payload     json.RawMessage `json:"payload"`
}

// x402Payment is a payment as a client presented it, in either protocol
// version, decoded but not yet matched to any terms.
type x402Payment struct {
	version int
	scheme  string
	// the network as the payment names it: a v1 name, or a v2 CAIP-2 id
	network string
	v1      *x402PaymentPayload
	v2      *x402PaymentPayloadV2
	// v2: the terms the client says it accepted, decoded for matching
	accepted *X402AcceptV2
}

// errX402PaymentMalformed marks a payment that is not a well-formed x402
// payment at all: the HTTP transport answers it 400 (specs/transports-v2/http.md
// and specs/transports-v1/http.md, "Error Handling": Invalid Payment).
var errX402PaymentMalformed = errors.New("x402 payment is malformed")

func x402Malformed(message string) error {
	return fmt.Errorf("%w: %s", errX402PaymentMalformed, message)
}

// x402MalformedText is the agent-facing text of a malformed payment: its
// reason, without the marker.
func x402MalformedText(err error) string {
	return strings.TrimPrefix(err.Error(), errX402PaymentMalformed.Error()+": ")
}

// x402DecodePayment reads a presented payment: the value of a
// PAYMENT-SIGNATURE (v2) or X-PAYMENT (v1) header, base64 of the
// PaymentPayload JSON. Either version is read from either header, since the
// version is in the payment itself. A payment that is not an x402 exact
// payment with a payload object is refused here, before it can reach the
// facilitator.
func x402DecodePayment(payment string) (*x402Payment, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(payment))
	if err != nil {
		return nil, x402Malformed("x402 payment is not base64")
	}
	return x402DecodePaymentJson(raw)
}

// x402DecodePaymentJson reads a PaymentPayload JSON object, as the MCP
// transport carries it in _meta["x402/payment"] (specs/transports-v2/mcp.md)
// and the HTTP transport inside its base64.
func x402DecodePaymentJson(raw []byte) (*x402Payment, error) {
	version := struct {
		X402Version *int `json:"x402Version"`
	}{}
	if err := json.Unmarshal(raw, &version); err != nil || version.X402Version == nil {
		return nil, x402Malformed("x402 payment is not an x402 PaymentPayload")
	}
	switch *version.X402Version {
	case X402VersionV1:
		return x402DecodePaymentV1(raw)
	case X402VersionV2:
		return x402DecodePaymentV2(raw)
	default:
		return nil, x402Malformed(fmt.Sprintf(
			"x402 payment is for x402 version %d; this server takes versions %d and %d",
			*version.X402Version, X402VersionV2, X402VersionV1,
		))
	}
}

func x402DecodePaymentV1(raw []byte) (*x402Payment, error) {
	paymentPayload := &x402PaymentPayload{}
	if err := json.Unmarshal(raw, paymentPayload); err != nil {
		return nil, x402Malformed("x402 payment is not an x402 PaymentPayload")
	}
	if paymentPayload.Scheme != "exact" {
		return nil, x402Malformed("x402 payment scheme is not exact")
	}
	if paymentPayload.Network == "" {
		return nil, x402Malformed("x402 payment names no network")
	}
	if !x402JsonObject(paymentPayload.Payload) {
		return nil, x402Malformed("x402 payment carries no payload")
	}
	return &x402Payment{
		version: X402VersionV1,
		scheme:  paymentPayload.Scheme,
		network: paymentPayload.Network,
		v1:      paymentPayload,
	}, nil
}

func x402DecodePaymentV2(raw []byte) (*x402Payment, error) {
	paymentPayload := &x402PaymentPayloadV2{}
	if err := json.Unmarshal(raw, paymentPayload); err != nil {
		return nil, x402Malformed("x402 payment is not an x402 PaymentPayload")
	}
	if !x402JsonObject(paymentPayload.Accepted) {
		return nil, x402Malformed("x402 payment names no accepted terms")
	}
	accepted := &X402AcceptV2{}
	if err := json.Unmarshal(paymentPayload.Accepted, accepted); err != nil {
		return nil, x402Malformed("x402 payment's accepted terms are not x402 PaymentRequirements")
	}
	if accepted.Scheme != "exact" {
		return nil, x402Malformed("x402 payment scheme is not exact")
	}
	if accepted.Network == "" {
		return nil, x402Malformed("x402 payment names no network")
	}
	if !x402JsonObject(paymentPayload.Payload) {
		return nil, x402Malformed("x402 payment carries no payload")
	}
	if len(bytes.TrimSpace(paymentPayload.Resource)) != 0 && !x402JsonObject(paymentPayload.Resource) &&
		string(bytes.TrimSpace(paymentPayload.Resource)) != "null" {
		return nil, x402Malformed("x402 payment's resource is not an x402 ResourceInfo")
	}
	if string(bytes.TrimSpace(paymentPayload.Resource)) == "null" {
		paymentPayload.Resource = nil
	}
	return &x402Payment{
		version:  X402VersionV2,
		scheme:   accepted.Scheme,
		network:  accepted.Network,
		v2:       paymentPayload,
		accepted: accepted,
	}, nil
}

// The amount a v1 EVM payment signed, in atomic units; false for any other
// payment: a v2 one names the terms it accepted, and a Solana one holds its
// amount in a transaction. It only picks the terms to check the payment
// against, which the facilitator does.
func x402SignedAmount(payment *x402Payment) (string, bool) {
	if payment.v1 == nil {
		return "", false
	}
	signed := struct {
		Authorization struct {
			Value string `json:"value"`
		} `json:"authorization"`
	}{}
	if err := json.Unmarshal(payment.v1.Payload, &signed); err != nil || signed.Authorization.Value == "" {
		return "", false
	}
	return signed.Authorization.Value, true
}

// x402JsonObject reports whether raw JSON is an object.
func x402JsonObject(raw json.RawMessage) bool {
	return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{"))
}

// x402PrepareV1PaymentFor decodes an x402 v1 payment and checks it was made
// for these v1 terms' scheme and network.
func x402PrepareV1PaymentFor(payment string, requirements X402Accept) (*x402PreparedPayment, error) {
	decoded, err := x402DecodePayment(payment)
	if err != nil {
		return nil, err
	}
	if decoded.version != X402VersionV1 {
		return nil, fmt.Errorf(
			"x402 payment is for x402 version %d; these terms are x402 version %d",
			decoded.version, X402VersionV1,
		)
	}
	if decoded.scheme != requirements.Scheme || decoded.network != requirements.Network {
		return nil, fmt.Errorf(
			"x402 payment is for %s on %s, not the quoted %s on %s",
			decoded.scheme, decoded.network, requirements.Scheme, requirements.Network,
		)
	}
	return &x402PreparedPayment{
		version:      X402VersionV1,
		network:      requirements.Network,
		amount:       requirements.MaxAmountRequired,
		payload:      decoded.v1,
		requirements: requirements,
	}, nil
}

// ----- the Solana fee payer, from /supported -----

// The SVM exact scheme quotes the facilitator's fee payer as extra.feePayer
// (specs/schemes/exact/scheme_exact_svm.md): the client builds its
// transaction with that account paying the network fee, and the facilitator
// co-signs as it at settlement. The facilitator also says which Solana
// transaction message versions it accepts, as extra.transactionVersions, and
// "the server MUST copy that value into PaymentRequirements.extra.
// transactionVersions" (same spec, 1.5). CDP advertises both in GET
// /supported, on each version's exact solana kind: the v1 kind names the
// network "solana", the v2 kind by its CAIP-2 id, and each version is quoted
// only with its own kind's fee payer. They change rarely, so the answer is
// cached per facilitator, at most one fetch is in flight, and a network whose
// fee payer is not known is not quoted in that version.
const (
	// how long a fetched answer is used before it is fetched again
	x402SupportedTtl = 10 * time.Minute
	// after a failed fetch, how long before another is tried
	x402SupportedRetryInterval = 30 * time.Second
	// A known fee payer keeps being quoted while refreshes fail, up to this
	// age. If it rotated meanwhile, the facilitator refuses the payment at
	// verify and nothing moves.
	x402SupportedMaxAge = time.Hour
)

// x402Now is the cache's clock; tests move it.
var x402Now = time.Now

// x402SupportedSvm is what the facilitator advertised for one version's exact
// kind on a Solana network: the extra a quote on it must carry.
type x402SupportedSvm struct {
	feePayer string
	// as advertised, each 0 or 1; nil when the kind did not say (the
	// accepted set is then [0], and the quote leaves the key out)
	transactionVersions []int
}

// extra is the part of a quote's extra this kind supplies.
func (self x402SupportedSvm) extra() map[string]any {
	extra := map[string]any{"feePayer": self.feePayer}
	if self.transactionVersions != nil {
		extra["transactionVersions"] = append([]int{}, self.transactionVersions...)
	}
	return extra
}

type x402SupportedEntry struct {
	// x402 version -> our network name -> the kind's Solana extra
	svm       map[int]map[string]x402SupportedSvm
	fetchTime time.Time
	failTime  time.Time
	fetching  bool
}

type x402SupportedCache struct {
	mutex sync.Mutex
	// by facilitator url
	entries map[string]*x402SupportedEntry
}

var x402Supported = &x402SupportedCache{
	entries: map[string]*x402SupportedEntry{},
}

// x402FeePayer is the facilitator's x402 v1 fee payer for a network, when one
// is known.
func x402FeePayer(c *X402Config, network string) (string, bool) {
	svm, ok := x402Supported.svm(c, X402VersionV1, network)
	return svm.feePayer, ok
}

// x402SupportedSvmFor is what one version's quote on a Solana network carries
// from the facilitator's /supported, when it is known.
func x402SupportedSvmFor(c *X402Config, version int, network string) (x402SupportedSvm, bool) {
	return x402Supported.svm(c, version, network)
}

func (self *x402SupportedCache) svm(c *X402Config, version int, network string) (x402SupportedSvm, bool) {
	entry, fetch := self.claimFetch(c)
	if fetch {
		// fetched without the lock: concurrent quotes keep using what is known
		svm, err := x402FetchSupportedRecovered(c)
		self.finishFetch(entry, svm, err)
	}
	return self.lookup(entry, version, network)
}

// claimFetch returns the facilitator's entry, and whether the caller should
// fetch it now: it is stale, the last failure is old enough to retry, and no
// fetch is already in flight.
func (self *x402SupportedCache) claimFetch(c *X402Config) (*x402SupportedEntry, bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	entry, ok := self.entries[c.Facilitator.Url]
	if !ok {
		entry = &x402SupportedEntry{}
		self.entries[c.Facilitator.Url] = entry
	}
	now := x402Now()
	stale := entry.fetchTime.IsZero() || x402SupportedTtl <= now.Sub(entry.fetchTime)
	retryable := entry.failTime.IsZero() || x402SupportedRetryInterval <= now.Sub(entry.failTime)
	if !stale || !retryable || entry.fetching {
		return entry, false
	}
	entry.fetching = true
	return entry, true
}

func (self *x402SupportedCache) finishFetch(entry *x402SupportedEntry, svm map[int]map[string]x402SupportedSvm, err error) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	entry.fetching = false
	if err != nil {
		entry.failTime = x402Now()
		glog.Errorf(
			"[x402]facilitator /supported failed; a network that needs its fee payer is quoted only while a known one is under %s old: %s\n",
			x402SupportedMaxAge, err,
		)
		return
	}
	entry.svm = svm
	entry.fetchTime = x402Now()
	entry.failTime = time.Time{}
}

func (self *x402SupportedCache) lookup(entry *x402SupportedEntry, version int, network string) (x402SupportedSvm, bool) {
	self.mutex.Lock()
	defer self.mutex.Unlock()

	if entry.fetchTime.IsZero() || x402SupportedMaxAge <= x402Now().Sub(entry.fetchTime) {
		return x402SupportedSvm{}, false
	}
	svm, ok := entry.svm[version][network]
	return svm, ok && svm.feePayer != ""
}

// x402FetchSupportedRecovered is x402FetchSupported on the quote path, where a
// panic must not take the quote down or leave the fetch claimed forever.
func x402FetchSupportedRecovered(c *X402Config) (svm map[int]map[string]x402SupportedSvm, err error) {
	defer func() {
		if r := recover(); r != nil {
			svm, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return x402FetchSupported(c)
}

// x402SupportedKind is one entry of the facilitator's GET /supported answer
// (specs/x402-specification-v2.md 7.3). Extra is kept raw, so its integers can
// be told apart from anything else.
type x402SupportedKind struct {
	X402Version int                        `json:"x402Version"`
	Scheme      string                     `json:"scheme"`
	Network     string                     `json:"network"`
	Extra       map[string]json.RawMessage `json:"extra,omitempty"`
}

// x402SupportedKindSvm reads a Solana exact kind's extra: a fee payer that is
// a Solana address, and transactionVersions when present. Entries "MUST be the
// JSON integers 0 and 1 only", and a field with anything else is invalid and
// fails closed (scheme_exact_svm.md 1.5), so such a kind is not used at all.
func x402SupportedKindSvm(kind x402SupportedKind) (x402SupportedSvm, bool) {
	feePayer := ""
	if err := json.Unmarshal(kind.Extra["feePayer"], &feePayer); err != nil || !x402AddressValid(x402AddressSolana, feePayer) {
		return x402SupportedSvm{}, false
	}
	svm := x402SupportedSvm{feePayer: feePayer}
	if raw, ok := kind.Extra["transactionVersions"]; ok {
		entries := []json.RawMessage{}
		if err := json.Unmarshal(raw, &entries); err != nil {
			return x402SupportedSvm{}, false
		}
		svm.transactionVersions = []int{}
		for _, entry := range entries {
			switch string(bytes.TrimSpace(entry)) {
			case "0":
				svm.transactionVersions = append(svm.transactionVersions, 0)
			case "1":
				svm.transactionVersions = append(svm.transactionVersions, 1)
			default:
				return x402SupportedSvm{}, false
			}
		}
	}
	return svm, true
}

// x402FetchSupported asks the facilitator for the Solana extra of each exact
// kind it supports, by protocol version and our network name. Only the
// networks we quote are kept: a v1 kind by its name, a v2 kind by its CAIP-2
// id.
func x402FetchSupported(c *X402Config) (map[int]map[string]x402SupportedSvm, error) {
	ctx, cancel := context.WithTimeout(context.Background(), x402SupportedTimeout)
	defer cancel()

	status, body, err := x402FacilitatorDo(ctx, c, http.MethodGet, "/supported", nil, x402SupportedTimeout)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, x402FacilitatorRefusal("/supported", status, body)
	}
	supported := struct {
		Kinds []x402SupportedKind `json:"kinds"`
	}{}
	if err := json.Unmarshal(body, &supported); err != nil {
		return nil, fmt.Errorf("facilitator /supported answered something other than kinds: %w", err)
	}

	svm := map[int]map[string]x402SupportedSvm{
		X402VersionV1: {},
		X402VersionV2: {},
	}
	for _, kind := range supported.Kinds {
		if kind.Scheme != "exact" {
			continue
		}
		network := ""
		switch kind.X402Version {
		case X402VersionV1:
			if _, ok := x402Caip2Network(kind.Network); ok {
				network = kind.Network
			}
		case X402VersionV2:
			network, _ = x402NetworkForCaip2(kind.Network)
		}
		if network == "" {
			continue
		}
		if token, err := x402TokenFor(network, X402AssetUsdc); err != nil || !token.feePayerRequired {
			continue
		}
		if kindSvm, ok := x402SupportedKindSvm(kind); ok {
			svm[kind.X402Version][network] = kindSvm
		}
	}

	// a configured network the facilitator gave no fee payer for is not
	// quoted in that version; say so once per fetch rather than once per quote
	for _, network := range c.Networks {
		token, err := x402TokenFor(network, c.Asset)
		if err != nil || !token.feePayerRequired {
			continue
		}
		for _, version := range []int{X402VersionV2, X402VersionV1} {
			if _, ok := svm[version][network]; !ok {
				glog.Errorf(
					"[x402]facilitator /supported names no usable x402 v%d fee payer for %s; %s is not quoted in v%d\n",
					version, network, network, version,
				)
			}
		}
	}
	return svm, nil
}
