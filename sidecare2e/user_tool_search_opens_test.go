//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-1's terms: only once the Owner accepted them, and searches are open, is a search paid for and answered, on
// user_tool_search_fixture_test.go's gateway.

package sidecare2e

import (
	"encoding/json"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The web search terms of TOOL-1's case. They are made up here, so the case is the same whatever text the release
// carries.
const userTool1Terms = "Made-up terms for web search, test only.\n\nWithout them your network has no web search.\n" +
	"- An Owner or Admin accepts them for everybody in the network.\n- A search that fails after it was paid is still charged.\n"

// TOOL-1 on the private stack: the Owner reads the web search terms in the app and accepts them, and only then does a
// search from their enrolled device get paid for and answered. The API, the ledger, the broker's admission, the desktop
// SDK and the device's search client are the real ones. The gateway, its chain and the payer are fakes that check and
// settle each payment for real, the signer signs as searchsigner does, and the case hands the ledger what searchsigner
// reports of each settlement.
//
//   - Before the terms the device refuses, terms_required, and nothing reaches the gateway, not even a question for the
//     price, nor the broker: nothing is signed, held or paid. That the broker refuses too is TermsAdmission's.
//   - An acceptance of a version that wasn't shown is refused, and changes nothing.
//   - After the terms, while our service says that searches aren't open, the device answers search_off, and again nothing
//     reaches the gateway.
//   - Once they are open a search is answered, for one payment of the offered price.
//   - A search that fails after its payment is charged too, and each payment is charged once, however often it is reported.
//   - No question reaches the broker.
//
// It doesn't run: the notice before a person's first search, `ur web-search`, MCP's web_search and a harness's search
// (sidecar's own tests), searchsigner's payee screen and watcher (sidecar's searchsigner, server's computet3), nor
// anything at Parallel itself, which is G-SRCH-parallel's.
func TestE2eUserTool1TermsOpenPaidSearch(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		terms := computemodel.ComputeTermsClauseText{Clause: computemodel.ComputeTermsClauseWebSearch, Version: 7, Text: userTool1Terms}
		// The broker's word on whether searches are open is the case's own: the service that gives it isn't in this world.
		var searchOpen atomic.Bool
		t.Cleanup(handler.InstallComputeTermsSearchOpenForTest(world.settings, terms, searchOpen.Load))
		gateway := newUserTool1Gateway(t, world)
		broker := startTool1TermsBroker(ctx, t, world, gateway.line, gateway.sign)
		device := world.addNetwork(ctx, "dana-tool-1", 1, nil).Owner()
		core := device.Sidecar()
		networkId := core.Identity().NetworkId
		fundTool1Owner(ctx, t, world, broker, device)
		app, _, closeApp := openTool1App(ctx, t, core)
		defer closeApp()
		appTerms := func() *sidecar.ComputeTerms {
			t.Helper()
			body, err := app.Compute().Terms()
			if err != nil {
				t.Fatalf("read the terms in the app: %v", err)
			}
			view := &sidecar.ComputeTerms{}
			if err := json.Unmarshal([]byte(body), view); err != nil {
				t.Fatal(err)
			}
			if !view.MayAccept || view.WebSearchClause == nil || view.WebSearchClause.Version != terms.Version || view.WebSearchClause.Text != userTool1Terms {
				t.Fatalf("the app doesn't show the Owner the whole terms: %+v", view)
			}
			return view
		}
		wallet := func(settled, held int64) {
			t.Helper()
			balance, err := world.client(device).Balance(ctx)
			if err != nil || balance == nil || balance.BalanceNanoUsd != settled || balance.HeldNanoUsd != held || balance.AvailableNanoUsd != settled-held {
				t.Fatalf("the Owner's balance is %+v, %v, want %d with %d held", balance, err, settled, held)
			}
		}
		const funded = 25 * computeLedgerCredit
		wallet(funded, 0)
		client := gateway.client(ctx, t, world, core, world.client(device))
		// The question is in no request that a server of ours gets, in any phase.
		question := broker.privacy.CanaryText("the search's question")
		var paid []*sidecar.WebSearchPayment
		search := func() (*sidecar.WebSearchAnswer, error) {
			return client.Search(ctx, &sidecar.WebSearchQuery{Objective: question, Queries: []string{question}, BeforePay: func(payment *sidecar.WebSearchPayment) error {
				paid = append(paid, payment)
				return nil
			}})
		}
		refused := func(phase, code string) {
			t.Helper()
			answer, err := search()
			if answer != nil || sidecar.WebSearchErrorCode(err) != code {
				t.Fatalf("%s a search answered %+v, %v, want %s", phase, answer, err, code)
			}
			if len(paid) != 0 || broker.signCalls.Load() != 0 || len(gateway.parallel.Requests()) != 0 {
				t.Fatalf("%s the gateway got %d requests, and %d payments were signed", phase, len(gateway.parallel.Requests()), broker.signCalls.Load())
			}
			wallet(funded, 0)
		}

		if view := appTerms(); view.SearchAccepted || view.SearchCurrent {
			t.Fatal("the terms read as accepted before anybody accepted them")
		}
		refused("before the terms", sidecar.WebSearchCodeTermsRequired)
		if err := app.Compute().AcceptTerms("6"); err == nil || err.Error() != "compute refused: "+sidecar.ComputeRefusalTermsChanged {
			t.Fatalf("an acceptance of terms that weren't shown: %v", err)
		}
		refused("after the refused acceptance", sidecar.WebSearchCodeTermsRequired)

		if err := app.Compute().AcceptTerms(strconv.FormatInt(appTerms().WebSearchClause.Version, 10)); err != nil {
			t.Fatalf("accept the terms in the app: %v", err)
		}
		requireUserPay2TermsAcceptance(t, "the Owner in the app", appTerms(), &sidecar.ComputeTermsAcceptance{
			Clause: sidecar.ComputeTermsClauseWebSearch, Version: terms.Version, MemberId: device.MemberId, AcceptTime: world.clock.Now(),
		}, true)
		refused("before searches are open", sidecar.WebSearchCodeSearchOff)
		searchOpen.Store(true)

		answer, err := search()
		if err != nil || len(answer.Results) == 0 || answer.Amount != userTool1Amount || answer.PriceNanoUsd != userTool1Price {
			t.Fatalf("the first search after the terms: %+v, %v", answer, err)
		}
		gateway.checkPayments(t, 1)
		wallet(funded, userTool1Price)
		gateway.parallel.Script(&computetest.FakeParallelStep{Outcome: computetest.FakeParallelUpstreamFailure})
		if answer, err := search(); answer != nil || sidecar.WebSearchErrorCode(err) != sidecar.WebSearchCodeProviderError {
			t.Fatalf("a search that failed after its payment: %+v, %v", answer, err)
		}
		gateway.checkPayments(t, 2)
		wallet(funded, 2*userTool1Price)
		if len(paid) != 2 || broker.signCalls.Load() != 2 {
			t.Fatalf("two searches journaled %d payments and asked the signer %d times", len(paid), broker.signCalls.Load())
		}

		ledger := computeservice.NewComputeSearchLedger(world.env, world.settings)
		report := func(payment *sidecar.WebSearchPayment, want computeledger.ComputeSettleState) {
			t.Helper()
			requestId, err := sidecar.IdFromBytes(payment.RequestId)
			if err != nil {
				t.Fatal(err)
			}
			opKey, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, networkId, requestId, int16(payment.Attempt), time.Unix(payment.MinuteS, 0).UTC())
			if err != nil {
				t.Fatal(err)
			}
			state, err := ledger.Settle(ctx, &computeservice.ComputeSearchSettleRequest{NetworkId: networkId, OpKey: opKey, Outcome: &computemodel.ComputeOpOutcome{
				AmountNanoUsd: userTool1Price, CostNanoUsd: userTool1Amount * 1000, Units: computemodel.ComputeUnits{Searches: 1}, EndTime: minute, SettleTime: minute,
			}})
			if err != nil || state != want {
				t.Fatalf("report a settled payment: %s, %v, want %s", state, err, want)
			}
		}
		for _, payment := range paid {
			report(payment, computeledger.ComputeSettleSettled)
		}
		world.book(ctx, networkId, 2)
		wallet(funded-2*userTool1Price, 0)
		for _, payment := range paid {
			report(payment, computeledger.ComputeSettleRepeat)
		}
		world.book(ctx, networkId, 0)
		wallet(funded-2*userTool1Price, 0)

		if broker.providerCalls.Load() != 0 {
			t.Fatal("the broker called a provider for a search, which is the device's to send")
		}
		if broker.privacy.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatal("the capture saw no request at the broker")
		}
		if findings := broker.privacy.Scan(); len(findings) != 0 {
			t.Fatalf("the question reached the broker in %d places", len(findings))
		}
	})
}
