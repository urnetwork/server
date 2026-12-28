//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-1's search gateway: computetest's fake gateway and chain, a payer with test money on it, the signer that
// searchsigner would be, and a device's search client over them that asks the world's own broker.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// A search's price at the gateway, in USDC's 6 decimals, and what the network is charged for it, 1.2 times that.
	userTool1Amount = 10_000
	userTool1Price  = 12_000_000
)

type userTool1Gateway struct {
	base     *computetest.FakeBase
	parallel *computetest.FakeParallel
	payer    *computetest.FakeEvmKey
	signer   hpke.PrivateKey
	line     *sidecar.WebSearchPolicyLine
	settings *sidecar.WebSearchSettings
	funds    *big.Int
}

func newUserTool1Gateway(t testing.TB, world *computeLedgerWorld) *userTool1Gateway {
	t.Helper()
	base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: world.clock, Seed: "tool-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	parallel, err := computetest.NewFakeParallel(&computetest.FakeParallelArgs{Base: base, Clock: world.clock, Seed: "tool-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parallel.Close)
	seed := sha256.Sum256([]byte("tool-1 fixture signer"))
	signer, err := hpke.MLKEM768X25519().DeriveKeyPair(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	payer, funds := computetest.NewFakeEvmKey("tool-1", "payer"), big.NewInt(1_000_000)
	base.Fund(payer.Address(), funds)
	return &userTool1Gateway{base: base, parallel: parallel, payer: payer, signer: signer, funds: funds, settings: sidecar.DefaultWebSearchSettings(),
		line: &sidecar.WebSearchPolicyLine{
			Network: base.Network(), ChainId: base.ChainId(), Asset: sidecar.WebSearchAddress(base.Usdc()),
			AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
			Payer: sidecar.WebSearchAddress(payer.Address()), SignerKey: signer.PublicKey(),
			Engines: []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: userTool1Amount}},
		}}
}

// Signs an admitted search as searchsigner does: the payee opened with the signer's key, the window of the admission's
// minute, the payer's signature, and the authorization sealed back to the device.
func (self *userTool1Gateway) sign(request *protocol.SearchSignRequest) (*protocol.SearchSignResponse, error) {
	payee, answerKey, err := sidecar.WebSearchOpenPayee(self.signer, request.GetSealedPayee(),
		&sidecar.WebSearchSealBinding{Engine: request.GetEngine(), Amount: request.GetAmount(), Asset: self.line.Asset, Network: self.line.Network}, self.settings)
	if err != nil {
		return &protocol.SearchSignResponse{Refusal: protocol.SearchSignRefusal_SEARCH_SIGN_REFUSAL_SEAL_INVALID}, nil
	}
	validAfterS, validBeforeS, err := sidecar.WebSearchWindow(self.settings, request.GetMinuteS())
	if err != nil {
		return nil, err
	}
	authorization := &protocol.ComputeSearchAuthorization{
		From: self.line.Payer[:], To: payee.GetPayTo(), Value: request.GetAmount(),
		ValidAfterS: validAfterS, ValidBeforeS: validBeforeS, Nonce: payee.GetNonce(),
	}
	digest, err := sidecar.WebSearchTransferDigest(self.line.Domain(), authorization)
	if err != nil {
		return nil, err
	}
	authorization.Signature = self.payer.SignDigest(digest)
	sealed, err := sidecar.WebSearchSealAuthorization(answerKey, authorization)
	if err != nil {
		return nil, err
	}
	return &protocol.SearchSignResponse{SealedAuthorization: sealed}, nil
}

// The gateway settled count payments of the offered price, and the payer paid no more.
func (self *userTool1Gateway) checkPayments(t testing.TB, count int) {
	t.Helper()
	left := new(big.Int).Sub(self.funds, big.NewInt(int64(count)*userTool1Amount))
	if settlements := self.parallel.Settlements(); len(settlements) != count || self.base.UsdcBalance(self.payer.Address()).Cmp(left) != 0 {
		t.Fatalf("the gateway settled %d payments and the payer has %s left, want %d and %s",
			len(settlements), self.base.UsdcBalance(self.payer.Address()), count, left)
	}
}

