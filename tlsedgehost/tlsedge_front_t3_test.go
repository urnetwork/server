//go:build sidecar_pending && sidecar_testhooks

package tlsedgehost

// FS-34 on T3 (TLS-M5-26; FS-34, FI-11, D-TLS-13, §13.7): tlsedge_t3_test.go's block on the private stack's Postgres
// and Redis in front of §13.7's production front, one for each published host, each holding the device's own
// certificate and judging the audience from a policy the test fixes, as the device's own evaluation of its config
// would answer. The stream the block opens is handed to the front through sidecar.TlsFrontTestListener, which stands in
// for §9.6's admission on the ticket the dial names, so only the sidecar_testhooks build has this file. Behind each front
// a service counts every connection the front makes to it.
//
// FS-34: for a members, members-device or link host, http or raw, whatever ALPN the visitor offers (none, an unknown
// one, http/1.1, h2) and whatever it writes, no connection and no byte reaches the service, while the front did take the
// visitor's stream; the public raw host's service is reached beside them, so a path nothing reaches does not pass for
// nothing. TLS-ALPN-01's half of FS-34 runs on T2 (the front's acme responder) and on T3 through the real splitter
// (TLS-M6-07).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	connectprotocol "github.com/urnetwork/connect/protocol"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/tlsedgeservice"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
)

// The edge network every ticket names, which the fronts' test listener takes as urnetwork-edge.
var t3FrontEdgeNetworkId = sidecar.NewId()

// A policy the test fixes: each tls/ name's grant, with no member, device or link signer known.
type t3FrontPolicy struct {
	grants map[string]*sidecar.TlsPublishGrant
}

func (self *t3FrontPolicy) PublishGrant(name string, host string, now time.Time) *sidecar.TlsPublishGrant {
	return self.grants[name]
}

func (self *t3FrontPolicy) PublishGrantOf(signerId sidecar.Id, grantId []byte, name string, host string, now time.Time) *sidecar.TlsPublishGrant {
	return nil
}

func (self *t3FrontPolicy) MemberActive(memberId sidecar.Id, now time.Time) bool { return false }
func (self *t3FrontPolicy) IdentityKey(sidecarId sidecar.Id) []byte              { return nil }
func (self *t3FrontPolicy) DeviceConsented(sidecarId sidecar.Id, memberId sidecar.Id, now time.Time) bool {
	return false
}

// The keychain namespace a front seals sessions under, in memory.
type t3FrontSecrets struct {
	stateLock sync.Mutex
	values    map[string][]byte
}

func (self *t3FrontSecrets) Get(name string) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	value, ok := self.values[name]
	if !ok {
		return nil, sidecar.ErrSidecarStoreAbsent
	}
	return append([]byte{}, value...), nil
}

func (self *t3FrontSecrets) Put(name string, value []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[name] = append([]byte{}, value...)
	return nil
}

func (self *t3FrontSecrets) Delete(name string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.values, name)
	return nil
}

func (self *t3FrontSecrets) List(prefix string) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	names := []string{}
	for name := range self.values {
		if len(prefix) <= len(name) && name[:len(prefix)] == prefix {
			names = append(names, name)
		}
	}
	return names, nil
}

// The device's end of a stream as a front reads it: the device conn and a reset that ends both directions.
type t3FrontStream struct {
	*t3EdgeDeviceConn
}

func (self *t3FrontStream) Reset(code protocol.StreamResetCode) error {
	return self.t3EdgeDeviceConn.Close()
}

// One published host: its front and the count of connections the front made to its service.
type t3FrontEndpoint struct {
	listener *sidecar.TlsFrontTestListener
	dials    atomic.Int64
	accepted atomic.Int64
}

// What one published host is.
type t3FrontPublish struct {
	host     string
	audience protocol.AclAudience
	appMode  protocol.AclAppMode
}

