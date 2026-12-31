//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-1's other cases, each in a world of its own: Base's two providers
// disagree, a changed client pays itself, two computers reach the day's cap
// together, and the payment maps are lost around midnight.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// Base's providers name different hashes for one final block. Nothing more is
// signed or settled until they agree, and then both go on by themselves.
func TestE2eUserTool1ChainSourcesDisagree(t *testing.T) {
	qualification := qualifyUserReview(t, "TOOL-1 sources disagree", 2)
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Close = "dana-lanterns-sources", "TOOL-1"
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		desk := world.desk
		search.open(ctx, world)
		// the payment that stands open while the sources disagree may be one whose search was never answered
		says := []string{userTool1Excerpt, sidecar.WebSearchCodeCapacity}
		if qualification.losesSearch(ctx, t, desk, search) {
			says = append(says, sidecar.WebSearchCodeProviderError)
		}

		pages := userToolSearchAlarms(t, searchsigner.SearchSignerAlarmBaseDisagree)
		source := search.base.Source(computetest.FakeBaseAlchemy)
		latest, _, _ := search.base.Heads()
		source.Disagree(latest)
		if err := search.base.Finalize(latest); err != nil {
			t.Fatal(err)
		}
		userRecoveryWait(ctx, t, "the signer to page for its disagreeing sources", func() (bool, error) {
			return pages < userToolSearchAlarms(t, searchsigner.SearchSignerAlarmBaseDisagree), nil
		})
		userTool1RefusedTerminal(ctx, t, desk, sidecar.WebSearchCodeCapacity)
		counts, err := search.issued(ctx)
		if err != nil || counts.issued != 1 || counts.open != 1 || len(search.parallel.Settlements()) != 1 {
			t.Fatalf("a payment was signed or settled over disagreeing sources: %+v, %v", counts, err)
		}

		source.Agree()
		if settled := search.finalize(ctx, 0); settled.settled != 1 || settled.unattributed != 0 {
			t.Fatalf("the payment did not settle once the sources agreed: %+v", settled)
		}
		search.parallel.Script(userTool1Results())
		signed := qualification.losesAuthorization(t, search)
		checkUserTool1Card(t, userTool1Terminal(ctx, t, desk))
		signed()
		if settled := search.finalize(ctx, 0); settled.issued != 2 || settled.settled != 2 {
			t.Fatalf("signing did not go on by itself: %+v", settled)
		}
		search.book(ctx, world.network.NetworkId, 2)
		if charges := userTool1Charges(t, desk); len(charges) != 2 {
			t.Fatalf("two payments made %d charges", len(charges))
		}
		search.closes(ctx, world, map[string]string{"the objective": userTool1Objective, "the query": userTool1Query, "a result": userTool1Excerpt, "a result's site": userTool1Site})
		world.closing.causesAlarm(searchsigner.SearchSignerAlarmBaseDisagree, "Base's two providers name different hashes for one final block")
		world.closing.causes(sidecartest.CaseSurpriseError, "Base's two providers name different hashes for one final block",
			"search_base_disagree: Base's sources disagree", 1, 1)
		world.closing.terminalSays(says...)
		qualification.finish(t)
	})
}

// The pages the compute services raised for kind so far in this process.
func userToolSearchAlarms(t testing.TB, kind string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, family := range families {
		if family.GetName() != "urnetwork_compute_alarms_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "kind" && label.GetValue() == kind {
					total += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// What a gauge with no labels reads in this process, -1 where nothing set it.
func userToolSearchGauge(name string) (float64, error) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0, err
	}
	for _, family := range families {
		if family.GetName() == name && 0 < len(family.GetMetric()) {
			return family.GetMetric()[0].GetGauge().GetValue(), nil
		}
	}
	return -1, nil
}

