//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shipped provisioning source (DESIGN-COMPUTE §11.7's "The device's source") over the world of
// compute_world_enclaves_test.go: `ur daemon`'s and the sdk's own assignment, EnclaveBrokerProvision, on a sponsor's
// device, with none of the fixture's source in its place. The device takes its room and image from the signed policy,
// its machine and price from the catalog the hourly job publishes, its decisions from the member's phone, its guest's
// key from api by its own credential, and its host key from the room's SSH server.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Publishes the policy whose one room image also says its payload root and its end, which a device makes a room by.
func (self *computeEnclaveWorld) publishRoomImage() {
	self.t.Helper()
	self.publishPolicy(func(policy *sidecar.ComputePolicy) {
		line, err := sidecar.ParseEnclavePolicyLine(policy.Enclaves, nil)
		if err != nil {
			self.t.Fatal(err)
		}
		index := slices.IndexFunc(line.Cathedral.RoomImages, func(image *sidecar.EnclaveRoomImagePin) bool { return image.Version == self.image.Version })
		if index < 0 {
			self.t.Fatalf("the world pins no image %s", self.image.Version)
		}
		image := line.Cathedral.RoomImages[index]
		image.PayloadRootSha256, image.ExpiresMs = hex.EncodeToString(self.image.PayloadRootSha256[:]), self.image.ProfileExpiresMs
		if policy.Enclaves, err = json.Marshal(line); err != nil {
			self.t.Fatal(err)
		}
	})
}

