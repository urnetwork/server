//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M14-03's managed enclaves, whole: a sponsor device's own launcher, provisioner and lifecycle, the stock broker
// through RunHost behind HTTPS, and in each room the broker creates the stock enclave guest with a Sidecar of its own,
// which enrolls, joins and answers over the overlay like any other.
//
// The stand-ins are the parties outside URnetwork, Cathedral's API, which boots a room's guest in this process, and,
// unless a case installs the deployment's own (install), the broker's authority, offer and deployment check. A room runs
// no container here, so its Harness is a service that only stays up, and its SSH server proves the host key and admits
// nobody.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
)

const (
	enclaveWorldEnvironment = "e2e"
	enclaveWorldShape       = "cpu-2"
	enclaveWorldImage       = "room-fixture-1"
	enclaveWorldHotel       = "hotel-fixture"
	enclaveWorldChip        = "00f1c7e000000001"
	enclaveWorldApiHost     = "cathedral.example"
	enclaveWorldApiKey      = "synthetic-cathedral-key"
	enclaveWorldDisclosure  = "enclave:cathedral"
	// The shape's 0.02 dollars an hour with the price list's 1.20 markup.
	enclaveWorldHourNanoUsd = int64(24_000_000)
	// How long a start may take, its guest's enrollment and first keys included.
	enclaveWorldStartTimeout = 3 * time.Minute
	enclaveWorldTun          = "ur0"
	// Longer than a room takes to boot here on a busy machine, and shorter than the product's own ten minutes.
	enclaveWorldLaunchWait = 3 * time.Minute
)

// Runs the calling test again in a process of its own, whose TLS roots and resolver know only this fixture's broker,
// and answers whether this is that process. The device's compute client owns its transport, so nothing narrower than a
// process can point it at a local broker.
func inComputeTlsChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv(computeBudgetChildEnv) == strconv.Itoa(os.Getppid()) {
		return true
	}
	timeout := computeTlsChildTimeout(t)
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// the child ends by its own deadline, and only a stuck one by this process's
	// verbose, or a child that passes says nothing of its close
	command := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout="+(timeout-10*time.Second).String())
	command.Env = append(os.Environ(), computeBudgetChildEnv+"="+strconv.Itoa(os.Getpid()),
		"BY_LOG_LOGTOSTDERR=false", "BY_LOG_STDERRTHRESHOLD=FATAL")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the test's own process: %v\n%s", err, output)
	}
	for line := range strings.Lines(string(output)) {
		if _, receipt, ok := strings.Cut(line, sidecartest.CaseReceiptMarker+" "); ok {
			t.Log(sidecartest.CaseReceiptMarker + " " + strings.TrimSpace(receipt))
		}
	}
	return false
}

// A case's time, ending enough before this process's own deadline that a case that waits for ever still says where: its
// output is read only once its process ended.
func computeTlsChildTimeout(t *testing.T) time.Duration {
	timeout := defaultE2eHostsSettings().CaseTimeout
	if deadline, ok := t.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline)-15*time.Second)
	}
	return max(timeout, time.Second)
}

// Runs body over an enclave world in a process of its own. configure, or nil, changes the broker's enclave settings.
func runComputeEnclaveTest(t *testing.T, configure func(*computeservice.EnclaveOrchestratorSettings), body func(context.Context, *computeEnclaveWorld)) {
	t.Helper()
	if !inComputeTlsChild(t) {
		return
	}
	tlsConfig := computeBudgetTLS(t)
	// the world's blocks drain before this process may end
	timeout := max(computeTlsChildTimeout(t)-30*time.Second, 30*time.Second)
	e2eTestEnv().Run(t, func(t testing.TB) {
		listener, port := listenForComputeBudget(t)
		defer listener.Close()
		settings := computeservice.DefaultEnclaveOrchestratorSettings()
		// the loops run on real time here, so each looks again every second
		settings.ReviewInterval = time.Second
		if configure != nil {
			configure(settings)
		}
		world := newComputeEnclaveWorld(t, port, settings)
		defer world.Close()
		https := startComputeBudgetTLS(listener, tlsConfig, world.front(&worldLb{block: world.Block(worldBlockComputeLedger)}))
		defer https.Close()
		ctx, cancel := world.StepContext(t.Context(), timeout)
		defer cancel()
		body(ctx, world)
	})
}

type computeEnclaveWorld struct {
	*computeLedgerWorld
	apiOrigin string
	broker    *computeservice.EnclaveOrchestratorSettings
	providers *computeservice.ComputeProviderSettings
	cathedral *computeservice.CathedralEnclaveProviderSettings
	rooms     *enclaveRooms
	authority *enclaveWorldAuthority
	policy    *computetest.FakeComputePolicy
	signed    *computetest.FakeSignedPolicy
	tickets   *computetest.FakeTicketHost
	image     sidecar.EnclaveRoomImage
	// The newest signed policy as the broker's verifier read it, nil in a world whose broker is another world's.
	verified atomic.Pointer[sidecar.ComputePolicy]
	// What a case's rooms and sponsors do otherwise. Nil changes nothing.
	extension *enclaveWorldExtension
	// The broker's installation, read at each run of its block. Nil is the stand-in authority's.
	install func() *computeservice.ComputeEnclaveInstallation
	// Asked of each request to the broker before it is served: whether its caller gets no answer. It may have the broker
	// serve the request first. Nil loses none.
	lose atomic.Pointer[func(request *http.Request, serve func()) bool]

	brokerLock sync.Mutex
	// The current broker's copy of every network's configuration.
	callers *sidecar.AclGateCache
	// The current broker's copy of every network's abuse standing.
	standings *model.NetworkAbuseGate
}

// The way to the broker through next, on which lose drops answers: the caller's connection ends with none.
func (self *computeEnclaveWorld) front(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		lose := self.lose.Load()
		if lose != nil && (*lose)(request, func() { next.ServeHTTP(httptest.NewRecorder(), request) }) {
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(writer, request)
	})
}

// What a case changes of its rooms and its sponsors. A nil member changes nothing.
type enclaveWorldExtension struct {
	// Edits a room's Sidecar before it starts.
	configure func(room *enclaveRoom, settings *sidecar.SidecarSettings)
	// What a room's guest reaches the broker with, in place of a transport on the process's roots.
	client func() *http.Client
	// Runs once a room's Sidecar is enrolled, before its daemon joins.
	enrolled func(ctx context.Context, room *enclaveRoom, enclaveId sidecar.Id) error
	// Adds to a room's daemon what the image's own has and the fixture's leaves out, before it joins.
	daemon func(ctx context.Context, room *enclaveRoom, enclaveId sidecar.Id, args *sidecar.EnclaveDaemonArgs) error
	// Starts a room's agents' role, in place of a service that only stays up, and takes over its cards after.
	startHarness func(ctx context.Context, room *enclaveRoom, binding *sidecar.EnclaveSshBinding, address netip.Addr,
		read func(context.Context) (*sidecar.EnclaveDaemonSponsorSettings, error)) (*sidecar.EnclaveDaemonService, error)
	takeOverCards func(ctx context.Context, room *enclaveRoom, binding *sidecar.EnclaveSshBinding) error
	// Starts the network's indexer in a room launched as one. A nil one's room ends without a role.
	startIndexer func(ctx context.Context, room *enclaveRoom, joined *sidecar.EnclaveGuestJoined, address netip.Addr) (*sidecar.EnclaveDaemonIndexer, error)
	// The provision source a sponsor's device installs, over the world's own.
	source func(sponsor *enclaveSponsor) sidecar.EnclaveProvisionSource
	// Gives a sponsor's device its source and controls, in place of installing them on it. Nil installs them.
	install func(device *sidecar.Sidecar, source sidecar.EnclaveProvisionSource, controls *sidecar.EnclaveLifecycle) (func(), error)
	// The sponsors' devices hold the world's policy already, with their models' own gate over it.
	policyHeld bool
}

func newComputeEnclaveWorld(t testing.TB, port string, broker *computeservice.EnclaveOrchestratorSettings) *computeEnclaveWorld {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.CaseClose = caseCloseRunning.Load()
	domain := net.JoinHostPort(computeBudgetDomain, port)
	configureComputeLedgerWorld(settings, domain)
	self := attachComputeEnclaveWorld(t, attachComputeLedgerWorld(t, NewWorld(t, settings)), "https://api."+domain, broker)
	ready := false
	defer func() {
		if !ready {
			self.Close()
		}
	}()
	self.providers = computeservice.DefaultComputeProviderSettings()
	self.providers.Environment = enclaveWorldEnvironment
	self.providers.EnvironmentKinds = map[string]computeservice.ComputeDeploymentKind{enclaveWorldEnvironment: computeservice.ComputeDeploymentCi}
	self.providers.ProviderEnvironments = map[computeservice.ComputeProviderId][]string{
		computeservice.ComputeProviderIdCathedral: {enclaveWorldEnvironment},
	}
	self.signPolicy()
	self.admitProvider()
	self.Block(worldBlockComputeLedger).run = self.runBroker
	if err := self.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("start the enclave broker: %v", err)
	}
	ready = true
	return self
}

