package controller

// certs' install in api (QD-846, question tls-m5-17-certs-host-install; QD-847;
// §13.8, §13.15): what makes §13.15's /tls routes reachable in a running api,
// behind sidecar.yml's certs switch. While the switch is off, absent or
// unreadable on a first read, nothing is built and every /tls route answers
// 503, as a process with nothing installed does (SetTlsCerts). While it is on,
// api holds:
//
//   - the engine, certsservice.CertsService on certs.yml's settings, with no
//     DNS client and no ACME client: a route writes or reads a row, and only
//     taskworker's chains reach a zone or a CA (work.InstallTlsCertChains);
//   - the Postgres store, model.NewCertsStore;
//   - the certs authenticator, the process's service token verifier for aud
//     certs;
//   - the subject, read from the caller's network's newest verified projection
//     through sidecar.AclGateView over the process's gate cache (C-09).
//
// The subject of an order, from the token's network and sidecar and never the
// body:
//
//	identity key   the key the projection admits the sidecar under, by its
//	               SidecarAdmit or the Genesis for a network's first device;
//	               none for a sidecar it does not admit, has revoked or has
//	               parked, which is then granted nothing
//	grant          a §8 smtp/ grant, listen on smtp/25/mx, or a §8 tls/ grant:
//	               AclGateView.PublishGrant answering a grant for one of the
//	               names the network's rules publish (AclState.PublishedNames),
//	               in either app mode. A name the rules write as a glob, as
//	               the implicit document's dns:* does, is asked as one host the
//	               glob names, so the answer is the gate's own for a
//	               registration of that host. A network-level device is
//	               granted by its one-label hosts, and a Team scope's device
//	               by its own scope's hosts alone (TLS-M6-03), so a device
//	               granted only on a scope host holds no network set
//	program share  §13.9's program hosts take no grant: a member's own scope's
//	               device that may serve their shares there, by the gates' own
//	               evidence (AclGateSnapshot.ProgramShareEvidence), is granted
//	               the scope's pair in a network verified and not suspended.
//	               The pair opens no listener by itself. A sharing member's
//	               device with no scope and no grant stays refused, and is
//	               told what an admin gives it (TlsCertSubject.NeedsScope)
//	identifier set sidecar.TlsIdentifierSet over certs.yml's root, the
//	               network's label and its live aliases
//	               (model.GetNetworkTlsCertNames), the set POST /dns/key-record
//	               attests; a granted network with no label yet takes one,
//	               §12.5's first need at an order. A scope device's set is its
//	               scope's pair alone, and a member scope's only for its
//	               member's consented devices (owner decisions 40, 58, 126),
//	               the scope read from the signed ownership rows by ScopeOf.
//
// A network that keeps its own log (model.NetworkLogStates; owner decision 816)
// has no projection here. Any active sidecar of it, bound to the token's client,
// orders for the network's own set once the network is verified, its identity
// key the one the client's binding names (§5.15, D-TLS-16), and no grant is
// read; a Team scope is proved by nothing here, so no scope's set is given.
//
// Anything the projection, §21's standing or Postgres cannot answer is an
// error, which the route answers 503: a network whose state or standing is not
// loaded yet is asked for and waited on for SubjectLoadWait. A halted network is
// granted nothing.
//
// api hosts no gate cache of its own yet, so the default builds this install's:
// sidecar.AclGateCache over the first metadata cluster of vault's
// file-clusters-api.yml and the host's Redis (sidecar.AclGateDirectSource),
// following {acl_<networkId>}v. A process that comes to host the one cache
// passes it in (TlsCertsInstallDeps.Gate). A missing certs.yml or
// file-clusters-api.yml leaves certs uninstalled, said once in the log by the
// file's name, and is looked for again at each step of the switch's install.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/certsservice"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

const (
	// certs.yml under config/<env>.
	TlsCertsConfigFileName = "certs.yml"
	// The block whose cluster credentials api's gate cache reads proj/ and
	// projrows/ with: file-clusters-api.yml (plan-OPS-small-readings #7).
	tlsCertsFileClustersService = "api"
	// The receiver's listen grant, §8's smtp/ grant for a network's own mail.
	tlsCertsMailListenName = "smtp/25/mx"
	// The port a publish is asked at where a network's log is at home.
	tlsCertsHomePort = 443
	// What a glob in a published host is asked as: one host the glob names.
	tlsCertsGlobHostFill = "x"
)

var (
	// The projection, the standing or the names cannot answer for the caller
	// now. The route answers 503 and the device asks again.
	ErrTlsCertSubjectUnavailable = errors.New("the certificate subject cannot be read")
	// What the install is built from is missing or refused. The text names the
	// file or the part, never a value read from one.
	ErrTlsCertsInstall = errors.New("certs is not installed")
)

