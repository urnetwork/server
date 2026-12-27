package model

// The move of a network's authorization log from the device that holds it to our servers (DESIGN.md §7.9's upgrade
// row, §11.13.1's moves row; owner decision 1322). The device keeps the log until it has stopped it, and api writes
// none of it before: two that append would fork it. network_log_arrival's one row a network keeps where the move
// stands, and only a request moves it on, never a clock:
//
//	reserved  api judged the run as an adoption is judged and will take exactly this tip. Nothing of the log is
//	          written, and the device goes on appending until it stops. Reserved again by the same move, the tip moves
//	writing   set and committed before the first object is written, so a deletion of the account finds the row and
//	          queues the log's deletion (DeletedNetworkStorageRequestsInTx). The same adoption again finishes it: the
//	          person's plan is not asked, nor is the run judged again beyond its bytes, since the device has stopped
//	adopted   in the transaction that writes network_acl_head and network_log_hosted, so from one commit on every
//	          process takes the log for ours. Until then each answers 409 local_store to an append and a read
//	          (networkLogArriving)
//	ended     the move was given up while it was reserved, or before its reservation came. A reservation or an
//	          adoption of that move that comes later is refused, so a device that was told yes may append again.
//	          With a tip, what was written of the log lies here still: a job deletes it (NetworkLogArrivalClear), and
//	          until then nothing new is reserved
//
// Only the device of a move can end what it is writing, so a move whose device the person removed stands in nobody's
// way: each step first ends it, a reserved one at once and a half written one with its objects deleted.
//
// The row goes with the network's head (removeNetworkAclHeadInTx). Every transaction here locks the network's row
// first, so it takes its turn with the network's deletion and its conversion to a Team.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

type NetworkLogArrivalState int16

const (
	NetworkLogArrivalReserved NetworkLogArrivalState = iota + 1
	NetworkLogArrivalWriting
	NetworkLogArrivalAdopted
	NetworkLogArrivalEnded
)

// The state's word in api's answers, "" for no move.
func (self NetworkLogArrivalState) String() string {
	switch self {
	case NetworkLogArrivalReserved:
		return "reserved"
	case NetworkLogArrivalWriting:
		return "writing"
	case NetworkLogArrivalAdopted:
		return "adopted"
	case NetworkLogArrivalEnded:
		return "ended"
	}
	return ""
}

// The refusals of a move, each 409.
const (
	// moving a log to our servers is not open here
	ConfigLogCodeMoveNotOpen = "move_not_open"
	// another move of the network stands
	ConfigLogCodeMoveOther = "move_other"
	// api knows no such move
	ConfigLogCodeMoveUnknown = "move_unknown"
	// the move was given up
	ConfigLogCodeMoveEnded = "move_ended"
	// api is writing the log: the same adoption again finishes it
	ConfigLogCodeMoveWriting = "move_writing"
	// a device of the network does not stand in the log
	ConfigLogCodeMoveDevices = "move_devices"
	// the run does not end at the tip api reserved
	ConfigLogCodeTipMoved = "config_tip_moved"
)

func networkLogArrivalConflict(code string, tip *bridge.AuthPin, text string) *ConfigLogError {
	return &ConfigLogError{Status: http.StatusConflict, Code: code, Tip: tip, Err: errors.New(text)}
}

type NetworkLogArrival struct {
	NetworkId server.Id
	MoveId    server.Id
	State     NetworkLogArrivalState
	// The device that holds the log, its Genesis's digest and the tip it stops at; absent where the move was given up
	// before its reservation came.
	SidecarId     server.Id
	GenesisSha256 []byte
	Tip           *bridge.AuthPin
	StateTime     time.Time
}

// Whether a move that ended half written has objects here still.
func (self *NetworkLogArrival) Clearing() bool {
	return self != nil && self.State == NetworkLogArrivalEnded && self.Tip != nil
}

const networkLogArrivalColumns = `move_id, state, sidecar_id, genesis_sha256, version, chain, state_time`

func scanNetworkLogArrival(row pgx.Row, networkId server.Id) (*NetworkLogArrival, error) {
	arrival := &NetworkLogArrival{NetworkId: networkId}
	var state int16
	var sidecarId *server.Id
	var version *int64
	var chain []byte
	err := row.Scan(&arrival.MoveId, &state, &sidecarId, &arrival.GenesisSha256, &version, &chain, &arrival.StateTime)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	arrival.State = NetworkLogArrivalState(state)
	if sidecarId != nil {
		arrival.SidecarId = *sidecarId
	}
	if version != nil {
		arrival.Tip = &bridge.AuthPin{Version: uint64(*version), Chain: chain}
	}
	return arrival, nil
}

