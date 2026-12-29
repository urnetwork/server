//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The money world of TIER-16, TIER-17, TIER-19 and TIER-20: the compute block
// and the API's compute mounts behind the SDK's TLS ingress, Stripe's private
// stand-in, a seller's gated cpu-1 price and a published catalog. The person
// acts through a phone's SDK, the desktop SDK on the laptop's daemon, the stock
// ur command on that same daemon, and ur.io's signed web session.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The retail hour of a cpu-1 is 0.006 credits, so its month is 4.38.
	tierCpu1ProviderHourNanoUsd = 5_000_000
	tierEnclaveMonthNanoUsd     = 4_380_000_000

	tierChildResult = "SIDECAR_E2E_TIER_CHILD_RESULT "
)

// The Stripe fixture with the network space a phone's SDK opens on.
type tierMoneyWorld struct {
	*computeLedgerStripeFixture
	space *sdk.NetworkSpace
	// The processor's clock, which the case moves beside the ledger's.
	stripeClock   *sidecartest.FakeClock
	qualification *tierQualification
	closing       *caseClose
}

// Runs one TIER case on the money world inside the Stripe fixture's private
// child process. The parent alone prints the runner's qualification line.
func runTierMoney(t *testing.T, caseId string, configure func(*WorldSettings), run func(context.Context, *tierMoneyWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := newTierWholeClose(t, caseId, true)
	qualification := readTierQualification(t, caseId, "default", 1)
	var space *sdk.NetworkSpace
	clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Second))
	stores := computetest.DefaultFakeStoresSettings()
	// The Team's own prices, as the private checkout in user_pay_plans_test.go sells them.
	stores.Stripe.Paygo.TeamBasePriceId, stores.Stripe.Paygo.TeamBaseUnitAmount = userPay6BasePrice, userPay6MonthlyCents
	stores.Stripe.Paygo.TeamSeatPriceId, stores.Stripe.Paygo.TeamSeatUnitAmount = userPay6SeatPrice, userPay6MonthlyCents
	stores.Stripe.Paygo.TeamIncludedSeats = userPay6IncludedSeats
	child, parent := runComputeLedgerStripeWithStores(t, nil, func(t testing.TB) *computeLedgerWorld {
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
	}, clock, stores, func(ctx context.Context, fixture *computeLedgerStripeFixture) {
		world := &tierMoneyWorld{computeLedgerStripeFixture: fixture, space: space, stripeClock: clock, qualification: qualification, closing: closing}
		world.advance(0)
		world.seedSeller(ctx, map[string]int64{"cpu-1": tierCpu1ProviderHourNanoUsd})
		run(ctx, world)
		closing.finish(ctx, world.t)
		qualification.completed = true
	})
	qualification.report(t, child, parent)
}

