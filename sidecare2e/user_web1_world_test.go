//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-1's world (INTEGRATION.md section 7): Dana's laptop publishes an app at a name of her network, on hosted and on
// her own store. The laptop is the stock `ur`, her phone is the sdk's app and answers each publish's card, tlsedge,
// sockets, dns and the certs worker are the world's, and Pebble is the certificate authority outside. Each visitor is a
// browser at an address of its own that reaches the site through the world's lb and the sign-in through the issuer.
//
// The binaries carry the store5 host table (container/needs.tsv), so the variants differ in nothing but who keeps the
// network's log: hosted is Dana's Team with Cleo a member of it, store her personal Community network, which takes no
// second member (QD-1766), so there Dana's own browser is the member and Cleo one more outsider.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/tlsedgehost"
	"github.com/urnetwork/sidecar/tlsedgeservice"
)

// The paths of Dana's app, and the front's own that a visitor meets.
const (
	userWeb1DownloadPath = "/photos.bin"
	userWeb1TalkPath     = "/talk"
	userWeb1DevicePath   = "/.well-known/ur/device"
	userWeb1NoticePath   = "/.well-known/ur/notice"
)

// The bounds of the world, one of its own to each step.
type userWeb1Settings struct {
	// The whole case, the world's opening included.
	CaseTimeout time.Duration
	// One visit: its dial, its handshake and its answer, a whole download included.
	VisitTimeout time.Duration
	// How large the app's download is.
	DownloadByteCount int
	// How long a publish or a command of Dana's may take, her answer on the phone included.
	TerminalTimeout time.Duration
	// How long the edge host, as it restarts, lets a visitor's open stream go on.
	EdgeDrainTimeout time.Duration
	// The certificate side.
	Certs *dnsCertsSettings
	// store alone: Dana never proved the address she signed up with.
	Unverified bool
	// The edge holds the issuer's charge keys, so a site's visitors can pay for their own data.
	VisitorsPay bool
	// What her phone's app runs beside evs.
	PhoneComponents []string
	// Dana's policy, made from the starting one. nil keeps that.
	Policy func(policy string) string
}

// The values the cases run with.
func defaultUserWeb1Settings() *userWeb1Settings {
	certs := defaultDnsCertsSettings()
	certs.PebbleNonceRejectPercent = 0
	certs.CaseTimeout = 9 * time.Minute
	return &userWeb1Settings{
		CaseTimeout:       certs.CaseTimeout,
		VisitTimeout:      30 * time.Second,
		DownloadByteCount: 4 * 1024 * 1024,
		TerminalTimeout:   2 * time.Minute,
		EdgeDrainTimeout:  2 * time.Second,
		Certs:             certs,
	}
}

// Dana's network with her laptop, her phone, the certificate side and the people who visit.
type userWeb1World struct {
	*userVariantWorld
	settings *userWeb1Settings
	run      *userVariantRun
	// what the case says of itself for the shared close (user_web_close_test.go)
	closing *userWebClose
	// what no server may hold of Dana's app
	privacy *userVariantPrivacy
	stack   *dnsCertsStack
	edge    *userWeb1EdgeTap
	dana    *casePerson
	vaultId sidecar.Id
	// Where a visitor signs in, and the roots its browser trusts there.
	issuer      *url.URL
	issuerRoots *x509.CertPool
	// The roots a visitor trusts at a site: the authority's, and those of a program that ends TLS itself.
	siteRoots *x509.CertPool
	// The issuer's charge keys, its answers and the accounts of Dana's visitors, nil where nobody pays.
	issuing *mergeTlsWorld
	// hosted alone: Dana's Team
	team *WorldTeam
	// the address of an Unverified world's account
	unverifiedAddress string
	// The signed-in account of each person, as ur.io holds it.
	member, stranger string
	// hosted alone: the address the member signs in with
	memberEmail  string
	visitorCount int
	// every publish somebody visited, for the receipts
	visited []*userWeb1Visited
}

// Runs journey in the world of the scheduled variant and reports the run once it ended well.
func runUserWeb1(t *testing.T, journey func(ctx context.Context, t testing.TB, world *userWeb1World)) {
	t.Helper()
	runUserWebWorld(t, newUserVariantRun(t, "WEB-1", userVariantHosted, userVariantStore), defaultUserWeb1Settings(), journey)
}

// runUserWeb1 for a run of another WEB case and settings of its own.
func runUserWebWorld(t *testing.T, run *userVariantRun, settings *userWeb1Settings, journey func(ctx context.Context, t testing.TB, world *userWeb1World)) {
	t.Helper()
	closing := newUserWebClose(t, run)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, ctx := newUserWeb1World(t, run, settings, closing)
		journey(ctx, t, world)
		world.privacy.Check(ctx, t)
		closing.finish(ctx, t, world)
		run.Complete()
	})
}

