// Manage a verified custom domain's DNS records, provider handoff and DMARC policy transitions.
package model

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Identify the domain and record groups the caller wants to apply.
type MailDnsConnectArgs struct {
	Domain string   `json:"domain"`
	Groups []string `json:"groups"`
}

// Choose whether to manage DMARC for one domain.
type MailDnsManageArgs struct {
	Domain string `json:"domain"`
	Manage bool   `json:"manage"`
}

// Return the records to copy and the provider link when one is available.
type MailDnsChange struct {
	Domain   string        `json:"domain"`
	ApplyUrl string        `json:"apply_url,omitempty"`
	Provider string        `json:"provider,omitempty"`
	Records  []*MailRecord `json:"records"`
}

// Discovery runs outside a transaction. Only a provisioned DNS host and
// signing key can enable the synchronous apply flow (K-113 and K-114).
type MailDnsProvider struct {
	Id         string
	Name       string
	Groups     []string
	ApplyBase  string
	SupportsNs bool
	RefusesNs  bool
}

// Pair host discovery with the key used to sign a provider handoff.
type MailDnsConnectHost struct {
	Discover   func(ctx context.Context, name string) (*MailDnsProvider, error)
	SigningKey *rsa.PrivateKey
}

// Keep the domain's delegation, zone policy and latest observations together during a change.
type mailDnsCustom struct {
	networkId  server.Id
	domain     string
	token      string
	apex       string
	root       string
	mode       string
	management string
	floor      string
	step       string
	since      *time.Time
	hold       string
	policy     *DnsZoneMailPolicy
	dmarc      *mailDnsCheck
	mx         *mailDnsCheck
}

// Read the domain token and lock its network zone before consulting policy and active records.
func mailDnsCustomInTx(ctx context.Context, tx server.PgTx, networkId server.Id, root, domain string) *mailDnsCustom {
	custom := &mailDnsCustom{networkId: networkId, domain: domain, root: root}
	result, err := tx.Query(ctx, `
		SELECT acme_token, coalesce(dmarc_management,'off'), coalesce(dmarc_floor,''), coalesce(dmarc_step,''), dmarc_since, coalesce(dmarc_hold,''), coalesce(mail_delegation,'')
		FROM network_domain WHERE network_id = $1 AND domain = $2 AND verify_time IS NOT NULL AND acme_token IS NOT NULL FOR UPDATE
	`, networkId, domain)
	found := false
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&custom.token, &custom.management, &custom.floor, &custom.step, &custom.since, &custom.hold, &custom.mode))
			found = true
		}
	})
	if !found || custom.token == "" {
		return nil
	}
	label := getNetworkLabelInTx(ctx, tx, networkId, root)
	if label == "" {
		return nil
	}
	custom.apex = label + "." + root
	lockDnsZoneInTx(ctx, tx, root, networkId)
	custom.policy = getDnsZoneMailPolicyInTx(ctx, tx, root, networkId)
	for _, row := range mailDnsRows(ctx, tx, networkId) {
		if row.kind != "custom" || row.domain != domain || row.departTime != nil {
			continue
		}
		if row.Owner == "_dmarc."+dns.Fqdn(domain) && row.Type == "TXT" {
			custom.dmarc = row
		}
		if row.Owner == dns.Fqdn(domain) && row.Type == "MX" {
			custom.mx = row
		}
	}
	return custom
}

// Locate this domain's delegated DMARC record under the network apex.
func (self *mailDnsCustom) managedOwner() string {
	return self.token + "._dmarc." + self.apex
}

// Publish the policy at its token owner or remove the record when the policy is empty.
func (self *mailDnsCustom) writePolicy(ctx context.Context, tx server.PgTx, served string) error {
	key := dnsservice.DnsRecordKey{Owner: self.managedOwner(), Type: dns.TypeTXT}
	var sets []dnsservice.DnsRecordSet
	if served != "" {
		sets = append(sets, dnsSystemTxt(key.Owner, served, dnsZoneTtl().MailPolicy))
	}
	_, err := reconcileDnsSystemRowsInTx(ctx, tx, self.root, self.networkId, []dnsservice.DnsRecordKey{key}, sets)
	return err
}