// A search client on core's device: its question goes to the fake gateway, its payment is asked of the world's broker
// with the device's own service token and proof, and terms is what the device reads before it sends anything.
func (self *userTool1Gateway) client(ctx context.Context, t testing.TB, world *computeLedgerWorld, core *sidecar.Sidecar, terms sidecar.WebSearchTerms) *sidecar.WebSearchClient {
	t.Helper()
	client, err := sidecar.NewWebSearchClient(&sidecar.WebSearchClientArgs{
		Settings: self.settings, Policy: &userTool1Policy{line: self.line}, Terms: terms, Broker: &userTool1Broker{world: world, core: core},
		Dialer: &userTool1Dialer{parallel: self.parallel}, Budget: userTool1Budget{}, Clock: world.clock, RootCAs: self.parallel.RootCAs(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// The signed list's search line and the catalog's price, as the device reads them.
type userTool1Policy struct {
	line *sidecar.WebSearchPolicyLine
}

func (self *userTool1Policy) Line(context.Context) (*sidecar.WebSearchPolicyLine, error) {
	return self.line, nil
}

func (self *userTool1Policy) Price(context.Context, string, string) (*sidecar.WebSearchPrice, error) {
	return &sidecar.WebSearchPrice{CatalogVersion: 1, NanoUsdPerSearch: userTool1Price}, nil
}

func (self *userTool1Policy) RefreshCatalog(context.Context) error {
	return nil
}

// The device's broker calls. The core's own compute client builds its transport itself, which can't reach the world's
// loopback load balancer, so the same request goes through the world's (computeLedgerWorld.catalog does so too).
type userTool1Broker struct {
	world *computeLedgerWorld
	core  *sidecar.Sidecar
}

func (self *userTool1Broker) CheckAdmission(ctx context.Context) error {
	_, err := self.call(ctx, http.MethodGet, "/v1/search/admission", nil)
	return err
}

func (self *userTool1Broker) Authorize(ctx context.Context, request *protocol.ComputeSearchAuthorizeRequest) (*protocol.ComputeSearchAuthorizeResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	body, err := self.call(ctx, http.MethodPost, "/v1/search/authorize", payload)
	if err != nil {
		return nil, err
	}
	answer := &protocol.ComputeSearchAuthorizeResponse{}
	return answer, proto.Unmarshal(body, answer)
}

// Asks route with payload, nil for none, and reads the answer's body, or the broker's refusal.
func (self *userTool1Broker) call(ctx context.Context, method string, route string, payload []byte) ([]byte, error) {
	target := self.world.origin + route
	token, err := self.core.ServiceToken(ctx, self.world.origin, nil)
	if err != nil {
		return nil, err
	}
	prove, err := self.core.DpopSigner()
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(token))
	proof, err := prove(method, target, base64.RawURLEncoding.EncodeToString(digest[:]))
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/x-protobuf")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("DPoP", proof)
	response, err := self.world.apiClient().Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		refusal := &sidecar.ComputeServiceError{Route: method + " " + route, Status: response.StatusCode}
		var said struct{ Code, Reason string }
		if err := json.Unmarshal(body, &said); err != nil {
			return nil, err
		}
		refusal.Code, refusal.Reason = said.Code, said.Reason
		return nil, refusal
	}
	return body, nil
}

func (self *userTool1Broker) ReportOutcomes(context.Context, *protocol.ComputeSearchOutcomesRequest) error {
	return nil
}

// Every session leaves for the fake gateway, by an exit other than the last one's.
type userTool1Dialer struct {
	parallel *computetest.FakeParallel
}

type userTool1Session struct {
	exit     string
	parallel *computetest.FakeParallel
}

func (self *userTool1Dialer) Session(_ context.Context, args *sidecar.WebSearchSessionArgs) (sidecar.WebSearchSession, error) {
	exits := []string{"exit-a", "exit-b"}
	return &userTool1Session{exit: exits[slices.IndexFunc(exits, func(exit string) bool { return exit != args.AvoidExit })], parallel: self.parallel}, nil
}

func (self *userTool1Session) Exit() string {
	return self.exit
}

func (self *userTool1Session) DialContext(ctx context.Context, network string, address string) (net.Conn, error) {
	return self.parallel.DialContext(ctx, network, address)
}

func (self *userTool1Session) Close() error {
	return nil
}

// Budgets with room for everything: the network's balance is the broker's to check.
type userTool1Budget struct{}

func (userTool1Budget) Hold(context.Context, sidecar.Id, *sidecar.Id, []*sidecar.ComputeBudget, int64) error {
	return nil
}
func (userTool1Budget) Settle(sidecar.Id, int64) error { return nil }
func (userTool1Budget) Release(sidecar.Id) error       { return nil }
