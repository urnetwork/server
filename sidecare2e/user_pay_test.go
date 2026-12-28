//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

const userPayPackCredits = 25

// What Dana buys by card in PAY-1, in the $5 steps credits are sold in.
const userPay1CardCredits = 10

// What Dana buys with an invoice in Monero in PAY-1.
const userPay1CoinCredits = 5

// The store legs buy Compute Mini (DESIGN-SECOND-PASS entry 23, §48.5; PAY-1 as the entry changes it, whose whole new
// text is the integration test developer's): each period is a subscription lot of its 5 compute credits on this
// stack, whose catalog prices no cpu-1, so the mail enclave's month fails closed to none.
const userPayStoreTierCredits = 5

// PAY-1's enclave: 5.184 credits a month reserved, of which it runs two minutes.
const (
	userPay1RoomHourly = 7_200_000
	userPay1RoomMonth  = 720 * userPay1RoomHourly
	userPay1RoomDebit  = userPayRoomSeconds * userPay1RoomHourly / 3600
	// what Dana redeems just before the chargeback, which ends it unspent
	userPay1Promotion = 3 * computeLedgerCredit
)

const (
	userPayAppleReportPath = "/subscription/verify-apple-transaction"
	userPayPlayReportPath  = "/subscription/verify-play-purchase"
)

// Compare the ordinary and reserved rooms across a funded restart.
func TestE2eUserPay3(t *testing.T) {
	closing := newPayStripeClose(t, "PAY-3")
	runUserPayEnclaveKeeper(t, func(ctx context.Context, world *computeLedgerStripeFixture, buyer *WorldNetwork, credited int64, kindSpent map[computemodel.ComputeChargeKind]int64) {
		closing.finishPayWallet(ctx, world.t, buyer, credited, kindSpent)
	})
}

// The stock front doors PAY-1 is driven through, set where the build has the
// stock ur beside the test (user_pay1_laptop_test.go).
var newUserPay1Front func(t *testing.T) *userPay1Front

// How one of PAY-1's two fronts makes its world and opens its doors.
type userPay1Front struct {
	newWorld func(testing.TB) *computeLedgerWorld
	stores   *computetest.FakeStoresSettings
	open     func(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam) userPay1Doors
}

// Dana's laptop in PAY-1.
type userPay1Doors interface {
	// Buys credits by card in the desktop app and pays the page it opens.
	payByCard(ctx context.Context, credits int64) (intentId string, err error)
	// Asks the desktop app, then ur, for an invoice in Monero: the one both show.
	coinInvoice(ctx context.Context, credits int64) *sidecar.ComputeInvoice
	// Reads the balance, the spend, the charges and the months' statements in the
	// app, ur, MCP and the Bot, against dana's own device.
	checkWhereItWent(ctx context.Context, dana *sidecar.ComputeClient, months []string)
	// The laptop's own device in the Team.
	deviceId() sidecar.Id
	close()
}

