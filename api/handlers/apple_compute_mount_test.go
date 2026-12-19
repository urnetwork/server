//go:build sidecar_pending

package handlers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
)

const (
	appStoreReportPath       = "/subscription/verify-apple-transaction"
	appStoreNotificationPath = "/apple/notification"
	// What each Compute Mini period credits here: its 5 compute credits, the
	// mail enclave's month failing closed to none, since no catalog prices
	// cpu-1 in this process (§48.5; sidecar/controller's ComputeTierGrant)
	appStoreTierCredits = 5
)

// The two public mounted routes race over one real test ledger, each period a
// compute tier's (§48.5, §48.6). Each route also credits a period before the
// other route receives it.
func TestComputeAppStoreReportAndNotificationCreditOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		env, err := core.NewProcessEnv("api", &sidecar.ServiceHost{Clock: sidecar.RealClock{}, Redis: sidecarhost.NewRedis(nil)})
		if err != nil {
			t.Fatal(err)
		}
		previous := operator.GlobalEnv()
		operator.SetGlobalEnv(env)
		defer operator.SetGlobalEnv(previous)
		newKey := func() string {
			raw := make([]byte, 32)
			if _, err := rand.Read(raw); err != nil {
				t.Fatal(err)
			}
			return base64.StdEncoding.EncodeToString(raw)
		}
		removeKeys := server.Vault.PushSimpleResource(controller.ComputeLedgerSecretsResourceName, fmt.Appendf(nil,
			"payer_hash_key: %s\npromo_hash_key: %s\n", newKey(), newKey()))
		defer removeKeys()

		storeSettings := computetest.DefaultFakeStoresSettings()
		stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: storeSettings, Seed: t.Name(), Clock: sidecar.RealClock{}})
		if err != nil {
			t.Fatal(err)
		}
		defer stores.Close()
		store := stores.AppStore
		productId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
		app := storeSettings.AppStore
		restoreVerifier := handlers.Testing_InstallAppleComputeVerifier(store.RootCertificate(), app.BundleId, app.AppAppleId, app.Environment, productId)
		defer restoreVerifier()
		handler := router.NewRouter(ctx, api.Routes())

		newBuyer := func(name string) (server.Id, string) {
			networkId, userId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			return networkId, "Bearer " + session.NewByJwt(networkId, userId, name, false, false).Testing_Sign()
		}
		networkId, buyer := newBuyer("apple-compute-buyer")
		otherNetworkId, other := newBuyer("apple-compute-other")
		send := func(ctx context.Context, path string, bearer string, payload []byte) *httptest.ResponseRecorder {
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			if bearer != "" {
				request.Header.Set("Authorization", bearer)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		syntheticPurchase := func(payer string) (string, []byte, []byte) {
			transaction, err := store.Subscribe(&computetest.FakeApplePurchase{
				ProductId: productId, SubscriptionGroupId: "urnetwork_pro", Payer: payer, AppAccountToken: networkId.String(),
				Price: 14_990,
			})
			if err != nil {
				t.Fatal(err)
			}
			signed, err := store.SignedTransaction(transaction.TransactionId)
			if err != nil {
				t.Fatal(err)
			}
			report, err := json.Marshal(&controller.VerifyAppleTransactionArgs{SignedTransaction: signed})
			if err != nil {
				t.Fatal(err)
			}
			notification := store.Notifications().Last("SUBSCRIBED/INITIAL_BUY")
			if notification == nil {
				t.Fatal("the synthetic store did not emit a subscription notification")
			}
			return transaction.TransactionId, report, notification.Body
		}
		reportStatus := func(response *httptest.ResponseRecorder) string {
			t.Helper()
			if response.Code != http.StatusOK {
				t.Fatalf("the App Store report route returned HTTP %d", response.Code)
			}
			var result controller.VerifyStorePurchaseResult
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			return result.Status
		}
		checkNotification := func(response *httptest.ResponseRecorder) {
			t.Helper()
			if response.Code != http.StatusOK {
				t.Fatalf("the App Store notification route returned HTTP %d", response.Code)
			}
		}

		firstId, firstReport, firstNotification := syntheticPurchase("synthetic first payer")
		checkNotification(send(ctx, appStoreNotificationPath, "", firstNotification))
		requireComputeAppStoreLot(ctx, t, networkId, firstId)
		if got := reportStatus(send(ctx, appStoreReportPath, buyer, firstReport)); got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("report after notification answered %q", got)
		}

		reportFirstId, reportFirst, laterNotification := syntheticPurchase("synthetic second payer")
		if got := reportStatus(send(ctx, appStoreReportPath, buyer, reportFirst)); got != controller.VerifyPurchaseStatusCredited {
			t.Fatalf("report before notification answered %q", got)
		}
		requireComputeAppStoreLot(ctx, t, networkId, reportFirstId)
		checkNotification(send(ctx, appStoreNotificationPath, "", laterNotification))
		requireComputeAppStoreLot(ctx, t, networkId, reportFirstId)

		raceId, raceReport, raceNotification := syntheticPurchase("synthetic third payer")
		raceCtx, cancelRace := context.WithTimeout(ctx, 10*time.Second)
		defer cancelRace()
		var group sync.WaitGroup
		var reported, notified *httptest.ResponseRecorder
		err = waitForAppStoreCreditContenders(raceCtx, env, networkId, func() {
			group.Go(func() {
				reported = send(raceCtx, appStoreReportPath, buyer, raceReport)
			})
			group.Go(func() {
				notified = send(raceCtx, appStoreNotificationPath, "", raceNotification)
			})
		})
		if err != nil {
			cancelRace()
		}
		group.Wait()
		if err != nil {
			t.Fatalf("both App Store routes did not reach the buyer's credit fence: %v", err)
		}
		checkNotification(notified)
		if got := reportStatus(reported); got != controller.VerifyPurchaseStatusCredited && got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("report racing notification answered %q", got)
		}
		requireComputeAppStoreLot(ctx, t, networkId, raceId)

		checkNotification(send(ctx, appStoreNotificationPath, "", raceNotification))
		if got := reportStatus(send(ctx, appStoreReportPath, buyer, raceReport)); got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("report retry answered %q", got)
		}
		if got := reportStatus(send(ctx, appStoreReportPath, other, raceReport)); got != controller.VerifyPurchaseStatusWrongNetwork {
			t.Fatalf("another buyer's report answered %q", got)
		}
		requireComputeAppStoreLot(ctx, t, networkId, raceId)
		requireComputeAppStoreTotal(ctx, t, networkId, 3, 3*appStoreTierCredits*computemodel.ComputeCreditNanoUsd)
		requireComputeAppStoreTotal(ctx, t, otherNetworkId, 0, 0)
	})
}

