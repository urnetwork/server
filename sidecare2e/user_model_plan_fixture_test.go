//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world MODEL-7 to MODEL-9 share: the two plan companies and the direct provider as stand-ins, each device with its
// own way out to them, and the person who answers a company's page. Everything on URnetwork's side is the product's: the
// enrolled devices, their sign-in, stored logins, renewal, router, exits' checks and record. Only the last hop is the
// fixture's, since the companies here listen on this container alone. Each exit dials them from a loopback address no
// other exit uses, so the address a company sees names the exit.
package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userPlanChatGptModel = "chatgpt-judge-off"
	userPlanGrokModel    = "grok-judge-off"
	userPlanHttpsPort    = 443
)

// One address a model call can leave by.
type userPlanExit struct {
	id      sidecar.Id
	name    string
	country string
	source  netip.Addr

	stateLock sync.Mutex
	away      bool
	conns     map[*userPlanExitConn]bool
	// Whether the exit keeps what passes through it, and what it kept (keepCarried).
	keeps   bool
	carried []*userPlanCarried
}

// One connection an exit carried, with the bytes that passed: all that a relay whose exit it is could see of a call.
type userPlanCarried struct {
	host  string
	local netip.AddrPort

	stateLock sync.Mutex
	sent      []byte
	received  []byte
}

// What passed so far, each way.
func (self *userPlanCarried) bytes() (sent, received []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return bytes.Clone(self.sent), bytes.Clone(self.received)
}

// A connection an exit carries, ended with it.
type userPlanExitConn struct {
	net.Conn
	exit *userPlanExit
	// nil where the exit keeps nothing
	carried *userPlanCarried
}

// See net.Conn.
func (self *userPlanExitConn) Read(buffer []byte) (int, error) {
	n, err := self.Conn.Read(buffer)
	if carried := self.carried; carried != nil {
		carried.stateLock.Lock()
		carried.received = append(carried.received, buffer[:n]...)
		carried.stateLock.Unlock()
	}
	return n, err
}

// See net.Conn.
func (self *userPlanExitConn) Write(data []byte) (int, error) {
	n, err := self.Conn.Write(data)
	if carried := self.carried; carried != nil {
		carried.stateLock.Lock()
		carried.sent = append(carried.sent, data[:n]...)
		carried.stateLock.Unlock()
	}
	return n, err
}

// See net.Conn.
func (self *userPlanExitConn) Close() error {
	self.exit.stateLock.Lock()
	delete(self.exit.conns, self)
	self.exit.stateLock.Unlock()
	return self.Conn.Close()
}

// Takes the exit off the network, with every connection it carries, or brings it back.
func (self *userPlanExit) setAway(away bool) {
	conns := func() []*userPlanExitConn {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.away = away
		conns := []*userPlanExitConn{}
		if away {
			for conn := range self.conns {
				conns = append(conns, conn)
			}
		}
		return conns
	}()
	for _, conn := range conns {
		conn.Close()
	}
}

// Whether the exit is off the network.
func (self *userPlanExit) isAway() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.away
}

// Keeps every byte of each connection the exit carries from now on.
func (self *userPlanExit) keepCarried() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.keeps = true
}

// The connections the exit kept, oldest first.
func (self *userPlanExit) kept() []*userPlanCarried {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.carried)
}

// A connection to host, which listens at target, from the exit's own address.
func (self *userPlanExit) dial(ctx context.Context, host string, target netip.AddrPort) (net.Conn, error) {
	if self.isAway() {
		return nil, sidecar.ErrServiceEgressUnavailable
	}
	dialer := &net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(self.source, 0))}
	raw, err := dialer.DialContext(ctx, "tcp", target.String())
	if err != nil {
		return nil, err
	}
	conn := &userPlanExitConn{Conn: raw, exit: self}
	if !func() bool {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if !self.away {
			self.conns[conn] = true
			if self.keeps {
				local, _ := netip.ParseAddrPort(raw.LocalAddr().String())
				conn.carried = &userPlanCarried{host: host, local: local}
				self.carried = append(self.carried, conn.carried)
			}
		}
		return !self.away
	}() {
		raw.Close()
		return nil, sidecar.ErrServiceEgressUnavailable
	}
	return conn, nil
}

// One device's ways out: its own address, URnetwork's providers and the network's exits by their config selector.
type userPlanLeaf struct {
	hosts  map[string]netip.AddrPort
	device *userPlanExit
	// The network offers these in turn to a call that pins none.
	providers []*userPlanExit
	exits     map[string]*userPlanExit

	stateLock sync.Mutex
	turn      int
	// What the device's own traffic leaves by while its VPN is on, else nil.
	vpn *userPlanExit
}

// Turns the device's VPN on, leaving by exit, or off with nil. Its next connections take the new route, as on a device.
func (self *userPlanLeaf) setVpn(exit *userPlanExit) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.vpn = exit
}

// What the device's own traffic leaves by now.
func (self *userPlanLeaf) direct() *userPlanExit {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return cmp.Or(self.vpn, self.device)
}

