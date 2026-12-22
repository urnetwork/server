//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What CACHE-7 to CACHE-10 share on the direct path: one seller whose models speak Messages, Responses and Chat
// Completions, each API with a prompt cache of its own that refuses what the provider would. The device's catalog,
// policy, router, salts, Harness and marker writers are the shipped ones. No seller this build registers speaks the
// first two, so the stand-in of infer_provider_form_testhooks.go joins them to the direct path.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The models' window and prices in nano-USD per million tokens. A call's worst case stays under the fixture's
	// reserve.
	userCacheFormsWindow       = 200_000
	userCacheFormsMaxOutput    = 4096
	userCacheFormsInputNanoUsd = 2_000_000
	userCacheFormsCachedNano   = userCacheFormsInputNanoUsd / 10
	// The bytes the stand-in caches count as one token.
	userCacheFormsTokenBytes = 4
)

// One of the seller's models: the API it is called on, the maker's line it belongs to, and its cache as the catalog
// lists it.
type userCacheFormsModel struct {
	id     string
	family string
	api    sidecar.InferApiForm
	cache  *protocol.InferCatalogCache
}

// The model's canonical name.
func (self *userCacheFormsModel) name() string {
	return "engy-" + self.id + "-off"
}

// The shorter lifetime of its cache; five minutes where the catalog names none.
func (self *userCacheFormsModel) lifetime() time.Duration {
	if len(self.cache.Lifetimes) == 0 {
		return 5 * time.Minute
	}
	return time.Duration(self.cache.Lifetimes[0].Seconds) * time.Second
}

// A cache that takes markers, a write at each lifetime costing percent of an input token.
func userCacheFormsMarked(lifetimes map[time.Duration]int64) *protocol.InferCatalogCache {
	cache := &protocol.InferCatalogCache{
		Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_MARKED, MinPrefixTokens: 1024,
		ReadRenews: true, HonorsSalt: true, ReportsCached: true, BillsCached: true,
	}
	for lifetime, percent := range lifetimes {
		cache.Lifetimes = append(cache.Lifetimes, &protocol.InferCatalogCacheLifetime{
			Seconds: int64(lifetime / time.Second), WriteNanoUsdPerMillion: userCacheFormsInputNanoUsd * percent / 100,
		})
	}
	slices.SortFunc(cache.Lifetimes, func(a *protocol.InferCatalogCacheLifetime, b *protocol.InferCatalogCacheLifetime) int {
		return int(a.Seconds - b.Seconds)
	})
	return cache
}

// A cache that matches prefixes by itself.
func userCacheFormsAutomatic() *protocol.InferCatalogCache {
	return &protocol.InferCatalogCache{
		Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC, MinPrefixTokens: 1024, StepTokens: 128,
		HonorsSalt: true, ReportsCached: true, BillsCached: true,
	}
}

