//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-4: one hit rate, cache reads over all input, on the meter, in the spend views and in Settings. Dana's two runs go
// through her device's own Harness and router (user_cache_run_fixture_test.go). No shipped seller speaks Messages yet, so
// her Messages model answers on a private path: the shipped Messages writer makes its requests, and the shipped reader
// its counts.
package sidecare2e

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// Dana's Messages model, in the direct seller's list.
	userCache4Messages = "engy-" + directFixtureOther + "-off"
	// Past the short lifetime of a Messages entry, and far under the long one.
	userCache4Gap = 6 * time.Minute
)

// The meter's input as Q-CACHE-1 writes it: all of it, the cached part and its share.
var userCache4Meter = regexp.MustCompile(`in \S+ \(cached \S+, (\d+)%\) out \S+`)

// The line under a model's spend in the terminal.
var userCache4Cli = regexp.MustCompile(`Cached (\d+)\.(\d\d)% \((\d+) of (\d+) input tokens\)`)

// A run of 12 calls on a TEE model and one of 8 on a Messages model. The meter, the usage events, T7, the terminal and
// Settings all show the share the sellers' own counts come to.
func TestE2eUserCache4(t *testing.T) {
	requireUserSdkFixture(t)
	run := readUserCacheQualification(t, "CACHE-4")
	t.Cleanup(func() { run.report(t) })
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		clock := &directFixtureClock{}
		seller := newUserCacheSeller(t, clock, nil)
		publishUserCacheListing(t, ctx, world, func(answer *protocol.InferCatalogAnswer) {
			for _, model := range answer.Models {
				if model.Model != directFixtureOther {
					continue
				}
				model.ContextWindow, model.MaxOutput, model.Tools = 200_000, 8192, true
				model.InputNanoUsdPerMillion, model.CachedInputNanoUsdPerMillion = userCacheInputNanoUsd, userCacheCachedNanoUsd
				model.OutputNanoUsdPerMillion = userCacheOutputNanoUsd
				model.Cache = &protocol.InferCatalogCache{
					Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_MARKED, MinPrefixTokens: 1024, ReadRenews: true,
					Lifetimes: []*protocol.InferCatalogCacheLifetime{
						{Seconds: 300, WriteNanoUsdPerMillion: userCacheInputNanoUsd * 5 / 4},
						{Seconds: 3600, WriteNanoUsdPerMillion: userCacheInputNanoUsd * 2},
					},
				}
			}
		})
		dana := newUserCacheNetwork(t, ctx, world, "dana-cache-share", 1, func(_ int, settings *sidecar.SidecarSettings) {
			userCacheHarnessSettings(settings, clock)
		})
		caller := dana.callers[0]
		core := caller.device.Sidecar()
		messages := newUserCache4Messages(t, core, clock)
		seller.install(t, ctx, world, caller, func(args *sidecar.EnrolledDirectInferTestArgs) {
			args.DirectPath, args.RouterClock = messages, clock
		})
		if err := caller.acknowledge(ctx); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		methods := append(userCacheRunHarnessMethods(core), sidecar.DaemonComputeMethods(nil)...)
		app := net6SdkApp(t, ctx, core, methods)
		view, err := app.NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}

		// 12 calls on the TEE model, whose seller drops its cache twice, so the run ends under 80%
		tee := newUserCache4Run(t, view, harness, "dana-tee", userPolicyTee)
		for part := 1; part <= 3; part += 1 {
			seller.cache.EvictAll()
			turns := []*computetest.ScriptedTurn{}
			for turn := range 3 {
				turns = append(turns, userCacheTool(t, fmt.Sprintf("look-%d-%d", part, turn), "ls", map[string]any{"path": ".", "limit": 10 + turn}))
			}
			seller.script(t, append(turns, userCacheText(fmt.Sprintf("Part %d is empty.", part)))...)
			tee.prompt(t, ctx, fmt.Sprintf("List part %d of the folder.", part))
		}
		teeUsage := []*sidecar.InferUsage{}
		for _, call := range seller.called(tee.agent.Id()) {
			if call.Usage.ReadTokenCount%128 != 0 {
				t.Fatalf("the seller reports %d cached tokens, not in its steps of 128", call.Usage.ReadTokenCount)
			}
			// Chat Completions reports no write: what its cache kept is in the fresh input
			teeUsage = append(teeUsage, &sidecar.InferUsage{InputTokens: uint64(call.Usage.InputTokenCount), CachedTokens: uint64(call.Usage.ReadTokenCount)})
		}
		teeTotal := tee.require(t, teeUsage, 12, 9)
		if share := teeTotal.CacheHitRate(); share <= 0 || 0.8 <= share {
			t.Fatalf("the TEE run's share is %.3f, and the case needs one under 80%%", share)
		}

		// 8 calls on the Messages model, each past the short lifetime of the last one's entries
		turns := []*computetest.ScriptedTurn{}
		// each asks for a little more, since the Harness steps in when an agent repeats one call
		for turn := range 7 {
			turns = append(turns, userCacheTool(t, fmt.Sprintf("check-%d", turn), "ls", map[string]any{"path": ".", "limit": 10 + turn}))
		}
		if err := messages.model.Script(append(turns, userCacheText("The folder stayed empty."))...); err != nil {
			t.Fatal(err)
		}
		direct := newUserCache4Run(t, view, harness, "dana-messages", userCache4Messages)
		direct.prompt(t, ctx, "Check the folder until it changes.")
		messagesUsage := messages.answered(t)
		messagesTotal := direct.require(t, messagesUsage, 8, 7)
		if messagesTotal.CacheWriteLongTokens == 0 || messagesTotal.CacheWriteLongTokens == messagesTotal.CacheWriteTokens || messagesTotal.CachedTokens == 0 {
			t.Fatalf("the Messages run read %d tokens and wrote %d, %d of them for the hour: the case needs both lifetimes and reads",
				messagesTotal.CachedTokens, messagesTotal.CacheWriteTokens, messagesTotal.CacheWriteLongTokens)
		}

		// the broker's metering of the same calls, booked by the real ledger
		userCache4TopUp(t, ctx, world, core.Identity().NetworkId, 20*computeLedgerCredit)
		booked := 0
		for _, calls := range []struct {
			model string
			path  computemodel.ComputeHoldPath
			usage []*sidecar.InferUsage
		}{{userPolicyTee, computemodel.ComputeHoldPathTee, tee.usage}, {userCache4Messages, computemodel.ComputeHoldPathDirect, direct.usage}} {
			for _, usage := range calls.usage {
				world.settleUserCacheCall(ctx, dana, calls.model, calls.path, usage)
				booked += 1
			}
		}
		world.book(ctx, core.Identity().NetworkId, booked)

		want := map[string]*sidecar.InferUsage{userPolicyTee: teeTotal, userCache4Messages: messagesTotal}
		userCache4RequireT7(t, app, want)
		cli := newUserModelPolicyCli(t, ctx, executable, core, sidecar.DaemonComputeMethods(nil)...)
		output, err := cli.command(ctx, cli.executable, "compute", "spend", "--by", "model").CombinedOutput()
		if err != nil {
			t.Fatalf("ur compute spend --by model: %v\n%s", err, output)
		}
		userCache4RequireCli(t, string(output), want)
		userCache4RequireSettings(t, sdk.NewSidecarModelsForTest(t, core), want)
		run.finish()
	})
}

