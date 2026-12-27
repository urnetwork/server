//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-6 follows the personal App Store plan and the shipped monthly Team
// Stripe plan. Seats past the Team's three are bought up front, by the seat
// (user_pay_seats_test.go).
// Records, publishes and sends, and a downgrade's 14 days, are in
// user_pay_limits_test.go, on the DNS, TLS and SMTP stacks they need.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/server/taskworker/work"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPay6BasePrice     = "price_fixture_team_base"
	userPay6SeatPrice     = "price_fixture_team_seat"
	userPay6StripeSession = "cs_fixture_team"
	userPay6Subscription  = "sub_fixture_team"
	userPay6FirstInvoice  = "in_fixture_team_first"
	userPay6IncludedSeats = 3
	userPay6MonthlyCents  = 1000
	// What the limits route reports: no hosted quota on Community and Pro, and no plan limit where the hosted store is
	// the network's own.
	userPay6NoHostedStorage = 0
	userPay6HostedStorage   = -1
	userPay6StoredBytes     = 1024 * 1024
	userPay6FreeDevices     = 2
	userPay6ProDevices      = 3
	// Ana's two, and one of each other person on her team who has any.
	userPay6TeamDevices = 7
)

// Sam crosses the live device and transfer limits after a signed Pro purchase
// and the hosted storage limit after a compute plan's, and loses each
// allowance on its refund. A second market's Pro
// outlives the first's refund. Ana buys the configured Team price, and her team
// grows from three people to five, each past the third waiting until one more
// seat is approved and paid.
func TestE2eUserPay6(t *testing.T) {
	stock := readUserPay6StockRun(t)
	requireUserHomeDowngradePrivateNetwork(t)
	closing := newTierClose(t, "PAY-6", true)
	newWorld := func(t testing.TB) *computeLedgerWorld { return newUserPay6ClosedWorld(t, closing) }
	child, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserPay6Plans(ctx, world, stock)
		closing.finish(ctx, world.t)
		if stock != nil {
			stock.evidence.EvsTotal = world.Block(WorldBlockEvs).RunCount()
		}
	})
	stock.report(t, child, ranChild)
	if stock != nil && ranChild {
		faults := 0
		if stock.chaos {
			faults = 1
		}
		t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"PAY-6","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
			stock.seed, stock.chaos, faults)
	}
}

// The compute world whose networks start on Community, with a free transfer
// allowance a few contracts spend, heard by closing.
func newUserPay6ClosedWorld(t testing.TB, closing *caseClose) *computeLedgerWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.CaseClose = closing
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	configureComputeLedgerWorld(settings, "")
	settings.T3.NetworkStore = sidecart3.T3WorldStoreLocal
	settings.T3.NetworkBalanceByteCount = int64(userPay6FreeTransfer())
	world := attachComputeLedgerWorld(t, NewWorld(t, settings))
	if err := world.Start(worldBlockComputeLedger); err != nil {
		world.Close()
		t.Fatalf("start compute: %v", err)
	}
	return world
}

// Community's transfer allowance, more than any one contract.
func userPay6FreeTransfer() model.ByteCount {
	return 2*controller.MaxContractTransferByteCount + controller.MaxContractTransferByteCount/2
}

func runUserPay6Plans(ctx context.Context, world *computeLedgerStripeFixture, companion *userPay6Companion) {
	defer model.Testing_SetSidecarLimits(model.NetworkTierFree, map[string]int64{
		"sidecar_clients": userPay6FreeDevices, "config_bases_per_min": 6000,
	})()
	defer model.Testing_SetSidecarLimits(model.NetworkTierPro, map[string]int64{
		"sidecar_clients": userPay6ProDevices, "config_bases_per_min": 6000,
	})()
	// a contract takes at most an eighth of what is left (§20.6), so Pro's allowance holds the largest one twice over
	defer worldInstallTeamData(int64(16 * controller.MaxContractTransferByteCount))()
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name = "ana-plan"
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	teamSettings.SidecarLimits["sidecar_clients"] = userPay6TeamDevices
	defer worldInstallTeamLimits(teamSettings.SidecarLimits)()
	defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{
		BaseUsd: userPay6MonthlyCents / 100, SeatUsd: userPay6MonthlyCents / 100, IncludedSeats: userPay6IncludedSeats,
	})()
	world.t.Log("PAY-6 Sam reaches each plan's limits and buys Pro, then a compute plan, through the signed App Store route")
	checkUserPay6PersonalTier(ctx, world, companion)
	world.t.Log("PAY-6 the App Store and Stripe both bill one person")
	checkUserPay6TwoMarkets(ctx, world)
	world.t.Log("PAY-6 Ana buys the monthly Team plan through the private Stripe Checkout")
	team := buyUserPay6Team(ctx, world, teamSettings)
	if closing := world.World.settings.CaseClose; closing != nil {
		closing.tierNote(ctx, world.t, team.WorldNetwork)
	}
	companion.stage(userPay6TeamInvoice)
	world.t.Log("PAY-6 Ana's team grows past its three seats and buys two more, up front")
	checkUserPay6TeamSeats(ctx, world, team)
	companion.stage(userPay6TeamGrowth)
	world.t.Log("PAY-6 another Ana buys the three-seat team in the App Store, and adds seats on the web")
	checkUserPay6StoreTeam(ctx, world)
	companion.stage(userPay6StoreTeam)
}