// What a seller of models that answers each call by respond adds to the direct world.
func userCacheFormsOptions(models []*userCacheFormsModel, respond func(*computetest.FakeInferenceCall) *computetest.FakeInferenceTurn) *directComputeExtension {
	byId := map[string]*userCacheFormsModel{}
	apis := map[string]sidecar.InferApiForm{}
	for _, model := range models {
		byId[model.id] = model
		if model.api != sidecar.InferApiChatCompletions {
			apis[model.id] = model.api
		}
	}
	// the provider's, which the callers' halves read
	var clock sidecar.Clock
	var receiptKey ed25519.PublicKey
	return &directComputeExtension{
		balanceMicroUsd: 1_000_000_000,
		provider: func(args *computetest.FakeInferenceProviderArgs) {
			clock = args.Clock
			args.Models, args.Respond = nil, respond
			for _, model := range models {
				args.Models = append(args.Models, &computetest.FakeInferenceModel{
					ModelId: model.id, ContextWindow: userCacheFormsWindow, MaxOutput: userCacheFormsMaxOutput, ZeroRetention: true,
					InputMicroUsdPerMillion: userCacheFormsInputNanoUsd / 1000, OutputMicroUsdPerMillion: userCacheFormsInputNanoUsd / 1000,
					CachedInputMicroUsdPerMillion: userCacheFormsCachedNano / 1000,
				})
			}
			args.Caches = map[sidecar.InferApiForm]*computetest.FakePrefixCache{}
			for _, api := range []sidecar.InferApiForm{sidecar.InferApiChatCompletions, sidecar.InferApiResponses, sidecar.InferApiMessages} {
				args.Apis = append(args.Apis, api)
				settings := computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheForm(api))
				if api == sidecar.InferApiResponses {
					settings.Explicit, settings.ReadRenews = true, true
					settings.Lifetime, settings.LongLifetime = 30*time.Minute, 12*time.Hour
				}
				cache, err := computetest.NewFakePrefixCache(settings, args.Clock)
				if err != nil {
					panic(err)
				}
				args.Caches[api] = cache
			}
		},
		policy: func(policy *sidecar.ComputePolicy) {
			for _, direct := range policy.Direct.Providers {
				for _, listed := range direct.Models {
					listed.Family = byId[listed.Model].family
				}
			}
		},
		catalog: func(listed *protocol.InferCatalogModel) {
			listed.ContextWindow, listed.MaxOutput, listed.Tools = userCacheFormsWindow, userCacheFormsMaxOutput, true
			listed.InputNanoUsdPerMillion, listed.OutputNanoUsdPerMillion = userCacheFormsInputNanoUsd, userCacheFormsInputNanoUsd
			listed.CachedInputNanoUsdPerMillion = userCacheFormsCachedNano
			listed.Cache = byId[listed.Model].cache
		},
		adapters: func(provider *computetest.FakeInferenceProvider) (map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor, error) {
			receiptKey = provider.ReceiptKey()
			if len(apis) == 0 {
				return nil, nil
			}
			adapter, err := computeservice.ComputeFormProviderForTest(&computeservice.ComputeFormProviderTestArgs{Apis: apis, ReceiptKey: receiptKey})
			return map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{computeservice.ComputeProviderIdEngy: adapter}, err
		},
		caller: func(args *sidecar.EnrolledDirectInferTestArgs) {
			half, err := sidecar.NewInferFormHalfForTest(&sidecar.InferFormHalfForTestArgs{
				Provider: string(computeservice.ComputeProviderIdEngy), Apis: apis, ReceiptKey: receiptKey, Clock: clock,
			})
			if err != nil {
				panic(err)
			}
			args.Halves = map[string]sidecar.InferProviderHalf{half.Provider(): half}
			args.Clock, args.Settlement = clock, nil
			args.SettleAtBroker = true
		},
	}
}

// Runs a case in a world with what extension adds, whose time starts at start, now where it is zero.
func runUserCacheFormsCase(t *testing.T, extension *directComputeExtension, start time.Time, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		clock := &directFixtureClock{}
		if !start.IsZero() {
			clock.Advance(start.Sub(clock.Now()))
		}
		run(ctx, newExtendedDirectComputeWorld(t, ctx, world, clock, extension))
	})
}

// Dana's laptop with its own Harness and app, on the seller, her disclosure of it already read.
type userCacheFormsDevice struct {
	*directComputeCaller
	harness *sidecar.Harness
	view    *sdk.SidecarHarness
	// The newest agent's.
	workspace string
}

