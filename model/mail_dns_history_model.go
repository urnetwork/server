// Attribute mail record events to the current visible DNS rows without exposing raw audit data.
package model

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// QD-2053. The reader receives only the DNS owner, RR type, bounded action and time.
// The DNS owner is the public record name. No identity from the audit row crosses this boundary.
type MailRecordChange struct {
	Owner  string `json:"owner"`
	Type   string `json:"type"`
	Action string `json:"action"`
	Time   int64  `json:"time"`
}

// The existing 16-byte audit target identifies one record within one network.
// Length framing keeps even maliciously malformed names from changing the field boundaries.
func mailDnsAuditTarget(networkId server.Id, key mailDnsKey) server.Id {
	hash := sha256.New()
	hash.Write([]byte("urnetwork mail DNS audit target v1\x00"))
	hash.Write(networkId[:])
	for _, field := range []string{key.domain, key.owner, key.rrtype} {
		hash.Write(binary.BigEndian.AppendUint64(nil, uint64(len(field))))
		hash.Write([]byte(field))
	}
	var id server.Id
	copy(id[:], hash.Sum(nil))
	return id
}

// No zone, selector, report, URL or DNS value belongs in an audit action.
func mailDnsPolicyStage(value string) string {
	policy, err := parseMailDmarcPolicy(value)
	if err == nil && value != "" {
		switch p := policy.tags["p"]; p {
		case "none", "quarantine", "reject":
			return p
		}
	}
	return ""
}

// Recognize only the transitions emitted by this service, including the public policy level.
func mailDnsHistoryAction(action string) bool {
	if action == "repair" {
		return true
	}
	change, stage, ok := strings.Cut(action, ".")
	if !ok || !slices.Contains([]string{"none", "quarantine", "reject"}, stage) {
		return false
	}
	switch change {
	case "manage", "leave", "removed", "changed", "reports", "unsigned", "resume", "step", "stop":
		return true
	}
	return false
}

// Store the stage but no report counts or source prefixes in the existing audit trail.
func (self *mailDnsCustom) transition(ctx context.Context, tx server.PgTx, change, step, rrtype string, clientSession *session.ClientSession) {
	key := mailDnsKey{domain: self.domain, owner: "_dmarc." + self.domain + ".", rrtype: rrtype}
	action := change + "." + mailDnsPolicyStage(step)
	if !mailDnsHistoryAction(action) {
		// A legacy policy with no usable stage still has an audit event, without an attributed record.
		mailDnsEvent(ctx, tx, self.networkId, change, clientSession)
		return
	}
	target := mailDnsAuditTarget(self.networkId, key)
	mailDnsTargetEvent(ctx, tx, self.networkId, action, &target, clientSession)
}

// Only the current, authorized management view may read the aggregate hold detail.
// Older events have a reason code alone. Enforce the same prefix boundaries as the report source.
func mailDnsVisibleHold(hold string) string {
	switch hold {
	case "waiting_for_reports", "removed", "cache":
		return hold
	}
	parts := strings.Split(hold, " ")
	if len(parts) != 3 || parts[0] != "unsigned" {
		return ""
	}
	n, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil || n == 0 {
		return ""
	}
	prefix, err := netip.ParsePrefix(parts[2])
	if err != nil || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
		return ""
	}
	limits := DefaultMailDnsSettings()
	bits := limits.ReportIPv6PrefixBits
	if prefix.Addr().Is4() {
		bits = limits.ReportIPv4PrefixBits
	}
	if prefix.Bits() != bits {
		return ""
	}
	return "unsigned " + strconv.FormatUint(n, 10) + " " + prefix.String()
}

