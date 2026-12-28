// Exercise the scheduled site's real Unix exchange with a private, two-address
// delivery ledger. Neither the DNS API nor a provider is reachable here.
package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"
)

// One fake operator account set persists through monitor restarts. The test
// drives each exchange to completion before changing the next day's answers.
type mailAuthTestSender struct {
	sent    map[string]map[MailAuthRoute]bool
	fail    string
	pending string
	refuse  string
	stale   string
	swapped string
	spam    string
	reads   int
}

// Each handle can observe only the corresponding dispatch.
type mailAuthTestReceipt struct {
	day    string
	sender *mailAuthTestSender
	route  MailAuthRoute
}

// Deliberately reject one path without delivering a handle to the reader.
func (self *mailAuthTestSender) SendOnce(ctx context.Context, day string, route MailAuthRoute) (MailAuthReceipt, error) {
	if self.sent[day] == nil {
		self.sent[day] = make(map[MailAuthRoute]bool)
	}
	self.sent[day][route] = true
	if self.refuse == route.Provider {
		return nil, errors.New("private test detail")
	}
	if self.stale == route.Provider {
		day = "2025-12-31"
	}
	if self.swapped == route.Provider {
		route.Address = netip.MustParseAddr("192.0.2.3")
	}
	return &mailAuthTestReceipt{sender: self, day: day, route: route}, nil
}

// The returned scope can disagree with a requested delivery.
func (self *mailAuthTestReceipt) Delivery() (string, MailAuthRoute) {
	return self.day, self.route
}

// The provider that puts every message into its spam folder.
func (self *mailAuthTestReceipt) Spam() bool {
	return self.sender.spam == self.route.Provider
}

// Fail only one of the two independent deliveries to the affected provider.
func (self *mailAuthTestReceipt) AuthenticationResults(ctx context.Context) (string, bool, error) {
	self.sender.reads++
	if self.route.Provider == self.sender.pending {
		return "", true, nil
	}
	status := "pass"
	if self.sender.fail == self.route.Provider && self.route.Address == netip.MustParseAddr("192.0.2.2") {
		status = "fail"
	}
	return self.route.Provider + ".example; spf=pass; dkim=" + status + " (private test detail) header.d=network.example; dmarc=pass", false, nil
}

// The private directory and socket exercise the same access checks as the site.
func mailAuthTestSite(t *testing.T) (*DnsCanarySettings, *mailAuthTestSender) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	settings := DefaultDnsCanarySettings()
	settings.Dns = dnsservice.DefaultDnsSettings()
	settings.Dns.Roots = []string{"example."}
	if err := settings.Dns.SetSendingAddresses([]dnsservice.DnsSendingAddress{
		{Address: netip.MustParseAddr("192.0.2.1"), Name: "first.example."},
		{Address: netip.MustParseAddr("192.0.2.2"), Name: "second.example."},
	}); err != nil {
		t.Fatal(err)
	}
	settings.MailAuth = &MailAuthSettings{
		Socket: filepath.Join(dir, "s"), NetworkDomain: "network.example",
		Gmail: "gmail.example", Outlook: "outlook.example", Yahoo: "yahoo.example",
	}
	return settings, &mailAuthTestSender{sent: map[string]map[MailAuthRoute]bool{}}
}

// Complete one real connection, closing the listener even if a regression
// skips the daily check. No wait relies on a negative timeout.
func mailAuthTestTick(t *testing.T, probe dnsCanaryProbe, settings *DnsCanarySettings, now time.Time, sender *mailAuthTestSender) []finding {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: settings.MailAuth.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	ctx := t.Context()
	go func() {
		conn, err := listener.AcceptUnix()
		if err == nil {
			err = ServeMailAuth(ctx, conn, now, settings, sender)
		}
		done <- err
	}()
	env := &probeEnv{cfg: &monitorConfig{dnsCanary: settings}, now: func() time.Time { return now }}
	observations, err := probe.check(ctx, env)
	listener.Close()
	if bridgeErr := <-done; bridgeErr != nil || err != nil {
		t.Fatalf("daily exchange failed: %v / %v", bridgeErr, err)
	}
	var findings []finding
	for _, observation := range observations {
		if observation.class == "mail-dns-authentication" {
			findings = append(findings, observation)
		}
	}
	return findings
}

