//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M13-06's failures: attempts settled out of order, ticket maps lost around UTC midnight, the sanctions paths and
// many devices at the payer's global limit (DESIGN-COMPUTE §21.5, §21.8, §21.9, R2-08, R2-09).

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/searchsigner"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// One search whose gateway forgot its payee twice signs three attempts in one minute. The second and the first settle,
// in that order, and the third never does. The broker ends after it committed both answers, so the signer reports both
// again. The minute's day and the lifetime total hold exactly two charges (R2-08).
func TestComputeSearchTwoAttemptsOneMinute(t *testing.T) {
	runComputeSearchCase(t, 10*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		device := world.addSearchers(ctx, "search-attempts", 1)[0]
		networkId := device.networkId()
		minute := world.nextMinute()
		for range sidecar.DefaultWebSearchSettings().AttemptMaxCount {
			world.parallel.Script(&computetest.FakeParallelStep{Outcome: computetest.FakeParallelPayeeAgedOut})
		}
		device.requireRefused(ctx, "an observatory behind a forgetful gateway", sidecar.WebSearchCodeRefused)
		paid := []*computetest.FakeParallelPayment{}
		for _, request := range world.parallel.Requests() {
			if request.Payment != nil {
				paid = append(paid, request.Payment)
			}
		}
		requests, _ := device.broker.admitted()
		if len(paid) != 3 || len(requests) != 3 || len(world.parallel.Settlements()) != 0 {
			t.Fatalf("the search paid %d times over %d admissions", len(paid), len(requests))
		}
		for index, request := range requests {
			if !bytes.Equal(request.GetRequestId(), requests[0].GetRequestId()) || int(request.GetAttempt()) != index+1 {
				t.Fatalf("admission %d is attempt %d of another request", index, request.GetAttempt())
			}
		}
		device.requireBalance(ctx, "three attempts open", 0, 3*searchFixturePrice)

		for _, attempt := range []int{2, 1} {
			payment := paid[attempt-1]
			if _, err := world.base.TransferWithAuthorization(world.parallel.Facilitator(), payment.Authorization, payment.Signature); err != nil {
				t.Fatalf("settle attempt %d: %v", attempt, err)
			}
		}
		world.finalize()
		world.cutBrokerAfterAnswers(ctx, device, 2)
		world.awaitAnswered(ctx)
		device.requireBalance(ctx, "both reports repeated", 2*searchFixturePrice, searchFixturePrice)
		world.lapseSearches(ctx)
		device.requireBalance(ctx, "the third attempt lapsed", 2*searchFixturePrice, 0)
		if booked := world.bookNetworks(ctx, networkId); booked != 2 {
			t.Fatalf("%d charges were booked, want 2", booked)
		}
		if booked := world.bookNetworks(ctx, networkId); booked != 0 {
			t.Fatalf("a second booking pass booked %d charges", booked)
		}
		world.requireSignerDay(ctx, minute, 3, 2, 2, 0)

		requestId, err := sidecar.IdFromBytes(requests[0].GetRequestId())
		if err != nil {
			t.Fatal(err)
		}
		for attempt, want := range map[int16]computemodel.ComputeOpState{1: computemodel.ComputeOpStateApplied, 2: computemodel.ComputeOpStateApplied, 3: computemodel.ComputeOpStateVoid} {
			opKey, _, err := controller.ComputeOpKeyForSearch(world.settings, networkId, requestId, attempt, minute)
			if err != nil {
				t.Fatal(err)
			}
			if op, err := computemodel.ComputeOpGet(world.env, ctx, networkId, opKey); err != nil || op.State != want {
				t.Fatalf("attempt %d ended as %+v, %v, want state %v", attempt, op, err, want)
			}
		}
		charges := world.chargesByOperation(ctx, device.device)
		if len(charges) != 2 {
			t.Fatalf("the minute holds %d charges, want 2", len(charges))
		}
		for _, charge := range charges {
			if charge.SubjectRef != requestId || !charge.StartTime.Equal(minute) || charge.AmountNanoUsd != searchFixturePrice {
				t.Fatalf("an attempt was charged as %+v", charge)
			}
		}
		for _, table := range []string{"compute_charge_day", "compute_charge_total"} {
			world.requireCount(ctx, table+" searches", 2, `SELECT COALESCE(sum(searches), 0)::bigint FROM `+table+` WHERE network_id = $1`, networkId)
			world.requireCount(ctx, table+" amount", 2*searchFixturePrice, `SELECT COALESCE(sum(amount_nano_usd), 0)::bigint FROM `+table+` WHERE network_id = $1`, networkId)
		}
		world.requireCount(ctx, "searches of the minute's day", 2, `SELECT COALESCE(sum(searches), 0)::bigint FROM compute_charge_day WHERE network_id = $1 AND day = $2::date`, networkId, minute.Format(time.DateOnly))
	})
}