// The network's move, nil without one.
func GetNetworkLogArrival(ctx context.Context, networkId server.Id) (arrival *NetworkLogArrival, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			var err error
			arrival, err = scanNetworkLogArrival(conn.QueryRow(
				ctx,
				`SELECT `+networkLogArrivalColumns+` FROM network_log_arrival WHERE network_id = $1`,
				networkId,
			), networkId)
			server.Raise(err)
		})
	}); r != nil {
		return nil, errors.New("network log arrival: the move did not read")
	}
	return
}

// Whether the move keeps every other log of the network out: its own comes, or what it left here is not deleted yet.
func (self *NetworkLogArrival) Stands() bool {
	return self != nil && (self.State == NetworkLogArrivalReserved || self.State == NetworkLogArrivalWriting) || self.Clearing()
}

// Whether the network's log is on its way here and not here yet: api takes nothing of it and serves nothing of it. A
// removed device's move ends as it is asked, so a new device of the network waits for no more than its deletion.
func networkLogArriving(ctx context.Context, networkId server.Id) (bool, error) {
	arrival, err := GetNetworkLogArrival(ctx, networkId)
	if err != nil || !arrival.Stands() {
		return false, err
	}
	arrival, err = NetworkLogArrivalNow(ctx, networkId)
	return arrival.Stands(), err
}

// Whether a move stands as tx sees it, the network's row locked before the move's as each step locks them: what tx
// writes and any step of a move take turns.
func networkLogArrivalStandsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network WHERE network_id = $1 FOR NO KEY UPDATE`, networkId))
	arrival, err := scanNetworkLogArrival(tx.QueryRow(
		ctx,
		`SELECT `+networkLogArrivalColumns+` FROM network_log_arrival WHERE network_id = $1 FOR UPDATE`,
		networkId,
	), networkId)
	server.Raise(err)
	return networkLogArrivalOfLivingDeviceInTx(ctx, tx, arrival).Stands()
}

// Refuses an adoption that names no move while one stands: the device of the move stops at its own tip, and two logs
// would meet here.
func NetworkLogMoveStands(ctx context.Context, networkId server.Id) error {
	if !server.SidecarMg2Linked() {
		return nil
	}
	return networkLogArrivalStep(ctx, networkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		switch {
		case arrival.Clearing():
			return networkLogArrivalClearing()
		case arrival.Stands():
			return networkLogArrivalConflict(ConfigLogCodeMoveOther, nil, "a move of the network's log stands")
		}
		return nil
	})
}

// The network's move as each step finds it, a removed device's ended; nil without one.
func NetworkLogArrivalNow(ctx context.Context, networkId server.Id) (now *NetworkLogArrival, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, nil
	}
	returnErr = networkLogArrivalStep(ctx, networkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		now = arrival
		return nil
	})
	return
}

func networkLogArrivalClearing() *ConfigLogError {
	return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: errors.New("what an ended move left is being deleted")}
}

// The network's devices: each identity that is not revoked, with the client it is bound to now where that lives.
const networkLogDeviceFrom = `
	FROM sidecar_identity
	INNER JOIN LATERAL (
		SELECT sidecar_identity_binding.client_id
		FROM sidecar_identity_binding
		WHERE sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
		ORDER BY sidecar_identity_binding.generation DESC
		LIMIT 1
	) current ON true
	INNER JOIN network_client ON network_client.client_id = current.client_id AND network_client.active = true
	WHERE sidecar_identity.network_id = $1 AND sidecar_identity.revoke_time IS NULL
`

// arrival, or what it is once its device is gone from the network: ended, its tip kept where objects of it lie here.
func networkLogArrivalOfLivingDeviceInTx(ctx context.Context, tx server.PgTx, arrival *NetworkLogArrival) *NetworkLogArrival {
	if arrival == nil || arrival.State != NetworkLogArrivalReserved && arrival.State != NetworkLogArrivalWriting {
		return arrival
	}
	lives := false
	server.Raise(tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 `+networkLogDeviceFrom+` AND sidecar_identity.sidecar_id = $2)`,
		arrival.NetworkId,
		arrival.SidecarId,
	).Scan(&lives))
	if lives {
		return arrival
	}
	ended := *arrival
	ended.State = NetworkLogArrivalEnded
	if arrival.State == NetworkLogArrivalReserved {
		ended.SidecarId, ended.GenesisSha256, ended.Tip = server.Id{}, nil, nil
	}
	writeNetworkLogArrivalInTx(ctx, tx, &ended)
	return &ended
}