// The Messages model's API past the shipped writer of its requests: a cache with explicit markers and two lifetimes.
type userCache4MessagesPath struct {
	core  *sidecar.Sidecar
	clock *directFixtureClock
	cache *computetest.FakePrefixCache
	model *computetest.ScriptedModel
	usage chan json.RawMessage
}

// The path for core's calls, its cache on the run's clock.
func newUserCache4Messages(t testing.TB, core *sidecar.Sidecar, clock *directFixtureClock) *userCache4MessagesPath {
	t.Helper()
	cache, err := computetest.NewFakePrefixCache(computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheMessages), clock)
	if err != nil {
		t.Fatal(err)
	}
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Clock: sidecar.RealClock{}})
	if err != nil {
		t.Fatal(err)
	}
	return &userCache4MessagesPath{core: core, clock: clock, cache: cache, model: model, usage: make(chan json.RawMessage, 64)}
}

// See InferRemotePath: the shipped router has admitted the call and chosen how long its head should be kept.
func (self *userCache4MessagesPath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	salts, err := self.core.InferRunSalts()
	if err != nil {
		return err
	}
	line, salted, err := salts.SaltRequest(call.Request)
	if err != nil {
		return err
	}
	saltedCall := *call
	saltedCall.Request = salted
	caller := make([]byte, 16)
	if _, err := rand.Read(caller); err != nil {
		return err
	}
	form := &sidecar.InferCacheForm{Api: sidecar.InferApiMessages, Settings: sidecar.DefaultInferCacheFormSettings(), Now: self.clock.Now()}
	request, err := form.BuildRequest(&sidecar.InferProviderRequestArgs{
		Call: &saltedCall, ProviderModelId: call.Entry.Remote.ProviderModelId, CacheSaltLine: line, CallerValue: caller,
	})
	if err != nil {
		return err
	}
	sidecar.InferObserveCacheBodyForTest(ctx, request.Body)
	counted, err := self.cache.Observe(computetest.FakePrefixCacheKey{Account: "cache-fixture"}, request.Body)
	if err != nil {
		return err
	}
	if err := self.model.Generate(ctx, call, func(event *sidecar.InferEvent) {
		if event.Kind != sidecar.InferEventUsage {
			emit(event)
			return
		}
		raw, usageErr := computetest.FakePrefixCacheUsageJson(computetest.FakePrefixCacheMessages, counted, int64(event.Usage.OutputTokens), 0)
		read := &sidecar.InferMessagesUsage{}
		if usageErr == nil {
			usageErr = json.Unmarshal(raw, read)
		}
		if usageErr != nil {
			err = usageErr
			return
		}
		usage := read.Counts()
		usage.ChargeNanoUsd = userCacheCharge(call.Entry.Remote, usage)
		self.usage <- raw
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: usage})
	}); err != nil {
		return err
	}
	if err != nil {
		return err
	}
	// the tool the turn asks for takes until past the short lifetime
	self.clock.Advance(userCache4Gap)
	return nil
}

