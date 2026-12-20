package controller

// Database-backed tests of the unlink at the credit (owner, 2026-12-10: a
// crypto payment stops being linked to the account it paid for as soon as it
// is credited, and only a refund hash is kept; model
// crypto_payment_refund_model.go):
//   - after the credit, no row of any table names the payment (its invoice,
//     its address, its transactions, its Solana reference) beside the account
//     it paid for (the network, its admin's email, what it holds), and no row
//     holds an id the server could derive from the payment alone;
//   - a refund claim with the buyer's refund code finds the payment by its
//     hash and what it bought by the pointers the code derives, and the
//     invoice id alone no longer does;
//   - the unlink job, which clears the links an older build left, and the
//     unlink at the credit keep every accounting total: the credited and
//     received amounts by coin and day, the pay-in sweep's week, the revenue
//     and the data the subscription metrics count.
//
// Needs the test database (server.DefaultTestEnv) and pro.yml.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// What one test's payments are: the values that name each payment, and the
// values that name the accounts they paid for.
type cryptoUnlinkTestValues struct {
	// an invoice's id, address and transactions; a Solana reference and
	// signature; the old pointers and outbox keys keyed by those
	payment []string
	// the old pointers alone, which nothing may hold once a payment with a
	// refund secret is credited
	derivable []string
	// a network, its admin's email, its balances and the codes it redeemed; a
	// gift order, its buyer and its codes
	account []string
}

func (self *cryptoUnlinkTestValues) addPayment(values ...string) {
	for _, value := range values {
		if value != "" && !slices.Contains(self.payment, value) {
			self.payment = append(self.payment, value)
		}
	}
}

func (self *cryptoUnlinkTestValues) addDerivable(values ...string) {
	self.addPayment(values...)
	for _, value := range values {
		if value != "" && !slices.Contains(self.derivable, value) {
			self.derivable = append(self.derivable, value)
		}
	}
}

func (self *cryptoUnlinkTestValues) addAccount(values ...string) {
	for _, value := range values {
		if value != "" && !slices.Contains(self.account, value) {
			self.account = append(self.account, value)
		}
	}
}

// An invoice's values: its id, address and receipts' transactions, a USDC
// invoice's reference and signature, and every id the server could derive from
// its id: the old unlink pointers, and the outbox keys an older build gave the
// messages its credit owed.
func (self *cryptoUnlinkTestValues) addInvoice(t testing.TB, ctx context.Context, intentId server.Id) {
	t.Helper()
	intent := model.GetCryptoPaymentIntent(ctx, intentId)
	if intent.Asset != model.CryptoAssetUsdcSolana {
		// a USDC invoice's address is the merchant's, shared by every payment
		self.addPayment(intent.Address)
	}
	self.addPayment(intentId.String())
	for _, receipt := range model.GetCryptoPaymentReceiptsForIntent(ctx, intentId) {
		self.addPayment(receipt.TxId)
	}
	if intent.SolanaReference != nil {
		self.addPayment(*intent.SolanaReference)
		if solanaIntent := model.GetSolanaPaymentIntent(ctx, *intent.SolanaReference); solanaIntent != nil && solanaIntent.TxSignature != nil {
			self.addPayment(*solanaIntent.TxSignature)
		}
	}
	legacy := model.CryptoInvoiceUnlinkKeys(intentId, nil)
	self.addDerivable(
		legacy.RenewalTransactionId(intent.Asset),
		legacy.CodePurchaseEventId(),
		legacy.GiftPurchaseEventBase(),
		legacy.BalancePurchaseToken(),
		model.CryptoPaymentPurchaseEventId(intentId),
		model.AccountMessageKey(model.SubscriptionDataAppliedTemplateName, "crypto_data_pack/"+intentId.String()),
	)
}

// An old endpoint's payment's values: its reference and signature, and the
// old pointers and outbox key keyed by its reference.
func (self *cryptoUnlinkTestValues) addSolanaPayment(t testing.TB, ctx context.Context, reference string) {
	t.Helper()
	self.addPayment(reference)
	if solanaIntent := model.GetSolanaPaymentIntent(ctx, reference); solanaIntent != nil && solanaIntent.TxSignature != nil {
		self.addPayment(*solanaIntent.TxSignature)
	}
	legacy := model.SolanaPaymentUnlinkKeys(reference, nil)
	self.addDerivable(
		legacy.SolanaRenewalTransactionId(),
		legacy.SolanaDataPackPurchaseToken(),
		model.SolanaDataPackPurchaseToken(reference),
		model.AccountMessageKey(model.SubscriptionDataAppliedTemplateName, "solana_data_pack/"+reference),
	)
}

// A network's values: its id, its admin's email, its balances and the codes
// redeemed into it.
func (self *cryptoUnlinkTestValues) addNetwork(t testing.TB, ctx context.Context, networkId server.Id, adminEmail string) {
	t.Helper()
	self.addAccount(networkId.String(), adminEmail)
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT balance.balance_id::text, COALESCE(code.balance_code_id::text, '')
				FROM transfer_balance balance
				LEFT JOIN transfer_balance_code code ON code.redeem_balance_id = balance.balance_id
				WHERE balance.network_id = $1
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var balanceId, codeId string
				server.Raise(result.Scan(&balanceId, &codeId))
				self.addAccount(balanceId, codeId)
			}
		})
	})
}

