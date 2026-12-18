//go:build sidecar_pending

// Exercise the mounted Play report, webhook and buyer statement as one purchase flow.
package controller_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computehandler "github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
)

const (
	playReportPath       = "/subscription/verify-play-purchase"
	playNotificationPath = "/pay/play"
	// What each Compute Mini period credits here: its 5 compute credits, the
	// mail enclave's month failing closed to none, since no catalog prices
	// cpu-1 in this process (§48.5; sidecar/controller's ComputeTierGrant)
	playTierCredits = 5
)

// Both mounted routes can independently credit and acknowledge a compute
// tier's period (§48.5, §48.6). The raced routes see the same unacknowledged
// order and resolve to one committed lot, one new account version, and one
// new entry on the buyer's statement; no acknowledgement precedes the commit.
func TestComputePlayReportAndNotificationCreditOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		clock := sidecartest.NewFakeClock(server.NowUtc().Truncate(time.Millisecond))
		env, err := core.NewProcessEnv("api", &sidecar.ServiceHost{Clock: clock, Redis: sidecarhost.NewRedis(nil)})
		if err != nil {
			t.Fatal(err)
		}
		previous := operator.GlobalEnv()
		operator.SetGlobalEnv(env)
		defer operator.SetGlobalEnv(previous)

		settings := computetest.DefaultFakeStoresSettings()
		markets, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Settings: settings, Seed: t.Name(), Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		defer markets.Close()
		play := markets.Play
		var race atomic.Pointer[playMountedRace]
		target, err := url.Parse(play.Url())
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		proxy.Transport = transport
		proxy.ModifyResponse = func(response *http.Response) error {
			if current := race.Load(); current != nil {
				return current.observe(response)
			}
			return nil
		}
		publisher := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			current := race.Load()
			if current != nil && request.Method == http.MethodPost && request.URL.Path == current.acknowledgePath {
				if err := checkMountedPlayLot(request.Context(), current.networkId, current.orderId); err != nil {
					current.uncommitted.Add(1)
					http.Error(writer, "no committed lot before the acknowledgement", http.StatusBadGateway)
					return
				}
			}
			proxy.ServeHTTP(writer, request)
		}))
		defer publisher.Close()
		playSettings := settings.Play
		restore := controller.Testing_UseComputePlayFixture(t, publisher.URL, play.TokenInfoUrl(), playSettings.PackageName, play.AccessToken())
		defer restore()
		configurePublisher := func(audience string) func() {
			return server.Vault.PushSimpleResource("google.yml", fmt.Appendf(nil,
				"webhook:\n  publisher_email: %q\n  audience: %q\n", playSettings.PublisherEmail, audience))
		}
		removeConfig := configurePublisher(playSettings.Audience)
		defer removeConfig()
		handler := router.NewRouter(ctx, api.Routes())

		newBuyer := func(name string) (server.Id, string) {
			networkId, userId := server.NewId(), server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, name, userId)
			return networkId, "Bearer " + session.NewByJwt(networkId, userId, name, false, false).Testing_Sign()
		}
		networkId, buyer := newBuyer("play-compute-buyer")
		otherNetworkId, other := newBuyer("play-compute-other")
		budgetSettings := computemodel.DefaultComputeLedgerSettings()
		rebuilt, err := computeledger.ComputeRebuild(env, ctx, budgetSettings, networkId,
			func(_ context.Context, subjects *computeledger.ComputeBudgetSubjects) ([]*computemodel.ComputeBudgetLine, error) {
				return computemodel.ComputeDefaultBudgetLines(budgetSettings, &computemodel.ComputeBudgetCaller{
					SidecarId: subjects.SidecarId, AgentId: subjects.AgentId,
				})
			})
		if err != nil || !rebuilt {
			t.Fatalf("create the buyer's empty admission projection: rebuilt=%t, %v", rebuilt, err)
		}
		month := clock.Now().Format("2006-01")
		checkViews := func(wantCount int) {
			t.Helper()
			projection, err := computemodel.ComputeProjectionRead(env, ctx, networkId)
			want := int64(wantCount) * playTierCredits * computemodel.ComputeCreditNanoUsd
			if err != nil || projection == nil || !projection.Present || projection.Marked ||
				projection.Version != fmt.Sprint(wantCount) || projection.SettledNanoUsd != want ||
				projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != 0 {
				t.Errorf("admission projection after %d periods: %+v, %v", wantCount, projection, err)
			}
			requireMountedPlayView(ctx, t, handler, buyer, month, wantCount)
		}
		productId := sidecar.ComputeStoreProductId(sidecar.ComputeTierMini)
		buy := func() *playMountedPurchase {
			purchaseToken, err := play.Subscribe(&computetest.FakePlayPurchase{
				ProductId: productId, BasePlanId: "monthly", ObfuscatedAccountId: networkId.String(),
			})
			if err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("/androidpublisher/v3/applications/%s/purchases/subscriptionsv2/tokens/%s",
				url.PathEscape(playSettings.PackageName), url.PathEscape(purchaseToken))
			acknowledgePath := fmt.Sprintf("/androidpublisher/v3/applications/%s/purchases/subscriptions/%s/tokens/%s:acknowledge",
				url.PathEscape(playSettings.PackageName), url.PathEscape(productId), url.PathEscape(purchaseToken))
			order, err := server.HttpGetRequireStatusOk(ctx, play.Url()+path,
				func(header http.Header) { header.Set("Authorization", "Bearer "+play.AccessToken()) },
				server.ResponseJsonObject[struct {
					LatestOrderId string `json:"latestOrderId"`
				}])
			if err != nil || order.LatestOrderId == "" {
				t.Fatalf("read the synthetic subscription's order id: %v", err)
			}
			report, err := json.Marshal(&controller.VerifyPlayPurchaseArgs{
				PackageName: playSettings.PackageName, ProductId: productId, PurchaseToken: purchaseToken,
			})
			if err != nil {
				t.Fatal(err)
			}
			notification := play.Notifications().Last(fmt.Sprintf("subscriptionNotification.%d", computetest.FakePlaySubscriptionPurchased))
			if notification == nil || notification.Header.Get("Authorization") == "" {
				t.Fatal("Play did not send an authenticated subscription purchase notification")
			}
			return &playMountedPurchase{
				path: path, acknowledgePath: acknowledgePath, orderId: order.LatestOrderId, purchaseToken: purchaseToken,
				report: report, notification: notification,
			}
		}
		send := func(path string, header http.Header, body []byte) *httptest.ResponseRecorder {
			request := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
			request.Header = header.Clone()
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			return response
		}
		report := func(bearer string, purchase *playMountedPurchase) *httptest.ResponseRecorder {
			header := http.Header{"Content-Type": {"application/json"}}
			if bearer != "" {
				header.Set("Authorization", bearer)
			}
			return send(playReportPath, header, purchase.report)
		}
		notify := func(purchase *playMountedPurchase) *httptest.ResponseRecorder {
			return send(playNotificationPath, purchase.notification.Header, purchase.notification.Body)
		}
		expectCode := func(label string, response *httptest.ResponseRecorder, code int) {
			t.Helper()
			if response.Code != code {
				t.Fatalf("%s returned HTTP %d, want %d", label, response.Code, code)
			}
		}
		status := func(response *httptest.ResponseRecorder) string {
			t.Helper()
			expectCode("Play app report", response, http.StatusOK)
			var result controller.VerifyStorePurchaseResult
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			return result.Status
		}
		check := func(purchase *playMountedPurchase) {
			t.Helper()
			if err := checkMountedPlayLot(ctx, networkId, purchase.orderId); err != nil {
				t.Fatal(err)
			}
		}

		reportFirst := buy()
		expectCode("report with no network credential", report("", reportFirst), http.StatusUnauthorized)
		if answer := status(report(other, reportFirst)); answer != controller.VerifyPurchaseStatusWrongNetwork {
			t.Fatalf("the other network's report returned %q", answer)
		}
		withoutBearer := reportFirst.notification.Header.Clone()
		withoutBearer.Del("Authorization")
		expectCode("notification with no bearer", send(playNotificationPath, withoutBearer, reportFirst.notification.Body), http.StatusBadRequest)
		wrongBearer := reportFirst.notification.Header.Clone()
		wrongBearer.Set("Authorization", "Bearer unknown-play-fixture-token")
		expectCode("notification with an unknown bearer", send(playNotificationPath, wrongBearer, reportFirst.notification.Body), http.StatusBadRequest)
		func() {
			restoreAudience := configurePublisher("https://wrong-audience.example/play")
			defer restoreAudience()
			expectCode("notification for another audience", notify(reportFirst), http.StatusBadRequest)
		}()
		requireMountedPlayTotal(ctx, t, networkId, 0)
		checkViews(0)

		appProof, err := json.Marshal(&controller.VerifyPlayPurchaseArgs{
			PackageName: playSettings.PackageName, ProductId: productId, PurchaseToken: reportFirst.purchaseToken,
		})
		if err != nil {
			t.Fatal(err)
		}
		checkMountedPlaySdkReport(ctx, t, handler, strings.TrimPrefix(buyer, "Bearer "), appProof)
		check(reportFirst)
		expectCode("notification after report", notify(reportFirst), http.StatusOK)
		checkViews(1)

		notifyFirst := buy()
		expectCode("notification-first purchase", notify(notifyFirst), http.StatusOK)
		check(notifyFirst)
		if got := status(report(buyer, notifyFirst)); got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("report after notification returned %q", got)
		}
		checkViews(2)

		raced := buy()
		stage := &playMountedRace{
			path: raced.path, acknowledgePath: raced.acknowledgePath, networkId: networkId, orderId: raced.orderId,
			bothReads: make(chan struct{}),
		}
		race.Store(stage)
		start := make(chan struct{})
		var group sync.WaitGroup
		var appReply, pushReply *httptest.ResponseRecorder
		group.Go(func() {
			<-start
			appReply = report(buyer, raced)
		})
		group.Go(func() {
			<-start
			pushReply = notify(raced)
		})
		close(start)
		group.Wait()
		race.Store(nil)
		// each raced route read the unacknowledged order; the acknowledgements, one
		// or two as the second read's snapshot says, all came after the commit
		if attempts := stage.acknowledgeAttempts.Load(); stage.reads.Load() != 2 || stage.uncommitted.Load() != 0 ||
			attempts < 1 || 2 < attempts || stage.acknowledged.Load() != attempts {
			t.Fatalf("publisher observed %d unacknowledged reads, %d pre-commit acknowledgements, %d acknowledgement attempts and %d successes",
				stage.reads.Load(), stage.uncommitted.Load(), attempts, stage.acknowledged.Load())
		}
		expectCode("raced report", appReply, http.StatusOK)
		expectCode("raced notification", pushReply, http.StatusOK)
		if got := status(appReply); got != controller.VerifyPurchaseStatusCredited && got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("the successful raced report returned %q", got)
		}
		check(raced)
		checkViews(3)
		if got := status(report(buyer, raced)); got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("report after a committed, acknowledged period returned %q", got)
		}
		expectCode("notification replay after the acknowledgement", notify(raced), http.StatusOK)
		check(raced)
		requireMountedPlayTotal(ctx, t, networkId, 3)
		requireMountedPlayTotal(ctx, t, otherNetworkId, 0)
		checkViews(3)
		requireMountedPlayView(ctx, t, handler, other, month, 0)
		if got := play.ConsumeCount(); got != 0 || len(play.NotBuiltRequests()) != 0 {
			t.Fatalf("Play recorded %d consumes and %d unsupported requests, want none", got, len(play.NotBuiltRequests()))
		}
	})
}

