//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-30: the one date a network's free credit lapses at, moved by a clock of the case's own.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
)

// TIER-30's world: the storage world, the stores and Stripe, all moved by one test clock, and the mail it owes.
type tierExpiryWorld struct {
	*tierReserveWorld
	market      *computeLedgerStripeFixture
	marketClock *tierReserveJobClock
	mailbox     *pay3BillingMailbox
	mail        *session.ClientSession
}

// Moves the ledger's and the markets' clocks to at.
func (self *tierExpiryWorld) moveTo(at time.Time) {
	self.clock.AdvanceTo(at)
	if offset := time.Until(self.clock.Now()); time.Duration(self.marketClock.offset.Load()) < offset {
		self.marketClock.offset.Store(int64(offset))
	}
}

// Buys credits by card on buyer's device: the statement shows the one lot, whole but for what the network owed for its
// storage since it last held credit.
func (self *tierExpiryWorld) purchase(ctx context.Context, buyer *sidecar.ComputeClient, credits int64) {
	self.t.Helper()
	owed := max(0, -readTierReserveBalance(ctx, self.t, buyer).BalanceNanoUsd)
	if _, err := self.market.pay(ctx, buyer, &sidecar.ComputeCheckoutArgs{Credits: credits}, "integration-card"); err != nil {
		self.t.Fatalf("buy %d credits: %v", credits, err)
	}
	paidAt := self.clock.Now()
	statement, err := buyer.Statement(ctx, paidAt.UTC().Format("2006-01"))
	if err != nil {
		self.t.Fatalf("the purchase's statement: %v", err)
	}
	lots := []sidecar.ComputeLotRow{}
	for _, lot := range statement.Lots {
		if lot.CreateTime.Equal(paidAt) {
			lots = append(lots, *lot)
		}
	}
	if len(lots) != 1 || lots[0].Market != sidecar.ComputeMarketStripe || lots[0].AmountNanoUsd != credits*computeLedgerCredit || lots[0].RemainingNanoUsd != lots[0].AmountNanoUsd-owed {
		self.t.Fatalf("the statement of %s lists %+v among %d lots, want %d credits less the %d nano-USD owed", paidAt, lots, len(statement.Lots), credits, owed)
	}
}

// A person whose network may spend credits, on no plan but the one the case sells it.
func (self *tierExpiryWorld) join(ctx context.Context, name string, device func(string, *sidecar.SidecarSettings)) *WorldNetwork {
	self.t.Helper()
	network := self.addNetwork(ctx, name, 1, func(name string, settings *sidecar.SidecarSettings) {
		if device != nil {
			device(name, settings)
		}
		self.market.configureStripeBuyer(name, settings)
	})
	computeledger.RegisterComputeSpendableService("tier-30-"+name, computeLedgerStripeBuyer{networkId: sidecar.Id(network.NetworkId)})
	return network
}