// PAY-1's hosted ledger scenario. All three stores credit Dana's Team through
// their real API mounts, and an invoice in Monero does. Dana and Cleo read the
// resulting ledger as their own enrolled devices after the test meters three kinds of work, and Dana reads it
// again on the laptop's app, terminal, MCP client and Bot.
func TestE2eUserPay1(t *testing.T) {
	qualification := readUserPay1Qualification(t)
	closing := newPayStripeClose(t, "PAY-1")
	newWorld, stores := newComputeLedgerWorld, computetest.DefaultFakeStoresSettings()
	var front *userPay1Front
	if newUserPay1Front != nil {
		front = newUserPay1Front(t)
	}
	if front != nil {
		newWorld, stores = front.newWorld, front.stores
	} else if qualification != nil {
		t.Fatal("PAY-1's schedule row needs the stock ur beside the test: build it with sidecar_native_s5")
	}
	var payByCoin func(context.Context, *computeLedgerStripeFixture, *sidecar.ComputeClient, *sidecar.ComputeClient, func() *sidecar.ComputeInvoice)
	var coinAmount int64
	if newUserPay1Coin != nil {
		payByCoin, coinAmount = newUserPay1Coin(t), userPay1CoinCredits*computeLedgerCredit
	} else if qualification != nil {
		t.Fatal("PAY-1's schedule row pays an invoice in Monero: build it with sidecar_testhooks")
	}
	childOutput, ranChild := runComputeLedgerStripeWithStores(t, nil, newWorld, sidecar.RealClock{}, stores, func(ctx context.Context, world *computeLedgerStripeFixture) {
		if qualification != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				qualification.storeFaults.Add(1)
			})
		}
		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-pay"
		settings.OwnerDeviceCount = 1
		settings.OwnerDeviceSettings = world.configureStripeBuyer
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		danaDevice := team.Owner.Devices()[0]
		cleo, err := world.NewPerson(ctx, "cleo-pay")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, danaDevice, cleo.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, cleo, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, danaDevice, member); err != nil {
			t.Fatal(err)
		}
		devices, err := team.AddMemberDevices(ctx, member, invite, 1)
		if err != nil {
			t.Fatal(err)
		}
		cleoDevice := devices[0]
		const danaName, cleoName = "dana-browser", "cleo-laptop"
		danaId := danaDevice.Sidecar().Identity().SidecarId
		cleoId := cleoDevice.Sidecar().Identity().SidecarId
		deviceNames := map[sidecar.Id]string{
			danaId: danaName, cleoId: cleoName,
		}
		names, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ConfigNameTable{
			Names: []*protocol.ConfigName{
				{SidecarId: danaId.Bytes(), Name: danaName},
				{SidecarId: cleoId.Bytes(), Name: cleoName},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		writer := danaDevice.Follower().Client().ConfirmedWriter()
		if writer == nil {
			t.Fatal("Dana's device cannot save the Team's names")
		}
		pin, err := writer.SaveHead(ctx, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
			return head.WithFile(sidecar.ConfigHeadNamesPath, names)
		})
		if err != nil || pin == nil {
			t.Fatalf("save the signed device names: %v", err)
		}
		if err := team.Sync(ctx, pin.GetVersion()); err != nil {
			t.Fatal(err)
		}
		world.awaitApiProjection(ctx, cleoDevice)
		world.awaitApiProjection(ctx, danaDevice)
		networkId := sidecar.Id(team.NetworkId)
		dana, cleoClient := world.client(danaDevice), world.client(cleoDevice)
		checkStatementNames := func(checkpoint string) {
			qualification.checkStatementNames(ctx, world, checkpoint, cleoDevice, pin, names, dana)
		}
		computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: networkId})

		beforeTeamTransfer := model.GetTransferBalanceSummary(ctx, team.NetworkId)
		beforeCleoTransfer := model.GetTransferBalanceSummary(ctx, cleo.PersonalNetworkId)
		beforeCleoCompute, err := computemodel.ComputeAccountGet(world.env, ctx, cleo.PersonalNetworkId)
		if err != nil {
			t.Fatal(err)
		}
		productId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
		storeSettings := computetest.DefaultFakeStoresSettings()
		app, play := storeSettings.AppStore, storeSettings.Play
		defer handlers.Testing_InstallAppleComputeVerifier(world.markets.AppStore.RootCertificate(), app.BundleId, app.AppAppleId, app.Environment, productId)()
		defer controller.Testing_UseComputePlayFixture(t, world.markets.Play.Url(), world.markets.Play.TokenInfoUrl(), play.PackageName, world.markets.Play.AccessToken())()
		defer server.Vault.PushSimpleResource("google.yml", fmt.Appendf(nil,
			"webhook:\n  publisher_email: %q\n  audience: %q\n", play.PublisherEmail, play.Audience))()
		markets := []sidecar.ComputeMarket{sidecar.ComputeMarketStripe, sidecar.ComputeMarketAppStore, sidecar.ComputeMarketGooglePlay}
		for _, market := range markets {
			packs, err := dana.Packs(market)
			if err != nil {
				t.Fatalf("packs in market %d: %v", market, err)
			}
			if market == sidecar.ComputeMarketStripe && !slices.ContainsFunc(packs, func(pack *sidecar.ComputePack) bool {
				return pack.Market == market && !pack.Monthly && pack.Credits == userPay1CardCredits && pack.ProductId == ""
			}) {
				t.Fatalf("Stripe did not offer its %d-credit pack", userPay1CardCredits)
			}
			if !slices.ContainsFunc(packs, func(pack *sidecar.ComputePack) bool {
				return pack.Market == market && pack.Monthly && pack.Tier == sidecar.ComputeTierMini && pack.ProductId == productId
			}) {
				t.Fatalf("market %d did not offer Compute Mini", market)
			}
			// a phone's store sells the plan, never credits
			if market != sidecar.ComputeMarketStripe && slices.ContainsFunc(packs, func(pack *sidecar.ComputePack) bool {
				return !pack.Monthly || pack.Tier == 0
			}) {
				t.Fatalf("market %d offered credits: %+v", market, packs)
			}
		}
		const packAmount = userPay1CardCredits * computeLedgerCredit
		const storeAmount = userPayStoreTierCredits * computeLedgerCredit
		pay := func() (string, error) {
			return world.pay(ctx, dana, &sidecar.ComputeCheckoutArgs{Credits: userPay1CardCredits}, "integration-card")
		}
		var laptop userPay1Doors
		if front != nil {
			laptop = front.open(ctx, world, team)
			defer laptop.close()
			pay = func() (string, error) { return laptop.payByCard(ctx, userPay1CardCredits) }
		}
		intentId, stripeLot := world.purchaseThrough(ctx, dana, userPay1CardCredits, pay)
		world.checkCharge(intentId, packAmount, 0)
		if payByCoin != nil {
			payByCoin(ctx, world, dana, cleoClient, func() *sidecar.ComputeInvoice {
				if laptop != nil {
					return laptop.coinInvoice(ctx, userPay1CoinCredits)
				}
				invoice, err := dana.Invoice(ctx, userPay1CoinCredits, "xmr")
				if err != nil {
					t.Fatalf("Dana's invoice in Monero: %v", err)
				}
				return invoice
			})
		}
		buyUserPayStorePacks(ctx, world, team, cleo, productId)
		afterCleoCompute, err := computemodel.ComputeAccountGet(world.env, ctx, cleo.PersonalNetworkId)
		if err != nil || !reflect.DeepEqual(beforeCleoCompute, afterCleoCompute) {
			t.Fatalf("purchases changed the separate network's compute account: before %+v, after %+v, %v", beforeCleoCompute, afterCleoCompute, err)
		}
		balance, err := dana.Balance(ctx)
		if err != nil || balance == nil || balance.AvailableNanoUsd != packAmount+coinAmount+2*storeAmount || balance.HeldNanoUsd != 0 {
			t.Fatalf("balance after the purchases: %+v, %v", balance, err)
		}
		checkStatementNames(userPay1AfterPurchases)

		const danaInference = 2 * computeLedgerCredit
		const cleoInference = 3 * computeLedgerCredit
		const cleoSearch = 12_000_000
		const danaEgress = 4 * computeLedgerCredit
		danaCall := world.settleInference(ctx, danaDevice, danaInference)
		cleoCall := world.settleInference(ctx, cleoDevice, cleoInference)
		searchId := settleUserPaySearch(ctx, world, cleoDevice, cleoSearch)
		roomId := runUserPay1Room(ctx, world, danaDevice, dana)
		egressId := settleUserPayMidnightEgress(ctx, world, danaDevice, danaEgress)
		world.book(ctx, networkId, 5)
		world.book(ctx, networkId, 0)

		const total = danaInference + cleoInference + cleoSearch + danaEgress + userPay1RoomDebit
		balance, err = dana.Balance(ctx)
		if err != nil || balance == nil || balance.BalanceNanoUsd != packAmount+coinAmount+2*storeAmount-total ||
			balance.AvailableNanoUsd != balance.BalanceNanoUsd || balance.HeldNanoUsd != 0 || balance.PromoNanoUsd != 0 {
			t.Fatalf("balance after the five charges: %+v, %v", balance, err)
		}
		inferenceUnits := sidecar.ComputeUnits{InputTokens: 100, OutputTokens: 20}
		want := map[sidecar.Id]userPayCharge{
			danaCall.OpKey: {sidecar.ComputeChargeKindInference, danaDevice.MemberId, danaInference, inferenceUnits},
			cleoCall.OpKey: {sidecar.ComputeChargeKindInference, cleoDevice.MemberId, cleoInference, inferenceUnits},
			searchId:       {sidecar.ComputeChargeKindWebSearch, cleoDevice.MemberId, cleoSearch, sidecar.ComputeUnits{Searches: 1}},
			roomId:         {sidecar.ComputeChargeKindEnclaveRun, danaDevice.MemberId, userPay1RoomDebit, sidecar.ComputeUnits{Seconds: userPayRoomSeconds}},
			egressId:       {sidecar.ComputeChargeKindEnclaveHostEgress, danaDevice.MemberId, danaEgress, sidecar.ComputeUnits{EgressBytes: userPayEgressBytes}},
		}
		charges := readUserPaySpend(ctx, t, dana, want)
		readUserPaySpend(ctx, t, cleoClient, map[sidecar.Id]userPayCharge{
			cleoCall.OpKey: want[cleoCall.OpKey], searchId: want[searchId],
		})
		checkUserPayStatements(ctx, world, dana, charges, deviceNames, stripeLot.CreateTime, packAmount, coinAmount, storeAmount, balance.BalanceNanoUsd)
		checkUserPayMemberStatement(ctx, world, cleoClient, cleoDevice.MemberId, 2)
		if laptop != nil {
			months := []string{stripeLot.CreateTime.UTC().Format("2006-01")}
			if month := world.clock.Now().UTC().Format("2006-01"); month != months[0] {
				months = append(months, month)
			}
			laptop.checkWhereItWent(ctx, dana, months)
		}
		checkStatementNames(userPay1AfterStatement)
		checkUserPayChargeback(ctx, world, danaDevice, dana, intentId, stripeLot, balance.BalanceNanoUsd-packAmount)
		checkStatementNames(userPay1AfterChargeback)
		// she pays in the App Store for the account she closed, which only Apple can give back: support hears of it once
		if err := closing.Surprises().Expect("a store charged for an account that is closed, which support takes up with the store",
			sidecartest.CaseSurpriseError, `store purchase \d+ is paid and no live network can be credited \(destination_deleted\); recorded for support`, 1, 1); err != nil {
			t.Fatal(err)
		}
		checkUserPayClosedPurchase(ctx, world, team, dana, productId)
		if before, after := userPayTransferLots(beforeTeamTransfer), userPayTransferLots(model.GetTransferBalanceSummary(ctx, team.NetworkId)); !maps.Equal(before, after) {
			t.Fatalf("Team transfer balances changed from %v to %v", before, after)
		}
		if after := model.GetTransferBalanceSummary(ctx, cleo.PersonalNetworkId); !reflect.DeepEqual(beforeCleoTransfer, after) {
			t.Fatalf("separate network's transfer balance changed from %+v to %+v", beforeCleoTransfer, after)
		}
		if qualification != nil {
			qualification.completed = true
		}

		// The chargeback took the card's lot with it and let the promotion lapse. Closing the account refunds only what
		// a card paid, so what the plans and the coin left stays on it, spent by nobody.
		note := closing.tierNote(ctx, t, team.WorldNetwork)
		others := map[sidecar.Id]string{cleoId: cleoName}
		statements := []string{"repo_create(directory)", "member_admit", "sidecar_admit", "repo_create", "repo_grant"}
		if laptop != nil {
			others[laptop.deviceId()] = "terminal"
			statements = slices.Insert(statements, 3, "sidecar_admit", "repo_create(agents)", "repo_create(agent)")
		}
		closing.expectWallets(ctx, t, &payWallet{
			network: team.WorldNetwork, credited: coinAmount + 2*storeAmount + userPay1Promotion, givenBack: userPay1Promotion,
			kindSpent: map[computemodel.ComputeChargeKind]int64{
				computemodel.ComputeChargeKindInference: danaInference + cleoInference, computemodel.ComputeChargeKindWebSearch: cleoSearch,
				computemodel.ComputeChargeKindEnclaveRun: userPay1RoomDebit, computemodel.ComputeChargeKindEnclaveHostEgress: danaEgress,
			},
			files: []*caseRepoFile{note}, statements: statements, others: others, says: []string{string(sidecar.ComputeAccountStateClosed)},
		})
		closing.finish(ctx, t)
	})
	qualification.report(t, childOutput, ranChild)
}

