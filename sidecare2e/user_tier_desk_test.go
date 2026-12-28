//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What TIER-6 to TIER-10 share: the compute block and the API's compute mounts
// behind the SDK's TLS ingress, Stripe's private stand-in, a seller's gated
// cpu-1 price, and a person's desk. The desktop SDK and the stock ur command
// both reach the enrolled device through its daemon's one socket.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// With the markup, an hour of cpu-1 is 0.006 credits and 30 days 4.32.
	tierDeskSellerHourNanoUsd = 5_000_000

	tierDeskResult = "SIDECAR_E2E_TIER_DESK_RESULT "

	// A case takes about a minute. Its own bound ends before the runner's, so a
	// case that waits for ever says what it waited for.
	tierDeskCaseTimeMax = 4 * time.Minute
	// How long a device has to raise what its server has told it.
	tierDeskEventTimeMax = time.Minute
)

// The Stripe fixture with the network space a phone's SDK opens on.
type tierDesk struct {
	*computeLedgerStripeFixture
	space *sdk.NetworkSpace
	// The processor's clock, which the case moves beside the ledger's.
	stripeClock   *sidecartest.FakeClock
	qualification *tierDeskRun
	closing       *caseClose
}

// Runs one TIER case on the money world inside the Stripe fixture's private
// child process. The parent alone prints the runner's qualification line.
func runTierDesk(t *testing.T, caseId string, configure func(*WorldSettings), run func(context.Context, *tierDesk)) {
	t.Helper()
	runTierDeskAs(t, readTierDeskRun(t, caseId, "default", 1), configure, run)
}

// The same world for a run that is already read, such as one that makes no
// fault of its own.
func runTierDeskAs(t *testing.T, qualification *tierDeskRun, configure func(*WorldSettings), run func(context.Context, *tierDesk)) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := newTierWholeClose(t, qualification.caseId, true)
	var space *sdk.NetworkSpace
	clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Second))
	child, parent := runComputeLedgerStripeWithClock(t, nil, func(t testing.TB) *computeLedgerWorld {
		world, opened := newUserSdkWorld(t, func(settings *WorldSettings) {
			closing.join(settings)
			configureComputeLedgerWorld(settings, "")
			if configure != nil {
				configure(settings)
			}
		})
		space = opened
		ledger := attachComputeLedgerWorld(t, world)
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start the compute block behind the SDK's ingress: %v", err)
		}
		return ledger
	}, clock, func(ctx context.Context, fixture *computeLedgerStripeFixture) {
		ctx, cancel := context.WithTimeout(ctx, tierDeskCaseTimeMax)
		defer cancel()
		world := &tierDesk{computeLedgerStripeFixture: fixture, space: space, stripeClock: clock, qualification: qualification, closing: closing}
		world.advance(0)
		world.seedSeller(ctx, map[string]int64{"cpu-1": tierDeskSellerHourNanoUsd})
		run(ctx, world)
		closing.finish(ctx, world.t)
		qualification.completed = true
	})
	qualification.report(t, child, parent)
}

// Admits the local reference seller through its own gate and stores its reads
// for this hour, by shape and the hour's price in nano-USD. The API and the
// renewals price an enclave from these rows alone.
func (self *tierDesk) seedSeller(ctx context.Context, shapeHours map[string]int64) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	settings := computeservice.DefaultComputeProviderSettings()
	settings.Environment = server.RequireEnv()
	store := computeservice.NewComputeProviderStore(db, settings)
	seller := computeservice.ComputeProviderIdReference
	gate, known := computeservice.ComputeProviderGateOf(seller)
	if !known {
		t.Fatal("this build has no reference seller")
	}
	now := server.NowUtc()
	if _, err := store.RecordGate(ctx, seller, &computeservice.ComputeProviderGateResult{
		Gate: gate, Passed: true, By: "tier-fixture", Evidence: "synthetic seller",
	}, now); err != nil {
		t.Fatalf("gate the synthetic seller: %v", err)
	}
	reads := []*computeservice.ComputeProviderPriceRead{}
	for shapeId, hourNanoUsd := range shapeHours {
		reads = append(reads, &computeservice.ComputeProviderPriceRead{
			Provider: seller, Item: computeservice.ComputeProviderPriceItemShape, ItemId: shapeId,
			ReadTime: now, GammaNanoUsd: computeLedgerCredit, HourNanoGamma: hourNanoUsd,
		})
	}
	if err := store.WritePriceReads(ctx, reads); err != nil {
		t.Fatalf("store the seller's hourly read: %v", err)
	}
}

