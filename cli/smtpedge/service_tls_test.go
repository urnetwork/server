package main

// The send authorization source holds §6.9's service TLS toward api (owner decision 821's answer 4; sig-kem-edges):
// newSendAuthorizationSource's calls offer X25519MLKEM768 alone, so an api that offers X25519 alone is sent no call
// and the gate reads UNAVAILABLE with the reason.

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
)

func TestSendAuthorizationSourceHoldsServiceTls(t *testing.T) {
	requestCount := atomic.Int64{}
	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
	}))
	// the refused handshake is the case under test, not news
	httpServer.Config.ErrorLog = log.New(io.Discard, "", 0)
	httpServer.TLS = &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}}
	httpServer.StartTLS()
	defer httpServer.Close()
	source, err := newSendAuthorizationSource(httpServer.URL, "smtpedge-bearer-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = source.Genesis(t.Context(), sidecar.NewId())
	// the service's alert for a group it lacks, which a client offering X25519 would never have drawn
	if !errors.Is(err, sidecar.ErrServiceTlsUnavailable) || !strings.Contains(err.Error(), "handshake failure") {
		t.Fatalf("not UNAVAILABLE for the group: %v", err)
	}
	if requestCount.Load() != 0 {
		t.Fatalf("%d calls reached api", requestCount.Load())
	}
}