// The transfer balances of a network with the bytes each began with, which compute's money never moves. The Team's stock
// laptop reaches its other devices through the relay whenever it likes, so what is drawn on them or held open is the
// close's to hold to its cause.
func userPayTransferLots(summary *model.TransferBalanceSummary) map[server.Id]model.ByteCount {
	lots := map[server.Id]model.ByteCount{}
	for _, balance := range summary.ActiveTransferBalances {
		lots[balance.BalanceId] = balance.StartBalanceByteCount
	}
	return lots
}

// The enrolled Owner spends campaign credit before purchasing and refunding paid credit.
func TestE2eUserPay2(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newPayStripeClose(t, "PAY-2")
	defer publishUserPaySearchTerms()()
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserPayCampaign(ctx, run, world, closing)
		closing.finish(ctx, world.t)
	})
	run.qualify(t, childOutput, ranChild)
}

func buyUserPayStorePacks(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam, cleo *WorldPerson, productId string) {
	world.t.Helper()
	appleReport := newUserPayAppleReport(world, team.NetworkId, productId)
	play := world.markets.Play
	purchaseToken, err := play.Subscribe(&computetest.FakePlayPurchase{
		ProductId: productId, BasePlanId: "monthly", ObfuscatedAccountId: team.NetworkId.String(),
	})
	if err != nil {
		world.t.Fatal(err)
	}
	reportWithSdk := newUserPaySdkReporter(ctx, world, team.Owner.Root)
	for _, paid := range []*userPayStorePeriod{
		newUserPayApplePeriod(world, "SUBSCRIBED/INITIAL_BUY", appleReport),
		newUserPayPlayPeriod(world, computetest.FakePlaySubscriptionPurchased, productId, purchaseToken),
	} {
		creditUserPayStorePeriod(ctx, world, team, cleo, paid, reportWithSdk)
	}
	if consumed := play.ConsumeCount(); consumed != 0 {
		world.t.Fatalf("Play recorded %d consumes for a subscription", consumed)
	}
}