// Management detail comes from the current verified domain. Departure never leaves management controls active.
func (self *MailRecords) managedDetails(ctx context.Context, tx server.PgTx, networkId server.Id) {
	visible := map[string]*MailDomain{}
	for _, zone := range self.Domains {
		if zone.Kind == "custom" && zone.Departed == 0 {
			visible[zone.Domain] = zone
		}
	}
	if len(visible) == 0 {
		return
	}
	rows, err := tx.Query(ctx, `
        SELECT domain,coalesce(dmarc_management,'off'),coalesce(dmarc_step,''),dmarc_since,coalesce(dmarc_hold,''),verify_time
        FROM network_domain
        WHERE network_id=$1 AND verify_time IS NOT NULL
          AND coalesce(dmarc_management,'off') IN ('off','managed','leaving')
    `, networkId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var domain, mode, step, hold string
			var since *time.Time
			var verified time.Time
			server.Raise(rows.Scan(&domain, &mode, &step, &since, &hold, &verified))
			if zone := visible[domain]; zone != nil {
				if mode == "off" {
					// Reclaiming the same name starts a fresh review window.
					// Older observations cannot attest the new claim.
					start := verified.UnixMilli()
					if verified.After(time.UnixMilli(start)) {
						// A verification just after midnight must exclude the
						// incomplete day and any check in that millisecond.
						start++
					}
					if start > 0 && zone.Checked >= start {
						zone.VerifiedSince = start
					}
					continue
				}
				zone.Management = mode
				zone.Stage = mailDnsPolicyStage(step)
				zone.Hold = mailDnsVisibleHold(hold)
				if since != nil {
					zone.Since = since.UnixMilli()
				}
			}
		}
	})
}

// One current DNS row and whether its event target identifies it unambiguously.
type mailDnsVisibleRecord struct {
	zone       *MailDomain
	row        *MailRecord
	attributed bool
}

// An unrecognized or ambiguous target gives no attribution, including after tenant or record deletion.
func (self *MailRecords) visibleTargets(networkId server.Id) map[server.Id]*mailDnsVisibleRecord {
	targets := map[server.Id]*mailDnsVisibleRecord{}
	for _, domain := range self.Domains {
		if domain.Departed > 0 {
			continue
		}
		for _, row := range domain.Records {
			target := mailDnsAuditTarget(networkId, mailDnsKey{domain: domain.Domain, owner: row.Owner, rrtype: row.Type})
			if _, duplicate := targets[target]; duplicate {
				targets[target] = nil
			} else {
				targets[target] = &mailDnsVisibleRecord{zone: domain, row: row}
			}
		}
	}
	return targets
}

// Project recent changes only through the exact currently visible record.
func (self *mailDnsVisibleRecord) add(action string, at time.Time, admin bool) {
	if self == nil || !mailDnsHistoryAction(action) {
		return
	}
	if action != "repair" && (!admin || self.zone.Kind != "custom" || self.row.Owner != "_dmarc."+self.zone.Domain+".") {
		return
	}
	self.attributed = true
	self.zone.History = append(self.zone.History, &MailRecordChange{Owner: self.row.Owner, Type: self.row.Type, Action: action, Time: at.UnixMilli()})
}

// Preserve §7.11 and api-8 retention. The screen reads a thirty-day projection, never the audit or actor rows.
func (self *MailRecords) recentChanges(ctx context.Context, tx server.PgTx, networkId server.Id, admin bool, now time.Time) {
	targets := self.visibleTargets(networkId)
	if len(targets) == 0 {
		return
	}
	settings := DefaultMailDnsSettings()
	cutoff := now.UTC().AddDate(0, 0, -settings.HistoryDays)
	settings.projectObservations(ctx, tx, networkId, targets, admin, cutoff, now)
	rows, err := tx.Query(ctx, `
        SELECT target_id, action, event_time FROM network_admin_event
        WHERE network_id=$1 AND target_kind=$2 AND result=$3 AND target_id IS NOT NULL
            AND action LIKE 'mail.records.%' AND event_time>=$4 AND event_time<=$5
        ORDER BY seq DESC
    `, networkId, AdminEventTargetDomain, AdminEventResultOk, cutoff, now)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var target server.Id
			var action string
			var at time.Time
			server.Raise(rows.Scan(&target, &action, &at))
			targets[target].add(strings.TrimPrefix(action, "mail.records."), at, admin)
		}
	})
	// Before attribution existed the row itself proves at most one repair.
	for _, visible := range targets {
		if visible == nil || visible.attributed || visible.row.FixedBy != "server" {
			continue
		}
		fixed := time.UnixMilli(visible.row.Fixed)
		if !fixed.Before(cutoff) && !fixed.After(now) {
			visible.add("repair", fixed, admin)
		}
	}
	for _, zone := range self.Domains {
		slices.SortStableFunc(zone.History, func(a, b *MailRecordChange) int {
			if a.Time > b.Time {
				return -1
			}
			if a.Time < b.Time {
				return 1
			}
			if a.Owner != b.Owner {
				return strings.Compare(a.Owner, b.Owner)
			}
			return strings.Compare(a.Type, b.Type)
		})
	}
}