// See sidecar.ServiceEgressDialer.
func (self *userPlanLeaf) Session(_ context.Context, args *sidecar.ServiceEgressDialArgs) (sidecar.ServiceEgressDialSession, error) {
	var exit *userPlanExit
	switch args.Egress {
	case sidecar.AclComputeEgressDirect:
		exit = self.direct()
	case sidecar.AclComputeEgressExits:
		exit = func() *userPlanExit {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.exits[args.Exit]
		}()
	case sidecar.AclComputeEgressAuto:
		first := func() int {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.turn++
			return self.turn
		}()
		for i := range self.providers {
			provider := self.providers[(first+i)%len(self.providers)]
			if provider.isAway() || slices.Contains(args.Exclude, provider.id) || (args.ClientId != nil && *args.ClientId != provider.id) ||
				(args.RequiredCountry != "" && !strings.EqualFold(args.RequiredCountry, provider.country)) {
				continue
			}
			exit = provider
			break
		}
		if exit == nil && args.ClientId != nil {
			return nil, sidecar.ErrServiceEgressExitGone
		}
	}
	if exit == nil || exit.isAway() {
		return nil, sidecar.ErrServiceEgressUnavailable
	}
	return &userPlanWindow{leaf: self, exit: exit, auto: args.Egress == sidecar.AclComputeEgressAuto}, nil
}

// One window onto an exit.
type userPlanWindow struct {
	leaf *userPlanLeaf
	exit *userPlanExit
	auto bool
}

// See sidecar.ServiceEgressDialSession.
func (self *userPlanWindow) Exit() (sidecar.Id, string) {
	if !self.auto {
		return sidecar.Id{}, ""
	}
	return self.exit.id, self.exit.country
}

// A documentation address for each host the fixture serves, and for no other name.
func (self *userPlanWindow) Resolve(_ context.Context, host string) ([]netip.Addr, error) {
	if _, served := self.leaf.hosts[host]; !served || self.exit.isAway() {
		return nil, sidecar.ErrServiceEgressUnavailable
	}
	return []netip.Addr{netip.AddrFrom4([4]byte{192, 0, 2, 45})}, nil
}

// See sidecar.ServiceEgressDialSession.
func (self *userPlanWindow) DialPinned(ctx context.Context, host string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	want, err := self.Resolve(ctx, host)
	if err != nil || port != userPlanHttpsPort || !slices.Equal(addrs, want) {
		return nil, sidecar.ErrServiceEgressUnavailable
	}
	return self.exit.dial(ctx, host, self.leaf.hosts[host])
}

// See sidecar.ServiceEgressDialSession.
func (self *userPlanWindow) Close() error { return nil }

// The companies, the provider and what every device needs to reach them.
type userPlanWorld struct {
	*directComputeWorld
	companies *userReviewCompanies
	hosts     map[string]netip.AddrPort
	providers []*userPlanExit
	devices   []*userPlanDevice
	exits     int
	store     userPlanStore
	// The folder each app the SDK opened keeps its store and its record in (watchApp).
	appFolders []string
	// What answers a TEE model's call past the router. Nil leaves the devices none.
	teePath sidecar.InferRemotePath
	// Which local model each device class has as its own. Nil keeps the product's.
	localDefaults []*sidecar.InferLocalDefault
	// What a case changes in a device before it enrolls, by the device's name. Nil changes nothing.
	adjust func(name string, settings *sidecar.SidecarSettings)
	// What a case changes in a device's router before it is installed. Nil changes nothing.
	route func(args *sidecar.EnrolledDirectInferTestArgs)
	// The case's shared close, which keeps what each device's terminal and chats show and plants what is said in the
	// chats. Nil for a case that makes none, or that tells its close itself.
	closing *userModelClose
}

// Where the people of a case keep their content, which a case takes away once.
type userPlanStore interface {
	stop(t testing.TB)
	start(t testing.TB, ctx context.Context)
	// What a device's read answers while it is away.
	requireAway(t testing.TB, err error)
	// Whether a device reads its own content all the same, from a store of its own.
	readsOn() bool
	// The time a device's one read has for its answer, whether the store is there, gone or just back.
	answerLimit() time.Duration
}

// The hosted store: api's evs block.
type userPlanHostedStore struct{ world *World }

// See userPlanStore.
func (self *userPlanHostedStore) stop(t testing.TB) {
	t.Helper()
	if self.world.Block(WorldBlockEvs).RunCount() != 1 {
		t.Fatal("storage was away before this case's own outage")
	}
	if err := self.world.Stop(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
}

// See userPlanStore.
func (self *userPlanHostedStore) start(t testing.TB, ctx context.Context) {
	t.Helper()
	if err := self.world.Start(WorldBlockEvs); err != nil {
		t.Fatal(err)
	}
	if self.world.Block(WorldBlockEvs).RunCount() != 2 {
		t.Fatal("storage did not come back once")
	}
}

// See userPlanStore.
func (self *userPlanHostedStore) readsOn() bool {
	return false
}

// See userPlanStore. evs answers for itself that its storage is away.
func (self *userPlanHostedStore) answerLimit() time.Duration {
	return 20 * time.Second
}

// See userPlanStore.
func (self *userPlanHostedStore) requireAway(t testing.TB, err error) {
	t.Helper()
	if refusal, ok := sidecar.EvsErrorOf(err); !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("a read with storage away: %v", err)
	}
}

// Signs both plans on and finds where each stand-in listens.
func newUserPlanWorld(t testing.TB, ctx context.Context, world *directComputeWorld) *userPlanWorld {
	t.Helper()
	companies := newUserReviewCompanies(t, world)
	companies.install(t, world, false)
	self := openUserPlanWorld(t, ctx, world, companies)
	// The models a host recommends are real ones, which no container runs: the scripted one stands in for them.
	self.localDefaults = []*sidecar.InferLocalDefault{
		{Name: userPolicyLocal, DeviceClasses: []sidecar.InferDeviceClass{sidecar.InferDeviceClassDesktop}},
	}
	return self
}

