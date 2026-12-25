package model

// A log api holds for a network that keeps its own storage (DESIGN.md §20.7, §19.4's downgrade grace, §11.13.1;
// owner decision 1188). The rule that Community and Pro keep their storage themselves does not take a log and files
// our servers already hold from anyone: they stay, with everything they do today, until bringing them home is built and
// the person ran it.
//
//	held     a network_log_hosted row, written once: before api writes the network's first base (ClaimNetworkLogHosted,
//	         ConfigLogSettings.ClaimHosted), beside its first network_acl_head row (AdvanceNetworkAclHeadInTx), and for
//	         every head that stands as the rule goes on. No request works it out from anything else
//	rule     network_log_rule's one row says since when a network whose plan keeps its own storage, and whose log
//	         nobody holds, keeps it itself (StartNetworkOwnStorageRule). A first base locks that row to share in the
//	         transaction that writes held, and the rule's start locks it to change, so a base in flight as the rule goes
//	         on is either held before it, and stays, or refused after it with nothing written
//	moved    network_log_hosted.moved_time: when the person's own app finished bringing the log home
//	         (SetNetworkLogMoved), kept once. Our clock and the plan never set it
//	stays    held and not moved, or held while NetworkLogLocalSettings.MoveHome is off. Such a network does not keep its
//	         own storage, whatever its plan (networkKeepsOwnStorageOf): api takes its appends, every gate reads the
//	         hosted log, its store takes writes to its plan's own limit, and QuotaLimits says hosted, by the rule stays
//	grace    a downgrade's grace ends in deleting the hosted copy, so it starts, stands and comes due only for a network
//	         that moved, while NetworkLogLocalSettings.MoveHome is on (networkLogMovedTimeInTx, networkLogMovedSql). Its
//	         days count from the later of the fall and the move. For any other network no grace starts, one that stands
//	         is cleared by the hourly pass and answers nobody meanwhile, no warning goes out, no store is read-only for
//	         it, and no deletion is due (network_downgrade_grace_pass.go, network_downgrade_grace_delete.go)
//	gone     with the head row (removeNetworkAclHeadInTx); the move alone is forgotten when a hand-back makes the hosted
//	         log current again (finishConfigLogHandback), so after a later fall it stays until it is moved again
//
// A network whose hosted bytes are on credits takes no grace at all, moved or not (§48.11, Q-TIER-36). What it holds is
// deleted for a suspension alone, 30 days after its credits ran out, and that too only while the move is on
// (network_storage_suspension.go; owner decision 1203).

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/urnetwork/server"
)

// Whether our servers hold the log of the network that the SQL expression networkId names and the person has not moved
// it home, as SQL.
func networkLogStaysSql(networkId string) string {
	moved := ``
	if GetNetworkLogLocalSettings().MoveHome {
		moved = ` AND network_log_hosted.moved_time IS NULL`
	}
	return `EXISTS (
		SELECT 1
		FROM network_log_hosted
		WHERE network_log_hosted.network_id = ` + networkId + moved + `
	)`
}

