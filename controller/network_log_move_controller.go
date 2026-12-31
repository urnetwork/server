package controller

// The move of a network's log and storage from its own devices to our servers (DESIGN.md §7.9's upgrade row, §11.13.1's
// moves row; owner decision 1322; plan/STORE-MOVE.md).
//
// POST /network/config/adopt's steps, before the adoption itself (NetworkConfigAdopt with move_id):
//
//	check    without a log, before the person agreed: what our servers know of the devices and what the storage costs.
//	         With the log, after: whether api would take it, and which devices do not stand in it. Writes nothing
//	reserve  judges the log and reserves its tip for move_id. The device stops there and hands it over
//	cancel   gives the move up; only a 200 lets the device append again
//	state    where the move stands
//
// and POST and GET /network/storage/move, what each device last told of its progress. The rules are the model's
// (network_log_arrival.go, network_storage_move.go).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	coremodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecarhost"
)

// The steps of NetworkConfigAdoptArgs.Step.
const (
	NetworkLogMoveStepCheck   = "check"
	NetworkLogMoveStepReserve = "reserve"
	NetworkLogMoveStepCancel  = "cancel"
	NetworkLogMoveStepState   = "state"
)

// The answer to an adoption and to a move's steps.
type NetworkConfigAdoptResult struct {
	// the tip adopted, judged or reserved
	N     uint64 `json:"n,omitempty"`
	Chain []byte `json:"chain,omitempty"`

	// check with a log: the clients of the devices that do not stand in it
	Missing []server.Id `json:"missing,omitempty"`
	// check
	Devices           []*NetworkLogMoveDevice `json:"devices,omitempty"`
	IncludedByteCount int64                   `json:"included_byte_count,omitempty"`
	MissingNanoUsd    int64                   `json:"missing_nano_usd,omitempty"`
	MonthNanoUsdPerGb int64                   `json:"month_nano_usd_per_gb,omitempty"`

	// state
	State         string                  `json:"state,omitempty"`
	MoveId        *server.Id              `json:"move_id,omitempty"`
	Tip           *NetworkConfigPinResult `json:"tip,omitempty"`
	GenesisSha256 []byte                  `json:"genesis_sha256,omitempty"`
}

type NetworkLogMoveDevice struct {
	ClientId  server.Id `json:"client_id"`
	SidecarId server.Id `json:"sidecar_id"`
	// Its identity key's hash as a log's row holds it (bridge.SigningKeyHash): the device that moves the log compares the
	// two, and takes one whose key is another for a device that nobody let in.
	IdentityKeySha256 []byte `json:"identity_key_sha256"`
}

func listedNetworkLogMoveDevice(device *model.NetworkLogDevice) *NetworkLogMoveDevice {
	identityKeySha256 := bridge.SigningKeyHash(device.IdentityPublicKey)
	return &NetworkLogMoveDevice{
		ClientId:          device.ClientId,
		SidecarId:         device.SidecarId,
		IdentityKeySha256: identityKeySha256[:],
	}
}

func networkLogMoveUnavailable(err error) error {
	return &model.ConfigLogError{Status: http.StatusServiceUnavailable, Code: "unavailable", Err: err}
}

// An error where this binary links no table of bound devices or of moves: nobody here can say whose device calls or where
// its storage is, which is unavailable and no refusal.
func networkLogMoveLinked() error {
	if !server.SidecarMg1Linked() || !server.SidecarMg2Linked() {
		return networkLogMoveUnavailable(errors.New("this binary links no moves of a network's storage"))
	}
	return nil
}

