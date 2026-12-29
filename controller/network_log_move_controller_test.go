//go:build sidecar_pending

package controller

// The move of a network's log from its device to our servers (network_log_move_controller.go): each step against a real
// log and a real database, the refusals, a write cut at every object, a removed device's move, the account deleted half
// way, and what the devices told.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Our servers' cluster, which stops taking creates after left of them; negative takes every one.
type logMoveTestCluster struct {
	sidecar.BlobCluster
	left atomic.Int64
	puts atomic.Int64
}

var errLogMoveTestCut = errors.New("synthetic cut")

func (self *logMoveTestCluster) PutIfNoneMatch(ctx context.Context, key string, body []byte, options *sidecar.BlobPutOptions) (string, error) {
	if left := self.left.Load(); 0 <= left {
		if left == 0 {
			return "", errLogMoveTestCut
		}
		self.left.Add(-1)
	}
	self.puts.Add(1)
	return self.BlobCluster.PutIfNoneMatch(ctx, key, body, options)
}

// A free network whose one device holds its log.
type logMoveTest struct {
	t             testing.TB
	ctx           context.Context
	clientSession *session.ClientSession
	userId        server.Id
	networkId     server.Id
	sidecarId     server.Id
	world         *sidecartest.ConfigLogSuiteWorld
	local         sidecartest.ConfigSequencerAdmission
	cluster       *logMoveTestCluster
	moveId        server.Id
}

