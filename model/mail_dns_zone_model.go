// Derive expected mail records from the network zone and repair only records managed by the service.
package model

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

// Pair the DNS question with any managed record set eligible for repair.
type mailDnsTarget struct {
	MailDnsQuestion
	set        *dnsservice.DnsRecordSet
	stored     *dnsservice.DnsRecordSet
	repairKind string
}

// Identify the stored observation for this target by its domain, owner and type.
func (self *mailDnsTarget) id() mailDnsKey {
	return mailDnsKey{domain: self.Domain, owner: self.Owner, rrtype: self.Type}
}

// Render the expected record set in the same form as the reader's answers.
func mailDnsValues(set *dnsservice.DnsRecordSet) string {
	if set == nil {
		return ""
	}
	if set.Type == dns.TypeTXT {
		values := make([]string, 0, len(set.Rdata))
		for _, value := range set.Rdata {
			values = append(values, strings.ReplaceAll(strings.Trim(value, "\""), "\" \"", ""))
		}
		return mailDnsCanonicalValues(values)
	}
	return mailDnsCanonicalValues(set.Rdata)
}

// Keep the versioned zone state and its derived targets together during a check.
type mailDnsSnapshot struct {
	networkId   server.Id
	root        string
	apex        string
	version     int64
	policy      *DnsZoneMailPolicy
	targets     []*mailDnsTarget
	records     map[dnsservice.DnsRecordKey]*dnsservice.DnsRecordSet
	delegations []string
	selectors   map[string][]string
	checks      map[mailDnsKey]*mailDnsCheck
}

// Normalize the owner and domain before adding the question to the snapshot.
func (self *mailDnsSnapshot) addTarget(kind, domain, owner, rrtype, want string) *mailDnsTarget {
	target := &mailDnsTarget{MailDnsQuestion: MailDnsQuestion{
		Domain: strings.TrimSuffix(domain, "."), Owner: dns.CanonicalName(owner),
		Type: rrtype, Kind: kind, Want: want,
	}}
	self.targets = append(self.targets, target)
	return target
}

// A repair is keyed by role within a zone. A fleet-wide difference at b TXT
// must not suppress an unrelated MX repair. Only stored system rows qualify.
func (self *mailDnsSnapshot) addHosted(kind, apex string, sets []dnsservice.DnsRecordSet) {
	for i := range sets {
		set := &sets[i]
		if (set.Type == dns.TypeA || set.Type == dns.TypeAAAA) && set.Owner != "mx."+apex {
			continue
		}
		target := self.addTarget(kind, apex, set.Owner, dns.TypeToString[set.Type], mailDnsValues(set))
		if strings.HasPrefix(set.Owner, "_mta-sts.") {
			target.MxHosts = []string{"mx." + apex}
		}
		if kind == "alias" {
			// The alias resolves through the label's rows at the edge.
			continue
		}
		target.stored = self.records[set.Key()]
		if target.stored != nil && (dnsRecordSetsEqual(target.stored, set) || target.stored.Kind == dnsservice.DnsRecordKindUser) {
			continue
		}
		target.set = set
		target.repairKind = strings.TrimSuffix(set.Owner, apex) + target.Type
	}
}

