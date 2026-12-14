//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const nativePay3Marker = "PAY3_NATIVE_NO_ENCLAVE_WALLET_COMPANION "
const nativePay3Facts = "floor=0 held_only_no_attempt=true state_path=active,low,suspended,active authentication_attempts=1 attended_captures=2"

// TestPay3NativeNoEnclaveWalletCompanion drives the shipped M12 wallet with
// no running enclave, rate hook, or lifecycle listener. Its zero floor makes
// zero credit suspend immediately. The ordinary native CLI, app SDK, mounted
// API, and production workers are observed in one synthetic Stripe fixture.
// Ledger metering is synthetic. There is no paid provider dispatch, enclave
// lifecycle, grace witness, broker restart, or canonical PAY-3 qualification.
func TestPay3NativeNoEnclaveWalletCompanion(t *testing.T) {
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's stock ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must name an absolute path")
	}
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&(net.FlagLoopback|net.FlagUp) != net.FlagLoopback|net.FlagUp {
		t.Fatalf("the native wallet fixture requires only loopback up: %v", err)
	}
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range hosts.Hosts {
		if !strings.HasSuffix(host.Host, ".example") {
			t.Fatal("the test and stock ur require the same synthetic .example host table")
		}
	}
	clientSettings := sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(clientSettings); err != nil {
		t.Fatal(err)
	}
	api, err := url.Parse(clientSettings.ApiUrl)
	if err != nil || !strings.HasPrefix(api.Host, "api.") || !strings.HasSuffix(api.Host, ".example") {
		t.Fatal("the wallet fixture requires a synthetic API origin")
	}
	complete := false
	child, parent := runComputeLedgerStripeTestWithWorld(t, nil, func(t testing.TB) *computeLedgerWorld {
		settings := DefaultWorldSettings()
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, strings.TrimPrefix(api.Host, "api."))
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start hosted wallet on the synthetic domain: %v", err)
		}
		return world
	}, func(ctx context.Context, world *computeLedgerStripeFixture) {
		checkPay3NativeNoEnclaveWallet(ctx, world, binary, clientSettings)
		complete = true
	})
	if !parent {
		if !complete {
			t.Fatal("the private child did not finish the native wallet journey")
		}
		fmt.Println(nativePay3Marker + nativePay3Facts)
		return
	}
	count := 0
	for line := range strings.SplitSeq(string(child), "\n") {
		if facts, found := strings.CutPrefix(line, nativePay3Marker); found {
			if facts != nativePay3Facts {
				t.Fatal("the child emitted an invalid wallet boundary witness")
			}
			count++
		}
	}
	if count != 1 {
		t.Fatalf("private child emitted %d wallet witnesses, want one", count)
	}
	t.Log(nativePay3Marker + nativePay3Facts)
}

