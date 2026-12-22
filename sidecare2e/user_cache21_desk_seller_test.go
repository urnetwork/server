//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A priced seller for the CACHE cases about one run: its models each keep a prompt cache and speak the API the case
// gives them, answers come from a script by what a request asks, and every call settles on the real ledger. Messages
// and Responses go through the stand-in halves of infer_provider_form_testhooks.go, since no registered seller speaks
// either yet.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cache21DeskSellerWindow    = 256_000
	cache21DeskSellerMaxOutput = 4_000
	cache21DeskSellerFunding   = 20_000_000_000
	cache21DeskSellerBalance   = 100_000_000
	cache21DeskSellerTimeout   = 8 * time.Minute
)

// One model of the seller. Prices are micro-USD per million tokens, which the catalog lists in nano-USD.
type cache21DeskModel struct {
	part        string
	api         sidecar.InferApiForm
	efforts     []string
	inputPrice  int64
	readPrice   int64
	writePrice  int64
	outputPrice int64
}

// The canonical name of the model at effort.
func (self *cache21DeskModel) name(effort string) string {
	return "engy-" + self.part + "-" + effort
}

// One scripted answer: the model it is for, and what the last message or item of the request holds.
type cache21DeskAnswer struct {
	part  string
	last  string
	text  string
	calls []*computetest.ScriptedToolCall
}

// The seller's answers, each given once, to the first request that asks for it.
type cache21DeskScript struct {
	stateLock sync.Mutex
	answers   []*cache21DeskAnswer
}

// Adds answers after those left.
func (self *cache21DeskScript) add(answers ...*cache21DeskAnswer) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers = append(self.answers, answers...)
}

// How many answers no request has asked for.
func (self *cache21DeskScript) remaining() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.answers)
}

// The answer to a call, or nil where the script holds none for it, which the provider refuses.
func (self *cache21DeskScript) respond(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	last := cache21DeskLastItem(call.Body)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for i, answer := range self.answers {
		if answer.part != call.DeclaredModel || !bytes.Contains(last, []byte(answer.last)) {
			continue
		}
		self.answers = append(self.answers[:i:i], self.answers[i+1:]...)
		turn := &computetest.FakeInferenceTurn{ToolCalls: answer.calls, Usage: &computetest.FakeInferenceUsage{OutputTokens: 40}}
		if answer.text != "" {
			turn.Deltas = []string{answer.text}
		}
		return turn
	}
	return nil
}

// A request's last message, or its last item on Responses, as sent.
func cache21DeskLastItem(body []byte) []byte {
	var request struct {
		Messages []json.RawMessage `json:"messages"`
		Input    []json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &request) != nil {
		return nil
	}
	items := append(request.Messages, request.Input...)
	if len(items) == 0 {
		return nil
	}
	return items[len(items)-1]
}

// Counts the settlements the broker answered: once a call's is counted, it is on the ledger.
type cache21DeskSettles struct {
	next  http.RoundTripper
	count *sidecar.MonitorValue[int]
}

// Passes a request on, counting a settlement the broker took.
func (self *cache21DeskSettles) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.next.RoundTrip(request)
	if err == nil && request.URL.Path == "/v1/infer/settle" && response.StatusCode == http.StatusOK {
		self.count.Update(func(count int) int { return count + 1 })
	}
	return response, err
}

// Waits for the broker to have answered count settlements.
func (self *cache21DeskSettles) await(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	for {
		settled, changed := self.count.Get()
		if count <= settled {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the broker answered %d settlements, wanted %d: %v", settled, count, ctx.Err())
		}
	}
}

// The direct world with the case's seller in it.
type cache21DeskSeller struct {
	*directComputeWorld
	models  []*cache21DeskModel
	script  *cache21DeskScript
	settles *cache21DeskSettles
}

// Runs run over a seller of models.
func runCache21DeskSellerCase(t *testing.T, models []*cache21DeskModel, run func(ctx context.Context, world *cache21DeskSeller)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledgerWorld := newComputeLedgerWorld(t)
		defer ledgerWorld.Close()
		ctx, cancel := ledgerWorld.StepContext(t.Context(), cache21DeskSellerTimeout)
		defer cancel()
		clock := &directFixtureClock{}
		world := &cache21DeskSeller{models: models, script: &cache21DeskScript{}, settles: &cache21DeskSettles{count: sidecar.NewMonitorValue(0)}}
		world.directComputeWorld = newDirectComputeWorldWithOptions(t, ctx, ledgerWorld, clock, world.options(t, clock))
		run(ctx, world)
	})
}