// Keep the registered probe and its daily state. Suppress only unrelated DNS
// readers and gauges. Empty API and anchor settings prevent outbound requests.
func mailAuthTestProbe() dnsCanaryProbe {
	probe := NewDnsCanarySignal().(*signalAdapter).probe.(dnsCanaryProbe)
	probe.mail = nil
	probe.gauges = nil
	return probe
}

// A single failing delivery warns once for its provider. Each other path is
// measured, including after restart, and a healthy next day clears the warning.
func TestMailAuthDaily(t *testing.T) {
	settings, sender := mailAuthTestSite(t)
	probe := mailAuthTestProbe()
	now := time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)
	sender.fail = "outlook"
	got := mailAuthTestTick(t, probe, settings, now, sender)
	if len(got) != 1 || got[0].target != "outlook" || sender.reads != 6 {
		t.Fatalf("one failure in six tests yielded %d warnings and %d reads", len(got), sender.reads)
	}
	alert := alertFromFinding(SignalSettings{Now: func() time.Time { return now }}, "34.1", "dns-canary", "DNS canary", got[0])
	if alert.Severity != SeverityWarn || alert.Sustain != 1 || alertClassKinds[alert.Class] != incidentAlertClass {
		t.Fatal("daily authentication failure did not warn the rota")
	}
	for _, secret := range []string{"private test detail", "192.0.2.", ".example", "dkim=", settings.MailAuth.Socket} {
		if strings.Contains(fmt.Sprint(alert), secret) {
			t.Fatal("private result escaped into a warning")
		}
	}
	for _, address := range []string{"192.0.2.1", "192.0.2.2"} {
		for _, provider := range []string{"gmail", "outlook", "yahoo"} {
			if !sender.sent["2026-01-02"][MailAuthRoute{Address: netip.MustParseAddr(address), Provider: provider}] {
				t.Fatalf("missed a route for %s", provider)
			}
		}
	}
	got[0].target = "changed"
	if cached := probe.checkMailAuth(t.Context(), settings, now); len(cached) != 1 || cached[0].target != "outlook" {
		t.Fatal("repeated tick lost the cached verdict or tried to dispatch again")
	}
	probe = mailAuthTestProbe()
	if len(mailAuthTestTick(t, probe, settings, now, sender)) != 1 || len(sender.sent["2026-01-02"]) != 6 {
		t.Fatal("restart changed the daily delivery keys")
	}
	sender.fail = ""
	next := now.Add(time.Minute).In(time.FixedZone("west", -6*3600))
	if len(mailAuthTestTick(t, probe, settings, next, sender)) != 0 || len(sender.sent["2026-01-03"]) != 6 {
		t.Fatal("healthy next UTC day did not recover")
	}
}

// Pending reports wait for the configured delivery budget. A lost socket and
// missing receipts cannot erase an incident or authorize a mailbox lookup.
func TestMailAuthWait(t *testing.T) {
	settings, sender := mailAuthTestSite(t)
	probe := mailAuthTestProbe()
	now := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
	sender.pending = "yahoo"
	settings.MailAuthWait = time.Minute
	if len(mailAuthTestTick(t, probe, settings, now, sender)) != 0 {
		t.Fatal("pending delivery warned before its budget")
	}
	now = now.Add(time.Minute)
	if got := mailAuthTestTick(t, probe, settings, now, sender); len(got) != 1 || got[0].target != "yahoo" {
		t.Fatal("missing delivery did not warn on the boundary")
	}
	if got := probe.checkMailAuth(t.Context(), settings, now); len(got) != 2 || got[0].target != "yahoo" {
		t.Fatal("a missing socket cleared an incident")
	}
	sender.pending = ""
	sender.refuse = "gmail"
	before := sender.reads
	if got := mailAuthTestTick(t, probe, settings, now, sender); len(got) != 1 || got[0].target != "gmail" || sender.reads-before != 4 {
		t.Fatal("failed dispatch produced a read or wrong warning")
	}
}

