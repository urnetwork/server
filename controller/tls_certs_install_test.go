package controller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// api's certs install (QD-846; tls_certs_install.go) over fakes: with
// sidecar.yml's switch off nothing is built and /tls answers 503; with it on
// and a certs.yml the routes serve, the subject read from each network's
// verified state through AclGateView; a missing file leaves certs uninstalled
// and named in the log.

// The gate cache as a test holds it: each network's installed state, the loads
// asked for, and what an ask installs.
type tlsInstallTestStates struct {
	stateLock sync.Mutex
	snapshots map[sidecar.Id]*sidecar.AclGateSnapshot
	// what an ask for a network installs; a network with none loads nothing
	onAsk     map[sidecar.Id]*sidecar.AclGateSnapshot
	asked     []sidecar.Id
	callbacks map[int]sidecar.AclGateInstallFunction
	nextIndex int
}

var _ TlsCertsGateStates = (*tlsInstallTestStates)(nil)

func newTlsInstallTestStates() *tlsInstallTestStates {
	return &tlsInstallTestStates{
		snapshots: map[sidecar.Id]*sidecar.AclGateSnapshot{},
		onAsk:     map[sidecar.Id]*sidecar.AclGateSnapshot{},
		callbacks: map[int]sidecar.AclGateInstallFunction{},
	}
}

func (self *tlsInstallTestStates) State(networkId sidecar.Id) (*sidecar.AclGateSnapshot, sidecar.AclGateStatus) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	snapshot := self.snapshots[networkId]
	if snapshot == nil {
		return nil, sidecar.AclGateUnknown
	}
	return snapshot, sidecar.AclGateLoaded
}

func (self *tlsInstallTestStates) Changed(networkId sidecar.Id) {
	snapshot := func() *sidecar.AclGateSnapshot {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.asked = append(self.asked, networkId)
		return self.onAsk[networkId]
	}()
	if snapshot != nil {
		self.install(networkId, snapshot)
	}
}

func (self *tlsInstallTestStates) AddInstallCallback(callback sidecar.AclGateInstallFunction) func() {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	index := self.nextIndex
	self.nextIndex += 1
	self.callbacks[index] = callback
	return func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		delete(self.callbacks, index)
	}
}

// Installs a network's state and tells the callbacks, as the cache's load does.
func (self *tlsInstallTestStates) install(networkId sidecar.Id, snapshot *sidecar.AclGateSnapshot) {
	callbacks := func() []sidecar.AclGateInstallFunction {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.snapshots[networkId] = snapshot
		callbacks := []sidecar.AclGateInstallFunction{}
		for _, callback := range self.callbacks {
			callbacks = append(callbacks, callback)
		}
		return callbacks
	}()
	for _, callback := range callbacks {
		callback(networkId, snapshot)
	}
}

func (self *tlsInstallTestStates) askedCount(networkId sidecar.Id) int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	count := 0
	for _, asked := range self.asked {
		if asked == networkId {
			count += 1
		}
	}
	return count
}

func (self *tlsInstallTestStates) callbackCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.callbacks)
}

// One network's log as a test writes it: its devices and their rules.
type tlsInstallTestNetwork struct {
	world     *tlsInstallTestWorld
	networkId sidecar.Id
	label     string
	view      *sidecartest.FakeAclView
	memberId  sidecar.Id
	atoms     []*protocol.AclAtom
	rules     []*protocol.AclRule
}

// A device of the network whose rule, when targets are given, allows actions
// on them. Its set is the network's label and aliases.
func (self *tlsInstallTestNetwork) device(targets []string, actions ...protocol.AclAction) *tlsTestDevice {
	t := self.world.t
	t.Helper()
	identityKey := bridge.TestSigningKey(sidecar.NewId().String())
	identityPublicKey := identityKey.PublicKey()
	tlsKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sidecarId := self.view.AddDevice(self.memberId)
	// the row holds the key's hash (D-TEAM-44), the admission its key
	identityKeySha256 := bridge.SigningKeyHash(identityPublicKey)
	self.view.Sidecar(sidecarId).Row.IdentityKeySha256 = identityKeySha256[:]
	self.view.Sidecar(sidecarId).IdentityKey = identityPublicKey
	atom := sidecartest.FakeAclSidecarAtom(sidecarId)
	self.atoms = append(self.atoms, atom)
	if 0 < len(targets) {
		rule := &protocol.AclRule{
			RuleId:   sidecar.NewId().Bytes(),
			SrcAtoms: [][]byte{atom.Atom},
		}
		for _, target := range targets {
			rule.Targets = append(rule.Targets, &protocol.AclTarget{PublicName: target})
		}
		for _, action := range actions {
			rule.Actions = append(rule.Actions, uint32(action))
		}
		self.rules = append(self.rules, rule)
	}
	identifierSet, err := sidecar.TlsIdentifierSet(tlsTestRoot, self.label, "", self.world.aliases[self.networkId])
	if err != nil {
		t.Fatal(err)
	}
	device := &tlsTestDevice{
		networkId:     self.networkId,
		clientId:      sidecar.NewId(),
		sidecarId:     sidecarId,
		identityKey:   identityKey,
		tlsKey:        tlsKey,
		identifierSet: identifierSet,
	}
	device.token = self.world.token(device, TlsCertsAudience)
	return device
}

// The network's verified state over its devices and rules as they stand.
func (self *tlsInstallTestNetwork) snapshot() *sidecar.AclGateSnapshot {
	self.world.t.Helper()
	state, err := sidecar.NewAclState(&protocol.AclRows{
		HasDocument: true,
		Atoms:       slices.Clone(self.atoms),
		Rules:       slices.Clone(self.rules),
	}, self.view)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return &sidecar.AclGateSnapshot{Pin: self.view.Pin(), Acl: state}
}

// Loads the network's state into the cache.
func (self *tlsInstallTestNetwork) load() {
	self.world.states.install(self.networkId, self.snapshot())
}

// The install's world: the routes' fakes, a gate cache, §21's standing, the
// config file and the switch, each as a test sets it.
type tlsInstallTestWorld struct {
	*tlsTestWorld
	states *tlsInstallTestStates
	abuse  *sidecartest.FakeAbuseGate
	on     bool
	// certs.yml's text, nil for a config with no such file
	certsConfig []byte
	gateErr     error
	gateBuilds  int
	gateCloses  int
	configReads []string
	// by network: the label and aliases the names read answers
	labels  map[sidecar.Id]string
	aliases map[sidecar.Id][]string
	// by sidecar: the Team scope its device holds its set in (TLS-M6-03)
	scopes map[sidecar.Id]sidecar.AclScope
	// the networks whose log is at home, what each client's binding names, and
	// the error of the read that says where a log is
	home         map[sidecar.Id]bool
	identities   map[server.Id]*model.SidecarIdentityView
	logStatesErr error
	// the names reads, as "<network>:<allocate>"
	nameReads []string
	namesErr  error
	lines     []string
	install   *server.SidecarSwitchInstall
}

