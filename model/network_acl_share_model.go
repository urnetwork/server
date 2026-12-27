package model

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// §8.11's cross-network shares at api (ACL-M6-03; §2.8 api-9, §8.17's
// network_acl_share): the invites that bind a share's two networks, and the
// contract rule that settles a covered pair as FriendsAndFamily.
//
// An invite is X's: POST /acl/invite files the SHA-256 of a 256-bit code the
// inviting sidecar drew, never the code, with a use count (`ur bridge invite
// --count`) and a window of at most 7 days, and in the same transaction the
// share's row (network_bridge_share) with X's targets sealed under K, which the
// code derives and api, holding only its hash, cannot (§17.9's share seal).
//
// Accepting is Y's, in three calls to POST /acl/accept-invite, since Y sees what
// it is offered before it takes it (decision 1438), and must open the target table
// and plan its aliases under the share's id before it can file them
// (DESIGN-DETAILS 12.2.7; question acl-m6-03-accept-invite-claim):
//
//	look      the code's hash with look: X's id and name, its sealed targets and
//	          when the invite ends. It takes no use, binds nobody, writes nothing
//	          and leaves X no trace. A code that is unknown, spent, expired or
//	          withdrawn, and one whose X may not share outbound now or keeps its
//	          own log, all answer the same 404, so a look says nothing about X
//	          beyond a live code. A
//	          network that claimed the code already is answered as before while
//	          its share stands, so an accept that was cut off can be finished.
//	claim     the code's hash alone, or with the SHA-256 of the target table the
//	          person looked at, which refuses another table with 409: one use
//	          taken, and Y bound to a share as its invited network, the invite's
//	          own row for its first claim and a new row holding the same target
//	          table for each later one; the answer is the share, X's sealed
//	          targets with it. A claim Y repeats answers the share it holds and
//	          takes no use. The invite's row stands at no uses until its window
//	          closes, for those repeats alone, and goes then.
//	complete  the share's id with Y's alias table sealed under K and the accept
//	          status §17.9's preflight reached: stored once, for the share Y
//	          claimed; a retry of the same bytes answers as the first did, and
//	          anything later is BRIDGE's PUT at a higher version.
//
// No call grants anything. Each network activates the share by a
// GrantActivate in its own log, which an admin approves (owner decision 74),
// and the contract gate reads only those projections (AclShareBetween), never
// these rows, which go long before a share ends. Where the policy of either
// network is its own devices', which api holds none of, the gate reads the
// share's own row for that half (NetworkBridgeShareBinds; owner decision 816).
//
// Every route refuses a bearer that is no sidecar of its network, and
// acl_network_shares refuses a network whose plan does not include shares,
// X's at its invite and Y's at its look and its claim (§20.4). So does a log
// that the network's own devices hold (NetworkLogLocal): api has no head and no
// projection of such a network, so the gate could find no share in it, and an
// invite of one is no live invite to anybody. The table belongs to MG6
// (server.SidecarMg6Linked): with it unlinked every function here refuses and
// touches nothing.

// Tunables of the invites.
type NetworkAclShareSettings struct {
	// The longest an invite stays open, and the window of one that names none:
	// §8.11's 7 days. A window past it is refused.
	WindowMax time.Duration
	// The most networks one code may bind (`--count`). A reading: §8.11 names
	// no bound, and each use may add a share row as large as its target table.
	UseMaxCount int
	// The rows one sweep of closed windows removes in a transaction.
	SweepBatchSize int
	// How long one sweep may run before it yields to the next.
	SweepRunBudget time.Duration
}

func DefaultNetworkAclShareSettings() *NetworkAclShareSettings {
	return &NetworkAclShareSettings{
		WindowMax:      7 * 24 * time.Hour,
		UseMaxCount:    1000,
		SweepBatchSize: 10000,
		SweepRunBudget: 30 * time.Second,
	}
}

// The limit key of §20.4's tier row that includes shares.
const networkAclShareLimitKey = "acl_network_shares"