// Admits the local reference seller through its own gate and stores its reads
// for this hour, by shape and the hour's price in nano-USD. The API and the
// renewals price an enclave from these rows alone.
func (self *tierMoneyWorld) seedSeller(ctx context.Context, shapeHours map[string]int64) {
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

// Publishes a catalog version, which the plan sheet's one price list reads.
func (self *tierMoneyWorld) publishCatalog(ctx context.Context, version uint64, models ...*protocol.InferCatalogModel) {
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

// Ends the plan the world's fixture put the network on, so that the person's
// own purchase through the processor is the only plan the network ever paid.
func (self *tierMoneyWorld) dropFixturePlan(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM compute_tier WHERE network_id = $1 AND market_ref = $2`,
			networkId, "fixture-plan-"+networkId.String()))
		if tag.RowsAffected() != 1 {
			self.t.Fatalf("the world put %d fixture plans on the network, want one", tag.RowsAffected())
		}
	})
}

// A laptop's daemon: the desktop app's SDK and the stock ur command both reach
// the enrolled device through its one socket.
type tierLaptop struct {
	t        testing.TB
	app      *sdk.Sidecar
	compute  *sdk.SidecarCompute
	binary   string
	dir      string
	instance string
}

// The device's laptop. See openTierLaptop.
func (self *tierMoneyWorld) openLaptop(ctx context.Context, device *sidecart3.T3Device) *tierLaptop {
	self.t.Helper()
	return openTierLaptop(ctx, self.t, device)
}

// The person's laptop with the stock ur at its terminal, on the device's own daemon.
func openTierLaptop(ctx context.Context, t testing.TB, device *sidecart3.T3Device) *tierLaptop {
	t.Helper()
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if !filepath.IsAbs(binary) {
		t.Fatalf("%s must name the stock ur command's absolute path", nativePublicTlsBinaryEnv)
	}
	// A Unix socket's path is short, so the directory is outside t.TempDir.
	dir, err := os.MkdirTemp("", "tier-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	const instance = "tier"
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
	if err := daemon.AddSidecar(device.Sidecar().Identity().NetworkId, device.Sidecar()); err != nil {
		t.Fatal(err)
	}
	// The person at the laptop asks, not an agent, so the daemon answers what only a person is shown.
	backends := &sidecar.DaemonComputeBackends{
		Personal: func(_ context.Context, call *sidecar.DaemonCall) bool { return call.Agent == nil },
	}
	running := device.Sidecar()
	// What the app asks to know that it is online with this daemon, and which network it follows.
	status := &sidecar.DaemonMethod{Name: "status", Handler: func(context.Context, *sidecar.DaemonCall) (any, error) {
		identity, status := running.Identity(), running.Status()
		return map[string]any{"networks": []map[string]any{{
			"network_id": identity.NetworkId, "sidecar_id": identity.SidecarId,
			"state": status.State, "reason": status.Reason, "generation": status.Generation,
		}}}, nil
	}}
	for _, method := range append(sidecar.DaemonComputeMethods(backends), sidecar.DaemonEventsMethod(daemon.Events()), status) {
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
	awaitPassiveVaultT3(t, ctx, "the laptop's app to be online with its daemon", func(context.Context) (bool, error) {
		return app.GetState() == string(sidecar.SidecarStateOnline), nil
	})
	return &tierLaptop{t: t, app: app, compute: app.Compute(), binary: binary, dir: dir, instance: instance}
}

// Runs the stock ur command on this laptop and answers what it printed.
func (self *tierLaptop) ur(ctx context.Context, args ...string) (string, error) {
	command := exec.CommandContext(ctx, self.binary, args...)
	command.Dir = self.dir
	command.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + self.dir, "TMPDIR=" + self.dir, "UR_INSTANCE=" + self.instance,
		"XDG_RUNTIME_DIR=" + self.dir, "XDG_STATE_HOME=" + self.dir, "XDG_CONFIG_HOME=" + self.dir, "XDG_CACHE_HOME=" + self.dir,
	}
	command.WaitDelay = 10 * time.Second
	var output, problem bytes.Buffer
	command.Stdout, command.Stderr = &output, &problem
	defer func() { casePrinted(command, output.String()+problem.String()) }()
	// where the process stands, the laptop's daemon in it, once the command has taken longer than any here does
	stands := make(chan string, 1)
	late := time.AfterFunc(2*time.Minute, func() { stands <- userTeeStacks() })
	defer late.Stop()
	if err := caseTyped(command).Run(); err != nil {
		stood := ""
		select {
		case stood = <-stands:
			stood = "; after two minutes the process stood at\n" + stood
		default:
		}
		return output.String(), fmt.Errorf("ur %s: %w: %s%s", strings.Join(args, " "), err, strings.TrimSpace(output.String()+problem.String()), stood)
	}
	return output.String(), nil
}

// Decodes an SDK or CLI answer, refusing a coded refusal in its place.
func tierDecode[T any](t testing.TB, label string, word string, err error) *T {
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

// What ur.io's compute page reads and posts.
type tierPaygoPage struct {
	sidecar.ComputePaygo
	MayManage             bool   `json:"may_manage"`
	SalesOpen             bool   `json:"sales_open"`
	FirstBillAtMaxNanoUsd int64  `json:"first_bill_at_max_nano_usd"`
	CheckoutUrl           string `json:"checkout_url"`
	// A refusal's words, in place of the rest.
	refusal string
}

// A model call held and settled for amount. Redis stamps the hold by the wall
// clock, which a case's months leave behind, so the call ends and settles by the
// ledger's clock.
func (self *tierMoneyWorld) settleInference(ctx context.Context, device *sidecart3.T3Device, amount int64) *computeledger.ComputeSettleRequest {
	self.t.Helper()
	settlement, err := self.prepareInference(ctx, device, amount)
	if err != nil {
		self.t.Fatalf("hold the model call: %v", err)
	}
	self.clock.AdvanceTo(settlement.Outcome.EndTime)
	settlement.Outcome.EndTime = self.clock.Now().UTC()
	settlement.Outcome.SettleTime = settlement.Outcome.EndTime
	if err := self.reportInference(ctx, settlement, true); err != nil {
		self.t.Fatal(err)
	}
	return settlement
}

// ur.io's compute page for a signed-in person: a GET with no change, else the
// form's POST from ur.io's own origin. Answers the status and decoded body.
func (self *tierMoneyWorld) webPaygo(ctx context.Context, bearer string, origin string, change map[string]any) (int, *tierPaygoPage) {
	t := self.t
	t.Helper()
	method, body := http.MethodGet, io.Reader(nil)
	if change != nil {
		encoded, err := json.Marshal(change)
		if err != nil {
			t.Fatal(err)
		}
		method, body = http.MethodPost, bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, self.apiOrigin()+"/compute/paygo", body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", bearer)
	request.Header.Set("Content-Type", "application/json")
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	response, err := self.apiClient().Do(request)
	if err != nil {
		t.Fatalf("ur.io's compute page: %v", err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read ur.io's compute page: %v", err)
	}
	// The gates before the compute API refuse in plain words.
	page := &tierPaygoPage{}
	if response.StatusCode != http.StatusOK {
		page.refusal = string(answer)
	} else if err := json.Unmarshal(answer, page); err != nil {
		t.Fatalf("ur.io's compute page answered %q: %v", answer, err)
	}
	return response.StatusCode, page
}

// The browser session the person signs in to ur.io with.
func tierWebBearer(networkId server.Id, userId server.Id, name string) string {
	return "Bearer " + session.NewByJwt(networkId, userId, name, false, false).Testing_Sign()
}

// ur.io's origin as the API's mount pins it.
func tierWebOrigin() string {
	return api.DefaultComputeApiMountSettings().PaygoOrigin
}

// Pays a compute plan on the processor's page, then delivers its signed events
// twice each, as a processor that retries does.
func (self *tierMoneyWorld) payPlan(ctx context.Context, checkoutUrl string, card string) {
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

// The processor's door for the API's own reads, which a Team's invoice makes
// outside stripe-go. A shut path answers nothing: its connection drops.
type tierStripeDoor struct {
	server  *httptest.Server
	shut    atomic.Pointer[string]
	dropped atomic.Int64
}

// A door in front of the case's Stripe, which drops the answer to a path it is shut for.
func (self *tierMoneyWorld) openStripeDoor() *tierStripeDoor {
	t := self.t
	t.Helper()
	proxy := httputil.NewSingleHostReverseProxy(self.route.fake)
	proxy.Transport = self.route.local
	door := &tierStripeDoor{}
	door.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if path := door.shut.Load(); path != nil && *path == r.Method+" "+r.URL.Path {
			door.dropped.Add(1)
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(door.server.Close)
	restore, err := controller.Testing_UseLoopbackStripeOrigin(door.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	return door
}

// Moves the ledger's clock, and the processor's to the same instant.
func (self *tierMoneyWorld) advance(duration time.Duration) {
	self.clock.Advance(duration)
	if self.stripeClock.Now().Before(self.clock.Now()) {
		self.stripeClock.AdvanceTo(self.clock.Now())
	}
}

// The runner's variant, seed and fault mode for one TIER case. A direct run
// has no seed and no fault. A fault run makes the case's own faults, each of
// which the case proves recovered before it counts it.
type tierQualification struct {
	caseId     string
	variant    string
	seed       string
	chaos      bool
	wantFaults int
	faults     int
	completed  bool
}

// What the Stripe fixture's child tells its parent.
type tierChildEnd struct {
	Case   string `json:"case"`
	Seed   string `json:"seed"`
	Faults int    `json:"faults"`
}

// The run the schedule's environment names. One no schedule started adds no fault.
func readTierQualification(t testing.TB, caseId string, variant string, chaosFaults int) *tierQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	named, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	self := &tierQualification{caseId: caseId, variant: variant}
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
func (self *tierQualification) report(t *testing.T, child []byte, parent bool) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := tierChildEnd{Case: self.caseId, Seed: self.seed, Faults: self.wantFaults}
	if !parent {
		if !self.completed || self.faults != self.wantFaults {
			t.Fatalf("%s's child ended with %d proved faults, want %d, its story finished %t", self.caseId, self.faults, self.wantFaults, self.completed)
		}
		payload, err := json.Marshal(&want)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("%s%s\n", tierChildResult, payload)
		return
	}
	count := 0
	for line := range strings.SplitSeq(string(child), "\n") {
		if payload, found := strings.CutPrefix(line, tierChildResult); found {
			var end tierChildEnd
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

// Ends a case that needs no child: its story and its faults are done.
func (self *tierQualification) finish(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if self.faults != self.wantFaults {
		t.Fatalf("%s ended with %d proved faults, want %d", self.caseId, self.faults, self.wantFaults)
	}
	self.log(t)
}

// The runner's line, for a case the runner started.
func (self *tierQualification) log(t testing.TB) {
	if self.seed != "" {
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
			self.caseId, self.variant, self.seed, self.chaos, self.wantFaults)
	}
}
