//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What TIER-11 to TIER-15 share: the scheduled run's receipt, a person's desktop app over a daemon that serves an
// enrolled device, and the compute plan bought through that app at the synthetic Stripe.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// The line a Stripe child prints once its case held, which its parent turns into the schedule's receipt.
const tierRunChildResult = "SIDECAR_E2E_TIER_CHILD_RESULT "

// One run of a TIER case: the schedule's seed and chaos mode, or seed 1 and no chaos where a person runs the test.
type tierRun struct {
	caseId string
	seed   string
	number uint64
	chaos  bool
	faults int
	// the case's body reached its end
	completed bool
}

// Reads the schedule's settings. All of them, or none.
func readTierRun(t testing.TB, caseId string) *tierRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	seed := os.Getenv(worldBurstSeedEnv)
	if !legSet && !variantSet && !chaosSet && seed == "" {
		seed, leg, variant, chaos = "1", "stack", "default", "0"
	}
	number, err := strconv.ParseUint(seed, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(number, 10) != seed {
		t.Fatalf("%s's schedule needs the default stack variant, a canonical decimal seed and an explicit chaos mode", caseId)
	}
	return &tierRun{caseId: caseId, seed: seed, number: number, chaos: chaos == "1"}
}

// At the checkpoint the seed picks among count, a chaos run stops block and starts it again, so what the person did
// before is read back from the stores by a new instance.
func (self *tierRun) checkpoint(t testing.TB, world *World, block string, checkpoint int, count int) {
	t.Helper()
	if !self.chaos || self.number%uint64(count) != uint64(checkpoint) {
		return
	}
	if err := world.Stop(block); err != nil {
		t.Fatalf("%s stops %s: %v", self.caseId, block, err)
	}
	if err := world.Start(block); err != nil {
		t.Fatalf("%s starts %s again: %v", self.caseId, block, err)
	}
	self.faults += 1
}

// The same for the direct fixture's broker, once the new one knows the calling devices.
func (self *tierRun) checkpointBroker(ctx context.Context, world *directComputeWorld, checkpoint int, count int, devices ...*sidecart3.T3Device) {
	world.t.Helper()
	before := self.faults
	self.checkpoint(world.t, world.World, worldBlockComputeLedger, checkpoint, count)
	if self.faults == before {
		return
	}
	world.awaitBroker(ctx)
	for _, device := range devices {
		world.awaitCaller(ctx, device)
	}
}

// Prints the receipt of a case that ran in this process.
func (self *tierRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed || self.chaos != (self.faults == 1) {
		t.Fatalf("%s did not finish: completed %t, %d faults", self.caseId, self.completed, self.faults)
	}
	t.Log(self.receipt())
}

// Ends a case whose other part, in the test part, no release can do yet: it prints no receipt, which would say the
// whole case held.
func (self *tierRun) reportWithout(t testing.TB, part string) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed || self.chaos != (self.faults == 1) {
		t.Fatalf("%s did not finish: completed %t, %d faults", self.caseId, self.completed, self.faults)
	}
	t.Logf("%s holds as far as this test goes, seed %s, %d faults. No receipt: %s says what no release does yet", self.caseId, self.seed, self.faults, part)
}

// The line the schedule reads.
func (self *tierRun) receipt() string {
	return fmt.Sprintf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.caseId, self.seed, self.chaos, self.faults)
}

// The same for a case that runs in the Stripe helper's child, whose output only its parent logs.
func (self *tierRun) reportChild(t *testing.T, childOutput []byte, ranChild bool) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !ranChild {
		if !self.completed || self.chaos != (self.faults == 1) {
			t.Fatalf("%s did not finish: completed %t, %d faults", self.caseId, self.completed, self.faults)
		}
		fmt.Printf("%s%s\n", tierRunChildResult, self.receipt())
		return
	}
	receipt := ""
	for line := range strings.SplitSeq(string(childOutput), "\n") {
		if found, ok := strings.CutPrefix(line, tierRunChildResult); ok {
			if receipt != "" {
				t.Fatalf("%s's child finished twice", self.caseId)
			}
			receipt = found
		}
	}
	if receipt == "" {
		t.Fatalf("%s's child ended with no receipt:\n%s", self.caseId, childOutput)
	}
	t.Log(receipt)
}

