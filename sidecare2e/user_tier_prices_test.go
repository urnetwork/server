//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-20's world: the release's own Chutes adapter over a stand-in for its two
// public addresses, which list the design's 16 private models of 2026-12-16 and
// count their instances, Cathedral's own adapter with its guide's rooms, the
// signed policy that admits them on a stand-in for ur.io's serving path, and
// compute_provider_prices run each hour of a test clock by the taskworker's
// registration. The api and the taskworker follow the policy and build the job
// as they do in production. The catalog's store, the registry, the API and the
// device are the real ones.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	tierKib = 1024
	tierMib = 1024 * 1024

	tierPriceQwen4    = "Qwen/Qwen4-35B-A3B-TEE"
	tierPriceQwen38   = "Qwen/Qwen3.8-27B-TEE"
	tierPriceDeepSeek = "deepseek-ai/DeepSeek-V4.1-Flash-1214-TEE"
	tierPriceGlm51    = "zai-org/GLM-5.1-TEE"
	tierPriceKimi     = "moonshotai/Kimi-K3-TEE"
)

// The release of the design's list (DESIGN-UI UI-75 to UI-80), and its row's words. The row is read from the release's
// data: this tree's has E4B on desktops too, which TestComputePriceListMatchesPinnedLocalPackages holds to its manifest.
const (
	tierDesignLocalRelease = `{"label":"Gemma 4","packages":[
	{"model":"gemma-4-e2b","variant":"E2B","device_class":"phone","context_window":32768},
	{"model":"gemma-4-e4b","variant":"E4B","device_class":"laptop","context_window":32768,"memory_gib":16},
	{"model":"gemma-4-12b","variant":"12B","device_class":"desktop","context_window":131072},
	{"model":"gemma-4-26b-a4b","variant":"26B A4B","device_class":"desktop","context_window":131072}]}`
	tierDesignDevices = "E2B on phones · E4B on laptops · 12B or 26B A4B on desktops"
	tierDesignWindow  = "32K–128K"
)

// A release whose local model is another, with remote harnesses, in the form
// the release cut exports.
const tierOtherLocalRelease = `{"label":"Juniper 2","remote_use":true,"packages":[
	{"model":"juniper-2-s","variant":"S","device_class":"phone","context_window":32768},
	{"model":"juniper-2-m","variant":"M","device_class":"laptop","context_window":32768,"memory_gib":16},
	{"model":"juniper-2-l","variant":"L","device_class":"desktop","context_window":98304}]}`

// One private model as its seller offers it and as the list must show it: its
// limits in tokens, and its prices in cents for 10 million tokens.
type tierPriceModel struct {
	id        string
	context   int64
	maxOutput int64
	input     int64
	cached    int64
	blended   int64
	output    int64
	community bool
	// The model part of its canonical name, which the policy pins its chute under.
	part string
}