// Community and Pro keep their content on Sam's own devices, so Pro lifts his
// device and transfer limits and still refuses a hosted write, which a compute
// plan then takes. Each refund brings the limits it lifted back.
func checkUserPay6PersonalTier(ctx context.Context, world *computeLedgerStripeFixture, companion *userPay6Companion) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	signingStore := world.markets.AppStore
	appSettings := computetest.DefaultFakeStoresSettings().AppStore
	const planId = "supporter_monthly_26"
	computePlanId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
	sam, err := world.AddNetworkBeforeMove(ctx, "sam-plan", userPay6FreeDevices, nil)
	if err != nil {
		t.Fatal(err)
	}
	laptop, phone := sam.Clients[0], sam.Clients[1]
	root := "Bearer " + session.NewByJwt(sam.NetworkId, sam.OwnerUserId, "sam-plan", false, false).Testing_Sign()
	subscribe := func(productId string, price int64) *computetest.FakeAppleTransaction {
		t.Helper()
		purchase, err := signingStore.Subscribe(&computetest.FakeApplePurchase{
			ProductId: productId, SubscriptionGroupId: "fixture-pro", AppAccountToken: sam.NetworkId.String(),
			Payer: "Sam fixture buyer", Price: price,
		})
		if err != nil {
			t.Fatal(err)
		}
		signed, err := signingStore.SignedTransaction(purchase.TransactionId)
		if err != nil {
			t.Fatal(err)
		}
		for attempt, want := range []string{controller.VerifyPurchaseStatusCredited, controller.VerifyPurchaseStatusAlreadyCredited} {
			if companion != nil && attempt == 0 {
				requireUserPay6SdkCredit(ctx, world, root, signed, want)
				continue
			}
			status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/subscription/verify-apple-transaction", root,
				&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
			report := &controller.VerifyStorePurchaseResult{}
			if err != nil || status != http.StatusOK || json.Unmarshal(body, report) != nil || report.Status != want {
				t.Fatalf("report Sam's %s purchase (HTTP %d, status %q, want %q, %v)", productId, status, report.Status, want, err)
			}
		}
		return purchase
	}
	refund := func(purchase *computetest.FakeAppleTransaction) {
		t.Helper()
		if err := signingStore.Refund(purchase.TransactionId); err != nil {
			t.Fatal(err)
		}
		notice := signingStore.Notifications().Last("REFUND")
		for range 2 {
			postUserHomeDowngradeAppleEvent(ctx, t, world.World, notice)
			requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierFree, userPay6FreeDevices, userPay6NoHostedStorage)
		}
		requireUserHomeDowngradeExit(ctx, t, sam.NetworkId, model.NetworkTierPro)
		requireUserPay6TransferEnd(ctx, t, world.World, laptop, phone)
	}

	requireUserPay6Limits(ctx, t, world.World, laptop, model.NetworkTierFree, userPay6FreeDevices, userPay6NoHostedStorage)
	repoId, err := sam.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	writer := userHomeDowngradeRepo(t, laptop, repoId)
	reader := userHomeDowngradeRepo(t, phone, repoId)
	requireUserPay6DeviceRefusal(ctx, t, sam, userPay6FreeDevices, true)
	provideUserPay6(ctx, t, world.World, phone)
	// Each contract takes an eighth of what is left, down to the smallest contract, and the transfer is refused once less
	// than that is left (§20.6). evs meters what it carried on the same allowance, a batch at a time.
	metered := userPay6MeteredTransfer(ctx, t, sam)
	spent := model.ByteCount(0)
	for {
		byteCount := requestUserPay6Contract(ctx, t, world.World, laptop, phone)
		if byteCount == 0 {
			break
		}
		if spent += byteCount; userPay6FreeTransfer() < metered+spent {
			t.Fatalf("Community's contracts hold %d bytes beside %d metered, of its %d", spent, metered, userPay6FreeTransfer())
		}
	}
	if left := userPay6FreeTransfer() - userPay6MeteredTransfer(ctx, t, sam) - spent; controller.MinContractTransferByteCount <= left {
		t.Fatalf("Community refused a transfer with %d bytes left, enough for a contract of %d", left, controller.MinContractTransferByteCount)
	}
	t.Log("PAY-6 Community refused another device and a transfer")
	companion.stage(userPay6CommunityRefusal)

	restoreVerifier := handlers.Testing_InstallAppleComputeVerifier(signingStore.RootCertificate(), appSettings.BundleId,
		appSettings.AppAppleId, appSettings.Environment, planId)
	defer func() { restoreVerifier() }()
	plan := subscribe(planId, 9990)
	requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierPro, userPay6ProDevices, userPay6NoHostedStorage)
	devices, err := sam.AddSidecars(ctx, 1, nil)
	if err != nil || len(devices) != 1 {
		t.Fatalf("Pro did not admit a third device (%v)", err)
	}
	requireUserPay6DeviceRefusal(ctx, t, sam, userPay6ProDevices, true)
	if byteCount := requestUserPay6Contract(ctx, t, world.World, laptop, phone); byteCount != controller.MaxContractTransferByteCount {
		t.Fatalf("Pro granted a contract of %d bytes, want %d", byteCount, controller.MaxContractTransferByteCount)
	}
	// Feed the real quota writer an exact hosted-byte count, so the fixture meets the limit without storing it.
	const path, contents = "paid-plan.txt", "Sam's shared synthetic plan notebook."
	noHosted := &sidecar.QuotaRefusal{LimitKey: "storage", Limit: userPay6NoHostedStorage, Used: userPay6StoredBytes, Upgrade: true}
	refreshUserPay6Storage(ctx, t, world.World, sam.NetworkId, noHosted)
	requireUserPay6StorageRefusal(ctx, t, writer, reader, path, noHosted)
	refund(plan)
	t.Log("PAY-6 Pro lifted Sam's device and transfer limits, kept hosted storage refused, and its refund took them back")
	companion.stage(userPay6ProRefund)

	restoreVerifier()
	restoreVerifier = handlers.Testing_InstallAppleComputeVerifier(signingStore.RootCertificate(), appSettings.BundleId,
		appSettings.AppAppleId, appSettings.Environment, computePlanId)
	computePlan := subscribe(computePlanId, 14_990)
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, signingStore.Notifications().Last("SUBSCRIBED/INITIAL_BUY"))
	requireUserPay6Limits(ctx, t, world.World, phone, model.NetworkTierPro, userPay6ProDevices, userPay6HostedStorage)
	// Community's empty allowance marked the network spent, and evs takes no write from a spent network. taskworker's
	// pass, every minute, takes the mark off once a balance has room (§20.6).
	passed, err := work.QuotaSpentPass(&work.QuotaSpentPassArgs{}, session.NewLocalClientSession(ctx, "", nil))
	if err != nil || passed.ClearedCount != 1 {
		t.Fatalf("the spent pass after the purchase: %+v, %v", passed, err)
	}
	refreshUserPay6Storage(ctx, t, world.World, sam.NetworkId, nil)
	written := requireUserHomeDowngradeWrite(ctx, t, writer, path, contents)
	requireUserHomeDowngradeRead(ctx, t, reader, path, contents, written, laptop.Sidecar().Identity().SidecarId)
	t.Log("PAY-6 a compute plan lifted Sam's hosted storage")
	companion.stage(userPay6PaidWrite)
	companion.checkpointAt(ctx, world, userPay6PaidWrite, phone, laptop, reader, path, contents, written, model.NetworkTierPro)

	if err := signingStore.Downgrade(computePlan.OriginalTransactionId, "community-fixture"); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, signingStore.Notifications().Last("DID_CHANGE_RENEWAL_PREF/DOWNGRADE"))
	requireUserHomeDowngradeTier(ctx, t, sam.NetworkId, model.NetworkTierPro)
	companion.stage(userPay6PendingDowngrade)
	companion.checkpointAt(ctx, world, userPay6PendingDowngrade, phone, laptop, reader, path, contents, written, model.NetworkTierPro)
	refund(computePlan)
	requireUserHomeDowngradeRead(ctx, t, reader, path, contents, written, laptop.Sidecar().Identity().SidecarId)
	if model.NetworkHasOpenAbuseCase(ctx, sam.NetworkId) {
		t.Fatal("normal quota exhaustion or a signed refund opened an abuse case")
	}
	companion.stage(userPay6RefundRead)
	companion.checkpointAt(ctx, world, userPay6RefundRead, phone, laptop, reader, path, contents, written, model.NetworkTierFree)
}

// Omar pays the App Store, and a Stripe subscription he had started bills too.
// A new web checkout is refused. Each market's period is credited once with
// one allowance of data between them, and the App Store's refund leaves him the
// Pro that Stripe still bills.
func checkUserPay6TwoMarkets(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	const name, subscriptionId, invoiceId = "omar-two-markets", "sub_fixture_pro", "in_fixture_pro_first"
	const cents = 999
	omar, err := world.AddNetworkBeforeMove(ctx, name, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	networkId := omar.NetworkId
	store := openUserPay6AppStore(t, world.World, omar, name)
	purchase := store.subscribe(ctx)

	started := server.NowUtc().Truncate(time.Second)
	ends := started.AddDate(0, 1, 0)
	stripeSubscription := map[string]any{
		"id": subscriptionId, "object": "subscription", "status": "active", "customer": "cus_fixture_pro",
		"metadata": map[string]string{"network_id": networkId.String()},
	}
	mux := http.NewServeMux()
	answer := func(route string, value any) {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(value)
		})
	}
	answer("GET /v1/subscriptions/"+subscriptionId, stripeSubscription)
	answer("GET /v1/invoices/"+invoiceId, map[string]any{
		"id": invoiceId, "object": "invoice", "status": "paid", "billing_reason": "subscription_create", "paid": true, "currency": "usd",
		"amount_paid": cents, "total": cents, "created": started.Unix(), "customer": map[string]any{"id": "cus_fixture_pro", "object": "customer"},
		"subscription": stripeSubscription,
		"lines": map[string]any{"object": "list", "data": []map[string]any{{
			"id": "il_fixture_pro", "type": "subscription", "subscription": subscriptionId, "amount": cents, "currency": "usd",
			"price": map[string]string{"id": "price_fixture_pro"}, "period": map[string]int64{"start": started.Unix(), "end": ends.Unix()},
		}}},
	})
	opened := atomic.Int64{}
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, _ *http.Request) {
		opened.Add(1)
		http.Error(w, "the person already pays for Pro", http.StatusConflict)
	})
	private := httptest.NewServer(mux)
	defer private.Close()
	defer installUserPay6Stripe(t, private)()

	requireCheckoutRefused := func() {
		t.Helper()
		status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/stripe/create-checkout-session", store.root,
			&controller.StripeCreateCheckoutSessionArgs{ItemId: controller.StripeItemProMonthly, StorefrontCountry: "US", UiMode: controller.StripeUiModeHosted})
		result := &controller.StripeCreateCheckoutSessionResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, result) != nil || result.Error == nil ||
			result.Error.Code != controller.PurchaseErrorCodeAlreadySubscribed || opened.Load() != 0 {
			t.Fatalf("a second Pro checkout answered HTTP %d, %+v, with %d sessions opened (%v)", status, result.Error, opened.Load(), err)
		}
	}
	requireCheckoutRefused()
	for range 2 {
		deliverUserPay6Invoice(ctx, world, "evt_fixture_pro_first", controller.StripeEventInvoiceObject{
			Id: invoiceId, Total: cents, Customer: "cus_fixture_pro", Currency: "usd", BillingReason: "subscription_create",
		}, started)
		allowances := 0
		for _, balance := range model.GetActiveTransferBalances(ctx, networkId) {
			if balance.GrantKind == model.GrantKindPro && balance.StartBalanceByteCount == model.Pro().TierFor(model.NetworkTierPro).Data {
				allowances++
			}
		}
		apple := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketApple)
		card := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter, model.SubscriptionMarketStripe)
		if allowances != 1 || apple == nil || card == nil || card.TransactionId != invoiceId || !card.StartTime.Equal(started) {
			t.Fatalf("two markets billing one month left %d allowances, the App Store's period %+v and Stripe's %+v", allowances, apple, card)
		}
	}
	if err := store.store.Refund(purchase.TransactionId); err != nil {
		t.Fatal(err)
	}
	postUserHomeDowngradeAppleEvent(ctx, t, world.World, store.store.Notifications().Last("REFUND"))
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierPro)
	if at, _, ended := model.NetworkDowngradeTime(ctx, networkId); ended {
		t.Fatalf("the App Store's refund started a downgrade at %s while Stripe bills Pro", at)
	}
	requireCheckoutRefused()
}

