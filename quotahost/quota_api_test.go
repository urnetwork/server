package quotahost

// QUOTA-M2-11: the Quota over a fake transport (NewApiQuota's tests): not ready before the first over-limit
// read, the last list kept and marked stale while api is away, every call failing closed with no transport,
// and the limits cache: a hit with no source call, a §21 tightening reaching the host within LimitsTtl and
// one load, a cold caller bounded by its own ctx, and a failed load not retried before LimitsTtl.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// api's internal surface as a test holds it.
type testingQuotaApi struct {
	stateLock      sync.Mutex
	networkLimits  map[server.Id]*sidecar.QuotaLimits
	overLimit      *sidecar.QuotaOverLimit
	down           bool
	limitsCalls    int
	block          chan struct{}
	appliedBatches []*sidecar.UsageBatch
}

func newTestingQuotaApi() *testingQuotaApi {
	return &testingQuotaApi{networkLimits: map[server.Id]*sidecar.QuotaLimits{}}
}

var errTestingApiDown = errors.New("api is down")

func (self *testingQuotaApi) setDown(down bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.down = down
}

func (self *testingQuotaApi) setLimits(networkId server.Id, limits *sidecar.QuotaLimits) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.networkLimits[networkId] = limits
}

func (self *testingQuotaApi) calls() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.limitsCalls
}

func (self *testingQuotaApi) DrawOrder(ctx context.Context, networkId server.Id) ([]*LeaseBalance, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.down {
		return nil, errTestingApiDown
	}
	return nil, nil
}

func (self *testingQuotaApi) MarkSpent(ctx context.Context, networkId server.Id) error {
	return nil
}

func (self *testingQuotaApi) LoadLimits(ctx context.Context, networkId server.Id) (*sidecar.QuotaLimits, error) {
	var block chan struct{}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.limitsCalls += 1
		block = self.block
	}()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.down {
		return nil, errTestingApiDown
	}
	limits, ok := self.networkLimits[networkId]
	if !ok {
		return &sidecar.QuotaLimits{Tier: string(model.NetworkTierFree), Limits: map[string]int64{}}, nil
	}
	return cloneQuotaLimits(limits), nil
}

func (self *testingQuotaApi) LoadOverLimit(ctx context.Context) (*sidecar.QuotaOverLimit, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.down || self.overLimit == nil {
		return nil, errTestingApiDown
	}
	return cloneQuotaOverLimit(self.overLimit), nil
}

func (self *testingQuotaApi) ApplyUsageBatch(ctx context.Context, batch *sidecar.UsageBatch, carves []*model.UsageCarve) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.down {
		return errTestingApiDown
	}
	self.appliedBatches = append(self.appliedBatches, batch)
	return nil
}

// A Redis no call here reaches.
type testingUnreachedRedis struct{}

func (testingUnreachedRedis) RunScript(ctx context.Context, script *sidecar.RedisScript, keys []string, args []string) (*sidecar.RedisReply, error) {
	return nil, errors.New("no Redis in this test")
}

func newTestingApiQuota(t testing.TB, api *testingQuotaApi) (*HostQuota, *sidecartest.FakeClock) {
	t.Helper()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	var transport QuotaApiTransport
	if api != nil {
		transport = api
	}
	quota, err := NewApiQuota(t.Context(), transport, testingUnreachedRedis{}, clock, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { quota.Drain(context.Background()) })
	return quota, clock
}