// Give the domain a bounded period of more frequent checks after a change.
func (self *mailDnsCustom) poll(ctx context.Context, tx server.PgTx, now time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_domain SET mail_poll_until = $3 WHERE network_id = $1 AND domain = $2
	`, self.networkId, self.domain, now.Add(DefaultMailDnsSettings().PollDuration)))
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_dns_zone SET mail_records_due = $3 WHERE network_id = $1 AND root = $2
	`, self.networkId, self.root, now))
}

// A domain that was just shown to be the network's is checked at once and for a while, not first on the day's round: its mail
// can't be set up before a check says who takes it now.
func pollVerifiedMailDomainInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string, now time.Time) {
	if !server.SidecarMailDnsLinked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_domain SET mail_poll_until = $3 WHERE network_id = $1 AND domain = $2
	`, networkId, domain, now.Add(DefaultMailDnsSettings().PollDuration)))
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_dns_zone SET mail_records_due = $2 WHERE network_id = $1 AND (mail_records_due IS NULL OR $2 < mail_records_due)
	`, networkId, now))
}

// Require both administrative and policy permission in the transaction making the change.
func mailDnsAuthorizesChange(ctx context.Context, tx server.PgTx, clientSession *session.ClientSession) bool {
	who := clientSession.ByJwt
	if who == nil || who.ClientId != nil || who.ApiKeyId != nil {
		return false
	}
	member := getNetworkMemberOfUserWithQuery(ctx, tx, who.NetworkId, who.UserId)
	if who.MemberId != nil {
		return member != nil && member.MemberId == *who.MemberId && !member.Pending &&
			member.Access().Permits(RolePermissionAdmin) && member.Access().Permits(RolePermissionPolicy)
	}
	if member != nil {
		return false
	}
	// A personal Owner's credential cannot survive conversion into a Team.
	var personal bool
	server.Raise(tx.QueryRow(ctx, `
        SELECT EXISTS (
            SELECT 1 FROM network WHERE network_id=$1 AND admin_user_id=$2
            AND NOT EXISTS (SELECT 1 FROM network_team WHERE network_id=$1)
        )
    `, who.NetworkId, who.UserId).Scan(&personal))
	return personal
}

// Replay is a read of the same durable choice. Switching to managed publishes
// the new answer before returning its CNAME, even on the copy-only path.
func ManageMailDmarc(args *MailDnsManageArgs, clientSession *session.ClientSession, root string) (*MailDnsChange, error) {
	if args == nil || !server.SidecarMailDnsLinked() {
		return nil, ErrMailDnsRefused
	}
	domain, err := NormalizeNetworkDomain(args.Domain)
	if err != nil {
		return nil, ErrMailDnsRefused
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	now := server.NowUtc()
	var answer *MailDnsChange
	err = dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			if !mailDnsAuthorizesChange(ctx, tx, clientSession) {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			custom := mailDnsCustomInTx(ctx, tx, networkId, dnsLabelRoot(root), domain)
			if custom == nil {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			record := &MailRecord{Owner: "_dmarc." + domain + ".", State: "propagating", Reason: "waiting_for_dns"}
			answer = &MailDnsChange{Domain: domain, Records: []*MailRecord{record}}
			if args.Manage {
				record.Type, record.Want = "CNAME", custom.managedOwner()
				if custom.management == "managed" {
					return
				}
				if !custom.dmarc.currentDmarc(now) {
					panic(dnsWriteRefusal{err: ErrMailDnsPending})
				}
				record.Have = custom.dmarc.Have
				step, served, err := managedMailDmarcPolicy(custom.dmarc.Have, custom.floor, custom.policy.rua())
				if err != nil {
					panic(dnsWriteRefusal{err: err})
				}
				if err = custom.writePolicy(ctx, tx, served); err != nil {
					panic(dnsWriteRefusal{err: err})
				}
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_domain SET dmarc_management = 'managed', dmarc_floor = $3, dmarc_step = $3,
						dmarc_since = $4, dmarc_hold = NULL WHERE network_id = $1 AND domain = $2
				`, networkId, domain, step, now))
				custom.transition(ctx, tx, "manage", step, "CNAME", clientSession)
			} else {
				if custom.management == "off" {
					panic(dnsWriteRefusal{err: ErrMailDnsRefused})
				}
				record.Type, record.Want, record.Have = "TXT", custom.step, custom.managedOwner()
				if custom.management == "leaving" {
					return
				}
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_domain SET dmarc_management = 'leaving', dmarc_since = $3, dmarc_hold = NULL
					WHERE network_id = $1 AND domain = $2
				`, networkId, domain, now))
				custom.transition(ctx, tx, "leave", custom.step, "TXT", clientSession)
			}
			change := &mailDnsCheck{MailRecord: *record, domain: domain, kind: "custom", lastCheck: now, fixedTime: &now}
			if custom.dmarc != nil {
				change.cacheSeconds = custom.dmarc.cacheSeconds
				change.grace(DefaultMailDnsSettings(), now, MailDnsObservation{ReplacedTtl: time.Duration(change.cacheSeconds) * time.Second})
			}
			change.FixedBy = "person"
			change.store(ctx, tx, networkId)
			custom.poll(ctx, tx, now)
		}, server.TxReadCommitted)
	})
	if err != nil {
		return nil, err
	}
	return answer, nil
}

