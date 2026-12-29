//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of MERGE-8 to MERGE-12: networks that publish local services through the real TLS edge, the issuer their
// visitors sign in at, and visitors who choose the address each of their connections comes from.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httptrace"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/tlsedgeservice"
)

const (
	// What the front's own pages answer at on every audience, which no local service sees.
	mergeTlsTopUpPath = "/.well-known/ur/top-up"
	// What only the sites' owners and their signed-in visitors may read.
	mergeTlsSecret = "canary-6e1f8b the ledger of the back room"
	// How often the edge reads its mounted charge keys, far more often than a deployed one, so a case waits for a read
	// rather than for ten minutes.
	mergeTlsKeysReload = 200 * time.Millisecond
)

// One world of a merge case.
type mergeTlsWorld struct {
	*World
	closing     *caseClose
	space       *sdk.NetworkSpace
	stack       *dnsCertsStack
	issuer      *url.URL
	issuerRoots *x509.CertPool
	// The set the deployed issuer signs with apart from its charge keys.
	signers []*oauth.SignerKey
	// the charge key it signs with as the world opens
	charge *oauth.SignerKey
	mount  *mergeTlsMount
	issued *mergeTlsIssuer
	// the run's fault, which user_merge_fault_test.go puts on what the case's visitors and publishers ask
	qualification *userReviewQualification
	// passes the case's next checkpoint, where a run under chaos may lose the vault host
	checkpoint func(t testing.TB)
	// whether the case holds a signed log of its own to the close (keepsRecord)
	recorded bool
	// what each network was to pay the edge for at the last settle, nil before the first, and whether a case visits on
	// after it
	paidByteCounts map[server.Id]int64
	visitsOn       bool

	seenLock sync.Mutex
	// everything a site or the issuer answered a visitor
	seen []byte
	// each connection a browser opened to a site
	wires    []*mergeTlsWire
	browsers []*mergeTlsBrowser
}

// A browser's connection to a site, and how much came over it.
type mergeTlsWire struct {
	net.Conn
	receivedByteCount atomic.Int64
}

// Counts what was received.
func (self *mergeTlsWire) Read(p []byte) (int, error) {
	n, err := self.Conn.Read(p)
	self.receivedByteCount.Add(int64(n))
	return n, err
}

// Every byte of every answer a visitor got, headers and body.
func (self *mergeTlsWorld) answered() []byte {
	self.seenLock.Lock()
	defer self.seenLock.Unlock()
	return bytes.Clone(self.seen)
}

// Runs the case name's body on a world of its own, in a process of its own: a front's issuer client reads the process's
// system roots once, which are this fixture's authority there. The body passes checkpointCount checkpoints.
func runMergeTls(t *testing.T, name string, checkpointCount int, configure func(*WorldSettings), body func(context.Context, testing.TB, *mergeTlsWorld)) {
	t.Helper()
	qualification := qualifyUserReview(t, name, checkpointCount)
	requireUserSdkFixture(t)
	if !inComputeTlsChild(t) {
		if !t.Failed() {
			qualification.ranInChild()
		}
		return
	}
	closing := newCaseClose(t, name, defaultPebbleCaseCloseSettings(name))
	closing.leaveOut("each request is taken from the service that got it, one at a time", sidecartest.CaseCheckOnce)
	e2eTestEnv().Run(t, func(t testing.TB) {
		mount := &mergeTlsMount{read: make(chan struct{})}
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			t.Setenv("SSL_CERT_FILE", os.Getenv(connect.ExtraRootCAFileEnv))
			configureUserDay1Release(settings)
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			settings.ProSidecarLimits["config_bases_per_min"] = 6000
			settings.CaseClose = closing
			settings.TlsEdgeCharge = &worldTlsEdgeCharge{Keys: mount.load, ReloadInterval: mergeTlsKeysReload, Clients: mount.serve}
			if configure != nil {
				configure(settings)
			}
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		// without it every network counts as new, which publishes one name alone
		world.T3().OnClose(itBridgeInstallAbuseStanding(world.T3().Context()))
		self := &mergeTlsWorld{World: world, closing: closing, space: space, mount: mount, issued: &mergeTlsIssuer{}, issuerRoots: x509.NewCertPool(), qualification: qualification}
		defer self.installIssuer(t)()
		authority, err := os.ReadFile(os.Getenv(connect.ExtraRootCAFileEnv))
		if err != nil || !self.issuerRoots.AppendCertsFromPEM(authority) {
			t.Fatalf("the issuer has no certificate authority: %v", err)
		}
		if self.issuer, err = url.Parse(world.T3().Api().Settings().AuthOrigin); err != nil || self.issuer.Hostname() != "auth.s12.localhost" || self.issuer.String() != oauth.Issuer() {
			t.Fatalf("the world's issuer is %v, not its own %s: %v", self.issuer, oauth.Issuer(), err)
		}
		self.stack = startDnsCertsOnWorld(t, defaultDnsCertsSettings(), world)
		capture := world.T3().Net().Capture()
		// a device's order at api's certs routes carries its service token, and the edge and the certs worker each their
		// own key at the dns API
		for kind, source := range map[string]string{"service_token": "api request head", "dns_internal_credential": WorldBlockDns + " request head"} {
			if err := capture.ExpectCredential(kind, sidecartest.PrivacyClassHandler, source); err != nil {
				t.Fatal(err)
			}
		}
		// Nothing a service answers a signed-in visitor is anything a server of ours stores or logs.
		const page = "what the published service says"
		capture.Forbid(page, []byte(mergeTlsSecret))
		self.checkpoint = func(t testing.TB) {
			t.Helper()
			qualification.checkpoint(t, world)
		}
		body(ctx, t, self)
		if !self.recorded {
			closing.leaveOut("the case's visitors sign in at the issuer and pay the edge, which no signed log records", sidecartest.CaseCheckRecord)
		}
		// a case that signs nobody in has a canary of its own
		if answers := string(self.answered()); strings.Contains(answers, mergeTlsSecret) {
			closing.Plant(capture, page, mergeTlsSecret)
			closing.Screens().Showed("a visitor's browser", "the sites' answers", answers)
			closing.Screens().Says("a visitor's browser", "the sites' answers", mergeTlsSecret)
		}
		if self.paidByteCounts == nil {
			self.settle(ctx, t)
		}
		self.expectLedger()
		closing.finish(ctx, t)
		if !t.Failed() {
			qualification.finish(t)
		}
	})
}

