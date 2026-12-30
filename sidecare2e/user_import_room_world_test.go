//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world IMP-6 to IMP-10 run an import in: Dana's desk and phone (user_tool_world_test.go), a fake git host with the
// fixture packs beyond the exits, the stock broker with its enclave routes over Cathedral's rooms
// (compute_world_enclaves_test.go), and in each room the stock guest with the agents' container of
// user_import_room_container_test.go. Dana types `ur import` at her desk and decides on her phone.
//
// This world fills three parts, and a case over it is no evidence of them: the import provider, the broker's enclave
// authority unless a case installs the deployment's own (installDeployment), and an enclave's own inference at the
// broker, in whose place a room runs its host's local model (user_import_room_test.go).
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
)

const (
	userImportRoomDisclosure   = "import:enclave"
	userImportRoomProviderText = "enclave:" + sidecar.EnclaveProviderCathedral
	// The scripted local model every device here lists, which the sponsor's settings name for the import's harness.
	userImportRoomModelName = computetest.ScriptedModelDefaultName
)

// What a case sets of the world whose imports run in enclaves of this test's host.
type userImportRoomWorldSettings struct {
	// The person's network name.
	Name string
	// The fixture packs on the git host.
	Packs   []string
	Timeout time.Duration
	// How long one import may take from its question to its ready line: past it the room's state is told.
	GetTimeout time.Duration
	// What the enclave provider asks for an hour of a room, and the grid its time is charged on; zero for the shared
	// fixture's price and a release's grid.
	ProviderHourNanoUsd int64
	ChargeInterval      time.Duration
	// Adjusts the hosted services before they start.
	ConfigureWorld func(*WorldSettings)
	// How long a request of the desk's waits for its decision; zero for a release's.
	ApprovalTimeout time.Duration
	// The most requests the desk may make of its store from a person's yes to a pull request until the host has opened it;
	// zero for a case in which the desk has other imports' work meanwhile, whose requests no count tells from these.
	DeliveryRequestMaxCount int
	// Turns on the person's mail.
	Mail bool
	// Grants their policy has from its first save, beside the mail's.
	MailGrants []string
	// Signs the person in to a ChatGPT plan at their desk.
	Plan bool
	// Lets the desk's classifier decide what its gate gives it.
	Auto bool
	// Disclosures the policy publishes in place of its own of the same id.
	Disclosures []*sidecar.ComputePolicyDisclosure
	// A provider that gives evidence, which the policy lists beside the rooms'.
	Measured *userTeeEnclaves
	// Lets the person's own devices run commands in the rooms over SSH.
	Commands bool
	// The egress of a room the person launches for their own agents, empty for the launch's default.
	Egress string
	// The rooms of imports are the product's own (user_import_product_world_test.go), in place of this world's.
	Product bool
	// Drives such a room's harness in place of the stand-in, as the product's (*Sidecar).ProgramImportDriver does.
	ProductDriver func(*userImportRoom) sidecar.ProgramImportDriver
	// The signed policy says what a room's image holds for imports and the catalog lists its machine, so a device with a
	// release's own launch source offers imports too, as the phone's app then does.
	Shipped bool
	// The world also signs its networks' names and certificates and serves their shared programs' pages, so an import that
	// Dana got can be shared (user_import_shared_test.go). It needs a process of its own.
	Shares bool
	// Answers a person's enclave provision source in place of their own, which imports nothing then. Nil for their own.
	Source func(*userImportRoomSource) sidecar.EnclaveProvisionSource
	// The host of the repositories that templates are installed on, which the enclave world's desk reads beside its
	// rooms' provider (user_tmpl_run_test.go). Nil for none.
	Templates *templateHost
	// Adjusts the broker's enclave settings before it starts.
	Broker func(*computeservice.EnclaveOrchestratorSettings)
	// Opens the person as a member of a team (userToolWorldSettings.Person).
	Person func(ctx context.Context, t testing.TB, world *computeLedgerWorld, configure func(string, *sidecar.SidecarSettings)) (*WorldNetwork, string)
	// The one shape the rooms have; empty for the shared fixture's.
	Shape string
	// Adjusts a room's guest before it boots, after the world's own.
	Guest func(*sidecar.SidecarSettings)
	// No room of the case enrolls, so api mints none of them an auth key.
	EnrollsNone bool
	// The models the release lists; nil for the scripted one of the shared fixture (userToolWorldSettings.Models).
	Models []*sidecar.InferManifestModel
	// Whether the rooms' containers run the image's own workers, which read and write the files in there for the daemon: a
	// run's end check, the person's Finish, Drop and Restore, and the agents' ur git (user_thr16_enclave_test.go). Off,
	// a room has no worker, and its Harness reads none of its agents' repositories.
	Workers bool
	// Lets the rooms' containers take a command with a person's private values (user_import_room_private_test.go).
	Private bool
	// What signs for the person's presence on their phone; nil for a phone with no such check.
	Presence sdk.SidecarPresenceSigner
	// Starts the network's indexer in a room launched as one.
	StartIndexer func(ctx context.Context, room *enclaveRoom, joined *sidecar.EnclaveGuestJoined, address netip.Addr) (*sidecar.EnclaveDaemonIndexer, error)
	// Answers what the desk fetches its policy and tickets from in place of the world's host. Nil for that host.
	DeskPolicySource func(sidecar.ComputePolicySource) sidecar.ComputePolicySource
	// How many computers the person has, the desk the first; zero for the desk alone. Each holds the policy the desk does.
	ComputerCount int
	// Adjusts each computer before it enrolls, after the world's own.
	Computer func(*sidecar.SidecarSettings)
	// The rooms run the approved model itself, a direct one of the compute fixture that Dana's settings name, on her
	// credits (user_import_room_remote_test.go), and not their host's local one.
	RemoteModel bool
	// Puts a repository of the person's on the git host, whose signed definition lets a connection push there
	// (user_import_repository_test.go).
	HostsRepository bool
}

