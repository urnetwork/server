// Check authentication of the dark network's own deliveries. Only the site
// monitor has a mailbox bridge. Record no headers or test identities in alerts.
package monitor

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mjl-/mox/dns"
	"github.com/mjl-/mox/message"

	"github.com/urnetwork/sidecar/dnsservice"
)

// The operator pins both expected signing domains and each provider's trusted
// authserv-id. The burner may sign under the network after relaxed alignment.
type MailAuthSettings struct {
	Socket        string `yaml:"socket"`
	NetworkDomain string `yaml:"network_domain"`
	BurnerDomain  string `yaml:"burner_domain"`
	Gmail         string `yaml:"gmail"`
	Outlook       string `yaml:"outlook"`
	Yahoo         string `yaml:"yahoo"`
}

// Refuse partial configuration before requesting any delivery. The monitor
// and the bridge each obtain the senders independently from the host.
func (self *MailAuthSettings) valid(settings *DnsCanarySettings) bool {
	if settings.Source != dnsservice.DnsCanarySourceSite || settings.Dns == nil ||
		len(settings.Dns.SendingAddresses) == 0 || settings.Timeout <= 0 ||
		settings.MailAuthMaxBytes <= 0 || settings.MailAuthWait <= 0 ||
		!filepath.IsAbs(self.Socket) || filepath.Clean(self.Socket) != self.Socket {
		return false
	}
	for _, name := range []string{self.NetworkDomain, self.BurnerDomain, self.Gmail, self.Outlook, self.Yahoo} {
		domain, err := dns.ParseDomain(name)
		if err != nil || domain.ASCII != name || !strings.Contains(name, ".") {
			return false
		}
	}
	hosted := slices.ContainsFunc(settings.Dns.Roots, func(root string) bool {
		return strings.HasSuffix(self.NetworkDomain, "."+strings.TrimSuffix(root, "."))
	})
	return hosted && (self.BurnerDomain == self.NetworkDomain || strings.HasSuffix(self.BurnerDomain, "."+self.NetworkDomain)) &&
		self.Gmail != self.Outlook && self.Gmail != self.Yahoo && self.Outlook != self.Yahoo
}

// Judge one provider-added field as a unit. A result on one signature cannot
// supply a missing domain on another. The bridge unfolds the field first.
func mailAuthPassed(field, service, domain string) bool {
	if strings.ContainsAny(field, "\r\n\x00") {
		return false
	}
	// The parser requires one terminal line ending after the unfolded field.
	result, err := message.ParseAuthResults(field + "\r\n")
	if err != nil || !strings.EqualFold(result.Hostname, service) || result.Version != "" && result.Version != "1" {
		return false
	}
	var spf, dkim, dmarc bool
	for _, method := range result.Methods {
		if method.Version != "" && method.Version != "1" {
			continue
		}
		switch method.Method {
		case "spf":
			if spf || method.Result != "pass" {
				return false
			}
			spf = true
		case "dmarc":
			if dmarc || method.Result != "pass" {
				return false
			}
			dmarc = true
		case "dkim":
			var signed string
			for _, prop := range method.Props {
				if prop.Type == "header" && prop.Property == "d" {
					if signed != "" || prop.Value == "" {
						return false
					}
					signed = prop.Value
				}
			}
			if strings.EqualFold(signed, domain) {
				if method.Result != "pass" {
					return false
				}
				dkim = true
			}
		}
	}
	return spf && dkim && dmarc
}

// Retain only the daily verdicts. A pending result cannot clear yesterday's
// warning. The next UTC day checks every address again, even after failure.
type mailAuthMonitor struct {
	stateLock        sync.Mutex
	running          bool
	completeDay      string
	completeSettings MailAuthSettings
	completeSenders  []dnsservice.DnsSendingAddress
	findings         []finding
}

