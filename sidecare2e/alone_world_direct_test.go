//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_direct_test.go -- a company that sells a model without verified hardware (alone_world_test.go). Only such a
// company can charge more than a call was allowed to cost (DESIGN-COMPUTE 44). The device calls it by itself, with what our
// server signed for this one call, and our server charges by the company's signed receipt. Its model says what the talk's
// script has (alone_world_model_test.go), and a journey says which of the calls the company overcharges.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	aloneDirectProvider = computeservice.ComputeProviderIdEngy
	aloneDirectHost     = "engy.journeys.dev"
	aloneDirectModel    = "journey-70b"

	// dearer than the private model, so that no app takes it by itself. The prices are for a million tokens
	aloneDirectContextWindow       = 200_000
	aloneDirectMaxOutput           = 8_000
	aloneDirectInputMicroUsd       = 100_000
	aloneDirectCachedInputMicroUsd = 50_000
	aloneDirectOutputMicroUsd      = 5_000_000

	// what a call that costs too much says it wrote
	aloneDirectTooManyTokens = 5 * aloneDirectMaxOutput
)

type aloneDirect struct {
	model    *aloneModel
	signer   *directFixtureSigner
	provider *computetest.FakeInferenceProvider
	// our server's own, for as long as this world stands
	settlementKey []byte

	// held until the company has taken the turn of a call, since its turns are one list for everybody
	callLock sync.Mutex
	turn     *computetest.FakeInferenceTurn

	stateLock sync.Mutex
	// how many of a talk's next calls cost too much
	overcharges map[string]int
}

// The company's name, keys and model come from the policy's seed, so the programs' policy and the served one name the same.
func newAloneDirect(t testing.TB, model *aloneModel) *aloneDirect {
	t.Helper()
	self := &aloneDirect{model: model, signer: &directFixtureSigner{key: computetest.NewFakeBtauthSigner(alonePolicySeed, "our server")},
		settlementKey: make([]byte, 32), overcharges: map[string]int{}}
	rand.Read(self.settlementKey)
	provider, err := computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{Clock: sidecar.RealClock{}, Seed: alonePolicySeed,
		Host: aloneDirectHost, Senders: []*computetest.FakeBtauthSigner{self.signer.key},
		Models: []*computetest.FakeInferenceModel{{ModelId: aloneDirectModel, ContextWindow: aloneDirectContextWindow, MaxOutput: aloneDirectMaxOutput,
			InputMicroUsdPerMillion: aloneDirectInputMicroUsd, CachedInputMicroUsdPerMillion: aloneDirectCachedInputMicroUsd,
			OutputMicroUsdPerMillion: aloneDirectOutputMicroUsd, ZeroRetention: true}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(provider.Close)
	provider.SetBalance(self.signer.key.Hotkey(), 1_000_000_000_000)
	self.provider = provider
	return self
}

// The company's part of the server's compute-providers.yml.
func (self *aloneDirect) credentials() string {
	return fmt.Sprintf("engy:\n  receipt_keys: [%s]\n", hex.EncodeToString(self.provider.ReceiptKey()))
}

func (self *aloneDirect) settlementKeyFile() []byte {
	return fmt.Appendf(nil, "key: %s\n", base64.StdEncoding.EncodeToString(self.settlementKey))
}

// Opens the company's gate as an operator does. The answer is its model in the catalog, and the most that a call there may cost.
func (self *aloneDirect) publish(t testing.TB, ctx context.Context, db operator.Db, now time.Time) (*protocol.InferCatalogModel, []*computeservice.ComputeDirectExposure) {
	t.Helper()
	gate, _ := computeservice.ComputeProviderGateOf(aloneDirectProvider)
	if _, err := computeservice.NewComputeProviderStore(db, nil).RecordGate(ctx, aloneDirectProvider,
		&computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, By: "journeys"}, now); err != nil {
		t.Fatal(err)
	}
	line := self.provider.PolicyDirect()
	model := &protocol.InferCatalogModel{Provider: line.Slug, Model: aloneDirectModel, ProviderModelId: aloneDirectModel,
		Kind: protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT, Label: string(sidecar.ComputeLabelNone), Efforts: []string{"off"}, DefaultEffort: "off",
		Tools: true, StructuredOutput: true, Modalities: []string{"text"}, ContextWindow: aloneDirectContextWindow, MaxOutput: aloneDirectMaxOutput,
		InputNanoUsdPerMillion:       aloneDirectInputMicroUsd * 1000,
		CachedInputNanoUsdPerMillion: aloneDirectCachedInputMicroUsd * 1000,
		OutputNanoUsdPerMillion:      aloneDirectOutputMicroUsd * 1000,
		Host:                         line.ApiHost, ReceiverHotkey: line.ReceiverHotkey}
	for _, target := range line.Targets {
		model.Targets = append(model.Targets, &protocol.InferCatalogTarget{Method: target.Method, Path: target.Path})
	}
	most, err := computemodel.ComputeWorstCase(model.ContextWindow, model.MaxOutput, model.InputNanoUsdPerMillion, model.OutputNanoUsdPerMillion)
	if err != nil {
		t.Fatal(err)
	}
	return model, []*computeservice.ComputeDirectExposure{{Provider: aloneDirectProvider, ModelId: aloneDirectModel, WorstCaseNanoUsd: most}}
}

// Whether the call with body is one that the company overcharges, which it then does once.
func (self *aloneDirect) overcharged(body []byte) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for talk, count := range self.overcharges {
		if 0 < count && bytes.Contains(body, []byte(talk)) {
			self.overcharges[talk]--
			return true
		}
	}
	return false
}

