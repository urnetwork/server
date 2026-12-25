//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-1's renewal, told by the app and by the store at the same time.

package sidecare2e

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
)

// A month after Dana's phones bought Compute Mini, each store renews it. The app's report of the new period and the
// store's notice of it race at the ledger, and the month's grant is credited once, beside the first month's.
func TestE2eUserPay1Renewal(t *testing.T) {
	run := readUserPayRun(t, "PAY-1", 1)
	closing := newPayStripeClose(t, "PAY-1")
	storeClock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Second))
	childOutput, ranChild := runComputeLedgerStripeWithClock(t, nil, newComputeLedgerWorld, storeClock, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-renewal"
		settings.OwnerDeviceCount = 1
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		cleo, err := world.NewPerson(ctx, "cleo-renewal")
		if err != nil {
			t.Fatal(err)
		}
		device := team.Owner.Devices()[0]
		world.awaitApiProjection(ctx, device)
		dana := world.client(device)
		computeledger.RegisterComputeSpendableService(settings.Name, computeLedgerStripeBuyer{networkId: sidecar.Id(team.NetworkId)})
		transfer := model.GetTransferBalanceSummary(ctx, team.NetworkId)

		productId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
		stores := computetest.DefaultFakeStoresSettings()
		apple, play := world.markets.AppStore, world.markets.Play
		// the App Store's signatures are read on the store's own clock, which the case moves by a month
		defer handlers.Testing_InstallAppleComputeVerifierAt(storeClock.Now, apple.RootCertificate(), stores.AppStore.BundleId,
			stores.AppStore.AppAppleId, stores.AppStore.Environment, productId)()
		defer controller.Testing_UseComputePlayFixture(t, play.Url(), play.TokenInfoUrl(), stores.Play.PackageName, play.AccessToken())()
		defer server.Vault.PushSimpleResource("google.yml", fmt.Appendf(nil,
			"webhook:\n  publisher_email: %q\n  audience: %q\n", stores.Play.PublisherEmail, stores.Play.Audience))()
		reportWithSdk := newUserPaySdkReporter(ctx, world, team.Owner.Root)

		const grant = userPayStoreTierCredits * computeLedgerCredit
		months := []time.Time{}
		// Both stores sold the plan for each month so far: one grant a store and month, whole, and nothing else.
		requireGrants := func() {
			t.Helper()
			want := int64(2*len(months)) * grant
			balance, err := dana.Balance(ctx)
			if err != nil || balance == nil || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want || balance.HeldNanoUsd != 0 ||
				balance.PromoNanoUsd != 0 || balance.State != sidecar.ComputeAccountStateActive {
				t.Fatalf("the balance after %d months of two plans is %+v, %v, want %d", len(months), balance, err, want)
			}
			for _, credited := range months {
				statement, err := dana.Statement(ctx, credited.UTC().Format("2006-01"))
				if err != nil {
					t.Fatalf("the statement of %s: %v", credited.UTC().Format("2006-01"), err)
				}
				lots := map[sidecar.ComputeMarket]int{}
				for _, lot := range statement.Lots {
					if lot.Kind != sidecar.ComputeLotKindSubscription || lot.AmountNanoUsd != grant || lot.RemainingNanoUsd != grant ||
						lot.ReversedTime != nil || !lot.CreateTime.Equal(credited) {
						t.Fatalf("the statement lists %+v, want the plan's %d credited at %s", lot, grant, credited)
					}
					lots[lot.Market] += 1
				}
				if want := map[sidecar.ComputeMarket]int{sidecar.ComputeMarketAppStore: 1, sidecar.ComputeMarketGooglePlay: 1}; !reflect.DeepEqual(lots, want) {
					t.Fatalf("the statement of %s lists the grants %v, want one a store", credited.UTC().Format("2006-01"), lots)
				}
			}
			if after := model.GetTransferBalanceSummary(ctx, team.NetworkId); !reflect.DeepEqual(transfer, after) {
				t.Fatalf("the plan's grants changed the transfer balance from %+v to %+v", transfer, after)
			}
		}

		storeClock.AdvanceTo(world.clock.Now())
		subscribed := subscribeUserPayApple(world, team.NetworkId, productId)
		purchaseToken, err := play.Subscribe(&computetest.FakePlayPurchase{
			ProductId: productId, BasePlanId: "monthly", ObfuscatedAccountId: team.NetworkId.String(),
		})
		if err != nil {
			t.Fatal(err)
		}
		months = append(months, world.clock.Now())
		creditUserPayStorePeriod(ctx, world, team, cleo, newUserPayApplePeriod(world, "SUBSCRIBED/INITIAL_BUY", signUserPayAppleReport(world, subscribed.TransactionId)), reportWithSdk)
		creditUserPayStorePeriod(ctx, world, team, cleo, newUserPayPlayPeriod(world, computetest.FakePlaySubscriptionPurchased, productId, purchaseToken), reportWithSdk)
		requireGrants()

		// The month ends, and each store charges Dana for the next. The database keeps a time in milliseconds.
		renewed := subscribed.ExpiresDate.Truncate(time.Millisecond).Add(time.Hour)
		world.clock.AdvanceTo(renewed)
		storeClock.AdvanceTo(renewed)
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		bill, err := apple.Renew(subscribed.OriginalTransactionId)
		if err != nil {
			t.Fatalf("renew the plan in the App Store: %v", err)
		}
		if _, err := play.Renew(purchaseToken); err != nil {
			t.Fatalf("renew the plan in Play: %v", err)
		}
		months = append(months, world.clock.Now())
		creditUserPayStorePeriod(ctx, world, team, cleo, newUserPayApplePeriod(world, "DID_RENEW", signUserPayAppleReport(world, bill.TransactionId)), reportWithSdk)
		creditUserPayStorePeriod(ctx, world, team, cleo, newUserPayPlayPeriod(world, computetest.FakePlaySubscriptionRenewed, productId, purchaseToken), reportWithSdk)
		requireGrants()
		// written last: a write before the grants would move the transfer balance they are held not to change
		note := closing.tierNote(ctx, t, team.WorldNetwork)
		closing.expectWallets(ctx, t, &payWallet{
			network: team.WorldNetwork, credited: int64(2*len(months)) * grant, files: []*caseRepoFile{note},
			statements: []string{"repo_create(directory)", "repo_create", "repo_grant"},
			says:       []string{"state      " + string(sidecar.ComputeAccountStateActive)},
		})
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}