// Not ready until the first over-limit list is read; while api is away the last list answers, marked stale,
// and the Quota stays ready, so the engine's own readiness decides.
func TestApiQuotaOverLimitKeepsItsLastListWhileApiIsAway(t *testing.T) {
	api := newTestingQuotaApi()
	quota, clock := newTestingApiQuota(t, api)
	if _, err := quota.OverLimit(t.Context()); err == nil {
		t.Fatal("an over-limit read with nothing to read answered")
	}
	connect.AssertEqual(t, quota.Ready(), ErrQuotaNotReady)
	spentId := connect.NewId()
	func() {
		api.stateLock.Lock()
		defer api.stateLock.Unlock()
		api.overLimit = &sidecar.QuotaOverLimit{
			StorageNetworkIdRefusals: map[connect.Id]*sidecar.QuotaRefusal{},
			SpentNetworkIdRefusals:   map[connect.Id]*sidecar.QuotaRefusal{spentId: {LimitKey: "data", Upgrade: true}},
		}
	}()
	overLimit, err := quota.OverLimit(t.Context())
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, overLimit.SpentNetworkIdRefusals[spentId] != nil, true)
	connect.AssertEqual(t, quota.Ready(), nil)
	stale, _ := quota.OverLimitStale()
	connect.AssertEqual(t, stale, false)

	api.setDown(true)
	clock.Advance(7 * time.Second)
	overLimit, err = quota.OverLimit(t.Context())
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, overLimit.SpentNetworkIdRefusals[spentId] != nil, true)
	stale, age := quota.OverLimitStale()
	connect.AssertEqual(t, stale, true)
	connect.AssertEqual(t, age, 7*time.Second)
	connect.AssertEqual(t, quota.Ready(), nil)
}

// A host with no transport fails closed on every call that needs api, and is never ready.
func TestApiQuotaWithNoTransportFailsClosed(t *testing.T) {
	quota, _ := newTestingApiQuota(t, nil)
	ctx := t.Context()
	networkId := connect.NewId()
	if _, err := quota.Limits(ctx, networkId); !errors.Is(err, ErrQuotaApiUnavailable) {
		t.Fatalf("limits answered %v", err)
	}
	if _, err := quota.OverLimit(ctx); !errors.Is(err, ErrQuotaApiUnavailable) {
		t.Fatalf("over-limit answered %v", err)
	}
	if _, err := quota.CountRate(ctx, networkId, map[string]int64{sidecar.QuotaRateKeyErasurePush: 1}, connect.NewId()); err == nil {
		t.Fatal("a rate counted with no limits")
	}
	if lease, refusal, err := quota.Lease(ctx, networkId, sidecar.QuotaMeterTls); err == nil || lease != nil || refusal != nil {
		t.Fatalf("a lease with no balances: %v, %+v, %v", lease, refusal, err)
	}
	batch := &sidecar.UsageBatch{BatchId: connect.NewId(), Producer: sidecar.QuotaProducerEvs}
	if err := quota.ReportUsage(ctx, batch); !errors.Is(err, ErrQuotaApiUnavailable) {
		t.Fatalf("a batch answered %v", err)
	}
	connect.AssertEqual(t, quota.Ready(), ErrQuotaNotReady)
}

// A cached network's limits answer with no source call however old they are, a refresh running behind:
// a tightening reaches the host within LimitsTtl and one load.
func TestQuotaLimitsServeTheCacheAndRefreshBehindIt(t *testing.T) {
	api := newTestingQuotaApi()
	quota, clock := newTestingApiQuota(t, api)
	ctx := t.Context()
	networkId := connect.NewId()
	api.setLimits(server.Id(networkId), &sidecar.QuotaLimits{Tier: string(model.NetworkTierPro), Limits: map[string]int64{"tls_endpoints": 10}})
	limits, err := quota.Limits(ctx, networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, limits.Limits["tls_endpoints"], int64(10))
	connect.AssertEqual(t, api.calls(), 1)

	// §21 tightens
	api.setLimits(server.Id(networkId), &sidecar.QuotaLimits{Tier: string(model.NetworkTierPro), Limits: map[string]int64{"tls_endpoints": 1}})
	clock.Advance(quota.settings.LimitsTtl - time.Millisecond)
	limits, _ = quota.Limits(ctx, networkId)
	connect.AssertEqual(t, limits.Limits["tls_endpoints"], int64(10))
	connect.AssertEqual(t, api.calls(), 1)
	clock.Advance(time.Millisecond)
	// stale: served, and a refresh starts behind it
	limits, _ = quota.Limits(ctx, networkId)
	connect.AssertEqual(t, limits.Limits["tls_endpoints"], int64(10))
	quota.limitsLoadGroup.Wait()
	connect.AssertEqual(t, api.calls(), 2)
	limits, _ = quota.Limits(ctx, networkId)
	connect.AssertEqual(t, limits.Limits["tls_endpoints"], int64(1))

	// the answer is the caller's own copy
	limits.Limits["tls_endpoints"] = 99
	again, _ := quota.Limits(ctx, networkId)
	connect.AssertEqual(t, again.Limits["tls_endpoints"], int64(1))
}