// Cathedral's rooms and the broker's authorities over a ledger world. Its broker, policy and providers are the caller's.
func attachComputeEnclaveWorld(t testing.TB, world *computeLedgerWorld, apiOrigin string, broker *computeservice.EnclaveOrchestratorSettings) *computeEnclaveWorld {
	t.Helper()
	self := &computeEnclaveWorld{computeLedgerWorld: world, apiOrigin: apiOrigin, broker: broker}
	self.cathedral = computeservice.DefaultCathedralEnclaveProviderSettings()
	self.cathedral.ApiBaseUrl = "https://" + enclaveWorldApiHost
	self.cathedral.DedicatedHotel, self.cathedral.ChipId = enclaveWorldHotel, enclaveWorldChip
	self.cathedral.RoomImages[enclaveWorldImage] = fmt.Sprintf("registry.example/ur-enclave@sha256:%x", sha256.Sum256([]byte(enclaveWorldImage)))
	self.image = sidecar.EnclaveRoomImage{Version: enclaveWorldImage, ProfileExpiresMs: time.Now().Add(30 * 24 * time.Hour).UnixMilli()}
	rand.Read(self.image.PayloadRootSha256[:])
	self.rooms = &enclaveRooms{world: self, rooms: map[string]*enclaveRoom{}}
	self.closes = append(self.closes, self.rooms.close)
	self.authority = &enclaveWorldAuthority{world: self, starts: map[[32]byte]bool{}, members: map[sidecar.Id]sidecar.Id{}, hosted: map[sidecar.Id]bool{}}
	return self
}

// What an hour of the shape costs a person: Cathedral's price with the price list's 1.20 markup.
func (self *computeEnclaveWorld) hourNanoUsd() int64 {
	return self.cathedral.Templates[0].HourNanoUsd / 10 * 12
}

// Signs a policy with Cathedral's as-offered disclosure and this world's room pins in effect and seats its tickets.
func (self *computeEnclaveWorld) signPolicy() {
	self.t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: self.t.Name()})
	if err != nil {
		self.t.Fatal(err)
	}
	self.policy, self.tickets = release, release.NewTicketHost()
	self.publishPolicy(nil)
}

// Signs and publishes the next policy version, with Cathedral's as-offered disclosure and this world's room pins;
// adjust edits it first. The broker holds it at once, a device at its next fetch.
func (self *computeEnclaveWorld) publishPolicy(adjust func(*sidecar.ComputePolicy)) {
	self.t.Helper()
	version := uint64(1)
	if self.signed != nil {
		version = self.signed.Version + 1
	}
	policy := self.policy.NewPolicy(version)
	policy.Disclosures = slices.DeleteFunc(policy.Disclosures, func(line *sidecar.ComputePolicyDisclosure) bool { return line.Id == enclaveWorldDisclosure })
	policy.Disclosures = append(policy.Disclosures, self.policy.Disclosure(enclaveWorldDisclosure, 2, time.Now()))
	self.pinRooms(policy)
	if adjust != nil {
		adjust(policy)
	}
	signed, err := self.policy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		self.t.Fatal(err)
	}
	verifier, err := self.policy.Verifier(false)
	if err != nil {
		self.t.Fatal(err)
	}
	verified, err := verifier.Verify(signed.Document, signed.Signature, time.Now())
	if err != nil {
		self.t.Fatalf("the broker's copy of the signed policy: %v", err)
	}
	batch, err := self.policy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		self.t.Fatal(err)
	}
	self.tickets.Publish(signed)
	self.tickets.Sit(batch)
	self.signed = signed
	self.verified.Store(verified)
}

// Pins the machine and image this world's rooms run on in the policy's enclaves line, as its authors do (QD-1698).
func (self *computeEnclaveWorld) pinRooms(policy *sidecar.ComputePolicy) {
	self.t.Helper()
	pins := &sidecar.EnclaveCathedralPins{DedicatedHost: enclaveWorldHotel, AmdChipId: enclaveWorldChip}
	for version, image := range self.cathedral.RoomImages {
		_, digest, _ := strings.Cut(image, "@sha256:")
		pins.RoomImages = append(pins.RoomImages, &sidecar.EnclaveRoomImagePin{Version: version, Sha256: digest})
	}
	line, err := json.Marshal(&sidecar.EnclavePolicyLine{Cathedral: pins})
	if err != nil {
		self.t.Fatal(err)
	}
	policy.Enclaves = line
}

// Records Cathedral's gate and this hour's price of each of its shapes, as the operator and the hourly job do.
func (self *computeEnclaveWorld) admitProvider() {
	self.t.Helper()
	ctx, cancel := self.StepContext(self.t.Context(), self.HostsSettings().CaseTimeout)
	defer cancel()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	store := computeservice.NewComputeProviderStore(db, self.providers)
	gate, ok := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdCathedral)
	if !ok {
		self.t.Fatal("the registry does not know Cathedral")
	}
	now := time.Now()
	if _, err := store.RecordGate(ctx, computeservice.ComputeProviderIdCathedral, &computeservice.ComputeProviderGateResult{
		Gate: gate, Passed: true, By: "enclave-world",
	}, now); err != nil {
		self.t.Fatalf("record Cathedral's gate: %v", err)
	}
	var reads []*computeservice.ComputeProviderPriceRead
	for _, template := range self.cathedral.Templates {
		reads = append(reads, &computeservice.ComputeProviderPriceRead{
			Provider: computeservice.ComputeProviderIdCathedral, Item: computeservice.ComputeProviderPriceItemShape,
			ItemId: template.ShapeId, ReadTime: now, GammaNanoUsd: 1_000_000_000, HourNanoGamma: template.HourNanoUsd,
		})
	}
	if err := store.WritePriceReads(ctx, reads); err != nil {
		self.t.Fatalf("write Cathedral's hourly prices: %v", err)
	}
}

// One run of the compute block with its enclave routes installed.
func (self *computeEnclaveWorld) runBroker(ctx context.Context, listeners *worldBlockListeners) error {
	defer listeners.close()
	cache, closeCache, err := self.t3.AddGate(worldBlockComputeLedger)
	if err != nil {
		return err
	}
	defer closeCache()
	standings := model.NewAbuseGate(ctx, nil, nil)
	defer standings.Close()
	func() {
		self.brokerLock.Lock()
		defer self.brokerLock.Unlock()
		self.callers, self.standings = cache, standings
	}()
	settings := worldComputeHostSettings()
	settings.Compute.Providers = self.providers
	return computehost.RunHost(ctx, settings, worldComputeAdmissions(&computehost.HostDeps{
		AuthState: computeservice.NewComputeAuthState(cache, self.revocations(), sidecar.RealClock{}),
		Clusters:  self.clusters(), Env: self.env, Abuse: standings,
		SecretFile: func(name string) ([]byte, error) {
			if name != "compute-providers.yml" {
				return nil, fmt.Errorf("%w: the enclave world did not supply %s", server.ErrResourceNotFound, name)
			}
			return []byte("cathedral:\n  api_key: " + enclaveWorldApiKey + "\n"), nil
		},
		ProviderHttpClient: &http.Client{Transport: self.rooms},
		Policy:             self.verified.Load,
		Enclaves:           self.installation(),
		RegionLookup:       self.callerRegion(),
		ServiceTokens:      self.t3.ServiceTokens(), StatusListener: listeners.status, WarpStatus: &router.WarpStatusState{},
	}), 0)
}

// What the broker's host installs for its enclave routes.
func (self *computeEnclaveWorld) installation() *computeservice.ComputeEnclaveInstallation {
	if self.install != nil {
		return self.install()
	}
	return &computeservice.ComputeEnclaveInstallation{
		Authority: self.authority, Attribution: self.authority.attribution, Cathedral: self.cathedral,
		AuthorizeDeployment: self.authority.deployment, Settings: self.broker,
	}
}

// Places the world's own callers, which reach the ingress over loopback. A broker that cannot place a caller launches
// nothing, and this process has no geo database.
func (self *computeEnclaveWorld) callerRegion() computeservice.ComputeRegionLookup {
	return directFixtureRegion{address: netip.AddrFrom4([4]byte{127, 0, 0, 1})}
}

// Points a device or a guest at the broker, polling a launch often enough for a test.
func (self *computeEnclaveWorld) configureEnclaveDevice(name string, settings *sidecar.SidecarSettings) {
	self.configureDevice(name, settings)
	settings.Enclave.ReadinessPollInterval = 200 * time.Millisecond
}

// The broker's own record of an incarnation.
func (self *computeEnclaveWorld) record(ctx context.Context, networkId sidecar.Id, target sidecar.EnclaveLifecycleTarget) *computeservice.EnclaveRecord {
	self.t.Helper()
	row, err := computeservice.NewEnclaveStore(self.env).Read(ctx, computeservice.EnclaveIncarnation{
		NetworkId: networkId, EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
	})
	if err != nil {
		self.t.Fatalf("read incarnation %d at the broker: %v", target.Incarnation, err)
	}
	return row
}

// The broker's independent authorities as a stand-in for the deployment's own (computehost.NewEnclaveInstallation): the
// offer it sells, the approval or the person's start behind each launch, and the machine the rooms run on.
type enclaveWorldAuthority struct {
	world     *computeEnclaveWorld
	stateLock sync.Mutex
	starts    map[[32]byte]bool
	// The enrolled member of each sponsor device, whose account its rooms are charged to.
	members map[sidecar.Id]sidecar.Id
	// The sponsor devices with the source their host ships (shipped).
	hosted   map[sidecar.Id]bool
	refusals []string
}

