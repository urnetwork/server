package monitor

import (
	"context"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"
)

// The shared mail records' check alone, as a signal: the part of the DNS canary a test stack can run, which has
// no nameserver hosts, no canary writes and no site mailboxes. settings is read at each run, as dns.yml's; the
// check keeps its hourly rota and its two-failure rule by SignalSettings.Now, so the caller's clock moves it.
func Testing_NewSharedMailDnsSignal(settings func() *dnsservice.DnsSettings) Signal {
	return &signalAdapter{
		number: "34.1", key: "dns-canary", name: "Shared mail records",
		probe: &sharedMailDnsProbe{settings: settings},
	}
}

type sharedMailDnsProbe struct {
	settings func() *dnsservice.DnsSettings
	monitor  mailDnsMonitor
}

func (*sharedMailDnsProbe) id() string             { return dnsCanaryProbeId }
func (*sharedMailDnsProbe) tier() string           { return tierPage }
func (*sharedMailDnsProbe) cadence() time.Duration { return time.Minute }

func (self *sharedMailDnsProbe) check(ctx context.Context, env *probeEnv) ([]finding, error) {
	return self.monitor.check(ctx, self.settings(), env.now()), nil
}

// Waits until the rota's service took or refused everything handed to it, so a test on its own clock reads the
// pages of the run it just made.
func (self *PagerAlertNotifier) Testing_Flush(ctx context.Context) error {
	if self.sender == nil {
		return nil
	}
	return self.sender.Flush(ctx)
}