// Keeps what client holds of its network's signed log for the close: a client lets go of the older entries as the
// network's config is saved again, so a case that saves it more than once calls this between (caseClose.hearLog).
func (self *mergeTlsWorld) hears(ctx context.Context, t testing.TB, client *sidecar.ConfigClient) {
	t.Helper()
	if err := self.closing.hearLog(ctx, client); err != nil {
		t.Fatalf("read the network's log for the close: %v", err)
	}
}

// Holds client's signed log to the close, as authorityRecord does, for a case that made what stands there.
func (self *mergeTlsWorld) keepsRecord(name string, client *sidecar.ConfigClient, deviceNames map[sidecar.Id]string) *sidecartest.CaseRecord {
	self.recorded = true
	return self.closing.authorityRecord(name, client, deviceNames)
}

// Closes every visitor's browser, restarts the edge, which drains until the last connection has ended, and holds the
// ledger to what the edge recorded: each connection has a record, the visitor's network pays for the bytes after its
// bind and the site's for the rest, and every network's tls meter holds that to the byte.
func (self *mergeTlsWorld) settle(ctx context.Context, t testing.TB) {
	t.Helper()
	browsers := func() []*mergeTlsBrowser {
		self.seenLock.Lock()
		defer self.seenLock.Unlock()
		return slices.Clone(self.browsers)
	}()
	for _, browser := range browsers {
		browser.reconnect()
	}
	if err := self.Restart(WorldBlockTlsedge); err != nil {
		t.Fatal(err)
	}
	receivedByteCount := func() int64 {
		self.seenLock.Lock()
		defer self.seenLock.Unlock()
		sum := int64(0)
		for _, wire := range self.wires {
			sum += wire.receivedByteCount.Load()
		}
		return sum
	}()
	networks := self.T3().Networks()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := dnsCertsRetry(waitCtx, 250*time.Millisecond, func() error {
		paid, recordedByteCount := map[server.Id]int64{}, int64(0)
		for _, network := range networks {
			for _, record := range model.Testing_ReadTlsConnectionRecords(waitCtx, sidecar.Id(network.NetworkId), time.Now().Add(-time.Hour)) {
				recordedByteCount += record.ByteCount
				paid[network.NetworkId] += record.ByteCount - record.BoundByteCount
				if record.BoundByteCount != 0 {
					paid[server.Id(record.PayerNetworkId)] += record.BoundByteCount
				}
			}
		}
		if receivedByteCount == 0 || recordedByteCount < receivedByteCount {
			return fmt.Errorf("the edge sent the visitors %d bytes and recorded %d both ways", receivedByteCount, recordedByteCount)
		}
		ledgers, err := self.ReadLedgers(waitCtx, time.Time{})
		if err != nil {
			return err
		}
		for _, network := range networks {
			if metered := ledgers.Meters.ByteCount(network.NetworkId, sidecar.QuotaMeterTls); metered != paid[network.NetworkId] {
				return fmt.Errorf("%s is to pay for %d bytes and pays for %d: %s", network.Name, paid[network.NetworkId], metered, ledgers.Meters.Describe(network.NetworkId))
			}
		}
		self.paidByteCounts = paid
		return nil
	}); err != nil {
		t.Fatalf("who pays for the visitors' connections: %v", err)
	}
}

// Holds the transfer ledger at the close to the last settle, and to more where the case visited on.
func (self *mergeTlsWorld) expectLedger() {
	networks := self.T3().Networks()
	ledger := self.closing.transferLedger(networks...)
	for _, network := range networks {
		cause, byteCount := sidecar.QuotaMeterTls+" "+network.Name, self.paidByteCounts[network.NetworkId]
		switch {
		case byteCount == 0:
			ledger.MovesNothing(cause, network.Name)
		case self.visitsOn:
			ledger.DrawsAtLeast(cause, network.Name, byteCount)
		default:
			ledger.Moves(cause, network.Name, -byteCount)
		}
		// what the devices keep in their repos and say to each other
		for _, meter := range []string{sidecar.QuotaMeterEvs, sidecar.QuotaMeterRelay} {
			ledger.DrawsAtMost(meter+" "+network.Name, network.Name, self.closing.settings.RelayMostByteCount)
		}
	}
}

// The issuer's sets as auth.yml lists them on a deployed api, with one charge key, whose public half the edge mounts.
func (self *mergeTlsWorld) installIssuer(t testing.TB) func() {
	t.Helper()
	for _, set := range []oauth.SignerKeySet{oauth.SignerKeySetService, oauth.SignerKeySetMcp} {
		key, err := oauth.SigningKeyOf(set)
		if err != nil {
			t.Fatal(err)
		}
		self.signers = append(self.signers, key)
	}
	self.signers = append(self.signers, oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetId))
	self.charge = oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetCharge)
	restore := self.signCharges(self.charge)
	self.mountCharges(t)
	self.T3().Api().SetApiHook(self.issued.answer)
	return restore
}

// Has the issuer sign its charge grants with the first of keys, listing the rest, until the returned end.
func (self *mergeTlsWorld) signCharges(keys ...*oauth.SignerKey) func() {
	return oauth.Testing_SetSignerKeys(append(slices.Clone(self.signers), keys...)...)
}

// Syncs the issuer's public charge keys to the edge's mount, as an operator does after it changed them.
func (self *mergeTlsWorld) mountCharges(t testing.TB) {
	t.Helper()
	document, err := json.Marshal(&oauth.PublicJwksDocument{Issuer: oauth.Issuer(), Keys: oauth.PublicJwks(oauth.SignerKeySetCharge).Keys})
	if err != nil {
		t.Fatal(err)
	}
	self.mount.write(document)
}

