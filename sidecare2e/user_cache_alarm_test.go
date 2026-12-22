//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-6's two halves. The bench drives two builds of the shipped Harness on an enrolled device through the real
// broker to a private provider that keeps a prompt cache. The fleet books a week of charges through the registered
// jobs, then reads the day's alert as the on-call would: from the process's own metrics, through monitor's ledger
// signal and its pager.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance/harnessbench"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/monitor"
	"github.com/urnetwork/server/pager"
)

const (
	// One bench run: enough calls for a cold first one to leave h over the floor.
	userCacheBenchCallCount = 15
	// How often the second build's tool list comes out in another order within a run, all in its second half, where the
	// context a move writes again is at its longest: every draw of the calls takes h from 93% to 77% or 78%.
	userCacheBenchMoveCount = 4
	userCacheBenchMoveFirst = userCacheBenchCallCount / 2
	// The model's window and prices: a call's worst case, 200,000 tokens in and 4,096 out at one cent a million.
	userCacheBenchWindow       = 200_000
	userCacheBenchMaxOutput    = 4096
	userCacheBenchNanoUsd      = 10_000_000
	userCacheBenchCachedUsd    = 1_000_000
	userCacheBenchReserve      = 3_000_000
	userCacheBenchPrompt       = "Dana's private bench question about the fixture ferry timetable, stop %d."
	userCacheBenchAnswer       = "Stop %d of the fixture ferry leaves on the hour."
	userCacheBenchReleaseNotes = "The tool list is rebuilt in this build's order; its cache cost was reviewed."
)

// Puts a provider that keeps repeated prefixes in place of the world's own, under the same names and keys, and lists
// its models as ones that call tools and bill reads of the cache.
func installUserCacheBenchProvider(t testing.TB, ctx context.Context, world *directComputeWorld) *computetest.FakePrefixCache {
	t.Helper()
	cacheSettings := computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheChatCompletions)
	cacheSettings.Lifetime = time.Hour
	cache, err := computetest.NewFakePrefixCache(cacheSettings, world.clock)
	if err != nil {
		t.Fatal(err)
	}
	models := []*computetest.FakeInferenceModel{}
	for _, modelId := range []string{directFixtureModelPart, directFixtureOther} {
		models = append(models, &computetest.FakeInferenceModel{
			ModelId: modelId, ContextWindow: userCacheBenchWindow, MaxOutput: userCacheBenchMaxOutput, ZeroRetention: true,
			InputMicroUsdPerMillion: userCacheBenchNanoUsd / 1000, OutputMicroUsdPerMillion: userCacheBenchNanoUsd / 1000,
			CachedInputMicroUsdPerMillion: userCacheBenchCachedUsd / 1000,
		})
	}
	provider, err := computetest.NewFakeInferenceProvider(&computetest.FakeInferenceProviderArgs{
		Clock: world.clock, Seed: t.Name(), Senders: []*computetest.FakeBtauthSigner{world.signer.key}, Models: models, Cache: cache,
	})
	if err != nil {
		t.Fatal(err)
	}
	world.closes = append(world.closes, provider.Close)
	provider.SetBalance(world.signer.key.Hotkey(), 1_000_000)
	policy := world.fakePolicy.NewPolicy(1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{provider.PolicyDirect()}
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	world.provider, world.policy = provider, signed
	world.tickets.Publish(signed)

	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the fixture broker's catalog: %v", err)
	}
	version := versions[0]
	for _, model := range version.Answer.Models {
		model.ContextWindow, model.MaxOutput, model.Tools = userCacheBenchWindow, userCacheBenchMaxOutput, true
		model.InputNanoUsdPerMillion, model.OutputNanoUsdPerMillion = userCacheBenchNanoUsd, userCacheBenchNanoUsd
		model.CachedInputNanoUsdPerMillion = userCacheBenchCachedUsd
		model.Cache = &protocol.InferCatalogCache{
			Mode:            protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC,
			MinPrefixTokens: cacheSettings.MinimumTokenCount, StepTokens: cacheSettings.StepTokenCount,
			ReadRenews: true, HonorsSalt: true, ReportsCached: true, BillsCached: true,
		}
	}
	version.Version += 1
	version.PublishedTime = world.clock.Now()
	version.ExposureTime = version.PublishedTime
	version.Exposures = []*computeservice.ComputeDirectExposure{{
		Provider: computeservice.ComputeProviderIdEngy, ModelId: directFixtureOther, WorstCaseNanoUsd: userCacheBenchReserve,
	}}
	version.Answer.Version = version.Version
	version.Answer.PublishedMs = version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	return cache
}

