package proxy

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/localclient"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Sends one CONNECT through a proxy whose configuration is there and whose
// every device construction fails with buildErr. Returns the answer, the time
// it took and the number of constructions. Runs in the caller's bubble.
func goneTestConnect(t *testing.T, buildErr error) (statusCode int, elapsed time.Duration, buildCount int) {
	t.Helper()
	manager := newHttpConnectTestManager(t)
	proxyId := server.NewId()
	seedHttpConnectTestLock(manager, proxyId, true)
	var builds atomic.Int32
	manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
		builds.Add(1)
		return nil, buildErr
	}
	start := time.Now()
	responseDone, handlerDone := startHttpBudgetTestConnect(t, newHttpConnectTestProxy(manager), proxyId)
	statusCode = <-responseDone
	elapsed = time.Since(start)
	<-handlerDone
	return statusCode, elapsed, int(builds.Load())
}

// A client can be removed without its proxy's configuration, so the caller
// check admits the proxy and only the device's construction finds it gone. No
// retry brings it back: the CONNECT is answered at once, as for a proxy that
// does not exist. It was retried to the end of its budget and answered 504.
func TestHttpConnectThroughAGoneProxyIsAnsweredAtOnce(t *testing.T) {
	configureHttpBudgetTest(t)
	for _, goneErr := range []error{session.ErrClientInactive, session.ErrClientNotFound, errProxyDeviceNotFound} {
		deltas := proxyAdmissionTestDeltas(t, []map[string]string{
			{"protocol": "http"},
			{"protocol": "http", "outcome": "unauthorized", "reason": proxyDialReasonUnknownProxy},
		}, func() {
			synctest.Test(t, func(t *testing.T) {
				statusCode, elapsed, buildCount := goneTestConnect(t, goneErr)
				if statusCode != http.StatusBadGateway || elapsed != 0 || buildCount != 1 {
					t.Errorf("%v: answered %d after %s and %d constructions, want 502 at once after one", goneErr, statusCode, elapsed, buildCount)
				}
			})
		})
		if deltas[0] != 1 || deltas[1] != 1 {
			t.Errorf("%v: %v outcomes, %v of them an unknown proxy's; want exactly that one", goneErr, deltas[0], deltas[1])
		}
	}
}

// Every other failure to open the device may pass, so the CONNECT keeps its
// retries to the end of its budget.
func TestHttpConnectRetriesADeviceOpenThatMayPass(t *testing.T) {
	configureHttpBudgetTest(t)
	for _, passingErr := range []error{
		errors.New("synthetic construction failure"),
		session.ErrAuthUnavailable,
		session.ErrSessionStoreUnavailable,
		session.ErrSessionRevoked,
		// a credential the network's rotation retired; the next mint passes
		session.ErrByJwtInactive,
	} {
		synctest.Test(t, func(t *testing.T) {
			statusCode, elapsed, buildCount := goneTestConnect(t, passingErr)
			if statusCode != http.StatusGatewayTimeout || elapsed != hostedProxyConnectBudget || buildCount != 6 {
				t.Errorf("%v: answered %d after %s and %d constructions, want 504 after the %s budget and 6", passingErr, statusCode, elapsed, buildCount, hostedProxyConnectBudget)
			}
		})
	}
}

// A SOCKS dial through a gone proxy counts as an unknown proxy's request, not
// as a failed dial.
func TestSocksConnectThroughAGoneProxyIsAnUnknownProxy(t *testing.T) {
	configureHttpBudgetTest(t)
	deltas := proxyAdmissionTestDeltas(t, []map[string]string{
		{"protocol": "socks"},
		{"protocol": "socks", "outcome": "unauthorized", "reason": proxyDialReasonUnknownProxy},
	}, func() {
		synctest.Test(t, func(t *testing.T) {
			manager := newHttpConnectTestManager(t)
			proxyId := server.NewId()
			seedHttpConnectTestLock(manager, proxyId, true)
			manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
				return nil, session.ErrClientInactive
			}
			core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
			client, stop := serveSocksAdmissionTest(manager.ctx, core)
			if rep := socksAdmissionTestConnect(t, client, proxyId); rep == 0 {
				t.Error("a dial through a gone proxy was answered success")
			}
			client.Close()
			stop()
		})
	})
	if deltas[0] != 1 || deltas[1] != 1 {
		t.Errorf("%v outcomes, %v of them an unknown proxy's; want exactly that one", deltas[0], deltas[1])
	}
}

