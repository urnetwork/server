package main

// The platform role's report-key route holds §6.9's service TLS toward api (owner decision 821's answer 4;
// sig-kem-edges): newPlatformReportKeyGateSource's calls offer X25519MLKEM768 alone over TLS 1.3, so an api that
// offers X25519 alone is sent no call and the intake reads no key, and, as the route's own client does, it follows no
// redirect, so the bearer goes to api's own url alone. The notice gate's client is server's tests'.

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

func TestPlatformReportKeyGateSourceHoldsServiceTls(t *testing.T) {
	type hello struct {
		groups   []tls.CurveID
		versions []uint16
	}
	hellos := make(chan hello, 1)
	requestCount := atomic.Int64{}
	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
	}))
	// the refused handshake is the case under test, not news
	httpServer.Config.ErrorLog = log.New(io.Discard, "", 0)
	httpServer.TLS = &tls.Config{
		CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
		GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case hellos <- hello{groups: slices.Clone(info.SupportedCurves), versions: slices.Clone(info.SupportedVersions)}:
			default:
			}
			return nil, nil
		},
	}
	httpServer.StartTLS()
	defer httpServer.Close()
	source, err := newPlatformReportKeyGateSource(httpServer.URL, "platform-bearer-secret")
	if err != nil {
		t.Fatal(err)
	}
	if key, err := source.ReportSealKey(t.Context(), sidecar.NewId()); !errors.Is(err, smtpedgeservice.ErrSmtpReportKeyUnavailable) || key != nil {
		t.Fatalf("a key was read: %v", err)
	}
	// a barrier on the hello itself, bounded so a call that never sent one fails
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	select {
	case offer := <-hellos:
		if !slices.Equal(offer.groups, []tls.CurveID{tls.X25519MLKEM768}) || !slices.Equal(offer.versions, []uint16{tls.VersionTLS13}) {
			t.Fatalf("offered groups %v over versions %x", offer.groups, offer.versions)
		}
	case <-ctx.Done():
		t.Fatal("no hello reached api")
	}
	if requestCount.Load() != 0 {
		t.Fatalf("%d calls reached api", requestCount.Load())
	}
}

func TestPlatformReportKeyGateSourceFollowsNoRedirect(t *testing.T) {
	elsewhereCount := atomic.Int64{}
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhereCount.Add(1)
	}))
	defer elsewhere.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	source, err := newPlatformReportKeyGateSource(api.URL, "platform-bearer-secret")
	if err != nil {
		t.Fatal(err)
	}
	if key, err := source.ReportSealKey(t.Context(), sidecar.NewId()); !errors.Is(err, smtpedgeservice.ErrSmtpReportKeyUnavailable) || key != nil {
		t.Fatalf("a key was read: %v", err)
	}
	if elsewhereCount.Load() != 0 {
		t.Fatal("the redirect was followed")
	}
}