// The world of companies that the world's signed policy already names.
func openUserPlanWorld(t testing.TB, ctx context.Context, world *directComputeWorld, companies *userReviewCompanies) *userPlanWorld {
	t.Helper()
	self := &userPlanWorld{directComputeWorld: world, companies: companies, hosts: map[string]netip.AddrPort{}, store: &userPlanHostedStore{world: world.World}}
	listener := func(host string, dial func(context.Context, string, string) (net.Conn, error)) {
		t.Helper()
		conn, err := dial(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(userPlanHttpsPort)))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if self.hosts[host], err = netip.ParseAddrPort(conn.RemoteAddr().String()); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{sidecar.PlanIdChatGpt, sidecar.PlanIdGrok} {
		listener("auth."+id+".plan.example", companies.browser.DialContext)
		listener("api."+id+".plan.example", companies.browser.DialContext)
	}
	listener(world.provider.Host(), world.provider.DialContext)
	for _, seller := range world.sellers {
		listener(seller.provider.Host(), seller.provider.DialContext)
	}
	for _, country := range []string{"us", "ca", "ca", "us"} {
		self.providers = append(self.providers, self.newExit(country+"-provider", country))
	}
	t.Cleanup(func() {
		if t.Failed() {
			self.logCompanies(t)
		}
	})
	return self
}

// What each company was asked and which credentials it took, for a failure. It names a token's login and turn, never the
// token.
func (self *userPlanWorld) logCompanies(t testing.TB) {
	t.Helper()
	const clock = "15:04:05.000"
	for _, api := range []*computetest.FakePlanApi{self.companies.chat, self.companies.grok} {
		for _, request := range api.Requests() {
			t.Logf("%s %s %s%s from %s", request.At.Format(clock), request.Method, request.Host, request.Path, request.Peer.Addr())
		}
	}
	for _, issuer := range []*computetest.FakePlanIssuer{self.companies.browser, self.companies.code} {
		for _, shown := range issuer.Oauth().Presentations() {
			t.Logf("%s %s took the %s of login %s, turn %d: %t %s", shown.At.Format(clock), shown.Endpoint, shown.Kind, shown.GrantId, shown.Generation, shown.Accepted, shown.Error)
		}
	}
}

// An exit with a source address of its own.
func (self *userPlanWorld) newExit(name, country string) *userPlanExit {
	self.exits++
	return &userPlanExit{id: sidecar.NewId(), name: name, country: country, conns: map[*userPlanExitConn]bool{},
		source: netip.AddrFrom4([4]byte{127, 0, 71, byte(self.exits)})}
}

// A device asks for its copy of a provider key or a connection at one sync, and a device that holds it answers at one of
// its own: five minutes apart by default, seconds here. A plan's login is copied to none.
func (self *userPlanWorld) configure(name string, settings *sidecar.SidecarSettings) {
	self.configureDirectDevice(name, settings)
	settings.Oauth.Seal.SyncInterval = 2 * time.Second
	// A list read before a device is online is read again within a case's waits, not a minute later.
	settings.Infer.RemoteCatalogFailureRetryInterval = time.Second
	if self.localDefaults != nil {
		settings.Infer.LocalDefaults = self.localDefaults
	}
	if self.adjust != nil {
		self.adjust(name, settings)
	}
}

// One enrolled device with its own address and its own verified policy.
type userPlanDevice struct {
	// nil where the device is an app the SDK opened
	T3Device *sidecart3.T3Device
	Name     string
	core     *sidecar.Sidecar
	world    *userPlanWorld
	infer    *sidecar.EnrolledDirectInferTest
	policy   *computetest.FakePolicyDevice
	leaf     *userPlanLeaf
	// the device's app while it is open: see app
	opened *sdk.Sidecar
}

// The device's core.
func (self *userPlanDevice) Sidecar() *sidecar.Sidecar {
	return self.core
}

// A device of the fixture's network, ready to call.
func (self *userPlanWorld) install(t testing.TB, ctx context.Context, device *sidecart3.T3Device, local sidecar.InferLocalEngine) *userPlanDevice {
	t.Helper()
	self.awaitCaller(ctx, device)
	installed := self.installCore(t, ctx, device.Name, device.Sidecar(), local)
	installed.T3Device = device
	return installed
}

// Installs the product's router, plan path and exits on core. Its last hop, and that hop's roots, are the fixture's.
func (self *userPlanWorld) installCore(t testing.TB, ctx context.Context, name string, core *sidecar.Sidecar, local sidecar.InferLocalEngine) *userPlanDevice {
	t.Helper()
	policy, err := self.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: self.policy, Sources: []sidecar.ComputePolicySource{self.tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	roots := self.provider.RootCAs()
	if 0 < len(self.sellers) {
		providers := []*computetest.FakeInferenceProvider{self.provider}
		for _, seller := range self.sellers {
			providers = append(providers, seller.provider)
		}
		roots = computetest.FakeProviderRoots(providers...)
	}
	args := &sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.apiClient(),
		ProviderRoots: roots, Marks: directFixtureMarks{device: core}, TeePath: self.teePath,
		// as a device's own daemon does, or every paid call's hold would stay open
		SettleAtBroker: true,
	}
	if self.route != nil {
		self.route(args)
	}
	infer, err := sidecar.NewEnrolledDirectInferForTest(args)
	if err != nil {
		t.Fatal(err)
	}
	if err := infer.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	leaf := &userPlanLeaf{hosts: self.hosts, device: self.newExit(name, ""), providers: self.providers, exits: map[string]*userPlanExit{}}
	if err := core.InstallServiceEgressDialerForTest(leaf, self.companies.browser.RootCAs()); err != nil {
		t.Fatal(err)
	}
	if local != nil {
		if err := core.SetInferLocalEngine(local); err != nil {
			t.Fatal(err)
		}
	}
	// A device signs an agent's calls into the person's record once it has read its own stream there, which its record's
	// loop does on a running ur. A call from before that is a gap. A device new to the network waits there for the keys
	// another of its devices wraps to it.
	record, err := core.Record()
	if err != nil {
		t.Fatalf("%s's own stream in the record: %v", name, err)
	}
	awaitPassiveVaultT3(t, ctx, name+"'s own stream in the record", func(ctx context.Context) (bool, error) {
		err := record.PrepareDirectWrites(ctx)
		if errors.Is(err, sidecar.ErrGkmUnavailable) || errors.Is(err, sidecar.ErrGkmKeyMissing) {
			return false, nil
		}
		return err == nil, err
	})
	installed := &userPlanDevice{Name: name, core: core, world: self, infer: infer, policy: policy, leaf: leaf}
	self.devices = append(self.devices, installed)
	return installed
}