// What the subject reads of the process's gate cache: sidecar.AclGateCache's
// methods.
type TlsCertsGateStates interface {
	// The network's verified state, with no I/O.
	State(networkId sidecar.Id) (*sidecar.AclGateSnapshot, sidecar.AclGateStatus)
	// Asks for the network's load, without blocking.
	Changed(networkId sidecar.Id)
	// Runs callback after each new snapshot is installed, until the returned call.
	AddInstallCallback(callback sidecar.AclGateInstallFunction) (remove func())
}

var _ TlsCertsGateStates = (*sidecar.AclGateCache)(nil)

// Tunables of api's certs install.
type TlsCertsInstallSettings struct {
	// How the install follows sidecar.yml's certs switch.
	Switch *server.SidecarSwitchInstallSettings
	// How long an order waits for the gate cache to load its network's state
	// before the route answers unavailable. A request waits on it, so it stays
	// well under the lb's 30 s; a load that takes longer lands for the device's
	// retry. Non-positive waits none.
	SubjectLoadWait time.Duration
}

func DefaultTlsCertsInstallSettings() *TlsCertsInstallSettings {
	return &TlsCertsInstallSettings{
		Switch:          server.DefaultSidecarSwitchInstallSettings(),
		SubjectLoadWait: 5 * time.Second,
	}
}

// The gate half of the install: the host, the process's gate cache and §21's
// standing, for as long as certs is installed.
type TlsCertsGate struct {
	// Redis for the budget's reads, the service token authenticator and the
	// clock. Required.
	Host *sidecar.ServiceHost
	// The process's gate cache. Required.
	States TlsCertsGateStates
	// §21.7's standing. nil has loaded no network, so every order waits.
	Abuse sidecar.AbuseGate
	// Releases what the gate holds, when certs is removed. May be nil.
	Close func()
}

// What the install is built from. Each nil takes api's own.
type TlsCertsInstallDeps struct {
	// Whether sidecar.yml's certs switch reads on. nil: this process's reader.
	SwitchOn func() bool
	// A file of config/<env> by name. nil: this process's config mount.
	ReadConfigFile func(name string) ([]byte, error)
	// The gate half, built when the switch turns on. nil: a cache of this
	// install's own over file-clusters-api.yml's first metadata cluster.
	Gate func(ctx context.Context) (*TlsCertsGate, error)
	// The rows. nil: model.NewCertsStore on this process's Postgres, in a
	// binary that links MG5.
	Store certsservice.CertsStore
	// A network's label in root and its live aliases; allocate gives a network
	// with no label one. nil: model.GetNetworkTlsCertNames.
	Names func(ctx context.Context, networkId sidecar.Id, root string, allocate bool) (label string, aliases []string, err error)
	// The Team scope a sidecar's device holds its certificate in, read from
	// the network's verified state, false for a network-level device
	// (TLS-M6-03). nil reads the signed ownership rows.
	ScopeOf func(snapshot *sidecar.AclGateSnapshot, sidecarId sidecar.Id) (sidecar.AclScope, bool)
	// Where a check of the network reads its rules: states, or a source that
	// says its log is at home. nil: model.NetworkLogStates.
	LogStates func(ctx context.Context, networkId server.Id, states sidecar.AclContractStateSource) (sidecar.AclContractStateSource, error)
	// The identity the client's binding names. nil: model.GetSidecarIdentityByClient.
	ClientIdentity func(ctx context.Context, networkId server.Id, clientId server.Id) *model.SidecarIdentityView
}

// The same signed ownership projection used by the device when it chooses its requested SANs.
func tlsCertScopeOf(snapshot *sidecar.AclGateSnapshot, sidecarId sidecar.Id) (sidecar.AclScope, bool) {
	if snapshot == nil || snapshot.Config == nil {
		return sidecar.AclScope{}, true
	}
	return snapshot.Config.TeamScopeForDevice(sidecarId)
}

// api's certs install as server.SidecarSwitchInstall drives it: nothing is
// built until a step finds the switch on. deps and settings may be nil.
func NewTlsCertsInstall(deps *TlsCertsInstallDeps, settings *TlsCertsInstallSettings) *server.SidecarSwitchInstall {
	if deps == nil {
		deps = &TlsCertsInstallDeps{}
	}
	if settings == nil {
		settings = DefaultTlsCertsInstallSettings()
	}
	switchOn := deps.SwitchOn
	if switchOn == nil {
		switchOn = func() bool {
			return server.CurrentSidecarConfig().Certs()
		}
	}
	return server.NewSidecarSwitchInstall("certs", switchOn, func(ctx context.Context) (func(), error) {
		return buildTlsCerts(ctx, deps, settings)
	}, settings.Switch)
}

