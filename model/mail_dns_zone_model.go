// Derive expected mail records from the network zone and repair only records managed by the service.
package model

import (
	"context"
	"encoding/hex"
	"net/netip"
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
	set           *dnsservice.DnsRecordSet
	stored        *dnsservice.DnsRecordSet
	repairKind    string
	managedPolicy *MailDnsQuestion
	// Why the set leaves the record out while mail is on, which reads by design with nothing asked of DNS.
	absent string
}

// Identify the stored observation for this target by its domain, owner and type.
func (self *mailDnsTarget) id() mailDnsKey {
	return mailDnsKey{domain: self.Domain, owner: self.Owner, rrtype: self.Type}
}

// An unverified network's zone publishes no policy (§15.5, owner decision 630), so B21 can offer Verify beside it.
const mailDnsUnverified = "network_unverified"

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
	networkId server.Id
	root      string
	apex      string
	version   int64
	policy    *DnsZoneMailPolicy
	targets   []*mailDnsTarget
	records   map[dnsservice.DnsRecordKey]*dnsservice.DnsRecordSet
	// when the zone first held each of records
	createTimes map[dnsservice.DnsRecordKey]time.Time
	delegations []string
	selectors   map[string][]string
	addresses   mailDnsAddresses
	domains     []mailDnsScope
	checks      map[mailDnsKey]*mailDnsCheck
}

// The first check of target. Its record is one that no check has read, so until the zone's negative TTL has passed since
// the zone first held it, a cache or a name server may still say that it is not there.
func (self *mailDnsSnapshot) firstCheck(settings *MailDnsSettings, target *mailDnsTarget, now time.Time) *mailDnsCheck {
	check := &mailDnsCheck{domain: target.Domain, kind: target.Kind}
	created, ok := self.createTimes[dnsservice.DnsRecordKey{Owner: target.Owner, Type: dns.StringToType[target.Type]}]
	if ok && !now.Before(created) {
		ttl := dnsZoneTtl()
		check.grace(settings, created, MailDnsObservation{
			SoaTtl: time.Duration(ttl.Ns) * time.Second, SoaMinimum: time.Duration(ttl.SoaMinimum) * time.Second,
		})
	}
	return check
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
		createTimes: map[dnsservice.DnsRecordKey]time.Time{},
	}
	server.Raise(tx.QueryRow(ctx, `SELECT version FROM network_dns_zone WHERE root = $1 AND network_id = $2`, root, networkId).Scan(&snapshot.version))
	stored := getDnsZoneRowsInTx(ctx, tx, root, networkId)
	for _, row := range stored {
		if row.withheld {
			continue
		}
		snapshot.records[row.set.Key()] = &row.set
		snapshot.createTimes[row.set.Key()] = row.createTime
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
		if state.Mail && (state.MailPolicy == nil || state.MailPolicy.MtaSts == nil) {
			snapshot.addTarget(kind, apex, dnsMtaStsLabel+"."+apex, "TXT", "").absent = mailDnsUnverified
		}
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
				// Only a domain with a posted selector has a durable name. What the zone holds at it stands in place of the
				// wildcard's (§12.7): its null MX, burned while a device that is off still holds its selector.
				for _, rrtype := range []uint16{dns.TypeTXT, dns.TypeMX, dns.TypeA, dns.TypeAAAA} {
					set := self.records[dnsservice.DnsRecordKey{Owner: host, Type: rrtype}]
					if set == nil {
						set = self.records[dnsservice.DnsRecordKey{Owner: "*." + self.apex, Type: rrtype}]
					}
					if set != nil {
						self.addTarget("label", self.apex, host, dns.TypeToString[rrtype], mailDnsValues(set)).Private = true
					}
				}
			}
		}
	})
}

// Bind the strict MX names and the policy host to different subsets of
// the same public inventory. Neither role may borrow the other one's list.
type mailDnsAddresses struct {
	router4 string
	router6 string
	edge4   string
	edge6   string
}