// Bind the chosen groups and ownership parameters to the approved HTTPS endpoint.
// The signature covers the query as sent without its sig and key, which is what a
// Domain Connect host verifies, so key names the public key beside the signature.
func (self *MailDnsConnectHost) signedUrl(provider *MailDnsProvider, custom *mailDnsCustom, groups []string) (string, error) {
	base, err := url.Parse(provider.ApplyBase)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || provider.Id == "" {
		return "", ErrMailDnsRefused
	}
	values := url.Values{}
	values.Set("domain", custom.domain)
	values.Set("groupId", strings.Join(groups, ","))
	values.Set("net", strings.TrimSuffix(custom.apex, "."+custom.root))
	values.Set("acme", custom.token)
	values.Set("tok", custom.policy.ReportToken)
	parameters := values.Encode()
	hash := sha256.Sum256([]byte(parameters))
	signature, err := rsa.SignPKCS1v15(rand.Reader, self.SigningKey, crypto.SHA256, hash[:])
	if err != nil {
		return "", err
	}
	base.Path = strings.TrimSuffix(base.Path, "/") + "/v2/domainTemplates/providers/bringyour.com/services/mail/apply"
	base.RawQuery = parameters + "&sig=" + url.QueryEscape(base64.StdEncoding.EncodeToString(signature)) + "&key=_dck1"
	return base.String(), nil
}

// The host never receives a proposed change to the domain's SPF.
func (self *mailDnsCheck) applyGroup() string {
	switch self.Owner {
	case dns.Fqdn(self.domain):
		if self.Type == "MX" {
			return "mx"
		}
		return ""
	case "_dmarc." + dns.Fqdn(self.domain):
		if self.Type == "CNAME" {
			return "managed"
		}
		return "dmarc"
	}
	return "delegate"
}

// The complete set understood by the synchronous template.
func mailDnsConnectGroups() []string {
	return []string{"delegate", "mx", "dmarc", "managed"}
}

// A missing discovery result cannot undo the customer's previous fallback.
// Signing a delegation also requires a positive current capability.
func (self *mailDnsCustom) delegation(provider *MailDnsProvider) string {
	if provider != nil && provider.RefusesNs && !provider.SupportsNs {
		return "cname"
	}
	if self.mode == "cname" && (provider == nil || !provider.SupportsNs) {
		return "cname"
	}
	return "ns"
}