// Someone's client asks for a payment to an address of their own and settles
// it themselves, with no search. Their network pays for it, URnetwork reviews
// it while the network's search goes on, and the member's own device finds no
// search behind the charge and disputes it, once.
func TestE2eUserTool1PaysItself(t *testing.T) {
	qualification := qualifyUserReview(t, "TOOL-1 pays itself", 2)
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Close = "mallory-lanterns", "TOOL-1"
	settings.ConfigureComputer = func(_ string, device *sidecar.SidecarSettings) {
		// a charge is judged by what its device wrote after the payment's own minute
		device.WebSearch.ChargeCheckRecordWait = time.Minute
	}
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		desk := world.desk
		core := world.network.Owner().Sidecar()
		search.open(ctx, world)
		own := computetest.NewFakeEvmKey(t.Name(), "the changed client's own payee").Address()
		stranger := computetest.NewFakeEvmKey(t.Name(), "the changed client's own sender").Address()
		amount := computetest.DefaultFakeParallelSettings().SearchAmount
		searchSettings := sidecar.DefaultWebSearchSettings()
		nonce := make([]byte, searchSettings.NonceByteCount)
		if _, err := rand.Read(nonce); err != nil {
			t.Fatal(err)
		}
		sealed, answerKey, err := sidecar.WebSearchSealPayee(search.line.SignerKey, &protocol.SearchPayee{PayTo: own[:], Nonce: nonce},
			&sidecar.WebSearchSealBinding{Engine: sidecar.WebSearchEngineParallel, Amount: amount, Asset: search.line.Asset, Network: search.line.Network}, searchSettings)
		if err != nil {
			t.Fatal(err)
		}
		requestId, claimed := sidecar.NewId(), sidecar.NewId()
		answer := &protocol.ComputeSearchAuthorizeResponse{}
		ask := &protocol.ComputeSearchAuthorizeRequest{
			CatalogVersion: 1, RequestId: requestId.Bytes(), AgentId: claimed.Bytes(), Attempt: 1, SealedPayee: sealed,
			Engine: sidecar.WebSearchEngineParallel, Amount: amount, Asset: search.line.Asset[:], Network: search.line.Network,
		}
		// a client that says it never heard the first answer gets the same payment, not one more
		heard := qualification.losesAuthorization(t, search)
		err = userTool1Authorize(ctx, t, world, core, ask, answer)
		if lost := slices.ContainsFunc(search.wire.authorizations(), func(exchange *userToolSearchExchange) bool { return exchange.lost }); lost {
			if err == nil {
				t.Fatal("the changed client heard an answer that was lost")
			}
			err = userTool1Authorize(ctx, t, world, core, ask, answer)
		}
		if err != nil {
			t.Fatalf("the broker did not answer the changed client: %v", err)
		}
		heard()
		signed, err := sidecar.WebSearchOpenAuthorization(answerKey, answer.GetSealedAuthorization())
		if err != nil {
			t.Fatalf("open the changed client's authorization: %v", err)
		}
		if _, err := search.base.TransferWithAuthorization(stranger, &computetest.FakeTransferAuthorization{
			From: computetest.FakeEvmAddress(signed.GetFrom()), To: computetest.FakeEvmAddress(signed.GetTo()),
			Value:      new(big.Int).SetUint64(signed.GetValue()),
			ValidAfter: uint64(signed.GetValidAfterS()), ValidBefore: uint64(signed.GetValidBeforeS()), Nonce: [32]byte(signed.GetNonce()),
		}, signed.GetSignature()); err != nil {
			t.Fatalf("settle the authorization outside the gateway: %v", err)
		}
		if counts := search.finalize(ctx, 0); counts.issued != 1 || counts.outOfBand != 1 || counts.unattributed != 0 {
			t.Fatalf("the signer counts %+v", counts)
		}
		search.book(ctx, world.network.NetworkId, 1)
		charges := userTool1Charges(t, desk)
		if len(charges) != 1 || charges[0].SubjectRef != requestId || charges[0].AmountNanoUsd != userToolSearchPrice ||
			charges[0].Kind != sidecar.ComputeChargeKindWebSearch {
			t.Fatalf("the network that paid itself was charged %+v", charges)
		}

		// The member's device finds no search in the record behind the charge. The
		// device that paid has written nothing since, so a search of its own may
		// still be on its way there, and the charge waits.
		check, err := desk.core.WebSearchChargeCheck()
		if err != nil {
			t.Fatal(err)
		}
		if result, err := check.Check(ctx); err != nil || result.ChargesRead != 1 || result.Unverified != 1 || result.Failed != 0 || len(result.Disputed) != 0 {
			t.Fatalf("a check before the device wrote again: %+v, %v", result, err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Until(charges[0].StartTime.Add(time.Minute + time.Second))):
		}
		if _, err := desk.record.Writer().Append(&sidecar.RecordDraft{Kind: sidecar.RecordKindNote, Source: sidecar.RecordSourceObserved, NoSession: true,
			Body: &protocol.CoordinationBody{Text: "the desk goes on"}}); err != nil {
			t.Fatal(err)
		}
		if err := flushCaseRecord(ctx, desk.record); err != nil {
			t.Fatalf("publish the desk's next entry: %v", err)
		}

		// Now no search of it can be missing. The charge is disputed once however
		// often the device checks, and stands until a person decides.
		// A dispute whose answer is lost is raised again by the next check, and the ledger keeps the one it has.
		if qualification.falls() {
			raised := qualification.put(t, world.World, sidecart3.T3ApiFault{Service: worldBlockComputeLedger, Method: http.MethodPost, PathPrefix: "/v1/infer/dispute", Count: 1})
			if result, err := check.Check(ctx); err != nil || result.ChargesRead != 1 || result.Failed != 1 || len(result.Disputed) != 0 {
				t.Fatalf("a check whose dispute was not answered: %+v, %v", result, err)
			}
			raised()
		}
		for range 2 {
			if result, err := check.Check(ctx); err != nil || result.ChargesRead != 1 || result.Failed != 0 || result.Unverified != 0 || result.Truncated {
				t.Fatalf("the device's check of its charges: %+v, %v", result, err)
			}
		}
		if mismatches, err := desk.core.InferChargeMismatches(); err != nil || len(mismatches) != 1 || mismatches[0].RequestId != requestId ||
			mismatches[0].Name != sidecar.WebSearchToolName || mismatches[0].ChargedSearches != 1 || !mismatches[0].Disputed {
			t.Fatalf("the device shows the charge as %+v, %v", mismatches, err)
		}
		if held, err := search.count(ctx, `SELECT count(*) FROM compute_dispute WHERE request_id = $1 AND network_id = $2 AND charge_id = $3 AND state = $4`,
			requestId, world.network.NetworkId, charges[0].ChargeId, int16(computemodel.ComputeDisputeStateOpen)); err != nil || held != 1 {
			t.Fatalf("%d disputes hold the charge, %v", held, err)
		}
		if disputes, err := search.count(ctx, `SELECT count(*) FROM compute_dispute`); err != nil || disputes != 1 {
			t.Fatalf("the check left %d disputes, %v", disputes, err)
		}
		if standing := userTool1Charges(t, desk); len(standing) != 1 || standing[0].AmountNanoUsd != userToolSearchPrice {
			t.Fatalf("the dispute alone changed the charge: %+v", standing)
		}
		flags, err := computemodel.ComputeSearchFlagsOf(world.env, ctx, world.network.NetworkId)
		if err != nil || len(flags) != 1 || !flags[0].Open() || flags[0].Reason != computemodel.ComputeSearchFlagReasonOutOfBand ||
			!bytes.Equal(flags[0].Payee, own[:]) || flags[0].SidecarId != core.Identity().SidecarId {
			t.Fatalf("the payment outside the gateway left the records %+v, %v", flags, err)
		}
		if len(search.parallel.Settlements()) != 0 {
			t.Fatal("the gateway took a payment")
		}

		// The next search is served and paid for as any other, and the first
		// payment still waits for its review, alone.
		search.parallel.Script(userTool1Results())
		checkUserTool1Card(t, userTool1Terminal(ctx, t, desk))
		if counts := search.finalize(ctx, 0); counts.issued != 2 || counts.outOfBand != 1 || counts.settled != 1 || len(search.settledNonces()) != 1 {
			t.Fatalf("a search during the review left the signer counting %+v", counts)
		}
		search.book(ctx, world.network.NetworkId, 1)
		if charges := userTool1Charges(t, desk); len(charges) != 2 {
			t.Fatalf("a payment and a search made %d charges", len(charges))
		}
		if result, err := check.Check(ctx); err != nil || len(result.Disputed) != 0 || result.Failed != 0 {
			t.Fatalf("a search from the terminal was disputed: %+v, %v", result, err)
		}
		if flags, err := computemodel.ComputeSearchFlagsOf(world.env, ctx, world.network.NetworkId); err != nil || len(flags) != 1 || !flags[0].Open() {
			t.Fatalf("the payment's review came to %+v, %v", flags, err)
		}
		search.closes(ctx, world, map[string]string{"the objective": userTool1Objective, "the query": userTool1Query, "a result": userTool1Excerpt, "a result's site": userTool1Site})
		world.closing.causes(sidecartest.CaseSurpriseAlarm, "the member's own device finds no search behind the charge and disputes it", "^charge_mismatch", 1, 1)
		world.closing.causesAlarm(searchsigner.SearchSignerAlarmSanctionsRecord, "the changed client pays itself with what the signer authorized")
		world.closing.causes(sidecartest.CaseSurpriseError, "the changed client pays itself with what the signer authorized",
			`a web search sanctions record \(out_of_band\) was kept for review`, 1, 1)
		world.closing.terminalSays(userTool1Excerpt)
		qualification.finish(t)
	})
}