func newLogMoveTest(t testing.TB, ctx context.Context, label string) *logMoveTest {
	t.Helper()
	t.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: false}))
	t.Cleanup(server.Testing_PushSidecarConfig("sidecar:\n  storage_move: {enabled: true}\n"))
	clientSession, userId := newSidecarBindTestClient(t, ctx, label)
	keys := newSidecarBindTestKeys(t)
	if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
		t.Fatal(err)
	}
	self := &logMoveTest{
		t: t, ctx: ctx, clientSession: clientSession, userId: userId, networkId: clientSession.ByJwt.NetworkId,
		sidecarId: keys.sidecarId, moveId: server.NewId(),
	}
	self.world = sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(self.networkId), sidecar.Id(userId), sidecar.Id(self.sidecarId))
	// the log's own device is bound with the key its Genesis names
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE sidecar_identity SET identity_public_key = $2 WHERE sidecar_id = $1`, self.sidecarId, self.world.OwnerIdentityPublicKey()))
	})
	localCluster := logMoveTestFakeCluster(t)
	self.local = sidecartest.ConfigSequencerAdmission{Core: sidecartest.NewConfigLogFixtureSequencer(self.world.Clock(), localCluster, &sidecartest.ConfigLogMemoryControl{}, nil)}
	if err := self.world.Start(self.local); err != nil {
		t.Fatal(err)
	}
	if _, err := self.world.PostMemberAdmit(self.local); err != nil {
		t.Fatal(err)
	}
	self.cluster = &logMoveTestCluster{BlobCluster: logMoveTestFakeCluster(t)}
	self.cluster.left.Store(-1)
	self.restart()
	t.Cleanup(func() { model.SetConfigLogSequencer(nil) })
	return self
}

func logMoveTestFakeCluster(t testing.TB) sidecar.BlobCluster {
	t.Helper()
	blobs := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(sidecartest.DefaultClockStart()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings())
	cluster, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	return cluster
}

// Our servers started again, over the same store.
func (self *logMoveTest) restart() {
	settings := model.DefaultConfigLogSettings()
	settings.Clock = self.world.Clock()
	settings.ClaimHosted = model.ClaimNetworkLogHosted
	model.SetConfigLogSequencer(model.NewConfigLogSequencer(self.cluster, settings, model.AdvanceNetworkAclHead))
}

// The Owner's device files its hosted designation in its own log.
func (self *logMoveTest) designate() {
	self.t.Helper()
	pin, err := self.local.AppendStatement(self.ctx, sidecar.Id(self.networkId), self.world.SignAsOwner(bridge.SignedType_SIGNED_INDEXER_SET, &protocol.IndexerSet{
		Header: self.world.Header(), SidecarId: self.sidecarId.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_HOSTED,
	}))
	if err != nil {
		self.t.Fatal(err)
	}
	self.world.SetTip(pin)
}

// The device's log as it hands it over.
func (self *logMoveTest) run(step string) *NetworkConfigAdoptArgs {
	self.t.Helper()
	projection, err := self.local.ReadConfigProjection(self.ctx, self.world.NetworkId(), 0)
	if err != nil {
		self.t.Fatal(err)
	}
	return &NetworkConfigAdoptArgs{
		Step: step, MoveId: &self.moveId,
		Genesis: projection.SignedGenesis, Entries: projection.Entries, Rows: projection.Rows, ConfigPushes: self.world.ConfigPushes(0, 1),
	}
}

func (self *logMoveTest) call(args *NetworkConfigAdoptArgs) (*NetworkConfigAdoptResult, error) {
	return NetworkConfigAdopt(args, self.clientSession)
}

func (self *logMoveTest) must(args *NetworkConfigAdoptArgs) *NetworkConfigAdoptResult {
	self.t.Helper()
	result, err := self.call(args)
	if err != nil {
		self.t.Fatalf("%q: %v", args.Step, err)
	}
	return result
}

func (self *logMoveTest) refused(what string, args *NetworkConfigAdoptArgs, status int, code string) *model.ConfigLogError {
	self.t.Helper()
	_, err := self.call(args)
	if gotStatus, gotCode := configLogRefusal(err); gotStatus != status || gotCode != code {
		self.t.Errorf("%s: %d %q (%v), want %d %q", what, gotStatus, gotCode, err, status, code)
	}
	refusal := &model.ConfigLogError{}
	errors.As(err, &refusal)
	return refusal
}

func (self *logMoveTest) state(want string) *NetworkConfigAdoptResult {
	self.t.Helper()
	result := self.must(&NetworkConfigAdoptArgs{Step: NetworkLogMoveStepState})
	if result.State != want {
		self.t.Errorf("the move reads %q, want %q", result.State, want)
	}
	return result
}

// Whether our servers answer the network's log.
func (self *logMoveTest) requireServed(served bool) {
	self.t.Helper()
	_, err := NetworkConfigProjection(&NetworkConfigProjectionArgs{}, self.clientSession)
	if !served {
		if status, code := configLogRefusal(err); status != http.StatusConflict || code != model.ConfigLogCodeLocalStore {
			self.t.Errorf("a log that is still the device's reads %v", err)
		}
	} else if err != nil {
		self.t.Errorf("a log that is here reads %v", err)
	}
}

// The device that moves a network's log holds each device that api lists to the log's row of it. Both name the key by one
// hash, or every other device of the network counts as one that nobody let in, and no log can move here.
func TestNetworkLogMoveDevicesKeyIsNamedAsInTheLog(t *testing.T) {
	key, err := bridge.NewSigningKey(bytes.Repeat([]byte{7}, bridge.SigningKeySeedSize))
	if err != nil {
		t.Fatal(err)
	}
	row := bridge.SigningKeyHash(key.PublicKey())
	listed := listedNetworkLogMoveDevice(&model.NetworkLogDevice{SidecarId: server.NewId(), ClientId: server.NewId(), IdentityPublicKey: key.PublicKey()})
	if !bytes.Equal(listed.IdentityKeySha256, row[:]) {
		t.Fatalf("api names the key %x, and the log's row %x", listed.IdentityKeySha256, row)
	}
}

func TestNetworkLogMoves(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move")

		// before the person agreed, nothing of the log is asked for
		look := move.must(&NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCheck, ByteCount: 1 << 20, SeatCount: 3})
		keySha256 := bridge.SigningKeyHash(move.world.OwnerIdentityPublicKey())
		if look.N != 0 || len(look.Devices) != 1 || look.Devices[0].SidecarId != move.sidecarId || look.Devices[0].ClientId != *move.clientSession.ByJwt.ClientId ||
			!bytes.Equal(look.Devices[0].IdentityKeySha256, keySha256[:]) || look.MonthNanoUsdPerGb <= 0 {
			t.Errorf("the first look: %+v", look)
		}
		move.state("")
		move.requireServed(false)

		// after: the log is judged, and nothing is written
		check := move.run(NetworkLogMoveStepCheck)
		if look = move.must(check); look.N != 2 || len(look.Missing) != 0 {
			t.Errorf("the look at the log: %+v", look)
		}
		move.refused("a reservation before the designation", move.run(NetworkLogMoveStepReserve), http.StatusForbidden, "config_refused")
		connect.AssertEqual(t, move.cluster.puts.Load(), int64(0))
		move.state("")

		move.designate()
		reserved := move.must(move.run(NetworkLogMoveStepReserve))
		if reserved.N != 3 {
			t.Fatalf("reserved %+v", reserved)
		}
		if state := move.state("reserved"); *state.MoveId != move.moveId || state.Tip.N != 3 || !bytes.Equal(state.Tip.Chain, reserved.Chain) {
			t.Errorf("the reserved move: %+v", state)
		}
		connect.AssertEqual(t, move.cluster.puts.Load(), int64(0))
		move.requireServed(false)

		// the device wrote on: the same move reserves the later tip, and only that one is taken
		early := move.run("")
		if _, err := move.world.PostMemberAdmit(move.local); err != nil {
			t.Fatal(err)
		}
		connect.AssertEqual(t, move.must(move.run(NetworkLogMoveStepReserve)).N, uint64(4))
		if refusal := move.refused("the log short of the reserved tip", early, http.StatusConflict, model.ConfigLogCodeTipMoved); refusal.Tip.GetVersion() != 4 {
			t.Errorf("the refusal names %v", refusal.Tip)
		}
		other, otherId := move.run(""), server.NewId()
		other.MoveId = &otherId
		move.refused("another move's adoption", other, http.StatusConflict, model.ConfigLogCodeMoveOther)
		other.Step = NetworkLogMoveStepReserve
		move.refused("another move's reservation", other, http.StatusConflict, model.ConfigLogCodeMoveOther)

		// the switch goes off, but the device has stopped: what was reserved is taken
		restore := server.Testing_PushSidecarConfig("sidecar: {}\n")
		move.refused("a look while no log moves", &NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCheck}, http.StatusConflict, model.ConfigLogCodeMoveNotOpen)
		adopted := move.must(move.run(""))
		restore()
		connect.AssertEqual(t, adopted.N, uint64(4))
		if head, err := model.GetNetworkAclHead(ctx, move.networkId); err != nil || head == nil || head.Version != 4 || !bytes.Equal(head.Chain, adopted.Chain) {
			t.Errorf("the head after the adoption: %+v %v", head, err)
		}
		genesisSha256 := sha256.Sum256(move.world.SignedGenesis())
		if state := move.state("adopted"); state.Tip.N != 4 || !bytes.Equal(state.GenesisSha256, genesisSha256[:]) {
			t.Errorf("the adopted move: %+v", state)
		}
		// though the network pays nothing
		move.requireServed(true)

		// a lost answer is asked for again, and nothing is taken back
		connect.AssertEqual(t, move.must(move.run("")).N, uint64(4))
		if refusal := move.refused("giving up what is here", &NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCancel, MoveId: &move.moveId}, http.StatusConflict, model.ConfigLogCodeAdopted); refusal.Tip.GetVersion() != 4 {
			t.Errorf("the refusal names %v", refusal.Tip)
		}
		move.refused("a second move", other, http.StatusConflict, model.ConfigLogCodeAdopted)
		statement, err := NetworkConfigDelta(&NetworkConfigDeltaArgs{Signed: move.world.MemberAdmit()}, move.clientSession)
		if err != nil || statement.N != 5 {
			t.Errorf("a statement after the move: %+v %v", statement, err)
		}
	})
}

// A yes to cancel holds: neither the reservation nor the adoption of that move is taken any more, also where the
// reservation comes after it.
func TestNetworkLogMoveGivenUp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		move := newLogMoveTest(t, t.Context(), "log-move-ended")
		move.designate()
		cancel := &NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCancel, MoveId: &move.moveId}
		move.must(&NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCancel})
		move.state("")
		move.must(cancel)
		move.state("ended")
		move.refused("a reservation that comes late", move.run(NetworkLogMoveStepReserve), http.StatusConflict, model.ConfigLogCodeMoveEnded)
		move.refused("its adoption", move.run(""), http.StatusConflict, model.ConfigLogCodeMoveEnded)

		move.moveId = server.NewId()
		move.must(move.run(NetworkLogMoveStepReserve))
		stranger := server.NewId()
		move.refused("giving up a move that isn't it", &NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCancel, MoveId: &stranger}, http.StatusConflict, model.ConfigLogCodeMoveOther)
		// the owner gives up whatever stands, from a device that knows no id
		move.must(&NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCancel})
		move.refused("the adoption after it", move.run(""), http.StatusConflict, model.ConfigLogCodeMoveEnded)
		connect.AssertEqual(t, move.cluster.puts.Load(), int64(0))
		move.requireServed(false)
	})
}

// An adoption cut before any one of its objects: no head, no log served, the move can't be given up, and the same call
// finishes it, also in another process. The network's deletion in between queues the log's own.
func TestNetworkLogMoveCutAtEveryObject(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		whole := newLogMoveTest(t, ctx, "log-move-whole")
		whole.designate()
		whole.must(whole.run(NetworkLogMoveStepReserve))
		whole.must(whole.run(""))
		count := whole.cluster.puts.Load()
		if count < 4 {
			t.Fatalf("a log of 3 entries and a Genesis took %d creates", count)
		}
		for at := range count {
			move := newLogMoveTest(t, ctx, fmt.Sprintf("log-move-cut-%d", at))
			move.designate()
			move.must(move.run(NetworkLogMoveStepReserve))
			move.cluster.left.Store(at)
			if _, err := move.call(move.run("")); err == nil {
				t.Fatalf("cut before create %d, the adoption answered", at)
			} else if status, _ := configLogRefusal(err); status != http.StatusServiceUnavailable {
				t.Errorf("cut before create %d: %v", at, err)
			}
			if head, err := model.GetNetworkAclHead(ctx, move.networkId); err != nil || head != nil {
				t.Errorf("cut before create %d, a head stands: %+v %v", at, head, err)
			}
			move.requireServed(false)
			move.state("writing")
			move.refused("giving up a log half written", &NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCancel, MoveId: &move.moveId}, http.StatusConflict, model.ConfigLogCodeMoveWriting)
			move.refused("reserving again", move.run(NetworkLogMoveStepReserve), http.StatusConflict, model.ConfigLogCodeMoveWriting)

			server.Tx(ctx, func(tx server.PgTx) {
				requests, err := model.DeletedNetworkStorageRequestsInTx(ctx, tx, move.networkId, server.NowUtc(), nil)
				server.Raise(err)
				if len(requests) != 1 {
					t.Errorf("cut before create %d, the account's deletion queues %d jobs", at, len(requests))
				} else if args, err := model.ParseDeletedNetworkStorageArgs(requests[0].Args); err != nil || args.Stage != model.DeletedNetworkStorageStageLog {
					t.Errorf("cut before create %d, the account's deletion queues %+v %v", at, args, err)
				}
			})

			move.cluster.left.Store(-1)
			if at%2 == 0 {
				move.restart()
			}
			connect.AssertEqual(t, move.must(move.run("")).N, uint64(3))
			move.state("adopted")
			move.requireServed(true)
		}
	})
}

// A device that the log does not hold is named, and nothing is reserved until it is let in or removed.
func TestNetworkLogMoveNamesTheDevicesThatAreMissing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-missing")
		move.designate()
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: move.networkId, UserId: move.userId, NetworkName: "log-move-missing"})
		authResult, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "second", DeviceSpec: "second"}, ownerSession)
		if err != nil || authResult.Error != nil {
			t.Fatalf("a second client: %v %+v", err, authResult)
		}
		byJwt, err := session.ParseByJwt(ctx, *authResult.ByClientJwt)
		if err != nil {
			t.Fatal(err)
		}
		second := session.Testing_CreateClientSession(ctx, byJwt)
		keys := newSidecarBindTestKeys(t)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, second, 1)}, second); err != nil {
			t.Fatal(err)
		}
		look := move.must(move.run(NetworkLogMoveStepCheck))
		if !slices.Equal(look.Missing, []server.Id{*byJwt.ClientId}) || len(look.Devices) != 2 {
			t.Errorf("the look: %+v", look)
		}
		refusal := move.refused("a reservation without the second device", move.run(NetworkLogMoveStepReserve), http.StatusConflict, model.ConfigLogCodeMoveDevices)
		if !slices.Equal(refusal.MissingClientIds, []server.Id{*byJwt.ClientId}) || refusal.Tip.GetVersion() != 3 {
			t.Errorf("the refusal: %+v", refusal)
		}
		if _, err := NetworkConfigAdopt(move.run(NetworkLogMoveStepReserve), second); err == nil {
			t.Error("a device that the log does not hold reserved")
		}
		move.state("")

		logMoveTestRemoveClient(ctx, *byJwt.ClientId)
		move.must(move.run(NetworkLogMoveStepReserve))
	})
}

// How many deletions of what an ended move left are queued for the network.
func logMoveTestQueued(ctx context.Context, networkId server.Id) (count int) {
	args := &model.DeletedNetworkStorageArgs{Stage: model.DeletedNetworkStorageStageArrival, NetworkId: networkId}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM pending_task WHERE run_once_key LIKE '%' || $1 || '%'`, args.OnceKey()).Scan(&count))
	})
	return
}

