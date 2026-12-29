package mcp

// The fetch tool's x402 path, end to end, over the real stack.
//
// fetch offers an agent a data pack when its network is out of data, the Team
// month at the plan's proxy cap once x402 sells it, and never the Pro month
// (owner 2026-12-18: "Team month, once it ships"). Here a free network at its
// plan's limit of one hosted proxy is told so in plain words, with no terms;
// then a free network out of data asks fetch for a page, is quoted a data
// pack, pays, and gets the page. The paid call crosses every layer a paying
// agent's call crosses: an MCP client over streamable HTTP, the OAuth resource
// server, the fetch tool, controller.X402TermsFor, controller.X402Purchase
// against a facilitator, the data grant in Postgres, a newly provisioned hosted
// proxy, the real proxy ingress, and the local provider's egress to the test
// web server.
//
// The client side does what an x402 MCP client does (x402-foundation/x402
// typescript/packages/mcp and go/mcp/client.go): it reads the PaymentRequired
// from the error result's structuredContent, else from content[0].text; signs
// an EIP-3009 transferWithAuthorization for the quoted accept with EIP-712;
// and repeats the identical call with the PaymentPayload in
// _meta["x402/payment"].
//
// Payments here are local only. The payer key is generated for the test and
// holds nothing. The facilitator is an httptest server that checks the payment
// against the requirements and recovers the EIP-712 signer the way the exact
// EVM scheme's verify does, then "settles" by answering a synthetic
// transaction: it contacts no chain and moves nothing. Recording in Stripe is
// off. Nothing leaves the machine.

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	urSession "github.com/urnetwork/server/session"
)

// A synthetic settlement address on Base, in the network's form.
var fetchX402TestPayTo = "0x" + strings.Repeat("b1", 20)

// The EIP-712 types of an EIP-3009 transferWithAuthorization (the exact EVM
// scheme, specs/schemes/exact/scheme_exact_evm.md).
const (
	fetchX402TestDomainType = "EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"
	fetchX402TestAuthType   = "TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"
)

type fetchX402TestAuthorization struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Value       string `json:"value"`
	ValidAfter  string `json:"validAfter"`
	ValidBefore string `json:"validBefore"`
	Nonce       string `json:"nonce"`
}

type fetchX402TestEvmPayload struct {
	Signature     string                     `json:"signature"`
	Authorization fetchX402TestAuthorization `json:"authorization"`
}

// The x402 v2 PaymentPayload an x402 MCP client sends in _meta["x402/payment"].
type fetchX402TestPaymentPayload struct {
	X402Version int                          `json:"x402Version"`
	Resource    *controller.X402ResourceInfo `json:"resource,omitempty"`
	Accepted    controller.X402AcceptV2      `json:"accepted"`
	Payload     fetchX402TestEvmPayload      `json:"payload"`
}

// What /verify and /settle receive (specs/x402-specification-v2.md 7.1).
type fetchX402TestFacilitatorRequest struct {
	X402Version         int                         `json:"x402Version"`
	PaymentPayload      fetchX402TestPaymentPayload `json:"paymentPayload"`
	PaymentRequirements controller.X402AcceptV2     `json:"paymentRequirements"`
}

// fetchX402TestUintWord is a uint256 as one 32-byte word of an EIP-712
// struct encoding.
func fetchX402TestUintWord(t testing.TB, decimal string) []byte {
	t.Helper()
	value, ok := new(big.Int).SetString(decimal, 10)
	if !ok || value.Sign() < 0 {
		t.Fatalf("%q is not a uint256", decimal)
	}
	return common.LeftPadBytes(value.Bytes(), 32)
}