// The model of part, which the seller lists.
func (self *cache21DeskSeller) model(part string) *cache21DeskModel {
	for _, model := range self.models {
		if model.part == part {
			return model
		}
	}
	return nil
}

// A model with two efforts as a route a run takes.
func (self *cache21DeskSeller) route(model *cache21DeskModel) *cache21DeskRoute {
	return &cache21DeskRoute{api: model.api, part: model.part, low: model.name("low"), high: model.name("high"),
		cache: self.provider.CacheOf(model.api), remaining: self.script.remaining, script: func(answers ...*cache21DeskAnswer) error {
			self.script.add(answers...)
			return nil
		}}
}

// The world's changes to the direct fixture.
func (self *cache21DeskSeller) options(t testing.TB, clock *directFixtureClock) *directComputeOptions {
	t.Helper()
	forms := map[string]sidecar.InferApiForm{}
	apis := []sidecar.InferApiForm{}
	caches := map[sidecar.InferApiForm]*computetest.FakePrefixCache{}
	for _, model := range self.models {
		if model.api != sidecar.InferApiChatCompletions {
			forms[model.part] = model.api
		}
		if caches[model.api] != nil {
			continue
		}
		form := map[sidecar.InferApiForm]computetest.FakePrefixCacheForm{
			sidecar.InferApiChatCompletions: computetest.FakePrefixCacheChatCompletions, sidecar.InferApiResponses: computetest.FakePrefixCacheResponses,
			sidecar.InferApiMessages: computetest.FakePrefixCacheMessages,
		}[model.api]
		settings := computetest.DefaultFakePrefixCacheSettings(form)
		if model.api == sidecar.InferApiMessages {
			// Messages reports every token.
			settings.StepTokenCount = 1
		}
		cache, err := computetest.NewFakePrefixCache(settings, clock)
		if err != nil {
			t.Fatal(err)
		}
		caches[model.api], apis = cache, append(apis, model.api)
	}
	engy := computeservice.ComputeProviderIdEngy
	options := &directComputeOptions{
		BalanceMicroUsd: cache21DeskSellerBalance,
		Provider: func(args *computetest.FakeInferenceProviderArgs) {
			args.Apis, args.Caches, args.Respond = apis, caches, self.script.respond
			args.Models = []*computetest.FakeInferenceModel{}
			for _, model := range self.models {
				args.Models = append(args.Models, &computetest.FakeInferenceModel{
					ModelId: model.part, ContextWindow: cache21DeskSellerWindow, MaxOutput: cache21DeskSellerMaxOutput, ZeroRetention: true,
					InputMicroUsdPerMillion: model.inputPrice, CachedInputMicroUsdPerMillion: model.readPrice,
					CacheWriteMicroUsdPerMillion: model.writePrice, OutputMicroUsdPerMillion: model.outputPrice,
				})
			}
		},
		Catalog: func(row *protocol.InferCatalogModel) {
			model := self.model(row.Model)
			if model == nil {
				t.Errorf("the catalog lists %s, which the seller does not have", row.Model)
				return
			}
			row.ContextWindow, row.MaxOutput, row.Tools = cache21DeskSellerWindow, cache21DeskSellerMaxOutput, true
			row.Efforts, row.DefaultEffort = model.efforts, model.efforts[0]
			row.InputNanoUsdPerMillion, row.OutputNanoUsdPerMillion = model.inputPrice*1000, model.outputPrice*1000
			row.CachedInputNanoUsdPerMillion = model.readPrice * 1000
			row.Cache = &protocol.InferCatalogCache{
				Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC, MinPrefixTokens: 1024, StepTokens: 128,
				Lifetimes: []*protocol.InferCatalogCacheLifetime{{Seconds: 300}}, ReportsCached: true, BillsCached: true,
			}
			if model.api == sidecar.InferApiMessages {
				row.Cache.Mode, row.Cache.StepTokens, row.Cache.ReadRenews = protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_MARKED, 1, true
				row.Cache.Lifetimes[0].WriteNanoUsdPerMillion = model.writePrice * 1000
			}
		},
		Caller: func(world *directComputeWorld, args *sidecar.EnrolledDirectInferTestArgs) {
			if 0 < len(forms) {
				half, err := sidecar.NewInferFormHalfForTest(&sidecar.InferFormHalfForTestArgs{
					Provider: string(engy), Apis: forms, ReceiptKey: world.provider.ReceiptKey(), Clock: clock,
				})
				if err != nil {
					t.Fatal(err)
				}
				args.Halves = map[string]sidecar.InferProviderHalf{string(engy): half}
			}
			// The release's keeper settles each call at the broker.
			args.Settlement, args.SettleAtBroker, args.Clock = nil, true, clock
			broker := *args.BrokerHttp
			if self.settles.next = broker.Transport; self.settles.next == nil {
				self.settles.next = http.DefaultTransport
			}
			broker.Transport = self.settles
			args.BrokerHttp = &broker
		},
	}
	if 0 < len(forms) {
		options.Adapters = func(provider *computetest.FakeInferenceProvider) (map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor, error) {
			constructor, err := computeservice.ComputeFormProviderForTest(&computeservice.ComputeFormProviderTestArgs{Apis: forms, ReceiptKey: provider.ReceiptKey()})
			if err != nil {
				return nil, err
			}
			return map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{engy: constructor}, nil
		}
	}
	return options
}