// The network pays for a Team from an hour ago, so its plan stores with us.
func logMoveTestPay(ctx context.Context, networkId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		now := server.NowUtc()
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO transfer_balance (balance_id, network_id, start_time, end_time, start_balance_byte_count, balance_byte_count, net_revenue_nano_cents, subsidy_net_revenue_nano_cents, pro, tier)
			VALUES ($1, $2, $3, $4, 1024, 1024, 0, 0, true, 'team')
		`, server.NewId(), networkId, now.Add(-time.Hour), now.Add(24*time.Hour)))
	})
	model.UpdateProNetwork(ctx, networkId)
}

func logMoveTestRemoveClient(ctx context.Context, clientId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, clientId))
	})
}

// A removed device's move stands in nobody's way: a reserved one ends at once, a half written one once its objects are
// gone, which is queued; a write of it that still runs then ends without a head.
func TestNetworkLogMoveOfARemovedDeviceEnds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		reserved := newLogMoveTest(t, ctx, "log-move-removed")
		reserved.designate()
		reserved.must(reserved.run(NetworkLogMoveStepReserve))
		logMoveTestRemoveClient(ctx, *reserved.clientSession.ByJwt.ClientId)
		arrival, err := model.NetworkLogArrivalNow(ctx, reserved.networkId)
		if err != nil || arrival.State != model.NetworkLogArrivalEnded || arrival.Clearing() || model.NetworkLogArrivalClearRequest(arrival) != nil {
			t.Errorf("a removed device's reservation: %+v %v", arrival, err)
		}

		writing := newLogMoveTest(t, ctx, "log-move-removed-half")
		writing.designate()
		writing.must(writing.run(NetworkLogMoveStepReserve))
		writing.cluster.left.Store(2)
		if _, err := writing.call(writing.run("")); err == nil {
			t.Fatal("the cut adoption answered")
		}
		logMoveTestRemoveClient(ctx, *writing.clientSession.ByJwt.ClientId)
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: writing.networkId, UserId: writing.userId, NetworkName: "log-move-removed-half"})
		// the hourly look finds it though nobody asks, and so does whoever only looks
		if requests, err := model.NetworkLogArrivalClearRequests(ctx, 1000); err != nil || len(requests) != 1 || !strings.Contains(requests[0].OnceKey, writing.networkId.String()) {
			t.Errorf("the hourly look: %+v %v", requests, err)
		}
		if state, err := NetworkConfigAdopt(&NetworkConfigAdoptArgs{Step: NetworkLogMoveStepState}, ownerSession); err != nil || state.State != "ended" {
			t.Errorf("the ended move: %+v %v", state, err)
		}
		connect.AssertEqual(t, logMoveTestQueued(ctx, writing.networkId), 1)
		if _, err := NetworkConfigAdopt(&NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCancel}, ownerSession); err != nil {
			t.Fatalf("the owner gives up a lost device's move: %v", err)
		}
		if arrival, err = model.NetworkLogArrivalNow(ctx, writing.networkId); err != nil || !arrival.Clearing() || arrival.MoveId != writing.moveId {
			t.Fatalf("a removed device's half written log: %+v %v", arrival, err)
		}
		request := model.NetworkLogArrivalClearRequest(arrival)
		args, err := model.ParseDeletedNetworkStorageArgs(request.Args)
		if err != nil || args.Stage != model.DeletedNetworkStorageStageArrival || args.NetworkId != writing.networkId || request.RunAt.Sub(arrival.StateTime) < 4*time.Minute {
			t.Errorf("the deletion of what is left: %+v %v", args, err)
		}
		connect.AssertEqual(t, logMoveTestQueued(ctx, writing.networkId), 1)
		// nothing else comes in until then, and after it another move may
		if err := model.NetworkLogMoveStands(ctx, writing.networkId); err == nil {
			t.Error("another log may come over what is left of the first")
		}
		if err := model.NetworkLogArrivalCleared(ctx, writing.networkId, writing.moveId); err != nil {
			t.Fatal(err)
		}
		if arrival, err = model.NetworkLogArrivalNow(ctx, writing.networkId); err != nil || arrival.State != model.NetworkLogArrivalEnded || arrival.Clearing() {
			t.Errorf("after the deletion: %+v %v", arrival, err)
		}
		if err := model.NetworkLogMoveStands(ctx, writing.networkId); err != nil {
			t.Error(err)
		}
	})
}

// No Team is made of a network while its log is still on its way here, since a Team needs it with us (3295b97fa). The
// refusal leaves the move as it was: the log arrives, unpaid as the network is, and the network becomes a Team then.
func TestNetworkLogMoveAcrossTheConversionToATeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-team")
		move.designate()
		move.must(move.run(NetworkLogMoveStepReserve))
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: move.networkId, UserId: move.userId, NetworkName: "log-move-team"})
		early, err := model.CreateNetworkTeam(&model.CreateNetworkTeamArgs{}, ownerSession)
		if err != nil || early.Error == nil || early.Error.Code != model.CreateNetworkTeamRefusalOwnStorage {
			t.Fatalf("the conversion while the log is on its way: %+v %v", early, err)
		}
		connect.AssertEqual(t, move.must(move.run("")).N, uint64(3))
		move.state("adopted")
		move.requireServed(true)
		converted, err := model.CreateNetworkTeam(&model.CreateNetworkTeamArgs{}, ownerSession)
		if err != nil || converted.Error != nil {
			t.Fatalf("the conversion: %+v %v", converted, err)
		}
		move.requireServed(true)
	})
}

// A log that went home from here is said to have, with the tip it stopped at, so that the store that took it writes on: its
// head and its copy stay here and say nothing of who writes it. It can be looked at for its way back, and reserves
// nothing. Once it came back it is here again.
func TestNetworkLogMoveSaysThatALogWentHome(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-home")
		move.designate()
		move.must(move.run(NetworkLogMoveStepReserve))
		tip := move.must(move.run(""))
		here := move.state("adopted")

		handback := func(statement string, values ...any) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, statement, append([]any{move.networkId}, values...)...))
			})
		}
		handback(`
			INSERT INTO network_config_handback (network_id, handback_id, base_version, base_chain)
			VALUES ($1, $2, $3, $4)
		`, server.NewId(), int64(tip.N), tip.Chain)
		if state := move.state(model.NetworkLogReleasedState); state.Tip.N != tip.N || !bytes.Equal(state.Tip.Chain, tip.Chain) ||
			!bytes.Equal(state.GenesisSha256, here.GenesisSha256) || state.MoveId != nil {
			t.Errorf("a log that went home: %+v", state)
		}
		move.must(&NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCheck, ByteCount: 1 << 20})
		move.must(move.run(NetworkLogMoveStepCheck))
		again, againId := move.run(NetworkLogMoveStepReserve), server.NewId()
		again.MoveId = &againId
		move.refused("a reservation of a log that went home", again, http.StatusConflict, model.ConfigLogCodeAdopted)

		handback(`UPDATE network_config_handback SET adopted_version = $2, adopted_chain = $3 WHERE network_id = $1`, int64(tip.N), tip.Chain)
		move.state("adopted")
		move.refused("a look at a log that is here", &NetworkConfigAdoptArgs{Step: NetworkLogMoveStepCheck}, http.StatusConflict, model.ConfigLogCodeAdopted)
	})
}

// An adoption that names no move, a paid plan's own, meets no other log: refused while a move stands.
func TestNetworkLogMoveKeepsAnotherAdoptionOut(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-plain")
		move.designate()
		move.must(move.run(NetworkLogMoveStepReserve))
		logMoveTestPay(ctx, move.networkId)
		plain := move.run("")
		plain.MoveId = nil
		move.refused("an adoption beside a move", plain, http.StatusConflict, model.ConfigLogCodeMoveOther)
		move.must(move.run(""))
		move.requireServed(true)
	})
}

// The device whose move stands holds the log; before any, only the one beside the caller can be named.
func TestNetworkLogHolder(t *testing.T) {
	devices := []*model.NetworkLogDevice{}
	for range 3 {
		devices = append(devices, &model.NetworkLogDevice{ClientId: server.NewId(), SidecarId: server.NewId()})
	}
	arrival := func(state model.NetworkLogArrivalState) *model.NetworkLogArrival {
		return &model.NetworkLogArrival{State: state, SidecarId: devices[1].SidecarId}
	}
	for _, test := range []struct {
		name    string
		devices []*model.NetworkLogDevice
		arrival *model.NetworkLogArrival
		caller  *server.Id
		want    *model.NetworkLogDevice
	}{
		{name: "none"},
		{name: "the page, one device", devices: devices[:1], want: devices[0]},
		{name: "the page, two devices", devices: devices[:2]},
		{name: "a device beside one other", devices: devices[:2], caller: &devices[0].ClientId, want: devices[1]},
		{name: "a device beside two others", devices: devices, caller: &devices[0].ClientId},
		{name: "reserved", devices: devices, arrival: arrival(model.NetworkLogArrivalReserved), caller: &devices[0].ClientId, want: devices[1]},
		{name: "writing", devices: devices, arrival: arrival(model.NetworkLogArrivalWriting), want: devices[1]},
		{name: "given up", devices: devices, arrival: arrival(model.NetworkLogArrivalEnded)},
	} {
		if holder := model.NetworkLogHolder(test.devices, test.arrival, test.caller); holder != test.want {
			t.Errorf("%s: %+v, want %+v", test.name, holder, test.want)
		}
	}
}

// What the devices told, who reads it, and what is refused of it.
func TestNetworkStorageMoveReports(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-report")
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: move.networkId, UserId: move.userId, NetworkName: "log-move-report"})
		read := func(clientSession *session.ClientSession) *NetworkStorageMoveResult {
			t.Helper()
			result, err := NetworkStorageMoveGet(clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		// another device, or the page at ur.io, is told which device holds the log. The device itself knows
		if result := read(move.clientSession); result.LogClientId != nil {
			t.Errorf("the log's own device is sent to %+v", result)
		}
		if result := read(ownerSession); len(result.Moves) != 0 || result.LogClientId == nil || *result.LogClientId != *move.clientSession.ByJwt.ClientId || result.LogPhone || result.Log != NetworkStorageMoveLogDevices || result.Files != NetworkStorageMoveFilesUnpaid || result.MonthNanoUsdPerGb <= 0 {
			t.Errorf("before any move: %+v", result)
		}
		report := &NetworkStorageMoveReportArgs{MigrationId: move.moveId, State: "moving", WaitsFor: "wifi", RepoCount: 5, MovedRepoCount: 2, ByteCount: 900, MovedByteCount: 300}
		if _, err := NetworkStorageMoveReport(report, move.clientSession); err != nil {
			t.Fatal(err)
		}
		result := read(move.clientSession)
		if len(result.Moves) != 1 {
			t.Fatalf("the moves: %+v", result)
		}
		told := result.Moves[0]
		if told.MigrationId != move.moveId || told.ClientId != *move.clientSession.ByJwt.ClientId || told.State != "moving" || told.WaitsFor != "wifi" ||
			told.RepoCount != 5 || told.MovedRepoCount != 2 || told.ByteCount != 900 || told.MovedByteCount != 300 || told.HeardAt <= 0 || told.Lost || told.LostChanges {
			t.Errorf("what the device told: %+v", told)
		}
		// silent for more than a day
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_storage_move SET heard_time = heard_time - interval '25 hours' WHERE network_id = $1`, move.networkId))
		})
		if result := read(ownerSession); !result.Moves[0].Lost {
			t.Errorf("a device silent for a day: %+v", result.Moves[0])
		}
		for _, wrong := range []*NetworkStorageMoveReportArgs{
			{MigrationId: move.moveId, State: "gone"},
			{State: "moving"},
			{MigrationId: move.moveId, State: "moving", WaitsFor: "A repo's name"},
			{MigrationId: move.moveId, State: "moving", RepoCount: 1, MovedRepoCount: 2},
			{MigrationId: move.moveId, State: "moving", ByteCount: -1, MovedByteCount: -1},
		} {
			if _, err := NetworkStorageMoveReport(wrong, move.clientSession); err == nil {
				t.Errorf("%+v was taken", wrong)
			}
		}
		// the page that moves the storage to another device asks when each was last heard; a sign-in with no device isn't told
		if result, err := NetworkStorageMoveGetDevices(move.clientSession); err != nil || result.Now == 0 || len(result.Devices) != 1 || result.Devices[0].SidecarId != move.sidecarId || result.Devices[0].HeardAt <= 0 {
			t.Errorf("the network's devices: %+v, %v", result, err)
		}
		if result, err := NetworkStorageMoveGetDevices(ownerSession); err != nil || len(result.Devices) != 0 {
			t.Errorf("a sign-in is told of the devices: %+v, %v", result, err)
		}
		// a client that is no bound device, as a third party's, tells nothing and reads no device's name
		unbound, _ := newSidecarBindTestClient(t, ctx, "log-move-unbound")
		if _, err := NetworkStorageMoveReport(report, unbound); err == nil {
			t.Error("an unbound client told of a move")
		}
		if _, err := NetworkStorageMoveGet(unbound); err == nil {
			t.Error("an unbound client read the moves")
		}

		// done: the first time it said so counts, and the report goes 30 days later
		report.State, report.WaitsFor, report.MovedRepoCount, report.MovedByteCount = "done", "", 5, 900
		for range 2 {
			if _, err := NetworkStorageMoveReport(report, move.clientSession); err != nil {
				t.Fatal(err)
			}
		}
		if result := read(ownerSession); result.Moves[0].State != "done" || result.Moves[0].Lost {
			t.Errorf("a finished move: %+v", result.Moves[0])
		}
		// home from our servers: a silent device loses nothing of it, and a removed one asks nobody anything
		report.State, report.Home, report.MovedRepoCount, report.MovedByteCount = "moving", true, 1, 100
		if _, err := NetworkStorageMoveReport(report, move.clientSession); err != nil {
			t.Fatal(err)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_storage_move SET heard_time = heard_time - interval '25 hours' WHERE network_id = $1`, move.networkId))
		})
		if result := read(ownerSession); !result.Moves[0].Home || result.Moves[0].Lost || result.Moves[0].MovedByteCount != 100 {
			t.Errorf("a move home: %+v", result.Moves[0])
		}
		report.State, report.Home = "done", false
		if _, err := NetworkStorageMoveReport(report, move.clientSession); err != nil {
			t.Fatal(err)
		}
		if result := read(ownerSession); result.Moves[0].Home {
			t.Errorf("the direction of the last report stayed: %+v", result.Moves[0])
		}
		retention := model.DefaultNetworkStorageMoveSettings().DoneRetention
		model.RemoveOldNetworkStorageMoves(ctx, server.NowUtc().Add(-retention))
		connect.AssertEqual(t, len(read(ownerSession).Moves), 1)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_storage_move SET done_time = done_time - interval '31 days' WHERE network_id = $1`, move.networkId))
		})
		model.RemoveOldNetworkStorageMoves(ctx, server.NowUtc().Add(-retention))
		connect.AssertEqual(t, len(read(ownerSession).Moves), 0)
	})
}

