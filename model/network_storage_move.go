package model

// What each device last told of the move of its storage to our servers, or of our servers' storage to it
// (network_storage_move; DESIGN.md §11.13.1's moves row; owner decision 1322). The device pushes and we never ask it, so a phone tells it too. The row holds counts alone,
// no repo's name or id, and decides nothing: it is what the person's other devices and ur.io show.

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The states a device tells. The words are the apps' (plan/PORTING-MOVE.md).
const NetworkStorageMoveStateDone = "done"

var networkStorageMoveStates = []string{"account", "unpaid", "moving", "paused", "failed", NetworkStorageMoveStateDone}

// Tunables of the reports.
type NetworkStorageMoveSettings struct {
	// How long the last report stays after done.
	DoneRetention time.Duration
	// How long a device that is not done may be silent before it counts as lost.
	LostAfter time.Duration
	// waits_for's bound.
	WaitsForMaxLength int
}

func DefaultNetworkStorageMoveSettings() *NetworkStorageMoveSettings {
	return &NetworkStorageMoveSettings{
		DoneRetention:     30 * 24 * time.Hour,
		LostAfter:         24 * time.Hour,
		WaitsForMaxLength: 16,
	}
}

type NetworkStorageMove struct {
	SidecarId server.Id
	ClientId  server.Id
	MoveId    server.Id
	State     string
	WaitsFor  string
	// From our servers to the device, else from the device to them.
	Home           bool
	RepoCount      int64
	MovedRepoCount int64
	ByteCount      int64
	MovedByteCount int64
	HeardTime      time.Time
	DeviceName     string
	DeviceSpec     string
}

// Whether the device can have told this.
func (self *NetworkStorageMove) Valid(settings *NetworkStorageMoveSettings) bool {
	if self == nil || self.SidecarId == (server.Id{}) || self.MoveId == (server.Id{}) || !slices.Contains(networkStorageMoveStates, self.State) ||
		settings.WaitsForMaxLength < len(self.WaitsFor) {
		return false
	}
	for _, r := range self.WaitsFor {
		if r != '_' && (r < 'a' || 'z' < r) {
			return false
		}
	}
	return 0 <= self.MovedRepoCount && self.MovedRepoCount <= self.RepoCount &&
		0 <= self.MovedByteCount && self.MovedByteCount <= self.ByteCount
}

// Takes a device's report in place of its last one. A deleted network's is dropped.
func ReportNetworkStorageMove(ctx context.Context, networkId server.Id, move *NetworkStorageMove) error {
	if !server.SidecarMg2Linked() {
		return nil
	}
	now := server.NowUtc()
	var doneTime *time.Time
	if move.State == NetworkStorageMoveStateDone {
		doneTime = &now
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_storage_move (
						network_id, sidecar_id, client_id, move_id, state, waits_for, home,
						repo_count, moved_repo_count, byte_count, moved_byte_count, heard_time, done_time
					)
					SELECT network_id, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
					FROM network
					WHERE network_id = $1
					FOR KEY SHARE
					ON CONFLICT (network_id, sidecar_id) DO UPDATE
					SET
						client_id = EXCLUDED.client_id, move_id = EXCLUDED.move_id, state = EXCLUDED.state, waits_for = EXCLUDED.waits_for,
						home = EXCLUDED.home,
						repo_count = EXCLUDED.repo_count, moved_repo_count = EXCLUDED.moved_repo_count,
						byte_count = EXCLUDED.byte_count, moved_byte_count = EXCLUDED.moved_byte_count,
						heard_time = EXCLUDED.heard_time,
						done_time = CASE
							WHEN EXCLUDED.done_time IS NOT NULL AND network_storage_move.move_id = EXCLUDED.move_id
								THEN COALESCE(network_storage_move.done_time, EXCLUDED.done_time)
							ELSE EXCLUDED.done_time
						END
				`,
				networkId,
				move.SidecarId,
				move.ClientId,
				move.MoveId,
				move.State,
				move.WaitsFor,
				move.Home,
				move.RepoCount,
				move.MovedRepoCount,
				move.ByteCount,
				move.MovedByteCount,
				now,
				doneTime,
			))
		}, server.TxReadCommitted)
	}); r != nil {
		return errors.New("the move's report did not write")
	}
	return nil
}

// What the network's devices last told, in their identities' order; a removed device's report too.
func GetNetworkStorageMoves(ctx context.Context, networkId server.Id) (moves []*NetworkStorageMove, returnErr error) {
	moves = []*NetworkStorageMove{}
	if !server.SidecarMg2Linked() {
		return
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						network_storage_move.sidecar_id, network_storage_move.client_id, network_storage_move.move_id,
						network_storage_move.state, network_storage_move.waits_for, network_storage_move.home,
						network_storage_move.repo_count, network_storage_move.moved_repo_count,
						network_storage_move.byte_count, network_storage_move.moved_byte_count, network_storage_move.heard_time,
						COALESCE(device.device_name, ''), COALESCE(device.device_spec, '')
					FROM network_storage_move
					LEFT JOIN network_client ON
						network_client.client_id = network_storage_move.client_id AND
						network_client.network_id = network_storage_move.network_id
					LEFT JOIN device ON device.device_id = network_client.device_id
					WHERE network_storage_move.network_id = $1
					ORDER BY network_storage_move.sidecar_id
				`,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					move := &NetworkStorageMove{}
					server.Raise(result.Scan(
						&move.SidecarId,
						&move.ClientId,
						&move.MoveId,
						&move.State,
						&move.WaitsFor,
						&move.Home,
						&move.RepoCount,
						&move.MovedRepoCount,
						&move.ByteCount,
						&move.MovedByteCount,
						&move.HeardTime,
						&move.DeviceName,
						&move.DeviceSpec,
					))
					moves = append(moves, move)
				}
			})
		})
	}); r != nil {
		return nil, errors.New("the moves did not read")
	}
	return
}