// fetchX402TestDigest is the EIP-712 digest a transferWithAuthorization for
// these requirements signs: the token's domain (its name and version from the
// requirements' extra, the chain from the CAIP-2 network, the token as the
// verifying contract) and the authorization.
func fetchX402TestDigest(t testing.TB, requirements controller.X402AcceptV2, authorization fetchX402TestAuthorization) ([]byte, error) {
	t.Helper()
	chainId, ok := strings.CutPrefix(requirements.Network, "eip155:")
	if !ok {
		return nil, fmt.Errorf("network %q is not an EVM chain", requirements.Network)
	}
	name, _ := requirements.Extra["name"].(string)
	version, _ := requirements.Extra["version"].(string)
	if name == "" || version == "" {
		return nil, fmt.Errorf("the requirements' extra carries no EIP-712 domain")
	}
	for _, address := range []string{requirements.Asset, authorization.From, authorization.To} {
		if !common.IsHexAddress(address) {
			return nil, fmt.Errorf("%q is not an address", address)
		}
	}
	nonce, err := hexutil.Decode(authorization.Nonce)
	if err != nil || len(nonce) != 32 {
		return nil, fmt.Errorf("the nonce is not 32 bytes")
	}
	addressWord := func(address string) []byte {
		return common.LeftPadBytes(common.HexToAddress(address).Bytes(), 32)
	}
	domainSeparator := crypto.Keccak256(
		crypto.Keccak256([]byte(fetchX402TestDomainType)),
		crypto.Keccak256([]byte(name)),
		crypto.Keccak256([]byte(version)),
		fetchX402TestUintWord(t, chainId),
		addressWord(requirements.Asset),
	)
	structHash := crypto.Keccak256(
		crypto.Keccak256([]byte(fetchX402TestAuthType)),
		addressWord(authorization.From),
		addressWord(authorization.To),
		fetchX402TestUintWord(t, authorization.Value),
		fetchX402TestUintWord(t, authorization.ValidAfter),
		fetchX402TestUintWord(t, authorization.ValidBefore),
		nonce,
	)
	return crypto.Keccak256([]byte{0x19, 0x01}, domainSeparator, structHash), nil
}

// fetchX402TestSign is the agent's side: an EIP-3009 authorization of exactly
// the quoted amount to the quoted address, valid now, signed with the payer's
// key, as the x402 v2 PaymentPayload for the accept it chose.
func fetchX402TestSign(
	t testing.TB,
	payer *ecdsa.PrivateKey,
	paymentRequired *controller.X402PaymentRequiredV2,
	accepted controller.X402AcceptV2,
) *fetchX402TestPaymentPayload {
	t.Helper()
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	authorization := fetchX402TestAuthorization{
		From:        crypto.PubkeyToAddress(payer.PublicKey).Hex(),
		To:          accepted.PayTo,
		Value:       accepted.Amount,
		ValidAfter:  strconv.FormatInt(now-600, 10),
		ValidBefore: strconv.FormatInt(now+int64(accepted.MaxTimeoutSeconds), 10),
		Nonce:       hexutil.Encode(nonce),
	}
	digest, err := fetchX402TestDigest(t, accepted, authorization)
	if err != nil {
		t.Fatalf("the quoted accept cannot be signed: %v", err)
	}
	signature, err := crypto.Sign(digest, payer)
	if err != nil {
		t.Fatal(err)
	}
	// Ethereum's recovery id
	signature[64] += 27
	resource := paymentRequired.Resource
	return &fetchX402TestPaymentPayload{
		X402Version: 2,
		Resource:    &resource,
		Accepted:    accepted,
		Payload: fetchX402TestEvmPayload{
			Signature:     hexutil.Encode(signature),
			Authorization: authorization,
		},
	}
}

// A facilitator that verifies like the exact EVM scheme and settles nothing.
type fetchX402TestFacilitator struct {
	t      testing.TB
	server *httptest.Server
	// the base url to configure; the facilitator lives under a path, as CDP's does
	url string

	mutex       sync.Mutex
	verifies    int
	settles     int
	refusals    []string
	settled     map[string]bool
	transaction string
}