// Starts api's certs install: /tls routes serve while sidecar.yml's certs
// switch is on and what they run on is there, and answer 503 otherwise. It
// follows the switch until ctx ends or the returned call, then removes what it
// installed; the call returns once it has.
func InstallTlsCerts(ctx context.Context) func() {
	install := NewTlsCertsInstall(nil, nil)
	runCtx, cancel := context.WithCancel(ctx)
	var lifetime sync.WaitGroup
	lifetime.Go(func() {
		server.HandleError(func() {
			install.Run(runCtx)
		})
	})
	return func() {
		cancel()
		lifetime.Wait()
	}
}

// certs.yml's bytes from this process's config mount. An error names the file.
func readTlsCertsConfigFile(name string) ([]byte, error) {
	data, err := server.ReadSidecarInstallFile(server.Config, "config", name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTlsCertsInstall, err)
	}
	return data, nil
}

// The gate half over vault's file-clusters-api.yml: a host on its clusters, a
// gate cache on the first metadata cluster that follows {acl_}v on the host's
// Redis, and §21's standing over this process's hard deny snapshot. An error
// names the file or the part and nothing the file holds.
func tlsCertsGateFromVault(ctx context.Context) (*TlsCertsGate, error) {
	clusters, err := server.LoadFileClusters(ctx, tlsCertsFileClustersService, nil)
	if err != nil {
		// the cause may quote the file, which holds credentials: it is not passed on
		if errors.Is(err, server.ErrResourceNotFound) && !errors.Is(err, server.ErrResourceUnavailable) {
			return nil, fmt.Errorf("%w: vault holds no file-clusters-%s.yml, the first metadata cluster the gate cache reads", ErrTlsCertsInstall, tlsCertsFileClustersService)
		}
		return nil, fmt.Errorf("%w: vault's file-clusters-%s.yml did not load", ErrTlsCertsInstall, tlsCertsFileClustersService)
	}
	abuse := model.NewAbuseGate(ctx, abuseHardDeny.Load(), nil)
	host := sidecarhost.NewServiceHost(ctx, &sidecarhost.ServiceHostOptions{
		Blobs: clusters,
		Abuse: abuse,
	})
	// every serving process's cache, §16.6's spend check with it: without that no publish a person approved is in force
	// here, and its device's order would be refused
	cache, closeCache, err := sidecarhost.WatchAclGate(ctx, host, nil, nil)
	if err != nil {
		// with no events the cache would learn of no change
		abuse.Close()
		clusters.Close()
		return nil, fmt.Errorf("%w: the gate cache cannot watch {acl_}v: %v", ErrTlsCertsInstall, err)
	}
	return &TlsCertsGate{
		Host:   host,
		States: cache,
		Abuse:  abuse,
		Close: func() {
			closeCache()
			abuse.Close()
			clusters.Close()
		},
	}, nil
}