// The phone offers its own network's devices a route, as its client does when
// it connects, through the public control route.
func provideUserPay6(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device) {
	t.Helper()
	secret := sha256.Sum256(device.Sidecar().Identity().SidecarId.Bytes())
	callUserPay6Control(ctx, t, world, device, &connectprotocol.Provide{Keys: []*connectprotocol.ProvideKey{{
		Mode: connectprotocol.ProvideMode_Network, ProvideSecretKey: secret[:],
	}}})
}

// Asks for the largest contract from one of Sam's devices to another. Answers
// its bytes, zero for a refusal, which must be the balance's.
func requestUserPay6Contract(ctx context.Context, t testing.TB, world *World, from, to *sidecart3.T3Device) model.ByteCount {
	t.Helper()
	frames := callUserPay6Control(ctx, t, world, from, &connectprotocol.CreateContract{
		DestinationId: to.Sidecar().Identity().ClientId.Bytes(), TransferByteCount: uint64(controller.MaxContractTransferByteCount),
	})
	if len(frames) != 1 {
		t.Fatalf("the contract request was answered with %d frames", len(frames))
	}
	message, err := connect.FromFrame(frames[0])
	if err != nil {
		t.Fatal(err)
	}
	result, ok := message.(*connectprotocol.CreateContractResult)
	if !ok || (result.Contract == nil) == (result.Error == nil) {
		t.Fatalf("the contract request was answered %T %v", message, message)
	}
	if result.Error != nil {
		if *result.Error != connectprotocol.ContractError_InsufficientBalance {
			t.Fatalf("the transfer was refused for %s, not its balance", *result.Error)
		}
		return 0
	}
	stored := &connectprotocol.StoredContract{}
	if err := proto.Unmarshal(result.Contract.StoredContractBytes, stored); err != nil || stored.TransferByteCount == 0 {
		t.Fatalf("read the granted contract: %+v, %v", stored, err)
	}
	return model.ByteCount(stored.TransferByteCount)
}

// Requires that a plan which has just ended grants from no contract asked for once api's cached balances have aged out
// (§20.6), which is as long as one may still be granted from them.
func requireUserPay6TransferEnd(ctx context.Context, t testing.TB, world *World, from, to *sidecart3.T3Device) {
	t.Helper()
	bound := time.Now().Add(model.DefaultRelayedReservationSettings().DrawOrderCacheTtl)
	retry := time.NewTicker(250 * time.Millisecond)
	defer retry.Stop()
	for {
		late := bound.Before(time.Now())
		byteCount := requestUserPay6Contract(ctx, t, world, from, to)
		if byteCount == 0 {
			return
		}
		if late {
			t.Fatalf("the refunded plan still granted a contract of %d bytes past its cached balance", byteCount)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-retry.C:
		}
	}
}

// The bytes the services have debited network's transfer allowance.
func userPay6MeteredTransfer(ctx context.Context, t testing.TB, network *WorldNetwork) model.ByteCount {
	t.Helper()
	state, err := caseTransferLedger(ctx, []*sidecart3.T3Network{network.T3Network})
	if err != nil {
		t.Fatalf("read the services' debits: %v", err)
	}
	metered := int64(0)
	for _, line := range state.Lines {
		if line.Account == network.Name {
			metered -= line.Amount
		}
	}
	return model.ByteCount(metered)
}

// Has a device send connect one control message, and returns the frames of the answer.
func callUserPay6Control(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, message proto.Message) []*connectprotocol.Frame {
	t.Helper()
	frame, err := connect.ToFrame(message, connect.DefaultProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := proto.Marshal(&connectprotocol.Pack{Frames: []*connectprotocol.Frame{frame}})
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/connect/control", device.Bearer(),
		&controller.ConnectControlArgs{Pack: base64.StdEncoding.EncodeToString(pack)})
	result := &controller.ConnectControlResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, result) != nil || result.Error != nil {
		t.Fatalf("%s's control request (HTTP %d, %+v, %v)", device.Name, status, result.Error, err)
	}
	encoded, err := base64.StdEncoding.DecodeString(result.Pack)
	if err != nil {
		t.Fatal(err)
	}
	answered := &connectprotocol.Pack{}
	if err := proto.Unmarshal(encoded, answered); err != nil {
		t.Fatal(err)
	}
	return answered.Frames
}

// Drains stored-byte deltas before setting the fixture count, then starts
// EVS with the independently checked quota snapshot for the effective tier.
func refreshUserPay6Storage(ctx context.Context, t testing.TB, world *World, networkId server.Id, want *sidecar.QuotaRefusal) {
	t.Helper()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if err := model.SetNetworkStoredByteCount(ctx, networkId, userPay6StoredBytes); err != nil {
		t.Fatal(err)
	}
	refusal, err := worldStorageOverLimit(ctx, networkId)
	if err != nil || (refusal == nil) != (want == nil) || (refusal != nil && *refusal != *want) {
		t.Fatalf("storage quota after EVS drained was %+v, want %+v (%v)", refusal, want, err)
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
}

// Requires the 402 refusal to carry the checked server quota fields.
func requireUserPay6StorageRefusal(ctx context.Context, t testing.TB, writer, reader *sidecar.EvsRepo, path string, want *sidecar.QuotaRefusal) {
	t.Helper()
	const text = "This new fixture file would increase hosted storage."
	written, err := writer.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(text), Size: int64(len(text))})
	refused, ok := sidecar.EvsErrorOf(err)
	if written != nil || !ok || refused.Status != http.StatusPaymentRequired || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_PAYMENT ||
		refused.Quota == nil {
		t.Fatalf("the hosted write did not return a typed upgradeable storage refusal (acknowledged %t, %v)", written != nil, err)
	}
	quota := refused.Quota
	details := sidecar.QuotaRefusal{
		LimitKey: quota.GetLimitKey(), Limit: quota.GetLimit(), Used: quota.GetUsed(),
		Upgrade: quota.GetUpgrade(), RetryAfterMs: quota.GetRetryAfterMs(),
	}
	if details != *want || refused.RetryAfter != 0 {
		t.Fatalf("EVS storage quota was %+v with retry %s, want %+v", details, refused.RetryAfter, *want)
	}
	requireUserPay6Sentence(t, err, &details, "Your network can't add to its storage on URnetwork's servers.")
	assertUserHomeUpgradeAbsent(ctx, t, reader, path)
}