func newFetchX402TestFacilitator(t testing.TB) *fetchX402TestFacilitator {
	f := &fetchX402TestFacilitator{
		t:       t,
		settled: map[string]bool{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	f.url = f.server.URL + "/platform/v2/x402"
	return f
}

func (self *fetchX402TestFacilitator) close() {
	self.server.Close()
}

// check is the verify of the exact EVM scheme: the payment is for exactly the
// requirements, by an authorization of their amount to their address, valid
// now, and signed by its from address. It returns the payer, or the x402
// error code that refuses it.
func (self *fetchX402TestFacilitator) check(request *fetchX402TestFacilitatorRequest) (string, string) {
	requirements := request.PaymentRequirements
	accepted := request.PaymentPayload.Accepted
	authorization := request.PaymentPayload.Payload.Authorization
	if request.X402Version != 2 || request.PaymentPayload.X402Version != 2 {
		return "", "invalid_x402_version"
	}
	if requirements.Scheme != "exact" || accepted.Scheme != requirements.Scheme ||
		accepted.Network != requirements.Network || accepted.Amount != requirements.Amount ||
		accepted.Asset != requirements.Asset || accepted.PayTo != requirements.PayTo {
		return "", "invalid_payment_requirements"
	}
	if !strings.EqualFold(authorization.To, requirements.PayTo) {
		return "", "invalid_exact_evm_payload_recipient_mismatch"
	}
	if authorization.Value != requirements.Amount {
		return "", "invalid_exact_evm_payload_authorization_value"
	}
	now := time.Now().Unix()
	validAfter, _ := strconv.ParseInt(authorization.ValidAfter, 10, 64)
	validBefore, _ := strconv.ParseInt(authorization.ValidBefore, 10, 64)
	if now < validAfter || validBefore <= now {
		return "", "invalid_exact_evm_payload_authorization_valid_before"
	}
	digest, err := fetchX402TestDigest(self.t, requirements, authorization)
	if err != nil {
		return "", "invalid_exact_evm_payload_signature"
	}
	signature, err := hexutil.Decode(request.PaymentPayload.Payload.Signature)
	if err != nil || len(signature) != 65 || signature[64] < 27 {
		return "", "invalid_exact_evm_payload_signature"
	}
	signature = append([]byte(nil), signature...)
	signature[64] -= 27
	publicKey, err := crypto.SigToPub(digest, signature)
	if err != nil || crypto.PubkeyToAddress(*publicKey) != common.HexToAddress(authorization.From) {
		return "", "invalid_exact_evm_payload_signature"
	}
	return common.HexToAddress(authorization.From).Hex(), ""
}

func (self *fetchX402TestFacilitator) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	answer := func(value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	// the server signs each request with its CDP key; the controller's own
	// tests check the token, this one only that there is one
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
		http.Error(w, `{"errorType":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	request := &fetchX402TestFacilitatorRequest{}
	if r.Method != http.MethodPost || json.Unmarshal(body, request) != nil {
		http.Error(w, `{"errorType":"not_found"}`, http.StatusNotFound)
		return
	}
	payer, refusal := self.check(request)

	self.mutex.Lock()
	defer self.mutex.Unlock()
	nonce := strings.ToLower(request.PaymentPayload.Payload.Authorization.Nonce)
	switch r.URL.Path {
	case "/platform/v2/x402/verify":
		self.verifies += 1
		if refusal == "" && self.settled[nonce] {
			refusal = "invalid_exact_evm_payload_authorization_nonce_used"
		}
		if refusal != "" {
			self.refusals = append(self.refusals, refusal)
			answer(map[string]any{"isValid": false, "invalidReason": refusal, "payer": payer})
			return
		}
		answer(map[string]any{"isValid": true, "payer": payer})
	case "/platform/v2/x402/settle":
		self.settles += 1
		if refusal == "" && self.settled[nonce] {
			refusal = "invalid_exact_evm_payload_authorization_nonce_used"
		}
		if refusal != "" {
			self.refusals = append(self.refusals, refusal)
			answer(map[string]any{"success": false, "errorReason": refusal, "network": request.PaymentRequirements.Network, "payer": payer})
			return
		}
		self.settled[nonce] = true
		// a synthetic transaction hash, derived from the authorization
		self.transaction = hexutil.Encode(crypto.Keccak256([]byte(nonce)))
		answer(map[string]any{
			"success":     true,
			"transaction": self.transaction,
			"network":     request.PaymentRequirements.Network,
			"payer":       payer,
		})
	default:
		http.Error(w, `{"errorType":"not_found"}`, http.StatusNotFound)
	}
}

func (self *fetchX402TestFacilitator) counts() (verifies int, settles int, refusals []string, transaction string) {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.verifies, self.settles, append([]string(nil), self.refusals...), self.transaction
}

// fetchX402TestConfig is x402 turned on for Base USDC against the facilitator,
// with a CDP key generated for the test.
func fetchX402TestConfig(t testing.TB, facilitatorUrl string) *controller.X402Config {
	_, cdpKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &controller.X402Config{
		Enabled:       true,
		PayTo:         map[string]string{controller.X402NetworkBase: fetchX402TestPayTo},
		Networks:      []string{controller.X402NetworkBase},
		Asset:         controller.X402AssetUsdc,
		MaxPaymentUsd: 100,
	}
	c.Facilitator.Url = facilitatorUrl
	c.Facilitator.ApiKeyId = "00000000-0000-4000-8000-0000000000e1"
	c.Facilitator.ApiKeySecret = base64.StdEncoding.EncodeToString(cdpKey)
	// the Pro month, as x402.yml's skus lists it today, which no agent is
	// offered; the data packs are pro.yml's (the test's prices);
	// the sku config's type is the controller's own, so it is decoded as the
	// vault loader decodes it
	if err := json.Unmarshal([]byte(`{"pro_1month":{}}`), &c.Skus); err != nil {
		t.Fatal(err)
	}
	return c
}

// fetchX402TestPaymentRequired reads a result the way an x402 MCP client
// does: an error result whose structuredContent holds x402Version and
// accepts, else whose content[0].text is that JSON. It returns the terms and
// where they were found, or nil when the result asks for no payment.
func fetchX402TestPaymentRequired(t testing.TB, result *mcpsdk.CallToolResult) (*controller.X402PaymentRequiredV2, string) {
	t.Helper()
	if !result.IsError {
		return nil, ""
	}
	read := func(raw []byte) *controller.X402PaymentRequiredV2 {
		probe := map[string]any{}
		if json.Unmarshal(raw, &probe) != nil || probe["x402Version"] == nil || probe["accepts"] == nil {
			return nil
		}
		paymentRequired := &controller.X402PaymentRequiredV2{}
		if json.Unmarshal(raw, paymentRequired) != nil {
			return nil
		}
		return paymentRequired
	}
	if result.StructuredContent != nil {
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if paymentRequired := read(raw); paymentRequired != nil {
			return paymentRequired, "structuredContent"
		}
	}
	if 0 < len(result.Content) {
		if text, ok := result.Content[0].(*mcpsdk.TextContent); ok {
			if paymentRequired := read([]byte(text.Text)); paymentRequired != nil {
				return paymentRequired, "content"
			}
		}
	}
	return nil, ""
}

func TestFetchX402PaymentRequiredPayRetrySucceeds(t *testing.T) {
	if testing.Short() {
		return
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		stack := setupFetchTestStack(t)
		defer stack.close()
		defer useFetchTestStack(stack)()
		ctx := stack.ctx

		// ---- x402 on, against the local facilitator --------------------------------
		facilitator := newFetchX402TestFacilitator(t)
		defer facilitator.close()
		controller.SetX402Config(fetchX402TestConfig(t, facilitator.url))
		defer controller.SetX402Config(nil)
		// the settle transaction is synthetic: never book it in Stripe
		defer controller.Testing_SetX402StripeRecordEnabled(func() bool { return false })()
		// the data packs sold over x402 at the test's prices, whatever this
		// environment's pro.yml says: the 256 GiB pack is the smallest
		defer model.Testing_SetSkuPrices(5, 600*model.Gib, []model.ProDataCodeSku{
			{Sku: "data_256gib", Data: 256 * model.Gib, PriceUsd: 0.75, Rails: []string{model.DataRailX402}},
			{Sku: "data_1tib", Data: model.Tib, PriceUsd: 3, Rails: []string{model.DataRailX402}},
		})()
		// and how long a pack lasts: without a pro.yml it would end as it starts
		proConfig := model.Pro()
		previousDataCodeDuration := proConfig.DataCodeDuration
		proConfig.DataCodeDuration = 365 * 24 * time.Hour
		defer func() { proConfig.DataCodeDuration = previousDataCodeDuration }()
		// the plans' hosted proxy caps as production has them
		defer model.Testing_SetProxyClientLimits(1, 20)()

		payer, err := crypto.GenerateKey()
		connect.AssertEqual(t, err, nil)

		// ---- a free network at its cap of one hosted proxy ------------------------
		networkId := server.NewId()
		userId := server.NewId()
		networkName := fmt.Sprintf("x402-mcp-%s", networkId)
		model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
		fetchTestRedeemBalance(t, ctx, networkId, fetchTestInitialBalance)
		connect.AssertEqual(t, model.IsProFresh(ctx, &networkId), false)

		// a proxy the network made somewhere else (not with fetch, so fetch
		// cannot reuse it) holds the free plan's one hosted proxy
		ownerSession := urSession.NewLocalClientSession(ctx, "", urSession.NewByJwt(networkId, userId, networkName, false, false))
		defer ownerSession.Cancel()
		held, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{
			Description: "held proxy",
			DeviceSpec:  "x402-e2e-held",
			ProxyConfig: &model.ProxyConfig{
				InitialDeviceState: &model.ExtendedProxyDeviceState{
					ProxyDeviceState: model.ProxyDeviceState{
						Location: &sdk.ConnectLocation{
							ConnectLocationId: &sdk.ConnectLocationId{BestAvailable: true},
						},
					},
				},
			},
		}, ownerSession)
		connect.AssertEqual(t, err, nil)
		if held.Error != nil || held.ProxyConfigResult == nil {
			t.Fatalf("the held proxy was not created: %+v", held.Error)
		}

		// ---- agents connected with OAuth tokens -----------------------------------
		// the fixture vault holds no auth.yml: a signer of the test's own mints
		// the tokens and the resource server verifies them
		restoreSigner, err := oauth.Testing_InstallSigner()
		connect.AssertEqual(t, err, nil)
		defer restoreSigner()
		connectAgent := func(networkId server.Id, userId server.Id) (*mcpsdk.ClientSession, func()) {
			return connectFetchTestClient(t, ctx, stack, fetchTestClientOptions{
				connect: func(serverUrl string, cleanupServer func()) *mcpsdk.ClientSession {
					// minted here, by the signer that connectFetchTestClient installs
					accessToken, _, err := oauth.MintAccessToken(&oauth.MintAccessTokenArgs{
						UserId:    userId,
						NetworkId: networkId,
						ClientId:  fetchTestOAuthClientId,
						Audience:  McpResource,
						Scopes:    []string{oauth.ScopeMcpRead, oauth.ScopeMcpFetch},
					})
					connect.AssertEqual(t, err, nil)
					return connectTestClientWithToken(t, ctx, serverUrl, accessToken)
				},
			})
		}

		// a location the network holds no fetch proxy for: the provider itself
		args := map[string]any{
			"url":               stack.webUrl + "/",
			"location":          stack.providerClientId.String(),
			"include_resources": includeResourcesNone,
		}

		// ---- 0. at the proxy cap: the plain refusal, no plan's terms -------------
		capSession, capCleanup := connectAgent(networkId, userId)
		capped, err := capSession.CallTool(ctx, &mcpsdk.CallToolParams{Name: "fetch", Arguments: args})
		connect.AssertEqual(t, err, nil)
		capCleanup()
		connect.AssertEqual(t, capped.IsError, true)
		if terms, _ := fetchX402TestPaymentRequired(t, capped); terms != nil {
			t.Fatalf("the proxy cap quoted a plan's x402 terms: %s", errorText(capped))
		}
		cappedOut := &FetchResult{}
		connect.AssertEqual(t, unmarshalStructured(t, capped, cappedOut), nil)
		connect.AssertEqual(t, cappedOut.NextStep, MsgFetchProxyLimitNextStep)
		connect.AssertEqual(t, strings.Contains(errorText(capped), "pro_1month"), false)
		connect.AssertEqual(t, strings.Contains(errorText(capped), "UR Pro"), false)
		verifies, settles, _, _ := facilitator.counts()
		connect.AssertEqual(t, verifies, 0)
		connect.AssertEqual(t, settles, 0)

		// ---- a free network out of data, at none of its caps ---------------------
		networkId = server.NewId()
		userId = server.NewId()
		networkName = fmt.Sprintf("x402-mcp-dry-%s", networkId)
		model.Testing_CreateNetwork(ctx, networkId, networkName, userId)
		connect.AssertEqual(t, model.GetActiveTransferBalanceByteCount(ctx, networkId), model.ByteCount(0))
		session, cleanup := connectAgent(networkId, userId)
		defer cleanup()

		// ---- 1. the call is answered with the x402 MCP PaymentRequired ------------
		refused, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "fetch", Arguments: args})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, refused.IsError, true)
		paymentRequired, foundIn := fetchX402TestPaymentRequired(t, refused)
		if paymentRequired == nil {
			t.Fatalf("the refusal carries no x402 terms: %s", errorText(refused))
		}
		// where the transport puts the terms (specs/transports-v2/mcp.md), and
		// where next_step and the v1 payment_required are; content[0].text
		// alone loses both
		if foundIn != "structuredContent" {
			t.Fatalf("the x402 terms are only in %s: the result has no structured content", foundIn)
		}
		refusedOut := &FetchResult{}
		connect.AssertEqual(t, unmarshalStructured(t, refused, refusedOut), nil)
		connect.AssertEqual(t, refusedOut.PaymentRequired != nil, true)
		connect.AssertEqual(t, strings.Contains(refusedOut.NextStep, `_meta["x402/payment"]`), true)
		// the smallest pack, which a client at its $1 default cap can pay
		connect.AssertEqual(t, strings.Contains(refusedOut.NextStep, "$0.75"), true)
		connect.AssertEqual(t, strings.Contains(refusedOut.NextStep, "over $1"), false)
		// and content[0].text is the same terms, for a client that reads it there
		textTerms := &controller.X402PaymentRequiredV2{}
		connect.AssertEqual(t, json.Unmarshal([]byte(refused.Content[0].(*mcpsdk.TextContent).Text), textTerms), nil)
		connect.AssertEqual(t, textTerms.Accepts, paymentRequired.Accepts)
		// the Bazaar's discovery of the tool
		bazaar, _ := paymentRequired.Extensions["bazaar"].(map[string]any)
		connect.AssertNotEqual(t, bazaar, nil)

		connect.AssertEqual(t, paymentRequired.X402Version, 2)
		connect.AssertEqual(t, paymentRequired.Resource.Url, fetchX402Resource)
		connect.AssertEqual(t, len(paymentRequired.Accepts), 1)
		accepted := paymentRequired.Accepts[0]
		connect.AssertEqual(t, accepted.Scheme, "exact")
		connect.AssertEqual(t, accepted.Network, "eip155:8453")
		connect.AssertEqual(t, accepted.Amount, "750000")
		connect.AssertEqual(t, accepted.PayTo, fetchX402TestPayTo)
		connect.AssertEqual(t, accepted.Asset, "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913")
		verifies, settles, _, _ = facilitator.counts()
		connect.AssertEqual(t, verifies, 0)
		connect.AssertEqual(t, settles, 0)

		// ---- 2. the agent signs, 3. and repeats the identical call ---------------
		payment := fetchX402TestSign(t, payer, paymentRequired, accepted)
		paid, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
			Name:      "fetch",
			Arguments: args,
			Meta:      mcpsdk.Meta{"x402/payment": payment},
		})
		connect.AssertEqual(t, err, nil)

		verifies, settles, refusals, transaction := facilitator.counts()
		if 0 < len(refusals) {
			t.Fatalf("the facilitator refused the payment: %v", refusals)
		}
		connect.AssertEqual(t, verifies, 1)
		connect.AssertEqual(t, settles, 1)
		if again, _ := fetchX402TestPaymentRequired(t, paid); again != nil {
			t.Fatalf("the paid call was asked to pay again: %s", errorText(paid))
		}

		// the settlement comes back in _meta["x402/payment-response"]
		settlementValue, ok := paid.Meta["x402/payment-response"]
		if !ok {
			t.Fatalf("the paid call carries no settlement: %s", errorText(paid))
		}
		settlementJson, err := json.Marshal(settlementValue)
		connect.AssertEqual(t, err, nil)
		settlement := map[string]any{}
		connect.AssertEqual(t, json.Unmarshal(settlementJson, &settlement), nil)
		connect.AssertEqual(t, settlement["success"], true)
		connect.AssertEqual(t, settlement["transaction"], transaction)
		connect.AssertEqual(t, settlement["network"], "eip155:8453")
		connect.AssertEqual(t, settlement["payer"], crypto.PubkeyToAddress(payer.PublicKey).Hex())

		// the network holds the pack now, by this payment, and is not Pro
		connect.AssertEqual(t, model.GetActiveTransferBalanceByteCount(ctx, networkId) <= 256*model.Gib, true)
		connect.AssertEqual(t, 0 < model.GetActiveTransferBalanceByteCount(ctx, networkId), true)
		connect.AssertEqual(t, model.IsProFresh(ctx, &networkId), false)

		// ---- 4. success: the page, through a proxy provisioned for the call -------
		result, out := paid, &FetchResult{}
		if paid.IsError {
			// the paid call provisioned the proxy, and its device can be
			// slower to reach the provider than the call's budget, as on any
			// first call after a proxy is created. The calls after it carry
			// no payment: the network has data and fetch reuses that proxy.
			t.Logf("the paid call settled and provisioned the proxy, then: %s", errorText(paid))
			result, out = fetchX402TestUntilOk(t, ctx, session, args, 120*time.Second)
		} else {
			connect.AssertEqual(t, unmarshalStructured(t, paid, out), nil)
		}
		connect.AssertEqual(t, out.Status, 200)
		connect.AssertEqual(t, strings.Contains(errorText(result), fetchTestPageMarker), true)

		// through a fetch proxy of this network, not the other network's held one
		handle := &sealedProxyHandle{}
		binding := identityStateBinding(userId.String(), networkId, fetchTestOAuthClientId, McpResource)
		connect.AssertEqual(t, unseal(sealLabelProxy, binding, out.SignedProxyId, handle), nil)
		proxyId, err := model.ParseSignedProxyId(handle.SignedProxyId)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, proxyId, held.ProxyConfigResult.ProxyClient.ProxyId)
		proxyClient, err := model.GetProxyClient(ctx, proxyId)
		connect.AssertEqual(t, err, nil)
		owner := model.GetNetworkClient(ctx, proxyClient.ClientId)
		connect.AssertEqual(t, owner.NetworkId, networkId)

		// one payment, settled once, and nothing asked again
		verifies, settles, refusals, _ = facilitator.counts()
		connect.AssertEqual(t, verifies, 1)
		connect.AssertEqual(t, settles, 1)
		connect.AssertEqual(t, len(refusals), 0)

		// the same payment presented again buys nothing more: the
		// facilitator refuses the used authorization, and the call is
		// answered as payment required with the reason
		replayed, err := session.CallTool(ctx, &mcpsdk.CallToolParams{
			Name:      "fetch",
			Arguments: args,
			Meta:      mcpsdk.Meta{"x402/payment": payment},
		})
		connect.AssertEqual(t, err, nil)
		replayTerms, _ := fetchX402TestPaymentRequired(t, replayed)
		if replayTerms == nil {
			t.Fatalf("a replayed payment was not refused with terms: %s", errorText(replayed))
		}
		connect.AssertEqual(t, replayTerms.Error, "invalid_exact_evm_payload_authorization_nonce_used")
		_, settles, _, _ = facilitator.counts()
		connect.AssertEqual(t, settles, 1)
		connect.AssertEqual(t, model.IsProFresh(ctx, &networkId), false)
	})
}

// fetchX402TestUntilOk calls fetch without a payment until it succeeds. A
// result that asks for a payment fails the test at once: after a settled
// payment, nothing may ask for another.
func fetchX402TestUntilOk(
	t testing.TB,
	ctx context.Context,
	session *mcpsdk.ClientSession,
	args map[string]any,
	timeout time.Duration,
) (*mcpsdk.CallToolResult, *FetchResult) {
	endTime := time.Now().Add(timeout)
	for {
		result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "fetch", Arguments: args})
		connect.AssertEqual(t, err, nil)
		if terms, _ := fetchX402TestPaymentRequired(t, result); terms != nil {
			t.Fatalf("a call after the payment was asked to pay: %s", errorText(result))
		}
		if !result.IsError {
			out := &FetchResult{}
			connect.AssertEqual(t, unmarshalStructured(t, result, out), nil)
			return result, out
		}
		if endTime.Before(time.Now()) {
			t.Fatalf("fetch did not succeed within %s after the payment: %s", timeout, errorText(result))
		}
		select {
		case <-ctx.Done():
			t.Fatalf("context done waiting for fetch")
		case <-time.After(2 * time.Second):
		}
	}
}