func newUserCacheFormsDevice(t testing.TB, ctx context.Context, world *directComputeWorld, name string) *userCacheFormsDevice {
	t.Helper()
	caller := world.addCallers(ctx, name, 1)[0]
	core := caller.device.Sidecar()
	record, err := core.Record()
	if err == nil {
		err = record.BindMemberReplica(caller.device.Follower().Client(), core.EvsClient())
	}
	if err == nil {
		err = record.PrepareDirectWrites(ctx)
	}
	if err == nil {
		err = caller.InstallOnDevice()
	}
	if err == nil {
		err = caller.acknowledge(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	harness, err := core.Harness()
	if err != nil {
		t.Fatal(err)
	}
	view, err := newCacheDesk(t, ctx, "", core).app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	return &userCacheFormsDevice{directComputeCaller: caller, harness: harness, view: view}
}

// The Harness's daemon methods on a daemon that hosts running. Made without the networks its daemon hosts, they take no
// caller for a person.
func userCacheFormsHarnessMethods(running *sidecar.Sidecar) []*sidecar.DaemonMethod {
	return sidecar.HarnessDaemonMethods(func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: running.Identity().NetworkId, Sidecar: running}}
	})
}

// How many of their first bytes two texts share.
func userCacheAlike(a []byte, b []byte) int {
	count := 0
	for count < min(len(a), len(b)) && a[count] == b[count] {
		count++
	}
	return count
}

// What an independent review's instruction says. A launched child's delivery always gets one, in a request of its own that
// repeats the child's brief.
const userCacheReviewText = "Independently judge the delivery."

// Whether body is an independent review's request.
func userCacheIsReview(body []byte) bool {
	return bytes.Contains(body, []byte(userCacheReviewText))
}

// Turns the independent reviewer on for name's deliveries, as Dana confirms it from the quote.
func (self *userCacheFormsDevice) reviewBy(t testing.TB, name string, reviewer *userCacheFormsModel) {
	t.Helper()
	raw, err := self.view.ReviewerPreview(name, "", reviewer.name())
	if err != nil {
		t.Fatalf("preview %s as %s's reviewer: %v", reviewer.name(), name, err)
	}
	preview := &sidecar.HarnessReviewerPreview{}
	if err := json.Unmarshal([]byte(raw), preview); err != nil || !preview.Choice.On || preview.Choice.Model != reviewer.name() {
		t.Fatalf("the reviewer's quote: %s, %v", raw, err)
	}
	if err := self.view.SetReviewer(name, "", reviewer.name(), preview.Quote, true); err != nil {
		t.Fatal(err)
	}
}

