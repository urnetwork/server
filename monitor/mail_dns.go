// Monitor shared mail DNS through configured resolvers and cache the latest findings between checks.
package monitor

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/model"
)

// What the job logs when its breaker stops a repair: the record's place in a network's zone with its type, and how many
// networks need it. No other name matches, so no customer's owner reaches a page.
var mailDnsBreakerRe = func() *regexp.Regexp {
	kinds := model.MailDnsRepairKinds()
	for index, kind := range kinds {
		kinds[index] = regexp.QuoteMeta(kind)
	}
	return regexp.MustCompile(`\[maildns\] repair_breaker (` + strings.Join(kinds, "|") + `) [1-9][0-9]{0,8}`)
}()

// One line of the mail records job at severity, a glog letter, saying reason and nothing after it, whether read from
// glog itself or in warpctl's source envelope.
func mailDnsJobLineRe(severity string, reason string) *regexp.Regexp {
	return regexp.MustCompile(
		`^(?:` + severity + `[0-9]{4} [0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{6} +[0-9]+ mail_dns_job_model\.go:[1-9][0-9]*\] ` +
			`|(?:\[[A-Za-z0-9._-]+\])?\[taskworker\](?:\[g[0-9]+\])?(?:\[cid:[0-9a-f]{12}\])?\[` + severity + `\]` +
			logTimestampRe.String() + `\[mail_dns_job_model\.go:[1-9][0-9]*\])` + reason + `$`)
}

// The DNS canary ticks every minute. Only fresh hourly observations count
// toward §19.8's two failures, even if the same record occurs in two sets.
type mailDnsMonitor struct {
	stateLock sync.Mutex
	next      time.Time
	checking  bool
	records   map[mailDnsRecord]mailDnsWindow
	findings  []finding
	// By root, what the last check found for B21, until api took it (sendReports).
	reports map[string]bool
}

// Names identify checks only in memory. Never put them or the raw answers in a page.
type mailDnsRecord struct {
	root, owner, rrtype, kind string
}

// Keep the last good cache lifetime and both post-expiry observations for one record.
type mailDnsWindow struct {
	ttl     time.Duration
	until   time.Time
	first   *time.Time
	failing bool
	alarm   bool
	// The chain is broken, an outage the rota is paged for at once and no person is shown (§15.9.1).
	bogus bool
}

// Whether a person whose mail rests on the record is told of its fault. A reverse name's is the rota's alone, since
// the mail it slows still goes.
func (self mailDnsWindow) shown(key mailDnsRecord) bool {
	return self.alarm && !self.bogus && key.rrtype != "PTR"
}

// Use the replaced answer and the negative-cache TTL. A continuing
// failure must not restart the grace period on each hourly observation.
func (self mailDnsWindow) observe(now time.Time, kind string, evidence model.MailDnsEvidence, settings *model.MailDnsSettings) mailDnsWindow {
	validators := evidence.Validators
	failed := len(evidence.Authorities) == 0 || validators[0].State != "ok" && validators[1].State != "ok"
	bogus := validators[0].State == "bogus" && validators[1].State == "bogus"
	var ttl time.Duration
	cache := func(answer model.MailDnsObservation) {
		ttl = max(ttl, answer.ReplacedTtl, min(answer.SoaMinimum, answer.SoaTtl))
	}
	for _, answer := range evidence.Authorities {
		failed = failed || answer.State != "ok"
		// The reader copies one validator into Authorities for external
		// platform names. That copy cannot confirm a bogus chain.
		bogus = bogus || kind != "platform" && answer.State == "bogus"
		cache(answer)
	}
	for _, answer := range validators {
		cache(answer)
	}
	ttl = min(ttl, settings.GraceLimit)
	if !failed {
		return mailDnsWindow{ttl: ttl}
	}
	if bogus {
		// A confirmed broken chain in our zone is an immediate outage (§15.9.1).
		return mailDnsWindow{failing: true, alarm: true, bogus: true}
	}
	self.bogus = false
	if !self.failing {
		self.failing = true
		self.until = now.Add(max(self.ttl, ttl))
	}
	// These are the rota's hourly checks (§19.8). The six-hour
	// transport hold in §15.9.1 applies to a person's prompt.
	if !self.alarm && !now.Before(self.until) {
		if self.first == nil {
			self.first = &now
		} else if now.Sub(*self.first) >= settings.FirstRetry {
			self.alarm = true
		}
	}
	return self
}