// Ends the plan the world starts every network on, so a store or Stripe can sell it one.
func (self *tierExpiryWorld) endFixturePlan(ctx context.Context, networkId server.Id) {
	self.t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM compute_tier WHERE network_id = $1 AND market_ref = $2`, networkId, "fixture-plan-"+networkId.String()))
		if tag.RowsAffected() != 1 {
			self.t.Fatalf("the world put %d fixture plans on the network, want one", tag.RowsAffected())
		}
	})
}

// Runs the daily expiry job twice, as a redelivered task would, and answers the mail it owed, by recipient.
func (self *tierExpiryWorld) runExpiry(ctx context.Context) map[string]pay3BillingMail {
	self.t.Helper()
	for range 2 {
		self.runLedgerJob(ctx, work.ComputeJobCreditExpiry, nil)
	}
	mail := map[string]pay3BillingMail{}
	for _, message := range self.deliverMail() {
		if message.kind != computeledger.ComputeNoticeCreditExpiring {
			continue
		}
		if _, repeated := mail[message.recipient]; repeated {
			self.t.Fatalf("%s got the expiry notice twice: %+v", message.recipient, message)
		}
		mail[message.recipient] = message
	}
	return mail
}

// Sends the account mail that waits, and answers it.
func (self *tierExpiryWorld) deliverMail() []pay3BillingMail {
	self.t.Helper()
	start := len(self.mailbox.messages)
	result, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, self.mail)
	sent := self.mailbox.messages[start:]
	if err != nil || result == nil || result.SentCount != len(sent) || result.RetryCount != 0 || result.AbandonCount != 0 || result.More {
		self.t.Fatalf("deliver the mail owed: %+v, %v, %d sent", result, err, len(sent))
	}
	return slices.Clone(sent)
}

// The notices of the day went to recipients alone, naming the network and the day its credit expires.
func (self *tierExpiryWorld) requireNotices(ctx context.Context, day string, want map[string]time.Time) {
	self.t.Helper()
	mail := self.runExpiry(ctx)
	if len(mail) != len(want) {
		self.t.Fatalf("%s: the expiry job mailed %+v, want %d notices", day, mail, len(want))
	}
	for recipient, expire := range want {
		message, sent := mail[recipient]
		words := strings.Join(strings.Fields(message.body), " ")
		date := expire.UTC().Format("January 2, 2006")
		if !sent || !strings.HasPrefix(message.subject, "Compute credit on ") || !strings.HasSuffix(message.subject, " expires on "+date) ||
			!strings.Contains(words, date) || !strings.Contains(words, "Credits last a year from the last time you add any") {
			self.t.Fatalf("%s: the notice for %s is %+v, want one naming %s", day, recipient, message, date)
		}
	}
}

// Every reader sees the one date.
func (self *tierExpiryWorld) requireExpires(what string, want time.Time, balances ...*sidecar.ComputeBalance) {
	self.t.Helper()
	for _, balance := range balances {
		if balance.CreditExpireTime == nil || !balance.CreditExpireTime.Equal(want) {
			self.t.Fatalf("%s: the credits expire %v, want %v", what, balance.CreditExpireTime, want)
		}
	}
}

// The date a credit added now moves a balance to.
func (self *tierExpiryWorld) yearOn() time.Time {
	return self.clock.Now().UTC().AddDate(1, 0, 0)
}

// What of the network's lots has lapsed and what is left in them.
func (self *tierExpiryWorld) lots(ctx context.Context, networkId server.Id) (lapsed int64, remaining int64) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(SUM(lapsed_nano_usd), 0), COALESCE(SUM(remaining_nano_usd), 0) FROM compute_lot WHERE network_id = $1`,
			networkId).Scan(&lapsed, &remaining))
	})
	return
}

// Pays a plan's checkout and delivers what Stripe sends for it, each twice.
func (self *tierExpiryWorld) takeStripePlan(ctx context.Context, client *sidecar.ComputeClient, tier string) {
	self.t.Helper()
	checkout, err := client.Subscribe(ctx, tier)
	if err != nil {
		self.t.Fatalf("take Compute %s: %v", tier, err)
	}
	sessionId, ok := strings.CutPrefix(checkout.Url, self.market.checkoutUrlBase)
	if !ok || sessionId == "" {
		self.t.Fatalf("Compute %s opened %q, not URnetwork's own checkout", tier, checkout.Url)
	}
	if _, err := self.market.stripe.CompleteCheckout(sessionId, &computetest.FakeStripeCard{Label: "lee-card"}); err != nil {
		self.t.Fatalf("pay for Compute %s: %v", tier, err)
	}
	deliverComputeStripeEvent(self.t, ctx, self.market.stripe, "checkout.session.completed")
	deliverComputeStripeEvent(self.t, ctx, self.market.stripe, "invoice.paid")
}