// Builds what the routes run on and installs it; the returned call removes
// it. See the file header.
func buildTlsCerts(ctx context.Context, deps *TlsCertsInstallDeps, settings *TlsCertsInstallSettings) (uninstall func(), err error) {
	store := deps.Store
	names := deps.Names
	if store == nil || names == nil {
		if !server.SidecarMg2Linked() || !server.SidecarMg5Linked() {
			return nil, fmt.Errorf("%w: this binary links no dns or tls tables (MG2, MG5)", ErrTlsCertsInstall)
		}
	}
	if store == nil {
		store = model.NewCertsStore(nil)
	}
	if names == nil {
		names = func(ctx context.Context, networkId sidecar.Id, root string, allocate bool) (string, []string, error) {
			return model.GetNetworkTlsCertNames(ctx, server.Id(networkId), root, allocate)
		}
	}
	readConfigFile := deps.ReadConfigFile
	if readConfigFile == nil {
		readConfigFile = readTlsCertsConfigFile
	}
	data, err := readConfigFile(TlsCertsConfigFileName)
	if err != nil {
		return nil, err
	}
	config, err := server.ParseCertsConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTlsCertsInstall, err)
	}
	buildGate := deps.Gate
	if buildGate == nil {
		buildGate = tlsCertsGateFromVault
	}
	gate, err := buildGate(ctx)
	if err != nil {
		return nil, err
	}
	closeGate := func() {
		if gate != nil && gate.Close != nil {
			gate.Close()
		}
	}
	if gate == nil || gate.Host == nil || gate.Host.Authenticator == nil || gate.States == nil {
		closeGate()
		return nil, fmt.Errorf("%w: no host, authenticator or gate cache", ErrTlsCertsInstall)
	}
	// no DNS client and no ACME client: api's routes reach no zone and no CA
	service, err := certsservice.NewCertsService(ctx, gate.Host, store, nil, nil, config.Settings)
	if err != nil {
		closeGate()
		return nil, fmt.Errorf("%w: the engine: %w", ErrTlsCertsInstall, err)
	}
	scopeOf := deps.ScopeOf
	if scopeOf == nil {
		scopeOf = tlsCertScopeOf
	}
	logStates := deps.LogStates
	if logStates == nil {
		logStates = model.NetworkLogStates
	}
	clientIdentity := deps.ClientIdentity
	if clientIdentity == nil {
		clientIdentity = model.GetSidecarIdentityByClient
	}
	source := &tlsCertSubjectSource{
		root:           config.Settings.RootDomain,
		states:         gate.States,
		view:           sidecar.NewAclGateView(gate.States, gate.Abuse, nil),
		abuse:          gate.Abuse,
		names:          names,
		scopeOf:        scopeOf,
		logStates:      logStates,
		clientIdentity: clientIdentity,
		admin: func(ctx context.Context, networkId server.Id, sidecarId server.Id) (bool, error) {
			_, admin, err := model.ConfigReseedAdminSidecar(ctx, networkId, sidecarId)
			return admin, err
		},
		settings: settings,
	}
	installed := &TlsCertsDeps{
		Service:       service,
		Store:         store,
		Authenticator: gate.Host.Authenticator,
		Subject:       source.subject,
	}
	SetTlsCerts(installed)
	// the custom-domain routes on the same gate (TLS-M6-05); QD-175's challenge writes need certs' DNS client,
	// which api does not hold, so its two routes answer 503 here
	var installedCustom *TlsCustomDeps
	if customStore, err := model.NewTlsCustomStore(&model.TlsCustomStoreOptions{Roots: []string{config.Settings.RootDomain}}); err == nil {
		installedCustom = &TlsCustomDeps{
			Store:           customStore,
			Caller:          source.customCaller,
			Roots:           []string{config.Settings.RootDomain},
			OrderRetryAfter: config.Settings.OrderRetryAfter,
		}
		SetTlsCustom(installedCustom)
	}
	return func() {
		// only this install's deps: a later install's stay
		tlsCertsDeps.CompareAndSwap(installed, nil)
		if installedCustom != nil {
			tlsCustomDeps.CompareAndSwap(installedCustom, nil)
		}
		closeGate()
	}, nil
}

// A custom route's caller from the projection (TLS-M6-05; 17.2.6's orderer): the identity key the projection admits
// the token's sidecar under, its §8 publish grants on any port of an owner label, and whether its user is an Owner
// or Admin of the network (model.ConfigReseedAdminSidecar's reading). A sidecar the projection does not admit holds
// no grant, so every route refuses it. In a network whose log is at home the caller is subject's: its verified
// network's active sidecar, publishing at any of the network's own hosts as every gate lets it there (D-TLS-16; owner
// decision 816), and no mail policy's receiver, since nothing here proves one.
func (self *tlsCertSubjectSource) customCaller(ctx context.Context, principal *sidecar.Principal, now time.Time) (*model.TlsCustomCaller, error) {
	if principal == nil || principal.SidecarId == nil {
		return nil, fmt.Errorf("%w: no sidecar", ErrTlsCertSubjectUnavailable)
	}
	networkId := sidecar.Id(principal.NetworkId)
	sidecarId := sidecar.Id(*principal.SidecarId)
	homeView, err := self.homeView(ctx, networkId)
	if err != nil {
		return nil, err
	}
	self.awaitStanding(ctx, principal.NetworkId)
	caller := &model.TlsCustomCaller{
		NetworkId: server.Id(principal.NetworkId),
		ClientId:  server.Id(principal.ClientId),
		SidecarId: server.Id(*principal.SidecarId),
		PublishGranted: func(ownerLabel string) bool {
			return false
		},
	}
	view := self.view
	ports := []int{}
	if homeView != nil {
		identityPublicKey, err := self.homeIdentityKey(ctx, principal)
		if err != nil {
			return nil, err
		}
		if identityPublicKey == nil {
			return caller, nil
		}
		caller.IdentityPublicKey = identityPublicKey
		// membership says the same of every port
		view, ports = homeView, []int{tlsCertsHomePort}
	} else {
		snapshot, err := self.state(ctx, networkId)
		if err != nil {
			return nil, err
		}
		identityPublicKey := tlsCertIdentityKey(snapshot, sidecarId, now)
		if identityPublicKey == nil {
			return caller, nil
		}
		caller.IdentityPublicKey = identityPublicKey
		caller.MailReceiver = func(id server.Id) []byte {
			return self.mailReceiverKey(networkId, sidecar.Id(id))
		}
		for _, name := range snapshot.Acl.PublishedNames(now) {
			if !slices.Contains(ports, name.Port) {
				ports = append(ports, name.Port)
			}
		}
	}
	subject := sidecar.AclSidecarSubject(sidecarId)
	caller.PublishGranted = func(ownerLabel string) bool {
		for _, port := range ports {
			socketName := "tls/" + strconv.Itoa(port) + "/" + ownerLabel
			for _, appMode := range []protocol.AclAppMode{protocol.AclAppMode_ACL_APP_MODE_HTTP, protocol.AclAppMode_ACL_APP_MODE_RAW} {
				grant, decision := view.PublishGrant(networkId, subject, socketName, appMode, now)
				if decision.Allowed && grant != nil {
					return true
				}
			}
		}
		return false
	}
	admin, err := self.admin(ctx, server.Id(principal.NetworkId), server.Id(*principal.SidecarId))
	if err != nil {
		return nil, fmt.Errorf("%w: the caller's standing: %w", ErrTlsCertSubjectUnavailable, err)
	}
	caller.Admin = admin
	return caller, nil
}