// Each call's counts in the provider's own fields, read apart from the shipped reader.
func (self *userCache4MessagesPath) answered(t testing.TB) []*sidecar.InferUsage {
	t.Helper()
	answered := []*sidecar.InferUsage{}
	for {
		select {
		case raw := <-self.usage:
			fields := struct {
				Fresh    uint64 `json:"input_tokens"`
				Written  uint64 `json:"cache_creation_input_tokens"`
				Read     uint64 `json:"cache_read_input_tokens"`
				Lifetime struct {
					Short uint64 `json:"ephemeral_5m_input_tokens"`
					Long  uint64 `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
			}{}
			if err := json.Unmarshal(raw, &fields); err != nil || fields.Lifetime.Short+fields.Lifetime.Long != fields.Written {
				t.Fatalf("the Messages usage does not add up: %s, %v", raw, err)
			}
			answered = append(answered, &sidecar.InferUsage{InputTokens: fields.Fresh + fields.Written + fields.Read,
				CachedTokens: fields.Read, CacheWriteTokens: fields.Written, CacheWriteLongTokens: fields.Lifetime.Long})
		default:
			return answered
		}
	}
}

// One of Dana's runs, with each call's usage as her device showed it.
type userCache4Run struct {
	view   *sdk.SidecarHarness
	agent  sidecar.HarnessAgent
	events *userCacheEvents
	seen   []*sidecar.HarnessEvent
	usage  []*sidecar.InferUsage
}

// Starts an agent on model from Dana's app.
func newUserCache4Run(t testing.TB, view *sdk.SidecarHarness, harness *sidecar.Harness, name string, model string) *userCache4Run {
	t.Helper()
	agent := newUserCacheAgent(t, view, harness, fmt.Sprintf(`{"name":%q,"model":%q}`, name, model))
	return &userCache4Run{view: view, agent: agent, events: newUserCacheEvents(t, agent)}
}

// Sends one prompt and keeps what the run showed.
func (self *userCache4Run) prompt(t testing.TB, ctx context.Context, text string) {
	t.Helper()
	self.seen = append(self.seen, userCachePrompt(t, ctx, self.view, self.agent, self.events, text)...)
}

// Requires each usage event to carry its provider's own counts, and each meter the run's share so far, and answers the
// run's total.
func (self *userCache4Run) require(t testing.TB, provider []*sidecar.InferUsage, calls int, meters int) *sidecar.InferUsage {
	t.Helper()
	total, shown := &sidecar.InferUsage{}, 0
	for _, event := range self.seen {
		if event.Type != sidecar.HarnessEventUsage {
			continue
		}
		index := len(self.usage)
		if len(provider) <= index {
			t.Fatalf("%s shows more than the %d calls its provider answered", self.agent.Name(), len(provider))
		}
		read, fresh := &sidecar.InferUsage{}, uint64(0)
		for name, count := range map[string]*uint64{"inputTokens": &read.InputTokens, "freshInputTokens": &fresh, "cachedTokens": &read.CachedTokens,
			"cacheWriteTokens": &read.CacheWriteTokens, "cacheWriteLongTokens": &read.CacheWriteLongTokens, "outputTokens": &read.OutputTokens,
			"chargeNanoUsd": &read.ChargeNanoUsd} {
			if !event.Decode(name, count) {
				t.Fatalf("%s's call %d shows no %s: %s", self.agent.Name(), index+1, name, userCacheEventText(event))
			}
		}
		want := provider[index]
		if read.InputTokens != want.InputTokens || read.CachedTokens != want.CachedTokens || read.CacheWriteTokens != want.CacheWriteTokens ||
			read.CacheWriteLongTokens != want.CacheWriteLongTokens || fresh != want.InputTokens-want.CachedTokens-want.CacheWriteTokens || read.OutputTokens == 0 {
			t.Fatalf("%s's call %d shows %s, its provider counted %+v", self.agent.Name(), index+1, userCacheEventText(event), want)
		}
		self.usage = append(self.usage, read)
		total.InputTokens += read.InputTokens
		total.CachedTokens += read.CachedTokens
		total.CacheWriteTokens += read.CacheWriteTokens
		total.CacheWriteLongTokens += read.CacheWriteLongTokens
		meter := event.TurnMeter()
		if meter == nil {
			continue
		}
		shown += 1
		if meter.RunInputTokens != total.InputTokens || meter.RunCachedTokens != total.CachedTokens {
			t.Fatalf("%s's meter after call %d counts %d input and %d cached tokens, the run has %d and %d", self.agent.Name(), index+1,
				meter.RunInputTokens, meter.RunCachedTokens, total.InputTokens, total.CachedTokens)
		}
		// a write counts as input the cache did not serve
		percent := strconv.FormatUint(total.CachedTokens*100/total.InputTokens, 10)
		if read := userCache4Meter.FindStringSubmatch(meter.Text()); read == nil || read[1] != percent {
			t.Fatalf("%s's meter after call %d reads %q, want a share of %s%%", self.agent.Name(), index+1, meter.Text(), percent)
		}
		// a low share is the bench's and the fleet's alarm, never the run's
		if line := strings.ToLower(meter.Text()); strings.Contains(line, "alarm") || strings.Contains(line, "warning") {
			t.Fatalf("%s's meter raises an alarm: %s", self.agent.Name(), meter.Text())
		}
	}
	if len(self.usage) != calls || len(provider) != calls || shown != meters {
		t.Fatalf("%s shows %d calls and %d meters, its provider answered %d; want %d calls and %d meters", self.agent.Name(),
			len(self.usage), shown, len(provider), calls, meters)
	}
	return total
}

// Meters one call to Dana's network as the broker does: a hold, then the provider's own usage once.
func (self *directComputeWorld) settleUserCacheCall(ctx context.Context, dana *userCacheNetwork, catalogId string, path computemodel.ComputeHoldPath, usage *sidecar.InferUsage) {
	self.t.Helper()
	device, ledger := dana.Owner(), self.computeLedgerWorld
	identity := device.Sidecar().Identity()
	lines, err := ledger.inferenceBudgets(ctx, &computeledger.ComputeBudgetSubjects{SidecarId: identity.SidecarId})
	if err != nil {
		self.t.Fatal(err)
	}
	amount := int64(usage.ChargeNanoUsd)
	hold, err := computeledger.ComputeHold(ledger.env, ctx, ledger.settings, &computeledger.ComputeHoldRequest{
		NetworkId: identity.NetworkId, Kind: computemodel.ComputeChargeKindInference, Path: path, SubjectRef: sidecar.NewId(),
		SidecarId: identity.SidecarId, MemberId: &device.MemberId, CatalogId: &catalogId, Provider: 1,
		HoldNanoUsd: amount, ReserveNanoUsd: amount, Lines: lines, Budgets: ledger.inferenceBudgets,
	})
	if err != nil || !hold.Admitted {
		self.t.Fatalf("hold a call on %s: %+v, %v", catalogId, hold, err)
	}
	ledger.clock.AdvanceTo(hold.StartTime)
	if err := ledger.reportInference(ctx, &computeledger.ComputeSettleRequest{
		NetworkId: identity.NetworkId, OpKey: hold.OpKey, Path: path, Budgets: ledger.inferenceBudgets,
		Outcome: &computeledger.ComputeOutcome{
			Units: computemodel.ComputeUnits{InputTokens: int64(usage.InputTokens), OutputTokens: int64(usage.OutputTokens), CachedTokens: int64(usage.CachedTokens),
				CacheWriteTokens: int64(usage.CacheWriteTokens), CacheWriteLongTokens: int64(usage.CacheWriteLongTokens)},
			AmountNanoUsd: amount, CostNanoUsd: amount / 2, EndTime: hold.StartTime, SettleTime: hold.StartTime,
		},
	}, true); err != nil {
		self.t.Fatal(err)
	}
}

// Buys Dana a second lot, past the small one every network of the world starts with.
func userCache4TopUp(t testing.TB, ctx context.Context, world *directComputeWorld, networkId sidecar.Id, amount int64) {
	t.Helper()
	credited, err := computeledger.ComputeCreditLot(world.computeLedgerWorld.env, ctx, world.computeLedgerWorld.settings, &computeledger.ComputeCreditRequest{
		NetworkId: networkId, Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketGooglePlay,
		MarketRef: "cache-share-" + networkId.String(), AmountNanoUsd: amount,
	})
	if err != nil || !credited.Credited || !credited.Projected {
		t.Fatalf("credit Dana's second lot: %+v, %v", credited, err)
	}
}

// Dana opens T7: each model's row has its run's counts and their share.
func userCache4RequireT7(t testing.TB, app *sdk.Sidecar, want map[string]*sidecar.InferUsage) {
	t.Helper()
	raw, err := app.Compute().Spend(`{"by":"model"}`)
	if err != nil {
		t.Fatalf("read T7's spend by model: %v", err)
	}
	spend := &sidecar.ComputeSpendView{}
	if err := json.Unmarshal([]byte(raw), spend); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, line := range spend.Lines {
		for _, row := range line.Rows {
			if row.Row.CatalogId == nil || want[*row.Row.CatalogId] == nil {
				t.Fatalf("T7 shows a row no run made: %s", raw)
			}
			usage, units := want[*row.Row.CatalogId], row.Row.Total.Units
			seen += 1
			if units.InputTokens != int64(usage.InputTokens) || units.CachedTokens != int64(usage.CachedTokens) || units.CacheWriteTokens != int64(usage.CacheWriteTokens) ||
				row.CacheUseBasisPoints == nil || *row.CacheUseBasisPoints != int64(usage.CachedTokens*10_000/usage.InputTokens) {
				t.Fatalf("T7 shows %+v for %s, whose run counted %+v", units, *row.Row.CatalogId, usage)
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("T7 shows %d models, want %d: %s", seen, len(want), raw)
	}
}

// The terminal prints the same share under each model.
func userCache4RequireCli(t testing.TB, output string, want map[string]*sidecar.InferUsage) {
	t.Helper()
	lines := userCache4Cli.FindAllStringSubmatch(output, -1)
	if len(lines) != len(want) {
		t.Fatalf("ur compute spend --by model shows %d cached shares, want %d:\n%s", len(lines), len(want), output)
	}
	for model, usage := range want {
		points := usage.CachedTokens * 10_000 / usage.InputTokens
		line := fmt.Sprintf("Cached %d.%02d%% (%d of %d input tokens)", points/100, points%100, usage.CachedTokens, usage.InputTokens)
		if !strings.Contains(output, line) || !strings.Contains(output, fmt.Sprintf("Cache writes  %d tokens", usage.CacheWriteTokens)) {
			t.Fatalf("ur compute spend --by model does not show %s for %s:\n%s", line, model, output)
		}
	}
}

// Settings > Models on the device that made the calls shows its own share of each model.
func userCache4RequireSettings(t testing.TB, models *sdk.SidecarModels, want map[string]*sidecar.InferUsage) {
	t.Helper()
	raw, err := models.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	shown := struct {
		Shares []*sidecar.InferCacheShare `json:"cache_shares"`
	}{}
	if err := json.Unmarshal([]byte(raw), &shown); err != nil {
		t.Fatal(err)
	}
	if len(shown.Shares) != len(want) {
		t.Fatalf("Settings shows %d models' shares, want %d", len(shown.Shares), len(want))
	}
	for _, share := range shown.Shares {
		// the book counts a model's efforts together
		usage := want[share.Model+"-off"]
		if usage == nil || share.InputTokens != usage.InputTokens || share.CachedTokens != usage.CachedTokens ||
			math.Abs(share.HitRate()-usage.CacheHitRate()) > 1e-12 {
			t.Fatalf("Settings shows %+v, the run counted %+v", share, usage)
		}
	}
}