// Reads the actual tier's enforced caps with the enrolled device credential. The tier and its device cap change with the
// plan. Where the plan stores is in a snapshot that api keeps for a few seconds (§20.7), so a read that starts after a
// whole snapshot's life must have it.
func requireUserPay6Limits(ctx context.Context, t testing.TB, world *World, device *sidecart3.T3Device, tier model.NetworkTier, devices, storage int64) {
	t.Helper()
	snapshotTtl := model.GetNetworkDowngradeGraceSettings().SnapshotTtl
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for begin := time.Now(); ; {
		fresh := snapshotTtl <= time.Since(begin)
		status, body, err := world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", device.Bearer(), nil)
		limits := &sidecar.QuotaLimits{}
		if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || !limits.Enforced || limits.Tier != string(tier) ||
			limits.Limits["sidecar_clients"] != devices || fresh && limits.Limits["storage"] != storage {
			t.Fatalf("read %s plan limits (HTTP %d, tier %q, enforced %t, devices %d, storage %d, a snapshot's life after the plan %t, %v)", tier, status,
				limits.Tier, limits.Enforced, limits.Limits["sidecar_clients"], limits.Limits["storage"], fresh, err)
		}
		if limits.Limits["storage"] == storage {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("read %s plan limits: %v", tier, ctx.Err())
		case <-ticker.C:
		}
	}
}

// Requires that one more device of the network's owner is refused at the plan's limit. A higher plan lifts Community's
// and Pro's, which upgrade says, and answers 402. None lifts Team's, which answers 429 (§20.7).
func requireUserPay6DeviceRefusal(ctx context.Context, t testing.TB, network *WorldNetwork, limit int64, upgrade bool) {
	t.Helper()
	wantStatus := http.StatusTooManyRequests
	if upgrade {
		wantStatus = http.StatusPaymentRequired
	}
	added, err := network.AddSidecars(ctx, 1, nil)
	var refusal *sidecar.SidecarApiError
	if len(added) != 0 || !errors.As(err, &refusal) || refusal.Status != wantStatus || refusal.QuotaRefusal == nil {
		t.Fatalf("enrollment at the %d-device cap was not refused with HTTP %d and the quota (added %d, %v)", limit, wantStatus, len(added), err)
	}
	want := sidecar.QuotaRefusal{LimitKey: "sidecar_clients", Limit: limit, Used: limit, Upgrade: upgrade}
	if *refusal.QuotaRefusal != want || refusal.RetryAfterMs != 0 {
		t.Fatalf("enrollment quota was %+v with retry %d ms, want %+v", *refusal.QuotaRefusal, refusal.RetryAfterMs, want)
	}
	sentence := fmt.Sprintf("Your network has reached its plan's limit of %d devices connected at once.", limit)
	if upgrade {
		sentence += " A higher plan lifts this."
	}
	requireUserPay6Sentence(t, err, refusal.QuotaRefusal, sentence)
}

// Buys Team on a network the published Team creation route has just created.
// The first invoice must grant the tier before Ana can bootstrap her devices.
func buyUserPay6Team(ctx context.Context, world *computeLedgerStripeFixture, settings *WorldTeamSettings) *WorldTeam {
	t := world.t
	t.Helper()
	defer model.Testing_SetEscrowDrawOrder(true)()
	ownerPerson, err := world.NewPerson(ctx, settings.Name)
	if err != nil {
		t.Fatal(err)
	}
	status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-create", ownerPerson.PersonalRoot,
		&model.CreateNetworkTeamArgs{NetworkName: worldTeamNetworkName(settings.Name)})
	created := &model.CreateNetworkTeamResult{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, created) != nil || created.Error != nil ||
		created.NetworkId == nil || created.MemberId == nil {
		t.Fatalf("create Ana's Team network (HTTP %d, %v)", status, err)
	}
	networkId := *created.NetworkId
	owner := &WorldTeamMember{
		WorldPerson: ownerPerson, MemberId: sidecar.Id(*created.MemberId), Role: bridge.MemberRole_MEMBER_ROLE_OWNER,
		Root: worldTeamCredential(networkId, created.NetworkName, ownerPerson.UserId, *created.MemberId),
	}
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierFree)
	payUserPay6TeamInvoice(ctx, world, networkId, owner.Root)
	requireUserHomeDowngradeTier(ctx, t, networkId, model.NetworkTierTeam)
	network, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
		Name: settings.Name, NetworkId: networkId, OwnerUserId: owner.UserId, OwnerMemberId: owner.MemberId, Root: owner.Root,
	})
	if err != nil {
		t.Fatal(err)
	}
	clients, err := network.AddSidecars(ctx, settings.OwnerDeviceCount, nil)
	if err != nil || len(clients) != settings.OwnerDeviceCount {
		t.Fatalf("enroll Ana's phone and laptop after the Team invoice (%v)", err)
	}
	if err := network.Bootstrap(ctx, clients[0]); err != nil {
		t.Fatal(err)
	}
	owner.devices = clients[:1]
	team := &WorldTeam{
		WorldNetwork: &WorldNetwork{T3Network: network, Clients: clients[:1]}, settings: settings, world: world.World,
		Owner: owner, networkName: created.NetworkName, members: []*WorldTeamMember{owner},
	}
	// her first device files the Team's directory and record by itself, before her other devices' admissions, so the log's
	// order is the same in every run
	if err := team.awaitTeamRepos(ctx, clients[0]); err != nil {
		t.Fatal(err)
	}
	if err := network.Admit(ctx, clients[1:]); err != nil {
		t.Fatal(err)
	}
	owner.devices, team.Clients = clients, clients
	requireUserPay6Limits(ctx, t, world.World, team.Owner.Devices()[0], model.NetworkTierTeam,
		settings.SidecarLimits["sidecar_clients"], userPay6HostedStorage)
	return team
}