// The file of public charge keys in the edge, and the edge's clients.
type mergeTlsMount struct {
	stateLock sync.Mutex
	document  []byte
	// how often the edge read document, and a channel closed at its next read
	readCount int
	read      chan struct{}
	clients   []*sidecar.SocketEdgeClient
}

// Puts a new document in place, which nobody has read yet.
func (self *mergeTlsMount) write(document []byte) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.document, self.readCount = document, 0
}

// See worldTlsEdgeCharge.Keys.
func (self *mergeTlsMount) load() (*sidecar.TlsChargeGrantKeys, error) {
	document := func() []byte {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.readCount++
		close(self.read)
		self.read = make(chan struct{})
		return self.document
	}()
	return sidecar.ParseTlsChargeGrantKeys(document)
}

// Waits until the edge verifies with what the mount holds now. It keeps a set before it reads the next, so its second
// read says that it kept the first.
func (self *mergeTlsMount) awaitLoaded(ctx context.Context, t testing.TB) {
	t.Helper()
	for {
		readCount, read := func() (int, chan struct{}) {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.readCount, self.read
		}()
		if 2 <= readCount {
			return
		}
		select {
		case <-read:
		case <-ctx.Done():
			t.Fatalf("the edge read its mounted charge keys %d times: %v", readCount, ctx.Err())
		}
	}
}

// See worldTlsEdgeCharge.Clients.
func (self *mergeTlsMount) serve(clients []*sidecar.SocketEdgeClient) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.clients = slices.Clone(clients)
}

// Has every client of the edge answer binds with answer until the returned end, which says how many it answered.
func (self *mergeTlsMount) answerBinds(t testing.TB, answer func() ([]byte, error)) func() int {
	t.Helper()
	clients := func() []*sidecar.SocketEdgeClient {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.clients
	}()
	if len(clients) == 0 {
		t.Fatal("the edge has no clients")
	}
	restores := []func(){}
	var count atomic.Int64
	for _, client := range clients {
		restore, err := client.Subprotocol.ReplaceHandlerForTest(protocol.MessageType_TLS_CHARGE_BIND, func(context.Context, *sidecar.SubprotocolRequest) ([]byte, error) {
			count.Add(1)
			return answer()
		}, nil)
		if err != nil {
			t.Fatalf("answer the edge's binds: %v", err)
		}
		restores = append(restores, restore)
	}
	return func() int {
		for _, restore := range restores {
			restore()
		}
		return int(count.Load())
	}
}

// What the issuer's token endpoint answers the fronts.
type mergeTlsIssuer struct {
	stateLock sync.Mutex
	answers   []*mergeTlsTokens
	// changes the next answer, once
	forge func(*mergeTlsTokens)
}

// The token endpoint's answer to a visitor's sign-in.
type mergeTlsTokens struct {
	IdToken     string `json:"id_token"`
	ChargeGrant string `json:"charge_grant"`
	ExpiresIn   int    `json:"expires_in"`
}

// See sidecart3.T3ApiHook: keeps each token answer, and changes the one a case forges.
func (self *mergeTlsIssuer) answer(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
	response, err := serve()
	if err != nil || request.URL.Path != "/oauth/token" || response.StatusCode != http.StatusOK {
		return response, err
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	fields := map[string]any{}
	tokens := &mergeTlsTokens{}
	if err := errors.Join(json.Unmarshal(body, &fields), json.Unmarshal(body, tokens)); err != nil {
		return nil, err
	}
	forge := func() func(*mergeTlsTokens) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		forge := self.forge
		self.forge = nil
		return forge
	}()
	if forge != nil {
		forge(tokens)
		fields["id_token"] = tokens.IdToken
		if fields["charge_grant"] = tokens.ChargeGrant; tokens.ChargeGrant == "" {
			delete(fields, "charge_grant")
		}
		if body, err = json.Marshal(fields); err != nil {
			return nil, err
		}
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.answers = append(self.answers, tokens)
	response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	response.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return response, nil
}

// The newest answer.
func (self *mergeTlsIssuer) last(t testing.TB) *mergeTlsTokens {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.answers) == 0 {
		t.Fatal("the issuer answered no sign-in")
	}
	return self.answers[len(self.answers)-1]
}

// Has forge change the tokens the issuer makes next.
func (self *mergeTlsIssuer) forgeNext(forge func(*mergeTlsTokens)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.forge = forge
}

// The settings of a device that publishes in this world.
func (self *mergeTlsWorld) configure(_ string, settings *sidecar.SidecarSettings) {
	settings.UserRoot = userStoreLabelRoot
	settings.Tls.CertsResource = self.T3().Api().ServiceOrigin("certs")
}