func newTlsInstallTestWorld(t *testing.T) *tlsInstallTestWorld {
	t.Helper()
	world := &tlsInstallTestWorld{
		tlsTestWorld: newTlsTestWorld(t),
		states:       newTlsInstallTestStates(),
		abuse:        sidecartest.NewFakeAbuseGate(),
		certsConfig:  []byte("root: " + tlsTestRoot + "\n"),
		labels:       map[sidecar.Id]string{},
		aliases:      map[sidecar.Id][]string{},
		scopes:       map[sidecar.Id]sidecar.AclScope{},
		home:         map[sidecar.Id]bool{},
		identities:   map[server.Id]*model.SidecarIdentityView{},
	}
	// the routes start with nothing installed, as a process does
	SetTlsCerts(nil)
	settings := DefaultTlsCertsInstallSettings()
	// a network the cache does not hold answers at once
	settings.SubjectLoadWait = 0
	world.install = NewTlsCertsInstall(&TlsCertsInstallDeps{
		SwitchOn: func() bool {
			return world.on
		},
		ReadConfigFile: func(name string) ([]byte, error) {
			world.configReads = append(world.configReads, name)
			if world.certsConfig == nil {
				return nil, fmt.Errorf("%w: config holds no %s", ErrTlsCertsInstall, name)
			}
			return world.certsConfig, nil
		},
		Gate: func(ctx context.Context) (*TlsCertsGate, error) {
			world.gateBuilds += 1
			if world.gateErr != nil {
				return nil, world.gateErr
			}
			return &TlsCertsGate{
				Host:   world.host.ServiceHost(),
				States: world.states,
				Abuse:  world.abuse,
				Close: func() {
					world.gateCloses += 1
				},
			}, nil
		},
		Store: world.store,
		Names: func(ctx context.Context, networkId sidecar.Id, root string, allocate bool) (string, []string, error) {
			world.nameReads = append(world.nameReads, fmt.Sprintf("%s:%t", networkId, allocate))
			if world.namesErr != nil {
				return "", nil, world.namesErr
			}
			if root != tlsTestRoot {
				return "", nil, fmt.Errorf("names read in %q", root)
			}
			return world.labels[networkId], world.aliases[networkId], nil
		},
		ScopeOf:        world.scopeOf,
		LogStates:      world.logStates,
		ClientIdentity: world.clientIdentity,
	}, settings)
	world.install.Testing_SetLog(func(format string, arguments ...any) {
		world.lines = append(world.lines, fmt.Sprintf(format, arguments...))
	})
	t.Cleanup(world.install.Close)
	return world
}

// The scope source of every install the fixture builds. Its networks' states are rows-only AclStates with no
// verified projection, which api's own source (tlsCertScopeOf) reads as withholding every set (§13.8: a scope comes
// only from the verified projection), so a state with no projection stands for one whose signed declarations place
// each sidecar as scopes says, and none for a network-level device. A state carrying the projection reads its rows.
func (self *tlsInstallTestWorld) scopeOf(snapshot *sidecar.AclGateSnapshot, sidecarId sidecar.Id) (sidecar.AclScope, bool) {
	if snapshot.Config != nil {
		return tlsCertScopeOf(snapshot, sidecarId)
	}
	scope, ok := self.scopes[sidecarId]
	return scope, ok
}

// Where the fixture's networks keep their logs: at api unless home says so.
func (self *tlsInstallTestWorld) logStates(ctx context.Context, networkId server.Id, states sidecar.AclContractStateSource) (sidecar.AclContractStateSource, error) {
	if self.logStatesErr != nil {
		return nil, self.logStatesErr
	}
	if self.home[sidecar.Id(networkId)] {
		return &tlsPolicyLocalStates{self.states}, nil
	}
	return states, nil
}

func (self *tlsInstallTestWorld) clientIdentity(ctx context.Context, networkId server.Id, clientId server.Id) *model.SidecarIdentityView {
	return self.identities[clientId]
}

// The fixture serves one synthetic projection to the normal signed, rows-only verifier.
type tlsInstallScopeRows struct {
	sidecar.ConfigNoRowsSource
	rows []byte
}

func (self tlsInstallScopeRows) Rows(networkId sidecar.Id, rowsSha256 []byte) ([]byte, error) {
	return self.rows, nil
}

// The local-store answer can authorize a device TLSA. It must not authorize
// a public policy CSR for a customer name.
type tlsPolicyLocalStates struct{ *tlsInstallTestStates }

func (self *tlsPolicyLocalStates) State(networkId sidecar.Id) (*sidecar.AclGateSnapshot, sidecar.AclGateStatus) {
	return nil, sidecar.AclGateLocalStore
}

func TestTlsPolicyReceiverRejectsLocalOrStaleState(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network, receiver := sidecar.NewId(), sidecar.NewId()
	local := &tlsPolicyLocalStates{world.states}
	world.abuse.Set(connect.Id(network), sidecar.AbuseStandingStandard, true)
	source := &tlsCertSubjectSource{states: local, view: sidecar.NewAclGateView(local, world.abuse, nil)}
	if source.mailReceiverKey(network, receiver) != nil {
		t.Fatal("local store authorized a public host")
	}
	source.states = world.states
	source.view = sidecar.NewAclGateView(world.states, world.abuse, nil)
	world.states.install(network, &sidecar.AclGateSnapshot{})
	if source.mailReceiverKey(network, receiver) != nil {
		t.Fatal("incomplete snapshot authorized a public host")
	}
}

// The state reader holds once the owner has signed scopes into the network's next base.
func signTlsInstallTestScopes(t *testing.T, network *sidecartest.AdmissionNet, reader *sidecar.ConfigLog, scopes ...*bridge.TeamScopeRow) *sidecar.ConfigState {
	t.Helper()
	_, raw := network.BaseKeepingTheFold(network.Owner(), nil)
	rows := &bridge.ProjectionRows{}
	if err := proto.Unmarshal(raw, rows); err != nil {
		t.Fatal(err)
	}
	rows.TeamScopes = scopes
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	signed, _ := network.BaseKeepingTheFold(network.Owner(), func(header *bridge.ProjectionHeader) {
		header.RowsSha256 = digest[:]
		header.RowsByteCount = uint32(len(raw))
	})
	entry, err := proto.Marshal(&bridge.AuthEntry{
		NetworkId: network.NetworkId().Bytes(), N: network.Tip().GetVersion() + 1, PrevChain: network.Tip().GetChain(),
		Kind: bridge.AuthEntryKindBase, TimeMs: network.Clock().Now().UnixMilli(), Body: signed,
	})
	if err != nil {
		t.Fatal(err)
	}
	verdicts, err := reader.ApplyRun([][]byte{entry}, tlsInstallScopeRows{rows: raw})
	if err != nil || len(verdicts) != 1 || !verdicts[0].Accepted() {
		t.Fatalf("signed scope projection: %v, %v", verdicts, err)
	}
	return reader.State()
}

// An authenticated cert-order call uses the consented device's scope from a signed projection. The same
// caller, CSR key and grant cannot order the network's wildcard.
func TestTlsCertOrderUsesSignedScopeOwnership(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	cluster := sidecartest.NewNet(world.ctx, nil)
	defer cluster.Close()
	tier, err := cluster.AdmissionTier()
	if err != nil {
		t.Fatal(err)
	}
	tier.AclCompile = sidecartest.AclAdmissionCompile
	network := sidecartest.NewAdmissionNet(t, tier)
	defer network.Close()
	memberId, member := network.ConsentedMember("receiver")
	network.SaveAclPolicy([]byte(`{"grants":[{"src":["autogroup:member"],"dst":["sock:smtp/*"],"allow":["listen"]}]}`), nil)
	reader := network.ForkedReader(true)
	// Read authorization before and after the signed scope replaces the
	// device's unscoped grant, through the same installed subject source.
	original := reader.State()
	originalAcl, err := original.Acl()
	if err != nil {
		t.Fatal(err)
	}
	world.abuse.Set(connect.Id(network.NetworkId()), sidecar.AbuseStandingStandard, true)
	world.states.install(network.NetworkId(), &sidecar.AclGateSnapshot{Pin: original.Pin(), Acl: originalAcl, Config: original})
	source := &tlsCertSubjectSource{states: world.states, view: sidecar.NewAclGateView(world.states, world.abuse, nil)}
	if key := source.mailReceiverKey(network.NetworkId(), member.SidecarId); len(key) == 0 {
		t.Fatal("unscoped signed receiver denied")
	}
	config := signTlsInstallTestScopes(t, network, reader, &bridge.TeamScopeRow{Label: "crew", MemberId: memberId.Bytes()})
	acl, err := config.Acl()
	if err != nil {
		t.Fatal(err)
	}
	networkId := network.NetworkId()
	world.labels[networkId] = "network"
	world.abuse.Set(connect.Id(networkId), sidecar.AbuseStandingStandard, true)
	world.states.install(networkId, &sidecar.AclGateSnapshot{Pin: config.Pin(), Acl: acl, Config: config})
	if source.mailReceiverKey(networkId, member.SidecarId) != nil {
		t.Fatal("old network-wide consent survived signed scope change")
	}
	world.on = true
	if !world.install.Sync(world.ctx) {
		t.Fatalf("certificates unavailable: %v", world.lines)
	}
	device := world.tlsTestWorld.device(networkId, "network")
	memberKey, err := bridge.TestSigningKeyFromSeed(member.Key.Seed())
	if err != nil {
		t.Fatal(err)
	}
	device.sidecarId, device.identityKey = member.SidecarId, memberKey
	device.token = world.token(device, TlsCertsAudience)
	scopeNames, err := sidecar.TlsIdentifierSet(tlsTestRoot, "network", "crew", nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := TlsCertOrder(world.ctx, device.token, world.orderArgs(device, scopeNames))
	if err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("the signed scope's identifier set: %+v, %v", result, err)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "400") {
		t.Fatalf("the network set from the same scoped device: %v", err)
	}
}