// A person's network whose imports run in enclaves of this test's host, each with the room's own daemon.
type userImportRoomWorld struct {
	*userToolWorld
	t        testing.TB
	settings *userImportRoomWorldSettings
	compute  *directComputeWorld
	// What signs the world's names and certificates, nil but in one that shares.
	certs    *dnsCertsStack
	plan     *cache21DeskPlan
	enclaves *computeEnclaveWorld
	sponsor  *enclaveSponsor
	tee      *userModelTeePath
	git      *computetest.FakeGitHost
	// The package registries, nil until openRegistry.
	registry *computetest.FakeRegistry
	// Signs people in at the git host; nil without HostsRepository.
	hostIssuer *computetest.FakeOauthIssuer
	// What the git host had been asked when Dana's own checkout stood (publishRepository).
	hostAsked int
	// The release's ur, which each room's container has too.
	executable  string
	markers     string
	noticesRead bool

	stateLock sync.Mutex
	rooms     map[*enclaveRoom]*userImportRoom
	// What stands for the rooms' disks, removed once the world has closed: a case reads a room's files after it ended.
	directories []string
	// What the phone answers a Get's approval, approve where empty.
	getVerdict string
	// Whether the rooms made now are the person's own agents' enclaves and no import's.
	own bool
	// The name the Get under way was given, and each import's by its enclave.
	importing string
	names     map[sidecar.Id]string
	// What the room image ships and the release read of each pack (user_import_placed_test.go).
	imageSkills map[string]string
	switches    []sidecar.ProgramImportSwitchesForTest
	// What the terminal of the last get showed.
	gotOutput string
	// Each card an import's Get, update or removal put on the phone, until takeCards.
	asked []*sdk.SidecarApprovalItem
	// Runs once a card is on the phone and before it is answered, nil for nothing.
	whileAsked func() error
	// The verified policy of Dana's desk, her phone and then each further computer.
	policies []*computetest.FakePolicyDevice
	// What each device launches from and each import's folder, where the rooms are the product's.
	provisions map[*sidecar.Sidecar]*userImportProvision
	// Whether the broker answers no stop of a failed setup's enclave now, and how many went unanswered, of the root world alone.
	stopsUnanswered atomic.Bool
	stopsRefused    atomic.Int64
	// Runs as a removal retires its enclave's cards, once its machine is gone, nil for nothing; of the root world alone.
	retiring       atomic.Pointer[func()]
	productFolders map[sidecar.Id]string
	// The world a second person was added to, whose rooms and host they share, and those added to this one.
	host   *userImportRoomWorld
	people []*userImportRoomWorld
}

// What a case runs with unless it says otherwise.
func defaultUserImportRoomWorldSettings() *userImportRoomWorldSettings {
	return &userImportRoomWorldSettings{Name: "dana", Packs: []string{computetest.FakePackStack}, Timeout: 6 * time.Minute,
		GetTimeout: 3 * time.Minute}
}

// Runs a case in its world.
func runUserImportRoomWorld(t *testing.T, settings *userImportRoomWorldSettings, run func(ctx context.Context, t testing.TB, world *userImportRoomWorld)) {
	t.Helper()
	self := &userImportRoomWorld{settings: settings, markers: filepath.Join(t.TempDir(), "markers"),
		rooms: map[*enclaveRoom]*userImportRoom{}, names: map[sidecar.Id]string{}}
	t.Cleanup(func() { self.removeDirectories(t) })
	openUserFlHarnessPaths(t)
	logToolFailures(t)
	self.newGitHost(t)
	tool := defaultUserToolWorldSettings()
	if deadline, ok := t.Deadline(); ok {
		// a case that can't end in time says where it stands, before the process is stopped
		settings.Timeout = min(settings.Timeout, time.Until(deadline)-45*time.Second)
	}
	tool.Name, tool.Timeout = settings.Name, settings.Timeout
	tool.StartCompute = self.startCompute
	tool.Mail, tool.MailGrants, tool.Person, tool.Models = settings.Mail, settings.MailGrants, settings.Person, settings.Models
	tool.Presence = settings.Presence
	tool.ConfigureWorld = func(world *WorldSettings) {
		world.AutoApprovals = settings.Auto
		// a long case ends by its own time, and not by the world's before it
		world.Hosts.CaseTimeout = max(world.Hosts.CaseTimeout, settings.Timeout+time.Minute)
		if settings.Shares {
			configureUserImportShares(t, world)
		}
		if settings.ConfigureWorld != nil {
			settings.ConfigureWorld(world)
		}
	}
	tool.ConfigureComputer = self.configureComputer
	if 0 < settings.ComputerCount {
		tool.ComputerCount = settings.ComputerCount
	}
	if settings.HostsRepository {
		tool.DeskMethods = func(*sidecart3.T3Device) []*sidecar.DaemonMethod { return sidecar.DaemonConnectionMethods() }
	}
	runUserToolWorld(t, tool, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		self.userToolWorld, self.t, self.executable = world, t, world.desk.cli.executable
		for index, host := range []string{"github.com", "api.github.com", "codeload.github.com"} {
			world.public.serve(host, netip.AddrFrom4([4]byte{203, 0, 113, byte(120 + index)}), func(ctx context.Context) (net.Conn, error) {
				return self.git.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
			})
		}
		if self.hostIssuer != nil {
			for index, host := range self.hostIssuer.Hosts() {
				world.public.serve(host, netip.AddrFrom4([4]byte{203, 0, 113, byte(170 + index)}), func(ctx context.Context) (net.Conn, error) {
					return self.git.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
				})
			}
		}
		if settings.Product {
			self.publishHarnesses(t)
		}
		self.openImports(ctx, t)
		run(ctx, t, self)
		if err := self.git.Err(); err != nil {
			t.Errorf("the git host was asked for what it doesn't serve: %v", err)
		}
	})
}

// A directory of the rooms' own.
func (self *userImportRoomWorld) newDirectory(prefix string) (string, error) {
	directory, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.directories = append(self.directories, directory)
	return directory, nil
}

// Removes the rooms' disks.
func (self *userImportRoomWorld) removeDirectories(t testing.TB) {
	t.Helper()
	directories := func() []string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return slices.Clone(self.directories)
	}()
	for _, directory := range directories {
		if err := os.RemoveAll(directory); err != nil {
			t.Errorf("remove a room's disk: %v", err)
		}
	}
}

