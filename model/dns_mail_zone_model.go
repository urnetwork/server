package model

// A custom domain's signing names by one zone (§14.6, D-SMTP-15), as GET /network/dns shows it beside the CNAMEs that
// each name would need otherwise. The customer sets NS records for the zone once, in its own zone, and every later key
// is there by itself.
//
//	offered   only where the network's delegated row names the zone, which is written with the network's first key, and
//	          dns.yml has the edges answer such zones. Elsewhere the servers refuse the zone, so mail signed under it
//	          would fail
//	by name   a domain whose own DNS provider takes no NS records keeps the CNAMEs (network_domain.mail_delegation, which
//	          the mail records' page writes), so that the two pages say the same
//	set       as the zone's last check found it (mail_dns_check, §15.9.1). Nothing is looked up here

import (
	"context"
	"slices"
	"strings"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Fills the zone of each of domains, the network's verified ones, read in the caller's transaction.
func fillNetworkDnsMailZonesInTx(ctx context.Context, query server.PgCanQuery, root string, networkId server.Id, domains []sidecar.DnsCustomDomain) {
	settings := dnsZoneSettings()
	if len(domains) == 0 || !settings.Delegated.Enabled || !server.SidecarMg5Linked() || !server.SidecarMg9Linked() {
		return
	}
	apexes := dnsDelegatedApexes(ctx, query, root, networkId)
	if len(apexes) == 0 {
		return
	}
	byName := map[string]bool{}
	result, err := query.Query(ctx, `
		SELECT domain FROM network_domain WHERE network_id = $1 AND mail_delegation = 'cname'
	`, networkId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var domain string
			server.Raise(result.Scan(&domain))
			byName[domain] = true
		}
	})
	set := map[string]bool{}
	for _, check := range mailDnsRows(ctx, query, networkId) {
		if check.kind == "custom" && check.Type == "NS" && check.departTime == nil && check.State == "ok" {
			set[check.Owner] = true
		}
	}
	nameServers := []string{}
	for _, name := range settings.Ns {
		nameServers = append(nameServers, name+"."+strings.TrimSuffix(root, "."))
	}
	for index := range domains {
		if byName[domains[index].Domain] {
			continue
		}
		// an older network's row names the whole _domainkey zone
		zone := "_domainkey." + dns.Fqdn(domains[index].Domain)
		if !slices.Contains(apexes, zone) {
			zone = "ur." + zone
		}
		if slices.Contains(apexes, zone) {
			domains[index].MailZone = &sidecar.DnsMailZone{Name: strings.TrimSuffix(zone, "."), NameServers: nameServers, Set: set[zone]}
		}
	}
}