// Only the mint's word makes a proxy gone. A session refused right after its
// mint found the client active says nothing of the proxy: the network's
// credential may have changed in between. The next open mints again.
func TestSessionRefusedAfterItsMintIsNotAGoneProxy(t *testing.T) {
	authority := &hostedSessionTestAuthority{now: time.Unix(1_800_000_000, 0)}
	cache := newHostedSessionTestCache(authority)
	clientId := server.NewId()
	authority.refused = map[string]error{"token-1-" + clientId.String(): session.ErrByJwtInactive}

	_, _, err := cache.openAuthority(t.Context(), clientId, hostedSessionTestApiUrl, &localclient.AuthoritySettings{})
	if err == nil || proxyDeviceGone(err) {
		t.Fatalf("a session refused after its mint: %v, want a failure that may pass", err)
	}
	if hostedSessionTestOpen(t, cache, clientId); authority.mintCount != 2 {
		t.Fatalf("%d mints, want 2: the next open mints again", authority.mintCount)
	}

	authority.mintErr = session.ErrClientInactive
	if _, _, err := cache.openAuthority(t.Context(), server.NewId(), hostedSessionTestApiUrl, &localclient.AuthoritySettings{}); !proxyDeviceGone(err) {
		t.Fatalf("a mint that found no active client: %v, want a gone proxy", err)
	}
}

// A removed proxy's configuration admits its SOCKS sign-in once. The sign-in
// starts the device, whose construction finds the proxy gone, and the next
// sign-ins are refused as an unknown proxy's without another construction,
// until the caller check asks again. A program that kept using removed proxies
// signed in and failed at every dial, one construction a second each.
func TestSocksSignInOfAGoneProxyIsRefusedOnceItsDeviceFoundIt(t *testing.T) {
	configureHttpBudgetTest(t)
	deltas := proxyAdmissionTestDeltas(t, []map[string]string{
		{"protocol": "socks", "outcome": "unauthorized", "reason": proxyDialReasonUnknownProxy},
	}, func() {
		synctest.Test(t, func(t *testing.T) {
			manager := newHttpConnectTestManager(t)
			goneId, createdAgainId, passingId := server.NewId(), server.NewId(), server.NewId()
			for _, proxyId := range []server.Id{goneId, createdAgainId, passingId} {
				seedHttpConnectTestLock(manager, proxyId, true)
			}
			var goneBuilds atomic.Int32
			manager.proxyDeviceBuilder = func(proxyId server.Id) (*ProxyDevice, error) {
				if proxyId == goneId {
					goneBuilds.Add(1)
					return nil, session.ErrClientInactive
				}
				return nil, errors.New("synthetic construction failure")
			}
			core := (&socks5Server{ctx: manager.ctx, settings: DefaultProxySettings(), proxyDeviceManager: manager}).newSocksProxy()
			signIn := func(proxyId server.Id) bool {
				admitted := core.ValidUser(model.SignProxyId(proxyId), "x", "192.0.2.1:1234")
				// the device the sign-in started
				synctest.Wait()
				return admitted
			}

			if !signIn(goneId) {
				t.Fatal("the first sign-in was refused before anything found the proxy gone")
			}
			for range 29 {
				time.Sleep(time.Second)
				if signIn(goneId) {
					t.Fatal("a proxy just found gone signed in")
				}
			}
			if got := goneBuilds.Load(); got != 1 {
				t.Fatalf("%d constructions for a gone proxy in 29s, want 1", got)
			}
			// a proxy created again has an id of its own, and a failure that
			// may pass refuses no sign-in
			for range 3 {
				if !signIn(createdAgainId) || !signIn(passingId) {
					t.Fatal("another proxy's sign-in was refused")
				}
				time.Sleep(100 * time.Millisecond)
			}

			time.Sleep(manager.settings.ProxyLockCacheTtl)
			if !signIn(goneId) || goneBuilds.Load() != 2 {
				t.Fatalf("the verdict outlived its time (%d constructions, want 2)", goneBuilds.Load())
			}
		})
	})
	if deltas[0] != 29 {
		t.Errorf("%v sign-ins refused as an unknown proxy's, want 29", deltas[0])
	}
}

// A WireGuard peer of a gone proxy that keeps sending asks for a device once a
// second. The first construction's verdict answers it for as long as the
// caller check would.
func TestWgPeerOfAGoneProxyIsNotBuiltEverySecond(t *testing.T) {
	configureHttpBudgetTest(t)
	for _, c := range []struct {
		err        error
		buildCount int32
	}{
		{session.ErrClientInactive, 1},
		{errors.New("synthetic construction failure"), 29},
	} {
		synctest.Test(t, func(t *testing.T) {
			manager := newHttpConnectTestManager(t)
			var builds atomic.Int32
			manager.proxyDeviceBuilder = func(server.Id) (*ProxyDevice, error) {
				builds.Add(1)
				return nil, c.err
			}
			open := wgTunFactory(manager, server.NewId())
			for range 29 {
				if _, err := open(); !errors.Is(err, c.err) {
					t.Errorf("open = %v, want %v", err, c.err)
				}
				time.Sleep(time.Second)
			}
			if got := builds.Load(); got != c.buildCount {
				t.Errorf("%v: %d constructions in 29s, want %d", c.err, got, c.buildCount)
			}
		})
	}
}
