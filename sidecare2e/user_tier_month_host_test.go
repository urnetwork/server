//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// A sponsor's laptop that starts, keeps, stops and removes enclaves for TIER-9
// and TIER-10. The stock launcher, lifecycle and keeper decide everything, the
// sponsor's phone approves each start and removal, and the stock broker's
// orchestrator holds the month. A keeper's restart, which nobody approves, is
// asked of the broker's own route. Only the machine and its guest are
// synthetic: no guest answers a provisioning call, so the host here places a
// room where the product's provisioner would install one.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	tierMonthShape = "cpu-1"
	// The seeded seller's hour with the markup, and 30 days of it: $4.32.
	tierMonthHourNanoUsd = int64(6_000_000)
	tierMonthNanoUsd     = 720 * tierMonthHourNanoUsd

	tierMonthDisclosure = "enclave:" + sidecar.EnclaveProviderCathedral

	// A meter pass books what ended within the last day.
	tierMonthMeterStep = 20 * time.Hour
)

// The host of one sponsor's laptop. The daemon calls it while a command waits,
// so nothing here ends the test: each step answers its error.
type tierMonthHost struct {
	// Which device may keep an enclave, and what the enclave has reserved: the product's own answers.
	*sidecar.EnclaveKeeperHost
	world     *tierDesk
	sponsor   *computeBudgetApproval
	approvals *sidecar.ApprovalApprover
	rooms     *payEnclaves
	store     *sidecar.EnclaveSettingsStore
	lifecycle *sidecar.EnclaveLifecycle
	// The laptop's own client of the broker, which the keeper asks.
	broker *sidecar.ComputeServiceClient

	// How many mailboxes the network wants indexed. Set while no command runs.
	mailboxCount int

	stateLock sync.Mutex
	// What the phone showed for each request it approved, in order.
	cards []string
	// Each launch's effect, by the key its approval gave it.
	effects map[string][]byte
	stops   map[sidecar.EnclaveLifecycleTarget]sidecar.EnclaveStopRecord
	revoked map[sidecar.EnclaveLifecycleTarget]bool
	retired map[sidecar.EnclaveLifecycleTarget]bool
}

// An effect that only files its request. The launch runs the real one.
type tierMonthFiling struct{}

// Files nothing.
func (self tierMonthFiling) Run(context.Context, []byte) ([]byte, error) {
	return nil, sidecar.ErrSidecarEffectNotDone
}

// The enclave's incarnation as the store names it.
func (self *tierMonthHost) ref(target sidecar.EnclaveLifecycleTarget) computeservice.EnclaveIncarnation {
	return computeservice.EnclaveIncarnation{
		NetworkId: self.sponsor.networkId, EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
	}
}

// See sidecar.EnclaveLaunchHost. The seller offers one shape at one price.
func (self *tierMonthHost) Quote(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveLaunchQuote, error) {
	if review.Shape != self.rooms.shape || review.Provider != sidecar.EnclaveProviderCathedral {
		return sidecar.EnclaveLaunchQuote{}, sidecar.ErrEnclaveShapeUnoffered
	}
	if 1 < review.Incarnation {
		last, err := self.rooms.store.Read(ctx, computeservice.EnclaveIncarnation{
			NetworkId: self.sponsor.networkId, EnclaveId: review.EnclaveId, Incarnation: review.Incarnation - 1,
		})
		if err != nil {
			return sidecar.EnclaveLaunchQuote{}, err
		}
		if !last.VmGone {
			return sidecar.EnclaveLaunchQuote{}, sidecar.ErrEnclaveLaunchChanged
		}
	}
	return sidecar.EnclaveLaunchQuote{
		Provider: review.Provider, HourNanoUsd: self.rooms.hourly, StoppedIncarnation: review.Incarnation - 1,
	}, nil
}

// See sidecar.EnclaveShapeSource.
func (self *tierMonthHost) EnclaveShapes(ctx context.Context) ([]*sidecar.EnclaveShape, error) {
	return []*sidecar.EnclaveShape{{
		Provider: sidecar.EnclaveProviderCathedral, ShapeId: self.rooms.shape, HourNanoUsd: self.rooms.hourly,
	}}, ctx.Err()
}

// See sidecar.EnclaveIndexerQuoteHost. The seller quotes the one room it has,
// and the launcher decides whether that room is the one for these mailboxes.
func (self *tierMonthHost) QuoteIndexer(_ context.Context, networkId sidecar.Id, reserveMonth bool) (sidecar.EnclaveIndexerQuote, error) {
	if networkId != self.sponsor.networkId {
		return sidecar.EnclaveIndexerQuote{}, sidecar.ErrEnclaveIndexerUnavailable
	}
	quote := sidecar.EnclaveIndexerQuote{
		Tier: "pro", Provider: sidecar.EnclaveProviderCathedral, Shape: self.rooms.shape, MailboxCount: self.mailboxCount,
		MonthlyNanoUsd: uint64(730 * self.rooms.hourly), HourNanoUsd: self.rooms.hourly,
		ReserveOptOut: !reserveMonth, PinnedHost: true, Disclosure: tierMonthDisclosure,
	}
	if reserveMonth {
		quote.ReserveNanoUsd, quote.ReserveFunded = uint64(720*self.rooms.hourly), true
	}
	return quote, nil
}