// The bench agent's skill, long enough that a tool list that moves leaves a cached part of the head before it.
type userCacheBenchSkill struct{ computeTeeFixtureSkill }

func (self userCacheBenchSkill) Text(profile sidecar.HarnessProfile) (string, error) {
	return strings.Repeat("The fixture harbour keeps one timetable for each season, and every answer names its stop. ", 220), nil
}

// A release build as the bench installs it: the shipped router, and in the build under test the change that hands the
// tools over in another order from the calls in moves on.
type userCacheBenchBuild struct {
	sidecar.InferRouter
	moves []int

	stateLock sync.Mutex
	calls     int
	rotation  int
}

func (self *userCacheBenchBuild) Infer(ctx context.Context, request *sidecar.InferRequest) (<-chan *sidecar.InferEvent, error) {
	rotation := func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if slices.Contains(self.moves, self.calls) {
			self.rotation += 1
		}
		self.calls += 1
		return self.rotation
	}()
	if len(request.Tools) < 2 {
		return nil, errors.New("the bench agent offers no tools to reorder")
	}
	ordered := *request
	rotation %= len(request.Tools)
	ordered.Tools = slices.Concat(request.Tools[rotation:], request.Tools[:rotation])
	return self.InferRouter.Infer(ctx, &ordered)
}

// One bench run of a build: an agent of its own and one question a call, with each call's usage and label as the run's
// meter shows them.
func runUserCacheBench(t testing.TB, ctx context.Context, world *directComputeWorld, caller *directComputeCaller, writer sidecar.RecordWriter, name string, moves []int) harnessbench.CacheRun {
	t.Helper()
	running := caller.device.Sidecar()
	journal, err := running.SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	acks, err := running.ComputeDisclosureAcks()
	if err != nil {
		t.Fatal(err)
	}
	build := &userCacheBenchBuild{InferRouter: caller.Router, moves: moves}
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{
		Journal: journal, Writer: writer, Runs: runs, Version: sidecar.Version, Catalog: build.Catalog,
	})
	settings := sidecar.DefaultHarnessSettings()
	settings.RetryCount = 0
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Settings: settings, Router: build, Journal: sources.Journal, Observer: sources.Observer, Runs: runs, Acks: acks,
		WorkspaceParent: t.TempDir(), Skill: userCacheBenchSkill{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer harness.Close()
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: directFixtureModel})
	if err != nil {
		t.Fatal(err)
	}
	run := harnessbench.CacheRun{TaskType: "code", Strength: "strong"}
	var usageLock sync.Mutex
	defer agent.Subscribe(func(event *sidecar.HarnessEvent) {
		if event.Type != sidecar.HarnessEventUsage {
			return
		}
		usage := &sidecar.InferUsage{CacheMiss: event.CacheMiss()}
		for field, count := range map[string]*uint64{
			"inputTokens": &usage.InputTokens, "cachedTokens": &usage.CachedTokens, "outputTokens": &usage.OutputTokens,
			"cacheWriteTokens": &usage.CacheWriteTokens, "cacheWriteLongTokens": &usage.CacheWriteLongTokens,
		} {
			if err := json.Unmarshal(event.Field(field), count); err != nil {
				t.Errorf("the meter's %s does not read: %v", field, err)
			}
		}
		// a meter without a call shows no input
		if 0 < usage.InputTokens {
			usageLock.Lock()
			defer usageLock.Unlock()
			run.Calls = append(run.Calls, usage)
		}
	})()
	for stop := range userCacheBenchCallCount {
		world.provider.Script(&computetest.FakeInferenceTurn{
			Deltas: []string{fmt.Sprintf(userCacheBenchAnswer, stop)}, Usage: &computetest.FakeInferenceUsage{OutputTokens: 14},
		})
		promptUserDirectHarness(t, ctx, agent, fmt.Sprintf(userCacheBenchPrompt, stop))
		if err := agent.WaitForIdle(ctx); err != nil {
			t.Fatalf("the bench run of %s stopped at call %d: %v (%s)", name, stop, err, userPay5ProviderActivity(world))
		}
	}
	usageLock.Lock()
	defer usageLock.Unlock()
	if len(run.Calls) != userCacheBenchCallCount || world.provider.Remaining() != 0 {
		t.Fatalf("the bench run of %s metered %d calls with %d answers left, want %d and none (%s)", name, len(run.Calls),
			world.provider.Remaining(), userCacheBenchCallCount, userPay5ProviderActivity(world))
	}
	return run
}

