package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// DELETE /network/bridge/share/<share_id> (§17.16; owner decision 1438): either
// network of a share ends it. It is only ever a denial: the row goes, and a host
// drops a share whose row answers 404.
//
//	the sharing network  removes the row and the invite it came of, so an open
//	                     invite is withdrawn, and a network whose share is ended
//	                     cannot claim the same code again
//	the invited network  removes the row alone: the code is the sharing network's,
//	                     and stands for the networks it was given to
//	any other network    404, as for a share that does not exist
//
// Its caller is a device of a person who is an Owner or Admin of its network: by
// api's rows, a top-level client that is neither tagged nor ephemeral, bound to an
// active identity, whose user signs in there as one; and, where api holds the
// network's log, by the newest verified state of it too, in which the sidecar is
// approval capable (§16.6), so an agent's enclave, a worker's and a read-only one
// are refused, and its member an Owner or Admin. A state that does not load in time
// refuses with 503 rather than fall back on the rows.

var (
	// The caller is no device of an Owner or Admin.
	ErrNetworkBridgeShareNotAdmin = errors.New("Only a device of an Owner or Admin does this to a network share.")
	// The network's verified state did not load in time.
	ErrNetworkBridgeShareStateUnavailable = errors.New("The network's verified state is not loaded. Try again.")
)

// Where this process reads a network's verified state for the share routes: api's
// sidecar.AclGateCache (C-09).
type NetworkBridgeShareStates interface {
	sidecar.AclContractStateSource
	AddInstallCallback(callback sidecar.AclGateInstallFunction) (remove func())
}

var networkBridgeShareStates atomic.Pointer[NetworkBridgeShareStates]

// Installs the states and answers what puts the ones before back. With none, no
// network whose log api holds ends a share or says anything of one.
func SetNetworkBridgeShareStates(states NetworkBridgeShareStates) (restore func()) {
	previous := networkBridgeShareStates.Load()
	if states == nil {
		networkBridgeShareStates.Store(nil)
	} else {
		networkBridgeShareStates.Store(&states)
	}
	return func() {
		networkBridgeShareStates.Store(previous)
	}
}

// The newest verified state of each network, asked for together and waited on for
// timeout at most. A network missing from the answer has none loaded.
func loadNetworkBridgeShareStates(ctx context.Context, networkIds []server.Id, timeout time.Duration) map[server.Id]*sidecar.AclState {
	networkIdStates := map[server.Id]*sidecar.AclState{}
	installedStates := networkBridgeShareStates.Load()
	if installedStates == nil {
		return networkIdStates
	}
	states := *installedStates
	// the networks still missing, after reading each one that is loaded
	read := func() (missing []server.Id) {
		for _, networkId := range networkIds {
			if networkIdStates[networkId] != nil {
				continue
			}
			snapshot, status := states.State(sidecar.Id(networkId))
			if status == sidecar.AclGateLoaded && snapshot != nil && snapshot.Acl != nil {
				networkIdStates[networkId] = snapshot.Acl
			} else {
				missing = append(missing, networkId)
			}
		}
		return
	}
	if len(read()) == 0 {
		return networkIdStates
	}
	wake := make(chan struct{}, 1)
	// registered before the ask, so an install the ask starts is never missed
	remove := states.AddInstallCallback(func(networkId sidecar.Id, snapshot *sidecar.AclGateSnapshot) {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	defer remove()
	missing := read()
	for _, networkId := range missing {
		states.Changed(sidecar.Id(networkId))
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for 0 < len(missing) {
		select {
		case <-wake:
			missing = read()
		case <-deadline.C:
			read()
			return networkIdStates
		case <-ctx.Done():
			return networkIdStates
		}
	}
	return networkIdStates
}

// The device of an Owner or Admin of networkId that clientId is by api's rows
// alone, nil when it is none.
func networkBridgeShareAdminCaller(ctx context.Context, networkId server.Id, clientId server.Id) *removeClientSignedCaller {
	var caller *removeClientSignedCaller
	server.Db(ctx, func(conn server.PgConn) {
		caller = readRemoveClientSignedCaller(ctx, conn, networkId, clientId, false)
	})
	if caller == nil || caller.ownerUserId == (server.Id{}) {
		return nil
	}
	signIn := ResolveNetworkSignIn(ctx, caller.ownerUserId, networkId, server.NowUtc())
	if signIn == nil || (signIn.Role != NetworkMemberRoleOwner && signIn.Role != NetworkMemberRoleAdmin) {
		return nil
	}
	return caller
}

// nil for the device of an Owner or Admin of networkId that clientId is (the file
// header), else ErrNetworkBridgeShareNotAdmin, or what kept the question open.
func checkNetworkBridgeShareAdmin(ctx context.Context, networkId server.Id, clientId server.Id) error {
	caller := networkBridgeShareAdminCaller(ctx, networkId, clientId)
	if caller == nil {
		return ErrNetworkBridgeShareNotAdmin
	}
	local, _, err := NetworkLogLocal(ctx, networkId)
	if err != nil {
		return err
	}
	if local {
		// api holds no log of the network to read, or a frozen copy
		return nil
	}
	state := loadNetworkBridgeShareStates(ctx, []server.Id{networkId}, DefaultNetworkBridgeShareSettings().StateLoadWait)[networkId]
	if state == nil {
		return ErrNetworkBridgeShareStateUnavailable
	}
	sidecarId := sidecar.Id(caller.sidecarId)
	view := state.View()
	if view == nil || !state.ApprovalCapable(sidecarId) {
		return ErrNetworkBridgeShareNotAdmin
	}
	admission := view.Sidecar(sidecarId)
	if admission == nil {
		return ErrNetworkBridgeShareNotAdmin
	}
	member := view.Member(admission.MemberId)
	if member == nil {
		return ErrNetworkBridgeShareNotAdmin
	}
	switch member.GetRole() {
	case bridge.MemberRole_MEMBER_ROLE_OWNER, bridge.MemberRole_MEMBER_ROLE_ADMIN:
		return nil
	}
	return ErrNetworkBridgeShareNotAdmin
}

// The invites of networkId that offer the share's targets, locked in their order:
// the one that filed the share, and for a later claim's row the one it was claimed
// from, which filed a row of the same sealed table. A sealed table is one invite's,
// since each seal takes a fresh nonce.
func lockNetworkBridgeShareInvitesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, shareId server.Id) (codeHashes [][]byte) {
	result, err := tx.Query(
		ctx,
		`
			SELECT network_acl_share.code_hash
			FROM network_acl_share
			INNER JOIN network_bridge_share template ON template.share_id = network_acl_share.share_id
			INNER JOIN network_bridge_share ended ON ended.target_table = template.target_table
			WHERE
				network_acl_share.network_id = $1 AND
				template.network_id = $1 AND
				ended.network_id = $1 AND
				ended.share_id = $2
			ORDER BY network_acl_share.code_hash
			FOR UPDATE OF network_acl_share
		`,
		networkId,
		shareId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var codeHash []byte
			server.Raise(result.Scan(&codeHash))
			codeHashes = append(codeHashes, codeHash)
		}
	})
	return
}