// Records the member a sponsor device is enrolled under.
func (self *enclaveWorldAuthority) enroll(device *sidecart3.T3Device) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.members[device.Sidecar().Identity().SidecarId] = device.MemberId
}

// Has the deployment's own rule decide the starts of a device with the source its host ships: such a device tells a
// broker nothing of its person's yes beside the request itself.
func (self *enclaveWorldAuthority) shipped(device *sidecart3.T3Device) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.hosted[device.Sidecar().Identity().SidecarId] = true
}

// See computeservice.ComputeEnclaveAuthority, whose check of a start needs neither a tier nor an installation.
func (self *enclaveWorldAuthority) authorizeShippedStart(ctx context.Context, caller *computeservice.ComputeCaller, check computeservice.EnclaveBrokerCheck) error {
	rule, err := computeservice.NewComputeEnclaveAuthority(func(context.Context, sidecar.Id) (string, error) {
		return "", errors.New("a start's check asks no tier")
	}, nil)
	if err == nil {
		err = rule.AuthorizeEnclave(ctx, caller, check)
	}
	if err != nil {
		return self.refuse(err.Error())
	}
	return nil
}

// Records a start its sponsor device confirmed for exactly this effect key.
func (self *enclaveWorldAuthority) confirmStart(key [32]byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.starts[key] = true
}

func (self *enclaveWorldAuthority) refuse(reason string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusals = append(self.refusals, reason)
	return errors.New(reason)
}

// See computeservice.EnclaveBrokerAuthority: a launch needs the kind 19 action with one device's decision on it, or a
// start its device confirmed. A person's own start is judged by the deployment's own rule too, and by it alone where
// the device's source is the shipped one: their press on a device that may approve for them is the word (DESIGN-COMPUTE
// §11.10; owner decision 1505). Every other route rests on the broker's own rules.
func (self *enclaveWorldAuthority) AuthorizeEnclave(ctx context.Context, caller *computeservice.ComputeCaller, check computeservice.EnclaveBrokerCheck) error {
	launch := check.Launch
	if launch == nil {
		return ctx.Err()
	}
	if mode := launch.GetStartAuthority(); mode != 0 {
		key, err := sidecar.EnclaveStartEffectKey(mode, launch.GetBootstrap())
		self.stateLock.Lock()
		confirmed, hosted := self.starts[key], self.hosted[caller.SidecarId]
		self.stateLock.Unlock()
		if hosted {
			return self.authorizeShippedStart(ctx, caller, check)
		}
		if err != nil || key != check.EffectKey || !confirmed {
			return self.refuse("no device confirmed this start")
		}
		if mode == sidecar.EnclaveStartPerson {
			if err := (&computeservice.ComputeEnclaveAuthority{}).AuthorizeEnclave(ctx, caller, check); err != nil {
				return self.refuse(err.Error())
			}
		}
		return ctx.Err()
	}
	action, err := sidecar.ParseStoredCanonicalAction(launch.GetAction())
	if err != nil || action.Action.GetKind() != uint32(sidecar.SidecarActionEnclaveCreate) || len(launch.GetDecisions()) != 1 {
		return self.refuse("a launch without its approved action")
	}
	signed := &bridge.Signed{}
	if err := proto.Unmarshal(launch.GetDecisions()[0], signed); err != nil {
		return self.refuse("an unreadable decision")
	}
	decision, err := sidecar.ParseSignedApprovalDecision(signed)
	payload := action.PayloadSha256()
	if err != nil || !bytes.Equal(decision.Decision.GetPayloadSha256(), payload[:]) {
		return self.refuse("a decision on another action")
	}
	signer, err := sidecar.IdFromBytes(signed.GetSignerId())
	if err != nil || !caller.Snapshot.Acl.ConfigSigner(signer, caller.MemberId) {
		return self.refuse("a decision by no approving device of the sponsor")
	}
	return ctx.Err()
}

// The one shape at the world's price, under the egress its sponsor approved, or a started enclave's own.
func (self *enclaveWorldAuthority) EnclaveOffer(ctx context.Context, caller *computeservice.ComputeCaller, check computeservice.EnclaveBrokerCheck) (*computeservice.EnclaveBrokerOffer, error) {
	template := self.world.cathedral.Templates[0]
	egress := sidecar.EnclaveEgressAuto
	if action, err := sidecar.ParseStoredCanonicalAction(check.Launch.GetAction()); err == nil {
		switch bridge.BridgeEgressMode(action.Action.GetEgressMode()) {
		case bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_EXITS:
			egress = sidecar.EnclaveEgressExits
		case bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_NONE:
			egress = sidecar.EnclaveEgressNone
		}
	} else if check.Current != nil {
		egress = check.Current.Egress
	}
	return &computeservice.EnclaveBrokerOffer{
		Shape: &computeservice.ComputeProviderShape{
			ShapeId: template.ShapeId, Label: sidecar.ComputeLabelNone, VcpuCount: template.VcpuCount, MemoryByteCount: template.MemoryByteCount,
			DiskByteCount: template.DiskGib * 1024 * 1024 * 1024, HourNanoGamma: template.HourNanoUsd,
		},
		PricePerHourNanoUsd: self.world.hourNanoUsd(), Tier: "pro", Egress: egress,
	}, ctx.Err()
}

// The device that provisions a room is the only one whose refusal of its evidence ends it as failed.
func (self *enclaveWorldAuthority) RefusedEnclaveEvidence(ctx context.Context, caller *computeservice.ComputeCaller, row *computeservice.EnclaveRecord) bool {
	return row.SponsorSidecarId == caller.SidecarId && row.State == protocol.EnclaveState_ENCLAVE_STATE_ATTESTING
}

// The deployment's own machine, as the policy pins it.
func (self *enclaveWorldAuthority) deployment(ctx context.Context, caller *computeservice.ComputeCaller, check computeservice.EnclaveBrokerCheck, settings *computeservice.CathedralEnclaveProviderSettings) error {
	if settings.DedicatedHotel != enclaveWorldHotel || settings.ChipId != enclaveWorldChip || settings.RoomImages[enclaveWorldImage] == "" {
		return self.refuse("another machine or image than the policy's")
	}
	return ctx.Err()
}

// The charge source of an incarnation: the sponsor its row names.
func (self *enclaveWorldAuthority) attribution(ctx context.Context, ref computeservice.EnclaveIncarnation, at time.Time) (computeledger.ComputeEnclaveChargeSource, error) {
	row, err := computeservice.NewEnclaveStore(self.world.env).Read(ctx, ref)
	if err != nil || row == nil {
		return computeledger.ComputeEnclaveChargeSource{}, errors.Join(computeservice.ErrEnclaveConflict, err)
	}
	self.stateLock.Lock()
	member, enrolled := self.members[row.SponsorSidecarId]
	self.stateLock.Unlock()
	if !enrolled {
		return computeledger.ComputeEnclaveChargeSource{}, computeservice.ErrEnclaveConflict
	}
	version, priceRead := int64(1), int64(1)
	return computeledger.ComputeEnclaveChargeSource{
		NetworkId: ref.NetworkId, EnclaveId: ref.EnclaveId, Incarnation: int64(ref.Incarnation), SidecarId: row.SponsorSidecarId, MemberId: &member,
		CatalogId: self.world.cathedral.Templates[0].ShapeId, CatalogVersion: &version, PriceRead: &priceRead, Provider: int16(computeservice.ComputeProviderCodeCathedral),
	}, ctx.Err()
}

// Cathedral's rooms: its sandboxes API, and in each room it makes the stock guest on a Sidecar of its own.
type enclaveRooms struct {
	world     *computeEnclaveWorld
	stateLock sync.Mutex
	rooms     map[string]*enclaveRoom
	// The idempotency key each room was made under.
	created []*enclaveRoom
	// The number of the newest room. A room joins created only once its guest's Sidecar started, and by then another
	// person's create may have come, whose room is another one.
	number int
	// The next rooms to be made whose guests answer with another room's identity, and then those whose guests never boot.
	impostors, silent int
	// The calls that were none of those the product makes of a room, its exec channel's among them.
	others []string
}

type enclaveRoom struct {
	extension *enclaveWorldExtension
	id, key   string
	// The create's body as the provider read it.
	body      []byte
	enclaveId string
	impostor  bool
	silent    bool
	guest     *sidecart3.T3Sidecar
	// The guest's side of its evidence, once it booted.
	booted *sidecar.EnclaveGuest
	cancel context.CancelFunc
	// Closed when the guest's boot returned, with its error.
	done    chan struct{}
	bootErr error

	stateLock sync.Mutex
	status    string
	deletes   int
	// The incarnation the room enrolled, when the provider was first asked to delete the room, and whether its network's
	// log showed that incarnation revoked by then: a stop destroys the room no sooner (DESIGN-COMPUTE §11.4's End row).
	sidecarId    sidecar.Id
	deletedAt    time.Time
	revokedFirst bool
	// The loopback address of the room's SSH server, empty while none serves.
	sshAddress string
	// The device that last asked for the guest's link and how its last call with no session ended, for a failure.
	device   *enclaveSponsor
	lastCall string
}

// See http.RoundTripper: the broker's adapter reaches the API through its own client's transport.
func (self *enclaveRooms) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host != enclaveWorldApiHost || request.Header.Get("Authorization") != "Bearer "+enclaveWorldApiKey {
		return nil, fmt.Errorf("a call to %s that is not the account's", request.URL.Host)
	}
	recorded := httptest.NewRecorder()
	self.serve(recorded, request)
	return recorded.Result(), nil
}

