package dnshost

// The dns edge's feed holds §6.9's service TLS toward the dns API (owner decision 821's answer 4; D-PROTO-29;
// sig-kem-edges): with no feed given, the edge's first poll offers X25519MLKEM768 alone over TLS 1.3, so a dns API,
// or a middlebox, that offers X25519 alone is sent no request, and the edge serves nothing it has not verified.

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"
)

func TestEdgeHostFeedHoldsServiceTls(t *testing.T) {
	type hello struct {
		groups   []tls.CurveID
		versions []uint16
	}
	hellos := make(chan hello, 16)
	requestCount := atomic.Int64{}
	dnsApi := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
	}))
	// the refused handshake is the case under test, not news
	dnsApi.Config.ErrorLog = log.New(io.Discard, "", 0)
	dnsApi.TLS = &tls.Config{
		CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
		GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case hellos <- hello{groups: slices.Clone(info.SupportedCurves), versions: slices.Clone(info.SupportedVersions)}:
			default:
			}
			return nil, nil
		},
	}
	dnsApi.StartTLS()
	defer dnsApi.Close()

	// the clock never moves, so after the first poll fails the next waits for good
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	keys := newHostTestKeys(t, clock.Now())
	host := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil).ServiceHost()
	engine, err := NewEdgeHost(t.Context(), host, &HostSettings{
		Dns:               hostTestSettings(t, keys),
		ApiUrl:            dnsApi.URL,
		SecretDirectory:   hostTestSecrets(t, map[string]string{HostZskFileName: keys.zskRecord.PrivateKeyString(keys.zsk)}),
		SnapshotDirectory: t.TempDir(),
	}, &HostDeps{Bearer: "dns-edge-bearer-secret", ProbeDialer: hostTestDialer{}})
	if err != nil {
		t.Fatal(err)
	}
	edgeHost := engine.(*EdgeHost)
	defer edgeHost.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	select {
	case offer := <-hellos:
		if !slices.Equal(offer.groups, []tls.CurveID{tls.X25519MLKEM768}) || !slices.Equal(offer.versions, []uint16{tls.VersionTLS13}) {
			t.Fatalf("offered groups %v over versions %x", offer.groups, offer.versions)
		}
	case <-ctx.Done():
		t.Fatal("the edge never polled its feed")
	}
	if requestCount.Load() != 0 || edgeHost.Ready() {
		t.Fatalf("%d requests reached the dns API, ready %t", requestCount.Load(), edgeHost.Ready())
	}
}