var (
	// MG6 is not linked: no invite table exists yet.
	ErrNetworkAclShareUnavailable = errors.New("Network shares are not available yet.")
	// A code hash that is not 32 bytes, a use count or window out of range, a
	// code already filed, or a network accepting its own invite.
	ErrNetworkAclShareInvalid = errors.New("Invalid network share invite.")
	// No such invite: never filed, its uses run out for a network that holds no
	// share of it, its window closed, or its share withdrawn.
	ErrNetworkAclShareNotFound = errors.New("No such network share invite.")
	// The network's plan does not include network shares (§20.4).
	ErrNetworkAclShareNotIncluded = errors.New("This network's plan does not include network shares.")
	// The network's own devices hold its log, so nothing here can judge a share
	// of it (the file header).
	ErrNetworkAclShareOwnStorage = errors.New("Sharing with another network needs your storage with us for now.")
	// The share is accepted already, with other tables than the ones posted.
	ErrNetworkAclShareAccepted = errors.New("This network share is accepted already.")
	// The claim names another target table than the invite's.
	ErrNetworkAclShareTargetsChanged = errors.New("This invite no longer offers what was looked at.")
)

// One invite's row.
type NetworkAclInvite struct {
	// SHA-256 of the invite's code.
	CodeHash []byte
	// X, the inviting network.
	NetworkId server.Id
	// The share the invite filed, with X's target table: the first claim's.
	ShareId server.Id
	// The uses left. A row at none stands until its window closes, for the
	// networks that claimed it (the file header).
	UseCount   int
	CreateTime time.Time
	ExpireTime time.Time
}

// ErrNetworkAclShareNotIncluded when sidecar limits are enforced and the
// network's plan leaves acl_network_shares off.
func checkNetworkAclShareIncluded(ctx context.Context, networkId server.Id) error {
	if !Pro().EnforceSidecarLimits {
		return nil
	}
	if NetworkSidecarLimits(ctx, networkId).Limit(networkAclShareLimitKey) == 0 {
		return ErrNetworkAclShareNotIncluded
	}
	return nil
}

// nil where a share of the network could carry anything: its plan includes
// shares, and api holds its log, which the contract gate judges a share by.
// Fresh reads, since what a person starts here would else open nothing. Not for a
// caller that holds a transaction.
func checkNetworkAclShareOpen(ctx context.Context, networkId server.Id) error {
	if err := checkNetworkAclShareIncluded(ctx, networkId); err != nil {
		return err
	}
	local, _, err := NetworkLogLocal(ctx, networkId)
	if err != nil {
		glog.Infof("[acl]where the network's log is did not read: %s\n", err)
		return ErrNetworkAclShareUnavailable
	}
	if local {
		return ErrNetworkAclShareOwnStorage
	}
	return nil
}

// checkNetworkAclShareOpen of the network that shares, as the other one is
// told: its invite is no live invite, and why is not said.
func checkNetworkAclShareSharingOpen(ctx context.Context, networkId server.Id) error {
	local, _, err := NetworkLogLocal(ctx, networkId)
	if err != nil {
		glog.Infof("[acl]where the sharing network's log is did not read: %s\n", err)
		return ErrNetworkAclShareUnavailable
	}
	if local {
		return ErrNetworkAclShareNotFound
	}
	return nil
}