// One subscription period and both proofs issued by the test store.
type playMountedPurchase struct {
	path            string
	acknowledgePath string
	orderId         string
	purchaseToken   string
	report          []byte
	notification    *computetest.FakeStoreNotification
}

// Lose the keyed report's first answer and deliver the replay to the app.
func checkMountedPlaySdkReport(ctx context.Context, t testing.TB, handler http.Handler, jwt string, proof []byte) {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The strategy discovers its route before reporting the purchase.
		if r.Method == http.MethodGet && r.URL.Path == "/hello" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != playReportPath {
			t.Errorf("unexpected request to the purchase fixture, method %s", r.Method)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get(router.UrIdempotencyKeyHeader) == "" {
			t.Error("the SDK omitted the purchase report's idempotency key")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ctx := router.Testing_WithIdempotencyPepper(r.Context(), []byte("compute-play-test-records"))
		report := func(w http.ResponseWriter) {
			request := r.Clone(ctx)
			request.Body = io.NopCloser(bytes.NewReader(body))
			handler.ServeHTTP(w, request)
		}
		lost := httptest.NewRecorder()
		report(lost)
		if lost.Code != http.StatusOK {
			t.Errorf("first keyed Play report returned %d", lost.Code)
		}
		report(w)
	}))
	defer endpoint.Close()
	authority := endpoint.Listener.Addr().String()
	settings := connect.DefaultClientStrategySettings()
	settings.EnableResilient = false
	settings.DialContextSettings = &connect.DialContextSettings{
		DialContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
			if address != authority {
				return nil, errors.New("the SDK test can reach only the local API fixture")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	strategy := connect.NewClientStrategy(ctx, settings)
	defer strategy.Close()
	closeSdk := func(close func(context.Context) error) {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := close(closeCtx); err != nil {
			t.Error(err)
		}
	}
	appApi := sdk.NewApi(ctx, strategy, endpoint.URL)
	defer closeSdk(appApi.CloseAndWait)
	appApi.SetByJwt(jwt)
	sidecarSettings := sdk.DefaultSidecarSettings()
	sidecarSettings.DaemonSocketDir = t.TempDir()
	device, err := sdk.NewSidecarRemote(nil, sidecarSettings)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSdk(device.CloseAndWait)
	reply, err := device.Compute().StorePurchase(appApi, "google_play", string(proof))
	if err != nil {
		t.Fatalf("SDK report-first purchase: %v", err)
	}
	var answer struct {
		Status       string `json:"status"`
		Terminal     bool   `json:"terminal"`
		Finalize     string `json:"finalize"`
		RetryAfterMs int64  `json:"retry_after_ms"`
	}
	if err := json.Unmarshal([]byte(reply), &answer); err != nil {
		t.Fatal(err)
	}
	if answer.Status != controller.VerifyPurchaseStatusCredited || !answer.Terminal ||
		answer.Finalize != sdk.SidecarComputeFinalizeAcknowledge || answer.RetryAfterMs != 0 {
		t.Fatalf("SDK Play purchase returned %+v", answer)
	}
}

// Lets both mounted requests receive real snapshots taken before either
// acknowledges the subscription.
type playMountedRace struct {
	path                string
	acknowledgePath     string
	networkId           server.Id
	orderId             string
	bothReads           chan struct{}
	reads               atomic.Int64
	acknowledgeAttempts atomic.Int64
	uncommitted         atomic.Int64
	acknowledged        atomic.Int64
}

// Hold the unacknowledged reads together, then count acknowledgement results.
func (self *playMountedRace) observe(response *http.Response) error {
	request := response.Request
	switch {
	case request.Method == http.MethodGet && request.URL.Path == self.path:
		subscription := struct {
			LatestOrderId        string `json:"latestOrderId"`
			SubscriptionState    string `json:"subscriptionState"`
			AcknowledgementState string `json:"acknowledgementState"`
		}{}
		if err := readMountedPlayResponse(response, &subscription); err != nil {
			return err
		}
		if response.StatusCode != http.StatusOK || subscription.LatestOrderId != self.orderId ||
			subscription.SubscriptionState != "SUBSCRIPTION_STATE_ACTIVE" {
			return errors.New("the Publisher must return the same active period")
		}
		if subscription.AcknowledgementState != "ACKNOWLEDGEMENT_STATE_PENDING" {
			// a reread after the race, or the second read after the first acknowledged
			return nil
		}
		if self.reads.Add(1) == 2 {
			close(self.bothReads)
		}
		select {
		case <-self.bothReads:
		case <-request.Context().Done():
			return request.Context().Err()
		}
	case request.Method == http.MethodPost && request.URL.Path == self.acknowledgePath:
		self.acknowledgeAttempts.Add(1)
		if response.StatusCode == http.StatusOK {
			self.acknowledged.Add(1)
		}
	}
	return nil
}

// Reads a real fixture response for the race's assertions and restores its body
// so the proxy delivers it unmodified.
func readMountedPlayResponse(response *http.Response, answer any) error {
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return json.Unmarshal(body, answer)
}

// Read the committed period independently of the transaction responding to Play.
func checkMountedPlayLot(ctx context.Context, networkId server.Id, orderId string) (returnErr error) {
	var count int
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			rows := server.RaisePgResult(conn.Query(ctx, `
				SELECT network_id, amount_nano_usd, remaining_nano_usd FROM compute_lot
				WHERE market = $1 AND market_ref = $2
			`, int(computemodel.ComputeMarketGooglePlay), orderId))
			defer rows.Close()
			for rows.Next() {
				var owner server.Id
				var amount, remaining int64
				server.Raise(rows.Scan(&owner, &amount, &remaining))
				if owner != networkId || amount != playTierCredits*computemodel.ComputeCreditNanoUsd || remaining != amount {
					returnErr = fmt.Errorf("Play credited network %s with %d and %d remaining", owner, amount, remaining)
				}
				count += 1
			}
			server.Raise(rows.Err())
		})
	}, func(err error) {
		returnErr = err
	})
	if returnErr == nil && count != 1 {
		returnErr = fmt.Errorf("the Play order has %d ledger lots, want 1", count)
	}
	return returnErr
}