// Reuse the current findings until the next scheduled observation.
func (self *mailDnsMonitor) check(ctx context.Context, settings *dnsservice.DnsSettings, now time.Time) []finding {
	return self.checkWith(ctx, settings, now, model.MailDnsReaderFor)
}

// Read each configured root outside the state lock. Publish only completed checks.
func (self *mailDnsMonitor) checkWith(ctx context.Context, settings *dnsservice.DnsSettings, now time.Time, readerFor func(string, *dnsservice.DnsSettings) model.MailDnsReader) []finding {
	self.stateLock.Lock()
	if ctx.Err() != nil || self.checking || now.Before(self.next) {
		findings := slices.Clone(self.findings)
		self.stateLock.Unlock()
		return findings
	}
	self.checking = true
	prior := self.records
	self.stateLock.Unlock()

	limits := model.DefaultMailDnsSettings()
	records := map[mailDnsRecord]mailDnsWindow{}
	var findings []finding
	for _, root := range settings.Roots {
		reader := readerFor(root, settings)
		if reader == nil {
			// Losing an observation cannot clear an existing incident.
			for key, window := range prior {
				if key.root == root {
					records[key] = window
					if window.alarm {
						findings = append(findings, sharedMailDnsFinding())
					}
				}
			}
			continue
		}
		observed := func(key mailDnsRecord, evidence model.MailDnsEvidence) bool {
			window := prior[key].observe(now, key.kind, evidence, limits)
			records[key] = window
			return window.alarm
		}
		findings = append(findings, checkSharedMailDns(ctx, root, settings, reader, observed)...)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.checking = false
	if ctx.Err() == nil {
		self.next = now.Add(limits.MonitorInterval)
		self.records = records
		self.reports = map[string]bool{}
		for _, root := range settings.Roots {
			self.reports[root] = false
		}
		for key, window := range records {
			self.reports[key.root] = self.reports[key.root] || window.shown(key)
		}
		// Page once per shared outage. Keep independent per-record windows.
		self.findings = slices.Clone(findings[:min(1, len(findings))])
	}
	return slices.Clone(self.findings)
}

// Hands each root's word from the last check to report, once: one that api did not take is sent again at the next run,
// a minute on, unless a newer check replaced it.
func (self *mailDnsMonitor) sendReports(ctx context.Context, report func(ctx context.Context, root string, fault bool) error) error {
	reports := func() map[string]bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return maps.Clone(self.reports)
	}()
	var errs []error
	for _, root := range slices.Sorted(maps.Keys(reports)) {
		if err := report(ctx, root, reports[root]); err != nil {
			errs = append(errs, err)
			continue
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if fault, ok := self.reports[root]; ok && fault == reports[root] {
				delete(self.reports, root)
			}
		}()
	}
	return errors.Join(errs...)
}

// The page describes the operator action without identifying a sender or a site.
func sharedMailDnsFinding() finding {
	return finding{probeId: dnsCanaryProbeId, tier: tierPage, class: "mail-dns-platform",
		target: "shared mail DNS", sustain: 1, symptom: "Shared mail DNS does not match the published settings",
		playbook: "DESIGN.md §15.9.1"}
}

// Compare the platform's expected mail records with the observations from the supplied reader.
func checkSharedMailDns(ctx context.Context, root string, settings *dnsservice.DnsSettings, reader model.MailDnsReader, report func(mailDnsRecord, model.MailDnsEvidence) bool) []finding {
	var findings []finding
	read := func(owner, rrtype, want, kind string) {
		q := model.MailDnsQuestion{Domain: strings.TrimSuffix(root, "."), Owner: owner, Type: rrtype, Want: want, Kind: kind}
		key := mailDnsRecord{root: root, owner: owner, rrtype: rrtype, kind: kind}
		if report(key, reader.ReadMailRecord(ctx, q)) {
			findings = append(findings, sharedMailDnsFinding())
		}
	}
	sets, err := model.DnsRootRecords(root, settings)
	if err != nil {
		invalid := sharedMailDnsFinding()
		invalid.symptom = "Invalid root mail policy"
		return []finding{invalid}
	}
	for _, set := range sets {
		if len(set.Rdata) == 0 || set.Type != dns.TypeMX && set.Type != dns.TypeTXT || set.Owner == "_psl."+root {
			continue
		}
		want := strings.Trim(set.Rdata[0], "\"")
		if set.Type == dns.TypeTXT && set.Owner == "_spf."+root {
			// Receivers concatenate the character strings within a single record.
			want = strings.ReplaceAll(want, "\" \"", "")
		}
		read(set.Owner, dns.TypeToString[set.Type], want, "root")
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