// A host reads the whole answer api gives: the stored bytes and a grace's kind and end beside the tier, the limits and
// the switch, from the cache as from the load, and the caller's copy is its own.
func TestQuotaLimitsAnswerIsWhole(t *testing.T) {
	api := newTestingQuotaApi()
	quota, _ := newTestingApiQuota(t, api)
	ctx := t.Context()
	networkId := connect.NewId()
	graceEndTime := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	api.setLimits(server.Id(networkId), &sidecar.QuotaLimits{
		Tier:            string(model.NetworkTierFree),
		Limits:          map[string]int64{"storage": 5},
		Enforced:        true,
		GraceKind:       sidecar.QuotaGraceKindLapse,
		GraceEndTime:    &graceEndTime,
		StoredByteCount: 42,
	})
	reads := []struct {
		name string
		read func() (*sidecar.QuotaLimits, error)
	}{
		{name: "load", read: func() (*sidecar.QuotaLimits, error) { return quota.Limits(ctx, networkId) }},
		{name: "cache", read: func() (*sidecar.QuotaLimits, error) { return quota.Limits(ctx, networkId) }},
		{name: "reload", read: func() (*sidecar.QuotaLimits, error) { return quota.ReloadLimits(ctx, networkId) }},
	}
	for _, c := range reads {
		limits, err := c.read()
		if err != nil {
			t.Fatalf("%s: %s", c.name, err)
		}
		if limits.Tier != string(model.NetworkTierFree) || limits.Limits["storage"] != 5 || !limits.Enforced ||
			limits.GraceKind != sidecar.QuotaGraceKindLapse || limits.StoredByteCount != 42 ||
			limits.GraceEndTime == nil || !limits.GraceEndTime.Equal(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s: answered %+v", c.name, limits)
		}
		// what one caller does with its copy reaches no other
		*limits.GraceEndTime = time.Time{}
		limits.Limits["storage"] = 0
	}
}