// Makes network old and paid enough to publish names.
func (self *mergeTlsWorld) admit(ctx context.Context, t testing.TB, network *WorldNetwork) {
	t.Helper()
	if err := worldAgeNetwork(ctx, network.NetworkId, self.stack.settings.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := self.VerifyNetwork(ctx, network, false, self.stack.settings.Tls); err != nil {
		t.Fatal(err)
	}
}

// A device that publishes, and what it published.
type mergeTlsPublisher struct {
	world     *mergeTlsWorld
	network   *WorldNetwork
	device    *sidecart3.T3Device
	component *sidecar.TlsComponent
	gate      *sidecar.ApprovalGate
	// where the device's own services read their visitor key
	directory string
	// ends component
	stop  func()
	sites []*mergeTlsSite
	// whether its first publish got the device its certificate
	certified bool
}

// Runs on device what its daemon publishes with: its approval gate, its sockets, its network's label from api and its
// TLS component. network's policy is saved before.
func (self *mergeTlsWorld) publisher(ctx context.Context, t testing.TB, network *WorldNetwork, device *sidecart3.T3Device) *mergeTlsPublisher {
	t.Helper()
	core, settings := device.Sidecar(), self.stack.settings
	gate, err := self.InstallApprovalGate(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.StartSockets(ctx, device); err != nil {
		t.Fatal(err)
	}
	if err := self.AwaitSockets(ctx, device, settings.Tls); err != nil {
		t.Fatal(err)
	}
	if _, err := core.AddComponent(core.NewNetworkLabelRefreshComponent(nil)); err != nil {
		t.Fatal(err)
	}
	labels, err := core.NetworkLabels()
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, settings.Tls.Timeout)
	defer cancel()
	if err := dnsCertsRetry(waitCtx, settings.Tls.RetryInterval, func() error {
		if !slices.ContainsFunc(labels.Networks(), func(row sidecar.NetworkLabelRow) bool {
			return row.NetworkId == sidecar.Id(network.NetworkId) && row.Root == userStoreLabelRoot && row.Label != ""
		}) {
			return errors.New("api has not named the network's label")
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: %v", device.Name, err)
	}
	// the state directory of a daemon is private to its account, which the visitor key's delivery checks
	state := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(state, "tls", core.Identity().NetworkId.String())
	component, stop := prepareUserDay1Publisher(ctx, t, self.World, device, directory)
	publisher := &mergeTlsPublisher{world: self, network: network, device: device, component: component, gate: gate, directory: directory, stop: stop}
	self.T3().OnClose(func() { publisher.stop() })
	if err := self.T3().SyncGates(ctx, network.NetworkId, device.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}

	if err := dnsCertsRetry(waitCtx, settings.Tls.RetryInterval, func() error {
		if standing, loaded := self.stack.apiCertsAbuse.Standing(connect.Id(network.NetworkId)); !loaded || !standing.Known() || standing == sidecar.AbuseStandingSuspended {
			return fmt.Errorf("api's certs see its standing %q, loaded %t", standing, loaded)
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: %v", device.Name, err)
	}
	return publisher
}

// Publishes what settings asks, as a rule or an approval lets the device. Its first publish orders the certificate the
// device serves all its names under, which api takes only from a device that may publish, and the certs worker is told
// of the order rather than left to its next pass.
func (self *mergeTlsPublisher) publishTls(ctx context.Context, settings *sidecar.TlsPublishSettings) (*sidecar.TlsPublishResult, error) {
	core := self.device.Sidecar()
	if self.certified {
		return core.PublishTls(ctx, settings)
	}
	stack := self.world.stack
	orderCtx, cancel := context.WithTimeout(ctx, stack.settings.OrderTimeout)
	defer cancel()
	order := &dnsCertsPublisher{Network: &dnsCertsNetwork{WorldNetwork: self.network}, Device: self.device, Component: self.component, SidecarId: core.Identity().SidecarId}
	var result *sidecar.TlsPublishResult
	var publishing sync.WaitGroup
	publishing.Go(func() {
		published, err := core.PublishTls(orderCtx, settings)
		result = published
		order.ordered(nil, err)
	})
	err := dnsCertsAwaitRows(orderCtx, []*dnsCertsPublisher{order}, stack.settings, func(publisher *dnsCertsPublisher, rows []*sidecar.TlsCertRecord) bool {
		_, err := publisher.Order()
		return len(rows) != 0 || err != nil
	})
	if err == nil {
		_, err = dnsCertsKick(orderCtx, "tls_cert_orders")
	}
	if err != nil {
		cancel()
	}
	publishing.Wait()
	if _, publishErr := order.Order(); err != nil || publishErr != nil {
		return nil, fmt.Errorf("%w\n%s", errors.Join(publishErr, err), stack.DescribeCerts())
	}
	self.certified = true
	return result, nil
}

// The rule that lets the network's own members publish host for audience until tomorrow, terms its further fields.
func mergeTlsRule(host, audience string, terms ...string) string {
	return fmt.Sprintf(`{"src":["autogroup:member"],"dst":["dns:%s","sock:tls/443/%s"],"allow":["publish","listen"],"audience":%q,"app_mode":"http","expires":%q%s}`,
		host, host, audience, time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339), strings.Join(append([]string{""}, terms...), ","))
}

// The policy that lets a member publish each of hosts for a day once approver, on a device, lets this one publish.
func mergeTlsRequests(t testing.TB, approver string, hosts ...string) string {
	t.Helper()
	return mergeTlsRequestsOf(t, approver, 1, hosts...)
}

// The same policy, where a request needs the word of approvers people.
func mergeTlsRequestsOf(t testing.TB, approver string, approvers int, hosts ...string) string {
	t.Helper()
	targets := []string{}
	for _, host := range hosts {
		targets = append(targets, "dns:"+host, "sock:tls/443/"+host)
	}
	policy, err := json.Marshal(map[string]any{"requests": []map[string]any{{
		"src": []string{"autogroup:member"}, "dst": targets, "allow": []string{"publish", "listen"},
		"maxExpiry": "24h", "approver": []string{approver}, "approvers": approvers, "evidence": []string{"device"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(policy)
}

// A person's network of one desktop that publishes under rules.
func (self *mergeTlsWorld) owner(ctx context.Context, t testing.TB, name string, rules ...string) *mergeTlsPublisher {
	t.Helper()
	network, err := self.AddNetwork(ctx, name, 1, self.configure)
	if err != nil {
		t.Fatal(err)
	}
	self.admit(ctx, t, network)
	if _, err := self.SaveAclPolicy(ctx, network, network.Owner(), worldAclPolicy(rules...)); err != nil {
		t.Fatal(err)
	}
	return self.publisher(ctx, t, network, network.Owner())
}

// Dana's Team, whose members are not their users, and her desktop, which publishes under policy, the document of its
// rules.
func (self *mergeTlsWorld) team(ctx context.Context, t testing.TB, name string, policy string) (*WorldTeam, *mergeTlsPublisher) {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.Tags = name, nil
	settings.SidecarLimits["config_bases_per_min"] = 6000
	settings.OwnerDeviceSettings = self.configure
	team, err := self.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatal(err)
	}
	self.admit(ctx, t, team.WorldNetwork)
	if _, err := self.SaveAclPolicy(ctx, team.WorldNetwork, team.WorldNetwork.Owner(), policy); err != nil {
		t.Fatal(err)
	}
	self.hears(ctx, t, team.WorldNetwork.Owner().Follower().Client())
	return team, self.publisher(ctx, t, team.WorldNetwork, team.WorldNetwork.Owner())
}

// A member the Team's owner invites, with count devices of theirs.
func joinMergeTeam(ctx context.Context, t testing.TB, team *WorldTeam, name string, count int, configure func(name string, settings *sidecar.SidecarSettings)) (*WorldTeamMember, []*sidecart3.T3Device) {
	t.Helper()
	person, err := team.world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	desktop := team.WorldNetwork.Owner()
	invite, err := team.Invite(ctx, team.Owner, desktop, person.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	if err != nil {
		t.Fatal(err)
	}
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, desktop, member); err != nil {
		t.Fatal(err)
	}
	devices, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{Root: member.Root, MemberId: member.MemberId, Count: count, Settings: configure})
	if err != nil {
		t.Fatalf("enroll %s's devices: %v", name, err)
	}
	if err := team.AdmitMemberDevices(ctx, member, invite, devices); err != nil {
		t.Fatalf("admit %s's devices: %v", name, err)
	}
	return member, devices
}

// One published name and the service behind it.
type mergeTlsSite struct {
	publisher *mergeTlsPublisher
	host      string
	origin    string
	service   *mergeTlsService
	// what its publish asked
	settings *sidecar.TlsPublishSettings
}

// The socket's name, as the policy and the rules spell it.
func (self *mergeTlsSite) name() string {
	return "tls/443/" + self.host
}

// Publishes host at a new local service, and waits until a visitor reaches its front.
func (self *mergeTlsPublisher) publish(ctx context.Context, t testing.TB, settings *sidecar.TlsPublishSettings) *mergeTlsSite {
	t.Helper()
	service := startMergeTlsService(t)
	settings.Target = strings.TrimPrefix(service.server.URL, "http://")
	result, err := self.publishTls(ctx, settings)
	if err != nil {
		t.Fatalf("publish %s: %v", settings.Host, err)
	}
	return self.serve(ctx, t, settings, result, service)
}

// Publishes the site again as it was, at the service that still runs.
func (self *mergeTlsSite) republish(ctx context.Context, t testing.TB) {
	t.Helper()
	if _, err := self.publisher.device.Sidecar().PublishTls(ctx, self.settings); err != nil {
		t.Fatalf("publish %s again: %v", self.host, err)
	}
	self.publisher.await(ctx, t, self)
	self.probed(t)
}

// Takes what the service got as the desktop published it: the desktop's own look at the page there (§13.10), which
// names no visitor.
func (self *mergeTlsSite) probed(t testing.TB) {
	t.Helper()
	for _, request := range self.service.take() {
		if request.uri != "/" || request.host != self.settings.Target || request.header.Get("Authorization") != "" {
			t.Errorf("while %s was published the service got %s for %s", self.host, request.uri, request.host)
		}
	}
}

// The site of a publish that went through, once a visitor reaches its front.
func (self *mergeTlsPublisher) serve(ctx context.Context, t testing.TB, settings *sidecar.TlsPublishSettings, result *sidecar.TlsPublishResult, service *mergeTlsService) *mergeTlsSite {
	t.Helper()
	if len(result.ServerNames) != 1 || result.Url != "https://"+result.ServerNames[0] {
		t.Fatalf("%s is published as %+v", settings.Host, result)
	}
	site := &mergeTlsSite{publisher: self, host: settings.Host, origin: result.Url, service: service, settings: settings}
	self.sites = append(self.sites, site)
	service.verifyWith(&sidecar.TlsVisitorService{
		Directory: self.directory, Name: site.name(), LocalAddress: strings.TrimPrefix(service.server.URL, "http://"), Origin: site.origin,
	})
	self.await(ctx, t, site)
	site.probed(t)
	return site
}

// Waits until a visitor reaches site's front.
func (self *mergeTlsPublisher) await(ctx context.Context, t testing.TB, site *mergeTlsSite) {
	t.Helper()
	settings := self.world.stack.settings.Tls
	waitCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	visitor := self.world.browser(t, "", settings.VisitorAddress.Addr().String())
	if err := dnsCertsRetry(waitCtx, settings.RetryInterval, func() error {
		answer, err := visitor.send(waitCtx, http.MethodGet, site.origin+mergeTlsTopUpPath, nil)
		if err != nil {
			return err
		}
		if answer.StatusCode != http.StatusOK {
			return fmt.Errorf("the front answered %d", answer.StatusCode)
		}
		return nil
	}); err != nil {
		t.Fatalf("reach %s: %v; %s", site.host, err, worldTlsServerState(ctx, self.network.NetworkId, userStoreLabelRoot+"."))
	}
}

// Ends the desktop's TLS and runs it again, as a daemon that restarted does, and publishes its sites again.
func (self *mergeTlsPublisher) restart(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stop()
	component, stop := prepareUserDay1Publisher(ctx, t, self.world.World, self.device, self.directory)
	self.component, self.stop = component, stop
	for _, site := range self.sites {
		site.republish(ctx, t)
	}
}

// A service on the publisher's own machine, which trusts its front's visitor token alone.
type mergeTlsService struct {
	server *httptest.Server
	// the time it checks a token at, set before the first request
	clock func() time.Time

	stateLock sync.Mutex
	visitors  *sidecar.TlsVisitorService
	requests  []*mergeTlsRequest
	// every request it ever got
	all []*mergeTlsRequest
}

// One request as the service got it.
type mergeTlsRequest struct {
	uri    string
	host   string
	header http.Header
	// the bearer it carried, and whom the service verified it to name, nil for a bearer it does not trust
	bearer  string
	visitor *sidecar.TlsVisitorToken
}

// The web service behind a published site, which notes each request it is asked.
func startMergeTlsService(t testing.TB) *mergeTlsService {
	t.Helper()
	self := &mergeTlsService{clock: time.Now}
	self.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := &mergeTlsRequest{uri: r.RequestURI, host: r.Host, header: r.Header.Clone()}
		visitors := func() *sidecar.TlsVisitorService {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.visitors
		}()
		if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			request.bearer = bearer
			if visitor, err := visitors.VerifyVisitorToken(bearer, self.clock()); err == nil {
				request.visitor = visitor
			}
		}
		func() {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.requests, self.all = append(self.requests, request), append(self.all, request)
		}()
		if request.visitor == nil {
			io.WriteString(w, "anyone may read this")
			return
		}
		io.WriteString(w, mergeTlsSecret)
	}))
	t.Cleanup(self.server.Close)
	return self
}

// Names who verifies the service's visitors.
func (self *mergeTlsService) verifyWith(visitors *sidecar.TlsVisitorService) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.visitors = visitors
}

// The requests the service got since the last take.
func (self *mergeTlsService) take() []*mergeTlsRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	requests := self.requests
	self.requests = nil
	return requests
}

// Every request the service ever got.
func (self *mergeTlsService) every() []*mergeTlsRequest {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.all)
}

