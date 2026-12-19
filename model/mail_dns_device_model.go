// Name a hosted key's device only in an administrator's mail records response.
// Neither the check nor its public DNS evidence stores the device name.
package model

import (
	"context"
	"encoding/hex"
	"strings"
	"unicode"

	"github.com/miekg/dns"

	"github.com/urnetwork/server"
)

// A single domain prompt can name only one current holder. Retain every
// published value so a partial set or an old observation cannot match.
type mailDnsHolder struct {
	sidecarId server.Id
	name      string
	kind      string
	values    []string
}

// Keep an unresolved identity in the comparison. Dropping it could make
// another device look like the only holder, even with identical labels.
func (self *mailDnsHolder) add(sidecarId server.Id, name string, value string) {
	if len(self.values) == 0 {
		self.sidecarId, self.name = sidecarId, name
	}
	if self.sidecarId != sidecarId || self.name != name {
		self.name = ""
	}
	self.values = append(self.values, value)
}

// Only current, persistent hosted findings can point at a device. The name
// does not grant permission to publish or replace a key on that device.
func (self *MailRecords) deviceLabels(ctx context.Context, tx server.PgTx, networkId server.Id, rows []*mailDnsCheck, settings *MailDnsSettings) {
	findings := map[mailDnsKey]*mailDnsHolder{}
	for _, row := range rows {
		if row.kind != "custom" && row.departTime == nil && row.key() && row.prompt(settings, true) == "fix" {
			findings[row.id()] = &mailDnsHolder{kind: row.kind}
		}
	}
	if len(findings) == 0 || !server.SidecarMg1Linked() || !server.SidecarMg2Linked() || !server.SidecarMg7Linked() || !server.SidecarMg9Linked() {
		return
	}

	// Resolve the latest binding before checking activity, just as on the
	// devices page. Never fall back to an older generation or a grandparent.
	result, err := tx.Query(ctx, `
		WITH published AS (
			SELECT sidecar_id, selector, domain, public_key, '' AS host
			FROM smtp_dkim_key WHERE network_id = $1 AND state = $2
			UNION ALL
			SELECT receiver_sidecar_id, '', '', spki_sha256, host
			FROM mail_host_key WHERE network_id = $1 AND state = $3
		)
		SELECT published.sidecar_id, published.selector, published.domain, published.public_key, published.host,
			site.label, site.root, site.kind, COALESCE(device.device_name, '')
		FROM published
		JOIN dns_label site ON site.network_id = $1 AND site.state = $4
			AND (site.kind = $5 OR (site.kind = $6 AND published.host = 'mx'))
		LEFT JOIN sidecar_identity identity_row ON identity_row.sidecar_id = published.sidecar_id
			AND identity_row.network_id = $1 AND identity_row.status = $7
		LEFT JOIN LATERAL (
			SELECT binding.client_id FROM sidecar_identity_binding binding
			WHERE binding.sidecar_id = identity_row.sidecar_id
			ORDER BY binding.generation DESC LIMIT 1
		) current_binding ON true
		LEFT JOIN network_client bound ON bound.client_id = current_binding.client_id
			AND bound.network_id = $1 AND bound.active
		LEFT JOIN network_client listed ON listed.client_id = COALESCE(bound.source_client_id, bound.client_id)
			AND listed.network_id = $1 AND listed.active AND listed.source_client_id IS NULL
		LEFT JOIN device ON device.device_id = listed.device_id AND device.network_id = $1
	`, networkId, SmtpDkimKeyStatePublished, string(MailHostKeyStatePublished), DnsLabelStateLive,
		DnsLabelKindLabel, DnsLabelKindAlias, SidecarIdentityStatusActive)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var sidecarId server.Id
			var selector, domain, host, label, root, kind, name string
			var key []byte
			server.Raise(result.Scan(&sidecarId, &selector, &domain, &key, &host, &label, &root, &kind, &name))
			if strings.IndexFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
				name = ""
			}
			apex := dns.CanonicalName(label + "." + root)
			id := mailDnsKey{domain: strings.TrimSuffix(apex, ".")}
			var value string
			if host == "" {
				owner := apex
				if dns.IsSubDomain(apex, dns.CanonicalName(domain)) {
					owner = dns.CanonicalName(domain)
				}
				id.owner, id.rrtype = selector+"._domainkey."+owner, "TXT"
				value = smtpDkimRecordValue(key)
			} else {
				scope, valid := dnsKeyRecordHost(host)
				if !valid {
					continue
				}
				if scope != "" {
					kind, id.domain = "scope", scope+"."+id.domain
				}
				id.owner, id.rrtype = dnsTlsaOwner(host, apex), "TLSA"
				value = "3 1 1 " + strings.ToUpper(hex.EncodeToString(key))
			}
			if holder := findings[id]; holder != nil && holder.kind == kind {
				holder.add(sidecarId, strings.TrimSpace(name), value)
			}
		}
	})

	for _, domain := range self.Domains {
		if domain.Prompt != "fix" || domain.Kind == "custom" || domain.Departed != 0 {
			continue
		}
		var first *mailDnsHolder
		for _, record := range domain.Records {
			holder := findings[mailDnsKey{domain: domain.Domain, owner: record.Owner, rrtype: record.Type}]
			if holder == nil {
				continue
			}
			if holder.name == "" || record.Want != mailDnsCanonicalValues(holder.values) ||
				first != nil && (holder.sidecarId != first.sidecarId || holder.name != first.name) {
				first = nil
				break
			}
			first = holder
		}
		if first != nil {
			domain.Device = first.name
		}
	}
}