// Runs step in one transaction with the network's row locked and its move read, whether our servers hold its log
// beside it. A deleted network refuses. step refuses before its first write.
func networkLogArrivalStep(ctx context.Context, networkId server.Id, step func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error) (returnErr error) {
	if !server.SidecarMg2Linked() {
		return networkLogArrivalConflict(ConfigLogCodeMoveNotOpen, nil, "this binary takes no log over")
	}
	var refused *ConfigLogError
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			refused = nil
			exists := false
			err := tx.QueryRow(ctx, `SELECT true FROM network WHERE network_id = $1 FOR NO KEY UPDATE`, networkId).Scan(&exists)
			if errors.Is(err, pgx.ErrNoRows) {
				refused = networkLogArrivalConflict(ConfigLogCodeMoveUnknown, nil, "the network is gone")
				return
			}
			server.Raise(err)
			arrival, err := scanNetworkLogArrival(tx.QueryRow(
				ctx,
				`SELECT `+networkLogArrivalColumns+` FROM network_log_arrival WHERE network_id = $1 FOR UPDATE`,
				networkId,
			), networkId)
			server.Raise(err)
			hosted := false
			server.Raise(tx.QueryRow(
				ctx,
				`
					SELECT
						EXISTS (SELECT 1 FROM network_log_hosted WHERE network_id = $1) OR
						EXISTS (SELECT 1 FROM network_acl_head WHERE network_id = $1)
				`,
				networkId,
			).Scan(&hosted))
			if err := step(tx, networkLogArrivalOfLivingDeviceInTx(ctx, tx, arrival), hosted); !errors.As(err, &refused) {
				server.Raise(err)
			}
		}, server.TxReadCommitted)
	}); r != nil {
		return &ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: errors.New("network log arrival: the move did not write")}
	}
	if refused != nil {
		return refused
	}
	return nil
}