// The admission tier the sharing members' networks run on, and certificates on for the world.
func (self *tlsInstallTestWorld) sharingTier(t *testing.T) *sidecartest.AdmissionTier {
	t.Helper()
	self.on = true
	if !self.install.Sync(self.ctx) {
		t.Fatalf("certificates unavailable: %v", self.lines)
	}
	cluster := sidecartest.NewNet(self.ctx, nil)
	t.Cleanup(cluster.Close)
	tier, err := cluster.AdmissionTier()
	if err != nil {
		t.Fatal(err)
	}
	tier.AclCompile = sidecartest.AclAdmissionCompile
	return tier
}

// A consented member's device in a verified Team with no grant at all, whose policy sets programs.share to share, with
// a scope of the member's own where scope is not empty.
func (self *tlsInstallTestWorld) sharingMember(t *testing.T, tier *sidecartest.AdmissionTier, share string, scope string) *tlsTestDevice {
	t.Helper()
	network := sidecartest.NewAdmissionNet(t, tier)
	t.Cleanup(network.Close)
	memberId, member := network.ConsentedMember("sharer")
	network.SaveAclPolicy([]byte(`{"grants":[],"compute":{"programs":{"share":"`+share+`"}}}`), nil)
	scopes := []*bridge.TeamScopeRow{}
	if scope != "" {
		scopes = append(scopes, &bridge.TeamScopeRow{Label: scope, MemberId: memberId.Bytes()})
	}
	config := signTlsInstallTestScopes(t, network, network.ForkedReader(true), scopes...)
	acl, err := config.Acl()
	if err != nil {
		t.Fatal(err)
	}
	networkId := network.NetworkId()
	self.labels[networkId] = "network"
	self.states.install(networkId, &sidecar.AclGateSnapshot{Pin: config.Pin(), Acl: acl, Config: config})
	device := self.tlsTestWorld.device(networkId, "network")
	memberKey, err := bridge.TestSigningKeyFromSeed(member.Key.Seed())
	if err != nil {
		t.Fatal(err)
	}
	device.sidecarId, device.identityKey = member.SidecarId, memberKey
	device.token = self.token(device, TlsCertsAudience)
	self.abuse.Set(connect.Id(networkId), sidecar.AbuseStandingStandard, true)
	return device
}

// A member who may share programs orders their own scope's pair with no tls/ or smtp/ grant (§13.9's program hosts,
// CA-116): in a verified network whose policy has sharing on, and never the network's pair.
func TestTlsCertOrderGivesASharingMemberTheirScopesPair(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	tier := world.sharingTier(t)
	scopeNames, err := sidecar.TlsIdentifierSet(tlsTestRoot, "network", "crew", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, share := range []string{"anyone", "off"} {
		device := world.sharingMember(t, tier, share, "crew")
		networkId := connect.Id(device.networkId)
		world.abuse.Set(networkId, sidecar.AbuseStandingStandard, false)
		if _, err := TlsCertOrder(world.ctx, device.token, world.orderArgs(device, scopeNames)); !tlsTestStatus(err, "403") {
			t.Errorf("share %s: the order in a network not verified answered %v", share, err)
		}
		world.abuse.Set(networkId, sidecar.AbuseStandingSuspended, true)
		if _, err := TlsCertOrder(world.ctx, device.token, world.orderArgs(device, scopeNames)); !tlsTestStatus(err, "403") {
			t.Errorf("share %s: the order in a suspended network answered %v", share, err)
		}
		world.abuse.Set(networkId, sidecar.AbuseStandingStandard, true)
		result, err := TlsCertOrder(world.ctx, device.token, world.orderArgs(device, scopeNames))
		if share == "off" {
			if !tlsTestStatus(err, "403") {
				t.Errorf("the order where sharing is off: %+v, %v", result, err)
			}
			continue
		}
		if err != nil || result.State != sidecar.TlsCertStateQueued {
			t.Errorf("the sharing member's order for their scope's pair: %+v, %v", result, err)
		}
		if _, err := world.order(device); !tlsTestStatus(err, "400") {
			t.Errorf("the sharing member's order for the network's pair answered %v", err)
		}
	}
}

// Sharing a program gives no device the network's own wildcard certificate (§13.9): a member with neither a scope nor a
// publish grant stays refused, and the refusal says what an admin gives them. Under off there is nothing to ask for.
func TestTlsCertOrderTellsASharingMemberWithNoScopeWhatToAsk(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	tier := world.sharingTier(t)
	wants := map[string]error{"anyone": errTlsCertsNeedsScope, "team": errTlsCertsNeedsScope, "off": errTlsCertsNotGranted}
	for share, want := range wants {
		device := world.sharingMember(t, tier, share, "")
		if result, err := world.order(device); !errors.Is(err, want) {
			t.Errorf("share %s: the order for the network's pair answered %+v, %v, want %v", share, result, err, want)
		}
	}
}

// A member's cloud computer that serves assistants (1613) has an address right under the network's name, which brings the
// network's own certificate. So a member who is no admin doesn't turn it on alone: without an admin's yes the log refuses
// the grant and the computer is granted nothing, as the member's own computers are.
func TestTlsCertNetworkSetNeedsAnAdminForAMembersAssistants(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	tier := world.sharingTier(t)
	tier.AclSpendCheck = sidecar.NewSpendCheck(nil)
	network := sidecartest.NewAdmissionNet(t, tier)
	defer network.Close()
	owner := network.Owner()
	memberId, member := network.ConsentedMember("the cloud computer's person")
	// on from a network's first head; a head that sets it again has nothing to publish
	if !network.State().AuthFeatureOn(sidecar.AuthFeatureEnclaves) {
		network.SetServiceSettings(&protocol.ServiceSettings{AuthFeatures: uint32(sidecar.AuthFeatureEnclaves)})
	}
	computer := network.Device("the cloud computer", sidecar.Id{})
	admit := network.Admission(computer, []sidecar.Id{sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(network.Id("the cloud computer's enclave"))},
		false, network.Clock().Now().Add(time.Hour).UnixMilli(), uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_ENCLAVE))
	admit.MemberId = memberId.Bytes()
	network.MustLand(network.Sign(member, bridge.SignedType_SIGNED_SIDECAR_ADMIT, admit))

	networkId := network.NetworkId()
	host := sidecar.AssistantHost(networkId, computer.SidecarId, "")
	ruleSha256 := sha256.Sum256([]byte("urnetwork-sidecar-v1/acl-assistant-request"))
	action, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
		Kind: uint32(sidecar.SidecarActionPublish), Host: host, Port: 443,
		Audience: uint32(protocol.AclAudience_ACL_AUDIENCE_PUBLIC), AppMode: uint32(protocol.AclAppMode_ACL_APP_MODE_HTTP),
		RuleId: ruleSha256[:16], Subject: computer.SidecarId.Bytes(),
		GrantDst: []string{"dns:" + host, "sock:tls/443/" + host}, GrantAllow: []string{"publish", "listen"},
	})
	if err != nil {
		t.Fatal(err)
	}
	payloadSha256 := action.PayloadSha256()
	activate := func(approvers ...*sidecartest.AdmissionDevice) []byte {
		approvalId := sidecar.NewId()
		requestSha256 := sha256.Sum256(approvalId.Bytes())
		grantId := sidecar.AclGrantId(approvalId, payloadSha256)
		grant := &protocol.GrantActivate{Header: network.Header(), GrantId: grantId[:], CanonicalAction: action.Bytes}
		for _, approver := range approvers {
			body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.ApprovalDecision{
				ApprovalId:         approvalId.Bytes(),
				RequestSha256:      requestSha256[:],
				PayloadSha256:      payloadSha256[:],
				Decision:           uint32(protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE),
				Uses:               1,
				NotAfterMillis:     network.Clock().Now().Add(time.Hour).UnixMilli(),
				ApproverMemberId:   approver.MemberId.Bytes(),
				Channel:            uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE),
				RequesterSidecarId: computer.SidecarId.Bytes(),
				AuthPin:            network.Tip(),
				Version:            1,
			})
			if err != nil {
				t.Fatal(err)
			}
			grant.Decisions = append(grant.Decisions, &bridge.Signed{
				Body:      body,
				SignerId:  approver.SidecarId.Bytes(),
				Signature: sidecartest.SigningKeyOf(approver.Key).Sign(sidecar.ApprovalPurpose, bridge.SignedType_SIGNED_APPROVAL_DECISION, body),
				Type:      uint32(bridge.SignedType_SIGNED_APPROVAL_DECISION),
			})
		}
		return network.Sign(computer, bridge.SignedType_SIGNED_GRANT_ACTIVATE, grant)
	}
	world.abuse.Set(connect.Id(networkId), sidecar.AbuseStandingStandard, true)
	source := &tlsCertSubjectSource{states: world.states, view: sidecar.NewAclGateView(world.states, world.abuse, nil)}
	granted := func() bool {
		t.Helper()
		config := network.State()
		acl, err := config.Acl()
		if err != nil {
			t.Fatal(err)
		}
		snapshot := &sidecar.AclGateSnapshot{Pin: config.Pin(), Acl: acl, Config: config}
		world.states.install(networkId, snapshot)
		granted, err := source.granted(snapshot, networkId, computer.SidecarId, sidecar.AclScope{}, false, network.Clock().Now())
		if err != nil {
			t.Fatal(err)
		}
		return granted
	}

	if pin, err := network.Post(activate(member)); err == nil && network.VerdictAt(pin.GetVersion()).Accepted() {
		t.Error("the member's yes alone took effect")
	}
	if granted() {
		t.Error("the member's yes alone brought their cloud computer the network's certificate")
	}
	network.MustLand(activate(member, owner))
	if !granted() {
		t.Error("with an admin's yes the cloud computer has no certificate")
	}
}

