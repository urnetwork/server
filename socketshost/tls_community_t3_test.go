// D-TLS-16's sockets part and D-SOCK-19 at T3 (owner decision 816; storage-community-tls): a Community network's tls/
// endpoints on server's host over the real Redis store. Its policy grants nothing and its gate source marks it a local
// store (sockets_community_t3_test.go's twin), so no publish grant is read: any sidecar client of the network
// publishes, the time box is the expiry its registration states, and the live tls/ names of the network's listing
// (sock-4, {sn_<network_id>}names) are counted against the facts' tls_endpoints.
//
//   - One endpoint passes and a second (host, port) is refused at a limit of 1, while the first's hold stands and once
//     the listing alone holds it; a second listener of the live endpoint and the first's heartbeat are renewals; a
//     raised limit takes the second, and the model's reader lists what is live, each name once.
//   - 8 days is refused and 7 pass; none stated is refused; on probation the box is 24 h; a lease is revoked by the
//     heartbeat that reaches the expiry it stated, and its endpoint is then another name's to take.
//   - An edge's Find of a live name gets a ticket the host's keys verify, at policy_version 0 with no grant id, its
//     grant ending at the expiry the registration's newest call stated, which the script keeps in m (QD-1576), and none
//     once the heartbeat at the stated expiry has revoked the lease; a Find between the stated expiry and that
//     heartbeat refuses the lease and removes it.
//   - An unverified network publishes nothing.
//
// Nothing sleeps: the facts are read through LoadFacts and time moves on the Net's clock.

package socketshost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/socketsservice"

	"github.com/urnetwork/server"
)

// The Community twin with tls/ open over facts the test sets.
type t3TlsCommunityWorld struct {
	*t3World

	stateLock sync.Mutex
	facts     *socketsservice.TlsListenFacts
}

// A verified Community network at a tls_endpoints of 1 whose policy grants nothing, both of its devices holding the
// network's pair.
func newT3TlsCommunityWorld(t testing.TB) *t3TlsCommunityWorld {
	t.Helper()
	self := &t3TlsCommunityWorld{}
	self.t3World = newT3WorldWith(t, nil, func(world *t3World, deps *HostDeps) {
		world.admission.SaveAclPolicy([]byte(`{"grants": []}`), sidecartest.AclSaveMembers{})
		source, ok := deps.Source.(*sidecar.AclGateDirectSource)
		if !ok {
			t.Fatal("the world's gate source is not the direct source")
		}
		networkId := world.networkId
		source.LocalStore = func(ctx context.Context, id sidecar.Id) (bool, error) {
			return id == sidecar.Id(networkId), nil
		}
		self.facts = &socketsservice.TlsListenFacts{
			Verified:     true,
			Standing:     sidecar.AbuseStandingStandard,
			Tier:         "free",
			TlsEndpoints: 1,
		}
		notAfter := world.world.clock.Now().Add(30 * 24 * time.Hour)
		for _, device := range []*t3Sidecar{world.listener, world.dialer} {
			self.facts.Certs = append(self.facts.Certs, &socketsservice.TlsListenCert{
				SidecarId: connect.Id(device.device.SidecarId), NotAfter: notAfter, NetworkPair: true,
			})
		}
		deps.TlsListenFacts = socketsservice.TlsListenFactsFunc(func(ctx context.Context, id connect.Id) (*socketsservice.TlsListenFacts, error) {
			if id != networkId {
				return nil, fmt.Errorf("no such network")
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.facts, nil
		})
	})
	if self.host.tlsHooks == nil {
		t.Fatal("the host registered no tls/ hooks over its listen facts")
	}
	self.loadFacts()
	return self
}

// Has the source answer change's copy of the facts, and the hooks read them.
func (self *t3TlsCommunityWorld) setFacts(change func(facts *socketsservice.TlsListenFacts)) {
	self.t.Helper()
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		facts := *self.facts
		change(&facts)
		self.facts = &facts
	}()
	self.loadFacts()
}

func (self *t3TlsCommunityWorld) loadFacts() {
	self.t.Helper()
	if err := self.host.tlsHooks.LoadFacts(self.ctx, self.networkId); err != nil {
		self.t.Fatal(err)
	}
}

