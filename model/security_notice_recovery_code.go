package model

// The recovery code notice (owner decision 1377; DESIGN §7.9's Recovery): somebody used an Owner's recovery code to get
// into a Team. 72 h pass before the new device gets in, and they help only if the Owner hears of it, who may have no
// device left that would say so. So the Owner alone is told, at the email addresses they sign in with:
//
//	when      once for each recovery that starts, owed in the transaction of the effects of the log's entry that started
//	          it (config_log_effects.go), so after that entry stands. A retried or repeated run owes nothing more: the
//	          entry's admin event exists by then, and the outbox's key names the recovery. One that is over or was
//	          stopped by the time the run comes, as in a log brought back from a dump or moved here, owes nothing
//	what      when the window ends and whether the device then gets in without another signature. No device, member, key or
//	          statement is named, and the Team's name is read at delivery
//	limit     RecoveryCodeDayMaxCount a day to each address about each Team, the first always at once. The next one waits
//	          for the day to pass and stands for those that start meanwhile too: it has the earliest date of them, since a
//	          newer one that is stopped or lapses lets the older go in, and the wait stays well under the 72 h
//
// An Owner with no email address is owed none, and as with the other notices a failure to owe it never fails the
// entry's effects.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
)

// The notice's template; the controller's template of the same name renders it.
const SecurityRecoveryCodeTemplateName = "security_recovery_code_used"

// The notice label of the metric.
const SecurityNoticeRecoveryCode = "recovery_code"

// The day of RecoveryCodeDayMaxCount.
const securityRecoveryCodeDay = 24 * time.Hour

// The recovery code notice: the recovery it tells of.
type SecurityRecoveryCodeNotice struct {
	// when its window ends and the new device gets in
	ActivateTime time.Time `json:"activate_time"`
	// it doesn't get in as it stands: another Owner or an Admin has to sign too
	NeedsSignature bool `json:"needs_signature,omitempty"`
}

// An Owner's own recovery that an entry of the log started.
type configLogOwnerRecovery struct {
	proposalId []byte
	memberId   server.Id
	notice     SecurityRecoveryCodeNotice
}

// The Owner's own recovery that starts between before and after, the states around one entry: a proposal that their code
// signed, or theirs from now on since the code signed it too or they became an Owner. Whether it needs a signature is
// read at its start: a newer one by the same code asks one of it only until that one is stopped, so the older one's
// notice must not say that nothing happens while nobody signs. nil where tip, the state the network is in now, holds it
// over or closed, and for every other entry.
func configLogOwnerRecoveryStarted(before *sidecar.ConfigState, after *sidecar.ConfigState, tip *sidecar.ConfigState, window time.Duration, now time.Time) *configLogOwnerRecovery {
	for _, row := range after.PendingProposals() {
		proposalId := row.GetProposalId()
		rule := after.RecoveryRule(proposalId)
		if rule.StopBy != sidecar.SidecarStopByOwner || before.RecoveryRule(proposalId).StopBy == sidecar.SidecarStopByOwner {
			continue
		}
		held, ok := tip.RecoveryWindow(proposalId)
		if !ok || held.ClosedAt != 0 || held.Expired || tip.RecoveryRule(proposalId).StopBy != sidecar.SidecarStopByOwner {
			continue
		}
		// whose device it lets in: another member's code may have signed it first
		admit := &protocol.SidecarAdmit{}
		if err := proto.Unmarshal(row.GetStatement(), admit); err != nil {
			continue
		}
		memberId, err := server.IdFromBytes(admit.GetMemberId())
		if err != nil {
			continue
		}
		activateTime := time.UnixMilli(rule.WindowTimeMs).Add(window).UTC()
		if !now.Before(activateTime) {
			continue
		}
		return &configLogOwnerRecovery{
			proposalId: proposalId,
			memberId:   memberId,
			notice:     SecurityRecoveryCodeNotice{ActivateTime: activateTime, NeedsSignature: rule.NeedsSignature},
		}
	}
	return nil
}