// One paid period of a store's plan: the proof the app reports, and the store's own notice of it.
type userPayStorePeriod struct {
	path, noticePath, noticeType string
	market, finalize             string
	report                       any
	notices                      *computetest.FakeStoreNotifications
}

// A period that Apple sold: the app's report of it, and the notice the App Store sends of it.
func newUserPayApplePeriod(world *computeLedgerStripeFixture, noticeType string, report *controller.VerifyAppleTransactionArgs) *userPayStorePeriod {
	return &userPayStorePeriod{path: userPayAppleReportPath, noticePath: "/apple/notification", noticeType: noticeType, market: "app_store",
		finalize: sdk.SidecarComputeFinalizeFinish, report: report, notices: world.markets.AppStore.Notifications()}
}

// A period that Google sold: the app's report of it, and the notice Play sends of it.
func newUserPayPlayPeriod(world *computeLedgerStripeFixture, noticeType int, productId string, purchaseToken string) *userPayStorePeriod {
	return &userPayStorePeriod{path: userPayPlayReportPath, noticePath: "/pay/play", noticeType: fmt.Sprintf("subscriptionNotification.%d", noticeType),
		market: "google_play", finalize: sdk.SidecarComputeFinalizeAcknowledge, notices: world.markets.Play.Notifications(),
		report: &controller.VerifyPlayPurchaseArgs{PackageName: computetest.DefaultFakeStoresSettings().Play.PackageName, ProductId: productId, PurchaseToken: purchaseToken}}
}

// Credits one paid period to the Team: another network's report of it is refused, the app's report and the store's notice
// race at the ledger's fence, and both come again.
func creditUserPayStorePeriod(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam, cleo *WorldPerson, paid *userPayStorePeriod,
	reportWithSdk func(any, string, string)) {
	world.t.Helper()
	notice := paid.notices.Last(paid.noticeType)
	if notice == nil {
		world.t.Fatalf("the store did not emit %s", paid.noticeType)
	}
	paid.notices.SetEndpoint(world.apiOrigin()+paid.noticePath, world.apiClient())
	report := func(ctx context.Context, bearer string) (string, error) {
		return postUserPayStoreReport(ctx, world, paid.path, bearer, paid.report)
	}
	notify := func(ctx context.Context) error {
		status, err := paid.notices.Deliver(ctx, notice.Id)
		if err == nil && status != http.StatusOK {
			err = fmt.Errorf("%s returned HTTP %d", paid.noticePath, status)
		}
		return err
	}
	if status, err := report(ctx, cleo.PersonalRoot); err != nil || status != controller.VerifyPurchaseStatusWrongNetwork {
		world.t.Fatalf("%s report from another network: %q, %v", paid.noticeType, status, err)
	}
	raceCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	var group sync.WaitGroup
	var status string
	var reportErr, noticeErr error
	raceErr := waitForUserPayCreditRace(raceCtx, world.env, team.NetworkId, func() {
		group.Go(func() { status, reportErr = report(raceCtx, team.Owner.Root) })
		group.Go(func() { noticeErr = notify(raceCtx) })
	})
	if raceErr != nil {
		cancel()
	}
	group.Wait()
	cancel()
	if raceErr != nil || reportErr != nil || noticeErr != nil ||
		(status != controller.VerifyPurchaseStatusCredited && status != controller.VerifyPurchaseStatusAlreadyCredited) {
		world.t.Fatalf("%s race: credit fence %v, report %q (%v), notification %v", paid.noticeType, raceErr, status, reportErr, noticeErr)
	}
	if err := notify(ctx); err != nil {
		world.t.Fatalf("%s replay: %v", paid.noticeType, err)
	}
	reportWithSdk(paid.report, paid.market, paid.finalize)
}

