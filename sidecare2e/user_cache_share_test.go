//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-4: one hit rate, cache reads over all input, on the meter, in the spend views and in Settings. Dana's two runs go
// from her app through her device's own Harness and router to the two models of cacheStackWorld: one inside verified
// hardware, whose instances count what they serve from their caches in steps of 128 tokens, and one that speaks Messages
// and counts its writes by lifetime. The broker meters each call into the ledger every view reads.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// Past the short lifetime of a Messages entry, and far under the long one.
	userCache4Gap = 6 * time.Minute
	// Settings' window (InferCacheShareSettings.WindowDayCount), less the day a run may end in past the one it began in.
	userCache4SettingsDays = 28
)

// The meter's input as Q-CACHE-1 writes it: all of it, the cached part and its share.
var userCache4Meter = regexp.MustCompile(`in \S+ \(cached \S+, (\d+)%\) out \S+`)

// A run of 12 calls on a TEE model and one of 8 on a Messages model. The meter, the usage events, T7, the terminal and
// Settings all show the share the providers' own counts come to, each over its own window.
func TestE2eUserCache4(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "CACHE-4", "default")
	closing := newCaseClose(t, "CACHE-4", nil)
	executable := buildUserGatewayUr(t)
	model := &userCache4Model{t: t, turns: map[sidecar.InferApiForm][]*computetest.FakeInferenceTurn{}}
	// the laptop's own clock, which nothing but its book of shares is read against once it moves
	days := &directFixtureClock{}
	settings := defaultCacheStackSettings()
	settings.Tee = true
	settings.OpeningTokens = 3
	settings.StepTimeout = 8 * time.Minute
	settings.Device = func(world *cacheStackWorld, device *sidecar.SidecarSettings) {
		userCacheHarnessSettings(device, world.harnessClock)
		device.Clock = days
	}
	runCacheStackCase(t, settings, model.respond, func(ctx context.Context, world *cacheStackWorld) {
		t := world.t
		callers, _ := world.addDana(ctx, "dana-cache-share", 1)
		dana := callers[0]
		core := dana.device.Sidecar()
		if err := dana.acknowledge(ctx); err != nil {
			t.Fatal(err)
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		desk := newCacheDesk(t, ctx, executable, core, sidecar.DaemonComputeMethods(nil)...)
		view, err := desk.app.NewHarness("{}")
		if err != nil {
			t.Fatal(err)
		}
		canary := world.serviceLog.CanaryText("a cache share prompt")

		// 12 calls on the TEE model, whose instances drop their caches twice, so the run ends under 80%
		tee := newUserCache4Run(t, view, harness, "dana-tee", teeWorldModel)
		for part := 1; part <= 3; part += 1 {
			world.harnessClock.Advance(time.Minute)
			world.tee.cache.EvictAll()
			model.script(sidecar.InferApiChatCompletions, 3, fmt.Sprintf("part-%d", part), fmt.Sprintf("Part %d is empty.", part))
			tee.prompt(t, ctx, fmt.Sprintf("List part %d of the folder. %s", part, canary))
		}
		counted := []*sidecar.InferUsage{}
		for i, call := range world.tee.chutes.Calls() {
			if call.Err != nil || call.Usage.CachedInputTokens%128 != 0 {
				t.Fatalf("call %d inside verified hardware read %d tokens from the cache, not in steps of 128, or failed: %v", i+1, call.Usage.CachedInputTokens, call.Err)
			}
			// Chat Completions reports no write: what its cache kept is in the fresh input
			counted = append(counted, &sidecar.InferUsage{InputTokens: call.Usage.InputTokens, CachedTokens: call.Usage.CachedInputTokens, OutputTokens: call.Usage.OutputTokens})
		}
		teeTotal := tee.require(t, counted, 12, 9)
		if share := teeTotal.CacheHitRate(); share <= 0 || 0.8 <= share || tee.metered <= 10 {
			t.Fatalf("the TEE run's share is %.3f and its last meter is call %d's, and the case needs one under 80%% after 10 calls", share, tee.metered)
		}

		// 8 calls on the Messages model, each prompt past the short lifetime of the last one's entries
		direct := newUserCache4Run(t, view, harness, "dana-messages", cacheStackMarkedModel)
		charged := []func(){}
		for look := 1; look <= 4; look += 1 {
			charged = append(charged, run.Disturb(t, world.World, uint64(look-1), 4, run.directCallFault()))
			if look > 1 {
				world.harnessClock.Advance(userCache4Gap)
			}
			model.script(sidecar.InferApiMessages, 1, fmt.Sprintf("look-%d", look), "The folder stayed empty.")
			direct.prompt(t, ctx, fmt.Sprintf("Look at the folder, round %d. %s", look, canary))
		}
		calls := world.provider.Calls()
		world.settles.await(t, ctx, len(calls))
		for _, over := range charged {
			over()
		}
		counted = []*sidecar.InferUsage{}
		for i, call := range calls {
			if call.Api != sidecar.InferApiMessages || call.State != computetest.FakeInferenceCallFinished {
				t.Fatalf("call %d of the Messages run went over %s and is %s", i+1, call.Api, call.State)
			}
			// the provider answers with what it read, what it wrote and what came after the last breakpoint, which are all of
			// the input together
			usage := call.Usage
			counted = append(counted, &sidecar.InferUsage{InputTokens: usage.InputTokens, CachedTokens: usage.CachedInputTokens,
				CacheWriteTokens: usage.CacheWriteTokens + usage.CacheLongWriteTokens, CacheWriteLongTokens: usage.CacheLongWriteTokens, OutputTokens: usage.OutputTokens})
		}
		messagesTotal := direct.require(t, counted, 8, 4)
		if messagesTotal.CacheWriteLongTokens == 0 || messagesTotal.CacheWriteLongTokens == messagesTotal.CacheWriteTokens || messagesTotal.CachedTokens == 0 ||
			messagesTotal.FreshInputTokens() == 0 {
			t.Fatalf("the Messages run counted %+v: the case needs reads, writes at both lifetimes and input after the last breakpoint", messagesTotal)
		}
		if refusals := world.provider.Refusals(); len(refusals) != 0 {
			t.Fatalf("the provider refused %d calls: %+v", len(refusals), refusals[0])
		}

		// the ledger's day is the runs' own
		world.computeLedgerWorld.clock.AdvanceTo(world.clock.Now())
		world.book(ctx, core.Identity().NetworkId, world.callCount())
		world.heldDirect(ctx, dana, 0)
		want := map[string]*sidecar.InferUsage{cache12CatalogId(teeWorldModel): teeTotal, cache12CatalogId(cacheStackMarkedModel): messagesTotal}
		window := userCache4RequireSpend(t, ctx, desk, want, true)
		models := sdk.NewSidecarModelsForTest(t, core)
		userCache4RequireSettings(t, models, want)
		private := map[string]string{"a prompt": canary, "an answer": "The folder stayed empty."}
		world.checkDirectLog(private)
		userCacheRequirePrivate(t, world.directComputeWorld, private)

		// once the runs' day has left the views' window, each model keeps its total and shows no share
		world.computeLedgerWorld.clock.AdvanceTo(world.clock.Now().AddDate(0, 0, window+1))
		userCache4RequireSpend(t, ctx, desk, want, false)
		// Settings keeps its own 30 days on this device
		days.Advance(userCache4SettingsDays * 24 * time.Hour)
		userCache4RequireSettings(t, models, want)
		days.Advance(3 * 24 * time.Hour)
		userCache4RequireSettings(t, models, nil)
		// her laptop's clock is right again, by which the services check the proof with each of its requests
		days.Advance(-(userCache4SettingsDays + 3) * 24 * time.Hour)
		// each call both providers answered is one charge at its listed price
		spent := int64(0)
		for _, usage := range world.usages() {
			spent += cache12Amount(settings, usage)
		}
		closing.plantPayWords("The folder stayed empty.")
		closing.finishPayWallet(ctx, t, dana.network, settings.FundingNanoUsd, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: spent,
		}, "repo_create(agents)", "repo_create(agent)", "repo_create(agent)")
		run.Complete()
	})
}