func writeNetworkLogArrivalInTx(ctx context.Context, tx server.PgTx, arrival *NetworkLogArrival) {
	arrival.StateTime = server.NowUtc()
	var sidecarId *server.Id
	var version *int64
	var chain []byte
	if arrival.SidecarId != (server.Id{}) {
		sidecarId = &arrival.SidecarId
	}
	if arrival.Tip != nil {
		n := int64(arrival.Tip.GetVersion())
		version, chain = &n, arrival.Tip.GetChain()
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_log_arrival (network_id, move_id, state, sidecar_id, genesis_sha256, version, chain, state_time)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (network_id) DO UPDATE
			SET move_id = EXCLUDED.move_id, state = EXCLUDED.state, sidecar_id = EXCLUDED.sidecar_id,
				genesis_sha256 = EXCLUDED.genesis_sha256, version = EXCLUDED.version, chain = EXCLUDED.chain,
				state_time = EXCLUDED.state_time
		`,
		arrival.NetworkId,
		arrival.MoveId,
		int16(arrival.State),
		sidecarId,
		arrival.GenesisSha256,
		version,
		chain,
		arrival.StateTime,
	))
}

// Reserves want, a move whose run was judged, or moves the tip it reserved: nothing of the log is written.
func reserveNetworkLogArrival(ctx context.Context, want *NetworkLogArrival) error {
	return networkLogArrivalStep(ctx, want.NetworkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		if err := networkLogArrivalReservable(arrival, hosted, want.MoveId, want.SidecarId); err != nil {
			return err
		}
		reserved := *want
		reserved.State = NetworkLogArrivalReserved
		writeNetworkLogArrivalInTx(ctx, tx, &reserved)
		return nil
	})
}

// Whether the device sidecarId may reserve the move moveId beside what stands; the zero moveId is a look, which reserves
// nothing and only asks whether another move is in the way.
func networkLogArrivalReservable(arrival *NetworkLogArrival, hosted bool, moveId server.Id, sidecarId server.Id) error {
	switch {
	case arrival != nil && arrival.State == NetworkLogArrivalAdopted:
		return networkLogArrivalConflict(ConfigLogCodeAdopted, arrival.Tip, "the log is here")
	case hosted:
		return networkLogArrivalConflict(ConfigLogCodeAdopted, nil, "our servers hold a log of the network")
	case arrival == nil:
		return nil
	case arrival.Clearing() && (moveId != server.Id{}):
		return networkLogArrivalClearing()
	case arrival.State == NetworkLogArrivalEnded:
		if arrival.MoveId == moveId {
			return networkLogArrivalConflict(ConfigLogCodeMoveEnded, nil, "the move was given up")
		}
		return nil
	case arrival.SidecarId != sidecarId || moveId != (server.Id{}) && arrival.MoveId != moveId:
		return networkLogArrivalConflict(ConfigLogCodeMoveOther, nil, "another move of the network stands")
	case arrival.State == NetworkLogArrivalWriting && moveId != (server.Id{}):
		return networkLogArrivalConflict(ConfigLogCodeMoveWriting, arrival.Tip, "the log is being written")
	}
	return nil
}

// Marks that want is being written, before its first object is: want is the run the device hands over, which has to be
// the one reserved. adopted is true where the log is here already, by this same move.
func beginNetworkLogArrival(ctx context.Context, want *NetworkLogArrival) (adopted bool, returnErr error) {
	returnErr = networkLogArrivalStep(ctx, want.NetworkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		adopted = false
		switch {
		case arrival == nil:
			return networkLogArrivalConflict(ConfigLogCodeMoveUnknown, nil, "no move was reserved")
		case arrival.MoveId != want.MoveId:
			return networkLogArrivalConflict(ConfigLogCodeMoveOther, nil, "another move of the network stands")
		case arrival.State == NetworkLogArrivalEnded:
			return networkLogArrivalConflict(ConfigLogCodeMoveEnded, nil, "the move was given up")
		case arrival.SidecarId != want.SidecarId:
			return &ConfigLogError{Status: http.StatusForbidden, Code: "config_unadmitted", Err: errors.New("another device reserved the move")}
		case !bytes.Equal(arrival.GenesisSha256, want.GenesisSha256) || !equalConfigLogHandbackPin(arrival.Tip, want.Tip):
			return networkLogArrivalConflict(ConfigLogCodeTipMoved, arrival.Tip, "the run ends at another tip than the reserved one")
		case arrival.State == NetworkLogArrivalAdopted:
			adopted = true
			return nil
		case hosted:
			return networkLogArrivalConflict(ConfigLogCodeAdopted, nil, "our servers hold a log of the network")
		}
		writing := *arrival
		writing.State = NetworkLogArrivalWriting
		writeNetworkLogArrivalInTx(ctx, tx, &writing)
		return nil
	})
	return
}

// Ends the writing of moveId's log at pin: from this commit on our servers hold the network's log. The head, the mark
// that we hold it and the move's state are one transaction.
func finishNetworkLogArrival(ctx context.Context, networkId server.Id, moveId server.Id, pin *bridge.AuthPin, hasDocument bool) error {
	err := networkLogArrivalStep(ctx, networkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		if arrival == nil || arrival.MoveId != moveId || !equalConfigLogHandbackPin(arrival.Tip, pin) {
			return networkLogArrivalConflict(ConfigLogCodeMoveUnknown, nil, "the move is gone")
		}
		if arrival.State == NetworkLogArrivalAdopted {
			return nil
		}
		if arrival.State != NetworkLogArrivalWriting {
			return networkLogArrivalConflict(ConfigLogCodeMoveUnknown, nil, "the move is not being written")
		}
		if _, err := AdvanceNetworkAclHeadInTx(ctx, tx, networkId, pin.GetVersion(), pin.GetChain(), hasDocument); err != nil {
			return err
		}
		adopted := *arrival
		adopted.State = NetworkLogArrivalAdopted
		writeNetworkLogArrivalInTx(ctx, tx, &adopted)
		return nil
	})
	// what this process answered while the log was on its way
	networkDowngradeGraceSnapshotLocal.forget(networkId)
	return err
}

// Gives moveId up, or whatever move stands with a nil moveId. nil is a yes that holds: api took nothing of the log, and
// takes nothing of that move from now on, so the device may append again. While the log is being written, and once it is
// here, the answer is a 409 with the tip: the same adoption again ends it.
func EndNetworkLogArrival(ctx context.Context, networkId server.Id, moveId *server.Id) error {
	return networkLogArrivalStep(ctx, networkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		switch {
		case arrival != nil && arrival.State == NetworkLogArrivalAdopted:
			return networkLogArrivalConflict(ConfigLogCodeAdopted, arrival.Tip, "the log is here")
		case hosted:
			head, err := getNetworkAclHeadInTx(ctx, tx, networkId)
			if err != nil {
				return err
			}
			var tip *bridge.AuthPin
			if head != nil {
				tip = &bridge.AuthPin{Version: head.Version, Chain: head.Chain}
			}
			return networkLogArrivalConflict(ConfigLogCodeAdopted, tip, "our servers hold a log of the network")
		case arrival != nil && arrival.State == NetworkLogArrivalWriting:
			return networkLogArrivalConflict(ConfigLogCodeMoveWriting, arrival.Tip, "the log is being written")
		case arrival == nil && moveId == nil:
			return nil
		case arrival.Clearing():
			// its row says what is left to delete
			if moveId != nil && arrival.MoveId != *moveId {
				return networkLogArrivalClearing()
			}
			return nil
		case arrival != nil && arrival.State == NetworkLogArrivalReserved && moveId != nil && arrival.MoveId != *moveId:
			return networkLogArrivalConflict(ConfigLogCodeMoveOther, nil, "another move of the network stands")
		}
		ended := &NetworkLogArrival{NetworkId: networkId, State: NetworkLogArrivalEnded}
		if moveId != nil {
			// its reservation may still be on its way
			ended.MoveId = *moveId
		} else {
			ended.MoveId = arrival.MoveId
		}
		writeNetworkLogArrivalInTx(ctx, tx, ended)
		return nil
	})
}

// How long after a half written move ended its objects are deleted: past the longest a write of it can still run
// (configLogAdoptWriteMaxTime), which then finds the move ended and writes no head.
const networkLogArrivalClearAfter = 2*configLogAdoptWriteMaxTime + time.Minute

// The job that deletes what a half written move left, nil where nothing is left: the same request each time, so a second
// one coalesces with the first.
func NetworkLogArrivalClearRequest(arrival *NetworkLogArrival) *sidecar.TaskRequest {
	if !arrival.Clearing() {
		return nil
	}
	startTime := arrival.StateTime.Add(networkLogArrivalClearAfter)
	args := &DeletedNetworkStorageArgs{Stage: DeletedNetworkStorageStageArrival, NetworkId: arrival.NetworkId, StartMs: startTime.UnixMilli()}
	return args.Request(startTime, DefaultDeletedNetworkStorageSettings().RunMaxTime)
}

// The deletions that half written moves still need, for the hourly look: a move whose device was removed ends here even
// where nobody asks for it again.
func NetworkLogArrivalClearRequests(ctx context.Context, limit int) (requests []*sidecar.TaskRequest, returnErr error) {
	if !server.SidecarMg2Linked() {
		return nil, nil
	}
	networkIds := []server.Id{}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT network_id FROM network_log_arrival
					WHERE state = $1 OR state = $2 AND version IS NOT NULL
					ORDER BY state_time
					LIMIT $3
				`,
				int16(NetworkLogArrivalWriting),
				int16(NetworkLogArrivalEnded),
				limit,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var networkId server.Id
					server.Raise(result.Scan(&networkId))
					networkIds = append(networkIds, networkId)
				}
			})
		})
	}); r != nil {
		return nil, errors.New("network log arrival: the moves did not read")
	}
	for _, networkId := range networkIds {
		arrival, err := NetworkLogArrivalNow(ctx, networkId)
		if err != nil {
			// its next hour
			returnErr = err
			continue
		}
		if request := NetworkLogArrivalClearRequest(arrival); request != nil {
			requests = append(requests, request)
		}
	}
	return
}

