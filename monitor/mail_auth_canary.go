// Check authentication of the dark network's own deliveries. Only the site
// monitor has a mailbox bridge. Record no headers or test identities in alerts.
package monitor

import (
	"context"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mjl-/mox/dns"
	"github.com/mjl-/mox/message"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/dnsservice"
)

// The operator pins the expected signing domain and each provider's trusted
// authserv-id.
type MailAuthSettings struct {
	Socket        string `yaml:"socket"`
	NetworkDomain string `yaml:"network_domain"`
	Gmail         string `yaml:"gmail"`
	Outlook       string `yaml:"outlook"`
	Yahoo         string `yaml:"yahoo"`
}

// Refuse partial configuration before requesting any delivery. The monitor
// and the bridge each obtain the senders independently from the host.
func (self *MailAuthSettings) valid(settings *DnsCanarySettings) bool {
	return self.fault(settings) == ""
}

// Why the configuration doesn't hold, naming the setting and never a value.
func (self *MailAuthSettings) fault(settings *DnsCanarySettings) string {
	if settings.Source != dnsservice.DnsCanarySourceSite || settings.Dns == nil ||
		settings.Timeout <= 0 || settings.MailAuthMaxBytes <= 0 || settings.MailAuthWait <= 0 {
		return "the check's own limits do not hold"
	}
	if len(settings.Dns.SendingAddresses) == 0 {
		return "smtpedge.yml lists no sending address"
	}
	if !filepath.IsAbs(self.Socket) || filepath.Clean(self.Socket) != self.Socket {
		return "socket is not a full path"
	}
	for _, name := range []struct{ setting, value string }{{"network_domain", self.NetworkDomain},
		{"gmail", self.Gmail}, {"outlook", self.Outlook}, {"yahoo", self.Yahoo}} {
		domain, err := dns.ParseDomain(name.value)
		if err != nil || domain.ASCII != name.value || !strings.Contains(name.value, ".") {
			return name.setting + " is not a domain in lower case"
		}
	}
	hosted := slices.ContainsFunc(settings.Dns.Roots, func(root string) bool {
		return strings.HasSuffix(self.NetworkDomain, "."+strings.TrimSuffix(root, "."))
	})
	switch {
	case !hosted:
		return "network_domain is under none of dns.yml's roots"
	case self.Gmail == self.Outlook || self.Gmail == self.Yahoo || self.Outlook == self.Yahoo:
		return "two of gmail, outlook and yahoo are the same"
	}
	return ""
}

// Outlook.com's Authentication-Results names no server (RFC 8601 section
// 2.2 asks for one), and gives DMARC's action as a bare word.
var mailAuthBareAction = regexp.MustCompile(`(?i)(;\s*dmarc\s*=\s*[a-z]+(?:\s*\([^()]*\))?)\s+action=[a-z.]+`)

// The provider's field in RFC 8601's form. Only Outlook.com's needs this: a
// field that begins with a result gets the pinned name, which rests on the
// field being the topmost one of a message that left us with none.
func mailAuthProviderField(provider, field, service string) string {
	if provider != "outlook" {
		return field
	}
	if first, _, _ := strings.Cut(field, ";"); strings.Contains(first, "=") {
		field = service + "; " + field
	}
	return mailAuthBareAction.ReplaceAllString(field, "$1")
}

// Whether name is the pinned service or one under it.
func mailAuthService(name, service string) bool {
	name = strings.ToLower(name)
	return name == service || strings.HasSuffix(name, "."+service)
}

// Judge one provider-added field as a unit. A result on one signature cannot
// supply a missing domain on another. The bridge unfolds the field first.
func mailAuthPassed(field, service, domain string) bool {
	if strings.ContainsAny(field, "\r\n\x00") {
		return false
	}
	// The parser requires one terminal line ending after the unfolded field.
	result, err := message.ParseAuthResults(field + "\r\n")
	if err != nil || !mailAuthService(result.Hostname, service) || result.Version != "" && result.Version != "1" {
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
			// Gmail and Yahoo name the signer by header.i, "@" and the domain,
			// and give no header.d.
			var signed, signer string
			for _, prop := range method.Props {
				if prop.Type != "header" || prop.Property != "d" && prop.Property != "i" {
					continue
				}
				named := &signed
				if prop.Property == "i" {
					named = &signer
				}
				if *named != "" || prop.Value == "" {
					return false
				}
				*named = prop.Value
			}
			if signed == "" {
				if at := strings.LastIndex(signer, "@"); 0 <= at {
					signed = signer[at+1:]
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
	// why the log last said that the check is off
	loggedOff string
}

// The check's standing state while no mailboxes are set: configured off, which
// is no incident, and one line in the log for each reason.
func (self *mailAuthMonitor) off(reason string) []finding {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.loggedOff != reason {
		self.loggedOff = reason
		glog.Infof("[monitor]the daily check that Gmail, Outlook.com and Yahoo take our mail is off: %s\n", reason)
	}
	return []finding{{probeId: dnsCanaryProbeId, tier: tierWarn, class: "mail-dns-authentication",
		target: "mail canary", sustain: 1, configuredOff: true, symptom: "The daily check of sent mail is off: " + reason,
		playbook: "DESIGN.md §15.9.1"}}
}

// Only a scheduled site tick can start the fixed delivery matrix. Concurrent
// ticks see the previous completed observation while the socket is in use.
func (self dnsCanaryProbe) checkMailAuth(ctx context.Context, settings *DnsCanarySettings, now time.Time) []finding {
	monitor := self.auth
	if monitor != nil && settings.MailAuth == nil && settings.MailAuthOff != "" && settings.Source == dnsservice.DnsCanarySourceSite {
		return monitor.off(settings.MailAuthOff)
	}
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
	spam := map[string]bool{}
	for _, route := range expected {
		delivery, ok := routeDeliveries[route]
		if !ok {
			return unavailable()
		}
		if delivery.Spam && (delivery.Pending || delivery.Results == "") {
			// only a message that was read can lie in spam
			return unavailable()
		}
		if delivery.Pending && delivery.Results == "" {
			pending[route.Provider] = true
			continue
		}
		service := self.Gmail
		switch route.Provider {
		case "outlook":
			service = self.Outlook
		case "yahoo":
			service = self.Yahoo
		}
		if delivery.Spam {
			spam[route.Provider] = true
		}
		if delivery.Pending || !mailAuthPassed(mailAuthProviderField(route.Provider, delivery.Results, service), service, self.NetworkDomain) {
			failed[route.Provider] = true
		}
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var findings []finding
	for _, provider := range mailAuthProviders() {
		wasFailing := slices.ContainsFunc(prior, func(previous finding) bool { return previous.target == provider })
		if failed[provider] || pending[provider] && (wasFailing || now.Sub(start) >= settings.MailAuthWait) {
			findings = append(findings, warn(provider))
		} else if spam[provider] {
			landed := warn(provider)
			landed.symptom = "Daily test mail passed authentication and landed in the spam folder"
			findings = append(findings, landed)
		}
	}
	if len(pending) > 0 && slices.ContainsFunc(prior, func(f finding) bool { return f.target == "mail canary" }) {
		findings = append(findings, warn("mail canary"))
	}
	return findings, len(pending) == 0
}