// One authorization asked for as core, by a client that builds its own request. An error is an answer that did not come
// whole.
func userTool1Authorize(ctx context.Context, t testing.TB, world *userToolWorld, core *sidecar.Sidecar, ask *protocol.ComputeSearchAuthorizeRequest, answer proto.Message) error {
	t.Helper()
	body, err := proto.Marshal(ask)
	if err != nil {
		t.Fatal(err)
	}
	token, err := core.ServiceToken(ctx, world.origin, nil)
	if err != nil {
		t.Fatal(err)
	}
	prove, err := core.DpopSigner()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(token))
	target := world.origin + userToolSearchAuthorizePath
	proof, err := prove(http.MethodPost, target, base64.RawURLEncoding.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-protobuf")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("DPoP", proof)
	response, err := world.apiClient().Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	read, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the broker answered the changed client with %d %s", response.StatusCode, read)
	}
	return proto.Unmarshal(read, answer)
}

// Dana's two computers search at once with three searches left in the day:
// three are paid for between them, whoever asked first.
func TestE2eUserTool1DailyCapTogether(t *testing.T) {
	qualification := qualifyUserReview(t, "TOOL-1 daily cap", 2)
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Close = "dana-lanterns-cap", "TOOL-1"
	settings.ComputerCount = 2
	settings.ConfigureWorld = func(world *WorldSettings) { world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000 }
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		const dayMax, each = 3, 4
		search.open(ctx, world)
		second := world.network.Devices()[1]
		search.admit(ctx, second)
		desks := []*userToolDesk{world.desk, openUserToolDesk(ctx, t, world.World, second, world.desk.cli.executable)}
		if _, err := world.SaveAclPolicy(ctx, world.network, world.network.Owner(),
			userToolSearchCap(t, dayMax)); err != nil {
			t.Fatalf("cap the network's searches: %v", err)
		}
		for _, desk := range desks {
			search.awaitCaller(ctx, desk.device)
			if view := safetyRouteView(t, desk.app, userToolSearchDisclosure); !view.Covered {
				t.Fatalf("Dana's acknowledgment did not reach %s: %+v", desk.device.Name, view)
			}
		}

		// Under chaos one of the three loses the broker's answer to its authorization, or the gateway's to its payment. The
		// first asks again for the one it was given, and the second was paid for: neither leaves room for a fourth.
		signed := qualification.losesAuthorization(t, search)
		unanswered, says := 0, []string{sidecar.WebSearchCodeRateLimited}
		if qualification.falls() {
			search.parallel.Script(&computetest.FakeParallelStep{Outcome: computetest.FakeParallelLostAnswer})
			unanswered, says = 1, append(says, sidecar.WebSearchCodeProviderError)
		}
		type outcome struct {
			output string
			err    error
		}
		outcomes := make(chan *outcome, each*len(desks))
		start := make(chan struct{})
		for _, desk := range desks {
			for range each {
				go func() {
					<-start
					output, err := runUserCliWithoutTty(desk.cli.command(ctx, desk.cli.executable, "web-search", userTool1Query))
					outcomes <- &outcome{output: string(output), err: err}
				}()
			}
		}
		close(start)
		answered, lost := 0, 0
		for range each * len(desks) {
			outcome := <-outcomes
			// a terminal shows what was typed, too
			world.desk.printed("$ ur web-search " + userTool1Query + "\n" + outcome.output)
			switch {
			case outcome.err == nil:
				answered += 1
			case lost < unanswered && strings.Contains(outcome.output, sidecar.WebSearchCodeProviderError):
				lost += 1
			case !strings.Contains(outcome.output, sidecar.WebSearchCodeRateLimited):
				t.Errorf("a search at the day's cap failed otherwise: %v\n%s", outcome.err, outcome.output)
			}
		}
		signed()
		if lost != unanswered {
			t.Fatalf("%d searches say that their answer was lost, want %d", lost, unanswered)
		}
		qualification.faults += lost
		counts := search.finalize(ctx, 0)
		if answered != dayMax-lost || counts.issued != dayMax || counts.settled != dayMax || len(search.settledNonces()) != dayMax {
			t.Fatalf("%d searches were answered under a cap of %d, with %+v", answered, dayMax, counts)
		}
		search.book(ctx, world.network.NetworkId, dayMax)
		if charges := userTool1Charges(t, desks[1]); len(charges) != dayMax {
			t.Fatalf("%d payments made %d charges", dayMax, len(charges))
		}
		search.closes(ctx, world, map[string]string{"the query": userTool1Query})
		world.closing.terminalSays(says...)
		qualification.finish(t)
	})
}