// A reload answers from a load that began after the call, never from the cache or from a load running already, and leaves
// what it found in the cache. One that fails answers the error, not the limits held.
func TestQuotaReloadLimitsReadsPastTheCache(t *testing.T) {
	api := newTestingQuotaApi()
	quota, clock := newTestingApiQuota(t, api)
	ctx := t.Context()
	networkId := connect.NewId()
	setRecipients := func(count int64) {
		api.setLimits(server.Id(networkId), &sidecar.QuotaLimits{Tier: string(model.NetworkTierFree), Limits: map[string]int64{"smtp_recipients_per_day": count}})
	}
	requireRecipients := func(limits *sidecar.QuotaLimits, err error, count int64, calls int) {
		t.Helper()
		if err != nil || limits.Limits["smtp_recipients_per_day"] != count || api.calls() != calls {
			t.Fatalf("limits %+v, %v after %d loads, want %d after %d", limits, err, api.calls(), count, calls)
		}
	}
	setRecipients(1)
	limits, err := quota.Limits(ctx, networkId)
	requireRecipients(limits, err, 1, 1)
	setRecipients(2)
	limits, err = quota.ReloadLimits(ctx, networkId)
	requireRecipients(limits, err, 2, 2)
	limits, err = quota.Limits(ctx, networkId)
	requireRecipients(limits, err, 2, 2)

	// the load running now may have read the limits before the call
	block := make(chan struct{})
	func() {
		api.stateLock.Lock()
		defer api.stateLock.Unlock()
		api.block = block
	}()
	clock.Advance(quota.settings.LimitsTtl)
	if limits, err = quota.Limits(ctx, networkId); err != nil || limits.Limits["smtp_recipients_per_day"] != 2 {
		t.Fatalf("limits %+v, %v while a load runs behind them", limits, err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := quota.ReloadLimits(ctx, networkId)
		ended <- err
	}()
	close(block)
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	if calls := api.calls(); calls != 4 {
		t.Fatalf("the reload behind a running load left %d loads, want 4", calls)
	}

	api.setDown(true)
	if limits, err := quota.ReloadLimits(ctx, networkId); limits != nil || !errors.Is(err, errTestingApiDown) {
		t.Fatalf("a failed reload answered %+v, %v", limits, err)
	}
}

// enforce_sidecar_limits's state rides the cached limits to the host's engines and changes with a refresh, as a
// tightening does: the source's answer is what Quota.Limits answers (owner decision 520). So does where the network's
// storage is, and an answer that does not say it is carried as one that does not.
func TestQuotaLimitsCarryEnforced(t *testing.T) {
	api := newTestingQuotaApi()
	quota, clock := newTestingApiQuota(t, api)
	ctx := t.Context()
	networkId := connect.NewId()
	api.setLimits(server.Id(networkId), &sidecar.QuotaLimits{Tier: string(model.NetworkTierPro), Limits: map[string]int64{"tls_endpoints": 10}})
	limits, err := quota.Limits(ctx, networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, limits.Enforced, false)
	connect.AssertEqual(t, limits.StorageHosted == nil, true)

	hosted := true
	api.setLimits(server.Id(networkId), &sidecar.QuotaLimits{
		Tier: string(model.NetworkTierPro), Limits: map[string]int64{"tls_endpoints": 10}, Enforced: true, StorageHosted: &hosted,
	})
	clock.Advance(quota.settings.LimitsTtl)
	limits, _ = quota.Limits(ctx, networkId)
	connect.AssertEqual(t, limits.Enforced, false)
	quota.limitsLoadGroup.Wait()
	limits, _ = quota.Limits(ctx, networkId)
	connect.AssertEqual(t, limits.Enforced, true)
	connect.AssertEqual(t, limits.StorageHosted != nil && *limits.StorageHosted, true)
	connect.AssertEqual(t, limits.Limits["tls_endpoints"], int64(10))
}

// A network with nothing cached waits for its first load only as long as the caller's ctx allows, and a
// load that failed is not tried again before LimitsTtl: its error answers meanwhile.
func TestQuotaLimitsColdCallerIsBoundedByItsContext(t *testing.T) {
	api := newTestingQuotaApi()
	api.block = make(chan struct{})
	quota, clock := newTestingApiQuota(t, api)
	networkId := connect.NewId()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := quota.Limits(ctx, networkId); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cold caller whose ctx ended answered %v", err)
	}
	// the load runs on: a caller with time gets its answer
	func() {
		api.stateLock.Lock()
		defer api.stateLock.Unlock()
		close(api.block)
		api.block = nil
	}()
	limits, err := quota.Limits(t.Context(), networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, limits.Tier, string(model.NetworkTierFree))
	connect.AssertEqual(t, api.calls(), 1)

	other := connect.NewId()
	api.setDown(true)
	if _, err := quota.Limits(t.Context(), other); !errors.Is(err, errTestingApiDown) {
		t.Fatalf("a failed load answered %v", err)
	}
	calls := api.calls()
	api.setDown(false)
	if _, err := quota.Limits(t.Context(), other); !errors.Is(err, errTestingApiDown) {
		t.Fatalf("a load retried at once answered %v", err)
	}
	connect.AssertEqual(t, api.calls(), calls)
	clock.Advance(quota.settings.LimitsTtl)
	limits, err = quota.Limits(t.Context(), other)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, limits.Tier, string(model.NetworkTierFree))
}