// X's invite: its row and, in the same transaction, the share's with X's sealed
// targets (CreateNetworkBridgeShareInTx, which also asks §21.7's standing). A
// window of 0 takes WindowMax. A code hash already filed is refused, so a code is
// never reused.
func CreateNetworkAclInvite(
	ctx context.Context,
	networkId server.Id,
	codeHash []byte,
	useCount int,
	window time.Duration,
	targetTable []byte,
	targetTableVersion int64,
	now time.Time,
) (*NetworkAclInvite, error) {
	if !server.SidecarMg6Linked() {
		return nil, ErrNetworkAclShareUnavailable
	}
	settings := DefaultNetworkAclShareSettings()
	if window == 0 {
		window = settings.WindowMax
	}
	if len(codeHash) != sha256.Size || useCount < 1 || settings.UseMaxCount < useCount || window < 0 || settings.WindowMax < window {
		return nil, ErrNetworkAclShareInvalid
	}
	if err := checkNetworkAclShareOpen(ctx, networkId); err != nil {
		return nil, err
	}
	// what the share's own insert refuses, refused before the transaction
	if err := checkNetworkBridgeShareTable(targetTable, targetTableVersion); err != nil {
		return nil, err
	}
	if err := awaitNetworkBridgeShareOutbound(ctx, networkId, DefaultNetworkBridgeShareSettings()); err != nil {
		return nil, err
	}
	invite := &NetworkAclInvite{
		CodeHash:   bytes.Clone(codeHash),
		NetworkId:  networkId,
		ShareId:    server.NewId(),
		UseCount:   useCount,
		CreateTime: now.UTC(),
		ExpireTime: now.UTC().Add(window),
	}
	var returnErr error
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_acl_share (
					code_hash,
					network_id,
					share_id,
					use_count,
					create_time,
					expire_time
				)
				VALUES ($1, $2, $3, $4, $5, $6)
				ON CONFLICT (code_hash) DO NOTHING
			`,
			invite.CodeHash,
			invite.NetworkId,
			invite.ShareId,
			invite.UseCount,
			invite.CreateTime,
			invite.ExpireTime,
		))
		if tag.RowsAffected() != 1 {
			// a code filed before: nothing is written
			returnErr = ErrNetworkAclShareInvalid
			return
		}
		// the share's insert writes only once it passes its checks, so a refusal
		// leaves the invite's row alone to take back, and the commit writes
		// nothing
		if err := CreateNetworkBridgeShareInTx(ctx, tx, invite.ShareId, networkId, targetTable, targetTableVersion); err != nil {
			removeNetworkAclInviteInTx(ctx, tx, invite.CodeHash)
			returnErr = err
			return
		}
	})
	if returnErr != nil {
		return nil, returnErr
	}
	return invite, nil
}

// The invite's row, or nil.
func getNetworkAclInvite(ctx context.Context, conn server.PgCanQuery, codeHash []byte, forUpdate bool) *NetworkAclInvite {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	var invite *NetworkAclInvite
	result, err := conn.Query(
		ctx,
		`
			SELECT
				network_id,
				share_id,
				use_count,
				create_time,
				expire_time
			FROM network_acl_share
			WHERE code_hash = $1`+lock,
		codeHash,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			invite = &NetworkAclInvite{CodeHash: bytes.Clone(codeHash)}
			server.Raise(result.Scan(
				&invite.NetworkId,
				&invite.ShareId,
				&invite.UseCount,
				&invite.CreateTime,
				&invite.ExpireTime,
			))
		}
	})
	return invite
}

// The invite's row, or nil. For tests and for a sidecar that filed it.
func GetNetworkAclInvite(ctx context.Context, codeHash []byte) *NetworkAclInvite {
	if !server.SidecarMg6Linked() {
		return nil
	}
	var invite *NetworkAclInvite
	server.Db(ctx, func(conn server.PgConn) {
		invite = getNetworkAclInvite(ctx, conn, codeHash, false)
	})
	return invite
}

// Removes the invite's row in tx.
func removeNetworkAclInviteInTx(ctx context.Context, tx server.PgTx, codeHash []byte) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_acl_share
			WHERE code_hash = $1
		`,
		codeHash,
	))
}

// The share an invite filed, its target table being what every claim of the code
// binds, and the id of the share of that table networkId holds already, nil for
// none. A nil template: X withdrew the invite's share. The query is the caller's
// transaction with forUpdate, which locks the template.
func getNetworkAclInviteShares(
	ctx context.Context,
	query server.PgCanQuery,
	invite *NetworkAclInvite,
	networkId server.Id,
	forUpdate bool,
) (template *NetworkBridgeShare, heldShareId *server.Id) {
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	result, err := query.Query(
		ctx,
		`
			SELECT
				invited_network_id,
				target_table,
				target_table_version
			FROM network_bridge_share
			WHERE share_id = $1`+lock,
		invite.ShareId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			template = &NetworkBridgeShare{ShareId: invite.ShareId, NetworkId: invite.NetworkId}
			server.Raise(result.Scan(&template.InvitedNetworkId, &template.TargetTable, &template.TargetTableVersion))
		}
	})
	if template == nil {
		return
	}
	if template.InvitedNetworkId != nil && *template.InvitedNetworkId == networkId {
		// the network's first claim
		heldShareId = &template.ShareId
		return
	}
	// a later claim: the share of the invite's targets the network holds
	result, err = query.Query(
		ctx,
		`
			SELECT share_id
			FROM network_bridge_share
			WHERE
				network_id = $1 AND
				invited_network_id = $2 AND
				target_table = $3
			LIMIT 1
		`,
		invite.NetworkId,
		networkId,
		template.TargetTable,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var shareId server.Id
			server.Raise(result.Scan(&shareId))
			heldShareId = &shareId
		}
	})
	return
}