// An order's subject from the projection. See the file header. Safe for
// concurrent use.
type tlsCertSubjectSource struct {
	// certs.yml's root, canonical, with no final dot
	root   string
	states TlsCertsGateStates
	view   *sidecar.AclGateView
	// asked at an order's start so a standing not loaded is on its way; may be nil
	abuse   sidecar.AbuseGate
	names   func(ctx context.Context, networkId sidecar.Id, root string, allocate bool) (label string, aliases []string, err error)
	scopeOf func(snapshot *sidecar.AclGateSnapshot, sidecarId sidecar.Id) (sidecar.AclScope, bool)
	// TlsCertsInstallDeps' two
	logStates      func(ctx context.Context, networkId server.Id, states sidecar.AclContractStateSource) (sidecar.AclContractStateSource, error)
	clientIdentity func(ctx context.Context, networkId server.Id, clientId server.Id) *model.SidecarIdentityView
	// whether the sidecar's user is an Owner or Admin of the network
	admin    func(ctx context.Context, networkId server.Id, sidecarId server.Id) (bool, error)
	settings *TlsCertsInstallSettings
}

// The gate's view of a network whose log is at home, nil for one whose log api
// holds, which the cache answers. See the file header.
func (self *tlsCertSubjectSource) homeView(ctx context.Context, networkId sidecar.Id) (*sidecar.AclGateView, error) {
	states, err := self.logStates(ctx, server.Id(networkId), self.states)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTlsCertSubjectUnavailable, err)
	}
	if _, status := states.State(networkId); status != sidecar.AclGateLocalStore {
		return nil, nil
	}
	return sidecar.NewAclGateView(states, self.abuse, nil), nil
}

// The identity key of the principal's sidecar in a network whose log is at
// home: the one its client's binding names, while the identity is active in the
// network and the network is verified; nil otherwise, which grants nothing. An
// error is a read that says nothing.
func (self *tlsCertSubjectSource) homeIdentityKey(ctx context.Context, principal *sidecar.Principal) ([]byte, error) {
	if !server.SidecarMg1Linked() {
		return nil, fmt.Errorf("%w: this binary links no identities (MG1)", ErrTlsCertSubjectUnavailable)
	}
	if self.abuse == nil {
		return nil, fmt.Errorf("%w: no standing is read", ErrTlsCertSubjectUnavailable)
	}
	verified, ok := self.abuse.Verified(principal.NetworkId)
	if !ok {
		return nil, fmt.Errorf("%w: the network's verification is not loaded", ErrTlsCertSubjectUnavailable)
	}
	if !verified {
		return nil, nil
	}
	var identity *model.SidecarIdentityView
	if r := server.HandleError(func() {
		identity = self.clientIdentity(ctx, server.Id(principal.NetworkId), server.Id(principal.ClientId))
	}); r != nil {
		return nil, fmt.Errorf("%w: the client's binding did not read", ErrTlsCertSubjectUnavailable)
	}
	if identity == nil || identity.NetworkId != server.Id(principal.NetworkId) || identity.SidecarId != server.Id(*principal.SidecarId) ||
		identity.Status != model.SidecarIdentityStatusActive || len(identity.IdentityPublicKey) == 0 {
		return nil, nil
	}
	return bytes.Clone(identity.IdentityPublicKey), nil
}