// Every device of the network is told to a device of its account holder, and to none in a Team: there the account is the
// owner of record, and a credential that names it is a tagged server's (QD-1194), as this device's is once the network is
// one.
func TestNetworkStorageMoveDevicesAreNotToldInATeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-devices-team")
		for _, team := range []bool{false, true} {
			if team {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, move.networkId))
				})
			}
			result, err := NetworkStorageMoveGetDevices(move.clientSession)
			if err != nil {
				t.Fatal(err)
			}
			if told := 0 < len(result.Devices); told == team {
				t.Errorf("in a Team %t: the device is told of %+v", team, result.Devices)
			}
		}
	})
}

// A removed device's unfinished move reads lost at once, for as long as the log names the device as a source: the act
// that goes on without it ends the designation, and the page asks no more. Before the log is here nothing is asked.
func TestNetworkStorageMoveOfARemovedDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		for _, adopt := range []bool{false, true} {
			move := newLogMoveTest(t, ctx, fmt.Sprintf("log-move-lost-%t", adopt))
			move.designate()
			move.must(move.run(NetworkLogMoveStepReserve))
			if adopt {
				move.must(move.run(""))
			}
			if _, err := NetworkStorageMoveReport(&NetworkStorageMoveReportArgs{MigrationId: move.moveId, State: "moving", RepoCount: 5, MovedRepoCount: 2}, move.clientSession); err != nil {
				t.Fatal(err)
			}
			ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: move.networkId, UserId: move.userId, NetworkName: "log-move-lost"})
			read := func() []*NetworkStorageMoveDevice {
				t.Helper()
				result, err := NetworkStorageMoveGet(ownerSession)
				if err != nil {
					t.Fatal(err)
				}
				return result.Moves
			}
			if moves := read(); len(moves) != 1 || moves[0].Lost {
				t.Errorf("a device that moves: %+v", moves)
			}
			logMoveTestRemoveClient(ctx, *move.clientSession.ByJwt.ClientId)
			if !adopt {
				connect.AssertEqual(t, len(read()), 0)
				continue
			}
			if moves := read(); len(moves) != 1 || !moves[0].Lost {
				t.Errorf("a removed device half way: %+v", moves)
			}
			sequencer, err := model.CurrentConfigLogSequencer()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sequencer.AppendStatement(ctx, move.networkId, move.world.SignAsOwner(bridge.SignedType_SIGNED_INDEXER_SET, &protocol.IndexerSet{
				Header: move.world.Header(), SidecarId: move.sidecarId.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_HOSTED, Retire: true,
			})); err != nil {
				t.Fatal(err)
			}
			connect.AssertEqual(t, len(read()), 0)
		}
	})
}

