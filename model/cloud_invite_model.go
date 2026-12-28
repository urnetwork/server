// POST /sidecar/cloud-invite (QD-1539, QD-2030). The proof gate checks the current ClientKey and spends the
// proof's jti. In the key's transaction the bound client must still belong to this same member.
// The network's key administration routes stay separate.
//
// The key is untagged and makes a device of the caller's own. With an enclave_id it is the one for the network's indexer
// enclave in a person's own cloud account, which may hold the network's storage (owner decision 1628): it carries that
// enclave's two tags and no others, and is made only for the own live device of an Owner or Admin. An id that the broker of
// rented enclaves has any row for is refused, since those get theirs from enclave_invite_model.go alone. The network's
// log isn't asked: it may lie on the very disk that the enclave is to open again. The key lets nothing in by itself. What
// does is the admission in the log, or the opening of the disk, which a device signs.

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

// The VM's enrollment window, in whole seconds, and the enclave where the VM is the network's indexer enclave. The caller
// cannot supply key or owner fields.
type CloudInviteArgs struct {
	DurationSeconds int64      `json:"duration_seconds"`
	EnclaveId       *server.Id `json:"enclave_id,omitempty"`
}

// Accept exactly one duration_seconds and at most one enclave_id. Unknown names, duplicate fields, case variants and an
// id that isn't written the one way all fail.
func (self *CloudInviteArgs) UnmarshalJSON(data []byte) error {
	refused := errors.New("a cloud invite requires duration_seconds, and takes enclave_id for the network's indexer enclave alone")
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return refused
	}
	var args CloudInviteArgs
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		name, _ := token.(string)
		if err != nil || seen[name] {
			return refused
		}
		seen[name] = true
		switch name {
		case "duration_seconds":
			if err := decoder.Decode(&args.DurationSeconds); err != nil {
				return refused
			}
		case "enclave_id":
			var text string
			if err := decoder.Decode(&text); err != nil {
				return refused
			}
			id, err := server.ParseId(text)
			if err != nil || id.String() != text || id == (server.Id{}) {
				return refused
			}
			args.EnclaveId = &id
		default:
			return refused
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || args.DurationSeconds < 1 {
		return refused
	}
	*self = args
	return nil
}

// The only copy issued to the caller. Never stored in the stack, a log or a callback.
type CloudInviteResult struct {
	AuthKey string `json:"auth_key"`
}

// Creates one short-lived, single-use key without preapproval: untagged, or with the two tags of the enclave that args
// name. The API's proof gate precedes this call.
func CreateCloudInvite(args *CloudInviteArgs, clientSession *session.ClientSession) (*CloudInviteResult, error) {
	refused := fmt.Errorf("%d %s", http.StatusForbidden, "A bound sidecar of your own membership is required.")
	if args != nil && args.EnclaveId != nil {
		// the same for every cause, so a caller learns nothing about which enclaves there are
		refused = fmt.Errorf("%d %s", http.StatusForbidden, enclaveInviteRefusedMessage)
	}
	if ok, err := inviteSession(clientSession); err != nil {
		return nil, err
	} else if !ok {
		return nil, refused
	}
	settings := DefaultNetworkAuthKeySettings()
	if args == nil || args.DurationSeconds < int64(settings.MinLifetime/time.Second) ||
		int64(settings.CloudInviteMaxLifetime/time.Second) < args.DurationSeconds {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, "The cloud invite lifetime is outside the allowed range.")
	}
	create := &CreateAuthKeyArgs{DurationSeconds: args.DurationSeconds, MaxUses: 1}
	permits := func(access NetworkMemberAccess) bool {
		return AccessAndScopesPermit(access, clientSession.CredentialScopes(), RolePermissionOwnDevices)
	}
	if args.EnclaveId != nil {
		if !server.SidecarMg1Linked() || !server.SidecarMgC3Linked() {
			return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, authKeysUnavailableMessage)
		}
		// a role that reaches owned tags alone would have the log asked who owns them
		if !mayInviteEnclave(clientSession) {
			return nil, refused
		}
		create.Tags, permits = enclaveInviteTags(*args.EnclaveId), enclaveInviteAccess(clientSession)
	}
	key, err := createAuthKeyCheckedAt(create, clientSession, settings, authKeyNow(), func(ctx context.Context, tx server.PgTx, _ server.Id) bool {
		if _, ok := cloudInviteCallerInTx(ctx, tx, clientSession, permits); !ok {
			return false
		}
		return args.EnclaveId == nil || !enclaveRentedInTx(ctx, tx, *args.EnclaveId)
	})
	if err != nil {
		if args.EnclaveId != nil && clientSession.Ctx.Err() == nil {
			// a role that ended meanwhile reads like every other refusal
			return nil, refused
		}
		return nil, err
	}
	if key == nil || key.Error != nil || key.AuthKey == "" {
		return nil, refused
	}
	return &CloudInviteResult{AuthKey: key.AuthKey}, nil
}

