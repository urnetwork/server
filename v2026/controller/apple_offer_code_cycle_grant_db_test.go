package controller

// An App Store offer-code redemption is a credit like any other: the subscriber
// holds its cycle's data when the report is answered (PRO-GRANT-CYCLE.md). The
// binding credits at RepeatableRead, where the cycle is not granted
// (model.GrantProCycleInTx), so a redemption was Pro with none of the plan's
// data until the hourly sweep. These hold the grant made once the credit commits
// to the sweep's: the same grant, for the networks and cycles the sweep would
// grant and no other, and one for a cycle however the two meet. Needs the test
// database.

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A network that was issued the welcome offer with an App Store code sixty days
// ago, so its window holds every purchase below, and the session that reports
// its purchases.
func offerCodeCycleTestNetwork(t testing.TB, ctx context.Context, name string) (server.Id, *session.ClientSession) {
	t.Helper()
	networkId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, name, server.NewId())
	added, err := model.LoadAppleOfferCodePool(ctx, []*model.AppleOfferCode{
		{Code: "SYNTHETIC-CYCLE-" + networkId.String(), ExpiresAt: server.NowUtc().Add(30 * 24 * time.Hour)},
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, added, 1)
	offer, created, err := model.IssueOnboardingOffer(ctx, &model.IssueOnboardingOfferArgs{
		NetworkId:          networkId,
		IssuedBy:           model.OnboardingOfferIssuedByInApp,
		Surface:            model.OnboardingOfferSurfaceEmailLink,
		Tier:               "standard",
		PercentOff:         25,
		MonthsFree:         3,
		Validity:           5 * 24 * time.Hour,
		AppleOfferCodePool: true,
	})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, created, true)
	connect.AssertEqual(t, model.OnboardingOfferHasAppleCode(offer), true)
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_onboarding_offer SET issued_at = $2 WHERE network_id = $1`,
			networkId,
			server.NowUtc().Add(-60*24*time.Hour),
		))
	})
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: networkId,
		UserId:    server.NewId(),
	})
	return networkId, clientSession
}

// A redemption of the welcome offer's code, as the app reports it.
func offerCodeCycleTestClaims(name string, purchaseTime time.Time, expiresTime time.Time) map[string]any {
	return map[string]any{
		"transactionId":         name + "-transaction",
		"originalTransactionId": name + "-original",
		"productId":             offerCodeTestProductId,
		"purchaseDate":          float64(purchaseTime.UnixMilli()),
		"expiresDate":           float64(expiresTime.UnixMilli()),
		"price":                 float64(29990),
		"offerType":             float64(appleOfferTypeOfferCode),
		"offerIdentifier":       model.OnboardingAppleOfferReferenceNameDefault,
	}
}

func offerCodeCycleTestReport(t testing.TB, claims map[string]any, clientSession *session.ClientSession) string {
	t.Helper()
	result, err := VerifyAppleTransactionClaims(claims, []string{offerCodeTestProductId}, clientSession)
	connect.AssertEqual(t, err, nil)
	return result.Status
}

// The code's reference name, whatever this environment's onboarding.yml says.
func setOfferCodeCycleTestReferenceName(t testing.TB) {
	previous := appleOfferReferenceNameFunc
	appleOfferReferenceNameFunc = func() string { return model.OnboardingAppleOfferReferenceNameDefault }
	t.Cleanup(func() { appleOfferReferenceNameFunc = previous })
}

// Redeems as before the fix: the credit, and the Pro cache, with the cycle left
// to the sweep.
func withOfferCodeCycleLeftToTheSweep(callback func()) {
	previous := appleOfferCodeProRefreshFunc
	appleOfferCodeProRefreshFunc = func(ctx context.Context, networkId server.Id) {
		model.UpdateProNetwork(ctx, networkId)
	}
	defer func() { appleOfferCodeProRefreshFunc = previous }()
	callback()
}

func TestAppleOfferCodeRedemptionHoldsItsCycleGrantAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		setOfferCodeCycleTestReferenceName(t)
		networkId, clientSession := offerCodeCycleTestNetwork(t, ctx, "offercodecycle")
		purchaseTime := server.NowUtc().Truncate(time.Millisecond)
		claims := offerCodeCycleTestClaims("offer-code-cycle", purchaseTime, purchaseTime.Add(365*24*time.Hour))

		connect.AssertEqual(t, offerCodeCycleTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		if got := proCycleTestActiveBytes(ctx, networkId); got != 10*model.Tib {
			t.Fatalf("the redemption is answered and the subscriber holds %d bytes, want the cycle's full grant %d", got, 10*model.Tib)
		}
		periods, grants := proCycleTestBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(periods), 1)
		connect.AssertEqual(t, len(grants), 1)
		connect.AssertEqual(t, grants[0].startTime.Equal(purchaseTime), true)

		// a repeated report and the hourly sweep grant nothing more
		connect.AssertEqual(t, offerCodeCycleTestReport(t, claims, clientSession), VerifyPurchaseStatusAlreadyCredited)
		grantedNetworkIds, _ := model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		connect.AssertEqual(t, len(grantedNetworkIds), 0)
		_, grants = proCycleTestBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(grants), 1)
	})
}

// The grant is the sweep's own, whenever the redemption is reported: the cycle
// that is running, never one that passed, and none for a paid period that is
// over. Two networks redeem the same purchase; one is granted with its credit,
// the other by the sweep, and they hold the same.
func TestAppleOfferCodeRedemptionGrantsWhatTheSweepWould(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		setOfferCodeCycleTestReferenceName(t)

		// what a network holds, without the ids and store ids that differ
		shape := func(networkId server.Id) *reconcileTestEntitlement {
			entitlement := readReconcileTestEntitlement(t, ctx, networkId)
			for i := range entitlement.renewals {
				entitlement.renewals[i].transactionId = ""
			}
			for i := range entitlement.balances {
				entitlement.balances[i].balanceId = server.Id{}
			}
			slices.SortFunc(entitlement.balances, func(a reconcileTestBalance, b reconcileTestBalance) int {
				return int(a.startByteCount - b.startByteCount)
			})
			for i := range entitlement.cycles {
				connect.AssertEqual(t, entitlement.cycles[i].balanceId != nil, true)
				entitlement.cycles[i].balanceId = nil
			}
			return entitlement
		}

		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		for _, c := range []struct {
			name     string
			purchase time.Time
			expires  time.Time
			grants   int
		}{
			{"year-now", now.Add(-time.Minute), now.Add(365 * day), 1},
			{"month-reported-late", now.Add(-10 * day), now.Add(20 * day), 1},
			// its first monthly cycle passed unreported: only the second is due
			{"year-reported-late", now.Add(-45 * day), now.Add(320 * day), 1},
			// in the day's grace past its paid period, so the sweep looks at it
			// and grants nothing
			{"month-over", now.Add(-30*day - time.Hour), now.Add(-time.Hour), 0},
		} {
			atOnceNetworkId, atOnceSession := offerCodeCycleTestNetwork(t, ctx, "offercodeatonce"+c.name)
			sweptNetworkId, sweptSession := offerCodeCycleTestNetwork(t, ctx, "offercodeswept"+c.name)
			connect.AssertEqual(t, offerCodeCycleTestReport(t, offerCodeCycleTestClaims(c.name+"-at-once", c.purchase, c.expires), atOnceSession), VerifyPurchaseStatusCredited)
			withOfferCodeCycleLeftToTheSweep(func() {
				connect.AssertEqual(t, offerCodeCycleTestReport(t, offerCodeCycleTestClaims(c.name+"-swept", c.purchase, c.expires), sweptSession), VerifyPurchaseStatusCredited)
			})
			atOnce := shape(atOnceNetworkId)
			if _, grants := atOnce.proBalances(); len(grants) != c.grants {
				t.Fatalf("%s: %d grants with the redemption, want %d: %s", c.name, len(grants), c.grants, atOnce)
			}
			if _, grants := shape(sweptNetworkId).proBalances(); len(grants) != 0 {
				t.Fatalf("%s: a redemption left to the sweep holds %d grants before it", c.name, len(grants))
			}

			grantedNetworkIds, endedNetworkIds := model.Testing_GrantDueProCycles(ctx, server.NowUtc())
			wantGrantedNetworkIds := []server.Id{}
			if 0 < c.grants {
				wantGrantedNetworkIds = append(wantGrantedNetworkIds, sweptNetworkId)
			}
			if !slices.Equal(grantedNetworkIds, wantGrantedNetworkIds) || len(endedNetworkIds) != 0 {
				t.Fatalf("%s: the sweep granted %v and ended %v, want only the redemption left to it %v", c.name, grantedNetworkIds, endedNetworkIds, wantGrantedNetworkIds)
			}
			swept := shape(sweptNetworkId)
			if !reflect.DeepEqual(atOnce, swept) {
				t.Fatalf("%s: the redemption granted\n     %s\nthe sweep grants\n     %s", c.name, atOnce, swept)
			}
			if after := shape(atOnceNetworkId); !reflect.DeepEqual(after, atOnce) {
				t.Fatalf("%s: the sweep changed the granted redemption to %s", c.name, after)
			}
		}
	})
}

// A network whose cycle is running has had its grant for it, from whatever
// market pays for it: the redemption adds its paid period and no second grant,
// as the sweep would. The chain's next cycle, at the running one's end, is the
// redemption's to pay for.
func TestAppleOfferCodeRedemptionGrantsNothingInsideARunningCycle(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		setOfferCodeCycleTestReferenceName(t)
		networkId, clientSession := offerCodeCycleTestNetwork(t, ctx, "offercoderunning")
		periodStart := server.NowUtc().Add(-10 * 24 * time.Hour).Truncate(time.Second)
		periodEnd := periodStart.AddDate(0, 1, 0)
		credited, err := stripeCreditInvoicePaid(
			ctx, networkId, "in_offer_code_running_"+server.NewId().String(),
			model.UsdToNanoCents(3.5), periodStart, periodEnd.Add(manualPaymentGracePeriod),
		)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, credited, true)

		purchaseTime := server.NowUtc().Truncate(time.Millisecond)
		claims := offerCodeCycleTestClaims("offer-code-running", purchaseTime, purchaseTime.Add(365*24*time.Hour))
		connect.AssertEqual(t, offerCodeCycleTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)
		grantedNetworkIds, _ := model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		connect.AssertEqual(t, len(grantedNetworkIds), 0)
		periods, grants := proCycleTestBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(periods), 2)
		connect.AssertEqual(t, len(grants), 1)
		assertProCycleTestGrant(t, "the running cycle", grants[0], periodStart, periodEnd, 10*model.Tib)

		grantedNetworkIds, _ = model.Testing_GrantDueProCycles(ctx, periodEnd.Add(time.Hour))
		connect.AssertEqual(t, grantedNetworkIds, []server.Id{networkId})
		_, grants = proCycleTestBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(grants), 2)
		connect.AssertEqual(t, grants[1].startTime.Equal(periodEnd), true)
	})
}

// Two reports of one redemption and two sweeps at once: one credit, one cycle
// and one grant, whichever comes first.
func TestAppleOfferCodeConcurrentReportsAndSweepsGrantOneCycle(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 10*model.Tib)
		setOfferCodeCycleTestReferenceName(t)
		networkId, clientSession := offerCodeCycleTestNetwork(t, ctx, "offercodeconcurrent")
		purchaseTime := server.NowUtc().Add(-time.Minute).Truncate(time.Millisecond)
		claims := offerCodeCycleTestClaims("offer-code-concurrent", purchaseTime, purchaseTime.Add(365*24*time.Hour))

		start := make(chan struct{})
		var stateLock sync.Mutex
		statuses := []string{}
		errs := []error{}
		var workers sync.WaitGroup
		work := func(callback func() error) {
			workers.Add(1)
			go func() {
				defer workers.Done()
				<-start
				var workErr error
				server.HandleError(func() {
					workErr = callback()
				}, func(err error) {
					workErr = err
				})
				if workErr != nil {
					stateLock.Lock()
					defer stateLock.Unlock()
					errs = append(errs, workErr)
				}
			}()
		}
		for range 2 {
			work(func() error {
				result, err := VerifyAppleTransactionClaims(claims, []string{offerCodeTestProductId}, clientSession)
				if err != nil {
					return err
				}
				stateLock.Lock()
				defer stateLock.Unlock()
				statuses = append(statuses, result.Status)
				return nil
			})
			work(func() error {
				model.Testing_GrantDueProCycles(ctx, server.NowUtc())
				return nil
			})
		}
		close(start)
		workers.Wait()
		connect.AssertEqual(t, errs, []error{})
		slices.Sort(statuses)
		connect.AssertEqual(t, statuses, []string{VerifyPurchaseStatusAlreadyCredited, VerifyPurchaseStatusCredited})

		model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		entitlement := readReconcileTestEntitlement(t, ctx, networkId)
		periods, grants := entitlement.proBalances()
		if len(entitlement.renewals) != 1 || len(periods) != 1 || len(entitlement.cycles) != 1 || len(grants) != 1 {
			t.Fatalf("one redemption left %s, want one credit, one cycle and one grant", entitlement)
		}
		connect.AssertEqual(t, proCycleTestActiveBytes(ctx, networkId), 10*model.Tib)
	})
}

// A grant that could not be made with the credit (here, no pro.yml amount) is
// the sweep's, once: the redemption is credited and Pro either way.
func TestAppleOfferCodeRedemptionLeavesAGrantItCannotMakeToTheSweep(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		setProCycleTestData(t, 0)
		setOfferCodeCycleTestReferenceName(t)
		networkId, clientSession := offerCodeCycleTestNetwork(t, ctx, "offercodelater")
		purchaseTime := server.NowUtc().Truncate(time.Millisecond)
		claims := offerCodeCycleTestClaims("offer-code-later", purchaseTime, purchaseTime.Add(365*24*time.Hour))
		connect.AssertEqual(t, offerCodeCycleTestReport(t, claims, clientSession), VerifyPurchaseStatusCredited)
		connect.AssertEqual(t, model.IsProNetwork(ctx, networkId), true)
		connect.AssertEqual(t, proCycleTestActiveBytes(ctx, networkId), model.ByteCount(0))

		setProCycleTestData(t, 10*model.Tib)
		for range 2 {
			model.Testing_GrantDueProCycles(ctx, server.NowUtc())
		}
		_, grants := proCycleTestBalances(t, ctx, networkId)
		connect.AssertEqual(t, len(grants), 1)
		connect.AssertEqual(t, proCycleTestActiveBytes(ctx, networkId), 10*model.Tib)
	})
}