// Build a view under the zone lock, then release it before asking any host.
// Source state decides the set. Neither an edge answer nor a caller can
// supply a replacement value.
func mailDnsSnapshotInTx(ctx context.Context, tx server.PgTx, networkId server.Id, root string) (*mailDnsSnapshot, error) {
	lockDnsZoneInTx(ctx, tx, root, networkId)
	apexes := getDnsZoneApexesInTx(ctx, tx, root, networkId)
	state := getDnsZoneStateInTx(ctx, tx, root, networkId)
	if len(apexes) == 0 || state == nil || getDnsZoneSuspendedInTx(ctx, tx, root, networkId) {
		return nil, nil
	}
	state.Root, state.Apex = root, apexes[0]
	state.DirectMx = getDnsDirectMxInTx(ctx, tx, root, networkId, state.Apex)
	state.MailPolicy = getDnsZoneMailPolicyInTx(ctx, tx, root, networkId)
	snapshot := &mailDnsSnapshot{
		networkId: networkId, root: root, apex: state.Apex, policy: state.MailPolicy,
		records: map[dnsservice.DnsRecordKey]*dnsservice.DnsRecordSet{}, checks: map[mailDnsKey]*mailDnsCheck{},
	}
	server.Raise(tx.QueryRow(ctx, `SELECT version FROM network_dns_zone WHERE root = $1 AND network_id = $2`, root, networkId).Scan(&snapshot.version))
	stored := getDnsZoneRowsInTx(ctx, tx, root, networkId)
	for _, row := range stored {
		if row.withheld {
			continue
		}
		snapshot.records[row.set.Key()] = &row.set
		if row.set.Kind == dnsservice.DnsRecordKindDelegated {
			snapshot.delegations = row.set.Rdata
		}
	}
	for _, check := range mailDnsRows(ctx, tx, networkId) {
		snapshot.checks[check.id()] = check
	}
	for index, apex := range apexes {
		zone := *state
		zone.Apex = apex
		sets, err := DnsSystemRecords(&zone, dnsZoneTtl())
		if err != nil {
			return nil, err
		}
		kind := "label"
		if index != 0 {
			kind = "alias"
		}
		snapshot.addHosted(kind, apex, sets)
	}
	for _, scope := range dnsZoneWrittenScopes(state.Apex, stored) {
		scopeState := &DnsScopeState{Root: root, Apex: state.Apex, Scope: scope, MailPolicy: state.MailPolicy}
		dnsScopeStateFromRows(scopeState, stored)
		sets, err := DnsScopeRecords(scopeState, dnsZoneTtl())
		if err != nil {
			return nil, err
		}
		snapshot.addHosted("scope", dnsservice.DnsScopeApex(state.Apex, scope), sets)
	}
	snapshot.addDeviceRecords(ctx, tx, apexes, state.Mail)
	return snapshot, nil
}

// Derive certificate records and selectors from the mail devices' published keys.
func (self *mailDnsSnapshot) addDeviceRecords(ctx context.Context, tx server.PgTx, apexes []string, mail bool) {
	if !mail {
		return
	}
	self.selectors = map[string][]string{}
	values := map[string][]string{}
	result, err := tx.Query(ctx, `
		SELECT host, spki_sha256 FROM mail_host_key WHERE network_id = $1 AND state = $2 ORDER BY host, spki_sha256
	`, self.networkId, string(MailHostKeyStatePublished))
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var host string
			var digest []byte
			server.Raise(result.Scan(&host, &digest))
			values[host] = append(values[host], "3 1 1 "+strings.ToUpper(hex.EncodeToString(digest)))
		}
	})
	for index, apex := range apexes {
		kind := "label"
		if index > 0 {
			kind = "alias"
		}
		self.addTarget(kind, apex, dnsTlsaOwner("mx", apex), "TLSA", mailDnsCanonicalValues(values["mx"]))
	}
	for host, keys := range values {
		if scope, valid := dnsKeyRecordHost(host); valid && scope != "" {
			self.addTarget("scope", scope+"."+self.apex, dnsTlsaOwner(host, self.apex), "TLSA", mailDnsCanonicalValues(keys))
		}
	}
	result, err = tx.Query(ctx, `
		SELECT selector, domain, public_key FROM smtp_dkim_key
		WHERE network_id = $1 AND state = $2 ORDER BY domain, selector
	`, self.networkId, SmtpDkimKeyStatePublished)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var selector, domain string
			var key []byte
			server.Raise(result.Scan(&selector, &domain, &key))
			self.selectors[domain] = append(self.selectors[domain], selector)
			domain = dns.CanonicalName(domain)
			private := dns.IsSubDomain(self.apex, domain) && domain != self.apex
			host := self.apex
			if private {
				host = domain
			}
			target := self.addTarget("label", self.apex, selector+"._domainkey."+host, "TXT", smtpDkimRecordValue(key))
			target.Private = private
			if private {
				// Only a domain with a posted selector has a durable name.
				for _, rrtype := range []uint16{dns.TypeTXT, dns.TypeMX, dns.TypeA, dns.TypeAAAA} {
					set := self.records[dnsservice.DnsRecordKey{Owner: "*." + self.apex, Type: rrtype}]
					if set != nil {
						self.addTarget("label", self.apex, host, dns.TypeToString[rrtype], mailDnsValues(set)).Private = true
					}
				}
			}
		}
	})
}