// The broker and the signer lose their maps of open payments, and midnight
// passes before Base settles them. Each settlement counts once, one the maps
// still joined as the network's charge and the other as URnetwork's expense,
// which the broker finds by itself when it balances the day. Three days on, no
// row of a single search is left.
func TestE2eUserTool1PaymentMapsLostAtMidnight(t *testing.T) {
	qualification := qualifyUserReview(t, "TOOL-1 maps lost", 2)
	settings := defaultUserToolWorldSettings()
	settings.Name, settings.Close = "dana-lanterns-midnight", "TOOL-1"
	runUserToolSearchWorld(t, settings, func(ctx context.Context, t testing.TB, world *userToolWorld, search *userToolSearch) {
		desk := world.desk
		networkId := world.network.NetworkId
		search.open(ctx, world)
		day := search.clock.Now().UTC().Truncate(24 * time.Hour)
		search.parallel.Script(userTool1Results())
		checkUserTool1Card(t, userTool1Terminal(ctx, t, desk))
		if counts := search.finalize(ctx, 0); counts.settled != 1 || counts.unattributed != 0 {
			t.Fatalf("the first payment did not settle as the network's: %+v", counts)
		}
		search.parallel.Script(userTool1Results())
		checkUserTool1Card(t, userTool1Terminal(ctx, t, desk))
		if lost := userToolSearchLoseMaps(ctx, t); lost == 0 {
			t.Fatal("no payment map stood to be lost")
		}
		qualification.checkpoint(t, world.World)

		search.clock.Advance(search.pastMidnight(t, day))
		search.base.Mine(1)
		if counts := search.finalize(ctx, 0); counts.issued != 2 || counts.settled != 2 || counts.unattributed != 1 {
			t.Fatalf("two settlements around midnight count as %+v", counts)
		}
		search.bringLedger()
		jobs := &computeservice.ComputeSearchJobArgs{
			Env: world.env, Settings: search.engineSettings.Search, LedgerSettings: world.settings, Clock: search.clock,
		}
		tickets, err := computeservice.NewComputeSearchTicketsJob(jobs)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tickets.Run(ctx); err != nil {
			t.Fatalf("release the lost payment's hold: %v", err)
		}
		search.book(ctx, networkId, 1)
		charges := userTool1Charges(t, desk)
		balance, err := world.client(world.network.Owner()).Balance(ctx)
		if err != nil || len(charges) != 1 || balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != userTool1Credits*computeLedgerCredit-userToolSearchPrice {
			t.Fatalf("the network was charged %d payments and holds %+v, %v", len(charges), balance, err)
		}

		reconcile, err := computeservice.NewComputeSearchReconcileDay(&computeservice.ComputeSearchReconcileArgs{
			Env: world.env, Signer: search.signerClient(), Settings: search.engineSettings.Search, LedgerSettings: world.settings, Clock: search.clock,
			// the case's own look, which the services' gauges and alarms tell nothing of
			Metrics: sidecartest.NewFakeMetrics(nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		reconciled, err := reconcile.Run(ctx, day)
		if err != nil {
			t.Fatalf("reconcile the day: %v", err)
		}
		if !reconciled.Balanced || !reconciled.SignerBalanced || reconciled.Signer.GetSettledCount() != 2 || reconciled.Signer.GetAttributedCount() != 1 ||
			reconciled.Signer.GetUnattributedCount() != 1 || reconciled.Charges.Count != 1 || reconciled.ChargeGapCount != 0 ||
			reconciled.ExpenseNanoUsd != reconciled.UnattributedNanoUsd || !reconciled.UnattributedPage {
			t.Fatalf("the day reconciles as %+v, signer %+v, charges %+v", reconciled, reconciled.Signer, reconciled.Charges)
		}

		qualification.checkpoint(t, world.World)
		// from 04:00 UTC the broker balances the day by itself, where the monitor hears of it
		balanced := day.Add(24*time.Hour + search.engineSettings.Search.ReconcileAfterDay + time.Minute).Sub(search.clock.Now())
		search.clock.Advance(balanced)
		userRecoveryWait(ctx, t, "the broker to balance the day before", func() (bool, error) {
			for name, want := range map[string]int64{
				"urnetwork_compute_search_settled_nano_usd":      reconciled.SettledNanoUsd,
				"urnetwork_compute_search_unattributed_nano_usd": reconciled.UnattributedNanoUsd,
				"urnetwork_compute_search_day_unbalanced":        0,
			} {
				if value, err := userToolSearchGauge(name); err != nil || value != float64(want) {
					return false, fmt.Errorf("%s reads %v, want %d: %w", name, value, want, err)
				}
			}
			return true, nil
		})
		// the charge and its operation go, and the day's sum stays
		search.clock.Advance(72*time.Hour - 5*time.Minute - balanced)
		search.bringLedger()
		purge, err := computeservice.NewComputeSearchPurgeJob(jobs)
		if err != nil {
			t.Fatal(err)
		}
		if purged, err := purge.Run(ctx); err != nil || purged.SearchCount == 0 || purged.Retained {
			t.Fatalf("purge the searches' rows: %+v, %v", purged, err)
		}
		userRecoveryWait(ctx, t, "every row of a single search to go", func() (bool, error) {
			for _, sql := range []string{
				`SELECT count(*) FROM compute_charge WHERE kind = 6`,
				`SELECT count(*) FROM compute_op WHERE kind = 6`,
				`SELECT count(*) FROM search_signer_nonce`,
			} {
				if left, err := search.count(ctx, sql); err != nil || left != 0 {
					return false, fmt.Errorf("%s: %d, %w", sql, left, err)
				}
			}
			return true, nil
		})
		// the signer's day counts what Base settled, though no authorization of it is left
		if counted, err := search.signerClient().Day(ctx, &protocol.SearchSignerDayRequest{DayS: day.Unix()}); err != nil ||
			counted.GetSettledCount() != 2 || counted.GetAttributedCount() != 1 || counted.GetUnattributedCount() != 1 {
			t.Fatalf("three days on, the signer counts the day as %+v, %v", counted, err)
		}
		if left := userTool1Charges(t, desk); len(left) != 0 {
			t.Fatalf("the app still shows %d searches", len(left))
		}
		spend := &sidecar.ComputeSpendView{}
		if err := json.Unmarshal([]byte(desk.mustRun(ctx, "compute", "spend", "--json")), spend); err != nil || spend.AllTotal == nil ||
			spend.AllTotal.AmountNanoUsd != userToolSearchPrice || spend.AllTotal.Count != 1 {
			t.Fatalf("the spend lost the purged search's day: %+v, %v", spend, err)
		}

		values := map[string]string{"the objective": userTool1Objective, "the query": userTool1Query, "a result": userTool1Excerpt, "a result's site": userTool1Site}
		search.requirePrivate(ctx, world, values)
		closing := world.closing
		closing.plant(values)
		// no row of a single search is left, so the day's sum stands for them
		closing.computeSums(userTool1Credits*computeLedgerCredit).Moves(userToolSpendCause, world.network.Name, -userToolSearchPrice)
		closing.causesAlarm(computeservice.ComputeAlarmSearchUnattributed, "a payment whose maps were lost joins no network")
		closing.causes(sidecartest.CaseSurpriseError, "a payment whose maps were lost joins no network",
			"a day's unattributed search value passed its line", 1, 1)
		closing.terminalSays(userTool1Excerpt)
		closing.asksThePerson(t)
		qualification.finish(t)
	})
}

// How far the clock goes from a payment of day to past day's midnight and past the hour after which an unreported hold
// goes back, whichever is later. The signer deletes an answered authorization a day after its window, when only its
// day's totals still count it, so a fixed hour of the next day found no row in a case that began soon after midnight.
func (self *userToolSearch) pastMidnight(t testing.TB, day time.Time) time.Duration {
	t.Helper()
	const past = time.Minute
	now, windowAfter := self.clock.Now(), sidecar.DefaultWebSearchSettings().WindowAfter
	ahead := max(day.Add(24*time.Hour).Sub(now), windowAfter+self.engineSettings.Search.TicketReportGrace) + past
	if kept := searchsigner.DefaultSearchSignerSettings().NonceRetention + windowAfter - past; kept <= ahead {
		t.Fatalf("the signer keeps an authorization for %s, and midnight is passed in %s", kept, ahead)
	}
	return ahead
}

// Drops every key of both services' maps of open payments, as their Redis
// does when it restarts, and answers how many stood.
func userToolSearchLoseMaps(ctx context.Context, t testing.TB) int {
	t.Helper()
	lost := 0
	drop := func(ctx context.Context, client redis.Cmdable) error {
		for _, pattern := range []string{"{cmpa}t*", "{cmpa}r*", "{ssg}*"} {
			keys, err := client.Keys(ctx, pattern).Result()
			if err != nil {
				return err
			}
			for _, key := range keys {
				if err := client.Del(ctx, key).Err(); err != nil {
					return err
				}
				lost += 1
			}
		}
		return nil
	}
	server.Redis(ctx, func(client server.RedisClient) {
		var err error
		if cluster, ok := client.(*redis.ClusterClient); ok {
			var stateLock sync.Mutex
			err = cluster.ForEachMaster(ctx, func(ctx context.Context, node *redis.Client) error {
				stateLock.Lock()
				defer stateLock.Unlock()
				return drop(ctx, node)
			})
		} else {
			err = drop(ctx, client)
		}
		if err != nil {
			t.Fatal(err)
		}
	})
	return lost
}

// The signer's day as the reconciliation's process asks for it.
func (self *userToolSearch) signerClient() computeservice.SearchSignerClient {
	self.t.Helper()
	certificate, err := tls.X509KeyPair([]byte(self.pki.brokerCertificate), []byte(self.pki.brokerKey))
	if err != nil {
		self.t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(self.pki.root)) {
		self.t.Fatal("the signer's root does not read")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}, RootCAs: roots}}
	self.t.Cleanup(transport.CloseIdleConnections)
	client, err := computeservice.NewSearchSignerHttpClient(self.signerUrl, &http.Client{Transport: transport}, self.engineSettings.Search)
	if err != nil {
		self.t.Fatal(err)
	}
	return client
}