// Whether what the ended move moveId left here may be deleted now, asked before every page of it. Where our servers
// hold a log of the network it may not, since that log lies under the same keys: then nothing is left of the move, and
// its row says so.
func NetworkLogArrivalMayClear(ctx context.Context, networkId server.Id, moveId server.Id) (may bool, returnErr error) {
	returnErr = networkLogArrivalStep(ctx, networkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		may = false
		if !arrival.Clearing() || arrival.MoveId != moveId {
			return nil
		}
		if hosted {
			writeNetworkLogArrivalInTx(ctx, tx, &NetworkLogArrival{NetworkId: networkId, MoveId: moveId, State: NetworkLogArrivalEnded})
			return nil
		}
		may = true
		return nil
	})
	return
}

// Says that nothing of the ended move moveId lies here any more, so another log may come.
func NetworkLogArrivalCleared(ctx context.Context, networkId server.Id, moveId server.Id) error {
	return networkLogArrivalStep(ctx, networkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		if arrival.Clearing() && arrival.MoveId == moveId {
			writeNetworkLogArrivalInTx(ctx, tx, &NetworkLogArrival{NetworkId: networkId, MoveId: moveId, State: NetworkLogArrivalEnded})
		}
		return nil
	})
}

// Whether tx sees a log of the network half written: the move's row is locked, so an adoption that marks its writing
// after this read finds the network gone.
func networkLogArrivalWritingInTx(ctx context.Context, tx server.PgTx, networkId server.Id) bool {
	arrival, err := scanNetworkLogArrival(tx.QueryRow(
		ctx,
		`SELECT `+networkLogArrivalColumns+` FROM network_log_arrival WHERE network_id = $1 FOR UPDATE`,
		networkId,
	), networkId)
	server.Raise(err)
	return arrival != nil && arrival.State == NetworkLogArrivalWriting || arrival.Clearing()
}

// Whether a move of a log to our servers can be made now: sidecar.yml's storage_move is on.
func NetworkLogMoveOpen() bool {
	return server.SidecarMg1Linked() && server.SidecarMg2Linked() && server.CurrentSidecarConfig().StorageMove()
}

// The limits with whether a move here is open, as GET /sidecar/limits answers them.
func NetworkLogMoveLimits(limits *sidecar.QuotaLimits) *sidecar.QuotaLimits {
	if limits == nil || !NetworkLogMoveOpen() {
		return limits
	}
	open := *limits
	open.StorageMoveOpen = true
	return &open
}

// What a look at a log found.
type ConfigLogMoveLook struct {
	Tip *bridge.AuthPin
	// The current clients of the network's devices that live and do not stand fully admitted in the log under their own
	// key: once the log is here, our servers know them no longer. Each is let in or removed first.
	MissingClientIds []server.Id
}