// The ordering desktop can differ from the submitting device. Read fresh
// authority at each use, including a lease extension after waiting for a lock.
// Reject a projection change between the grant and its identity key.
func (self *tlsCertSubjectSource) mailReceiverKey(networkId, receiver sidecar.Id) []byte {
	current, status := self.states.State(networkId)
	if status != sidecar.AclGateLoaded || current == nil || current.Acl == nil || current.Config == nil ||
		!self.view.MayReceiveMailPolicy(networkId, receiver, server.NowUtc()) {
		return nil
	}
	checked, status := self.states.State(networkId)
	if status != sidecar.AclGateLoaded || checked == nil || checked.Acl != current.Acl || checked.Config != current.Config {
		return nil
	}
	return tlsCertIdentityKey(checked, receiver, server.NowUtc())
}

// TlsCertsDeps.Subject.
func (self *tlsCertSubjectSource) subject(ctx context.Context, principal *sidecar.Principal, now time.Time) (*TlsCertSubject, error) {
	if principal == nil || principal.SidecarId == nil {
		return &TlsCertSubject{}, nil
	}
	networkId := sidecar.Id(principal.NetworkId)
	sidecarId := sidecar.Id(*principal.SidecarId)
	if self.abuse != nil {
		// a standing not loaded starts loading while the state is read
		self.abuse.Standing(principal.NetworkId)
	}
	homeView, err := self.homeView(ctx, networkId)
	if err != nil {
		return nil, err
	}
	self.awaitStanding(ctx, principal.NetworkId)
	if homeView != nil {
		return self.homeSubject(ctx, homeView, principal, now)
	}
	snapshot, err := self.state(ctx, networkId)
	if err != nil {
		return nil, err
	}
	identityPublicKey := tlsCertIdentityKey(snapshot, sidecarId, now)
	if identityPublicKey == nil {
		// no sidecar of the network the projection admits now: granted nothing
		return &TlsCertSubject{}, nil
	}
	// TLS-M6-03: a Team scope's device holds only its scope's pair, and a member scope's set goes only to its member's
	// consented devices (owner decisions 40, 58, 126); a scope device is granted nothing for the network's own set
	scope, scoped := self.scopeOf(snapshot, sidecarId)
	if scoped && (scope.Label == "" || scope.MemberId != (sidecar.Id{}) && !snapshot.Acl.ConsentedFor(sidecarId, scope.MemberId) &&
		!snapshot.Acl.EnclavePublishesFor(sidecarId, scope.MemberId, now)) {
		return &TlsCertSubject{IdentityPublicKey: identityPublicKey}, nil
	}
	granted, err := self.granted(snapshot, networkId, sidecarId, scope, scoped, now)
	if err != nil {
		return nil, err
	}
	if !granted && scoped {
		if granted, err = self.sharesPrograms(snapshot, networkId, sidecarId, scope, now); err != nil {
			return nil, err
		}
	}
	if !granted {
		return &TlsCertSubject{IdentityPublicKey: identityPublicKey, NeedsScope: !scoped && tlsCertMayShare(snapshot, networkId, sidecarId, now)}, nil
	}
	return self.grantedSubject(ctx, networkId, identityPublicKey, scope, scoped)
}

// A gate that can wait for a network's standing, as api's own can (model.NetworkAbuseGate).
type tlsCertStandingWait interface {
	AwaitStanding(ctx context.Context, networkId connect.Id) (sidecar.AbuseStanding, bool)
}

// Gives a standing that is still loading SubjectLoadWait to come, as state gives the network's rules: the first order of a
// network is the first question about it in this process, and no refusal.
func (self *tlsCertSubjectSource) awaitStanding(ctx context.Context, networkId connect.Id) {
	gate, waits := self.abuse.(tlsCertStandingWait)
	if !waits || self.settings.SubjectLoadWait <= 0 {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, self.settings.SubjectLoadWait)
	defer cancel()
	gate.AwaitStanding(waitCtx, networkId)
}

// The subject in a network whose log is at home. See the file header.
func (self *tlsCertSubjectSource) homeSubject(ctx context.Context, view *sidecar.AclGateView, principal *sidecar.Principal, now time.Time) (*TlsCertSubject, error) {
	networkId := sidecar.Id(principal.NetworkId)
	identityPublicKey, err := self.homeIdentityKey(ctx, principal)
	if err != nil {
		return nil, err
	}
	if identityPublicKey == nil {
		return &TlsCertSubject{}, nil
	}
	decision := view.MayListen(networkId, sidecar.AclSidecarSubject(sidecar.Id(*principal.SidecarId)), sidecar.AclSocketName{PublicName: tlsCertsMailListenName}, now)
	if err := tlsCertUnloaded(decision); err != nil {
		return nil, err
	}
	if !decision.Allowed {
		// a halted network
		return &TlsCertSubject{IdentityPublicKey: identityPublicKey}, nil
	}
	return self.grantedSubject(ctx, networkId, identityPublicKey, sidecar.AclScope{}, false)
}