// A batch reaches api through the transport once its lease half posts it, and a zero id is refused before.
func TestApiQuotaReportsUsageThroughItsTransport(t *testing.T) {
	api := newTestingQuotaApi()
	quota, _ := newTestingApiQuota(t, api)
	batch := &sidecar.UsageBatch{
		BatchId:  connect.NewId(),
		Producer: sidecar.QuotaProducerEvs,
		Events:   []*sidecar.UsageEvent{{NetworkId: connect.NewId(), Meter: sidecar.QuotaMeterEvs, TransferByteCount: 10}},
	}
	connect.AssertEqual(t, quota.ReportUsage(t.Context(), batch), nil)
	connect.AssertEqual(t, len(api.appliedBatches), 1)
	connect.AssertEqual(t, api.appliedBatches[0].Events[0].TransferByteCount, int64(10))
	if err := quota.ReportUsage(t.Context(), &sidecar.UsageBatch{Producer: sidecar.QuotaProducerEvs}); err == nil {
		t.Fatal("a zero batch id was posted")
	}
}

// A stub of api's internal surface: each request recorded, each route answering what the test set.
type testingHttpQuotaApi struct {
	stateLock     sync.Mutex
	authorization []string
	paths         []string
	status        int
	body          map[string]string
	batches       []*QuotaApiUsageBatch
}

func (self *testingHttpQuotaApi) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.authorization = append(self.authorization, r.Header.Get("Authorization"))
	self.paths = append(self.paths, r.Method+" "+r.URL.Path)
	if r.URL.Path == QuotaApiUsageBatchPath {
		batch := &QuotaApiUsageBatch{}
		if err := json.NewDecoder(r.Body).Decode(batch); err != nil {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		self.batches = append(self.batches, batch)
	}
	if self.status != 0 && self.status != http.StatusOK {
		http.Error(w, "refused, as the test asked", self.status)
		return
	}
	for prefix, body := range self.body {
		if strings.HasPrefix(r.URL.Path, prefix) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(body))
			return
		}
	}
	w.Write([]byte("{}"))
}

func (self *testingHttpQuotaApi) setStatus(status int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.status = status
}

func (self *testingHttpQuotaApi) setBody(pathPrefix string, body string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.body[pathPrefix] = body
}

func newTestingHttpQuotaApi(t testing.TB, settings *QuotaApiSettings) (*testingHttpQuotaApi, QuotaApiTransport, string) {
	t.Helper()
	stub := &testingHttpQuotaApi{body: map[string]string{}}
	httpServer := httptest.NewServer(stub)
	t.Cleanup(httpServer.Close)
	const bearer = "synthetic-test-bearer-0123456789abcdefghijklmn"
	transport, err := NewHttpQuotaApi(httpServer.URL+"/", bearer, httpServer.Client(), settings)
	if err != nil {
		t.Fatal(err)
	}
	return stub, transport, bearer
}