// A person with their devices and vault.
type userPlanPerson struct {
	member *WorldTeamMember
	// Their own network, for a person alone on one.
	network *WorldNetwork
	vault   sidecar.Id
	devices []*userPlanDevice
}

// A team with its Owner, whose people enroll their own devices.
func (self *userPlanWorld) newTeam(t testing.TB, ctx context.Context, name string) *WorldTeam {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = name, 1, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = self.configure
	team, err := self.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	self.ledger.allowNetwork(sidecar.Id(team.NetworkId))
	return team
}

// Invites and admits a member with count devices, whose vault every device reads.
func (self *userPlanWorld) enroll(t testing.TB, ctx context.Context, team *WorldTeam, name string, count int, local sidecar.InferLocalEngine) *userPlanPerson {
	t.Helper()
	person, err := self.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return self.join(t, ctx, team, person, name, count, local)
}

// Invites person and admits them as a new membership with count new devices, called name. A person whose earlier
// membership ended joins again as anyone does.
func (self *userPlanWorld) join(t testing.TB, ctx context.Context, team *WorldTeam, person *WorldPerson, name string, count int, local sidecar.InferLocalEngine) *userPlanPerson {
	t.Helper()
	owner := team.Owner.Devices()[0]
	invite, err := team.Invite(ctx, team.Owner, owner, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, owner, member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Name: name, Count: count, Root: member.Root, MemberId: member.MemberId, Settings: self.configure})
	if err != nil {
		t.Fatal(err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatal(err)
	}
	return self.settle(t, ctx, &userPlanPerson{member: member}, devices, local)
}

// A person alone on their own network, with count devices.
func (self *userPlanWorld) enrollAlone(t testing.TB, ctx context.Context, name string, count int, local sidecar.InferLocalEngine) *userPlanPerson {
	t.Helper()
	account, err := self.T3().AddNetwork(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.VerifyNetwork(ctx, &WorldNetwork{T3Network: account}, true, nil); err != nil {
		t.Fatal(err)
	}
	network, err := self.addNetworkDevices(ctx, account, count, self.configure)
	if err != nil {
		t.Fatal(err)
	}
	self.ledger.allowNetwork(network.Owner().Sidecar().Identity().NetworkId)
	return self.settle(t, ctx, &userPlanPerson{network: network}, network.Clients, local)
}

// Opens the person's vault and record on each of their devices.
func (self *userPlanWorld) settle(t testing.TB, ctx context.Context, person *userPlanPerson, devices []*sidecart3.T3Device, local sidecar.InferLocalEngine) *userPlanPerson {
	t.Helper()
	self.awaitApiProjection(ctx, devices[len(devices)-1])
	for i, device := range devices {
		evs, err := device.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &device.MemberId, Confirmed: true})
			if err != nil {
				t.Fatal(err)
			}
			person.vault = vault.RepoId()
		}
		if _, err := worldKeysAwaitGeneration(ctx, device, person.vault, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		record, err := device.Sidecar().Record()
		if err == nil {
			err = record.BindMemberReplica(device.Follower().Client(), evs)
		}
		if err != nil {
			t.Fatal(err)
		}
		person.devices = append(person.devices, self.install(t, ctx, device, local))
	}
	return person
}

// What a person's screens and terminal reach on one device.
func userPlanMethods(ctx context.Context) []*sidecar.DaemonMethod {
	compute := &sidecar.DaemonComputeBackends{
		// ur's own daemon asks this before it shows a person's plans beside the network's spend: no harness reads them.
		Personal: func(ctx context.Context, call *sidecar.DaemonCall) bool {
			return call.Sidecar != nil && 0 < call.Hello.PeerPid && !call.Sidecar.HarnessAncestor(ctx, int(call.Hello.PeerPid))
		},
	}
	return slices.Concat(sidecar.DaemonPlanMethods(), sidecar.DaemonComputeDisclosureMethods(nil), sidecar.DaemonComputeMethods(compute))
}

// The device's terminal: the released ur over its own daemon.
func (self *userPlanDevice) terminal(t testing.TB, ctx context.Context, executable string) *userGatewayCli {
	t.Helper()
	return self.world.heard(self.Name, newUserModelPolicyCli(t, ctx, executable, self.Sidecar(), userPlanMethods(ctx)...))
}

// Has the case's close, if it makes one here, keep what terminal shows from here on as device's.
func (self *userPlanWorld) heard(device string, terminal *userGatewayCli) *userGatewayCli {
	if self.closing != nil {
		terminal.printed = func(typed, output string) { self.closing.ran(device, typed, []byte(output)) }
	}
	return terminal
}