// Logs why each tool call of the process failed, until the test ends: the harness that made the call is not told.
func logToolFailures(t testing.TB) {
	var lock sync.Mutex
	ended := false
	mcp.SetTestToolFailed(func(name string, err error) {
		lock.Lock()
		defer lock.Unlock()
		if !ended {
			t.Logf("%s failed: %v", name, err)
		}
	})
	t.Cleanup(func() {
		mcp.SetTestToolFailed(nil)
		lock.Lock()
		defer lock.Unlock()
		ended = true
	})
}

// Gives a person's computer what every enclave of this world needs of it.
func (self *userImportRoomWorld) configureComputer(_ string, device *sidecar.SidecarSettings) {
	device.Enclave.ReadinessPollInterval = 200 * time.Millisecond
	if self.settings.Shares {
		device.UserRoot = userStoreLabelRoot
		device.Tls.CertsResource = self.certs.World.T3().Api().ServiceOrigin("certs")
	}
	if self.settings.Product {
		device.Enclave.Client.Provision = self.provision
	}
	if 0 < self.settings.ApprovalTimeout {
		device.Mcp.ApprovalRequestTimeout = self.settings.ApprovalTimeout
	}
	if self.settings.Computer != nil {
		self.settings.Computer(device)
	}
}

// Has the desk answer `ur import`, with models, credits and the provider of rooms behind it.
func (self *userImportRoomWorld) openImports(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, method := range slices.Concat(sidecar.ProgramDaemonMethods(self.desk.daemon), sidecar.ProgramPackDaemonMethods(self.desk.daemon),
		sidecar.ProgramImportDaemonMethods(self.desk.daemon)) {
		if err := self.desk.daemon.RegisterMethod(method); err != nil {
			t.Fatalf("answer %s at the desk: %v", method.Name, err)
		}
	}
	if self.settings.Plan {
		self.addPlan(t)
	}
	self.chooseModels(ctx, t)
	networkId := self.desk.core.Identity().NetworkId
	self.enclaves.paidLot(ctx, networkId, 20*computeLedgerCredit)
	// the broker launches nothing for a network whose standing it hasn't loaded
	self.compute.ledger.allowNetwork(networkId)
	self.sponsor = self.enclaves.newSponsor(ctx, self.desk.device, nil, self.desk.record, self.phoneRecord, self.desk.gate)
	self.awaitPhoneHarnesses(ctx, t)
}

// Waits until the phone's app lists its person's enclaves beside their devices. The app binds that list itself, in the
// background once it has paired; no room serves the Harness's channel, so an enclave it lists does not answer.
func (self *userImportRoomWorld) awaitPhoneHarnesses(ctx context.Context, t testing.TB) {
	t.Helper()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		list, err := self.phone.app.Core().RemoteHarnessList(ctx)
		if err == nil && !slices.Contains(list.NotBuilt, "enclaves") {
			return
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("the phone's app never listed enclaves: %+v, %v", list, err)
		}
	}
}

// The broker with its enclave routes, over the direct fixture's catalog, whose one TEE model the review picks.
func (self *userImportRoomWorld) startCompute(ctx context.Context, t testing.TB, world *computeLedgerWorld, _ *userPublicNet) {
	t.Helper()
	if self.settings.Shares {
		self.certs = startDnsCertsOnWorld(t, defaultDnsCertsSettings(), world.World)
	}
	if interval := self.settings.ChargeInterval; 0 < interval {
		// the meter looks back over half an hour of slots, all in one pass
		world.settings.EnclaveInterval, world.settings.OpReleaseAfter = interval, 30*time.Minute
		world.settings.RecoverBatchRowCount = int(world.settings.OpReleaseAfter/interval) + 1
	}
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("start compute: %v", err)
	}
	origin, err := session.DpopApiOrigin()
	if err != nil {
		t.Fatal(err)
	}
	broker := computeservice.DefaultEnclaveOrchestratorSettings()
	broker.ReviewInterval = time.Second
	if self.settings.Broker != nil {
		self.settings.Broker(broker)
	}
	self.enclaves = attachComputeEnclaveWorld(t, world, origin, broker)
	self.enclaves.extension = self.roomExtension(world)
	if shape := self.settings.Shape; shape != "" {
		// the world prices and offers the first of Cathedral's templates
		index := slices.IndexFunc(self.enclaves.cathedral.Templates, func(template *computeservice.ComputeCathedralTemplate) bool { return template.ShapeId == shape })
		if index < 0 {
			t.Fatalf("Cathedral has no template of %s", shape)
		}
		templates := slices.Clone(self.enclaves.cathedral.Templates)
		templates[0], templates[index] = templates[index], templates[0]
		self.enclaves.cathedral.Templates = templates
	}
	if price := self.settings.ProviderHourNanoUsd; 0 < price {
		self.enclaves.cathedral.Templates[0].HourNanoUsd = price
	}
	if self.settings.Measured != nil {
		self.enclaves.image.PayloadRootSha256 = self.settings.Measured.image.PayloadRootSha256()
	}
	extension := &directComputeExtension{
		policy: func(policy *sidecar.ComputePolicy) {
			self.enclaves.pinRooms(policy)
			self.pinImports(policy)
			// what a person reads before their first import, and Cathedral's notice as it is once its rooms are offered
			for id, version := range map[string]uint32{userImportRoomDisclosure: 1, userImportRoomProviderText: 2} {
				policy.Disclosures = slices.DeleteFunc(policy.Disclosures, func(line *sidecar.ComputePolicyDisclosure) bool { return line.Id == id })
				policy.Disclosures = append(policy.Disclosures, &sidecar.ComputePolicyDisclosure{Id: id, Version: version, GraceDays: 14,
					SinceMs: policy.Disclosures[0].SinceMs, Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en",
						Summary: "Synthetic text of " + id + ".", Exposed: []string{"What " + id + " could expose."}, Private: []string{"What " + id + " keeps private."}}}})
			}
			if self.hostIssuer != nil {
				self.listHost(t, policy)
			}
			for _, published := range self.settings.Disclosures {
				policy.Disclosures = slices.DeleteFunc(policy.Disclosures, func(line *sidecar.ComputePolicyDisclosure) bool { return line.Id == published.Id })
				policy.Disclosures = append(policy.Disclosures, published)
			}
			if self.settings.Measured != nil {
				self.settings.Measured.provider.ApplyPolicy(policy)
				self.settings.Measured.evidence.ApplyPolicy(policy)
				// their provider's own text, without which none of its enclaves takes a new agent (DESIGN-COMPUTE §59.5)
				if policy.Disclosure(enclaveFixtureDisclosureId) == nil {
					policy.Disclosures = append(policy.Disclosures, &sidecar.ComputePolicyDisclosure{Id: enclaveFixtureDisclosureId, Version: 1, GraceDays: 14,
						SinceMs: policy.Disclosures[0].SinceMs, Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en",
							Summary: "Synthetic text of the measured enclaves' provider.", Exposed: []string{"What their provider could see."},
							Private: []string{"What the enclaves keep private."}}}})
				}
			}
		},
		settings: func(settings *computeservice.ComputeEngineSettings) {
			settings.Providers.ProviderEnvironments[computeservice.ComputeProviderIdCathedral] = []string{"direct-fixture"}
			if 0 < self.settings.ChargeInterval {
				settings.Broker.Ledger = world.settings
			}
			if self.settings.Measured != nil {
				settings.Collateral = computeservice.DefaultComputeCollateralSettings()
				settings.Collateral.Attest = self.settings.Measured.evidence.AttestSettings()
			}
		},
		deps: self.installEnclaveRoutes,
	}
	self.widenRemoteModel(extension)
	self.compute = newExtendedDirectComputeWorld(t, ctx, world, &directFixtureClock{}, extension)
	self.enclaves.policy, self.enclaves.signed, self.enclaves.tickets = self.compute.fakePolicy, self.compute.policy, self.compute.tickets
	self.enclaves.providers = self.compute.settings.Providers
	self.enclaves.admitProvider()
	if self.settings.Shipped {
		self.sellComputers(ctx)
	}
	// the device hears only that a launch was not taken, so a failed test shows what the broker's log says of it
	serviceLog := self.compute.serviceLog
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, line := range serviceLog.Bodies(sidecartest.PrivacyClassLog, "compute") {
			if bytes.Contains(line, []byte("enclave")) {
				t.Logf("the broker's log: %s", bytes.TrimSpace(line))
			}
		}
	})
	self.tee = installBotHiringTee(t, ctx, self.compute)
	publishUserReviewBudget(t, ctx, self.compute)
	self.compute.awaitBroker(ctx)
}