// Judges adoption as the log of a device that moves it here, writing nothing: designated wants the hosted designation of
// the caller's own store at the tip, by which every other device finds what has not arrived yet.
func (self *ConfigLogSequencer) judgeMove(ctx context.Context, networkId server.Id, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller, designated bool) (*sidecar.ConfigAdoptedRun, *ConfigLogMoveLook, error) {
	run, genesis, err := self.verifyMove(networkId, adoption, caller)
	if err != nil {
		return nil, nil, err
	}
	if err := caller.CheckGenesis(genesis); err != nil {
		return nil, nil, err
	}
	state := run.State()
	if err := configLogAdoptUploader(state, caller.SidecarId, self.now()); err != nil {
		return nil, nil, err
	}
	if !bytes.Equal(state.SidecarRow(caller.SidecarId).GetMemberId(), genesis.GetOwnerMemberId()) {
		return nil, nil, configLogAdoptRefused(errors.New("a move comes from a device of the log's Owner"))
	}
	if designated {
		if source, ok := state.HostedStorageSource(); !ok || source.SidecarId != caller.SidecarId {
			return nil, nil, configLogAdoptRefused(errors.New("no hosted designation of the caller's store stands at the tip"))
		}
	}
	missing, err := networkDevicesMissingIn(ctx, networkId, state)
	if err != nil {
		return nil, nil, configLogHandbackUnavailable(nil, err)
	}
	return run, &ConfigLogMoveLook{Tip: run.Tip(), MissingClientIds: missing}, nil
}

// The run of adoption by its own bytes: an upgrade's whole log from its Genesis, which names this network.
func (self *ConfigLogSequencer) verifyMove(networkId server.Id, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller) (*sidecar.ConfigAdoptedRun, *bridge.Genesis, error) {
	if adoption == nil || caller == nil || caller.SidecarId == (sidecar.Id{}) || caller.CheckGenesis == nil ||
		len(adoption.Genesis) == 0 || len(adoption.Entries) == 0 {
		return nil, nil, &ConfigLogError{Status: http.StatusBadRequest, Code: "bad_request", Err: errors.New("a move carries its log and names its caller")}
	}
	genesis, err := configLogAdoptGenesis(networkId, adoption.Genesis)
	if err != nil {
		return nil, nil, configLogAdoptRefused(err)
	}
	run, err := self.Core().VerifyConfigHandoff(adoption.Genesis, adoption.Entries, adoption.Rows, adoption.ConfigPushes)
	if err != nil {
		return nil, nil, configLogAdoptRefused(err)
	}
	return run, genesis, nil
}

// Whether a move of the caller's device could be reserved beside what stands: before the person agreed, nothing of the
// log is asked for (owner decision 1348). Nothing is written.
//
// A log that went home from here comes back by its hand-back and reserves nothing (Adopt), so its copy is in nobody's way.
func NetworkLogMoveCheck(ctx context.Context, networkId server.Id, sidecarId server.Id) error {
	released, err := NetworkLogReleased(ctx, networkId)
	if err != nil {
		return configLogHandbackUnavailable(nil, err)
	}
	if released {
		return nil
	}
	return networkLogArrivalStep(ctx, networkId, func(tx server.PgTx, arrival *NetworkLogArrival, hosted bool) error {
		return networkLogArrivalReservable(arrival, hosted, server.Id{}, sidecarId)
	})
}

// Whether api would take the log, and which devices are in the way, after the person agreed and before the device
// designates or stops anything. Nothing is written.
func (self *ConfigLogSequencer) CheckMove(ctx context.Context, networkId server.Id, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller) (*ConfigLogMoveLook, error) {
	_, look, err := self.judgeMove(ctx, networkId, adoption, caller, false)
	if err != nil {
		return nil, err
	}
	if err := NetworkLogMoveCheck(ctx, networkId, server.Id(caller.SidecarId)); err != nil {
		return nil, err
	}
	return look, nil
}

// Judges the log and reserves its tip for moveId. Refused while a device is missing in it.
func (self *ConfigLogSequencer) ReserveMove(ctx context.Context, networkId server.Id, moveId server.Id, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller) (*ConfigLogMoveLook, error) {
	_, look, err := self.judgeMove(ctx, networkId, adoption, caller, true)
	if err != nil {
		return nil, err
	}
	if 0 < len(look.MissingClientIds) {
		refused := networkLogArrivalConflict(ConfigLogCodeMoveDevices, look.Tip, "devices of the network do not stand in its log")
		refused.MissingClientIds = look.MissingClientIds
		return nil, refused
	}
	if err := reserveNetworkLogArrival(ctx, &NetworkLogArrival{
		NetworkId:     networkId,
		MoveId:        moveId,
		SidecarId:     server.Id(caller.SidecarId),
		GenesisSha256: configLogGenesisSha256(adoption.Genesis),
		Tip:           look.Tip,
	}); err != nil {
		return nil, err
	}
	return look, nil
}