// What the device knows of the bench model's cache, from the broker's catalog.
func userCacheBenchModel(t testing.TB, ctx context.Context, caller *directComputeCaller) *sidecar.InferRemoteModel {
	t.Helper()
	catalog, err := caller.Router.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := catalog.Resolve(directFixtureModel, "")
	if err != nil || resolved.Entry.Remote == nil || resolved.Entry.Remote.Cache == nil {
		t.Fatalf("the device's catalog does not say how the bench model caches: %+v, %v", resolved, err)
	}
	return resolved.Entry.Remote
}

// Scores each build's run the way a release is judged, against the row of the one before it.
func scoreUserCacheBench(t testing.TB, remote *sidecar.InferRemoteModel, run harnessbench.CacheRun, previous []sidecar.InferBenchCache) (*harnessbench.CacheReport, *harnessbench.CacheScore) {
	t.Helper()
	report, err := harnessbench.MeasureCache(nil, string(computeservice.ComputeProviderIdEngy), directFixtureModelPart,
		remote.ProviderModelId, remote.Cache, []harnessbench.CacheRun{run}, previous)
	if err != nil || len(report.Rows) != 1 {
		t.Fatalf("score the bench run: %+v, %v", report, err)
	}
	return report, report.Rows[0]
}

// The bench on both builds: the first passes and is what the second is compared with; the second is held, its alarm
// naming the tools whose order moved.
func checkUserCacheReleases(t testing.TB, ctx context.Context, world *directComputeWorld, stock *userCacheStockRun) {
	t.Helper()
	cache := installUserCacheBenchProvider(t, ctx, world)
	caller := world.addCallers(ctx, "cache-bench", 1)[0]
	if err := caller.acknowledge(ctx); err != nil {
		t.Fatal(err)
	}
	running := caller.device.Sidecar()
	record, err := running.Record()
	if err == nil {
		err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
	}
	if err == nil {
		err = record.PrepareDirectWrites(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	remote := userCacheBenchModel(t, ctx, caller)

	first, firstRow := scoreUserCacheBench(t, remote, runUserCacheBench(t, ctx, world, caller, record.Writer(), "bench-first-build", nil), nil)
	accepted, err := first.PolicyChange("")
	if err != nil || firstRow.BelowFloor || len(firstRow.Misses) != 0 {
		t.Fatalf("the first build's release: h %.3f, misses %v, %v", firstRow.HitRate, firstRow.Misses, err)
	}
	// the order moves within the run, at the calls the seed draws
	moves := stock.random.Perm(userCacheBenchCallCount - userCacheBenchMoveFirst)[:userCacheBenchMoveCount]
	for i := range moves {
		moves[i] += userCacheBenchMoveFirst
	}
	second, secondRow := scoreUserCacheBench(t, remote,
		runUserCacheBench(t, ctx, world, caller, record.Writer(), "bench-second-build", moves), accepted.BenchCache)
	t.Logf("the bench's h went from %.1f%% to %.1f%% with the tools moved at calls %v", 100*firstRow.HitRate, 100*secondRow.HitRate, moves)
	if !secondRow.Drop || !secondRow.CrossedFloor || !secondRow.BelowFloor {
		t.Fatalf("the second build's h of %.3f against %.3f is no drop across the floor: %+v", secondRow.HitRate, firstRow.HitRate, secondRow)
	}
	named := string(sidecar.InferCacheMissUnplannedChange) + " in " + string(sidecar.InferCachePartTools)
	if !maps.Equal(secondRow.Misses, map[string]int{named: userCacheBenchMoveCount}) {
		t.Fatalf("the second build's misses are %v, want %d of %q", secondRow.Misses, userCacheBenchMoveCount, named)
	}
	if held, err := second.PolicyChange(""); err == nil || held != nil || !strings.Contains(err.Error(), "release held") ||
		!strings.Contains(err.Error(), fmt.Sprintf("%s:%d", named, userCacheBenchMoveCount)) {
		t.Fatalf("the second build's release was not held for its tools: %+v, %v", held, err)
	}
	if explained, err := second.PolicyChange(userCacheBenchReleaseNotes); err != nil || len(explained.BenchCache) != 1 {
		t.Fatalf("a release whose notes explain the drop stays held: %+v, %v", explained, err)
	}

	// the meter's counts are the provider's own, and the device's labels reached neither it nor the broker
	var input, cached uint64
	for _, served := range cache.Records() {
		input += uint64(served.Usage.InputTokenCount)
		cached += uint64(served.Usage.ReadTokenCount)
		for _, label := range []string{string(sidecar.InferCacheMissUnplannedChange), "cacheMiss"} {
			if strings.Contains(string(served.Body), label) {
				t.Fatalf("a request carried the device's label %q to the provider", label)
			}
		}
	}
	rows := []sidecar.InferBenchCache{firstRow.Measurement, secondRow.Measurement}
	if input != rows[0].InputTokens+rows[1].InputTokens || cached != rows[0].CachedTokens+rows[1].CachedTokens {
		t.Fatalf("the provider counted %d input tokens and %d cached, the bench %+v", input, cached, rows)
	}
	world.serviceLog.Forbid("the bench's prompts", []byte("fixture ferry timetable"))
	world.serviceLog.Forbid("the bench's answers", []byte("fixture ferry leaves"))
	world.serviceLog.Forbid("a cache miss label", []byte(sidecar.InferCacheMissUnplannedChange))
	if findings := world.serviceLog.Scan(); len(findings) != 0 {
		t.Fatalf("the broker's log holds %v", findings)
	}
}

// One model of the fleet's week: its cached share on each of the seven days before, and on the last.
type userCacheFleetModel struct {
	catalogId string
	alerted   string
	before    int64
	last      int64
	pages     bool
}

const (
	userCacheFleetDayCount = 8
	// Each network's input a model a day, in tokens.
	userCacheFleetInput = 100_000
)

// A model that falls twelve points under its week, one that slips under the floor by six, and one that stays.
var userCacheFleetModels = []userCacheFleetModel{
	{catalogId: directFixtureModel, alerted: "engy-" + directFixtureModelPart, before: 91, last: 79, pages: true},
	{catalogId: "engy-" + directFixtureOther + "-off", alerted: "engy-" + directFixtureOther, before: 85, last: 79, pages: true},
	{catalogId: "chutes-qwen3.8-27b-tee-high", alerted: "chutes-qwen3.8-27b-tee", before: 90, last: 90},
}

// How far each network's share of a model stands from the fleet's: they sum to none, and the first is under the floor
// every day, which no alert may read.
var userCacheFleetSpread = []int64{-16, 7, 9}

// The columns a booked charge and its day row have, which the alert adds none to.
var userCacheChargeColumns = map[string][]string{
	"compute_charge": {"absorbed_nano_usd", "agent_id", "amount_nano_usd", "binding_budget", "catalog_id", "charge_id", "cost_nano_usd",
		"declared_id", "enclave_id", "end_time", "kind", "member_id", "network_id", "overrun_nano_usd", "provider", "settle_time",
		"sidecar_id", "start_time", "subject_ref", "units"},
	"compute_charge_day": {"agent_id", "amount_nano_usd", "cache_write_tokens", "cached_tokens", "catalog_id", "count", "day",
		"egress_bytes", "enclave_id", "input_tokens", "kind", "member_id", "network_id", "output_tokens", "provider",
		"refunded_nano_usd", "searches", "seconds", "sidecar_id"},
}

// Runs one registered job of the task worker's to its end.
func runUserCacheJob(t testing.TB, ctx context.Context, name string, args []byte) {
	t.Helper()
	job := work.RegisteredJob(name)
	if job == nil {
		t.Fatalf("the task worker registers no %s", name)
	}
	if rest, err := job.Run(ctx, args); err != nil || rest != nil {
		t.Fatalf("%s stopped at %s: %v", name, rest, err)
	}
}

// Books a week of three networks' calls and a day after it, closing each day as the task worker does, and watches the
// fleet's alert as the on-call would.
func checkUserCacheFleet(t testing.TB, ctx context.Context, world *directComputeWorld) {
	t.Helper()
	ledger := world.computeLedgerWorld
	networks := []*WorldNetwork{}
	for _, name := range []string{"cache-fleet-one", "cache-fleet-two", "cache-fleet-three"} {
		network := ledger.addNetwork(ctx, name, 1, nil)
		ledger.paidLot(ctx, network.NetworkId, computeLedgerCredit)
		networks = append(networks, network)
	}
	mimir := &userCacheMimir{environment: "synthetic", counters: map[string]float64{}}
	start := computemodel.ComputeUtcDay(ledger.clock.Now()).AddDate(0, 0, 1)
	last := start.AddDate(0, 0, userCacheFleetDayCount-1)
	for index := range userCacheFleetDayCount {
		day := start.AddDate(0, 0, index)
		ledger.clock.AdvanceTo(day.Add(12 * time.Hour))
		for i, network := range networks {
			for _, model := range userCacheFleetModels {
				share := model.before
				if day.Equal(last) {
					share = model.last
				}
				writeUserCacheUsage(t, ctx, ledger, network, day, model.catalogId, share+userCacheFleetSpread[i])
			}
			runUserPay5Booker(ctx, ledger, work.RegisteredJob(work.ComputeJobSettle), network.NetworkId)
		}
		// the day closes: the recovery's minute, then the rollup at two in the morning
		ledger.clock.AdvanceTo(day.AddDate(0, 0, 1).Add(2 * time.Hour))
		runUserCacheJob(t, ctx, work.ComputeJobOpRecover, nil)
		args, err := (&computeledger.ComputeRollupCursor{Day: day, Phase: computeledger.ComputeRollupPhaseNetworks}).Args()
		if err != nil {
			t.Fatal(err)
		}
		runUserCacheJob(t, ctx, work.ComputeJobRollupDay, args)
		if day.Equal(last) {
			break
		}
		alerts, err := monitor.NewWithSignals(mimir.settings(), monitor.NewComputeLedgerSignal()).RunSignal(ctx, "compute-ledger")
		if err != nil || len(alerts) != 0 {
			t.Fatalf("the fleet's day %d raised %+v, %v", index+1, alerts, err)
		}
	}

	// the reasons: one model twelve points under its median, the other under the floor by a slip too small for a drop
	reading := &userCacheReadEnv{Env: ledger.env}
	rows, err := computemodel.ComputeCacheDays(reading, ctx, start, last.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	judged, err := computeledger.ComputeCacheAlerts(computeledger.DefaultComputeCacheAlertSettings(), last, rows)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]computeledger.ComputeCacheAlert{}
	for _, model := range userCacheFleetModels {
		want[model.alerted] = computeledger.ComputeCacheAlert{Model: model.alerted, HitRate: float64(model.last) / 100,
			BelowFloor: model.last < 80, MedianDrop: 10 <= model.before-model.last}
	}
	got := map[string]computeledger.ComputeCacheAlert{}
	for _, alert := range judged {
		got[alert.Model] = alert
	}
	if !maps.Equal(got, want) {
		t.Fatalf("the fleet's day was judged %+v, want %+v", got, want)
	}

	// the job's own reads again, watched: per-model sums and no network's rows
	if err := computeledger.ComputeCacheAlertDay(reading, ctx, computeledger.DefaultComputeCacheAlertSettings(), last); err != nil {
		t.Fatal(err)
	}
	for _, statement := range reading.read() {
		if strings.Contains(statement, "network_id") || !strings.Contains(statement, "sum(input_tokens)") || !strings.Contains(statement, "sum(cached_tokens)") {
			t.Fatalf("the alert read more than a model's sums: %s", statement)
		}
	}
	if len(reading.read()) != 2 {
		t.Fatalf("the two readings ran %d statements", len(reading.read()))
	}
	checkUserCacheChargeRows(t, ctx, ledger)
	pageUserCacheOnCall(t, ctx, mimir, networks)
}

// One network's settled call of a model on a day, cached percent of its input read from the provider's cache.
func writeUserCacheUsage(t testing.TB, ctx context.Context, ledger *computeLedgerWorld, network *WorldNetwork, day time.Time, catalogId string, percent int64) {
	t.Helper()
	device := network.Owner()
	identity := device.Sidecar().Identity()
	start := day.Add(12 * time.Hour)
	inserted, _, err := computemodel.ComputeOpInsertSettled(ledger.env, ctx, ledger.settings, &computemodel.ComputeOp{
		NetworkId: identity.NetworkId, OpKey: sidecar.NewId(), State: computemodel.ComputeOpStateSettled,
		Kind: computemodel.ComputeChargeKindInference, Provider: int16(computeservice.ComputeProviderCodeEngy), SubjectRef: sidecar.NewId(),
		SidecarId: identity.SidecarId, MemberId: &device.MemberId, CatalogId: &catalogId, StartTime: start,
		Outcome: &computemodel.ComputeOpOutcome{
			Units:         computemodel.ComputeUnits{InputTokens: userCacheFleetInput, OutputTokens: 100, CachedTokens: userCacheFleetInput / 100 * percent},
			AmountNanoUsd: 1000, CostNanoUsd: 900, EndTime: start.Add(time.Second), SettleTime: start.Add(time.Second),
		},
	})
	if err != nil || !inserted {
		t.Fatalf("write the fleet's usage of %s: %v", catalogId, err)
	}
}

// Requires the charge tables to hold what they held before the alert existed, and a booked charge no label.
func checkUserCacheChargeRows(t testing.TB, ctx context.Context, ledger *computeLedgerWorld) {
	t.Helper()
	db, err := ledger.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	columns := map[string][]string{}
	units := []string{}
	err = db.Db(ctx, func(conn operator.DbConn) error {
		columns, units = map[string][]string{}, []string{}
		rows, err := conn.Query(ctx, `
			SELECT table_name::text, column_name::text FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name IN ('compute_charge', 'compute_charge_day')`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var table, column string
			if err := rows.Scan(&table, &column); err != nil {
				return err
			}
			columns[table] = append(columns[table], column)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		names, err := conn.Query(ctx, `SELECT DISTINCT jsonb_object_keys(units) FROM compute_charge`)
		if err != nil {
			return err
		}
		defer names.Close()
		for names.Next() {
			var name string
			if err := names.Scan(&name); err != nil {
				return err
			}
			units = append(units, name)
		}
		return names.Err()
	}, operator.DbReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	for table, want := range userCacheChargeColumns {
		slices.Sort(columns[table])
		if !slices.Equal(columns[table], want) {
			t.Fatalf("%s has the columns %v, want %v", table, columns[table], want)
		}
	}
	counted := []string{"input_tokens", "output_tokens", "cached_tokens", "cache_write_tokens", "cache_write_long_tokens", "seconds", "egress_bytes", "searches"}
	for _, name := range units {
		if !slices.Contains(counted, name) {
			t.Fatalf("a charge's units hold %q", name)
		}
	}
}

// Runs monitor's own watcher over the ledger signal until its page reaches the on-call: one page a model, first to the
// first person, naming no network.
func pageUserCacheOnCall(t testing.TB, ctx context.Context, mimir *userCacheMimir, networks []*WorldNetwork) {
	t.Helper()
	sink := pager.NewFakeSink(pager.DefaultFakeSinkSettings())
	notifier := monitor.NewPagerAlertNotifier(monitor.PagerAlertNotifierSettings{
		Sink: sink, Environment: mimir.environment, Logf: func(string, ...any) {},
	})
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	targets := []string{}
	executions := 0
	signal := &userCacheSignal{Signal: monitor.NewComputeLedgerSignal()}
	err := monitor.NewWithSignals(mimir.settings(), signal).RunExecutionLoop(watchCtx, monitor.RunLoopOptions{},
		func(_ context.Context, signal monitor.Signal, execution monitor.SignalExecution) error {
			executions += 1
			notifier.Handle(signal, execution)
			for _, alert := range execution.Alerts {
				if alert.Class != "compute-cache-day" || alert.Severity != monitor.SeverityPage {
					return fmt.Errorf("the ledger's watch raised %+v", alert)
				}
				targets = append(targets, alert.Target)
			}
			if 0 < len(targets) {
				cancel()
			}
			return nil
		})
	if err != nil || ctx.Err() != nil {
		t.Fatalf("watch the ledger: %v, %v", err, ctx.Err())
	}
	notifier.Close(ctx)
	paged := []string{}
	for _, model := range userCacheFleetModels {
		if model.pages {
			paged = append(paged, model.alerted)
		}
	}
	slices.Sort(targets)
	slices.Sort(paged)
	// two runs in a row over the line, as the signal's sustain asks
	if !slices.Equal(targets, paged) || executions != monitor.DefaultComputeMonitorSettings().PageSustain {
		t.Fatalf("the watch raised %v after %d runs, want %v", targets, executions, paged)
	}
	notifications := sink.Notifications()
	keys := map[string]bool{}
	for _, notification := range notifications {
		if notification.Person != pager.FakeFirstPerson || notification.Page.Class != "compute-cache-day" {
			t.Fatalf("the on-call got %+v", notification)
		}
		keys[notification.Page.DedupKey] = true
	}
	if len(notifications) != len(paged) || len(keys) != len(paged) {
		t.Fatalf("the on-call got %d pages with %d keys, want one a model", len(notifications), len(keys))
	}
	shown, err := json.Marshal(notifications)
	if err != nil {
		t.Fatal(err)
	}
	for _, seen := range append(mimir.answered(), string(shown)) {
		for _, network := range networks {
			for _, name := range []string{network.NetworkId.String(), network.Owner().Sidecar().Identity().SidecarId.String(), "cache-fleet"} {
				if strings.Contains(seen, name) {
					t.Fatalf("the alert names a network, %q", name)
				}
			}
		}
	}
}

// The shipped signal, run again as soon as its last run is handled in place of a minute later.
type userCacheSignal struct{ monitor.Signal }

func (self *userCacheSignal) Cadence() time.Duration { return time.Millisecond }

// The ledger's database as the alert reads it, keeping each statement.
type userCacheReadEnv struct {
	operator.Env

	stateLock  sync.Mutex
	statements []string
}

func (self *userCacheReadEnv) Db() (operator.Db, error) {
	db, err := self.Env.Db()
	if err != nil {
		return nil, err
	}
	return &userCacheReadDb{userCacheDb: db, env: self}, nil
}

func (self *userCacheReadEnv) read() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.statements)
}

// The interface under another name, so what embeds it may define its method Db.
type userCacheDb = operator.Db

type userCacheReadDb struct {
	userCacheDb
	env *userCacheReadEnv
}

func (self *userCacheReadDb) Db(ctx context.Context, callback func(conn operator.DbConn) error, options ...operator.DbOption) error {
	return self.userCacheDb.Db(ctx, func(conn operator.DbConn) error {
		return callback(&userCacheReadConn{DbConn: conn, env: self.env})
	}, options...)
}

type userCacheReadConn struct {
	operator.DbConn
	env *userCacheReadEnv
}

func (self *userCacheReadConn) Query(ctx context.Context, sql string, args ...any) (operator.DbRows, error) {
	func() {
		self.env.stateLock.Lock()
		defer self.env.stateLock.Unlock()
		self.env.statements = append(self.env.statements, sql)
	}()
	return self.DbConn.Query(ctx, sql, args...)
}

// Stands in for the site's Mimir on a services host: it answers the one instant query a ledger run asks from the
// metrics this process publishes now, as a scrape would have stored them.
type userCacheMimir struct {
	environment string

	stateLock sync.Mutex
	// each counter's value when it was last asked for, which its increase counts from
	counters map[string]float64
	answers  []string
}

func (self *userCacheMimir) settings() monitor.SignalSettings {
	compute := monitor.DefaultComputeMonitorSettings()
	compute.Families = []string{"ledger"}
	return monitor.SignalSettings{
		Environment: self.environment, Compute: compute, Source: self,
		Hosts: []monitor.HostSettings{{Name: "services-a.example", LANAddress: "192.0.2.10", OverlayAddress: "192.0.2.10", Roles: []string{"services"}}},
	}
}

func (self *userCacheMimir) answered() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.answers)
}