// Read only the expected sets from a recent job, never the customer's answer.
func (self *mailDnsSnapshot) checkedSet(domain, owner, rrtype string, now time.Time) string {
	row := self.checks[mailDnsKey{domain: domain, owner: owner, rrtype: rrtype}]
	if row == nil || row.kind != "custom" || row.departTime != nil || row.lastCheck.After(now) ||
		now.Sub(row.lastCheck) > DefaultMailDnsSettings().StaleAfter {
		return ""
	}
	return row.Want
}

// Reconstruct a strict copy only from a complete, coherent role assignment
// for exactly these active hosts. Stale or incomplete snapshots need a poll.
func (self *mailDnsSnapshot) strictCopy(domain string, hosts []string, now time.Time) bool {
	mx := make([]string, 0, len(hosts))
	for _, host := range hosts {
		mx = append(mx, "10 "+host)
	}
	if len(hosts) == 0 || self.checkedSet(domain, dns.Fqdn(domain), "MX", now) != mailDnsCanonicalValues(mx) {
		return false
	}
	var sets mailDnsAddresses
	for _, rrtype := range []string{"A", "AAAA"} {
		edge := self.checkedSet(domain, "mta-sts."+dns.Fqdn(domain), rrtype, now)
		router := self.checkedSet(domain, hosts[0], rrtype, now)
		for _, value := range []string{edge, router} {
			lines := strings.Split(value, "\n")
			if mailDnsCanonicalValues(lines) != value {
				return false
			}
			for _, line := range lines {
				ip, err := netip.ParseAddr(line)
				if err != nil || ip.String() != line || !mailDnsPublicAddress(ip, rrtype == "A") {
					return false
				}
			}
		}
		for _, address := range strings.Split(router, "\n") {
			if !slices.Contains(strings.Split(edge, "\n"), address) {
				return false
			}
		}
		for _, host := range hosts {
			if self.checkedSet(domain, host, rrtype, now) != router {
				return false
			}
		}
		if rrtype == "A" {
			sets.router4, sets.edge4 = router, edge
		} else {
			sets.router6, sets.edge6 = router, edge
		}
	}
	self.addresses = sets
	return true
}

// Rebuild the copy under the current zone lock. In particular, a first
// manual fallback already names the published selectors, even before a poll.
func (self *mailDnsSnapshot) copyRecords(custom *mailDnsCustom, groups []string, mode string, strict []string) []*MailRecord {
	start := len(self.targets)
	self.addCustomDomain(custom.domain, custom.token, custom.management, custom.step, mode, strict)
	records := []*MailRecord{}
	for _, target := range self.targets[start:] {
		row := &mailDnsCheck{domain: custom.domain, MailRecord: MailRecord{
			Owner: target.Owner, Type: target.Type, Want: target.Want,
			State: "propagating", Reason: "waiting_for_dns",
		}}
		group := row.applyGroup()
		if !slices.Contains(groups, group) || row.Want == "" {
			continue
		}
		if group == "dmarc" {
			// Only the observed policy preserves all of the customer's own tags.
			if custom.dmarc != nil && custom.dmarc.Want != "" && custom.management != "managed" {
				records = append(records, &custom.dmarc.MailRecord)
			}
			continue
		}
		if stored := self.checks[target.id()]; stored != nil && stored.kind == "custom" &&
			stored.departTime == nil && stored.Want == target.Want {
			row.MailRecord = stored.MailRecord
		}
		records = append(records, &row.MailRecord)
	}
	return records
}