// Buys usd of credits in USDC from the app: the invoice's exact payment, whose webhook comes twice.
func (self *tierExpiryWorld) payCrypto(ctx context.Context, app *sdk.Sidecar, usd int64) {
	self.t.Helper()
	answer, err := app.Compute().BuyCredits(usd, "crypto:usdc_solana")
	invoice := &sidecar.ComputeInvoice{}
	if err != nil || json.Unmarshal([]byte(answer), invoice) != nil || invoice.Quantity*5 != usd || invoice.Address == "" || invoice.Memo == "" {
		self.t.Fatalf("the crypto invoice is %s, %v", answer, err)
	}
	uri, err := url.Parse(invoice.Uri)
	if err != nil {
		self.t.Fatal(err)
	}
	rail := computetest.NewFakeUsdcRail(computetest.DefaultFakeUsdcRailSettings(uri.Query().Get("spl-token")), sidecar.RealClock{})
	defer server.Vault.PushSimpleResource("helius.yml", []byte(rail.VaultYaml()))()
	signature, err := rail.Pay(invoice.Address, invoice.Memo, usd*1_000_000)
	if err != nil {
		self.t.Fatal(err)
	}
	for range 2 {
		if status, err := rail.Deliver(ctx, self.apiClient(), self.apiOrigin()+"/pay/solana", signature); err != nil || status != http.StatusOK {
			self.t.Fatalf("deliver the USDC payment: HTTP %d, %v", status, err)
		}
	}
}

// Delivers the App Store's last notice of a kind twice, as a store that retries does.
func (self *tierExpiryWorld) deliverApple(ctx context.Context, kind string) {
	self.t.Helper()
	notices := self.market.markets.AppStore.Notifications()
	notice := notices.Last(kind)
	if notice == nil {
		self.t.Fatalf("the App Store sent no %s", kind)
	}
	for range 2 {
		if status, err := notices.Deliver(ctx, notice.Id); err != nil || status != http.StatusOK {
			self.t.Fatalf("deliver %s: HTTP %d, %v", kind, status, err)
		}
	}
}

// The person turns pay as you go off on the web.
func (self *tierExpiryWorld) endPaygo(ctx context.Context, network *WorldNetwork) {
	self.t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.apiOrigin()+"/compute/paygo", strings.NewReader(`{"on":false}`))
	if err != nil {
		self.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+session.NewByJwt(network.NetworkId, network.OwnerUserId, network.Name, false, false).Testing_Sign())
	request.Header.Set("Origin", api.DefaultComputeApiMountSettings().PaygoOrigin)
	response, err := self.apiClient().Do(request)
	if err != nil {
		self.t.Fatalf("turn pay as you go off: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		self.t.Fatalf("turning pay as you go off answered HTTP %d", response.StatusCode)
	}
}