// The chute_id of a listed model, which the signed policy, the catalog and the
// list know it by: a UUID that says nothing of its name.
func tierChuteId(id string) string {
	sum := sha256.Sum256([]byte("tier-chute:" + id))
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

// Kimi K3's raised output, in cents. Its cost is then 125.00 and the list asked 114.00.
const tierRaisedOutput = 15000

// The 16 private models of DESIGN-COMPUTE 48.12, in the order the list shows.
func tierPriceTable() []*tierPriceModel {
	return []*tierPriceModel{
		{id: tierPriceQwen4, context: tierMib, maxOutput: 64 * tierKib, input: 35, cached: 2, blended: 6, output: 210},
		{id: "google/gemma-4-26B-A4B-TEE", context: 256 * tierKib, maxOutput: 64 * tierKib, input: 39, cached: 11, blended: 14, output: 141},
		{id: "inkling/Inkling-2-Mini-TEE", context: 256 * tierKib, maxOutput: 64 * tierKib, input: 29, cached: 14, blended: 16, output: 116},
		{id: tierPriceQwen38, context: 256 * tierKib, maxOutput: 64 * tierKib, input: 72, cached: 20, blended: 26, output: 1500},
		{id: "orcarouter/Qwen3.8-27B-Uncensored", context: 256 * tierKib, maxOutput: 64 * tierKib, input: 72, cached: 36, blended: 40, output: 1800, community: true},
		{id: "Qwen/Qwen3.5-27B-TEE", context: 256 * tierKib, maxOutput: 256 * tierKib, input: 216, cached: 54, blended: 71, output: 1800},
		{id: "google/gemma-4-31B-turbo-TEE", context: 128 * tierKib, maxOutput: 64 * tierKib, input: 144, cached: 85, blended: 91, output: 444},
		{id: tierPriceDeepSeek, context: tierMib, maxOutput: 384 * tierKib, input: 420, cached: 59, blended: 96, output: 1680},
		{id: "dealignai/DeepSeek-V4.1-Flash-1017-UNCENSORED", context: tierMib, maxOutput: 384 * tierKib, input: 420, cached: 59, blended: 96, output: 1680, community: true},
		{id: "dealignai/GLM-5.3-Flash-UNCENSORED", context: tierMib, maxOutput: 128 * tierKib, input: 198, cached: 92, blended: 103, output: 660, community: true},
		{id: "Qwen/Qwen3.6-27B-TEE", context: 256 * tierKib, maxOutput: 64 * tierKib, input: 299, cached: 114, blended: 133, output: 2916},
		{id: "amazon/Ergo-TEE", context: tierMib, maxOutput: 128 * tierKib, input: 1020, cached: 35, blended: 134, output: 3180},
		{id: "coder3101/gemma-4-31B-it-heretic", context: 128 * tierKib, maxOutput: 64 * tierKib, input: 480, cached: 240, blended: 264, output: 1440, community: true},
		{id: "zai-org/GLM-5.2-TEE", context: tierMib, maxOutput: 64 * tierKib, input: 1500, cached: 150, blended: 285, output: 4740},
		{id: tierPriceGlm51, context: 198 * tierKib, maxOutput: 64 * tierKib, input: 1128, cached: 205, blended: 298, output: 3540},
		{id: tierPriceKimi, context: tierMib, maxOutput: 64 * tierKib, input: 2220, cached: 169, blended: 375, output: 11400},
	}
}

// The seller's price of a million tokens for a listed price of 10 million: the
// most whose 1.20 rounds up to it.
func tierPriceCost(listedCents int64) int64 {
	return listedCents * (tierCent / 10) * 5 / 6
}

// Credits as ur prints them.
func tierCredits(nanoUsd int64) string {
	text := fmt.Sprintf("%d.%09d", nanoUsd/computeLedgerCredit, nanoUsd%computeLedgerCredit)
	return strings.TrimSuffix(strings.TrimRight(text, "0"), ".")
}

// A token count in the binary units every surface shows.
func tierTokens(count int64) string {
	if count%tierMib == 0 {
		return fmt.Sprintf("%dM", count/tierMib)
	}
	return fmt.Sprintf("%dK", count/tierKib)
}

// Chutes' stand-in: its public model list and its count of each chute's
// instances, which the hourly read asks for without a key. No capture of the
// live answers names the count, so its names are the test's own
// (tierChutesSettings).
type tierPriceSeller struct {
	stateLock sync.Mutex
	models    []*tierPriceModel
	down      bool
	dropped   int
}

// Changes one model of the seller's own list.
func (self *tierPriceSeller) change(id string, change func(*tierPriceModel)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	index := slices.IndexFunc(self.models, func(listed *tierPriceModel) bool { return listed.id == id })
	changed := *self.models[index]
	change(&changed)
	self.models[index] = &changed
}

// Drops every read of the list until it is up again.
func (self *tierPriceSeller) setDown(down bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.down = down
}

// How many requests went unanswered.
func (self *tierPriceSeller) droppedCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.dropped
}

// Chutes' adapter as a release builds it, given the names this stand-in answers in.
func tierChutesSettings() *computeservice.ComputeChutesProviderSettings {
	settings := computeservice.DefaultComputeChutesProviderSettings()
	settings.Tee.InvocationIdHeader = "X-Tier-Invocation-Id"
	settings.Instances.Names = computeservice.ComputeChutesInstancesNames{Chutes: ".", ChuteId: "tier_chute", InstanceCount: "tier_active"}
	return settings
}