// Opens the variant's world up to Dana's saved policy, her vault and her certificate standing: her laptop can ask for a
// publish and her phone can answer. The context is the case's own.
func newUserWeb1World(t testing.TB, run *userVariantRun, settings *userWeb1Settings, closing *userWebClose) (*userWeb1World, context.Context) {
	t.Helper()
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	client := sidecar.DefaultSidecarSettings()
	if err := table.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	issuer, err := url.Parse(client.AuthUrl)
	if err != nil {
		t.Fatal(err)
	}
	self := &userWeb1World{
		settings: settings, run: run, closing: closing, privacy: newUserVariantPrivacy(t), edge: newUserWeb1EdgeTap(),
		dana: newCasePerson(closing.caseClose, "dana", nil), issuer: issuer,
	}

	variant := DefaultUserVariantSettings(run.Variant)
	variant.TerminalTimeout = settings.TerminalTimeout
	variant.PhoneComponents = append(variant.PhoneComponents, settings.PhoneComponents...)
	variant.Blocks = append(variant.Blocks, WorldBlockTlsedge)
	if settings.VisitorsPay {
		self.issuing = &mergeTlsWorld{mount: &mergeTlsMount{read: make(chan struct{})}, issued: &mergeTlsIssuer{}}
	}
	variant.Configure = append(variant.Configure, func(world *WorldSettings) {
		hosts := *world.Hosts
		hosts.DnsRoot = client.UserRoot + "."
		hosts.TlsEdgeRoot = client.UserRoot
		hosts.CaseTimeout = settings.CaseTimeout
		world.Hosts = &hosts
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world.TlsEdgeStream = self.edge.wrap
		world.TlsEdgeDrainTimeout = settings.EdgeDrainTimeout
		if self.issuing != nil {
			world.TlsEdgeCharge = &worldTlsEdgeCharge{Keys: self.issuing.mount.load, ReloadInterval: mergeTlsKeysReload, Clients: self.issuing.mount.serve}
		}
	})
	self.userVariantWorld = newUserVariantBase(t, variant)
	world := self.World
	self.stack = startDnsCertsOnWorld(t, settings.Certs, world)
	self.siteRoots = self.stack.Pebble.Roots.Clone()
	// api installs this at its start: without it every network counts as on probation, which has one endpoint
	world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
	if self.issuing != nil {
		self.issuing.World = world
		userVariantCleanup(t, self.issuing.installIssuer(t))
	} else {
		userVariantCleanup(t, installUserWebIdSigner(t))
	}
	rootPem, err := os.ReadFile(self.Ingress.RootPath)
	self.issuerRoots = x509.NewCertPool()
	if err != nil || !self.issuerRoots.AppendCertsFromPEM(rootPem) {
		t.Fatalf("read the issuer's private root: %v", err)
	}

	ctx, cancel := world.StepContext(t.Context(), settings.CaseTimeout)
	userVariantCleanup(t, cancel)
	self.openNetwork(ctx, t)
	self.OpenLaptop(ctx, t)
	self.trustIssuer(ctx, t, self.Laptop)
	self.OpenPhone(ctx, t)
	self.openVault(ctx, t)
	policy := userVariantCommunityPolicy(t, string(sidecar.AclImplicitPolicySource()))
	if settings.Policy != nil {
		policy = settings.Policy(policy)
	}
	version := self.savePolicy(ctx, t, []byte(policy))
	if _, err := self.Phone.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
		t.Fatalf("the phone follows Dana's policy: %v", err)
	}
	self.Laptop.AwaitConfig(ctx, t, version)
	if err := s5Wait(ctx, func() error {
		if standing, loaded := self.stack.apiCertsAbuse.Standing(connect.Id(self.NetworkId())); loaded && standing.Known() && standing != sidecar.AbuseStandingSuspended {
			return nil
		}
		return errors.New("the certificate API has not loaded the network's standing")
	}); err != nil {
		t.Fatal(err)
	}
	self.openBridge(ctx, t, self.Laptop)
	return self, ctx
}

// Dana's network a week after she made it, and the people: hosted is her Team with Cleo admitted to it, store her own
// Community network, whose one member is Dana.
func (self *userWeb1World) openNetwork(ctx context.Context, t testing.TB) {
	t.Helper()
	cleo, err := worldNewPerson(ctx, "cleo")
	if err != nil {
		t.Fatal(err)
	}
	sam, err := worldNewPerson(ctx, "sam")
	if err != nil {
		t.Fatal(err)
	}
	self.stranger = userWebAccountSession(ctx, t, sam.UserId, sam.PersonalNetworkId)
	if self.run.Variant != userVariantHosted {
		self.SignUp(ctx, t)
		if self.settings.Unverified {
			self.unverifiedAddress = unverifyUserTierPlanAccount(ctx, t, &WorldNetwork{T3Network: self.Network})
		}
		self.age(ctx, t)
		self.OpenNas(ctx, t)
		self.member = self.Credential
		// Cleo has an account and no place in Dana's network, so she is as much an outsider here as Sam
		self.stranger = userWebAccountSession(ctx, t, cleo.UserId, cleo.PersonalNetworkId)
		return
	}
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name = "dana"
	teamSettings.OwnerDeviceCount = 1
	teamSettings.Tags = nil
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.World.AddTeamNetwork(ctx, teamSettings)
	if err != nil {
		t.Fatal(err)
	}
	self.team = team
	self.Network, self.Owner = team.WorldNetwork.T3Network, team.WorldNetwork.Owner()
	self.Credential = strings.TrimPrefix(team.Owner.Root, "Bearer ")
	self.age(ctx, t)
	if err := self.World.VerifyNetwork(ctx, team.WorldNetwork, false, self.settings.Certs.Tls); err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, self.Owner, cleo.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, cleo, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, self.Owner, member); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
		t.Fatal(err)
	}
	self.member, self.memberEmail = userWebAccountSession(ctx, t, cleo.UserId, cleo.PersonalNetworkId), cleo.Email
}

// Past the first week, which holds a new account to one endpoint for a day at a time (§21.7).
func (self *userWeb1World) age(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := worldAgeNetwork(ctx, self.Network.NetworkId, self.settings.Certs.NetworkAge); err != nil {
		t.Fatal(err)
	}
}

// Dana's own account session, as the browser on her laptop holds it.
func (self *userWeb1World) owner(ctx context.Context, t testing.TB) string {
	t.Helper()
	return userWebAccountSession(ctx, t, self.Network.OwnerUserId, self.Network.NetworkId)
}

