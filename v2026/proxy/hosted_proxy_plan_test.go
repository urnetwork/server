package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// A manager whose plan has no hosted proxies, as the network of every proxy but
// allowedId has. A device built for a refused proxy fails the test.
func hostedProxyTestManager(t *testing.T, allowedId server.Id) *ProxyDeviceManager {
	t.Helper()
	manager := wgAdmissionTestManager(t)
	manager.proxyHostedReader = func(_ context.Context, proxyId server.Id) bool {
		return proxyId == allowedId
	}
	manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
		if proxyId != allowedId {
			t.Error("a device was built for a proxy its plan refuses")
		}
		return nil, errors.New("synthetic construction failure")
	}
	return manager
}

// Fails unless the response is the plan's refusal: 403 with its code and words.
// It must not be the gone refusal: a client drops a proxy that is gone, and this
// one works again with Pro.
func requireHostedProxyProRequired(t *testing.T, name string, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("%s: answered %d (%q), want 403", name, recorder.Code, strings.TrimSpace(recorder.Body.String()))
	}
	connect.AssertEqual(t, recorder.Header().Get("Content-Type"), "application/json")
	refusal := map[string]string{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("%s: body %q is not json: %v", name, recorder.Body.String(), err)
	}
	connect.AssertEqual(t, refusal, map[string]string{
		"code":  "proxy_pro_required",
		"error": model.HostedProxyProRequiredMessage,
	})
}

// The device rpc refuses a proxy its network's plan refuses on every upgrade
// form, and builds no device for it. A proxy of a network with Pro goes on to
// its device.
func TestDeviceRpcRefusesAProxyThatNeedsPro(t *testing.T) {
	configureProxyGoneTest(t)
	allowedId := server.NewId()
	handler := NewDeviceRpcHandler(hostedProxyTestManager(t, allowedId), DefaultProxySettings())
	for name, request := range proxyGoneTestDeviceRpcRequests(model.SignProxyId(server.NewId())) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		requireHostedProxyProRequired(t, name, recorder)
	}
	for name, request := range proxyGoneTestDeviceRpcRequests(model.SignProxyId(allowedId)) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: an allowed proxy answered %d, want its device's 503", name, recorder.Code)
		}
	}
}

// The control api's warmup refuses it the same way.
func TestWarmupRefusesAProxyThatNeedsPro(t *testing.T) {
	configureProxyGoneTest(t)
	manager := hostedProxyTestManager(t, server.NewId())
	api := &apiServer{
		ctx:                manager.ctx,
		proxyDeviceManager: manager,
		settings:           DefaultProxySettings(),
	}
	request := httptest.NewRequest(http.MethodPost, "/warmup", nil)
	request.RemoteAddr = "192.0.2.1:1234"
	request.Header.Set("Authorization", "Bearer "+model.SignProxyId(server.NewId()))
	recorder := httptest.NewRecorder()
	api.HandleWarmup(recorder, request)
	requireHostedProxyProRequired(t, "warmup", recorder)
}

// And so does the flow trace.
func TestFlowTraceRefusesAProxyThatNeedsPro(t *testing.T) {
	manager := hostedProxyTestManager(t, server.NewId())
	proxyId := server.NewId()
	handler := flowTraceHandler{
		auth: func(string) (server.Id, error) {
			return proxyId, nil
		},
		open: func(proxyId server.Id) (*ProxyDevice, error) {
			return manager.openProxyDeviceInPlan(proxyDeviceCaller{path: proxyDevicePathFlowTrace}, proxyId)
		},
		lookup: func(server.Id) *ProxyDevice {
			return nil
		},
	}
	request := httptest.NewRequest(http.MethodPost, flowTracePath, strings.NewReader(`{"port":443}`))
	request.Header.Set("Authorization", "Bearer synthetic")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	requireHostedProxyProRequired(t, "flow trace", recorder)
}

// A plan that cannot be read opens the device: a failed lookup must not look
// like a plan that ended.
func TestProxyDeviceOpensWhenThePlanCannotBeRead(t *testing.T) {
	manager := wgAdmissionTestManager(t)
	manager.proxyHostedReader = func(context.Context, server.Id) bool {
		panic(errors.New("synthetic plan read failure"))
	}
	builds := 0
	manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
		builds += 1
		return nil, errProxyDeviceNotFound
	}
	_, err := manager.openProxyDeviceInPlan(proxyDeviceCaller{path: proxyDevicePathWarmup}, server.NewId())
	connect.AssertEqual(t, errors.Is(err, errProxyDeviceNotFound), true)
	connect.AssertEqual(t, errors.Is(err, errHostedProxyProRequired), false)
	connect.AssertEqual(t, builds, 1)
}