// Hold the buyer's production credit fence until both routes are blocked on it.
// Returning from the transaction releases the fence and lets each route proceed.
func waitForAppStoreCreditContenders(ctx context.Context, env operator.Env, networkId server.Id, launch func()) error {
	db, err := env.Db()
	if err != nil {
		return err
	}
	return db.Tx(ctx, func(tx operator.DbTx) error {
		if err := computemodel.ComputeFenceInTx(env, ctx, tx, networkId); err != nil {
			return err
		}
		launch()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			rows, err := tx.Query(ctx, `
				SELECT count(DISTINCT waiter.pid)
				FROM pg_locks AS holder
				JOIN pg_locks AS waiter
				  ON (waiter.locktype, waiter.database, waiter.classid, waiter.objid, waiter.objsubid)
				   = (holder.locktype, holder.database, holder.classid, holder.objid, holder.objsubid)
				WHERE holder.pid = pg_backend_pid() AND holder.locktype = 'advisory' AND holder.granted
				  AND NOT waiter.granted
			`)
			if err != nil {
				return err
			}
			var waiting int
			if rows.Next() {
				err = rows.Scan(&waiting)
			}
			rows.Close()
			if err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			if waiting == 2 {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
			}
		}
	}, operator.DbIsolationReadCommitted, operator.DbRetryNone)
}

// Checks the transaction row in the actual shared compute ledger by its
// market and reference, regardless of which route entered it.
func requireComputeAppStoreLot(ctx context.Context, t testing.TB, networkId server.Id, ref string) {
	t.Helper()
	var count int
	server.Db(ctx, func(conn server.PgConn) {
		rows := server.RaisePgResult(conn.Query(ctx, `
			SELECT network_id, amount_nano_usd, remaining_nano_usd FROM compute_lot
			WHERE market = $1 AND market_ref = $2
		`, int(computemodel.ComputeMarketAppStore), ref))
		defer rows.Close()
		for rows.Next() {
			var owner server.Id
			var amount, remaining int64
			server.Raise(rows.Scan(&owner, &amount, &remaining))
			if owner != networkId || amount != appStoreTierCredits*computemodel.ComputeCreditNanoUsd || amount != remaining {
				t.Fatalf("the store credited network %s with %d and %d remaining", owner, amount, remaining)
			}
			count += 1
		}
		server.Raise(rows.Err())
	})
	if count != 1 {
		t.Fatalf("the signed transaction has %d ledger lots, want 1", count)
	}
}

func requireComputeAppStoreTotal(ctx context.Context, t testing.TB, networkId server.Id, wantCount int, wantTotal int64) {
	t.Helper()
	var count int
	var total int64
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT count(*), coalesce(sum(amount_nano_usd), 0) FROM compute_lot
			WHERE market = $1 AND network_id = $2
		`, int(computemodel.ComputeMarketAppStore), networkId).Scan(&count, &total))
	})
	if count != wantCount || total != wantTotal {
		t.Fatalf("the network has %d App Store lots totaling %d, want %d totaling %d", count, total, wantCount, wantTotal)
	}
}