// Takes the log whose tip moveId reserved, after its device stopped it there. The reservation is all that is asked: the
// tip's chain holds every byte that was judged then. A failure on the way is a 503, and the same call finishes it; once
// the log is here, the same call answers its tip again.
func (self *ConfigLogSequencer) AdoptMove(ctx context.Context, networkId server.Id, moveId server.Id, adoption *ConfigLogAdoption, caller *ConfigLogAdoptCaller) (*bridge.AuthPin, error) {
	run, _, err := self.verifyMove(networkId, adoption, caller)
	if err != nil {
		return nil, err
	}
	tip := run.Tip()
	adopted, err := beginNetworkLogArrival(ctx, &NetworkLogArrival{
		NetworkId:     networkId,
		MoveId:        moveId,
		SidecarId:     server.Id(caller.SidecarId),
		GenesisSha256: configLogGenesisSha256(adoption.Genesis),
		Tip:           tip,
	})
	if err != nil {
		return nil, err
	}
	if adopted {
		return tip, nil
	}
	if err := self.writeAdoption(ctx, networkId, run, func(ctx context.Context, pin *bridge.AuthPin, hasDocument bool) error {
		return finishNetworkLogArrival(ctx, networkId, moveId, pin, hasDocument)
	}); err != nil {
		return nil, err
	}
	self.adoptedCache(ctx, networkId, run, adoption.Entries)
	if self.settings.Effects != nil {
		// whom the log removed while the device held it
		self.settings.Effects(context.WithoutCancel(ctx), networkId, false)
	}
	return tip, nil
}

func configLogGenesisSha256(signedGenesis []byte) []byte {
	sum := sha256.Sum256(signedGenesis)
	return sum[:]
}

// The digest of the Genesis of the log our servers hold of the network, nil where none reads.
func (self *ConfigLogSequencer) GenesisSha256(ctx context.Context, networkId server.Id) ([]byte, error) {
	read, err := self.Read(ctx, networkId, 0)
	if errors.Is(err, ErrConfigLogGenesisMissing) {
		return nil, nil
	}
	if err != nil || len(read.SignedGenesis) == 0 {
		return nil, err
	}
	return configLogGenesisSha256(read.SignedGenesis), nil
}

// A living device of a network as our servers know it: its current client, the key it is bound with, and the name it has
// in the network's list of devices.
type NetworkLogDevice struct {
	ClientId          server.Id
	SidecarId         server.Id
	IdentityPublicKey []byte
	DeviceName        string
	DeviceSpec        string
}

// The one of devices that holds the network's log on its own storage, as far as our servers know it: the device whose
// move stands, else the only one beside callerClientId, which asks because it holds none. nil where several may.
func NetworkLogHolder(devices []*NetworkLogDevice, arrival *NetworkLogArrival, callerClientId *server.Id) (holder *NetworkLogDevice) {
	if arrival != nil && (arrival.State == NetworkLogArrivalReserved || arrival.State == NetworkLogArrivalWriting) {
		for _, device := range devices {
			if device.SidecarId == arrival.SidecarId {
				return device
			}
		}
	}
	for _, device := range devices {
		if callerClientId != nil && device.ClientId == *callerClientId {
			continue
		}
		if holder != nil {
			return nil
		}
		holder = device
	}
	return
}