func checkPay3NativeNoEnclaveWallet(ctx context.Context, world *computeLedgerStripeFixture, binary string, clientSettings *sidecar.SidecarSettings) {
	t := world.t
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name = "pay3-native-wallet"
	settings.OwnerDeviceCount = 1
	settings.OwnerDeviceSettings = world.configureStripeBuyer
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	owner := team.Owner.Devices()[0]
	profile := newUserStartSelectionProfile(t, binary, world.World, clientSettings, t.TempDir())
	native := startUserStartSelectionDaemon(ctx, t, profile)
	defer native.close()
	if err := native.waitReady(ctx); err != nil {
		t.Fatalf("start the stock wallet daemon: %v", err)
	}
	runUserStartSelectionTerminal(ctx, t, native, profile.dir, "unlock", "pass: ", "pay3-fixture-passphrase")
	binding := enrollUserStartSelectionNetwork(ctx, t, native, world.World, team.WorldNetwork, team.Owner.Root)
	approveUserStartSelectionDevice(ctx, t, owner, binding, team.Owner.MemberId)
	awaitUserStartSelectionNetworks(ctx, t, native, binding)
	if err := owner.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("read the signed daemon admission: %v", err)
	}
	world.awaitApiProjection(ctx, owner)
	networkId := sidecar.Id(team.NetworkId)
	if id := owner.Sidecar().Identity(); id == nil || id.NetworkId != networkId || id.SidecarId == binding.SidecarId || owner.MemberId != team.Owner.MemberId {
		t.Fatal("the independent reader must be another admitted device of the same Owner")
	}
	reader := world.client(owner)
	computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: networkId})
	controller.InstallComputeAutoRenew()

	t.Setenv("XDG_RUNTIME_DIR", native.dir)
	desktop := sdk.DefaultSidecarSettings()
	desktop.Instance = "s5"
	app, err := sdk.NewSidecarRemote(nil, desktop)
	if err != nil {
		t.Fatalf("open the remote app SDK on the native daemon: %v", err)
	}
	defer closeUserStartSelectionRemote(t, app)
	if err := s5Wait(ctx, func() error {
		if id := app.GetSidecarId(); id == nil || id.String() != binding.SidecarId.String() {
			return errors.New("the app SDK has not read the admitted daemon identity")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	compute := app.Compute()

	readSQLWallet := func(state sidecar.ComputeAccountState, balance, held int64) *sidecar.ComputeBalance {
		t.Helper()
		want, err := reader.Balance(ctx)
		if err != nil || want == nil || want.State != state || want.BalanceNanoUsd != balance ||
			want.HeldNanoUsd != held || want.AvailableNanoUsd != balance-held || want.PromoNanoUsd != 0 || !want.MayBuy ||
			!want.SalesOpen || len(want.AtRiskEnclaveIds) != 0 || want.IndexerDaysLeft != nil {
			t.Fatalf("independent balance = %+v, %v, want %s with %d settled and %d held, no enclave reserve", want, err, state, balance, held)
		}
		cli, err := native.command(ctx, "compute", "status", "--json").Output()
		if err != nil {
			t.Fatalf("read stock CLI status in %s: %v", state, err)
		}
		appJSON, err := compute.Balance()
		if err != nil {
			t.Fatalf("read public app SDK balance in %s: %v", state, err)
		}
		for label, raw := range map[string][]byte{"CLI": cli, "SDK": []byte(appJSON)} {
			var got sidecar.ComputeBalance
			if json.Unmarshal(raw, &got) != nil || got.State != want.State || got.Version != want.Version ||
				got.BalanceNanoUsd != want.BalanceNanoUsd || got.AvailableNanoUsd != want.AvailableNanoUsd || got.HeldNanoUsd != want.HeldNanoUsd ||
				got.PromoNanoUsd != want.PromoNanoUsd || got.MayBuy != want.MayBuy || got.SalesOpen != want.SalesOpen ||
				len(got.AtRiskEnclaveIds) != 0 || got.IndexerDaysLeft != nil || !reflect.DeepEqual(got.AutoRenew, want.AutoRenew) {
				t.Fatalf("%s did not read the independent balance and auto-renew settings at %s version %d", label, state, want.Version)
			}
		}
		return want
	}
	readProjection := func() *computemodel.ComputeProjection {
		t.Helper()
		projection, err := computemodel.ComputeProjectionRead(world.env, ctx, networkId)
		if err != nil || projection == nil {
			t.Fatalf("read the admission projection: %v", err)
		}
		return projection
	}
	// A credit refresh does not create a cold projection. The three wallet
	// surfaces still read the committed SQL balance without seeding Redis.
	readColdWallet := func(balance int64) *sidecar.ComputeBalance {
		t.Helper()
		wallet := readSQLWallet(sidecar.ComputeAccountStateActive, balance, 0)
		projection := readProjection()
		if projection.Present || projection.Marked || projection.Version != "" {
			t.Fatalf("the pre-hold wallet unexpectedly has a warm or marked admission projection: %+v", projection)
		}
		return wallet
	}
	readWarmWallet := func(state sidecar.ComputeAccountState, balance, held int64) *sidecar.ComputeBalance {
		t.Helper()
		wallet := readSQLWallet(state, balance, held)
		projection := readProjection()
		if !projection.Present || projection.Marked || projection.FloorNanoUsd != 0 || projection.AccruedNanoUsd != 0 ||
			projection.State.String() != string(wallet.State) || projection.Version != strconv.FormatUint(wallet.Version, 10) ||
			projection.SettledNanoUsd != balance || projection.UnsettledNanoUsd != 0 || projection.HoldsNanoUsd != held ||
			projection.PromoNanoUsd != wallet.PromoNanoUsd || projection.AvailableNanoUsd() != wallet.AvailableNanoUsd ||
			projection.BalanceNanoUsd() != wallet.BalanceNanoUsd {
			t.Fatalf("admission projection = %+v, want the matching warm zero-floor wallet after admission", projection)
		}
		return wallet
	}

	const credits = 10
	const initial = credits * computeLedgerCredit
	const reserve = 7 * computeLedgerCredit
	const remaining = initial - reserve
	const attempts = "POST /v1/payment_intents"
	const captures = "POST /v1/payment_intents/{id}/capture"
	initialIntent := purchasePay3NativeSavedCard(ctx, world, reader, credits)
	start := readColdWallet(initial)
	if start.AutoRenew == nil || start.AutoRenew.Threshold == nil || !start.AutoRenew.Threshold.On ||
		start.AutoRenew.Threshold.BelowNanoUsd != 4*computeLedgerCredit || start.AutoRenew.Threshold.PayerMemberId == nil ||
		*start.AutoRenew.Threshold.PayerMemberId != team.Owner.MemberId {
		t.Fatal("signed setup did not save the Owner's threshold card and initial four-credit threshold")
	}
	call, stop := context.WithTimeout(ctx, 30*time.Second)
	terminal := native.command(call, "compute", "auto-renew", "threshold", "--below=5", "--pack=10", "--month-limit=45")
	output, err := answerUserCliPrompt(t, terminal, "Turn threshold top-up on for this network, charging the card you saved for it?",
		"[y/N] ", "yes", nil)
	stop()
	if err != nil || !strings.Contains(string(output), "10 credits once the balance falls below $5.00, at most $45.00 a month") {
		t.Fatalf("the stock CLI did not confirm and display the changed threshold: %v", err)
	}
	configured := readColdWallet(initial)
	if configured.AutoRenew == nil || configured.AutoRenew.Threshold == nil || !configured.AutoRenew.Threshold.On ||
		configured.AutoRenew.Threshold.BelowNanoUsd != 5*computeLedgerCredit || configured.AutoRenew.Threshold.PackCredits != credits ||
		configured.AutoRenew.Threshold.MonthLimitNanoUsd != 45*computeLedgerCredit {
		t.Fatal("the independently read threshold did not match the attended CLI change")
	}
	beforeAttempts, beforeCaptures := world.stripe.RequestCount(attempts), world.stripe.RequestCount(captures)
	if beforeAttempts != 0 || beforeCaptures != 1 {
		t.Fatal("saved-card setup took a non-attended attempt or the wrong number of captures")
	}

	// The ordinary hold performs the lazy SQL-to-Redis rebuild. Check it
	// before either worker runs, so they cannot account for warming Redis.
	metered, err := world.prepareInference(ctx, owner, reserve)
	if err != nil {
		t.Fatalf("admit a reservation through the production ledger: %v", err)
	}
	if held := readWarmWallet(sidecar.ComputeAccountStateActive, initial, reserve); held.Version != configured.Version {
		t.Fatal("the first hold must warm Redis without advancing the SQL wallet version")
	}
	runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
	runPay3NativeWalletJob(ctx, t, work.ComputeJobAutoRenew)
	if held := readWarmWallet(sidecar.ComputeAccountStateActive, initial, reserve); held.Version != configured.Version || world.stripe.RequestCount(attempts) != beforeAttempts {
		t.Fatal("a held-only reduction in available money changed state or attempted a saved-card charge")
	}
	world.clock.AdvanceTo(metered.Outcome.EndTime)
	if err := world.reportInference(ctx, metered, true); err != nil {
		t.Fatalf("book a synthetic outcome of the same held operation: %v", err)
	}
	world.book(ctx, networkId, 1)
	runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
	low := readWarmWallet(sidecar.ComputeAccountStateLow, remaining, 0)
	if low.Version <= configured.Version {
		t.Fatal("the booked outcome did not advance the active wallet into low")
	}

	runPay3NativeWalletJob(ctx, t, work.ComputeJobAutoRenew)
	if world.stripe.RequestCount(attempts) != beforeAttempts+1 || world.stripe.RequestCount(captures) != beforeCaptures {
		t.Fatal("the low wallet must get one uncaptured authentication-required attempt")
	}
	failure := world.stripe.Events().Last("payment_intent.payment_failed")
	var intent struct {
		Data struct {
			Object struct {
				ID             string
				Amount         int64 `json:"amount"`
				AmountReceived int64 `json:"amount_received"`
				LastError      struct {
					Code string `json:"code"`
				} `json:"last_payment_error"`
			}
		}
	}
	if failure == nil || json.Unmarshal(failure.Body, &intent) != nil || intent.Data.Object.ID == "" ||
		intent.Data.Object.ID == initialIntent || intent.Data.Object.Amount != credits*100 || intent.Data.Object.AmountReceived != 0 ||
		intent.Data.Object.LastError.Code != "authentication_required" {
		t.Fatal("the mock processor did not issue the typed distinct uncaptured failure")
	}
	if err := world.deliverStripeObject(ctx, "payment_intent.payment_failed", intent.Data.Object.ID); err != nil {
		t.Fatalf("replay the signed authentication-required event: %v", err)
	}
	runPay3NativeWalletJob(ctx, t, work.ComputeJobAutoRenew)
	off := readWarmWallet(sidecar.ComputeAccountStateLow, remaining, 0)
	if off.Version != low.Version || off.AutoRenew == nil || off.AutoRenew.Threshold == nil || off.AutoRenew.Threshold.On ||
		off.AutoRenew.Threshold.OffReason != sidecar.ComputeAutoRenewOffAuthenticationRequired ||
		off.AutoRenew.Threshold.TopUpsToday != 0 || off.AutoRenew.Threshold.FailuresToday != 1 || world.stripe.RequestCount(attempts) != beforeAttempts+1 {
		t.Fatal("authentication failure or replay mutated the wallet, retried the processor, or failed to disable auto-renew")
	}
	text, err := native.run(ctx, "compute", "auto-renew")
	if err != nil || !strings.Contains(text, "threshold  off: a top-up asked for the card's authentication") {
		t.Fatalf("the ordinary CLI did not name why auto-renew stopped: %v", err)
	}

	lastDebit := world.settleInference(ctx, owner, remaining)
	world.book(ctx, networkId, 1)
	beforeReview := readWarmWallet(sidecar.ComputeAccountStateLow, 0, 0)
	runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
	suspended := readWarmWallet(sidecar.ComputeAccountStateSuspended, 0, 0)
	if suspended.Version != beforeReview.Version+1 {
		t.Fatal("the zero-floor wallet must move directly from low to suspended in one transition")
	}
	if answer, err := world.holdInference(ctx, owner, 0); err != nil || answer == nil || answer.Admitted || answer.Refusal == nil ||
		answer.Refusal.Reason != computeledger.ComputeRefusalBalance {
		t.Fatalf("zero-cost reservation probe must refuse explicitly on suspended balance: %+v, %v", answer, err)
	}
	runPay3NativeWalletJob(ctx, t, work.ComputeJobSuspend)
	runPay3NativeWalletJob(ctx, t, work.ComputeJobAutoRenew)
	if replay := readWarmWallet(sidecar.ComputeAccountStateSuspended, 0, 0); replay.Version != suspended.Version || world.stripe.RequestCount(attempts) != beforeAttempts+1 {
		t.Fatal("replaying both workers changed the suspended wallet or retried the disabled card")
	}

	const recovery = 25
	world.clock.Advance(time.Millisecond)
	recoveredIntent, _ := world.purchase(ctx, reader, &sidecar.ComputeCheckoutArgs{PackCredits: recovery})
	if recoveredIntent == initialIntent || recoveredIntent == intent.Data.Object.ID || world.stripe.RequestCount(captures) != beforeCaptures+1 ||
		world.stripe.RequestCount(attempts) != beforeAttempts+1 {
		t.Fatal("attended recovery did not capture one distinct mock purchase without reusing the saved card")
	}
	world.checkCharge(recoveredIntent, recovery*computeLedgerCredit, 0)
	restored := readWarmWallet(sidecar.ComputeAccountStateActive, recovery*computeLedgerCredit, 0)
	if restored.Version <= suspended.Version || restored.AutoRenew == nil || restored.AutoRenew.Threshold == nil ||
		restored.AutoRenew.Threshold.OffReason != sidecar.ComputeAutoRenewOffAuthenticationRequired || restored.AutoRenew.Threshold.On {
		t.Fatal("funding must restore the wallet, not silently re-enable the card that needs authentication")
	}
	page, err := reader.Charges(ctx, "")
	if err != nil || page == nil || len(page.Charges) != 2 || page.NextCursor != "" {
		t.Fatalf("independent reader did not retain exactly two booked debits after recovery: %v", err)
	}
	want := map[sidecar.Id]int64{metered.OpKey: reserve, lastDebit.OpKey: remaining}
	for _, item := range page.Charges {
		if item == nil || item.Charge == nil {
			t.Fatal("the independent device read an empty charge")
		}
		charge := item.Charge
		amount, exists := want[charge.ChargeId]
		if !exists || charge.AmountNanoUsd != amount || charge.Kind != sidecar.ComputeChargeKindInference ||
			charge.SidecarId != owner.Sidecar().Identity().SidecarId || charge.MemberId == nil || *charge.MemberId != team.Owner.MemberId {
			t.Fatal("the enrolled reader lost a debit's original operation, amount, device or member")
		}
		delete(want, charge.ChargeId)
	}
}

func runPay3NativeWalletJob(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	job := work.RegisteredJob(name)
	if job == nil {
		t.Fatalf("missing production worker %s", name)
	}
	var args []byte
	for page := 0; page < 32; page++ {
		next, err := job.Run(ctx, args)
		if err != nil {
			t.Fatalf("run registered job %s: %v", name, err)
		}
		if len(next) == 0 {
			return
		}
		args = next
	}
	t.Fatalf("private registered job %s did not finish its small fixture", name)
}

func purchasePay3NativeSavedCard(ctx context.Context, world *computeLedgerStripeFixture, buyer *sidecar.ComputeClient, credits int64) string {
	t := world.t
	t.Helper()
	checkout, err := buyer.Checkout(ctx, &sidecar.ComputeCheckoutArgs{PackCredits: credits, AutoRenew: sidecar.ComputeAutoRenewThreshold,
		BelowNanoUsd: 4 * computeLedgerCredit, TopUpPackCredits: credits})
	if err != nil || checkout == nil {
		t.Fatalf("open private signed saved-card setup: %v", err)
	}
	session, ok := strings.CutPrefix(checkout.Url, world.checkoutUrlBase)
	if !ok || session == "" {
		t.Fatal("the saved-card checkout did not name the synthetic store session")
	}
	intent, err := world.stripe.CompleteCheckout(session, &computetest.FakeStripeCard{
		Label: "pay3-native-authentication-card", Behavior: computetest.FakeStripeCardRequiresAuthentication,
	})
	if err != nil || intent == "" {
		t.Fatalf("complete the attended synthetic setup: %v", err)
	}
	for _, event := range []struct{ kind, id string }{
		{"payment_intent.amount_capturable_updated", intent}, {"payment_intent.succeeded", intent}, {"checkout.session.completed", session},
	} {
		if err := world.deliverStripeObject(ctx, event.kind, event.id); err != nil {
			t.Fatalf("deliver the signed setup event %s: %v", event.kind, err)
		}
	}
	world.checkCharge(intent, credits*computeLedgerCredit, 0)
	return intent
}