// A rollout, an outside monitor and an unconfigured monitor never dispatch.
// Missing or inconsistent site configuration is visible before any send.
func TestMailAuthScope(t *testing.T) {
	settings, _ := mailAuthTestSite(t)
	probe := mailAuthTestProbe()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if got := (dnsCanaryProbe{}).checkMailAuth(t.Context(), settings, now); len(got) != 0 {
		t.Fatal("one-shot probe attempted mail")
	}
	outside := cloneDnsCanarySettings(settings)
	outside.Source = dnsservice.DnsCanarySourceOutside
	if len(probe.checkMailAuth(t.Context(), outside, now)) != 0 {
		t.Fatal("outside probe attempted mail")
	}
	off := cloneDnsCanarySettings(settings)
	off.MailAuth = nil
	if len(probe.checkMailAuth(t.Context(), off, now)) != 0 {
		t.Fatal("disabled probe attempted mail")
	}
	for _, mutate := range []func(*DnsCanarySettings){
		func(s *DnsCanarySettings) { s.MailAuth.Socket = "relative" },
		func(s *DnsCanarySettings) { s.MailAuth.NetworkDomain = "wrong.invalid" },
		func(s *DnsCanarySettings) { s.MailAuth.Yahoo = s.MailAuth.Gmail },
		func(s *DnsCanarySettings) { s.MailAuth.Outlook = "" },
		func(s *DnsCanarySettings) { s.MailAuthWait = 0 },
		func(s *DnsCanarySettings) { s.MailAuthMaxBytes = 0 },
		func(s *DnsCanarySettings) { s.Dns = dnsservice.DefaultDnsSettings() },
	} {
		broken := cloneDnsCanarySettings(settings)
		mutate(broken)
		if broken.MailAuth.valid(broken) || len(probe.checkMailAuth(t.Context(), broken, now)) != 1 {
			t.Fatal("invalid deployment was accepted or silently skipped")
		}
	}
	if !settings.MailAuth.valid(settings) {
		t.Fatal("mutating the clone changed the deployed pins")
	}
}

// Only complete provider-added results for the pinned identity qualify.
func TestMailAuthResults(t *testing.T) {
	const prefix = "mx.example; spf=pass; dmarc=pass; "
	const signature = "dkim=pass header.d=network.example"
	for _, field := range []string{prefix + signature, "MX.example 1; dkim=pass (ok) header.d=NETWORK.example; spf=pass; dmarc=pass", prefix + "dkim=fail header.d=other.example; " + signature} {
		if !mailAuthPassed(field, "mx.example", "network.example") {
			t.Errorf("valid field refused: %q", field)
		}
	}
	for _, field := range []string{"", prefix, prefix + "dkim=pass", prefix + "dkim=fail header.d=network.example", prefix + "dkim=pass header.d=other.example",
		prefix + "dkim=pass header.d=other.example; dkim=fail header.d=network.example",
		prefix + signature + " header.d=other.example", prefix + "dkim=fail (dkim=pass header.d=network.example)",
		prefix + signature + "; dmarc=fail", prefix + signature + "\r\nX-Unrelated: ignored",
		"mx.example; spf=pass; " + signature, "mx.example; dmarc=pass; " + signature,
		"wrong.example; spf=pass; dmarc=pass; " + signature, "mx.example; spf=fail; dmarc=pass; " + signature} {
		if mailAuthPassed(field, "mx.example", "network.example") {
			t.Errorf("invalid field admitted: %q", field)
		}
	}
}

// Reject trailing, duplicated and unknown data at the private frame boundary.
func TestMailAuthFrame(t *testing.T) {
	query := mailAuthQuery{Day: "2026-01-02", Challenge: [32]byte{1}}
	data, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	var got mailAuthQuery
	if !readMailAuthFrame(bytes.NewReader(data), int64(len(data)), &got) || query != got {
		t.Fatal("exact frame rejected")
	}
	if readMailAuthFrame(bytes.NewReader(data), int64(len(data)-1), &got) {
		t.Fatal("oversize frame admitted")
	}
	for _, field := range []string{string(data) + "x", string(data) + string(data), `{"mailbox":"other",` + string(data[1:]), `{"day":"2026-01-01",` + string(data[1:])} {
		if readMailAuthFrame(strings.NewReader(field), int64(len(field)), &got) {
			t.Fatal("unexpected frame admitted")
		}
	}
}

// A stale delivery and a receipt for the wrong identity never reach the reader.
func TestMailAuthBinding(t *testing.T) {
	settings, sender := mailAuthTestSite(t)
	sender.stale = "gmail"
	sender.swapped = "outlook"
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	got := mailAuthTestTick(t, mailAuthTestProbe(), settings, now, sender)
	// of the six deliveries only Yahoo's two, one for each sending address, are read
	if len(got) != 2 || got[0].target != "gmail" || got[1].target != "outlook" || sender.reads != 2 {
		t.Fatalf("receipt outside the exact test delivery scope: %d warnings, %d reads", len(got), sender.reads)
	}
}

