// POST /sidecar/enclave-invite: the one enrollment key of an incarnation of the network's indexer enclave, for the
// Owner's or Admin's device that started it (DESIGN-COMPUTE §11.10). The key carries the enclave's two tags, so it is
// made only where two others already vouch for the incarnation:
//
//   - The broker, by the incarnation's row in compute_enclave, which it writes only once it verified the person's approval,
//     or, for the start its keeper makes alone, the approval of the enclave's first incarnation. The row is claimed in the
//     key's transaction (computeservice.ClaimIndexerInvite), so an incarnation has at most one key, also when two calls race.
//   - The network's log, by a standing admission of the enclave as an indexer. The approval doesn't show the broker which
//     role it was given for; the log's admission does, and the log takes it only from an Owner's or Admin's own device. It
//     doesn't say for which incarnation it is, but an earlier one's sidecar has bound itself here already, so only one that
//     hasn't counts. For a keeper's start the caller must have signed it alone, and no other incarnation may be left.
//
// Whether the caller is the keeper that the network chose, no server can tell: its settings are sealed. The Owners and
// Admins are told of each such start (compute_indexer_notice_model.go).
//
// Every refusal but a malformed body is the same 403, so a caller learns nothing about which enclaves there are.
// An enclave in a person's own cloud account has no row here and gets its key from POST /sidecar/cloud-invite, which refuses
// every enclave that has one. The network's key administration is not widened by either.

package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/session"
)

const (
	enclaveInviteRefusedMessage     = "This device cannot invite that enclave."
	enclaveInviteUnavailableMessage = "The network's log cannot be read now."
)

// The enrollment window in whole seconds, and the incarnation that enrolls.
type EnclaveInviteArgs struct {
	DurationSeconds int64
	EnclaveId       server.Id
	Incarnation     uint64
}

// Accept exactly the three fields, in any order. Unknown names, duplicate fields and case variants all fail.
func (self *EnclaveInviteArgs) UnmarshalJSON(data []byte) error {
	refused := errors.New("an enclave invite requires duration_seconds, enclave_id and incarnation alone")
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return refused
	}
	var args EnclaveInviteArgs
	var incarnation int64
	var enclaveId string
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
			err = decoder.Decode(&args.DurationSeconds)
		case "enclave_id":
			err = decoder.Decode(&enclaveId)
		case "incarnation":
			err = decoder.Decode(&incarnation)
		default:
			return refused
		}
		if err != nil {
			return refused
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return refused
	}
	id, err := server.ParseId(enclaveId)
	if err != nil || id.String() != enclaveId || id == (server.Id{}) || args.DurationSeconds < 1 || incarnation < 1 {
		return refused
	}
	args.EnclaveId, args.Incarnation = id, uint64(incarnation)
	*self = args
	return nil
}

// The only copy issued to the caller. Never stored, logged or listed.
type EnclaveInviteResult struct {
	AuthKey string `json:"auth_key"`
}

