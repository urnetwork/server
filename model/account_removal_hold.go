// The Team's hold covers only its own records that existed at placement
// (QD-2034). It neither delays access revocation nor exposes the person's
// other sign-ins. The copied columns never include credentials or verifiers.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// The membership and Team IdP identity have no creation timestamp and
// their values can change. Read them from the placement snapshot only.
func copyPlacementTeamInTx(ctx context.Context, tx server.PgTx, hold *LegalHold, part *int, settings *AbuseHoldCopySettings) error {
	if GetNetworkTeamInTx(ctx, tx, hold.NetworkId) == nil {
		return nil
	}
	member := HoldCopyPartHeader{
		Kind:    HoldCopyPartKindRows,
		Table:   "network_member",
		Columns: []string{"member_id", "network_id", "user_id", "email", "role", "pending", "reauth_deadline"},
	}
	if err := copyHeldSnapshotRowsInTx(ctx, tx, hold, part, settings, member, `
		SELECT json_build_array(member_id::text, network_id::text, user_id::text, email::text, role::text,
			pending::text, reauth_deadline::text)::text
		FROM network_member WHERE network_id = $1 ORDER BY member_id
	`, hold.NetworkId); err != nil {
		return err
	}
	identity := HoldCopyPartHeader{
		Kind:    HoldCopyPartKindRows,
		Table:   "network_idp_identity",
		Columns: []string{"idp_id", "sub", "user_id"},
	}
	return copyHeldSnapshotRowsInTx(ctx, tx, hold, part, settings, identity, `
		SELECT json_build_array(i.idp_id::text, i.sub::text, i.user_id::text)::text
		FROM network_idp_identity i JOIN network_idp p ON p.idp_id = i.idp_id
		WHERE p.network_id = $1 ORDER BY i.idp_id, i.sub
	`, hold.NetworkId)
}

// Hold part zero through the revocation, as for network deletion. Only
// the credential rows this membership is about to lose need a copy.
func copyHeldMemberKeysInTx(ctx context.Context, tx server.PgTx, member *NetworkMember, now time.Time) {
	if !server.SidecarMg5Linked() {
		return
	}
	var holds []*LegalHold
	result, err := tx.Query(ctx, `
		SELECT `+legalHoldColumns+` FROM abuse_legal_hold
		WHERE network_id = $1 AND part = 0 AND place_time IS NOT NULL
			AND (expire_time IS NULL OR $2 < expire_time)
		ORDER BY case_id FOR UPDATE
	`, member.NetworkId, now)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			holds = append(holds, scanLegalHold(result))
		}
	})
	for _, hold := range holds {
		var part int
		server.Raise(tx.QueryRow(ctx, `
			SELECT MAX(part) FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2
		`, hold.NetworkId, hold.CaseId).Scan(&part))
		copyMemberCredentialMetadataInTx(ctx, tx, hold, member, &part, DefaultAbuseHoldCopySettings())
	}
}

// Copy only immutable issuance metadata. The Team must already have
// existed at placement, since a conversion assigns the legacy API keys
// to its first Owner. An auth code and its roles are issued in the same
// transaction. A role with no such proof of age is left out.
func copyMemberCredentialMetadataInTx(ctx context.Context, tx server.PgTx, hold *LegalHold, member *NetworkMember, part *int, settings *AbuseHoldCopySettings) {
	var memberAtPlacement bool
	server.Raise(tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM network_admin_event
			WHERE network_id = $1 AND action = $2 AND target_id = $3 AND result = $4 AND event_time <= $5)
	`, hold.NetworkId, AdminEventActionMemberAdd, member.MemberId, AdminEventResultOk, hold.PlaceTime).Scan(&memberAtPlacement))
	if !memberAtPlacement {
		return
	}
	copyRows := func(table string, columns []string, query string) {
		header := HoldCopyPartHeader{Kind: HoldCopyPartKindDeletion, Table: table, Columns: columns}
		server.Raise(copyHeldSnapshotRowsInTx(ctx, tx, hold, part, settings, header, query, hold.NetworkId, member.UserId, hold.PlaceTime))
	}
	copyRows("network_auth_key", []string{"auth_key_id", "network_id", "creator_user_id", "create_time", "expire_time", "max_uses", "ephemeral", "pre_approved"}, `
		SELECT json_build_array(auth_key_id::text, network_id::text, creator_user_id::text,
			create_time::text, expire_time::text, max_uses::text, ephemeral::text, pre_approved::text)::text
		FROM network_auth_key
		WHERE network_id = $1 AND creator_user_id = $2 AND create_time <= $3
		ORDER BY auth_key_id
	`)
	copyRows("account_api_key", []string{"api_key_id", "network_id", "creator_user_id", "create_time", "expire_time", "scopes"}, `
		SELECT json_build_array(api_key_id::text, network_id::text, creator_user_id::text,
			create_time::text, expire_time::text, scopes::text)::text
		FROM account_api_key
		WHERE network_id = $1 AND creator_user_id = $2 AND create_time <= $3
		ORDER BY api_key_id
	`)
	const codes = `
		FROM auth_code c JOIN account_api_key k ON c.api_key_id = k.api_key_id
	`
	const issued = `
		WHERE k.network_id = $1 AND c.network_id = $1 AND k.creator_user_id = $2 AND c.user_id = $2
			AND k.create_time <= $3 AND c.create_time <= $3
	`
	copyRows("auth_code", []string{"auth_code_id", "network_id", "user_id", "api_key_id", "create_time", "end_time", "uses"}, `
		SELECT json_build_array(c.auth_code_id::text, c.network_id::text, c.user_id::text,
			c.api_key_id::text, c.create_time::text, c.end_time::text, c.uses::text)::text
	`+codes+issued+` ORDER BY c.auth_code_id`)
	copyRows("auth_code_role", []string{"auth_code_id", "role"}, `
		SELECT json_build_array(r.auth_code_id::text, r.role::text)::text
	`+codes+` JOIN auth_code_role r ON r.auth_code_id = c.auth_code_id AND r.xmin = c.xmin
	`+issued+` ORDER BY r.auth_code_id, r.role`)
}