// caller's http registration of name stating expires from now, 0 stating none, with a claim its identity key signs.
func (self *t3TlsCommunityWorld) tlsRegistration(caller *t3Sidecar, name string, expires time.Duration) *sidecar.SocketRegistration {
	self.t.Helper()
	listenId := connect.NewId()
	body, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.SocketRegistrationClaim{
		NetworkId: self.networkId.Bytes(),
		Name:      name,
		ListenId:  listenId.Bytes(),
		Protocol:  "tls",
		AppMode:   "http",
	})
	if err != nil {
		self.t.Fatal(err)
	}
	claim, err := proto.MarshalOptions{Deterministic: true}.Marshal(&bridge.Signed{
		Body:      body,
		Signature: socketsSeamKey(caller.device.Key).Sign(sidecar.SocketRegistrationPurpose, bridge.SignedType_SIGNED_SOCKET_REGISTRATION, body),
		Type:      uint32(bridge.SignedType_SIGNED_SOCKET_REGISTRATION),
	})
	if err != nil {
		self.t.Fatal(err)
	}
	registration := &sidecar.SocketRegistration{
		Name:       name,
		ListenId:   &listenId,
		Protocol:   "tls",
		AppMode:    "http",
		Alpn:       []string{"h2", "http/1.1"},
		Weight:     100,
		MaxStreams: 256,
		Serving:    true,
		Claim:      claim,
	}
	if expires != 0 {
		registration.GrantExpireMillis = self.world.clock.Now().Add(expires).UnixMilli()
	}
	return registration
}

// The one entry's status on caller's whole-set page.
func (self *t3TlsCommunityWorld) status(caller *t3Sidecar, setVersion uint64, registration *sidecar.SocketRegistration) sidecar.SocketRegistrationStatus {
	self.t.Helper()
	result := self.register(caller, setVersion, nil, nil, []*sidecar.SocketRegistration{registration})
	if result.Error != nil || len(result.Statuses) != 1 {
		self.t.Fatalf("a page answered %+v", result.Error)
	}
	return result.Statuses[0]
}

// The network's live tls/ names as the model's reader lists them from Redis.
func (self *t3TlsCommunityWorld) liveNames() []string {
	self.t.Helper()
	names, err := self.store.LiveTlsNames(self.ctx, self.networkId)
	if err != nil {
		self.t.Fatal(err)
	}
	count, err := self.store.CountLiveNames(self.ctx, self.networkId, "tls/", nil)
	if err != nil {
		self.t.Fatal(err)
	}
	if count != len(names) {
		self.t.Fatalf("the count is %d beside %d names", count, len(names))
	}
	return names
}

// Moves the clock past the hold a new name's pass left, less than a lease.
func (self *t3TlsCommunityWorld) advancePastHolds() {
	self.world.clock.Advance(socketsservice.DefaultTlsNamespaceSettings().LiveNamesAdmitHold)
}

