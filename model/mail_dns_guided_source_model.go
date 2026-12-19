// Attribute external-only DMARC evidence to a verified token owner.
// The counts remember report identity without storing the sender's source.
package model

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
)

// Offer the current verified names for this network token alone. Older
// schemas continue their existing intake without any extra report rows.
func (self *SmtpEdgeStore) VerifiedDmarcDomains(ctx context.Context, networkId sidecar.Id) ([]string, error) {
	if networkId == (sidecar.Id{}) || !server.SidecarMg6Linked() || !server.SidecarMailDnsLinked() {
		return nil, nil
	}
	var domains []string
	err := self.call(ctx, server.SidecarMg5Linked, ErrSmtpReportUnlinked, func(ctx context.Context) error {
		server.Db(ctx, func(conn server.PgConn) {
			domains = nil
			result, err := conn.Query(ctx, `
				SELECT domain FROM network_domain
				WHERE network_id = $1 AND verify_time IS NOT NULL AND coalesce(dmarc_management,'off') = 'off'
				ORDER BY domain
			`, server.Id(networkId))
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var domain string
					server.Raise(result.Scan(&domain))
					domains = append(domains, domain)
				}
			})
		})
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return domains, nil
}

// Only a zero contribution may stand for a third-party-only report.
// A mixed report can independently carry platform counts and managed
// sources, but no source can be retained for a guided name.
func mailDnsGuidedCounts(report *smtpedgeservice.SmtpAggregateReport, networkId sidecar.Id, domains []string, sources []smtpedgeservice.SmtpDmarcSource) bool {
	if report == nil || report.Kind != smtpedgeservice.SmtpAggregateKindDmarc || networkId == (sidecar.Id{}) ||
		len(domains) == 0 || len(domains) > DefaultNetworkDomainSettings().DomainLimit {
		return false
	}
	guided := map[string]bool{}
	for _, domain := range domains {
		name, err := NormalizeNetworkDomain(domain)
		if err != nil || domain != name || guided[domain] {
			return false
		}
		guided[domain] = true
	}
	managed := map[string]bool{}
	for _, source := range sources {
		if guided[source.Domain] {
			return false
		}
		managed[source.Domain] = true
	}
	identified := map[string]bool{}
	for _, row := range report.Counts {
		if row == nil || row.NetworkId != networkId || row.PolicyType != "" {
			return false
		}
		if !guided[row.Domain] && row.MessageCount != 0 {
			continue
		}
		if *row != (smtpedgeservice.SmtpAggregateCount{NetworkId: networkId, Domain: row.Domain}) {
			return false
		}
		if managed[row.Domain] {
			continue
		}
		if !guided[row.Domain] || identified[row.Domain] {
			return false
		}
		identified[row.Domain] = true
	}
	return len(identified) == len(guided)
}

// Use the existing report transaction for both the guarded identity and
// any independently eligible sources. No plaintext report reaches storage.
func (self *SmtpEdgeStore) InsertGuidedAggregate(ctx context.Context, report *smtpedgeservice.SmtpAggregateReport, networkId sidecar.Id, domains []string, sources []smtpedgeservice.SmtpDmarcSource) (bool, error) {
	if !server.SidecarMg6Linked() || !server.SidecarMailDnsLinked() {
		return false, ErrSmtpReportUnlinked
	}
	if !mailDnsGuidedCounts(report, networkId, domains, sources) {
		return false, ErrSmtpRowRefused
	}
	names := slices.Clone(domains)
	var inserted bool
	err := self.call(ctx, server.SidecarMg5Linked, ErrSmtpReportUnlinked, func(ctx context.Context) (err error) {
		inserted, err = storeSmtpAggregate(ctx, report, server.Id(networkId), sources, nil, names)
		return
	})
	return inserted && err == nil, err
}

// The report lock is already held. Take the same domain locks as verification
// in name order, then lock the current claims in the mail job's order.
// A removal, a new claim after arrival or a mode change invalidates the read.
func mailDnsGuidedClaimsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domains []string, rows []*smtpedgeservice.SmtpAggregateCount, arrival time.Time) bool {
	// In a mixed report a managed source can itself have no platform
	// traffic. Require its claim to remain managed, too.
	claims := slices.Clone(domains)
	for _, row := range rows {
		if row.MessageCount == 0 && !slices.Contains(domains, row.Domain) {
			claims = append(claims, row.Domain)
		}
	}
	if len(claims) > DefaultNetworkDomainSettings().DomainLimit {
		return false
	}
	slices.Sort(claims)
	for _, domain := range claims {
		lockNetworkDomainInTx(ctx, tx, domain)
	}
	result, err := tx.Query(ctx, `
		SELECT domain FROM network_domain
		WHERE network_id = $1 AND domain = ANY($2::text[]) AND verify_time <= $3
			AND coalesce(dmarc_management,'off') = CASE
				WHEN domain = ANY($4::text[]) THEN 'off' ELSE 'managed' END
		ORDER BY domain FOR SHARE
	`, networkId, claims, arrival.UTC(), domains)
	held := 0
	server.WithPgResult(result, err, func() {
		for result.Next() {
			held++
		}
	})
	return held == len(claims)
}