// Restarts a device's daemon with the issuer's private root among the system's: its front redeems each visitor's code
// at the issuer with the platform's ordinary client.
func (self *userWeb1World) trustIssuer(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	native.Stop()
	native.profile.env = append(slices.Clone(native.profile.env), "SSL_CERT_FILE="+self.Ingress.RootPath)
	native.Start(ctx, t)
	native.AwaitStorage(ctx, t, self.mode())
}

// Dana's vault, made on her phone, which her laptop files its requests in and her phone reads them from.
func (self *userWeb1World) openVault(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.Phone.app.Core()
	self.vaultId = awaitWorldMemberVault(ctx, t, core.ConfigFollower(), self.Network.MemberId())
	if err := s5Wait(ctx, func() error {
		_, err := core.EvsClient().Repo(self.vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
		return err
	}); err != nil {
		t.Fatalf("wait for the vault's key on the phone: %v", err)
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	// her Team's other logs reach the phone with their keys, one after the other
	if err := s5Wait(ctx, func() error { return record.PrepareDirectWrites(ctx) }); err != nil {
		t.Fatalf("prepare the phone's record: %v", err)
	}
	self.Laptop.AwaitConfig(ctx, t, core.ConfigFollower().Client().Pin().GetVersion())
}

// Dana looks at `ur bridge` on the device, whose daemon starts its approval gate with it.
func (self *userWeb1World) openBridge(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	view, err := native.run(ctx, "bridge")
	if err != nil || !strings.Contains(view, "ur bridge: network "+self.NetworkId().String()+" (") {
		t.Fatalf("open the bridge view on the %s: %s (%v)", native.Name, view, err)
	}
}

// One publish as Dana's terminal showed it.
type userWeb1Site struct {
	native *userVariantNative
	host   string
	port   int
	// app.<label>.<root>, and https://<that>, with the port where it is not 443
	serverName, origin string
	// what `ur` printed, a guest link and a client certificate where the audience has one
	words, guestLink, clientCertificateFile string
}

// The lines of `ur bridge public-tls` a person reads the address, the link and the file from.
var (
	userWeb1UrlLine         = regexp.MustCompile(`published  (\S+)`)
	userWeb1GuestLinkLine   = regexp.MustCompile(`(?m)^link       (\S+)`)
	userWeb1CertificateLine = regexp.MustCompile(`client certificate and key  (\S+)`)
)

// The audience as Dana's phone shows it on the publish's card.
func userWeb1Audience(t testing.TB, audience string) string {
	t.Helper()
	name := strings.ToUpper(strings.ReplaceAll(audience, "-", "_"))
	value, ok := protocol.AclAudience_value["ACL_AUDIENCE_"+name]
	if !ok {
		t.Fatalf("no such audience: %s", audience)
	}
	return fmt.Sprintf("audience: %d (%s)", value, strings.ToLower(name))
}

// Dana's `ur bridge public-tls <host>:<target>` on the device, up to the approval it waits for, whose line says where she
// gives it (owner decision 1151).
func (self *userWeb1World) ask(ctx context.Context, t testing.TB, native *userVariantNative, host, target, audience string, flags ...string) *userVariantTerminal {
	t.Helper()
	arguments := append([]string{"bridge", "public-tls", host + ":" + target, "--audience=" + audience}, flags...)
	terminal := native.Terminal(ctx, t, arguments...)
	awaitUserNetPending(t, terminal)
	return terminal
}

// Dana reads the publish's card on her phone and approves it.
func (self *userWeb1World) approves(ctx context.Context, t testing.TB, host, audience string) {
	t.Helper()
	self.dana.approve(ctx, t, "phone", self.Phone.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "publish", Reads: []string{"host: " + host, userWeb1Audience(t, audience)},
	})
	self.closing.Screens().Says("phone", "approval", "host: "+host, userWeb1Audience(t, audience))
}

// Publishes host's target from the device for audience: the command waits, nothing listens, Dana approves on her phone,
// and the command ends with the address. The device's first publish orders its certificate meanwhile.
func (self *userWeb1World) publish(ctx context.Context, t testing.TB, native *userVariantNative, host, target, audience string, flags ...string) *userWeb1Site {
	t.Helper()
	port := 443
	for _, flag := range flags {
		if text, ok := strings.CutPrefix(flag, "--port="); ok {
			port, _ = strconv.Atoi(text)
		}
	}
	if !slices.ContainsFunc(flags, func(flag string) bool { return strings.HasPrefix(flag, "--expires=") }) {
		flags = append(slices.Clone(flags), "--expires=1h")
	}
	terminal := self.ask(ctx, t, native, host, target, audience, flags...)
	for _, listener := range self.listeners(ctx, t, port, host) {
		if listener == native.Binding.SidecarId {
			t.Fatalf("%s listens at %s before Dana approved it", native.Name, host)
		}
	}
	self.approves(ctx, t, host, audience)
	self.awaitCertificate(ctx, t, native.Name, native.Binding.SidecarId, terminal.done, func() string {
		return terminal.screen() + "\n" + native.recentLogs()
	})
	site := &userWeb1Site{native: native, host: host, port: port, words: terminal.Finish()}
	named := userWeb1UrlLine.FindStringSubmatch(site.words)
	if named == nil || !strings.Contains(site.words, "audience   "+audience) || !strings.Contains(site.words, sidecar.TlsPublishPassthrough) {
		t.Fatalf("%s's publish of %s shows no address and audience: %s", native.Name, host, site.words)
	}
	site.origin = named[1]
	site.serverName = strings.TrimPrefix(site.origin, "https://")
	if name, printed, err := net.SplitHostPort(site.serverName); err == nil {
		if printed != strconv.Itoa(port) {
			t.Fatalf("%s was published on port %s, not %d", host, printed, port)
		}
		site.serverName = name
	} else if port != 443 {
		t.Fatalf("%s's address names no port %d: %s", host, port, site.origin)
	}
	if !strings.HasPrefix(site.serverName, host+".") || !strings.HasSuffix(site.serverName, "."+self.World.HostsSettings().TlsEdgeRoot) {
		t.Fatalf("%s was published at %s", host, site.serverName)
	}
	if link := userWeb1GuestLinkLine.FindStringSubmatch(site.words); link != nil {
		site.guestLink = link[1]
	}
	if file := userWeb1CertificateLine.FindStringSubmatch(site.words); file != nil {
		site.clientCertificateFile = file[1]
	}
	self.closing.published(native.Name)
	return site
}

// Moves the certs worker to the device's order once it is there, until the certificate is issued or what asked for it
// has ended. evidence is what to read once neither comes.
func (self *userWeb1World) awaitCertificate(ctx context.Context, t testing.TB, name string, sidecarId sidecar.Id, ended <-chan struct{}, evidence func() string) {
	t.Helper()
	kicked := false
	if err := s5Wait(ctx, func() error {
		select {
		case <-ended:
			return nil
		default:
		}
		row, err := self.certificate(ctx, name, sidecarId)
		switch {
		case err != nil:
			return err
		case row.State == sidecar.TlsCertStateIssued || row.State == sidecar.TlsCertStateFailed:
			// a failed order ends the command, which says so
			return nil
		case !kicked:
			kicked = true
			if _, err := dnsCertsKick(ctx, "tls_cert_orders"); err != nil {
				return err
			}
		}
		return fmt.Errorf("the %s's certificate is %s", name, row.State)
	}); err != nil {
		t.Fatalf("%v\n%s\n%s", err, self.stack.DescribeCerts(), evidence())
	}
}

// The device's newest certificate at the certificate service, an error for none.
func (self *userWeb1World) certificate(ctx context.Context, name string, sidecarId sidecar.Id) (*sidecar.TlsCertRecord, error) {
	rows, err := model.NewCertsStore(nil).ListNetworkCerts(ctx, self.NetworkId())
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.SidecarId == sidecarId && row.SuccessorCertId == (sidecar.Id{}) {
			return row, nil
		}
	}
	return nil, fmt.Errorf("the %s has sent no certificate order", name)
}