// Ends a removed device's move, and queues the deletion of what it left half written. Asked again after each call that
// such a move may be in the way of, and each hour by taskworker, so a queue that failed once is made up for.
func networkLogMoveClear(ctx context.Context, networkId server.Id) {
	arrival, err := model.GetNetworkLogArrival(ctx, networkId)
	if err == nil && arrival.Stands() {
		arrival, err = model.NetworkLogArrivalNow(ctx, networkId)
	}
	if err != nil {
		glog.Warningf("[config]%s: the move did not read: %v\n", networkId, err)
		return
	}
	request := model.NetworkLogArrivalClearRequest(arrival)
	if request == nil {
		return
	}
	if r := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(sidecarhost.ScheduleInTx(ctx, tx, request))
		})
	}); r != nil {
		glog.Errorf("[config]%s: what an ended move left is not queued for deletion: %v\n", networkId, r)
	}
}

func networkLogMoveStep(args *NetworkConfigAdoptArgs, clientSession *session.ClientSession) (*NetworkConfigAdoptResult, error) {
	defer networkLogMoveClear(clientSession.Ctx, clientSession.ByJwt.NetworkId)
	switch args.Step {
	case NetworkLogMoveStepCheck:
		return networkLogMoveCheck(args, clientSession)
	case NetworkLogMoveStepReserve:
		return networkLogMoveReserve(args, clientSession)
	case NetworkLogMoveStepCancel:
		if _, ok := configOwnerMember(clientSession); !ok {
			return nil, configUnadmitted("a move is given up by the network's owner")
		}
		if err := model.EndNetworkLogArrival(clientSession.Ctx, clientSession.ByJwt.NetworkId, args.MoveId); err != nil {
			return nil, err
		}
		return &NetworkConfigAdoptResult{}, nil
	case NetworkLogMoveStepState:
		return networkLogMoveState(args, clientSession)
	}
	return nil, fmt.Errorf("%d Unknown step.", http.StatusBadRequest)
}

// The device a move starts from: one of the network's owner, where moving is open.
func networkLogMoveDevice(clientSession *session.ClientSession) (server.Id, error) {
	if !model.NetworkLogMoveOpen() {
		return server.Id{}, &model.ConfigLogError{Status: http.StatusConflict, Code: model.ConfigLogCodeMoveNotOpen, Err: errors.New("no log moves to our servers here")}
	}
	sidecarId, err := configLogHandoverDevice(clientSession)
	if err != nil {
		return server.Id{}, err
	}
	if _, ok := configOwnerMember(clientSession); !ok {
		return server.Id{}, configUnadmitted("a move comes from a device of the network's owner")
	}
	return sidecarId, nil
}

// The caller as the model judges it: the genesis names the network's owner, and a device this network once bound with
// the genesis's own key. It need not be the caller's: another device of the owner's may hold the log by now.
func configLogMoveCaller(clientSession *session.ClientSession, sidecarId server.Id) *model.ConfigLogAdoptCaller {
	return &model.ConfigLogAdoptCaller{
		SidecarId: sidecar.Id(sidecarId),
		CheckGenesis: func(genesis *bridge.Genesis) error {
			if !configGenesisOwner(clientSession, genesis) {
				return configUnadmitted("a moved log's genesis names the network's owner")
			}
			genesisSidecarId, err := server.IdFromBytes(genesis.GetOwnerSidecarId())
			if err != nil {
				return configUnadmitted("a moved log's genesis names a device")
			}
			bound, err := model.NetworkBoundSidecarKey(clientSession.Ctx, clientSession.ByJwt.NetworkId, genesisSidecarId, genesis.GetOwnerIdentityPublicKey())
			if err != nil {
				return networkLogMoveUnavailable(err)
			}
			if !bound {
				return configUnadmitted("a moved log's genesis names a device that the network bound")
			}
			return nil
		},
	}
}