// One person's desktop app, on the daemon of their own enrolled device.
type tierApp struct {
	*sdk.Sidecar
	t      testing.TB
	device *sidecart3.T3Device
	daemon *sidecar.Daemon
}

// Opens the app. Its daemon serves the plan's, the events' and any further methods as ur daemon does, over the device
// the person already enrolled, and every call is the person's own.
func openTierApp(ctx context.Context, t testing.TB, device *sidecart3.T3Device, further func(*sidecar.Daemon) []*sidecar.DaemonMethod) *tierApp {
	t.Helper()
	running := device.Sidecar()
	directory, err := os.MkdirTemp("", "tier-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	settings := sdk.DefaultSidecarSettings()
	settings.DaemonSocketDir = directory
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: settings.Instance, StateDirectory: directory, Version: sidecar.Version,
		SocketPath: filepath.Join(directory, sidecar.DaemonAppGroupSocketName(settings.Instance)),
		Local:      sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("stop the app's daemon: %v", err)
		}
	})
	identity := running.Identity()
	if err := daemon.AddSidecar(identity.NetworkId, running); err != nil {
		t.Fatal(err)
	}
	// ur daemon attaches each device it runs, so the app hears its events
	t.Cleanup(daemon.Events().Attach(running))
	methods := sidecar.DaemonComputeMethods(&sidecar.DaemonComputeBackends{
		Personal: func(context.Context, *sidecar.DaemonCall) bool { return true },
	})
	methods = append(methods, sidecar.DaemonEventsMethod(daemon.Events()), &sidecar.DaemonMethod{
		Name: "status",
		Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			status := running.Status()
			return map[string]any{"networks": []map[string]any{{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
			}}}, nil
		},
	})
	if further != nil {
		methods = append(methods, further(daemon)...)
	}
	for _, method := range methods {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	opened, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := opened.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close the app: %v", err)
		}
	})
	userRecoveryWait(ctx, t, "the app's enrolled device", func() (bool, error) {
		id := opened.GetSidecarId()
		return id != nil && id.String() == identity.SidecarId.String(), nil
	})
	return &tierApp{Sidecar: opened, t: t, device: device, daemon: daemon}
}

// The plan sheet's answer, as the app reads it.
func (self *tierApp) tiers() *sidecar.ComputeTiers {
	self.t.Helper()
	word, err := self.Compute().Tiers()
	plans := &sidecar.ComputeTiers{}
	if err != nil || json.Unmarshal([]byte(word), plans) != nil || len(plans.Plans) == 0 {
		self.t.Fatalf("the plan sheet: %s, %v", word, err)
	}
	return plans
}

// The balance page's answer, the months set aside among it.
func (self *tierApp) balance() *sidecar.ComputeBalance {
	self.t.Helper()
	word, err := self.Compute().Balance()
	balance := &sidecar.ComputeBalance{}
	if err != nil || json.Unmarshal([]byte(word), balance) != nil {
		self.t.Fatalf("the balance page: %s, %v", word, err)
	}
	return balance
}

// The sheet the app opens for action after a balance refusal, "" where it opens none.
func (self *tierApp) upsell(action *sidecar.ComputeAction) *sidecar.ComputeUpsell {
	self.t.Helper()
	encoded, err := json.Marshal(action)
	if err != nil {
		self.t.Fatal(err)
	}
	word, err := self.Compute().Upsell(string(encoded))
	upsell := &sidecar.ComputeUpsell{}
	if err != nil || json.Unmarshal([]byte(word), upsell) != nil {
		self.t.Fatalf("the sheet for %s: %s, %v", encoded, word, err)
	}
	return upsell
}

// The plan of that name, nil without one.
func tierPlan(t testing.TB, plans *sidecar.ComputeTiers, name string) *sidecar.ComputePlan {
	t.Helper()
	for _, plan := range plans.Plans {
		if plan.Plan == name {
			return plan
		}
	}
	t.Fatalf("the plan sheet has no %s", name)
	return nil
}