// Adds the enclave world's parts to a run of the broker.
func (self *userImportRoomWorld) installEnclaveRoutes(deps *computeservice.ComputeEngineDeps) {
	deps.EnclaveInstallation = self.enclaves.installation()
	deps.RegionLookup = userImportRoomRegion{fixture: deps.RegionLookup, sockets: self.enclaves.callerRegion()}
	deps.EnclaveRecoveryHeld = func(context.Context) bool { return false }
	if self.settings.Measured != nil {
		deps.CollateralHttpClient = self.settings.Measured.evidence.HttpClient()
	}
	deps.GroupLinked = func(group computeservice.ComputeMigrationGroup) bool {
		return group == computeservice.ComputeMigrationGroupC1 || group == computeservice.ComputeMigrationGroupC2 || group == computeservice.ComputeMigrationGroupC3
	}
	secret := deps.SecretFile
	deps.SecretFile = func(name string) ([]byte, error) {
		file, err := secret(name)
		if err == nil && name == computeservice.ComputeProvidersSecretFileName {
			file = append(file, "cathedral:\n  api_key: "+enclaveWorldApiKey+"\n"...)
		}
		return file, err
	}
	provider := deps.ProviderHttpClient
	client := *provider
	client.Transport = userImportRoomTransport{rooms: self.enclaves.rooms, other: provider.Transport}
	deps.ProviderHttpClient = &client
}

// Places the compute fixture's own callers, and Dana's devices and rooms, which reach the broker over loopback. A broker
// that cannot place a caller launches nothing.
type userImportRoomRegion struct {
	fixture computeservice.ComputeRegionLookup
	sockets computeservice.ComputeRegionLookup
}

// The fixture's region for an address, and the one of the test's sockets for the rest.
func (self userImportRoomRegion) Region(addr netip.Addr) (*computeservice.ComputeRegion, error) {
	if region, err := self.fixture.Region(addr); err == nil {
		return region, nil
	}
	return self.sockets.Region(addr)
}

// The broker's outbound client: Cathedral's API is the rooms', and every other host the compute fixture's.
type userImportRoomTransport struct {
	rooms *enclaveRooms
	other http.RoundTripper
}

// Sends what is for the rooms' api to the rooms, and the rest to the other transport.
func (self userImportRoomTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host == enclaveWorldApiHost {
		return self.rooms.RoundTrip(request)
	}
	if self.other == nil {
		return nil, fmt.Errorf("the broker called %s", request.URL.Host)
	}
	return self.other.RoundTrip(request)
}