// Removes the reports of moves that were done before minTime, oldest first, for at most the retention run budget.
func RemoveOldNetworkStorageMoves(ctx context.Context, minTime time.Time) (removedCount int64) {
	if !server.SidecarMg2Linked() {
		return 0
	}
	removedCount, _ = removeRetentionBatches(
		ctx,
		RetentionTableNetworkStorageMove,
		retentionBatchSize,
		time.Now().Add(retentionRunBudget),
		func(tx server.PgTx) int64 {
			return server.RaisePgResult(tx.Exec(
				ctx,
				`
					DELETE FROM network_storage_move
					WHERE (network_id, sidecar_id) IN (
						SELECT network_id, sidecar_id
						FROM network_storage_move
						WHERE done_time < $1
						ORDER BY done_time
						LIMIT $2
						FOR UPDATE SKIP LOCKED
					) AND done_time < $1
				`,
				minTime,
				retentionBatchSize,
			)).RowsAffected()
		},
	)
	return
}

// limits with whether files are taken and how many more fit, for a network whose log a device moved here. A network
// whose log is not here is read from the caches alone, as its limits are (R-QUOTA-5). What does not read is left out:
// the device asks again.
func NetworkStorageLimits(ctx context.Context, networkId server.Id, limits *sidecar.QuotaLimits) *sidecar.QuotaLimits {
	hosting := networkStorageHostingOf(ctx, networkId)
	if limits == nil || hosting == nil || !hosting.logStays {
		return limits
	}
	arrival, err := GetNetworkLogArrival(ctx, networkId)
	if err != nil {
		glog.Warningf("[quota]%s: the move did not read: %v\n", networkId, err)
		return limits
	}
	if arrival == nil || arrival.State != NetworkLogArrivalAdopted {
		return limits
	}
	credit, err := ReadNetworkStorageCredit(ctx, networkId, 0, 0)
	if err != nil {
		glog.Warningf("[quota]%s: the storage's credit did not read: %v\n", networkId, err)
		return limits
	}
	moved := *limits
	moved.Move = credit.Move()
	return &moved
}

// Whether files are taken now, as the limits and the move's own route tell it: a plan first, then the credit for what
// it does not include.
func (self *NetworkStorageCredit) Move() *sidecar.QuotaStorageMove {
	move := &sidecar.QuotaStorageMove{MissingNanoUsd: self.MissingNanoUsd, RoomByteCount: self.RoomByteCount}
	switch {
	case !self.Paid:
		move.Wait = sidecar.QuotaStorageMoveWaitPayment
	case 0 < self.MissingNanoUsd:
		move.Wait = sidecar.QuotaStorageMoveWaitCredit
	default:
		move.Files = true
	}
	return move
}