// Fronts for publishes behind the T3 block: the dial hands each stream to the front of its ticket's name.
func newT3FrontWorld(t testing.TB, publishes ...t3FrontPublish) (*t3EdgeWorld, map[string]*t3FrontEndpoint) {
	t.Helper()
	// one visitor opens every connection inside one second of the fake clock, which §13.9's visitor caps would refuse
	none := int64(-1)
	world := newT3EdgeWorld(t, func(settings *HostSettings) {
		settings.TlsEdge.ColdLimits = &tlsedgeservice.TlsEndpointLimits{
			EndpointConcurrent: none, EndpointNewPerS: none, EndpointMbitPerS: none,
			VisitorConcurrent: none, VisitorNewPerS: none, VisitorAggregateMultiple: none,
		}
	})
	world.fakes.Quota.SetLimits(connect.Id(world.networkId), &sidecar.QuotaLimits{Tier: "team", Limits: map[string]int64{
		"tls_endpoint_concurrent":        none,
		"tls_endpoint_new_per_s":         none,
		"tls_endpoint_mbit_per_s":        none,
		"tls_visitor_concurrent":         none,
		"tls_visitor_new_per_s":          none,
		"tls_visitor_aggregate_multiple": none,
	}})
	policy := &t3FrontPolicy{grants: map[string]*sidecar.TlsPublishGrant{}}
	endpoints := map[string]*t3FrontEndpoint{}
	for _, publish := range publishes {
		name := "tls/443/" + publish.host
		policy.grants[name] = &sidecar.TlsPublishGrant{
			GrantIds: [][]byte{[]byte(publish.host)},
			Audience: publish.audience,
			AppMode:  publish.appMode,
			Expires:  world.start.Add(24 * time.Hour),
		}
		endpoint := &t3FrontEndpoint{listener: sidecar.NewTlsFrontTestListener(t3FrontEdgeNetworkId)}
		appMode := "http"
		// the service is DialTarget's, so the address is one nothing dials
		target := &sidecar.TlsFrontTarget{Name: name, ServerNames: []string{world.serverName(publish.host)}, AppMode: appMode, LocalAddress: "127.0.0.1:9"}
		if publish.appMode == protocol.AclAppMode_ACL_APP_MODE_RAW {
			target.AppMode = "raw"
			target.Alpn = []string{"h2", "http/1.1"}
		}
		settings := sidecar.DefaultTlsFrontSettings()
		// the probe would dial the service, which here must see a visitor's bytes alone
		settings.TargetProbeInterval = 0
		front, err := sidecar.NewTlsFront(world.ctx, &sidecar.TlsFrontArgs{
			Settings:  settings,
			Target:    target,
			Listener:  endpoint.listener,
			NetworkId: world.networkId,
			SidecarId: sidecar.NewId(),
			Policy:    policy,
			Certificate: func(serverName string) (*tls.Certificate, error) {
				return &world.device.certificate, nil
			},
			Secrets:   &t3FrontSecrets{values: map[string][]byte{}},
			IssuerUrl: "https://issuer.example",
			Limits: func(ctx context.Context) (*sidecar.QuotaLimits, error) {
				return &sidecar.QuotaLimits{Tier: "pro"}, nil
			},
			DialTarget: func(ctx context.Context) (net.Conn, error) {
				endpoint.dials.Add(1)
				service, peer := net.Pipe()
				go func() {
					defer service.Close()
					io.Copy(service, service)
				}()
				return peer, nil
			},
			Clock: world.clock,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { front.Close() })
		endpoints[name] = endpoint
	}
	world.dial.serve = func(conn *t3EdgeDeviceConn, opened *t3EdgeOpened) {
		endpoint, ok := endpoints[opened.request.Name]
		if !ok {
			conn.Close()
			return
		}
		ticket := &protocol.SocketTicket{
			DialerNetworkId:       t3FrontEdgeNetworkId.Bytes(),
			GrantExpireTimeMillis: world.dial.expireTimeMillis,
		}
		if endpoint.listener.Deliver(&t3FrontStream{t3EdgeDeviceConn: conn}, ticket, opened.metadata) {
			endpoint.accepted.Add(1)
		}
	}
	return world, endpoints
}

// FS-34 on T3: no connection and no byte reaches a private host's service through the block, whatever ALPN the visitor
// offers or writes, the front having taken each stream, while the public raw host's service is reached.
func TestT3Fs34NoByteReachesAPrivateAudiencesService(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		privates := []t3FrontPublish{
			{host: "members", audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS, appMode: protocol.AclAppMode_ACL_APP_MODE_HTTP},
			{host: "devices", audience: protocol.AclAudience_ACL_AUDIENCE_MEMBERS_DEVICE, appMode: protocol.AclAppMode_ACL_APP_MODE_HTTP},
			{host: "linked", audience: protocol.AclAudience_ACL_AUDIENCE_LINK, appMode: protocol.AclAppMode_ACL_APP_MODE_HTTP},
			{host: "linkraw", audience: protocol.AclAudience_ACL_AUDIENCE_LINK, appMode: protocol.AclAppMode_ACL_APP_MODE_RAW},
		}
		public := t3FrontPublish{host: "open", audience: protocol.AclAudience_ACL_AUDIENCE_PUBLIC, appMode: protocol.AclAppMode_ACL_APP_MODE_RAW}
		world, endpoints := newT3FrontWorld(t, append(privates, public)...)
		visits := 0
		for _, publish := range privates {
			for _, alpnIds := range [][]string{nil, {"unknown-protocol"}, {"http/1.1"}, {"h2"}, {"h2", "http/1.1"}} {
				visits += 1
				conn := world.dialVisitor()
				client := tls.Client(conn, &tls.Config{ServerName: world.serverName(publish.host), RootCAs: world.device.roots, NextProtos: alpnIds, MinVersion: tls.VersionTLS13})
				if err := client.Handshake(); err == nil {
					// a visitor that got through the handshake writes what a service would answer to
					client.Write([]byte("GET / HTTP/1.1\r\nHost: " + world.serverName(publish.host) + "\r\n\r\nPRI * HTTP/2.0\r\n"))
					client.CloseWrite()
					io.ReadAll(client)
				}
				conn.Close()
			}
		}
		// the public raw host's service is reached and echoes
		conn := world.dialVisitor()
		client := tls.Client(conn, &tls.Config{ServerName: world.serverName(public.host), RootCAs: world.device.roots, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13})
		if err := client.Handshake(); err != nil {
			t.Fatalf("the public host's handshake: %v", err)
		}
		payload := []byte("public bytes")
		if _, err := client.Write(payload); err != nil {
			t.Fatal(err)
		}
		echo := make([]byte, len(payload))
		if _, err := io.ReadFull(client, echo); err != nil || string(echo) != string(payload) {
			t.Fatalf("the public host's echo: %q, %v", echo, err)
		}
		conn.Close()
		visits += 1
		world.awaitEnded(uint64(visits))

		for _, publish := range privates {
			endpoint := endpoints["tls/443/"+publish.host]
			if endpoint.accepted.Load() == 0 {
				t.Errorf("the %s host's front took no stream, so the row proves nothing", publish.host)
			}
			if dials := endpoint.dials.Load(); dials != 0 {
				t.Errorf("the %s host's service was reached %d times before any authentication", publish.host, dials)
			}
		}
		if dials := endpoints["tls/443/"+public.host].dials.Load(); dials != 1 {
			t.Fatalf("the public host's service was reached %d times", dials)
		}
	})
}