// Makes networks Community ones that never had a plan. A T3 device holds no
// store of its own, so each network joins its devices on the hosted store, under
// the plan the shared fixture gives it. This takes that plan away with the Pro
// and the data it brought, before the case begins. Its data stays as a grant
// that ended years ago, for the debits still on their way to it.
func (self *tierDesk) leaveFixturePlan(ctx context.Context, networks ...*WorldNetwork) {
	t := self.t
	t.Helper()
	if !self.closing.LeftOut(sidecartest.CaseCheckMoney) {
		self.closing.leaveOut("the fixture plan's data goes with it, so the transfer ledger has no whole account here, and the case counts every lot, grant and charge in the step that makes it", sidecartest.CaseCheckMoney)
	}
	for _, network := range networks {
		networkId := network.NetworkId
		server.Tx(ctx, func(tx server.PgTx) {
			plan := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM compute_tier WHERE network_id = $1 AND market_ref = $2`, networkId, "fixture-plan-"+networkId.String()))
			if plan.RowsAffected() != 1 {
				t.Fatalf("%s had %d fixture plans, want one", network.Name, plan.RowsAffected())
			}
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM pro_grant_cycle WHERE network_id = $1`, networkId))
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM subscription_renewal WHERE network_id = $1`, networkId))
			worldEndPlanBalancesInTx(ctx, tx, networkId, "")
		}, server.TxReadCommitted)
		model.Testing_ExpireNetworkTierCache(ctx, networkId)
		if tier := model.NetworkTierOf(ctx, networkId); tier != model.NetworkTierFree {
			t.Fatalf("%s is on %s without its fixture plan", network.Name, tier)
		}
	}
}

// Publishes a catalog version, which the plan sheet's one price list reads.
func (self *tierDesk) publishCatalog(ctx context.Context, version uint64, models ...*protocol.InferCatalogModel) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	published := self.clock.Now()
	if err := computeservice.NewComputeCatalogStore(db, nil).Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: version, PublishedTime: published, ExposureTime: published,
		Answer: &protocol.InferCatalogAnswer{Version: version, PublishedMs: published.UnixMilli(), Models: models},
	}); err != nil {
		t.Fatalf("publish catalog version %d: %v", version, err)
	}
}

// A laptop's daemon: the desktop app's SDK and the stock ur command both reach
// the enrolled device through its one socket.
type tierDeskLaptop struct {
	t        testing.TB
	app      *sdk.Sidecar
	compute  *sdk.SidecarCompute
	binary   string
	dir      string
	instance string
}

// The daemon serves the plan's, the events' and any further methods.
func (self *tierDesk) openLaptop(ctx context.Context, device *sidecart3.T3Device, further ...*sidecar.DaemonMethod) *tierDeskLaptop {
	t := self.t
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if !filepath.IsAbs(binary) {
		t.Fatalf("%s must name the stock ur command's absolute path", nativePublicTlsBinaryEnv)
	}
	// A Unix socket's path is short, so the directory is outside t.TempDir.
	dir, err := os.MkdirTemp("", "desk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	const instance = "desk"
	socket := filepath.Join(dir, "ur", instance+".sock")
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, StateDirectory: filepath.Join(dir, "state"), Version: sidecar.Version, SocketPath: socket,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	t.Cleanup(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the laptop's daemon: %v", err)
		}
	})
	running := device.Sidecar()
	if err := daemon.AddSidecar(running.Identity().NetworkId, running); err != nil {
		t.Fatal(err)
	}
	// As ur daemon does, so what the device raises reaches the desktop app.
	t.Cleanup(daemon.Events().Attach(running))
	methods := append(sidecar.DaemonComputeMethods(&sidecar.DaemonComputeBackends{
		// No harness runs here, so a caller that names no agent is a person.
		Personal: func(_ context.Context, call *sidecar.DaemonCall) bool { return call.Agent == nil },
	}), sidecar.DaemonEventsMethod(daemon.Events()), &sidecar.DaemonMethod{
		Name: "status",
		Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			identity, status := running.Identity(), running.Status()
			return map[string]any{"networks": []map[string]any{{
				"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
				"state": status.State, "reason": status.Reason, "generation": status.Generation,
			}}}, nil
		},
	}, &sidecar.DaemonMethod{
		// What ur uninstall-daemon retires.
		Name: "indexer.designations",
		Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
			standing, err := running.IndexerDesignations()
			return map[string]any{"count": len(standing)}, err
		},
	})
	methods = append(methods, sidecar.DaemonEnclavesKeptMethods(daemon)...)
	for _, method := range append(methods, further...) {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	// The app's own socket name leads to the same daemon.
	if err := os.Symlink(socket, filepath.Join(dir, sidecar.DaemonAppGroupSocketName(instance))); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, dir
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return &tierDeskLaptop{t: t, app: app, compute: app.Compute(), binary: binary, dir: dir, instance: instance}
}

// The stock ur command on this laptop, not started yet.
func (self *tierDeskLaptop) command(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, self.binary, args...)
	command.Dir = self.dir
	command.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + self.dir, "TMPDIR=" + self.dir, "UR_INSTANCE=" + self.instance,
		"XDG_RUNTIME_DIR=" + self.dir, "XDG_STATE_HOME=" + self.dir, "XDG_CONFIG_HOME=" + self.dir, "XDG_CACHE_HOME=" + self.dir,
	}
	command.WaitDelay = 10 * time.Second
	return caseTyped(command)
}

// Runs the stock ur command and answers what it printed.
func (self *tierDeskLaptop) ur(ctx context.Context, args ...string) (string, error) {
	command := self.command(ctx, args...)
	var output, problem bytes.Buffer
	command.Stdout, command.Stderr = &output, &problem
	defer func() { casePrinted(command, output.String()+problem.String()) }()
	if err := command.Run(); err != nil {
		return output.String(), fmt.Errorf("ur %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(problem.String()))
	}
	return output.String(), nil
}

// Decodes an SDK or CLI answer, refusing a coded refusal in its place.
func tierDeskDecode[T any](t testing.TB, label string, word string, err error) *T {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	var refused struct {
		Refusal *struct {
			Code string `json:"code"`
		} `json:"refusal"`
	}
	answer := new(T)
	if json.Unmarshal([]byte(word), &refused) == nil && refused.Refusal != nil {
		t.Fatalf("%s was refused: %s", label, refused.Refusal.Code)
	}
	if err := json.Unmarshal([]byte(word), answer); err != nil {
		t.Fatalf("%s answered %q: %v", label, word, err)
	}
	return answer
}

// The browser session the person signs in to ur.io with.
func tierDeskBearer(networkId server.Id, userId server.Id, name string) string {
	return "Bearer " + session.NewByJwt(networkId, userId, name, false, false).Testing_Sign()
}

// Pays a compute plan on the processor's page, then delivers its signed events
// twice each, as a processor that retries does.
func (self *tierDesk) payPlan(ctx context.Context, checkoutUrl string, card string) {
	t := self.t
	t.Helper()
	sessionId, ok := strings.CutPrefix(checkoutUrl, self.checkoutUrlBase)
	if !ok || sessionId == "" {
		t.Fatalf("the plan's checkout opened %q, not the processor's page", checkoutUrl)
	}
	if _, err := self.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: card}); err != nil {
		t.Fatalf("pay the plan: %v", err)
	}
	deliverComputeStripeEvent(t, ctx, self.stripe, "checkout.session.completed")
	deliverComputeStripeEvent(t, ctx, self.stripe, "invoice.paid")
}

// Moves the ledger's clock, and the processor's to the same instant.
func (self *tierDesk) advance(duration time.Duration) {
	self.clock.Advance(duration)
	if self.stripeClock.Now().Before(self.clock.Now()) {
		self.stripeClock.AdvanceTo(self.clock.Now())
	}
}

// Charges device's network amount for a completed model call that ends now on
// the ledger's clock. Redis starts the call on the machine's own time, which
// the ledger's may be days ahead of.
func (self *tierDesk) spendCall(ctx context.Context, device *sidecart3.T3Device, amount int64) {
	t := self.t
	t.Helper()
	settlement, err := self.prepareInference(ctx, device, amount)
	if err != nil {
		t.Fatalf("a model call of %d: %v", amount, err)
	}
	self.clock.AdvanceTo(settlement.Outcome.EndTime)
	settlement.Outcome.EndTime, settlement.Outcome.SettleTime = self.clock.Now(), self.clock.Now()
	if err := self.reportInference(ctx, settlement, true); err != nil {
		t.Fatal(err)
	}
}

// Moves to the first hour of the next UTC day, by which the ledger counts what
// a network and its payer load.
func (self *tierDesk) nextDay() {
	self.t.Helper()
	now := self.clock.Now().UTC()
	self.advance(now.Truncate(24 * time.Hour).Add(25 * time.Hour).Sub(now))
}

// device showed text as what, which says every part of parts.
func (self *tierDesk) showed(device string, what string, text string, parts ...string) {
	screens := self.closing.Screens()
	screens.Showed(device, what, text)
	screens.Says(device, what, parts...)
}

// The close's network of one device that only bought something, which its signed
// log does not record.
func tierDeskBuyer(network *WorldNetwork) *caseNetwork {
	return &caseNetwork{
		network: network.T3Network, client: network.Owner().Follower().Client(), deviceNames: tierDeviceNames(network.Owner(), nil),
		unwritten: "its one device buys plans and credits, which no signed log records",
	}
}

// The same with a phone its laptop admitted.
func tierDeskPhoneBuyer(network *WorldNetwork, phone *userSdkPhone) *caseNetwork {
	return &caseNetwork{
		network: network.T3Network, client: network.Owner().Follower().Client(),
		deviceNames: tierDeviceNames(network.Owner(), map[string]*sidecar.Sidecar{"phone": phone.app.Core()}),
		statements:  []string{"sidecar_admit by laptop"},
	}
}

// The case causes minCount to maxCount lines or alarms of kind that match
// pattern, for reason. The close takes every other for a surprise.
func (self *tierDesk) causes(reason string, kind sidecartest.CaseSurpriseKind, pattern string, minCount int, maxCount int) {
	self.t.Helper()
	if err := self.closing.Surprises().Expect(reason, kind, pattern, minCount, maxCount); err != nil {
		self.t.Fatal(err)
	}
}

// Has the close find each wallet a payment carried into the API nowhere but in
// the API's requests, and none of forbidden anywhere: in no other service, no
// store and no log, down to the lines written as the world stops. receipts of
// the API's answers name the wallet that paid, back to its own payer, and with
// none no answer may.
func (self *tierDesk) requireWalletsUnkept(carried []string, receipts int, forbidden ...string) {
	t := self.t
	t.Helper()
	const wallet = "a payer's wallet "
	capture := self.closing.currentCapture()
	for index, sender := range carried {
		capture.AddSecret(wallet+strconv.Itoa(index+1), []byte(sender))
	}
	for index, text := range forbidden {
		capture.Forbid("private text "+strconv.Itoa(index+1), []byte(text))
	}
	named := func(sources ...string) (map[string]bool, int) {
		wallets, count := map[string]bool{}, 0
		for _, source := range sources {
			for _, body := range capture.Bodies(sidecartest.PrivacyClassHandler, source) {
				item := &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassHandler, Name: source, Body: body}
				held := false
				for _, finding := range capture.ScanItems([]*sidecartest.PrivacyItem{item}).Findings {
					if strings.HasPrefix(finding.Needle, wallet) {
						wallets[finding.Needle], held = true, true
					}
				}
				if held {
					count++
				}
			}
		}
		return wallets, count
	}
	// The payments came through the capture, so a wallet kept would be found.
	seen, _ := named("api request head", "api request body")
	for index := range carried {
		if !seen[wallet+strconv.Itoa(index+1)] {
			t.Fatalf("the capture saw no payment from wallet %d of %d", index+1, len(carried))
		}
	}
	allowed := []string{"api request "}
	if _, answers := named("api response body"); answers != receipts {
		t.Fatalf("%d of the API's answers name a wallet, want %d receipts", answers, receipts)
	} else if receipts != 0 {
		allowed = append(allowed, "api response body")
	}
	for _, source := range allowed {
		if err := capture.ExpectCredential(wallet, sidecartest.PrivacyClassHandler, source); err != nil {
			t.Fatal(err)
		}
	}
}

// The runner's variant, seed and fault mode for one TIER case. A direct run
// has no seed and no fault. A fault run makes the case's own faults, each of
// which the case proves recovered before it counts it.
type tierDeskRun struct {
	caseId     string
	variant    string
	seed       string
	chaos      bool
	wantFaults int
	faults     int
	completed  bool
}

// What the Stripe fixture's child tells its parent.
type tierDeskEnd struct {
	Case   string `json:"case"`
	Seed   string `json:"seed"`
	Faults int    `json:"faults"`
}

// The run the schedule's environment names. One no schedule started adds no fault.
func readTierDeskRun(t testing.TB, caseId string, variant string, chaosFaults int) *tierDeskRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	named, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	self := &tierDeskRun{caseId: caseId, variant: variant}
	if !legSet && !variantSet && !chaosSet {
		return self
	}
	self.seed, self.chaos = os.Getenv(worldBurstSeedEnv), chaos == "1"
	number, err := strconv.ParseUint(self.seed, 10, 64)
	if leg != "stack" || named != variant || chaos != "0" && chaos != "1" || err != nil || strconv.FormatUint(number, 10) != self.seed {
		t.Fatalf("%s runs on the stack's %s variant with a decimal seed and an explicit fault mode", caseId, variant)
	}
	if self.chaos {
		self.wantFaults = chaosFaults
	}
	return self
}

// The Stripe fixture's child says how it ended, and only its parent, once the
// child has exited clean, prints the runner's line.
func (self *tierDeskRun) report(t *testing.T, child []byte, parent bool) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := tierDeskEnd{Case: self.caseId, Seed: self.seed, Faults: self.wantFaults}
	if !parent {
		if !self.completed || self.faults != self.wantFaults {
			t.Fatalf("%s's child ended with %d proved faults, want %d, its story finished %t", self.caseId, self.faults, self.wantFaults, self.completed)
		}
		payload, err := json.Marshal(&want)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%s%s\n", tierDeskResult, payload)
		return
	}
	count := 0
	for line := range strings.SplitSeq(string(child), "\n") {
		if payload, found := strings.CutPrefix(line, tierDeskResult); found {
			var end tierDeskEnd
			if json.Unmarshal([]byte(payload), &end) != nil || end != want {
				t.Fatalf("%s's child ended as %s, want %+v", self.caseId, payload, want)
			}
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%s's child reported its end %d times, want once", self.caseId, count)
	}
	self.log(t)
}

// The runner's line, for a case the runner started.
func (self *tierDeskRun) log(t testing.TB) {
	if self.seed != "" {
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			self.caseId, self.variant, self.seed, self.chaos, self.wantFaults)
	}
}