// Ana, Ben and Cleo hold the base's three seats; an Auditor and a Billing admin
// hold none. The two admins invite one more person each at the same moment, and
// both joins wait, reaching nothing, until a seat is approved and paid up
// front. Ana and Fay, who may approve, buy the same seat at the same moment: it
// is bought once and lets in who joined first. The seat of the last person to
// go stays paid until it is removed.
func checkUserPay6TeamSeats(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam) {
	t := world.t
	t.Helper()
	defer worldRunConfigLogEffects(team.world.T3().Context())()
	ana := team.Owner.Devices()[0]
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 1)
	ben := addUserPay6Member(ctx, t, team, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	if _, err := team.SetAdmins(ctx, ana, []*WorldTeamMember{ben}); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
		t.Fatal(err)
	}
	cleo := addUserPay6Member(ctx, t, team, "cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), userPay6IncludedSeats)
	// the seats are full: an Auditor and a Billing admin join all the same
	auditor := addUserPay6Member(ctx, t, team, "auditor", bridge.MemberRole_MEMBER_ROLE_AUDITOR, 1)
	fay := addUserPay6Member(ctx, t, team, "fay", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 0)
	state := ana.Follower().VerifiedState()
	if state == nil || state.Member(auditor.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR ||
		state.Member(fay.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN {
		t.Fatal("the Owner's signed membership state did not carry the Auditor and Billing admin roles")
	}
	for member, role := range map[*WorldTeamMember]model.NetworkMemberRole{auditor: model.NetworkMemberRoleAuditor, fay: model.NetworkMemberRoleBillingAdmin} {
		if err := team.AwaitServerRole(ctx, member, role); err != nil {
			t.Fatalf("mirror %s's signed role (%v)", member.Name, err)
		}
	}
	now := server.NowUtc()
	requireUserPay6RecentClients(ctx, t, team.NetworkId, now, map[*WorldTeamMember]int64{
		team.Owner: 2, ben: 1, cleo: 1, auditor: 1, fay: 0,
	})
	requireUserPay6Seats(ctx, t, team, now, userPay6IncludedSeats)
	requireUserPay6SeatCounts(ctx, t, world.World, team.Owner.Root, userPay6IncludedSeats, userPay6IncludedSeats, userPay6IncludedSeats, 0)
	t.Log("PAY-6 the base's three seats hold the Owner, an Admin and a Member, the Auditor and the Billing admin none")
	requireUserPay6RaiseRefused(ctx, t, team, auditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR, userPay6IncludedSeats, userPay6IncludedSeats)
	t.Log("PAY-6 the Auditor is made no Member while every seat is taken")
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	requireUserPay6SeatMeter(ctx, t, team.NetworkId, day, userPay6IncludedSeats)

	store, closeStore := openUserPay6SeatStore(ctx, t, team.NetworkId)
	defer closeStore()
	people := make([]*WorldPerson, 2)
	for i, name := range []string{"dee", "eli"} {
		person, err := team.world.NewPerson(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		people[i] = person
	}
	type invitationAnswer struct {
		person *WorldPerson
		invite *WorldTeamInvite
		err    error
	}
	start := make(chan struct{})
	invited := make(chan invitationAnswer, len(people))
	for i, admin := range []*WorldTeamMember{team.Owner, ben} {
		go func() {
			<-start
			person := people[i]
			invite, err := team.Invite(ctx, admin, admin.Devices()[0], person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
			invited <- invitationAnswer{person: person, invite: invite, err: err}
		}()
	}
	close(start)
	waiting, invites := []*WorldTeamMember{}, []*WorldTeamInvite{}
	for range people {
		select {
		case answer := <-invited:
			if answer.err != nil {
				t.Fatal(answer.err)
			}
			if !answer.invite.SeatsFull {
				t.Fatalf("%s's invitation does not say that every seat is taken", answer.person.Name)
			}
			member, err := team.Accept(ctx, answer.person, answer.invite)
			if err != nil {
				t.Fatal(err)
			}
			if !member.WaitingForSeat {
				t.Fatalf("%s joined past the Team's paid seats", member.Name)
			}
			requireUserPay6Waiting(ctx, t, world.World, team, member)
			waiting, invites = append(waiting, member), append(invites, answer.invite)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	t.Log("PAY-6 the fourth and the fifth person wait for a seat")
	checkUserPay6SeatReaders(ctx, t, world.World, team, ben, cleo, fay, waiting)
	checkUserPay6SeatApprovals(ctx, world, store, team, fay, waiting)
	for i, member := range waiting {
		admitUserPay6Member(ctx, t, team, member, invites[i], 1)
	}
	t.Log("PAY-6 each seat was approved, charged for the rest of the period and gave one waiting person their place")

	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 5)
	requireUserPay6SeatMeter(ctx, t, team.NetworkId, day.AddDate(0, 0, 1), 5)
	// a phone and a laptop of one person are two of the plan's devices and one of its seats
	requireUserPay6DeviceRefusal(ctx, t, team.WorldNetwork, userPay6TeamDevices, false)
	last := waiting[1]
	if _, err := team.RemoveMember(ctx, team.Owner, ana, last); err != nil {
		t.Fatal(err)
	}
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 4)
	requireUserPay6SeatMeter(ctx, t, team.NetworkId, day.AddDate(0, 0, 2), 4)
	// the seat they left is free: it goes to one of two people who hold none, and comes back with their old role
	if _, err := team.ChangeRole(ctx, ana, auditor, bridge.MemberRole_MEMBER_ROLE_MEMBER); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, auditor, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	requireUserPay6RaiseRefused(ctx, t, team, fay, bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN, 5, 5)
	if _, err := team.ChangeRole(ctx, ana, auditor, bridge.MemberRole_MEMBER_ROLE_AUDITOR); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, auditor, model.NetworkMemberRoleAuditor); err != nil {
		t.Fatal(err)
	}
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), 4)
	t.Log("PAY-6 the Auditor is made a Member with the seat the last person left, and the Billing admin is not")
	checkUserPay6SeatRemoval(ctx, t, world.World, store, team, ben)
	// a seat is held by a person, not by their being at work
	requireUserPay6Seats(ctx, t, team, server.NowUtc().Add(model.DefaultTeamUsageSettings().SeatActiveWindow+time.Hour), 4)
}

// The Owner cannot make member, whose role takes no seat, a Member while none
// of the limit seats that renew is free: the plan says so in the words a join
// waits with, their device signs nothing, and api refuses the statement of a
// device that signs it all the same. The log and the seats stay as they are.
func requireUserPay6RaiseRefused(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, role bridge.MemberRole, limit int64, used int64) {
	t.Helper()
	ana := team.Owner.Devices()[0]
	before := ana.Follower().Client().Pin().GetVersion()
	want := &sidecar.QuotaRefusal{LimitKey: model.TeamSeatLimitKey, Limit: limit, Used: used, Upgrade: true}
	plan, err := ana.Sidecar().PlanMemberRole(ctx, member.MemberId, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Seats == nil || *plan.Seats != *want || plan.Held() == nil || plan.Held().Error() != sidecar.LimitSentence(want) {
		t.Fatalf("the plan that makes %s a Member names the seats %+v: %v", member.Name, plan.Seats, plan.Held())
	}
	var seatsErr *sidecar.TeamSeatsError
	if _, err := team.ChangeRole(ctx, ana, member, bridge.MemberRole_MEMBER_ROLE_MEMBER); !errors.As(err, &seatsErr) {
		t.Fatalf("%s was made a Member past the Team's paid seats: %v", member.Name, err)
	}
	_, err = team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
		MemberId: member.MemberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
	})
	if refusal := sidecar.TeamSeatsRefusalOf(err); refusal == nil || *refusal != *want {
		t.Fatalf("api answers the statement that makes %s a Member: %v", member.Name, err)
	}
	state := ana.Follower().VerifiedState()
	if after := ana.Follower().Client().Pin().GetVersion(); after != before || state == nil || state.Member(member.MemberId).GetRole() != role {
		t.Fatalf("a refused change moved the log from %d to %d, where %s is %s", before, after, member.Name, state.Member(member.MemberId).GetRole())
	}
	requireUserPay6Seats(ctx, t, team, server.NowUtc(), used)
}

// Who may read and who may approve: an Owner and an Admin read who waits, a
// Billing admin how many, a Member nothing; the Owner and the Billing admin
// approve.
func checkUserPay6SeatReaders(ctx context.Context, t testing.TB, world *World, team *WorldTeam, ben, cleo, fay *WorldTeamMember, waiting []*WorldTeamMember) {
	t.Helper()
	for _, reader := range []struct {
		member  *WorldTeamMember
		names   bool
		approve bool
	}{{team.Owner, true, true}, {ben, true, false}, {fay, false, true}} {
		read := requireUserPay6SeatCounts(ctx, t, world, reader.member.Root, userPay6IncludedSeats, userPay6IncludedSeats, userPay6IncludedSeats, int64(len(waiting)))
		if read.MayApprove != reader.approve || !read.Sold || read.SeatUsd != userPay6MonthlyCents/100 ||
			!slices.Equal(read.ApproverRoles, []model.NetworkMemberRole{model.NetworkMemberRoleOwner, model.NetworkMemberRoleBillingAdmin}) {
			t.Fatalf("%s reads that seats are sold %t at $%v, may approve %t, by %v", reader.member.Name, read.Sold, read.SeatUsd, read.MayApprove, read.ApproverRoles)
		}
		if !reader.names {
			if len(read.Seats.Waiting) != 0 {
				t.Fatalf("%s reads who waits: %d people", reader.member.Name, len(read.Seats.Waiting))
			}
			continue
		}
		if len(read.Seats.Waiting) != len(waiting) {
			t.Fatalf("%s reads %d people waiting, want %d", reader.member.Name, len(read.Seats.Waiting), len(waiting))
		}
		for i, wait := range read.Seats.Waiting {
			if wait.MemberId != server.Id(waiting[i].MemberId) || wait.Email == nil || *wait.Email != waiting[i].Email || wait.NeedsAdmission {
				t.Fatalf("%s reads %+v waiting in place %d, want %s", reader.member.Name, wait, i, waiting[i].Name)
			}
		}
	}
	if status, _ := callUserPay6Seats[controller.GetNetworkTeamSeatsResult](ctx, t, world, cleo.Root, http.MethodGet, "/network/team-seats", nil); status != http.StatusForbidden {
		t.Fatalf("a Member reads the Team's seats with HTTP %d", status)
	}
	for _, member := range []*WorldTeamMember{ben, cleo} {
		if status, _ := callUserPay6Seats[controller.QuoteTeamSeatsResult](ctx, t, world, member.Root, http.MethodPost, "/network/team-seat-quote",
			&controller.QuoteTeamSeatsArgs{Seats: 1}); status != http.StatusForbidden {
			t.Fatalf("%s asked for a seat's price and was answered HTTP %d", member.Name, status)
		}
	}
}

