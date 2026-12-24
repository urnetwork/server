package model

// The devices GET /sidecar/waiting lists (decision 1232): a member's own devices that enrolled in the network and that
// its log does not name yet. The database says whose device each is, by the owner row its client got at its mint. The
// log's verified state says which are in or were taken out, and the controller drops those.

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// One of a member's bound devices.
type MemberSidecar struct {
	SidecarId server.Id
	// What the device calls itself, or what its person renamed it to. Nil for one with no name.
	DeviceName *string
	// when the device's identity was first bound
	CreateTime time.Time
}

// The active devices of member in member.NetworkId, newest first, without callerClientId's own: each with an active
// identity whose newest binding's client is active and has an owner row of this member's. A tagged device is nobody's
// and an ephemeral one is admitted for its session alone, so neither is here.
func GetMemberSidecars(ctx context.Context, member *NetworkSignIn, callerClientId server.Id) []*MemberSidecar {
	// in a personal network the owner's user id is the member id, and a client from before that has none
	memberId := member.UserId
	personal := member.MemberId == nil
	if !personal {
		memberId = *member.MemberId
	}
	devices := []*MemberSidecar{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT
					sidecar_identity.sidecar_id,
					COALESCE(NULLIF(device.device_name, ''), NULLIF(network_client.description, '')),
					sidecar_identity.create_time
				FROM sidecar_identity
				INNER JOIN LATERAL (
					SELECT client_id
					FROM sidecar_identity_binding
					WHERE sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
					ORDER BY generation DESC
					LIMIT 1
				) binding ON true
				INNER JOIN network_client ON
					network_client.client_id = binding.client_id AND
					network_client.network_id = sidecar_identity.network_id AND
					network_client.active
				INNER JOIN network_client_owner ON network_client_owner.client_id = network_client.client_id
				LEFT JOIN device ON
					device.device_id = network_client.device_id AND
					device.network_id = sidecar_identity.network_id
				WHERE
					sidecar_identity.network_id = $1 AND
					sidecar_identity.status = $2 AND
					network_client.client_id <> $3 AND
					network_client_owner.owner_user_id = $4 AND
					(network_client_owner.member_id = $5 OR ($6 AND network_client_owner.member_id IS NULL)) AND
					NOT network_client_owner.tagged AND
					NOT network_client_owner.ephemeral
				ORDER BY sidecar_identity.create_time DESC, sidecar_identity.sidecar_id
			`,
			member.NetworkId,
			SidecarIdentityStatusActive,
			callerClientId,
			member.UserId,
			memberId,
			personal,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				device := &MemberSidecar{}
				server.Raise(result.Scan(&device.SidecarId, &device.DeviceName, &device.CreateTime))
				devices = append(devices, device)
			}
		})
	})
	return devices
}