func TestT3TlsCommunityCountsEndpoints(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3TlsCommunityWorld(t)
		blog := world.tlsRegistration(world.listener, "tls/443/blog", time.Hour)
		if status := world.status(world.listener, 1, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("the first endpoint answered %s", status)
		}
		if status := world.status(world.dialer, 1, world.tlsRegistration(world.dialer, "tls/443/shop", time.Hour)); status != sidecar.SocketRegistrationStatusDenied {
			t.Fatalf("a second endpoint at a limit of 1 answered %s", status)
		}
		// the same once the first's hold has ended and Redis' listing alone holds it
		world.advancePastHolds()
		if status := world.status(world.dialer, 2, world.tlsRegistration(world.dialer, "tls/443/shop", time.Hour)); status != sidecar.SocketRegistrationStatusDenied {
			t.Fatalf("a second endpoint beside a live one answered %s", status)
		}
		// another port of the same host is another endpoint
		if status := world.status(world.dialer, 3, world.tlsRegistration(world.dialer, "tls/8443/blog", time.Hour)); status != sidecar.SocketRegistrationStatusDenied {
			t.Fatalf("another port at a limit of 1 answered %s", status)
		}
		// a second listener of the live endpoint takes no new unit, and the first's heartbeat is a renewal
		if status := world.status(world.dialer, 4, world.tlsRegistration(world.dialer, "tls/443/blog", time.Hour)); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a second listener of the live endpoint answered %s", status)
		}
		if status := world.status(world.listener, 2, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("the first endpoint's renewal answered %s", status)
		}
		if names := world.liveNames(); !slices.Equal(names, []string{"tls/443/blog"}) {
			t.Fatalf("two listeners of one endpoint list as %q", names)
		}
		// a limit raised takes the second endpoint
		world.setFacts(func(facts *socketsservice.TlsListenFacts) { facts.TlsEndpoints = 2 })
		if status := world.status(world.dialer, 5, world.tlsRegistration(world.dialer, "tls/443/shop", time.Hour)); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a second endpoint at a limit of 2 answered %s", status)
		}
		if names := world.liveNames(); !slices.Equal(names, []string{"tls/443/blog", "tls/443/shop"}) {
			t.Fatalf("two endpoints list as %q", names)
		}
		// and lowered again, a live endpoint renews while a third is refused
		world.setFacts(func(facts *socketsservice.TlsListenFacts) { facts.TlsEndpoints = 1 })
		world.advancePastHolds()
		if status := world.status(world.listener, 3, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a renewal past a lowered limit answered %s", status)
		}
		third := world.sidecarOf(world.listener.device)
		if status := world.status(third, 1, world.tlsRegistration(third, "tls/8443/blog", time.Hour)); status != sidecar.SocketRegistrationStatusDenied {
			t.Fatalf("a third endpoint past a lowered limit answered %s", status)
		}
		// a limit of 0 takes no new endpoint and still renews
		world.setFacts(func(facts *socketsservice.TlsListenFacts) { facts.TlsEndpoints = 0 })
		if status := world.status(world.listener, 4, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a renewal at a limit of 0 answered %s", status)
		}
		// no other network's count reads these names
		if count, err := world.store.CountLiveNames(world.ctx, connect.NewId(), "tls/", nil); err != nil || count != 0 {
			t.Fatalf("another network counts %d, %v", count, err)
		}
	})
}

func TestT3TlsCommunityHoldsTheStatedExpiry(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3TlsCommunityWorld(t)
		if status := world.status(world.listener, 1, world.tlsRegistration(world.listener, "tls/443/blog", 8*24*time.Hour)); status != sidecar.SocketRegistrationStatusDenied {
			t.Fatalf("8 days answered %s", status)
		}
		if status := world.status(world.listener, 2, world.tlsRegistration(world.listener, "tls/443/blog", 0)); status != sidecar.SocketRegistrationStatusDenied {
			t.Fatalf("no stated expiry answered %s", status)
		}
		if names := world.liveNames(); len(names) != 0 {
			t.Fatalf("refused registrations list as %q", names)
		}
		if status := world.status(world.listener, 3, world.tlsRegistration(world.listener, "tls/443/blog", 7*24*time.Hour)); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("7 days answered %s", status)
		}
		// on probation the box is 24 h
		world.setFacts(func(facts *socketsservice.TlsListenFacts) { facts.Standing = sidecar.AbuseStandingProbation })
		if status := world.status(world.listener, 4, world.tlsRegistration(world.listener, "tls/443/blog", 25*time.Hour)); status == sidecar.SocketRegistrationStatusOk {
			t.Fatalf("25 h on probation answered %s", status)
		}
		if status := world.status(world.listener, 5, world.tlsRegistration(world.listener, "tls/443/blog", 24*time.Hour)); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("24 h on probation answered %s", status)
		}
		// the box holds at every heartbeat: a lease that stated 30 s is revoked by the heartbeat that reaches them
		world.setFacts(func(facts *socketsservice.TlsListenFacts) { facts.Standing = sidecar.AbuseStandingStandard })
		brief := world.tlsRegistration(world.listener, "tls/443/blog", 30*time.Second)
		if status := world.status(world.listener, 6, brief); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("30 s answered %s", status)
		}
		world.world.clock.Advance(15 * time.Second)
		if status := world.status(world.listener, 7, brief); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a heartbeat before the stated expiry answered %s", status)
		}
		world.world.clock.Advance(15 * time.Second)
		if status := world.status(world.listener, 8, brief); status != sidecar.SocketRegistrationStatusRevoked {
			t.Fatalf("the heartbeat at the stated expiry answered %s", status)
		}
		if names := world.liveNames(); len(names) != 0 {
			t.Fatalf("a revoked endpoint lists as %q", names)
		}
		// and its endpoint is another name's to take
		if status := world.status(world.dialer, 1, world.tlsRegistration(world.dialer, "tls/443/shop", time.Hour)); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("an endpoint after the first's revocation answered %s", status)
		}
	})
}