func (self *enclaveRooms) serve(writer http.ResponseWriter, request *http.Request) {
	id, named := strings.CutPrefix(request.URL.Path, "/v1/sandboxes/")
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/v1/sandboxes":
		room, err := self.create(request)
		if err != nil {
			http.Error(writer, `{"error":"the room could not be made"}`, http.StatusInternalServerError)
			self.world.t.Errorf("make a room: %v", err)
			return
		}
		writer.WriteHeader(http.StatusCreated)
		json.NewEncoder(writer).Encode(map[string]string{"id": room.id, "status": room.state()})
	case request.Method == http.MethodGet && request.URL.Path == "/v1/sandboxes":
		listed := []map[string]string{}
		for _, room := range self.all() {
			listed = append(listed, map[string]string{"id": room.id, "status": room.state()})
		}
		json.NewEncoder(writer).Encode(map[string]any{"data": listed})
	case named && self.room(id) != nil && request.Method == http.MethodGet:
		json.NewEncoder(writer).Encode(map[string]string{"id": id, "status": self.room(id).state()})
	case named && self.room(id) != nil && request.Method == http.MethodDelete:
		self.room(id).delete(request.Context())
		writer.WriteHeader(http.StatusNoContent)
	default:
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.others = append(self.others, request.Method+" "+request.URL.Path)
		}()
		http.Error(writer, `{"error":"not_found"}`, http.StatusNotFound)
	}
}

// The calls the provider got that are none of its rooms' making, reading, listing and removal.
func (self *enclaveRooms) otherCalls() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.others)
}

func (self *enclaveRooms) room(id string) *enclaveRoom {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.rooms[id]
}

// Every room made, in order.
func (self *enclaveRooms) all() []*enclaveRoom {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.created)
}

// The room whose guest enrolled as sidecarId.
func (self *enclaveRooms) of(sidecarId sidecar.Id) *enclaveRoom {
	for _, room := range self.all() {
		if identity := room.guest.Sidecar().Identity(); identity != nil && identity.SidecarId == sidecarId {
			return room
		}
	}
	return nil
}

// Makes the next count rooms answer with another room's identity key.
func (self *enclaveRooms) impersonate(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.impostors = count
}

// Makes the next count rooms run and never boot their guests.
func (self *enclaveRooms) silence(count int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.silent = count
}

// The room made under key, or a new one with an id that no other room has, whose guest is still to be started.
func (self *enclaveRooms) take(key string, body []byte, enclaveId string) (*enclaveRoom, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if index := slices.IndexFunc(self.created, func(room *enclaveRoom) bool { return room.key == key }); 0 <= index {
		return self.created[index], false
	}
	self.number += 1
	room := &enclaveRoom{
		id: fmt.Sprintf("room-%d", self.number), key: key, body: body, status: "running", enclaveId: enclaveId,
		impostor: 0 < self.impostors, silent: self.impostors == 0 && 0 < self.silent, done: make(chan struct{}),
	}
	if room.silent {
		self.silent -= 1
	}
	self.impostors = max(self.impostors-1, 0)
	return room, true
}

// Makes one room under its idempotency key and boots its guest from the environment the broker gave it.
func (self *enclaveRooms) create(request *http.Request) (*enclaveRoom, error) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	asked := &struct {
		Image            string            `json:"image"`
		Tenancy          string            `json:"tenancy"`
		DedicatedHotel   string            `json:"dedicated_hotel"`
		RequireChipId    string            `json:"require_chip_id"`
		RequiredHardware string            `json:"required_hardware"`
		EnvVars          map[string]string `json:"env_vars"`
	}{}
	if err := json.Unmarshal(body, asked); err != nil {
		return nil, err
	}
	if asked.Image != self.world.cathedral.RoomImages[enclaveWorldImage] || asked.Tenancy != "dedicated" ||
		asked.DedicatedHotel != enclaveWorldHotel || asked.RequireChipId != enclaveWorldChip || asked.RequiredHardware != "amd_sev_snp" {
		return nil, fmt.Errorf("a room of %q on another machine", asked.Image)
	}
	key := request.Header.Get("Idempotency-Key")
	if key == "" {
		return nil, errors.New("a create with no idempotency key")
	}
	room, made := self.take(key, body, asked.EnvVars[sidecar.EnclaveLaunchEnclaveIdVariable])
	if !made {
		return room, nil
	}
	t3 := self.world.T3()
	settings := sidecar.DefaultSidecarSettings()
	self.world.configureEnclaveDevice(room.id, settings)
	if extension := self.world.extension; extension != nil && extension.configure != nil {
		extension.configure(room, settings)
	}
	room.extension = self.world.extension
	if room.guest, err = sidecart3.StartT3Sidecar(t3.Context(), t3.Net(), room.id, t3.Api(), t3.Exchange(), settings); err != nil {
		return nil, err
	}
	var environ []string
	for name, value := range asked.EnvVars {
		environ = append(environ, name+"="+value)
	}
	ctx, cancel := context.WithCancel(t3.Context())
	room.cancel = cancel
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.rooms[room.id] = room
		self.created = append(self.created, room)
	}()
	go func() {
		defer close(room.done)
		if room.silent {
			<-ctx.Done()
			return
		}
		room.bootErr = room.boot(ctx, environ)
	}()
	return room, nil
}

// Ends every room's guest, for the world's close.
func (self *enclaveRooms) close() {
	for _, room := range self.all() {
		room.cancel()
		<-room.done
		room.guest.Close()
	}
}

func (self *enclaveRoom) state() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.status
}

// Notes the device that asked for the guest's link, and how its call ended when it made one that left no session.
func (self *enclaveRoom) noteCall(device *enclaveSponsor, result string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.device = device
	if result != "" {
		self.lastCall = result
	}
}

// How the link between the guest and the device that launched it stands, with one more call to it, or nothing when no
// device has asked for the link.
func (self *enclaveRoom) linkState() string {
	self.stateLock.Lock()
	device, last := self.device, self.lastCall
	self.stateLock.Unlock()
	if device == nil {
		return ""
	}
	clientId := self.guest.Sidecar().Identity().ClientId
	_, met := device.link.PeerIdentity(clientId)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	raw, err := device.askEvidence(ctx, clientId)
	result := &protocol.EnclaveEvidenceResult{}
	if err == nil {
		err = proto.Unmarshal(raw, result)
	}
	return fmt.Sprintf(", its session with the device %t, the last call that made none: %s; asked once more: harness %t, cards %t, %v; the device's link %+v, its own %+v%s%s",
		met, cmp.Or(last, "none"), result.GetHarnessServing(), result.GetCardsTakenOver(), err, device.link.Stats(), self.guest.Sidecar().Stats().Subprotocol,
		loggedOfPeer(device.world.T3(), device.device.T3Sidecar, clientId), loggedOfPeer(device.world.T3(), self.guest, device.device.Sidecar().Identity().ClientId))
}

// The last lines a sidecar logged that name its peer, its handshakes with it among them, which no run prints.
func loggedOfPeer(t3 *sidecart3.T3World, from *sidecart3.T3Sidecar, peerId sidecar.Id) string {
	var lines []string
	for _, body := range t3.Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+from.Name) {
		if line := strings.TrimSpace(string(body)); strings.Contains(line, peerId.String()) {
			lines = append(lines, line[:min(len(line), 400)])
		}
	}
	shown := lines[max(0, len(lines)-60):]
	return fmt.Sprintf("\n%s logged %d lines of the other, the last %d:\n%s", from.Name, len(lines), len(shown), strings.Join(shown, "\n"))
}

// Whether the network's log, as the device that dials the room reads it now, shows the room's incarnation revoked.
func (self *enclaveRoom) revoked(ctx context.Context) bool {
	self.stateLock.Lock()
	device, sidecarId := self.device, self.sidecarId
	self.stateLock.Unlock()
	if device == nil || sidecarId == (sidecar.Id{}) {
		return false
	}
	row, err := device.readRow(ctx, sidecarId)
	return err == nil && row.GetRevokedAt() != 0
}

// The provider's delete: whatever still runs in the room ends with it.
func (self *enclaveRoom) delete(ctx context.Context) {
	revoked := self.revoked(ctx)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.deletes += 1
		if self.deletes == 1 {
			self.deletedAt, self.revokedFirst = time.Now(), revoked
		}
		self.status = "deleted"
	}()
	self.cancel()
}

