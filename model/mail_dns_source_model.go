// Keep managed source evidence and schedule network checks from verified
// reports. A signal alone never creates a fault or reveals a report detail.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"

	"github.com/urnetwork/server"
)

// Sources are available only to the verified domain's managed ramp. An
// unmanaged report continues through the existing platform counters alone.
func (self *SmtpEdgeStore) ManagedDmarcDomains(ctx context.Context, networkId sidecar.Id) ([]string, error) {
	if !server.SidecarMailDnsLinked() {
		return nil, nil
	}
	var domains []string
	err := self.call(ctx, server.SidecarMailDnsLinked, ErrSmtpReportUnlinked, func(ctx context.Context) error {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `
				SELECT domain FROM network_domain
				WHERE network_id = $1 AND verify_time IS NOT NULL AND dmarc_management = 'managed'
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
		return nil
	})
	return domains, err
}

// Insert the aggregate and its managed source evidence together under the mail DNS schema gate.
func (self *SmtpEdgeStore) InsertManagedAggregate(ctx context.Context, report *smtpedgeservice.SmtpAggregateReport, networkId sidecar.Id, sources []smtpedgeservice.SmtpDmarcSource) (bool, error) {
	var inserted bool
	err := self.call(ctx, server.SidecarMailDnsLinked, ErrSmtpReportUnlinked, func(ctx context.Context) (err error) {
		inserted, err = insertSmtpAggregate(ctx, report, server.Id(networkId), sources)
		return
	})
	return inserted && err == nil, err
}

// Keep the ordinary aggregate write gate even before mail checks are
// enabled. Only the deduplicating transaction may act on a failure signal.
func (self *SmtpEdgeStore) InsertTlsAggregate(ctx context.Context, report *smtpedgeservice.SmtpAggregateReport, signals []bool) (bool, error) {
	var inserted bool
	err := self.call(ctx, server.SidecarMg5Linked, ErrSmtpReportUnlinked, func(ctx context.Context) (err error) {
		inserted, err = insertSmtpAggregateWithSignals(ctx, report, server.Id{}, nil, signals)
		return
	})
	return inserted && err == nil, err
}

// The report lock and the regular daily rows provide deduplication. Recheck
// ownership here since the domain could have left while DKIM was checked.
func storeSmtpDmarcSourcesInTx(ctx context.Context, tx server.PgTx, report *smtpedgeservice.SmtpAggregateReport, networkId server.Id, sources []smtpedgeservice.SmtpDmarcSource) {
	if report.Day.Before(report.ArrivalTime.AddDate(0, 0, -60)) {
		return
	}
	var domains, prefixes, overrides []string
	var counts []int64
	var dkim, spf []bool
	limits := DefaultMailDnsSettings()
	for _, row := range sources {
		bits := limits.ReportIPv6PrefixBits
		if row.Prefix.Addr().Is4() {
			bits = limits.ReportIPv4PrefixBits
		}
		if row.Prefix.Bits() != bits || row.MessageCount == 0 {
			continue
		}
		domains = append(domains, row.Domain)
		prefixes = append(prefixes, row.Prefix.Masked().String())
		counts = append(counts, smtpCountBigint(row.MessageCount))
		dkim = append(dkim, row.DkimPass)
		spf = append(spf, row.SpfPass)
		overrides = append(overrides, row.OverrideReason)
	}
	if len(domains) == 0 {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO smtp_dmarc_source (
			network_id, domain, day, reporter, source_prefix,
			dmarc_pass, dkim_pass, spf_pass, override_reason, message_count
		)
		SELECT d.network_id, s.domain, $2, $3, s.prefix::cidr,
			s.dkim OR s.spf, s.dkim, s.spf, s.reason, LEAST(sum(s.messages), 9223372036854775807)::bigint
		FROM unnest($4::text[], $5::text[], $6::bigint[], $7::bool[], $8::bool[], $9::text[])
			AS s(domain, prefix, messages, dkim, spf, reason)
		JOIN network_domain d ON d.network_id = $1 AND d.domain = s.domain
		WHERE d.verify_time IS NOT NULL AND d.dmarc_management = 'managed'
		GROUP BY d.network_id, s.domain, s.prefix, s.dkim, s.spf, s.reason
		ON CONFLICT (network_id, domain, day, reporter, source_prefix, dmarc_pass, dkim_pass, spf_pass, override_reason)
		DO UPDATE SET message_count = LEAST(smtp_dmarc_source.message_count::numeric + EXCLUDED.message_count, 9223372036854775807)::bigint
	`, networkId, smtpUtcDay(report.Day), report.Reporter, domains, prefixes, counts, dkim, spf, overrides))
}

// Lock zones in a stable order before reading the latest checks. At read
// committed a concurrent worker's completed pass then counts toward the
// minute window, even if this report started before the worker finished.
func requestMailDnsSignalsInTx(ctx context.Context, tx server.PgTx, requests []*smtpedgeservice.SmtpAggregateCount, now time.Time) {
	networkIds := make([]server.Id, len(requests))
	domains := make([]string, len(requests))
	for index, count := range requests {
		networkIds[index] = server.Id(count.NetworkId)
		domains[index] = count.Domain
	}
	server.RaisePgResult(tx.Exec(ctx, `
		SELECT network_id FROM network_dns_zone WHERE network_id = ANY($1::uuid[])
		ORDER BY network_id, root FOR NO KEY UPDATE
	`, networkIds))
	// A burner without its own check shares its label's observation. Take
	// the earliest eligible domain per zone without delaying scheduled
	// work or spending a person's explicit refresh.
	server.RaisePgResult(tx.Exec(ctx, `
		WITH requested AS (
			SELECT DISTINCT network_id, domain FROM unnest($1::uuid[], $2::varchar[]) AS r(network_id, domain)
		), eligible AS (
			SELECT z.network_id, z.root, r.domain, greatest($3::timestamp,
				coalesce(max(c.last_check_time) FILTER (WHERE c.domain = r.domain), max(c.last_check_time))
				+ $4::bigint * interval '1 microsecond') AS due
			FROM requested r JOIN network_dns_zone z ON z.network_id = r.network_id
			LEFT JOIN dns_label l ON l.network_id = z.network_id AND l.root = z.root AND l.state = $5
				AND ('.' || r.domain || '.') LIKE ('%.' || l.label || '.' || z.root)
			LEFT JOIN network_domain d ON d.network_id = z.network_id AND d.domain = r.domain AND d.verify_time IS NOT NULL
			LEFT JOIN mail_dns_check c ON c.network_id = z.network_id AND c.depart_time IS NULL
				AND ((d.domain IS NOT NULL AND c.kind = 'custom' AND c.domain = d.domain)
					OR (l.label IS NOT NULL AND c.kind <> 'custom' AND
						(c.domain = r.domain OR c.domain || '.' = l.label || '.' || z.root)))
			WHERE d.domain IS NOT NULL OR l.label IS NOT NULL
			GROUP BY z.network_id, z.root, r.domain
		), earliest AS (
			SELECT network_id, root, min(due) AS due FROM eligible GROUP BY network_id, root
		)
		UPDATE network_dns_zone z SET mail_records_due = e.due
		FROM earliest e WHERE z.network_id = e.network_id AND z.root = e.root
			AND (z.mail_records_due IS NULL OR z.mail_records_due > e.due)
	`, networkIds, domains, now, DefaultMailDnsSettings().NowInterval.Microseconds(), DnsLabelStateLive))
}