// Only a scheduled site tick can start the fixed delivery matrix. Concurrent
// ticks see the previous completed observation while the socket is in use.
func (self dnsCanaryProbe) checkMailAuth(ctx context.Context, settings *DnsCanarySettings, now time.Time) []finding {
	monitor := self.auth
	if monitor == nil || settings.MailAuth == nil || settings.Source != dnsservice.DnsCanarySourceSite {
		return nil
	}
	now = now.UTC()
	day := now.Format(time.DateOnly)
	monitor.stateLock.Lock()
	prior := slices.Clone(monitor.findings)
	cached := day == monitor.completeDay && *settings.MailAuth == monitor.completeSettings &&
		settings.MailAuth.valid(settings) && slices.Equal(settings.Dns.SendingAddresses, monitor.completeSenders)
	if ctx.Err() != nil || monitor.running || day < monitor.completeDay || cached {
		monitor.stateLock.Unlock()
		return prior
	}
	monitor.running = true
	monitor.stateLock.Unlock()

	findings, complete := settings.MailAuth.observe(ctx, settings, day, now, prior)
	monitor.stateLock.Lock()
	defer monitor.stateLock.Unlock()
	monitor.running = false
	if ctx.Err() == nil {
		monitor.findings = findings
		if complete {
			monitor.completeDay = day
			monitor.completeSettings = *settings.MailAuth
			monitor.completeSenders = slices.Clone(settings.Dns.SendingAddresses)
		} else {
			monitor.completeDay = ""
		}
	}
	return slices.Clone(monitor.findings)
}

// A transport failure is retried on the next tick. A definitive verdict
// counts once per provider regardless of the number of failed deliveries.
func (self *MailAuthSettings) observe(ctx context.Context, settings *DnsCanarySettings, day string, now time.Time, prior []finding) ([]finding, bool) {
	warn := func(provider string) finding {
		return finding{probeId: dnsCanaryProbeId, tier: tierWarn, class: "mail-dns-authentication",
			target: provider, sustain: 1, unobservable: provider == "mail canary", symptom: "Daily test mail authentication could not be confirmed",
			playbook: "DESIGN.md §15.9.1"}
	}
	unavailable := func() ([]finding, bool) {
		// Retain specific provider failures through a loss of visibility.
		if !slices.ContainsFunc(prior, func(f finding) bool { return f.target == "mail canary" }) {
			prior = append(prior, warn("mail canary"))
		}
		return prior, false
	}
	if !self.valid(settings) {
		return unavailable()
	}
	deliveries := self.exchange(ctx, settings, day)
	expected := mailAuthRoutes(settings.Dns)
	if len(deliveries) == 0 || len(deliveries) != len(expected) {
		return unavailable()
	}
	routeDeliveries := make(map[MailAuthRoute]mailAuthDelivery, len(deliveries))
	for _, delivery := range deliveries {
		if _, exists := routeDeliveries[delivery.Route]; exists {
			return unavailable()
		}
		routeDeliveries[delivery.Route] = delivery
	}
	failed := map[string]bool{}
	pending := map[string]bool{}
	for _, route := range expected {
		delivery, ok := routeDeliveries[route]
		if !ok {
			return unavailable()
		}
		if delivery.Pending && delivery.Results == "" {
			pending[route.Provider] = true
			continue
		}
		domain := self.NetworkDomain
		if route.Burner {
			domain = self.BurnerDomain
		}
		service := self.Gmail
		switch route.Provider {
		case "outlook":
			service = self.Outlook
		case "yahoo":
			service = self.Yahoo
		}
		if delivery.Pending || !mailAuthPassed(delivery.Results, service, domain) {
			failed[route.Provider] = true
		}
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var findings []finding
	for _, provider := range mailAuthProviders() {
		wasFailing := slices.ContainsFunc(prior, func(previous finding) bool { return previous.target == provider })
		if failed[provider] || pending[provider] && (wasFailing || now.Sub(start) >= settings.MailAuthWait) {
			findings = append(findings, warn(provider))
		}
	}
	if len(pending) > 0 && slices.ContainsFunc(prior, func(f finding) bool { return f.target == "mail canary" }) {
		findings = append(findings, warn("mail canary"))
	}
	return findings, len(pending) == 0
}