// The tables of the public schema, every partition included.
func cryptoUnlinkTestTables(t testing.TB, ctx context.Context) (tables []string) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT relname::text
				FROM pg_class
				JOIN pg_namespace ON pg_namespace.oid = pg_class.relnamespace
				WHERE nspname = 'public' AND relkind IN ('r', 'p')
				ORDER BY relname
			`,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var table string
				server.Raise(result.Scan(&table))
				tables = append(tables, table)
			}
		})
	})
	return
}

// The rows of every table, as text, that hold one of within: each
// "<table>: <row>". With besides, only those that hold one of besides too.
func cryptoUnlinkTestRows(t testing.TB, ctx context.Context, within []string, besides []string) []string {
	t.Helper()
	rows := []string{}
	if len(within) == 0 {
		return rows
	}
	patterns := []string{}
	for _, value := range within {
		patterns = append(patterns, "%"+strings.ToLower(value)+"%")
	}
	for _, table := range cryptoUnlinkTestTables(t, ctx) {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				fmt.Sprintf(`SELECT lower(row_text) FROM (SELECT t::text AS row_text FROM ONLY public.%q t) scanned WHERE lower(row_text) LIKE ANY($1)`, table),
				patterns,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var row string
					server.Raise(result.Scan(&row))
					if besides == nil {
						rows = append(rows, table+": "+row)
						continue
					}
					for _, value := range besides {
						if strings.Contains(row, strings.ToLower(value)) {
							rows = append(rows, table+": "+row)
							break
						}
					}
				}
			})
		})
	}
	return rows
}

// The links a credit must not leave: every row that names an account beside a
// payment.
func cryptoUnlinkTestLinks(t testing.TB, ctx context.Context, values *cryptoUnlinkTestValues) []string {
	t.Helper()
	return cryptoUnlinkTestRows(t, ctx, values.account, values.payment)
}

// cryptoUnlinkTestGiftIntent stores an open xmr invoice for a gift order
// without the controller, with its refund secret, at a pool address of its
// own or one the controller's invoices left free: whichever the pool hands
// out first.
func cryptoUnlinkTestGiftIntent(t testing.TB, ctx context.Context, priceUsd float64, refundSecret []byte) *model.CryptoPaymentIntent {
	_, tokenHash := cryptoNewStatusToken()
	now := server.NowUtc()
	model.AddCryptoPaymentAddresses(ctx, []*model.CryptoPaymentAddress{{Asset: model.CryptoAssetXmr, AddressIndex: 7_000_001, Address: fakeCryptoAddress(model.CryptoAssetXmr, 7_000_001)}})
	rate := 555.36
	amountAtomic, ok := cryptoQuoteAmountAtomic(priceUsd, rate, 0.5, cryptoAssetDecimals(model.CryptoAssetXmr))
	connect.AssertEqual(t, ok, true)
	intent := &model.CryptoPaymentIntent{
		IntentId:                 server.NewId(),
		StatusTokenHash:          tokenHash,
		Asset:                    model.CryptoAssetXmr,
		Delivery:                 model.CryptoDeliveryCode,
		Item:                     giftCryptoItem,
		Tier:                     "standard",
		PriceUsdNanoCents:        model.UsdToNanoCents(priceUsd),
		RegularPriceUsdNanoCents: model.UsdToNanoCents(priceUsd),
		AmountAtomic:             amountAtomic,
		RateUsd:                  rate,
		QuotedAt:                 now,
		ExpiresAt:                now.Add(30 * time.Minute),
		RefundSecret:             refundSecret,
	}
	connect.AssertEqual(t, model.CreateCryptoPaymentIntentWithAddress(ctx, intent, true), nil)
	stored := model.GetCryptoPaymentIntent(ctx, intent.IntentId)
	connect.AssertEqual(t, stored.RefundSecret, refundSecret)
	return stored
}

// Pays an open xmr invoice in full in a block and scans it, so the scanner
// credits it.
func cryptoUnlinkTestPayXmr(t testing.TB, ctx context.Context, wallet *fakeCryptoWallet, taskSession *session.ClientSession, intentId string, txId string, height uint64) {
	t.Helper()
	intent := model.GetCryptoPaymentIntent(ctx, server.RequireParseId(intentId))
	wallet.pay(txId, uint64(*intent.AddressIndex), uint64(intent.AmountAtomic))
	wallet.mine(txId, height)
	_, err := RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, intent.IntentId).CreditedAt != nil, true)
}

// The crypto rail switched on with a fake Monero wallet whose pool is filled
// and whose scanner is current, so invoices can be made through the api.
func cryptoUnlinkTestRail(t testing.TB, ctx context.Context) (*fakeCryptoWallet, *session.ClientSession) {
	t.Helper()
	cryptoTestResetLimiters()
	giftPurchaseTestConfig(t)
	cryptoTestStandardRates(t)
	cryptoTestSanctions(t, map[string]bool{}, nil)
	wallet := newFakeCryptoWallet(model.CryptoAssetXmr)
	cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{model.CryptoAssetXmr: wallet})
	taskSession := session.Testing_CreateClientSession(ctx, nil)
	_, err := RunCryptoAddressRefill(taskSession, model.CryptoAssetXmr)
	connect.AssertEqual(t, err, nil)
	_, err = RunCryptoPaymentScan(taskSession, model.CryptoAssetXmr)
	connect.AssertEqual(t, err, nil)
	resetCryptoAvailability()
	return wallet, taskSession
}

// The payments of one test, made through the api by clients that show the
// refund code (shows_refund_code), credited, and not final yet, so still
// linked (cryptoUnlinkTestFinal makes them final): an xmr plan
// for a signed-in network, an xmr data pack for a named network, an xmr data
// code (bought with an email, redeemed into a fourth network), a USDC plan
// through the Helius webhook, a plan and a data pack of the old Solana Pay
// endpoints, and a gift order paid with xmr.
type cryptoUnlinkTestPayments struct {
	values *cryptoUnlinkTestValues

	planNetworkId   server.Id
	planIntentId    server.Id
	planRefundCode  string
	planStatusToken string

	packNetworkId  server.Id
	packIntentId   server.Id
	packRefundCode string

	codeIntentId    server.Id
	codeStatusToken string
	codeRefundCode  string
	redeemNetworkId server.Id

	usdcNetworkId  server.Id
	usdcIntentId   server.Id
	usdcRefundCode string

	oldPlanNetworkId  server.Id
	oldPlanReference  string
	oldPlanRefundCode string

	oldPackNetworkId  server.Id
	oldPackReference  string
	oldPackRefundCode string

	giftOrderId    server.Id
	giftIntentId   server.Id
	giftRefundCode string
}

func cryptoUnlinkTestPay(t testing.TB, ctx context.Context, wallet *fakeCryptoWallet, taskSession *session.ClientSession, name string) *cryptoUnlinkTestPayments {
	t.Helper()
	payments := &cryptoUnlinkTestPayments{values: &cryptoUnlinkTestValues{}}
	values := payments.values
	pageSession := session.Testing_CreateClientSession(ctx, nil)
	webhookSession := session.Testing_CreateClientSession(ctx, nil)

	// a plan for the signed-in network: the refund code comes with the
	// invoice, and with its status while it is open
	planNetworkId, planEmail, planSession := cryptoDbTestNetwork(t, ctx, name+"plan")
	plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, planSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
	connect.AssertEqual(t, strings.HasPrefix(plan.RefundCode, model.CryptoRefundCodePrefix), true)
	open, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: plan.IntentId, StatusToken: plan.StatusToken}, planSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, open.RefundCode, plan.RefundCode)
	payments.planNetworkId = planNetworkId
	payments.planIntentId = server.RequireParseId(plan.IntentId)
	payments.planRefundCode = plan.RefundCode
	payments.planStatusToken = plan.StatusToken

	// a data pack for a network named without signing in
	packNetworkId, packEmail, _ := cryptoDbTestNetwork(t, ctx, name+"pack")
	pack, err := CreateDataCryptoPaymentIntent(&CreateDataCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: StripeItemData1Tib, NetworkName: name + "pack", ShowsRefundCode: true}, pageSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, pack.Error, (*CryptoPaymentError)(nil))
	payments.packNetworkId = packNetworkId
	payments.packIntentId = server.RequireParseId(pack.IntentId)
	payments.packRefundCode = pack.RefundCode

	// a data code, emailed to its buyer
	code, err := CreateDataCryptoPaymentIntent(&CreateDataCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, ItemId: StripeItemData1Tib, Email: "unlinkbuyer@synthetic.example", ShowsRefundCode: true}, pageSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, code.Error, (*CryptoPaymentError)(nil))
	payments.codeIntentId = server.RequireParseId(code.IntentId)
	payments.codeStatusToken = code.StatusToken
	payments.codeRefundCode = code.RefundCode

	cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, plan.IntentId, "tx-unlinkcredit-"+name+"-plan", 995)
	cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, pack.IntentId, "tx-unlinkcredit-"+name+"-pack", 996)
	cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, code.IntentId, "tx-unlinkcredit-"+name+"-code", 997)

	// a USDC plan through the Helius webhook
	usdcNetworkId, usdcEmail, usdcSession := cryptoDbTestNetwork(t, ctx, name+"usdc")
	usdc, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, usdcSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, usdc.Error, (*CryptoPaymentError)(nil))
	usdcAmount := model.SolanaMicroToUsd(model.GetCryptoPaymentIntent(ctx, server.RequireParseId(usdc.IntentId)).AmountAtomic)
	webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestPayment(usdc.Memo, "sig-unlinkcredit-"+name+"-usdc", usdcAmount)}, webhookSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
	payments.usdcNetworkId = usdcNetworkId
	payments.usdcIntentId = server.RequireParseId(usdc.IntentId)
	payments.usdcRefundCode = usdc.RefundCode

	// a plan and a data pack of the old Solana Pay endpoints, which hand out
	// a refund code too
	oldPlanNetworkId, oldPlanEmail, oldPlanSession := cryptoDbTestNetwork(t, ctx, name+"oldplan")
	oldPlanReference := solanaSyntheticReference("UnlinkOldPlanRef" + name)
	oldPlan, err := CreateSolanaPaymentIntent(&SolanaPaymentIntentArgs{Reference: oldPlanReference, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, oldPlanSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, oldPlan.Error, (*SolanaPaymentIntentError)(nil))
	connect.AssertEqual(t, strings.HasPrefix(oldPlan.RefundCode, model.CryptoRefundCodePrefix), true)
	webhook, err = HeliusWebhook([]*SolanaTransaction{solanaTestPayment(oldPlanReference, "sig-unlinkcredit-"+name+"-oldplan", oldPlan.AmountUsd)}, webhookSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
	payments.oldPlanNetworkId = oldPlanNetworkId
	payments.oldPlanReference = oldPlanReference
	payments.oldPlanRefundCode = oldPlan.RefundCode

	oldPackNetworkId, oldPackEmail, _ := cryptoDbTestNetwork(t, ctx, name+"oldpack")
	oldPackReference := solanaSyntheticReference("UnlinkOldPackRef" + name)
	oldPack, err := PayDataSolanaIntent(&PayDataSolanaIntentArgs{ItemId: StripeItemData1Tib, NetworkName: name + "oldpack", Reference: oldPackReference, ShowsRefundCode: true}, pageSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, oldPack.Error, (*PayDataCheckoutError)(nil))
	connect.AssertEqual(t, strings.HasPrefix(oldPack.RefundCode, model.CryptoRefundCodePrefix), true)
	webhook, err = HeliusWebhook([]*SolanaTransaction{solanaTestMemoPayment(oldPackReference, "sig-unlinkcredit-"+name+"-oldpack", oldPack.AmountUsd)}, webhookSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
	payments.oldPackNetworkId = oldPackNetworkId
	payments.oldPackReference = oldPackReference
	payments.oldPackRefundCode = oldPack.RefundCode

	// a gift order paid with xmr, its invoice made with a refund secret
	order := giftCryptoTestOrderOf(2, model.GiftDeliveryMe, time.Time{})
	order.BuyerEmail = "unlinkgifter@synthetic.example"
	connect.AssertEqual(t, model.CreateGiftOrder(ctx, order), nil)
	giftSecret := model.NewCryptoRefundSecret()
	giftIntent := cryptoUnlinkTestGiftIntent(t, ctx, float64(order.TotalCents)/100, giftSecret)
	connect.AssertEqual(t, model.SetGiftOrderCryptoIntentId(ctx, order.GiftOrderId, giftIntent.IntentId), nil)
	giftIntent = model.GetCryptoPaymentIntent(ctx, giftIntent.IntentId)
	giftReceipt := cryptoDbReceipt(t, ctx, giftIntent, "tx-unlinkcredit-"+name+"-gift", giftIntent.AmountAtomic, 4)
	credited, err := cryptoCreditIntent(taskSession, giftIntent, &cryptoCredit{
		usdNanoCents: giftIntent.PriceUsdNanoCents,
		receipts:     []model.CryptoPaymentReceiptKey{giftReceipt.Key()},
		receiptUsd:   map[model.CryptoPaymentReceiptKey]model.NanoCents{giftReceipt.Key(): giftIntent.PriceUsdNanoCents},
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, credited, true)
	payments.giftOrderId = order.GiftOrderId
	payments.giftIntentId = giftIntent.IntentId
	payments.giftRefundCode = model.FormatCryptoRefundCode(giftSecret)

	// what each payment's values are
	for _, intentId := range []server.Id{payments.planIntentId, payments.packIntentId, payments.codeIntentId, payments.usdcIntentId, payments.giftIntentId} {
		values.addInvoice(t, ctx, intentId)
	}
	values.addSolanaPayment(t, ctx, oldPlanReference)
	values.addSolanaPayment(t, ctx, oldPackReference)
	// and the accounts': the networks (the code's once it is redeemed), the
	// code's buyer, the gift order with its buyer and codes
	values.addAccount("unlinkbuyer@synthetic.example", order.GiftOrderId.String(), order.BuyerEmail)
	for _, giftCode := range model.GetGiftOrderCodes(ctx, order.GiftOrderId) {
		values.addAccount(giftCode.BalanceCodeId.String())
	}
	values.addNetwork(t, ctx, planNetworkId, planEmail)
	values.addNetwork(t, ctx, packNetworkId, packEmail)
	values.addNetwork(t, ctx, usdcNetworkId, usdcEmail)
	values.addNetwork(t, ctx, oldPlanNetworkId, oldPlanEmail)
	values.addNetwork(t, ctx, oldPackNetworkId, oldPackEmail)
	return payments
}

// Makes every payment of a test final and runs the unlink job, which unlinks
// those whose clients showed the refund code (owner decision 31): each
// credited receipt reaches its coin's final depth, and each USDC payment,
// a USDC invoice's or an old endpoint's, is a few minutes past its credit.
func cryptoUnlinkTestFinal(t testing.TB, ctx context.Context, taskSession *session.ClientSession) *CryptoPaymentUnlinkResult {
	t.Helper()
	cryptoDbExec(ctx, `UPDATE crypto_payment_receipt SET final_at = now() WHERE state = 'credited' AND final_at IS NULL`)
	cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET credited_at = credited_at - interval '3 minutes' WHERE asset = $1 AND credited_at IS NOT NULL AND unlinked_at IS NULL`, model.CryptoAssetUsdcSolana)
	cryptoDbExec(ctx, `UPDATE subscription_renewal SET start_time = start_time - interval '3 minutes' WHERE market = $1`, model.SubscriptionMarketSolana)
	cryptoDbExec(ctx, `UPDATE transfer_balance SET start_time = start_time - interval '3 minutes' WHERE purchase_token LIKE 'solana_data_pack/%'`)
	result, err := RunCryptoPaymentUnlink(taskSession)
	connect.AssertEqual(t, err, nil)
	return result
}