// Transfers of 23:59 become final after midnight while the broker and then the signer lose their ticket maps and
// reports come twice. Every settled authorization counts once, in its own minute's day. Only those whose tickets stood
// reach a statement, the rest are URnetwork's expense, and both days balance (R2-09).
func TestComputeSearchLostMapsAroundMidnight(t *testing.T) {
	runComputeSearchCase(t, 15*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		device := world.addSearchers(ctx, "search-midnight", 1)[0]
		networkId := device.networkId()
		midnight := world.clock.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		before := midnight.Add(-time.Minute)
		world.clock.AdvanceTo(midnight.Add(-40 * time.Second))

		// Three paid searches and one authorization nobody uses, all of the day's last minute.
		for index := range 3 {
			answer := device.requireSearch(ctx, fmt.Sprintf("late observatory %d", index))
			if answer.Stub.Payments[0].MinuteS != before.Unix() {
				t.Fatalf("search %d was admitted in minute %d, want %d", index, answer.Stub.Payments[0].MinuteS, before.Unix())
			}
		}
		if _, err := device.authorize(ctx, searchFixtureAmount); err != nil {
			t.Fatal(err)
		}
		finalizeSettlement := func(index int) {
			t.Helper()
			settlements := world.parallel.Settlements()
			if len(settlements) <= index {
				t.Fatalf("the gateway settled %d payments", len(settlements))
			}
			if err := world.base.Finalize(settlements[index].Receipt.BlockNumber); err != nil {
				t.Fatal(err)
			}
		}
		// the first: reported twice, since the broker ended between its answer and the signer
		finalizeSettlement(0)
		world.cutBrokerAfterAnswers(ctx, device, 1)
		world.awaitAnswered(ctx)
		// the second: the broker's map is gone, so its answer is that it does not know the ticket
		world.loseRedis(ctx, world.admissions)
		finalizeSettlement(1)
		world.awaitAnswered(ctx)
		// the third: the signer's map is gone, so there is no ticket to report
		world.loseRedis(ctx, world.signerRedis)
		finalizeSettlement(2)
		world.awaitAnswered(ctx)
		world.requireSignerDay(ctx, before, 4, 3, 1, 2)

		// Past midnight a search is served and attributed again, and one more loses the signer's map alone.
		world.clock.AdvanceTo(midnight.Add(5 * time.Second))
		device.requireSearch(ctx, "an early observatory")
		after := world.clock.Now().UTC().Truncate(time.Minute)
		finalizeSettlement(3)
		world.awaitAnswered(ctx)
		device.requireSearch(ctx, "an early observatory whose signer restarts")
		world.loseRedis(ctx, world.signerRedis)
		passes := world.signerPasses()
		if err := world.Restart(worldBlockSearchSigner); err != nil {
			t.Fatalf("restart the signer: %v", err)
		}
		world.awaitSigner(ctx, passes)
		finalizeSettlement(4)
		world.awaitAnswered(ctx)
		world.lapseSearches(ctx)
		world.requireSignerDay(ctx, before, 4, 3, 1, 2)
		world.requireSignerDay(ctx, after, 2, 2, 1, 1)

		// The network pays for the two attributed searches alone. The holds nobody can settle end with their grace.
		device.requireBalance(ctx, "before the grace", 2*searchFixturePrice, 4*searchFixturePrice)
		world.clock.Advance(2 * time.Hour)
		release, err := computeservice.NewComputeSearchTicketsJob(&computeservice.ComputeSearchJobArgs{Env: world.env, Clock: world.clock})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := release.Run(ctx); err != nil {
			t.Fatalf("release the lost searches' holds: %v", err)
		}
		device.requireBalance(ctx, "after the grace", 2*searchFixturePrice, 0)
		if booked := world.bookNetworks(ctx, networkId); booked != 2 {
			t.Fatalf("%d charges were booked, want 2", booked)
		}
		searches := map[string]int64{}
		months := map[string]bool{before.Format("2006-01"): true, after.Format("2006-01"): true}
		for month := range months {
			statement, err := world.client(device.device).Statement(ctx, month)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range statement.Rows {
				searches[row.Row.Day] += row.Row.Units.Searches
			}
		}
		if len(searches) != 2 || searches[before.Format(time.DateOnly)] != 1 || searches[after.Format(time.DateOnly)] != 1 {
			t.Fatalf("the statements hold %v searches by day", searches)
		}

		// Both days balance against the signer's own count, their lost settlements URnetwork's expense.
		reconcile, err := computeservice.NewComputeSearchReconcileDay(&computeservice.ComputeSearchReconcileArgs{
			Env: world.env, Signer: world.signerClient(), Clock: world.clock, Metrics: sidecartest.NewFakeMetrics(nil),
		})
		if err != nil {
			t.Fatal(err)
		}
		world.clock.AdvanceTo(midnight.Add(24*time.Hour + 4*time.Hour))
		cost := int64(searchFixtureAmount) * sidecar.DefaultWebSearchSettings().AssetUnitNanoUsd
		for dayStart, unattributed := range map[time.Time]int64{midnight.Add(-24 * time.Hour): 2, midnight: 1} {
			result, err := reconcile.Run(ctx, dayStart)
			if err != nil || !result.Balanced || !result.SignerBalanced || result.ChargeGapCount != 0 || result.ChargeGapCostNanoUsd != 0 ||
				result.Charges.Count != 1 || result.UnattributedNanoUsd != unattributed*cost || result.ExpenseNanoUsd != unattributed*cost || !result.UnattributedPage {
				t.Fatalf("the day %s reconciles as %+v, %v", dayStart.Format(time.DateOnly), result, err)
			}
		}
	})
}

