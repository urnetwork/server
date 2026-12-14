package quotahost

// §6.9's service TLS on the internal quota surface (owner decision 821's answer 4; D-PROTO-29; sig-kem-edges): with
// no client given, NewHttpQuotaApi's calls, every block's quota surface's, an edge's as a service's, offer
// X25519MLKEM768 alone, so an api that offers X25519 alone is sent no call and the Quota reads UNAVAILABLE with the
// reason.

import (
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

func TestHttpQuotaApiHoldsServiceTlsWithNoClientGiven(t *testing.T) {
	requestCount := atomic.Int64{}
	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
	}))
	// the refused handshake is the case under test, not news
	httpServer.Config.ErrorLog = log.New(io.Discard, "", 0)
	httpServer.TLS = &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}}
	httpServer.StartTLS()
	defer httpServer.Close()
	transport, err := NewHttpQuotaApi(httpServer.URL, "quota-bearer-secret", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = transport.LoadLimits(t.Context(), server.NewId())
	// the service's alert for a group it lacks, which a client offering X25519 would never have drawn
	if !errors.Is(err, ErrQuotaApiRefused) || !errors.Is(err, sidecar.ErrServiceTlsUnavailable) || !strings.Contains(err.Error(), "handshake failure") {
		t.Fatalf("not UNAVAILABLE for the group: %v", err)
	}
	if strings.Contains(err.Error(), "quota-bearer-secret") {
		t.Fatal("the refusal quotes the bearer")
	}
	if requestCount.Load() != 0 {
		t.Fatalf("%d calls reached api", requestCount.Load())
	}
}