// Boots the stock guest: it takes B from the broker, makes its keys, answers the device's nonces, opens the bundle
// sealed to it, enrolls and runs the enclave's daemon until its stop.
func (self *enclaveRoom) boot(ctx context.Context, environ []string) error {
	settings := sidecar.DefaultEnclaveGuestSettings()
	settings.PollRetryInterval = 200 * time.Millisecond
	transport := &http.Transport{ForceAttemptHTTP2: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	if self.extension != nil && self.extension.client != nil {
		client = self.extension.client()
	}
	var guest *sidecar.EnclaveGuest
	guest, err := sidecar.NewEnclaveGuest(&sidecar.EnclaveGuestArgs{
		Settings: settings,
		Launch:   &sidecar.EnclaveLaunchEnvironment{Environ: environ, Settings: settings},
		Quoter:   sidecar.EnclaveGuestUnattested{},
		Broker: func(target *sidecar.EnclaveGuestBrokerTarget, vmToken []byte) (sidecar.EnclaveGuestBroker, error) {
			broker, err := sidecar.NewEnclaveGuestBrokerHttp(target, vmToken, client, settings)
			if err != nil {
				return nil, err
			}
			if self.impostor {
				return &enclaveImpostorBroker{EnclaveGuestBroker: broker}, nil
			}
			return broker, nil
		},
		Firewall:     sidecar.NewEnclaveHostFirewall(&sidecar.EnclaveHostFirewallArgs{System: &enclaveRoomFirewall{}}),
		TunInterface: enclaveWorldTun,
		Enroll:       self.guest.EnrollOnline,
		Join: func(ctx context.Context, joined *sidecar.EnclaveGuestJoined) error {
			return self.join(ctx, guest, client, joined)
		},
	})
	if err != nil {
		return err
	}
	self.booted = guest
	return guest.Boot(ctx)
}

// The daemon the image's `ur` runs after enrollment (sidecar/cli/cmd_enclave_daemon.go), without the parts that need
// the image: its tun, its agents' container and the socket its host key is signed through.
func (self *enclaveRoom) join(ctx context.Context, guest *sidecar.EnclaveGuest, client *http.Client, joined *sidecar.EnclaveGuestJoined) error {
	running := self.guest.Sidecar()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.sidecarId = running.Identity().SidecarId
	}()
	enclaveId, err := sidecar.IdFromBytes(joined.Bootstrap.GetEnclaveId())
	if err != nil {
		return err
	}
	if self.extension != nil && self.extension.enrolled != nil {
		if err := self.extension.enrolled(ctx, self, enclaveId); err != nil {
			return err
		}
	}
	// the stock daemon follows the network by the bundle's anchor before it joins
	if running.ConfigFollower() == nil {
		if _, err := running.OpenMemberReplica(ctx); err != nil {
			return fmt.Errorf("the guest's member replica: %w", err)
		}
	}
	lifecycle, err := running.EnclaveIncarnationLifecycle(joined.Bootstrap, client)
	if err != nil {
		return err
	}
	settings := sidecar.DefaultEnclaveDaemonSettings()
	settings.LivenessInterval = time.Second
	settings.ReadinessPollInterval = 200 * time.Millisecond
	args := &sidecar.EnclaveDaemonArgs{
		Joined: joined, Formats: sidecar.DefaultEnclaveFormatSettings(), Settings: settings, Lifecycle: lifecycle,
		JoinNetwork: func(ctx context.Context) (netip.Addr, error) {
			follower := running.ConfigFollower()
			client, err := follower.WaitStanding(ctx)
			if err != nil {
				return netip.Addr{}, err
			}
			filer, err := sidecar.NewBridgeFiler(&sidecar.BridgeFilerArgs{
				Sidecar: running, Config: client, Heads: follower.Heads(), AclLocal: follower.AclLocal,
			})
			if err != nil {
				return netip.Addr{}, err
			}
			filing, err := filer.ClaimAddress(ctx, &sidecar.BridgeFileOrigin{Act: sidecar.SidecarActUnconfirmed}, netip.Addr{})
			if err != nil {
				return netip.Addr{}, err
			}
			return filing.Address, nil
		},
		Quote: guest.Evidence, AuthorizeEvidence: running.EnclaveEvidencePeer, Logout: running.Logout,
		AttachEvidence: func(evidence *sidecar.EnclaveEvidenceServer) (func(), error) { return running.AddComponent(evidence) },
	}
	if joined.Bootstrap.GetRole() == protocol.EnclaveRole_ENCLAVE_ROLE_INDEXER {
		// it has no agents, no harness and no SSH (sidecar/cli/cmd_enclave_indexer_service.go)
		if self.extension != nil && self.extension.startIndexer != nil {
			args.StartIndexer = func(ctx context.Context, address netip.Addr) (*sidecar.EnclaveDaemonIndexer, error) {
				return self.extension.startIndexer(ctx, self, joined, address)
			}
		}
	} else {
		binding, err := running.NewEnclaveSshBinding(ctx, guest, joined)
		if err != nil {
			return err
		}
		defer binding.Close()
		if args.Agents, err = self.agents(joined, enclaveId, binding); err != nil {
			return err
		}
	}
	if self.extension != nil && self.extension.daemon != nil {
		if err := self.extension.daemon(ctx, self, enclaveId, args); err != nil {
			return err
		}
	}
	daemon, err := sidecar.NewEnclaveDaemon(args)
	if err != nil {
		return err
	}
	return daemon.Run(ctx)
}

// The agents' role of the room's daemon: its host key, SSH and harness.
func (self *enclaveRoom) agents(joined *sidecar.EnclaveGuestJoined, enclaveId sidecar.Id, binding *sidecar.EnclaveSshBinding) (*sidecar.EnclaveDaemonAgents, error) {
	running := self.guest.Sidecar()
	readSettings, err := running.EnclaveDaemonSponsorReader(enclaveId, joined.SidecarId)
	if err != nil {
		return nil, err
	}
	hostKey := ed25519.PrivateKey(bytes.Clone(joined.SshHostKey))
	return &sidecar.EnclaveDaemonAgents{
		ReadSettings: readSettings,
		RegisterHostKey: func(ctx context.Context, public ed25519.PublicKey) error {
			return running.RegisterEnclaveHostKey(ctx, enclaveId, joined.SidecarId, public)
		},
		StartSSH: func(ctx context.Context, address netip.Addr, signer *sidecar.EnclaveHostKeySigner) (*sidecar.EnclaveDaemonService, error) {
			service, err := binding.Start(ctx, hostKey)
			if err != nil {
				return nil, err
			}
			closeSsh, err := self.serveSsh(hostKey)
			if err != nil {
				service.Close()
				return nil, err
			}
			return &sidecar.EnclaveDaemonService{Done: service.Done, Close: func() {
				closeSsh()
				service.Close()
			}}, nil
		},
		StartHarness: func(ctx context.Context, address netip.Addr, read func(context.Context) (*sidecar.EnclaveDaemonSponsorSettings, error)) (*sidecar.EnclaveDaemonService, error) {
			if self.extension != nil && self.extension.startHarness != nil {
				return self.extension.startHarness(ctx, self, binding, address, read)
			}
			done := make(chan struct{})
			return &sidecar.EnclaveDaemonService{Done: done, Close: sync.OnceFunc(func() { close(done) })}, nil
		},
		TakeOverCards: func(ctx context.Context) error {
			if self.extension != nil && self.extension.takeOverCards != nil {
				return self.extension.takeOverCards(ctx, self, binding)
			}
			// no earlier incarnation left a card
			return ctx.Err()
		},
	}, nil
}

// An SSH server on loopback that proves the incarnation's host key and lets nobody in.
func (self *enclaveRoom) serveSsh(hostKey ed25519.PrivateKey) (func(), error) {
	signer, err := ssh.NewSignerFromSigner(hostKey)
	if err != nil {
		return nil, err
	}
	config := &ssh.ServerConfig{PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, errors.New("nobody signs in here")
	}}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serving.Go(func() {
				defer conn.Close()
				ssh.NewServerConn(conn, config)
			})
		}
	})
	setAddress := func(address string) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.sshAddress = address
	}
	setAddress(listener.Addr().String())
	return func() {
		setAddress("")
		listener.Close()
		serving.Wait()
	}, nil
}

// The host key the room's SSH server proves it holds.
func (self *enclaveRoom) hostKey(ctx context.Context) ([]byte, error) {
	self.stateLock.Lock()
	address := self.sshAddress
	self.stateLock.Unlock()
	if address == "" {
		return nil, errors.New("the room serves no ssh")
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var proven ed25519.PublicKey
	_, _, _, err = ssh.NewClientConn(conn, address, &ssh.ClientConfig{HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
		if public, ok := key.(ssh.CryptoPublicKey); ok {
			proven, _ = public.CryptoPublicKey().(ed25519.PublicKey)
		}
		return nil
	}})
	if proven == nil {
		return nil, fmt.Errorf("the room proved no host key: %w", err)
	}
	return proven, nil
}

// A room whose answers name another identity key than the one its keys bind, as one that relays another room would.
type enclaveImpostorBroker struct {
	sidecar.EnclaveGuestBroker
}

func (self *enclaveImpostorBroker) Exchange(ctx context.Context, post *protocol.EnclaveVmEvidencePost) (*protocol.EnclaveVmEvidencePoll, error) {
	if 0 < len(post.GetAnswer()) {
		answer := &protocol.EnclaveEvidenceAnswer{}
		if err := proto.Unmarshal(post.GetAnswer(), answer); err != nil {
			return nil, err
		}
		answer.IdentityPublicKey = bytes.Clone(answer.IdentityPublicKey)
		answer.IdentityPublicKey[len(answer.IdentityPublicKey)-1] ^= 1
		changed, err := proto.MarshalOptions{Deterministic: true}.Marshal(answer)
		if err != nil {
			return nil, err
		}
		post = &protocol.EnclaveVmEvidencePost{Nonce: post.GetNonce(), Answer: changed}
	}
	return self.EnclaveGuestBroker.Exchange(ctx, post)
}

// The room's nftables, kept as text: the script's table, past its create and delete lines.
type enclaveRoomFirewall struct {
	stateLock sync.Mutex
	listing   string
}