// The refusal is one of a caller that is not authorized, so each path counts it
// as it counts a plan refusal, and it is told from the refusal of one feature.
func TestCheckFeatureTellsAProxyThatNeedsProFromAFeatureThatDoes(t *testing.T) {
	manager := wgAdmissionTestManager(t)
	featureAllowed, hostedAllowed := false, false
	manager.proxyFeatureReader = func(context.Context, server.Id, string) bool {
		return featureAllowed
	}
	manager.proxyHostedReader = func(context.Context, server.Id) bool {
		return hostedAllowed
	}
	check := func() error {
		return manager.checkFeature(manager.ctx, server.NewId(), model.FeatureSocksProxy)
	}

	err := check()
	connect.AssertEqual(t, errors.Is(err, errHostedProxyProRequired), true)
	connect.AssertEqual(t, errors.Is(err, errCallerNotAuthorized), true)
	connect.AssertEqual(t, proxyDeviceGone(err), false)
	hostedAllowed = true
	err = check()
	connect.AssertEqual(t, errors.Is(err, errHostedProxyProRequired), false)
	connect.AssertEqual(t, errors.Is(err, errCallerNotAuthorized), true)
	featureAllowed = true
	connect.AssertEqual(t, check(), nil)
}

// A CONNECT through a proxy that needs Pro is answered 403 at once, once, with
// the refusal's words, and builds no device. A published browser extension's
// health check fails on it and removes nothing.
func TestHttpConnectRefusesAProxyThatNeedsPro(t *testing.T) {
	configureHttpBudgetTest(t)
	manager := newHttpConnectTestManager(t)
	manager.proxyFeatureReader = func(context.Context, server.Id, string) bool {
		return false
	}
	manager.proxyHostedReader = func(context.Context, server.Id) bool {
		return false
	}
	var builds atomic.Int32
	manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
		builds.Add(1)
		return nil, errors.New("synthetic construction failure")
	}
	proxyId := server.NewId()
	seedHttpConnectTestLock(manager, proxyId, true)
	core := newHttpConnectTestProxy(manager)
	origin := httptest.NewServer(core)
	defer origin.Close()

	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(origin.URL, "http://"), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: %s\r\n\r\n", httpConnectTestBasic(proxyId))
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	connect.AssertEqual(t, response.StatusCode, http.StatusForbidden)
	// an agent's program may be the one that reads it: it offers no Pro
	if !strings.Contains(string(body), model.HostedProxyAgentMessage) || strings.Contains(string(body), "Get Pro") {
		t.Fatalf("the refusal's body is %q", body)
	}
	connect.AssertEqual(t, builds.Load(), int32(0))
	stats := core.Stats()
	if stats.ConnectDialErrors != 1 || stats.DialRefusedForbidden != 1 {
		t.Fatalf("stats %+v: want one dial and one refusal", stats)
	}
}

// A replacement instance warms the devices of the proxies its plan allows and
// leaves the refused ones alone, however recently they were used.
func TestPrewarmLeavesAProxyThatNeedsProAlone(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		allowedId, refusedId := server.NewId(), server.NewId()
		t.Setenv("WARP_HOST", "prewarmplan"+allowedId.String())
		t.Setenv("WARP_BLOCK", "g1")
		model.TouchProxyClientActivity(ctx, server.RequireHost(), server.RequireBlock(), server.NowUtc(), allowedId, refusedId)

		manager := NewProxyDeviceManagerWithDefaults(ctx)
		defer closeProxyDeviceManager(t, manager)
		manager.proxyHostedReader = func(_ context.Context, proxyId server.Id) bool {
			return proxyId == allowedId
		}
		var stateLock sync.Mutex
		builtIds := []server.Id{}
		manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
			stateLock.Lock()
			defer stateLock.Unlock()
			builtIds = append(builtIds, proxyId)
			return nil, errProxyDeviceNotFound
		}
		connect.AssertEqual(t, Prewarm(ctx, manager, DefaultProxySettings()), 0)
		stateLock.Lock()
		defer stateLock.Unlock()
		connect.AssertEqual(t, builtIds, []server.Id{allowedId})
	})
}