// The device's app: the SDK over its own daemon. The first call opens it, for as long as t runs, and the next ones answer
// the same: one daemon hosts a device, and a second one is refused (Daemon.AddSidecar).
func (self *userPlanDevice) app(t testing.TB, ctx context.Context) *sdk.Sidecar {
	t.Helper()
	if self.opened != nil {
		return self.opened
	}
	// The daemon knows its network, so it can tell the person's own act from a harness's.
	hosted := func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: self.Sidecar().Identity().NetworkId, Sidecar: self.Sidecar()}}
	}
	app := net6SdkApp(t, ctx, self.Sidecar(), slices.Concat(userPlanMethods(ctx),
		sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx}), sidecar.HarnessDaemonMethods(hosted)))
	if self.world.closing != nil {
		hearCaseApp(t, app)
	}
	self.opened = app
	t.Cleanup(func() { self.opened = nil })
	return app
}

// Signs a policy whose plans change made different and has every device verify it, as a publish does.
func (self *userPlanWorld) publishPlans(t testing.TB, ctx context.Context, change func(line map[string]any)) {
	t.Helper()
	self.publishPolicy(t, ctx, func(policy *sidecar.ComputePolicy) {
		lines := []map[string]any{}
		if err := json.Unmarshal(policy.Plans, &lines); err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			change(line)
		}
		raw, err := json.Marshal(lines)
		if err != nil {
			t.Fatal(err)
		}
		policy.Plans = raw
	})
}

// Signs the next version of the policy, as change leaves it, and has every device verify it.
func (self *userPlanWorld) publishPolicy(t testing.TB, ctx context.Context, change func(policy *sidecar.ComputePolicy)) {
	t.Helper()
	policy := *self.policy.Policy
	policy.Version++
	change(&policy)
	signed, err := self.fakePolicy.Sign(&policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.policy = signed
	self.tickets.Publish(signed)
	for _, device := range self.devices {
		if err := device.policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// Runs act with the companies' clocks past the life of every access token they issued, then sets them right again.
func (self *userPlanWorld) lapsed(act func()) {
	const life = 7 * time.Hour
	self.clock.Advance(life)
	defer self.clock.Advance(-life)
	act()
}

// The person in front of an app's sign-in sheet.
type userPlanHost struct {
	open func(page *sidecar.PlanPresentation) (string, error)
}

// See sdk.SidecarConnectHost.
func (self *userPlanHost) Open(requestJson string) (string, error) {
	page := &sidecar.PlanPresentation{}
	if err := json.Unmarshal([]byte(requestJson), page); err != nil {
		return "", err
	}
	return self.open(page)
}

// See sdk.SidecarConnectHost.
func (self *userPlanHost) Authorize(string) (string, error) {
	return "", errors.New("no Android account sheet belongs to a plan")
}

// Answers ChatGPT's page as person at the browser, which hands its answer to the waiting device's own loopback address.
func (self *userPlanWorld) approveBrowser(ctx context.Context, page, person string) error {
	redirect, err := self.companies.browser.SignIn(ctx, page, &computetest.FakeOauthConsent{User: person})
	if err != nil {
		return err
	}
	_, err = self.companies.browser.Oauth().Deliver(ctx, redirect)
	return err
}

// Types code on xAI's page as person and answers it.
func (self *userPlanWorld) answerCode(ctx context.Context, page, code, person, decision string) error {
	client := self.companies.code.HttpClient()
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, page, strings.NewReader(url.Values{
		"user_code": {code}, "person": {person}, "decision": {decision}}.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the page answered %d", response.StatusCode)
	}
	return nil
}

// One thing a person does at the terminal once its prompt shows.
type userPlanStep struct {
	prompt string
	// What the person does first, given everything printed since the last step.
	act func(shown string)
	// What they type. Empty for a step that types nothing.
	answer string
}

// Runs ur at a terminal and takes each step in turn. The transcript is what the person saw.
func (self *userGatewayCli) planConverse(t testing.TB, ctx context.Context, steps []userPlanStep, args ...string) (string, error) {
	t.Helper()
	cmd := self.command(ctx, self.executable, args...)
	terminal, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("open a terminal for ur %v: %v", args, err)
	}
	defer terminal.Close()
	defer func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	var transcript bytes.Buffer
	taken, from := 0, 0
	buffer := make([]byte, 4096)
	for {
		n, readErr := terminal.Read(buffer)
		transcript.Write(bytes.ReplaceAll(buffer[:n], []byte("\r"), nil))
		for taken < len(steps) {
			step := steps[taken]
			at := strings.Index(transcript.String()[from:], step.prompt)
			if at < 0 {
				break
			}
			shown := transcript.String()[from : from+at+len(step.prompt)]
			from += at + len(step.prompt)
			taken++
			if step.act != nil {
				step.act(shown)
			}
			if step.answer != "" {
				if _, err := io.WriteString(terminal, step.answer+"\n"); err != nil {
					t.Fatalf("answer ur %v: %v", args, err)
				}
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				t.Fatalf("read ur %v: %v", args, readErr)
			}
			break
		}
	}
	err = cmd.Wait()
	casePrinted(cmd, transcript.String())
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("wait for ur %v: %v", args, err)
	}
	if taken != len(steps) {
		t.Fatalf("ur %v ended (%v) before %q:\n%s", args, err, steps[taken].prompt, transcript.String())
	}
	self.shows(args, transcript.String())
	return transcript.String(), err
}

// Runs ur with no terminal and answers what it printed.
func (self *userGatewayCli) planRun(t testing.TB, ctx context.Context, args ...string) string {
	t.Helper()
	output, err := runUserCliWithoutTty(self.command(ctx, self.executable, args...))
	if err != nil {
		t.Fatalf("ur %v: %v\n%s", args, err, output)
	}
	self.shows(args, string(output))
	return string(output)
}

var (
	userPlanPagePattern = regexp.MustCompile(`Sign in at (https://\S+)`)
	userPlanCodePattern = regexp.MustCompile(`Enter code (\S+)`)
)

// Reads one printed value.
func userPlanShown(t testing.TB, pattern *regexp.Regexp, shown string) string {
	t.Helper()
	match := pattern.FindStringSubmatch(shown)
	if match == nil {
		t.Fatalf("the terminal did not print %s:\n%s", pattern, shown)
	}
	return match[1]
}

// A person's plans as a failure prints them.
func userPlanText(views []*sidecar.PlanView) string {
	encoded, err := json.Marshal(views)
	if err != nil {
		return err.Error()
	}
	return string(encoded)
}

// The person's logins as ur plan ls lists them.
func (self *userGatewayCli) planList(t testing.TB, ctx context.Context) []*sidecar.PlanView {
	t.Helper()
	views := []*sidecar.PlanView{}
	output := self.planRun(t, ctx, "plan", "ls", "--json")
	if err := json.Unmarshal([]byte(output), &views); err != nil {
		t.Fatalf("ur plan ls: %v\n%s", err, output)
	}
	return userPlanLogins(views)
}

// The person's logins as their app lists them.
func userPlanViews(t testing.TB, app *sdk.Sidecar) []*sidecar.PlanView {
	t.Helper()
	raw, err := app.Plans().List()
	if err != nil {
		t.Fatal(err)
	}
	views := []*sidecar.PlanView{}
	if err := json.Unmarshal([]byte(raw), &views); err != nil {
		t.Fatal(err)
	}
	return userPlanLogins(views)
}

// Waits until each device holds a login of its own of planId in state.
func awaitUserPlan(t testing.TB, ctx context.Context, planId string, state sidecar.ConnectionState, devices ...*userPlanDevice) {
	t.Helper()
	for _, device := range devices {
		last := "no login"
		userRecoveryWait(ctx, t, device.Name+"'s "+string(state)+" "+planId+" login", func() (bool, error) {
			views, err := device.Sidecar().PlanViews(ctx)
			if err != nil {
				return false, err
			}
			for _, view := range views {
				if view.Id == planId {
					last = string(view.State)
					if view.State == state {
						return true, nil
					}
				}
			}
			return false, errors.New(last)
		})
	}
}

// A person's question on a device's router, as an app's chat sends it.
func (self *userPlanDevice) ask(ctx context.Context, model, text string) (string, error) {
	router, err := self.Sidecar().InferRouter()
	if err != nil {
		return "", err
	}
	// a plan answers a call only once it says whose work it is
	events, err := router.Infer(ctx, sidecar.InferPersonsOwnForTest(&sidecar.InferRequest{Model: model, Messages: []*sidecar.InferMessage{{
		Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: text}},
	}}}))
	if err != nil {
		return "", err
	}
	var answer strings.Builder
	for event := range events {
		switch event.Kind {
		case sidecar.InferEventText:
			answer.WriteString(event.Text)
		case sidecar.InferEventError:
			return answer.String(), event.Error
		}
	}
	return answer.String(), nil
}

