package monitor

// The parts of the monitor a test stack runs alone: the shared mail records' check and the pager's flush.

import (
	"context"
	"log"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"
)

// The shared mail records' check alone, as a signal: the part of the DNS canary a test stack can run, which has
// no nameserver hosts, no canary writes and no site mailboxes. settings is read at each run, as dns.yml's; the
// check keeps its hourly rota and its two-failure rule by SignalSettings.Now, so the caller's clock moves it. Its word
// for B21 goes to the dns block reports names, by its ApiUrl, Bearer and Source, over client; nil reports sends none.
func Testing_NewSharedMailDnsSignal(settings func() *dnsservice.DnsSettings, reports *DnsCanarySettings, client *http.Client) Signal {
	probe := &sharedMailDnsProbe{settings: settings}
	if reports != nil {
		probe.api = &dnsCanaryHttpApi{settings: reports, client: client}
	}
	return &signalAdapter{number: "34.1", key: "dns-canary", name: "Shared mail records", probe: probe}
}

// The probe of Testing_NewSharedMailDnsSignal.
type sharedMailDnsProbe struct {
	settings func() *dnsservice.DnsSettings
	monitor  mailDnsMonitor
	api      *dnsCanaryHttpApi
}

// The canary's own id, tier and cadence, so its page is the canary's.
func (*sharedMailDnsProbe) id() string             { return dnsCanaryProbeId }
func (*sharedMailDnsProbe) tier() string           { return tierPage }
func (*sharedMailDnsProbe) cadence() time.Duration { return time.Minute }

// One run of the rota at the caller's clock, and its word for B21 where a dns block takes one.
func (self *sharedMailDnsProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	findings := self.monitor.check(ctx, self.settings(), env.now())
	if self.api == nil {
		return findings, nil
	}
	// as the canary itself: a report that is not taken goes again at the next run
	if err := self.monitor.sendReports(ctx, self.api.reportMailShared); err != nil {
		log.Printf("monitor: the shared mail names' report was not taken: %v", err)
	}
	return findings, nil
}

// Waits until the rota's service took or refused everything handed to it, so a test on its own clock reads the
// pages of the run it just made.
func (self *PagerAlertNotifier) Testing_Flush(ctx context.Context) error {
	if self.sender == nil {
		return nil
	}
	return self.sender.Flush(ctx)
}