// The app's SDK reaches only the two report routes on the already-mounted API.
// Its retry should finalize the local proof after the server's terminal answer.
func newUserPaySdkReporter(ctx context.Context, world *computeLedgerStripeFixture, bearer string) func(any, string, string) {
	world.t.Helper()
	origin, err := url.Parse(world.apiOrigin())
	if err != nil {
		world.t.Fatal(err)
	}
	transport := world.t3.Api().Transport()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != userPayAppleReportPath && r.URL.Path != userPayPlayReportPath) {
			http.NotFound(w, r)
			return
		}
		request := r.Clone(r.Context())
		request.RequestURI = ""
		request.URL.Scheme, request.URL.Host = origin.Scheme, origin.Host
		response, err := transport.RoundTrip(request)
		if err != nil {
			http.Error(w, "the mounted store report failed", http.StatusBadGateway)
			return
		}
		defer response.Body.Close()
		for name, values := range response.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(response.StatusCode)
		io.Copy(w, response.Body)
	}))
	world.t.Cleanup(endpoint.Close)
	authority := endpoint.Listener.Addr().String()
	settings := connect.DefaultClientStrategySettings()
	settings.EnableResilient = false
	settings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if address != authority {
				return nil, errors.New("the SDK may reach only the local store report API")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	strategy := connect.NewClientStrategy(ctx, settings)
	world.t.Cleanup(strategy.Close)
	api := sdk.NewApi(ctx, strategy, endpoint.URL)
	api.SetByJwt(strings.TrimPrefix(bearer, "Bearer "))
	closeSdk := func(close func(context.Context) error) {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := close(closeCtx); err != nil {
			world.t.Error(err)
		}
	}
	world.t.Cleanup(func() { closeSdk(api.CloseAndWait) })
	appSettings := sdk.DefaultSidecarSettings()
	appSettings.DaemonSocketDir = world.t.TempDir()
	device, err := sdk.NewSidecarRemote(nil, appSettings)
	if err != nil {
		world.t.Fatal(err)
	}
	world.t.Cleanup(func() { closeSdk(device.CloseAndWait) })
	return func(proof any, market string, finalize string) {
		world.t.Helper()
		encoded, err := json.Marshal(proof)
		if err != nil {
			world.t.Fatal(err)
		}
		raw, err := device.Compute().StorePurchase(api, market, string(encoded))
		if err != nil {
			world.t.Fatalf("SDK could not retry the %s purchase: %v", market, err)
		}
		var result struct {
			Market       string `json:"market"`
			Status       string `json:"status"`
			Terminal     bool   `json:"terminal"`
			Finalize     string `json:"finalize"`
			RetryAfterMs int64  `json:"retry_after_ms"`
		}
		if err := json.Unmarshal([]byte(raw), &result); err != nil || result.Market != market ||
			result.Status != controller.VerifyPurchaseStatusAlreadyCredited || !result.Terminal || result.Finalize != finalize || result.RetryAfterMs != 0 {
			world.t.Fatalf("SDK %s purchase replay: %+v, %v", market, result, err)
		}
	}
}

func newUserPayAppleReport(world *computeLedgerStripeFixture, networkId server.Id, productId string) *controller.VerifyAppleTransactionArgs {
	world.t.Helper()
	return signUserPayAppleReport(world, subscribeUserPayApple(world, networkId, productId).TransactionId)
}

// Dana's phone subscribes to the plan in the App Store, for her network.
func subscribeUserPayApple(world *computeLedgerStripeFixture, networkId server.Id, productId string) *computetest.FakeAppleTransaction {
	world.t.Helper()
	transaction, err := world.markets.AppStore.Subscribe(&computetest.FakeApplePurchase{
		ProductId: productId, SubscriptionGroupId: "urnetwork_pro", Payer: "dana-app-store", AppAccountToken: networkId.String(),
		Price: 14_990,
	})
	if err != nil {
		world.t.Fatal(err)
	}
	return transaction
}

// The app's report of one App Store transaction, as the store signed it.
func signUserPayAppleReport(world *computeLedgerStripeFixture, transactionId string) *controller.VerifyAppleTransactionArgs {
	world.t.Helper()
	signed, err := world.markets.AppStore.SignedTransaction(transactionId)
	if err != nil {
		world.t.Fatal(err)
	}
	return &controller.VerifyAppleTransactionArgs{SignedTransaction: signed}
}

func postUserPayStoreReport(ctx context.Context, world *computeLedgerStripeFixture, path string, bearer string, report any) (string, error) {
	status, body, err := world.t3.Api().Call(ctx, http.MethodPost, path, bearer, report)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("%s returned HTTP %d", path, status)
	}
	var result controller.VerifyStorePurchaseResult
	err = json.Unmarshal(body, &result)
	return result.Status, err
}

func checkUserPayChargeback(ctx context.Context, world *computeLedgerStripeFixture, device *sidecart3.T3Device, client *sidecar.ComputeClient,
	intentId string, stripeLot *sidecar.ComputeLotRow, remaining int64) {
	world.t.Helper()
	const promoAmount = userPay1Promotion
	promotion := world.promo(ctx, promoAmount)
	redeemed, err := client.Redeem(ctx, promotion.Code)
	if err != nil || redeemed == nil || redeemed.CreditNanoUsd != promoAmount {
		world.t.Fatalf("redeem the promotion before the chargeback: %+v, %v", redeemed, err)
	}
	disputeId, err := world.stripe.Dispute(intentId, "fraudulent")
	if err != nil {
		world.t.Fatal(err)
	}
	for _, event := range []string{"charge.dispute.created", "charge.dispute.funds_withdrawn"} {
		if err := world.deliverStripeObject(ctx, event, disputeId); err != nil {
			world.t.Fatal(err)
		}
	}
	balance, err := client.Balance(ctx)
	if err != nil || balance == nil || balance.State != sidecar.ComputeAccountStateSuspended ||
		balance.BalanceNanoUsd != remaining || balance.PromoNanoUsd != 0 {
		world.t.Fatalf("balance after the chargeback: %+v, %v", balance, err)
	}
	hold, err := world.holdInference(ctx, device, computeLedgerCredit)
	if err != nil || hold == nil || hold.Admitted || hold.Refusal == nil || hold.Refusal.Reason != computeledger.ComputeRefusalBalance {
		world.t.Fatalf("compute admission after suspension: %+v, %v", hold, err)
	}
	months := []string{stripeLot.CreateTime.UTC().Format("2006-01")}
	if current := world.clock.Now().UTC().Format("2006-01"); current != months[0] {
		months = append(months, current)
	}
	var reversed, lapsed bool
	for _, month := range months {
		statement, err := client.Statement(ctx, month)
		if err != nil {
			world.t.Fatal(err)
		}
		for _, lot := range statement.Lots {
			switch lot.LotId {
			case stripeLot.LotId:
				reversed = lot.ReversedTime != nil && lot.RemainingNanoUsd == 0
			case redeemed.LotId:
				lapsed = lot.LapsedNanoUsd != nil && *lot.LapsedNanoUsd == promoAmount && lot.RemainingNanoUsd == 0
			}
		}
	}
	if !reversed || !lapsed {
		world.t.Fatalf("the statement after the chargeback: Stripe lot reversed %t, promo lot lapsed %t", reversed, lapsed)
	}
}