// What a look shows of an invite (see the file header).
type NetworkAclInviteLook struct {
	// X, and what it is called.
	NetworkId   server.Id
	NetworkName string
	// X's targets, sealed under K, as a claim binds them.
	TargetTable        []byte
	TargetTableVersion int64
	// When the invite's window closes.
	ExpireTime time.Time
}

// Y's look (see the file header): what a claim of the code would bind, for a code
// networkId could claim now or holds the share of. It reads alone.
// ErrNetworkAclShareNotFound for every code that is not live, whatever ended it.
func LookNetworkAclInvite(ctx context.Context, networkId server.Id, codeHash []byte, now time.Time) (*NetworkAclInviteLook, error) {
	if !server.SidecarMg6Linked() {
		return nil, ErrNetworkAclShareUnavailable
	}
	// the caller's own plan and storage first, so what follows tells nothing to a
	// network that could not accept
	if err := checkNetworkAclShareOpen(ctx, networkId); err != nil {
		return nil, err
	}
	if len(codeHash) != sha256.Size {
		return nil, ErrNetworkAclShareInvalid
	}
	var look *NetworkAclInviteLook
	own := false
	server.Db(ctx, func(conn server.PgConn) {
		invite := getNetworkAclInvite(ctx, conn, codeHash, false)
		if invite == nil {
			return
		}
		if invite.NetworkId == networkId {
			own = true
			return
		}
		if !now.Before(invite.ExpireTime) {
			return
		}
		template, heldShareId := getNetworkAclInviteShares(ctx, conn, invite, networkId, false)
		if template == nil || (invite.UseCount < 1 && heldShareId == nil) {
			return
		}
		look = &NetworkAclInviteLook{
			NetworkId:          invite.NetworkId,
			TargetTable:        template.TargetTable,
			TargetTableVersion: template.TargetTableVersion,
			ExpireTime:         invite.ExpireTime,
		}
		result, err := conn.Query(
			ctx,
			`
				SELECT network_name
				FROM network
				WHERE network_id = $1
			`,
			invite.NetworkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&look.NetworkName))
			}
		})
	})
	if own {
		return nil, ErrNetworkAclShareInvalid
	}
	if look == nil {
		return nil, ErrNetworkAclShareNotFound
	}
	// §21.7: which standing X is in is not Y's to learn from its code
	if err := checkNetworkBridgeShareOutbound(ctx, look.NetworkId); err != nil {
		return nil, ErrNetworkAclShareNotFound
	}
	if err := checkNetworkAclShareSharingOpen(ctx, look.NetworkId); err != nil {
		return nil, err
	}
	return look, nil
}