// How the enclave world opens this world's rooms, with their daemon's settings and their way out.
func (self *userImportRoomWorld) roomExtension(world *computeLedgerWorld) *enclaveWorldExtension {
	var install func(*sidecar.Sidecar, sidecar.EnclaveProvisionSource, *sidecar.EnclaveLifecycle) (func(), error)
	if self.settings.Product {
		install = self.holdProvision
	}
	return &enclaveWorldExtension{
		policyHeld: true,
		client:     world.apiClient,
		configure: func(room *enclaveRoom, settings *sidecar.SidecarSettings) {
			made := &userImportRoom{world: self, room: room, served: make(chan struct{})}
			if err := errors.Join(made.prepare(self.executable), made.placeImageSkills(), made.configure(settings)); err != nil {
				world.t.Errorf("prepare %s: %v", room.id, err)
			}
			if self.settings.Guest != nil {
				self.settings.Guest(settings)
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.rooms[room] = made
		},
		enrolled: func(ctx context.Context, room *enclaveRoom, _ sidecar.Id) error {
			model, err := newUserImportRoomModel()
			if err != nil {
				return err
			}
			made := self.roomOf(room)
			made.model = model
			core := room.guest.Sidecar()
			if core.ConfigFollower() == nil {
				if _, err := core.OpenMemberReplica(ctx); err != nil {
					return fmt.Errorf("the guest's member replica: %w", err)
				}
			}
			if self.settings.RemoteModel {
				return self.openRemoteModel(ctx, made, core)
			}
			return core.SetInferLocalEngine(model)
		},
		startHarness: func(ctx context.Context, room *enclaveRoom, binding *sidecar.EnclaveSshBinding, address netip.Addr,
			read func(context.Context) (*sidecar.EnclaveDaemonSponsorSettings, error)) (*sidecar.EnclaveDaemonService, error) {
			made := self.roomOf(room)
			if made.product != nil {
				settings, err := read(ctx)
				if err != nil {
					return nil, err
				}
				if sidecar.ProgramImportEnclaveSettings(settings.Enclave) {
					return made.hostProduct(ctx, binding, address, settings.Enclave, read)
				}
				made.product.writes.Release()
			}
			return made.serve(ctx, binding, address, read)
		},
		takeOverCards: func(ctx context.Context, room *enclaveRoom, binding *sidecar.EnclaveSshBinding) error {
			if made := self.roomOf(room); made.product != nil && made.product.hosted {
				return binding.TakeOverImportCards(ctx)
			}
			return binding.TakeOverCards(ctx)
		},
		startIndexer: self.settings.StartIndexer,
		source: func(sponsor *enclaveSponsor) sidecar.EnclaveProvisionSource {
			person := self.personOf(sponsor.device)
			source := &userImportRoomSource{enclaveSponsor: sponsor, world: person}
			if self.settings.Source != nil {
				return self.settings.Source(source)
			}
			if self.settings.Product {
				return &userImportProductSource{userImportRoomSource: source}
			}
			return sidecar.NewProgramImportSourceForTest(world.t, source, person)
		},
		install: install,
	}
}

// Serves the packs' git host, which signs people in where the case hosts a repository there.
func (self *userImportRoomWorld) newGitHost(t testing.TB) {
	t.Helper()
	args := &computetest.FakeGitHostArgs{Clock: sidecar.RealClock{}, Seed: userPublicNetSeed, Sites: []*computetest.FakeGitSite{
		{Dialect: computetest.FakeGitGithub, WebHost: "github.com", ApiHost: "api.github.com", ArchiveHost: "codeload.github.com"},
	}}
	if self.settings.HostsRepository {
		self.startHostIssuer(t)
		args.TokenCheck = self.hostIssuer.CheckAccessToken
	}
	var err error
	if self.git, err = computetest.NewFakeGitHost(args); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.git.Close)
	if self.settings.HostsRepository {
		self.addHostRepository(t)
	}
	owners := map[string]bool{}
	for _, name := range self.settings.Packs {
		pack, err := computetest.NewFakePack(name, &computetest.FakePackArgs{Markers: self.markers})
		if err != nil {
			t.Fatal(err)
		}
		owner, repo, _ := strings.Cut(pack.Repo, "/")
		files, modes := pack.Files.GitFiles()
		// two packs of one owner share its account
		var account error
		if !owners[owner] {
			owners[owner], account = true, self.git.AddAccount(&computetest.FakeGitAccountArgs{Login: owner})
		}
		if err := errors.Join(account,
			self.git.AddRepository(t.Context(), &computetest.FakeGitRepositoryArgs{Owner: owner, Name: repo, Files: files, Modes: modes, CreatedAt: time.Now().UTC().AddDate(0, 0, -7)})); err != nil {
			t.Fatal(err)
		}
	}
}

// Gives both of Dana's devices the signed policy, the broker's catalog and its client, as a released build has them.
// Her default is the catalog's TEE model, which an import's review picks, and her Claude Code and Codex tiers are her
// hosts' own local model, which a room's gateway serves.
func (self *userImportRoomWorld) chooseModels(ctx context.Context, t testing.TB) {
	t.Helper()
	self.compute.awaitCaller(ctx, self.desk.device)
	phone := self.phone.app.Core()
	cores := []*sidecar.Sidecar{self.desk.core, phone}
	if 1 < self.settings.ComputerCount {
		for _, computer := range self.network.Clients[1:self.settings.ComputerCount] {
			cores = append(cores, computer.Sidecar())
		}
	}
	for _, core := range cores {
		source := sidecar.ComputePolicySource(self.compute.tickets)
		if core == self.desk.core && self.settings.DeskPolicySource != nil {
			source = self.settings.DeskPolicySource(source)
		}
		policy, err := self.compute.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
			Release: self.compute.policy, Sources: []sidecar.ComputePolicySource{source},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		self.policies = append(self.policies, policy)
		infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
			Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.compute.apiClient(),
			Egress:        &directFixtureEgress{provider: self.compute.provider, exitId: sidecar.NewId()},
			ProviderRoots: self.compute.provider.RootCAs(), Marks: directFixtureMarks{device: core}, TeePath: self.tee,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(infer.InstallOnDevice(), infer.InstallBroker()); err != nil {
			t.Fatal(err)
		}
		if self.plan != nil && core == self.desk.core {
			self.plan.connect(ctx, t, &directComputeCaller{device: self.desk.device, EnrolledDirectInferTest: infer})
		}
	}
	if err := self.desk.core.SetInferLocalEngine(self.desk.model); err != nil {
		t.Fatal(err)
	}
	model, tierModel := self.importModels()
	changes := []*sidecar.InferModelsChange{{Default: &model}}
	for harness, tiers := range map[string][]string{"claude": {"opus", "sonnet", "haiku"}, "codex": {"model"}} {
		for _, tier := range tiers {
			changes = append(changes, &sidecar.InferModelsChange{Harness: harness, Tier: tier, Model: tierModel})
		}
	}
	for _, change := range changes {
		// evs refuses a write while the device that filed the vault, here the phone as it signs in, still forms its group;
		// Dana chooses her models after that
		awaitPassiveVaultT3(t, ctx, "the vault to take Dana's models", func(ctx context.Context) (bool, error) {
			_, err := self.desk.core.InferSetModels(ctx, change)
			if sidecar.IsEvsRefusal(err, protocol.EvsRefusalCode_EVS_REFUSAL_REPO_KEYING) {
				return false, nil
			}
			if err != nil {
				t.Fatalf("choose Dana's models (%+v): %v", change, err)
			}
			return true, nil
		})
	}
	awaitPassiveVaultT3(t, ctx, "the phone to read Dana's default model", func(ctx context.Context) (bool, error) {
		settings, err := phone.InferModelsSettings(ctx)
		return err == nil && settings.Default == model, err
	})
}