// The newest token the service trusted.
func (self *mergeTlsService) token(t testing.TB) string {
	t.Helper()
	for _, request := range slices.Backward(self.every()) {
		if request.visitor != nil {
			return request.bearer
		}
	}
	t.Fatal("no visitor signed in at the service")
	return ""
}

// The one request the service got since the last take.
func (self *mergeTlsService) only(t testing.TB, when string) *mergeTlsRequest {
	t.Helper()
	requests := self.take()
	if len(requests) != 1 {
		uris := []string{}
		for _, request := range requests {
			uris = append(uris, request.host+request.uri)
		}
		t.Fatalf("the service got %d requests %s, want one: %q", len(requests), when, uris)
	}
	return requests[0]
}

// The service got nothing since the last take.
func (self *mergeTlsService) requireNone(t testing.TB, when string) {
	t.Helper()
	for _, request := range self.take() {
		t.Errorf("the service got %s %s", request.uri, when)
	}
}

// A person with an account and a network of their own.
type mergeTlsVisitor struct {
	name       string
	networkId  server.Id
	userId     server.Id
	credential string
}

// Opens an account with balanceByteCount of data to spend and nothing else.
func (self *mergeTlsWorld) visitor(ctx context.Context, t testing.TB, name string, balanceByteCount int64) *mergeTlsVisitor {
	t.Helper()
	settings := self.T3().Settings()
	store, balance := settings.NetworkStore, settings.NetworkBalanceByteCount
	defer func() { settings.NetworkStore, settings.NetworkBalanceByteCount = store, balance }()
	settings.NetworkStore, settings.NetworkBalanceByteCount = sidecart3.T3WorldStoreLocal, balanceByteCount
	network, err := self.T3().AddNetwork(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return self.account(ctx, t, name, network.OwnerUserId, network.NetworkId)
}

// The signed-in account of userId in networkId.
func (self *mergeTlsWorld) account(ctx context.Context, t testing.TB, name string, userId, networkId server.Id) *mergeTlsVisitor {
	t.Helper()
	credential, signIn, err := model.MintNetworkSignIn(ctx, userId, networkId, "password", false)
	if err != nil || signIn == nil || credential == "" {
		t.Fatalf("sign %s in to the issuer: %v", name, err)
	}
	return &mergeTlsVisitor{name: name, networkId: networkId, userId: userId, credential: credential}
}

// A browser with cookies of its own.
type mergeTlsBrowser struct {
	world *mergeTlsWorld
	// the account the person is signed in to at the issuer, "" for none
	credential string
	// where the sites see its connections come from, and where the issuer does
	source, issuerSource netip.Addr
	client               *http.Client
}

// An answer read whole.
type mergeTlsAnswer struct {
	*http.Response
	body []byte
	// the request went over a connection that had carried another
	reused bool
}

// A new browser of credential's, whose connections all come from address.
func (self *mergeTlsWorld) browser(t testing.TB, credential string, address string) *mergeTlsBrowser {
	t.Helper()
	source := netip.MustParseAddr(address)
	browser := &mergeTlsBrowser{world: self, credential: credential, source: source, issuerSource: source}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser.client = &http.Client{
		Jar: jar, Transport: &http.Transport{DialTLSContext: browser.dial}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	t.Cleanup(browser.client.CloseIdleConnections)
	self.seenLock.Lock()
	defer self.seenLock.Unlock()
	self.browsers = append(self.browsers, browser)
	return browser
}

// Reaches a published name through the lb of the source's own family, the issuer on its loopback address, and nothing
// else.
func (self *mergeTlsBrowser) dial(ctx context.Context, network, address string) (net.Conn, error) {
	settings := self.world.stack.settings.Tls
	ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
	defer cancel()
	if address == self.world.issuer.Host {
		dialer := tls.Dialer{Config: &tls.Config{RootCAs: self.world.issuerRoots, ServerName: self.world.issuer.Hostname(), MinVersion: tls.VersionTLS12}}
		return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", self.world.issuer.Port()))
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" || !strings.HasSuffix(host, "."+userStoreLabelRoot) {
		return nil, fmt.Errorf("a visitor of this world does not reach %s", address)
	}
	edge := self.world.settings.LbAddress
	if self.source.Is6() {
		edge = self.world.settings.LbIpv6Address
	}
	raw, err := self.world.DialLb(ctx, netip.AddrPortFrom(self.source, 50443), netip.AddrPortFrom(edge, 443))
	if err != nil {
		return nil, err
	}
	wire := &mergeTlsWire{Conn: raw}
	conn := tls.Client(wire, &tls.Config{RootCAs: self.world.stack.Pebble.Roots, ServerName: host, MinVersion: tls.VersionTLS12})
	if err := conn.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	// one that no front answered was no connection of a site's, and has no record
	self.world.seenLock.Lock()
	defer self.world.seenLock.Unlock()
	self.world.wires = append(self.world.wires, wire)
	return conn, nil
}

// Drops the connections the browser keeps, so its next request dials.
func (self *mergeTlsBrowser) reconnect() {
	self.client.CloseIdleConnections()
}

// This browser's cookies over other's connections, as another profile beside it that shares them would have.
func (self *mergeTlsBrowser) over(other *mergeTlsBrowser) *mergeTlsBrowser {
	shared := *self
	client := *self.client
	client.Transport = other.client.Transport
	shared.client = &client
	return &shared
}

// One request, adjusted by adjust. A request to the issuer carries the visitor's address as the lb in front of api
// writes it.
func (self *mergeTlsBrowser) send(ctx context.Context, method, address string, adjust func(*http.Request)) (*mergeTlsAnswer, error) {
	answer := &mergeTlsAnswer{}
	request, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { answer.reused = info.Reused },
	}), method, address, nil)
	if err != nil {
		return nil, err
	}
	if request.URL.Host == self.world.issuer.Host {
		request.Header.Set("X-UR-Forwarded-For", netip.AddrPortFrom(self.issuerSource, 50443).String())
	}
	if adjust != nil {
		adjust(request)
	}
	if answer.Response, err = self.client.Do(request); err != nil {
		return nil, err
	}
	defer answer.Body.Close()
	if answer.body, err = io.ReadAll(io.LimitReader(answer.Body, 4*1024*1024)); err != nil {
		return nil, err
	}
	head, err := httputil.DumpResponse(answer.Response, false)
	if err != nil {
		return nil, err
	}
	self.world.seenLock.Lock()
	defer self.world.seenLock.Unlock()
	self.world.seen = append(append(self.world.seen, head...), answer.body...)
	return answer, nil
}

