//go:build sidecar_pending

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
	playPackCredits      = 25
)

// Both mounted routes can independently credit and consume a purchase. The
// raced routes see the same unconsumed order and resolve to one committed lot,
// one new account version, and one new entry on the buyer's statement.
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
			if current != nil && request.Method == http.MethodPost && request.URL.Path == current.path+":consume" {
				if err := checkMountedPlayLot(request.Context(), current.networkId, current.orderId); err != nil {
					current.uncommitted.Add(1)
					http.Error(writer, "no committed lot before the consume", http.StatusBadGateway)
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
			want := int64(wantCount) * playPackCredits * computemodel.ComputeCreditNanoUsd
			if err != nil || projection == nil || !projection.Present || projection.Marked ||
				projection.Version != fmt.Sprint(wantCount) || projection.SettledNanoUsd != want ||
				projection.HoldsNanoUsd != 0 || projection.UnsettledNanoUsd != 0 {
				t.Errorf("admission projection after %d packs: %+v, %v", wantCount, projection, err)
			}
			requireMountedPlayView(ctx, t, handler, buyer, month, wantCount)
		}
		productId := sidecar.ComputeStoreProductId(false, playPackCredits)
		buy := func() *playMountedPurchase {
			purchaseToken, err := play.BuyConsumable(&computetest.FakePlayPurchase{
				ProductId: productId, ObfuscatedAccountId: networkId.String(),
			})
			if err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("/androidpublisher/v3/applications/%s/purchases/products/%s/tokens/%s",
				url.PathEscape(playSettings.PackageName), url.PathEscape(productId), url.PathEscape(purchaseToken))
			order, err := server.HttpGetRequireStatusOk(ctx, play.Url()+path,
				func(header http.Header) { header.Set("Authorization", "Bearer "+play.AccessToken()) },
				server.ResponseJsonObject[struct {
					OrderId string `json:"orderId"`
				}])
			if err != nil || order.OrderId == "" {
				t.Fatalf("read the synthetic purchase's order id: %v", err)
			}
			report, err := json.Marshal(&controller.VerifyPlayPurchaseArgs{
				PackageName: playSettings.PackageName, ProductId: productId, PurchaseToken: purchaseToken,
			})
			if err != nil {
				t.Fatal(err)
			}
			notification := play.Notifications().Last("oneTimeProductNotification.1")
			if notification == nil || notification.Header.Get("Authorization") == "" {
				t.Fatal("Play did not send an authenticated one-time purchase notification")
			}
			return &playMountedPurchase{path: path, orderId: order.OrderId, purchaseToken: purchaseToken, report: report, notification: notification}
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
		if got := play.ConsumeCount(); got != 0 {
			t.Fatalf("rejected requests consumed %d purchases", got)
		}
		checkViews(0)

		appProof, err := json.Marshal(struct {
			controller.VerifyPlayPurchaseArgs
			Consumable bool `json:"consumable"`
		}{
			VerifyPlayPurchaseArgs: controller.VerifyPlayPurchaseArgs{
				PackageName: playSettings.PackageName, ProductId: productId, PurchaseToken: reportFirst.purchaseToken,
			},
			Consumable: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		checkMountedPlaySdkReport(ctx, t, handler, strings.TrimPrefix(buyer, "Bearer "), appProof)
		check(reportFirst)
		if got := play.ConsumeCount(); got != 1 {
			t.Fatalf("the report-first purchase left %d consumes, want 1", got)
		}
		expectCode("notification after report", notify(reportFirst), http.StatusOK)
		checkViews(1)

		notifyFirst := buy()
		expectCode("notification-first purchase", notify(notifyFirst), http.StatusOK)
		check(notifyFirst)
		if got := play.ConsumeCount(); got != 2 {
			t.Fatalf("the notification-first purchase left %d consumes, want 2", got)
		}
		if got := status(report(buyer, notifyFirst)); got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("report after notification returned %q", got)
		}
		checkViews(2)

		raced := buy()
		stage := &playMountedRace{path: raced.path, networkId: networkId, orderId: raced.orderId, bothReads: make(chan struct{})}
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
		attempts, duplicates := stage.consumeAttempts.Load(), stage.alreadyConsumed.Load()
		if stage.reads.Load() != 2 || stage.uncommitted.Load() != 0 || stage.consumed.Load() != 1 ||
			duplicates > 1 || attempts != 1+duplicates {
			t.Fatalf("publisher observed %d unconsumed reads, %d pre-commit consumes, %d consume attempts, %d successes and %d already-consumed answers",
				stage.reads.Load(), stage.uncommitted.Load(), attempts, stage.consumed.Load(), duplicates)
		}
		if appReply.Code == http.StatusOK {
			if got := status(appReply); got != controller.VerifyPurchaseStatusCredited && got != controller.VerifyPurchaseStatusAlreadyCredited {
				t.Fatalf("the successful raced report returned %q", got)
			}
		}
		switch {
		case appReply.Code == http.StatusOK && pushReply.Code == http.StatusOK:
		case duplicates == 1 && appReply.Code == http.StatusOK && pushReply.Code == http.StatusInternalServerError:
			t.Log("the notification race returned a retryable error after Play reported an already-consumed order")
		case duplicates == 1 && appReply.Code == http.StatusInternalServerError && pushReply.Code == http.StatusOK:
			t.Log("the report race returned a retryable error after Play reported an already-consumed order")
		default:
			t.Fatalf("the race returned report HTTP %d and notification HTTP %d", appReply.Code, pushReply.Code)
		}
		check(raced)
		checkViews(3)
		if got := status(report(buyer, raced)); got != controller.VerifyPurchaseStatusAlreadyCredited {
			t.Fatalf("report after a committed, consumed purchase returned %q", got)
		}
		expectCode("notification replay after consumption", notify(raced), http.StatusOK)
		check(raced)
		requireMountedPlayTotal(ctx, t, networkId, 3)
		requireMountedPlayTotal(ctx, t, otherNetworkId, 0)
		checkViews(3)
		requireMountedPlayView(ctx, t, handler, other, month, 0)
		if got := play.ConsumeCount(); got != 3 || len(play.NotBuiltRequests()) != 0 {
			t.Fatalf("Play recorded %d successful consumes and %d unsupported requests", got, len(play.NotBuiltRequests()))
		}
	})
}

