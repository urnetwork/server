package model

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// What each network of a share signed of it (§8.10, §8.11, §17.16; owner decision 1593; sidecar's
// protocol/bridge/share_statement.go), so that two networks share wherever each one's log is. A network's own devices may
// hold its log, of which api has nothing to judge a share by. So a device of one of its admins signs an extract of it:
// which of the network's devices have a part in the share now, and until when.
//
//	filed   PUT /network/bridge/share/<share_id>/statement, one for each side, replaced by a newer one alone
//	read    the contract gate, for the side whose policy api doesn't hold (NetworkBridgeShareCovers); the list, which gives
//	        the sharing network's to both and the invited one's to the invited one alone
//	gone    with the share's row, in the same transaction, whoever ends it
//
// A statement is taken from a device of an Owner or Admin, signed by the identity key api has of that device, and only
// about the tables the share holds. It counts for as long as that device stands: one removed, or whose person is no admin
// any more, vouches for nothing from then on, and any admin's device replaces what it said.
//
// api learns that the two networks share, which of their devices do, until when, and which device said so. It learns
// nothing of what is shared, nor its name, address or ports.

// How far ahead of the server's clock a device's may be.
const networkShareStatementSkew = 10 * time.Minute

// The most bytes of statements one list answers.
const networkShareStatementListMaxByteCount = 8 * 1024 * 1024

var (
	// Not a statement of this device about this side of the share as it stands.
	ErrNetworkShareStatementRefused = errors.New("This is not what your network can say of the share now.")
	// One read from an older state of the network than the one held.
	ErrNetworkShareStatementOld = errors.New("A newer statement of the share is here already.")
)

// The 409 codes of a statement's refusals.
const (
	networkShareStatementCodeRefused = "share_statement_refused"
	networkShareStatementCodeOld     = "share_statement_old"
)

// A 409 with its code beside the message.
type networkShareStatementRefusal struct {
	code string
	err  error
}

func (self *networkShareStatementRefusal) Error() string {
	return fmt.Sprintf("%d %s", http.StatusConflict, self.err.Error())
}

func (self *networkShareStatementRefusal) Unwrap() error {
	return self.err
}

// The body RaiseHttpError answers a 4xx with.
func (self *networkShareStatementRefusal) HttpErrorResultBody() any {
	return &struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}{Error: self.err.Error(), Code: self.code}
}

func networkShareStatementHttpError(err error) error {
	switch {
	case errors.Is(err, ErrNetworkShareStatementRefused):
		return &networkShareStatementRefusal{code: networkShareStatementCodeRefused, err: ErrNetworkShareStatementRefused}
	case errors.Is(err, ErrNetworkShareStatementOld):
		return &networkShareStatementRefusal{code: networkShareStatementCodeOld, err: ErrNetworkShareStatementOld}
	}
	return networkBridgeShareHttpError(err)
}

// The statement of one side, as a newer one has to pass it.
type networkShareStatementHeld struct {
	signerSidecarId server.Id
	logVersion      int64
	issueTime       time.Time
	statement       []byte
}

func getNetworkShareStatementHeld(ctx context.Context, query server.PgCanQuery, shareId server.Id, given bool) (held *networkShareStatementHeld) {
	result, err := query.Query(
		ctx,
		`
			SELECT signer_sidecar_id, log_version, issue_time, statement
			FROM network_bridge_share_statement
			WHERE share_id = $1 AND given = $2
		`,
		shareId,
		given,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			held = &networkShareStatementHeld{}
			server.Raise(result.Scan(&held.signerSidecarId, &held.logVersion, &held.issueTime, &held.statement))
		}
	})
	return
}