// Redeems the data code bought with xmr into a new network, read with its
// invoice's status token, and adds the network to the accounts.
func (self *cryptoUnlinkTestPayments) redeemCode(t testing.TB, ctx context.Context, name string) {
	t.Helper()
	status, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: self.codeIntentId.String(), StatusToken: self.codeStatusToken}, session.Testing_CreateClientSession(ctx, nil))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, status.Status, CryptoPaymentStatusPaid)
	connect.AssertEqual(t, status.BalanceCode != "", true)
	redeemNetworkId, redeemEmail, redeemSession := cryptoDbTestNetwork(t, ctx, name+"redeem")
	redeemed, err := RedeemBalanceCode(RedeemBalanceCodeArgs{Secret: status.BalanceCode}, redeemSession)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, redeemed.Error, (*model.RedeemBalanceCodeError)(nil))
	self.redeemNetworkId = redeemNetworkId
	self.values.addNetwork(t, ctx, redeemNetworkId, redeemEmail)
}

// Once credited and final, no row links a crypto payment whose client showed
// the refund code, its address or its transactions to the account it paid
// for, for every coin path and delivery:
// a plan, a data pack, a data code once redeemed, USDC through Helius, the old
// Solana Pay endpoints' plan and data pack, and a gift order. Nothing holds an
// id the server could derive from the payment alone, and each payment keeps
// only its refund hash, its amounts and its day: every time on a row that
// names it is a day, and no account's revenue is its own amount. What the
// payments bought stays: Pro, the data, the code and the gift order's cards.
func TestCryptoCreditLeavesNoLinkToTheAccount(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		payments := cryptoUnlinkTestPay(t, ctx, wallet, taskSession, "unlinkcredit")

		// credited, but not final: still linked, so a payment that left the
		// chain now would lose what it bought
		connect.AssertEqual(t, *model.GetCryptoPaymentIntent(ctx, payments.planIntentId).NetworkId, payments.planNetworkId)
		connect.AssertEqual(t, len(cryptoUnlinkTestLinks(t, ctx, payments.values)) != 0, true)
		// final: unlinked
		final := cryptoUnlinkTestFinal(t, ctx, taskSession)
		connect.AssertEqual(t, final.Unlinked, 5)
		connect.AssertEqual(t, final.SolanaUnlinked, 2)

		// a paid invoice's status no longer shows its refund code: the
		// server forgot it at the unlink
		paid, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: payments.planIntentId.String(), StatusToken: payments.planStatusToken}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, paid.Status, CryptoPaymentStatusPaid)
		connect.AssertEqual(t, paid.RefundCode, "")

		// the data code is still the buyer's to read with the status token
		// until it is redeemed: no account holds it yet
		payments.redeemCode(t, ctx, "unlinkcredit")
		afterRedeem, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: payments.codeIntentId.String(), StatusToken: payments.codeStatusToken}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, afterRedeem.Status, CryptoPaymentStatusPaid)
		connect.AssertEqual(t, afterRedeem.BalanceCode, "")

		// no row names a payment beside an account
		connect.AssertEqual(t, cryptoUnlinkTestLinks(t, ctx, payments.values), []string{})
		// and no row holds an id the server could derive from a payment alone
		connect.AssertEqual(t, cryptoUnlinkTestRows(t, ctx, payments.values.derivable, nil), []string{})

		// each invoice keeps its refund hash, its amounts and its day, and
		// forgot its secret, its network, its email and its grants
		day := func(value time.Time) bool { return value.Equal(value.Truncate(24 * time.Hour)) }
		for intentId, refundCode := range map[server.Id]string{
			payments.planIntentId: payments.planRefundCode,
			payments.packIntentId: payments.packRefundCode,
			payments.codeIntentId: payments.codeRefundCode,
			payments.usdcIntentId: payments.usdcRefundCode,
			payments.giftIntentId: payments.giftRefundCode,
		} {
			intent := model.GetCryptoPaymentIntent(ctx, intentId)
			secret, ok := model.ParseCryptoRefundCode(refundCode)
			connect.AssertEqual(t, ok, true)
			connect.AssertEqual(t, intent.RefundSecret, []byte(nil))
			connect.AssertEqual(t, intent.RefundHash, model.CryptoRefundHash(secret))
			connect.AssertEqual(t, intent.NetworkId, (*server.Id)(nil))
			connect.AssertEqual(t, intent.Email, "")
			connect.AssertEqual(t, intent.BalanceId, (*server.Id)(nil))
			connect.AssertEqual(t, intent.BalanceCodeId, (*server.Id)(nil))
			connect.AssertEqual(t, intent.PriceTierEvidenceJson, "")
			connect.AssertEqual(t, intent.UnlinkedAt != nil, true)
			connect.AssertEqual(t, day(*intent.CreditedAt), true)
			connect.AssertEqual(t, *intent.CreditedUsdNanoCents, intent.PriceUsdNanoCents)
			connect.AssertEqual(t, 0 < intent.AmountAtomic, true)
		}
		// and only days: no exact time on a row that names a payment is left
		// to join with what it bought
		for _, intentId := range []server.Id{payments.planIntentId, payments.packIntentId, payments.codeIntentId, payments.usdcIntentId, payments.giftIntentId} {
			connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `
				SELECT count(*) FROM crypto_payment_receipt
				WHERE intent_id = $1 AND (
					first_seen_at <> date_trunc('day', first_seen_at) OR confirmed_at <> date_trunc('day', confirmed_at)
					OR final_at <> date_trunc('day', final_at) OR update_time <> date_trunc('day', update_time)
				)
			`, intentId), 0)
			connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM crypto_payment_intent WHERE intent_id = $1 AND rate_sources::text LIKE '%fetched_at%'`, intentId), 0)
		}
		// and no revenue of an account is a payment's own amount: the old
		// endpoints' are whole cents, not their quotes' unique amounts
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM subscription_renewal WHERE market = $1 AND net_revenue_nano_cents % 10000000 <> 0`, model.SubscriptionMarketSolana), 0)
		connect.AssertEqual(t, cryptoUnlinkedAtCreditTestCount(t, ctx, `SELECT count(*) FROM transfer_balance WHERE network_id = $1 AND NOT pro AND net_revenue_nano_cents % 10000000 <> 0`, payments.oldPackNetworkId), 0)
		for reference, refundCode := range map[string]string{
			payments.oldPlanReference: payments.oldPlanRefundCode,
			payments.oldPackReference: payments.oldPackRefundCode,
		} {
			solanaIntent := model.GetSolanaPaymentIntent(ctx, reference)
			secret, ok := model.ParseCryptoRefundCode(refundCode)
			connect.AssertEqual(t, ok, true)
			connect.AssertEqual(t, solanaIntent.NetworkId, server.Id{})
			connect.AssertEqual(t, solanaIntent.RefundSecret, []byte(nil))
			connect.AssertEqual(t, solanaIntent.RefundHash, model.CryptoRefundHash(secret))
			connect.AssertEqual(t, solanaIntent.TxSignature != nil, true)
			connect.AssertEqual(t, day(solanaIntent.CreatedAt), true)
		}

		// what each payment bought stays with its account
		connect.AssertEqual(t, model.IsProNetwork(ctx, payments.planNetworkId), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, payments.usdcNetworkId), true)
		connect.AssertEqual(t, model.IsProNetwork(ctx, payments.oldPlanNetworkId), true)
		for _, networkId := range []server.Id{payments.packNetworkId, payments.oldPackNetworkId, payments.redeemNetworkId} {
			data := model.ByteCount(0)
			for _, balance := range model.GetActiveTransferBalances(ctx, networkId) {
				if !balance.Pro {
					data += balance.BalanceByteCount
				}
			}
			connect.AssertEqual(t, data, model.Tib)
		}
		connect.AssertEqual(t, len(model.GetGiftOrderCodes(ctx, payments.giftOrderId)), 2)
		// the market's renewal names the coin, as the renewal notice reads it
		connect.AssertEqual(t, cryptoTermForNetwork(ctx, payments.planNetworkId, server.NowUtc()).Asset, model.CryptoAssetXmr)
		connect.AssertEqual(t, cryptoTermForNetwork(ctx, payments.usdcNetworkId, server.NowUtc()).Asset, model.CryptoAssetUsdcSolana)
	})
}