// Starts an agent from the app on model, holding tools or its profile's where there are none, in a workspace of its own
// that holds files.
func (self *userCacheFormsDevice) newAgent(t testing.TB, name string, model *userCacheFormsModel, tools []string, files map[string]string) sidecar.HarnessAgent {
	t.Helper()
	parent := t.TempDir()
	self.harness.SetHost(userBotFileWorkspace(parent))
	spec := map[string]any{"name": name, "model": model.name()}
	if 0 < len(tools) {
		spec["tools"] = tools
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	idText, err := self.view.NewAgent(string(encoded))
	if err != nil {
		t.Fatalf("start %s from the app: %v", name, err)
	}
	agent := userBotFileAgent(t, self.device.Sidecar(), idText)
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 1 {
		t.Fatalf("%s has %d workspaces: %v", name, len(entries), err)
	}
	self.workspace = filepath.Join(parent, entries[0].Name())
	for file, text := range files {
		if err := os.WriteFile(filepath.Join(self.workspace, file), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return agent
}

// Sends Dana's prompt from the app and waits until the agent has delivered: how it stopped, and each verdict.
func (self *userCacheFormsDevice) deliver(t testing.TB, ctx context.Context, agent sidecar.HarnessAgent, prompt string) (string, []bool) {
	t.Helper()
	events := make(chan *sidecar.HarnessEvent, 1024)
	defer agent.Subscribe(func(event *sidecar.HarnessEvent) {
		// an agent's listeners hear its children too
		if event.Agent == agent.Id().String() && (event.Type == sidecar.HarnessEventReview || event.Type == sidecar.HarnessEventAgentSettled) {
			events <- event
		}
	})()
	if err := self.view.Prompt(agent.Id().String(), prompt); err != nil {
		t.Fatal(err)
	}
	verdicts := []bool{}
	for {
		select {
		case event := <-events:
			if event.Type == sidecar.HarnessEventReview {
				verdict := sidecar.HarnessReviewVerdict{}
				if !event.Decode("verdict", &verdict) {
					t.Fatal("the reviewer's card holds no verdict")
				}
				verdicts = append(verdicts, verdict.Pass)
				continue
			}
			reason, message := "", ""
			event.Decode("stopReason", &reason)
			event.Decode("errorMessage", &message)
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			if reason != sidecar.HarnessStopEnded {
				t.Logf("%s stopped as %s: %s", agent.Name(), reason, message)
			}
			return reason, verdicts
		case <-ctx.Done():
			t.Fatalf("wait for %s's delivery: %v", agent.Name(), ctx.Err())
		}
	}
}

// One request's blocks in the order its cache keeps them past the tools, and the lifetime of each block's marker as the
// API spells it.
type userCacheFormsRequest struct {
	members map[string]json.RawMessage
	blocks  []string
	marks   map[int]time.Duration
	// The last block of the head: the system text's.
	head int
}

// Reads body as its API's request. A marker anywhere but on a block after the tools fails.
func readUserCacheFormsRequest(t testing.TB, api sidecar.InferApiForm, body []byte) *userCacheFormsRequest {
	t.Helper()
	request := &userCacheFormsRequest{members: map[string]json.RawMessage{}, marks: map[int]time.Duration{}, head: -1}
	if err := json.Unmarshal(body, &request.members); err != nil {
		t.Fatal(err)
	}
	list := func(raw json.RawMessage) []json.RawMessage {
		items := []json.RawMessage{}
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatalf("a member of the request is no list: %v", err)
		}
		return items
	}
	member := "cache_control"
	if api == sidecar.InferApiResponses {
		member = "prompt_cache_breakpoint"
	}
	add := func(raw json.RawMessage) {
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("a block is no object: %v", err)
		}
		if marker, marked := fields[member]; marked {
			value := struct{ Ttl string }{}
			if err := json.Unmarshal(marker, &value); err != nil {
				t.Fatal(err)
			}
			lifetime := 5 * time.Minute
			if value.Ttl != "" {
				parsed, err := time.ParseDuration(value.Ttl)
				if err != nil {
					t.Fatalf("a marker's lifetime: %v", err)
				}
				lifetime = parsed
			}
			request.marks[len(request.blocks)] = lifetime
		}
		delete(fields, member)
		plain, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		request.blocks = append(request.blocks, string(plain))
	}
	switch api {
	case sidecar.InferApiMessages:
		for _, block := range list(request.members["system"]) {
			add(block)
		}
		request.head = len(request.blocks) - 1
		for _, message := range list(request.members["messages"]) {
			content := struct{ Content json.RawMessage }{}
			if err := json.Unmarshal(message, &content); err != nil {
				t.Fatal(err)
			}
			for _, block := range list(content.Content) {
				add(block)
			}
		}
	case sidecar.InferApiResponses:
		leading := true
		for _, item := range list(request.members["input"]) {
			role := struct{ Role string }{}
			if err := json.Unmarshal(item, &role); err != nil {
				t.Fatal(err)
			}
			leading = leading && role.Role == "developer"
			if leading {
				request.head = len(request.blocks)
			}
			add(item)
		}
	default:
		for _, message := range list(request.members["messages"]) {
			add(message)
		}
		request.head = 0
	}
	// the text of a request may name the member, but only escaped
	if count := strings.Count(string(body), `"`+member+`":`); count != len(request.marks) {
		t.Fatalf("the request carries %d %s, %d of them on its blocks", count, member, len(request.marks))
	}
	return request
}

// The marked blocks, in order.
func (self *userCacheFormsRequest) marked() []int {
	indexes := []int{}
	for index := range self.blocks {
		if _, ok := self.marks[index]; ok {
			indexes = append(indexes, index)
		}
	}
	return indexes
}
