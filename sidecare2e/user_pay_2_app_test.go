//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAY-1's and PAY-2's money from the app on a network whose log is on its own devices, where api knows none of them
// (DESIGN-COMPUTE 14.3; D-CACL-9): what api refuses the phone, the app asks once more with the sign-in it keeps.

package sidecare2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
)

// The code api refuses the money call read made, "" where it answered: in the answer of a view and a redemption, in the
// error of a call that answers no JSON.
func userPay2AppRefusal(t testing.TB, what string, read func() (string, error)) string {
	t.Helper()
	word, err := read()
	if err != nil {
		code, refused := strings.CutPrefix(err.Error(), "compute refused: ")
		if !refused {
			t.Errorf("%s failed: %v", what, err)
		}
		return code
	}
	answer := struct {
		Refusal *struct {
			Code string `json:"code"`
		} `json:"refusal"`
	}{}
	if json.Unmarshal([]byte(word), &answer) == nil && answer.Refusal != nil {
		return answer.Refusal.Code
	}
	return ""
}

// One of the app's views, as its screens ask for it, and what api answers a device's own token there.
type userPay2AppView struct {
	name string
	code string
	read func() (string, error)
}

// Each view of the money in the app, and how a member who may not see it is refused.
func userPay2AppViews(compute *sdk.SidecarCompute, month string) []*userPay2AppView {
	return []*userPay2AppView{
		{name: "charges", code: handler.ComputeApiRefusalMayNotSee, read: func() (string, error) { return compute.Charges("") }},
		{name: "statement", code: handler.ComputeApiRefusalMayNotSee, read: func() (string, error) { return compute.Statement(`{"month":"` + month + `"}`) }},
		{name: "spend", code: handler.ComputeApiRefusalConsentedDeviceRequired, read: func() (string, error) { return compute.Spend("") }},
	}
}

// api refuses the phone's own token every view, and answers each once the app gave Compute() the Api that keeps the
// person's sign-in. The caller's app has a compute with none yet.
func checkUserPay2AppViews(t testing.TB, world *userVariantWorld) {
	t.Helper()
	compute, month := world.Phone.app.Compute(), server.NowUtc().Format("2006-01")
	for _, view := range userPay2AppViews(compute, month) {
		if code := userPay2AppRefusal(t, view.name, view.read); code != view.code {
			t.Errorf("api answers the phone's own token its %s with %q, want %q", view.name, code, view.code)
		}
	}
	compute.SetApi(world.Space.GetApi())
	for _, view := range userPay2AppViews(compute, month) {
		if code := userPay2AppRefusal(t, view.name, view.read); code != "" {
			t.Errorf("api refuses the person's sign-in their %s: %s", view.name, code)
		}
	}
}

