package model

// What POST /sidecar/wake reads and writes (§6.4's Bound, §6.16; D-TRUST-10, PROTO-M8-02): the verified state's
// rows of the caller's sidecar and the one it summons, which say both are admitted devices of one member, or, where a
// device of the network holds its log and api no admission, the members their clients sign in as; the summoned
// sidecar's current client, its newest binding generation, which the content-free core hint goes to; and
// {wake_<sidecarId>}, the hourly limit (§2.8's api-6), SET NX with a ttl of the interval, so one device of a member
// is summoned at most once an interval whoever asks.

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// {wake_<sidecarId>}.
func sidecarWakeKey(sidecarId server.Id) string {
	return "{wake_" + sidecarId.String() + "}"
}

// Takes the summoned sidecar's wake for the next ttl. wait is zero when it was taken; when a wake of it was taken in the
// last ttl it is how long until the next may be, which the caller's 429 carries.
func TakeSidecarWake(ctx context.Context, sidecarId server.Id, ttl time.Duration) (wait time.Duration, returnErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			if err, ok := recovered.(error); ok {
				returnErr = err
			} else {
				returnErr = fmt.Errorf("sidecar wake: %v", recovered)
			}
		}
	}()
	server.Redis(ctx, func(client server.RedisClient) {
		wait, returnErr = takeSidecarWake(ctx, client, sidecarWakeKey(sidecarId), ttl)
	})
	return
}

func takeSidecarWake(ctx context.Context, client server.RedisClient, key string, ttl time.Duration) (time.Duration, error) {
	for {
		taken, err := client.SetNX(ctx, key, "1", ttl).Result()
		if err != nil || taken {
			return 0, err
		}
		left, err := client.PTTL(ctx, key).Result()
		if err != nil {
			return 0, err
		}
		if left == -1 {
			// a key with no end, which no write here leaves
			return ttl, nil
		}
		if 0 < left {
			return left, nil
		}
		// it ended between the two commands, so the wake is there to take
	}
}

// The member each lasting, untagged sidecar of sidecarIds signs in for, by its newest binding's client: the membership
// in a team, the owner's user in a personal network. One that is no active client of networkId, or a tagged or ephemeral
// one's, is absent. What says two devices are one member's where a device of the network holds its log (§7.9).
func GetSidecarClientMembers(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (members map[server.Id]server.Id, returnErr error) {
	members = map[server.Id]server.Id{}
	if !server.SidecarMg0Linked() || !server.SidecarMg1Linked() {
		return members, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						sidecar_identity.sidecar_id,
						COALESCE(holder.member_id, holder.owner_user_id)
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
					WHERE
						sidecar_identity.sidecar_id = ANY($1) AND
						sidecar_identity.network_id = $2 AND
						sidecar_identity.status = $3 AND
						network_client.active AND
						NOT holder.tagged AND
						NOT holder.ephemeral AND
						COALESCE(holder.member_id, holder.owner_user_id) IS NOT NULL
				`,
				sidecarIds,
				networkId,
				SidecarIdentityStatusActive,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var sidecarId, memberId server.Id
					server.Raise(result.Scan(&sidecarId, &memberId))
					members[sidecarId] = memberId
				}
			})
		})
	}); r != nil {
		return nil, fmt.Errorf("the members of a network's sidecars: %v", r)
	}
	return members, nil
}

// The client of sidecarId's newest binding generation, while its identity in networkId is active: where a hint to the
// sidecar goes. False for a sidecar api holds no active identity or binding of in networkId.
func GetSidecarCurrentClientId(ctx context.Context, networkId server.Id, sidecarId server.Id) (clientId server.Id, found bool) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT sidecar_identity_binding.client_id
				FROM sidecar_identity_binding
				INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
				WHERE
					sidecar_identity_binding.sidecar_id = $1 AND
					sidecar_identity.network_id = $2 AND
					sidecar_identity.status = $3
				ORDER BY sidecar_identity_binding.generation DESC
				LIMIT 1
			`,
			sidecarId,
			networkId,
			SidecarIdentityStatusActive,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&clientId))
				found = true
			}
		})
	})
	return
}

// The verified state's rows of sidecarIds in networkId, as this instance's verifier holds them, each a copy: a
// sidecar the state holds no row of is absent. A network whose log has no base yet holds none.
func (self *ConfigLogSequencer) SidecarRows(ctx context.Context, networkId server.Id, sidecarIds []sidecar.Id) (map[sidecar.Id]*bridge.SidecarRow, error) {
	state, err := self.CaughtUpState(ctx, networkId)
	if err != nil {
		return nil, err
	}
	rows := map[sidecar.Id]*bridge.SidecarRow{}
	if state == nil {
		return rows, nil
	}
	for _, sidecarId := range sidecarIds {
		if row := state.SidecarRow(sidecarId); row != nil {
			rows[sidecarId] = proto.Clone(row).(*bridge.SidecarRow)
		}
	}
	return rows, nil
}