// The model calls in the person's record, oldest first, as another of their devices reads them.
func (self *userPlanDevice) modelCalls(t testing.TB, ctx context.Context, vault sidecar.Id) []*protocol.ModelCallBody {
	t.Helper()
	record, err := self.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	reader := record.Reader()
	if err := reader.Sync(ctx, vault); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.FetchBodies(ctx, vault, nil); err != nil {
		t.Fatal(err)
	}
	// a reader has each device's stream in order, and the streams as they came
	entries, _ := reader.EntriesOfKinds(vault, 0, sidecar.RecordKindModelCall)
	slices.SortStableFunc(entries, func(a, b *sidecar.RecordReadEntry) int {
		return cmp.Compare(a.Header.Header.GetTimeMillis(), b.Header.Header.GetTimeMillis())
	})
	calls := []*protocol.ModelCallBody{}
	for _, entry := range entries {
		body := &protocol.ModelCallBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, body)
	}
	return calls
}

// For a failure: which entries self has read, by writer and kind, and what the writers' logs say of a gap. It names no
// content.
func (self *userPlanDevice) recorded(vault sidecar.Id, writers ...*userPlanDevice) string {
	record, err := self.Sidecar().Record()
	if err != nil {
		return err.Error()
	}
	names := map[string]string{}
	var gaps strings.Builder
	for _, writer := range writers {
		names[string(writer.Sidecar().Identity().SidecarId.Bytes())] = writer.Name
		for _, line := range self.world.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, userPlanLogSource(writer.Name)) {
			if bytes.Contains(line, []byte("did not record")) || bytes.Contains(line, []byte("[record]")) {
				fmt.Fprintf(&gaps, "\n%s: %s", writer.Name, line)
			}
		}
	}
	counts := map[string]int{}
	for _, entry := range record.Reader().Entries(vault) {
		if entry.Header == nil || entry.Header.Header == nil {
			counts["an entry with no header"]++
			continue
		}
		writer := string(entry.Header.Header.GetWriterSidecarId())
		counts[fmt.Sprintf("%s's %s (%s)", cmp.Or(names[writer], "another device"), entry.Kind(), entry.State)]++
	}
	return fmt.Sprintf("It read %v; the logs say:%s", counts, gaps.String())
}

// The Responses requests a company took, with no other operation among them.
func userPlanCalls(t testing.TB, api *computetest.FakePlanApi) []computetest.FakePlanRequest {
	t.Helper()
	calls := []computetest.FakePlanRequest{}
	for _, request := range api.Requests() {
		if request.Method == http.MethodGet && request.Path == "/v1/models" {
			continue
		}
		if request.Method != http.MethodPost || request.Path != "/v1/responses" || request.BodyTruncated {
			t.Fatalf("an unexpected request at the company: %s %s", request.Method, request.Path)
		}
		calls = append(calls, request)
	}
	return calls
}