// Y's claim (see the file header): one use of a live invite taken and Y bound
// to a share, or the share Y holds of it already with no use taken. The answer
// is the share's row, X's sealed targets in it. A targetTableSha256 of the
// table Y looked at refuses any other with ErrNetworkAclShareTargetsChanged, and
// nil asks nothing of it.
func ClaimNetworkAclInvite(
	ctx context.Context,
	invitedNetworkId server.Id,
	codeHash []byte,
	targetTableSha256 []byte,
	now time.Time,
) (*NetworkBridgeShare, error) {
	if !server.SidecarMg6Linked() {
		return nil, ErrNetworkAclShareUnavailable
	}
	if len(codeHash) != sha256.Size || (len(targetTableSha256) != 0 && len(targetTableSha256) != sha256.Size) {
		return nil, ErrNetworkAclShareInvalid
	}
	// the checks that read another store run before the transaction, on the
	// invite as it reads now, and the transaction reads it again
	invite := GetNetworkAclInvite(ctx, codeHash)
	if invite == nil {
		return nil, ErrNetworkAclShareNotFound
	}
	if invite.NetworkId == invitedNetworkId {
		return nil, ErrNetworkAclShareInvalid
	}
	if err := checkNetworkAclShareOpen(ctx, invitedNetworkId); err != nil {
		return nil, err
	}
	// a share is X's outbound share wherever Y binds it: §21.7's standing again
	if err := awaitNetworkBridgeShareOutbound(ctx, invite.NetworkId, DefaultNetworkBridgeShareSettings()); err != nil {
		return nil, err
	}
	if err := checkNetworkAclShareSharingOpen(ctx, invite.NetworkId); err != nil {
		return nil, err
	}

	var shareId server.Id
	var returnErr error
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		invite := getNetworkAclInvite(ctx, tx, codeHash, true)
		if invite == nil {
			returnErr = ErrNetworkAclShareNotFound
			return
		}
		if !now.Before(invite.ExpireTime) {
			removeNetworkAclInviteInTx(ctx, tx, codeHash)
			returnErr = ErrNetworkAclShareNotFound
			return
		}
		if invite.NetworkId == invitedNetworkId {
			returnErr = ErrNetworkAclShareInvalid
			return
		}
		template, heldShareId := getNetworkAclInviteShares(ctx, tx, invite, invitedNetworkId, true)
		if template == nil {
			// X revoked the invite's share: nothing is left to bind
			removeNetworkAclInviteInTx(ctx, tx, codeHash)
			returnErr = ErrNetworkAclShareNotFound
			return
		}
		if heldShareId == nil && invite.UseCount < 1 {
			// spent: the row stands for the networks that claimed it
			returnErr = ErrNetworkAclShareNotFound
			return
		}
		if len(targetTableSha256) != 0 {
			if tableSha256 := sha256.Sum256(template.TargetTable); !bytes.Equal(tableSha256[:], targetTableSha256) {
				returnErr = ErrNetworkAclShareTargetsChanged
				return
			}
		}
		if heldShareId != nil {
			// a repeat of a claim that was answered or lost
			shareId = *heldShareId
			return
		}
		if template.InvitedNetworkId == nil {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_bridge_share
					SET invited_network_id = $2
					WHERE
						share_id = $1 AND
						invited_network_id IS NULL
				`,
				template.ShareId,
				invitedNetworkId,
			))
			shareId = template.ShareId
		} else {
			// another network holds the first share: Y's is a new row of the
			// same target table, which X sealed for no one network (§17.9)
			shareId = server.NewId()
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_bridge_share (
						share_id,
						network_id,
						invited_network_id,
						target_table,
						target_table_version
					)
					VALUES ($1, $2, $3, $4, $5)
				`,
				shareId,
				invite.NetworkId,
				invitedNetworkId,
				template.TargetTable,
				template.TargetTableVersion,
			))
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_acl_share
				SET use_count = use_count - 1
				WHERE code_hash = $1
			`,
			codeHash,
		))
	})
	if returnErr != nil {
		return nil, returnErr
	}
	return GetNetworkBridgeShare(ctx, shareId)
}

// Y's completion (see the file header): its alias table and the accept status,
// stored once for the share Y claimed.
func CompleteNetworkAclInvite(
	ctx context.Context,
	invitedNetworkId server.Id,
	shareId server.Id,
	aliasTable []byte,
	aliasTableVersion int64,
	status NetworkBridgeShareAcceptStatus,
) (*NetworkBridgeShare, error) {
	if !server.SidecarMg6Linked() {
		return nil, ErrNetworkAclShareUnavailable
	}
	if err := checkNetworkBridgeShareTable(aliasTable, aliasTableVersion); err != nil {
		return nil, err
	}
	if !status.valid() {
		return nil, ErrNetworkBridgeShareInvalid
	}
	var stored bool
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_bridge_share
				SET
					alias_table = $3,
					alias_table_version = $4,
					accept_status = $5
				WHERE
					share_id = $1 AND
					invited_network_id = $2 AND
					accept_status IS NULL AND
					alias_table_version < $4
			`,
			shareId,
			invitedNetworkId,
			aliasTable,
			aliasTableVersion,
			string(status),
		))
		stored = tag.RowsAffected() == 1
	})
	share, err := GetNetworkBridgeShare(ctx, shareId)
	if err != nil {
		return nil, err
	}
	if share.InvitedNetworkId == nil || *share.InvitedNetworkId != invitedNetworkId {
		return nil, ErrNetworkBridgeShareNotFound
	}
	if stored {
		return share, nil
	}
	// a retry of the completion that stored answers as it did
	if share.AcceptStatus == status && share.AliasTableVersion == aliasTableVersion && bytes.Equal(share.AliasTable, aliasTable) {
		return share, nil
	}
	return nil, ErrNetworkAclShareAccepted
}