// Each call reaches its route with the host's bearer, and api's answers come back as the Quota's types.
func TestHttpQuotaApiCallsEachRouteWithItsBearer(t *testing.T) {
	stub, transport, bearer := newTestingHttpQuotaApi(t, nil)
	ctx := t.Context()
	networkId := server.NewId()
	balanceId := server.NewId()
	spentId := server.NewId()
	endTime := time.Unix(1_800_000_000, 0).UTC()
	stub.setBody(QuotaApiLimitsPath, `{"tier":"pro","limits":{"tls_endpoints":10},"enforced":true}`)
	stub.setBody(QuotaApiOverLimitPath, `{"storage":[],"spent":[{"network_id":"`+spentId.String()+`","refusal":{"limit_key":"data","limit":0,"used":0,"retry_after_ms":0,"upgrade":true}}]}`)
	stub.setBody(QuotaApiDrawOrderPath, `{"balances":[{"balance_id":"`+balanceId.String()+`","credit_byte_count":-5,"credit":true,"end_time":"`+endTime.Format(time.RFC3339)+`"}]}`)

	limits, err := transport.LoadLimits(ctx, networkId)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, limits, &sidecar.QuotaLimits{Tier: "pro", Limits: map[string]int64{"tls_endpoints": 10}, Enforced: true})
	overLimit, err := transport.LoadOverLimit(ctx)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(overLimit.StorageNetworkIdRefusals), 0)
	connect.AssertEqual(t, overLimit.SpentNetworkIdRefusals[connect.Id(spentId)].Upgrade, true)
	balances, err := transport.DrawOrder(ctx, networkId)
	connect.AssertEqual(t, err, nil)
	// a negative credit never reaches a reservation
	connect.AssertEqual(t, balances, []*LeaseBalance{{BalanceId: balanceId, CreditByteCount: 0, IsCredit: true, EndTime: endTime}})
	connect.AssertEqual(t, transport.MarkSpent(ctx, networkId), nil)
	batch := &sidecar.UsageBatch{
		BatchId:     connect.NewId(),
		Producer:    sidecar.QuotaProducerTlsEdge,
		WindowStart: endTime,
		Events:      []*sidecar.UsageEvent{{NetworkId: connect.Id(networkId), Meter: sidecar.QuotaMeterTls, TransferByteCount: 7}},
	}
	carves := []*model.UsageCarve{{UsageId: server.NewId(), NetworkId: networkId, Meter: sidecar.QuotaMeterTls, BalanceId: balanceId, ByteCount: 7}}
	connect.AssertEqual(t, transport.ApplyUsageBatch(ctx, batch, carves), nil)

	stub.stateLock.Lock()
	defer stub.stateLock.Unlock()
	connect.AssertEqual(t, stub.paths, []string{
		"GET " + QuotaApiLimitsPath + networkId.String(),
		"GET " + QuotaApiOverLimitPath,
		"GET " + QuotaApiDrawOrderPath + networkId.String(),
		"POST " + QuotaApiSpentPath + networkId.String(),
		"POST " + QuotaApiUsageBatchPath,
	})
	for _, authorization := range stub.authorization {
		connect.AssertEqual(t, authorization, "Bearer "+bearer)
	}
	// the batch arrives as it was sent, carves and all
	sent, sentCarves, err := stub.batches[0].UsageBatch()
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, sent, batch)
	connect.AssertEqual(t, sentCarves, carves)
}

// Every answer but a 200 the Quota can use fails the call with ErrQuotaApiRefused, whose text names the route
// and never the bearer or a network.
func TestHttpQuotaApiRefusalsFailTheCall(t *testing.T) {
	stub, transport, bearer := newTestingHttpQuotaApi(t, &QuotaApiSettings{MaxResponseByteCount: 256, MaxRefusalByteCount: 64})
	ctx := t.Context()
	networkId := server.NewId()
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrQuotaApiRefused) {
			t.Fatalf("answered %v", err)
		}
		if strings.Contains(err.Error(), bearer) || strings.Contains(err.Error(), networkId.String()) {
			t.Fatalf("an error quoted the bearer or the network: %v", err)
		}
	}
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable, http.StatusBadRequest} {
		stub.setStatus(status)
		_, err := transport.LoadLimits(ctx, networkId)
		check(err)
		_, err = transport.LoadOverLimit(ctx)
		check(err)
		_, err = transport.DrawOrder(ctx, networkId)
		check(err)
		check(transport.MarkSpent(ctx, networkId))
		check(transport.ApplyUsageBatch(ctx, &sidecar.UsageBatch{BatchId: connect.NewId(), Producer: sidecar.QuotaProducerEvs}, nil))
	}
	stub.setStatus(http.StatusOK)
	// answers that do not parse, or that the Quota cannot use
	stub.setBody(QuotaApiLimitsPath, `{"limits":{}}`)
	_, err := transport.LoadLimits(ctx, networkId)
	check(err)
	stub.setBody(QuotaApiLimitsPath, `{"tier":`)
	_, err = transport.LoadLimits(ctx, networkId)
	check(err)
	stub.setBody(QuotaApiLimitsPath, `{"tier":"free","limits":{"`+strings.Repeat("k", 300)+`":1}}`)
	_, err = transport.LoadLimits(ctx, networkId)
	check(err)
	twice := `{"network_id":"` + networkId.String() + `","refusal":{"limit_key":"data"}}`
	stub.setBody(QuotaApiOverLimitPath, `{"storage":[`+twice+`,`+twice+`],"spent":[]}`)
	_, err = transport.LoadOverLimit(ctx)
	check(err)
	stub.setBody(QuotaApiOverLimitPath, `{"storage":[{"network_id":"`+networkId.String()+`"}],"spent":[]}`)
	_, err = transport.LoadOverLimit(ctx)
	check(err)
	stub.setBody(QuotaApiDrawOrderPath, `{"balances":[{"credit_byte_count":5}]}`)
	_, err = transport.DrawOrder(ctx, networkId)
	check(err)
}

