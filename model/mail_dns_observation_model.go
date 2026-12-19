// Record committed mail checks independently of repair attribution and alarm persistence.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// Each target contributes one position in all four arrays. Only public names and
// a finite result survive the worker. Keep transient failures even when the
// alarm still reflects an earlier answer.
type mailDnsOutcomes struct {
	domains []string
	owners  []string
	types   []string
	results []string
}

// Preserve a weakening only for the customer's policy text, never a delegation.
func (self *mailDnsOutcomes) add(check *mailDnsCheck, finding MailDnsObservation) {
	result := finding.State
	if result == "wrong" && finding.Reason == "dmarc_weakened" && check.kind == "custom" &&
		check.Type == "TXT" && check.Owner == "_dmarc."+check.domain+"." {
		result = "dmarc_weakened"
	}
	self.domains = append(self.domains, check.domain)
	self.owners = append(self.owners, check.Owner)
	self.types = append(self.types, check.Type)
	self.results = append(self.results, result)
}

// A second worker can commit a newer answer while the first awaits DNS.
// Recheck under the zone lock. A replay of the same database instant must
// leave the active row, schedule and failure counters unchanged too.
func (self *mailDnsOutcomes) current(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) bool {
	if !server.SidecarMailObservationLinked() || len(self.results) == 0 {
		return true
	}
	var current bool
	server.Raise(tx.QueryRow(ctx, `
		SELECT NOT EXISTS (
			SELECT 1 FROM mail_dns_observation
			WHERE network_id=$1 AND checked_at>=$2
		) AND NOT EXISTS (
			SELECT 1 FROM mail_dns_check
			WHERE network_id=$1 AND depart_time IS NULL AND last_check_time>$2
		)
	`, networkId, now.UTC().Truncate(time.Microsecond)).Scan(&current))
	return current
}