// Dana's desk on the seller: her account funded, the seller's terms accepted, her other device the reader.
func (self *cache21DeskSeller) desk(ctx context.Context, executable, name string) (*cache21Desk, *directComputeCaller) {
	self.t.Helper()
	callers := self.addCallersWithFunding(ctx, name, 2, cache21DeskSellerFunding)
	if err := callers[0].InstallOnDevice(); err != nil {
		self.t.Fatal(err)
	}
	if err := callers[0].acknowledge(ctx); err != nil {
		self.t.Fatalf("accept the seller's terms: %v", err)
	}
	vaultId, err := userBot4Record(self.t, callers[0].device.Sidecar()).SessionReader().VaultId()
	if err != nil {
		self.t.Fatalf("find Dana's vault: %v", err)
	}
	return newCache21Desk(ctx, self.t, self.World, executable, vaultId, callers[0].device, callers[1].device), callers[0]
}

// Every call settled once: what the app showed for the run is what the provider's prices come to and what the ledger
// took, with nothing left held.
func (self *cache21DeskSeller) checkCharges(ctx context.Context, caller *directComputeCaller, shown uint64) {
	self.t.Helper()
	calls := self.provider.Calls()
	self.settles.await(ctx, self.t, len(calls))
	total := int64(0)
	for i, call := range calls {
		model := self.model(call.DeclaredModel)
		if model == nil || call.Usage == nil || call.ChargeMicro <= 0 {
			self.t.Fatalf("call %d was not billed: %+v", i+1, call)
		}
		total += call.ChargeMicro * 1000
	}
	balance, err := self.client(caller.device).Balance(ctx)
	if err != nil {
		self.t.Fatal(err)
	}
	spent := cache21DeskSellerFunding - balance.BalanceNanoUsd
	// The provider rounds each call's charge up to a micro-USD, and the ledger keeps nano-USD.
	if balance.HeldNanoUsd != 0 || uint64(spent) != shown || total < spent || spent <= total-1000*int64(len(calls)) {
		self.t.Fatalf("the app showed %d nano-USD, the provider billed %d and the ledger took %d with %d held", shown, total, spent, balance.HeldNanoUsd)
	}
}

// What the app showed one turn's calls cost, the agent's and its children's.
func (self *cache21DeskTurn) charge(t testing.TB) uint64 {
	t.Helper()
	total := uint64(0)
	for _, event := range self.events {
		if event.Type != sidecar.HarnessEventUsage {
			continue
		}
		var charge uint64
		if !event.Decode("chargeNanoUsd", &charge) {
			t.Fatal("a call's usage names no charge")
		}
		total += charge
	}
	return total
}

// The labels of the turn's misses of the cache, in order; empty for a turn that read all it could.
func (self *cache21DeskTurn) misses(agent sidecar.HarnessAgent) []string {
	labels := []string{}
	for _, event := range self.of(agent, sidecar.HarnessEventUsage) {
		if miss := event.CacheMiss(); miss != nil {
			labels = append(labels, miss.Text())
		}
	}
	return labels
}

// A tool call the model makes.
func cache21DeskCall(t testing.TB, id, name string, arguments any) *computetest.ScriptedToolCall {
	t.Helper()
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(fmt.Errorf("the arguments of %s: %w", id, err))
	}
	return &computetest.ScriptedToolCall{Id: id, Name: name, Arguments: string(encoded)}
}
