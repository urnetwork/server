// Persist mail record observations and present the most urgent available action for each domain.
package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

var ErrMailDnsRefused = errors.New("mail records permission refused")
var ErrMailDnsPending = errors.New("a current authoritative answer is required")

// A record is identified within a network by domain, owner and DNS type.
type mailDnsKey struct {
	domain string
	owner  string
	rrtype string
}

// Use the same lookup key as the corresponding expected record.
func (self *mailDnsCheck) id() mailDnsKey {
	return mailDnsKey{domain: self.domain, owner: self.Owner, rrtype: self.Type}
}

// Load the stored checks for one network, including retry and departure state.
func mailDnsRows(ctx context.Context, query server.PgCanQuery, networkId server.Id) []*mailDnsCheck {
	checks := []*mailDnsCheck{}
	result, err := query.Query(ctx, `
		SELECT domain, owner, rrtype, kind, state, reason, want, have,
		       first_fail_time, last_check_time, last_pass_time, fail_count,
		       fixed_time, coalesce(fixed_by,''), grace_until, depart_time,
		       coalesce(repair_kind,''), repair_pass, cache_seconds
		FROM mail_dns_check WHERE network_id = $1
		ORDER BY domain, owner, rrtype
	`, networkId)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			check := &mailDnsCheck{}
			server.Raise(result.Scan(&check.domain, &check.Owner, &check.Type, &check.kind, &check.State, &check.Reason,
				&check.Want, &check.Have, &check.firstFail, &check.lastCheck, &check.lastPass, &check.failCount,
				&check.fixedTime, &check.FixedBy, &check.graceUntil, &check.departTime, &check.repairKind, &check.repairPass, &check.cacheSeconds))
			if check.fixedTime != nil {
				check.Fixed = check.fixedTime.UnixMilli()
			}
			checks = append(checks, check)
		}
	})
	return checks
}

// Insert or refresh the current observation and repair state for this record.
func (self *mailDnsCheck) store(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `
		INSERT INTO mail_dns_check (network_id, domain, owner, rrtype, kind, state, reason, want, have,
			first_fail_time, last_check_time, last_pass_time, fail_count, fixed_time, fixed_by,
			grace_until, depart_time, repair_kind, repair_pass, cache_seconds)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,NULLIF($15,''),$16,$17,NULLIF($18,''),$19,$20)
		ON CONFLICT (network_id, domain, owner, rrtype) DO UPDATE SET
			kind = EXCLUDED.kind, state = EXCLUDED.state, reason = EXCLUDED.reason,
			want = EXCLUDED.want, have = EXCLUDED.have, first_fail_time = EXCLUDED.first_fail_time,
			last_check_time = EXCLUDED.last_check_time, last_pass_time = EXCLUDED.last_pass_time,
			fail_count = EXCLUDED.fail_count, fixed_time = EXCLUDED.fixed_time, fixed_by = EXCLUDED.fixed_by,
			grace_until = greatest(mail_dns_check.grace_until, EXCLUDED.grace_until), depart_time = EXCLUDED.depart_time,
			repair_kind = EXCLUDED.repair_kind, repair_pass = EXCLUDED.repair_pass, cache_seconds = EXCLUDED.cache_seconds
	`, networkId, self.domain, self.Owner, self.Type, self.kind, self.State, self.Reason, self.Want, self.Have,
		self.firstFail, self.lastCheck, self.lastPass, self.failCount, self.fixedTime, self.FixedBy,
		self.graceUntil, self.departTime, self.repairKind, self.repairPass, self.cacheSeconds))
}

// Attribute a mail record event to its requesting session or to the background worker.
func mailDnsEvent(ctx context.Context, tx server.PgTx, networkId server.Id, action string, clientSession *session.ClientSession) {
	mailDnsTargetEvent(ctx, tx, networkId, action, nil, clientSession)
}

// Only a record-level change binds an opaque target. A setup request or alarm stays unattributed.
func mailDnsTargetEvent(ctx context.Context, tx server.PgTx, networkId server.Id, action string, target *server.Id, clientSession *session.ClientSession) {
	event := &AdminEvent{
		NetworkId: networkId, ActorKind: AdminEventActorSystem, Action: "mail.records." + action,
		TargetKind: AdminEventTargetDomain, TargetId: target, Result: AdminEventResultOk,
	}
	if clientSession != nil {
		event = NewSessionAdminEvent(clientSession, event.Action, event.TargetKind, target)
	}
	AddAdminEventInTx(ctx, tx, event)
}

