//go:build sidecar_pending

package handlers

// The sockets block's listen facts end to end over api's real internal routes and Postgres, the scope labels read where
// api's process reads them: a gate cache over the direct source of its own store (sidecarhost.WatchAclGate,
// model.DnsScopeLabelSourceOf, as controller.installApiProjection makes them), never a source a test puts in its place.
// A network that keeps its own log (owner decision 816) has none in that store, so its labels are never read there.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/mxedgeservice"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecarhost"
)

const internalGateListenFactsTestRoot = "sidecar.example"

// An issued certificate of the network's for sidecarId, naming the network's own pair.
func testInternalGateNetworkCert(t testing.TB, world *internalGateTestWorld, networkId server.Id, sidecarId server.Id) {
	t.Helper()
	label, err := model.EnsureNetworkLabel(world.ctx, networkId, internalGateListenFactsTestRoot)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	zone := label + "." + internalGateListenFactsTestRoot
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{"*." + zone, zone}}, key)
	if err != nil {
		t.Fatal(err)
	}
	now := server.NowUtc()
	if err := model.NewCertsStore(nil).InsertCert(world.ctx, &sidecar.TlsCertRecord{
		CertId:              sidecar.Id(server.NewId()),
		NetworkId:           sidecar.Id(networkId),
		ClientId:            sidecar.Id(server.NewId()),
		SidecarId:           sidecar.Id(sidecarId),
		IdentifierSetSha256: make([]byte, 32),
		SpkiSha256:          make([]byte, 32),
		Attestation:         []byte("attestation"),
		Csr:                 csr,
		State:               sidecar.TlsCertStateIssued,
		StateTime:           now,
		NotBefore:           now.Add(-time.Hour),
		NotAfter:            now.Add(30 * 24 * time.Hour),
		Serial:              server.NewId().String(),
	}); err != nil {
		t.Fatal(err)
	}
}