// The devices that listen at tls/<port>/<host> now.
func (self *userWeb1World) listeners(ctx context.Context, t testing.TB, port int, host string) []sidecar.Id {
	t.Helper()
	leases, err := model.NewSocketStore(nil, nil).ListListeners(ctx, connect.Id(self.NetworkId()), []byte("tls/"+strconv.Itoa(port)+"/"+host))
	if err != nil {
		t.Fatal(err)
	}
	ids := []sidecar.Id{}
	for _, lease := range leases {
		if lease.SidecarId == nil {
			t.Fatalf("a listener at %s names no device", host)
		}
		ids = append(ids, sidecar.Id(*lease.SidecarId))
	}
	return ids
}

// Dana ends the publish on the device that made it.
func (self *userWeb1World) unpublish(ctx context.Context, t testing.TB, site *userWeb1Site) {
	t.Helper()
	arguments := []string{"bridge", "public-tls", "--stop", site.host}
	if site.port != 443 {
		arguments = append(arguments, "--port="+strconv.Itoa(site.port))
	}
	if output, err := site.native.run(ctx, arguments...); err != nil || !strings.Contains(output, "unpublished  "+site.host+"; its grant is revoked") {
		t.Fatalf("end the publish of %s on the %s: %s (%v)", site.host, site.native.Name, output, err)
	}
	self.closing.withdrew(site.native.Name)
}

// What one end of a connection sent and received, in order: the visitor's side of the edge or the listener's.
type userWeb1Wire struct {
	stateLock sync.Mutex
	// from the visitor to the site, and back
	up, down []byte
	// the client of the listener the edge opened the stream to, the edge's side alone
	listener sidecar.Id
	// the stream opened on its Find's backup ticket, the edge's side alone: sockets picked another listener first, and
	// the open to that one failed
	backup bool
}

// Keeps what went up or came down.
func (self *userWeb1Wire) add(up bool, data []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if up {
		self.up = append(self.up, data...)
	} else {
		self.down = append(self.down, data...)
	}
}

// What went up, and what came down.
func (self *userWeb1Wire) both() ([]byte, []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.up), slices.Clone(self.down)
}

// Every stream the edge opened to a listener, as the edge wrote and read it.
type userWeb1EdgeTap struct {
	stateLock sync.Mutex
	wires     []*userWeb1Wire
}

// A tap that has kept nothing yet.
func newUserWeb1EdgeTap() *userWeb1EdgeTap {
	return &userWeb1EdgeTap{}
}

// One of those streams.
type userWeb1EdgeStream struct {
	*sidecar.SocketEdgeStream
	wire *userWeb1Wire
}

// Keeps what came down.
func (self *userWeb1EdgeStream) Read(b []byte) (int, error) {
	n, err := self.SocketEdgeStream.Read(b)
	self.wire.add(false, b[:n])
	return n, err
}

// Keeps what went up.
func (self *userWeb1EdgeStream) Write(b []byte) (int, error) {
	n, err := self.SocketEdgeStream.Write(b)
	self.wire.add(true, b[:n])
	return n, err
}