// Gets a source at Dana's desk as she does: she reads both notices the first time, says yes to the review and approves on her phone.
// Answers the import's running room.
func (self *userImportRoomWorld) get(ctx context.Context, t testing.TB, name string, source string, flags ...string) *userImportRoom {
	t.Helper()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.importing = name
	}()
	answers := []userFlAnswer{}
	// both notices are read once, before the first import
	if !self.noticesRead {
		for range 2 {
			answers = append(answers, userFlAnswer{question: "type ", until: "for Not now: ", reply: sidecar.HarnessDisclosureAcknowledgment})
		}
		self.noticesRead = true
	}
	answers = append(answers, userFlAnswer{question: "Import " + name + " into its own enclave?", reply: "y"})
	getting, stop := context.WithTimeout(ctx, self.settings.GetTimeout)
	defer stop()
	go self.stopAtEndedRoom(getting, stop, self.enclaves.rooms.all())
	ended := self.desk.cli.converse(getting, answers, append([]string{"import", source}, flags...)...)
	if ended.err != nil || !strings.Contains(ended.output, "ready") {
		t.Fatalf("ur import %s: %v\n%s\n%s", source, ended.err, ended.output, self.enclaves.rooms.describe())
	}
	self.gotOutput = ended.output
	return self.roomNamed(t, self.installed(t, name).Reference.Enclave)
}