// A refund claim with the refund code: the code's hash finds the payment, and
// the pointers the code derives find what it bought, which the refund ends;
// the invoice id alone, or a code of no payment, finds nothing to refund. For
// a crypto invoice's plan, a data code, a gift order and a data pack of the
// old Solana Pay endpoints.
func TestCryptoRefundClaimWithTheRefundCode(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)
		payments := cryptoUnlinkTestPay(t, ctx, wallet, taskSession, "unlinkrefund")
		cryptoUnlinkTestFinal(t, ctx, taskSession)
		operatorSession := session.Testing_CreateClientSession(ctx, nil)

		// the invoice id no longer finds what it bought: its refund needs its
		// buyer's code, and so does an old endpoint's reference
		_, err := CryptoOperatorRefund(operatorSession, payments.planIntentId, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, errCryptoRefundNeedsCode)
		byReference, err := CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{SolanaReference: payments.oldPackReference}, cryptoRefundTestSolanaPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, byReference.State, CryptoRefundStateRefused)
		connect.AssertEqual(t, byReference.RefusalError(), errCryptoRefundNeedsCode)
		// a code of no payment finds nothing
		unknown, err := CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{RefundCode: model.FormatCryptoRefundCode(model.NewCryptoRefundSecret())}, cryptoRefundTestPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, unknown.State, CryptoRefundStateRefused)

		// the plan's code finds the invoice and its renewal, on its network
		target := CryptoRefundTarget{RefundCode: strings.ToLower(payments.planRefundCode)}
		dryRun, err := CryptoOperatorPlanRefund(ctx, target, cryptoRefundTestPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, dryRun.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, *dryRun.Target.IntentId, payments.planIntentId)
		connect.AssertEqual(t, dryRun.PastUnlink, true)
		connect.AssertEqual(t, dryRun.NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, len(dryRun.Renewals), 1)
		connect.AssertEqual(t, dryRun.Renewals[0].NetworkId, payments.planNetworkId)
		connect.AssertEqual(t, dryRun.ReceivedAtomic, model.GetCryptoPaymentIntent(ctx, payments.planIntentId).AmountAtomic)
		// the digest and the audit name the invoice, never the code
		connect.AssertEqual(t, strings.Contains(dryRun.Target.String(), payments.planRefundCode), false)

		committed, err := CryptoOperatorCommitRefund(operatorSession, target, cryptoRefundTestPayout, "", dryRun.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, committed.State, CryptoRefundStateRefunded)
		connect.AssertEqual(t, committed.EndedNetworkIds, []server.Id{payments.planNetworkId})
		connect.AssertEqual(t, model.IsProNetwork(ctx, payments.planNetworkId), false)
		connect.AssertEqual(t, model.GetCryptoPaymentIntent(ctx, payments.planIntentId).RefundedAt != nil, true)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefunded, payments.planIntentId.String()), 1)
		connect.AssertEqual(t, countPaymentReconciliationEventRows(t, ctx, model.SubscriptionMarketMonero, model.PaymentReconcileActionRefundedRenewal, dryRun.Renewals[0].TransactionId), 1)
		// once
		again, err := CryptoOperatorPlanRefund(ctx, target, cryptoRefundTestPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, again.State, CryptoRefundStateRefused)

		// the data code's code voids the code, unredeemed, which then redeems
		// nowhere
		codeStatus, err := CryptoPaymentStatus(&CryptoPaymentStatusArgs{IntentId: payments.codeIntentId.String(), StatusToken: payments.codeStatusToken}, session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, codeStatus.BalanceCode != "", true)
		codeRefund, err := CryptoOperatorRefundByCode(operatorSession, payments.codeRefundCode, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, codeRefund.Intent.IntentId, payments.codeIntentId)
		redeemed, err := model.RedeemBalanceCode(&model.RedeemBalanceCodeArgs{Secret: codeStatus.BalanceCode, NetworkId: payments.packNetworkId}, ctx)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, redeemed.Error != nil, true)

		// the gift order's code refunds its unredeemed codes
		giftRefund, err := CryptoOperatorRefundByCode(operatorSession, payments.giftRefundCode, cryptoRefundTestPayout)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, giftRefund.Gift.Refunded, 2)

		// an old endpoint's data pack, by its code: the pack's data ends
		packRefund, err := CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{RefundCode: payments.oldPackRefundCode}, cryptoRefundTestSolanaPayout, "")
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, packRefund.State, CryptoRefundStateRefund)
		connect.AssertEqual(t, packRefund.Target.SolanaReference, payments.oldPackReference)
		connect.AssertEqual(t, len(packRefund.Balances), 1)
		connect.AssertEqual(t, packRefund.Balances[0].NetworkId, payments.oldPackNetworkId)
		packCommitted, err := CryptoOperatorCommitRefund(operatorSession, CryptoRefundTarget{RefundCode: payments.oldPackRefundCode}, cryptoRefundTestSolanaPayout, "", packRefund.Digest)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, packCommitted.State, CryptoRefundStateRefunded)
		connect.AssertEqual(t, packCommitted.EndedNetworkIds, []server.Id{payments.oldPackNetworkId})
		connect.AssertEqual(t, cryptoRefundTestBalanceEnd(t, ctx, packRefund.Balances[0].BalanceId).After(server.NowUtc()), false)
	})
}