// Ends the share for callerNetworkId, one of its sides (the file header).
// ErrNetworkBridgeShareNotFound for a network that is neither, and for a share
// that is gone.
func EndNetworkBridgeShare(ctx context.Context, shareId server.Id, callerNetworkId server.Id) error {
	if !server.SidecarMg6Linked() {
		return ErrNetworkBridgeShareUnavailable
	}
	// the share's networks stand as they were filed, so the locks below are taken
	// in the claim's order: the invite, then its share
	share, err := getNetworkBridgeShareForNetwork(ctx, shareId, callerNetworkId)
	if err != nil {
		return err
	}
	ended := false
	server.Tx(ctx, func(tx server.PgTx) {
		codeHashes := lockNetworkBridgeShareInvitesInTx(ctx, tx, share.NetworkId, shareId)
		if share.NetworkId == callerNetworkId {
			for _, codeHash := range codeHashes {
				removeNetworkAclInviteInTx(ctx, tx, codeHash)
			}
		} else {
			for _, codeHash := range codeHashes {
				keepNetworkAclInviteInTx(ctx, tx, codeHash, shareId)
			}
		}
		ended = RemoveNetworkBridgeShareInTx(ctx, tx, shareId)
	})
	if !ended {
		return ErrNetworkBridgeShareNotFound
	}
	return nil
}

// Keeps an invite whose filed share the invited network ends: the code is the
// sharing network's, so its uses left stand, on a new row of the same targets that
// binds nobody. With no use left it stands for the networks that hold a share of
// it, on one of theirs, and goes with the last. An invite that filed another share
// is untouched.
func keepNetworkAclInviteInTx(ctx context.Context, tx server.PgTx, codeHash []byte, endedShareId server.Id) {
	invite := getNetworkAclInvite(ctx, tx, codeHash, true)
	if invite == nil || invite.ShareId != endedShareId {
		return
	}
	var shareId *server.Id
	if 0 < invite.UseCount {
		newShareId := server.NewId()
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_bridge_share (
					share_id,
					network_id,
					target_table,
					target_table_version
				)
				SELECT
					$2,
					network_id,
					target_table,
					target_table_version
				FROM network_bridge_share
				WHERE share_id = $1
			`,
			endedShareId,
			newShareId,
		))
		if tag.RowsAffected() == 1 {
			shareId = &newShareId
		}
	} else {
		result, err := tx.Query(
			ctx,
			`
				SELECT other.share_id
				FROM network_bridge_share ended
				INNER JOIN network_bridge_share other ON
					other.network_id = ended.network_id AND
					other.target_table = ended.target_table AND
					other.share_id != ended.share_id
				WHERE ended.share_id = $1
				ORDER BY other.share_id
				LIMIT 1
				FOR UPDATE OF other
			`,
			endedShareId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var otherShareId server.Id
				server.Raise(result.Scan(&otherShareId))
				shareId = &otherShareId
			}
		})
	}
	if shareId == nil {
		removeNetworkAclInviteInTx(ctx, tx, codeHash)
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_acl_share
			SET share_id = $2
			WHERE code_hash = $1
		`,
		codeHash,
		*shareId,
	))
}

// DELETE /network/bridge/share/<share_id>'s answer: the share that ended.
type EndNetworkBridgeShareResult struct {
	ShareId server.Id `json:"share_id"`
}

// DELETE /network/bridge/share/<share_id> (the file header). Client class, on the
// strict_exp allowlist. A share of two other networks answers 404 before the
// caller's role is read, so the role says nothing of it.
func EndNetworkBridgeShareForSidecar(shareId server.Id, clientSession *session.ClientSession) (*EndNetworkBridgeShareResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkBridgeShareHttpError(ErrNetworkBridgeShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Bridge shares are a sidecar's.")
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if _, err := getNetworkBridgeShareForNetwork(ctx, shareId, networkId); err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	if err := checkNetworkBridgeShareAdmin(ctx, networkId, *clientSession.ByJwt.ClientId); err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	if err := EndNetworkBridgeShare(ctx, shareId, networkId); err != nil {
		return nil, networkBridgeShareHttpError(err)
	}
	return &EndNetworkBridgeShareResult{ShareId: shareId}, nil
}
