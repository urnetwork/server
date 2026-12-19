// Monitor shared mail DNS through configured resolvers and cache the latest findings between checks.
package monitor

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/model"
)

// The DNS canary already checks the parent DS. Its hourly mail check retains
// the last findings between runs, so a minute tick cannot clear an outage.
type mailDnsMonitor struct {
	stateLock sync.Mutex
	next      time.Time
	findings  []finding
}

// Reuse the current findings until the next scheduled observation.
func (self *mailDnsMonitor) check(ctx context.Context, settings *dnsservice.DnsSettings, now time.Time) []finding {
	self.stateLock.Lock()
	if now.Before(self.next) {
		findings := slices.Clone(self.findings)
		self.stateLock.Unlock()
		return findings
	}
	self.next = now.Add(model.DefaultMailDnsSettings().MonitorInterval)
	self.stateLock.Unlock()
	var findings []finding
	for _, root := range settings.Roots {
		reader := model.MailDnsReaderFor(root, settings)
		if reader == nil {
			continue
		}
		findings = append(findings, checkSharedMailDns(ctx, root, settings, reader)...)
	}
	self.stateLock.Lock()
	self.findings = slices.Clone(findings)
	self.stateLock.Unlock()
	return findings
}

// Compare the platform's expected mail records with the observations from the supplied reader.
func checkSharedMailDns(ctx context.Context, root string, settings *dnsservice.DnsSettings, reader model.MailDnsReader) []finding {
	var findings []finding
	read := func(owner, rrtype, want, kind string) {
		q := model.MailDnsQuestion{Domain: strings.TrimSuffix(root, "."), Owner: owner, Type: rrtype, Want: want, Kind: kind}
		evidence := reader.ReadMailRecord(ctx, q)
		failed := len(evidence.Authorities) == 0
		for _, reply := range evidence.Authorities {
			failed = failed || reply.State != "ok"
		}
		if failed || evidence.Validators[0].State != "ok" && evidence.Validators[1].State != "ok" {
			findings = append(findings, finding{probeId: dnsCanaryProbeId, tier: tierPage, class: "mail-dns-platform",
				target: owner + " " + rrtype, sustain: 1, symptom: "Shared mail DNS does not match the published settings",
				playbook: "DESIGN.md §15.9.1"})
		}
	}
	sets, err := model.DnsRootRecords(root, settings)
	if err != nil {
		return []finding{{probeId: dnsCanaryProbeId, tier: tierPage, class: "mail-dns-platform", target: root, sustain: 1, symptom: "Invalid root mail policy"}}
	}
	for _, set := range sets {
		if len(set.Rdata) == 0 || set.Type != dns.TypeMX && set.Type != dns.TypeTXT || set.Owner == "_psl."+root {
			continue
		}
		read(set.Owner, dns.TypeToString[set.Type], strings.Trim(set.Rdata[0], "\""), "root")
	}
	if records := settings.RootRecords[root]; records != nil && records.ReportMx != "" {
		read(root+"_report._dmarc."+dns.Fqdn(records.ReportMx), "TXT", "v=DMARC1", "platform")
	}
	for _, sender := range settings.SendingAddresses {
		read(sender.Name, "A", sender.Address.String(), "platform")
		read(sender.Name, "TXT", "v=spf1 a -all", "platform")
		if name, err := dns.ReverseAddr(sender.Address.String()); err == nil {
			read(name, "PTR", sender.Name, "root")
		}
	}
	return findings
}