// Answers the two addresses, and drops a read of the list while the seller is down.
func (self *tierPriceSeller) RoundTrip(request *http.Request) (*http.Response, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if request.Method != http.MethodGet || request.Header.Get("Authorization") != "" {
		return nil, fmt.Errorf("the hourly read sent %s with a key: %t", request.Method, request.Header.Get("Authorization") != "")
	}
	settings := computeservice.DefaultComputeChutesProviderSettings()
	var answer any
	switch request.URL.String() {
	case settings.ModelsUrl:
		if self.down {
			self.dropped++
			return nil, errors.New("the seller's connection dropped")
		}
		// A standard model, whose provider reads the prompt, is on Chutes' list
		// and never on URnetwork's.
		models := []map[string]any{{"id": "Qwen/Qwen3-32B", "confidential_compute": false, "context_length": 40 * tierKib}}
		for _, listed := range self.models {
			dollars := func(listedCents int64) json.Number { return json.Number(tierCredits(tierPriceCost(listedCents))) }
			models = append(models, map[string]any{
				"id": listed.id, "confidential_compute": true, "chute_id": tierChuteId(listed.id),
				"context_length": listed.context, "max_output_length": listed.maxOutput, "supported_features": []string{"tools"},
				"pricing": map[string]any{"prompt": dollars(listed.input), "completion": dollars(listed.output), "input_cache_read": dollars(listed.cached)},
			})
		}
		answer = map[string]any{"object": "list", "data": models}
	case settings.Instances.Url:
		counts := []map[string]any{}
		for _, listed := range self.models {
			counts = append(counts, map[string]any{"tier_chute": tierChuteId(listed.id), "tier_active": 2})
		}
		answer = counts
	default:
		return nil, fmt.Errorf("the hourly read asked %s", request.URL.Host)
	}
	body, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
}

// The price list's world and its hourly job.
type tierPriceWorld struct {
	*computeLedgerWorld
	seller   *tierPriceSeller
	jobClock *sidecartest.FakeClock
	fake     *computetest.FakeComputePolicy
	// The serving path the api and the taskworker read the signed policy and its tickets from.
	host *computetest.FakeTicketHost
}