// A device whose storage has still to come may be lost before its person said yes there, so that it told of no move. The page
// asks about it as about one that broke off, once it wasn't heard for a day or was removed. An Owner's device alone reads when
// each device was last heard, and only while the log names a source.
func TestNetworkStorageMoveOfADeviceLostBeforeItsYes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-silent")
		clientId := *move.clientSession.ByJwt.ClientId
		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: move.networkId, UserId: move.userId, NetworkName: "log-move-silent"})
		read := func(clientSession *session.ClientSession) *NetworkStorageMoveResult {
			t.Helper()
			result, err := NetworkStorageMoveGet(clientSession)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		run := func(sql string, args ...any) {
			t.Helper()
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, sql, args...)) })
		}
		// the last connection of a device that signed in two days ago ended at that time, nil for one that is connected
		ended := func(at *time.Time) {
			t.Helper()
			run(`UPDATE network_client SET auth_time = $2 WHERE client_id = $1`, clientId, server.NowUtc().Add(-48*time.Hour))
			run(`DELETE FROM network_client_connection WHERE client_id = $1`, clientId)
			run(`
				INSERT INTO network_client_connection (client_id, connection_id, connected, connect_time, disconnect_time, connection_host, connection_service, connection_block)
				VALUES ($1, $2, $3, $4, $5, 'host', 'connect', 'block')
			`, clientId, server.NewId(), at == nil, server.NowUtc().Add(-47*time.Hour), at)
		}
		move.designate()
		move.must(move.run(NetworkLogMoveStepReserve))
		ended(nil)
		if result := read(move.clientSession); len(result.Moves) != 0 || len(result.Devices) != 0 || result.Now != 0 {
			t.Errorf("before the log is here: %+v", result)
		}
		move.must(move.run(""))

		result := read(move.clientSession)
		if len(result.Moves) != 0 || result.Now == 0 || len(result.Devices) != 1 || result.Devices[0].SidecarId != move.sidecarId || result.Devices[0].ClientId != clientId || result.Devices[0].HeardAt+time.Minute.Milliseconds() < result.Now {
			t.Errorf("a connected device: %+v", result)
		}
		if result := read(ownerSession); len(result.Moves) != 0 || len(result.Devices) != 0 || result.Now != 0 {
			t.Errorf("a sign-in that is no device: %+v", result)
		}
		lately, longAgo := server.NowUtc().Add(-23*time.Hour), server.NowUtc().Add(-25*time.Hour)
		ended(&lately)
		if result := read(ownerSession); len(result.Moves) != 0 {
			t.Errorf("a device that was there yesterday: %+v", result.Moves[0])
		}
		ended(&longAgo)
		requireLost := func(at string) {
			t.Helper()
			result := read(ownerSession)
			if len(result.Moves) != 1 {
				t.Fatalf("%s: %+v", at, result)
			}
			if lost := result.Moves[0]; !lost.Lost || lost.MigrationId != move.sidecarId || lost.SidecarId != move.sidecarId || lost.ClientId != clientId || lost.State == model.NetworkStorageMoveStateDone || lost.HeardAt <= 0 {
				t.Errorf("%s: %+v", at, lost)
			}
		}
		requireLost("a device not heard for more than a day")
		ended(nil)
		logMoveTestRemoveClient(ctx, clientId)
		requireLost("a removed device")

		// what it told of its move counts from then on
		run(`UPDATE network_client SET active = true WHERE client_id = $1`, clientId)
		if _, err := NetworkStorageMoveReport(&NetworkStorageMoveReportArgs{MigrationId: move.moveId, State: "moving", RepoCount: 5}, move.clientSession); err != nil {
			t.Fatal(err)
		}
		if result := read(ownerSession); len(result.Moves) != 1 || result.Moves[0].Lost || result.Moves[0].MigrationId != move.moveId || result.Moves[0].SidecarId != move.sidecarId {
			t.Errorf("a device that tells of its move: %+v", result)
		}

		// its turn is over
		run(`DELETE FROM network_storage_move WHERE network_id = $1`, move.networkId)
		logMoveTestRemoveClient(ctx, clientId)
		sequencer, err := model.CurrentConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sequencer.AppendStatement(ctx, move.networkId, move.world.SignAsOwner(bridge.SignedType_SIGNED_INDEXER_SET, &protocol.IndexerSet{
			Header: move.world.Header(), SidecarId: move.sidecarId.Bytes(), Scope: protocol.IndexerScope_INDEXER_SCOPE_HOSTED, Retire: true,
		})); err != nil {
			t.Fatal(err)
		}
		if result := read(ownerSession); len(result.Moves) != 0 {
			t.Errorf("after its turn: %+v", result.Moves[0])
		}
	})
}