// The headers of a person's own navigation, coming from site.
func mergeTlsNavigation(site string) func(*http.Request) {
	return func(request *http.Request) {
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Header.Set("Sec-Fetch-Site", site)
		request.Header.Set("Accept", "text/html")
	}
}

// Opens address as the person typing it does.
func (self *mergeTlsBrowser) visit(ctx context.Context, t testing.TB, address string) *mergeTlsAnswer {
	t.Helper()
	answer, err := self.send(ctx, http.MethodGet, address, mergeTlsNavigation("none"))
	if err != nil {
		t.Fatalf("open %s: %v", address, err)
	}
	return answer
}

// Fetches address from a script of the same site's page.
func (self *mergeTlsBrowser) fetch(ctx context.Context, t testing.TB, address string) *mergeTlsAnswer {
	t.Helper()
	answer, err := self.send(ctx, http.MethodGet, address, func(request *http.Request) {
		request.Header.Set("Sec-Fetch-Mode", "cors")
		request.Header.Set("Sec-Fetch-Dest", "empty")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
	})
	if err != nil {
		t.Fatalf("fetch %s: %v", address, err)
	}
	return answer
}

// The issuer's page answer sends the visitor to, which is origin's own sign-in.
func (self *mergeTlsWorld) login(t testing.TB, answer *mergeTlsAnswer, origin string) url.Values {
	t.Helper()
	login, err := answer.Location()
	if err != nil || answer.StatusCode != http.StatusFound || login.Host != self.issuer.Host || login.Path != "/oauth/authorize" ||
		login.Query().Get("client_id") != origin || login.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("%s did not ask for its own sign-in: status %d, %v", origin, answer.StatusCode, err)
	}
	return login.Query()
}

