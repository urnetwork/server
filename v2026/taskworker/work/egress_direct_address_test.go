package work

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/qualityprobe/egresshealth"
)

// A direct check of a finding is made at a public address that is none of the
// operator's own.
func TestProviderEgressTlsDirectCheckLeavesOutOurOwnHosts(t *testing.T) {
	ownIps := map[string]bool{"1.1.1.1": true, "2606:4700:4700::1111": true}
	outsideAddress := egressDirectOutsideAddress
	egressDirectOutsideAddress = func(addr netip.Addr) bool { return !ownIps[addr.String()] }
	t.Cleanup(func() { egressDirectOutsideAddress = outsideAddress })

	ctx := context.Background()
	for ip := range ownIps {
		if addr, ok := providerEgressTlsDirectAddress(ctx, ip); ok {
			t.Fatalf("our own address %s is dialed at %s", ip, addr)
		}
		if outcome := observeProviderEgressTlsDirect(ctx, ip); outcome != model.ProviderEgressTlsDirectInconclusive {
			t.Errorf("our own address %s was %s", ip, outcome)
		}
	}
	for _, ip := range []string{"1.0.0.1", "2606:4700:4700::1001"} {
		if addr, ok := providerEgressTlsDirectAddress(ctx, ip); !ok || addr.String() != ip {
			t.Errorf("public address %s resolved to %s %t", ip, addr, ok)
		}
	}
}

// A candidate is checked only at an address a site may have, whatever its name
// resolves to: a server on loopback gets no request, by address or by name.
func TestEgressCandidateIsCheckedOnlyAtPublicAddresses(t *testing.T) {
	requestCount := atomic.Int64{}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.Write([]byte("synthetic site"))
	}))
	defer site.Close()

	for _, siteUrl := range []string{
		site.URL,
		strings.Replace(site.URL, "127.0.0.1", "localhost", 1),
	} {
		err := checkEgressCandidateFromHost(
			context.Background(),
			egresshealth.Destination{Name: "synthetic", Class: egresshealth.ClassSite, Url: siteUrl},
			egresshealth.RequestProfile{UserAgent: "synthetic"},
			1,
			time.Millisecond,
		)
		if err == nil || !strings.Contains(err.Error(), "a site is not checked at") {
			t.Errorf("%s: err = %v", siteUrl, err)
		}
	}
	if count := requestCount.Load(); count != 0 {
		t.Errorf("a server on loopback got %d requests", count)
	}
}