// The accounting totals: the credited and received amounts by coin and day,
// the old endpoints' payments by day, the pay-in sweep's week, and what the
// subscription metrics count of the crypto markets.
type cryptoUnlinkTestTotals struct {
	// "<asset> <day>" -> "<count> <credited usd> <amount> <received>"
	Invoices map[string]string
	// "<day>" -> "<count> <quoted usd micro>"
	SolanaPayments map[string]string
	// "<market>" -> "<count> <revenue>"
	Renewals map[string]string
	// "<pro> <byte count>" -> "<count> <revenue> <subsidy>"
	Balances map[string]string
	// "<asset>" -> "<count> <amount> <usd>"
	PayinWeek map[string]string
	// the subscription metrics' revenue, accounts and data packs
	Forecast    map[model.SubscriptionMetricsStoreWindow]float64
	Recurring   map[model.SubscriptionMetricsStoreWindow]float64
	Active      map[string]int64
	NewPaid     map[model.SubscriptionMetricsStoreWindow]int64
	DataPacks   map[model.SubscriptionMetricsDataPackWindow]int64
	DataPackGib map[model.SubscriptionMetricsDataPackWindow]int64
}

func cryptoUnlinkTestReadTotals(t testing.TB, ctx context.Context, now time.Time) *cryptoUnlinkTestTotals {
	t.Helper()
	totals := &cryptoUnlinkTestTotals{
		Invoices:       map[string]string{},
		SolanaPayments: map[string]string{},
		Renewals:       map[string]string{},
		Balances:       map[string]string{},
		PayinWeek:      map[string]string{},
	}
	read := func(sql string, into map[string]string) {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, sql)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var key, value string
					server.Raise(result.Scan(&key, &value))
					into[key] = value
				}
			})
		})
	}
	read(`
		SELECT intent.asset || ' ' || to_char(date_trunc('day', intent.credited_at), 'YYYY-MM-DD'),
			count(*)::text || ' ' || sum(intent.credited_usd_nano_cents)::text || ' ' || sum(intent.amount_atomic)::text || ' ' ||
			COALESCE(sum((SELECT sum(receipt.amount_atomic) FROM crypto_payment_receipt receipt WHERE receipt.intent_id = intent.intent_id AND receipt.state = 'credited')), 0)::text
		FROM crypto_payment_intent intent
		WHERE intent.credited_at IS NOT NULL
		GROUP BY 1
	`, totals.Invoices)
	read(`
		SELECT to_char(date_trunc('day', intent.created_at), 'YYYY-MM-DD'),
			count(*)::text || ' ' || sum(round(intent.expected_amount_usd * 1000000))::text
		FROM solana_payment_intent intent
		WHERE intent.tx_signature IS NOT NULL
		GROUP BY 1
	`, totals.SolanaPayments)
	read(`
		SELECT market, count(*)::text || ' ' || sum(net_revenue_nano_cents)::text
		FROM subscription_renewal
		GROUP BY market
	`, totals.Renewals)
	read(`
		SELECT pro::text || ' ' || start_balance_byte_count::text,
			count(*)::text || ' ' || sum(net_revenue_nano_cents)::text || ' ' || sum(subsidy_net_revenue_nano_cents)::text
		FROM transfer_balance
		GROUP BY 1
	`, totals.Balances)
	weekStart := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -((int(now.UTC().Weekday()) + 6) % 7))
	for asset, total := range model.GetPayinCreditedTotals(ctx, model.CryptoAssets, weekStart, weekStart.AddDate(0, 0, 7)) {
		totals.PayinWeek[asset] = fmt.Sprintf("%d %s %s", total.Count, total.AmountAtomic, total.UsdValueNanoCents)
	}
	snapshot := model.LoadSubscriptionMetricsSnapshot(ctx, now)
	connect.AssertEqual(t, snapshot.RevenueLoaded, true)
	totals.Forecast = snapshot.NewForecastRevenueUsd
	totals.Recurring = snapshot.RecurringRevenueUsd
	totals.Active = snapshot.ActiveAccounts
	totals.NewPaid = snapshot.NewPaidAccounts
	totals.DataPacks = snapshot.DataPackFulfillments
	totals.DataPackGib = snapshot.DataPackBytes
	return totals
}