// A network in good standing with a label, and no state loaded yet.
func (self *tlsInstallTestWorld) network(label string, aliases ...string) *tlsInstallTestNetwork {
	networkId := sidecar.NewId()
	self.labels[networkId] = label
	self.aliases[networkId] = aliases
	self.abuse.Set(connect.Id(networkId), sidecar.AbuseStandingStandard, true)
	view := sidecartest.NewFakeAclView()
	return &tlsInstallTestNetwork{
		world:     self,
		networkId: networkId,
		label:     label,
		view:      view,
		memberId:  view.AddMember(bridge.MemberRole_MEMBER_ROLE_OWNER),
	}
}

// The device's order for its own set.
func (self *tlsInstallTestWorld) order(device *tlsTestDevice) (*sidecar.TlsCertOrderResult, error) {
	return TlsCertOrder(self.ctx, device.token, self.orderArgs(device, device.identifierSet))
}

var tlsInstallTestPublish = []protocol.AclAction{protocol.AclAction_ACL_ACTION_PUBLISH, protocol.AclAction_ACL_ACTION_LISTEN}

// The implicit document's grant: every host, every tls/ name.
var tlsInstallTestImplicitTargets = []string{"*", "tls/*"}

// With the switch off nothing is built or read and every /tls route answers
// 503.
func TestTlsCertsInstallOffInstallsNothing(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	device := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	network.load()

	for range 2 {
		if world.install.Sync(world.ctx) || world.install.Installed() {
			t.Fatal("installed with the switch off")
		}
	}
	if world.gateBuilds != 0 || len(world.configReads) != 0 || len(world.lines) != 0 {
		t.Fatalf("the switch off built %d gates, read %v and said %q", world.gateBuilds, world.configReads, world.lines)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Fatalf("an order with the switch off answered %v", err)
	}
	if _, err := TlsCertOrderStatus(world.ctx, device.token, server.NewId()); !tlsTestStatus(err, "503") {
		t.Fatalf("an order's status with the switch off answered %v", err)
	}
	clientSession := session.NewLocalClientSession(world.ctx, "", &session.ByJwt{NetworkId: server.Id(device.networkId)})
	defer clientSession.Cancel()
	if _, err := TlsCerts(clientSession); !tlsTestStatus(err, "503") {
		t.Fatalf("the certificates with the switch off answered %v", err)
	}
	if _, err := TlsCertRevoke(&sidecar.TlsCertRevokeArgs{CertId: sidecar.NewId()}, nil, clientSession); !tlsTestStatus(err, "503") {
		t.Fatalf("a revocation with the switch off answered %v", err)
	}
	if len(world.store.Rows()) != 0 {
		t.Fatal("a row was written with the switch off")
	}
}