// TIER-30. Free credit lasts a year from the last credit added: each kind of purchase moves its network's one date and a
// promotion does not, whoever may pay is told 30 and 7 days ahead, and at the date what no reserve holds lapses.
func TestE2eUserTier30(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newTierWholeClose(t, "TIER-30", true)
	git := requireTierReserveGit(t)
	qualification := readTierQualification(t, "TIER-30", "default", 1)
	marketClock := &tierReserveJobClock{}
	var storage *tierReserveWorld
	child, parent := runComputeLedgerStripeWithClock(t, nil, func(t testing.TB) *computeLedgerWorld {
		t.Cleanup(server.Config.PushSimpleResource("crypto_pay.yml", []byte("crypto_pay:\n  assets:\n    usdc_solana:\n      enabled: true\n      network: mainnet\n")))
		storage = newTierReserveWorld(t, &tierReserveArgs{
			closing: closing, qualification: qualification, hours: 3,
			gbByteCount: tierReserveGb,
			yaml:        []string{"  compute_credit_terms: 2026-01-01"},
		})
		return storage.computeLedgerWorld
	}, marketClock, func(ctx context.Context, market *computeLedgerStripeFixture) {
		defer storage.release()
		t := storage.t
		world := &tierExpiryWorld{tierReserveWorld: storage, market: market, marketClock: marketClock, mailbox: &pay3BillingMailbox{}}
		previousSender := controller.GetAWSMessageSender()
		controller.SetMessageSender(world.mailbox)
		defer controller.SetMessageSender(previousSender)
		world.mail = session.Testing_CreateClientSession(ctx, nil)
		defer world.mail.Cancel()
		apple, appStore := market.markets.AppStore, computetest.DefaultFakeStoresSettings().AppStore
		productId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
		defer handlers.Testing_InstallAppleComputeVerifierAt(marketClock.Now, apple.RootCertificate(), appStore.BundleId, appStore.AppAppleId, appStore.Environment, productId)()
		apple.Notifications().SetEndpoint(world.apiOrigin()+"/apple/notification", world.apiClient())

		// Sam, Dana and Lee, and acme with its Owner Ana, its Billing admin Fin and its member Ben
		sam := world.join(ctx, "sam", tierReserveDevice)
		dana, lee := world.join(ctx, "dana", nil), world.join(ctx, "lee", nil)
		for _, network := range []*WorldNetwork{dana, lee} {
			world.endFixturePlan(ctx, network.NetworkId)
		}
		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.OwnerDeviceSettings, settings.Tags = "acme", 1, market.configureStripeBuyer, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		// the Team's own plan stores nothing either, so the credit pays for every byte (newTierReserveWorld)
		settings.SidecarLimits["storage"] = 0
		acme, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("open acme's Team: %v", err)
		}
		computeledger.RegisterComputeSpendableService("tier-30-acme", computeLedgerStripeBuyer{networkId: sidecar.Id(acme.NetworkId)})
		ana := acme.Owner.Devices()[0]
		fin, finLaptop := world.joinTeam(ctx, acme, "fin", bridge.MemberRole_MEMBER_ROLE_BILLING_ADMIN)
		_, benLaptop := world.joinTeam(ctx, acme, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		world.awaitApiProjection(ctx, benLaptop)
		world.deliverMail()

		laptop, samClient := sam.Owner(), world.client(sam.Owner())
		phone := openUserSdkPhone(ctx, t, world.space, sam.NetworkId, sam.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		repoId, err := sam.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create Sam's project: %v", err)
		}
		terminal := newTierReserveLaptop(ctx, t, laptop, git, repoId)

		// day 0: Sam buys 20 credits by card and stores 50 GB
		world.publishCatalog(ctx)
		const day = 24 * time.Hour
		began := world.clock.Now()
		world.purchase(ctx, samClient, 20)
		awaitEvsHeardOfCredit(ctx, t, world.usage, sam.NetworkId)
		samDate := began.UTC().AddDate(1, 0, 0)
		film, filmPath := world.content(tierReserveStored, 49_800_000), world.path(tierReserveStored, "films")
		if printed, err := terminal.push(filmPath, film); err != nil {
			t.Fatalf("store Sam's 50 GB: %v\n%s", err, printed)
		}
		stored := world.awaitStored(ctx, sam.NetworkId)
		hour := world.nextHour(ctx, sam.NetworkId)
		if hour.heldBytes != stored || hour.amount != world.storageTarget(stored) {
			t.Fatalf("Sam's first hour is %+v, want the reserve of %d bytes", hour, stored)
		}
		world.requireExpires("Sam's purchase", samDate, tierReserveAppBalance(t, phone.app))

		// day 10: acme's Billing admin buys, and the whole Team has his date
		world.moveTo(began.Add(10 * day))
		acmeDate := world.yearOn()
		world.purchase(ctx, world.client(finLaptop), 10)
		acmeBalances := func() []*sidecar.ComputeBalance {
			t.Helper()
			balances := []*sidecar.ComputeBalance{}
			for _, device := range []*sidecart3.T3Device{ana, finLaptop, benLaptop} {
				balances = append(balances, readTierReserveBalance(ctx, t, world.client(device)))
			}
			return balances
		}
		world.requireExpires("Fin's purchase for acme", acmeDate, acmeBalances()...)

		// day 100: a promotion moves nothing and lapses on its own 30 days
		world.moveTo(began.Add(100 * day))
		const promotion = 3 * computeLedgerCredit
		promo := world.promo(ctx, promotion)
		if _, err := phone.app.Compute().Redeem(promo.Code); err != nil {
			t.Fatalf("Sam redeems the promotion: %v", err)
		}
		before := tierReserveAppBalance(t, phone.app)
		if before.PromoNanoUsd != promotion {
			t.Fatalf("the promotion left %+v", before)
		}
		world.requireExpires("Sam's promotion", samDate, before)
		world.moveTo(began.Add(130*day - time.Minute))
		world.runLedgerJob(ctx, work.ComputeJobPromoLapse, nil)
		if balance := tierReserveAppBalance(t, phone.app); balance.PromoNanoUsd != promotion || balance.BalanceNanoUsd != before.BalanceNanoUsd {
			t.Fatalf("the promotion lapsed before its 30 days: %+v", balance)
		}
		world.moveTo(began.Add(130 * day))
		for range 2 {
			world.runLedgerJob(ctx, work.ComputeJobPromoLapse, nil)
		}
		balance := tierReserveAppBalance(t, phone.app)
		if lapsed, _ := world.lots(ctx, sam.NetworkId); balance.PromoNanoUsd != 0 || balance.BalanceNanoUsd != before.BalanceNanoUsd-promotion || lapsed != promotion {
			t.Fatalf("the promotion did not lapse whole at 30 days: %+v, %d lapsed", balance, lapsed)
		}
		world.requireExpires("the promotion's lapse", samDate, balance)

		// day 330: Dana takes Compute Mini in the App Store and Lee on Stripe, and each grant starts a year
		world.moveTo(began.Add(330 * day))
		danaDate, leeDate := world.yearOn(), world.yearOn()
		danaBefore, leeBefore := readTierReserveBalance(ctx, t, world.client(dana.Owner())), readTierReserveBalance(ctx, t, world.client(lee.Owner()))
		subscribed, err := apple.Subscribe(&computetest.FakeApplePurchase{
			ProductId: productId, SubscriptionGroupId: "urnetwork_pro", Payer: "dana-app-store", AppAccountToken: dana.NetworkId.String(), Price: 14_990,
		})
		if err != nil {
			t.Fatal(err)
		}
		world.deliverApple(ctx, "SUBSCRIBED/INITIAL_BUY")
		world.takeStripePlan(ctx, world.client(lee.Owner()), "mini")
		danaBalance, leeBalance := readTierReserveBalance(ctx, t, world.client(dana.Owner())), readTierReserveBalance(ctx, t, world.client(lee.Owner()))
		const grant = 5 * computeLedgerCredit
		if danaBalance.BalanceNanoUsd-danaBefore.BalanceNanoUsd != grant || leeBalance.BalanceNanoUsd-leeBefore.BalanceNanoUsd != grant {
			t.Fatalf("Compute Mini left Dana %d from %d and Lee %d from %d, want %d more each", danaBalance.BalanceNanoUsd, danaBefore.BalanceNanoUsd,
				leeBalance.BalanceNanoUsd, leeBefore.BalanceNanoUsd, grant)
		}
		world.requireExpires("Dana's App Store grant", danaDate, danaBalance)
		world.requireExpires("Lee's Stripe grant", leeDate, leeBalance)

		// 30 and 7 days before each date its Owners and Billing admins are told, once
		samMail := sam.NetworkId.String() + "@bringyour.com"
		world.moveTo(samDate.Add(-31 * day))
		world.requireNotices(ctx, "31 days before", nil)
		world.moveTo(samDate.Add(-30 * day))
		world.requireNotices(ctx, "30 days before", map[string]time.Time{samMail: samDate})
		world.moveTo(samDate.Add(-29 * day))
		world.requireNotices(ctx, "29 days before", nil)
		status, expires := terminal.terminal("compute", "status"), "Credits expire "+samDate.Format("Jan 2, 2006")+"\n"
		if strings.Count(status, expires) != 1 {
			t.Fatalf("ur compute status does not say when Sam's credits expire:\n%s", status)
		}
		world.showed("Sam's laptop", "ur compute status", status, expires)
		world.moveTo(samDate.Add(-7 * day))
		world.requireNotices(ctx, "7 days before Sam's date", map[string]time.Time{samMail: samDate, acme.Owner.Email: acmeDate, fin.Email: acmeDate})

		// step 2: each credit added moves its own network's date alone. Day 360, Sam pays $5 in USDC
		world.moveTo(samDate.Add(-5 * day))
		samDate = world.yearOn()
		balance = tierReserveAppBalance(t, phone.app)
		world.payCrypto(ctx, phone.app, 5)
		paid := tierReserveAppBalance(t, phone.app)
		if paid.BalanceNanoUsd != balance.BalanceNanoUsd+5*computeLedgerCredit {
			t.Fatalf("Sam's USDC left %+v, want 5 credits more than %d", paid, balance.BalanceNanoUsd)
		}
		world.requireExpires("Sam's crypto top-up", samDate, paid)

		// the App Store dates in milliseconds, as the database keeps a time
		world.moveTo(subscribed.ExpiresDate.Truncate(time.Millisecond).Add(time.Hour))
		if _, err := apple.Renew(subscribed.OriginalTransactionId); err != nil {
			t.Fatal(err)
		}
		danaDate = world.yearOn()
		danaBefore = readTierReserveBalance(ctx, t, world.client(dana.Owner()))
		world.deliverApple(ctx, "DID_RENEW")
		danaBalance = readTierReserveBalance(ctx, t, world.client(dana.Owner()))
		world.requireExpires("Dana's renewal", danaDate, danaBalance)
		if danaBalance.BalanceNanoUsd != danaBefore.BalanceNanoUsd+grant {
			t.Fatalf("Dana's renewal left %d, want the month's %d beside %d", danaBalance.BalanceNanoUsd, grant, danaBefore.BalanceNanoUsd)
		}
		acmeDate = world.yearOn()
		world.purchase(ctx, world.client(ana), 5)
		world.requireExpires("Ana's purchase for acme", acmeDate, acmeBalances()...)
		world.requireExpires("the others' credits", samDate, tierReserveAppBalance(t, phone.app))
		world.requireExpires("the others' credits", leeDate, readTierReserveBalance(ctx, t, world.client(lee.Owner())))

		// with pay as you go on, the block a spent balance adds moves Sam's date
		balance = tierReserveAppBalance(t, phone.app)
		world.spend(ctx, laptop, balance.AvailableNanoUsd-3*computeLedgerCredit)
		enablePay3Meter(ctx, market, sam, samClient)
		samDate = world.yearOn()
		runPayMockTopupWorker(ctx, market, "charged")
		requirePay3Meter(ctx, market, samClient, "on", 1)
		balance = tierReserveAppBalance(t, phone.app)
		if balance.AvailableNanoUsd != 3*computeLedgerCredit+pay3Block {
			t.Fatalf("the block left %+v, want 8 credits", balance)
		}
		world.requireExpires("Sam's block", samDate, balance)
		world.endPaygo(ctx, sam)

		// step 3: a year on. Every network keeps what its store's reserve holds, and nothing else
		type otherCredits struct {
			who     string
			network server.Id
			client  *sidecar.ComputeClient
			// what has lapsed of the network's lots once its balance of the eve does
			lapsedTo int64
		}
		others := []*otherCredits{
			{who: "Lee", network: lee.NetworkId, client: world.client(lee.Owner())},
			{who: "Dana", network: dana.NetworkId, client: world.client(dana.Owner())},
			{who: "acme", network: acme.NetworkId, client: world.client(benLaptop)},
		}
		readEve := func(other *otherCredits) {
			t.Helper()
			eve := readTierReserveBalance(ctx, t, other.client)
			lapsed, _ := world.lots(ctx, other.network)
			other.lapsedTo = lapsed + eve.BalanceNanoUsd
			if eve.BalanceNanoUsd <= 0 {
				t.Fatalf("a minute before the date %s holds no free credit: %+v", other.who, eve)
			}
		}
		requireLapsed := func(other *otherCredits) {
			t.Helper()
			balance, kept := readTierReserveBalance(ctx, t, other.client), int64(0)
			if balance.StorageReserve != nil {
				kept = balance.StorageReserve.AmountNanoUsd
			}
			if lapsed, remaining := world.lots(ctx, other.network); balance.BalanceNanoUsd != 0 || lapsed != other.lapsedTo || remaining != kept {
				t.Fatalf("%s's credits, a year past their last, are %+v with %d lapsed and %d left, want %d lapsed and the %d of its store's reserve left",
					other.who, balance, lapsed, remaining, other.lapsedTo, kept)
			}
		}

		// Lee added nothing since her plan's first month, so hers go first
		world.moveTo(leeDate.Add(-time.Minute))
		if notice := world.runExpiry(ctx)[lee.NetworkId.String()+"@bringyour.com"]; !strings.HasSuffix(notice.subject, " expires on "+leeDate.Format("January 2, 2006")) {
			t.Fatalf("Lee's last notice is %+v, want one naming %s", notice, leeDate)
		}
		readEve(others[0])
		world.moveTo(leeDate)
		world.runExpiry(ctx)
		requireLapsed(others[0])
		world.requireExpires("the others' credits", samDate, tierReserveAppBalance(t, phone.app))

		// the rest's come together, Sam's with an enclave's month reserved beside the storage
		const indexerHourNanoUsd, indexerMonthNanoUsd = 6_000_000, 720 * 6_000_000
		world.moveTo(samDate.Add(-3 * time.Hour))
		enclaves := newPayEnclaves(world.computeLedgerWorld, laptop, indexerHourNanoUsd)
		indexer := enclaves.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, true)
		hour = world.nextHour(ctx, sam.NetworkId)
		enclaves.meter(ctx)
		world.moveTo(samDate.Add(-time.Minute))
		world.requireNotices(ctx, "a minute before the dates", map[string]time.Time{
			samMail: samDate, dana.NetworkId.String() + "@bringyour.com": danaDate, acme.Owner.Email: acmeDate, fin.Email: acmeDate,
		})
		reserved := func(balance *sidecar.ComputeBalance) (storage int64, month int64) {
			t.Helper()
			if balance.StorageReserve == nil || len(balance.Reserves) != 1 || balance.Reserves[0].EnclaveId != indexer.Ref.EnclaveId || !balance.Reserves[0].Open {
				t.Fatalf("Sam's reserves are %+v and %+v", balance.StorageReserve, balance.Reserves)
			}
			return balance.StorageReserve.AmountNanoUsd, balance.Reserves[0].LeftNanoUsd
		}
		eve := tierReserveAppBalance(t, phone.app)
		storageLeft, monthLeft := reserved(eve)
		lapsedBefore, _ := world.lots(ctx, sam.NetworkId)
		if eve.BalanceNanoUsd <= 0 || storageLeft != hour.amount || monthLeft <= 0 || indexerMonthNanoUsd < monthLeft {
			t.Fatalf("a minute before the date Sam holds %+v with %d and %d reserved", eve, storageLeft, monthLeft)
		}

		for _, other := range others[1:] {
			readEve(other)
		}

		// at the date every free credit lapses and both reserves stay
		world.moveTo(samDate)
		world.runExpiry(ctx)
		after := tierReserveAppBalance(t, phone.app)
		storageAfter, monthAfter := reserved(after)
		lapsed, remaining := world.lots(ctx, sam.NetworkId)
		if after.BalanceNanoUsd != 0 || after.AvailableNanoUsd != 0 || storageAfter != storageLeft || monthAfter != monthLeft ||
			lapsed-lapsedBefore != eve.BalanceNanoUsd || remaining != storageLeft+monthLeft {
			t.Fatalf("the date left %+v with %d and %d reserved, %d lapsed and %d in the lots, from %+v", after, storageAfter, monthAfter, lapsed-lapsedBefore, remaining, eve)
		}
		for _, other := range others[1:] {
			requireLapsed(other)
		}

		// the reserves draw on: the enclave's hour from its month, the storage hour from its own
		drawnBefore := hour.drawn
		hour = world.nextHour(ctx, sam.NetworkId)
		enclaves.meter(ctx)
		world.runLedgerJob(ctx, work.ComputeJobSettle, work.ComputeSettleJobArgs(computemodel.ComputeOpShard(world.settings, sidecar.Id(sam.NetworkId))))
		charge := world.storageCharge(stored)
		drawn := tierReserveAppBalance(t, phone.app)
		storageAfter, monthAfter = reserved(drawn)
		if hour.drawn-drawnBefore != charge || storageAfter != storageLeft-charge || monthLeft <= monthAfter || drawn.BalanceNanoUsd != 0 || drawn.StorageReserve.Funded {
			t.Fatalf("the hour past the date left %+v with %d and %d reserved from %d and %d, %d drawn, want %d drawn from the storage's",
				drawn, storageAfter, monthAfter, storageLeft, monthLeft, hour.drawn-drawnBefore, charge)
		}

		// what the reserve cannot cover goes read-only, and no day is named for it: the suspension alone deletes nothing
		world.moveTo(world.clock.Now().Add(world.settings.GraceMaxAge))
		world.runLedgerJob(ctx, work.ComputeJobSuspend, nil)
		suspended := tierReserveAppBalance(t, phone.app)
		if suspended.State != sidecar.ComputeAccountStateSuspended || suspended.StorageDeleteTime != nil {
			t.Fatalf("Sam's store did not take the out-of-credit path: %+v, deleted %v", suspended, suspended.StorageDeleteTime)
		}
		// a suspended store is listed at what it holds, with a payment lifting it (§48.11)
		if refusal, err := worldStorageOverLimit(ctx, sam.NetworkId); err != nil || refusal == nil || refusal.LimitKey != "storage" || refusal.Limit != refusal.Used || !refusal.Upgrade {
			t.Fatalf("EVS's over-limit list holds %+v for Sam, %v", refusal, err)
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if printed, err := terminal.push(world.path(tierReserveRefused, "films"), world.content(tierReserveRefused, 200_000)); err == nil || !strings.Contains(printed, "(QUOTA_PAYMENT)") {
			t.Fatalf("Sam's store still takes uploads (%v):\n%s", err, printed)
		}
		world.download("Sam's laptop", terminal, "download", map[string][]byte{filmPath: film})
		closing.tierAppSays("Sam's phone", "the balance", phone.app.Compute().Balance, fmt.Sprintf(`"state":%q`, sidecar.ComputeAccountStateSuspended))
		// what each network's devices wrote of their own config
		ownConfig := map[string]int64{sidecar.QuotaMeterEvs: 1}
		closing.expect(
			&caseNetwork{
				network: sam.T3Network, client: laptop.Follower().Client(),
				deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{"Sam's laptop": laptop.Sidecar(), "Sam's phone": phone.app.Core()}),
				draws:       map[string]int64{sidecar.QuotaMeterEvs: int64(len(film))},
				statements:  []string{"sidecar_admit by Sam's laptop", "repo_create by Sam's laptop", "repo_grant by Sam's laptop"},
			},
			&caseNetwork{
				network: dana.T3Network, client: dana.Owner().Follower().Client(), draws: ownConfig,
				deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{"Dana's laptop": dana.Owner().Sidecar()}),
				unwritten:   "Dana's one device buys a plan, which no signed log records",
			},
			&caseNetwork{
				network: lee.T3Network, client: lee.Owner().Follower().Client(), draws: ownConfig,
				deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{"Lee's laptop": lee.Owner().Sidecar()}),
				unwritten:   "Lee's one device buys a plan, which no signed log records",
			},
			&caseNetwork{
				network: acme.T3Network, client: ana.Follower().Client(), draws: ownConfig,
				deviceNames: tierReserveDevices(map[string]*sidecar.Sidecar{
					"Ana's laptop": ana.Sidecar(), "Fin's laptop": finLaptop.Sidecar(), "Ben's laptop": benLaptop.Sidecar(),
				}),
				statements: []string{
					"repo_create(directory) by Ana's laptop",
					"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
					"member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				},
			},
		)
		closing.finish(ctx, t)
		qualification.completed = true
	})
	qualification.report(t, child, parent)
}

// A member of the Team with a laptop that may open Stripe's checkout.
func (self *tierExpiryWorld) joinTeam(ctx context.Context, team *WorldTeam, name string, role bridge.MemberRole) (*WorldTeamMember, *sidecart3.T3Device) {
	self.t.Helper()
	member, device := addTierReserveMember(ctx, self.t, team, name, role, self.market.configureStripeBuyer)
	serverRole, known := worldTeamServerRole(role)
	if !known {
		self.t.Fatalf("%s's role %v is none the server mirrors", name, role)
	}
	if err := team.AwaitServerRole(ctx, member, serverRole); err != nil {
		self.t.Fatal(err)
	}
	self.awaitApiProjection(ctx, device)
	return member, device
}