func checkUserPayClosedPurchase(ctx context.Context, world *computeLedgerStripeFixture, team *WorldTeam, client *sidecar.ComputeClient, productId string) {
	world.t.Helper()
	// The deletion's store steps read both phones' subscriptions first. A closure they did not cover changes nothing.
	covered, err := computeledger.ComputeStoreSubscriptionsOf(world.env, ctx, world.settings, team.NetworkId)
	if err != nil || covered == nil || covered.Truncated || len(covered.AppStoreTransactionIds) != 1 || len(covered.GooglePlayPurchaseTokens) != 1 {
		world.t.Fatalf("the closing network's store subscriptions: %+v, %v", covered, err)
	}
	if _, err := computeledger.ComputeCloseNetwork(world.env, ctx, world.settings, team.NetworkId, nil); !errors.Is(err, computeledger.ErrComputeCloseStoresChanged) {
		world.t.Fatalf("a closure that checked no store subscription: %v", err)
	}
	answer, err := computeledger.ComputeCloseNetwork(world.env, ctx, world.settings, team.NetworkId, covered)
	if err != nil || answer == nil || !answer.ClosedNow {
		world.t.Fatalf("close the buyer's compute account: %+v, %v", answer, err)
	}
	before, err := client.Balance(ctx)
	if err != nil || before == nil || before.State != sidecar.ComputeAccountStateClosed {
		world.t.Fatalf("closed balance: %+v, %v", before, err)
	}
	report := newUserPayAppleReport(world, team.NetworkId, productId)
	if status, err := postUserPayStoreReport(ctx, world, userPayAppleReportPath, team.Owner.Root, report); err != nil || status != controller.VerifyPurchaseStatusInvalid {
		world.t.Fatalf("purchase for the closed network: %q, %v", status, err)
	}
	notices := world.markets.AppStore.Notifications()
	notice := notices.Last("SUBSCRIBED/INITIAL_BUY")
	if notice == nil || len(notice.DeliveryStatuses) != 0 {
		world.t.Fatal("the App Store did not notify the closed buyer's charge")
	}
	if status, err := notices.Deliver(ctx, notice.Id); err != nil || status != http.StatusOK {
		world.t.Fatalf("closed buyer's notification returned HTTP %d, %v", status, err)
	}
	after, err := client.Balance(ctx)
	if err != nil || after == nil || after.Version != before.Version || after.State != before.State || after.BalanceNanoUsd != before.BalanceNanoUsd {
		world.t.Fatalf("purchase changed the closed account: before %+v, after %+v, %v", before, after, err)
	}
}

// Waits until both requests launch starts are blocked on the network's production ledger fence. Releasing it lets them
// finish in either order.
func waitForUserPayCreditRace(ctx context.Context, env operator.Env, networkId server.Id, launch func()) error {
	db, err := env.Db()
	if err != nil {
		return err
	}
	return db.Tx(ctx, func(tx operator.DbTx) error {
		return holdUserPayFence(ctx, tx, env, networkId, 2, launch)
	}, operator.DbIsolationReadCommitted, operator.DbRetryNone)
}

func settleUserPaySearch(ctx context.Context, world *computeLedgerStripeFixture, device *sidecart3.T3Device, amount int64) sidecar.Id {
	world.t.Helper()
	identity := device.Sidecar().Identity()
	search := computeservice.NewComputeSearchLedger(world.env, world.settings)
	world.clock.AdvanceTo(world.clock.Now().Truncate(time.Minute).Add(time.Minute))
	requestId := sidecar.NewId()
	opKey, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, identity.NetworkId, requestId, 1, world.clock.Now())
	if err != nil {
		world.t.Fatal(err)
	}
	hold, err := search.Hold(ctx, &computeservice.ComputeSearchHoldRequest{
		NetworkId: identity.NetworkId, RequestId: requestId, Attempt: 1, OpKey: opKey, Minute: minute,
		SidecarId: identity.SidecarId, MemberId: &device.MemberId, CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: amount,
	})
	if err != nil || hold == nil || !hold.Admitted || hold.OpKey != opKey {
		world.t.Fatalf("search hold: %+v, %v", hold, err)
	}
	state, err := search.Settle(ctx, &computeservice.ComputeSearchSettleRequest{
		NetworkId: identity.NetworkId, OpKey: opKey,
		Outcome: &computemodel.ComputeOpOutcome{
			AmountNanoUsd: amount, CostNanoUsd: amount / 2, Units: computemodel.ComputeUnits{Searches: 1}, EndTime: minute, SettleTime: minute,
		},
	})
	if err != nil || state != computeledger.ComputeSettleSettled {
		world.t.Fatalf("search settlement: %s, %v", state, err)
	}
	return opKey
}