// Whether our servers hold the network's log and the person has not moved it home, read fresh.
func networkLogStays(ctx context.Context, networkId server.Id) (stays bool, returnErr error) {
	if !server.SidecarMg2Linked() {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT `+networkLogStaysSql(`$1`), networkId).Scan(&stays))
		})
	}); r != nil {
		return false, errors.New("network log hosted: who holds the log did not read")
	}
	return
}

// Whether the log of the network $1 is with its own devices, as SQL: a sidecar of it that lives enrolled while its plan
// kept its own storage, or took the place of one that did (NetworkHasCommunityEnrolledSidecar), and our servers hold no log of it, marked or by its head
// row, nor a copy it left here as it moved home. It is NetworkLogLocal's answer for a network whose plan came with
// hosted storage later, on Postgres alone. api cannot see whether such a device ever wrote the log: one that could not
// hold it answers true too. False in a binary that does not link what it reads.
func networkLogAtHomeSql() string {
	if !server.SidecarMg1Linked() || !server.SidecarMg2Linked() {
		return `false`
	}
	return `(
		NOT ` + networkLogStaysSql(`$1`) + ` AND
		NOT EXISTS (SELECT 1 FROM network_acl_head WHERE network_acl_head.network_id = $1) AND
		CASE
		WHEN EXISTS (
			SELECT 1 FROM network_sidecar_limit WHERE network_id = $1 AND limit_key = '` + quotaStorageLimitKey + `' AND limit_value <> 0
		) THEN ` + networkCommunityEnrolledSidecarSql(true) + `
		ELSE ` + networkCommunityEnrolledSidecarSql(!networkStoragePlanRulesLinked()) + `
		END
	)`
}

// networkLogAtHomeSql while the rule that a network's own devices hold its log is on in this process
// (NetworkLogLocalSettings.CommunityLocal), and false before: without it every gate asks for the log our servers hold.
func networkOwnStorageLogAtHomeSql() string {
	if !GetNetworkLogLocalSettings().CommunityLocal {
		return `false`
	}
	return networkLogAtHomeSql()
}

// Marks in tx that our servers hold the network's log since now, once.
func holdNetworkLogInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_log_hosted (network_id, hosted_time)
			VALUES ($1, $2)
			ON CONFLICT (network_id) DO NOTHING
		`,
		networkId,
		now.UTC(),
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// Marks that our servers hold the network's log, before its first base is written (the file header's held and rule
// rows): nil where they do now or did already. 409 local_store where nobody holds it, the plan keeps its own storage and
// the rule is on: the network's own devices hold its log, and api writes nothing of it. A failed read refuses with 503,
// so no log is written unmarked. 409 local_store too while a move of the network's log stands: what it left here is
// deleted under the keys that this log would have (NetworkLogArrivalMayClear).
func ClaimNetworkLogHosted(ctx context.Context, networkId server.Id) error {
	if !server.SidecarMg2Linked() {
		return nil
	}
	held := false
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (SELECT 1 FROM network_log_hosted WHERE network_id = $1)`,
				networkId,
			).Scan(&held))
		})
		if held {
			return
		}
		// each statement reads what committed while the one before it waited for the rule's row
		server.Tx(ctx, func(tx server.PgTx) {
			held = false
			if networkLogArrivalStandsInTx(ctx, tx, networkId) {
				return
			}
			var ruleTime *time.Time
			server.Raise(tx.QueryRow(
				ctx,
				`SELECT own_storage_time FROM network_log_rule WHERE rule_id = 1 FOR SHARE`,
			).Scan(&ruleTime))
			if ruleTime != nil || GetNetworkLogLocalSettings().CommunityLocal {
				already := false
				server.Raise(tx.QueryRow(
					ctx,
					`
						SELECT
							EXISTS (SELECT 1 FROM network_log_hosted WHERE network_id = $1) OR
							EXISTS (SELECT 1 FROM network_acl_head WHERE network_id = $1)
					`,
					networkId,
				).Scan(&already))
				if !already && networkPlanKeepsOwnStorageWithQuery(ctx, tx, networkId) {
					return
				}
			}
			holdNetworkLogInTx(ctx, tx, networkId, server.NowUtc())
			held = true
		}, server.TxReadCommitted)
	}); r != nil {
		return &ConfigLogError{
			Status: http.StatusServiceUnavailable, Code: "unavailable", Err: errors.New("who holds the network's log was not kept"),
		}
	}
	if !held {
		return NewConfigLogLocalStoreError("the network's log is held by its local store")
	}
	// again now that it committed: a reader meanwhile may have kept the answer from before
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	return nil
}

// Turns on, at now, the rule that a network whose plan keeps its own storage keeps its log itself, for every network
// our servers hold no log of; each one they hold is marked in the same transaction, and stays (the file header). Then
// this process follows it (NetworkLogLocalSettings.CommunityLocal). The first start stands, and every other process
// follows the row (network_log_rule_follow.go, whose switch in sidecar.yml calls it). Answers whether this call started
// it. There is no turning it off: the logs written since are on people's own devices.
func StartNetworkOwnStorageRule(ctx context.Context, now time.Time) (started bool, returnErr error) {
	if !server.SidecarMg2Linked() {
		return false, ErrNetworkAclHeadUnavailable
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			// waits for the first bases that hold the row, whose networks the next statement then sees as held
			tag := server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE network_log_rule
					SET own_storage_time = $1
					WHERE rule_id = 1 AND own_storage_time IS NULL
				`,
				now.UTC(),
			))
			if started = tag.RowsAffected() == 1; !started {
				return
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_log_hosted (network_id, hosted_time)
					SELECT network_id, $1
					FROM network_acl_head
					ON CONFLICT (network_id) DO NOTHING
				`,
				now.UTC(),
			))
		}, server.TxReadCommitted)
	}); r != nil {
		return false, errors.New("network log hosted: the rule for new networks was not turned on")
	}
	followNetworkOwnStorageRule()
	return
}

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
			if !networkKeepsHostedLogInTx(ctx, tx, networkId) || !networkPlanKeepsOwnStorageWithQuery(ctx, tx, networkId) {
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
				networkDowngradeGraceSnapshotLocal.forget(networkId)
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