// Ends a Get whose new room's guest has ended, since the desk would wait for that room as long as the case runs.
func (self *userImportRoomWorld) stopAtEndedRoom(ctx context.Context, stop func(), before []*enclaveRoom) {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		for _, room := range self.enclaves.rooms.all() {
			if slices.Contains(before, room) {
				continue
			}
			select {
			case <-room.done:
				stop()
				return
			default:
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// Dana opens the notice id in her desk's app and continues: the app takes no answer to a text it never showed.
func (self *userImportRoomWorld) readsNotice(t testing.TB, id string) {
	t.Helper()
	list, err := self.desk.app.Disclosures()
	if err != nil || !strings.Contains(list, strconv.Quote(id)) {
		t.Fatalf("the desk's app lists no notice %s: %v", id, err)
	}
	if err := self.desk.app.AckDisclosure(id); err != nil {
		t.Fatalf("Continue on %s: %v", id, err)
	}
}

// Launches an agents' enclave of the person's own from the desk, approved on the phone, and answers its running room.
func (self *userImportRoomWorld) launchAgents(ctx context.Context, t testing.TB, name string) *userImportRoom {
	t.Helper()
	spec := self.sponsor.newSpec(name)
	spec.Egress = self.settings.Egress
	var target sidecar.EnclaveLifecycleTarget
	self.makeOwn(func() { target = self.sponsor.mustLaunch(ctx, spec) })
	return self.ownRoom(ctx, t, name, target)
}

// Has the rooms made while run runs be the person's own agents' enclaves.
func (self *userImportRoomWorld) makeOwn(run func()) {
	set := func(own bool) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.own = own
	}
	set(true)
	defer set(false)
	run()
}

// The room of the person's own running enclave, once it serves.
func (self *userImportRoomWorld) ownRoom(ctx context.Context, t testing.TB, name string, target sidecar.EnclaveLifecycleTarget) *userImportRoom {
	t.Helper()
	room := self.roomAt(target)
	if room == nil {
		t.Fatalf("%s has no room", name)
	}
	if err := room.await(ctx); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	room.stateLock.Lock()
	defer room.stateLock.Unlock()
	room.target = target
	return room
}

// Accounts, in the close of the case that is running, for what the end of an enclave leaves in the logs of the devices
// that knew it, the other enclaves among them: one that still had something to send it gets no contract for it. Call it
// while rooms run, or once noteClient kept their clients, and once the enclaves that ran beside them are made.
func (self *userImportRoomWorld) expectRoomEnds(closing *caseClose, rooms ...*userImportRoom) {
	self.t.Helper()
	// each person's two devices
	self.expectRoomEndsOf(closing, 2*(1+len(self.people)), rooms...)
}

// expectRoomEnds for a network of deviceCount devices that knew the rooms.
func (self *userImportRoomWorld) expectRoomEndsOf(closing *caseClose, deviceCount int, rooms ...*userImportRoom) {
	self.t.Helper()
	ids := []string{}
	for _, room := range rooms {
		clientId := room.noteClient()
		if clientId == (sidecar.Id{}) {
			self.t.Fatalf("the room %s has no identity to know its sessions by", room.room.id)
		}
		ids = append(ids, clientId.String())
	}
	// Every sidecar compares its log's head with others' as it starts (DESIGN 6.4) and keeps a session with each that it
	// reaches directly (FS-126), so each device and each other enclave holds sequences to a room for what it asks, what it
	// answers and the session's own controls. Each gives up after its 30 seconds, and the one that opens a handshake needs a
	// second 30: four from each, as expectUserNetUnsent has it. The line stands behind the header of a log of the services'
	// where the device runs in their process.
	const sequenceEnds = 4
	peerCount := deviceCount + len(self.enclaves.rooms.all()) - 1
	gone, mostCount := "("+strings.Join(ids, "|")+")", sequenceEnds*peerCount*len(rooms)
	for _, end := range [][2]string{
		{"a device or another enclave still had something to send an enclave that stopped or was removed",
			`(^|\] )\[s\]` + caseRedisId + `->\[\]\.\.\.` + gone + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
	} {
		if err := closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, mostCount); err != nil {
			self.t.Fatal(err)
		}
	}
}

// Accounts for whoever asked an enclave for a session once the enclave had ended, which nobody answers: a device, or an
// enclave that ran on. Each asks for two at most, its own and the companion of the other side's. Only a room that was
// deleted counts: one that still runs must answer. The test's log has when each was deleted.
func (self *userImportRoomWorld) expectUnanswered(t testing.TB, closing *caseClose, rooms ...*userImportRoom) {
	t.Helper()
	deletedAt := func(room *userImportRoom) time.Time {
		room.room.stateLock.Lock()
		defer room.room.stateLock.Unlock()
		return room.room.deletedAt
	}
	gone, askerCount := []string{}, 0
	for _, room := range rooms {
		endedAt := deletedAt(room)
		room.stateLock.Lock()
		clientId := room.clientId
		room.stateLock.Unlock()
		if endedAt.IsZero() || clientId == (sidecar.Id{}) {
			continue
		}
		t.Logf("%s, whose client was %s, was deleted at %s", room.room.id, clientId, endedAt.UTC().Format("15:04:05.000"))
		gone = append(gone, clientId.String())
		// each person's two devices, and the enclaves that had not ended before it
		askerCount += 2 * (1 + len(self.people))
		for _, other := range self.everyRoom() {
			if otherEndedAt := deletedAt(other); other != room && (otherEndedAt.IsZero() || endedAt.Before(otherEndedAt)) {
				askerCount++
			}
		}
	}
	if len(gone) == 0 {
		return
	}
	// behind the header of a log of the services' where the device runs in their process, as the phone does
	if err := closing.Surprises().Expect("a device asked an enclave that had ended for a session", sidecartest.CaseSurpriseError,
		`(^|\] )\[tls\]`+caseRedisId+` client c=(true|false) (`+strings.Join(gone, "|")+`)`+caseHandshakeUnanswered,
		0, 2*askerCount); err != nil {
		t.Fatal(err)
	}
}

// The last step of a case with a close: the provider made rooms and no others, each once.
func (self *userImportRoomWorld) finishClose(ctx context.Context, t testing.TB, closing *caseClose, rooms ...*userImportRoom) {
	t.Helper()
	made := func(rooms []*userImportRoom) []string {
		names := []string{}
		for _, room := range rooms {
			target := room.at()
			names = append(names, fmt.Sprintf("%s start %d", target.EnclaveId, target.Incarnation))
		}
		return names
	}
	for _, name := range made(rooms) {
		closing.Effects().Did("enclave", name)
	}
	self.expectUnanswered(t, closing, rooms...)
	closing.Effects().Read("enclave", func(context.Context) ([]string, error) { return made(self.everyRoom()), nil })
	self.expectEnrollmentKeys(t)
	if !closing.LeftOut(sidecartest.CaseCheckMoney) {
		closing.leaveOut("the case moves none of the transfer ledger and states no price for its rooms' hours, one that still runs holding "+
			"its interval: every compute account is held to its own lots and charges as the world closes", sidecartest.CaseCheckMoney)
	}
	closing.leaveOut("each launch reads the enclave's admission in the log against the broker's row", sidecartest.CaseCheckRecord)
	closing.finish(ctx, t)
}

// Whether a room made now is this world's own.
func (self *userImportRoomWorld) ownRooms() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.own
}

// The import's side of an enclave's room.
func (self *userImportRoomWorld) roomOf(room *enclaveRoom) *userImportRoom {
	self = self.root()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.rooms[room]
}

// The room target names, or nil.
func (self *userImportRoomWorld) roomAt(target sidecar.EnclaveLifecycleTarget) *userImportRoom {
	// a stopped room's guest has no identity left to find it by
	for _, made := range self.everyRoom() {
		if made.holds(func() bool { return made.target == target }) {
			return made
		}
	}
	room := self.enclaves.rooms.of(target.SidecarId)
	if room == nil {
		return nil
	}
	return self.roomOf(room)
}

// The name of the import the enclave is for.
func (self *userImportRoomWorld) importName(enclaveId sidecar.Id) string {
	self = self.root()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.names[enclaveId]
}

// Shows an approval on the phone and signs verdict there, then brings the decision to the desk. It runs on the owner's
// goroutine too, so it answers its failures.
func (self *userImportRoomWorld) decideOnPhone(ctx context.Context, id sidecar.Id, verdict string, check func(*sdk.SidecarApprovalItem) error) error {
	item, err := self.awaitCard(ctx, func(item *sdk.SidecarApprovalItem) bool { return item.ApprovalId.String() == id.String() })
	if err != nil {
		return err
	}
	if check != nil {
		if err := check(item); err != nil {
			return err
		}
	}
	answer := make(chan error, 1)
	userDecideShown(self.phone.app.GetApprovals(), item, verdict, s12SdkCallback(func(result *sdk.SidecarResult, err error) {
		if err == nil && (result == nil || !result.Ok) {
			err = fmt.Errorf("the phone's decision: %+v", result)
		}
		answer <- err
	}))
	select {
	case err := <-answer:
		if err != nil {
			return err
		}
	case <-ctx.Done():
		return fmt.Errorf("the phone's decision did not complete: %w", ctx.Err())
	}
	if err := flushCaseRecord(ctx, self.phoneRecord); err != nil {
		return err
	}
	return self.desk.gate.Inbox().Poll(ctx)
}

// Waits until the phone lists an approval match takes.
func (self *userImportRoomWorld) awaitCard(ctx context.Context, match func(*sdk.SidecarApprovalItem) bool) (*sdk.SidecarApprovalItem, error) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := flushCaseRecord(ctx, self.desk.record); err != nil {
			return nil, err
		}
		if items := self.phone.app.GetApprovals().GetPending(); items != nil {
			for index := range items.Len() {
				if item := items.Get(index); item.ApprovalId != nil && match(item) {
					return item, nil
				}
			}
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return nil, fmt.Errorf("the phone showed no such approval: %w", ctx.Err())
		}
	}
}