// On a network that keeps its own storage, Community's and Pro's without a compute plan, the sockets block decides
// mail and names: api, whose cache holds no log of it, says in the facts that its scope labels are not known here, before
// its cache asked for the log and after it found none. smtp/25/mx, a one-label host and the policy's own host are
// admitted for the network's device; a host in a scope and a scope's mail host are refused, since nothing here can prove
// a scope of such a network. A Team with a device from before it was one, its log not at api yet, gets the same facts,
// and the sockets service, which reads it as hosted by its limits, opens nothing for it. A compute plan's network, whose log api holds, answers 503 until that log is read, and its
// mail stays undecided till then.
func TestSocketsDecideMailAndNamesOfANetworkThatKeepsItsOwnLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		if !server.SidecarMg1Linked() || !server.SidecarMg5Linked() || !server.SidecarMg6Linked() || !server.SidecarMg7Linked() || !server.SidecarMgC1Linked() {
			return
		}
		ctx := tb.Context()
		world := newInternalGateTestWorld(t, 2, 2)
		tb.Cleanup(model.Testing_SetEnforceSidecarLimits(false))
		tb.Cleanup(model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true}))
		// the world's log is at api, in its own store
		hostedId := world.networkId
		tb.Cleanup(model.Testing_SetNetworkLogHasGenesis(func(ctx context.Context, networkId server.Id) (bool, error) {
			return networkId == hostedId, nil
		}))
		now := server.NowUtc()
		communityId, proId, teamId := server.NewId(), server.NewId(), server.NewId()
		for _, networkId := range []server.Id{communityId, proId, teamId, hostedId} {
			model.Testing_CreateNetwork(ctx, networkId, "facts-"+networkId.String(), server.NewId())
			if networkId != communityId {
				model.AddTransferBalance(ctx, &model.TransferBalance{
					NetworkId:             networkId,
					StartTime:             now.Add(-time.Hour),
					EndTime:               now.Add(30 * 24 * time.Hour),
					StartBalanceByteCount: model.Gib,
					BalanceByteCount:      model.Gib,
					NetRevenue:            model.UsdToNanoCents(5),
					Paid:                  true,
					Pro:                   true,
				})
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO mail_network (network_id, create_time) VALUES ($1, $2)`, networkId, now))
			})
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE transfer_balance SET tier = 'team' WHERE network_id = $1`, teamId))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, teamId))
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
				VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', $4)
			`, server.NewId(), teamId, make([]byte, 32), now.Add(-48*time.Hour)))
		})
		model.Testing_SetNetworkComputePlan(ctx, hostedId, sidecarmodel.ComputeTierLevelMini, sidecarmodel.ComputeTierStateActive, now.Add(-time.Hour))

		// api's own cache over its own store, and the scope labels it verifies
		loads := make(chan internalGateCommunityTierLoad, 64)
		gateSettings := sidecar.DefaultAclGateSettings()
		gateSettings.PollInterval = 0
		gateSettings.FailureBackoff = 0
		gateSettings.Log = sidecar.NewNoopLogger()
		gateSettings.OnLoad = func(networkId sidecar.Id, pin *bridge.AuthPin, err error) {
			select {
			case loads <- internalGateCommunityTierLoad{networkId: networkId, pin: pin, err: err}:
			default:
			}
		}
		apiHost := &sidecar.ServiceHost{
			Redis: sidecartest.NewFakeRedis(world.ctx, world.world.Clock(), nil, nil, nil),
			Blobs: world.blobs,
			Clock: world.world.Clock(),
		}
		apiCache, closeApiCache, err := sidecarhost.WatchAclGate(world.ctx, apiHost, nil, gateSettings)
		if err != nil {
			t.Fatal(err)
		}
		defer closeApiCache()
		tb.Cleanup(model.SetDnsScopeLabelSource(model.DnsScopeLabelSourceOf(apiCache)))
		awaitApiLoad := func(networkId server.Id) internalGateCommunityTierLoad {
			t.Helper()
			deadline := time.After(time.Minute)
			for {
				select {
				case load := <-loads:
					if load.networkId == sidecar.Id(networkId) {
						return load
					}
				case <-deadline:
					t.Fatalf("api's cache never loaded %s", networkId)
				}
			}
		}

		// the sockets block's gate and namespaces, as its host makes them
		deps := newInternalGateTestSocketsDeps(tb, world)
		gate, err := socketsservice.NewSocketProjectionGate(world.ctx, &sidecar.ServiceHost{
			Metrics: sidecartest.NewFakeMetrics(nil),
			Quota:   deps.Quota,
		}, deps.Source, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer gate.Close()
		names, err := socketsservice.NewTlsNamespaceHooks(world.ctx, deps.TlsListenFacts, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer names.Close()
		names.SetScopeConsent(gate)
		mail, err := socketsservice.NewSocketSmtpNamespace(mxedgeservice.NewSmtpListenHooks(&mxedgeservice.SmtpListenHooksArgs{Networks: names, Scopes: gate}), gate)
		if err != nil {
			t.Fatal(err)
		}
		view := func(networkId connect.Id) socketsservice.SocketGateView {
			t.Helper()
			deadline := time.After(time.Minute)
			for {
				_, changed := gate.Loads()
				if view, err := gate.View(networkId); err == nil {
					return view
				}
				select {
				case <-changed:
				case <-deadline:
					t.Fatalf("the sockets gate never loaded %s", networkId)
				}
			}
		}

		for name, networkId := range map[string]server.Id{"Community": communityId, "Pro without a compute plan": proId} {
			sidecarId, clientId := connect.NewId(), connect.NewId()
			testInternalGateNetworkCert(tb, world, networkId, server.Id(sidecarId))
			networkView := view(connect.Id(networkId))
			listen := func(name string) error {
				t.Helper()
				registration := &sidecar.SocketRegistration{Name: name, Protocol: "tls", AppMode: "http", GrantExpireMillis: now.Add(time.Hour).UnixMilli()}
				check := &socketsservice.SocketListenCheck{
					NetworkId:        connect.Id(networkId),
					ListenerClientId: clientId,
					SidecarId:        &sidecarId,
					Name:             name,
					Namespace:        sidecar.SocketNamespaceTls,
					Registration:     registration,
					View:             networkView,
				}
				check.Listen = networkView.MayListen(&socketsservice.SocketGateRequest{
					NetworkId:       check.NetworkId,
					CallerClientId:  clientId,
					CallerNetworkId: check.NetworkId,
					SubjectClientId: clientId,
					SidecarId:       &sidecarId,
					Name:            name,
				}, now)
				if strings.HasPrefix(name, "smtp/") {
					registration.Protocol, registration.AppMode = "smtp-starttls", ""
					check.Namespace = sidecar.SocketNamespaceSmtp
					return mail.ValidateListen(ctx, check)
				}
				return names.ValidateListen(ctx, check)
			}
			for _, read := range []string{"before api's cache read a log", "after api's cache found no log"} {
				facts, err := deps.TlsListenFacts.ListenFacts(ctx, connect.Id(networkId))
				if err != nil || facts == nil || !facts.ScopeLabelsLocal || len(facts.ScopeLabels) != 0 || !facts.MailNetwork {
					t.Fatalf("%s, %s: the facts are %+v, %v", name, read, facts, err)
				}
				if err := names.LoadFacts(ctx, connect.Id(networkId)); err != nil {
					t.Fatalf("%s, %s: %v", name, read, err)
				}
				for _, listenName := range []string{"smtp/25/mx", "tls/443/blog", "tls/443/@", sidecar.SocketSystemPublishName} {
					if err := listen(listenName); err != nil {
						t.Errorf("%s, %s: %s answered %v", name, read, listenName, err)
					}
				}
				for _, listenName := range []string{"smtp/25/mx.sales", "tls/443/blog.sales", "tls/443/mail"} {
					if err := listen(listenName); !errors.Is(err, socketsservice.ErrSocketListenRefused) {
						t.Errorf("%s, %s: %s answered %v, not a refusal", name, read, listenName, err)
					}
				}
				if read == "before api's cache read a log" {
					if load := awaitApiLoad(networkId); load.pin != nil {
						t.Fatalf("%s: api's cache loaded a log: %v", name, load.pin)
					}
				}
			}
		}

		// a Team whose log its own device still holds: the facts say so, and no listen of it is judged at all
		if facts, err := deps.TlsListenFacts.ListenFacts(ctx, connect.Id(teamId)); err != nil || facts == nil || !facts.ScopeLabelsLocal || len(facts.ScopeLabels) != 0 {
			t.Fatalf("the Team's facts are %+v, %v", facts, err)
		}
		if _, err := deps.Source.Genesis(ctx, sidecar.Id(teamId)); !errors.Is(err, sidecar.ErrAclGateApiReply) {
			t.Fatalf("the sockets gate's source took api's marker for the Team: %v", err)
		}
		_, loaded := gate.Loads()
		for _, read := range []string{"before its load", "after its load"} {
			if view, err := gate.View(connect.Id(teamId)); view != nil || !errors.Is(err, socketsservice.ErrSocketGateUnloaded) {
				t.Fatalf("%s the sockets gate judges the Team's listens by %T, %v", read, view, err)
			}
			select {
			case <-loaded:
			case <-time.After(time.Minute):
				t.Fatal("the sockets gate never tried to load the Team")
			}
		}

		// a log api holds: nothing is said of the network until it is read
		if facts, err := deps.TlsListenFacts.ListenFacts(ctx, connect.Id(hostedId)); facts != nil || err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("a log not read yet answered %+v, %v", facts, err)
		}
		if enabled, err := names.MailEnabled(ctx, connect.Id(hostedId)); enabled || !errors.Is(err, socketsservice.ErrSocketListenUnavailable) {
			t.Fatalf("the mail of a network with no facts: %v, %v", enabled, err)
		}
		if load := awaitApiLoad(hostedId); load.err != nil || load.pin == nil {
			t.Fatalf("api's cache read its own log: %v, %v", load.pin, load.err)
		}
		facts, err := deps.TlsListenFacts.ListenFacts(ctx, connect.Id(hostedId))
		if err != nil || facts == nil || facts.ScopeLabelsLocal || !facts.MailNetwork {
			t.Fatalf("a log api read answered %+v, %v", facts, err)
		}
		if err := names.LoadFacts(ctx, connect.Id(hostedId)); err != nil {
			t.Fatal(err)
		}
		if enabled, err := names.MailEnabled(ctx, connect.Id(hostedId)); err != nil || !enabled {
			t.Fatalf("the hosted network's mail: %v, %v", enabled, err)
		}

		// with Community's rules off at api every log is api's, and one it does not hold is not read
		restore := model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{})
		facts, err = deps.TlsListenFacts.ListenFacts(ctx, connect.Id(communityId))
		restore()
		if facts != nil || err == nil || !strings.Contains(err.Error(), "HTTP 503") {
			t.Fatalf("with the rules off the network answered %+v, %v", facts, err)
		}
	})
}