// A missing family is unavailable. Reject scoped, private and mapped addresses.
func mailDnsPublicAddress(address netip.Addr, ipv4 bool) bool {
	return address.Is4() == ipv4 && !address.Is4In6() && address.Zone() == "" &&
		address.IsGlobalUnicast() && !address.IsPrivate()
}

// Produce all four canonical answers together, including every router in the edge set.
func mailDnsPublicSets(interfaces []server.ServicesMailInterface) mailDnsAddresses {
	var router4, router6, edge4, edge6 []string
	roles := map[netip.Addr]bool{}
	for _, entry := range interfaces {
		for index, address := range []netip.Addr{entry.Ipv4, entry.Ipv6} {
			if !address.IsValid() {
				continue
			}
			if !mailDnsPublicAddress(address, index == 0) {
				return mailDnsAddresses{}
			}
			if router, seen := roles[address]; seen && router != entry.Router {
				return mailDnsAddresses{}
			}
			roles[address] = entry.Router
			if address.Is4() {
				edge4 = append(edge4, address.String())
				if entry.Router {
					router4 = append(router4, address.String())
				}
			} else {
				edge6 = append(edge6, address.String())
				if entry.Router {
					router6 = append(router6, address.String())
				}
			}
		}
	}
	if len(router4) == 0 || len(router6) == 0 {
		return mailDnsAddresses{}
	}
	return mailDnsAddresses{
		router4: mailDnsCanonicalValues(router4), router6: mailDnsCanonicalValues(router6),
		edge4: mailDnsCanonicalValues(edge4), edge6: mailDnsCanonicalValues(edge6),
	}
}

// The address families of the platform's routers.
type mailDnsRouterFamilies struct {
	ipv4 bool
	ipv6 bool
}

// Read the inventory once for a job. One that is missing or names no router
// says nothing about either family, so both are expected.
func (self *MailDnsJob) routerFamilies() *mailDnsRouterFamilies {
	if self.families != nil {
		return self.families
	}
	found := &mailDnsRouterFamilies{}
	if self.Interfaces != nil {
		for _, entry := range self.Interfaces(dnsZoneSettings().Probe.SmtpPort) {
			found.ipv4 = found.ipv4 || entry.Router && entry.Ipv4.IsValid()
			found.ipv6 = found.ipv6 || entry.Router && entry.Ipv6.IsValid()
		}
	}
	if !found.ipv4 && !found.ipv6 {
		found = &mailDnsRouterFamilies{ipv4: true, ipv6: true}
	}
	self.families = found
	return found
}

// The edges answer a mail host's address rows from the routers alone (§12.6).
// With no router of a family there is no such record to look for, and its
// absence is neither the edges' fault nor the network's. A row the zone lacks
// is still repaired, so that a first router of the family needs no write.
func (self *MailDnsJob) unrouted(target *mailDnsTarget) bool {
	if target.Kind == "custom" || target.Private || target.Want != "" || target.repairKind != "" {
		return false
	}
	switch target.Type {
	case "A":
		return !self.routerFamilies().ipv4
	case "AAAA":
		return !self.routerFamilies().ipv6
	}
	return false
}

// A verified domain and the inputs that must still agree when a check returns.
type mailDnsScope struct {
	domain     string
	token      string
	management string
	step       string
	mode       string
	verified   time.Time
	strict     []string
	invalid    bool
}

// QD-1129 counts hosts at or below the domain. A mismatched active MX
// owner must withhold the copy, never silently switch it to normal mode.
func (self *mailDnsSnapshot) strictHosts(domain string, rows []*DnsCustomHostRow) ([]string, bool) {
	var hosts []string
	for _, row := range rows {
		if !row.StrictMx() || row.State != sidecar.DnsCustomHostStateActive ||
			!dns.IsSubDomain(dns.Fqdn(domain), dns.Fqdn(row.Host)) {
			continue
		}
		name, err := NormalizeNetworkDomain(row.Host)
		if err != nil || name != row.Host || name == "mta-sts."+domain ||
			row.NetworkId != self.networkId || row.Root != self.root || row.Owner != "mx."+self.apex {
			return nil, false
		}
		hosts = append(hosts, dns.CanonicalName(row.Host))
	}
	slices.Sort(hosts)
	return slices.Compact(hosts), true
}