// Ana and Fay read the same price and approve at the same moment: the seat is
// bought once, for the person who joined first, and the other is told that the
// seats changed. A second approval of what was bought charges nothing, and one
// more seat lets the last person in.
func checkUserPay6SeatApprovals(ctx context.Context, world *computeLedgerStripeFixture, store *userPay6SeatStore, team *WorldTeam, fay *WorldTeamMember, waiting []*WorldTeamMember) {
	t := world.t
	t.Helper()
	period := store.subscription.AnchorTime
	month := period.Sub(period.AddDate(0, -1, 0))
	approvers := []*WorldTeamMember{team.Owner, fay}
	quotes := make([]*controller.QuoteTeamSeatsResult, len(approvers))
	for i, approver := range approvers {
		before := server.NowUtc().Truncate(time.Second)
		quote := quoteUserPay6Seats(ctx, t, world.World, approver.Root, 1)
		least, most := userPay6SeatCents(1, period.Sub(server.NowUtc()), month), userPay6SeatCents(1, period.Sub(before), month)
		if quote.AmountCents < least || most < quote.AmountCents || quote.RenewCents != userPay6MonthlyCents ||
			quote.PeriodEndTime == nil || !quote.PeriodEndTime.Equal(period) {
			t.Fatalf("%s's quote is %d cents now and %d at the renewal, to %v, want %d to %d and %d to %s", approver.Name, quote.AmountCents,
				quote.RenewCents, quote.PeriodEndTime, least, most, userPay6MonthlyCents, period)
		}
		quotes[i] = quote
	}
	if charges := store.charged(); len(charges) != 0 {
		t.Fatalf("a quote alone made %d charges", len(charges))
	}

	start := make(chan struct{})
	answers := make([]*controller.ApproveTeamSeatsResult, len(approvers))
	var approving sync.WaitGroup
	for i, approver := range approvers {
		approving.Go(func() {
			<-start
			status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-seat-approve", approver.Root,
				&controller.ApproveTeamSeatsArgs{OrderId: *quotes[i].OrderId})
			answer := &controller.ApproveTeamSeatsResult{}
			if err == nil && status == http.StatusOK && json.Unmarshal(body, answer) == nil {
				answers[i] = answer
			}
		})
	}
	close(start)
	approving.Wait()
	buyer := -1
	for i, answer := range answers {
		switch {
		case answer == nil:
			t.Fatalf("%s's approval was not answered", approvers[i].Name)
		case answer.Paid:
			if 0 <= buyer {
				t.Fatal("two approvals of one need bought two seats")
			}
			buyer = i
		case answer.Error == nil || answer.Error.Code != controller.TeamSeatErrorCodeChanged && answer.Error.Code != controller.TeamSeatErrorCodeBusy:
			t.Fatalf("%s's approval answered %+v", approvers[i].Name, answer.Error)
		}
	}
	if buyer < 0 || answers[buyer].LetInCount != 1 || answers[buyer].Seats == nil || answers[buyer].Seats.WaitingCount != 1 {
		t.Fatalf("no approval bought the seat and let one person in: %+v", answers)
	}
	charges := store.charged()
	if len(charges) != 1 || charges[0].cents != quotes[buyer].AmountCents || store.seats() != 1 {
		t.Fatalf("two approvals left %d charges and %d further seats", len(charges), store.seats())
	}
	if _, waits := userPay6WaitingRow(ctx, t, server.Id(waiting[0].MemberId)); waits {
		t.Fatalf("%s joined first and still waits", waiting[0].Name)
	}
	requireUserPay6Waiting(ctx, t, world.World, team, waiting[1])
	// the same approval again, as after an answer that was lost
	if again := approveUserPay6Seats(ctx, t, world.World, approvers[buyer].Root, *quotes[buyer].OrderId); !again.Paid || again.LetInCount != 0 {
		t.Fatalf("the paid quote approved again answered %+v", again)
	}
	other := approvers[1-buyer]
	if stale := approveUserPay6Seats(ctx, t, world.World, other.Root, *quotes[1-buyer].OrderId); stale.Paid || stale.Error == nil ||
		stale.Error.Code != controller.TeamSeatErrorCodeChanged {
		t.Fatalf("a quote of seats that changed since answered %+v", stale)
	}
	quote := quoteUserPay6Seats(ctx, t, world.World, other.Root, 1)
	if bought := approveUserPay6Seats(ctx, t, world.World, other.Root, *quote.OrderId); !bought.Paid || bought.LetInCount != 1 {
		t.Fatalf("the second seat's approval answered %+v", bought)
	}
	charges = store.charged()
	if len(charges) != 2 || charges[1].cents != quote.AmountCents || charges[1].from != 1 || charges[1].to != 2 {
		t.Fatalf("the second seat left %d charges", len(charges))
	}
	for _, charge := range charges {
		store.deliver(ctx, world, charge)
	}
	seats := userPay6IncludedSeats + int64(len(charges))
	requireUserPay6SeatCounts(ctx, t, world.World, team.Owner.Root, seats, seats, seats, 0)
}

// The seat of a person who left stays paid. An Admin removes no seat, a seat
// that someone holds is never removed, and a free one stops at the period's end
// with nothing given back.
func checkUserPay6SeatRemoval(ctx context.Context, t testing.TB, world *World, store *userPay6SeatStore, team *WorldTeam, ben *WorldTeamMember) {
	t.Helper()
	const paid, held = userPay6IncludedSeats + 2, userPay6IncludedSeats + 1
	charges := len(store.charged())
	requireUserPay6SeatCounts(ctx, t, world, team.Owner.Root, paid, paid, held, 0)
	remove := func(root string, seats int64, renews int64) (int, *controller.RemoveTeamSeatsResult) {
		return callUserPay6Seats[controller.RemoveTeamSeatsResult](ctx, t, world, root, http.MethodPost, "/network/team-seat-remove",
			&controller.RemoveTeamSeatsArgs{Seats: seats, Renews: renews})
	}
	if status, _ := remove(ben.Root, 1, paid); status != http.StatusForbidden {
		t.Fatalf("an Admin removed a seat with HTTP %d", status)
	}
	if status, refused := remove(team.Owner.Root, 2, paid); status != http.StatusOK || refused.Removed || refused.Error == nil ||
		refused.Error.Code != controller.TeamSeatErrorCodeHeld || !strings.Contains(refused.Error.Message, "Your team is using all of its") {
		t.Fatalf("removing a held seat answered HTTP %d, %+v", status, refused.Error)
	}
	if status, removed := remove(team.Owner.Root, 1, paid); status != http.StatusOK || !removed.Removed {
		t.Fatalf("removing the free seat answered HTTP %d, %+v", status, removed.Error)
	}
	// the same press again names seats that changed since
	if status, again := remove(team.Owner.Root, 1, paid); status != http.StatusOK || again.Removed || again.Error == nil ||
		again.Error.Code != controller.TeamSeatErrorCodeChanged {
		t.Fatalf("the same removal again answered HTTP %d, %+v", status, again.Error)
	}
	requireUserPay6SeatCounts(ctx, t, world, team.Owner.Root, paid, paid-1, held, 0)
	if store.seats() != 1 || len(store.charged()) != charges {
		t.Fatalf("after the removal the processor renews %d further seats and made %d charges, want 1 and %d", store.seats(), len(store.charged()), charges)
	}
}

// Creates and accepts a signed role invitation from the Team Owner's device.
func addUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, name string, role bridge.MemberRole, deviceCount int) *WorldTeamMember {
	t.Helper()
	person, err := team.world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, team.Owner.Devices()[0], person.Email, role)
	if err != nil {
		t.Fatal(err)
	}
	return enrollUserPay6Member(ctx, t, team, person, invite, deviceCount)
}

// Files membership through the owner and enrolls the requested real clients.
func enrollUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, person *WorldPerson, invite *WorldTeamInvite, deviceCount int) *WorldTeamMember {
	t.Helper()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	admitUserPay6Member(ctx, t, team, member, invite, deviceCount)
	return member
}

