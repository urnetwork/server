package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Signs proxy ids with a synthetic secret for the test.
func configureProxyGoneTest(t *testing.T) {
	t.Helper()
	t.Cleanup(server.Vault.PushSimpleResource("proxy.yml", []byte("secrets:\n  - synthetic-proxy-gone-secret\n")))
}

// A manager whose every device construction fails with err.
func proxyGoneTestManager(t *testing.T, err error) *ProxyDeviceManager {
	t.Helper()
	manager := wgAdmissionTestManager(t)
	manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
		return nil, err
	}
	return manager
}

// Fails unless the response is the gone refusal: 401 with the proxy_gone code.
func requireProxyGone(t *testing.T, name string, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("%s: answered %d (%q), want 401", name, recorder.Code, strings.TrimSpace(recorder.Body.String()))
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("%s: content type %q, want application/json", name, contentType)
	}
	var refusal struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("%s: body %q is not json: %v", name, recorder.Body.String(), err)
	}
	if refusal.Code != proxyGoneCode {
		t.Fatalf("%s: code %q, want %q", name, refusal.Code, proxyGoneCode)
	}
}

// The device rpc upgrade forms a remote sends: the browser websocket with the
// signed proxy id in the query, the native websocket with it in Authorization,
// and the native framed upgrade.
func proxyGoneTestDeviceRpcRequests(signedProxyId string) map[string]*http.Request {
	browser := httptest.NewRequest(http.MethodGet, deviceRpcPath+"?proxy="+url.QueryEscape(signedProxyId), nil)
	browser.Header.Set("Connection", "Upgrade")
	browser.Header.Set("Upgrade", "websocket")

	native := httptest.NewRequest(http.MethodGet, deviceRpcPath, nil)
	native.Header.Set("Authorization", "Bearer "+signedProxyId)
	native.Header.Set("Connection", "Upgrade")
	native.Header.Set("Upgrade", "websocket")

	framed := httptest.NewRequest(http.MethodGet, deviceRpcPath, nil)
	framed.Header.Set("Authorization", "Bearer "+signedProxyId)
	framed.Header.Set("Connection", "Upgrade")
	framed.Header.Set("Upgrade", connect.H1FramerXlProtocol)

	return map[string]*http.Request{
		"browser websocket": browser,
		"native websocket":  native,
		"framed upgrade":    framed,
	}
}

// A proxy whose client is no longer active, or whose configuration was
// removed, is refused with 401 proxy_gone on every device rpc upgrade form.
// The handler answered it 503 "device unavailable", which remotes retried at
// their reconnect pace: on 2026-12-08 twenty such proxies' remotes made
// about 2.7 requests a second each for minutes.
func TestDeviceRpcRefusesGoneProxy(t *testing.T) {
	configureProxyGoneTest(t)
	for _, goneErr := range []error{session.ErrClientInactive, errProxyDeviceNotFound} {
		manager := proxyGoneTestManager(t, goneErr)
		handler := NewDeviceRpcHandler(manager, DefaultProxySettings())
		signedProxyId := model.SignProxyId(server.NewId())
		// the later requests are answered from the creation cooldown, which
		// keeps the verdict
		for name, request := range proxyGoneTestDeviceRpcRequests(signedProxyId) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			requireProxyGone(t, goneErr.Error()+": "+name, recorder)
		}
	}
}

// Any other open failure may pass, so it stays 503.
func TestDeviceRpcOtherOpenFailureIsUnavailable(t *testing.T) {
	configureProxyGoneTest(t)
	manager := proxyGoneTestManager(t, errors.New("synthetic construction failure"))
	handler := NewDeviceRpcHandler(manager, DefaultProxySettings())
	for name, request := range proxyGoneTestDeviceRpcRequests(model.SignProxyId(server.NewId())) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: answered %d, want 503", name, recorder.Code)
		}
	}
}

// The control api's warmup refuses a gone proxy the same way. It answered a
// server error, 500, with the session's message as the body.
func TestWarmupRefusesGoneProxy(t *testing.T) {
	configureProxyGoneTest(t)
	for _, goneErr := range []error{session.ErrClientInactive, errProxyDeviceNotFound} {
		manager := proxyGoneTestManager(t, goneErr)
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
		requireProxyGone(t, goneErr.Error()+": warmup", recorder)
	}
}

// The flow trace refuses a gone proxy the same way. It answered 503.
func TestFlowTraceRefusesGoneProxy(t *testing.T) {
	owner := server.NewId()
	handler := flowTraceHandler{
		auth: func(string) (server.Id, error) {
			return owner, nil
		},
		open: func(server.Id) (*ProxyDevice, error) {
			return nil, session.ErrClientInactive
		},
		lookup: func(server.Id) *ProxyDevice {
			return nil
		},
	}
	request := httptest.NewRequest(http.MethodPost, flowTracePath, strings.NewReader(`{"port":443}`))
	request.Header.Set("Authorization", "Bearer synthetic")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	requireProxyGone(t, "flow trace", recorder)
}