// Dana, on Community, does her compute money in the app on her phone. She reads the web search clause and accepts it,
// buys 10 credits by card, and sees the purchase and what a call cost her in the charges, the statement and the spend
// view. She redeems a code. Before the app has her sign-in api refuses the phone each of these but the clause, which it may read
// and not accept, and nothing is written.
// An agent on the phone is refused all of it before and after. In a fault run her NAS, which holds the network's store, restarts between the call and the reading.
func TestE2eUserPay2App(t *testing.T) {
	run := readUserPayRun(t, "PAY-2", 1)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "PAY-2", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Dana's code and sign-in go to api, and the case looks for both in the log itself"
	e2eTestEnv().Run(t, func(t testing.TB) {
		const charged, promised = computeLedgerCredit / 4, 3 * computeLedgerCredit
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop, settings.KeepsSignIn = false, true
		settings.Configure = append(settings.Configure, func(worldSettings *WorldSettings) {
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
			closing.join(worldSettings)
		})
		world := newUserVariantBase(t, settings)
		stripe := installTier19Money(t)
		ctx, cancel := world.World.StepContext(t.Context(), settings.OpenTimeout)
		defer cancel()
		// api's environment, as its main sets it, and the catalog its plan sheet reads
		env, err := core.NewProcessEnv("api", world.World.T3().Host())
		if err != nil {
			t.Fatal(err)
		}
		previousEnv := operator.GlobalEnv()
		operator.SetGlobalEnv(env)
		t.Cleanup(func() { operator.SetGlobalEnv(previousEnv) })
		ledger := &computeLedgerWorld{World: world.World, env: env, settings: computemodel.DefaultComputeLedgerSettings()}
		ledger.publishTierCatalog(ctx)
		clause := computemodel.ComputeTermsClauseText{
			Clause: computemodel.ComputeTermsClauseWebSearch, Version: 4, Text: "Synthetic clause Dana reads in the app.",
		}
		defer handler.InstallComputeTermsPublicationForTest(nil, clause)()

		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		networkId := world.NetworkId()
		promo, err := computeledger.ComputeCreatePromo(env, ctx, ledger.settings, computeledger.ComputeRegisteredLedgerSecrets(),
			&computeledger.ComputePromoCreate{Campaign: "pay2-app", AmountNanoUsd: promised, RedeemMaxCount: 1,
				LastDay: server.NowUtc().AddDate(0, 0, 1), ForNetwork: true, CreatedBy: "test-operator", Reason: "a code for Dana's network"})
		if err != nil {
			t.Fatalf("make a promotion code: %v", err)
		}
		// credits go on sale once something of hers can spend them (Q-BAL-13)
		computeledger.RegisterComputeSpendableService("pay-2-app-"+networkId.String(), computeLedgerStripeBuyer{networkId: networkId})

		// The phone's own token names no person here, so api refuses it each act, and reads it the terms with the word that
		// the owner's own sign-in accepts them.
		compute, api := world.Phone.app.Compute(), world.Space.GetApi()
		version := strconv.FormatInt(clause.Version, 10)
		balance := func(label string) *sidecar.ComputeBalance {
			t.Helper()
			word, err := compute.Balance()
			return tierDecode[sidecar.ComputeBalance](t, label, word, err)
		}
		if alone := balance("the balance before the sign-in"); alone.MayBuy || !alone.OwnerSignIn {
			t.Errorf("the phone alone reads its balance as %+v", alone)
		}
		for _, act := range []struct {
			name string
			code string
			run  func() (string, error)
		}{
			{name: "acceptance", code: handler.ComputeApiRefusalRoleRequired, run: func() (string, error) { return "", compute.AcceptTerms(version) }},
			{name: "checkout", code: handler.ComputeApiRefusalMayNotBuy, run: func() (string, error) { return compute.Checkout(`{"credits":10}`) }},
			{name: "redemption", code: handler.ComputeApiRefusalMayNotBuy, run: func() (string, error) { return compute.Redeem(promo.Code) }},
		} {
			if code := userPay2AppRefusal(t, act.name, act.run); code != act.code {
				t.Errorf("api answers the phone's own token the %s with %q, want %q", act.name, code, act.code)
			}
		}
		if count := stripe.RequestCount(userTierCheckoutRoute); count != 0 {
			t.Errorf("a refused purchase opened %d checkouts", count)
		}
		terms := func(label string) *sidecar.ComputeTerms {
			t.Helper()
			word, err := compute.Terms()
			return tierDecode[sidecar.ComputeTerms](t, label, word, err)
		}
		if alone := terms("the terms before the sign-in"); alone.WebSearchClause == nil || alone.WebSearchClause.Text != clause.Text ||
			alone.MayAccept || !alone.OwnerSignIn || alone.SearchAccepted || len(alone.Accepted) != 0 {
			t.Errorf("the phone alone reads the terms as %+v", alone)
		}
		checkUserPay2AppViews(t, world)

		// She reads the clause whole, may accept it, and accepts it once.
		if read := terms("the terms"); read.WebSearchClause == nil || read.WebSearchClause.Text != clause.Text || !read.MayAccept || read.SearchAccepted {
			t.Fatalf("the app shows Dana the terms %+v", read)
		}
		for range 2 {
			if err := compute.AcceptTerms(version); err != nil {
				t.Fatalf("accept the clause in the app: %v", err)
			}
		}
		if read := terms("the accepted terms"); !read.SearchCurrent || len(read.Accepted) != 1 || read.Accepted[0].Version != clause.Version ||
			read.Accepted[0].MemberId != world.Network.MemberId() {
			t.Fatalf("the app shows what Dana accepted as %+v", read)
		}

		// She may buy, pays at the checkout the app opened, and has the credits.
		if read := balance("the balance"); !read.MayBuy || read.BalanceNanoUsd != 0 {
			t.Fatalf("the app shows Dana's balance as %+v", read)
		}
		// An agent on the phone reaches api through the core's own client, which has not her sign-in: api refuses it all of
		// this still, and nothing is bought or redeemed.
		agents, err := world.Phone.app.Core().ComputeClient()
		if err != nil {
			t.Fatal(err)
		}
		for _, act := range []struct {
			name string
			code string
			run  func() error
		}{
			{name: "checkout", code: handler.ComputeApiRefusalMayNotBuy, run: func() error {
				_, err := agents.Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: 10})
				return err
			}},
			{name: "redemption", code: handler.ComputeApiRefusalMayNotBuy, run: func() error { _, err := agents.Redeem(ctx, promo.Code); return err }},
			{name: "acceptance", code: handler.ComputeApiRefusalRoleRequired, run: func() error { _, err := agents.AcceptTerms(ctx, clause.Version); return err }},
			{name: "spend", code: handler.ComputeApiRefusalConsentedDeviceRequired, run: func() error { _, err := agents.Spend(ctx, sidecar.ComputeSpendByNone); return err }},
		} {
			var refusal *sidecar.SidecarApiError
			if err := act.run(); !errors.As(err, &refusal) || refusal.Code != act.code {
				t.Errorf("an agent's %s after the app has the sign-in ended with %v, want %s", act.name, err, act.code)
			}
		}
		if count := stripe.RequestCount(userTierCheckoutRoute); count != 0 {
			t.Errorf("an agent opened %d checkouts", count)
		}
		checkoutUrl, err := compute.Checkout(`{"credits":10}`)
		if err != nil || !strings.HasPrefix(checkoutUrl, tier19CheckoutUrl) {
			t.Fatalf("buy 10 credits in the app: %q, %v", checkoutUrl, err)
		}
		if count := stripe.RequestCount(userTierCheckoutRoute); count != 1 {
			t.Errorf("one purchase opened %d checkouts", count)
		}
		stripe.Events().SetEndpoint(world.World.apiOrigin()+"/pay/stripe", world.World.apiClient())
		if _, err := payComputeStripeCheckout(ctx, stripe, tier19CheckoutUrl, checkoutUrl, "dana-visa"); err != nil {
			t.Fatalf("Dana pays for 10 credits: %v", err)
		}
		word, err := compute.Redeem(promo.Code)
		if redeemed := tierDecode[sidecar.ComputeRedemption](t, "redeem the code", word, err); redeemed.CreditNanoUsd != promised {
			t.Fatalf("the code credited %+v", redeemed)
		}

		// A call of the phone's costs a quarter: the broker's hold, its settlement and compute_settle's booking.
		phoneId := world.Phone.app.Core().Identity().SidecarId
		lines, err := ledger.inferenceBudgets(ctx, &computeledger.ComputeBudgetSubjects{SidecarId: phoneId})
		if err != nil {
			t.Fatal(err)
		}
		hold, err := computeledger.ComputeHold(env, ctx, ledger.settings, &computeledger.ComputeHoldRequest{
			NetworkId: networkId, Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee,
			SubjectRef: sidecar.NewId(), SidecarId: phoneId, Provider: 1, HoldNanoUsd: charged, ReserveNanoUsd: charged,
			Lines: lines, Budgets: ledger.inferenceBudgets,
		})
		if err != nil || !hold.Admitted {
			t.Fatalf("hold a call of the phone's: %+v, %v", hold, err)
		}
		if err := ledger.reportInference(ctx, &computeledger.ComputeSettleRequest{
			NetworkId: networkId, OpKey: hold.OpKey, Path: computemodel.ComputeHoldPathTee, Budgets: ledger.inferenceBudgets,
			Outcome: &computeledger.ComputeOutcome{
				Units:         computemodel.ComputeUnits{InputTokens: 100, OutputTokens: 20},
				AmountNanoUsd: charged, CostNanoUsd: charged / 2, EndTime: hold.StartTime, SettleTime: hold.StartTime,
			},
		}, true); err != nil {
			t.Fatal(err)
		}
		ledger.book(ctx, networkId, 1)
		run.at(0, func() {
			world.Nas.Stop()
			world.Nas.Start(ctx, t)
			world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		})

		// The charge, the statement and the spend view say what she bought and what it went to, by the phone.
		word, err = compute.Charges("")
		charges := tierDecode[sidecar.ComputeChargesView](t, "the charges", word, err)
		if len(charges.Charges) != 1 || charges.Charges[0].Charge.AmountNanoUsd != charged || charges.Charges[0].Charge.SidecarId != phoneId ||
			charges.Charges[0].Names == nil {
			t.Fatalf("the app lists Dana's charges as %s", word)
		}
		word, err = compute.Statement(`{"month":"` + hold.StartTime.UTC().Format("2006-01") + `"}`)
		statement := tierDecode[sidecar.ComputeStatementView](t, "the statement", word, err)
		lots := []int64{}
		for _, lot := range statement.Lots {
			lots = append(lots, lot.AmountNanoUsd)
		}
		slices.Sort(lots)
		if len(statement.Rows) != 1 || statement.Rows[0].Row.AmountNanoUsd != charged || statement.Rows[0].Row.Count != 1 ||
			!slices.Equal(lots, []int64{promised, 10 * computeLedgerCredit}) {
			t.Fatalf("the app's statement reads %s", word)
		}
		word, err = compute.Spend("")
		if spend := tierDecode[sidecar.ComputeSpendView](t, "the spend view", word, err); spend.AllTotal == nil || spend.AllTotal.AmountNanoUsd != charged {
			t.Fatalf("the app's spend view reads %s", word)
		}
		if read := balance("the balance after the call"); read.BalanceNanoUsd != 10*computeLedgerCredit+promised-charged {
			t.Fatalf("the app shows Dana's balance as %+v", read)
		}
		// the Api's own calls take the same path
		if raw, err := api.ComputeChargesSyncWithContext(ctx, ""); err != nil || !strings.Contains(raw.Json, charges.Charges[0].Charge.ChargeId.String()) {
			t.Fatalf("the Api reads Dana's charges as %+v, %v", raw, err)
		}
		if raw, err := api.ComputeTermsSyncWithContext(ctx); err != nil || !strings.Contains(raw.Json, clause.Text) {
			t.Fatalf("the Api reads the terms as %+v, %v", raw, err)
		}

		// Her sign-in stayed in the app's Api: the core, where agents run, kept it nowhere (I-6).
		if err := filepath.WalkDir(world.Phone.settings.StateDir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			body, err := os.ReadFile(path)
			if err == nil && bytes.Contains(body, []byte(world.Credential)) {
				t.Errorf("the core keeps Dana's sign-in in %s", path)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}

		log, err := closing.readServiceLog()
		if err != nil {
			t.Fatal(err)
		}
		for what, secret := range map[string]string{"code": promo.Code, "sign-in": world.Credential} {
			if bytes.Contains(log, []byte(secret)) {
				t.Errorf("a service or the app logged Dana's %s", what)
			}
		}

		name := world.Network.Name
		money := closing.computeLedger(world.Network)
		money.Moves("credits "+name, name, 10*computeLedgerCredit+promised)
		money.Moves(computemodel.ComputeChargeKindInference.String()+" "+name, name, -charged)
		screens := closing.Screens()
		screens.Showed("phone", "statement", word)
		screens.Says("phone", "statement", strconv.FormatInt(charged, 10))
		closing.expect(&caseNetwork{
			network: world.Network, client: world.Phone.app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", phoneId: "phone"},
			statements:  []string{"indexer_set by nas", "sidecar_admit by nas"},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, nil, false)
}