// WorldSettings.TlsEdgeStream: the first of a visitor's bytes go with the open, the rest through Write.
func (self *userWeb1EdgeTap) wrap(request *sidecar.SocketEdgeDialRequest, stream *sidecar.SocketEdgeStream) tlsedgeservice.TlsEdgeStream {
	wire := &userWeb1Wire{up: slices.Clone(request.EarlyData), backup: stream.Ticket().GetBackup()}
	if listener, err := sidecar.IdFromBytes(stream.Ticket().GetListenerClientId()); err == nil {
		wire.listener = listener
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.wires = append(self.wires, wire)
	return &userWeb1EdgeStream{SocketEdgeStream: stream, wire: wire}
}

// The edge's side of the connection a visitor's bytes started. A hello has 32 random bytes, so no two start alike.
func (self *userWeb1EdgeTap) find(up []byte) *userWeb1Wire {
	const start = 64
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, wire := range self.wires {
		if sent, _ := wire.both(); start <= len(sent) && start <= len(up) && bytes.Equal(sent[:start], up[:start]) {
			return wire
		}
	}
	return nil
}

// Every stream the edge opened so far.
func (self *userWeb1EdgeTap) all() []*userWeb1Wire {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.wires)
}

// A visitor's side of a connection.
type userWeb1Conn struct {
	net.Conn
	wire *userWeb1Wire
}

// Keeps what came down.
func (self *userWeb1Conn) Read(b []byte) (int, error) {
	n, err := self.Conn.Read(b)
	self.wire.add(false, b[:n])
	return n, err
}

// Keeps what went up.
func (self *userWeb1Conn) Write(b []byte) (int, error) {
	n, err := self.Conn.Write(b)
	self.wire.add(true, b[:n])
	return n, err
}

// One visitor's browser, at an address of its own, with its own cookies. It reaches Dana's site and the issuer alone.
type userWeb1Browser struct {
	world  *userWeb1World
	name   string
	source netip.AddrPort
	client *http.Client
	// said yes to a Community site's notice
	noticed bool

	stateLock sync.Mutex
	// the certificate the site showed last
	leaf *x509.Certificate
}

// A browser with no cookies at a documentation address no other visitor has.
func (self *userWeb1World) browser(t testing.TB, name string) *userWeb1Browser {
	t.Helper()
	self.visitorCount++
	return self.browserAt(t, name, netip.AddrFrom4([4]byte{203, 0, 113, byte(self.visitorCount)}))
}

// A browser with cookies and an address of its own.
func (self *userWeb1World) browserAt(t testing.TB, name string, address netip.Addr) *userWeb1Browser {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &userWeb1Browser{world: self, name: name, source: netip.AddrPortFrom(address, 50443)}
	transport := &http.Transport{DisableKeepAlives: true, DialTLSContext: browser.dialTls}
	browser.client = &http.Client{Jar: jar, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(transport.CloseIdleConnections)
	return browser
}

// A raw connection to the site's port through the world's lb.
func (self *userWeb1Browser) dial(ctx context.Context, port int) (*userWeb1Conn, error) {
	address := self.world.World.settings.LbAddress
	if !self.source.Addr().Is4() {
		address = self.world.World.settings.LbIpv6Address
	}
	conn, err := self.world.World.DialLb(ctx, self.source, netip.AddrPortFrom(address, uint16(port)))
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			conn.Close()
			return nil, err
		}
	}
	return &userWeb1Conn{Conn: conn, wire: &userWeb1Wire{}}, nil
}

// TLS to the site, on its certificate from the world's authority.
func (self *userWeb1Browser) handshake(ctx context.Context, serverName string, port int, config *tls.Config) (*tls.Conn, *userWeb1Conn, error) {
	conn, err := self.dial(ctx, port)
	if err != nil {
		return nil, nil, err
	}
	config = config.Clone()
	config.ServerName, config.RootCAs, config.MinVersion = serverName, self.world.siteRoots, tls.VersionTLS12
	visitor := tls.Client(conn, config)
	if err := visitor.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, nil, err
	}
	self.stateLock.Lock()
	self.leaf = visitor.ConnectionState().PeerCertificates[0]
	self.stateLock.Unlock()
	return visitor, conn, nil
}

// The certificate the site showed this browser last.
func (self *userWeb1Browser) shown() *x509.Certificate {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.leaf
}