// Incorporate verified custom domains and their applicable alignment requirements.
func (self *mailDnsSnapshot) addCustomDomains(ctx context.Context) {
	domains := GetNetworkVerifiedDomains(ctx, self.networkId)
	if len(domains) == 0 {
		return
	}
	strict := map[string][]string{}
	for _, row := range DnsStrictMxHostRows(ctx, self.networkId) {
		if row.State != sidecar.DnsCustomHostStateActive {
			continue
		}
		for _, domain := range domains {
			if dns.IsSubDomain(dns.Fqdn(domain), dns.Fqdn(row.Host)) {
				strict[domain] = append(strict[domain], dns.CanonicalName(row.Host))
			}
		}
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT domain, coalesce(acme_token,''), coalesce(dmarc_management,'off'), coalesce(dmarc_step,''), coalesce(mail_delegation,'')
			FROM network_domain WHERE network_id = $1 AND verify_time IS NOT NULL ORDER BY domain
		`, self.networkId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var domain, token, management, step, mode string
				server.Raise(result.Scan(&domain, &token, &management, &step, &mode))
				if slices.Contains(domains, domain) {
					self.addCustomDomain(domain, token, management, step, mode, strict[domain])
				}
			}
		})
	})
}

// Add a custom domain's expected records for its current delegation mode.
func (self *mailDnsSnapshot) addCustomDomain(domain, token, management, step, mode string, strict []string) {
	add := func(owner, rrtype, want string) {
		self.addTarget("custom", domain, owner, rrtype, want)
	}
	add(domain, "TXT", "")
	mx := []string{"10 mx." + self.apex}
	if len(strict) == 0 {
		add("mta-sts."+domain, "CNAME", "mta-sts."+self.apex)
	} else {
		mx = nil
		for _, host := range strict {
			mx = append(mx, "10 "+host)
			add(host, "A", "")
			add(host, "AAAA", "")
			add("_25._tcp."+host, "TLSA", mailDnsValues(self.records[dnsservice.DnsRecordKey{Owner: dnsTlsaOwner("mx", self.apex), Type: dns.TypeTLSA}]))
		}
		add("b."+domain, "MX", mailDnsCanonicalValues(mx))
		add("b."+domain, "TXT", "v=spf1 include:_spf."+strings.TrimSuffix(self.root, ".")+" ~all")
		add("mta-sts."+domain, "A", "")
		add("mta-sts."+domain, "AAAA", "")
	}
	add(domain, "MX", mailDnsCanonicalValues(mx))
	delegation := "_domainkey." + dns.Fqdn(domain)
	if !slices.Contains(self.delegations, delegation) {
		delegation = "ur." + delegation
	}
	if mode == "cname" {
		for _, selector := range self.selectors[domain] {
			add(selector+"."+delegation, "CNAME", selector+"._domainkey."+self.apex)
		}
	} else {
		add(delegation, "NS", "ns1."+self.root+"\nns2."+self.root)
	}
	policy := self.addTarget("custom", domain, "_mta-sts."+domain, "CNAME", "_mta-sts."+self.apex)
	for _, host := range mx {
		policy.MxHosts = append(policy.MxHosts, strings.TrimPrefix(host, "10 "))
	}
	add("_smtp._tls."+domain, "CNAME", "_smtp._tls."+self.apex)
	if token != "" {
		add("_acme-challenge.mta-sts."+domain, "CNAME", token+".acme."+self.root)
	}
	if management == "managed" && token != "" {
		add("_dmarc."+domain, "CNAME", token+"._dmarc."+self.apex)
	} else {
		if management != "leaving" {
			step = "v=DMARC1; p=none; adkim=s"
			if rua := self.policy.rua(); rua != "" {
				step += "; rua=" + rua
			}
		}
		add("_dmarc."+domain, "TXT", step)
	}
}

// Assemble the eligible repairs and apply the managed changes in the zone transaction.
func (self *mailDnsSnapshot) repairInTx(ctx context.Context, tx server.PgTx, allowed map[string]bool, backfill bool, now time.Time) (int, error) {
	var managed []dnsservice.DnsRecordKey
	var desired []dnsservice.DnsRecordSet
	var repaired []*mailDnsCheck
	for _, target := range self.targets {
		if target.set == nil || target.repairKind == "" {
			continue
		}
		if backfill {
			switch target.repairKind {
			case "*.TXT", "mx.TXT", "b.TXT", "_dmarc.TXT", "_mta-sts.TXT":
			default:
				continue
			}
		} else if !allowed[target.repairKind] {
			continue
		}
		check := self.checks[target.id()]
		if !backfill && (check == nil || check.repairKind != target.repairKind || check.Want != target.Want) {
			continue
		}
		managed = append(managed, target.set.Key())
		desired = append(desired, *target.set)
		if check != nil {
			repaired = append(repaired, check)
		}
	}
	if len(desired) == 0 {
		return 0, nil
	}
	result, err := reconcileDnsSystemRowsInTx(ctx, tx, self.root, self.networkId, managed, desired)
	if err != nil || result == nil {
		return 0, err
	}
	for _, check := range repaired {
		check.FixedBy, check.fixedTime = "server", &now
		check.State, check.Reason = "propagating", "waiting_for_dns"
		check.repairKind, check.repairPass = "", nil
		check.store(ctx, tx, self.networkId)
		if !backfill {
			target := mailDnsAuditTarget(self.networkId, check.id())
			mailDnsTargetEvent(ctx, tx, self.networkId, "repair", &target, nil)
		}
	}
	return len(desired), nil
}

// Read the replaced answers before the serial lock and journal update.
// Unrelated changes at the same owner do not reset the failure window.
type mailDnsWrite struct {
	owners []string
	types  []int32
	due    time.Time
}

// Remember the previous values needed to estimate cache grace after a zone write.
func previousMailDnsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, write *dnsservice.DnsZoneWrite, now time.Time) *mailDnsWrite {
	change := &mailDnsWrite{}
	include := func(owner string, rrtype uint16) {
		switch rrtype {
		case dns.TypeMX, dns.TypeTLSA:
		case dns.TypeA, dns.TypeAAAA:
			if !strings.HasPrefix(owner, "mx.") {
				return
			}
		case dns.TypeTXT:
			if strings.HasPrefix(owner, "_acme-challenge.") {
				return
			}
		default:
			return
		}
		change.owners = append(change.owners, owner)
		change.types = append(change.types, int32(rrtype))
	}
	for _, set := range write.Upserts {
		if set.Kind != dnsservice.DnsRecordKindUser {
			include(set.Owner, set.Type)
		}
	}
	for _, key := range write.Deletes {
		include(key.Owner, key.Type)
	}
	if len(change.owners) == 0 {
		return nil
	}
	var prior int64
	server.Raise(tx.QueryRow(ctx, `
		SELECT coalesce(max(r.ttl),0) FROM network_dns_record r
		JOIN unnest($3::text[], $4::int[]) AS changed(owner,rrtype) USING(owner,rrtype)
		WHERE r.network_id=$1 AND r.root=$2 AND r.withheld_time IS NULL
	`, networkId, write.Root, change.owners, change.types).Scan(&prior))
	ttl := dnsZoneTtl()
	check := mailDnsCheck{}
	check.grace(DefaultMailDnsSettings(), now, MailDnsObservation{
		ReplacedTtl: time.Duration(prior) * time.Second,
		SoaTtl:      time.Duration(ttl.Ns) * time.Second,
		SoaMinimum:  time.Duration(ttl.SoaMinimum) * time.Second,
	})
	change.due = *check.graceUntil
	return change
}

// Bring the next check forward without delaying an earlier one.
func (self *mailDnsWrite) scheduleInTx(ctx context.Context, tx server.PgTx, networkId server.Id, root string) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_dns_zone SET mail_records_due = least(mail_records_due,$3) WHERE network_id = $1 AND root = $2
	`, networkId, root, self.due))
	names := make([]string, len(self.types))
	for i, t := range self.types {
		names[i] = dns.TypeToString[uint16(t)]
	}
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE mail_dns_check m SET grace_until = greatest(m.grace_until,$2)
		FROM unnest($3::text[], $4::text[]) AS changed(owner,rrtype)
		WHERE m.network_id = $1 AND m.kind <> 'custom'
			AND m.owner=changed.owner AND m.rrtype=changed.rrtype
	`, networkId, self.due, self.owners, names))
}