// A transport needs a url and a bearer, and a block with no credential builds no Quota, so it stays not ready.
func TestBlockQuotaNeedsItsUrlAndCredential(t *testing.T) {
	if _, err := NewHttpQuotaApi("api.example", "bearer", nil, nil); err == nil {
		t.Fatal("a url with no scheme was taken")
	}
	if _, err := NewHttpQuotaApi("https://api.example", "", nil, nil); err == nil {
		t.Fatal("no bearer was taken")
	}
	if quota, err := NewBlockQuota(t.Context(), server.InternalGateCallerEvs, "", nil); err == nil || quota != nil {
		t.Fatal("a block with no api url built a Quota")
	}
	// the test vault holds no internal-gate-evs.yml
	if quota, err := NewBlockQuota(t.Context(), server.InternalGateCallerEvs, "https://api.example", nil); !errors.Is(err, server.ErrInternalGateCredentialRefused) || quota != nil {
		t.Fatalf("a block with no credential answered %v", err)
	}
}

// Every kind of grace api writes reaches a block, Pro's plan change among them: one network in its change window made the
// whole list unusable, so no block that started then ever got ready.
func TestQuotaApiOverLimitTakesEveryGraceKindApiWrites(t *testing.T) {
	end := time.Date(2027, 3, 6, 12, 0, 0, 0, time.UTC)
	kinds := []string{
		"", model.NetworkDowngradeGraceKindLapse, model.NetworkDowngradeGraceKindChosen, model.NetworkDowngradeGraceKindChange,
	}
	graces := map[connect.Id]*sidecar.QuotaGrace{}
	networkIds := map[string]connect.Id{}
	for _, kind := range kinds {
		networkIds[kind] = connect.NewId()
		graces[networkIds[kind]] = &sidecar.QuotaGrace{
			Kind: kind, EndTime: end, Refusal: &sidecar.QuotaRefusal{LimitKey: "storage", Used: 10, Upgrade: true},
		}
	}
	wire, err := json.Marshal(NewQuotaApiOverLimit(&sidecar.QuotaOverLimit{GraceNetworks: graces}))
	if err != nil {
		t.Fatal(err)
	}
	decoded := &QuotaApiOverLimit{}
	if err := json.Unmarshal(wire, decoded); err != nil {
		t.Fatal(err)
	}
	back, err := decoded.OverLimit()
	if err != nil {
		t.Fatalf("a block reads nothing of a list with every kind: %v", err)
	}
	for _, kind := range kinds {
		if grace := back.GraceNetworks[networkIds[kind]]; grace == nil || grace.Kind != kind || !grace.EndTime.Equal(end) {
			t.Errorf("the grace of kind %q came back as %+v", kind, grace)
		}
	}
}