func (self *userCacheMimir) PostgreSQL(context.Context, string) ([]monitor.Row, error) {
	return nil, errors.New("the ledger's watch reads no table")
}

func (self *userCacheMimir) Redis(context.Context, monitor.HostSettings, int, ...string) (string, error) {
	return "", errors.New("the ledger's watch reads no Redis")
}

var (
	userCacheMimirTerm     = regexp.MustCompile(`label_replace\((.*?),"monitor_check","([^"]+)","__name__","\.\*"\)`)
	userCacheMimirSelector = regexp.MustCompile(`([a-z_]+)\{([^}]*)\}`)
	userCacheMimirMatcher  = regexp.MustCompile(`([a-z_]+)(=~|=)"([^"]*)"`)
	userCacheMimirBy       = regexp.MustCompile(`^max by \(([a-z_]+)\) `)
)

// One sample of an answer.
type userCacheMimirSample struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
}

// Answers the curl command the signal runs on the host. It knows the ledger's own expressions: a count of current
// series, a maximum, whole or by one label, and a counter's increase.
func (self *userCacheMimir) Host(_ context.Context, _ monitor.HostSettings, command string) (string, error) {
	_, rest, asked := strings.Cut(command, "'query=")
	query, _, ended := strings.Cut(rest, "' --data-urlencode 'time=")
	terms := userCacheMimirTerm.FindAllStringSubmatch(query, -1)
	if !asked || !ended || len(terms) == 0 || !strings.HasSuffix(command, "'http://127.0.0.1:3100/prometheus/api/v1/query'") {
		return "", fmt.Errorf("the site's Mimir does not know the command %q", command)
	}
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return "", err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	samples := []*userCacheMimirSample{}
	add := func(check string, label string, labelValue string, value float64) {
		metric := map[string]string{"monitor_check": check}
		if label != "" {
			metric[label] = labelValue
		}
		samples = append(samples, &userCacheMimirSample{Metric: metric, Value: [2]any{time.Now().Unix(), strconv.FormatFloat(value, 'f', -1, 64)}})
	}
	for _, term := range terms {
		expression, check := term[1], term[2]
		selector := userCacheMimirSelector.FindStringSubmatch(expression)
		if selector == nil {
			return "", fmt.Errorf("the site's Mimir does not know the expression %q", expression)
		}
		by := ""
		if grouped := userCacheMimirBy.FindStringSubmatch(expression); grouped != nil {
			by = grouped[1]
		}
		seriesCount := 0
		groupValues := map[string]float64{}
		for _, family := range families {
			if family.GetName() != selector[1] {
				continue
			}
			for _, metric := range family.GetMetric() {
				// what the scraper adds, then the series' own
				labels := map[string]string{"env": self.environment}
				for _, label := range metric.GetLabel() {
					labels[label.GetName()] = label.GetValue()
				}
				matches := true
				for _, matcher := range userCacheMimirMatcher.FindAllStringSubmatch(selector[2], -1) {
					value := labels[matcher[1]]
					if matcher[2] == "=" {
						matches = matches && value == matcher[3]
					} else {
						matches = matches && slices.Contains(strings.Split(matcher[3], "|"), value)
					}
				}
				if !matches {
					continue
				}
				seriesCount += 1
				value := metric.GetGauge().GetValue()
				if counter := metric.GetCounter(); counter != nil {
					value = counter.GetValue()
				}
				if group, seen := groupValues[labels[by]]; !seen || group < value {
					groupValues[labels[by]] = value
				}
			}
		}
		switch {
		case seriesCount == 0:
		case strings.HasPrefix(expression, "count("):
			add(check, "", "", float64(seriesCount))
		case strings.HasPrefix(expression, "sum(increase("):
			value := groupValues[""]
			add(check, "", "", value-self.counters[check])
			self.counters[check] = value
		case strings.HasPrefix(expression, "max"):
			for _, group := range slices.Sorted(maps.Keys(groupValues)) {
				add(check, by, group, groupValues[group])
			}
		default:
			return "", fmt.Errorf("the site's Mimir does not know the expression %q", expression)
		}
	}
	answer, err := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": samples}})
	if err != nil {
		return "", err
	}
	self.answers = append(self.answers, string(answer))
	return string(answer), nil
}