// The unlink of payments whose clients showed the refund code, once they are
// final (owner decision 31), moves no accounting total: the credited and
// received amounts by coin and day, the old endpoints' payments by day, the
// renewals' and balances' revenue, the pay-in sweep's week, and the
// subscription metrics' revenue, accounts and data packs. Until final the
// job leaves them linked. A plan credited and unlinked in one scan adds
// exactly its own amounts.
func TestCryptoUnlinkKeepsAccountingTotals(t *testing.T) {
	skipWithoutProYml(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		wallet, taskSession := cryptoUnlinkTestRail(t, ctx)

		// credited and not final yet: linked
		linked := cryptoUnlinkTestPay(t, ctx, wallet, taskSession, "unlinktotals")
		connect.AssertEqual(t, *model.GetCryptoPaymentIntent(ctx, linked.planIntentId).NetworkId, linked.planNetworkId)
		connect.AssertEqual(t, model.GetSolanaPaymentIntent(ctx, linked.oldPlanReference).NetworkId, linked.oldPlanNetworkId)
		connect.AssertEqual(t, len(cryptoUnlinkTestLinks(t, ctx, linked.values)) != 0, true)
		// and the pack's note as an older build owed it, keyed by its invoice
		cryptoDbExec(ctx, `DELETE FROM account_message_outbox WHERE network_id = $1`, linked.packNetworkId)
		cryptoUnlinkTestOldNote(t, ctx, linked.packNetworkId, "crypto_data_pack/"+linked.packIntentId.String())

		now := server.NowUtc()
		before := cryptoUnlinkTestReadTotals(t, ctx, now)
		connect.AssertEqual(t, len(before.Invoices) != 0, true)
		connect.AssertEqual(t, len(before.SolanaPayments) != 0, true)

		// not final: the job leaves them linked
		result, err := RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 0)
		connect.AssertEqual(t, result.SolanaUnlinked, 0)
		connect.AssertEqual(t, cryptoUnlinkTestReadTotals(t, ctx, now), before)

		// final: the plan, the pack, the code, the USDC plan and the gift
		// order's invoice; the old endpoints' plan and pack
		result = cryptoUnlinkTestFinal(t, ctx, taskSession)
		connect.AssertEqual(t, result.Unlinked, 5)
		connect.AssertEqual(t, result.SolanaUnlinked, 2)

		after := cryptoUnlinkTestReadTotals(t, ctx, now)
		connect.AssertEqual(t, after, before)
		// a second run finds nothing left
		result, err = RunCryptoPaymentUnlink(taskSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, result.Unlinked, 0)
		connect.AssertEqual(t, result.SolanaUnlinked, 0)
		connect.AssertEqual(t, cryptoUnlinkTestReadTotals(t, ctx, now), before)

		// every link is gone, the code's buyer still reads the code, and the
		// refund codes find what the payments bought
		linked.redeemCode(t, ctx, "unlinktotals")
		connect.AssertEqual(t, cryptoUnlinkTestLinks(t, ctx, linked.values), []string{})
		connect.AssertEqual(t, cryptoUnlinkTestRows(t, ctx, linked.values.derivable, nil), []string{})
		for refundCode, payout := range map[string]string{
			linked.planRefundCode:    cryptoRefundTestPayout,
			linked.packRefundCode:    cryptoRefundTestPayout,
			linked.codeRefundCode:    cryptoRefundTestPayout,
			linked.usdcRefundCode:    cryptoRefundTestSolanaPayout,
			linked.oldPlanRefundCode: cryptoRefundTestSolanaPayout,
			linked.oldPackRefundCode: cryptoRefundTestSolanaPayout,
		} {
			plan, err := CryptoOperatorPlanRefund(ctx, CryptoRefundTarget{RefundCode: refundCode}, payout, "")
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, plan.State, CryptoRefundStateRefund)
			connect.AssertEqual(t, plan.NothingFound, "")
			connect.AssertEqual(t, len(plan.Renewals)+len(plan.Balances), 1)
		}
		// the pack's note, keyed by its balance now
		connect.AssertEqual(t, cryptoUnlinkTestNoteKeys(t, ctx, linked.packNetworkId), []string{
			model.AccountMessageKey(model.SubscriptionDataAppliedTemplateName, model.CryptoDataAppliedNoteKey(cryptoUnlinkTestPackBalance(t, ctx, linked.packNetworkId))),
		})
		before = cryptoUnlinkTestReadTotals(t, ctx, now)

		// a plan paid deep enough to be final at once, credited and unlinked
		// in one scan, adds exactly its own amounts, under its coin and day
		networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "unlinktotalsnew")
		plan, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetXmr, Plan: model.SolanaPlanYearly, ShowsRefundCode: true}, clientSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, plan.Error, (*CryptoPaymentError)(nil))
		cryptoUnlinkTestPayXmr(t, ctx, wallet, taskSession, plan.IntentId, "tx-unlinktotals-new", 990)
		intent := model.GetCryptoPaymentIntent(ctx, server.RequireParseId(plan.IntentId))
		connect.AssertEqual(t, intent.NetworkId, (*server.Id)(nil))
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		grown := cryptoUnlinkTestReadTotals(t, ctx, now)
		key := model.CryptoAssetXmr + " " + intent.CreditedAt.Format("2006-01-02")
		var count, usd, amount, received int64
		if previous, ok := before.Invoices[key]; ok {
			_, err := fmt.Sscan(previous, &count, &usd, &amount, &received)
			connect.AssertEqual(t, err, nil)
		}
		connect.AssertEqual(t, grown.Invoices[key], fmt.Sprintf("%d %d %d %d", count+1, usd+intent.PriceUsdNanoCents, amount+intent.AmountAtomic, received+intent.AmountAtomic))
		var renewals, revenue int64
		if previous, ok := before.Renewals[model.SubscriptionMarketMonero]; ok {
			_, err := fmt.Sscan(previous, &renewals, &revenue)
			connect.AssertEqual(t, err, nil)
		}
		connect.AssertEqual(t, grown.Renewals[model.SubscriptionMarketMonero], fmt.Sprintf("%d %d", renewals+1, revenue+intent.PriceUsdNanoCents))
		connect.AssertEqual(t, grown.SolanaPayments, before.SolanaPayments)
	})
}