// The existing parent writes and all observations commit together. Replaying
// one check cannot replace its first result, even with a different answer.
func (self *mailDnsOutcomes) store(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	if !server.SidecarMailObservationLinked() || len(self.results) == 0 {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO mail_dns_observation (network_id,domain,owner,rrtype,checked_at,result)
		SELECT $1, domain, owner, rrtype, $2, result
		FROM unnest($3::text[], $4::text[], $5::text[], $6::text[]) AS checks(domain,owner,rrtype,result)
		ON CONFLICT (network_id,domain,owner,rrtype,checked_at) DO NOTHING
	`, networkId, now.UTC().Truncate(time.Microsecond), self.domains, self.owners, self.types, self.results))
}

// Downgrade a policy warning before comparing neighbors so the presence of
// the warning cannot leak via extra transitions in the member view. A steady
// healthy baseline needs no history row. A recovery always does. Retain
// microseconds for scheduling and choose the last result in a wire millisecond.
func (self *MailDnsSettings) projectObservations(ctx context.Context, tx server.PgTx, networkId server.Id, targets map[server.Id]*mailDnsVisibleRecord, admin bool, cutoff, now time.Time) {
	if !server.SidecarMailObservationLinked() || self.ObservationLimit <= 0 || self.HistoryDays <= 0 {
		return
	}
	rows, err := tx.Query(ctx, `
		WITH visible AS (
			SELECT DISTINCT ON (o.domain,o.owner,o.rrtype,date_trunc('milliseconds',o.checked_at))
				o.domain,o.owner,o.rrtype,o.checked_at,
				CASE WHEN o.result='dmarc_weakened' AND NOT (
					$4 AND c.kind='custom' AND o.rrtype='TXT' AND o.owner='_dmarc.'||o.domain||'.'
				) THEN 'wrong' ELSE o.result END AS state
			FROM mail_dns_observation o
			JOIN mail_dns_check c USING (network_id,domain,owner,rrtype)
			WHERE o.network_id=$1 AND o.checked_at BETWEEN $2 AND $3 AND c.depart_time IS NULL
				AND (c.kind<>'custom' OR EXISTS (
					SELECT 1 FROM network_domain d
					WHERE d.network_id=o.network_id AND d.domain=o.domain
						AND d.verify_time<=o.checked_at
				))
			ORDER BY o.domain,o.owner,o.rrtype,date_trunc('milliseconds',o.checked_at),o.checked_at DESC
		), compared AS (
			SELECT *,lag(state) OVER (PARTITION BY domain,owner,rrtype ORDER BY checked_at) AS previous
			FROM visible
		), changes AS (
			SELECT *,row_number() OVER (PARTITION BY domain,owner,rrtype ORDER BY checked_at DESC) AS position
			FROM compared
			WHERE previous<>state OR (previous IS NULL AND state NOT IN ('ok','note','by_design'))
		)
		SELECT domain,owner,rrtype,checked_at,state FROM changes
		WHERE position<=$5 ORDER BY checked_at DESC,domain,owner,rrtype
	`, networkId, cutoff, now.UTC(), admin, self.ObservationLimit)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var key mailDnsKey
			var checked time.Time
			var state string
			server.Raise(rows.Scan(&key.domain, &key.owner, &key.rrtype, &checked, &state))
			visible := targets[mailDnsAuditTarget(networkId, key)]
			if visible == nil || visible.zone.Domain != key.domain || visible.row.Owner != key.owner || visible.row.Type != key.rrtype {
				continue
			}
			zone := visible.zone
			zone.Checked = max(zone.Checked, checked.UnixMilli())
			zone.Observations = append(zone.Observations, &MailRecordChange{
				Owner: key.owner, Type: key.rrtype, Time: checked.UnixMilli(), Action: "check." + state,
			})
		}
	})
}

// Forget a departed claim even if this network verifies the same domain again.
// A held claim remains invisible and the worker removes it after release.
func removeDepartedObservations(ctx context.Context, tx server.PgTx, networkId server.Id, domain string, now time.Time) {
	if !server.SidecarMailObservationLinked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `
		DELETE FROM mail_dns_observation o
		USING mail_dns_check c
		WHERE o.network_id=$1 AND o.domain=$3 AND c.depart_time IS NOT NULL AND c.kind='custom'
			AND (c.network_id,c.domain,c.owner,c.rrtype)=(o.network_id,o.domain,o.owner,o.rrtype)
			AND `+smtpRetentionNotHeld("o")+`
	`, networkId, now, domain))
}

// Sweep expired and departed rows independently. A busy or held claim cannot
// block other networks. Each short transaction releases its locks between pages.
func (self *MailDnsJob) removeOldObservations(ctx context.Context, now time.Time) {
	if !server.SidecarMailObservationLinked() || self.Settings.BatchSize <= 0 {
		return
	}
	cutoff := now.UTC().AddDate(0, 0, -self.Settings.HistoryDays)
	for _, selection := range []string{
		`FROM mail_dns_observation o WHERE o.checked_at<$1 AND ` + smtpRetentionNotHeld("o") + ` ORDER BY o.checked_at`,
		`FROM mail_dns_check c JOIN mail_dns_observation o USING (network_id,domain,owner,rrtype)
		 WHERE c.depart_time IS NOT NULL AND o.checked_at>=$1 AND ` + smtpRetentionNotHeld("o") + ` ORDER BY c.depart_time`,
		`FROM network_domain d JOIN mail_dns_observation o USING (network_id,domain)
		 JOIN mail_dns_check c USING (network_id,domain,owner,rrtype)
		 WHERE d.verify_time>$1 AND o.checked_at>=$1 AND o.checked_at<d.verify_time
		  AND c.kind='custom' AND ` + smtpRetentionNotHeld("o") + ` ORDER BY d.verify_time`,
	} {
		for ctx.Err() == nil {
			var removed int64
			server.Tx(ctx, func(tx server.PgTx) {
				tag := server.RaisePgResult(tx.Exec(ctx, `
					DELETE FROM mail_dns_observation WHERE (network_id,domain,owner,rrtype,checked_at) IN (
						SELECT o.network_id,o.domain,o.owner,o.rrtype,o.checked_at `+selection+`
						LIMIT $3 FOR UPDATE OF o SKIP LOCKED
					)
				`, cutoff, now.UTC(), self.Settings.BatchSize))
				removed = tag.RowsAffected()
			}, server.TxReadCommitted)
			countRetentionDeletedRows(RetentionTableMailDnsObservation, removed)
			if removed < int64(self.Settings.BatchSize) {
				break
			}
		}
	}
}