// See sidecar.EnclaveLaunchHost. The laptop files the request, and the phone
// reads its card and approves it.
func (self *tierMonthHost) Decide(ctx context.Context, canonical []byte) (*bridge.Signed, error) {
	stored, err := sidecar.ParseStoredCanonicalAction(canonical)
	if err != nil {
		return nil, err
	}
	action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskHigh, sidecar.SidecarRiskNormal, nil, nil)
	if err != nil {
		return nil, err
	}
	action.Effect = tierMonthFiling{}
	var pending *sidecar.ApprovalPendingError
	if err := self.sponsor.requester.Sidecar().Authorize(ctx, action, nil); !errors.As(err, &pending) {
		return nil, fmt.Errorf("the request did not wait for the phone: %w", err)
	}
	if err := self.sponsor.records[0].Flush(ctx); err != nil {
		return nil, err
	}
	items, err := self.approvals.Pending(ctx)
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == pending.ApprovalId })
	if index < 0 || items[index].Render == nil || !slices.Contains(items[index].Decisions, sidecar.SidecarDecisionApprove) {
		return nil, errors.New("the phone cannot approve the request")
	}
	if err := self.approvals.Decide(ctx, pending.ApprovalId, &sidecar.SidecarRequestDecision{
		Decision: sidecar.SidecarDecisionApprove, RequestSha256: items[index].RequestSha256,
	}, sidecar.SidecarActConfirmed, nil); err != nil {
		return nil, fmt.Errorf("approve on the phone: %w", err)
	}
	if err := self.sponsor.records[1].Flush(ctx); err != nil {
		return nil, err
	}
	if err := self.sponsor.gate.Inbox().Poll(ctx); err != nil {
		return nil, err
	}
	state, err := self.sponsor.ledger.State(pending.ApprovalId)
	if err != nil {
		return nil, err
	}
	if state == nil || len(state.Decisions) != 1 {
		return nil, errors.New("the laptop did not receive the phone's one decision")
	}
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(state.Decisions[0], signed); err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.cards = append(self.cards, items[index].Render.Text())
	return signed, nil
}

// The newest card the phone approved.
func (self *tierMonthHost) card(t testing.TB, count int) string {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.cards) != count {
		t.Fatalf("the phone approved %d requests, want %d", len(self.cards), count)
	}
	return self.cards[count-1]
}

// The role as the protocol has it.
func tierMonthRole(role string) (protocol.EnclaveRole, error) {
	switch role {
	case "agents":
		return protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, nil
	case "indexer":
		return protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER, nil
	}
	return protocol.EnclaveRole_ENCLAVE_ROLE_UNSPECIFIED, sidecar.ErrEnclaveSettingsInvalid
}

// See sidecar.EnclaveLaunchHost. The broker takes the exact approved bytes.
func (self *tierMonthHost) Run(ctx context.Context, review sidecar.EnclaveLaunchReview, canonical []byte, effectKey []byte) ([]byte, error) {
	spend, ok := sidecar.ApprovalSpendFromContext(ctx)
	if !ok {
		return nil, sidecar.ErrSidecarEffectNotDone
	}
	role, err := tierMonthRole(review.Role)
	if err != nil {
		return nil, err
	}
	target := sidecar.EnclaveLifecycleTarget{EnclaveId: review.EnclaveId, Incarnation: review.Incarnation, SidecarId: sidecar.NewId()}
	request, err := self.rooms.request(self.ref(target), role, review.ReserveMonth)
	if err != nil {
		return nil, err
	}
	request.ApprovedAction, request.Kept = canonical, review.Keeper
	request.Authorization = &computeservice.EnclaveAuthorization{ApprovalId: spend.ApprovalId}
	if copy(request.Authorization.EffectKey[:], effectKey) != len(request.Authorization.EffectKey) {
		return nil, sidecar.ErrSidecarEffectNotDone
	}
	start := self.rooms.rooms.Create
	if 1 < review.Incarnation {
		start = self.rooms.rooms.Start
	}
	if _, err := start(ctx, request); err != nil {
		return nil, err
	}
	if err := self.save(ctx, &review, target, request.Spec.Bootstrap); err != nil {
		return nil, err
	}
	effect := review.EnclaveId.Bytes()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.effects[string(effectKey)] = effect
	return effect, nil
}