func (self *enclaveRoomFirewall) Apply(ctx context.Context, script string) error {
	lines := strings.SplitN(script, "\n", 3)
	if len(lines) != 3 {
		return errors.New("a firewall script with no table")
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.listing = lines[2]
	return nil
}

func (self *enclaveRoomFirewall) List(ctx context.Context, family string, table string) (string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.listing == "" {
		return "", sidecar.ErrEnclaveFirewallAbsent
	}
	return self.listing, nil
}

// One of a sponsor's two devices with the stock provisioner installed. What it supplies is the device's half no
// deployment fills yet; each launch it asks for is decided on the sponsor's other device.
type enclaveSponsor struct {
	world            *computeEnclaveWorld
	device, approver *sidecart3.T3Device
	record, approves *sidecar.SidecarRecord
	gate             *sidecar.ApprovalGate
	policy           *computetest.FakePolicyDevice
	lines            enclaveFixtureDisclosureLines
	link             *sidecar.Subprotocol
	lifecycle        *sidecar.EnclaveLifecycle
	// The deployment's half of the program templates, or nil (world_template_sponsor_test.go).
	templates enclaveTemplates

	stateLock sync.Mutex
	// Runs between a launch's admission and its bundle, or nil.
	beforeBundle func(context.Context) error
	retired      []sidecar.EnclaveLifecycleTarget
	// Who runs an enclave a case moved to a measured machine (userTeeEnclaves), by its id: the provider and its label.
	moved map[sidecar.Id][2]string
}

// Adds a funded network of one member's two devices, each able to launch with the other's approval.
func (self *computeEnclaveWorld) addSponsor(ctx context.Context, name string) (laptop, phone *enclaveSponsor) {
	self.t.Helper()
	network := self.addNetwork(ctx, name, 2, self.configureEnclaveDevice)
	self.paidLot(ctx, sidecar.Id(network.NetworkId), 20*computeLedgerCredit)
	self.brokerLock.Lock()
	callers := self.callers
	self.brokerLock.Unlock()
	if callers != nil {
		// a world attached to another compute world's broker waits for its callers itself; the network's standing is the
		// broker's own to wait for (StandingWait), so a first launch meets one that is not loaded
		self.awaitProjection(ctx, "broker", callers, network.Clients[len(network.Clients)-1])
	}
	approval := newComputeBudgetApproval(ctx, self.computeLedgerWorld, network)
	phoneGate, err := self.InstallApprovalGate(ctx, approval.approver)
	if err != nil {
		self.t.Fatal(err)
	}
	laptop = self.newSponsor(ctx, approval.requester, approval.approver, approval.records[0], approval.records[1], approval.gate)
	phone = self.newSponsor(ctx, approval.approver, approval.requester, approval.records[1], approval.records[0], phoneGate)
	return laptop, phone
}

// Waits for the broker to hold a network's abuse standing, for a case whose first act is not to be the one that loads it.
func (self *computeEnclaveWorld) awaitStanding(ctx context.Context, standings *model.NetworkAbuseGate, networkId sidecar.Id) {
	self.t.Helper()
	interval := time.NewTicker(100 * time.Millisecond)
	defer interval.Stop()
	for {
		standing, loaded := standings.Standing(connect.Id(networkId))
		if loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended {
			return
		}
		select {
		case <-interval.C:
		case <-ctx.Done():
			self.t.Fatalf("the broker never loaded the network's standing, last %q (loaded %t): %v", standing, loaded, ctx.Err())
		}
	}
}

func (self *computeEnclaveWorld) newSponsor(ctx context.Context, device, approver *sidecart3.T3Device, record, approves *sidecar.SidecarRecord, gate *sidecar.ApprovalGate) *enclaveSponsor {
	self.t.Helper()
	core := device.Sidecar()
	self.authority.enroll(device)
	result := &enclaveSponsor{world: self, device: device, approver: approver, record: record, approves: approves, gate: gate}
	if self.extension == nil || !self.extension.policyHeld {
		policy, err := self.policy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.signed, Sources: []sidecar.ComputePolicySource{self.tickets}})
		if err != nil {
			self.t.Fatal(err)
		}
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			self.t.Fatal(err)
		}
		if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
			self.t.Fatal(err)
		}
		registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: policy.Store})
		if err != nil {
			self.t.Fatal(err)
		}
		result.policy, result.lines = policy, enclaveFixtureDisclosureLines{registry: registry}
	}
	rpc := &net6Rpc{dispatcher: make(chan *sidecar.Subprotocol, 1)}
	remove, err := core.AddComponent(rpc)
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(remove)
	select {
	case result.link = <-rpc.dispatcher:
	case <-ctx.Done():
		self.t.Fatal(ctx.Err())
	}
	store, err := core.EnclaveSettingsStore()
	if err != nil {
		self.t.Fatal(err)
	}
	source := sidecar.EnclaveProvisionSource(result)
	if self.extension != nil && self.extension.source != nil {
		source = self.extension.source(result)
	}
	install := (*sidecar.Sidecar).InstallEnclaveProvisioner
	if self.extension != nil && self.extension.install != nil {
		install = self.extension.install
	}
	uninstall, err := install(core, source, &sidecar.EnclaveLifecycle{
		Sidecar: core, Store: store,
		Keeper:        &sidecar.EnclaveKeeper{Store: store, Clock: sidecar.RealClock{}, Observe: result.observe},
		DecideRemoval: source.Decide, Status: result.status, Revoke: result.revoke, Retire: result.retire,
	})
	if err != nil {
		self.t.Fatalf("install the enclave provisioner: %v", err)
	}
	self.t.Cleanup(uninstall)
	if result.lifecycle, err = core.EnclaveLifecycle(); err != nil {
		self.t.Fatal(err)
	}
	return result
}

func (self *enclaveSponsor) networkId() sidecar.Id {
	return self.device.Sidecar().Identity().NetworkId
}

// Shows this device's person the provider's disclosure and confirms it.
func (self *enclaveSponsor) acknowledge(ctx context.Context) {
	t := self.world.t
	t.Helper()
	list, err := self.device.Sidecar().ComputeDisclosures(ctx, "en")
	if err != nil {
		t.Fatal(err)
	}
	for _, shown := range list.Disclosures {
		if shown.Id == enclaveWorldDisclosure {
			if err := self.device.Sidecar().AckComputeDisclosureShown(ctx, sidecar.ComputeDisclosureShown{
				Id: shown.Id, Version: shown.Version, Revision: shown.Revision, Locale: shown.Locale,
			}, sidecar.SidecarActConfirmed); err != nil {
				t.Fatalf("confirm the provider's disclosure: %v", err)
			}
			return
		}
	}
	t.Fatalf("the verified policy shows no %s", enclaveWorldDisclosure)
}

// Reviews and launches spec, answering the review with the launch's error.
func (self *enclaveSponsor) launch(ctx context.Context, spec sidecar.EnclaveLaunchSpec) (*sidecar.EnclaveLaunchReview, error) {
	launcher, err := self.device.Sidecar().EnclaveLauncher()
	if err != nil {
		return nil, err
	}
	review, err := launcher.Plan(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("plan: %w", err)
	}
	return review, launcher.Launch(ctx, spec, *review, sidecar.SidecarActConfirmed)
}

// A new agents' enclave on the sealed 4x8 shape.
func (self *enclaveSponsor) newSpec(name string) sidecar.EnclaveLaunchSpec {
	return sidecar.EnclaveLaunchSpec{Name: name, Provider: sidecar.EnclaveProviderCathedral, Shape: enclaveWorldShape, Role: "agents"}
}

// Launches spec and answers the incarnation that reached running.
func (self *enclaveSponsor) mustLaunch(ctx context.Context, spec sidecar.EnclaveLaunchSpec) sidecar.EnclaveLifecycleTarget {
	t := self.world.t
	t.Helper()
	launchCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	overdue := time.AfterFunc(enclaveWorldLaunchWait, func() { cancel(fmt.Errorf("not running after %s", enclaveWorldLaunchWait)) })
	defer overdue.Stop()
	// the device waits out a joining time for a guest that ended, whose reason it cannot know
	go self.world.rooms.watchBoots(launchCtx, len(self.world.rooms.all()), cancel)
	review, err := self.launch(launchCtx, spec)
	if err != nil {
		t.Fatalf("launch %s: %v (%v)\n%s", spec.Name, err, context.Cause(launchCtx), self.world.rooms.describe())
	}
	return self.requireRunning(ctx, review.EnclaveId, review.Incarnation)
}

// Ends a launch once the guest of a room made after the first before has ended.
func (self *enclaveRooms) watchBoots(ctx context.Context, before int, end context.CancelCauseFunc) {
	interval := time.NewTicker(200 * time.Millisecond)
	defer interval.Stop()
	for {
		for _, room := range self.all()[before:] {
			select {
			case <-room.done:
				end(fmt.Errorf("%s's guest ended: %w", room.id, room.bootErr))
				return
			default:
			}
		}
		select {
		case <-interval.C:
		case <-ctx.Done():
			return
		}
	}
}