const removeExpiredNetworkAclInvitesSql = `
	DELETE FROM network_acl_share
	WHERE code_hash IN (
		SELECT code_hash
		FROM network_acl_share
		WHERE expire_time <= $1
		ORDER BY expire_time
		LIMIT $2
		FOR UPDATE SKIP LOCKED
	) AND expire_time <= $1
`

// Removes the invites whose window closed at or before now, soonest first, for
// at most the sweep's run budget; the next sweep takes the rest of a backlog.
// Nothing without MG6.
func RemoveExpiredNetworkAclInvites(ctx context.Context, now time.Time) (removedCount int64) {
	if !server.SidecarMg6Linked() {
		return 0
	}
	settings := DefaultNetworkAclShareSettings()
	removedCount, _ = removeRetentionBatches(
		ctx,
		RetentionTableNetworkAclShare,
		settings.SweepBatchSize,
		time.Now().Add(settings.SweepRunBudget),
		func(tx server.PgTx) int64 {
			tag := server.RaisePgResult(tx.Exec(ctx, removeExpiredNetworkAclInvitesSql, now.UTC(), settings.SweepBatchSize))
			return tag.RowsAffected()
		},
	)
	return
}

// Removes every invite networkId filed, in the network's deletion transaction.
// The shares those invites bound go with removeNetworkBridgeSharesInTx.
func removeNetworkAclSharesInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			DELETE FROM network_acl_share
			WHERE network_id = $1
		`,
		networkId,
	))
}

// §6.10.1 item 4's rule (§8.11, D-ACL-10): a contract settles as
// FriendsAndFamily exactly when its relationship is Public, the destination
// client is a sidecar's own (network_client_owner.strict_exp; never an sdk
// device client, which advertises FriendsAndFamily whenever it provides
// Public), and §8.10's gate found a share covering both subjects in both
// networks' verified projections (sidecar.AclContractVerdict.Shared, acl_share.go):
// the dialer's network granting it network:X, and X's granting network:Y the
// destination, or, for a network whose policy is its own devices', the active
// row of its share (NetworkBridgeShareBinds). With no gate on there is no share, so the contract stays Public.
func AclShareBetween(details *ProvideRelationshipDetails, verdict sidecar.AclContractVerdict) bool {
	return details.Mode == ProvideModePublic && details.DestinationStrictExp && verdict.Shared()
}

// nil while a share from invitedNetworkId to a host of sharingNetworkId may carry a
// new contract (owner decision 1438): both networks' plans include shares with
// other networks, read as an invite and a claim read them, and the sharing
// network's standing gives it an outbound share. A share is paused by either and
// never ended, so what comes back carries again with no act. What does not read
// refuses.
//
// CreateContract asks it once for each contract a share covers. Both reads are of
// the process's own caches (NetworkSidecarLimits, NetworkAbuseGate), and a network
// they do not hold is read once. Not for a caller that holds a transaction.
func CheckNetworkShareCarries(ctx context.Context, sharingNetworkId server.Id, invitedNetworkId server.Id) (returnErr error) {
	if r := server.HandleError(func() {
		for _, networkId := range []server.Id{sharingNetworkId, invitedNetworkId} {
			if returnErr = checkNetworkAclShareIncluded(ctx, networkId); returnErr != nil {
				return
			}
		}
		returnErr = checkNetworkBridgeShareOutbound(ctx, sharingNetworkId)
	}); r != nil {
		return ErrNetworkAclShareUnavailable
	}
	return
}

// POST /acl/invite's body (§8.11, C11).
type AclInviteArgs struct {
	// SHA-256 of the invite's 256-bit code, 32 bytes; the code never reaches a
	// server.
	CodeHash []byte `json:"code_hash"`
	// How many networks may accept it (`--count`), at least 1.
	UseCount int `json:"use_count"`
	// How long it stays open, in seconds, at most §8.11's 7 days; 0 takes the
	// 7 days.
	WindowSeconds int64 `json:"window_seconds,omitempty"`
	// X's targets sealed under K, label targets, and their version, 1 at an
	// invite: the target table never changes.
	TargetTable        []byte `json:"target_table"`
	TargetTableVersion int64  `json:"target_table_version"`
}

// POST /acl/invite's answer.
type AclInviteResult struct {
	ShareId    server.Id `json:"share_id"`
	UseCount   int       `json:"use_count"`
	ExpireTime time.Time `json:"expire_time"`
}

// POST /acl/accept-invite's body: a look names the code's hash with look, a claim
// the code's hash alone or with the hash of the target table looked at, and a
// completion the share's id with Y's alias table and the accept status.
type AclAcceptInviteArgs struct {
	CodeHash []byte `json:"code_hash,omitempty"`
	// Show what the code offers and take nothing.
	Look bool `json:"look,omitempty"`
	// SHA-256 of the sealed target table a look answered, 32 bytes: a claim of an
	// invite that offers another is refused.
	TargetTableSha256 []byte `json:"target_table_sha256,omitempty"`

	ShareId *server.Id `json:"share_id,omitempty"`
	// Y's aliases sealed under K, label aliases, and their version, 1 at an
	// accept.
	AliasTable        []byte                         `json:"alias_table,omitempty"`
	AliasTableVersion int64                          `json:"alias_table_version,omitempty"`
	AcceptStatus      NetworkBridgeShareAcceptStatus `json:"accept_status,omitempty"`
}

// Whether the body names a completion's side, which a look and a claim leave out.
func (self *AclAcceptInviteArgs) completes() bool {
	return self.ShareId != nil || len(self.AliasTable) != 0 || self.AliasTableVersion != 0 || self.AcceptStatus != ""
}

// POST /acl/accept-invite's answer to a look: the invite, and no share, since a
// look makes none.
type AclLookInviteResult struct {
	NetworkId          server.Id `json:"network_id"`
	NetworkName        string    `json:"network_name"`
	TargetTable        []byte    `json:"target_table"`
	TargetTableVersion int64     `json:"target_table_version"`
	ExpireTime         time.Time `json:"expire_time"`
}

// The codes of a refusal that is the caller's own network's: its apps say why.
const (
	networkAclShareCodePlan       = "share_plan"
	networkAclShareCodeStanding   = "share_standing"
	networkAclShareCodeOwnStorage = "share_own_storage"
)

// A 403 with its code beside the message.
type networkAclShareRefusal struct {
	code string
	err  error
}

func (self *networkAclShareRefusal) Error() string {
	return fmt.Sprintf("%d %s", http.StatusForbidden, self.err.Error())
}

func (self *networkAclShareRefusal) Unwrap() error {
	return self.err
}

// The body RaiseHttpError answers a 4xx with.
func (self *networkAclShareRefusal) HttpErrorResultBody() any {
	return &struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}{Error: self.err.Error(), Code: self.code}
}

// The status and message an invite error answers with.
func networkAclShareHttpError(err error) error {
	switch {
	case errors.Is(err, ErrNetworkAclShareUnavailable):
		return fmt.Errorf("%d %s", http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrNetworkAclShareNotFound):
		return fmt.Errorf("%d %s", http.StatusNotFound, err.Error())
	case errors.Is(err, ErrNetworkAclShareInvalid):
		return fmt.Errorf("%d %s", http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrNetworkAclShareNotIncluded):
		return &networkAclShareRefusal{code: networkAclShareCodePlan, err: err}
	case errors.Is(err, ErrNetworkAclShareOwnStorage):
		return &networkAclShareRefusal{code: networkAclShareCodeOwnStorage, err: err}
	case errors.Is(err, ErrNetworkAclShareAccepted), errors.Is(err, ErrNetworkAclShareTargetsChanged):
		return fmt.Errorf("%d %s", http.StatusConflict, err.Error())
	}
	return networkBridgeShareHttpError(err)
}

// POST /acl/invite (§8.11): X's invite, filed by a sidecar of X. Client class,
// on the strict_exp allowlist.
func AclInvite(invite *AclInviteArgs, clientSession *session.ClientSession) (*AclInviteResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkAclShareHttpError(ErrNetworkAclShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Network share invites are a sidecar's.")
	}
	if invite == nil || invite.WindowSeconds < 0 || DefaultNetworkAclShareSettings().WindowMax/time.Second < time.Duration(invite.WindowSeconds) {
		return nil, networkAclShareHttpError(ErrNetworkAclShareInvalid)
	}
	created, err := CreateNetworkAclInvite(
		clientSession.Ctx,
		clientSession.ByJwt.NetworkId,
		invite.CodeHash,
		invite.UseCount,
		time.Duration(invite.WindowSeconds)*time.Second,
		invite.TargetTable,
		invite.TargetTableVersion,
		server.NowUtc(),
	)
	if errors.Is(err, ErrNetworkBridgeShareOutboundRefused) {
		// the caller's own standing here, and the other network's at a claim
		return nil, &networkAclShareRefusal{code: networkAclShareCodeStanding, err: err}
	}
	if err != nil {
		return nil, networkAclShareHttpError(err)
	}
	return &AclInviteResult{ShareId: created.ShareId, UseCount: created.UseCount, ExpireTime: created.ExpireTime}, nil
}

// POST /acl/accept-invite's look (§8.11): what the code offers, to a sidecar of Y.
// It writes nothing. Client class, on the strict_exp allowlist.
func AclLookInvite(accept *AclAcceptInviteArgs, clientSession *session.ClientSession) (*AclLookInviteResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkAclShareHttpError(ErrNetworkAclShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Network share invites are a sidecar's.")
	}
	if accept == nil || !accept.Look || len(accept.TargetTableSha256) != 0 || accept.completes() {
		return nil, networkAclShareHttpError(ErrNetworkAclShareInvalid)
	}
	look, err := LookNetworkAclInvite(clientSession.Ctx, clientSession.ByJwt.NetworkId, accept.CodeHash, server.NowUtc())
	if err != nil {
		return nil, networkAclShareHttpError(err)
	}
	return &AclLookInviteResult{
		NetworkId:          look.NetworkId,
		NetworkName:        look.NetworkName,
		TargetTable:        look.TargetTable,
		TargetTableVersion: look.TargetTableVersion,
		ExpireTime:         look.ExpireTime,
	}, nil
}

// POST /acl/accept-invite (§8.11): Y's claim or completion, by a sidecar of Y.
// Both answer the share as it stands, both tables in it. Client class, on the
// strict_exp allowlist.
func AclAcceptInvite(accept *AclAcceptInviteArgs, clientSession *session.ClientSession) (*NetworkBridgeShareResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkAclShareHttpError(ErrNetworkAclShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Network share invites are a sidecar's.")
	}
	if accept == nil || accept.Look {
		// a look is AclLookInvite's, and never a claim by omission
		return nil, networkAclShareHttpError(ErrNetworkAclShareInvalid)
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	var share *NetworkBridgeShare
	var err error
	switch {
	case accept.ShareId == nil && len(accept.AliasTable) == 0 && accept.AcceptStatus == "":
		share, err = ClaimNetworkAclInvite(ctx, networkId, accept.CodeHash, accept.TargetTableSha256, server.NowUtc())
	case accept.ShareId != nil && len(accept.TargetTableSha256) == 0:
		share, err = CompleteNetworkAclInvite(ctx, networkId, *accept.ShareId, accept.AliasTable, accept.AliasTableVersion, accept.AcceptStatus)
	default:
		err = ErrNetworkAclShareInvalid
	}
	if err != nil {
		return nil, networkAclShareHttpError(err)
	}
	return share.result(ctx), nil
}