// A granted sidecar's subject: its key and the set it orders for.
func (self *tlsCertSubjectSource) grantedSubject(ctx context.Context, networkId sidecar.Id, identityPublicKey []byte, scope sidecar.AclScope, scoped bool) (*TlsCertSubject, error) {
	label, aliases, err := self.names(ctx, networkId, self.root, true)
	if err != nil {
		return nil, fmt.Errorf("%w: the network's names: %w", ErrTlsCertSubjectUnavailable, err)
	}
	if label == "" {
		return nil, fmt.Errorf("%w: the network has no label", ErrTlsCertSubjectUnavailable)
	}
	identifierSet, err := tlsCertSubjectIdentifierSet(self.root, label, scope, scoped, aliases)
	if err != nil {
		return nil, fmt.Errorf("%w: the network's names give no identifier set", ErrTlsCertSubjectUnavailable)
	}
	return &TlsCertSubject{
		IdentifierSet:     identifierSet,
		IdentityPublicKey: identityPublicKey,
		Granted:           true,
	}, nil
}

// §13.8's set for the subject (TLS-M6-03): a scope device's scope pair alone, whatever aliases say, and a
// network-level device's network pair with each live alias's pair beside it, which §12 answers once a device holds
// it (DnsAliasCertifiedInTx at the issue). certs takes a CSR only for exactly this set (certsCheckCsr), so a scope
// device's CSR for the network pair, and a network device's for a scope's, are refused.
func tlsCertSubjectIdentifierSet(root string, label string, scope sidecar.AclScope, scoped bool, aliases []string) ([]string, error) {
	if scoped {
		if scope.Label == "" {
			return nil, sidecar.ErrTlsIdentifierSet
		}
		return sidecar.TlsIdentifierSet(root, label, scope.Label, nil)
	}
	return sidecar.TlsIdentifierSet(root, label, "", aliases)
}

// The network's loaded state, asking the cache to load it when it holds none
// and waiting for the install for SubjectLoadWait.
func (self *tlsCertSubjectSource) state(ctx context.Context, networkId sidecar.Id) (*sidecar.AclGateSnapshot, error) {
	loaded := func() *sidecar.AclGateSnapshot {
		snapshot, status := self.states.State(networkId)
		if status != sidecar.AclGateLoaded || snapshot == nil || snapshot.Acl == nil {
			return nil
		}
		return snapshot
	}
	if snapshot := loaded(); snapshot != nil {
		return snapshot, nil
	}
	installed := make(chan struct{})
	var installOnce sync.Once
	// registered before the ask, so an install the ask starts is never missed
	remove := self.states.AddInstallCallback(func(installedNetworkId sidecar.Id, snapshot *sidecar.AclGateSnapshot) {
		if installedNetworkId == networkId {
			installOnce.Do(func() {
				close(installed)
			})
		}
	})
	defer remove()
	self.states.Changed(networkId)
	// an install between the first read and the registration is in the state now
	if snapshot := loaded(); snapshot != nil {
		return snapshot, nil
	}
	if 0 < self.settings.SubjectLoadWait {
		select {
		case <-installed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(self.settings.SubjectLoadWait):
		}
	}
	if snapshot := loaded(); snapshot != nil {
		return snapshot, nil
	}
	return nil, fmt.Errorf("%w: the gate cache holds no verified state of the network", ErrTlsCertSubjectUnavailable)
}

// The identity key the state admits the sidecar under now, nil for a sidecar
// it never admitted, has revoked or has parked: its SidecarAdmit's, or the
// Genesis's for the network's first device. An agents' enclave has it while a
// publish grant of its own stands.
func tlsCertIdentityKey(snapshot *sidecar.AclGateSnapshot, sidecarId sidecar.Id, now time.Time) []byte {
	if !snapshot.Acl.Admitted(sidecarId) && !snapshot.Acl.EnclavePublishes(sidecarId, now) {
		return nil
	}
	view := snapshot.Acl.View()
	if view == nil || view.Parked(sidecarId) {
		return nil
	}
	if admission := view.Sidecar(sidecarId); admission != nil && admission.Row != nil {
		if identityPublicKey := admission.IdentityKey; len(identityPublicKey) != 0 {
			return bytes.Clone(identityPublicKey)
		}
	}
	if genesis := view.Genesis(); genesis != nil && bytes.Equal(genesis.GetOwnerSidecarId(), sidecarId.Bytes()) {
		if identityPublicKey := genesis.GetOwnerIdentityPublicKey(); len(identityPublicKey) != 0 {
			return bytes.Clone(identityPublicKey)
		}
	}
	return nil
}

