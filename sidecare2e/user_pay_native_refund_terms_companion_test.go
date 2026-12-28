//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
)

const nativePay2Witness = "PAY2_NATIVE_REFUND_TERMS_COMPANION "
const nativePay2Facts = "sdk_redeem=1 cli_redeem_replay=1 terms_receipts=1 paid_search_debits=1 partial_refunds=1 cutoff_refusals=1 cutoff_refunds=1"

// The native companion uses the stock daemon and terminal to confirm the
// published terms and make the refund. It does not run the canonical PAY-2
// selector, start a search provider, or book an enclave running interval.
func TestE2eUserPay2NativeRefundTerms(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	closing := newPayStripeClose(t, "PAY-2")
	binary, clientSettings, domain := userPayNativeHosts(t, "the native payment fixture")

	complete := false
	child, parent := runComputeLedgerStripeTestWithWorld(t, nil, func(t testing.TB) *computeLedgerWorld {
		settings := DefaultWorldSettings()
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		closing.join(settings)
		configureComputeLedgerWorld(settings, domain)
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		if err := world.Start(worldBlockComputeLedger); err != nil {
			world.Close()
			t.Fatalf("start hosted compute on the synthetic domain: %v", err)
		}
		return world
	}, func(ctx context.Context, world *computeLedgerStripeFixture) {
		checkPay2NativeRefundAndTerms(ctx, world, run, binary, clientSettings, closing)
		complete = true
	})
	if !parent {
		if !complete {
			t.Fatal("the private child did not complete the native journey")
		}
		fmt.Println(nativePay2Witness + nativePay2Facts)
		run.qualify(t, nil, false)
		return
	}
	count := 0
	for line := range strings.SplitSeq(string(child), "\n") {
		if facts, ok := strings.CutPrefix(line, nativePay2Witness); ok {
			if facts != nativePay2Facts {
				t.Fatal("the private child returned an invalid native payment witness")
			}
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the private child emitted %d native payment witnesses, want one", count)
	}
	t.Log(nativePay2Witness + nativePay2Facts)
	run.qualify(t, child, true)
}

// Redeems a code in the app, agrees to the search terms at the stock terminal, and spends and refunds there: what a
// search left of the first pack goes back to its card, and a pack at its 30th day stays.
func checkPay2NativeRefundAndTerms(ctx context.Context, world *computeLedgerStripeFixture, run *userPayRun, binary string, clientSettings *sidecar.SidecarSettings,
	closing *caseClose) {
	t := world.t
	t.Helper()
	clause := computemodel.ComputeTermsClauseText{
		Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1,
		Text: "Private search terms for the attended synthetic funding journey.",
	}
	defer handler.InstallComputeTermsPublicationForTest(nil, clause)()
	settings := DefaultWorldTeamSettings()
	settings.Name = "pay2-native-refund-terms"
	settings.OwnerDeviceCount = 1
	settings.OwnerDeviceSettings = world.configureStripeBuyer
	settings.Tags = nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	note := closing.tierNote(ctx, t, team.WorldNetwork)
	owner := team.Owner.Devices()[0]
	profile := newUserStartSelectionProfile(t, binary, world.World, clientSettings, t.TempDir())
	native := startUserStartSelectionDaemon(ctx, t, profile)
	defer native.close()
	if err := native.waitReady(ctx); err != nil {
		t.Fatalf("start the stock payment daemon: %v", err)
	}
	runUserStartSelectionTerminal(ctx, t, native, profile.dir, "unlock", "pass: ", "pay2-fixture-passphrase")
	binding := enrollUserStartSelectionNetwork(ctx, t, native, world.World, team.WorldNetwork, team.Owner.Root)
	approveUserStartSelectionDevice(ctx, t, owner, binding, team.Owner.MemberId)
	awaitUserStartSelectionNetworks(ctx, t, native, binding)
	if err := owner.Follower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("read the signed native admission: %v", err)
	}
	world.awaitApiProjection(ctx, owner)
	networkId := sidecar.Id(team.NetworkId)
	if id := owner.Sidecar().Identity(); id == nil || id.NetworkId != networkId || id.SidecarId == binding.SidecarId || owner.MemberId != team.Owner.MemberId {
		t.Fatal("the signed readback requires an independent enrolled device of the same Owner")
	}
	reader := world.client(owner)
	computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: networkId})
	search := computeservice.NewComputeSearchLedger(world.env, world.settings)

	t.Setenv("XDG_RUNTIME_DIR", native.dir)
	desktopSettings := sdk.DefaultSidecarSettings()
	desktopSettings.Instance = "s5"
	app, err := sdk.NewSidecarRemote(nil, desktopSettings)
	if err != nil {
		t.Fatalf("open the desktop SDK on stock ur: %v", err)
	}
	defer closeUserStartSelectionRemote(t, app)
	if err := s5Wait(ctx, func() error {
		if id := app.GetSidecarId(); id == nil || id.String() != binding.SidecarId.String() {
			return errors.New("the SDK has not read the enrolled daemon identity")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	const promoValue = 5 * computeLedgerCredit
	campaign := world.promo(ctx, promoValue)
	run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
	if campaign == nil || len(campaign.Code) < 4 {
		t.Fatal("the operator did not issue a private campaign")
	}
	checkUserPay2AgentRedeem(ctx, t, native, campaign.Code)
	world.checkPromoCredit(ctx, reader, nil, 0)
	promoAt := world.clock.Now()
	expires := promoAt.Add(30 * 24 * time.Hour)
	value, err := app.Compute().Redeem(campaign.Code)
	var redeemed struct {
		sidecar.ComputeRedemption
		sidecar.DaemonComputeRefusalReply
	}
	if err != nil || json.Unmarshal([]byte(value), &redeemed) != nil || redeemed.Refusal != nil ||
		redeemed.LotId == (sidecar.Id{}) || redeemed.CreditNanoUsd != promoValue || !redeemed.ExpireTime.Equal(expires) {
		t.Fatal("the real remote app SDK did not redeem one five-credit 30-day lot")
	}
	promoBeforeReplay := readPay2NativeWallet(ctx, t, reader, promoValue, promoValue, 0)
	output, _, err := pay2NativeAnswer(ctx, t, native, "Redeem the promotion code …"+campaign.Code[len(campaign.Code)-4:],
		"for this network? [y/N] ", "yes", "redeem", campaign.Code)
	if err != nil || strings.Contains(output, campaign.Code) ||
		!strings.Contains(output, fmt.Sprintf("redeemed   %s of promotional credit, lot %s", sidecar.ComputeMoneyText(promoValue), redeemed.LotId)) ||
		!strings.Contains(output, "lapses     "+expires.UTC().Format(time.RFC3339)) {
		t.Fatalf("the native campaign replay did not show the same lot and expiry: %v", err)
	}
	if after := readPay2NativeWallet(ctx, t, reader, promoValue, promoValue, 0); after.Version != promoBeforeReplay.Version {
		t.Fatal("native redemption replay duplicated or changed the original credit")
	}
	terms := readPay2NativeTerms(ctx, t, native, clause)
	requireUserPay2TermsAcceptance(t, "native CLI before confirmation", terms, nil, false)
	if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || accepted {
		t.Fatalf("the ledger started with unintended search consent: %t, %v", accepted, err)
	}
	const termsPrompt = "Accept this clause for the network, so its searches run under it? [y/N] "
	checkUserPay2AgentTerms(ctx, t, native, clause.Text, termsPrompt)
	pay2NativeNoTty(ctx, t, native, "terms", "accept")
	if _, stderr, err := pay2NativeAnswer(ctx, t, native, clause.Text, termsPrompt, "no", "terms", "accept"); err == nil || !strings.Contains(stderr, "nothing was recorded") {
		t.Fatalf("declining the displayed clause must refuse confirmation: %v", err)
	}
	view, err := reader.Terms(ctx)
	if err != nil || view == nil {
		t.Fatalf("read the declined clause on the independent device: %v", err)
	}
	requireUserPay2TermsAcceptance(t, "independent Owner after declining", view, nil, false)
	acceptedAt := world.clock.Now()
	output, _, err = pay2NativeAnswer(ctx, t, native, clause.Text, termsPrompt, "yes", "terms", "accept")
	if err != nil || !strings.Contains(output, fmt.Sprintf("accepted    web_search version %d, by member %s, %s",
		clause.Version, team.Owner.MemberId, acceptedAt.UTC().Format(time.RFC3339))) {
		t.Fatalf("the terminal must show the accepted version, member and time: %v", err)
	}
	want := &sidecar.ComputeTermsAcceptance{Clause: sidecar.ComputeTermsClauseWebSearch, Version: clause.Version, MemberId: team.Owner.MemberId, AcceptTime: acceptedAt}
	view, err = reader.Terms(ctx)
	if err != nil || view == nil {
		t.Fatalf("read the recorded terms on the independent device: %v", err)
	}
	requireUserPay2TermsAcceptance(t, "independent Owner after confirmation", view, want, true)
	world.clock.Advance(time.Second)
	replay, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	rendered, err := runUserCliWithoutTty(native.command(replay, "compute", "terms", "accept"))
	if err != nil || !strings.Contains(string(rendered), fmt.Sprintf("version %d stands accepted", clause.Version)) {
		t.Fatalf("the current acceptance did not replay without a second prompt: %v", err)
	}
	requireUserPay2TermsAcceptance(t, "native CLI after advancing the clock and replaying", readPay2NativeTerms(ctx, t, native, clause), want, true)
	if accepted, err := search.ClauseAccepted(ctx, networkId); err != nil || !accepted {
		t.Fatalf("the production ledger did not read the attended acceptance: %t, %v", accepted, err)
	}

	checkPay2NativeFunding(ctx, world, native, reader, search, networkId, binding.SidecarId, team.Owner.MemberId, &redeemed.ComputeRedemption, promoAt)
	checkPay2NativeRefundCutoff(ctx, world, native, reader)
	// the promotion and three packs of 10 credits, of which one search drew 2: the first pack's rest and the last pack went
	// back to their cards, and the pack in between stayed at its 30th day
	const pack = 10 * computeLedgerCredit
	const searched = 2 * computeLedgerCredit
	closing.expectWallets(ctx, t, &payWallet{
		network: team.WorldNetwork, credited: promoValue + 3*pack, givenBack: 2*pack - searched, files: []*caseRepoFile{note},
		kindSpent:  map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindWebSearch: searched},
		statements: []string{"repo_create(directory)", "repo_create", "repo_grant", "sidecar_admit"},
		others:     map[sidecar.Id]string{binding.SidecarId: "terminal"},
		status: func(ctx context.Context) (string, error) {
			said, err := native.command(ctx, "compute", "status").Output()
			return string(said), err
		},
	})
	// while the stock daemon still runs, whose terminal says the balance
	closing.finish(ctx, t)
}

func checkPay2NativeFunding(ctx context.Context, world *computeLedgerStripeFixture, native *s5NativeUr, reader *sidecar.ComputeClient,
	search computeservice.ComputeSearchLedger, networkId, deviceId, memberId sidecar.Id, promo *sidecar.ComputeRedemption, promoAt time.Time) {
	t := world.t
	t.Helper()
	const spend = 2 * computeLedgerCredit
	const paidCredits = 10
	const paidAmount = paidCredits * computeLedgerCredit
	const remainder = paidAmount - spend
	promoValue := promo.CreditNanoUsd
	requestId := sidecar.NewId()
	opKey, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, networkId, requestId, 1, world.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	hold := &computeservice.ComputeSearchHoldRequest{NetworkId: networkId, RequestId: requestId, Attempt: 1, OpKey: opKey,
		Minute: minute, SidecarId: deviceId, MemberId: &memberId, CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: spend}
	before := readPay2NativeWallet(ctx, t, reader, promoValue, promoValue, 0)
	answer, err := search.Hold(ctx, hold)
	if err != nil || answer == nil || answer.Admitted || answer.Finished || answer.Refusal == nil ||
		answer.OpKey != hold.OpKey || answer.Refusal.Code != computeservice.ComputeRefusalInsufficientQuota || answer.Refusal.Reason != string(computeledger.ComputeRefusalBalance) {
		t.Fatalf("the ledger did not refuse promotional search funding: %+v, %v", answer, err)
	}
	if row, err := computemodel.ComputeOpGet(world.env, ctx, networkId, opKey); row != nil || !errors.Is(err, computemodel.ErrComputeOpNotFound) {
		t.Fatalf("refused funding left an operation or could not be audited: %+v, %v", row, err)
	}
	if readPay2NativeWallet(ctx, t, reader, promoValue, promoValue, 0).Version != before.Version {
		t.Fatal("refused funding changed the wallet version")
	}
	intent, paid := world.purchase(ctx, reader, &sidecar.ComputeCheckoutArgs{Credits: paidCredits})
	if paid.LotId == promo.LotId {
		t.Fatal("the signed capture and promotion did not produce distinct lots")
	}
	answer, err = search.Hold(ctx, hold)
	if err != nil || answer == nil || !answer.Admitted || answer.Finished || answer.Refusal != nil || answer.OpKey != hold.OpKey {
		t.Fatalf("the same search ledger operation did not hold after signed paid funding: %+v, %v", answer, err)
	}
	readPay2NativeWallet(ctx, t, reader, promoValue+paidAmount, promoValue, spend)
	// This is a synthetic accounting outcome, not an external search result.
	settle := &computeservice.ComputeSearchSettleRequest{NetworkId: networkId, OpKey: opKey,
		Outcome: &computemodel.ComputeOpOutcome{AmountNanoUsd: spend, CostNanoUsd: spend / 2,
			Units: computemodel.ComputeUnits{Searches: 1}, EndTime: minute, SettleTime: world.clock.Now()}}
	for _, want := range []computeledger.ComputeSettleState{computeledger.ComputeSettleSettled, computeledger.ComputeSettleRepeat} {
		if got, err := search.Settle(ctx, settle); err != nil || got != want {
			t.Fatalf("search settlement = %q, want %q: %v", got, want, err)
		}
	}
	world.book(ctx, networkId, 1)
	before = readPay2NativeWallet(ctx, t, reader, promoValue+remainder, promoValue, 0)
	const refunds = "POST /v1/refunds"
	pay2NativeNoTty(ctx, t, native, "refund", paid.LotId.String())
	checkUserPay2AgentRefund(ctx, t, native, paid.LotId)
	if _, stderr, err := pay2NativeRefund(ctx, t, native, paid.LotId, "no"); err == nil || !strings.Contains(stderr, "nothing was refunded") {
		t.Fatalf("declining a native refund did not refuse confirmation: %v", err)
	}
	if readPay2NativeWallet(ctx, t, reader, promoValue+remainder, promoValue, 0).Version != before.Version || world.stripe.RequestCount(refunds) != 0 {
		t.Fatal("unconfirmed refund changed the ledger or called Stripe")
	}
	want := fmt.Sprintf("refunded   %s of lot %s to its card", sidecar.ComputeMoneyText(remainder), paid.LotId)
	pay2NativeRequireRefund(ctx, t, native, paid.LotId, want)
	after := readPay2NativeWallet(ctx, t, reader, promoValue, promoValue, 0)
	deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
	pay2NativeRequireRefund(ctx, t, native, paid.LotId, want)
	if world.stripe.RequestCount(refunds) != 1 || readPay2NativeWallet(ctx, t, reader, promoValue, promoValue, 0).Version != after.Version {
		t.Fatal("native replay or signed webhook changed the refund or called Stripe again")
	}
	world.checkCharge(intent, paidAmount, remainder)
	charges, err := reader.Charges(ctx, "")
	if err != nil || charges == nil || charges.NextCursor != "" || len(charges.Charges) != 1 ||
		charges.Charges[0] == nil || charges.Charges[0].Charge == nil {
		t.Fatalf("independent Owner did not read one retained search debit: %v", err)
	}
	charge := charges.Charges[0].Charge
	if charge.ChargeId != opKey || charge.Kind != sidecar.ComputeChargeKindWebSearch || charge.SidecarId != deviceId ||
		charge.MemberId == nil || *charge.MemberId != memberId || charge.AmountNanoUsd != spend || charge.Units.Searches != 1 {
		t.Fatalf("original search debit lost its paid amount or attribution: %+v", charge)
	}
	promoLot := readPay2NativeLot(ctx, t, reader, promoAt, promo.LotId)
	paidLot := readPay2NativeLot(ctx, t, reader, paid.CreateTime, paid.LotId)
	if promoLot.Kind != sidecar.ComputeLotKindPromotion || promoLot.Market != sidecar.ComputeMarketPromotion ||
		promoLot.AmountNanoUsd != promoValue || promoLot.RemainingNanoUsd != promoValue || promoLot.ExpireTime == nil ||
		!promoLot.ExpireTime.Equal(promo.ExpireTime) || promoLot.ReversedTime != nil || promoLot.LapsedNanoUsd != nil ||
		paidLot.Kind != sidecar.ComputeLotKindPurchase || paidLot.Market != sidecar.ComputeMarketStripe ||
		paidLot.AmountNanoUsd != paidAmount || paidLot.RemainingNanoUsd != 0 {
		t.Fatal("independent statement did not preserve the separate paid and promotional lots after refund")
	}
}

func checkPay2NativeRefundCutoff(ctx context.Context, world *computeLedgerStripeFixture, native *s5NativeUr, reader *sidecar.ComputeClient) {
	t := world.t
	t.Helper()
	const cutoff = 30 * 24 * time.Hour
	if world.settings.RefundWindow != cutoff {
		t.Fatalf("refund window is %s, want %s", world.settings.RefundWindow, cutoff)
	}
	const credits = 10
	const amount = credits * computeLedgerCredit
	const refunds = "POST /v1/refunds"
	request := &sidecar.ComputeCheckoutArgs{Credits: credits}
	world.clock.Advance(time.Millisecond)
	expiredIntent, expired := world.purchase(ctx, reader, request)
	world.clock.Advance(time.Millisecond)
	eligibleIntent, eligible := world.purchase(ctx, reader, request)
	if eligible.LotId == expired.LotId || eligible.CreateTime.Sub(expired.CreateTime) != time.Millisecond {
		t.Fatal("the deadline fixture needs two separate paid lots one millisecond apart")
	}
	world.clock.AdvanceTo(expired.CreateTime.Add(cutoff))
	before, err := reader.Balance(ctx)
	if err != nil || before == nil {
		t.Fatalf("read the independent wallet at the cutoff: %v", err)
	}
	if _, stderr, err := pay2NativeRefund(ctx, t, native, expired.LotId, "yes"); err == nil || !strings.Contains(stderr, "refused: not_refundable") {
		t.Fatalf("refund at exactly 30 days did not give the native not_refundable refusal: %v", err)
	}
	if after, err := reader.Balance(ctx); err != nil || after == nil || after.Version != before.Version ||
		after.BalanceNanoUsd != before.BalanceNanoUsd || world.stripe.RequestCount(refunds) != 1 {
		t.Fatalf("refusing the expired lot mutated the wallet or made another Stripe refund: %v", err)
	}
	pay2NativeRequireRefund(ctx, t, native, eligible.LotId, fmt.Sprintf("refunded   %s of lot %s to its card", sidecar.ComputeMoneyText(amount), eligible.LotId))
	deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
	if got := world.stripe.RequestCount(refunds); got != 2 {
		t.Fatalf("refund one millisecond before the second deadline left %d total processor refunds, want two", got)
	}
	world.checkCharge(expiredIntent, amount, 0)
	world.checkCharge(eligibleIntent, amount, amount)
	if got := readPay2NativeLot(ctx, t, reader, expired.CreateTime, expired.LotId); got.RemainingNanoUsd != amount {
		t.Fatal("the expired lot's original paid credit was removed")
	}
	if got := readPay2NativeLot(ctx, t, reader, eligible.CreateTime, eligible.LotId); got.RemainingNanoUsd != 0 {
		t.Fatal("the timely refund did not remove the refunded paid credit")
	}
}

func readPay2NativeWallet(ctx context.Context, t testing.TB, client *sidecar.ComputeClient, balance, promo, held int64) *sidecar.ComputeBalance {
	t.Helper()
	view, err := client.Balance(ctx)
	if err != nil || view == nil || view.BalanceNanoUsd != balance || view.AvailableNanoUsd != balance-held ||
		view.PromoNanoUsd != promo || view.HeldNanoUsd != held {
		t.Fatalf("the independent wallet did not show balance=%d promo=%d held=%d: %+v, %v", balance, promo, held, view, err)
	}
	return view
}

func readPay2NativeLot(ctx context.Context, t testing.TB, client *sidecar.ComputeClient, when time.Time, id sidecar.Id) *sidecar.ComputeLotRow {
	t.Helper()
	month := when.UTC().Format("2006-01")
	statement, err := client.Statement(ctx, month)
	if err != nil || statement == nil || statement.Month != month {
		t.Fatalf("read the independent statement for %s: %v", month, err)
	}
	var result *sidecar.ComputeLotRow
	for _, lot := range statement.Lots {
		if lot == nil || lot.LotId != id {
			continue
		}
		if result != nil || !lot.CreateTime.Equal(when) {
			t.Fatal("the statement duplicated the lot or changed its time")
		}
		result = lot
	}
	if result == nil {
		t.Fatal("the original lot was absent from the independent statement")
	}
	return result
}

func readPay2NativeTerms(ctx context.Context, t testing.TB, native *s5NativeUr, clause computemodel.ComputeTermsClauseText) *sidecar.ComputeTerms {
	t.Helper()
	call, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	output, err := native.command(call, "compute", "terms", "--json").Output()
	var terms sidecar.ComputeTerms
	if err != nil || json.Unmarshal(output, &terms) != nil || !terms.MayAccept || terms.TermsVersion != computemodel.ComputeTermsVersion ||
		terms.WebSearchClause == nil || terms.WebSearchClause.Version != clause.Version || terms.WebSearchClause.Text != clause.Text {
		t.Fatalf("the Owner's native terms read did not show the current full clause: %v", err)
	}
	return &terms
}

func pay2NativeNoTty(ctx context.Context, t testing.TB, native *s5NativeUr, args ...string) {
	t.Helper()
	call, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	cmd := native.command(call, append([]string{"compute"}, args...)...)
	cmd.Stdin = strings.NewReader("yes\n")
	if output, err := runUserCliWithoutTty(cmd); err == nil || !strings.Contains(string(output), "only from /dev/tty") {
		t.Fatalf("native compute %s accepted stdin or did not report the missing terminal: %v", args[0], err)
	}
}

func pay2NativeAnswer(ctx context.Context, t testing.TB, native *s5NativeUr, displayed, prompt, answer string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	call, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	cmd := native.command(call, append([]string{"compute"}, args...)...)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	output, err := answerUserCliPrompt(t, cmd, displayed, prompt, answer, nil)
	return string(output), diagnostic.String(), err
}

func pay2NativeRefund(ctx context.Context, t testing.TB, native *s5NativeUr, lotId sidecar.Id, answer string) (stdout, stderr string, err error) {
	t.Helper()
	return pay2NativeAnswer(ctx, t, native, "Refund what is unspent of lot "+lotId.String()+" to its card? What it paid for stays charged.",
		"[y/N] ", answer, "refund", lotId.String())
}

func pay2NativeRequireRefund(ctx context.Context, t testing.TB, native *s5NativeUr, id sidecar.Id, want string) {
	t.Helper()
	if output, _, err := pay2NativeRefund(ctx, t, native, id, "yes"); err != nil || !strings.Contains(output, want) {
		t.Fatalf("the native refund did not display the expected lot and amount: %v", err)
	}
}