// The desk's half of the enclave provider, whose launches are decided on Dana's phone.
type userImportRoomSource struct {
	*enclaveSponsor
	world *userImportRoomWorld
}

// Has the person's phone decide what an enclave asks, and answers the decision as it was signed.
func (self *userImportRoomSource) Decide(ctx context.Context, canonical []byte) (*bridge.Signed, error) {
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
		return nil, fmt.Errorf("the request did not wait for the phone: %w", err)
	}
	self.world.stateLock.Lock()
	verdict := self.world.getVerdict
	self.world.stateLock.Unlock()
	if verdict == "" {
		verdict = sdk.SidecarDecisionApprove
	}
	if err := self.world.decideOnPhone(ctx, pending.ApprovalId, verdict, self.world.keepCard); err != nil {
		return nil, err
	}
	decision, err := self.record.Approvals().Decision(ctx, pending.ApprovalId)
	if err != nil {
		return nil, err
	}
	if decision == nil {
		return nil, errors.New("the phone's decision did not arrive")
	}
	return decision.Signed, nil
}

var _ sidecar.ProgramImportRoomsForTest = (*userImportRoomWorld)(nil)

// The rooms' image, with the skills and switches it holds.
func (self *userImportRoomWorld) ImportImage() *sidecar.ProgramImportImageForTest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return &sidecar.ProgramImportImageForTest{Root: sidecar.ProgramSha256(self.enclaves.image.PayloadRootSha256),
		Skills: slices.Sorted(maps.Keys(self.imageSkills)), Switches: slices.Clone(self.switches)}
}

// Notes which import the enclave is for, and leases it a room.
func (self *userImportRoomWorld) ReserveImport(ctx context.Context, claim sidecar.ProgramImportClaimForTest) (sidecar.ProgramImportLeaseForTest, error) {
	name := func() string {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.importing
	}()
	root := self.root()
	root.stateLock.Lock()
	defer root.stateLock.Unlock()
	root.names[claim.EnclaveId] = name
	return &userImportRoomLease{world: self, claim: claim}, ctx.Err()
}

// The enclave one import holds, by the claim it was made under.
type userImportRoomLease struct {
	world  *userImportRoomWorld
	claim  sidecar.ProgramImportClaimForTest
	target sidecar.EnclaveLifecycleTarget
}

// The guest of the room that was made for this lease.
func (self *userImportRoomLease) SetupGuest(ctx context.Context, target sidecar.EnclaveLifecycleTarget) (sidecar.ProgramImportEnclave, error) {
	room := self.world.roomAt(target)
	if room == nil || target.EnclaveId != self.claim.EnclaveId {
		return nil, errors.New("no room was made for this import")
	}
	self.target = target
	room.stateLock.Lock()
	room.claim, room.target = self.claim, target
	room.stateLock.Unlock()
	return room.guest(ctx)
}

// Removes the room a failed Get made, as its card's button would.
func (self *userImportRoomLease) Rollback(ctx context.Context) error {
	if self.target == (sidecar.EnclaveLifecycleTarget{}) {
		return ctx.Err()
	}
	lifecycle := self.world.sponsor.lifecycle
	review, err := lifecycle.ReviewChange(ctx, self.target.EnclaveId, true)
	if err != nil {
		return err
	}
	return lifecycle.ConfirmChange(ctx, *review, sidecar.SidecarActConfirmed)
}

// The import as seen from inside its room, once it is up.
func (self *userImportRoomWorld) ImportGuest(ctx context.Context, target sidecar.EnclaveLifecycleTarget, _ sidecar.Id) (sidecar.ProgramImportEnclave, error) {
	room := self.roomAt(target)
	if room == nil {
		return nil, errors.New("the import has no room")
	}
	return room.guest(ctx)
}

// What the enclave's keeper sees of an import's room, with the way out its sponsor holds.
func (self *userImportRoomWorld) ObserveImport(ctx context.Context, target sidecar.EnclaveLifecycleTarget, period string) (*sidecar.ProgramImportObservationForTest, error) {
	room := self.roomAt(target)
	if room == nil {
		return nil, errors.New("the import has no room")
	}
	seen, err := room.observe(target, period)
	if err != nil {
		return nil, err
	}
	// the room's way out applies the mode its sponsor holds, as it opens each connection (openWay); unread, it is unknown
	if egress, err := self.egressOf(ctx, room); err == nil {
		seen.Egress = sidecar.EnclaveEgressMode(egress)
	}
	return seen, ctx.Err()
}

// Hands the payments to the import's room.
func (self *userImportRoomWorld) BindImportPayments(ctx context.Context, binding sidecar.ProgramImportBindingForTest, payments sidecar.ProgramImportPaymentsForTest) error {
	return self.bind(ctx, binding, func(room *userImportRoom) { room.payments = &payments })
}

// Hands the settings to the import's room, and its billing to the remote model.
func (self *userImportRoomWorld) BindImportRuntime(ctx context.Context, binding sidecar.ProgramImportBindingForTest, settings *sidecar.ProgramSettings) error {
	if err := self.bind(ctx, binding, func(room *userImportRoom) { room.runtime = settings }); err != nil {
		return err
	}
	return self.bindRemoteBilling(binding)
}

// Sets something on the room a binding names, and fails where none is.
func (self *userImportRoomWorld) bind(ctx context.Context, binding sidecar.ProgramImportBindingForTest, set func(*userImportRoom)) error {
	for _, room := range self.everyRoom() {
		room.stateLock.Lock()
		bound := room.target.EnclaveId == binding.EnclaveId && room.target.Incarnation == binding.Incarnation
		if bound {
			set(room)
		}
		room.stateLock.Unlock()
		if bound {
			return ctx.Err()
		}
	}
	return errors.New("the binding names no room")
}

// What a case may ask of a room that none here has built.
var errUserImportRoomUnbuilt = errors.New("this world's rooms do not do that")

// No case here has the import make a repository.
func (self *userImportRoomWorld) ImportRepository(context.Context, sidecar.ProgramImportBindingForTest, sidecar.Id) (sidecar.ProgramImportRepositoryForTest, error) {
	return nil, errUserImportRoomUnbuilt
}