// Opens a TLS connection as the browser does: by the network's names for a site, and as usual for the sign-in page.
func (self *userWeb1Browser) dialTls(ctx context.Context, network, address string) (net.Conn, error) {
	issuer := self.world.issuer
	if address == issuer.Host || address == net.JoinHostPort(issuer.Hostname(), "443") && issuer.Port() == "" {
		dialer := &tls.Dialer{Config: &tls.Config{RootCAs: self.world.issuerRoots, ServerName: issuer.Hostname(), MinVersion: tls.VersionTLS12}}
		return dialer.DialContext(ctx, network, address)
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil || !slices.Contains(tlsedgehost.HostServicePorts, port) || !strings.HasSuffix(host, "."+self.world.World.HostsSettings().TlsEdgeRoot) {
		return nil, fmt.Errorf("%s's browser reaches the site and the issuer alone, not %s", self.name, address)
	}
	visitor, _, err := self.handshake(ctx, host, port, &tls.Config{NextProtos: []string{"http/1.1"}})
	if err != nil {
		return nil, err
	}
	return visitor, nil
}

// One answer the browser took, read whole.
type userWeb1Answer struct {
	Status   int
	Header   http.Header
	Cookies  []*http.Cookie
	Location string
	Body     []byte
}

// The fetch headers of what a person's click or a page's own request sends.
var (
	userWeb1Typed     = map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Fetch-Site": "none", "Accept": "text/html"}
	userWeb1Returned  = map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Fetch-Site": "cross-site", "Accept": "text/html"}
	userWeb1SameSite  = map[string]string{"Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty", "Sec-Fetch-Site": "same-origin", "Accept": "*/*"}
	userWeb1OtherSite = map[string]string{"Sec-Fetch-Mode": "no-cors", "Sec-Fetch-Dest": "image", "Sec-Fetch-Site": "cross-site", "Accept": "image/*"}
)

// Sends one request, an error where no answer came. A Host among the fetch headers is asked for in the address's place.
func (self *userWeb1Browser) send(ctx context.Context, method, address string, fetch map[string]string, body url.Values) (*userWeb1Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, self.world.settings.VisitTimeout)
	defer cancel()
	var content io.Reader
	if body != nil {
		content = strings.NewReader(body.Encode())
	}
	request, err := http.NewRequestWithContext(ctx, method, address, content)
	if err != nil {
		return nil, errors.New("no such address")
	}
	for name, value := range fetch {
		if name == "Host" {
			request.Host = value
			continue
		}
		request.Header.Set(name, value)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", request.URL.Scheme+"://"+request.URL.Host)
	}
	response, err := self.client.Do(request)
	if err != nil {
		// the url in its error may hold a link's token
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return nil, err
	}
	defer response.Body.Close()
	answer := &userWeb1Answer{Status: response.StatusCode, Header: response.Header, Cookies: response.Cookies(), Location: response.Header.Get("Location")}
	answer.Body, err = io.ReadAll(response.Body)
	return answer, err
}

// The answer of one request, asked again while none comes: a name just published reaches the edge at its next Find.
func (self *userWeb1Browser) get(ctx context.Context, t testing.TB, address string, fetch map[string]string) *userWeb1Answer {
	t.Helper()
	var answer *userWeb1Answer
	if err := s5Wait(ctx, func() error {
		var err error
		answer, err = self.send(ctx, http.MethodGet, address, fetch, nil)
		return err
	}); err != nil {
		t.Fatalf("%s's browser got no answer: %v\n%s", self.name, err, self.world.Laptop.recentLogs())
	}
	return answer
}

// Opens the site and is sent to sign in: the issuer's page for this site's own address, and no page of the app.
func (self *userWeb1Browser) sentToSignIn(ctx context.Context, t testing.TB, site *userWeb1Site, path string) *url.URL {
	t.Helper()
	answer := self.get(ctx, t, site.origin+path, userWeb1Typed)
	login, err := url.Parse(answer.Location)
	issuer := self.world.issuer
	if err != nil || answer.Status != http.StatusFound || login.Scheme != issuer.Scheme || login.Host != issuer.Host || login.Path != "/oauth/authorize" ||
		login.Query().Get("client_id") != site.origin || login.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("%s was not sent to sign in at %s: status %d", self.name, site.host, answer.Status)
	}
	return login
}

// Signs in with session at the issuer and comes back to the site with its own session.
func (self *userWeb1Browser) signIn(ctx context.Context, t testing.TB, site *userWeb1Site, session, path string) {
	t.Helper()
	login := self.sentToSignIn(ctx, t, site, path)
	callback := userWebAuthorize(ctx, t, self.client, self.world.issuer, site.origin, login, session, true)
	answer, err := self.send(ctx, http.MethodGet, callback.String(), userWeb1Returned, nil)
	if err != nil {
		t.Fatalf("%s's return to %s: %v", self.name, site.host, err)
	}
	if answer.Status != http.StatusFound || answer.Location != path {
		t.Fatalf("%s came back to status %d at %q, not to %s\n%s", self.name, answer.Status, answer.Location, path, self.world.Laptop.recentLogs())
	}
	if !slices.ContainsFunc(answer.Cookies, func(cookie *http.Cookie) bool {
		return strings.HasPrefix(cookie.Name, "__Host-ur-session") && cookie.Value != "" && cookie.Secure && cookie.HttpOnly &&
			cookie.Path == "/" && cookie.Domain == "" && cookie.SameSite == http.SameSiteLaxMode
	}) {
		t.Fatalf("%s holds no session of %s that is the site's alone", self.name, site.host)
	}
}

// Is refused at the issuer, before any code for the site.
func (self *userWeb1Browser) refusedAtSignIn(ctx context.Context, t testing.TB, site *userWeb1Site, session, path string) {
	t.Helper()
	userWebAuthorize(ctx, t, self.client, self.world.issuer, site.origin, self.sentToSignIn(ctx, t, site, path), session, false)
}

// Opens a page of the site and gets it.
func (self *userWeb1Browser) opens(ctx context.Context, t testing.TB, site *userWeb1Site, app *userWeb1App, path string) {
	t.Helper()
	answer := self.get(ctx, t, site.origin+path, userWeb1Typed)
	if answer.Status != http.StatusOK || !bytes.Equal(answer.Body, app.content(path)) {
		t.Fatalf("%s opened %s at %s and got status %d with %d bytes, not the app's %d\n%s",
			self.name, path, site.host, answer.Status, len(answer.Body), len(app.content(path)), self.world.Laptop.recentLogs())
	}
	self.world.closing.showedPage(self.name, app, answer.Body)
}

// Opens a site anybody may.
func (self *userWeb1Browser) opensPublic(ctx context.Context, t testing.TB, site *userWeb1Site, app *userWeb1App, path string) {
	t.Helper()
	if page := self.publicPage(ctx, t, site, path); !bytes.Equal(page, app.content(path)) {
		t.Fatalf("%s opened %s at %s and got %d bytes, not the app's %d", self.name, path, site.host, len(page), len(app.content(path)))
	}
	self.world.closing.showedPage(self.name, app, app.content(path))
}

