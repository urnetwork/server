// Read, sign and judge a custom domain's mail records against a DNS host's own servers and two validating resolvers.
package model

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

// MAILDNS-12, MAILDNS-6. Production's own reader and signer meet a DNS host that verifies the template request
// against the published key, and read what it then serves at its two servers and through two resolvers.
func TestMailDnsNetworkHandoff(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	check(err)
	const root = "zone.example."
	settings := sidecartest.DefaultFakeDnsInternetSettings()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	settings.Clock = clock
	connect := settings.Hosts[0].Connect
	connect.Templates = []*sidecartest.FakeConnectTemplate{sidecartest.UrnetworkMailTemplate(root, "rpt.example")}
	connect.LookupKey = func(ctx context.Context, name string) ([]string, error) {
		if name != "_dck1.bringyour.com." {
			return nil, errors.New("no key at " + name)
		}
		return sidecartest.FakeConnectKeyTxts(&key.PublicKey, 200)
	}
	internet, err := sidecartest.NewFakeDnsInternet(settings)
	check(err)
	t.Cleanup(internet.Close)
	host := internet.Host("examplehost")
	check(internet.AddDomain("shop.example", "examplehost", sidecartest.FakeDnsHostZoneSettings{Signed: true}))

	dnsSettings := dnsservice.DefaultDnsSettings()
	dnsSettings.Roots = []string{root}
	dnsSettings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{
		root: {Glue: map[string][]string{"ns1": {"192.0.2.53"}, "ns2": {"198.51.100.53"}}},
	}
	dnsSettings.MailValidators, err = internet.Endpoints("site", "outside")
	check(err)
	t.Cleanup(Testing_SetDnsZoneSettings(dnsSettings))
	t.Cleanup(Testing_SetMailDnsNetwork(&MailDnsNetwork{Dial: internet.Network().Dialer("urnetwork"), Roots: x509.NewCertPool()}))

	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	check(err)
	digest := sha256.Sum256(public)
	private, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	config := fmt.Sprintf(`template_approved: true
w11_approved: true
dck1_spki_sha256: %s
hosts:
  - {identity: connect.examplehost.example, name: Example Host, nameserver_suffixes: [examplehost.example], onboarded: true, apply_base: "https://connect.examplehost.example", groups: [delegate, mx, dmarc, managed], ns: true}
`, hex.EncodeToString(digest[:]))
	connectHost := NewMailDnsConnectHost(root, []byte(config), func() []byte {
		return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	})
	if connectHost == nil || connectHost.SigningKey == nil {
		t.Fatal("the approved DNS host was not loaded")
	}
	provider, err := connectHost.Discover(t.Context(), "_domainconnect.shop.example")
	check(err)
	if provider == nil || provider.Id != "connect.examplehost.example" || provider.Name != "Example Host" {
		t.Fatalf("discovered %+v", provider)
	}
	custom := &mailDnsCustom{domain: "shop.example", token: "synthetic", root: root, apex: "label." + root, policy: &DnsZoneMailPolicy{ReportToken: "reports"}}
	link, err := connectHost.signedUrl(provider, custom, []string{"mx"})
	check(err)

	reader := NewMailDnsReader(root)
	question := MailDnsQuestion{Domain: "shop.example", Owner: "shop.example.", Type: "MX", Want: "10 mx.label." + root, Kind: "custom"}
	observe := func(states ...string) {
		t.Helper()
		evidence := reader.ReadMailRecord(t.Context(), question)
		observed := []string{}
		for _, answer := range append(evidence.Authorities, evidence.Validators[:]...) {
			observed = append(observed, answer.State)
		}
		if fmt.Sprint(observed) != fmt.Sprint(states) {
			t.Fatalf("read %v, want %v", observed, states)
		}
	}
	observe("missing", "missing", "missing", "missing")

	consent, err := host.OpenApply(t.Context(), link, host.Account("shop.example"))
	if err != nil {
		t.Fatalf("the host refused the signed request: %v", err)
	}
	if len(consent.Screen.Added) != 1 || consent.Screen.Added[0] != "shop.example. MX 10 mx.label.zone.example." {
		t.Fatalf("consent screen %+v", consent.Screen)
	}
	check(consent.Approve(t.Context()))
	// both servers have it while the resolvers keep the denial they were just given
	observe("ok", "ok", "missing", "missing")
	clock.Advance(10 * time.Minute)
	observe("ok", "ok", "ok", "ok")

	// one of the host's servers lags behind a second edit, then stops answering
	check(host.SetBehind("ns2.examplehost.example.", 1))
	check(host.ReplaceRecord("shop.example", "@", "MX", "10 mx.other.example."))
	clock.Advance(10 * time.Minute)
	evidence := reader.ReadMailRecord(t.Context(), question)
	if len(evidence.Authorities) != 2 || evidence.Authorities[0].State != "wrong" || evidence.Authorities[1].State != "ok" {
		t.Fatalf("a lagging server read %+v", evidence.Authorities)
	}
	fault := host.AddFault(sidecartest.FakeDnsFault{Kind: sidecartest.FakeDnsFaultServfail, Server: "ns2.examplehost.example.", From: "urnetwork"})
	evidence = reader.ReadMailRecord(t.Context(), question)
	if len(evidence.Authorities) != 2 || evidence.Authorities[1].State != "unreachable" || fault.ActedCount() == 0 {
		t.Fatalf("a failing server read %+v after %d faults", evidence.Authorities, fault.ActedCount())
	}

	// nothing of the customer's sign-in reached URnetwork's side
	for _, secret := range host.Secrets() {
		if strings.Contains(link, secret) {
			t.Fatal("the request carries the customer's sign-in")
		}
	}
	for _, dial := range internet.Network().Dials() {
		address, err := netip.ParseAddrPort(dial.Address)
		if err != nil || dial.From == "urnetwork" && address.Port() == 443 {
			t.Fatalf("an unexpected dial %+v", dial)
		}
	}
}