func networkLogMoveCheck(args *NetworkConfigAdoptArgs, clientSession *session.ClientSession) (*NetworkConfigAdoptResult, error) {
	if args.ByteCount < 0 || args.SeatCount < 0 {
		return nil, fmt.Errorf("%d A check carries counts.", http.StatusBadRequest)
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	sidecarId, err := networkLogMoveDevice(clientSession)
	if err != nil {
		return nil, err
	}
	result := &NetworkConfigAdoptResult{}
	if 0 < len(args.Genesis) || 0 < len(args.Entries) {
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			return nil, err
		}
		look, err := sequencer.CheckMove(ctx, networkId, configLogAdoptionOf(args, nil), configLogMoveCaller(clientSession, sidecarId))
		if err != nil {
			return nil, err
		}
		result.N, result.Chain, result.Missing = look.Tip.GetVersion(), look.Tip.GetChain(), look.MissingClientIds
	} else if err := model.NetworkLogMoveCheck(ctx, networkId, sidecarId); err != nil {
		return nil, err
	}
	devices, err := model.GetNetworkLogDevices(ctx, networkId)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	for _, device := range devices {
		result.Devices = append(result.Devices, listedNetworkLogMoveDevice(device))
	}
	credit, err := model.ReadNetworkStorageCredit(ctx, networkId, args.ByteCount, args.SeatCount)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	result.IncludedByteCount, result.MissingNanoUsd = credit.IncludedByteCount, credit.MissingNanoUsd
	result.MonthNanoUsdPerGb = coremodel.DefaultComputeLedgerSettings().StorageGbMonthNanoUsd
	return result, nil
}