// The page a site anybody may open answers, past the notice a Community network's visitor meets first and once.
func (self *userWeb1Browser) publicPage(ctx context.Context, t testing.TB, site *userWeb1Site, path string) []byte {
	t.Helper()
	answer := self.get(ctx, t, site.origin+path, userWeb1Typed)
	if self.world.run.Variant != userVariantHosted && !self.noticed {
		if answer.Status != http.StatusOK || !bytes.Contains(answer.Body, []byte("published by a URnetwork user from their own device")) {
			t.Fatalf("%s's first look at a Community site shows no notice: status %d", self.name, answer.Status)
		}
	}
	if bytes.Contains(answer.Body, []byte("published by a URnetwork user from their own device")) {
		if self.world.run.Variant == userVariantHosted {
			t.Fatalf("%s's first look at a paying network's site shows Community's notice", self.name)
		}
		fetch := map[string]string{"Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document", "Sec-Fetch-Site": "same-origin", "Accept": "text/html"}
		accepted, err := self.send(ctx, http.MethodPost, site.origin+userWeb1NoticePath, fetch, url.Values{"to": {path}})
		if err != nil || accepted.Status != http.StatusSeeOther || accepted.Location != path {
			t.Fatalf("%s's yes to the notice did not lead to the site: %+v (%v)", self.name, accepted, err)
		}
		self.noticed = true
		answer = self.get(ctx, t, site.origin+path, userWeb1Typed)
	}
	if answer.Status != http.StatusOK {
		t.Fatalf("%s's look at %s was answered %d\n%s", self.name, site.host, answer.Status, self.world.Laptop.recentLogs())
	}
	return answer.Body
}

// Opens the app's WebSocket at the site.
func (self *userWeb1Browser) talk(ctx context.Context, t testing.TB, site *userWeb1Site) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{NetDialTLSContext: self.dialTls, Jar: self.client.Jar, HandshakeTimeout: self.world.settings.VisitTimeout}
	stream, upgrade, err := dialer.DialContext(ctx, strings.Replace(site.origin, "https://", "wss://", 1)+userWeb1TalkPath, http.Header{
		"Origin": {site.origin}, "Sec-Fetch-Site": {"same-origin"}, "Sec-Fetch-Mode": {"websocket"}, "Sec-Fetch-Dest": {"websocket"},
	})
	if err != nil {
		status := 0
		if upgrade != nil {
			status = upgrade.StatusCode
		}
		t.Fatalf("%s's WebSocket did not open: status %d (%v)\n%s", self.name, status, err, self.world.Laptop.recentLogs())
	}
	// the dial's own bound ends with the dial
	if err := stream.NetConn().SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	return stream
}

// Says words on the WebSocket and hears the app's answer.
func (self *userWeb1Browser) says(t testing.TB, stream *websocket.Conn, words string) {
	t.Helper()
	if err := self.tries(stream, words); err != nil {
		t.Fatalf("%s's WebSocket: %v", self.name, err)
	}
}

// The error of saying words on the stream, nil once they are answered.
func (self *userWeb1Browser) tries(stream *websocket.Conn, words string) error {
	_, err := self.hears(stream, words)
	return err
}

// Says words on the WebSocket and answers whose app heard them.
func (self *userWeb1Browser) hears(stream *websocket.Conn, words string) (string, error) {
	deadline := time.Now().Add(self.world.settings.VisitTimeout)
	if err := errors.Join(stream.SetWriteDeadline(deadline), stream.SetReadDeadline(deadline)); err != nil {
		return "", err
	}
	if err := stream.WriteMessage(websocket.TextMessage, []byte(words)); err != nil {
		return "", err
	}
	kind, answer, err := stream.ReadMessage()
	if err != nil {
		return "", err
	}
	who, ok := strings.CutSuffix(string(answer), " heard "+words)
	if kind != websocket.TextMessage || !ok {
		return "", fmt.Errorf("the app answered %q", answer)
	}
	return who, nil
}

// Opens the page and the WebSocket again with the session the browser holds, once the site answers.
func (self *userWeb1Browser) reopens(ctx context.Context, t testing.TB, site *userWeb1Site, app *userWeb1App) *websocket.Conn {
	t.Helper()
	self.opens(ctx, t, site, app, "/")
	stream := self.talk(ctx, t, site)
	self.says(t, stream, "back again")
	return stream
}