// The person lost the device of a move that broke off before one object of the log lay here, and sets up a new one on a
// plan that stores with us. Its first base waits for the deletion of the old move, also where nothing lies in the store:
// what that deletion finds under the log's keys must never be the new log.
func TestNetworkLogMoveKeepsANewLogOutUntilItIsCleared(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		move := newLogMoveTest(t, ctx, "log-move-new-device")
		move.designate()
		move.must(move.run(NetworkLogMoveStepReserve))
		move.cluster.left.Store(0)
		if _, err := move.call(move.run("")); err == nil {
			t.Fatal("the cut adoption answered")
		}
		connect.AssertEqual(t, move.cluster.puts.Load(), int64(0))
		move.cluster.left.Store(-1)
		logMoveTestRemoveClient(ctx, *move.clientSession.ByJwt.ClientId)
		logMoveTestPay(ctx, move.networkId)

		ownerSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: move.networkId, UserId: move.userId, NetworkName: "log-move-new-device"})
		authResult, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "new", DeviceSpec: "new"}, ownerSession)
		if err != nil || authResult.Error != nil {
			t.Fatalf("a new client: %v %+v", err, authResult)
		}
		byJwt, err := session.ParseByJwt(ctx, *authResult.ByClientJwt)
		if err != nil {
			t.Fatal(err)
		}
		device := session.Testing_CreateClientSession(ctx, byJwt)
		keys := newSidecarBindTestKeys(t)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, device, 1)}, device); err != nil {
			t.Fatal(err)
		}
		world := sidecartest.NewConfigLogSuiteWorldFor(ctx, nil, sidecar.Id(move.networkId), sidecar.Id(move.userId), sidecar.Id(keys.sidecarId))
		signedHeader, rows, signedGenesis, configPushes := world.BaseOne()
		publish := func() (*NetworkConfigPinResult, error) {
			return NetworkConfigProjectionPublish(&NetworkConfigProjectionPublishArgs{SignedHeader: signedHeader, Rows: rows, Genesis: signedGenesis, ConfigPushes: configPushes}, device)
		}
		for range 2 {
			_, err := publish()
			if status, code := configLogRefusal(err); status != http.StatusConflict || code != model.ConfigLogCodeLocalStore {
				t.Fatalf("a new log over what is being deleted: %v", err)
			}
		}
		if err := model.ClaimNetworkLogHosted(ctx, move.networkId); err == nil {
			t.Error("the network was marked as held while an ended move's log is being deleted")
		}
		connect.AssertEqual(t, move.cluster.puts.Load(), int64(0))
		// the refusal alone had its deletion queued
		connect.AssertEqual(t, logMoveTestQueued(ctx, move.networkId), 1)
		if may, err := model.NetworkLogArrivalMayClear(ctx, move.networkId, move.moveId); err != nil || !may {
			t.Errorf("the deletion may not run: %v", err)
		}
		if err := model.NetworkLogArrivalCleared(ctx, move.networkId, move.moveId); err != nil {
			t.Fatal(err)
		}
		if pin, err := publish(); err != nil || pin.N != 1 {
			t.Fatalf("the new log after the deletion: %+v %v", pin, err)
		}
		if may, err := model.NetworkLogArrivalMayClear(ctx, move.networkId, move.moveId); err != nil || may {
			t.Errorf("a late run may delete the new log: %v", err)
		}
	})
}