type playMountedPurchase struct {
	path          string
	orderId       string
	purchaseToken string
	report        []byte
	notification  *computetest.FakeStoreNotification
}

func checkMountedPlaySdkReport(ctx context.Context, t testing.TB, handler http.Handler, jwt string, proof []byte) {
	t.Helper()
	endpoint := httptest.NewServer(handler)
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
		answer.Finalize != sdk.SidecarComputeFinalizeNone || answer.RetryAfterMs != 0 {
		t.Fatalf("SDK Play purchase returned %+v", answer)
	}
}

// Lets both mounted requests receive real snapshots taken before either
// consume. Play supplies the duplicate consume refusal itself.
type playMountedRace struct {
	path            string
	networkId       server.Id
	orderId         string
	bothReads       chan struct{}
	reads           atomic.Int64
	consumeAttempts atomic.Int64
	uncommitted     atomic.Int64
	consumed        atomic.Int64
	alreadyConsumed atomic.Int64
}

func (self *playMountedRace) observe(response *http.Response) error {
	request := response.Request
	switch {
	case request.Method == http.MethodGet && request.URL.Path == self.path:
		purchase := struct {
			ConsumptionState *int `json:"consumptionState"`
		}{}
		if err := readMountedPlayResponse(response, &purchase); err != nil {
			return err
		}
		if response.StatusCode != http.StatusOK || purchase.ConsumptionState == nil || *purchase.ConsumptionState != 0 {
			return errors.New("each raced purchase request must see the unconsumed order")
		}
		if self.reads.Add(1) == 2 {
			close(self.bothReads)
		}
		select {
		case <-self.bothReads:
		case <-request.Context().Done():
			return request.Context().Err()
		}
	case request.Method == http.MethodPost && request.URL.Path == self.path+":consume":
		self.consumeAttempts.Add(1)
		if response.StatusCode == http.StatusOK {
			self.consumed.Add(1)
			return nil
		}
		refusal := struct {
			Error struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}{}
		if err := readMountedPlayResponse(response, &refusal); err != nil {
			return err
		}
		if response.StatusCode == http.StatusBadRequest && refusal.Error.Status == "FAILED_PRECONDITION" &&
			strings.Contains(refusal.Error.Message, "already consumed") {
			self.alreadyConsumed.Add(1)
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
				if owner != networkId || amount != playPackCredits*computemodel.ComputeCreditNanoUsd || remaining != amount {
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
	if count != wantCount || total != int64(wantCount)*playPackCredits*computemodel.ComputeCreditNanoUsd {
		t.Fatalf("the test network holds %d Play lots totaling %d, want %d packs", count, total, wantCount)
	}
}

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
	packValue := int64(playPackCredits) * computemodel.ComputeCreditNanoUsd
	want := int64(wantCount) * packValue
	var balance computehandler.ComputeBalanceAnswer
	get("/compute/balance", &balance)
	if balance.Version != int64(wantCount) || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want || balance.HeldNanoUsd != 0 {
		t.Errorf("mounted balance after %d packs: version %d, balance %d, available %d, held %d",
			wantCount, balance.Version, balance.BalanceNanoUsd, balance.AvailableNanoUsd, balance.HeldNanoUsd)
	}
	var statement computehandler.ComputeStatementAnswer
	get("/compute/statement?month="+month, &statement)
	if statement.Month != month || len(statement.Rows) != 0 || len(statement.Lots) != wantCount {
		t.Errorf("mounted %s statement after %d packs: month %q, %d charge rows, %d lots",
			month, wantCount, statement.Month, len(statement.Rows), len(statement.Lots))
	}
	lots := map[operator.Id]bool{}
	for _, lot := range statement.Lots {
		if lot == nil || lot.LotId == (operator.Id{}) || lots[lot.LotId] ||
			lot.Kind != int16(computemodel.ComputeLotKindPurchase) || lot.Market != int16(computemodel.ComputeMarketGooglePlay) ||
			lot.AmountNanoUsd != packValue || lot.RemainingNanoUsd != packValue {
			t.Errorf("mounted statement has an unexpected Play lot: %+v", lot)
			continue
		}
		lots[lot.LotId] = true
	}
}
