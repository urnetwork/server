package model

// The devices api holds bound under a network's members (DESIGN §5.6; START-2): what a core answer names to a member's
// device, which checks each against the log it follows and asks its person about one that log does not admit, and whom
// a new device's binding prompts to look. api's own tables say so, for a network whose log is on a device of its own
// too, and neither use is authority: the person compares the device's safety number before anything is signed.
//
// A person's lasting device is one `ur login` enrolled with an auth key or an app minted as its own client's child. A
// tagged client is the network's, an ephemeral one ends by itself, and a browser's sidecar, which its sign-in mints
// with neither, is let in under terms of its own (identity_browser_admission.go): none of them is listed. A browser that is in
// the network lets devices in as any other does, though, and may be all that a person has, so it is prompted too (Prompted;
// owner decision 1476).

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server"
)

// What the listing of bound devices is held to.
type SidecarMemberDevicesSettings struct {
	// The most devices one core answer names: 16, far above what one person sets up at once.
	ListedDeviceCount int
	// The most devices one listing reads, newest first, before those the log admits are left out: 256.
	ReadDeviceCount int
	// How long after its first binding a device is named: 30 days. One that waited longer is let in by its id
	// (`ur approve device`) or signs in again.
	BoundAge time.Duration
	// The bound of the whole listing, the log's state included: 2 s, so a slow store costs a core answer its list
	// alone, and a binding its prompt alone.
	ListTimeout time.Duration
}

// The defaults, a fresh value each call.
func DefaultSidecarMemberDevicesSettings() *SidecarMemberDevicesSettings {
	return &SidecarMemberDevicesSettings{
		ListedDeviceCount: 16,
		ReadDeviceCount:   256,
		BoundAge:          30 * 24 * time.Hour,
		ListTimeout:       2 * time.Second,
	}
}

// One bound device.
type SidecarMemberDevice struct {
	SidecarId server.Id
	// Its member as the log names one: the membership in a team, the owner's user in a personal network.
	MemberId server.Id
	// The client of its newest binding.
	ClientId server.Id
	// The invite its member accepted and it sent its join for (network_invite_join_model.go), nil for none.
	InviteId *server.Id
	// A browser's, which Prompted alone lists.
	Browser bool
}

// Whose devices a listing reads.
type SidecarMemberDevicesOf struct {
	MemberId server.Id
	// Every member's beside MemberId's own.
	EveryMember bool
	// A team's Owners' and Admins' beside MemberId's own.
	Admins bool
	// Those that ask to join by an invite, beside MemberId's own: any, or one that MemberId made.
	Invited      bool
	InvitedByOwn bool
	// The devices of the member whose invite this sidecar asks to join by, beside MemberId's own; nil for none.
	InviterOf *server.Id
	// Whom a new device prompts: a browser too, and one that was bound longer than BoundAge ago.
	Prompted bool
}

// The newest lasting, untagged devices bound in networkId for the members of names, at most ReadDeviceCount, newest
// first: those bound within BoundAge and no browser's, or with of.Prompted browsers' and older ones too. Each sign-in of a
// browser is a device, so with of.Prompted the browsers come last, and MemberId's own devices before the others', or a few
// people's sign-ins would leave out the phone that somebody looks at. None in a binary that does not link MG1.
func GetSidecarMemberDevices(ctx context.Context, settings *SidecarMemberDevicesSettings, networkId server.Id, of *SidecarMemberDevicesOf, now time.Time) (devices []*SidecarMemberDevice, returnErr error) {
	if !server.SidecarMg0Linked() || !server.SidecarMg1Linked() {
		return nil, nil
	}
	args := []any{networkId, SidecarIdentityStatusActive, now.Add(-settings.BoundAge), of.EveryMember, of.MemberId, settings.ReadDeviceCount, of.Prompted}
	admins := "false"
	if of.Admins && server.SidecarMg6Linked() {
		admins = `EXISTS (
			SELECT 1 FROM network_member
			WHERE network_member.member_id = holder.member_id AND network_member.network_id = $1 AND
				NOT network_member.pending AND network_member.role IN ($8, $9)
		)`
		args = append(args, string(NetworkMemberRoleOwner), string(NetworkMemberRoleAdmin))
	}
	inviteId, invited, invitedJoin := "NULL::uuid", "false", ""
	if server.SidecarMg6Linked() {
		// a join says itself which invite it is for, so only one that the device's own member accepted counts
		join := func(sidecarId string, memberId string) string {
			return `
				SELECT network_invite.invite_id, network_invite.inviter_member_id
				FROM network_invite_join
				INNER JOIN network_invite ON
					network_invite.invite_id = network_invite_join.invite_id AND
					network_invite.network_id = network_invite_join.network_id AND
					network_invite.accept_member_id = ` + memberId + `
				WHERE network_invite_join.sidecar_id = ` + sidecarId + ` AND network_invite_join.network_id = $1
			`
		}
		inviteId = "invite_join.invite_id"
		invitedJoin = `LEFT JOIN LATERAL (` + join("sidecar_identity.sidecar_id", "holder.member_id") + `) invite_join ON true`
		switch {
		case of.Invited:
			invited = "invite_join.invite_id IS NOT NULL"
		case of.InvitedByOwn:
			invited = "invite_join.inviter_member_id = $5"
		case of.InviterOf != nil:
			args = append(args, *of.InviterOf)
			invited = `holder.member_id IN (SELECT inviter_member_id FROM (` +
				join(fmt.Sprintf("$%d", len(args)), "network_invite_join.member_id") + `) asked)`
		}
	}
	// what a browser's sign-in mints has neither
	const enrolled = "(holder.auth_key_id IS NOT NULL OR network_client.source_client_id IS NOT NULL)"
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						sidecar_identity.sidecar_id,
						COALESCE(holder.member_id, holder.owner_user_id),
						binding.client_id,
						`+inviteId+`,
						NOT `+enrolled+`
					FROM sidecar_identity
					INNER JOIN LATERAL (
						SELECT client_id FROM sidecar_identity_binding
						WHERE sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
						ORDER BY generation DESC
						LIMIT 1
					) binding ON true
					INNER JOIN network_client ON
						network_client.client_id = binding.client_id AND
						network_client.network_id = sidecar_identity.network_id
					INNER JOIN network_client_owner holder ON holder.client_id = binding.client_id
					`+invitedJoin+`
					WHERE
						sidecar_identity.network_id = $1 AND
						sidecar_identity.status = $2 AND
						($7 OR (`+enrolled+` AND sidecar_identity.create_time >= $3)) AND
						network_client.active AND
						NOT holder.tagged AND
						NOT holder.ephemeral AND
						COALESCE(holder.member_id, holder.owner_user_id) IS NOT NULL AND
						($4 OR COALESCE(holder.member_id, holder.owner_user_id) = $5 OR `+admins+` OR `+invited+`)
					ORDER BY
						($7 AND `+enrolled+`) DESC,
						($7 AND COALESCE(holder.member_id, holder.owner_user_id) = $5) DESC,
						sidecar_identity.create_time DESC,
						sidecar_identity.sidecar_id
					LIMIT $6
				`,
				args...,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					device := &SidecarMemberDevice{}
					server.Raise(result.Scan(&device.SidecarId, &device.MemberId, &device.ClientId, &device.InviteId, &device.Browser))
					devices = append(devices, device)
				}
			})
		})
	}); r != nil {
		return nil, fmt.Errorf("the network's bound devices: %v", r)
	}
	return devices, nil
}