// An urnetwork-edge caller's Find of name offering h2, as tlsedge sends it with its client id, and the ticket of its
// primary verified under the host's published keys, nil where the Find was refused.
func (self *t3TlsCommunityWorld) edgeFind(name string) (*sidecar.SocketFindResult, *protocol.SocketTicket) {
	self.t.Helper()
	now := self.world.clock.Now()
	edgeClientId := connect.NewId()
	token := self.world.authenticator.Issue(&sidecar.Principal{
		NetworkId: self.edgeNetworkId,
		ClientId:  edgeClientId,
		Audience:  socketsservice.SocketsAudience,
		IssuedAt:  now,
		ExpiresAt: now.Add(time.Hour),
	})
	networkId := self.networkId
	recorder := hostTestServe(self.host, http.MethodPost, "/socket/find", token, &sidecar.SocketFindArgs{
		Name:      name,
		NetworkId: &networkId,
		ClientIds: []*connect.Id{&edgeClientId},
		Protocol:  "tls",
		Alpn:      []string{"h2"},
	}, "")
	result := &sidecar.SocketFindResult{}
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), result) != nil {
		self.t.Fatalf("the edge's Find answered %d, %s", recorder.Code, recorder.Body.Bytes())
	}
	if result.Error != nil || result.Primary == nil {
		return result, nil
	}
	verifyKeys := &sidecar.SocketKeysResult{}
	if recorder := hostTestServe(self.host, http.MethodGet, "/socket/keys", "", nil, ""); json.Unmarshal(recorder.Body.Bytes(), verifyKeys) != nil {
		self.t.Fatal("GET /socket/keys answered no keys")
	}
	ticket, err := sidecar.VerifySocketTicket(result.Primary.Ticket, verifyKeys.Keys, uint64(now.UnixMilli()))
	if err != nil {
		self.t.Fatalf("the edge's ticket: %v", err)
	}
	return result, ticket
}

// D-TLS-16's Find on Redis: a live registration of the host is found on membership alone, its ticket naming no grant
// of §8 and ending where the registration's newest call said its publish ends (QD-1576), and the revocation at the
// heartbeat that reaches its stated expiry ends it, so the next Find signs nothing.
func TestT3TlsCommunityEdgeFindsALiveName(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3TlsCommunityWorld(t)
		blog := world.tlsRegistration(world.listener, "tls/443/blog", 30*time.Second)
		if status := world.status(world.listener, 1, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("30 s answered %s", status)
		}
		result, ticket := world.edgeFind("tls/443/blog")
		if ticket == nil {
			t.Fatalf("the edge's Find answered %+v", result.Error)
		}
		if ticket.GetPolicyVersion() != 0 || len(ticket.GetGrantId()) != 0 {
			t.Fatalf("the ticket carries policy_version %d and grant %x", ticket.GetPolicyVersion(), ticket.GetGrantId())
		}
		if ticket.GetGrantExpireTimeMillis() != uint64(blog.GrantExpireMillis) {
			t.Fatalf("the ticket's grant ends at %d, not at the stated %d", ticket.GetGrantExpireTimeMillis(), blog.GrantExpireMillis)
		}
		// a heartbeat stating another expiry, as a listener whose publish moved sends at once, moves the next ticket's end
		blog.GrantExpireMillis = world.world.clock.Now().Add(20 * time.Second).UnixMilli()
		if status := world.status(world.listener, 2, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a sooner stated expiry answered %s", status)
		}
		if result, ticket = world.edgeFind("tls/443/blog"); ticket == nil || ticket.GetGrantExpireTimeMillis() != uint64(blog.GrantExpireMillis) {
			t.Fatalf("after a moved expiry the edge's Find answered %+v, %v", result.Error, ticket)
		}
		blog.GrantExpireMillis = world.world.clock.Now().Add(30 * time.Second).UnixMilli()
		if status := world.status(world.listener, 3, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("the stated expiry again answered %s", status)
		}
		listenerClientId, err := connect.IdFromBytes(ticket.GetListenerClientId())
		if err != nil || listenerClientId != world.listener.clientId {
			t.Fatalf("the ticket names listener %s, %v", listenerClientId, err)
		}
		// the heartbeat at the stated expiry revokes the lease, and the Find after it signs nothing
		world.world.clock.Advance(30 * time.Second)
		if status := world.status(world.listener, 4, blog); status != sidecar.SocketRegistrationStatusRevoked {
			t.Fatalf("the heartbeat at the stated expiry answered %s", status)
		}
		result, ticket = world.edgeFind("tls/443/blog")
		if ticket != nil || result.Error == nil || result.Error.Code != sidecar.SocketErrorCodeNoListener {
			t.Fatalf("after the revocation the edge's Find answered %+v", result)
		}
	})
}