// With the switch on and a certs.yml the routes serve: an order queues for the
// token's subject with the set the network's label and alias give, reads back,
// and the network's certificates list. Off again, the routes answer 503 and
// the gate is released; on again, they serve anew.
func TestTlsCertsInstallOnServesTheRoutes(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme", "shop")
	device := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	network.load()
	if !slices.Contains(device.identifierSet, "*.shop."+tlsTestRoot) || !slices.Contains(device.identifierSet, "acme."+tlsTestRoot) {
		t.Fatalf("the device's set is %v", device.identifierSet)
	}

	world.on = true
	if !world.install.Sync(world.ctx) || !world.install.Installed() {
		t.Fatalf("not installed with the switch on: %q", world.lines)
	}
	if world.gateBuilds != 1 || !slices.Equal(world.configReads, []string{TlsCertsConfigFileName}) {
		t.Fatalf("%d gates built, read %v", world.gateBuilds, world.configReads)
	}

	result, err := world.order(device)
	if err != nil {
		t.Fatal(err)
	}
	if result.State != sidecar.TlsCertStateQueued || result.CertId == (sidecar.Id{}) {
		t.Fatalf("the order answered %+v", result)
	}
	rows := world.store.Rows()
	if len(rows) != 1 || rows[0].NetworkId != device.networkId || rows[0].ClientId != device.clientId || rows[0].SidecarId != device.sidecarId {
		t.Fatalf("the row is not the token's subject: %+v", rows)
	}
	wantSetSha256, err := sidecar.TlsIdentifierSetHash(device.identifierSet)
	if err != nil {
		t.Fatal(err)
	}
	if string(rows[0].IdentifierSetSha256) != string(wantSetSha256[:]) {
		t.Fatal("the row's set is not the label's and the alias's")
	}
	// a granted order may give the network its label
	if !slices.Equal(world.nameReads, []string{fmt.Sprintf("%s:true", network.networkId)}) {
		t.Fatalf("the names were read as %v", world.nameReads)
	}
	status, err := TlsCertOrderStatus(world.ctx, device.token, server.Id(result.CertId))
	if err != nil || status.State != sidecar.TlsCertStateQueued {
		t.Fatalf("the order's status: %+v, %v", status, err)
	}
	clientSession := session.NewLocalClientSession(world.ctx, "", &session.ByJwt{NetworkId: server.Id(device.networkId)})
	defer clientSession.Cancel()
	if _, err := TlsCerts(clientSession); err != nil {
		t.Fatalf("the network's certificates answered %v", err)
	}
	// a CSR for a set that is not the network's is refused whatever it attests
	other, err := sidecar.TlsIdentifierSet(tlsTestRoot, "other", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TlsCertOrder(world.ctx, device.token, world.orderArgs(device, other)); !tlsTestStatus(err, "400") {
		t.Fatalf("a CSR for another network's set answered %v", err)
	}

	world.on = false
	if world.install.Sync(world.ctx) {
		t.Fatal("still installed with the switch off again")
	}
	if world.gateCloses != 1 {
		t.Fatalf("the gate was released %d times", world.gateCloses)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Fatalf("an order with the switch off again answered %v", err)
	}

	world.on = true
	if !world.install.Sync(world.ctx) || world.gateBuilds != 2 {
		t.Fatalf("the second on: %d gates built", world.gateBuilds)
	}
	again, err := world.order(device)
	if err != nil || again.CertId != result.CertId {
		t.Fatalf("the same order after the second on: %+v, %v", again, err)
	}
}

// The subject is the projection's: a grant by a host's rule, by the implicit
// document's globs or by the receiver's smtp/ listen orders; no rule, a scope
// host alone, a revoked or a parked sidecar and a halted network are refused
// with nothing allocated; a state or a standing not loaded answers 503.
func TestTlsCertsInstallSubjectIsTheProjections(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	implicit := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	host := network.device([]string{"blog", "tls/443/blog"}, tlsInstallTestPublish...)
	receiver := network.device([]string{"smtp/25/mx"}, protocol.AclAction_ACL_ACTION_LISTEN)
	none := network.device(nil)
	scopeOnly := network.device([]string{"app.team", "tls/443/app.team"}, tlsInstallTestPublish...)
	publishNoListen := network.device([]string{"wiki", "tls/443/wiki"}, protocol.AclAction_ACL_ACTION_PUBLISH)
	revoked := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	parked := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	network.view.Revoke(revoked.sidecarId)
	network.view.Park(parked.sidecarId)
	network.load()

	world.on = true
	if !world.install.Sync(world.ctx) {
		t.Fatalf("not installed: %q", world.lines)
	}

	for name, device := range map[string]*tlsTestDevice{"the implicit document's": implicit, "a host's": host, "the receiver's": receiver} {
		result, err := world.order(device)
		if err != nil || result.State != sidecar.TlsCertStateQueued {
			t.Fatalf("an order on %s grant: %+v, %v", name, result, err)
		}
	}
	if len(world.store.Rows()) != 3 {
		t.Fatalf("%d rows for three granted orders", len(world.store.Rows()))
	}

	world.nameReads = nil
	for name, device := range map[string]*tlsTestDevice{
		"no rule":                none,
		"a scope host alone":     scopeOnly,
		"publish with no listen": publishNoListen,
		"a revoked sidecar":      revoked,
		"a parked sidecar":       parked,
	} {
		if _, err := world.order(device); !tlsTestStatus(err, "403") {
			t.Fatalf("an order with %s answered %v", name, err)
		}
	}
	if len(world.nameReads) != 0 || len(world.store.Rows()) != 3 {
		t.Fatalf("a refused order read names %v or wrote a row", world.nameReads)
	}

	// §21: a suspended network is granted nothing; a standing not loaded is not a refusal
	world.abuse.SetStanding(connect.Id(network.networkId), sidecar.AbuseStandingSuspended)
	if _, err := world.order(implicit); !tlsTestStatus(err, "403") {
		t.Fatalf("an order of a suspended network answered %v", err)
	}
	world.abuse.Unload(connect.Id(network.networkId))
	if _, err := world.order(implicit); !tlsTestStatus(err, "503") {
		t.Fatalf("an order with no standing loaded answered %v", err)
	}
	world.abuse.Set(connect.Id(network.networkId), sidecar.AbuseStandingStandard, true)

	// the names: an error or no label is unavailable, never an order on a guess
	world.namesErr = errors.New("postgres is away")
	if _, err := world.order(implicit); !tlsTestStatus(err, "503") {
		t.Fatalf("an order whose names cannot be read answered %v", err)
	}
	world.namesErr = nil
	world.labels[network.networkId] = ""
	if _, err := world.order(implicit); !tlsTestStatus(err, "503") {
		t.Fatalf("an order of a network with no label answered %v", err)
	}
	world.labels[network.networkId] = "acme"

	// a network the cache has not loaded is asked for and answers 503; once the load installs it, it orders
	cold := world.network("cold")
	coldDevice := cold.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	if _, err := world.order(coldDevice); !tlsTestStatus(err, "503") {
		t.Fatalf("an order of a network not loaded answered %v", err)
	}
	if world.states.askedCount(cold.networkId) != 1 || world.states.callbackCount() != 0 {
		t.Fatalf("the cold network was asked for %d times, %d callbacks left", world.states.askedCount(cold.networkId), world.states.callbackCount())
	}
	world.states.onAsk[cold.networkId] = cold.snapshot()
	result, err := world.order(coldDevice)
	if err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("the cold network's order once its load installs: %+v, %v", result, err)
	}
	if world.states.callbackCount() != 0 {
		t.Fatal("an install callback was left registered")
	}
}

// A network whose log is at home: its bound, active sidecar orders for the
// network's own set with no rule read, and its cache is asked for nothing. A
// scope's set, a client with no binding of this sidecar, a revoked identity and
// another network's are refused, as is a network that is not verified or is
// suspended; what cannot be read is unavailable.
func TestTlsCertsInstallSubjectWhereTheLogIsAtHome(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme", "crew")
	world.home[network.networkId] = true
	// a device of the network, bound as its enrollment leaves it
	bound := func(change func(identity *model.SidecarIdentityView)) *tlsTestDevice {
		device := network.device(nil)
		identity := &model.SidecarIdentityView{
			SidecarId:         server.Id(device.sidecarId),
			NetworkId:         server.Id(network.networkId),
			IdentityPublicKey: device.identityKey.PublicKey(),
			Status:            model.SidecarIdentityStatusActive,
		}
		if change != nil {
			change(identity)
		}
		world.identities[server.Id(device.clientId)] = identity
		return device
	}
	device := bound(nil)
	world.on = true
	if !world.install.Sync(world.ctx) {
		t.Fatalf("not installed: %q", world.lines)
	}
	result, err := world.order(device)
	if err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("an order of a network whose log is at home: %+v, %v", result, err)
	}
	rows := world.store.Rows()
	if len(rows) != 1 || rows[0].NetworkId != network.networkId || rows[0].SidecarId != device.sidecarId {
		t.Fatalf("the order wrote %+v", rows)
	}
	if world.states.askedCount(network.networkId) != 0 {
		t.Fatal("the cache was asked for a log it can never load")
	}

	// nothing here proves a scope, and another network's names are never this one's
	for _, names := range [][2]string{{"acme", "sales"}, {"other", ""}} {
		identifierSet, err := sidecar.TlsIdentifierSet(tlsTestRoot, names[0], names[1], nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := TlsCertOrder(world.ctx, device.token, world.orderArgs(device, identifierSet)); !tlsTestStatus(err, "400") {
			t.Errorf("an order for %q answered %v", identifierSet, err)
		}
	}

	for name, refused := range map[string]*tlsTestDevice{
		"no binding": network.device(nil),
		"a binding of another sidecar": bound(func(identity *model.SidecarIdentityView) {
			identity.SidecarId = server.NewId()
		}),
		"another network's identity": bound(func(identity *model.SidecarIdentityView) {
			identity.NetworkId = server.NewId()
		}),
		"a revoked identity": bound(func(identity *model.SidecarIdentityView) {
			identity.Status = model.SidecarIdentityStatusRevoked
		}),
	} {
		if _, err := world.order(refused); !tlsTestStatus(err, "403") {
			t.Errorf("an order with %s answered %v", name, err)
		}
	}
	// attested by another key than the one its binding names
	stranger := bound(func(identity *model.SidecarIdentityView) {
		identity.IdentityPublicKey = bridge.TestSigningKey(sidecar.NewId().String()).PublicKey()
	})
	if _, err := world.order(stranger); !tlsTestStatus(err, "400") {
		t.Errorf("an order attested by a key its binding does not name answered %v", err)
	}

	networkId := connect.Id(network.networkId)
	world.abuse.SetVerified(networkId, false)
	if _, err := world.order(device); !tlsTestStatus(err, "403") {
		t.Errorf("an order of a network not verified answered %v", err)
	}
	world.abuse.SetVerified(networkId, true)
	world.abuse.SetStanding(networkId, sidecar.AbuseStandingSuspended)
	if _, err := world.order(device); !tlsTestStatus(err, "403") {
		t.Errorf("an order of a suspended network answered %v", err)
	}
	world.abuse.Unload(networkId)
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Errorf("an order with no standing loaded answered %v", err)
	}
	world.abuse.Set(networkId, sidecar.AbuseStandingStandard, true)
	world.logStatesErr = errors.New("postgres is away")
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Errorf("an order while nobody knows where the log is answered %v", err)
	}
	world.logStatesErr = nil
	if rows := world.store.Rows(); len(rows) != 1 {
		t.Fatalf("%d rows after the refused orders", len(rows))
	}

	// the same network once api holds its log: the rows judge again
	delete(world.home, network.networkId)
	network.load()
	if _, err := world.order(device); !tlsTestStatus(err, "403") {
		t.Errorf("an order with no grant in a log api holds answered %v", err)
	}
}