func settleUserPayMidnightEgress(ctx context.Context, world *computeLedgerStripeFixture, device *sidecart3.T3Device, amount int64) sidecar.Id {
	world.t.Helper()
	identity := device.Sidecar().Identity()
	enclaveId := sidecar.NewId()
	midnight := world.clock.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	opKey, start, err := computeledger.ComputeOpKeyForEgressHour(world.settings, enclaveId, 1, midnight.Add(-time.Nanosecond))
	if err != nil {
		world.t.Fatal(err)
	}
	world.clock.AdvanceTo(midnight.Add(time.Second))
	report := &computeledger.ComputeSettledWrite{
		NetworkId: identity.NetworkId, OpKey: opKey, Kind: computemodel.ComputeChargeKindEnclaveHostEgress,
		SubjectRef: enclaveId, SidecarId: identity.SidecarId, MemberId: &device.MemberId, EnclaveId: &enclaveId,
		Provider: int16(computeservice.ComputeProviderCodeReference), StartTime: start,
		Outcome: &computeledger.ComputeOutcome{
			AmountNanoUsd: amount, CostNanoUsd: amount / 2, Units: computemodel.ComputeUnits{EgressBytes: userPayEgressBytes},
			EndTime: midnight, SettleTime: world.clock.Now(),
		},
	}
	writeUserPayAcrossFailover(ctx, world, identity.NetworkId, func(ctx context.Context) (bool, error) {
		answer, err := computeledger.ComputeWriteSettled(world.env, ctx, world.settings, report)
		if err != nil {
			return false, err
		}
		if !answer.StartTime.Equal(start) || answer.Outcome == nil || answer.Outcome.AmountNanoUsd != amount {
			return false, fmt.Errorf("the charge that stands is another: %+v", answer)
		}
		return answer.Written, nil
	})
	return opKey
}

type userPayCharge struct {
	kind   sidecar.ComputeChargeKind
	member sidecar.Id
	amount int64
	units  sidecar.ComputeUnits
}

// Reads the network's charges, which have to be exactly want, and the totals and each member's part, which have to add
// up to them.
func readUserPaySpend(ctx context.Context, t testing.TB, client *sidecar.ComputeClient, want map[sidecar.Id]userPayCharge) []*sidecar.ComputeChargeViewRow {
	t.Helper()
	page, err := client.Charges(ctx, "")
	if err != nil || page == nil || len(page.Charges) != len(want) || page.NextCursor != "" {
		t.Fatalf("expected %d charges: %+v, %v", len(want), page, err)
	}
	wantTotals := map[sidecar.ComputeChargeKind]sidecar.ComputeSpendFigures{}
	wantMemberAmounts := map[sidecar.ComputeChargeKind]map[sidecar.Id]int64{}
	var total int64
	seen := map[sidecar.Id]bool{}
	for _, view := range page.Charges {
		row := view.Charge
		expected, ok := want[row.ChargeId]
		if !ok || seen[row.ChargeId] || row.Kind != expected.kind || row.MemberId == nil ||
			*row.MemberId != expected.member || row.AmountNanoUsd != expected.amount || row.Units != expected.units {
			t.Fatalf("unexpected charge: %+v", row)
		}
		seen[row.ChargeId] = true
		figures := wantTotals[row.Kind]
		figures.AmountNanoUsd += row.AmountNanoUsd
		figures.Count++
		wantTotals[row.Kind] = figures
		if wantMemberAmounts[row.Kind] == nil {
			wantMemberAmounts[row.Kind] = map[sidecar.Id]int64{}
		}
		wantMemberAmounts[row.Kind][expected.member] += row.AmountNanoUsd
		total += row.AmountNanoUsd
	}
	spend, err := client.Spend(ctx, sidecar.ComputeSpendByMember)
	if err != nil || spend == nil || len(spend.Lines) != len(wantTotals) || spend.HeldNanoUsd != 0 ||
		spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != total || spend.AllTotal.Count != int64(len(want)) {
		t.Fatalf("spend view does not reconcile with %d visible charges: %+v, %v", len(want), spend, err)
	}
	for _, line := range spend.Lines {
		expected, ok := wantTotals[line.Kind]
		if !ok || line.Service != line.Kind.Service() || line.Total == nil ||
			line.Total.AmountNanoUsd != expected.AmountNanoUsd || line.Total.Count != expected.Count || line.Total.RefundedNanoUsd != 0 {
			t.Fatalf("incorrect service totals: %+v", line)
		}
		members := wantMemberAmounts[line.Kind]
		if len(line.Rows) != len(members) {
			t.Fatalf("incorrect member count in %s spend: %d, want %d", line.Service, len(line.Rows), len(members))
		}
		for _, view := range line.Rows {
			row := view.Row
			if row.MemberId == nil || row.Total == nil {
				t.Fatalf("spend lost member attribution: %+v", row)
			}
			if amount, ok := members[*row.MemberId]; !ok || row.Total.AmountNanoUsd != amount {
				t.Fatalf("unexpected member's %s spend: %+v", line.Service, row)
			}
			delete(members, *row.MemberId)
		}
		delete(wantTotals, line.Kind)
	}
	return page.Charges
}

// Dana reserves her enclave's month and stops it two minutes in. The balance leaves the open month out, and what it
// didn't use comes back.
func runUserPay1Room(ctx context.Context, world *computeLedgerStripeFixture, device *sidecart3.T3Device, dana *sidecar.ComputeClient) sidecar.Id {
	t := world.t
	t.Helper()
	grid := world.settings.EnclaveInterval
	world.clock.AdvanceTo(world.clock.Now().UTC().Truncate(grid).Add(grid))
	before, err := dana.Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rooms := newPayEnclaves(world.computeLedgerWorld, device, userPay1RoomHourly)
	room := rooms.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, true)
	open, err := dana.BalanceView(ctx)
	if err != nil || open.AvailableNanoUsd != before.AvailableNanoUsd-userPay1RoomMonth || len(open.Reserves) != 1 ||
		open.Reserves[0].EnclaveId != room.Ref.EnclaveId || open.Reserves[0].AmountNanoUsd != userPay1RoomMonth {
		t.Fatalf("the reserved month on Dana's balance: %+v after %+v, %v", open, before, err)
	}
	return rooms.closeFirstSlot(ctx, room, userPayRoomSeconds*time.Second)
}