// The consent page's request for login, with what the page adds on approval.
func mergeTlsConsentRequest(login url.Values, accept *bool) *oauth.ConsentRequest {
	return &oauth.ConsentRequest{
		ClientId: login.Get("client_id"), RedirectUri: login.Get("redirect_uri"), ResponseType: login.Get("response_type"),
		Scope: login.Get("scope"), State: login.Get("state"), Nonce: login.Get("nonce"), Prompt: login.Get("prompt"),
		CodeChallenge: login.Get("code_challenge"), CodeChallengeMethod: login.Get("code_challenge_method"),
		UrInvites: login["ur_invite"], UrVisitorPays: login.Get("ur_visitor_pays"), AcceptCharge: accept,
	}
}

// Posts body to the issuer as the consent page does for the signed-in person.
func (self *mergeTlsBrowser) post(ctx context.Context, t testing.TB, path string, body any) *mergeTlsAnswer {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.send(ctx, http.MethodPost, self.world.issuer.ResolveReference(&url.URL{Path: path}).String(), func(request *http.Request) {
		request.Header.Set("Authorization", "Bearer "+self.credential)
		request.Header.Set("Content-Type", "application/json")
		request.Body, request.ContentLength = io.NopCloser(bytes.NewReader(encoded)), int64(len(encoded))
	})
	if err != nil {
		t.Fatalf("the issuer's %s: %v", path, err)
	}
	return answer
}

// Posts body as post does, and reads the issuer's answer into result: the
// status, and the error a refusal names.
func (self *mergeTlsBrowser) ask(ctx context.Context, t testing.TB, path string, body any, result any) (int, string) {
	t.Helper()
	answer := self.post(ctx, t, path, body)
	if answer.StatusCode != http.StatusOK {
		refusal := struct {
			Error       string `json:"error"`
			Description string `json:"error_description"`
		}{}
		if err := json.Unmarshal(answer.body, &refusal); err != nil {
			t.Fatalf("the issuer's %s answered %d: %s", path, answer.StatusCode, answer.body)
		}
		return answer.StatusCode, refusal.Error + ": " + refusal.Description
	}
	if result != nil {
		if err := json.Unmarshal(answer.body, result); err != nil {
			t.Fatal(err)
		}
	}
	return answer.StatusCode, ""
}

// What the consent page shows the person for the sign-in answer sends them to.
func (self *mergeTlsBrowser) consent(ctx context.Context, t testing.TB, login url.Values) *oauth.ConsentResult {
	t.Helper()
	shown := &oauth.ConsentResult{}
	if status, refusal := self.ask(ctx, t, "/oauth/consent", mergeTlsConsentRequest(login, nil), shown); status != http.StatusOK {
		t.Fatalf("the issuer refused the sign-in: %d, %s", status, refusal)
	}
	if shown.ClientUri != login.Get("client_id") {
		t.Fatalf("the consent page names %q, not %s", shown.ClientUri, login.Get("client_id"))
	}
	return shown
}