// A custom domain's caller in a network whose log is at home: its bound, active
// sidecar publishes at the network's own hosts and receives no mail policy; one
// with no binding, and every one while the network is suspended, holds no grant.
func TestTlsCustomCallerWhereTheLogIsAtHome(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	world.home[network.networkId] = true
	device, unbound := network.device(nil), network.device(nil)
	world.identities[server.Id(device.clientId)] = &model.SidecarIdentityView{
		SidecarId:         server.Id(device.sidecarId),
		NetworkId:         server.Id(network.networkId),
		IdentityPublicKey: device.identityKey.PublicKey(),
		Status:            model.SidecarIdentityStatusActive,
	}
	source := &tlsCertSubjectSource{
		states:         world.states,
		view:           sidecar.NewAclGateView(world.states, world.abuse, nil),
		abuse:          world.abuse,
		logStates:      world.logStates,
		clientIdentity: world.clientIdentity,
		admin: func(ctx context.Context, networkId server.Id, sidecarId server.Id) (bool, error) {
			return sidecarId == server.Id(device.sidecarId), nil
		},
	}
	caller := func(device *tlsTestDevice) (*model.TlsCustomCaller, error) {
		sidecarId := connect.Id(device.sidecarId)
		return source.customCaller(world.ctx, &sidecar.Principal{
			NetworkId: connect.Id(device.networkId),
			ClientId:  connect.Id(device.clientId),
			SidecarId: &sidecarId,
			Audience:  TlsCertsAudience,
		}, world.host.Clock.Now())
	}
	orderer, err := caller(device)
	if err != nil || !orderer.PublishGranted("shop") || !orderer.Admin || !bytes.Equal(orderer.IdentityPublicKey, device.identityKey.PublicKey()) {
		t.Fatalf("the network's sidecar: %+v, %v", orderer, err)
	}
	if orderer.MailReceiver != nil {
		t.Error("a receiver of the mail policy that nothing here proves")
	}
	if orderer, err := caller(unbound); err != nil || orderer.PublishGranted("shop") || orderer.Admin || len(orderer.IdentityPublicKey) != 0 {
		t.Errorf("a sidecar with no binding: %+v, %v", orderer, err)
	}
	world.abuse.SetStanding(connect.Id(network.networkId), sidecar.AbuseStandingSuspended)
	if orderer, err := caller(device); err != nil || orderer.PublishGranted("shop") {
		t.Errorf("a suspended network's sidecar: %+v, %v", orderer, err)
	}
	world.abuse.Unload(connect.Id(network.networkId))
	if orderer, err := caller(device); !errors.Is(err, ErrTlsCertSubjectUnavailable) {
		t.Errorf("a network whose standing is not loaded: %+v, %v", orderer, err)
	}
}

// A gate whose networks load once somebody waits for them, as api's own do.
type tlsLoadingAbuseGate struct {
	*sidecartest.FakeAbuseGate
	loads func(ctx context.Context, networkId connect.Id)
}

func (self *tlsLoadingAbuseGate) AwaitStanding(ctx context.Context, networkId connect.Id) (sidecar.AbuseStanding, bool) {
	self.loads(ctx, networkId)
	return self.Standing(networkId)
}

// The first question about a network waits for its standing, within SubjectLoadWait, and is answered by it; one whose
// standing doesn't come in that time is still answered that nobody knows.
func TestTlsCallerWaitsForAStandingThatLoads(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	world.home[network.networkId] = true
	device := network.device(nil)
	world.identities[server.Id(device.clientId)] = &model.SidecarIdentityView{
		SidecarId:         server.Id(device.sidecarId),
		NetworkId:         server.Id(network.networkId),
		IdentityPublicKey: device.identityKey.PublicKey(),
		Status:            model.SidecarIdentityStatusActive,
	}
	comes := false
	gate := &tlsLoadingAbuseGate{FakeAbuseGate: world.abuse, loads: func(ctx context.Context, networkId connect.Id) {
		if _, bounded := ctx.Deadline(); !bounded {
			t.Error("a wait with no end")
		}
		if comes {
			world.abuse.Set(networkId, sidecar.AbuseStandingStandard, true)
		}
	}}
	settings := DefaultTlsCertsInstallSettings()
	source := &tlsCertSubjectSource{
		states:         world.states,
		view:           sidecar.NewAclGateView(world.states, gate, nil),
		abuse:          gate,
		logStates:      world.logStates,
		clientIdentity: world.clientIdentity,
		admin: func(ctx context.Context, networkId server.Id, sidecarId server.Id) (bool, error) {
			return true, nil
		},
		settings: settings,
	}
	sidecarId := connect.Id(device.sidecarId)
	ask := func() (*model.TlsCustomCaller, error) {
		return source.customCaller(world.ctx, &sidecar.Principal{
			NetworkId: connect.Id(device.networkId),
			ClientId:  connect.Id(device.clientId),
			SidecarId: &sidecarId,
			Audience:  TlsCertsAudience,
		}, world.host.Clock.Now())
	}
	world.abuse.Unload(connect.Id(network.networkId))
	if caller, err := ask(); !errors.Is(err, ErrTlsCertSubjectUnavailable) {
		t.Errorf("a standing that doesn't come: %+v, %v", caller, err)
	}
	comes = true
	if caller, err := ask(); err != nil || !caller.PublishGranted("shop") {
		t.Errorf("a standing that comes: %+v, %v", caller, err)
	}
}

