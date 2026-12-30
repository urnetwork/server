// server's platform for sidecartest's BridgeNet: what its clients' control frames, contracts and rows run on in place of
// T2's fakes. controller's bridge tests and sidecart3's Nets both run their bridge rows on it, one copy for the two. It
// does not import controller, whose own tests import this package, so its callers hand it the controller's functions
// (Controller).

package bridgetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The functions of package controller the platform runs, each controller's own under its own name.
type Controller struct {
	ConnectControlFrames func(ctx context.Context, clientId server.Id, frames []*protocol.Frame, contractManagerSettings *connect.ContractManagerSettings) ([]*protocol.Frame, error)
	NewAclContractGate   func(ctx context.Context, states sidecar.AclContractStateSource, settings *sidecar.AclContractGateSettings) *sidecar.AclContractGate
	SetAclContractGate   func(gate *sidecar.AclContractGate) (restore func())
}

// server's platform for a BridgeNet: its clients as rows, and every control frame they send to server's controller,
// which takes their provide modes and keys and signs every contract between them. Control can be held at a barrier
// (HoldControl). Safe for concurrent use.
type Platform struct {
	t          testing.TB
	controller *Controller
	// the run's context, which carries the contract origin notifications every model call here needs
	ctx context.Context

	stateLock sync.Mutex
	networks  map[server.Id]bool
	// each client's subject, its own for a sidecar's client
	subjects map[server.Id]server.Id
	// open while control is held, and every control call that finds it waits for its close; nil while control runs
	controlHold chan struct{}
	// the control calls the latest hold kept waiting
	heldControlCount int

	// the control calls past the hold's check, which a new hold waits out
	runningControlCount *connect.MonitorValue[int]
}

var _ sidecartest.BridgeNetPlatform = (*Platform)(nil)

// A control call's context may carry a func() under this key, which Control calls each time a hold keeps the call
// waiting.
type ControlHeldKey struct{}

// ctx carries the contract origin notifications (model.WithContractOriginNotifications).
func NewPlatform(t testing.TB, ctx context.Context, controller *Controller) *Platform {
	return &Platform{
		t:                   t,
		controller:          controller,
		ctx:                 ctx,
		networks:            map[server.Id]bool{},
		subjects:            map[server.Id]server.Id{},
		runningControlCount: connect.NewMonitorValue(0),
	}
}

// A network under the bridge network's id the first time one is named, with a balance its contracts escrow from.
func (self *Platform) network(networkId server.Id) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.networks[networkId] {
		return
	}
	self.networks[networkId] = true
	model.Testing_CreateNetwork(self.ctx, networkId, "bridge-m4-"+networkId.String(), server.NewId())
	server.Raise(model.AddBasicTransferBalance(self.ctx, networkId, 1024*1024*1024, server.NowUtc(), server.NowUtc().Add(time.Hour)))
}

// A sidecar's own client is strict_exp and bound to its sidecar_id; a window client is a child of its parent whose
// stored subject is the parent's; the operator's client is a bare client of the network, its own subject.
func (self *Platform) AddClient(ctx context.Context, args *sidecartest.BridgeNetClientArgs) (connect.Id, error) {
	networkId := server.Id(args.NetworkId)
	self.network(networkId)
	clientId := server.NewId()
	subject := clientId
	if args.ParentClientId == nil {
		model.Testing_CreateDevice(self.ctx, networkId, server.NewId(), clientId, "synthetic", "synthetic")
	} else {
		parent := server.Id(*args.ParentClientId)
		self.stateLock.Lock()
		parentSubject, found := self.subjects[parent]
		self.stateLock.Unlock()
		if !found {
			return connect.Id{}, errors.New("a window client of an unknown parent")
		}
		subject = parentSubject
		self.addWindowClient(networkId, clientId, parent, subject)
	}
	if args.SidecarId != (sidecar.Id{}) {
		// a sidecar's own client: admin_refused and strict_exp, as POST /network/enroll mints one (§7.4), and bound to
		// its sidecar at generation 1, as POST /sidecar/bind leaves it (§5.15), so the relationship's query names the
		// sidecar a contract gate decides for; the binding's key is the client's once RegisterClientKey holds it
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				self.ctx,
				`
					INSERT INTO network_client_owner (client_id, member_id, tagged, admin_refused, strict_exp, acl_enforcing, declares_no_egress)
					VALUES ($1, NULL, false, true, true, false, true)
				`,
				clientId,
			))
			server.RaisePgResult(tx.Exec(
				self.ctx,
				`
					INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
					VALUES ($1, 1, $2, $3, $4, $5)
				`,
				server.Id(args.SidecarId),
				clientId,
				make([]byte, 32),
				[]byte("synthetic binding signatures"),
				server.NowUtc(),
			))
		})
	}
	self.stateLock.Lock()
	self.subjects[clientId] = subject
	self.stateLock.Unlock()
	return connect.Id(clientId), nil
}