// Files the membership of a person whose join was accepted, and enrolls the
// requested clients.
func admitUserPay6Member(ctx context.Context, t testing.TB, team *WorldTeam, member *WorldTeamMember, invite *WorldTeamInvite, deviceCount int) {
	t.Helper()
	if _, err := team.AdmitMember(ctx, team.Owner.Devices()[0], member); err != nil {
		t.Fatal(err)
	}
	if _, err := team.AddMemberDevices(ctx, member, invite, deviceCount); err != nil {
		t.Fatal(err)
	}
}

// Witnesses each fixture person's recent clients independently of their role
// so a missing client cannot stand in for the Auditor's seat exclusion.
func requireUserPay6RecentClients(ctx context.Context, t testing.TB, networkId server.Id, at time.Time, wantCounts map[*WorldTeamMember]int64) {
	t.Helper()
	counts := map[server.Id]int64{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT owner.member_id, COUNT(*)
			FROM network_client client
			JOIN network_client_owner owner ON owner.client_id = client.client_id
			WHERE client.network_id = $1 AND owner.member_id IS NOT NULL AND $2 < client.auth_time AND client.auth_time <= $3
			GROUP BY owner.member_id`, networkId, at.Add(-model.DefaultTeamUsageSettings().SeatActiveWindow), at)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var memberId server.Id
				var count int64
				server.Raise(rows.Scan(&memberId, &count))
				counts[memberId] = count
			}
		})
	})
	for member, want := range wantCounts {
		if got := counts[server.Id(member.MemberId)]; got != want {
			t.Fatalf("the Team has %d recent clients for %s, want %d", got, member.Name, want)
		}
	}
}

// The seats the Team's people hold at the supplied instant.
func requireUserPay6Seats(ctx context.Context, t testing.TB, team *WorldTeam, at time.Time, want int64) {
	t.Helper()
	if got := userPay6HeldSeats(ctx, team.NetworkId, at); got != want {
		roles, err := worldNetworkMemberRoles(ctx, team.NetworkId)
		if err != nil {
			t.Fatalf("%d people hold a seat, want %d (read mirrored roles: %v)", got, want, err)
		}
		memberRoles := map[string]string{}
		for _, member := range team.Members() {
			memberRoles[member.Name] = roles[server.Id(member.MemberId)]
		}
		t.Fatalf("%d people hold a seat, want %d (mirrored fixture roles %v)", got, want, memberRoles)
	}
}

// Runs and retries the real daily usage rollup at that day's simulated close:
// the day keeps how many seats were held, and no meter bills one, since seats
// are bought up front.
func requireUserPay6SeatMeter(ctx context.Context, t testing.TB, networkId server.Id, day time.Time, want int64) {
	t.Helper()
	for range 2 {
		if _, err := model.RollupTeamServiceUsage(ctx, day, nil, 100, day.AddDate(0, 0, 1).Add(time.Minute)); err != nil {
			t.Fatalf("roll up Team seats for %s (%v)", day.Format(time.DateOnly), err)
		}
	}
	var rows, held int64
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(SUM(quantity), 0)::bigint FROM network_service_usage
			WHERE network_id = $1 AND usage_day = $2 AND meter = $3`, networkId, day, model.TeamMeterSeats).Scan(&rows, &held))
	})
	if rows != 1 || held != want {
		t.Fatalf("%s keeps %d rows of %d held seats, want one of %d", day.Format(time.DateOnly), rows, held, want)
	}
	for _, report := range model.GetStripeMeterReports(ctx, networkId, day) {
		if report.Meter == model.TeamMeterSeats {
			t.Fatalf("a meter bills %d seats of %s, which are bought up front", report.Value, day.Format(time.DateOnly))
		}
	}
}

// How many of a Team's seats are in use at a time.
func userPay6HeldSeats(ctx context.Context, networkId server.Id, at time.Time) (held int64) {
	server.Tx(ctx, func(tx server.PgTx) {
		held = model.GetTeamSeatsWithQuery(ctx, tx, networkId, at).UsedCount
	})
	return
}

// Extends the private store with the recurring price and invoice shapes that
// FakeStripe's one-time Checkout does not serve. The webhook goes through
// the public verifier and the API's normal Team subscription writer.
func payUserPay6TeamInvoice(ctx context.Context, world *computeLedgerStripeFixture, networkId server.Id, root string) {
	world.t.Helper()
	payUserPay6TeamInvoiceFrom(ctx, world, networkId, func() (*controller.TeamCheckoutResult, error) {
		status, body, err := world.T3().Api().Call(ctx, http.MethodPost, "/network/team-checkout", root, &controller.TeamCheckoutArgs{})
		result := &controller.TeamCheckoutResult{}
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("the Checkout route answered HTTP %d", status)
		}
		return result, json.Unmarshal(body, result)
	})
}

// The same first invoice, for the Checkout that checkout starts.
func payUserPay6TeamInvoiceFrom(ctx context.Context, world *computeLedgerStripeFixture, networkId server.Id,
	checkout func() (*controller.TeamCheckoutResult, error),
) {
	t := world.t
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	forms := make(chan url.Values, 1)
	invoices := make(chan map[string]any, 1)
	private := startUserPay6TeamStripe(world, networkId, forms, invoices)
	defer private.Close()
	defer installUserPay6Stripe(t, private)()
	started := server.NowUtc().Truncate(time.Second)
	result, err := checkout()
	if err != nil {
		t.Fatalf("start the hosted Team Checkout: %v", err)
	}
	if result.Error != nil || result.UiMode != "hosted" ||
		result.SessionId != userPay6StripeSession || result.CheckoutUrl != "https://checkout.stripe.example/c/"+userPay6StripeSession {
		code := ""
		if result.Error != nil {
			code = result.Error.Code
		}
		t.Fatalf("start the hosted Team Checkout (code %q)", code)
	}
	var form url.Values
	select {
	case form = <-forms:
	case <-ctx.Done():
		t.Fatalf("read the Stripe Checkout request (%v)", ctx.Err())
	}
	anchorUnix, err := strconv.ParseInt(form.Get("subscription_data[billing_cycle_anchor]"), 10, 64)
	anchor := time.Unix(anchorUnix, 0).UTC()
	customerId := form.Get("customer")
	if err != nil || !anchor.After(started) || anchor.Hour() != 0 || customerId == "" || form.Get("mode") != "subscription" ||
		form.Get("client_reference_id") != networkId.String() || form.Get("subscription_data[metadata][team]") != "1" ||
		form.Get("subscription_data[metadata][network_id]") != networkId.String() || form.Get("line_items[0][price]") != userPay6BasePrice ||
		form.Get("line_items[0][quantity]") != "1" || form.Has("line_items[1][price]") {
		t.Fatal("Stripe Checkout did not buy one Team base alone, with the correct network identity")
	}
	// The external invoice bills the checkout's short initial period once.
	// Further seats join the subscription when one is approved.
	firstCents := max(1, int(userPay6MonthlyCents*anchor.Sub(started)/anchor.AddDate(0, 1, 0).Sub(anchor)))
	invoices <- userPay6Invoice(networkId, customerId, started, anchor, firstCents)
	var firstGrantId server.Id
	for attempt := range 2 {
		deliverUserPay6Invoice(ctx, world, "evt_fixture_team_first", controller.StripeEventInvoiceObject{
			Id: userPay6FirstInvoice, Total: firstCents, Customer: customerId, Currency: "usd", BillingReason: "subscription_create",
		}, started)
		grantId := requireUserPay6TeamInvoiceCredit(ctx, t, networkId, customerId, started, anchor, firstCents)
		if attempt == 0 {
			firstGrantId = grantId
		} else if grantId != firstGrantId {
			t.Fatal("replaying the signed invoice replaced the active Team grant")
		}
		t.Logf("PAY-6 Team invoice delivery %d left one renewal and one active grant for %d gross cents", attempt+1, firstCents)
	}
}