// Appends the incarnation to the sponsor's settings file, as the provisioner's
// last step does.
func (self *tierMonthHost) save(ctx context.Context, review *sidecar.EnclaveLaunchReview, target sidecar.EnclaveLifecycleTarget, bootstrap []byte) error {
	read, err := self.store.Read(ctx, target.EnclaveId)
	if err != nil {
		return err
	}
	file := &sidecar.EnclaveSettingsFile{
		Version: 1, EnclaveId: target.EnclaveId, Name: review.Name, Role: review.Role, Shape: review.Shape,
		Provider: review.Provider, Label: review.Label, Egress: review.Egress,
	}
	if read.File != nil {
		copied := *read.File
		file = &copied
	}
	file.Incarnations = append(slices.Clone(file.Incarnations), &sidecar.EnclaveProvisionState{
		Incarnation: target.Incarnation, Step: sidecar.EnclaveStepRunning, Tries: 1, SidecarId: &target.SidecarId,
		Bootstrap: bootstrap, StepMs: self.world.clock.Now().UnixMilli(),
	})
	_, err = self.store.Write(ctx, read, file)
	return err
}

// See sidecar.EnclaveLaunchHost.
func (self *tierMonthHost) Lookup(_ context.Context, _ []byte, effectKey []byte) (*sidecar.SidecarOutcome, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if effect := self.effects[string(effectKey)]; effect != nil {
		return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: effect}, nil
	}
	return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
}

// See sidecar.EnclaveLifecycleHost.
func (self *tierMonthHost) DeviceLifecycle() *sidecar.EnclaveLifecycle {
	return self.lifecycle
}

// The broker's row as the sponsor's devices read it.
func (self *tierMonthHost) view(ctx context.Context, ref computeservice.EnclaveIncarnation) (*computeservice.EnclaveRecord, *protocol.EnclaveView, sidecar.EnclaveStopRecord, error) {
	row, err := self.rooms.store.Read(ctx, ref)
	if err != nil {
		return nil, nil, sidecar.EnclaveStopRecord{}, err
	}
	cut, err := self.rooms.store.BalanceStopTime(ctx, ref)
	if err != nil {
		return nil, nil, sidecar.EnclaveStopRecord{}, err
	}
	stop := func() sidecar.EnclaveStopRecord {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		for target, reason := range self.stops {
			if target.EnclaveId == ref.EnclaveId && target.Incarnation == ref.Incarnation {
				return reason
			}
		}
		if row.VmGone && row.State == protocol.EnclaveState_ENCLAVE_STATE_STOPPED && !cut.IsZero() {
			return sidecar.EnclaveStopRecord{Cause: sidecar.EnclaveStopBalance}
		}
		return sidecar.EnclaveStopRecord{}
	}()
	return row, &protocol.EnclaveView{
		EnclaveId: ref.EnclaveId.Bytes(), Incarnation: ref.Incarnation, Role: row.Role, Provider: string(row.Provider),
		Shape: row.ShapeId, State: row.State, BootstrapSha256: row.BootstrapSha256[:], PricePerHour: uint64(row.PricePerHourNanoUsd),
	}, stop, nil
}

// See sidecar.EnclaveInspector, which `ur enclave show` reads.
func (self *tierMonthHost) InspectEnclave(ctx context.Context, enclaveId sidecar.Id, incarnation uint64) (*sidecar.EnclaveInspection, error) {
	row, view, stop, err := self.view(ctx, computeservice.EnclaveIncarnation{
		NetworkId: self.sponsor.networkId, EnclaveId: enclaveId, Incarnation: incarnation,
	})
	if err != nil {
		return nil, err
	}
	if row.StateCause == computeservice.EnclaveCauseProviderLost {
		stop = sidecar.EnclaveStopRecord{Cause: sidecar.EnclaveStopLoss}
	}
	return &sidecar.EnclaveInspection{View: view, StopCause: string(stop.Cause)}, nil
}

// What the enclave's keeper sees of the month: the room, its stop and the balance.
func (self *tierMonthHost) observe(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
	row, view, stop, err := self.view(ctx, self.ref(target))
	if err != nil {
		return nil, err
	}
	balance, err := self.world.client(self.sponsor.requester).Balance(ctx)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return &sidecar.EnclaveKeeperObservation{
		View: view, Stop: stop, PinnedHost: true, Administrator: true, Revoked: row.VmGone && (stop.Cause != "" || self.revoked[target]),
		ProviderLost: row.State == protocol.EnclaveState_ENCLAVE_STATE_FAILED && row.StateCause == computeservice.EnclaveCauseProviderLost,
		BalanceReady: balance.State.CanPay() && 0 < balance.AvailableNanoUsd,
	}, nil
}

// The synthetic guest has no row in the config, so a revocation is kept here.
func (self *tierMonthHost) revoke(_ context.Context, target sidecar.EnclaveLifecycleTarget) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.revoked[target] = true
	return nil
}

// The person's stop, through the broker's own.
func (self *tierMonthHost) stop(ctx context.Context, target sidecar.EnclaveLifecycleTarget) error {
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.stops[target] = sidecar.EnclaveStopRecord{Cause: sidecar.EnclaveStopPerson}
	}()
	_, err := self.rooms.rooms.Stop(ctx, self.ref(target))
	return err
}

