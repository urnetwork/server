package model

// A log api holds for a network that keeps its own storage (DESIGN.md §20.7, §19.4's downgrade grace, §11.13.1;
// owner decision 1188). The rule that Community and Pro keep their storage themselves does not take a log and files
// our servers already hold from anyone: they stay, with everything they do today, until bringing them home is built and
// the person ran it.
//
//	moved    network_log_hosted.moved_time: when the person's own app finished bringing the log home
//	         (SetNetworkLogMoved), kept once. Our clock and the plan never set it
//	grace    a downgrade's grace ends in deleting the hosted copy, so it starts, stands and comes due only for a network
//	         that moved, while NetworkLogLocalSettings.MoveHome is on (networkLogMovedTimeInTx, networkLogMovedSql). Its
//	         days count from the later of the fall and the move. For any other network no grace starts, one that stands
//	         is cleared by the hourly pass and answers nobody meanwhile, no warning goes out, no store is read-only for
//	         it, and no deletion is due (network_downgrade_grace_pass.go, network_downgrade_grace_delete.go)
//	gone     with the head row (removeNetworkAclHeadInTx); the move alone is forgotten when a hand-back makes the hosted
//	         log current again (finishConfigLogHandback), so after a later fall it stays until it is moved again
//
// A network whose hosted bytes are on credits takes no grace at all, moved or not (§48.11, Q-TIER-36).

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server"
)

// Whether the person moved the hosted log of the network that the SQL expression networkId names home, as SQL: false for
// every network while the move is off.
func networkLogMovedSql(networkId string) string {
	if !GetNetworkLogLocalSettings().MoveHome {
		return `false`
	}
	return `EXISTS (
		SELECT 1
		FROM network_log_hosted
		WHERE network_log_hosted.network_id = ` + networkId + ` AND network_log_hosted.moved_time IS NOT NULL
	)`
}

// When the person moved the network's hosted log home, read in tx. nil where they have not, and for every network while
// the move is off.
func networkLogMovedTimeInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (movedTime *time.Time) {
	if !GetNetworkLogLocalSettings().MoveHome {
		return nil
	}
	result, err := tx.Query(
		ctx,
		`SELECT moved_time FROM network_log_hosted WHERE network_id = $1`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&movedTime))
		}
	})
	if movedTime != nil {
		utc := movedTime.UTC()
		movedTime = &utc
	}
	return
}

// Records at now that the person's own app finished bringing the network's hosted log home, which starts the days its
// hosted copy is kept (the file header). The first record stands. Nothing is recorded while the move is off, for a
// network with no hosted log, or for one whose plan keeps the hosted store. A grace from before the move is cleared with
// it, since its days ran while the hosted copy was the only one. Answers whether this call recorded it.
func SetNetworkLogMoved(ctx context.Context, networkId server.Id, now time.Time) (moved bool, returnErr error) {
	if !server.SidecarMg2Linked() {
		return false, ErrNetworkAclHeadUnavailable
	}
	if !GetNetworkLogLocalSettings().MoveHome {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			moved = false
			if !networkKeepsHostedLogInTx(ctx, tx, networkId) || !networkKeepsOwnStorageWithQuery(ctx, tx, networkId) {
				return
			}
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_log_hosted (network_id, hosted_time, moved_time)
					VALUES ($1, $2, $2)
					ON CONFLICT (network_id) DO UPDATE
					SET moved_time = EXCLUDED.moved_time
					WHERE network_log_hosted.moved_time IS NULL
				`,
				networkId,
				now.UTC(),
			))
			if moved = tag.RowsAffected() == 1; moved {
				clearDowngradeGraceInTx(ctx, tx, networkId)
			}
		})
	}); r != nil {
		return false, errors.New("network log hosted: the move was not recorded")
	}
	return
}

// Forgets in tx that the person moved the network's log home, once the hosted log is its current one again.
func forgetNetworkLogMovedInTx(ctx context.Context, tx server.PgTx, networkId server.Id) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE network_log_hosted SET moved_time = NULL WHERE network_id = $1 AND moved_time IS NOT NULL`,
		networkId,
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// Records movedTime as when the person moved the network's hosted log home, whatever its plan. For tests, which turn the
// move on themselves.
func Testing_SetNetworkLogMovedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, movedTime time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_log_hosted (network_id, hosted_time, moved_time)
			VALUES ($1, $2, $2)
			ON CONFLICT (network_id) DO UPDATE
			SET moved_time = EXCLUDED.moved_time
		`,
		networkId,
		movedTime.UTC(),
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}