// Takes tier from the plan sheet: its review, Continue, the card on Stripe's page, and the two signed events Stripe
// sends, each twice. The subscription's id.
func (self *tierApp) subscribe(ctx context.Context, world *computeLedgerStripeFixture, tier string) string {
	self.t.Helper()
	plan := tierPlan(self.t, self.tiers(), tier)
	if plan.MonthNanoUsd <= 0 {
		self.t.Fatalf("the sheet shows no price for %s: %+v", tier, plan)
	}
	address, err := self.Compute().Subscribe(tier)
	if err != nil {
		self.t.Fatalf("Continue on %s: %v", tier, err)
	}
	sessionId, ok := strings.CutPrefix(address, world.checkoutUrlBase)
	if !ok || sessionId == "" {
		self.t.Fatalf("Continue on %s opened %q, not a page of the synthetic Stripe", tier, address)
	}
	if _, err := world.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "tier-" + self.device.Name}); err != nil {
		self.t.Fatalf("pay for %s: %v", tier, err)
	}
	if err := world.deliverStripeObject(ctx, "checkout.session.completed", sessionId); err != nil {
		self.t.Fatal(err)
	}
	subscriptionId := ""
	for _, event := range world.stripe.Events().All() {
		var body struct {
			Data struct {
				Object struct {
					Id           string `json:"id"`
					Subscription string `json:"subscription"`
				} `json:"object"`
			} `json:"data"`
		}
		if event.Type == "checkout.session.completed" && json.Unmarshal(event.Body, &body) == nil && body.Data.Object.Id == sessionId {
			subscriptionId = body.Data.Object.Subscription
		}
	}
	if subscriptionId == "" {
		self.t.Fatalf("%s's checkout made no subscription", tier)
	}
	world.deliverTierInvoice(ctx, subscriptionId)
	return subscriptionId
}

// Delivers a subscription's newest paid invoice, twice.
func (self *computeLedgerStripeFixture) deliverTierInvoice(ctx context.Context, subscriptionId string) {
	self.t.Helper()
	invoices := self.stripe.SubscriptionInvoices(subscriptionId)
	if len(invoices) == 0 {
		self.t.Fatal("the subscription has no invoice")
	}
	if err := self.deliverStripeObject(ctx, "invoice.paid", invoices[len(invoices)-1]); err != nil {
		self.t.Fatal(err)
	}
}

// The test catalog: Cathedral past its gate, selling cpu-1 at hourNanoUsd before the markup, and a published version
// with no model.
func (self *computeLedgerWorld) priceTierShapes(ctx context.Context, hourNanoUsdOfShape map[string]int64) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	store := computeservice.NewComputeProviderStore(db, computeservice.DefaultComputeProviderSettings())
	gate, ok := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdCathedral)
	if !ok {
		self.t.Fatal("the enclave provider has no gate")
	}
	now := time.Now().UTC()
	if _, err := store.RecordGate(ctx, computeservice.ComputeProviderIdCathedral, &computeservice.ComputeProviderGateResult{
		Gate: gate, Passed: true, By: "integration",
	}, now); err != nil {
		self.t.Fatalf("record the enclave provider's gate: %v", err)
	}
	reads := []*computeservice.ComputeProviderPriceRead{}
	for shape, hourNanoUsd := range hourNanoUsdOfShape {
		reads = append(reads, &computeservice.ComputeProviderPriceRead{
			Provider: computeservice.ComputeProviderIdCathedral, Item: computeservice.ComputeProviderPriceItemShape, ItemId: shape,
			ReadTime: now, GammaNanoUsd: computeLedgerCredit, HourNanoGamma: hourNanoUsd,
		})
	}
	if err := store.WritePriceReads(ctx, reads); err != nil {
		self.t.Fatalf("read the enclave provider's prices: %v", err)
	}
}

// Publishes a catalog with no model, which the plan sheet's price list reads beside the shapes.
func (self *computeLedgerWorld) publishTierCatalog(ctx context.Context) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := computeservice.NewComputeCatalogStore(db, nil).Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli()},
	}); err != nil {
		self.t.Fatalf("publish the catalog: %v", err)
	}
}