// Supplies registrations and tickets to a real socket listener and edge dialer on the test exchange.
type t3ChargeSockets struct {
	now              time.Time
	networkId        sidecar.Id
	listenerClientId sidecar.Id
	edgeNetworkId    connect.Id
	ticketKey        ed25519.PrivateKey
	policyVersion    uint64
	registration     atomic.Pointer[sidecar.SocketRegistration]
}

// The ticket_key every lease of the fixture's service holds, which its tickets are MACed under (D-SOCK-23).
var t3ChargeLeaseKey = bytes.Repeat([]byte{0x4c}, sidecar.SocketTicketKeyByteCount)

func (self *t3ChargeSockets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	const keyId = "fixture"
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/socket/registrations":
		var page sidecar.SocketRegistrationsArgs
		if err := json.NewDecoder(r.Body).Decode(&page); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		statuses := make([]sidecar.SocketRegistrationStatus, len(page.Registrations))
		leaseTicketKeys := make([][]byte, len(page.Registrations))
		for index, registration := range page.Registrations {
			self.registration.Store(registration)
			statuses[index] = sidecar.SocketRegistrationStatusOk
			leaseTicketKeys[index] = t3ChargeLeaseKey
		}
		json.NewEncoder(w).Encode(&sidecar.SocketRegistrationsResult{
			Statuses: statuses, SetVersion: page.SetVersion, ServerTimeMillis: uint64(self.now.UnixMilli()),
			UrnetworkEdge: &self.edgeNetworkId,
			TicketKeys: []*sidecar.SocketTicketKey{{
				KeyId: keyId, PublicKey: self.ticketKey.Public().(ed25519.PublicKey), ExpireTimeMillis: uint64(self.now.Add(time.Hour).UnixMilli()),
			}},
			LeaseTicketKeys: leaseTicketKeys,
		})
	case "/socket/find":
		var find sidecar.SocketFindArgs
		registration := self.registration.Load()
		if err := json.NewDecoder(r.Body).Decode(&find); err != nil || len(find.ClientIds) == 0 || registration == nil ||
			registration.ListenId == nil || find.Name != registration.Name || find.NetworkId == nil || sidecar.Id(*find.NetworkId) != self.networkId {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		signed, err := sidecar.IssueSocketTicket(keyId, self.ticketKey, t3ChargeLeaseKey, &protocol.SocketTicket{
			TicketId: sidecar.NewId().Bytes(), NetworkId: self.networkId.Bytes(), Name: registration.Name,
			ListenerClientId: self.listenerClientId.Bytes(), ListenId: registration.ListenId.Bytes(),
			DialerClientId: find.ClientIds[len(find.ClientIds)-1].Bytes(), DialerNetworkId: self.edgeNetworkId.Bytes(),
			IssueTimeMillis: uint64(self.now.UnixMilli()), ExpireTimeMillis: uint64(self.now.Add(5 * time.Second).UnixMilli()),
			GrantExpireTimeMillis: uint64(self.now.Add(time.Hour).UnixMilli()), PolicyVersion: self.policyVersion,
		})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		ticket, err := proto.Marshal(signed)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(&sidecar.SocketFindResult{Primary: &sidecar.SocketFindTicket{Ticket: ticket, Claim: registration.Claim}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// Observes the production stream and can interrupt a single write after forwarding one byte.
type t3ChargeWriteProbe struct {
	interrupt atomic.Bool
	carried   atomic.Int64
	started   chan int
	finish    chan struct{}
}

type t3ChargeStream struct {
	*sidecar.SocketEdgeStream
	resets     chan protocol.StreamResetCode
	writeProbe *t3ChargeWriteProbe
}

func (self *t3ChargeStream) Write(data []byte) (int, error) {
	if len(data) > 1 && self.writeProbe.interrupt.CompareAndSwap(true, false) {
		written, _ := self.SocketEdgeStream.Write(data[:1])
		self.writeProbe.carried.Add(int64(written))
		self.writeProbe.started <- written
		<-self.writeProbe.finish
		return written, io.ErrClosedPipe
	}
	written, err := self.SocketEdgeStream.Write(data)
	self.writeProbe.carried.Add(int64(written))
	return written, err
}

func (self *t3ChargeStream) Reset(code protocol.StreamResetCode) error {
	select {
	case self.resets <- code:
	default:
	}
	return self.SocketEdgeStream.Reset(code)
}

// Serves a fake issuer entirely within the front's HTTP client.
type t3ChargeIssuerTransport http.HandlerFunc

func (self t3ChargeIssuerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	self(response, request)
	return response.Result(), nil
}

// A generated pair's public document in the format each verifier reads (oauth.PublicJwksDocument).
func t3ChargeJwks(key *oauth.SignerKey, issuer string) []byte {
	document, _ := json.Marshal(&oauth.PublicJwksDocument{Issuer: issuer, Keys: []*oauth.Jwk{oauth.NewSignerPairJwk(key.PairPublicKey())}})
	return document
}

// A signed-in visitor binds over the listener's dispatcher, spends its own lease, and is reset on a Redis revoke.
func TestT3HostChargeGrantFollowsTheVisitorAndRevokes(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), t3EdgeGuardTimeout)
		defer cancel()
		const host, socketName, issuer = "shop", "tls/443/shop", "https://issuer.example"
		netSettings := sidecartest.DefaultNetSettings()
		netSettings.ClockStart = time.Now().UTC().Truncate(time.Second)
		exchange := sidecartest.NewNet(t.Context(), netSettings)
		t.Cleanup(exchange.Close)
		api, err := exchange.Api()
		if err != nil {
			t.Fatal(err)
		}
		tier, err := exchange.AdmissionTier()
		if err != nil {
			t.Fatal(err)
		}
		tier.NewApi = func(sidecar.Clock, sidecar.BlobCluster) sidecartest.AdmissionApi {
			return sidecartest.FakeApiAdmission(api)
		}
		tier.AclCompile = sidecartest.AclAdmissionCompile
		admission := sidecartest.NewAdmissionNet(t, tier)
		t.Cleanup(admission.Close)
		networkId := admission.NetworkId()
		// The listener follows the hosted config log. Choose its tier before its first store lookup.
		exchange.Fakes().Quota.SetLimits(connect.Id(networkId), &sidecar.QuotaLimits{Tier: "pro", Limits: map[string]int64{}})
		device, err := exchange.AddSidecarIn("charge listener", networkId, nil)
		if err != nil {
			t.Fatal(err)
		}
		running := device.Sidecar()
		identity := running.Identity()
		owner := admission.Owner()
		admission.AdmitSidecar(owner, identity, owner.MemberId, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_INVITED))
		now := exchange.Clock().Now()
		admission.SaveAclPolicy([]byte(fmt.Sprintf(`{"grants":[{"src":["autogroup:member"],"dst":["dns:shop","sock:tls/443/shop"],"allow":["publish","listen"],"audience":"accounts","visitor_pays":"required","expires":%q}]}`, now.Add(time.Hour).Format(time.RFC3339))), sidecartest.AclSaveMembers{})
		genesis := admission.GenesisChain()
		if err := running.TrustFirstUse(genesis[:]); err != nil {
			t.Fatal(err)
		}
		follower, err := running.FollowConfig(&sidecar.SidecarConfigFollowerArgs{Heads: admission.Heads()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := follower.WaitStanding(ctx); err != nil {
			t.Fatalf("config follower did not stand: %v (%s)", err, follower.Status().Reason)
		}
		_, removeGate, err := running.InstallApprovalGate(&sidecar.ApprovalGateSources{
			Grants: follower.AclEngine(),
			States: func() (sidecar.ApprovalStates, error) {
				return sidecar.NewConfigApprovalStates(follower.VerifiedState(), false, follower.AclLocal())
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(removeGate)

		chargeKey := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetCharge)
		chargeKid := chargeKey.Kid
		chargeJwks := t3ChargeJwks(chargeKey, issuer)
		_, ticketKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		sockets := &t3ChargeSockets{
			now: now, networkId: networkId, listenerClientId: identity.ClientId, edgeNetworkId: connect.NewId(),
			ticketKey: ticketKey, policyVersion: admission.Tip().GetVersion(),
		}
		api.ServeService("sockets", sockets)
		poolArgs, err := exchange.EdgeClientPoolArgs(sidecar.Id(sockets.edgeNetworkId))
		if err != nil {
			t.Fatal(err)
		}
		resets := make(chan protocol.StreamResetCode, 1)
		writeProbe := &t3ChargeWriteProbe{started: make(chan int, 1), finish: make(chan struct{})}
		finishWrite := sync.OnceFunc(func() { close(writeProbe.finish) })
		const keyReloadInterval = 137 * time.Millisecond
		world := newT3EdgeWorldOn(t, exchange.Clock(), &networkId, func(settings *HostSettings) {
			settings.TlsEdge.ChargeKeysReloadInterval = keyReloadInterval
			poolArgs.Settings = settings.Clients
		}, func(deps *HostDeps) {
			deps.ChargeKeys = func() (*sidecar.TlsChargeGrantKeys, error) { return sidecar.ParseTlsChargeGrantKeys(chargeJwks) }
			deps.NewClients = func(ctx context.Context) (HostClients, error) { return NewEdgeClients(ctx, *poolArgs) }
			deps.NewDial = func(clients HostClients) (HostSocketDial, error) {
				for _, edgeId := range clients.ClientIds() {
					exchange.SetContractProvideMode(connect.Id(identity.ClientId), connect.Id(edgeId), connectprotocol.ProvideMode_Service)
					exchange.SetContractProvideMode(connect.Id(edgeId), connect.Id(identity.ClientId), connectprotocol.ProvideMode_Service)
				}
				dialer, err := sidecar.NewSocketEdgeDialer(&sidecar.SocketEdgeDialerArgs{
					Clients: clients.Clients(),
					Find: &sidecar.SocketFindHttpArgs{
						SocketsUrl: api.ServiceOrigin("sockets"), Transport: api.Transport(),
						Bearer: func(context.Context) (string, error) { return "fixture", nil },
					},
				})
				if err != nil {
					return nil, err
				}
				return func(ctx context.Context, request *sidecar.SocketEdgeDialRequest) (tlsedgeservice.TlsEdgeStream, error) {
					stream, err := dialer.Dial(ctx, request)
					if err != nil {
						return nil, err
					}
					writeProbe.carried.Add(int64(len(request.EarlyData)))
					return &t3ChargeStream{SocketEdgeStream: stream, resets: resets, writeProbe: writeProbe}, nil
				}, nil
			}
		})
		for {
			timers, changed := world.clock.WatchTimers()
			if slices.Contains(timers, now.Add(keyReloadInterval)) {
				break
			}
			select {
			case <-changed:
			case <-ctx.Done():
				t.Fatal("the charge key reload was not scheduled")
			}
		}
		if err := api.SetNetworkLabel(networkId, &sidecartest.FakeApiNetworkLabel{Label: world.label}); err != nil {
			t.Fatal(err)
		}
		component, err := running.NewSocketComponent(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := component.SetNetworkLabels(&sidecar.SocketNetworkLabels{Label: world.label}); err != nil {
			component.Close()
			t.Fatal(err)
		}
		attached := sidecartest.BarrierSite("sidecar.attach.after", "sockets")
		if err := exchange.Barriers().Arm(attached, "", 0); err != nil {
			component.Close()
			t.Fatal(err)
		}
		if _, err := running.AddComponent(component); err != nil {
			component.Close()
			t.Fatal(err)
		}
		if err := exchange.Barriers().AwaitHeld(ctx, attached, ""); err != nil {
			t.Fatal(err)
		}
		if err := exchange.Barriers().Release(attached); err != nil {
			t.Fatal(err)
		}
		listener, err := running.Listen(ctx, socketName, nil)
		if err != nil {
			t.Fatalf("listen on the standing publish: %v", err)
		}
		t.Cleanup(func() { listener.Close() })

		visitorNetworkId, visitorUserId, grantId := sidecar.NewId(), sidecar.NewId(), sidecar.NewId()
		world.fakes.Quota.SetBalance(connect.Id(visitorNetworkId), 1<<30)
		serverName := world.serverName(host)
		origin := "https://" + serverName
		claim := &sidecar.TlsChargeGrantClaims{
			Issuer: issuer, GrantId: grantId, UserId: visitorUserId, NetworkId: visitorNetworkId, EndpointNetworkId: networkId,
			Host: serverName, Port: 443, Prefix: t3EdgeVisitorAddress + "/32", VisitorPays: sidecar.TlsChargeVisitorPaysRequired,
			IssuedAt: now.Unix(), ExpireAt: now.Add(time.Hour).Unix(),
		}
		grant, err := sidecar.SignTlsChargeGrant(claim, chargeKid, &sidecar.TokenPairPrivateKey{Rsa: chargeKey.RsaKey, MlDsa: chargeKey.MlDsaKey}, nil)
		if err != nil {
			t.Fatal(err)
		}
		idKey := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetId)
		idKid := idKey.Kid
		const content = "bytes paid by the visitor"
		var nonce atomic.Pointer[string]
		issuerClient := &http.Client{Transport: t3ChargeIssuerTransport(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/ur/id-jwks.json":
				w.Write(t3ChargeJwks(idKey, issuer))
			case "/oauth/token":
				if nonce.Load() == nil || r.ParseForm() != nil || r.Form.Get("code") != "fixture-code" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				token := jwt.NewWithClaims(oauth.SigningMethodPair, jwt.MapClaims{
					"iss": issuer, "aud": origin, "sub": visitorUserId.String(), "nonce": *nonce.Load(),
					"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "network_id": visitorNetworkId.String(), "network_name": "visitor",
				})
				token.Header["kid"] = idKid
				idToken, err := token.SignedString(idKey)
				if err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				json.NewEncoder(w).Encode(map[string]string{"id_token": idToken, "charge_grant": grant})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})}
		settings := sidecar.DefaultTlsFrontSettings()
		settings.TargetProbeInterval = 0
		front, err := sidecar.NewTlsFront(t.Context(), &sidecar.TlsFrontArgs{
			Settings: settings, Listener: listener, NetworkId: networkId, SidecarId: identity.SidecarId,
			Target:      &sidecar.TlsFrontTarget{Name: socketName, ServerNames: []string{serverName}, AppMode: "http", LocalAddress: "127.0.0.1:9"},
			Policy:      sidecar.NewTlsFrontConfigPolicyWithLocal(identity.SidecarId, follower.VerifiedState, follower.AclLocal),
			Certificate: func(string) (*tls.Certificate, error) { return &world.device.certificate, nil },
			Secrets:     &t3FrontSecrets{values: map[string][]byte{}}, IssuerUrl: issuer, IssuerClient: issuerClient, Clock: world.clock,
			// the service is in this process, so the visitors' key goes to no directory
			VisitorTokenInProcess: true,
			DialTarget: func(context.Context) (net.Conn, error) {
				backend, front := net.Pipe()
				go func() {
					defer backend.Close()
					request, err := http.ReadRequest(bufio.NewReader(backend))
					if err == nil {
						request.Body.Close()
						fmt.Fprintf(backend, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(content), content)
					}
				}()
				return front, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { front.Close() })

		conn := tls.Client(world.dialVisitor(), &tls.Config{ServerName: serverName, RootCAs: world.device.roots, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
		defer conn.Close()
		defer finishWrite()
		reader := bufio.NewReader(conn)
		request := func(path string, cookies []*http.Cookie) (*http.Response, string) {
			t.Helper()
			req, err := http.NewRequest(http.MethodGet, origin+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Sec-Fetch-Site", "none")
			req.Header.Set("Sec-Fetch-Mode", "navigate")
			req.Header.Set("Sec-Fetch-Dest", "document")
			for _, cookie := range cookies {
				if cookie.Value != "" {
					req.AddCookie(cookie)
				}
			}
			if err := req.Write(conn); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(reader, req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			return response, string(body)
		}
		login, _ := request("/", nil)
		location, err := login.Location()
		if err != nil || login.StatusCode != http.StatusFound || location.Host != "issuer.example" {
			t.Fatalf("login did not reach the fixture issuer, status %d", login.StatusCode)
		}
		loginNonce := location.Query().Get("nonce")
		nonce.Store(&loginNonce)
		callback, _ := request("/.well-known/ur/callback?code=fixture-code&state="+url.QueryEscape(location.Query().Get("state")), login.Cookies())
		if callback.StatusCode != http.StatusFound {
			t.Fatalf("sign-in returned status %d", callback.StatusCode)
		}
		answer, body := request("/", callback.Cookies())
		if answer.StatusCode != http.StatusOK || body != content ||
			world.fakes.Metrics.Value("urnetwork_tlsedge_charge_binds_total", "bound") != 1 {
			t.Fatalf("the signed-in visit did not bind and reach the service, status %d", answer.StatusCode)
		}
		writeProbe.interrupt.Store(true)
		if _, err := io.WriteString(conn, "GET /interrupted HTTP/1.1\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		select {
		case written := <-writeProbe.started:
			if written != 1 {
				t.Fatalf("the interrupted write carried %d bytes, want 1", written)
			}
		case <-ctx.Done():
			t.Fatal("the visitor-paid write did not reach the listener")
		}
		if err := world.stack.Set(ctx, sidecar.TlsChargeRevokedKey(grantId), []byte("1"), time.Hour); err != nil {
			t.Fatal(err)
		}
		select {
		case code := <-resets:
			if code != protocol.StreamResetCode_RST_QUOTA {
				t.Fatalf("revocation reset with %s", code)
			}
		case <-ctx.Done():
			t.Fatal("the revocation did not reset the required connection")
		}
		finishWrite()
		world.awaitEnded(1)
		world.host.Drain()
		world.host.Close()
		records := model.Testing_ReadTlsConnectionRecords(ctx, networkId, now)
		if len(records) != 1 || records[0].GrantId != grantId || records[0].PayerNetworkId != visitorNetworkId || records[0].BoundByteCount <= int64(len(content)) {
			t.Fatal("the record did not keep the grant, payer, and bytes spent after binding")
		}
		record := records[0]
		fromListener := world.fakes.Metrics.Value("urnetwork_tlsedge_bytes_total", "to_visitor")
		if want := writeProbe.carried.Load() + int64(fromListener); record.ByteCount != want {
			t.Fatalf("the connection record counted %d bytes, want %d carried", record.ByteCount, want)
		}
		visitorBytes := world.fakes.Quota.TransferUsed(connect.Id(visitorNetworkId), sidecar.QuotaMeterTls)
		siteBytes := world.fakes.Quota.TransferUsed(connect.Id(networkId), sidecar.QuotaMeterTls)
		if visitorBytes != record.BoundByteCount || siteBytes != record.ByteCount-record.BoundByteCount {
			t.Fatalf("lease bytes (site %d, visitor %d) differ from record bytes (total %d, bound %d)", siteBytes, visitorBytes, record.ByteCount, record.BoundByteCount)
		}
	})
}
