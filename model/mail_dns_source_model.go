// Keep DMARC source evidence for verified domains that opted in to managed enforcement.
package model

import (
	"context"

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

// A report is a reason to check. It never establishes a DNS failure.
func requestMailDnsSignalInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string) {
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE network_dns_zone z SET mail_records_due = $3
		WHERE network_id = $1 AND (mail_records_due IS NULL OR mail_records_due > $3)
			AND (EXISTS (
				SELECT 1 FROM network_domain d WHERE d.network_id = z.network_id AND d.domain = $2 AND d.verify_time IS NOT NULL
			) OR EXISTS (
				SELECT 1 FROM dns_label l WHERE l.network_id = z.network_id AND l.root = z.root
					AND ('.' || $2 || '.') LIKE ('%.' || l.label || '.' || z.root)
			))
	`, networkId, domain, server.NowUtc()))
}