// Even an operator socket cannot reuse a successful reply, omit a route or
// substitute another sender. Each attempt must cover the full current set.
func TestMailAuthReplay(t *testing.T) {
	settings, _ := mailAuthTestSite(t)
	probe := mailAuthTestProbe()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, alter := range []func(*mailAuthReport){
		func(r *mailAuthReport) { r.Query.Day = "2026-01-01" },
		func(r *mailAuthReport) { r.Query.Challenge[0] ^= 1 },
		func(r *mailAuthReport) { r.Deliveries = r.Deliveries[1:] },
		func(r *mailAuthReport) { r.Deliveries[0] = r.Deliveries[1] },
		func(r *mailAuthReport) { r.Deliveries[0].Route.Address = netip.MustParseAddr("192.0.2.3") },
		func(r *mailAuthReport) { r.Deliveries[0].Spam, r.Deliveries[0].Results = true, "" },
		func(r *mailAuthReport) {
			r.Deliveries[0].Spam, r.Deliveries[0].Results, r.Deliveries[0].Pending = true, "", true
		},
	} {
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: settings.MailAuth.Socket, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			conn, err := listener.AcceptUnix()
			if err != nil {
				done <- err
				return
			}
			defer conn.Close()
			var report mailAuthReport
			if !readMailAuthFrame(conn, settings.MailAuthMaxBytes, &report.Query) {
				done <- errors.New("invalid daily request")
				return
			}
			for _, route := range mailAuthRoutes(settings.Dns) {
				report.Deliveries = append(report.Deliveries, mailAuthDelivery{Route: route, Results: route.Provider + ".example; spf=pass; dkim=pass header.d=network.example; dmarc=pass"})
			}
			alter(&report)
			data, err := json.Marshal(report)
			if err == nil {
				_, err = conn.Write(data)
			}
			done <- err
		}()
		got := probe.checkMailAuth(t.Context(), settings, now)
		listener.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].target != "mail canary" {
			t.Fatal("replayed or incomplete evidence admitted")
		}
	}
}

// The operator can add a sending address or rotate a pin between ticks.
// Previously complete evidence must not suppress the new checks.
func TestMailAuthReload(t *testing.T) {
	settings, sender := mailAuthTestSite(t)
	probe := mailAuthTestProbe()
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	if len(mailAuthTestTick(t, probe, settings, now, sender)) != 0 {
		t.Fatal("initial readings failed")
	}
	senders := append(settings.Dns.SendingAddresses, dnsservice.DnsSendingAddress{
		Address: netip.MustParseAddr("192.0.2.3"), Name: "third.example.",
	})
	if err := settings.Dns.SetSendingAddresses(senders); err != nil {
		t.Fatal(err)
	}
	if len(mailAuthTestTick(t, probe, settings, now, sender)) != 0 || len(sender.sent["2026-01-02"]) != 9 {
		t.Fatal("new sending address was omitted")
	}
	settings.MailAuth.Gmail = "changed.example"
	if got := mailAuthTestTick(t, probe, settings, now, sender); len(got) != 1 || got[0].target != "gmail" {
		t.Fatal("a changed authentication service reused old results")
	}
	settings.MailAuth.Gmail = ""
	if got := probe.checkMailAuth(t.Context(), settings, now); len(got) != 2 || !got[1].unobservable {
		t.Fatal("missing pin cleared a warning or reused cached evidence")
	}
}

// An exposed directory must refuse dispatch on the bridge itself, even if
// a caller bypasses the monitor's own location checks.
func TestMailAuthSocket(t *testing.T) {
	settings, sender := mailAuthTestSite(t)
	path := settings.MailAuth.Socket
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chmod(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if settings.MailAuth.privateSocket() {
		t.Fatal("nonprivate socket accepted")
	}
	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	conn, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	query := mailAuthQuery{Day: now.Format(time.DateOnly), Challenge: [32]byte{1}}
	data, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := ServeMailAuth(t.Context(), conn, now, settings, sender); err == nil || len(sender.sent) != 0 {
		t.Fatal("exposed socket requested mail")
	}
}