// The over-limit list's grace entries (§20.7; owner decision 816) cross the wire and back as they went, a lapse's
// absent mail refusal and a Pro plan change's kind (QD-1933) included; an older answer with no grace reads none; an
// entry with no network, end or refusal, a kind of no grace's, or a network listed twice makes the answer unusable;
// and HostQuota's clone shares no refusal.
func TestQuotaApiOverLimitGraceRoundTrip(t *testing.T) {
	lapse := connect.NewId()
	chosen := connect.NewId()
	change := connect.NewId()
	end := time.Date(2027, 3, 6, 12, 0, 0, 0, time.UTC)
	refusal := func(limit int64, used int64) *sidecar.QuotaRefusal {
		return &sidecar.QuotaRefusal{LimitKey: "storage", Limit: limit, Used: used, Upgrade: true}
	}
	overLimit := &sidecar.QuotaOverLimit{
		StorageNetworkIdRefusals: map[connect.Id]*sidecar.QuotaRefusal{},
		SpentNetworkIdRefusals:   map[connect.Id]*sidecar.QuotaRefusal{},
		GraceNetworks: map[connect.Id]*sidecar.QuotaGrace{
			lapse:  {Kind: "", EndTime: end, Refusal: refusal(0, 10)},
			chosen: {Kind: sidecar.QuotaGraceKindChosen, EndTime: end, Refusal: refusal(0, 20), MailRefusal: refusal(0, 20)},
			change: {Kind: sidecar.StorageGraceKindChange, EndTime: end, Refusal: refusal(0, 30), MailRefusal: refusal(0, 30)},
		},
	}
	wire, err := json.Marshal(NewQuotaApiOverLimit(overLimit))
	if err != nil {
		t.Fatal(err)
	}
	decoded := &QuotaApiOverLimit{}
	if err := json.Unmarshal(wire, decoded); err != nil {
		t.Fatal(err)
	}
	back, err := decoded.OverLimit()
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, len(back.GraceNetworks), 3)
	connect.AssertEqual(t, back.GraceNetworks[change].Kind, sidecar.StorageGraceKindChange)
	connect.AssertEqual(t, *back.GraceNetworks[change].MailRefusal, *refusal(0, 30))
	connect.AssertEqual(t, back.GraceNetworks[lapse].Kind, "")
	connect.AssertEqual(t, back.GraceNetworks[lapse].EndTime.Equal(end), true)
	connect.AssertEqual(t, *back.GraceNetworks[lapse].Refusal, *refusal(0, 10))
	connect.AssertEqual(t, back.GraceNetworks[lapse].MailRefusal == nil, true)
	connect.AssertEqual(t, back.GraceNetworks[chosen].Kind, sidecar.QuotaGraceKindChosen)
	connect.AssertEqual(t, *back.GraceNetworks[chosen].MailRefusal, *refusal(0, 20))

	// an older api's answer
	older := &QuotaApiOverLimit{}
	connect.AssertEqual(t, json.Unmarshal([]byte(`{"storage":[],"spent":[]}`), older), nil)
	olderBack, err := older.OverLimit()
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, len(olderBack.GraceNetworks), 0)

	for _, bad := range []string{
		`{"storage":[],"spent":[],"grace":[{"end_time":"2027-03-06T12:00:00Z","refusal":{"limit_key":"storage","limit":0,"used":0,"retry_after_ms":0,"upgrade":true}}]}`,
		`{"storage":[],"spent":[],"grace":[{"network_id":"` + lapse.String() + `","refusal":{"limit_key":"storage","limit":0,"used":0,"retry_after_ms":0,"upgrade":true}}]}`,
		`{"storage":[],"spent":[],"grace":[{"network_id":"` + lapse.String() + `","end_time":"2027-03-06T12:00:00Z"}]}`,
		`{"storage":[],"spent":[],"grace":[{"network_id":"` + lapse.String() + `","kind":"paid","end_time":"2027-03-06T12:00:00Z","refusal":{"limit_key":"storage","limit":0,"used":0,"retry_after_ms":0,"upgrade":true}}]}`,
		`{"storage":[],"spent":[],"grace":[{"network_id":"` + lapse.String() + `","end_time":"2027-03-06T12:00:00Z","refusal":{"limit_key":"storage","limit":0,"used":0,"retry_after_ms":0,"upgrade":true}},{"network_id":"` + lapse.String() + `","end_time":"2027-03-06T12:00:00Z","refusal":{"limit_key":"storage","limit":0,"used":0,"retry_after_ms":0,"upgrade":true}}]}`,
	} {
		wire := &QuotaApiOverLimit{}
		if err := json.Unmarshal([]byte(bad), wire); err != nil {
			t.Fatal(err)
		}
		if _, err := wire.OverLimit(); err == nil {
			t.Errorf("%s: read as usable", bad)
		}
	}

	cloned := cloneQuotaOverLimit(back)
	cloned.GraceNetworks[chosen].Refusal.Used = 99
	connect.AssertEqual(t, back.GraceNetworks[chosen].Refusal.Used, int64(20))
}