// Where the rooms' guests stand: the stacks of this process that boot one.
func enclaveGuestStacks() string {
	buffer := make([]byte, 16*1024*1024)
	buffer = buffer[:runtime.Stack(buffer, true)]
	stacks := slices.DeleteFunc(strings.Split(string(buffer), "\n\n"), func(stack string) bool {
		return !strings.Contains(stack, "(*enclaveRoom).boot(") && !strings.Contains(stack, "(*EnclaveDaemon)")
	})
	return strings.Join(stacks, "\n\n")
}

// What each room's guest came to, for a failure.
func (self *enclaveRooms) describe() string {
	var lines []string
	for _, room := range self.all() {
		line := room.id + " " + room.state()
		select {
		case <-room.done:
			line += fmt.Sprintf(", its guest ended: %v", room.bootErr)
		default:
			line += ", its guest runs" + room.linkState() + "\n" + enclaveGuestStacks()
		}
		lines = append(lines, line)
	}
	self.world.authority.stateLock.Lock()
	defer self.world.authority.stateLock.Unlock()
	return strings.Join(append(lines, self.world.authority.refusals...), "\n")
}

// Checks one incarnation in the sponsor's file, the config log and the broker's row, and answers its target.
func (self *enclaveSponsor) requireRunning(ctx context.Context, enclaveId sidecar.Id, incarnation uint64) sidecar.EnclaveLifecycleTarget {
	self.world.t.Helper()
	return self.requireRunningAs(ctx, enclaveId, incarnation, false)
}

// See requireRunning: the network's indexer where indexer is true, an agents' enclave where it is not.
func (self *enclaveSponsor) requireRunningAs(ctx context.Context, enclaveId sidecar.Id, incarnation uint64, indexer bool) sidecar.EnclaveLifecycleTarget {
	t := self.world.t
	t.Helper()
	state := self.saved(ctx, enclaveId, incarnation)
	if state == nil || state.Step != sidecar.EnclaveStepRunning || state.SidecarId == nil {
		t.Fatalf("incarnation %d in the sponsor's settings: %+v", incarnation, state)
	}
	target := sidecar.EnclaveLifecycleTarget{EnclaveId: enclaveId, Incarnation: incarnation, SidecarId: *state.SidecarId}
	// an agents' enclave is its sponsor's device, and the indexer the network's
	member := self.device.MemberId
	if indexer {
		member = sidecar.Id{}
	}
	row := self.row(ctx, target.SidecarId)
	admission, ok := sidecar.ConfigRowEnclaveAdmission(row)
	if !ok || admission.Agents == indexer || admission.MemberId != member || admission.EnclaveTagId != sidecar.EnclaveIdTagAtom(enclaveId) || row.GetRevokedAt() != 0 {
		t.Fatalf("the admission of incarnation %d: %+v", incarnation, row)
	}
	record := self.world.record(ctx, self.networkId(), target)
	if record == nil || record.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING || record.SponsorSidecarId != self.device.Sidecar().Identity().SidecarId ||
		record.PricePerHourNanoUsd != self.world.hourNanoUsd() || record.VmGone {
		t.Fatalf("incarnation %d at the broker: %+v", incarnation, record)
	}
	if room := self.world.rooms.of(target.SidecarId); room == nil || room.id != record.VmId {
		t.Fatalf("incarnation %d runs in another room than the broker's %s", incarnation, record.VmId)
	}
	return target
}

// The incarnation as the sponsor's vault holds it, or nil.
func (self *enclaveSponsor) saved(ctx context.Context, enclaveId sidecar.Id, incarnation uint64) *sidecar.EnclaveProvisionState {
	self.world.t.Helper()
	store, err := self.device.Sidecar().EnclaveSettingsStore()
	if err != nil {
		self.world.t.Fatal(err)
	}
	read, err := store.Read(ctx, enclaveId)
	if err != nil {
		self.world.t.Fatalf("read the enclave's settings: %v", err)
	}
	if read.File == nil {
		return nil
	}
	return read.File.Incarnation(incarnation)
}

// The incarnation as another device of the sponsor saved it at step, once this device reads that: the store's read may
// answer from evs's cache, which the save has not reached yet.
func (self *enclaveSponsor) awaitSaved(ctx context.Context, enclaveId sidecar.Id, incarnation uint64, step int) *sidecar.EnclaveProvisionState {
	self.world.t.Helper()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		state := self.saved(ctx, enclaveId, incarnation)
		if state != nil && state.Step == step {
			return state
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			self.world.t.Fatalf("incarnation %d never reached the sponsor's other device at step %d, last %+v: %v", incarnation, step, state, ctx.Err())
		}
	}
}

// The sidecar's row in this device's newest verified config, or nil.
func (self *enclaveSponsor) row(ctx context.Context, sidecarId sidecar.Id) *bridge.SidecarRow {
	self.world.t.Helper()
	row, err := self.readRow(ctx, sidecarId)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return row
}

func (self *enclaveSponsor) readRow(ctx context.Context, sidecarId sidecar.Id) (*bridge.SidecarRow, error) {
	client := self.device.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		return nil, err
	}
	return client.State().SidecarRow(sidecarId), nil
}

// The broker's view, or nil once it holds none.
func (self *enclaveSponsor) view(ctx context.Context, enclaveId sidecar.Id) (*protocol.EnclaveView, error) {
	client, err := self.device.Sidecar().EnclaveClient()
	if err != nil {
		return nil, err
	}
	view, err := client.Get(ctx, enclaveId)
	var refused *sidecar.ComputeServiceError
	if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		return nil, nil
	}
	return view, err
}

// Waits until the broker shows the enclave in state.
func (self *enclaveSponsor) awaitState(ctx context.Context, enclaveId sidecar.Id, state protocol.EnclaveState) {
	t := self.world.t
	t.Helper()
	var last *protocol.EnclaveView
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		view, err := self.view(ctx, enclaveId)
		if err != nil {
			t.Fatalf("read the enclave at the broker: %v", err)
		}
		if view.GetState() == state {
			return
		}
		last = view
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the enclave is %v, not %v: %v\n%s", last.GetState(), state, ctx.Err(), self.world.rooms.describe())
		}
	}
}

// Waits until the broker has destroyed an ended incarnation's room, a step after it shows its state.
func (self *enclaveSponsor) awaitDestroyed(ctx context.Context, target sidecar.EnclaveLifecycleTarget) {
	t := self.world.t
	t.Helper()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		record := self.world.record(ctx, self.networkId(), target)
		if record != nil && record.VmGone {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the broker never destroyed the ended room: %+v: %v\n%s", record, ctx.Err(), self.world.rooms.describe())
		}
	}
}

// See sidecar.EnclaveShapeSource.
func (self *enclaveSponsor) EnclaveShapes(ctx context.Context) ([]*sidecar.EnclaveShape, error) {
	return []*sidecar.EnclaveShape{{Provider: sidecar.EnclaveProviderCathedral, ShapeId: self.world.cathedral.Templates[0].ShapeId, HourNanoUsd: self.world.hourNanoUsd()}}, ctx.Err()
}

// See sidecar.EnclaveIndexerQuoteHost: these tests launch agents' enclaves alone.
func (self *enclaveSponsor) QuoteIndexer(ctx context.Context, networkId sidecar.Id, reserveMonth bool) (sidecar.EnclaveIndexerQuote, error) {
	return sidecar.EnclaveIndexerQuote{}, sidecar.ErrEnclaveIndexerUnavailable
}

func (self *enclaveSponsor) Quote(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveLaunchQuote, error) {
	return sidecar.EnclaveLaunchQuote{
		Provider: sidecar.EnclaveProviderCathedral, HourNanoUsd: self.world.hourNanoUsd(), StoppedIncarnation: review.Incarnation - 1, Store: review.Store,
	}, ctx.Err()
}

// The newest incarnation the broker holds, 0 for none, as the device's own source of the broker answers it: a start the
// broker refused is made again under its number.
func (self *enclaveSponsor) LatestIncarnation(ctx context.Context, enclaveId sidecar.Id) (uint64, error) {
	view, err := self.view(ctx, enclaveId)
	return view.GetIncarnation(), err
}

func (self *enclaveSponsor) RoomImage(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveRoomImage, error) {
	return self.world.image, ctx.Err()
}

// Files canonical on the sponsor's approval router and has the other device decide it.
func (self *enclaveSponsor) Decide(ctx context.Context, canonical []byte) (*bridge.Signed, error) {
	stored, err := sidecar.ParseStoredCanonicalAction(canonical)
	if err != nil {
		return nil, err
	}
	action, err := sidecar.NewSidecarAction(stored, sidecar.SidecarRiskHigh, sidecar.SidecarRiskNormal, nil, nil)
	if err != nil {
		return nil, err
	}
	action.Effect = enclaveUnapprovedEffect{}
	var pending *sidecar.ApprovalPendingError
	if err := self.device.Sidecar().Authorize(ctx, action, nil); !errors.As(err, &pending) {
		return nil, fmt.Errorf("the request did not wait for the other device: %w", err)
	}
	if err := flushCaseRecord(ctx, self.record); err != nil {
		return nil, err
	}
	approvals, err := self.approver.Sidecar().ApprovalApprover()
	if err != nil {
		return nil, err
	}
	approvals = approvals.WithDisclosureLines(self.lines)
	items, err := approvals.Pending(ctx)
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool {
		return item.ApprovalId == pending.ApprovalId && item.Render != nil && slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove)
	})
	if index < 0 {
		return nil, errors.New("the other device cannot approve the request")
	}
	if err := approvals.Decide(ctx, pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: items[index].RequestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		return nil, fmt.Errorf("approve on the other device: %w", err)
	}
	if err := flushCaseRecord(ctx, self.approves); err != nil {
		return nil, err
	}
	if err := self.gate.Inbox().Poll(ctx); err != nil {
		return nil, err
	}
	decision, err := self.record.Approvals().Decision(ctx, pending.ApprovalId)
	if err != nil {
		return nil, err
	}
	if decision == nil {
		return nil, errors.New("the other device's decision did not arrive")
	}
	return decision.Signed, nil
}