// A payee on the sanctions list is refused before a payment exists, recorded, paged, and ends the network's search
// until its record is reviewed. A settlement that went around the facilitator is charged and kept for review. While
// Base's two sources disagree nothing is signed, and signing resumes when they agree.
func TestComputeSearchSanctionsPaths(t *testing.T) {
	runComputeSearchCase(t, 10*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		device := world.addSearchers(ctx, "search-refused-payee", 1)[0]
		neighbor := world.addSearchers(ctx, "search-out-of-band", 1)[0]
		signerAlarms := func(kind string) float64 { return world.metrics.Value("urnetwork_compute_alarms_total", kind) }

		// The list's next fetch names the payee the gateway offers next.
		listed := sidecar.WebSearchAddress(searchFixtureBytes("listed payee")[:len(sidecar.WebSearchAddress{})])
		world.lists.list(listed)
		fetches, passes := world.lists.fetchCount(), world.signerPasses()
		world.clock.Advance(searchsigner.DefaultSearchSignerSettings().ListsFetchInterval)
		world.driveUntil(ctx, "the signer to fetch the new list", func() (bool, error) {
			return fetches < world.lists.fetchCount() && passes[1] < world.signerPasses()[1], nil
		})
		world.awaitSearchCaller(ctx, neighbor.device)
		device.refresh(ctx)
		neighbor.refresh(ctx)
		world.nextMinute()
		brokerPages, signerPages := searchBrokerAlarms(t, computeservice.ComputeAlarmSearchSanctionsRecord), signerAlarms(searchsigner.SearchSignerAlarmSanctionsRecord)
		world.parallel.OfferPayee(computetest.FakeEvmAddress(listed))
		device.requireRefused(ctx, "an observatory with a listed payee", sidecar.WebSearchCodePayeeRefused)
		for _, request := range world.parallel.Requests() {
			if request.Payment != nil {
				t.Fatalf("the gateway received a payment to a refused payee: %+v", request.Payment)
			}
		}
		flags, err := computemodel.ComputeSearchFlagsOf(world.env, ctx, device.networkId())
		if err != nil || len(flags) != 1 || flags[0].Reason != computemodel.ComputeSearchFlagReasonPayeeRefused || !flags[0].Open() ||
			!bytes.Equal(flags[0].Payee, listed[:]) || flags[0].SidecarId != device.device.Sidecar().Identity().SidecarId || flags[0].Transaction != nil {
			t.Fatalf("the refused payee was recorded as %+v, %v", flags, err)
		}
		if got := searchBrokerAlarms(t, computeservice.ComputeAlarmSearchSanctionsRecord) - brokerPages; got != 1 {
			t.Fatalf("the refused payee paged %v times at the broker", got)
		}
		if got := signerAlarms(searchsigner.SearchSignerAlarmSanctionsRecord) - signerPages; got != 1 {
			t.Fatalf("the refused payee paged %v times at the signer", got)
		}
		device.requireBalance(ctx, "after a refused payee", 0, 0)
		if reason := searchRefusalReason(device.requireRefused(ctx, "an observatory under review", sidecar.WebSearchCodeSearchOff)); reason != computeservice.ComputeSearchOffReasonReview {
			t.Fatalf("a suspended network's search was refused for %q", reason)
		}
		if status, _ := world.catalog(ctx, device.device, worldBlockComputeLedger); status != http.StatusOK {
			t.Fatalf("the suspension reached the network's other compute: the catalog answered %d", status)
		}
		neighbor.requireSearch(ctx, "an observatory next door")

		// An operator's review ends it.
		searchSettings := computeservice.DefaultComputeSearchSettings()
		if closed, err := computemodel.ComputeSearchFlagReview(world.env, ctx, device.networkId(), "review-example-1", searchSettings.ReviewReferenceMaxByteCount, world.clock.Now()); err != nil || closed != 1 {
			t.Fatalf("review the record: %d, %v", closed, err)
		}
		world.clock.Advance(searchSettings.SuspensionCacheMaxAge)
		device.requireSearch(ctx, "an observatory after review")
		world.finishSearches(ctx, 2, device.networkId(), neighbor.networkId())
		device.requireBalance(ctx, "after review", searchFixturePrice, 0)

		// A stranger submits the neighbor's authorization to Base itself.
		minute := world.nextMinute()
		brokerPages = searchBrokerAlarms(t, computeservice.ComputeAlarmSearchSanctionsRecord)
		authorization, err := neighbor.authorize(ctx, searchFixtureAmount)
		if err != nil {
			t.Fatal(err)
		}
		stranger := sidecar.WebSearchAddress(searchFixtureBytes("stranger")[:len(sidecar.WebSearchAddress{})])
		receipt := world.submit(stranger, authorization)
		world.finishSearches(ctx, 1, neighbor.networkId())
		flags, err = computemodel.ComputeSearchFlagsOf(world.env, ctx, neighbor.networkId())
		if err != nil || len(flags) != 1 || flags[0].Reason != computemodel.ComputeSearchFlagReasonOutOfBand || !flags[0].Open() ||
			!bytes.Equal(flags[0].Payee, authorization.GetTo()) || !bytes.Equal(flags[0].Transaction, receipt.TxHash[:]) || flags[0].SidecarId != neighbor.device.Sidecar().Identity().SidecarId {
			t.Fatalf("the out-of-band settlement was recorded as %+v, %v", flags, err)
		}
		if got := searchBrokerAlarms(t, computeservice.ComputeAlarmSearchSanctionsRecord) - brokerPages; got != 1 {
			t.Fatalf("the out-of-band settlement paged %v times", got)
		}
		neighbor.requireBalance(ctx, "after the out-of-band settlement", 2*searchFixturePrice, 0)
		world.requireSignerDay(ctx, minute, 3, 3, 3, 0)
		neighbor.requireSearch(ctx, "an observatory while the record waits")
		world.finishSearches(ctx, 1, neighbor.networkId())

		// One of Base's sources reports another block.
		world.base.Mine(1)
		latest, _, _ := world.base.Heads()
		disputed := world.base.Source(computetest.FakeBaseAlchemy)
		disputed.Disagree(latest)
		world.finalize()
		world.driveUntil(ctx, "the signer to page the disagreement", func() (bool, error) {
			return 0 < signerAlarms(searchsigner.SearchSignerAlarmBaseDisagree), nil
		})
		// The device's service client asks a 503 again with the same request, whose hold the first refusal released, and
		// keeps the first reason, the signer's. That the signer signed nothing shows below.
		if reason := searchRefusalReason(device.requireRefused(ctx, "an observatory while Base disagrees", sidecar.WebSearchCodeCapacity)); reason != "stopped" {
			t.Fatalf("a search while the signer is stopped was refused for %q", reason)
		}
		device.requireBalance(ctx, "while the signer pauses", searchFixturePrice, 0)
		world.requireSignerDay(ctx, minute, 4, 4, 4, 0)
		disputed.Agree()
		world.awaitSettled(ctx)
		device.requireSearch(ctx, "an observatory after Base agreed")
		world.finishSearches(ctx, 1, device.networkId())
		world.requireSignerDay(ctx, minute, 5, 5, 5, 0)
	})
}