// Approves login at the issuer, accept the person's answer where the page asks who pays, and goes back to the site.
// It answers the front's answer to the callback.
func (self *mergeTlsBrowser) approve(ctx context.Context, t testing.TB, login url.Values, accept *bool) *mergeTlsAnswer {
	t.Helper()
	choice := &oauth.AuthorizeResult{}
	if status, refusal := self.ask(ctx, t, "/oauth/authorize", mergeTlsConsentRequest(login, accept), choice); status != http.StatusOK {
		t.Fatalf("the issuer refused the approval: %d, %s", status, refusal)
	}
	if !strings.HasPrefix(choice.RedirectUri, login.Get("client_id")+oauth.EdgeCallbackPath+"?") {
		t.Fatal("the issuer answered to another callback than the site's own")
	}
	answer, err := self.send(ctx, http.MethodGet, choice.RedirectUri, mergeTlsNavigation("cross-site"))
	if err != nil {
		t.Fatalf("return to the site: %v", err)
	}
	return answer
}

// Opens address, which asks the person to sign in, and signs in: what the consent page showed. accept answers who
// pays where the page asks it.
func (self *mergeTlsBrowser) signIn(ctx context.Context, t testing.TB, origin, path string, accept *bool) *oauth.ConsentResult {
	t.Helper()
	login := self.world.login(t, self.visit(ctx, t, origin+path), origin)
	shown := self.consent(ctx, t, login)
	self.returned(t, self.approve(ctx, t, login, accept), path)
	return shown
}

// answer opened a session and sends the person back to path.
func (self *mergeTlsBrowser) returned(t testing.TB, answer *mergeTlsAnswer, path string) {
	t.Helper()
	if answer.StatusCode != http.StatusFound || answer.Header.Get("Location") != path || !slices.ContainsFunc(answer.Cookies(), func(cookie *http.Cookie) bool {
		return cookie.Name == "__Host-ur-session" && cookie.Value != "" && cookie.Secure && cookie.HttpOnly && cookie.Path == "/" && cookie.Domain == ""
	}) {
		t.Fatalf("the callback opened no session: status %d to %q\n%s", answer.StatusCode, answer.Header.Get("Location"), answer.body)
	}
}

// answer is the published service's own, for a signed-in visitor.
func requireMergeTlsServed(t testing.TB, when string, answer *mergeTlsAnswer) {
	t.Helper()
	if answer.StatusCode != http.StatusOK || string(answer.body) != mergeTlsSecret {
		t.Fatalf("%s: status %d, %q", when, answer.StatusCode, answer.body)
	}
}

// What the issuer's grant says, which only the edge verifies.
func mergeTlsGrant(t testing.TB, grant string) *sidecar.TlsChargeGrantClaims {
	t.Helper()
	parts := strings.Split(grant, ".")
	if len(parts) != 3 {
		t.Fatalf("the issuer answered no charge grant: %d parts", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	claims := &sidecar.TlsChargeGrantClaims{}
	if err := errors.Join(err, json.Unmarshal(payload, claims)); err != nil {
		t.Fatal(err)
	}
	return claims
}

// token as an issuer signs one, with key's pair under kid, its claims changed by change.
func mergeTlsResign(t testing.TB, token string, key *oauth.SignerKey, kid string, change func(claims map[string]any)) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("the issuer answered no token: %d parts", len(parts))
	}
	for index, edit := range []func(map[string]any){func(header map[string]any) { header["alg"], header["kid"] = key.Alg, kid }, change} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[index])
		if err != nil {
			t.Fatal(err)
		}
		// a time stays the number it is
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		fields := map[string]any{}
		if err := decoder.Decode(&fields); err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(fields)
		}
		if raw, err = json.Marshal(fields); err != nil {
			t.Fatal(err)
		}
		parts[index] = base64.RawURLEncoding.EncodeToString(raw)
	}
	input := parts[0] + "." + parts[1]
	signature, err := sidecar.SignTokenPair(&sidecar.TokenPairPrivateKey{Rsa: key.RsaKey, MlDsa: key.MlDsaKey}, []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(signature)
}

// The kid token was signed under.
func mergeTlsKid(t testing.TB, token string) string {
	t.Helper()
	header, _, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(header)
	fields := struct {
		Kid string `json:"kid"`
	}{}
	if err := errors.Join(err, json.Unmarshal(raw, &fields)); err != nil {
		t.Fatal(err)
	}
	return fields.Kid
}

// How many binds the edge answered with status, "" for any.
func mergeTlsBinds(t testing.TB, status string) int {
	t.Helper()
	return mergeTlsCounter(t, "urnetwork_tlsedge_charge_binds_total", "status", status)
}

// What the edge's metric name counts under label's value, "" for any.
func mergeTlsCounter(t testing.TB, name, label, value string) int {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	count := 0.0
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				if pair.GetName() == label && (value == "" || pair.GetValue() == value) {
					count += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return int(count)
}

// The site's first ended connection that match takes, once the edge recorded it.
func (self *mergeTlsSite) connection(ctx context.Context, t testing.TB, what string, match func(*tlsedgeservice.TlsConnectionRecord) bool) *tlsedgeservice.TlsConnectionRecord {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var found *tlsedgeservice.TlsConnectionRecord
	if err := dnsCertsRetry(waitCtx, 250*time.Millisecond, func() error {
		records := model.Testing_ReadTlsConnectionRecords(waitCtx, sidecar.Id(self.publisher.network.NetworkId), time.Now().Add(-time.Hour))
		for _, record := range records {
			if record.Host == self.host && match(record) {
				found = record
				return nil
			}
		}
		return fmt.Errorf("none of the network's %d recorded connections is the one", len(records))
	}); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	return found
}