// The functions a Responses request declares. ChatGPT's plan takes them inside one namespace of the Harness's, Grok's as
// they are.
func userPlanTools(body []byte) ([]*sidecar.InferTool, error) {
	type function struct {
		Type       string          `json:"type"`
		Name       string          `json:"name"`
		Parameters json.RawMessage `json:"parameters"`
	}
	sent := struct {
		Tools []struct {
			function
			Tools []function `json:"tools"`
		} `json:"tools"`
	}{}
	if err := json.Unmarshal(body, &sent); err != nil {
		return nil, err
	}
	tools := []*sidecar.InferTool{}
	for _, tool := range sent.Tools {
		functions := tool.Tools
		if tool.Type != "namespace" {
			functions = []function{tool.function}
		}
		for _, each := range functions {
			tools = append(tools, &sidecar.InferTool{Name: each.Name, Schema: each.Parameters})
		}
	}
	return tools, nil
}

// Every credential either company issued or was shown.
func (self *userPlanWorld) tokens() [][]byte {
	seen := map[string]bool{}
	tokens := [][]byte{}
	for _, issuer := range []*computetest.FakePlanIssuer{self.companies.browser, self.companies.code} {
		held := []string{}
		for _, presented := range issuer.Oauth().Presentations() {
			held = append(held, presented.Token)
		}
		for _, grant := range issuer.Oauth().Grants() {
			held = append(held, grant.RefreshToken)
		}
		for _, token := range held {
			if token != "" && !seen[token] {
				seen[token] = true
				tokens = append(tokens, []byte(token))
			}
		}
	}
	return tokens
}

// No credential of either company is where checkSecrets looks, nor in extras.
func (self *userPlanWorld) checkTokens(t testing.TB, extras ...map[string][]byte) {
	t.Helper()
	tokens := self.tokens()
	if len(tokens) < 2 {
		t.Fatalf("the scan has %d credentials to look for", len(tokens))
	}
	self.checkSecrets(t, tokens, extras...)
}

// None of tokens, and no key or secret the world knows, is where it may not be: a store, a block's log, a device's log,
// an app's folder or extras.
func (self *userPlanWorld) checkSecrets(t testing.TB, tokens [][]byte, extras ...map[string][]byte) {
	t.Helper()
	stores, err := sidecart3.CaptureStores(self.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	capture := self.T3().Net().Capture()
	// a listener's lease key, which the service keeps in the lease itself (DESIGN D-SOCK-23) and nowhere else: a NAS
	// that serves its network's store registers listeners
	if err := capture.ExpectCredential("socket_ticket_lease_key", sidecartest.PrivacyClassRedis, "redis {sg_"); err != nil {
		t.Fatal(err)
	}
	for _, token := range tokens {
		capture.AddSecret("plan token", token)
		self.serviceLog.AddSecret("plan token", token)
	}
	for _, device := range self.devices {
		if len(capture.Bodies(sidecartest.PrivacyClassLog, userPlanLogSource(device.Name))) == 0 {
			t.Fatalf("the scan has no line of %s's log", device.Name)
		}
	}
	for _, folder := range self.appFolders {
		capture.AddDirectory(sidecartest.PrivacyClassStore, folder)
	}
	// what the case read itself is scanned beside the capture and never added to it: a shared close reads the capture
	// again, and a person's own record is no server's
	read := []*sidecartest.PrivacyItem{}
	for _, extra := range extras {
		for name, body := range extra {
			read = append(read, &sidecartest.PrivacyItem{Class: sidecartest.PrivacyClassLog, Name: name, Body: body})
		}
	}
	for _, findings := range [][]*sidecartest.PrivacyFinding{capture.Scan(), capture.FindIn(read), self.serviceLog.Scan()} {
		for _, finding := range findings {
			// a run's cache salt heads the system text its requests carry, which the person's own record keeps
			// (DESIGN-COMPUTE 6.6)
			salt := finding.Needle == "cache_salt" && finding.Form == "hex" &&
				(finding.Source == userPlanContextSource || strings.HasPrefix(finding.Source, userPlanRecordSource))
			// the public half of a key a locked device seals new records to
			spool := finding.Needle == "spool_public_key" && finding.Class == sidecartest.PrivacyClassStore && strings.Contains(finding.Source, "/ingest/spool-epoch/")
			// the author's copy of what their device deposited in the team record, which opens the deposited entry with its
			// salt and body for them alone (RECORD.md 4.2 and 6.4's CopyBody), as the case read it from the person's vault
			copied := finding.Needle == "record_entry_salt" && finding.Form == "raw" && finding.Class == sidecartest.PrivacyClassLog &&
				finding.Source == fmt.Sprintf("%s%d", userPlanRecordSource, sidecar.RecordKindCopy)
			// the words of the case's own chats, planted for its close: the person's own record keeps them, and the
			// company that answers is sent them
			said := (finding.Needle == userModelAsked || finding.Needle == userModelTold) && finding.Class == sidecartest.PrivacyClassLog &&
				(finding.Source == userPlanContextSource || strings.HasPrefix(finding.Source, userPlanRecordSource))
			if !salt && !spool && !copied && !said && !userRecordApprovalMxFleetKey(finding) {
				t.Errorf("a plan credential or secret is where it may not be: %s", finding)
			}
		}
	}
	// People whose devices are apps here keep their content on those devices, so the hosted store has none of it.
	if objects, keys, rows := stores.Counts(); (objects == 0) != (len(self.appFolders) != 0) || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the scan read %d objects, %d Redis keys and %d rows: %v", objects, keys, rows, stores.Errors())
	}
}