// An error for a refusal that says nothing of the subject: a state or a
// standing the view has not loaded.
func tlsCertUnloaded(decision sidecar.AclDecision) error {
	if !decision.Allowed && decision.Reason == sidecar.AclReasonNoState {
		return fmt.Errorf("%w: the gate's view of the network is not loaded", ErrTlsCertSubjectUnavailable)
	}
	return nil
}

// Whether the Team lets the sidecar's member share programs, whatever
// certificate the device may hold: the member of a device with no scope keeps
// none of the network's own set for it (§13.9).
func tlsCertMayShare(snapshot *sidecar.AclGateSnapshot, networkId sidecar.Id, sidecarId sidecar.Id, now time.Time) bool {
	evidence := snapshot.ProgramShareEvidence(networkId, sidecarId, now)
	if evidence == nil {
		return false
	}
	label, err := sidecar.ProgramCommunityShareHost(evidence.Member, sidecar.StorageStoreRef{Mode: sidecar.StorageModeHosted}, nil)
	return err == nil && evidence.Holds(label)
}

// Whether the sidecar may serve its member's program shares under the scope at
// now (the file header's program share row): the gates' own evidence for the
// host, and §13.9's verified network in good standing.
func (self *tlsCertSubjectSource) sharesPrograms(snapshot *sidecar.AclGateSnapshot, networkId sidecar.Id, sidecarId sidecar.Id, scope sidecar.AclScope, now time.Time) (bool, error) {
	evidence := snapshot.ProgramShareEvidence(networkId, sidecarId, now)
	if evidence == nil || evidence.Scope != scope {
		return false, nil
	}
	label, err := sidecar.ProgramCommunityShareHost(evidence.Member, sidecar.StorageStoreRef{Mode: sidecar.StorageModeHosted}, nil)
	if err != nil || !evidence.Holds(label+"."+scope.Label) {
		return false, nil
	}
	if self.abuse == nil {
		return false, fmt.Errorf("%w: the network's standing is not loaded", ErrTlsCertSubjectUnavailable)
	}
	standing, standingLoaded := self.abuse.Standing(connect.Id(networkId))
	verified, verifiedLoaded := self.abuse.Verified(connect.Id(networkId))
	if !standingLoaded || !verifiedLoaded {
		return false, fmt.Errorf("%w: the network's standing is not loaded", ErrTlsCertSubjectUnavailable)
	}
	return verified && standing.Known() && standing != sidecar.AbuseStandingSuspended, nil
}

// Whether the gate holds an active smtp/ or tls/ grant of the network for the
// sidecar at now (the file header's grant row). An error is a refusal that
// says nothing of the grant: a state or a standing the view has not loaded.
func (self *tlsCertSubjectSource) granted(snapshot *sidecar.AclGateSnapshot, networkId sidecar.Id, sidecarId sidecar.Id, scope sidecar.AclScope, scoped bool, now time.Time) (bool, error) {
	subject := sidecar.AclSidecarSubject(sidecarId)
	mailName := tlsCertsMailListenName
	if scoped {
		mailName += "." + scope.Label
	}
	decision := self.view.MayListen(networkId, subject, sidecar.AclSocketName{PublicName: mailName}, now)
	if err := tlsCertUnloaded(decision); err != nil {
		return false, err
	}
	if decision.Allowed {
		return true, nil
	}
	for _, name := range snapshot.Acl.PublishedNames(now) {
		// a network-level device's set rides its one-label hosts, and a scope device's its own scope's hosts alone
		// (TLS-M6-03), so neither is granted its set by the other's grant
		if _, hostScope, scopeHost := strings.Cut(name.Host, "."); scopeHost != scoped || scoped && hostScope != scope.Label {
			continue
		}
		host := strings.ReplaceAll(name.Host, "*", tlsCertsGlobHostFill)
		socketName := "tls/" + strconv.Itoa(name.Port) + "/" + host
		for _, appMode := range []protocol.AclAppMode{protocol.AclAppMode_ACL_APP_MODE_HTTP, protocol.AclAppMode_ACL_APP_MODE_RAW} {
			grant, decision := self.view.PublishGrant(networkId, subject, socketName, appMode, now)
			if err := tlsCertUnloaded(decision); err != nil {
				return false, err
			}
			if decision.Allowed && grant != nil {
				return true, nil
			}
		}
	}
	return false, nil
}