// Find's time box between heartbeats on Redis: once the expiry a lease's registration stated has come, which the
// script read back from m, a Find refuses the lease before its listener's next call and removes it, so the listing
// holds no live tls/ name and no ticket is signed; the listener's next call stating a later expiry lists it again.
func TestT3TlsCommunityFindRefusesALeasePastItsStatedExpiry(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3TlsCommunityWorld(t)
		blog := world.tlsRegistration(world.listener, "tls/443/blog", 10*time.Second)
		if status := world.status(world.listener, 1, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("10 s answered %s", status)
		}
		// within the lease, past what was stated
		world.world.clock.Advance(10 * time.Second)
		result, ticket := world.edgeFind("tls/443/blog")
		if ticket != nil || result.Error == nil || result.Error.Code != sidecar.SocketErrorCodeNoListener {
			t.Fatalf("past the stated expiry the edge's Find answered %+v", result)
		}
		if names := world.liveNames(); len(names) != 0 {
			t.Fatalf("past the stated expiry the listing holds %q", names)
		}
		blog.GrantExpireMillis = world.world.clock.Now().Add(time.Hour).UnixMilli()
		if status := world.status(world.listener, 2, blog); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a later stated expiry after the removal answered %s", status)
		}
		if result, ticket = world.edgeFind("tls/443/blog"); ticket == nil || ticket.GetGrantExpireTimeMillis() != uint64(blog.GrantExpireMillis) {
			t.Fatalf("after the later expiry the edge's Find answered %+v, %v", result.Error, ticket)
		}
	})
}

func TestT3TlsCommunityUnverifiedPublishesNothing(t *testing.T) {
	env := server.DefaultTestEnv()
	env.Run(t, func(t testing.TB) {
		world := newT3TlsCommunityWorld(t)
		world.setFacts(func(facts *socketsservice.TlsListenFacts) { facts.Verified = false })
		for setVersion, caller := range []*t3Sidecar{world.listener, world.dialer} {
			if status := world.status(caller, uint64(setVersion+1), world.tlsRegistration(caller, "tls/443/blog", time.Hour)); status != sidecar.SocketRegistrationStatusDenied {
				t.Fatalf("an unverified network answered %s", status)
			}
		}
		if names := world.liveNames(); len(names) != 0 {
			t.Fatalf("an unverified network lists %q", names)
		}
		// verified, the same registration passes
		world.setFacts(func(facts *socketsservice.TlsListenFacts) { facts.Verified = true })
		if status := world.status(world.listener, 2, world.tlsRegistration(world.listener, "tls/443/blog", time.Hour)); status != sidecar.SocketRegistrationStatusOk {
			t.Fatalf("a verified network answered %s", status)
		}
	})
}