// Runs the deployment's hourly price job once with Cathedral its one seller, which publishes the catalog.
func (self *computeEnclaveWorld) runPriceJob(ctx context.Context) {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	registry, err := computeservice.NewComputeProviderRegistry(&computeservice.ComputeProviderRegistryArgs{
		Settings: self.providers, Db: self.env.Db, Policy: self.verified.Load, Clock: sidecar.RealClock{},
		HttpClient: &http.Client{Transport: self.rooms},
		SecretFile: func(string) ([]byte, error) {
			return []byte("cathedral:\n  api_key: " + enclaveWorldApiKey + "\n"), nil
		},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	job, err := computeservice.NewComputeProviderPricesJob(&computeservice.ComputeProviderPricesJobArgs{
		Registry: registry, Db: db, Policy: self.verified.Load, Clock: sidecar.RealClock{},
	})
	if err != nil {
		self.t.Fatal(err)
	}
	if err := job.Run(ctx); err != nil {
		self.t.Fatalf("the hourly price job: %v", err)
	}
}

// The member's phone, whose person approves what the laptop files while the case runs.
type enclaveSourceApprover struct {
	sponsor *enclaveSponsor
	cancel  context.CancelFunc
	done    chan struct{}

	stateLock sync.Mutex
	approved  []sidecar.SidecarActionKind
	// How the last pass failed, nil once one went well.
	err error
	// Closed and replaced by each pass that went well.
	well chan struct{}
}

// How long the phone may go without a pass that goes well.
const enclaveSourceApproverWait = 30 * time.Second

// Approves each request the phone can, until close.
func newEnclaveSourceApprover(ctx context.Context, sponsor *enclaveSponsor) *enclaveSourceApprover {
	ctx, cancel := context.WithCancel(ctx)
	self := &enclaveSourceApprover{sponsor: sponsor, cancel: cancel, done: make(chan struct{}), well: make(chan struct{})}
	go func() {
		defer close(self.done)
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			// a pass goes again as a daemon's own record loop does: evs takes no entry while a revocation has the key turn
			err := self.pass(ctx)
			if ctx.Err() != nil {
				return
			}
			self.stateLock.Lock()
			self.err = err
			if err == nil {
				close(self.well)
				self.well = make(chan struct{})
			}
			self.stateLock.Unlock()
			if err != nil {
				sponsor.world.t.Logf("the phone's pass goes again: %v", err)
			}
			select {
			case <-tick.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	return self
}

// One look at the phone's requests, once the laptop's have left it.
func (self *enclaveSourceApprover) pass(ctx context.Context) error {
	if err := self.sponsor.record.Flush(ctx); err != nil {
		return err
	}
	approvals, err := self.sponsor.approver.Sidecar().ApprovalApprover()
	if err != nil {
		return err
	}
	approvals = approvals.WithDisclosureLines(self.sponsor.lines)
	items, err := approvals.Pending(ctx)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.Render == nil || !slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove) {
			continue
		}
		if err := approvals.Decide(ctx, item.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove}, sidecar.SidecarActConfirmed, nil); err != nil {
			return err
		}
		self.stateLock.Lock()
		self.approved = append(self.approved, item.Render.Kind)
		self.stateLock.Unlock()
	}
	return self.sponsor.approves.Flush(ctx)
}

// Checks what the person has approved so far.
func (self *enclaveSourceApprover) require(t testing.TB, kinds ...sidecar.SidecarActionKind) {
	t.Helper()
	self.stateLock.Lock()
	well := self.well
	self.stateLock.Unlock()
	late := time.NewTimer(enclaveSourceApproverWait)
	defer late.Stop()
	select {
	case <-well:
	case <-self.done:
	case <-late.C:
		t.Fatalf("the phone's passes keep failing: %v", self.failure())
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !slices.Equal(self.approved, kinds) {
		t.Fatalf("the phone approved kinds %v, not %v: %v", self.approved, kinds, self.err)
	}
}

// How the last pass failed, nil for one that went well.
func (self *enclaveSourceApprover) failure() error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.err
}

// Ends the phone's person, and waits for them.
func (self *enclaveSourceApprover) close() {
	self.cancel()
	<-self.done
}

// Makes shape the machine the world prices, offers and charges for.
func (self *computeEnclaveWorld) leadWithShape(shape string) {
	self.t.Helper()
	templates := slices.Clone(self.cathedral.Templates)
	index := slices.IndexFunc(templates, func(template *computeservice.ComputeCathedralTemplate) bool { return template.ShapeId == shape })
	if index < 0 {
		self.t.Fatalf("Cathedral has no template of %s", shape)
	}
	templates[0], templates[index] = templates[index], templates[0]
	self.cathedral.Templates = templates
}

// The sponsor's laptop with the source its host ships and nothing of the fixture's in its place, and its phone's gate.
func (self *computeEnclaveWorld) addShippedSponsor(ctx context.Context, name string) *enclaveSponsor {
	self.t.Helper()
	return self.addShippedSponsorWithKeys(ctx, name, nil)
}

// addShippedSponsor on a host that has a signed-in person make an indexer's key through keys, nil for no way.
func (self *computeEnclaveWorld) addShippedSponsorWithKeys(ctx context.Context, name string, keys sidecar.EnclaveAdminCommandRunner) *enclaveSponsor {
	t := self.t
	t.Helper()
	network := self.addNetwork(ctx, name, 2, func(name string, settings *sidecar.SidecarSettings) {
		self.configureEnclaveDevice(name, settings)
		settings.Enclave.Client.Provision, settings.Enclave.Client.IndexerKeys = sidecar.EnclaveBrokerProvision, keys
	})
	self.paidLot(ctx, sidecar.Id(network.NetworkId), 20*computeLedgerCredit)
	self.awaitProjection(ctx, "broker", self.callers, network.Clients[len(network.Clients)-1])
	self.awaitStanding(ctx, self.standings, sidecar.Id(network.NetworkId))
	approval := newComputeBudgetApproval(ctx, self.computeLedgerWorld, network)
	if _, err := self.InstallApprovalGate(ctx, approval.approver); err != nil {
		t.Fatal(err)
	}
	self.authority.enroll(approval.requester)
	core := approval.requester.Sidecar()
	policy, err := self.policy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.signed, Sources: []sidecar.ComputePolicySource{self.tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
	registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: policy.Store})
	if err != nil {
		t.Fatal(err)
	}
	return &enclaveSponsor{
		world: self, device: approval.requester, approver: approval.approver, record: approval.records[0], approves: approval.records[1],
		gate: approval.gate, policy: policy, lines: enclaveFixtureDisclosureLines{registry: registry},
	}
}

