//go:build sidecar_pending

package controller

// A certificate's subject in a network whose log is at home: the binding of its sidecar (MG1) says who it is, since api
// holds no log that would. tls_certs_home_release_test.go has the answers of a binary without that table.

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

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