// Owes the recovery code notice of a recovery that started in networkId, where it is a Team, to its Owner. It never
// fails the entry's effects (guardSecurityNoticeInTx).
func oweSecurityRecoveryCodeNoticeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, recovery *configLogOwnerRecovery) {
	guardSecurityNoticeInTx(ctx, tx, SecurityNoticeRecoveryCode, func() string {
		if !securityNoticeTeamInTx(ctx, tx, networkId) {
			return ""
		}
		userIds, err := configMemberUserIdsInTx(ctx, tx, networkId, []server.Id{recovery.memberId})
		server.Raise(err)
		userId, ok := userIds[recovery.memberId]
		if !ok {
			return securityNoticeNoEmail
		}
		recipients := securityNoticeUserRecipientsInTx(ctx, tx, userId)
		if len(recipients) == 0 {
			return securityNoticeNoEmail
		}
		templateJson, err := json.Marshal(&recovery.notice)
		server.Raise(err)
		result := securityNoticeCoalesced
		for _, recipient := range recipients {
			if oweSecurityRecoveryCodeNoticeToInTx(ctx, tx, networkId, recovery, recipient, string(templateJson)) {
				result = securityNoticeQueued
			}
		}
		return result
	})
}

// The notice to one address: due at once, or, past the day's count, when the day of the oldest one it counts ends. One
// that waits so stands for this recovery too: its date is the earlier one, and it asks for a signature only where each
// of them needs one. Reports whether it owed a new one.
func oweSecurityRecoveryCodeNoticeToInTx(ctx context.Context, tx server.PgTx, networkId server.Id, recovery *configLogOwnerRecovery, recipient string, templateJson string) bool {
	now := server.NowUtc()
	count := 0
	var firstTime *time.Time
	server.Raise(tx.QueryRow(
		ctx,
		`
			SELECT COUNT(*), MIN(create_time)
			FROM account_message_outbox
			WHERE template_name = $1 AND network_id = $2 AND user_auth = $3 AND $4 < create_time
		`,
		SecurityRecoveryCodeTemplateName,
		networkId,
		recipient,
		now.Add(-securityRecoveryCodeDay),
	).Scan(&count, &firstTime))
	var deliverTime *time.Time
	if firstTime != nil && max(DefaultSecurityNoticeSettings().RecoveryCodeDayMaxCount, 1) <= count {
		var waitingMessageId *server.Id
		var waitingJson string
		rows, err := tx.Query(
			ctx,
			`
				SELECT
					message_id,
					template_json::text
				FROM account_message_outbox
				WHERE
					template_name = $1 AND
					network_id = $2 AND
					user_auth = $3 AND
					$4 < deliver_time AND
					attempt_count = 0 AND
					claim_id IS NULL AND
					sent_time IS NULL AND
					abandon_time IS NULL
				ORDER BY deliver_time, message_id
				LIMIT 1
				FOR UPDATE
			`,
			SecurityRecoveryCodeTemplateName,
			networkId,
			recipient,
			now,
		)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				var messageId server.Id
				server.Raise(rows.Scan(&messageId, &waitingJson))
				waitingMessageId = &messageId
			}
		})
		if waitingMessageId != nil {
			waiting := &SecurityRecoveryCodeNotice{}
			server.Raise(json.Unmarshal([]byte(waitingJson), waiting))
			if recovery.notice.ActivateTime.Before(waiting.ActivateTime) {
				waiting.ActivateTime = recovery.notice.ActivateTime
			}
			waiting.NeedsSignature = waiting.NeedsSignature && recovery.notice.NeedsSignature
			mergedJson, err := json.Marshal(waiting)
			server.Raise(err)
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE account_message_outbox SET template_json = $2 WHERE message_id = $1`,
				*waitingMessageId,
				string(mergedJson),
			))
			return false
		}
		later := firstTime.Add(securityRecoveryCodeDay)
		deliverTime = &later
	}
	return AddAccountMessageInTx(ctx, tx, &AccountMessageArgs{
		Key:          "recovery_code:" + networkId.String() + ":" + hex.EncodeToString(recovery.proposalId) + ":" + recipient,
		NetworkId:    &networkId,
		UserAuth:     recipient,
		TemplateName: SecurityRecoveryCodeTemplateName,
		TemplateJson: templateJson,
		DeliverTime:  deliverTime,
	})
}