func networkLogMoveReserve(args *NetworkConfigAdoptArgs, clientSession *session.ClientSession) (*NetworkConfigAdoptResult, error) {
	if args.MoveId == nil || *args.MoveId == (server.Id{}) {
		return nil, fmt.Errorf("%d A reservation names its move.", http.StatusBadRequest)
	}
	sidecarId, err := networkLogMoveDevice(clientSession)
	if err != nil {
		return nil, err
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	look, err := sequencer.ReserveMove(clientSession.Ctx, clientSession.ByJwt.NetworkId, *args.MoveId, configLogAdoptionOf(args, nil), configLogMoveCaller(clientSession, sidecarId))
	if err != nil {
		return nil, err
	}
	return &NetworkConfigAdoptResult{N: look.Tip.GetVersion(), Chain: look.Tip.GetChain()}, nil
}

// Where the move stands, for the owner and for each bound device. A network whose log our servers hold without a move
// reads adopted, with the head and that log's genesis: a device that finds an old store asks before it opens it.
func networkLogMoveState(args *NetworkConfigAdoptArgs, clientSession *session.ClientSession) (*NetworkConfigAdoptResult, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if _, ok := configOwnerMember(clientSession); !ok {
		if err := networkLogMoveLinked(); err != nil {
			return nil, err
		}
		if configClientSidecar(clientSession) == (server.Id{}) {
			return nil, configUnadmitted("a move is shown to the network's devices")
		}
	}
	head, err := model.GetNetworkAclHead(ctx, networkId)
	if err != nil && !errors.Is(err, model.ErrNetworkAclHeadUnavailable) {
		return nil, networkLogMoveUnavailable(err)
	}
	// after the head: a move adopted in between reads adopted
	arrival, err := model.NetworkLogArrivalNow(ctx, networkId)
	if err != nil {
		return nil, err
	}
	if head == nil && arrival == nil || head == nil && args.MoveId != nil && arrival.MoveId != *args.MoveId {
		return &NetworkConfigAdoptResult{}, nil
	}
	released := false
	if head != nil {
		if released, err = model.NetworkLogReleased(ctx, networkId); err != nil {
			return nil, networkLogMoveUnavailable(err)
		}
	}
	if head == nil || !released && arrival != nil && arrival.State == model.NetworkLogArrivalAdopted {
		result := &NetworkConfigAdoptResult{State: arrival.State.String(), MoveId: &arrival.MoveId, GenesisSha256: arrival.GenesisSha256}
		if arrival.Tip != nil {
			result.Tip = configPinResult(arrival.Tip)
		}
		return result, nil
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, err
	}
	genesisSha256, err := sequencer.GenesisSha256(ctx, networkId)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	state := model.NetworkLogArrivalAdopted.String()
	if released {
		// it stopped here, and a store of the network's own goes on with it
		state = model.NetworkLogReleasedState
	}
	return &NetworkConfigAdoptResult{
		State:         state,
		Tip:           &NetworkConfigPinResult{N: head.Version, Chain: head.Chain},
		GenesisSha256: genesisSha256,
	}, nil
}

// POST /network/storage/move: what the calling device tells of its own move, in place of what it told last.
type NetworkStorageMoveReportArgs struct {
	MigrationId server.Id `json:"migration_id"`
	State       string    `json:"state"`
	WaitsFor    string    `json:"waits_for"`
	// from our servers to the device, else from the device to them
	Home           bool  `json:"home,omitempty"`
	RepoCount      int64 `json:"repo_count"`
	MovedRepoCount int64 `json:"moved_repo_count"`
	ByteCount      int64 `json:"byte_count"`
	MovedByteCount int64 `json:"moved_byte_count"`
}

type NetworkStorageMoveReportResult struct {
}

func NetworkStorageMoveReport(args *NetworkStorageMoveReportArgs, clientSession *session.ClientSession) (*NetworkStorageMoveReportResult, error) {
	if err := networkLogMoveLinked(); err != nil {
		return nil, err
	}
	sidecarId := configClientSidecar(clientSession)
	if sidecarId == (server.Id{}) {
		return nil, configUnadmitted("a move is told by a bound device")
	}
	move := &model.NetworkStorageMove{
		SidecarId:      sidecarId,
		ClientId:       *clientSession.ByJwt.ClientId,
		MoveId:         args.MigrationId,
		State:          args.State,
		WaitsFor:       args.WaitsFor,
		Home:           args.Home,
		RepoCount:      args.RepoCount,
		MovedRepoCount: args.MovedRepoCount,
		ByteCount:      args.ByteCount,
		MovedByteCount: args.MovedByteCount,
	}
	if !move.Valid(model.DefaultNetworkStorageMoveSettings()) {
		return nil, fmt.Errorf("%d A move's report carries a known state and counts.", http.StatusBadRequest)
	}
	if err := model.ReportNetworkStorageMove(clientSession.Ctx, clientSession.ByJwt.NetworkId, move); err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	return &NetworkStorageMoveReportResult{}, nil
}

// Where a network's log is, and whether its files are taken (NetworkStorageMoveResult).
const (
	NetworkStorageMoveLogDevices = "devices"
	NetworkStorageMoveLogHosted  = "hosted"

	NetworkStorageMoveFilesUnpaid = "unpaid"
	NetworkStorageMoveFilesCredit = "credit"
	NetworkStorageMoveFilesGo     = "go"
)

type NetworkStorageMoveResult struct {
	Moves []*NetworkStorageMoveDevice `json:"moves"`
	Log   string                      `json:"log"`
	// the device that holds the log, where our servers know which; absent with several that may (model.NetworkLogHolder)
	LogClientId   *server.Id `json:"log_client_id,omitempty"`
	LogDeviceName string     `json:"log_device_name,omitempty"`
	LogPhone      bool       `json:"log_phone,omitempty"`
	Files         string     `json:"files"`
	NeedNanoUsd   int64      `json:"need_nano_usd"`
	// what the plan stores without credit, -1 for no end
	IncludedByteCount int64 `json:"included_byte_count"`
	MonthNanoUsdPerGb int64 `json:"month_nano_usd_per_gb"`
	// for an Owner's device alone, while the log names a device whose storage has still to come: when each of the
	// network's devices was last heard, beside our clock in unix milliseconds
	Now     int64                            `json:"now,omitempty"`
	Devices []*NetworkStorageMoveHeardDevice `json:"devices,omitempty"`
}

type NetworkStorageMoveHeardDevice struct {
	SidecarId  server.Id `json:"sidecar_id"`
	ClientId   server.Id `json:"client_id"`
	DeviceName string    `json:"device_name"`
	Phone      bool      `json:"phone"`
	Browser    bool      `json:"browser,omitempty"`
	HeardAt    int64     `json:"heard_at"`
}

type NetworkStorageMoveDevice struct {
	// the device's sidecar id where it told of no move: its storage has still to come, and it's lost
	MigrationId server.Id `json:"migration_id"`
	SidecarId   server.Id `json:"sidecar_id"`
	ClientId    server.Id `json:"client_id"`
	DeviceName  string    `json:"device_name"`
	Phone       bool      `json:"phone"`
	State       string    `json:"state"`
	WaitsFor    string    `json:"waits_for"`
	// from our servers to the device, else from the device to them
	Home           bool  `json:"home,omitempty"`
	RepoCount      int64 `json:"repo_count"`
	MovedRepoCount int64 `json:"moved_repo_count"`
	ByteCount      int64 `json:"byte_count"`
	MovedByteCount int64 `json:"moved_byte_count"`
	HeardAt        int64 `json:"heard_at"`
	Lost           bool  `json:"lost"`
	LostChanges    bool  `json:"lost_changes"`
}

// GET /network/storage/move, for a sign-in to the network and for each of its bound devices: another client, a third
// party's among them, reads no device's name.
func NetworkStorageMoveGet(clientSession *session.ClientSession) (*NetworkStorageMoveResult, error) {
	if err := networkLogMoveLinked(); err != nil {
		return nil, err
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	if clientSession.ByJwt.ClientId != nil && configClientSidecar(clientSession) == (server.Id{}) {
		return nil, configUnadmitted("the moves are shown to the network's devices")
	}
	moves, err := model.GetNetworkStorageMoves(ctx, networkId)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	local, _, err := model.NetworkLogLocal(ctx, networkId)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	if !local {
		// a log that went home stays there when the network pays again, until it comes back
		if local, err = model.NetworkLogReleased(ctx, networkId); err != nil {
			return nil, networkLogMoveUnavailable(err)
		}
	}
	credit, err := model.ReadNetworkStorageCredit(ctx, networkId, 0, 0)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	result := &NetworkStorageMoveResult{
		Moves:             []*NetworkStorageMoveDevice{},
		Log:               NetworkStorageMoveLogHosted,
		Files:             NetworkStorageMoveFilesGo,
		NeedNanoUsd:       credit.MissingNanoUsd,
		IncludedByteCount: credit.IncludedByteCount,
		MonthNanoUsdPerGb: coremodel.DefaultComputeLedgerSettings().StorageGbMonthNanoUsd,
	}
	devices, err := model.GetNetworkLogDevices(ctx, networkId)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	if local {
		result.Log = NetworkStorageMoveLogDevices
		arrival, err := model.GetNetworkLogArrival(ctx, networkId)
		if err != nil {
			return nil, networkLogMoveUnavailable(err)
		}
		if holder := model.NetworkLogHolder(devices, arrival, clientSession.ByJwt.ClientId); holder != nil {
			result.LogClientId, result.LogDeviceName, result.LogPhone = &holder.ClientId, holder.DeviceName, networkStorageMovePhone(holder.DeviceSpec)
		}
	}
	switch credit.Move().Wait {
	case sidecar.QuotaStorageMoveWaitPayment:
		result.Files = NetworkStorageMoveFilesUnpaid
	case sidecar.QuotaStorageMoveWaitCredit:
		result.Files = NetworkStorageMoveFilesCredit
	}
	now := server.NowUtc()
	lostTime := now.Add(-model.DefaultNetworkStorageMoveSettings().LostAfter)
	sources, ownersDevice, sourcesErr := networkStorageMoveSources(clientSession, local, 0 < len(moves))
	isGone := func(sidecarId server.Id) bool {
		return !slices.ContainsFunc(devices, func(device *model.NetworkLogDevice) bool { return device.SidecarId == sidecarId })
	}
	for _, move := range moves {
		// a removed device tells nothing more. What it had not moved is lost, and the page asks whether to go on without
		// it for as long as the log names it as a source: with no log here, or once the person went on, it asks no more
		lost := false
		if move.State != model.NetworkStorageMoveStateDone {
			gone := isGone(move.SidecarId)
			if gone && sourcesErr != nil {
				return nil, networkLogMoveUnavailable(sourcesErr)
			}
			if gone && (move.Home || !slices.Contains(sources, move.SidecarId)) {
				continue
			}
			// what comes home is still with us, so nothing of it is lost with a silent device
			lost = !move.Home && (gone || move.HeardTime.Before(lostTime))
		}
		result.Moves = append(result.Moves, &NetworkStorageMoveDevice{
			MigrationId:    move.MoveId,
			SidecarId:      move.SidecarId,
			ClientId:       move.ClientId,
			DeviceName:     move.DeviceName,
			Phone:          networkStorageMovePhone(move.DeviceSpec),
			State:          move.State,
			WaitsFor:       move.WaitsFor,
			Home:           move.Home,
			RepoCount:      move.RepoCount,
			MovedRepoCount: move.MovedRepoCount,
			ByteCount:      move.ByteCount,
			MovedByteCount: move.MovedByteCount,
			HeardAt:        move.HeardTime.UnixMilli(),
			Lost:           lost,
		})
	}
	if len(sources) == 0 {
		return result, nil
	}
	first := sources[0]
	asked := []server.Id{first}
	if ownersDevice {
		for _, device := range devices {
			if device.SidecarId != first {
				asked = append(asked, device.SidecarId)
			}
		}
	}
	heard, err := model.GetNetworkLogDevicesHeard(ctx, networkId, asked)
	if err != nil {
		return nil, networkLogMoveUnavailable(err)
	}
	// the device whose turn it is may be lost before its person said yes there, so that it told of no move. The others'
	// storage would wait for it, so the page asks about it too
	told := slices.ContainsFunc(moves, func(move *model.NetworkStorageMove) bool { return move.SidecarId == first })
	if device := heard[first]; device != nil && !told && (isGone(first) || device.HeardTime.Before(lostTime)) {
		result.Moves = append(result.Moves, &NetworkStorageMoveDevice{
			MigrationId: first,
			SidecarId:   first,
			ClientId:    device.ClientId,
			DeviceName:  device.DeviceName,
			Phone:       networkStorageMovePhone(device.DeviceSpec),
			State:       "moving",
			HeardAt:     device.HeardTime.UnixMilli(),
			Lost:        true,
		})
	}
	if ownersDevice {
		result.Now = now.UnixMilli()
		for _, sidecarId := range asked {
			if device := heard[sidecarId]; device != nil && !isGone(sidecarId) {
				result.Devices = append(result.Devices, &NetworkStorageMoveHeardDevice{
					SidecarId:  sidecarId,
					ClientId:   device.ClientId,
					DeviceName: device.DeviceName,
					Phone:      networkStorageMovePhone(device.DeviceSpec),
					HeardAt:    device.HeardTime.UnixMilli(),
				})
			}
		}
	}
	return result, nil
}

// The devices whose storage has still to come, as the network's log with us names them, and whether the session is an
// Owner's device. None for a network that never moved here.
func networkStorageMoveSources(clientSession *session.ClientSession, local bool, told bool) ([]server.Id, bool, error) {
	if local {
		return nil, false, nil
	}
	ctx, networkId := clientSession.Ctx, clientSession.ByJwt.NetworkId
	if !told {
		arrival, err := model.GetNetworkLogArrival(ctx, networkId)
		if err != nil || arrival == nil {
			return nil, false, err
		}
	}
	sequencer, err := model.CurrentConfigLogSequencer()
	if err != nil {
		return nil, false, err
	}
	return sequencer.HostedStorageSources(ctx, networkId, configClientSidecar(clientSession))
}

// Whether deviceSpec is a phone's or a tablet's.
func networkStorageMovePhone(deviceSpec string) bool {
	platform := platformFromDeviceSpec(deviceSpec)
	return platform == "android" || platform == "ios"
}