// A Member's statements hold their own charges, and neither the network's lots nor its reserved months.
func checkUserPayMemberStatement(ctx context.Context, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, memberId sidecar.Id, charges int64) {
	t := world.t
	t.Helper()
	page, err := client.Charges(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	months := map[string]bool{}
	for _, charge := range page.Charges {
		months[charge.Charge.StartTime.UTC().Format("2006-01")] = true
	}
	var count int64
	for month := range months {
		statement, err := client.Statement(ctx, month)
		if err != nil || len(statement.Lots) != 0 || len(statement.Reserves) != 0 {
			t.Fatalf("a Member's statement for %s: %+v, %v", month, statement, err)
		}
		for _, view := range statement.Rows {
			if view.Row.MemberId == nil || *view.Row.MemberId != memberId {
				t.Fatalf("a Member's statement shows another member's charge: %+v", view.Row)
			}
			count += view.Row.Count
		}
	}
	if count != charges {
		t.Fatalf("a Member's statements hold %d charges, want %d", count, charges)
	}
}

func checkUserPayStatements(ctx context.Context, world *computeLedgerStripeFixture, client *sidecar.ComputeClient, charges []*sidecar.ComputeChargeViewRow,
	deviceNames map[sidecar.Id]string, purchaseTime time.Time, packAmount, coinAmount, storeAmount, balance int64) {
	world.t.Helper()
	months := map[string]bool{purchaseTime.UTC().Format("2006-01"): true}
	type lineKey struct {
		kind   sidecar.ComputeChargeKind
		member sidecar.Id
		day    string
	}
	want := map[lineKey]*sidecar.ComputeChargeViewRow{}
	for _, charge := range charges {
		row := charge.Charge
		months[row.StartTime.UTC().Format("2006-01")] = true
		want[lineKey{row.Kind, *row.MemberId, row.StartTime.UTC().Format(time.DateOnly)}] = charge
	}
	seenMarkets := map[sidecar.ComputeMarket]bool{}
	var reserved []*sidecar.ComputeReserve
	var credited, remaining, spent int64
	for month := range months {
		statement, err := client.Statement(ctx, month)
		if err != nil || statement == nil || statement.Month != month {
			world.t.Fatalf("statement for %s: %+v, %v", month, statement, err)
		}
		for _, lot := range statement.Lots {
			// Stripe's pack and the invoice are purchase lots; each store's Compute Mini period is a subscription grant
			wantKind, wantAmount := sidecar.ComputeLotKindSubscription, storeAmount
			switch lot.Market {
			case sidecar.ComputeMarketStripe:
				wantKind, wantAmount = sidecar.ComputeLotKindPurchase, packAmount
			case sidecar.ComputeMarketCrypto:
				wantKind, wantAmount = sidecar.ComputeLotKindPurchase, coinAmount
			}
			if seenMarkets[lot.Market] || lot.Kind != wantKind ||
				lot.AmountNanoUsd != wantAmount || lot.RemainingNanoUsd < 0 || lot.RemainingNanoUsd > wantAmount || lot.ReversedTime != nil {
				world.t.Fatalf("unexpected lot: %+v", lot)
			}
			seenMarkets[lot.Market] = true
			credited += lot.AmountNanoUsd
			remaining += lot.RemainingNanoUsd
		}
		for _, view := range statement.Reserves {
			if view.Enclave == nil || view.Enclave.Trust != sidecar.ComputeNameUnknown {
				world.t.Fatalf("the statement named an enclave this device can't resolve: %+v", view.Enclave)
			}
			reserved = append(reserved, view.Reserve)
		}
		for _, view := range statement.Rows {
			row := view.Row
			if row.MemberId == nil {
				world.t.Fatalf("statement lost charge attribution: %+v", row)
			}
			key := lineKey{row.Kind, *row.MemberId, row.Day}
			charge, ok := want[key]
			if !ok || row.AmountNanoUsd != charge.Charge.AmountNanoUsd || row.Count != 1 || row.Units != charge.Charge.Units || row.RefundedNanoUsd != 0 {
				world.t.Fatalf("statement row does not match its charge: %+v", row)
			}
			if view.Names == nil || charge.Names == nil || !reflect.DeepEqual(view.Names, charge.Names) {
				world.t.Fatalf("statement and charge labels differ: %+v and %+v", view.Names, charge.Names)
			}
			if view.Names.Sidecar == nil || view.Names.Sidecar.Trust != sidecar.ComputeNamePlain ||
				view.Names.Sidecar.Text != deviceNames[row.SidecarId] {
				world.t.Fatalf("statement could not resolve the signed name %q: %+v", deviceNames[row.SidecarId], view.Names.Sidecar)
			}
			if row.Kind == sidecar.ComputeChargeKindEnclaveHostEgress &&
				(view.Names.Enclave == nil || view.Names.Enclave.Trust != sidecar.ComputeNameUnknown ||
					charge.Charge.StartTime.UTC().Day() == charge.Charge.SettleTime.UTC().Day()) {
				world.t.Fatalf("the unregistered enclave's midnight charge has unexpected labels or dates: %+v", view)
			}
			delete(want, key)
			spent += row.AmountNanoUsd
		}
	}
	if len(reserved) != 1 || reserved[0].Open || reserved[0].AmountNanoUsd != userPay1RoomMonth || reserved[0].DrawnNanoUsd != userPay1RoomDebit ||
		reserved[0].ReturnedNanoUsd != userPay1RoomMonth-userPay1RoomDebit || reserved[0].LeftNanoUsd != 0 {
		world.t.Fatalf("the statements' reserved months: %+v", reserved)
	}
	wantMarkets := 3
	if 0 < coinAmount {
		wantMarkets = 4
	}
	if len(seenMarkets) != wantMarkets || seenMarkets[sidecar.ComputeMarketCrypto] != (0 < coinAmount) || !seenMarkets[sidecar.ComputeMarketStripe] || !seenMarkets[sidecar.ComputeMarketAppStore] ||
		!seenMarkets[sidecar.ComputeMarketGooglePlay] || len(want) != 0 || credited-spent != remaining || remaining != balance {
		world.t.Fatalf("statements did not reconcile: markets %v, unwritten charges %d, credited %d, spent %d, remaining %d, balance %d",
			seenMarkets, len(want), credited, spent, remaining, balance)
	}
}