// Check active team permissions or personal ownership before offering administrative actions.
func mailDnsAdmin(ctx context.Context, query server.PgTx, clientSession *session.ClientSession) bool {
	byJwt := clientSession.ByJwt
	member := getNetworkMemberOfUserWithQuery(ctx, query, byJwt.NetworkId, byJwt.UserId)
	if member != nil {
		return !member.Pending && member.Role.Permits(RolePermissionAdmin) && member.Role.Permits(RolePermissionPolicy)
	}
	var personal bool
	server.Raise(query.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM network WHERE network_id = $1 AND admin_user_id = $2
				AND NOT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)
		)
	`, byJwt.NetworkId, byJwt.UserId).Scan(&personal))
	return personal
}

// Group records by domain and choose the highest priority prompt visible to the caller.
func mailDnsDisplay(rows []*mailDnsCheck, admin bool, settings *MailDnsSettings) *MailRecords {
	answer := &MailRecords{Domains: []*MailDomain{}, Fixes: []string{}}
	var current *MailDomain
	priority := map[string]int{"hidden": 0, "checking": 1, "ours": 2, "ask_admin": 3, "another_device": 4, "fix": 5}
	for _, row := range rows {
		if current == nil || current.Domain != row.domain {
			current = &MailDomain{Domain: row.domain, Kind: row.kind, Prompt: "hidden"}
			answer.Domains = append(answer.Domains, current)
		}
		prompt := row.prompt(settings, admin)
		if row.departTime != nil {
			current.Departed = row.departTime.UnixMilli()
			prompt = "hidden"
		}
		if priority[prompt] > priority[current.Prompt] {
			current.Prompt = prompt
		}
		if prompt == "fix" {
			answer.Fixes = append(answer.Fixes, fmt.Sprintf("%s %s  %s → %s", row.Owner, row.Type, row.Have, row.Want))
		}
		current.Checked = max(current.Checked, row.lastCheck.UnixMilli())
		current.Records = append(current.Records, &row.MailRecord)
	}
	return answer
}

// The read answers from the last committed check. A concurrent open and
// Check now share the same network rate limit. No network I/O holds the row.
func GetMailRecords(clientSession *session.ClientSession, check, force, repair bool) (*MailRecords, error) {
	if !server.SidecarMailDnsLinked() {
		return nil, ErrDnsUnlinked
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	settings := DefaultMailDnsSettings()
	now := server.NowUtc()
	var answer *MailRecords
	var refused bool
	server.Tx(ctx, func(tx server.PgTx) {
		admin := mailDnsAdmin(ctx, tx, clientSession)
		refused = repair && !admin
		if refused {
			return
		}
		rows := mailDnsRows(ctx, tx, networkId)
		rows = slices.DeleteFunc(rows, func(row *mailDnsCheck) bool {
			return row.departTime != nil && !row.departTime.After(now.AddDate(0, 0, -settings.DepartureDays))
		})
		answer = mailDnsDisplay(rows, admin, settings)
		if admin {
			answer.managedDetails(ctx, tx, networkId)
			answer.deviceLabels(ctx, tx, networkId, rows, settings)
		}
		answer.recentChanges(ctx, tx, networkId, admin, now)
		stale := len(rows) == 0
		for _, row := range rows {
			stale = stale || now.Sub(row.lastCheck) > settings.StaleAfter
		}
		if force || repair || check && stale {
			tag := server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_dns_zone SET mail_records_due = $2, mail_records_request = $2
				WHERE network_id = $1 AND (mail_records_request IS NULL OR mail_records_request <= $3)
			`, networkId, now, now.Add(-settings.NowInterval)))
			if tag.RowsAffected() > 0 && repair {
				mailDnsEvent(ctx, tx, networkId, "requested", clientSession)
			}
		}
	}, server.TxReadCommitted)
	if refused {
		return nil, ErrMailDnsRefused
	}
	return answer, nil
}

// Mark active custom records as departing and cancel their outstanding repairs.
func departMailDomainInTx(ctx context.Context, tx server.PgTx, networkId server.Id, domain string, now time.Time) {
	if !server.SidecarMailDnsLinked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE mail_dns_check SET depart_time = $3, reason = 'remove_delegation',
			repair_pass = NULL, repair_kind = NULL
		WHERE network_id = $1 AND domain = $2 AND kind = 'custom' AND depart_time IS NULL
	`, networkId, strings.TrimSuffix(domain, "."), now))
}