// Writes a window client as a mint does, its parent and subject in its row from the first: a client's place never
// changes later, and a contract that is being made holds its row only against its removal
// (TestNetworkClientLifecycleWritesFollowExplicitRowLocks).
func (self *Platform) addWindowClient(networkId server.Id, clientId server.Id, parentClientId server.Id, subjectClientId server.Id) {
	deviceId := server.NewId()
	createTime := server.NowUtc()
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				INSERT INTO device (device_id, network_id, device_name, device_spec, create_time)
				VALUES ($1, $2, 'synthetic', 'synthetic', $3)
			`,
			deviceId,
			networkId,
			createTime,
		))
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`
				INSERT INTO network_client (client_id, network_id, device_id, description, create_time, auth_time, source_client_id, acl_subject_client_id)
				VALUES ($1, $2, $3, 'synthetic', $4, $4, $5, $6)
			`,
			clientId,
			networkId,
			deviceId,
			createTime,
			parentClientId,
			subjectClientId,
		))
	})
}

// Every control frame to server's controller, as api's control route hands it: contracts, provide modes and keys.
// While control is held, a call waits for the hold to end before the controller reads anything. A call counts itself
// running before it looks for a hold, so a hold set after the look waits for the call to end. The database raises a
// canceled run's end out of the controller, for the caller's boundary to take, as api's router does: a client sends its
// contracts' closes as its world ends, on a goroutine of its own, where the raise ended the whole test program. Here it
// is the call's error.
func (self *Platform) Control(ctx context.Context, clientId connect.Id, frames []*protocol.Frame) ([]*protocol.Frame, error) {
	for {
		self.runningControlCount.Update(func(count int) int { return count + 1 })
		hold := func() chan struct{} {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			if self.controlHold != nil {
				self.heldControlCount += 1
			}
			return self.controlHold
		}()
		if hold == nil {
			break
		}
		self.runningControlCount.Update(func(count int) int { return count - 1 })
		if onHeld, ok := ctx.Value(ControlHeldKey{}).(func()); ok {
			onHeld()
		}
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	defer self.runningControlCount.Update(func(count int) int { return count - 1 })
	return server.HandleError2(func() ([]*protocol.Frame, error) {
		return self.controller.ConnectControlFrames(self.ctx, server.Id(clientId), frames, connect.DefaultContractManagerSettings())
	}, func(err error) ([]*protocol.Frame, error) {
		return nil, err
	})
}

// Holds every control call from now on, once each call already past the hold's check has ended, or fails t past
// timeout. Then no control reads PostgreSQL until release, so a flow path tripwire armed between the two sees only the
// flow path: connect asks a send sequence's successor contract as soon as the sequence takes a contract, on its own
// time (ContractPrefetchLeadTime, eager for a same-network peer), and the controller's reads for it are control's, not
// the flow's (CODESTYLE: hold independent setup or control I/O at a barrier to prove established delivery still
// progresses). release answers how many calls the hold kept waiting; it is idempotent.
func (self *Platform) HoldControl(timeout time.Duration) (release func() int) {
	self.t.Helper()
	hold := make(chan struct{})
	held := func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.controlHold != nil {
			return true
		}
		self.controlHold = hold
		self.heldControlCount = 0
		return false
	}()
	if held {
		self.t.Fatal("control is held already")
	}
	var once sync.Once
	release = func() int {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		once.Do(func() {
			if self.controlHold == hold {
				self.controlHold = nil
			}
			close(hold)
		})
		return self.heldControlCount
	}
	deadline := time.After(timeout)
	for {
		count, changed := self.runningControlCount.Get()
		if count == 0 {
			return release
		}
		select {
		case <-changed:
		case <-deadline:
			release()
			self.t.Fatalf("%d control calls still running after %s", count, timeout)
		}
	}
}

// clientId asks a contract to destinationId through Control, as connect asks a sequence's contract: an error unless
// the controller answers with one frame.
func (self *Platform) AskContract(ctx context.Context, clientId connect.Id, destinationId connect.Id, byteCount uint64) error {
	frame, err := connect.ToFrame(&protocol.CreateContract{
		DestinationId:     destinationId.Bytes(),
		TransferByteCount: byteCount,
	}, connect.DefaultProtocolVersion)
	if err != nil {
		return err
	}
	// Control borrows the frame; its answers are this caller's
	defer connect.MessagePoolReturn(frame.MessageBytes)
	answers, err := self.Control(ctx, clientId, []*protocol.Frame{frame})
	for _, answer := range answers {
		connect.MessagePoolReturn(answer.MessageBytes)
	}
	if err != nil {
		return err
	}
	if len(answers) != 1 {
		return fmt.Errorf("the controller answered %d frames", len(answers))
	}
	return nil
}

// server holds publicKey as clientId's key, as the controller does a ClientKey a client publishes in band over its
// platform transport, which sidecartest's exchange does not carry to server.
func (self *Platform) RegisterClientKey(ctx context.Context, clientId connect.Id, publicKey []byte) error {
	model.SetClientPublicKey(self.ctx, server.Id(clientId), publicKey)
	// a sidecar's binding names the key its client holds
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(
			self.ctx,
			`UPDATE sidecar_identity_binding SET client_public_key = $2 WHERE client_id = $1`,
			server.Id(clientId),
			publicKey,
		))
	})
	heldKey, err := model.GetClientPublicKey(self.ctx, server.Id(clientId))
	if err != nil {
		return err
	}
	if !bytes.Equal(heldKey, publicKey) {
		return fmt.Errorf("server holds another key for client %s", clientId)
	}
	return nil
}

// server's platform for a share's two networks: Platform's rows and controller, server's contract gate over
// the states a share world hands in, and each contract's payer from transfer_contract. Safe for concurrent use.
type SharePlatform struct {
	*Platform
	states *shareStates
}

var _ sidecartest.BridgeNetSharePlatform = (*SharePlatform)(nil)

func NewSharePlatform(t testing.TB, ctx context.Context, controller *Controller) *SharePlatform {
	return &SharePlatform{
		Platform: NewPlatform(t, ctx, controller),
		states:   &shareStates{snapshots: map[sidecar.Id]*sidecar.AclGateSnapshot{}},
	}
}

// The states a share world handed in, as the process's gate cache would hold them loaded: a
// sidecar.AclContractStateSource. Safe for concurrent use.
type shareStates struct {
	stateLock sync.Mutex
	snapshots map[sidecar.Id]*sidecar.AclGateSnapshot
}

var _ sidecar.AclContractStateSource = (*shareStates)(nil)

func (self *shareStates) State(networkId sidecar.Id) (*sidecar.AclGateSnapshot, sidecar.AclGateStatus) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	snapshot := self.snapshots[networkId]
	if snapshot == nil {
		return nil, sidecar.AclGateUnknown
	}
	return snapshot, sidecar.AclGateLoaded
}

// Every state is handed in whole, so a load asked for changes nothing.
func (self *shareStates) Changed(networkId sidecar.Id) {
}

// Each network's head row raised to its state's position, as api's sequencer raises it, the states kept, and a gate
// over them installed in place of any before, its heads read once before this returns, with sidecar.yml's switch on
// until the test ends.
func (self *SharePlatform) SetShareStates(ctx context.Context, states map[sidecar.Id]*sidecar.AclGateSnapshot) (returnErr error) {
	for networkId, snapshot := range states {
		if snapshot == nil || snapshot.Acl == nil {
			return fmt.Errorf("network %s's state holds no acl part", networkId)
		}
		self.network(server.Id(networkId))
		chain := sha256.Sum256(networkId.Bytes())
		if _, err := model.AdvanceNetworkAclHead(self.ctx, server.Id(networkId), max(1, snapshot.Pin.GetVersion()), chain[:], true); err != nil {
			return fmt.Errorf("network %s's head row: %w", networkId, err)
		}
		func() {
			self.states.stateLock.Lock()
			defer self.states.stateLock.Unlock()
			self.states.snapshots[networkId] = snapshot
		}()
	}
	loads := make(chan error, 1)
	settings := sidecar.DefaultAclContractGateSettings()
	settings.HeadsInterval = 0
	settings.OnHeads = func(networkCount int, err error) {
		select {
		case loads <- err:
		default:
		}
	}
	gate := self.controller.NewAclContractGate(self.ctx, self.states, settings)
	select {
	case err := <-loads:
		if err != nil {
			gate.Close()
			return fmt.Errorf("the gate's heads: %w", err)
		}
	case <-time.After(30 * time.Second):
		gate.Close()
		return errors.New("the gate read no heads")
	case <-self.ctx.Done():
		gate.Close()
		return self.ctx.Err()
	}
	restoreGate := self.controller.SetAclContractGate(gate)
	// a share's contract also asks the sharing network's standing (model.CheckNetworkShareCarries), which connect
	// installs from the abuse records: here the networks handed in have theirs, and no other has
	restoreStanding := model.Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
		_, status := self.states.State(sidecar.Id(networkId))
		return status == sidecar.AclGateLoaded, nil
	})
	restoreConfig := server.Testing_PushSidecarConfig("sidecar:\n  acl_contract_gate: {enabled: true}\n")
	self.t.Cleanup(func() {
		restoreConfig()
		restoreStanding()
		restoreGate()
		gate.Close()
	})
	return nil
}

// transfer_contract's payer_network_id for the contract, false for a contract server holds no row of.
func (self *SharePlatform) ContractPayer(ctx context.Context, contractId connect.Id) (payer sidecar.Id, found bool, returnErr error) {
	if r := server.HandleError(func() {
		server.Db(self.ctx, func(conn server.PgConn) {
			result, err := conn.Query(self.ctx, `SELECT payer_network_id FROM transfer_contract WHERE contract_id = $1`, server.Id(contractId))
			server.WithPgResult(result, err, func() {
				if result.Next() {
					var payerNetworkId *server.Id
					server.Raise(result.Scan(&payerNetworkId))
					if payerNetworkId != nil {
						payer, found = sidecar.Id(*payerNetworkId), true
					}
				}
			})
		})
	}); r != nil {
		return sidecar.Id{}, false, fmt.Errorf("transfer_contract: %v", r)
	}
	return payer, found, nil
}