// Points the API's Stripe calls at one private server, with the prices and
// return addresses its checkouts need. The answer restores them.
func installUserPay6Stripe(t testing.TB, private *httptest.Server) func() {
	t.Helper()
	popConfig := server.Config.PushSimpleResource("stripe.yml", fmt.Appendf(nil, `compute:
  product_id: prod_integration
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
checkout:
  success_url: https://billing.example/complete
  cancel_url: https://billing.example/cancel
team_prices:
  base: %s
  seats: %s
`, userPay6BasePrice, userPay6SeatPrice))
	previousBackend := stripe.GetBackend(stripe.APIBackend)
	stripe.SetBackend(stripe.APIBackend, stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL: stripe.String(private.URL), HTTPClient: private.Client(), MaxNetworkRetries: stripe.Int64(0),
	}))
	restoreOrigin, err := controller.Testing_UseLoopbackStripeOrigin(private.URL)
	if err != nil {
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		popConfig()
		t.Fatal(err)
	}
	return func() {
		restoreOrigin()
		stripe.SetBackend(stripe.APIBackend, previousBackend)
		popConfig()
	}
}

// Posts Stripe's signed invoice.paid to the public webhook route.
func deliverUserPay6Invoice(ctx context.Context, world *computeLedgerStripeFixture, eventId string, invoice controller.StripeEventInvoiceObject, created time.Time) {
	t := world.t
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"id": eventId, "object": "event", "type": "invoice.paid", "created": created.Unix(), "data": map[string]any{"object": invoice},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, world.apiOrigin()+"/pay/stripe", bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Stripe-Signature", computetest.FakeStripeSignature(server.NowUtc(), encoded, world.stripe.WebhookSecret()))
	response, err := world.apiClient().Do(request)
	if err != nil {
		t.Fatalf("deliver the signed invoice %s: %v", invoice.Id, err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("deliver the signed invoice %s: HTTP %d", invoice.Id, response.StatusCode)
	}
}

// Checks the billed window, the active transfer allowance and the revenue
// recorded for the first invoice after each signed delivery.
func requireUserPay6TeamInvoiceCredit(ctx context.Context, t testing.TB, networkId server.Id, customerId string,
	start, anchor time.Time, grossCents int) server.Id {
	t.Helper()
	paidNetwork, ok := model.GetStripeInvoiceNetworkId(ctx, userPay6FirstInvoice)
	subscription := model.GetLiveTeamSubscription(ctx, networkId)
	renewal := model.GetLastSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe)
	if !ok || paidNetwork != networkId || subscription == nil || subscription.SubscriptionId != userPay6Subscription ||
		subscription.CustomerId != customerId || !subscription.AnchorTime.Equal(anchor) || !subscription.StartTime.Equal(start) ||
		renewal == nil || renewal.TransactionId != userPay6FirstInvoice || !renewal.StartTime.Equal(start) || !renewal.EndTime.Equal(anchor) ||
		len(model.GetTeamSubscriptions(ctx, networkId)) != 1 {
		t.Fatal("the signed invoice did not leave one Team contract for the paid billing window")
	}
	var grant *model.TransferBalance
	for _, balance := range model.GetActiveTransferBalances(ctx, networkId) {
		switch balance.GrantKind {
		case model.GrantKindTeamCredit:
			t.Fatal("the unpriced transfer overage opened a Team credit line")
		case model.GrantKindTeam:
			if grant != nil {
				t.Fatal("the Team invoice left multiple active transfer grants")
			}
			grant = balance
		}
	}
	if grant == nil {
		t.Fatal("the Team invoice left no active transfer grant")
	}
	data := model.Pro().TierFor(model.NetworkTierTeam).Data
	grantEnd := anchor.Add(model.ProGrantGrace)
	if !grant.Pro || grant.StartBalanceByteCount != data || grant.NetRevenue != 0 ||
		!grant.StartTime.Equal(start) || !grant.EndTime.Equal(grantEnd) {
		t.Fatalf("the active Team grant had %d bytes, pro=%t, direct revenue=%d and window %s to %s, want %d bytes, pro=true, zero direct revenue and %s to %s",
			grant.StartBalanceByteCount, grant.Pro, grant.NetRevenue, grant.StartTime, grant.EndTime, data, start, grantEnd)
	}

	// The active balance view does not read subsidy revenue. Check the
	// grant's subsidy and the renewal's billed revenue at their ledger rows.
	var subsidy, booked model.NanoCents
	var renewalCount int
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT subsidy_net_revenue_nano_cents FROM transfer_balance
			WHERE network_id = $1 AND balance_id = $2`, networkId, grant.BalanceId).Scan(&subsidy))
		server.Raise(conn.QueryRow(ctx, `
			SELECT COUNT(*), COALESCE(SUM(net_revenue_nano_cents), 0)::bigint FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2 AND market = $3 AND transaction_id = $4`,
			networkId, model.SubscriptionTypeTeam, model.SubscriptionMarketStripe, userPay6FirstInvoice).Scan(&renewalCount, &booked))
	})
	// A cent is 10 million of the ledger's units. Team keeps 70% of the
	// single base line after the same fees used for a paid subscription.
	wantRevenue := model.NanoCents(grossCents) * 7_000_000
	if renewalCount != 1 || booked != wantRevenue || subsidy != wantRevenue {
		t.Fatalf("the Team invoice recorded %d renewal rows, billed net %d and grant subsidy %d, want one renewal and %d in each revenue field",
			renewalCount, booked, subsidy, wantRevenue)
	}
	return grant.BalanceId
}

// Uses FakeStripe for customer creation and script answers for only the new
// recurring routes. Every request ends within two private HTTP listeners.
func startUserPay6TeamStripe(world *computeLedgerStripeFixture, networkId server.Id, checkout chan<- url.Values, invoices chan map[string]any) *httptest.Server {
	mux := http.NewServeMux()
	proxy := httputil.NewSingleHostReverseProxy(world.route.fake)
	proxy.Transport = world.route.local
	mux.Handle("POST /v1/customers", proxy)
	write := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	for _, route := range []string{"GET /v1/checkout/sessions", "GET /v1/subscriptions", "GET /v1/subscriptions/search"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, _ *http.Request) {
			write(w, map[string]any{"object": "list", "data": []any{}, "has_more": false})
		})
	}
	serveUserPay6Prices(mux)
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid fixture Checkout form", http.StatusBadRequest)
			return
		}
		select {
		case checkout <- r.PostForm:
		default:
			http.Error(w, "the fixture has one Checkout", http.StatusConflict)
			return
		}
		write(w, map[string]any{
			"id": userPay6StripeSession, "object": "checkout.session", "status": "open", "mode": "subscription", "ui_mode": "hosted",
			"url": "https://checkout.stripe.example/c/" + userPay6StripeSession, "metadata": map[string]string{"team": "1"},
			"client_reference_id": networkId.String(),
		})
	})
	mux.HandleFunc("GET /v1/invoices/"+userPay6FirstInvoice, func(w http.ResponseWriter, r *http.Request) {
		select {
		case invoice := <-invoices:
			invoices <- invoice
			write(w, invoice)
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("GET /v1/subscriptions/"+userPay6Subscription, func(w http.ResponseWriter, _ *http.Request) {
		write(w, map[string]any{
			"id": userPay6Subscription, "object": "subscription", "status": "active",
			"metadata": map[string]string{"network_id": networkId.String(), "team": "1"},
		})
	})
	return httptest.NewServer(mux)
}

// Supplies the provider's expanded short initial invoice, with a single base
// line for all included members. The event uses this fixture charge amount.
func userPay6Invoice(networkId server.Id, customerId string, start, end time.Time, cents int) map[string]any {
	return map[string]any{
		"id": userPay6FirstInvoice, "object": "invoice", "status": "paid", "billing_reason": "subscription_create",
		"paid": true, "currency": "usd", "amount_paid": cents, "total": cents, "created": start.Unix(),
		"customer": map[string]any{"id": customerId, "object": "customer"},
		"subscription": map[string]any{
			"id": userPay6Subscription, "object": "subscription", "status": "active", "customer": customerId,
			"metadata": map[string]string{"network_id": networkId.String(), "team": "1"},
		},
		"lines": map[string]any{"object": "list", "data": []map[string]any{{
			"id": "il_fixture_team_base", "type": "subscription", "subscription": userPay6Subscription, "amount": cents,
			"currency": "usd", "price": map[string]string{"id": userPay6BasePrice},
			"period": map[string]int64{"start": start.Unix(), "end": end.Unix()},
		}}},
	}
}