// Creates the incarnation's one short-lived, single-use key without preapproval. The API's proof gate precedes this call.
func CreateEnclaveInvite(args *EnclaveInviteArgs, clientSession *session.ClientSession) (*EnclaveInviteResult, error) {
	refused := fmt.Errorf("%d %s", http.StatusForbidden, enclaveInviteRefusedMessage)
	if ok, err := inviteSession(clientSession); err != nil {
		return nil, err
	} else if !ok {
		return nil, refused
	}
	settings := DefaultNetworkAuthKeySettings()
	if args == nil || args.DurationSeconds < int64(settings.MinLifetime/time.Second) ||
		int64(settings.CloudInviteMaxLifetime/time.Second) < args.DurationSeconds {
		return nil, fmt.Errorf("%d %s", http.StatusBadRequest, "The enclave invite lifetime is outside the allowed range.")
	}
	if !server.SidecarMg1Linked() || !server.SidecarMgC3Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, authKeysUnavailableMessage)
	}
	// before the log is read, so that nobody else learns whether it can be
	ctx := clientSession.Ctx
	caller := clientSession.ByJwt
	if !mayInviteEnclave(clientSession) {
		return nil, refused
	}
	now := authKeyNow()
	state, err := authKeyTagOwnerState(ctx, caller.NetworkId)
	if err != nil {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, enclaveInviteUnavailableMessage)
	}
	if state == nil {
		return nil, refused
	}
	enclaveId := sidecar.Id(args.EnclaveId)
	incarnations, err := state.IndexerIncarnations(enclaveId, now.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, enclaveInviteUnavailableMessage)
	}
	allow := func(ctx context.Context, tx server.PgTx, authKeyId server.Id) bool {
		sponsorId, ok := cloudInviteCallerInTx(ctx, tx, clientSession, enclaveInviteAccess(clientSession))
		if !ok || !state.SidecarStanding(sidecar.Id(sponsorId), now.UnixMilli()) {
			return false
		}
		endedIds, claimed, err := computeservice.ClaimIndexerInvite(operator.GlobalEnv(), ctx, core.DbTxOf(tx), nil, nil, &computeservice.IndexerInvite{
			Ref:              computeservice.EnclaveIncarnation{NetworkId: sidecar.Id(caller.NetworkId), EnclaveId: enclaveId, Incarnation: args.Incarnation},
			SponsorSidecarId: sidecar.Id(sponsorId),
			AuthKeyId:        sidecar.Id(authKeyId),
			Admitted: func(keeperStart bool) bool {
				return enclaveInviteAdmittedInTx(ctx, tx, incarnations, keeperStart, sidecar.Id(sponsorId))
			},
		})
		server.Raise(err)
		if !claimed {
			return false
		}
		if 0 < len(endedIds) {
			// an unused key of an earlier incarnation would let another room enroll as this enclave
			endNetworkAuthKeysInTx(tx, clientSession, "auth_key_id = ANY($1) AND network_id = $2 AND use_count < max_uses AND $3 < expire_time",
				endedIds, caller.NetworkId, now)
		}
		return true
	}
	create := &CreateAuthKeyArgs{DurationSeconds: args.DurationSeconds, MaxUses: 1, Tags: enclaveInviteTags(args.EnclaveId)}
	key, err := createAuthKeyCheckedAt(create, clientSession, settings, now, allow)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		// a role that ended meanwhile reads like every other refusal
		return nil, refused
	}
	if key == nil || key.Error != nil || key.AuthKey == "" {
		return nil, refused
	}
	return &EnclaveInviteResult{AuthKey: key.AuthKey}, nil
}

// The two tags that an indexer enclave's key carries, and no other key of these two routes: every enclave's, and its own.
func enclaveInviteTags(enclaveId server.Id) []string {
	enclaveTagId, enclaveIdTagId := sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(sidecar.Id(enclaveId))
	return []string{fmt.Sprintf("%x", enclaveTagId.Bytes()), fmt.Sprintf("%x", enclaveIdTagId.Bytes())}
}

// Whether the session's credential is an Owner's or Admin's that makes any key. The key's transaction judges the member again.
func mayInviteEnclave(clientSession *session.ClientSession) bool {
	caller := clientSession.ByJwt
	if memberId := caller.MemberId; memberId != nil {
		access, ok := MemberRole(clientSession.Ctx, caller.NetworkId, *memberId)
		if !ok || !enclaveInviteAccess(clientSession)(access) {
			return false
		}
	}
	return authKeyReachOf(clientSession) == authKeyReachAny
}

// Whether an access is an Owner's or Admin's, with no less than their roles reach. Rights given to another role never
// suffice.
func enclaveInviteAccess(clientSession *session.ClientSession) func(NetworkMemberAccess) bool {
	return func(access NetworkMemberAccess) bool {
		return (access.Role == NetworkMemberRoleOwner || access.Role == NetworkMemberRoleAdmin) &&
			AccessAndScopesPermit(access, clientSession.CredentialScopes(), RolePermissionKeys)
	}
}

// Whether the network's log holds the admission that the key is made for: one that stands, of a sidecar that has never
// bound itself, as the room does first with this key. A keeper's start needs the caller to have signed it alone, and no
// other incarnation of the enclave left. With an approval another may still stand, as when the next incarnation starts
// before the last one ends.
func enclaveInviteAdmittedInTx(ctx context.Context, tx server.PgTx, incarnations []sidecar.ConfigIndexerIncarnation, keeperStart bool, sponsorId sidecar.Id) bool {
	if keeperStart && (len(incarnations) != 1 || !slices.Equal(incarnations[0].SignerIds, []sidecar.Id{sponsorId})) {
		return false
	}
	for _, incarnation := range incarnations {
		if !incarnation.Standing {
			continue
		}
		var bound bool
		rows, err := tx.Query(ctx, "SELECT 1 FROM sidecar_identity WHERE sidecar_id = $1", incarnation.SidecarId)
		server.WithPgResult(rows, err, func() { bound = rows.Next() })
		if !bound {
			return true
		}
	}
	return false
}
