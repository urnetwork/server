// A verified custom domain's MTA-STS host and its one-day departure (QD-2239, QD-2241).
package model

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server"
)

const mailPolicyLabel = "mta-sts"

// The system owner and the public name must agree. Neither is a wildcard.
func mailPolicyDomain(host string) string {
	domain, ok := strings.CutPrefix(host, mailPolicyLabel+".")
	if !ok {
		return ""
	}
	canonical, err := NormalizeNetworkDomain(domain)
	if err != nil || canonical != domain {
		return ""
	}
	return domain
}

func (self *DnsCustomHostRow) mailPolicy() bool {
	return strings.HasPrefix(self.Owner, mailPolicyLabel+".")
}

// strictHosts checks every strict mapping against the same domain, network and label.
func (self *mailDnsSnapshot) policyMx(domain string, rows []*DnsCustomHostRow) ([]string, string) {
	names, ok := self.strictHosts(domain, rows)
	if !ok {
		return nil, ""
	}
	if len(names) == 0 {
		return []string{strings.TrimSuffix("mx."+self.apex, ".")}, sidecar.DnsCustomHostModeWeak
	}
	for i := range names {
		names[i] = strings.TrimSuffix(names[i], ".")
	}
	return names, sidecar.DnsCustomHostModeStrong
}

// The shared record has second precision. Serializing changes under the zone
// lock must not let equal instants, or a clock step backwards, reuse its id.
func nextMailPolicyChange(previous *time.Time, now time.Time) time.Time {
	change := now.UTC().Truncate(time.Second)
	if previous != nil && !previous.Before(change) {
		change = previous.UTC().Truncate(time.Second).Add(time.Second)
	}
	return change
}