// The effect of a request that is only filed: nothing may run it before its decision.
type enclaveUnapprovedEffect struct{}

func (enclaveUnapprovedEffect) Run(ctx context.Context, effectKey []byte) ([]byte, error) {
	return nil, sidecar.ErrSidecarEffectNotDone
}

// The device's link to the incarnation over the overlay. PeerIdentity answers only while a Hello stands, which the
// first call makes.
func (self *enclaveSponsor) RoomPeer(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (*sidecar.Subprotocol, sidecar.Id, error) {
	room := self.world.rooms.of(target.SidecarId)
	if room == nil {
		return nil, sidecar.Id{}, nil
	}
	clientId := room.guest.Sidecar().Identity().ClientId
	room.noteCall(self, "")
	if _, ok := self.link.PeerIdentity(clientId); !ok {
		// a room still joining refuses it, and the provisioner asks again
		_, err := self.askEvidence(ctx, clientId)
		if _, ok := self.link.PeerIdentity(clientId); !ok {
			room.noteCall(self, fmt.Sprint(err))
		}
	}
	return self.link, clientId, nil
}

// Asks a room's guest for fresh evidence over the device's link.
func (self *enclaveSponsor) askEvidence(ctx context.Context, clientId sidecar.Id) ([]byte, error) {
	nonce := make([]byte, 32)
	rand.Read(nonce)
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.EnclaveEvidenceRequest{Nonce: nonce})
	if err != nil {
		return nil, err
	}
	return self.link.Call(ctx, clientId, protocol.MessageType_EVIDENCE, body, nil)
}

func (self *enclaveSponsor) RoomHostKey(ctx context.Context, target sidecar.EnclaveLifecycleTarget) ([]byte, error) {
	room := self.world.rooms.of(target.SidecarId)
	if room == nil {
		return nil, errors.New("no such room")
	}
	return room.hostKey(ctx)
}

func (self *enclaveSponsor) RoomHarnessConfig(ctx context.Context, review sidecar.EnclaveLaunchReview) ([]byte, error) {
	self.stateLock.Lock()
	beforeBundle := self.beforeBundle
	self.stateLock.Unlock()
	if beforeBundle != nil {
		if err := beforeBundle(ctx); err != nil {
			return nil, err
		}
	}
	return []byte(`{"version":1}`), ctx.Err()
}

// See sidecar.EnclaveStartAuthority: this person's confirmed start, told to the broker's authority.
func (self *enclaveSponsor) AuthorizeEnclaveStart(ctx context.Context, target sidecar.EnclaveLifecycleTarget, review sidecar.EnclaveLaunchReview, mode uint32, key [32]byte) error {
	if mode != sidecar.EnclaveStartPerson || review.EnclaveId != target.EnclaveId || review.Incarnation != target.Incarnation+1 {
		return sidecar.ErrSidecarGateDenied
	}
	self.world.authority.confirmStart(key)
	return ctx.Err()
}

// One admin command of the network's owner, under a token minted for it alone as ur-cli's code grant gives one.
func (self *enclaveSponsor) RunAdminCommand(ctx context.Context, command *sidecar.AdminCommand) ([]byte, error) {
	digest, err := sidecar.AdminCommandDigest(command.Method, command.Path, command.Body)
	if err != nil {
		return nil, err
	}
	origin, err := session.DpopApiOrigin()
	if err != nil {
		return nil, err
	}
	key, err := sidecar.NewAdminDpopKey(rand.Reader, time.Now)
	if err != nil {
		return nil, err
	}
	defer key.Erase()
	token, _, err := oauth.MintAdminToken(&oauth.MintAdminTokenArgs{
		NetworkId: server.Id(self.networkId()), MemberId: server.Id(self.device.MemberId), Scopes: []string{oauth.UrcliScopeAuthKeys},
		Jkt: key.Thumbprint, Cmd: digest, Duration: 5 * time.Minute,
	})
	if err != nil {
		return nil, err
	}
	proof, err := key.Sign(command.Method, origin+command.Path, token)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, command.Method, self.world.apiOrigin+command.Path, bytes.NewReader(command.Body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "DPoP "+token)
	request.Header.Set(session.DpopHeader, proof)
	request.Header.Set("Content-Type", "application/json")
	response, err := self.world.T3().Api().Transport().RoundTrip(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s %s as an admin command: %d", command.Method, command.Path, response.StatusCode)
	}
	return answer, nil
}

// What the device can verify of the incarnation: the broker's row and its admission in the config log. The room's
// machine is the one the policy pins.
func (self *enclaveSponsor) observe(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
	view, err := self.view(ctx, target.EnclaveId)
	if err != nil {
		return nil, err
	}
	if view == nil {
		return nil, sidecar.ErrEnclaveSettingsUnavailable
	}
	self.stateLock.Lock()
	moved, found := self.moved[target.EnclaveId]
	self.stateLock.Unlock()
	if found {
		view.Provider, view.Label = moved[0], moved[1]
	}
	row, err := self.readRow(ctx, target.SidecarId)
	if err != nil {
		return nil, err
	}
	return &sidecar.EnclaveKeeperObservation{
		View: view, Revoked: row.GetRevokedAt() != 0, PinnedHost: true, Administrator: true, Expires: time.UnixMilli(self.world.image.ProfileExpiresMs),
	}, nil
}

func (self *enclaveSponsor) status(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (sidecar.EnclaveRemovalStatus, error) {
	row, err := self.readRow(ctx, target.SidecarId)
	if err != nil {
		return sidecar.EnclaveRemovalStatus{}, err
	}
	view, err := self.view(ctx, target.EnclaveId)
	if err != nil {
		return sidecar.EnclaveRemovalStatus{}, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return sidecar.EnclaveRemovalStatus{
		Known: row != nil, Revoked: row.GetRevokedAt() != 0,
		VmGone:       view == nil || view.GetState() == protocol.EnclaveState_ENCLAVE_STATE_DELETED || view.GetState() == protocol.EnclaveState_ENCLAVE_STATE_STOPPED,
		CardsRetired: slices.Contains(self.retired, target),
	}, nil
}

// Revokes the incarnation's sidecar as its sponsor's act. An agents' enclave is admitted by its tag, so it is no device
// of the member's own (REVOKE_NOT_OWN): the sponsor signs the revocation as for any agent (§11.4).
func (self *enclaveSponsor) revoke(ctx context.Context, target sidecar.EnclaveLifecycleTarget, effectKey []byte) error {
	_, pins, err := self.device.Sidecar().SignAgentAct(ctx, target.SidecarId, sidecar.AgentActRevoke, false, 0, sidecar.SidecarActConfirmed, nil)
	if err != nil {
		return err
	}
	for _, pin := range pins {
		if _, err := self.device.Follower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
			return err
		}
	}
	return nil
}

// No agent ran on the enclave, so its cards are the settings entry alone.
func (self *enclaveSponsor) retire(ctx context.Context, target sidecar.EnclaveLifecycleTarget, effectKey []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.retired = append(self.retired, target)
	return ctx.Err()
}

// Confirms the reviewed stop or removal of target, as its card's button does.
func (self *enclaveSponsor) change(ctx context.Context, target sidecar.EnclaveLifecycleTarget, remove bool) {
	t := self.world.t
	t.Helper()
	review, err := self.lifecycle.ReviewChange(ctx, target.EnclaveId, remove)
	if err != nil || review.Target != target {
		t.Fatalf("review the change of incarnation %d: %+v, %v", target.Incarnation, review, err)
	}
	if err := self.lifecycle.ConfirmChange(ctx, *review, sidecar.SidecarActConfirmed); err != nil {
		t.Fatalf("confirm the change of incarnation %d (remove %t): %v\n%s", target.Incarnation, remove, err, self.world.rooms.describe())
	}
}

// Sends the broker one request of this device outside its clients, which build no such request.
func (self *enclaveSponsor) send(ctx context.Context, method, path string, message proto.Message) (int, []byte) {
	t := self.world.t
	t.Helper()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, method, self.world.origin+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	token, err := self.device.Sidecar().ServiceToken(ctx, self.world.origin, nil)
	if err != nil {
		t.Fatalf("mint the broker's service token: %v", err)
	}
	signer, err := self.device.Sidecar().DpopSigner()
	if err != nil {
		t.Fatal(err)
	}
	tokenDigest := sha256.Sum256([]byte(token))
	proof, err := signer(method, self.world.origin+path, base64.RawURLEncoding.EncodeToString(tokenDigest[:]))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("DPoP", proof)
	request.Header.Set("Content-Type", "application/x-protobuf")
	response, err := self.world.apiClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, answer
}

// The enclave's path at the broker.
func enclaveWorldPath(enclaveId sidecar.Id) string {
	return "/v1/enclaves/" + sidecar.EvsKeyId(enclaveId)
}