// Adds a data pack's applied note as an older build's credit owed it, keyed by
// the payment.
func cryptoUnlinkTestOldNote(t testing.TB, ctx context.Context, networkId server.Id, key string) {
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		connect.AssertEqual(t, addAccountMessageInTx(ctx, tx, &accountMessage{
			key:       key,
			networkId: &networkId,
			userAuth:  "unlinknote@synthetic.example",
			template: &SubscriptionDataAppliedTemplate{
				BalanceByteCount: model.Tib,
				NetworkName:      "unlinktotalspack",
			},
		}), true)
	})
}

// The outbox keys of a network's messages.
func cryptoUnlinkTestNoteKeys(t testing.TB, ctx context.Context, networkId server.Id) (keys []string) {
	t.Helper()
	keys = []string{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT message_key FROM account_message_outbox WHERE network_id = $1 ORDER BY message_key`, networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var key string
				server.Raise(result.Scan(&key))
				keys = append(keys, key)
			}
		})
	})
	return
}

// The balance of a network's one data pack bought with a coin: the one that
// carries a payment's purchase token, linked or unlinked.
func cryptoUnlinkTestPackBalance(t testing.TB, ctx context.Context, networkId server.Id) (balanceId server.Id) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT balance_id FROM transfer_balance
				WHERE network_id = $1 AND NOT pro
				  AND (purchase_token LIKE 'crypto/%' OR purchase_token LIKE 'solana_data_pack/%')
			`,
			networkId,
		).Scan(&balanceId))
	})
	return
}

// cryptoTestShowRefundCode gives an invoice a test stored without the api the
// refund secret of an invoice made with shows_refund_code, so its credit
// unlinks it, and returns the secret.
func cryptoTestShowRefundCode(t testing.TB, ctx context.Context, intent *model.CryptoPaymentIntent) []byte {
	t.Helper()
	secret := model.NewCryptoRefundSecret()
	cryptoDbExec(ctx, `UPDATE crypto_payment_intent SET refund_secret = $2 WHERE intent_id = $1`, intent.IntentId, secret)
	intent.RefundSecret = secret
	return secret
}