// Hold the label then zone locks. The normal DNS writer commits the changed
// TXT, serial and hint registration along with the mapping.
func (self *mailDnsSnapshot) changePolicyInTx(ctx context.Context, tx server.PgTx, now time.Time) error {
	var previous *time.Time
	server.Raise(tx.QueryRow(ctx, `SELECT mail_policy_change FROM network_dns_zone
        WHERE network_id=$1 AND root=$2 AND mail FOR UPDATE`, self.networkId, self.root).Scan(&previous))
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_dns_zone SET mail_policy_change=$3
        WHERE network_id=$1 AND root=$2 AND mail`, self.networkId, self.root, nextMailPolicyChange(previous, now)))
	return reconcileDnsZoneMailPolicyInTx(ctx, tx, self.networkId, self.root)
}

// Read the published policy, never creating one as a side effect of an
// authorization check. A user TXT or an old id cannot authorize a listener.
func mailPolicyZone(ctx context.Context, query server.PgCanQuery, networkId server.Id, root string, now time.Time) *mailDnsSnapshot {
	if !server.SidecarMailPolicyLinked() || !dnsCustomHostLinked() ||
		!isNetworkVerifiedWithQuery(ctx, query, networkId, now) || getDnsZoneSuspendedInTx(ctx, query, root, networkId) {
		return nil
	}
	label := getNetworkLabelInTx(ctx, query, networkId, root)
	if label == "" {
		return nil
	}
	var changed *time.Time
	result, err := query.Query(ctx, `SELECT mail_policy_change FROM network_dns_zone WHERE root=$1 AND network_id=$2 AND mail`, root, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&changed))
		}
	})
	if changed == nil {
		return nil
	}
	apex := label + "." + root
	id := changed.UTC().Format("20060102150405")
	row := dnsZoneRowAt(getDnsZoneRowsInTx(ctx, query, root, networkId), dnsMtaStsLabel+"."+apex, dns.TypeTXT)
	if row == nil || row.withheld || row.set.Kind != dnsservice.DnsRecordKindSystem ||
		!slices.Equal(row.set.Rdata, []string{`"v=STSv1; id=` + id + `"`}) {
		return nil
	}
	return &mailDnsSnapshot{networkId: networkId, root: root, apex: apex, policy: &DnsZoneMailPolicy{MtaStsId: id}}
}

// A null list marks every preceding writer's rows. Departure uses an
// explicitly empty list and an immutable UTC instant.
type mailPolicyBinding struct {
	mx         []string
	departed   *time.Time
	verified   bool
	reassigned bool
}

func getMailPolicyBinding(ctx context.Context, query server.PgCanQuery, row *DnsCustomHostRow) *mailPolicyBinding {
	domain := mailPolicyDomain(row.Host)
	if domain == "" || !row.mailPolicy() || !server.SidecarMailPolicyLinked() {
		return nil
	}
	var binding *mailPolicyBinding
	result, err := query.Query(ctx, `
        SELECT h.mail_policy_mx,h.mail_policy_departure,
            EXISTS(SELECT 1 FROM network_domain d WHERE d.domain=$5 AND d.network_id=h.network_id
                AND d.verify_time IS NOT NULL AND d.verify_time <= h.create_time AND d.acme_token IS NOT NULL),
            EXISTS(SELECT 1 FROM network_domain d WHERE d.domain=$5 AND d.verify_time IS NOT NULL)
        FROM network_dns_custom_host h
        WHERE h.host=$1 AND h.root=$2 AND h.network_id=$3 AND h.owner=$4 AND h.mail_policy_mx IS NOT NULL
            AND h.create_time=$6 AND h.state=$7 AND h.caa_mode=$8
    `, row.Host, row.Root, row.NetworkId, row.Owner, domain, row.CreateTime, row.State, row.CaaMode)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			binding = &mailPolicyBinding{}
			server.Raise(result.Scan(&binding.mx, &binding.departed, &binding.verified, &binding.reassigned))
		}
	})
	return binding
}

// A pending CAA probe or an incomplete edge rollout cannot authorize TLS.
// A weak mapping records explicit disclosure, never a customer's CAA pin.
func (self *mailDnsSnapshot) policyFor(row *DnsCustomHostRow, rows []*DnsCustomHostRow, binding *mailPolicyBinding, now time.Time) *sidecar.DnsMailPolicy {
	domain := mailPolicyDomain(row.Host)
	if self == nil || self.policy == nil || self.policy.MtaStsId == "" || binding == nil || domain == "" || row.Owner != mailPolicyLabel+"."+self.apex ||
		row.NetworkId != self.networkId || row.Root != self.root || row.State != sidecar.DnsCustomHostStateActive ||
		row.ReadyTime == nil || row.ReadyTime.After(now) || row.CreateTime.After(now) ||
		(row.CaaMode != sidecar.DnsCustomHostModeWeak && (row.CaaMode != sidecar.DnsCustomHostModeStrong || !row.EffectiveCaaChainOk)) {
		return nil
	}
	policy := &sidecar.DnsMailPolicy{Id: self.policy.MtaStsId}
	if binding.departed != nil {
		age := now.Sub(*binding.departed)
		if binding.reassigned || len(binding.mx) != 0 || age < 0 || age >= DefaultMailDnsSettings().CustomPolicyAge ||
			binding.departed.Before(row.CreateTime) || binding.departed.UnixMilli() <= 0 {
			return nil
		}
		policy.Departed = binding.departed.UnixMilli()
	} else {
		mx, mode := self.policyMx(domain, rows)
		if !binding.verified || row.CaaMode != mode || !slices.Equal(mx, binding.mx) {
			return nil
		}
		policy.Mx = mx
	}
	return policy
}

// Consent is visible while the active mapping awaits its first rollout.
// Readiness is still mandatory for every receiver, order and listener.
func approvedNormalPolicy(ctx context.Context, query server.PgCanQuery, row *DnsCustomHostRow, rows []*DnsCustomHostRow, now time.Time) bool {
	if row.State != sidecar.DnsCustomHostStateActive || row.CaaMode != sidecar.DnsCustomHostModeWeak {
		return false
	}
	binding := getMailPolicyBinding(ctx, query, row)
	if binding == nil || binding.departed != nil {
		return false
	}
	snapshot := mailPolicyZone(ctx, query, row.NetworkId, row.Root, now)
	if snapshot == nil {
		return false
	}
	candidate := *row
	if candidate.ReadyTime == nil {
		candidate.ReadyTime = &now
	}
	return snapshot.policyFor(&candidate, rows, binding, now) != nil
}

// Use the same check for signed CSRs, listener facts and the private
// zone. Ordinary hosts are never looked up through this path.
func currentMailPolicy(ctx context.Context, query server.PgCanQuery, row *DnsCustomHostRow, now time.Time) *sidecar.DnsMailPolicy {
	binding := getMailPolicyBinding(ctx, query, row)
	if binding == nil {
		return nil
	}
	snapshot := mailPolicyZone(ctx, query, row.NetworkId, row.Root, now)
	return snapshot.policyFor(row, getNetworkDnsCustomHostsInTx(ctx, query, row.NetworkId), binding, now)
}

// Only GET /dns/zone can carry policy data. The authenticated DNS service
// further restricts these rows to the network's admitted SMTP receivers.
func appendMailPoliciesInTx(ctx context.Context, tx server.PgTx, zone *sidecar.DnsZone, now time.Time) {
	if !server.SidecarMailPolicyLinked() {
		return
	}
	networkId := server.Id(zone.NetworkId)
	rows := getNetworkDnsCustomHostsInTx(ctx, tx, networkId)
	var snapshot *mailDnsSnapshot
	for _, row := range rows {
		if row.Root != zone.Root || !row.mailPolicy() {
			continue
		}
		if snapshot == nil {
			snapshot = mailPolicyZone(ctx, tx, networkId, zone.Root, now)
			if snapshot == nil || snapshot.apex != zone.Apex() {
				return
			}
		}
		policy := snapshot.policyFor(row, rows, getMailPolicyBinding(ctx, tx, row), now)
		if policy == nil || (policy.Departed != 0 && !hasIssuedPolicyCert(ctx, tx, row, policy, now)) {
			continue
		}
		host := row.answer()
		host.MailPolicy = policy
		zone.CustomHosts = append(zone.CustomHosts, *host)
	}
}