// A domain and a closed set of groups are the entire caller input. A URL
// opens consent. Only an authoritative observation can complete the change.
func (self *MailDnsConnectHost) Connect(args *MailDnsConnectArgs, clientSession *session.ClientSession, root string) (*MailDnsChange, error) {
	if clientSession == nil || clientSession.ByJwt == nil || args == nil || len(args.Groups) == 0 || len(args.Groups) > len(mailDnsConnectGroups()) || !server.SidecarMailDnsLinked() {
		return nil, ErrMailDnsRefused
	}
	domain, err := NormalizeNetworkDomain(args.Domain)
	if err != nil {
		return nil, ErrMailDnsRefused
	}
	groups := slices.Clone(args.Groups)
	slices.Sort(groups)
	if len(slices.Compact(slices.Clone(groups))) != len(groups) || slices.Contains(groups, "managed") && slices.Contains(groups, "dmarc") {
		return nil, ErrMailDnsRefused
	}
	for _, group := range groups {
		if !slices.Contains(mailDnsConnectGroups(), group) {
			return nil, ErrMailDnsRefused
		}
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	root = dnsLabelRoot(root)
	authorized := false
	server.Tx(ctx, func(tx server.PgTx) {
		current := getNetworkDomainWithQuery(ctx, tx, networkId, domain, false)
		authorized = current != nil && current.VerifyTime != nil && mailDnsAuthorizesChange(ctx, tx, clientSession)
	})
	if !authorized {
		return nil, ErrMailDnsRefused
	}
	answer := &MailDnsChange{Domain: domain, Records: []*MailRecord{}}
	var matched, approved *MailDnsProvider
	if self != nil && self.Discover != nil {
		if discovered, err := self.Discover(ctx, "_domainconnect."+domain); err == nil && discovered != nil {
			answer.Provider = discovered.Name
			matched = discovered
			if self.SigningKey != nil && discovered.Id != "" && discovered.ApplyBase != "" &&
				!slices.ContainsFunc(groups, func(group string) bool { return !slices.Contains(discovered.Groups, group) }) {
				approved = discovered
			}
		}
	}
	delegate := slices.Contains(groups, "delegate")
	if delegate {
		// a transaction of its own: the label's lock comes before the domain row's and the zone's, which the next one takes
		if err := addSmtpCustomDomainDelegation(ctx, root, networkId); err != nil {
			return nil, err
		}
	}
	pending := false
	now := server.NowUtc()
	err = dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			if !mailDnsAuthorizesChange(ctx, tx, clientSession) {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			custom := mailDnsCustomInTx(ctx, tx, networkId, root, domain)
			if custom == nil {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			pending, answer.ApplyUrl, answer.Records = false, "", []*MailRecord{}
			snapshot, err := mailDnsSnapshotInTx(ctx, tx, networkId, root)
			if err != nil || snapshot == nil || snapshot.apex != custom.apex {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			var hosts []*DnsCustomHostRow
			if dnsCustomHostLinked() {
				hosts = getNetworkDnsCustomHostsInTx(ctx, tx, networkId)
			}
			strict, valid := snapshot.strictHosts(domain, hosts)
			if !valid || len(strict) != 0 && slices.Contains(groups, "mx") {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			mode := custom.delegation(matched)
			provider := approved
			if delegate && (len(strict) != 0 || provider != nil && provider.SupportsNs == provider.RefusesNs) {
				provider = nil
			}
			if provider != nil && slices.Contains(groups, "dmarc") && (custom.management != "off" ||
				!custom.dmarc.currentDmarc(now) || custom.dmarc.State != "missing") {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			if slices.Contains(groups, "managed") && custom.management != "managed" {
				panic(dnsWriteRefusal{err: ErrMailDnsRefused})
			}
			if slices.Contains(groups, "mx") {
				if custom.mx == nil || !custom.mx.lastCheck.After(now) && now.Sub(custom.mx.lastCheck) > DefaultMailDnsSettings().StaleAfter {
					// nobody has looked yet, or not lately, who takes the domain's mail: that comes first
					pending = true
					custom.poll(ctx, tx, now)
					return
				}
				if custom.mx.lastCheck.After(now) || custom.mx.Want != "10 mx."+custom.apex ||
					!slices.Contains([]string{"ok", "missing"}, custom.mx.State) {
					panic(dnsWriteRefusal{err: ErrMailDnsRefused})
				}
			}
			if delegate && len(strict) != 0 && !snapshot.strictCopy(domain, strict, now) ||
				provider == nil && slices.Contains(groups, "dmarc") && custom.management == "off" && !custom.dmarc.currentDmarc(now) {
				pending = true
				custom.poll(ctx, tx, now)
				return
			}
			if delegate && mode != custom.mode {
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_domain SET mail_delegation=$3,mail_delegation_time=NULL
					WHERE network_id=$1 AND domain=$2
				`, networkId, domain, mode))
			}
			if provider == nil {
				answer.Records = snapshot.copyRecords(custom, groups, mode, strict)
				if len(answer.Records) > 0 {
					custom.poll(ctx, tx, now)
				}
				return
			}
			apply, err := self.signedUrl(provider, custom, groups)
			if err != nil {
				panic(dnsWriteRefusal{err: err})
			}
			answer.Records = []*MailRecord{}
			answer.ApplyUrl = apply
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_domain SET dns_provider_id = $3 WHERE network_id = $1 AND domain = $2
			`, networkId, domain, provider.Id))
			custom.poll(ctx, tx, now)
			mailDnsEvent(ctx, tx, networkId, "connect."+strings.Join(groups, "."), clientSession)
		}, server.TxReadCommitted)
	})
	if err != nil {
		return nil, err
	}
	if pending {
		return nil, ErrMailDnsPending
	}
	return answer, nil
}

// A managed CNAME is authoritative only at its own DNS host. A different
// CNAME or an independent TXT starts a one-day cache drain. An empty owner
// keeps the last policy available for a 90-day recovery.
func (self *mailDnsCustom) settle(ctx context.Context, tx server.PgTx, observed *mailDnsCheck, now time.Time, observation time.Duration) error {
	if self.management == "off" {
		if observed.observedDmarc() {
			current, err := parseMailDmarcPolicy(observed.Have)
			floor, floorErr := parseMailDmarcPolicy(self.floor)
			if err == nil && floorErr == nil {
				current.raiseFloor(floor)
				server.RaisePgResult(tx.Exec(ctx, `
					UPDATE network_domain SET dmarc_floor = $3 WHERE network_id = $1 AND domain = $2
				`, self.networkId, self.domain, current.String()))
			}
		}
		return nil
	}
	if self.since == nil {
		return ErrMailDnsPending
	}
	if self.management == "leaving" {
		if self.hold != "cache" {
			// The customer controls the replacement. A valid monitoring
			// policy or a weaker choice ends hosting after the cache window.
			if observed.observedDmarc() {
				self.beginDrain(ctx, tx, now)
			}
			return nil
		}
		if now.Before(self.since.Add(observation)) {
			return nil
		}
		return self.endManagement(ctx, tx)
	}
	if observed.Type != "CNAME" || observed.Want != self.managedOwner() || observed.Reason == mailDnsManagedTarget {
		return nil
	}
	if observed.State != "ok" || observed.Have != self.managedOwner() {
		if !observed.persistent(DefaultMailDnsSettings()) || observed.State != "wrong" && observed.State != "missing" {
			return nil
		}
		if observed.Have != "" {
			self.beginDrain(ctx, tx, now)
			self.transition(ctx, tx, "changed", self.step, "CNAME", nil)
			return nil
		}
		if observed.firstFail != nil && !now.Before(observed.firstFail.AddDate(0, 0, DefaultMailDnsSettings().DepartureDays)) {
			return self.endManagement(ctx, tx)
		}
		if self.hold != "removed" {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_domain SET dmarc_hold = 'removed' WHERE network_id = $1 AND domain = $2
			`, self.networkId, self.domain))
			self.transition(ctx, tx, "removed", self.step, "CNAME", nil)
		}
		return nil
	}
	window := mailDmarcWindowInTx(ctx, tx, self.networkId, self.domain, now)
	next, hold, err := window.next(self.step, *self.since, now)
	if err != nil {
		return err
	}
	if next == self.step {
		if hold != self.hold {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_domain SET dmarc_hold = NULLIF($3,'') WHERE network_id = $1 AND domain = $2
			`, self.networkId, self.domain, hold))
			if hold != "" {
				cause := "reports"
				if strings.HasPrefix(hold, "unsigned ") {
					cause = "unsigned"
				}
				self.transition(ctx, tx, cause, self.step, "CNAME", nil)
			} else {
				self.transition(ctx, tx, "resume", self.step, "CNAME", nil)
			}
		}
		return nil
	}
	step, served, err := managedMailDmarcPolicy(next, self.floor, self.policy.rua())
	if err != nil {
		return err
	}
	if err = self.writePolicy(ctx, tx, served); err != nil {
		return err
	}
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_domain SET dmarc_floor = $3, dmarc_step = $3, dmarc_since = $4, dmarc_hold = NULL
		WHERE network_id = $1 AND domain = $2
	`, self.networkId, self.domain, step, now))
	self.transition(ctx, tx, "step", step, "CNAME", nil)
	return nil
}

// Hold the policy in the leaving state while cached answers expire.
func (self *mailDnsCustom) beginDrain(ctx context.Context, tx server.PgTx, now time.Time) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_domain SET dmarc_management = 'leaving', dmarc_hold = 'cache', dmarc_since = $3
		WHERE network_id = $1 AND domain = $2
	`, self.networkId, self.domain, now))
}