// Downloads the app's file on one connection to its last byte, and compares what the visitor sent and got with what the
// edge passed on: the two are the same bytes, and hold nothing a person could read.
func (self *userWeb1Browser) downloadsThroughEdge(ctx context.Context, t testing.TB, site *userWeb1Site, app *userWeb1App) {
	t.Helper()
	visitCtx, cancel := context.WithTimeout(ctx, self.world.settings.VisitTimeout)
	defer cancel()
	visitor, conn, err := self.handshake(visitCtx, site.serverName, site.port, &tls.Config{NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Fatalf("%s's connection for the download: %v", self.name, err)
	}
	defer conn.Close()
	request, err := http.NewRequestWithContext(visitCtx, http.MethodGet, site.origin+userWeb1DownloadPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range userWeb1SameSite {
		request.Header.Set(name, value)
	}
	request.Header.Set("X-Note", app.canary)
	for _, cookie := range self.client.Jar.Cookies(request.URL) {
		request.AddCookie(cookie)
	}
	request.Close = true
	if err := request.Write(visitor); err != nil {
		t.Fatal(err)
	}
	// to the site's own end of the stream, then to the connection's
	answer, err := io.ReadAll(visitor)
	if err != nil {
		t.Fatalf("%s's download broke off after %d bytes: %v", self.name, len(answer), err)
	}
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatalf("the edge did not end the download's connection: %v", err)
	}
	if want := app.content(userWeb1DownloadPath); !bytes.HasPrefix(answer, []byte("HTTP/1.1 200 ")) || !bytes.HasSuffix(answer, want) {
		t.Fatalf("%s's download of %d bytes is not the app's file", self.name, len(answer))
	}
	up, down := conn.wire.both()
	edge := self.world.edge.find(up)
	if edge == nil {
		t.Fatal("the edge opened no stream for the download's connection")
	}
	edgeUp, edgeDown := edge.both()
	if !bytes.Equal(up, edgeUp) || !bytes.Equal(down, edgeDown) {
		t.Fatalf("the edge changed the connection: %d bytes sent and %d passed on, %d answered and %d passed back", len(up), len(edgeUp), len(edgeDown), len(down))
	}
	if edge.listener != site.native.Binding.ClientId {
		t.Fatalf("the edge opened the download's stream to %s, not to the %s", edge.listener, site.native.Name)
	}
	for _, readable := range []string{app.canary, "__Host-ur-session", userWeb1DownloadPath, "HTTP/1.1"} {
		if bytes.Contains(edgeUp, []byte(readable)) || bytes.Contains(edgeDown, []byte(readable)) {
			t.Fatalf("the edge could read %q of the download", readable)
		}
	}
	block := app.content(userWeb1DownloadPath)[:32]
	if bytes.Contains(edgeDown, block) {
		t.Fatal("the edge could read the file itself")
	}
}

// The name answers nobody: the edge ends each handshake with an alert, and shows no certificate.
func (self *userWeb1World) namesNobody(ctx context.Context, t testing.TB, site *userWeb1Site) {
	t.Helper()
	visitor := self.browser(t, "a late visitor")
	if err := s5Wait(ctx, func() error {
		visitCtx, cancel := context.WithTimeout(ctx, self.settings.VisitTimeout)
		defer cancel()
		_, conn, err := visitor.handshake(visitCtx, site.serverName, site.port, &tls.Config{})
		if err == nil {
			conn.Close()
			return errors.New("the name still answers")
		}
		var remote *net.OpError
		if !errors.As(err, &remote) || remote.Op != "remote error" ||
			(remote.Err.Error() != "tls: internal error" && remote.Err.Error() != "tls: unrecognized name") {
			return fmt.Errorf("the edge did not refuse the visitor: %w", err)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s after its publish ended: %v", site.host, err)
	}
}

// One request the app saw.
type userWeb1AppRequest struct {
	path string
	// the front's own cookies it carried, none ever
	frontCookies []string
	// the note a visitor's page sent, and its Authorization
	note, authorization string
}

// Dana's app, a program on the device's own loopback port: a page, a large file and a WebSocket.
type userWeb1App struct {
	name   string
	server *httptest.Server
	canary string
	page   []byte
	file   []byte

	stateLock sync.Mutex
	requests  []userWeb1AppRequest
}

// name is on the page, so a visitor tells two devices' apps apart; seed makes the file.
func newUserWeb1App(t testing.TB, name, canary string, seed uint64, fileByteCount int) *userWeb1App {
	t.Helper()
	key := sha256.Sum256([]byte(fmt.Sprintf("%s %d", name, seed)))
	file := make([]byte, fileByteCount)
	// seeded, so each visitor can be held to the bytes the app made
	rand.NewChaCha8(key).Read(file)
	app := &userWeb1App{name: name, canary: canary, file: file,
		page: []byte("<!doctype html><title>Dana's app</title><p>" + name + " " + canary + "</p>")}
	app.server = httptest.NewServer(app)
	t.Cleanup(app.server.Close)
	return app
}

// The app behind the site, which notes what of the front reached it.
func (self *userWeb1App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	request := userWeb1AppRequest{path: r.URL.Path, note: r.Header.Get("X-Note"), authorization: r.Header.Get("Authorization")}
	for _, cookie := range r.Cookies() {
		if strings.HasPrefix(strings.ToLower(cookie.Name), "__host-ur-") {
			request.frontCookies = append(request.frontCookies, cookie.Name)
		}
	}
	if r.Header.Get("X-Forwarded-Proto") == "https" {
		// the front's requests; its probe of the port carries none
		self.stateLock.Lock()
		self.requests = append(self.requests, request)
		self.stateLock.Unlock()
	}
	switch r.URL.Path {
	case "/":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(self.page)
	case userWeb1DownloadPath:
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(self.file)))
		w.Write(self.file)
	case userWeb1TalkPath:
		upgrader := websocket.Upgrader{}
		stream, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer stream.Close()
		for {
			kind, words, err := stream.ReadMessage()
			if err != nil || stream.WriteMessage(kind, append([]byte(self.name+" heard "), words...)) != nil {
				return
			}
		}
	default:
		http.NotFound(w, r)
	}
}

// 127.0.0.1's port, as Dana gives it to `ur`.
func (self *userWeb1App) target() string {
	_, port, _ := net.SplitHostPort(self.server.Listener.Addr().String())
	return port
}

// The bytes the app serves at path.
func (self *userWeb1App) content(path string) []byte {
	if path == userWeb1DownloadPath {
		return self.file
	}
	return self.page
}

// How many requests of visitors reached the app.
func (self *userWeb1App) served() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.requests)
}

// No visitor's cookie of the front's reached the app.
func (self *userWeb1App) checkCookies(t testing.TB) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, request := range self.requests {
		if len(request.frontCookies) != 0 {
			t.Errorf("the app saw the front's own cookies %q at %s", request.frontCookies, request.path)
		}
	}
}