// The sellers behind the price table, each let through its gate, and the job that turns their prices into the catalog.
func newTierPriceWorld(t testing.TB, ctx context.Context, ledger *computeLedgerWorld) *tierPriceWorld {
	t.Helper()
	self := &tierPriceWorld{
		computeLedgerWorld: ledger,
		seller:             &tierPriceSeller{models: tierPriceTable()},
		jobClock:           sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Second)),
	}
	ids := []*sidecar.InferProviderModel{}
	for _, listed := range self.seller.models {
		ids = append(ids, &sidecar.InferProviderModel{Id: listed.id, Label: sidecar.ComputeLabelAp})
	}
	names, err := sidecar.InferNormalizeModelId(string(computeservice.ComputeProviderIdChutes), ids, sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	for i, listed := range self.seller.models {
		if listed.part = names[i].Model; listed.part == "" || names[i].Collides {
			t.Fatalf("%s names no model of its own: %+v", listed.id, names[i])
		}
	}
	if self.fake, err = computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: self.jobClock, Seed: t.Name()}); err != nil {
		t.Fatal(err)
	}
	self.host = self.fake.NewTicketHost()
	self.publishPolicy(1, nil)

	settings := computeservice.DefaultComputeProviderSettings()
	settings.Environment = server.RequireEnv()
	sellers := []computeservice.ComputeProviderId{computeservice.ComputeProviderIdChutes, computeservice.ComputeProviderIdCathedral}
	for _, seller := range sellers {
		settings.ProviderEnvironments[seller] = []string{settings.Environment}
	}
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	for _, seller := range sellers {
		gate, known := computeservice.ComputeProviderGateOf(seller)
		if !known {
			t.Fatalf("this build has no %s", seller)
		}
		if _, err := computeservice.NewComputeProviderStore(db, settings).RecordGate(ctx, seller, &computeservice.ComputeProviderGateResult{
			Gate: gate, Passed: true, By: "tier-fixture", Evidence: "synthetic seller",
		}, self.jobClock.Now()); err != nil {
			t.Fatalf("gate %s: %v", seller, err)
		}
	}
	t.Cleanup(controller.Testing_UseComputeTierProviders(t, sellers...))
	run, err := controller.NewComputeProviderPricesRun(&controller.ComputeProviderPricesArgs{
		Env: self.env, Clock: self.jobClock,
		Registry: func(args *computeservice.ComputeProviderRegistryArgs) error {
			args.Settings.Chutes = tierChutesSettings()
			args.HttpClient = &http.Client{Transport: self.seller}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// An hour before the policy is confirmed writes no list.
	if err := run(ctx); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
		t.Fatalf("compute_provider_prices ran with no confirmed policy: %v", err)
	}
	t.Cleanup(work.InstallComputeProviderPrices(run))
	follower, err := self.fake.FollowerSettings(false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(controller.InstallComputePolicy(ctx, &controller.ComputePolicyArgs{
		Settings: follower, Sources: []sidecar.ComputePolicySource{self.host}, Clock: self.jobClock,
		Open: func(context.Context) bool { return true }, TeeEligibility: self.eligible,
	}))
	self.awaitPolicy(ctx, 1)
	return self
}

// Every TEE seller passes its own production gate for as long as the policy.
func (self *tierPriceWorld) eligible(_ context.Context, policy *sidecar.ComputePolicy, _ *sidecar.ComputePolicyProvider) time.Time {
	return policy.NotAfter()
}

// Waits until the processes hold version, moving the clock to their next read
// of the serving path where they hold an earlier one.
func (self *tierPriceWorld) awaitPolicy(ctx context.Context, version uint64) {
	t := self.t
	t.Helper()
	for {
		// The follower waits on the clock again only once its pass is done.
		if err := self.jobClock.AwaitTimers(ctx, 1); err != nil {
			t.Fatalf("no process follows the policy: %v", err)
		}
		policy := controller.InstalledComputePolicy()
		if policy != nil && policy.Version == version {
			return
		}
		if policy == nil || version < policy.Version {
			t.Fatalf("the processes hold the policy %+v, wanted version %d", policy, version)
		}
		self.jobClock.AdvanceTo(self.jobClock.PendingTimers()[0])
	}
}

// Signs the policy's next version and publishes it with a ticket that names it
// from now on. It pins the seller's models, says which are community builds and
// carries what the bench measured of a model's cache.
func (self *tierPriceWorld) publishPolicy(version uint64, measured map[string][]sidecar.InferBenchCache) {
	t := self.t
	t.Helper()
	policy := self.fake.NewPolicy(version)
	provider := policy.Provider(string(computeservice.ComputeProviderIdChutes))
	provider.Models = []*sidecar.ComputePolicyModel{}
	for _, listed := range self.seller.models {
		provider.Models = append(provider.Models, &sidecar.ComputePolicyModel{
			Model: listed.part, ProviderModelId: tierChuteId(listed.id), CommunityBuild: listed.community, BenchCache: measured[listed.id],
		})
	}
	signed, err := self.fake.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := self.fake.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	self.host.Publish(signed)
	self.host.Sit(batch)
}

// Runs the hour's compute_provider_prices as the taskworker dispatches it.
func (self *tierPriceWorld) hour(ctx context.Context) {
	self.t.Helper()
	registered := work.RegisteredJob(work.ComputeJobProviderPrices)
	if registered == nil {
		self.t.Fatal("the taskworker binds no compute_provider_prices")
	}
	if next, err := registered.Run(ctx, nil); err != nil || next != nil {
		self.t.Fatalf("compute_provider_prices left %q, %v", next, err)
	}
}

// One reading of the price list, the same rows on every surface, and what the
// terminal printed of it.
type tierPriceReading struct {
	list    *computemodel.ComputePriceList
	printed []string
}

// The model's row in the price list, nil without one.
func (self *tierPriceReading) model(id string) *computemodel.ComputePriceListModel {
	index := slices.IndexFunc(self.list.Models, func(row *computemodel.ComputePriceListModel) bool { return row.ProviderModelId == tierChuteId(id) })
	if index < 0 {
		return nil
	}
	return self.list.Models[index]
}

// The list in a plan sheet's answer.
func tierPriceList(t testing.TB, label string, word string, err error) *computemodel.ComputePriceList {
	t.Helper()
	sheet := tierDecode[sidecar.ComputeTiers](t, label, word, err)
	list := &computemodel.ComputePriceList{}
	if len(sheet.Plans) != 6 || json.Unmarshal(sheet.PriceList, list) != nil || list.CatalogVersion == 0 {
		t.Fatalf("%s holds %d plans and no price list: %s", label, len(sheet.Plans), sheet.PriceList)
	}
	return list
}

// Reads the list in dana's app, at her terminal and as the products page's
// public feed, and holds the three to one another.
func (self *tierPriceWorld) read(ctx context.Context, laptop *tierLaptop) *tierPriceReading {
	t := self.t
	t.Helper()
	word, err := laptop.compute.Tiers()
	reading := &tierPriceReading{list: tierPriceList(t, "the app's price list", word, err)}
	want, err := json.Marshal(reading.list)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := laptop.ur(ctx, "compute", "plan", "--prices", "--json")
	surfaces := map[string]*computemodel.ComputePriceList{"ur compute plan --prices --json": tierPriceList(t, "ur's price list", encoded, err)}
	status, page, err := self.T3().Api().Call(ctx, http.MethodGet, "/compute/tiers", "", nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("the products page's feed answered HTTP %d, %v", status, err)
	}
	surfaces["the products page's feed"] = tierPriceList(t, "the products page's feed", string(page), nil)
	for label, list := range surfaces {
		if got, err := json.Marshal(list); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s shows %s, and the app %s", label, got, want)
		}
	}
	printed, err := laptop.ur(ctx, "compute", "plan", "--prices")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{word, encoded, string(page), printed} {
		for _, claim := range []string{"tenth of", "one-tenth", "1/10", "10% of input", "90% off", "90% less"} {
			if strings.Contains(strings.ToLower(text), claim) {
				t.Fatalf("a surface says cached input costs a fixed share of input: %q", claim)
			}
		}
	}
	reading.printed = strings.Split(strings.TrimRight(printed, "\n"), "\n")
	return reading
}

// Every private model of the list by the name ur prints.
func (self *tierPriceReading) names() []string {
	names := []string{}
	for _, listed := range self.list.Models {
		names = append(names, listed.Provider+"/"+listed.Model)
	}
	return names
}

// The line of ur's list that starts with prefix.
func (self *tierPriceReading) line(t testing.TB, prefix string) (int, string) {
	t.Helper()
	index := slices.IndexFunc(self.printed, func(line string) bool { return strings.HasPrefix(line, prefix) })
	if index < 0 {
		t.Fatalf("ur printed no line for %q in:\n%s", prefix, strings.Join(self.printed, "\n"))
	}
	return index, self.printed[index]
}

// Holds the list's private models to want, in want's order, as the list has
// them and as the terminal prints them. measured is a model's cache use in
// basis points where the bench has one.
func (self *tierPriceReading) requireModels(t testing.TB, phase string, want []*tierPriceModel, measured map[string]int64) {
	t.Helper()
	if len(self.list.Models) != len(want) || self.list.TokenCount != 10_000_000 {
		t.Fatalf("%s: %d models for %d tokens, want %d", phase, len(self.list.Models), self.list.TokenCount, len(want))
	}
	last := -1
	for i, listed := range want {
		row := self.list.Models[i]
		cacheUse, bench := measured[listed.id]
		source := "measured"
		if !bench {
			cacheUse, source = 9_000, "projected"
		}
		if row.ProviderModelId != tierChuteId(listed.id) || row.Model != listed.part || row.ContextWindow != listed.context || row.MaxOutput != listed.maxOutput ||
			row.InputNanoUsd != listed.input*tierCent || row.CachedNanoUsd != listed.cached*tierCent || row.BlendedInputNanoUsd != listed.blended*tierCent ||
			row.OutputNanoUsd != listed.output*tierCent || row.CommunityBuild != listed.community || row.CacheUseBasisPoints != cacheUse || row.CacheUseMeasured != bench {
			t.Fatalf("%s: row %d is %+v, want %+v with a cache use of %d %s", phase, i, *row, *listed, cacheUse, source)
		}
		name := string(computeservice.ComputeProviderIdChutes) + "/" + listed.part
		index, line := self.line(t, name+" ")
		fields := []string{name}
		if listed.community {
			fields = append(fields, "(community", "build)")
		}
		fields = append(fields, tierTokens(listed.context), tierTokens(listed.maxOutput), tierCredits(listed.blended*tierCent), tierCredits(listed.output*tierCent),
			tierCredits(listed.input*tierCent), tierCredits(listed.cached*tierCent), fmt.Sprintf("%d.%02d%%", cacheUse/100, cacheUse%100), source)
		if !slices.Equal(strings.Fields(line), fields) || index <= last {
			t.Fatalf("%s: ur prints line %d %q after line %d, want %v", phase, index, line, last, fields)
		}
		last = index
	}
}

// Holds the list's free first row to the release's packages: its name, the
// variants of each class of device and the contexts they carry.
func (self *tierPriceReading) requireLocal(t testing.TB, label string, window string, devices string, remote bool) {
	t.Helper()
	local := self.list.LocalModel
	if local == nil || local.Label != label || local.RemoteUse != remote {
		t.Fatalf("the local row is %+v, want %s", local, label)
	}
	const note = "Use it from your other devices too, while it's connected to your network."
	index, line := self.line(t, label+"  Local · free")
	if line != label+"  Local · free  Context "+window+"  Max output —" || index+1 >= len(self.printed) || strings.TrimSpace(self.printed[index+1]) != devices {
		t.Fatalf("ur prints the local row %q", self.printed[index:min(index+3, len(self.printed))])
	}
	if first, _ := self.line(t, "Private models per 10000000 tokens"); first < index {
		t.Fatal("a private model is listed before the local one")
	}
	if noted := strings.Contains(strings.Join(self.printed, "\n"), note); noted != remote {
		t.Fatalf("the note on other devices shows %t, want %t", noted, remote)
	}
}

// Rooms at Cathedral's price times 1.20 for a day, search and storage.
func (self *tierPriceReading) requireRates(t testing.TB) {
	t.Helper()
	days := map[string]int64{"cpu-1": 144, "cpu-2s": 288, "cpu-2": 576, "cpu-4": 1152}
	if len(self.list.Enclaves) != len(days) {
		t.Fatalf("the list has %d enclave rows, want %d", len(self.list.Enclaves), len(days))
	}
	for _, row := range self.list.Enclaves {
		day := days[row.ShapeId] * computeLedgerCredit / 1000
		hour := day / 24
		if day == 0 || row.HourNanoUsd != hour || row.DayNanoUsd != day || row.MonthNanoUsd != 730*hour {
			t.Fatalf("the list prices an enclave as %+v", *row)
		}
		want := fmt.Sprintf("%s (cathedral)  %s per hour, %s a day, about %s a month", row.ShapeId, tierCredits(hour), tierCredits(day), tierCredits(730*hour))
		if _, line := self.line(t, row.ShapeId+" "); line != want {
			t.Fatalf("ur prints %q, want %q", line, want)
		}
	}
	if self.list.SearchNanoUsd != 12*computeLedgerCredit/1000 || self.list.StorageGbMonthNanoUsd != 5*tierCent {
		t.Fatalf("a search costs %d and a GB a month %d", self.list.SearchNanoUsd, self.list.StorageGbMonthNanoUsd)
	}
	for _, line := range []string{"Web search  0.012 each", "Hosted storage  0.05 per GB a month"} {
		if !slices.Contains(self.printed, line) {
			t.Fatalf("ur does not print %q", line)
		}
	}
}

// A lab model's list price a million tokens, in hundredths of a cent, on the
// day of the design's reading, and from the day the lab announced another.
type tierLabPrice struct {
	model  string
	score  int64
	from   time.Time
	input  int64
	cached int64
	output int64
}

// The labs' own prices and Terminal-Bench 4.1 scores of 2026-12-15 and
// 2026-12-16, for the models the card names.
func tierLabPrices() []*tierLabPrice {
	newYear := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	return []*tierLabPrice{
		{model: "Opus 5.5", score: 5910, input: 40000, cached: 2000, output: 200000},
		{model: "GPT-6.1 Terra", score: 5660, input: 10000, cached: 500, output: 50000},
		{model: "Gemini 4 Hydrogen", score: 5510, input: 15000, cached: 750, output: 75000},
		{model: "Grok 4.7", score: 2420, input: 20000, cached: 5000, output: 60000},
		{model: "Haiku 5.5", score: 3330, input: 1000, cached: 100, output: 5000},
		{model: "GPT-6 Luna", score: 1260, input: 1000, cached: 100, output: 5000},
		{model: "Gemini 3.8 Flash", score: 1820, input: 7500, cached: 750, output: 37500},
		{model: "Gemini 3.8 Flash", score: 1820, from: newYear, input: 15000, cached: 1500, output: 75000},
		{model: "Grok 4.3", input: 12500, cached: 2000, output: 25000},
	}
}

// A lab model's price in effect at a day.
func tierLabPriceAt(t testing.TB, name string, at time.Time) *tierLabPrice {
	t.Helper()
	var price *tierLabPrice
	for _, listed := range tierLabPrices() {
		if listed.model == name && !at.Before(listed.from) {
			price = listed
		}
	}
	if price == nil {
		t.Fatalf("the test has no list price for %s", name)
	}
	return price
}

// The agent mix: 230 input tokens for each output token, 90% of them cached.
func tierMixCost(input int64, cached int64, output int64) int64 {
	return 23*input + 207*cached + output
}

// How many times less a private model costs than a lab's on the mix, in tenths
// rounded half up, whole from ten up.
func tierMultipleTenths(private *tierPriceModel, lab *tierLabPrice) int64 {
	// Cents for 10 million tokens are ten times the hundredths a million.
	privateCost := tierMixCost(private.input, private.cached, private.output) * 10
	labCost := tierMixCost(lab.input, lab.cached, lab.output)
	if tenths := (labCost*20 + privateCost) / (2 * privateCost); tenths < 100 {
		return tenths
	}
	return (labCost*2 + privateCost) / (2 * privateCost) * 10
}

// Holds the comparison card to the catalog this list shows, the labs' prices
// and the scores: the local row, the two private rows and the footnote's facts.
func (self *tierPriceReading) requireCard(t testing.TB, phase string, at time.Time, models []*tierPriceModel) {
	t.Helper()
	card := self.list.FrontierComparison
	if card == nil || card.Local == nil || card.PricesReadDate != "2026-12-15" || !slices.Equal(card.ScoresReadDates, []string{"2026-12-15", "2026-12-16"}) ||
		card.CatalogReadDate != at.Format(time.DateOnly) || card.InputTokensPerOutputToken != 230 || card.CachedInputBasisPoints != 9_000 ||
		!slices.Equal(card.Labs, []string{"claude", "openai", "google", "grok"}) {
		t.Fatalf("%s: the comparison card is %+v", phase, card)
	}
	if card.Local.Name != "Gemma 4" || !slices.Equal(card.Local.GoodFor, []string{"quick_research_web_search", "personal_information_processing"}) || len(card.Local.Cells) != 4 {
		t.Fatalf("%s: the card's first row is %+v", phase, *card.Local)
	}
	for i, name := range []string{"Haiku 5.5", "GPT-6 Luna", "Gemini 3.8 Flash", "Grok 4.3"} {
		cell, price := card.Local.Cells[i], tierLabPriceAt(t, name, at)
		// Hundredths of a cent a million are tenths of a cent for 10 million.
		if cell.Lab != card.Labs[i] || cell.Model != name || cell.InputNanoUsd != price.input*tierCent/10 || cell.OutputNanoUsd != price.output*tierCent/10 {
			t.Fatalf("%s: the smallest model of %s is %+v", phase, card.Labs[i], *cell)
		}
	}
	rows := []struct {
		id, name string
		score    int64
		goodFor  []string
		labs     []string
	}{
		{tierPriceDeepSeek, "DeepSeek V4.1 Flash 1214", 5300, []string{"product_development", "it_operations", "document_processing"},
			[]string{"Opus 5.5", "GPT-6.1 Terra", "Gemini 4 Hydrogen", "Grok 4.7"}},
		{tierPriceQwen4, "Qwen4 35B A3B", 2120, []string{"support_center_triage", "data_tagging_routing", "sales_operations"},
			[]string{"Haiku 5.5", "GPT-6 Luna", "Gemini 3.8 Flash", "Grok 4.7"}},
	}
	if len(card.Rows) != len(rows) {
		t.Fatalf("%s: the card has %d private rows, want %d", phase, len(card.Rows), len(rows))
	}
	for i, want := range rows {
		row := card.Rows[i]
		model := models[slices.IndexFunc(models, func(listed *tierPriceModel) bool { return listed.id == want.id })]
		if row.Model != model.part || row.Name != want.name || row.ScoreBasisPoints != want.score || !slices.Equal(row.GoodFor, want.goodFor) ||
			row.InputNanoUsd != model.input*tierCent || row.OutputNanoUsd != model.output*tierCent || len(row.Cells) != len(want.labs) {
			t.Fatalf("%s: the card's row %d is %+v, want %s", phase, i, *row, want.name)
		}
		for column, name := range want.labs {
			cell, price := row.Cells[column], tierLabPriceAt(t, name, at)
			if cell == nil || cell.Lab != card.Labs[column] || cell.Model != name || cell.ScoreBasisPoints != price.score || cell.Direction != computemodel.ComputeFrontierDirectionLess ||
				cell.MultipleTenths != tierMultipleTenths(model, price) || cell.InputNanoUsd != price.input*tierCent/10 || cell.OutputNanoUsd != price.output*tierCent/10 {
				t.Fatalf("%s: %s beside %s is %+v, want %d tenths less", phase, want.name, name, cell, tierMultipleTenths(model, price))
			}
		}
	}
	caveats := []string{}
	for _, caveat := range card.Caveats {
		caveats = append(caveats, fmt.Sprintf("%s %s %s %d %d %s", caveat.Name, caveat.Kind, caveat.PairedModel, caveat.IndexScore, caveat.PairedIndexScore, caveat.IndexNearerModel))
	}
	if want := []string{"DeepSeek V4.1 Flash 1214 nearer Opus 5.5 41 59 Haiku 5.5", "Qwen4 35B A3B below GPT-6 Luna 25 28 ", "Qwen4 35B A3B below Haiku 5.5 25 37 "}; !slices.Equal(caveats, want) {
		t.Fatalf("%s: the footnote's caveats are %q, want %q", phase, caveats, want)
	}
}

// Sends a direct call's settlement on the broker's own route, as the device's
// router does.
type tierSettleRoute struct {
	client *sidecar.ComputeServiceClient
}

// Settles at the broker over HTTP.
func (self *tierSettleRoute) Settle(ctx context.Context, request *protocol.InferSettleRequest) (*protocol.InferSettleAnswer, error) {
	answer := &protocol.InferSettleAnswer{}
	if err := self.client.Post(ctx, computeservicePath(computeservice.ComputeRouteInferSettle), request, answer, 0); err != nil {
		return nil, err
	}
	return answer, nil
}

// A route's path, without its method.
func computeservicePath(route string) string {
	_, path, _ := strings.Cut(route, " ")
	return path
}

// Settles a kept call through the device's keeper and answers what the broker
// charged for it.
func (self *directComputeWorld) settleTierCall(ctx context.Context, caller *directComputeCaller, call *sidecar.InferDirectCall) int64 {
	t := self.t
	t.Helper()
	keeperCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	settings := sidecar.DefaultInferSettings()
	settings.DirectSettleAnswerWait = self.HostsSettings().CaseTimeout
	keeper, err := sidecar.NewInferDirectSettlementKeeper(keeperCtx, &sidecar.InferDirectSettlementKeeperArgs{
		Settings: settings, Broker: &tierSettleRoute{client: caller.Broker},
	})
	if err != nil {
		t.Fatal(err)
	}
	self.awaitProviderEnd(ctx, call.Nonce)
	charge := keeper.Keep(ctx, call)
	if charge == nil || charge.Usage == nil || len(keeper.Kept()) != 0 {
		t.Fatalf("the broker did not settle the call of catalog version %d: %+v", call.CatalogVersion, charge)
	}
	return int64(charge.Usage.ChargeNanoUsd)
}

// Publishes the catalog's next version with one model's output price raised, as
// a day's rebuild does after its seller raised it.
func (self *directComputeWorld) raiseTierOutput(ctx context.Context, model string, outputNanoUsdPerMillion int64) uint64 {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, self.settings.Broker)
	newest, err := store.Newest(ctx, 1)
	if err != nil || len(newest) != 1 {
		t.Fatalf("read the standing catalog: %d versions, %v", len(newest), err)
	}
	raised := newest[0]
	index := slices.IndexFunc(raised.Answer.GetModels(), func(listed *protocol.InferCatalogModel) bool { return listed.GetModel() == model })
	raised.Answer.Models[index].OutputNanoUsdPerMillion = outputNanoUsdPerMillion
	raised.Version++
	raised.PublishedTime = self.clock.Now()
	raised.Answer.Version, raised.Answer.PublishedMs = raised.Version, raised.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, raised); err != nil {
		t.Fatal(err)
	}
	return raised.Version
}