// The network's devices that live, untagged and lasting, in their identities' order: those that have to stand in a log
// before it moves here.
func GetNetworkLogDevices(ctx context.Context, networkId server.Id) (devices []*NetworkLogDevice, returnErr error) {
	devices = []*NetworkLogDevice{}
	owner := ``
	if server.SidecarMg0Linked() {
		owner = ` AND NOT EXISTS (
			SELECT 1 FROM network_client_owner
			WHERE network_client_owner.client_id = current.client_id AND (network_client_owner.tagged OR network_client_owner.ephemeral)
		)`
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						sidecar_identity.sidecar_id, sidecar_identity.identity_public_key, current.client_id,
						COALESCE((SELECT device.device_name FROM device WHERE device.device_id = network_client.device_id), ''),
						COALESCE((SELECT device.device_spec FROM device WHERE device.device_id = network_client.device_id), '')
				`+networkLogDeviceFrom+owner+`
					ORDER BY sidecar_identity.create_time, sidecar_identity.sidecar_id
				`,
				networkId,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					device := &NetworkLogDevice{}
					server.Raise(result.Scan(&device.SidecarId, &device.IdentityPublicKey, &device.ClientId, &device.DeviceName, &device.DeviceSpec))
					devices = append(devices, device)
				}
			})
		})
	}); r != nil {
		return nil, errors.New("the network's devices did not read")
	}
	return
}

// The devices that the network's log with us names as a source of its storage, in the order they move in: a designation
// that stands. The act that goes on without a lost device ends its own (owner decision 1292). ownersDevice says whether
// askerId is an Owner's device by that Owner's own consent.
func (self *ConfigLogSequencer) HostedStorageSources(ctx context.Context, networkId server.Id, askerId server.Id) (sources []server.Id, ownersDevice bool, returnErr error) {
	state, err := self.Core().State(ctx, sidecar.Id(networkId))
	if err != nil {
		return nil, false, configLogCoreReadError(err)
	}
	sources = []server.Id{}
	if state != nil {
		for _, source := range state.HostedStorageSources() {
			sources = append(sources, server.Id(source.SidecarId))
		}
		ownersDevice = askerId != (server.Id{}) && state.OwnersOwnDevice(sidecar.Id(askerId), server.NowUtc())
	}
	return
}

// A device of the network and when we last heard from it.
type NetworkLogDeviceHeard struct {
	SidecarId  server.Id
	ClientId   server.Id
	DeviceName string
	DeviceSpec string
	// Now where it is connected, else when its last connection ended or it last signed in.
	HeardTime time.Time
}

// When we last heard from each of sidecarIds that is the network's, by its current client, a removed device's too.
func GetNetworkLogDevicesHeard(ctx context.Context, networkId server.Id, sidecarIds []server.Id) (heard map[server.Id]*NetworkLogDeviceHeard, returnErr error) {
	heard = map[server.Id]*NetworkLogDeviceHeard{}
	if len(sidecarIds) == 0 {
		return
	}
	now := server.NowUtc()
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`
					SELECT
						sidecar_identity.sidecar_id, current.client_id,
						COALESCE((SELECT device.device_name FROM device WHERE device.device_id = network_client.device_id), ''),
						COALESCE((SELECT device.device_spec FROM device WHERE device.device_id = network_client.device_id), ''),
						network_client.auth_time,
						EXISTS (
							SELECT 1 FROM network_client_connection
							WHERE network_client_connection.client_id = current.client_id AND network_client_connection.connected
						),
						(
							SELECT MAX(COALESCE(network_client_connection.disconnect_time, network_client_connection.connect_time))
							FROM network_client_connection
							WHERE network_client_connection.client_id = current.client_id
						)
					FROM sidecar_identity
					INNER JOIN LATERAL (
						SELECT sidecar_identity_binding.client_id
						FROM sidecar_identity_binding
						WHERE sidecar_identity_binding.sidecar_id = sidecar_identity.sidecar_id
						ORDER BY sidecar_identity_binding.generation DESC
						LIMIT 1
					) current ON true
					INNER JOIN network_client ON network_client.client_id = current.client_id
					WHERE sidecar_identity.network_id = $1 AND sidecar_identity.sidecar_id = ANY($2::uuid[])
				`,
				networkId,
				sidecarIds,
			)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					device := &NetworkLogDeviceHeard{}
					connected := false
					var endTime *time.Time
					server.Raise(result.Scan(&device.SidecarId, &device.ClientId, &device.DeviceName, &device.DeviceSpec, &device.HeardTime, &connected, &endTime))
					switch {
					case connected:
						device.HeardTime = now
					case endTime != nil && device.HeardTime.Before(*endTime):
						device.HeardTime = *endTime
					}
					heard[device.SidecarId] = device
				}
			})
		})
	}); r != nil {
		return nil, errors.New("when the network's devices were heard did not read")
	}
	return
}

// The current clients of the network's devices that do not stand fully admitted in state.
func networkDevicesMissingIn(ctx context.Context, networkId server.Id, state *sidecar.ConfigState) ([]server.Id, error) {
	devices, err := GetNetworkLogDevices(ctx, networkId)
	if err != nil {
		return nil, err
	}
	missing := []server.Id{}
	for _, device := range devices {
		if !configLogDeviceStands(state, sidecar.Id(device.SidecarId), device.IdentityPublicKey) {
			missing = append(missing, device.ClientId)
		}
	}
	return missing, nil
}

// Whether the device stands fully admitted in state under its key: not revoked, not parked, and more than paired.
func configLogDeviceStands(state *sidecar.ConfigState, sidecarId sidecar.Id, identityPublicKey []byte) bool {
	row := state.SidecarRow(sidecarId)
	return row != nil && row.GetRevokedAt() == 0 && row.GetParkedAt() == 0 &&
		row.GetCapabilities()&uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_PAIRED) == 0 &&
		state.IdentityKeyMatches(sidecarId, identityPublicKey)
}

// Whether the network ever bound the device sidecarId under identityPublicKey, a removed device's identity included:
// what ties a Genesis that another device signed to the network.
func NetworkBoundSidecarKey(ctx context.Context, networkId server.Id, sidecarId server.Id, identityPublicKey []byte) (bound bool, returnErr error) {
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`
					SELECT EXISTS (
						SELECT 1 FROM sidecar_identity
						WHERE sidecar_id = $2 AND network_id = $1 AND identity_public_key = $3
					)
				`,
				networkId,
				sidecarId,
				identityPublicKey,
			).Scan(&bound))
		})
	}); r != nil {
		return false, errors.New("the device's key did not read")
	}
	return
}