// Verify all purchases credited the intended network exactly once.
func requireMountedPlayTotal(ctx context.Context, t testing.TB, networkId server.Id, wantCount int) {
	t.Helper()
	var count int
	var total int64
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT count(*), coalesce(sum(amount_nano_usd), 0) FROM compute_lot
			WHERE market = $1 AND network_id = $2
		`, int(computemodel.ComputeMarketGooglePlay), networkId).Scan(&count, &total))
	})
	if count != wantCount || total != int64(wantCount)*playTierCredits*computemodel.ComputeCreditNanoUsd {
		t.Fatalf("the test network holds %d Play lots totaling %d, want %d periods", count, total, wantCount)
	}
}

// Compare the member's mounted balance and statement to the committed periods.
func requireMountedPlayView(ctx context.Context, t testing.TB, handler http.Handler, bearer string, month string, wantCount int) {
	t.Helper()
	get := func(path string, answer any) {
		t.Helper()
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		request.Header.Set("Authorization", bearer)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("read %s: HTTP %d", path, response.Code)
		}
		if err := json.Unmarshal(response.Body.Bytes(), answer); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	periodValue := int64(playTierCredits) * computemodel.ComputeCreditNanoUsd
	want := int64(wantCount) * periodValue
	var balance computehandler.ComputeBalanceAnswer
	get("/compute/balance", &balance)
	if balance.Version != int64(wantCount) || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want || balance.HeldNanoUsd != 0 {
		t.Errorf("mounted balance after %d periods: version %d, balance %d, available %d, held %d",
			wantCount, balance.Version, balance.BalanceNanoUsd, balance.AvailableNanoUsd, balance.HeldNanoUsd)
	}
	var statement computehandler.ComputeStatementAnswer
	get("/compute/statement?month="+month, &statement)
	if statement.Month != month || len(statement.Rows) != 0 || len(statement.Lots) != wantCount {
		t.Errorf("mounted %s statement after %d periods: month %q, %d charge rows, %d lots",
			month, wantCount, statement.Month, len(statement.Rows), len(statement.Lots))
	}
	lots := map[operator.Id]bool{}
	for _, lot := range statement.Lots {
		if lot == nil || lot.LotId == (operator.Id{}) || lots[lot.LotId] ||
			lot.Kind != int16(computemodel.ComputeLotKindSubscription) || lot.Market != int16(computemodel.ComputeMarketGooglePlay) ||
			lot.AmountNanoUsd != periodValue || lot.RemainingNanoUsd != periodValue {
			t.Errorf("mounted statement has an unexpected Play lot: %+v", lot)
			continue
		}
		lots[lot.LotId] = true
	}
}