// Nothing a company received names the person's network, its members or its devices.
func (self *userPlanWorld) checkUnnamed(t testing.TB) {
	t.Helper()
	names := map[string][]byte{}
	for _, device := range self.devices {
		identity := device.Sidecar().Identity()
		if identity == nil {
			continue
		}
		names[device.Name] = []byte(device.Name)
		ids := map[string]sidecar.Id{"device": identity.SidecarId, "network": identity.NetworkId}
		if device.T3Device != nil {
			ids["member"] = device.T3Device.MemberId
		}
		for kind, id := range ids {
			if id == (sidecar.Id{}) {
				continue
			}
			names[device.Name+"'s "+kind+" id"] = []byte(id.String())
			names[device.Name+"'s "+kind+" id in hex"] = []byte(hex.EncodeToString(id.Bytes()))
			names[device.Name+"'s "+kind+" id in base64"] = []byte(base64.RawURLEncoding.EncodeToString(id.Bytes()))
		}
	}
	requests := slices.Concat(self.companies.browser.Requests(), self.companies.code.Requests(), self.companies.chat.Requests(), self.companies.grok.Requests())
	if len(requests) == 0 {
		t.Fatal("no company was asked anything")
	}
	for _, request := range requests {
		var sent bytes.Buffer
		fmt.Fprintf(&sent, "%s %s?%s\n", request.Method, request.Path, request.RawQuery)
		request.Header.Write(&sent)
		sent.Write(request.Body)
		for name, value := range names {
			if bytes.Contains(bytes.ToLower(sent.Bytes()), bytes.ToLower(value)) {
				t.Errorf("%s %s%s told the company %s", request.Method, request.Host, request.Path, name)
			}
		}
	}
}

// A scheduled run of one of these cases: its variant, seed and, under chaos, the storage outage its seed places.
type userPlanQualification struct {
	name        string
	variant     string
	seed        string
	chaos       bool
	checkpoint  int
	checkpoints int
	faults      int
	completed   bool
}

// Reads the runner's settings, and answers nil for a plain test run.
func readUserPlanQualification(t *testing.T, name string, checkpoints int, variants ...string) *userPlanQualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || !slices.Contains(variants, variant) || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatalf("%s runs on the stack as one of %v, with an explicit chaos mode and a canonical decimal seed", name, variants)
	}
	run := &userPlanQualification{name: name, variant: variant, seed: seedText, chaos: chaos == "1", checkpoints: checkpoints, checkpoint: int(seed % uint64(checkpoints))}
	t.Cleanup(func() { run.report(t) })
	return run
}

// Takes storage away at the checkpoint this seed names and brings it back: device reads its person's logins before,
// meets the outage as its store has it, and reads the same ones after.
func (self *userPlanQualification) at(t testing.TB, ctx context.Context, world *userPlanWorld, checkpoint int, device *userPlanDevice) {
	t.Helper()
	if self == nil || !self.chaos || self.checkpoint != checkpoint {
		return
	}
	if self.faults != 0 {
		t.Fatal("this case already took storage away")
	}
	evs, vault := device.Sidecar().EvsClient(), self.vault(t, device)
	before, err := device.Sidecar().PlanViews(ctx)
	if err != nil {
		t.Fatal(err)
	}
	world.store.stop(t)
	var body bytes.Buffer
	// a read that does not ask otherwise waits for a holder that is away, for as long as its context stands (§11.11)
	_, err = evs.Repo(vault).ReadHead(ctx, &sidecar.EvsReadArgs{Path: sidecar.MemberHarnessConfigPath, Fresh: true, NoWait: true, MaxByteCount: 1024 * 1024}, &body)
	if readsOn := world.store.readsOn(); (err == nil) != readsOn || (body.Len() != 0) != readsOn {
		t.Fatalf("a read answered %d bytes with storage away: %v", body.Len(), err)
	}
	if err != nil {
		world.store.requireAway(t, err)
	}
	world.store.start(t, ctx)
	userRecoveryWait(ctx, t, "the same logins after the outage", func() (bool, error) {
		after, err := device.Sidecar().PlanViews(ctx)
		if err != nil {
			return false, err
		}
		same := slices.EqualFunc(before, after, func(a, b *sidecar.PlanView) bool {
			return a.Id == b.Id && a.Account == b.Account && a.State == b.State && a.Exit == b.Exit
		})
		return same, nil
	})
	self.faults++
	t.Logf("%s seed %s recovered from a storage outage at checkpoint %d", self.name, self.seed, checkpoint)
}

// The vault of the person who holds device.
func (self *userPlanQualification) vault(t testing.TB, device *userPlanDevice) sidecar.Id {
	t.Helper()
	config, err := device.Sidecar().MemberHarnessConfig()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := config.Read(t.Context())
	if err != nil || saved == nil || saved.VaultId == (sidecar.Id{}) {
		t.Fatalf("read the person's vault: %v", err)
	}
	return saved.VaultId
}

// Marks the whole journey done.
func (self *userPlanQualification) complete() {
	if self != nil {
		self.completed = true
	}
}

// Prints the runner's line once the case passed whole.
func (self *userPlanQualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if !self.completed || self.faults != want {
		t.Fatalf("%s completed=%t with %d outages, want %d", self.name, self.completed, self.faults, want)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":%q,"leg":"stack","variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
		self.name, self.variant, self.seed, self.chaos, self.faults)
}