// What the two models answer, each run's turns in order by the API its model speaks.
type userCache4Model struct {
	t         testing.TB
	stateLock sync.Mutex
	turns     map[sidecar.InferApiForm][]*computetest.FakeInferenceTurn
}

// Adds a prompt's answers: looks at the folder, then text. Each look asks for a little more, since the Harness steps in
// when an agent repeats one call, and each answer counts another number of output tokens.
func (self *userCache4Model) script(api sidecar.InferApiForm, looks int, name string, text string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for look := range looks {
		self.turns[api] = append(self.turns[api], &computetest.FakeInferenceTurn{
			Deltas: []string{"One moment."}, Usage: &computetest.FakeInferenceUsage{OutputTokens: uint64(20 + look)},
			ToolCalls: []*computetest.ScriptedToolCall{{Id: fmt.Sprintf("toolu_%s_%d", name, look+1), Name: "ls", Arguments: fmt.Sprintf(`{"path":".","limit":%d}`, 10+look)}},
		})
	}
	self.turns[api] = append(self.turns[api], &computetest.FakeInferenceTurn{Deltas: []string{text}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 7}})
}

// The next answer of the run call belongs to. A call past the script fails the case by name.
func (self *userCache4Model) respond(call *computetest.FakeInferenceCall) *computetest.FakeInferenceTurn {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	turns := self.turns[call.Api]
	if len(turns) == 0 {
		self.t.Errorf("a call over %s that no turn answers: %.900s", call.Api, call.Body)
		return nil
	}
	self.turns[call.Api] = turns[1:]
	return turns[0]
}

