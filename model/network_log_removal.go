package model

// Which entries of a log that our servers hold may still end a sign-in (owner decision 1592): the removals appended
// here whose effects are owed, by their statement's id, in network_log_hosted.owed_removals.
//
//	owed   before the first PUT of a statement that may remove a device, and of a tick that activates a proposal, once
//	       it passed at the tip (ConfigLogSettings.OweRemoval). An append that can't write it is refused with 503, so
//	       no removal lands unnamed, and a process killed right after the PUT loses nothing: the effects task, which
//	       the same append scheduled before it, finds the entry named
//	taken  in the transaction that applies the entry's effects, once
//	backup after a restore, an entry from after the backup is a new one too, by its own time (RestoredSince): the rows
//	       that came back hold the sign-in as it was before it ended, and nobody has signed in since, for that restore's
//	       walk runs while api's routes are held. What the backup itself says is owed was owed when it was made, and is
//	old    every other entry: one whose effects ran and that a fresh process, a base or a gone admin event brings back
//	       to them, and one that came with a log another store held. Its sidecars are removed as ever, and nobody is
//	       signed out for it: whoever is signed in there now was let in after it, or was signed out when it was new
//	spare  a name whose entry never lands, or has no effect here, does nothing. The newest OwedRemovalsMaxCount stay

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The most removals of one network whose effects may be owed at once, 32 bytes each: far more than land in the minutes
// that the effects take.
const OwedRemovalsMaxCount = 1024

// What owed_removals calls a statement or a tick, and whether it may remove a device: a revocation or a statement that
// completes a proposal by its statement id, and a tick by the proposals that it activates. A tick's reap removes too,
// but nobody asked for that one, so it ends no sign-in and is never named.
func configLogOwedStatement(verdict sidecar.ConfigVerdict) (owed []byte, removes bool) {
	switch {
	case !verdict.Accepted():
		return nil, false
	case verdict.Completed():
	case verdict.SignedType == bridge.SignedType_SIGNED_SIDECAR_REVOKE, verdict.SignedType == bridge.SignedType_SIGNED_MEMBER_REVOKE:
	default:
		return nil, false
	}
	return verdict.StatementId[:], true
}

func configLogOwedTick(tick *bridge.ApiTick) (owed []byte, removes bool) {
	if len(tick.GetActivatedProposalIds()) == 0 {
		return nil, false
	}
	h := sha256.New()
	h.Write([]byte("urnetwork config log activation v1"))
	for _, proposalId := range tick.GetActivatedProposalIds() {
		h.Write(proposalId)
	}
	return h.Sum(nil), true
}

// Names owed among the network's removals whose effects are owed, before its entry is written
// (ConfigLogSettings.OweRemoval). A failed write refuses the append with 503.
func OweNetworkLogRemoval(ctx context.Context, networkId server.Id, owed []byte) error {
	if !server.SidecarMg2Linked() {
		return nil
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_log_hosted (network_id, hosted_time, owed_removals)
					VALUES ($1, $2, ARRAY[$3::bytea])
					ON CONFLICT (network_id) DO UPDATE
					SET owed_removals = (array_append(array_remove(network_log_hosted.owed_removals, $3::bytea), $3::bytea))[
						GREATEST(1, cardinality(array_remove(network_log_hosted.owed_removals, $3::bytea)) + 2 - $4::int):
					]
				`,
				networkId,
				server.NowUtc(),
				owed,
				OwedRemovalsMaxCount,
			))
		})
	}); r != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: errors.New("the removal was not kept as one whose effects are owed")}
	}
	return nil
}

// Takes owed from the network's removals whose effects are owed, in the transaction that applies them. False for an
// entry that isn't new here, and for no name.
func takeNetworkLogRemovalInTx(ctx context.Context, tx server.PgTx, networkId server.Id, owed []byte) bool {
	if len(owed) == 0 || !server.SidecarMg2Linked() {
		return false
	}
	return server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_log_hosted
			SET owed_removals = array_remove(owed_removals, $2::bytea)
			WHERE network_id = $1 AND $2::bytea = ANY(owed_removals)
		`,
		networkId,
		owed,
	)).RowsAffected() == 1
}

// How far before the backup an entry's own time may lie and the entry still be missing from it: api stamps the time
// before it names the entry as owed, by its host's clock. An entry in this window whose effects ran has its admin event
// in the backup, and is passed.
const networkLogRemovalBackupMargin = 5 * time.Minute

// Whether an entry of timeMs is from after the backup that the rows were restored from, false where there was none.
func networkLogRemovalSinceBackup(timeMs int64, restoredSince time.Time) bool {
	return !restoredSince.IsZero() && restoredSince.Add(-networkLogRemovalBackupMargin).UnixMilli() <= timeMs
}