// Eight devices of four networks search at once against the payer's global rate. No window takes more than its count,
// each network gets its equal share once all are active, a refusal leaves nothing held, and every search is paid and
// charged once.
func TestComputeSearchConcurrency(t *testing.T) {
	const networkCount = 4
	const devicesPerNetwork = 2
	const searchesPerDevice = 3
	runComputeSearchCase(t, 15*time.Minute, func(ctx context.Context, world *computeSearchWorld) {
		t := world.t
		world.publishClause()
		settings := computeservice.DefaultComputeSearchSettings()
		networks := make([][]*searchFixtureDevice, networkCount)
		networkIds := []sidecar.Id{}
		for index := range networks {
			networks[index] = world.addSearchers(ctx, fmt.Sprintf("search-crowd-%d", index), devicesPerNetwork)
			networkIds = append(networkIds, networks[index][0].networkId())
		}
		minute := world.nextMinute()
		type pendingSearch struct {
			network   int
			device    *searchFixtureDevice
			objective string
			err       error
		}
		pending := []*pendingSearch{}
		for index, devices := range networks {
			for member, device := range devices {
				for search := range searchesPerDevice {
					pending = append(pending, &pendingSearch{network: index, device: device, objective: fmt.Sprintf("crowd %d %d %d", index, member, search)})
				}
			}
		}
		total := len(pending)
		served := make([]int64, networkCount)
		activeBefore := 0
		for window := 0; 0 < len(pending); window += 1 {
			// Every waiting search goes at once, in one window of the payer's rate.
			start := make(chan struct{})
			var searches sync.WaitGroup
			for _, search := range pending {
				searches.Add(1)
				go func() {
					defer searches.Done()
					<-start
					_, search.err = search.device.search(ctx, search.objective)
				}()
			}
			close(start)
			searches.Wait()
			waiting, admitted, tried := []*pendingSearch{}, make([]int, networkCount), make([]int, networkCount)
			all := 0
			for _, search := range pending {
				tried[search.network] += 1
				if search.err == nil {
					admitted[search.network] += 1
					all += 1
					continue
				}
				refusal := requireSearchBrokerRefusal(t, search.objective, search.err, string(computeservice.ComputeRefusalRateLimited), computeservice.ComputeSearchRateLimitedReasonGlobal)
				if refusal.RetryAfter <= 0 || settings.GlobalWindow+time.Second < refusal.RetryAfter {
					t.Fatalf("a refused search is asked to come back in %s", refusal.RetryAfter)
				}
				waiting = append(waiting, search)
			}
			active := 0
			for index := range networks {
				if 0 < tried[index] {
					active += 1
				}
			}
			if settings.GlobalWindowCount < all {
				t.Fatalf("window %d admitted %d searches, want at most %d", window, all, settings.GlobalWindowCount)
			}
			if 0 < window {
				// every network that searched in the window before counts toward the share, so each one's is known
				share := settings.GlobalWindowCount / activeBefore
				for index := range networks {
					if want := min(share, tried[index]); admitted[index] != want {
						t.Fatalf("window %d admitted %v of %v searches, want %d for network %d", window, admitted, tried, want, index)
					}
				}
			} else if all < networkCount*(settings.GlobalWindowCount/networkCount) {
				t.Fatalf("the first window admitted %d searches", all)
			}
			for index, devices := range networks {
				served[index] += int64(admitted[index])
				devices[0].requireBalance(ctx, fmt.Sprintf("after window %d", window), 0, served[index]*searchFixturePrice)
			}
			activeBefore = active
			pending = waiting
			world.clock.Advance(settings.GlobalWindow)
		}
		if settlements := world.parallel.Settlements(); len(settlements) != total {
			t.Fatalf("the gateway settled %d payments for %d searches", len(settlements), total)
		}
		world.finishSearches(ctx, total, networkIds...)
		for index, devices := range networks {
			devices[0].requireBalance(ctx, fmt.Sprintf("network %d in the end", index), served[index]*searchFixturePrice, 0)
			if charges := world.chargesByOperation(ctx, devices[0].device); int64(len(charges)) != served[index] {
				t.Fatalf("network %d was charged %d times for %d searches", index, len(charges), served[index])
			}
		}
		day := world.signerDay(ctx, minute)
		if day.GetIssuedCount() != uint64(total) || day.GetAttributedCount() != uint64(total) || day.GetUnattributedCount() != 0 {
			t.Fatalf("the signer's day holds %v for %d searches", day, total)
		}
	})
}