// Lock the verified rows before the zone on the committing pass, in the
// same order as Connect. The first pass never holds a lock during DNS.
func (self *mailDnsSnapshot) customScopes(ctx context.Context, query server.PgTx, lock bool) []mailDnsScope {
	if !server.SidecarMg6Linked() {
		if lock {
			lockDnsZoneInTx(ctx, query, self.root, self.networkId)
		}
		return nil
	}
	sql := `
		SELECT domain, coalesce(acme_token,''), coalesce(dmarc_management,'off'), coalesce(dmarc_step,''), coalesce(mail_delegation,''), verify_time
		FROM network_domain WHERE network_id = $1 AND verify_time IS NOT NULL ORDER BY domain
	`
	if lock {
		sql += " FOR UPDATE"
	}
	var domains []mailDnsScope
	result, err := query.Query(ctx, sql, self.networkId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var row mailDnsScope
			server.Raise(result.Scan(&row.domain, &row.token, &row.management, &row.step, &row.mode, &row.verified))
			domains = append(domains, row)
		}
	})
	if lock {
		lockDnsZoneInTx(ctx, query, self.root, self.networkId)
	}
	if len(domains) != 0 && dnsCustomHostLinked() {
		rows := getNetworkDnsCustomHostsInTx(ctx, query, self.networkId)
		for i := range domains {
			row := &domains[i]
			hosts, ok := self.strictHosts(row.domain, rows)
			row.strict, row.invalid = hosts, !ok
		}
	}
	return domains
}

// An observation from a previous verification or consent cannot take effect.
func sameMailDnsScope(a, b mailDnsScope) bool {
	return a.domain == b.domain && a.token == b.token && a.management == b.management &&
		a.step == b.step && a.mode == b.mode && a.verified.Equal(b.verified) &&
		a.invalid == b.invalid && slices.Equal(a.strict, b.strict)
}

// Read the active inventory outside the transaction and only for strict mail.
func (self *mailDnsSnapshot) publicAddresses(job *MailDnsJob) mailDnsAddresses {
	if job.Interfaces == nil || !slices.ContainsFunc(self.domains, func(row mailDnsScope) bool {
		return len(row.strict) != 0
	}) {
		return mailDnsAddresses{}
	}
	return mailDnsPublicSets(job.Interfaces(dnsZoneSettings().Probe.SmtpPort))
}

// Incorporate verified custom domains and their applicable alignment requirements.
func (self *mailDnsSnapshot) addCustomDomains(ctx context.Context, job *MailDnsJob) {
	server.Tx(ctx, func(tx server.PgTx) {
		self.domains = self.customScopes(ctx, tx, false)
	}, server.TxReadCommitted)
	self.addresses = self.publicAddresses(job)
	for _, row := range self.domains {
		if !row.invalid {
			self.addCustomDomain(row.domain, row.token, row.management, row.step, row.mode, row.strict)
		}
	}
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
		var tlsa string
		for _, target := range self.targets {
			if target.Kind == "label" && target.Type == "TLSA" && target.Owner == dnsTlsaOwner("mx", self.apex) {
				tlsa = target.Want
			}
		}
		mx = nil
		for _, host := range strict {
			mx = append(mx, "10 "+host)
			add(host, "A", self.addresses.router4)
			add(host, "AAAA", self.addresses.router6)
			add("_25._tcp."+host, "TLSA", tlsa)
		}
		add("b."+domain, "MX", mailDnsCanonicalValues(mx))
		add("b."+domain, "TXT", "v=spf1 include:_spf."+strings.TrimSuffix(self.root, ".")+" ~all")
		add("mta-sts."+domain, "A", self.addresses.edge4)
		add("mta-sts."+domain, "AAAA", self.addresses.edge6)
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
		self.managedDmarcTarget(domain, token, step)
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