// Whether the device is one of an Owner or Admin of the network now, by api's rows: what it signed counts while it is.
// Not for a caller that holds a transaction.
func networkShareSignerStands(ctx context.Context, networkId server.Id, sidecarId server.Id) bool {
	var clientId *server.Id
	server.Db(ctx, func(conn server.PgConn) {
		var bound server.Id
		err := conn.QueryRow(
			ctx,
			`
				SELECT client_id
				FROM sidecar_identity_binding
				WHERE sidecar_id = $1
				ORDER BY generation DESC
				LIMIT 1
			`,
			sidecarId,
		).Scan(&bound)
		if errors.Is(err, pgx.ErrNoRows) {
			return
		}
		server.Raise(err)
		clientId = &bound
	})
	if clientId == nil {
		return false
	}
	caller := networkBridgeShareAdminCaller(ctx, networkId, *clientId)
	return caller != nil && caller.sidecarId == sidecarId
}

// Files what callerClientId's network says of its side of the share (the file header).
func PutNetworkShareStatement(ctx context.Context, shareId server.Id, callerNetworkId server.Id, callerClientId server.Id, signedBytes []byte, now time.Time) error {
	if !server.SidecarMg6Linked() {
		return ErrNetworkBridgeShareUnavailable
	}
	share, err := getNetworkBridgeShareForNetwork(ctx, shareId, callerNetworkId)
	if err != nil {
		return err
	}
	if err := checkNetworkBridgeShareAdmin(ctx, callerNetworkId, callerClientId); err != nil {
		return err
	}
	caller := networkBridgeShareAdminCaller(ctx, callerNetworkId, callerClientId)
	if caller == nil {
		return ErrNetworkBridgeShareNotAdmin
	}
	if share.InvitedNetworkId == nil || share.AcceptStatus != NetworkBridgeShareAcceptStatusActive {
		return ErrNetworkShareStatementRefused
	}
	given := share.NetworkId == callerNetworkId
	about := &bridge.ShareStatementAbout{
		ShareId: shareId.Bytes(), Side: bridge.BridgeShareSide_BRIDGE_SHARE_SIDE_GIVEN,
		NetworkId: share.NetworkId.Bytes(), OtherNetworkId: share.InvitedNetworkId.Bytes(),
	}
	if !given {
		about.Side = bridge.BridgeShareSide_BRIDGE_SHARE_SIDE_TAKEN
		about.NetworkId, about.OtherNetworkId = about.OtherNetworkId, about.NetworkId
	}
	keyHash := bridge.SigningKeyHash(caller.identityPublicKey)
	statement, err := bridge.VerifyShareStatement(signedBytes, caller.sidecarId.Bytes(), keyHash[:], about, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNetworkShareStatementRefused, err)
	}
	if now.Add(networkShareStatementSkew).UnixMilli() < statement.GetIssuedMs() || 1<<63 <= statement.GetLogVersion() {
		return ErrNetworkShareStatementRefused
	}
	sidecarIds, endTimes := []server.Id{}, []time.Time{}
	for _, device := range statement.GetDevices() {
		sidecarId, err := server.IdFromBytes(device.GetSidecarId())
		if err != nil {
			return ErrNetworkShareStatementRefused
		}
		sidecarIds = append(sidecarIds, sidecarId)
		endTimes = append(endTimes, time.UnixMilli(device.GetEndsMs()).UTC())
	}
	// a device that no longer speaks for the network doesn't keep one that does from speaking, whatever position of the
	// log it claimed to have read
	var goneSignerId *server.Id
	var held *networkShareStatementHeld
	server.Db(ctx, func(conn server.PgConn) {
		held = getNetworkShareStatementHeld(ctx, conn, shareId, given)
	})
	if held != nil && held.signerSidecarId != caller.sidecarId && !networkShareSignerStands(ctx, callerNetworkId, held.signerSidecarId) {
		goneSignerId = &held.signerSidecarId
	}

	logVersion, issueTime := int64(statement.GetLogVersion()), time.UnixMilli(statement.GetIssuedMs()).UTC()
	var returnErr error
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		// the row is locked, so two statements of a side, and one beside a new alias table or an end, take their turns
		var targetTable, aliasTable []byte
		err := tx.QueryRow(
			ctx,
			`
				SELECT target_table, alias_table
				FROM network_bridge_share
				WHERE share_id = $1
				FOR UPDATE
			`,
			shareId,
		).Scan(&targetTable, &aliasTable)
		if errors.Is(err, pgx.ErrNoRows) {
			returnErr = ErrNetworkBridgeShareNotFound
			return
		}
		server.Raise(err)
		if !bytes.Equal(statement.GetTargetTableSha256(), sidecar.BridgeShareTableSha256(targetTable)) ||
			!bytes.Equal(statement.GetAliasTableSha256(), sidecar.BridgeShareTableSha256(aliasTable)) {
			returnErr = ErrNetworkShareStatementRefused
			return
		}
		held := getNetworkShareStatementHeld(ctx, tx, shareId, given)
		if held != nil && bytes.Equal(held.statement, signedBytes) {
			return
		}
		if held != nil && (goneSignerId == nil || held.signerSidecarId != *goneSignerId) &&
			(logVersion < held.logVersion || logVersion == held.logVersion && !held.issueTime.Before(issueTime)) {
			returnErr = ErrNetworkShareStatementOld
			return
		}
		// the devices of the one before go with it
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				DELETE FROM network_bridge_share_statement
				WHERE share_id = $1 AND given = $2
			`,
			shareId,
			given,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_bridge_share_statement (
					share_id,
					given,
					network_id,
					signer_sidecar_id,
					log_version,
					issue_time,
					statement
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
			`,
			shareId,
			given,
			callerNetworkId,
			caller.sidecarId,
			logVersion,
			issueTime,
			signedBytes,
		))
		for i, sidecarId := range sidecarIds {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_bridge_share_device (share_id, given, sidecar_id, end_time)
					VALUES ($1, $2, $3, $4)
				`,
				shareId,
				given,
				sidecarId,
				endTimes[i],
			))
		}
	})
	return returnErr
}

// A dial from a device of the invited network to a host of the sharing one, as the contract gate asks of it.
type NetworkBridgeSharePair struct {
	SharingNetworkId server.Id
	InvitedNetworkId server.Id
	// The dialed sidecar where the sharing network's policy is its own devices', else nil: api's projection has judged
	// that half already.
	Host *server.Id
	// The dialing sidecar where the invited network's policy is its own devices', else nil.
	Device *server.Id
}

// Whether an active share of the pair's networks covers it at now: for each end that is not nil, a statement that names
// the device with an end that has not come, signed by a device that stands. A refused accept, an invite, a share the other
// way and an ended one cover nothing. Not for a caller that holds a transaction.
func NetworkBridgeShareCovers(ctx context.Context, pair *NetworkBridgeSharePair, now time.Time) bool {
	if !server.SidecarMg6Linked() {
		return false
	}
	type signers struct {
		given *server.Id
		taken *server.Id
	}
	covering := []signers{}
	server.Db(ctx, func(conn server.PgConn) {
		covering = covering[:0]
		result, err := conn.Query(
			ctx,
			`
				SELECT given.signer_sidecar_id, taken.signer_sidecar_id
				FROM network_bridge_share share
				LEFT JOIN network_bridge_share_statement given ON
					given.share_id = share.share_id AND
					given.given AND
					given.network_id = $1 AND
					EXISTS (
						SELECT 1
						FROM network_bridge_share_device device
						WHERE
							device.share_id = share.share_id AND
							device.given AND
							device.sidecar_id = $3::uuid AND
							$5 < device.end_time
					)
				LEFT JOIN network_bridge_share_statement taken ON
					taken.share_id = share.share_id AND
					NOT taken.given AND
					taken.network_id = $2 AND
					EXISTS (
						SELECT 1
						FROM network_bridge_share_device device
						WHERE
							device.share_id = share.share_id AND
							NOT device.given AND
							device.sidecar_id = $4::uuid AND
							$5 < device.end_time
					)
				WHERE
					share.network_id = $1 AND
					share.invited_network_id = $2 AND
					share.accept_status = $6 AND
					($3::uuid IS NULL OR given.share_id IS NOT NULL) AND
					($4::uuid IS NULL OR taken.share_id IS NOT NULL)
				ORDER BY share.share_id
			`,
			pair.SharingNetworkId,
			pair.InvitedNetworkId,
			pair.Host,
			pair.Device,
			now.UTC(),
			string(NetworkBridgeShareAcceptStatusActive),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var row signers
				server.Raise(result.Scan(&row.given, &row.taken))
				covering = append(covering, row)
			}
		})
	})
	stands := map[server.Id]bool{}
	signed := func(networkId server.Id, signerId *server.Id) bool {
		if signerId == nil {
			return false
		}
		answer, found := stands[*signerId]
		if !found {
			answer = networkShareSignerStands(ctx, networkId, *signerId)
			stands[*signerId] = answer
		}
		return answer
	}
	for _, row := range covering {
		if (pair.Host == nil || signed(pair.SharingNetworkId, row.given)) && (pair.Device == nil || signed(pair.InvitedNetworkId, row.taken)) {
			return true
		}
	}
	return false
}

// Puts the statements into networkId's own list: the sharing network's for either side, the invited one's for that one
// alone, so the sharing network never learns which of the other's devices use the share. Answers whether some were left
// out for their size.
func addNetworkShareStatements(ctx context.Context, networkId server.Id, items []*NetworkBridgeShareListItem) (cut bool) {
	shareIds := make([]server.Id, 0, len(items))
	shareIdItems := map[server.Id]*NetworkBridgeShareListItem{}
	for _, item := range items {
		shareIds = append(shareIds, item.ShareId)
		shareIdItems[item.ShareId] = item
	}
	server.Db(ctx, func(conn server.PgConn) {
		cut = false
		byteCount := 0
		result, err := conn.Query(
			ctx,
			`
				SELECT share_id, given, statement
				FROM network_bridge_share_statement
				WHERE share_id = ANY($1) AND (given OR network_id = $2)
				ORDER BY share_id, given
			`,
			shareIds,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var shareId server.Id
				var given bool
				var statement []byte
				server.Raise(result.Scan(&shareId, &given, &statement))
				if byteCount += len(statement); networkShareStatementListMaxByteCount < byteCount {
					cut = true
					continue
				}
				if given {
					shareIdItems[shareId].GivenStatement = statement
				} else {
					shareIdItems[shareId].TakenStatement = statement
				}
			}
		})
	})
	return
}

// PUT /network/bridge/share/<share_id>/statement's body: the Signed's bytes.
type PutNetworkShareStatementArgs struct {
	Statement []byte `json:"statement"`
}

// Its answer: the share the statement stands for now.
type PutNetworkShareStatementResult struct {
	ShareId server.Id `json:"share_id"`
}

// PUT /network/bridge/share/<share_id>/statement (the file header). Client class, on the strict_exp allowlist. A share of
// two other networks answers 404 before the caller's role is read.
func PutNetworkShareStatementForSidecar(shareId server.Id, put *PutNetworkShareStatementArgs, clientSession *session.ClientSession) (*PutNetworkShareStatementResult, error) {
	if !server.SidecarMg6Linked() {
		return nil, networkBridgeShareHttpError(ErrNetworkBridgeShareUnavailable)
	}
	if !networkBridgeShareCallerIsSidecar(clientSession) {
		return nil, fmt.Errorf("%d %s", http.StatusForbidden, "Bridge shares are a sidecar's.")
	}
	if put == nil {
		return nil, networkShareStatementHttpError(ErrNetworkShareStatementRefused)
	}
	if err := PutNetworkShareStatement(clientSession.Ctx, shareId, clientSession.ByJwt.NetworkId, *clientSession.ByJwt.ClientId, put.Statement, server.NowUtc()); err != nil {
		return nil, networkShareStatementHttpError(err)
	}
	return &PutNetworkShareStatementResult{ShareId: shareId}, nil
}