// On Community, whose log no gate holds, any active sidecar client of a verified network in standing orders its
// network's set, and no projection is asked for (D-TLS-16; owner decision 816).
func TestTlsCertsInstallSubjectOnCommunityIsAVerifiedNetworksSidecar(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("home")
	laptop, revoked := network.device(nil), network.device(nil)
	world.home[network.networkId] = true
	world.identities[server.Id(laptop.clientId)] = &model.SidecarIdentityView{
		SidecarId:         server.Id(laptop.sidecarId),
		NetworkId:         server.Id(network.networkId),
		IdentityPublicKey: laptop.identityKey.PublicKey(),
		Status:            model.SidecarIdentityStatusActive,
	}
	networkId := connect.Id(network.networkId)
	world.on = true
	if !world.install.Sync(world.ctx) {
		t.Fatalf("not installed: %q", world.lines)
	}

	refused := func(when string, device *tlsTestDevice, status string) {
		t.Helper()
		if _, err := world.order(device); !tlsTestStatus(err, status) {
			t.Fatalf("an order %s answered %v, not %s", when, err, status)
		}
	}
	world.abuse.Set(networkId, sidecar.AbuseStandingStandard, false)
	refused("of an unverified network", laptop, "403")
	world.abuse.Set(networkId, sidecar.AbuseStandingSuspended, true)
	refused("of a suspended network", laptop, "403")
	world.abuse.Unload(networkId)
	refused("with no standing loaded", laptop, "503")
	world.abuse.Set(networkId, sidecar.AbuseStandingStandard, true)
	refused("of a sidecar that is active no more", revoked, "403")
	world.logStatesErr = errors.New("postgres is away")
	refused("with nobody known to hold the log", laptop, "503")
	world.logStatesErr = nil
	if len(world.nameReads) != 0 || len(world.store.Rows()) != 0 {
		t.Fatalf("a refused order read names %v or wrote a row", world.nameReads)
	}

	result, err := world.order(laptop)
	if err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("an order of a verified Community network: %+v, %v", result, err)
	}
	if rows := world.store.Rows(); len(rows) != 1 || rows[0].SidecarId != laptop.sidecarId {
		t.Fatalf("the order wrote %d rows", len(rows))
	}
	if world.states.askedCount(network.networkId) != 0 {
		t.Fatal("an order on Community asked for a projection api does not hold")
	}
}

// With no reader given the install asks this process's own rows who a Community network's active sidecars are, as api's
// own install does.
func TestTlsCertsInstallReadsACommunityNetworksSidecarsFromItsRows(t *testing.T) {
	if !server.SidecarMg2Linked() {
		t.Skip("MG2 is pending: this case runs with -tags sidecar_pending")
	}
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		world := newTlsInstallTestWorld(t)
		network := world.network("home")
		laptop, revoked, unknown := network.device(nil), network.device(nil), network.device(nil)
		networkId := server.Id(network.networkId)
		model.Testing_CreateNetwork(world.ctx, networkId, "certs-"+networkId.String(), server.NewId())
		server.Tx(world.ctx, func(tx server.PgTx) {
			for device, status := range map[*tlsTestDevice]string{laptop: model.SidecarIdentityStatusActive, revoked: model.SidecarIdentityStatusRevoked} {
				server.RaisePgResult(tx.Exec(world.ctx, `INSERT INTO network_client (client_id, network_id, active) VALUES ($1, $2, true)`, server.Id(device.clientId), networkId))
				server.RaisePgResult(tx.Exec(world.ctx, `
					INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
					VALUES ($1, $2, $3, 'mldsa65-ed25519', $4, $5)
				`, server.Id(device.sidecarId), networkId, device.identityKey.PublicKey(), status, server.NowUtc()))
				server.RaisePgResult(tx.Exec(world.ctx, `
					INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
					VALUES ($1, 1, $2, $3, $4, $5)
				`, server.Id(device.sidecarId), server.Id(device.clientId), make([]byte, 32), []byte("signatures"), server.NowUtc()))
			}
		})
		settings := DefaultTlsCertsInstallSettings()
		settings.SubjectLoadWait = 0
		install := NewTlsCertsInstall(&TlsCertsInstallDeps{
			SwitchOn:       func() bool { return true },
			ReadConfigFile: func(string) ([]byte, error) { return world.certsConfig, nil },
			Gate: func(ctx context.Context) (*TlsCertsGate, error) {
				return &TlsCertsGate{Host: world.host.ServiceHost(), States: world.states, Abuse: world.abuse}, nil
			},
			Store: world.store,
			Names: func(ctx context.Context, networkId sidecar.Id, root string, allocate bool) (string, []string, error) {
				return world.labels[networkId], world.aliases[networkId], nil
			},
		}, settings)
		defer install.Close()
		if !install.Sync(world.ctx) {
			tb.Fatal("not installed")
		}
		for when, device := range map[string]*tlsTestDevice{"a revoked sidecar": revoked, "a client of no sidecar": unknown} {
			if _, err := world.order(device); !tlsTestStatus(err, "403") {
				tb.Fatalf("an order of %s answered %v", when, err)
			}
		}
		if result, err := world.order(laptop); err != nil || result.State != sidecar.TlsCertStateQueued {
			tb.Fatalf("an order of an active sidecar: %+v, %v", result, err)
		}
	})
}

// A missing or refused certs.yml, and a gate that cannot be built, leave certs
// uninstalled and the routes at 503, each said once by name; when the file is
// there the next step installs.
func TestTlsCertsInstallMissingFilesLeaveItUninstalled(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	device := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	network.load()
	world.on = true

	world.certsConfig = nil
	for range 3 {
		if world.install.Sync(world.ctx) {
			t.Fatal("installed with no certs.yml")
		}
	}
	if world.gateBuilds != 0 {
		t.Fatal("a gate was built with no certs.yml")
	}
	if len(world.lines) != 1 || !strings.Contains(world.lines[0], TlsCertsConfigFileName) {
		t.Fatalf("no certs.yml said %q", world.lines)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Fatalf("an order with no certs.yml answered %v", err)
	}

	world.certsConfig = []byte("root: " + tlsTestRoot + "\nbudget_cap_typo: 5\n")
	if world.install.Sync(world.ctx) || world.gateBuilds != 0 {
		t.Fatal("installed on a certs.yml with an unknown key")
	}
	if len(world.lines) != 2 || !strings.Contains(world.lines[1], "certs.yml refused") {
		t.Fatalf("a refused certs.yml said %q", world.lines)
	}

	world.certsConfig = []byte("root: " + tlsTestRoot + "\n")
	world.gateErr = fmt.Errorf("%w: vault holds no file-clusters-api.yml", ErrTlsCertsInstall)
	if world.install.Sync(world.ctx) {
		t.Fatal("installed with no gate")
	}
	if len(world.lines) != 3 || !strings.Contains(world.lines[2], "file-clusters-api.yml") {
		t.Fatalf("no gate said %q", world.lines)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "503") {
		t.Fatalf("an order with no gate answered %v", err)
	}

	world.gateErr = nil
	if !world.install.Sync(world.ctx) {
		t.Fatalf("not installed once the files are there: %q", world.lines)
	}
	if result, err := world.order(device); err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("an order once installed: %+v, %v", result, err)
	}
}

// The install as api starts it reads the process's own sidecar.yml and config
// mount: off in sidecar.yml the routes answer 503, and on, with certs.yml in
// the mount, an order queues. The state's side stays the fixture's, its scope
// source with it, since the fixture's states carry no verified projection.
func TestTlsCertsInstallFollowsSidecarYmlAndTheConfigMount(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	device := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	network.load()
	defer server.Config.PushSimpleResource(TlsCertsConfigFileName, world.certsConfig)()
	settings := DefaultTlsCertsInstallSettings()
	settings.SubjectLoadWait = 0
	install := NewTlsCertsInstall(&TlsCertsInstallDeps{
		Gate: func(ctx context.Context) (*TlsCertsGate, error) {
			return &TlsCertsGate{Host: world.host.ServiceHost(), States: world.states, Abuse: world.abuse}, nil
		},
		Store: world.store,
		Names: func(ctx context.Context, networkId sidecar.Id, root string, allocate bool) (string, []string, error) {
			return world.labels[networkId], world.aliases[networkId], nil
		},
		ScopeOf:        world.scopeOf,
		LogStates:      world.logStates,
		ClientIdentity: world.clientIdentity,
	}, settings)
	install.Testing_SetLog(func(format string, arguments ...any) {
		world.lines = append(world.lines, fmt.Sprintf(format, arguments...))
	})
	defer install.Close()

	func() {
		defer server.Testing_PushSidecarConfig("sidecar:\n  certs: {enabled: false}\n  tlsedge: {enabled: true, percent: 100}\n")()
		if install.Sync(world.ctx) {
			t.Fatal("installed with sidecar.yml's certs off")
		}
		if _, err := world.order(device); !tlsTestStatus(err, "503") {
			t.Fatalf("an order with sidecar.yml's certs off answered %v", err)
		}
	}()
	func() {
		defer server.Testing_PushSidecarConfig("sidecar:\n  certs: {enabled: true}\n")()
		if !install.Sync(world.ctx) {
			t.Fatalf("not installed with sidecar.yml's certs on: %q", world.lines)
		}
		if result, err := world.order(device); err != nil || result.State != sidecar.TlsCertStateQueued {
			t.Fatalf("an order with sidecar.yml's certs on: %+v, %v", result, err)
		}
	}()
	func() {
		defer server.Testing_PushSidecarConfig("sidecar: {}\n")()
		if install.Sync(world.ctx) {
			t.Fatal("still installed once sidecar.yml names no certs switch")
		}
		if _, err := world.order(device); !tlsTestStatus(err, "503") {
			t.Fatalf("an order once sidecar.yml names no certs switch answered %v", err)
		}
	}()
}