// Gives the sponsor's device its overlay's dial to a room's SSH server, as its host's tunnel does.
func (self *enclaveSponsor) installRoomDial() {
	t := self.world.t
	t.Helper()
	remove, err := self.device.Sidecar().InstallSshRoster(
		func(context.Context, sidecar.Id, sidecar.Id) (net.Conn, error) {
			return nil, errors.New("no device of the member's serves ssh here")
		},
		func(ctx context.Context, networkId sidecar.Id, sidecarId sidecar.Id) (net.Conn, error) {
			room := self.world.rooms.of(sidecarId)
			if room == nil || networkId != self.networkId() {
				return nil, errors.New("no such room on this overlay")
			}
			room.stateLock.Lock()
			address := room.sshAddress
			room.stateLock.Unlock()
			if address == "" {
				return nil, errors.New("the room serves no ssh yet")
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", address)
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
}

// The device's own launcher and controls, as a card reads them.
func (self *enclaveSponsor) openShipped() {
	t := self.world.t
	t.Helper()
	lifecycle, err := self.device.Sidecar().EnclaveLifecycle()
	if err != nil {
		t.Fatalf("the shipped source's controls: %v", err)
	}
	self.lifecycle = lifecycle
}

// A person's device launches, stops, starts and removes a room with the source its host ships. Before the signed policy
// says a room's image whole it offers none, and before the device can check a room it asks nobody to approve one. A
// restart nobody approved is refused.
func TestComputeEnclaveShippedSource(t *testing.T) {
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		world.runPriceJob(ctx)
		laptop := world.addShippedSponsor(ctx, "enclave-source")
		person := newEnclaveSourceApprover(ctx, laptop)
		defer person.close()
		core := laptop.device.Sidecar()
		const name = "orchid-bench"
		spec := laptop.newSpec(name)

		// closed: the first policy pins the machine and an image without its payload root
		launcher, err := core.EnclaveLauncher()
		if err != nil {
			t.Fatal(err)
		}
		if machines, err := launcher.Machines(ctx); !errors.Is(err, sidecar.ErrEnclaveNoProvider) {
			t.Fatalf("a policy that pins no room to make offers %d machines: %v", len(machines), err)
		}
		if _, err := launcher.Plan(ctx, spec); !errors.Is(err, sidecar.ErrEnclaveNoProvider) {
			t.Fatalf("a launch under a policy that pins no room to make: %v", err)
		}

		world.publishRoomImage()
		if err := laptop.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		machines, err := launcher.Machines(ctx)
		if err != nil || len(machines) != len(world.cathedral.Templates) {
			t.Fatalf("the catalog's machines: %d of %d, %v", len(machines), len(world.cathedral.Templates), err)
		}
		index := slices.IndexFunc(machines, func(machine *sidecar.EnclaveShape) bool { return machine.ShapeId == enclaveWorldShape })
		if index < 0 || *machines[index] != (sidecar.EnclaveShape{Provider: sidecar.EnclaveProviderCathedral, ShapeId: enclaveWorldShape, HourNanoUsd: world.hourNanoUsd()}) {
			t.Fatalf("the catalog's %s: %+v", enclaveWorldShape, machines)
		}
		// a host with no way to a signed-in person's key offers no indexer
		if shape, err := launcher.IndexerShape(ctx); !errors.Is(err, sidecar.ErrEnclaveIndexerUnavailable) {
			t.Fatalf("an indexer nobody could make the key of: %q, %v", shape, err)
		}
		// no registered SSH key and no overlay: it could never check the room
		if _, err := launcher.Plan(ctx, spec); !errors.Is(err, sidecar.ErrSshDeviceKeyRefused) {
			t.Fatalf("a launch the device could not check: %v", err)
		}
		par15RegisterSsh(t, ctx, core)
		if _, err := launcher.Plan(ctx, spec); !errors.Is(err, sidecar.ErrRemoteHarnessUnavailable) {
			t.Fatalf("a launch the device could not reach: %v", err)
		}
		laptop.installRoomDial()
		if review, err := laptop.launch(ctx, spec); !errors.Is(err, sidecar.ErrDisclosureRequired) || review == nil || review.HourNanoUsd != world.hourNanoUsd() {
			t.Fatalf("a launch before the provider's disclosure: %+v, %v", review, err)
		}
		if rooms := world.rooms.all(); len(rooms) != 0 {
			t.Fatalf("%d rooms were made before anyone approved one", len(rooms))
		}
		person.require(t)
		laptop.openShipped()

		// one approval, one room, whose key the device minted by its own credential
		laptop.acknowledge(ctx)
		first := laptop.mustLaunch(ctx, spec)
		person.require(t, sidecar.SidecarActionEnclaveCreate)
		if rooms := world.rooms.all(); len(rooms) != 1 {
			t.Fatalf("one approved launch made %d rooms", len(rooms))
		}

		laptop.change(ctx, first, false)
		laptop.awaitState(ctx, first.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		if row := laptop.row(ctx, first.SidecarId); row.GetRevokedAt() == 0 {
			t.Fatal("the stopped incarnation is still admitted")
		}
		// a restart with no approval has no proof this device can show
		if target, err := laptop.lifecycle.Start(ctx, first, sidecar.SidecarActConfirmed); !errors.Is(err, sidecar.ErrSidecarGateDenied) || target != (sidecar.EnclaveLifecycleTarget{}) {
			t.Fatalf("a restart nobody approved: %+v, %v", target, err)
		}
		person.require(t, sidecar.SidecarActionEnclaveCreate)

		again := sidecar.EnclaveLaunchSpec{Name: name, StartId: first.EnclaveId}
		second := laptop.mustLaunch(ctx, again)
		if second.EnclaveId != first.EnclaveId || second.Incarnation != 2 || second.SidecarId == first.SidecarId {
			t.Fatalf("the approved start gave %+v after %+v", second, first)
		}
		person.require(t, sidecar.SidecarActionEnclaveCreate, sidecar.SidecarActionEnclaveCreate)

		laptop.change(ctx, second, true)
		person.require(t, sidecar.SidecarActionEnclaveCreate, sidecar.SidecarActionEnclaveCreate, sidecar.SidecarActionEnclaveDelete)
		rooms := world.rooms.all()
		if len(rooms) != 2 || rooms[1].state() != "deleted" {
			t.Fatalf("after the removal: %s", world.rooms.describe())
		}
		if row := laptop.row(ctx, second.SidecarId); row.GetRevokedAt() == 0 {
			t.Fatal("the removed incarnation is still admitted")
		}
		if saved := laptop.saved(ctx, second.EnclaveId, second.Incarnation); saved != nil {
			t.Fatal("the removed enclave's settings are still in the vault")
		}
		record := world.record(ctx, laptop.networkId(), second)
		if record == nil || !record.VmGone || record.RemovedTime.IsZero() {
			t.Fatalf("the removed enclave at the broker: %+v", record)
		}
		for _, room := range rooms {
			for _, private := range []string{name, sidecar.EvsKeyId(laptop.networkId())} {
				if bytes.Contains(room.body, []byte(private)) {
					t.Errorf("the provider read %q", private)
				}
			}
		}
	})
}

// A launch cut off (DESIGN-COMPUTE §11.7), with the shipped source against the real broker. A device that leaves once the
// broker took its report leaves an enclave that runs and is charged, which it stops at its next chance. One that leaves
// while the guest joins leaves an admitted guest whose room fails, which the next start revokes before it admits its
// own. A lost answer costs neither a room, a try nor an approval, and a removal cut off after its delete is asked for
// again.
func TestComputeEnclaveShippedCutOff(t *testing.T) {
	const joiningTimeout = 20 * time.Second
	runComputeEnclaveTest(t, func(settings *computeservice.EnclaveOrchestratorSettings) {
		settings.Enclave.JoiningTimeout = joiningTimeout
	}, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		world.runPriceJob(ctx)
		laptop := world.addShippedSponsor(ctx, "enclave-cut")
		person := newEnclaveSourceApprover(ctx, laptop)
		defer person.close()
		world.publishRoomImage()
		if err := laptop.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		par15RegisterSsh(t, ctx, laptop.device.Sidecar())
		laptop.installRoomDial()
		laptop.openShipped()
		laptop.acknowledge(ctx)
		spec := laptop.newSpec("cut-bench")

		// leaves launches spec and closes the laptop once the broker served the given one of its two provision requests
		leaves := func(spec sidecar.EnclaveLaunchSpec, incarnation uint64, last int, step int) sidecar.EnclaveLifecycleTarget {
			t.Helper()
			launchCtx, leave := context.WithTimeout(ctx, enclaveWorldLaunchWait)
			defer leave()
			provisions := 0
			lose := func(request *http.Request, serve func()) bool {
				if !strings.HasSuffix(request.URL.Path, "/provision") {
					return false
				}
				provisions += 1
				if provisions != last {
					return false
				}
				serve()
				leave()
				return true
			}
			world.lose.Store(&lose)
			defer world.lose.Store(nil)
			review, err := laptop.launch(launchCtx, spec)
			if err == nil || review == nil || review.Incarnation != incarnation || launchCtx.Err() != context.Canceled {
				t.Fatalf("the launch of incarnation %d its laptop left: %+v, %v (%v; the phone: %v)", incarnation, review, err, launchCtx.Err(), person.failure())
			}
			saved := laptop.saved(ctx, review.EnclaveId, incarnation)
			if saved == nil || saved.Step != step || saved.SidecarId == nil {
				t.Fatalf("incarnation %d after its laptop left: %+v", incarnation, saved)
			}
			return sidecar.EnclaveLifecycleTarget{EnclaveId: review.EnclaveId, Incarnation: incarnation, SidecarId: *saved.SidecarId}
		}

		// past the report: the enclave runs, and its settings do not say so yet
		first := leaves(spec, 1, 2, sidecar.EnclaveStepJoined)
		laptop.awaitState(ctx, first.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_RUNNING)
		laptop.change(ctx, first, false)
		if saved := laptop.saved(ctx, first.EnclaveId, 1); saved == nil || saved.Step != sidecar.EnclaveStepRunning {
			t.Fatalf("the enclave that ran unsaved, once it was stopped: %+v", saved)
		}
		laptop.awaitState(ctx, first.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)

		// past the bundle: the guest joins, nobody reports it ready, and its room fails at its timeout
		again := sidecar.EnclaveLaunchSpec{Name: spec.Name, StartId: first.EnclaveId}
		second := leaves(again, 2, 1, sidecar.EnclaveStepAdmitted)
		laptop.awaitState(ctx, second.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_FAILED)
		laptop.awaitDestroyed(ctx, second)
		if row := laptop.row(ctx, second.SidecarId); row == nil || row.GetRevokedAt() != 0 {
			t.Fatalf("the failed room's guest before the next start: %+v", row)
		}

		// each of the next start's requests loses one answer
		var lostLock sync.Mutex
		lost := map[string]int{}
		lose := func(request *http.Request, serve func()) bool {
			kind := request.Method + " " + request.URL.Path[strings.LastIndex(request.URL.Path, "/")+1:]
			switch kind {
			case "POST start", "GET evidence", "POST provision":
			default:
				return false
			}
			lostLock.Lock()
			lost[kind] += 1
			count := lost[kind]
			lostLock.Unlock()
			// the broker gives a room's one evidence answer once, so its ask is lost on the way there
			if kind == "GET evidence" {
				return count == 1
			}
			// the bundle's answer, and then the report's
			if count != 1 && (kind != "POST provision" || count != 2) {
				return false
			}
			serve()
			return true
		}
		world.lose.Store(&lose)
		third := laptop.mustLaunch(ctx, again)
		world.lose.Store(nil)
		if third.Incarnation != 3 || lost["POST start"] != 2 || lost["GET evidence"] < 2 || lost["POST provision"] != 2 {
			t.Fatalf("the start that lost answers: %+v after %v", third, lost)
		}
		if rooms := world.rooms.all(); len(rooms) != 3 {
			t.Fatalf("three starts made %d rooms", len(rooms))
		}
		revoked, admitted := laptop.row(ctx, second.SidecarId).GetRevokedAt(), laptop.row(ctx, third.SidecarId).GetAdmittedAt()
		if revoked == 0 || admitted <= revoked {
			t.Fatalf("the failed room's guest was revoked at %d and the next admitted at %d", revoked, admitted)
		}
		create := sidecar.SidecarActionEnclaveCreate
		person.require(t, create, create, create)

		// the broker deletes the room, and the laptop never hears of it
		remove := func(request *http.Request, serve func()) bool {
			if request.Method != http.MethodDelete {
				return false
			}
			serve()
			return true
		}
		world.lose.Store(&remove)
		review, err := laptop.lifecycle.ReviewChange(ctx, third.EnclaveId, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := laptop.lifecycle.ConfirmChange(ctx, *review, sidecar.SidecarActConfirmed); !errors.Is(err, sidecar.ErrEnclaveRemovalPending) {
			t.Fatalf("a removal whose delete was never answered: %v", err)
		}
		world.lose.Store(nil)
		if saved := laptop.saved(ctx, third.EnclaveId, 3); saved == nil {
			t.Fatal("the unfinished removal left no settings to ask for it again by")
		}
		laptop.change(ctx, third, true)
		if saved := laptop.saved(ctx, third.EnclaveId, 3); saved != nil {
			t.Fatalf("the removed enclave's settings: %+v", saved)
		}
		if record := world.record(ctx, laptop.networkId(), third); record == nil || !record.VmGone || record.RemovedTime.IsZero() {
			t.Fatalf("the removed enclave at the broker: %+v", record)
		}
		person.require(t, create, create, create, sidecar.SidecarActionEnclaveDelete, sidecar.SidecarActionEnclaveDelete)
	})
}

// What an Owner's own program does beside a launch: it stands by for enclaveId, runs the one command it expects with
// their admin token, and answers the key alone.
func (self *enclaveSponsor) standForKey(ctx context.Context, keys *sidecar.EnclaveKeyRelay, enclaveId sidecar.Id) error {
	command, err := keys.Stand(ctx, enclaveId)
	if err != nil {
		return err
	}
	allowed, err := sidecar.EnclaveIndexerKeyCommand(enclaveId, nil)
	if err != nil {
		return err
	}
	if command.Method != allowed.Method || command.Path != allowed.Path || !bytes.Equal(command.Body, allowed.Body) {
		return fmt.Errorf("the launch asked for %s %s %s", command.Method, command.Path, command.Body)
	}
	body, err := self.RunAdminCommand(ctx, command)
	if err != nil {
		return err
	}
	answer := &struct {
		AuthKey string `json:"auth_key"`
	}{}
	if err := json.Unmarshal(body, answer); err != nil {
		return err
	}
	if answer.AuthKey == "" {
		return fmt.Errorf("api made no key: %s", body)
	}
	return keys.Answer(enclaveId, answer.AuthKey)
}

// The network's indexer from the source an Owner's host ships. Its room follows the mailboxes the signed config names,
// their own program makes its key while the device only waits for it, and it runs as the network's one indexer, on a
// device that has registered no SSH key, since an indexer has no login. What it does with mail is TestE2eUserEnc4Indexer's.
func TestComputeEnclaveShippedIndexer(t *testing.T) {
	runComputeEnclaveTest(t, nil, func(ctx context.Context, world *computeEnclaveWorld) {
		t := world.t
		const shape = "cpu-1"
		world.leadWithShape(shape)
		world.extension = &enclaveWorldExtension{
			startIndexer: func(context.Context, *enclaveRoom, *sidecar.EnclaveGuestJoined, netip.Addr) (*sidecar.EnclaveDaemonIndexer, error) {
				done := make(chan struct{})
				return &sidecar.EnclaveDaemonIndexer{
					Service: &sidecar.EnclaveDaemonService{Done: done, Close: sync.OnceFunc(func() { close(done) })},
					Health:  func() (mailReceiverUp, searchUp bool) { return true, true },
				}, nil
			},
		}
		world.runPriceJob(ctx)
		keys := sidecar.NewEnclaveKeyRelay(sidecar.RealClock{}, nil)
		laptop := world.addShippedSponsorWithKeys(ctx, "enclave-mail", keys)
		person := newEnclaveSourceApprover(ctx, laptop)
		defer person.close()
		world.publishRoomImage()
		if err := laptop.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		launcher, err := laptop.device.Sidecar().EnclaveLauncher()
		if err != nil {
			t.Fatal(err)
		}
		if chosen, err := launcher.IndexerShape(ctx); err != nil || chosen != shape {
			t.Fatalf("the setup chose %q, not %s: %v", chosen, shape, err)
		}
		laptop.acknowledge(ctx)
		reserve := false
		spec := sidecar.EnclaveLaunchSpec{Name: "orchid-mail", Provider: sidecar.EnclaveProviderCathedral, Shape: shape, Role: "indexer", ReserveMonth: &reserve}
		review, err := launcher.Plan(ctx, spec)
		if err != nil || !review.NeedsKey || review.HourNanoUsd != world.hourNanoUsd() {
			t.Fatalf("the review of the indexer: %+v, %v", review, err)
		}

		launchCtx, cancel := context.WithTimeout(ctx, enclaveWorldLaunchWait)
		defer cancel()
		stood := make(chan error, 1)
		go func() {
			stood <- laptop.standForKey(launchCtx, keys, review.EnclaveId)
		}()
		if err := keys.AwaitStand(launchCtx, review.EnclaveId); err != nil {
			t.Fatal(err)
		}
		if err := launcher.Launch(launchCtx, spec, *review, sidecar.SidecarActConfirmed); err != nil {
			cancel()
			t.Fatalf("launch the indexer: %v, its key: %v\n%s", err, <-stood, world.rooms.describe())
		}
		if err := <-stood; err != nil {
			t.Fatalf("the Owner's program: %v", err)
		}
		person.require(t, sidecar.SidecarActionEnclaveCreate)
		target := laptop.requireRunningAs(ctx, review.EnclaveId, 1, true)
		if rooms := world.rooms.all(); len(rooms) != 1 {
			t.Fatalf("one approved launch made %d rooms", len(rooms))
		}
		// the launch designated it, and a network has one
		if again, err := launcher.IndexerShape(ctx); !errors.Is(err, sidecar.ErrEnclaveIndexerUnavailable) {
			t.Fatalf("the setup offers a second indexer of %q: %v", again, err)
		}

		laptop.openShipped()
		laptop.change(ctx, target, true)
		person.require(t, sidecar.SidecarActionEnclaveCreate, sidecar.SidecarActionEnclaveDelete)
		if row := laptop.row(ctx, target.SidecarId); row.GetRevokedAt() == 0 {
			t.Fatal("the removed indexer is still admitted")
		}
	})
}