type aloneRoundTrip func(request *http.Request) (*http.Response, error)

func (self aloneRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return self(request)
}

// The company itself, which checks our server's signature and signs its receipt. turn answers the call, nil for one that has none.
func (self *aloneDirect) serve(w http.ResponseWriter, r *http.Request, turn *computetest.FakeInferenceTurn) {
	transport := self.provider.HttpClient().Transport
	company := &httputil.ReverseProxy{FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host = "https", aloneDirectHost
	}, Transport: aloneRoundTrip(func(request *http.Request) (*http.Response, error) {
		if turn == nil {
			return transport.RoundTrip(request)
		}
		self.callLock.Lock()
		defer self.callLock.Unlock()
		if self.provider.Remaining() == 0 {
			self.turn = &computetest.FakeInferenceTurn{}
			self.provider.Script(self.turn)
		}
		// else the last call was refused, and its turn is still there
		*self.turn = *turn
		return transport.RoundTrip(request)
	})}
	company.ServeHTTP(w, r)
}

func (self *aloneDirect) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != sidecar.InferProviderChatCompletionsPath {
		self.serve(w, r, nil)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	turn, request, ask, _, err := self.model.take(body, "")
	switch {
	case err != nil:
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case turn == nil:
		http.Error(w, "the script has no turn for this", http.StatusInternalServerError)
		return
	case turn.Status != 0:
		http.Error(w, "refused by the script", turn.Status)
		return
	case turn.Hold || turn.Think != "" || len(turn.Calls) != 0:
		http.Error(w, "this company's model only says its text", http.StatusNotImplemented)
		return
	}
	usage := &computetest.FakeInferenceUsage{InputTokens: uint64(len(body)/4 + 1), OutputTokens: uint64(len(strings.Fields(turn.Text)) + 1)}
	if aloneHarnessAsk(request) == nil && self.overcharged(body) {
		usage.OutputTokens = aloneDirectTooManyTokens
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	self.serve(w, r, &computetest.FakeInferenceTurn{Deltas: strings.SplitAfter(turn.Text, " "), Usage: usage})
	if r.Context().Err() == nil {
		self.model.whole(ask)
	}
}

// See aloneControlled.
func (self *aloneDirect) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	of("/direct/overcharge", func(ctx context.Context, value func(name string) string) (string, error) {
		talk := value("talk")
		if len(talk) < 8 {
			return "", errors.New("a talk needs a word of its own")
		}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.overcharges[talk]++
		return "", nil
	})
}