// api's own scope source takes a device's Team scope only from the verified projection (§13.8; owner decision 678),
// so a state that carries none withholds every set: an install with no ScopeOf grants a device of the implicit
// document nothing on such a state and writes no row, where the fixture's scope source, standing for a projection
// that places the device in no scope, queues the same order.
func TestTlsCertsInstallWithholdsEverySetWithoutTheProjection(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme")
	device := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	network.load()
	if snapshot, _ := world.states.State(network.networkId); snapshot == nil || snapshot.Config != nil {
		t.Fatal("the fixture's state is not one with no projection")
	}
	settings := DefaultTlsCertsInstallSettings()
	settings.SubjectLoadWait = 0
	install := NewTlsCertsInstall(&TlsCertsInstallDeps{
		SwitchOn: func() bool {
			return true
		},
		ReadConfigFile: func(name string) ([]byte, error) {
			return world.certsConfig, nil
		},
		Gate: func(ctx context.Context) (*TlsCertsGate, error) {
			return &TlsCertsGate{Host: world.host.ServiceHost(), States: world.states, Abuse: world.abuse}, nil
		},
		Store: world.store,
		Names: func(ctx context.Context, networkId sidecar.Id, root string, allocate bool) (string, []string, error) {
			return world.labels[networkId], world.aliases[networkId], nil
		},
		LogStates: world.logStates,
	}, settings)
	defer install.Close()
	if !install.Sync(world.ctx) {
		t.Fatalf("not installed: %q", world.lines)
	}
	if _, err := world.order(device); !tlsTestStatus(err, "403") {
		t.Fatalf("an order on a state with no projection answered %v", err)
	}
	if rows := world.store.Rows(); len(rows) != 0 {
		t.Fatalf("%d rows written with no projection", len(rows))
	}

	install.Close()
	world.on = true
	if !world.install.Sync(world.ctx) {
		t.Fatalf("the fixture's install: %q", world.lines)
	}
	if result, err := world.order(device); err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("the same order through the fixture's scope source: %+v, %v", result, err)
	}
}

// TLS-M6-03: a Team scope's device orders its scope's pair alone, granted by its scope's hosts; its CSR for the
// network's pair is refused, as a network device's CSR for a scope's pair is; and a member scope's device that is no
// consented device of the member is granted nothing. An unloaded ownership projection withholds every set.
func TestTlsCertsInstallSubjectGivesAScopeDeviceItsScopePairAlone(t *testing.T) {
	world := newTlsInstallTestWorld(t)
	network := world.network("acme", "shop")
	scoped := network.device([]string{"app.team", "tls/443/app.team"}, tlsInstallTestPublish...)
	networkDevice := network.device(tlsInstallTestImplicitTargets, tlsInstallTestPublish...)
	unconsented := network.device([]string{"app.crew", "tls/443/app.crew"}, tlsInstallTestPublish...)
	scopedMail := network.device([]string{"smtp/25/mx.team"}, protocol.AclAction_ACL_ACTION_LISTEN)
	wrongMail := network.device([]string{"smtp/25/mx"}, protocol.AclAction_ACL_ACTION_LISTEN)
	network.load()
	world.scopes[scopedMail.sidecarId] = sidecar.AclScope{Label: "team"}
	world.scopes[wrongMail.sidecarId] = sidecar.AclScope{Label: "team"}
	world.scopes[scoped.sidecarId] = sidecar.AclScope{Label: "team"}
	world.scopes[unconsented.sidecarId] = sidecar.AclScope{Label: "crew", MemberId: sidecar.NewId()}
	world.on = true
	if !world.install.Sync(world.ctx) {
		t.Fatalf("not installed: %q", world.lines)
	}

	scopeSet, err := sidecar.TlsIdentifierSet(tlsTestRoot, "acme", "team", nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := TlsCertOrder(world.ctx, scoped.token, world.orderArgs(scoped, scopeSet))
	if err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("the scope device's order for its scope's pair: %+v, %v", result, err)
	}
	if _, err := TlsCertOrder(world.ctx, scoped.token, world.orderArgs(scoped, scoped.identifierSet)); err == nil || tlsTestStatus(err, "503") {
		t.Fatalf("the scope device's order for the network's pair answered %v", err)
	}
	if _, err := TlsCertOrder(world.ctx, networkDevice.token, world.orderArgs(networkDevice, scopeSet)); err == nil || tlsTestStatus(err, "503") {
		t.Fatalf("a network device's order for a scope's pair answered %v", err)
	}
	// the network device's own set, its aliases' pairs beside its label's, is what it orders
	if result, err := world.order(networkDevice); err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("the network device's order: %+v, %v", result, err)
	}
	if _, err := world.order(unconsented); !tlsTestStatus(err, "403") {
		t.Fatalf("an unconsented member scope device's order answered %v", err)
	}
	if result, err := TlsCertOrder(world.ctx, scopedMail.token, world.orderArgs(scopedMail, scopeSet)); err != nil || result.State != sidecar.TlsCertStateQueued {
		t.Fatalf("mail in its own scope: %+v, %v", result, err)
	}
	if _, err := TlsCertOrder(world.ctx, wrongMail.token, world.orderArgs(wrongMail, scopeSet)); !tlsTestStatus(err, "403") {
		t.Fatalf("the network MX grant gave a scoped certificate: %v", err)
	}
	if rows := world.store.Rows(); len(rows) != 3 {
		t.Fatalf("%d rows for three granted orders", len(rows))
	}
}

// The subject's set: a scope device's scope pair alone, whatever aliases say, and a network device's label pair
// with each alias's pair beside it.
func TestTlsCertSubjectIdentifierSet(t *testing.T) {
	scoped, err := tlsCertSubjectIdentifierSet(tlsTestRoot, "acme", sidecar.AclScope{Label: "team"}, true, []string{"shop"})
	if err != nil || !slices.Equal(scoped, []string{"*.team.acme." + tlsTestRoot, "team.acme." + tlsTestRoot}) {
		t.Fatalf("a scope device's set: %v, %v", scoped, err)
	}
	networkSet, err := tlsCertSubjectIdentifierSet(tlsTestRoot, "acme", sidecar.AclScope{}, false, []string{"shop"})
	if err != nil || !slices.Equal(networkSet, []string{"*.acme." + tlsTestRoot, "*.shop." + tlsTestRoot, "acme." + tlsTestRoot, "shop." + tlsTestRoot}) {
		t.Fatalf("a network device's set: %v, %v", networkSet, err)
	}
	if _, err := tlsCertSubjectIdentifierSet(tlsTestRoot, "acme", sidecar.AclScope{}, true, nil); err == nil {
		t.Fatal("a scope with no label gave a set")
	}
	if scope, scoped := tlsCertScopeOf(nil, sidecar.NewId()); !scoped || scope.Label != "" {
		t.Fatal("a missing projection must withhold every identifier set")
	}
}