// What is left of the enclave, for its removal.
func (self *tierMonthHost) status(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (sidecar.EnclaveRemovalStatus, error) {
	row, err := self.rooms.store.Read(ctx, self.ref(target))
	if err != nil {
		return sidecar.EnclaveRemovalStatus{}, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return sidecar.EnclaveRemovalStatus{
		Known: true, Revoked: self.revoked[target], VmGone: row.VmGone, CardsRetired: self.retired[target],
	}, nil
}

// The keeper's restart. The month its enclave has open stays the one it draws,
// so the start asks for no other.
func (self *tierMonthHost) startNext(ctx context.Context, target sidecar.EnclaveLifecycleTarget, _ bool) error {
	read, err := self.store.Read(ctx, target.EnclaveId)
	if err != nil {
		return err
	}
	if read.File == nil {
		return sidecar.ErrEnclaveSettingsUnavailable
	}
	role, err := tierMonthRole(read.File.Role)
	if err != nil {
		return err
	}
	next := sidecar.EnclaveLifecycleTarget{EnclaveId: target.EnclaveId, Incarnation: target.Incarnation + 1, SidecarId: sidecar.NewId()}
	room, err := self.rooms.request(self.ref(next), role, false)
	if err != nil {
		return err
	}
	// Nobody signs a keeper's start, and the broker refuses one that carries an
	// approval, so it says nothing of the month: the person's choice stands.
	key, err := sidecar.EnclaveStartEffectKey(sidecar.EnclaveStartKeeper, room.Spec.Bootstrap)
	if err != nil {
		return err
	}
	view := &protocol.EnclaveView{}
	if err := self.broker.PostIdempotent(ctx, "/v1/enclaves/"+sidecar.EvsKeyId(target.EnclaveId)+"/start", base64.RawURLEncoding.EncodeToString(key[:]), &protocol.EnclaveCreateRequest{
		StartAuthority: sidecar.EnclaveStartKeeper, Role: role, Shape: room.Spec.ShapeId, ProviderPreference: []string{read.File.Provider},
		Bootstrap: room.Spec.Bootstrap, BootstrapSha256: room.Spec.BootstrapSha256,
	}, view, 1024*1024); err != nil {
		return err
	}
	if !bytes.Equal(view.EnclaveId, target.EnclaveId.Bytes()) || view.Incarnation != next.Incarnation {
		return fmt.Errorf("the broker started %x's incarnation %d, want %d", view.EnclaveId, view.Incarnation, next.Incarnation)
	}
	return self.save(ctx, &sidecar.EnclaveLaunchReview{}, next, room.Spec.Bootstrap)
}

// Whether the person's settings name the caller's device as the keeper of the
// enclave in current.
func (self *tierMonthHost) keeps(ctx context.Context, caller *computeservice.ComputeCaller, current *computeservice.EnclaveRecord) bool {
	if current == nil || caller.NetworkId != self.sponsor.networkId {
		return false
	}
	read, err := self.store.Read(ctx, current.Ref.EnclaveId)
	return err == nil && read.File != nil && read.File.Keeper != nil && *read.File.Keeper == caller.SidecarId
}

// See computeservice.EnclaveBrokerAuthority. A deployment's own takes a keeper's restart of the mail indexer's enclave
// alone and refuses one of an agents' enclave, since nothing it verifies names that keeper
// (computeservice.ComputeEnclaveAuthority), so this broker is asked for that one thing.
func (self *tierMonthHost) AuthorizeEnclave(ctx context.Context, caller *computeservice.ComputeCaller, check computeservice.EnclaveBrokerCheck) error {
	if check.Launch == nil || check.Launch.StartAuthority != sidecar.EnclaveStartKeeper || !self.keeps(ctx, caller, check.Current) {
		return computeservice.ErrEnclaveInvalid
	}
	return ctx.Err()
}

// Offers the case's one shape at its price.
func (self *tierMonthHost) EnclaveOffer(ctx context.Context, caller *computeservice.ComputeCaller, check computeservice.EnclaveBrokerCheck) (*computeservice.EnclaveBrokerOffer, error) {
	kept := self.keeps(ctx, caller, check.Current)
	return &computeservice.EnclaveBrokerOffer{
		Shape:               &computeservice.ComputeProviderShape{ShapeId: tierMonthShape, Label: sidecar.ComputeLabelNone},
		PricePerHourNanoUsd: self.rooms.hourly, Tier: "pro", Egress: sidecar.EnclaveEgressAuto, Kept: kept, KeeperMachineAllowed: kept,
	}, ctx.Err()
}

// One person with two devices, her network's enclaves and her agents' model
// calls. The laptop runs the desktop app, the daemon and the ur command.
type tierMonth struct {
	world     *tierDesk
	direct    *directComputeWorld
	caller    *directComputeCaller
	network   *WorldNetwork
	networkId sidecar.Id
	device    *sidecart3.T3Device
	phone     *sidecart3.T3Device
	host      *tierMonthHost
	laptop    *tierDeskLaptop
	// Her private note, which the close reads back.
	note *caseRepoFile
}

// What the close holds her network to: her note and her two devices once each,
// and in its signed log no enclave, month or payment.
func (self *tierMonth) expect() {
	self.world.closing.expect(&caseNetwork{
		network: self.network.T3Network, client: self.device.Follower().Client(), files: []*caseRepoFile{self.note},
		deviceNames: tierDeviceNames(self.device, map[string]*sidecar.Sidecar{"phone": self.phone.Sidecar()}),
		statements:  []string{"sidecar_admit by laptop", "repo_create by laptop", "repo_grant by laptop", "repo_create(vault) by laptop"},
	})
}

// Turns her network's mail on at the server, as `ur mail enable` ends: a network whose mail is off is offered no mail
// enclave. The case is about the enclave's money, so no letter and no mailbox stands behind it.
func (self *tierMonth) turnMailOn(ctx context.Context) {
	t := self.world.t
	t.Helper()
	// the names' root, which a DNS host makes as it starts, and this world runs none
	if err := model.EnsureDnsRoot(ctx, model.DnsUserRoot()); err != nil {
		t.Fatalf("make the names' root: %v", err)
	}
	if _, err := model.EnableMail(ctx, self.network.NetworkId, model.DnsUserRoot()); err != nil {
		t.Fatalf("turn the network's mail on: %v", err)
	}
}

// A person's network whose laptop is always on, with the mail enclave whose months the case moves through.
func openTierMonth(ctx context.Context, world *tierDesk, name string) *tierMonth {
	t := world.t
	t.Helper()
	direct := newDirectComputeWorldWithClock(t, ctx, world.computeLedgerWorld, &directFixtureClock{
		schedule: world.clock, scheduleStart: world.clock.Now(),
	})
	network := world.addNetwork(ctx, name, 2, func(name string, settings *sidecar.SidecarSettings) {
		direct.configureDirectDevice(name, settings)
		world.configureStripeBuyer(name, settings)
		// Her laptop's daemon runs from the unit `ur install-daemon` installed, as ur daemon --unit says of itself.
		settings.Enclave.AlwaysOn = strings.HasSuffix(name, "-0")
	})
	self := &tierMonth{
		world: world, direct: direct, network: network, networkId: sidecar.Id(network.NetworkId),
		device: network.Owner(), phone: network.Clients[1],
	}
	computeledger.RegisterComputeSpendableService(name, computeLedgerStripeBuyer{networkId: self.networkId})
	self.note = world.closing.tierNote(ctx, t, network)
	controller.InstallComputeAutoRenew()
	controller.InstallComputeEnclaveWallet()
	controller.InstallComputeNotices()
	self.endPlan(ctx)
	sponsor := newComputeBudgetApproval(ctx, world.computeLedgerWorld, network)
	registry := self.discloseSeller(ctx)

	// The intervals begin on the ledger's ten-minute grid, so that each figure
	// below is exact to the second. A model call ends on the machine's own time
	// and takes a ledger that is behind it along, off the grid, so the ledger
	// starts further ahead than a case may last.
	grid := world.settings.EnclaveInterval
	if grid <= tierDeskCaseTimeMax {
		t.Fatalf("a case of %s could catch up with a ledger %s ahead", tierDeskCaseTimeMax, grid)
	}
	world.advance(world.clock.Now().Truncate(grid).Add(2 * grid).Sub(world.clock.Now()))
	store, err := self.device.Sidecar().EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	keeper, err := self.device.Sidecar().EnclaveKeeperHost()
	if err != nil {
		t.Fatal(err)
	}
	host := &tierMonthHost{
		EnclaveKeeperHost: keeper, world: world, sponsor: sponsor, store: store,
		approvals: sponsor.approvals.WithDisclosureLines(enclaveFixtureDisclosureLines{registry: registry}),
		rooms:     newPayEnclavesOfShape(world.computeLedgerWorld, self.device, tierMonthShape, tierMonthHourNanoUsd),
		effects:   map[string][]byte{}, stops: map[sidecar.EnclaveLifecycleTarget]sidecar.EnclaveStopRecord{},
		revoked: map[sidecar.EnclaveLifecycleTarget]bool{}, retired: map[sidecar.EnclaveLifecycleTarget]bool{},
	}
	host.lifecycle = &sidecar.EnclaveLifecycle{
		Sidecar: self.device.Sidecar(), Store: store, RequestStop: host.stop, DecideRemoval: host.Decide, Status: host.status,
		Keeper: &sidecar.EnclaveKeeper{
			Store: store, Clock: world.clock, Observe: host.observe, RevokeLost: host.revoke, StartNext: host.startNext,
		},
		Revoke: func(ctx context.Context, target sidecar.EnclaveLifecycleTarget, _ []byte) error {
			return host.revoke(ctx, target)
		},
		Destroy: func(ctx context.Context, target sidecar.EnclaveLifecycleTarget, _ []byte) error {
			_, err := host.rooms.rooms.Delete(ctx, host.ref(target))
			return err
		},
		Retire: func(_ context.Context, target sidecar.EnclaveLifecycleTarget, _ []byte) error {
			host.stateLock.Lock()
			defer host.stateLock.Unlock()
			host.retired[target] = true
			return nil
		},
	}
	enclaves, err := computeservice.NewEnclaveBroker(host.rooms.rooms, host)
	if err != nil {
		t.Fatal(err)
	}
	direct.edits = append(direct.edits, func(_ *sidecar.ServiceHost, deps *computeservice.ComputeEngineDeps, test *computeservice.ComputeEngineTestDeps) {
		test.Enclaves, deps.GroupLinked = enclaves, userTierGroupLinked
	})
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	direct.awaitBroker(ctx)
	// Her network's standing is good. The broker refuses one it has not read.
	direct.ledger.allowNetwork(self.networkId)
	self.caller = direct.attachDirectCaller(ctx, self.device)
	host.broker = self.caller.Broker
	remove, err := self.device.Sidecar().InstallEnclaveLaunchHost(host)
	if err != nil {
		t.Fatalf("install the laptop's enclave host: %v", err)
	}
	t.Cleanup(remove)
	self.host = host
	self.laptop = world.openLaptop(ctx, self.device, append(sidecar.DaemonComputeDisclosureMethods(nil), tierMonthMethods(self.device.Sidecar())...)...)
	return self
}

// Puts the fixture's plan, which only keeps the network's store with
// URnetwork, past its canceled period: the person here pays with credits, and
// no plan's period or grant touches her enclave's month.
func (self *tierMonth) endPlan(ctx context.Context) {
	t := self.world.t
	t.Helper()
	server.Tx(ctx, func(tx server.PgTx) {
		moved := server.RaisePgResult(tx.Exec(ctx, `
			UPDATE compute_tier SET state = $3, period_end = period_start + interval '1 second'
			WHERE network_id = $1 AND market_ref = $2
		`, self.network.NetworkId, "fixture-plan-"+self.networkId.String(), int16(computemodel.ComputeTierStateEnding)))
		if moved.RowsAffected() != 1 {
			t.Fatalf("the network had %d fixture plans, want one", moved.RowsAffected())
		}
	})
	model.Testing_ExpireNetworkTierCache(ctx, self.network.NetworkId)
}

// Both devices verify a policy that discloses the seller, and the person reads
// and acknowledges it on her phone.
func (self *tierMonth) discloseSeller(ctx context.Context) *sidecar.ComputeDisclosureRegistry {
	t := self.world.t
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: t.Name() + "-seller", Clock: self.world.clock})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	policy.Disclosures = slices.DeleteFunc(policy.Disclosures, func(row *sidecar.ComputePolicyDisclosure) bool { return row.Id == tierMonthDisclosure })
	policy.Disclosures = append(policy.Disclosures, release.Disclosure(tierMonthDisclosure, 2, self.world.clock.Now()))
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range self.network.Clients {
		verified, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
		if err != nil {
			t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(device.Sidecar(), verified.Store, verified.Gate); err != nil {
			t.Fatal(err)
		}
	}
	acks, err := self.phone.Sidecar().ComputeDisclosureAcks()
	if err != nil {
		t.Fatal(err)
	}
	if err := acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{
		Id: tierMonthDisclosure, Version: 2, Origin: sidecar.SidecarActConfirmed,
	}); err != nil {
		t.Fatalf("acknowledge the seller on the phone: %v", err)
	}
	registry, err := self.phone.Sidecar().ComputeDisclosureRegistry()
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

// One daemon method of the ur command, whose own registration is in the
// command's package.
func tierMonthMethod[Params any](name string, confirm bool, run func(context.Context, *Params) (any, error)) *sidecar.DaemonMethod {
	return &sidecar.DaemonMethod{Name: name, Confirm: confirm, Handler: func(ctx context.Context, call *sidecar.DaemonCall) (any, error) {
		params := new(Params)
		if len(call.Params) != 0 {
			if err := json.Unmarshal(call.Params, params); err != nil {
				return nil, err
			}
		}
		if confirm && !call.Confirmed {
			return nil, sidecar.ErrHarnessPersonOnly
		}
		return run(ctx, params)
	}}
}

// The ur command's enclave methods over the device's own launcher, lifecycle
// and settings, with the command's wire names.
func tierMonthMethods(device *sidecar.Sidecar) []*sidecar.DaemonMethod {
	type launch struct {
		Spec   sidecar.EnclaveLaunchSpec    `json:"spec"`
		Review *sidecar.EnclaveLaunchReview `json:"review"`
	}
	type change struct {
		EnclaveId sidecar.Id                      `json:"enclave_id"`
		Remove    bool                            `json:"remove"`
		Review    *sidecar.EnclaveLifecycleReview `json:"review"`
	}
	type keeper struct {
		EnclaveId sidecar.Id                   `json:"enclave_id"`
		Choice    string                       `json:"choice"`
		Review    *sidecar.EnclaveKeeperReview `json:"review"`
	}
	type card struct {
		Name   string `json:"name"`
		Locale string `json:"locale"`
	}
	return []*sidecar.DaemonMethod{
		tierMonthMethod("enclave.machines", false, func(ctx context.Context, _ *card) (any, error) {
			launcher, err := device.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Machines(ctx)
		}),
		tierMonthMethod("enclave.indexer_shape", false, func(ctx context.Context, _ *card) (any, error) {
			launcher, err := device.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			shape, err := launcher.IndexerShape(ctx)
			if err != nil {
				return nil, err
			}
			return map[string]any{"indexer_shape": shape}, nil
		}),
		tierMonthMethod("enclave.launch_plan", false, func(ctx context.Context, params *launch) (any, error) {
			launcher, err := device.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			return launcher.Plan(ctx, params.Spec)
		}),
		tierMonthMethod("enclave.launch", true, func(ctx context.Context, params *launch) (any, error) {
			launcher, err := device.EnclaveLauncher()
			if err != nil {
				return nil, err
			}
			if params.Review == nil {
				return nil, sidecar.ErrHarnessPersonOnly
			}
			if err := launcher.Launch(ctx, params.Spec, *params.Review, sidecar.SidecarActConfirmed); err != nil {
				return nil, err
			}
			return map[string]any{"enclave_id": params.Review.EnclaveId}, nil
		}),
		tierMonthMethod("enclave.change_plan", false, func(ctx context.Context, params *change) (any, error) {
			lifecycle, err := device.EnclaveLifecycle()
			if err != nil {
				return nil, err
			}
			return lifecycle.ReviewChange(ctx, params.EnclaveId, params.Remove)
		}),
		tierMonthMethod("enclave.change", true, func(ctx context.Context, params *change) (any, error) {
			lifecycle, err := device.EnclaveLifecycle()
			if err != nil {
				return nil, err
			}
			if params.Review == nil {
				return nil, sidecar.ErrEnclaveSettingsConflict
			}
			return struct{}{}, lifecycle.ConfirmChange(ctx, *params.Review, sidecar.SidecarActConfirmed)
		}),
		tierMonthMethod("enclave.keeper_plan", false, func(ctx context.Context, params *keeper) (any, error) {
			settings, err := device.EnclaveKeeperSettings()
			if err != nil {
				return nil, err
			}
			return settings.Plan(ctx, params.EnclaveId, params.Choice)
		}),
		tierMonthMethod("enclave.keeper", true, func(ctx context.Context, params *keeper) (any, error) {
			settings, err := device.EnclaveKeeperSettings()
			if err != nil {
				return nil, err
			}
			if params.Review == nil {
				return nil, sidecar.ErrEnclaveSettingsConflict
			}
			return struct{}{}, settings.Confirm(ctx, *params.Review, sidecar.SidecarActConfirmed)
		}),
		tierMonthMethod("enclave.resolve", false, func(ctx context.Context, params *card) (any, error) {
			store, err := device.EnclaveSettingsStore()
			if err != nil {
				return nil, err
			}
			id, err := store.ResolveName(ctx, params.Name)
			if err != nil {
				return nil, err
			}
			return map[string]any{"enclave_id": id}, nil
		}),
		tierMonthMethod("enclave.list", false, func(ctx context.Context, params *card) (any, error) {
			cards, err := device.EnclaveSummaries(ctx, params.Name, params.Locale)
			if err != nil {
				return nil, err
			}
			return map[string]any{"cards": cards}, nil
		}),
	}
}

// Runs a ur command that asks before it acts, and answers yes on its terminal
// once it has shown each of shown.
func (self *tierMonth) confirm(ctx context.Context, prompt string, shown string, args ...string) (string, error) {
	t := self.world.t
	t.Helper()
	output, err := answerUserCliPrompt(t, self.laptop.command(ctx, args...), shown, prompt, "y", nil)
	return string(output), err
}

// Starts or restarts an enclave at the terminal and waits for its guest.
func (self *tierMonth) launch(ctx context.Context, shown string, args ...string) *computeservice.EnclaveRecord {
	t := self.world.t
	t.Helper()
	output, err := self.confirm(ctx, "Request approval for this launch? [y/N] ", shown, append([]string{"enclave"}, args...)...)
	name := args[1]
	if err != nil || !strings.Contains(output, "enclave "+name+" (") || !strings.Contains(output, " started\n") {
		t.Fatalf("ur enclave %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return self.boot(ctx, name)
}

// The newest incarnation of the enclave name as the broker knows it.
func (self *tierMonth) record(ctx context.Context, name string) (*computeservice.EnclaveRecord, sidecar.EnclaveLifecycleTarget) {
	t := self.world.t
	t.Helper()
	id, err := self.host.store.ResolveName(ctx, name)
	if err != nil {
		t.Fatalf("find %s in the sponsor's settings: %v", name, err)
	}
	read, err := self.host.store.Read(ctx, id)
	if err != nil || read.File == nil {
		t.Fatalf("read %s's settings: %v", name, err)
	}
	last := read.File.Incarnations[len(read.File.Incarnations)-1]
	target := sidecar.EnclaveLifecycleTarget{EnclaveId: id, Incarnation: last.Incarnation, SidecarId: *last.SidecarId}
	row, err := self.host.rooms.store.Read(ctx, self.host.ref(target))
	if err != nil {
		t.Fatalf("read %s's broker row: %v", name, err)
	}
	return row, target
}

// The guest of the newest incarnation comes up and reports its role ready,
// which starts its paid time. The server's pass of each minute then counts its
// rate in the floor its network may run down to.
func (self *tierMonth) boot(ctx context.Context, name string) *computeservice.EnclaveRecord {
	self.world.t.Helper()
	row, _ := self.record(ctx, name)
	room := self.host.rooms.ready(ctx, row)
	self.job(ctx, work.ComputeJobSuspend)
	return room
}

// The balance as the desktop app shows it.
func (self *tierMonth) balance() *sidecar.ComputeBalance {
	t := self.world.t
	t.Helper()
	word, err := self.laptop.compute.Balance()
	return tierDeskDecode[sidecar.ComputeBalance](t, "the app's balance", word, err)
}

// Holds what there is to spend, and answers the balance.
func (self *tierMonth) requireAvailable(label string, want int64) *sidecar.ComputeBalance {
	self.world.t.Helper()
	balance := self.balance()
	if balance.AvailableNanoUsd != want {
		self.world.t.Fatalf("%s: %d available, want %d: %+v", label, balance.AvailableNanoUsd, want, balance)
	}
	return balance
}

// The open month of one enclave as the desktop app shows it, nil for none.
func (self *tierMonth) month(enclaveId sidecar.Id) *sidecar.ComputeReserve {
	t := self.world.t
	t.Helper()
	var open *sidecar.ComputeReserve
	for _, reserve := range self.balance().Reserves {
		if reserve.EnclaveId == enclaveId && reserve.Open {
			if open != nil {
				t.Fatalf("%s has two open months", enclaveId)
			}
			open = reserve
		}
	}
	return open
}

// Books what the meter settled.
func (self *tierMonth) book(ctx context.Context) {
	world := self.world
	world.t.Helper()
	if _, err := computeledger.ComputeBook(world.env, ctx, world.settings, computemodel.ComputeOpShard(world.settings, self.networkId)); err != nil {
		world.t.Fatalf("book the settled charges: %v", err)
	}
}

// Runs one of the server's registered jobs through its last page.
func (self *tierMonth) job(ctx context.Context, name string) {
	t := self.world.t
	t.Helper()
	job := work.RegisteredJob(name)
	if job == nil {
		t.Fatalf("the server registers no %s job", name)
	}
	for arg := []byte(nil); ; {
		next, err := job.Run(ctx, arg)
		if err != nil {
			t.Fatalf("run %s: %v", name, err)
		}
		if len(next) == 0 {
			return
		}
		arg = next
	}
}

// Lets the enclaves run until at, metered, booked and reviewed as they go.
func (self *tierMonth) run(ctx context.Context, at time.Time) {
	self.world.t.Helper()
	for now := self.world.clock.Now(); now.Before(at); now = self.world.clock.Now() {
		self.world.advance(min(tierMonthMeterStep, at.Sub(now)))
		self.settle(ctx)
	}
}

// Meters the enclaves, books it, and suspends who cannot pay.
func (self *tierMonth) settle(ctx context.Context) {
	self.world.t.Helper()
	self.host.rooms.meter(ctx)
	self.book(ctx)
	self.job(ctx, work.ComputeJobSuspend)
}

// The agents' completed model calls of amount in all.
func (self *tierMonth) spend(ctx context.Context, amount int64) {
	self.world.t.Helper()
	self.world.spendCall(ctx, self.device, amount)
	self.book(ctx)
	self.job(ctx, work.ComputeJobSuspend)
}

// Buys credits on the processor's page.
func (self *tierMonth) buy(ctx context.Context, credits int64) (string, *sidecar.ComputeLotRow) {
	self.world.t.Helper()
	return self.world.purchase(ctx, self.world.client(self.device), &sidecar.ComputeCheckoutArgs{Credits: credits})
}

// The price of an enclave's running time, each paid interval of it rounded up
// to the nano-USD.
func tierMonthPrice(running time.Duration, interval time.Duration) int64 {
	price := func(duration time.Duration) int64 {
		seconds := int64(duration / time.Second)
		return (seconds*tierMonthHourNanoUsd + 3599) / 3600
	}
	return int64(running/interval)*price(interval) + price(running%interval)
}

// Whether the room's machine still runs.
func (self *tierMonthHost) running(ctx context.Context, t testing.TB, room *computeservice.EnclaveRecord) bool {
	t.Helper()
	row, err := self.rooms.store.Read(ctx, room.Ref)
	if err != nil {
		t.Fatalf("read the enclave: %v", err)
	}
	return row.State == protocol.EnclaveState_ENCLAVE_STATE_RUNNING
}