// Whether the broker of rented enclaves has a row for enclaveId, of any network, incarnation or state.
func enclaveRentedInTx(ctx context.Context, tx server.PgTx, enclaveId server.Id) (rented bool) {
	rows, err := tx.Query(ctx, "SELECT 1 FROM compute_enclave WHERE enclave_id = $1 LIMIT 1", enclaveId)
	server.WithPgResult(rows, err, func() { rented = rows.Next() })
	return
}

// Whether the session is a device's own, in a network with sidecars, as every invite needs. An error is a call that ended.
func inviteSession(clientSession *session.ClientSession) (bool, error) {
	if clientSession == nil || clientSession.Ctx == nil || clientSession.ByJwt == nil ||
		clientSession.UnsignedIdentity || clientSession.ApiKeyAuthenticated || clientSession.AdminCommand != nil || clientSession.OauthClient != nil {
		return false, nil
	}
	if err := clientSession.Ctx.Err(); err != nil {
		return false, err
	}
	caller := clientSession.ByJwt
	return caller.ClientId != nil && caller.DeviceId != nil && caller.UserId != (server.Id{}) && caller.NetworkId != (server.Id{}) &&
		*caller.ClientId != (server.Id{}) && *caller.DeviceId != (server.Id{}) && !caller.GuestMode && !caller.LagGuest && caller.ApiKeyId == nil &&
		caller.StrictExp && caller.AdminRefused && !caller.EgressWindow &&
		SidecarPreviewAllowed(caller.NetworkId), nil
}

// Lock the same principal, active client, owner and identity that the credential names until the key is written, and
// return the sidecar it is bound to. permits judges a Team member's access. A personal network's owner needs none.
// An enrollment key alone may suffice for a first bind. It never suffices for this operation.
// An app's sidecar is a child of its device's client, so a direct child of a live device may call too, where its token
// names that device as its root and the child is itself the bound sidecar. Any other child is refused: a window, a
// forwarding client and a child of a child.
func cloudInviteCallerInTx(ctx context.Context, tx server.PgTx, clientSession *session.ClientSession, permits func(NetworkMemberAccess) bool) (sidecarId server.Id, bound bool) {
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
			return server.Id{}, false
		}
	} else {
		if !server.SidecarMg6Linked() {
			return server.Id{}, false
		}
		memberId = *caller.MemberId
		var access NetworkMemberAccess
		var live bool
		rows, err := tx.Query(ctx, `
			SELECT role, rights FROM network_member
			WHERE network_id = $1 AND member_id = $2 AND user_id = $3 AND NOT pending
			FOR SHARE
		`, caller.NetworkId, memberId, caller.UserId)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&access.Role, &access.Rights))
				live = true
			}
		})
		if !live || !permits(access) {
			return server.Id{}, false
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT i.sidecar_id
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
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			server.Raise(rows.Scan(&sidecarId))
			bound = true
		}
	})
	return sidecarId, bound && !readClientMarksInTx(ctx, tx, caller.NetworkId, *caller.ClientId).forwardOnly
}
