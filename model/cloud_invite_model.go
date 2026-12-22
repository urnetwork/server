// POST /sidecar/cloud-invite (QD-1539, QD-2030). The proof gate checks the current ClientKey and spends the
// proof's jti. In the key's transaction the bound client must still belong to this same member.
// The network's key administration routes and the authority for tagged indexer enclaves stay separate.

package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The VM's enrollment window, in whole seconds. The caller cannot supply key or owner fields.
type CloudInviteArgs struct {
	DurationSeconds int64 `json:"duration_seconds"`
}

// Accept exactly one duration_seconds. Unknown names, duplicate fields and case variants all fail.
func (self *CloudInviteArgs) UnmarshalJSON(data []byte) error {
	refused := errors.New("a cloud invite requires duration_seconds alone")
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return refused
	}
	if key, err := decoder.Token(); err != nil || key != "duration_seconds" {
		return refused
	}
	var seconds int64
	if err := decoder.Decode(&seconds); err != nil || seconds < 1 || decoder.More() {
		return refused
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return refused
	}
	self.DurationSeconds = seconds
	return nil
}

// The only copy issued to the caller. Never stored in the stack, a log or a callback.
type CloudInviteResult struct {
	AuthKey string `json:"auth_key"`
}

// Creates one short-lived, untagged, single-use key without preapproval. The API's proof gate precedes this call.
func CreateCloudInvite(args *CloudInviteArgs, clientSession *session.ClientSession) (*CloudInviteResult, error) {
	refused := fmt.Errorf("%d %s", http.StatusForbidden, "A bound sidecar of your own membership is required.")
	if clientSession == nil || clientSession.Ctx == nil || clientSession.ByJwt == nil ||
		clientSession.UnsignedIdentity || clientSession.ApiKeyAuthenticated || clientSession.AdminCommand != nil || clientSession.OauthClient != nil {
		return nil, refused
	}
	if err := clientSession.Ctx.Err(); err != nil {
		return nil, err
	}
	caller := clientSession.ByJwt
	if caller.ClientId == nil || caller.DeviceId == nil || caller.UserId == (server.Id{}) || caller.NetworkId == (server.Id{}) ||
		*caller.ClientId == (server.Id{}) || *caller.DeviceId == (server.Id{}) || caller.GuestMode || caller.LagGuest || caller.ApiKeyId != nil ||
		!caller.StrictExp || !caller.AdminRefused || caller.EgressWindow ||
		!SidecarPreviewAllowed(caller.NetworkId) {
		return nil, refused
	}
	settings := DefaultNetworkAuthKeySettings()
	if args == nil || args.DurationSeconds < int64(settings.MinLifetime/time.Second) ||
		int64(settings.CloudInviteMaxLifetime/time.Second) < args.DurationSeconds {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, "The cloud invite lifetime is outside the allowed range.")
	}
	create := &CreateAuthKeyArgs{DurationSeconds: args.DurationSeconds, MaxUses: 1}
	key, err := createAuthKeyCheckedAt(create, clientSession, settings, authKeyNow(), cloudInviteCallerInTx)
	if err != nil {
		return nil, err
	}
	if key == nil || key.Error != nil || key.AuthKey == "" {
		return nil, refused
	}
	return &CloudInviteResult{AuthKey: key.AuthKey}, nil
}

// Lock the same principal, active client, owner and identity that the credential names until the key is written.
// An enrollment key alone may suffice for a first bind. It never suffices for this operation.
// An app's sidecar is a child of its device's client, so a direct child of a live device may call too, where its token
// names that device as its root and the child is itself the bound sidecar. Any other child is refused: a window, a
// forwarding client and a child of a child.
func cloudInviteCallerInTx(ctx context.Context, tx server.PgTx, clientSession *session.ClientSession) bool {
	caller := clientSession.ByJwt
	memberId := caller.UserId
	if caller.MemberId == nil {
		var owner bool
		query := "SELECT 1 FROM network WHERE network_id = $1 AND admin_user_id = $2"
		if server.SidecarMg6Linked() {
			query += " AND NOT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)"
		}
		rows, err := tx.Query(ctx, query+" FOR SHARE", caller.NetworkId, caller.UserId)
		server.WithPgResult(rows, err, func() { owner = rows.Next() })
		if !owner {
			return false
		}
	} else {
		if !server.SidecarMg6Linked() {
			return false
		}
		memberId = *caller.MemberId
		var role string
		rows, err := tx.Query(ctx, `
			SELECT role FROM network_member
			WHERE network_id = $1 AND member_id = $2 AND user_id = $3 AND NOT pending
			FOR SHARE
		`, caller.NetworkId, memberId, caller.UserId)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&role))
			}
		})
		if !RoleAndScopesPermit(NetworkMemberRole(role), clientSession.CredentialScopes(), RolePermissionOwnDevices) {
			return false
		}
	}
	var bound bool
	rows, err := tx.Query(ctx, `
		SELECT 1
		FROM network_client c
		JOIN network_client_owner o ON o.client_id = c.client_id
		JOIN sidecar_identity_binding b ON b.client_id = c.client_id
		JOIN sidecar_identity i ON i.sidecar_id = b.sidecar_id AND i.network_id = c.network_id
		WHERE c.network_id = $1 AND c.client_id = $2 AND c.device_id = $3
			AND c.active AND (
				(c.source_client_id IS NULL AND ($8::uuid IS NULL OR $8 = c.client_id)) OR
				(c.source_client_id = $8 AND EXISTS (
					SELECT 1 FROM network_client device
					WHERE device.client_id = c.source_client_id AND device.network_id = c.network_id
						AND device.active AND device.source_client_id IS NULL
				))
			)
			AND o.owner_user_id = $4 AND (o.member_id = $5 OR ($6 AND o.member_id IS NULL))
			AND o.sponsor_user_id IS NULL AND NOT o.tagged AND NOT o.ephemeral AND o.admin_refused AND o.strict_exp
			AND i.status = $7 AND NOT EXISTS (
				SELECT 1 FROM sidecar_identity_binding later
				WHERE later.sidecar_id = b.sidecar_id AND later.generation > b.generation
			)
		FOR SHARE OF c, o, i
	`, caller.NetworkId, *caller.ClientId, *caller.DeviceId, caller.UserId, memberId, caller.MemberId == nil, SidecarIdentityStatusActive, caller.RootClientId)
	server.WithPgResult(rows, err, func() { bound = rows.Next() })
	return bound && !readClientMarksInTx(ctx, tx, caller.NetworkId, *caller.ClientId).forwardOnly
}