// Withdraw the managed policy before recording that management has stopped.
func (self *mailDnsCustom) endManagement(ctx context.Context, tx server.PgTx) error {
	if err := self.writePolicy(ctx, tx, ""); err != nil {
		return err
	}
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_domain SET dmarc_management = 'off', dmarc_hold = NULL, dmarc_since = NULL
		WHERE network_id = $1 AND domain = $2
	`, self.networkId, self.domain))
	self.transition(ctx, tx, "stop", self.step, "TXT", nil)
	return nil
}

// Recheck the domain under the zone lock before applying an observation to its management state.
func (self *MailDnsJob) settleMailDmarc(ctx context.Context, networkId server.Id, root string, row *mailDnsCheck, now time.Time) error {
	return dnsCatchRefusal(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			custom := mailDnsCustomInTx(ctx, tx, networkId, root, row.domain)
			if custom == nil || custom.since != nil && custom.since.After(now) {
				return
			}
			if err := custom.settle(ctx, tx, row, now, self.Settings.PolicyObservation); err != nil {
				panic(dnsWriteRefusal{err: err})
			}
		}, server.TxReadCommitted)
	})
}

// The domain row can be gone for 90 days before the last managed target
// expires. Only the network's own token owner can be removed, through the
// normal journal, and a reverified domain is rechecked under the zone lock.
// A suspended zone takes no write, so a domain of its network stays until the
// suspension is lifted, out of the page, and one that fails stands in no
// other's way: the errors are answered together once every domain was tried.
func removeDepartedMailDomains(ctx context.Context, root string, now time.Time, limit int) error {
	type departed struct {
		networkId server.Id
		domain    string
	}
	var page []departed
	cutoff := now.AddDate(0, 0, -DefaultMailDnsSettings().DepartureDays)
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `
			SELECT DISTINCT c.network_id, c.domain FROM mail_dns_check c
			WHERE c.depart_time <= $1 AND `+smtpRetentionNotHeld("c")+`
				AND NOT EXISTS (SELECT 1 FROM network_dns_zone z
					WHERE z.network_id = c.network_id AND z.root = $4 AND z.suspend_reason IS NOT NULL)
			ORDER BY c.network_id, c.domain LIMIT $3
		`, cutoff, now, limit, root)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var entry departed
				server.Raise(result.Scan(&entry.networkId, &entry.domain))
				page = append(page, entry)
			}
		})
	})
	remove := func(entry departed) error {
		return dnsCatchRefusal(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				lockNetworkDomainInTx(ctx, tx, entry.domain)
				var eligible bool
				server.Raise(tx.QueryRow(ctx, `
					SELECT EXISTS(SELECT 1 FROM mail_dns_check c WHERE network_id=$1 AND domain=$3
						AND depart_time <= $4 AND `+smtpRetentionNotHeld("c")+`)
				`, entry.networkId, now, entry.domain, cutoff).Scan(&eligible))
				if !eligible {
					return
				}
				// Reverification never revives observations from an older claim.
				// The new owner gets only its own current observations.
				current := getNetworkDomainWithQuery(ctx, tx, entry.networkId, entry.domain, true)
				if current == nil || current.VerifyTime == nil {
					if err := withdrawDepartedDmarcInTx(ctx, tx, root, entry.networkId, entry.domain, cutoff); err != nil {
						panic(dnsWriteRefusal{err: err})
					}
				}
				tag := server.RaisePgResult(tx.Exec(ctx, `
					DELETE FROM mail_dns_check WHERE network_id=$1 AND domain=$2 AND depart_time <= $3
				`, entry.networkId, entry.domain, cutoff))
				countRetentionDeletedRows(RetentionTableMailDnsCheck, tag.RowsAffected())
			}, server.TxReadCommitted)
		})
	}
	errs := []error{}
	for _, entry := range page {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		server.HandleError(func() {
			errs = append(errs, remove(entry))
		}, func(raised error) {
			errs = append(errs, raised)
		})
	}
	return errors.Join(errs...)
}

// Takes the managed policies that the network's rows of domain name out of its zone, in tx, for the rows that departed
// by cutoff. Only the network's own token owners go, through the zone's journal.
func withdrawDepartedDmarcInTx(ctx context.Context, tx server.PgTx, root string, networkId server.Id, domain string, cutoff time.Time) error {
	label := getNetworkLabelInTx(ctx, tx, networkId, root)
	if label == "" {
		return nil
	}
	lockDnsZoneInTx(ctx, tx, root, networkId)
	for _, row := range mailDnsRows(ctx, tx, networkId) {
		if row.domain != domain || row.departTime == nil || row.departTime.After(cutoff) ||
			row.Owner != "_dmarc."+dns.Fqdn(domain) || row.Type != "CNAME" {
			continue
		}
		token, ok := strings.CutSuffix(row.Want, "._dmarc."+label+"."+root)
		if !ok || len(token) != 26 || strings.Contains(token, ".") {
			continue
		}
		key := dnsservice.DnsRecordKey{Owner: row.Want, Type: dns.TypeTXT}
		if _, err := reconcileDnsSystemRowsInTx(ctx, tx, root, networkId, []dnsservice.DnsRecordKey{key}, nil); err != nil {
			return err
		}
	}
	return nil
}

// Ends, in the transaction that verifies domain for the network, the managed policy a former network still answers for
// it: that record would set the new owner's policy, and send the reports on its mail to the old one. It goes ahead of
// any change there to the custom hosts' map, since a zone write takes its zone's lock before dns_root's. A former zone
// that takes no write now, suspended or its root restoring, keeps the record until its 90 days end, and the domain is
// verified all the same.
func clearMovedDmarcInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string) {
	root := DnsUserRoot()
	if root == "" || !server.SidecarMailDnsLinked() {
		return
	}
	root = dnsLabelRoot(root)
	type former struct {
		networkId  server.Id
		departTime time.Time
	}
	var formers []former
	result, err := tx.Query(ctx, `
		SELECT network_id, max(depart_time) FROM mail_dns_check
		WHERE domain = $1 AND network_id <> $2 AND kind = 'custom' AND depart_time IS NOT NULL
		GROUP BY network_id ORDER BY network_id
	`, domain, networkId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var entry former
			server.Raise(result.Scan(&entry.networkId, &entry.departTime))
			formers = append(formers, entry)
		}
	})
	for _, entry := range formers {
		if err := withdrawDepartedDmarcInTx(ctx, tx, root, entry.networkId, domain, entry.departTime); err != nil &&
			!errors.Is(err, ErrDnsZoneSuspended) && !errors.Is(err, dnsservice.ErrDnsRestoring) {
			glog.Errorf("[mail]%s managed policy of a domain that moved not withdrawn: %v\n", entry.networkId, err)
		}
	}
}