// One of Dana's runs, with each call's usage as her device showed it.
type userCache4Run struct {
	view   *sdk.SidecarHarness
	agent  sidecar.HarnessAgent
	events *userCacheEvents
	seen   []*sidecar.HarnessEvent
	usage  []*sidecar.InferUsage
	// the last call that showed a meter
	metered int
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
			read.CacheWriteLongTokens != want.CacheWriteLongTokens || fresh != want.InputTokens-want.CachedTokens-want.CacheWriteTokens || read.OutputTokens != want.OutputTokens {
			t.Fatalf("%s's call %d shows %s, its provider counted %+v", self.agent.Name(), index+1, userCacheEventText(event), want)
		}
		self.usage = append(self.usage, read)
		total.InputTokens += read.InputTokens
		total.CachedTokens += read.CachedTokens
		total.CacheWriteTokens += read.CacheWriteTokens
		total.CacheWriteLongTokens += read.CacheWriteLongTokens
		total.OutputTokens += read.OutputTokens
		meter := event.TurnMeter()
		if meter == nil {
			continue
		}
		shown, self.metered = shown+1, index+1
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

// Dana opens T7 and runs `ur compute spend --by model`: each model's row has all its run's counts, and their share where
// the views' window holds the run's day. Answers how many days that window has.
func userCache4RequireSpend(t testing.TB, ctx context.Context, desk *cacheDesk, want map[string]*sidecar.InferUsage, within bool) int {
	t.Helper()
	raw, err := desk.app.Compute().Spend(`{"by":"model"}`)
	if err != nil {
		t.Fatalf("read T7's spend by model: %v", err)
	}
	spend := &sidecar.ComputeSpendView{}
	if err := json.Unmarshal([]byte(raw), spend); err != nil {
		t.Fatal(err)
	}
	command := desk.cli.command(ctx, desk.cli.executable, "compute", "spend", "--by", "model")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("ur compute spend --by model: %v\n%s", err, output)
	}
	printed, seen := string(output), 0
	for _, line := range spend.Lines {
		for _, row := range line.Rows {
			if row.Row.CatalogId == nil || want[*row.Row.CatalogId] == nil {
				t.Fatalf("T7 shows a row no run made: %s", raw)
			}
			seen += 1
			name, usage, units := *row.Row.CatalogId, want[*row.Row.CatalogId], row.Row.Total.Units
			if units.InputTokens != int64(usage.InputTokens) || units.CachedTokens != int64(usage.CachedTokens) ||
				units.CacheWriteTokens != int64(usage.CacheWriteTokens) || units.OutputTokens != int64(usage.OutputTokens) {
				t.Errorf("T7 shows %+v in all for %s, whose run counted %+v", units, name, usage)
			}
			points := usage.CachedTokens * 10_000 / usage.InputTokens
			// no share reads as -1
			share, wantShare := int64(-1), int64(-1)
			if row.CacheUseBasisPoints != nil {
				share = *row.CacheUseBasisPoints
			}
			if within {
				wantShare = int64(points)
			}
			if share != wantShare {
				t.Errorf("T7 shows %s from %s to %s with a share of %d basis points, want %d", name, spend.WindowStart, spend.WindowEnd, share, wantShare)
			}
			shown := fmt.Sprintf("    Cached %d.%02d%% (%d of %d input tokens) in the %d days\n    Cache writes  %d tokens\n", points/100, points%100,
				usage.CachedTokens, usage.InputTokens, len(spend.Days), usage.CacheWriteTokens)
			if within && !strings.Contains(printed, shown) {
				t.Errorf("ur compute spend --by model does not show %s for %s:\n%s", shown, name, printed)
			}
		}
	}
	if seen != len(want) {
		t.Errorf("T7 shows %d models, want %d: %s", seen, len(want), raw)
	}
	if shares, writes := strings.Count(printed, "    Cached "), strings.Count(printed, "    Cache writes  "); within && shares != len(want) || !within && shares != 0 || writes != len(want) {
		t.Errorf("ur compute spend --by model shows %d shares and %d rows of writes, the runs' day in its window: %t\n%s", shares, writes, within, printed)
	}
	return len(spend.Days)
}

// Settings > Models on the device that made the calls shows its own share of each model in want, and of no other.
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
		usage := want[share.Model]
		if usage == nil || share.InputTokens != usage.InputTokens || share.CachedTokens != usage.CachedTokens ||
			math.Abs(share.HitRate()-usage.CacheHitRate()) > 1e-12 {
			t.Fatalf("Settings shows %+v, the run counted %+v", share, usage)
		}
	}
}
