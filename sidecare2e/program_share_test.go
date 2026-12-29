//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The Programs row's shares end to end (DESIGN-COMPUTE §18, §29.11; CTEST-M13-08): a program shared from one desktop
// after its member approves it on their phone, served at the member's share host by each of their desktops through the
// real TLS edge on a certificate the certs worker ordered, and opened by browsers with no account and with another
// network's.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	programShareName         = "Shelf check"
	programShareDescription  = "Counts the synthetic shelf and drafts a note."
	programShareInstructions = "Count the synthetic shelf, canary-6f0b2d, and hand the count to the checker."
)

// One of the member's desktops, which serves their shares while server is set.
type programShareDesktop struct {
	device *sidecart3.T3Device
	// The SHA-256 of its own TLS key, which tells a visitor's connection which desktop answered.
	spkiSha256 []byte
	server     *sidecar.ProgramShareServer
}

// What ur daemon's method answers to the params that ur sends for the person at desktop. Whose program it is a computer
// with no app reads over its daemon's own follower, which only the daemon's methods take (sidecar's member_team_scope.go):
// the component asked beside them is refused as "program vault unavailable".
func (self *programShareDesktop) asks(ctx context.Context, name string, params any) (any, error) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	methods := sidecar.NewDaemonProgramShareMethods(&sidecar.DaemonProgramShareArgs{
		Shares: func(ctx context.Context, call *sidecar.DaemonCall, network string) (*sidecar.ProgramShares, error) {
			return self.device.Sidecar().ProgramShares()
		},
		HarnessAncestor: func(ctx context.Context, call *sidecar.DaemonCall) bool { return false },
	})
	index := slices.IndexFunc(methods, func(method *sidecar.DaemonMethod) bool { return method.Name == name })
	if index < 0 {
		return nil, fmt.Errorf("ur daemon has no method %s", name)
	}
	return methods[index].Handler(ctx, &sidecar.DaemonCall{Hello: &sidecar.DaemonHello{Mode: sidecar.DaemonModeControl}, Params: encoded, Confirmed: true})
}

// The share sheet of a program for audience, "" for the one that its person picks nothing for.
func (self *programShareDesktop) review(ctx context.Context, programId sidecar.Id, audience string) (*sidecar.ProgramShareReview, error) {
	answer, err := self.asks(ctx, sidecar.DaemonMethodProgramShareReview, &sidecar.DaemonProgramShareReviewParams{Program: programId.String(), Audience: audience})
	if err != nil {
		return nil, err
	}
	return answer.(*sidecar.ProgramShareReview), nil
}

// Shares what the sheet reviewId showed, or asks the person's phone for it.
func (self *programShareDesktop) share(ctx context.Context, reviewId string) (*sidecar.ProgramShareResult, error) {
	answer, err := self.asks(ctx, sidecar.DaemonMethodProgramShare, &sidecar.DaemonProgramShareParams{Review: reviewId})
	if err != nil {
		return nil, err
	}
	return answer.(*sidecar.ProgramShareResult), nil
}

// The member's two desktops and their phone, on a verified network whose names the edge serves.
type programShareWorld struct {
	stack    *dnsCertsStack
	desk     *userReviewDesk
	desktops []*programShareDesktop
	// Dana's network, and the space the apps of every phone sign in through, those of another network too
	network *WorldNetwork
	space   *sdk.NetworkSpace
	// The origin the front signs visitors in through, and the authority its certificate verifies by.
	issuer      *url.URL
	issuerRoots *x509.CertPool
	// The one share's page: https://<host> and /<share id>.
	origin string
	page   string
}

// Runs body on a share world of its own, whose desktops know one model.
func withProgramShareWorld(t *testing.T, body func(testing.TB, context.Context, *World, *programShareWorld), configure ...func(*WorldSettings)) {
	t.Helper()
	withProgramShareWorldOn(t, func(t testing.TB) {
		t.Helper()
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Models: []*sidecar.InferManifestModel{computetest.ScriptedManifestModel(irevWorker)}})
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	}, body, configure...)
}

// Adds what api is asked, but for the headers that hold a caller's own credential, and what it answers to capture.
func captureProgramShareApi(capture *sidecartest.PrivacyCapture) func(*WorldSettings) {
	return func(settings *WorldSettings) {
		if settings.T3 == nil {
			settings.T3 = sidecart3.DefaultT3WorldSettings()
		}
		if settings.T3.Sidecar == nil {
			settings.T3.Sidecar = sidecart3.DefaultT3SidecarSettings()
		}
		settings.T3.Sidecar.ApiTee = func(request *http.Request, body []byte, status int, answer []byte) {
			capture.Add(sidecartest.PrivacyClassHandler, "api request line", []byte(request.Method+" "+request.URL.RequestURI()))
			capture.Add(sidecartest.PrivacyClassHandler, "api request body", body)
			capture.Add(sidecartest.PrivacyClassHandler, "api response body", answer)
		}
	}
}

// The same world with the release manifest models installs. A device reads the manifest once, as its router starts, so
// it is there before the first device. Each of configure changes the world's settings before it starts, as a case's
// close does to join it.
func withProgramShareWorldOn(t *testing.T, models func(testing.TB), body func(testing.TB, context.Context, *World, *programShareWorld), configure ...func(*WorldSettings)) {
	t.Helper()
	requireUserSdkFixture(t)
	// a front's issuer client reads the process's system roots once, so the fixture's authority needs a process of its own
	if !inComputeTlsChild(t) {
		return
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		models(t)
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			t.Setenv("SSL_CERT_FILE", os.Getenv(connect.ExtraRootCAFileEnv))
			configureUserDay1Release(settings)
			for _, change := range configure {
				change(settings)
			}
		})
		defer world.Close()
		defer space.Close()
		defer installUserDay1Issuer(t)()
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		stack := startDnsCertsOnWorld(t, defaultDnsCertsSettings(), world)
		runProgramShareWorld(ctx, t, stack, space, newProgramShareMember, body)
	})
}

// Who shares in a share world: the network whose Clients are their two desktops, and their session in it.
type programShareMember struct {
	network *WorldNetwork
	// Their network credential, with no scheme.
	root string
}

// Dana's own network and its owner's session.
func newProgramShareMember(ctx context.Context, t testing.TB, stack *dnsCertsStack, device func(string, *sidecar.SidecarSettings)) *programShareMember {
	t.Helper()
	world := stack.World
	network, err := world.AddNetwork(ctx, "dana-share", 2, device)
	if err != nil {
		t.Fatal(err)
	}
	if err := worldAgeNetwork(ctx, network.NetworkId, stack.settings.NetworkAge); err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, network, false, stack.settings.Tls); err != nil {
		t.Fatal(err)
	}
	grants := defaultWorldSmokeMailSettings().AclGrants
	if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), strings.TrimSuffix(worldAclPolicy(grants...), "}")+`, "evidenceDefault":["device"]}`); err != nil {
		t.Fatal(err)
	}
	return &programShareMember{network: network, root: session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()}
}

// Runs body on the share world of the member makeMember makes: a network old enough and verified to publish, under its
// policy, each of the two desktops with device applied.
func runProgramShareWorld(ctx context.Context, t testing.TB, stack *dnsCertsStack, space *sdk.NetworkSpace,
	makeMember func(ctx context.Context, t testing.TB, stack *dnsCertsStack, device func(string, *sidecar.SidecarSettings)) *programShareMember,
	body func(testing.TB, context.Context, *World, *programShareWorld)) {
	t.Helper()
	world := stack.World
	member := makeMember(ctx, t, stack, func(_ string, settings *sidecar.SidecarSettings) {
		nameEnclaveProvider(settings)
		settings.UserRoot = userStoreLabelRoot
		settings.Tls.CertsResource = world.T3().Api().ServiceOrigin("certs")
		// each pass is the test's own, so none falls between a revocation and the request that must see it
		settings.Program.ShareServeRefreshInterval = time.Hour
	})
	network := member.network
	phone := openUserSdkPhoneWithRoot(ctx, t, space, member.root, sdk.SidecarComponentEvs)
	defer phone.close(t)
	first, second := network.Clients[0], network.Clients[1]
	userFindAdmitPhone(ctx, t, first, phone.app)
	vault, writer, _ := gatewaySessionRecords(t, ctx, world, network)
	if err := writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	// the note the phone reads to know it opened the desktop's own vault
	if _, err := first.Sidecar().EvsClient().Repo(vault).Write(ctx, &sidecar.EvsWriteArgs{Path: userBot5VaultPath, Content: strings.NewReader(userBot5VaultNote), Size: int64(len(userBot5VaultNote))}); err != nil {
		t.Fatal(err)
	}
	other, err := second.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}

	issuer, err := url.Parse(first.Settings.AuthUrl)
	if err != nil || issuer.Scheme != "https" || issuer.Hostname() != "auth.s12.localhost" {
		t.Fatalf("the desktops have no private loopback issuer: %v", err)
	}
	authority, err := os.ReadFile(os.Getenv(connect.ExtraRootCAFileEnv))
	if err != nil {
		t.Fatal(err)
	}
	shares := &programShareWorld{stack: stack, network: network, space: space, issuer: issuer, issuerRoots: x509.NewCertPool()}
	if !shares.issuerRoots.AppendCertsFromPEM(authority) {
		t.Fatal("the private issuer has no certificate authority")
	}
	gates := shares.startDesktops(ctx, t, world, network)
	shares.desk = &userReviewDesk{
		userReviewMailbox: &userReviewMailbox{app: phone.app, vault: vault, gate: gates[0]},
		writer:            writer, answers: userBot5ApprovalReplica(ctx, t, phone.app, first, vault),
	}
	body(t, ctx, world, shares)
}

// Starts what each desktop of network serves a share with, as ur daemon does: its approval gate, its sockets, the
// network's label from api, its tls component and the network's certificate on its own key. It answers their gates.
func (self *programShareWorld) startDesktops(ctx context.Context, t testing.TB, world *World, network *WorldNetwork) []*sidecar.ApprovalGate {
	t.Helper()
	gates := []*sidecar.ApprovalGate{}
	publishers := []*dnsCertsPublisher{}
	for _, device := range network.Clients {
		gate, err := world.InstallApprovalGate(ctx, device)
		if err != nil {
			t.Fatal(err)
		}
		gates = append(gates, gate)
		publishers = append(publishers, self.startDesktop(ctx, t, world, network, device))
	}
	if bytes.Equal(self.desktops[0].spkiSha256, self.desktops[1].spkiSha256) {
		t.Fatal("the two desktops share one TLS key")
	}
	self.orderCertificates(ctx, t, world, network, publishers)
	return gates
}

// Starts one device's part of that, its gate installed: its sockets, the network's label and its tls component.
func (self *programShareWorld) startDesktop(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, device *sidecart3.T3Device) *dnsCertsPublisher {
	t.Helper()
	core := device.Sidecar()
	if err := world.StartSockets(ctx, device); err != nil {
		t.Fatal(err)
	}
	if err := world.AwaitSockets(ctx, device, self.stack.settings.Tls); err != nil {
		t.Fatal(err)
	}
	if _, err := core.AddComponent(core.NewNetworkLabelRefreshComponent(nil)); err != nil {
		t.Fatal(err)
	}
	labels, err := core.NetworkLabels()
	if err != nil {
		t.Fatal(err)
	}
	labelCtx, cancel := context.WithTimeout(ctx, self.stack.settings.Tls.Timeout)
	err = dnsCertsRetry(labelCtx, self.stack.settings.Tls.RetryInterval, func() error {
		if !slices.ContainsFunc(labels.Networks(), func(row sidecar.NetworkLabelRow) bool {
			return row.NetworkId == sidecar.Id(network.NetworkId) && row.Root == userStoreLabelRoot && row.Label != ""
		}) {
			return errors.New("api has not named the network's label")
		}
		return nil
	})
	cancel()
	if err != nil {
		t.Fatalf("%s: %v", device.Name, err)
	}
	args, err := core.TlsForegroundComponentArgs()
	if err != nil {
		t.Fatal(err)
	}
	component, err := sidecar.NewTlsComponent(world.T3().Context(), args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.AddComponent(component); err != nil {
		component.Close()
		t.Fatal(err)
	}
	spki, err := worldTlsKeySpkiSha256(device)
	if err != nil {
		t.Fatal(err)
	}
	self.desktops = append(self.desktops, &programShareDesktop{device: device, spkiSha256: spki})
	return &dnsCertsPublisher{Network: &dnsCertsNetwork{WorldNetwork: network}, Device: device, Component: component, SidecarId: core.Identity().SidecarId}
}

// Orders the certificate each publisher of network serves with, on its own key.
func (self *programShareWorld) orderCertificates(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, publishers []*dnsCertsPublisher) {
	t.Helper()
	if err := world.T3().SyncGates(ctx, network.NetworkId, network.Owner().Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}

	orderCtx, cancel := context.WithTimeout(ctx, self.stack.settings.OrderTimeout)
	defer cancel()
	var orders sync.WaitGroup
	for _, publisher := range publishers {
		orders.Go(func() {
			publisher.ordered(dnsCertsEnsureCertificate(orderCtx, publisher.Device, self.stack.settings))
		})
	}
	err := dnsCertsAwaitRows(orderCtx, publishers, self.stack.settings, func(publisher *dnsCertsPublisher, rows []*sidecar.TlsCertRecord) bool {
		_, err := publisher.Order()
		return len(rows) != 0 || err != nil
	})
	if err == nil {
		_, err = dnsCertsKick(orderCtx, "tls_cert_orders")
	}
	if err != nil {
		cancel()
		orders.Wait()
		t.Fatalf("order the desktops' certificates: %v", err)
	}
	orders.Wait()
	for _, publisher := range publishers {
		if certificate, err := publisher.Order(); err != nil || certificate == nil {
			t.Fatalf("%s's certificate: %v\n%s", publisher.Device.Name, err, self.stack.DescribeCerts())
		}
	}
}

// Saves the program on the first desktop and shares it: the person's review there, and their approval on the phone.
func (self *programShareWorld) share(ctx context.Context, t testing.TB) (*sidecar.Program, *sidecar.ProgramShareReview) {
	t.Helper()
	desktop := self.desktops[0]
	core := desktop.device.Sidecar()
	agent := func(name, role string) sidecar.ProgramAgent {
		return sidecar.ProgramAgent{Role: role, Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: irevWorker,
			Instructions: programShareInstructions, Tools: []string{"read"}, SingleAttempt: true}}
	}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: programShareName, Description: programShareDescription, Entry: "counter", Trusted: true,
		Agents: []sidecar.ProgramAgent{agent("counter", "Shelf counter"), agent("checker", "Count checker")},
		Edges:  []sidecar.ProgramEdge{{From: "counter", To: "checker", Kind: sidecar.ProgramEdgeLaunches}}}
	store, err := core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if err := self.desk.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	shares, err := core.ProgramShares()
	if err != nil {
		t.Fatal(err)
	}
	review, err := desktop.review(ctx, program.Id, sidecar.ProgramShareAudienceNameAnyone)
	if err != nil {
		t.Fatalf("review the share: %v", err)
	}
	link, err := url.Parse(review.Link)
	if err != nil || link.Scheme != "https" || !strings.HasPrefix(link.Host, "programs-") || !strings.HasSuffix(link.Host, "."+userStoreLabelRoot) ||
		link.Path != "/"+review.ShareId || review.Audience != sidecar.ProgramShareAudienceNameAnyone || review.History || len(review.Agents) != len(program.Agents) {
		t.Fatalf("the share sheet: %+v", review)
	}
	pending, err := desktop.share(ctx, review.ReviewId)
	if err != nil || pending.State != sidecar.ProgramShareStatePending || pending.ApprovalId == nil {
		t.Fatalf("the share did not wait for the person: %+v, %v", pending, err)
	}
	if active, err := shares.Shares(ctx, program.Id); err != nil || len(active) != 0 {
		t.Fatalf("%d active shares before the approval, %v", len(active), err)
	}
	if err := self.desk.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := self.desk.writer.ApprovalNotices().Pass(ctx); err != nil {
		t.Fatal(err)
	}
	shown := self.desk.decide(ctx, t, *pending.ApprovalId, sidecar.SidecarActionProgramShare, sidecar.Id{}, sdk.SidecarDecisionApprove)
	audience := "Anyone signed in with a URnetwork account, in any network, sees the graph and the file"
	for _, want := range []string{review.Link, audience} {
		if !strings.Contains(shown.Text, want) {
			t.Fatalf("the phone's card does not name %q: %s", want, shown.Text)
		}
	}
	sayUserReview(irevPhone, irevNeedsYou, shown.Text, review.Link, audience)
	shared, err := desktop.share(ctx, review.ReviewId)
	if err != nil || shared.State != sidecar.ProgramShareStateShared || shared.Link != review.Link || shared.EntryId == nil {
		t.Fatalf("the approved share: %+v, %v", shared, err)
	}
	if err := self.desk.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	self.origin, self.page = "https://"+link.Host, link.Path
	return program, review
}

// Starts desktop's share server and waits until it registered the share's host: a registration that failed is tried at
// the next pass, which Refresh asks.
func (self *programShareWorld) serve(ctx context.Context, t testing.TB, world *World, desktop *programShareDesktop) {
	t.Helper()
	server, err := desktop.device.Sidecar().ServeProgramShares(world.T3().Context())
	if err != nil {
		t.Fatal(err)
	}
	desktop.server = server
	host := self.host()
	waitCtx, cancel := context.WithTimeout(ctx, self.stack.settings.Tls.Timeout)
	defer cancel()
	if err := dnsCertsRetry(waitCtx, self.stack.settings.Tls.RetryInterval, func() error {
		if hosts := server.Hosts(); !slices.Equal(hosts, []string{host}) {
			server.Refresh()
			return fmt.Errorf("%s registers %d hosts", desktop.device.Name, len(hosts))
		}
		return nil
	}); err != nil {
		t.Fatalf("serve the share: %v; %s", err, worldTlsServerState(ctx, desktop.device.Network.NetworkId, userStoreLabelRoot+"."))
	}
}

// The share's host in the network's zone, with its scope where the member holds one.
func (self *programShareWorld) host() string {
	zone := strings.TrimSuffix(strings.TrimPrefix(self.origin, "https://"), "."+userStoreLabelRoot)
	return zone[:strings.LastIndex(zone, ".")]
}

// Has every desktop read its shares again, and waits until none registers a host.
func (self *programShareWorld) awaitWithdrawn(ctx context.Context, t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.stack.settings.Tls.Timeout)
	defer cancel()
	for _, desktop := range self.desktops {
		desktop.server.Refresh()
		if err := dnsCertsRetry(ctx, self.stack.settings.Tls.RetryInterval, func() error {
			if hosts := desktop.server.Hosts(); len(hosts) != 0 {
				return fmt.Errorf("%s still registers %d hosts", desktop.device.Name, len(hosts))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// Ends desktop's share server, as its daemon stopping does.
func (self *programShareWorld) stop(t testing.TB, desktop *programShareDesktop) {
	t.Helper()
	if !desktop.device.Sidecar().StopProgramSharesForTest(desktop.server) {
		t.Fatalf("%s served no shares", desktop.device.Name)
	}
	desktop.server = nil
}

// The desktop that ended response's TLS.
func (self *programShareWorld) answered(t testing.TB, response *http.Response) *programShareDesktop {
	t.Helper()
	if response.TLS == nil || len(response.TLS.PeerCertificates) == 0 {
		t.Fatal("the answer came over no TLS")
	}
	spki := sha256.Sum256(response.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo)
	index := slices.IndexFunc(self.desktops, func(desktop *programShareDesktop) bool { return bytes.Equal(desktop.spkiSha256, spki[:]) })
	if index < 0 {
		t.Fatal("neither desktop's key ended the visitor's TLS")
	}
	return self.desktops[index]
}

// A browser with cookies of its own, which keeps its connections as browsers do. credential is the account it is signed
// in to at the issuer, empty for none.
type programShareBrowser struct {
	world      *programShareWorld
	client     *http.Client
	credential string
	// The sign-in class the issuer names: accounts, or members, which asks no consent.
	audience string
	// The sign-ins it went through, the first of which asks consent.
	signInCount int
}

// A new browser. Its connections reach the share host through the lb and the TLS edge, and the issuer on its loopback
// address, and nothing else.
func (self *programShareWorld) browser(t testing.TB, world *World, credential string) *programShareBrowser {
	t.Helper()
	host := strings.TrimPrefix(self.origin, "https://")
	settings := self.stack.settings.Tls
	transport := &http.Transport{DialTLSContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, settings.VisitTimeout)
		defer cancel()
		switch address {
		case self.issuer.Host:
			dialer := tls.Dialer{Config: &tls.Config{RootCAs: self.issuerRoots, ServerName: self.issuer.Hostname(), MinVersion: tls.VersionTLS12}}
			return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", self.issuer.Port()))
		case net.JoinHostPort(host, "443"):
			raw, err := world.DialLb(ctx, settings.VisitorAddress, netip.AddrPortFrom(world.settings.LbAddress, 443))
			if err != nil {
				return nil, err
			}
			conn := tls.Client(raw, &tls.Config{RootCAs: self.stack.Pebble.Roots, ServerName: host, MinVersion: tls.VersionTLS12})
			if err := conn.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		}
		return nil, errors.New("the share's visitor reaches the share host and the issuer alone")
	}}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &programShareBrowser{world: self, credential: credential, audience: oauth.EdgeAudienceAccounts, client: &http.Client{
		Transport: transport, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	t.Cleanup(browser.reconnect)
	return browser
}

// Drops the connections the browser keeps, so its next request dials.
func (self *programShareBrowser) reconnect() {
	self.client.CloseIdleConnections()
}

// A navigation's request, as a browser sends it from site.
func (self *programShareBrowser) request(ctx context.Context, t testing.TB, address, site string) *http.Request {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Sec-Fetch-Dest", "document")
	request.Header.Set("Sec-Fetch-Site", site)
	request.Header.Set("Accept", "text/html")
	return request
}

// One navigation, its body read whole. The first ones wait for the edge to reach a registration sockets has just taken.
func (self *programShareBrowser) navigate(ctx context.Context, t testing.TB, address, site string) (*http.Response, []byte) {
	t.Helper()
	settings := self.world.stack.settings.Tls
	waitCtx, cancel := context.WithTimeout(ctx, settings.Timeout)
	defer cancel()
	var response *http.Response
	var body []byte
	if err := dnsCertsRetry(waitCtx, settings.RetryInterval, func() error {
		var err error
		if response, err = self.client.Do(self.request(ctx, t, address, site)); err != nil {
			return err
		}
		defer response.Body.Close()
		body, err = io.ReadAll(io.LimitReader(response.Body, 4*1024*1024))
		return err
	}); err != nil {
		t.Fatalf("open the share: %v", err)
	}
	return response, body
}

// Opens path of the share host.
func (self *programShareBrowser) get(ctx context.Context, t testing.TB, path string) (*http.Response, []byte) {
	t.Helper()
	return self.navigate(ctx, t, self.world.origin+path, "none")
}

// The issuer's page the front sends a visitor with no session to, which must be this origin's own sign-in.
func (self *programShareWorld) signIn(t testing.TB, response *http.Response) *url.URL {
	t.Helper()
	login, err := response.Location()
	if err != nil || response.StatusCode != http.StatusFound || login.Host != self.issuer.Host || login.Path != "/oauth/authorize" ||
		login.Query().Get("client_id") != self.origin || login.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("the front did not ask for its own sign-in: status %d, %v", response.StatusCode, err)
	}
	return login
}

// Opens a signed-in path as the browser's account: where the front asks who it is, through the issuer, which asks the
// person's consent the first time alone, and back.
func (self *programShareBrowser) open(ctx context.Context, t testing.TB, path string) (*http.Response, []byte) {
	t.Helper()
	response, body := self.get(ctx, t, path)
	if response.StatusCode != http.StatusFound {
		return response, body
	}
	login := self.world.signIn(t, response)
	ask := func(path string, result any) {
		t.Helper()
		status, text := self.ask(ctx, t, login, path)
		if status != http.StatusOK {
			t.Fatalf("the issuer's %s: status %d, %s", path, status, text)
		}
		if err := json.Unmarshal(text, result); err != nil {
			t.Fatal(err)
		}
	}
	var consent oauth.ConsentResult
	ask("/oauth/consent", &consent)
	if consent.ClientUri != self.world.origin || consent.EdgeAudience != self.audience || consent.VisitorPays != "" ||
		consent.ConsentRequired != (self.audience == oauth.EdgeAudienceAccounts && self.signInCount == 0) {
		t.Fatalf("sign-in %d's consent: %+v", self.signInCount+1, consent)
	}
	var choice oauth.AuthorizeResult
	ask("/oauth/authorize", &choice)
	if !strings.HasPrefix(choice.RedirectUri, self.world.origin+oauth.EdgeCallbackPath+"?") {
		t.Fatal("the issuer did not answer to the share host's own callback")
	}
	response, _ = self.navigate(ctx, t, choice.RedirectUri, "cross-site")
	if response.StatusCode != http.StatusFound || response.Header.Get("Location") != path ||
		!slices.ContainsFunc(response.Cookies(), func(cookie *http.Cookie) bool { return cookie.Name == "__Host-ur-session" }) {
		t.Fatalf("the callback opened no session: status %d", response.StatusCode)
	}
	self.signInCount += 1
	return self.navigate(ctx, t, self.world.origin+path, "same-origin")
}

// What the issuer's path answers the browser's account about login, the sign-in a front asked for.
func (self *programShareBrowser) ask(ctx context.Context, t testing.TB, login *url.URL, path string) (int, []byte) {
	t.Helper()
	query := login.Query()
	request, err := json.Marshal(&oauth.ConsentRequest{
		ClientId: query.Get("client_id"), RedirectUri: query.Get("redirect_uri"), ResponseType: query.Get("response_type"),
		Scope: query.Get("scope"), State: query.Get("state"), Nonce: query.Get("nonce"),
		CodeChallenge: query.Get("code_challenge"), CodeChallengeMethod: query.Get("code_challenge_method"),
		// who may open this share, which the front asks for and ur.io's page sends on (edgeSignIn.js): members without it
		UrAudience: query.Get("ur_audience"),
	})
	if err != nil {
		t.Fatal(err)
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, self.world.issuer.ResolveReference(&url.URL{Path: path}).String(), bytes.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Authorization", "Bearer "+self.credential)
	post.Header.Set("Content-Type", "application/json")
	answer, err := self.client.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	defer answer.Body.Close()
	text, err := io.ReadAll(io.LimitReader(answer.Body, 1024*1024))
	if err != nil {
		t.Fatal(err)
	}
	return answer.StatusCode, text
}

// The page anyone with the link sees, and nothing of what a signed-in viewer sees.
func (self *programShareWorld) checkPublic(ctx context.Context, t testing.TB, browser *programShareBrowser) *programShareDesktop {
	t.Helper()
	response, body := browser.get(ctx, t, self.page)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the public page: status %d", response.StatusCode)
	}
	for _, want := range []string{programShareName, programShareDescription, "<dt>Agents</dt><dd>2</dd>", "Sign in with URnetwork"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("the public page lacks %q", want)
		}
	}
	sayUserReview("a visitor", "the share's page", string(body), programShareName, programShareDescription)
	for _, private := range []string{"counter", "Shelf counter", "checker", irevWorker, programShareInstructions} {
		if strings.Contains(string(body), private) {
			t.Fatalf("the public page shows %q", private)
		}
	}
	for name, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'",
		"X-Robots-Tag":            "noindex, nofollow", "Referrer-Policy": "no-referrer", "Cache-Control": "no-store",
	} {
		if response.Header.Get(name) != want {
			t.Errorf("the public page's %s is %q", name, response.Header.Get(name))
		}
	}
	if len(response.Cookies()) != 0 {
		t.Error("the public page set a cookie")
	}
	return self.answered(t, response)
}

// The graph and the frozen file, as an account of another network sees them.
func (self *programShareWorld) checkSignedIn(ctx context.Context, t testing.TB, browser *programShareBrowser, review *sidecar.ProgramShareReview) *programShareDesktop {
	t.Helper()
	response, body := browser.open(ctx, t, self.page+"/graph")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("another network's account at the graph: status %d", response.StatusCode)
	}
	for _, want := range []string{programShareDescription, "counter", "Shelf counter", "checker", "Count checker", irevWorker, "Import", "Download"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("the graph lacks %q", want)
		}
	}
	if strings.Contains(string(body), programShareInstructions) {
		t.Fatal("the graph shows the agents' instructions")
	}
	desktop := self.answered(t, response)
	response, body = browser.open(ctx, t, self.page+"/program.agentx")
	digest := sha256.Sum256(body)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/vnd.urnetwork.agentx" ||
		hex.EncodeToString(digest[:]) != review.AgentxSha256 || int64(len(body)) != review.AgentxByteCount {
		t.Fatalf("the file: status %d, %d bytes of SHA-256 %x, want the %d approved", response.StatusCode, len(body), digest, review.AgentxByteCount)
	}
	return desktop
}

// An account of a network of its own, signed in at the issuer.
func programShareOutsider(ctx context.Context, t testing.TB, world *World, member server.Id) string {
	t.Helper()
	outside, err := world.AddNetwork(ctx, "cleo-outside", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if outside.NetworkId == member {
		t.Fatal("the outside account is of the sharer's own network")
	}
	credential, signIn, err := model.MintNetworkSignIn(ctx, outside.OwnerUserId, outside.NetworkId, "password", false)
	if err != nil || signIn == nil || credential == "" {
		t.Fatalf("open the outside account's session: %v", err)
	}
	return credential
}

// Anyone with the link reads the description, from either of the member's desktops; the graph and the file ask a
// sign-in, and an account of another network, with one, sees them and downloads exactly the bytes the person approved,
// from either desktop while the other is off; and a share revoked on the desktop that did not make it answers 404 on
// both at the next request, after which neither serves the host. A second share opens on the desktop that made it at once.
func TestProgramShareServedFromEitherOfTwoDesktops(t *testing.T) {
	requests := sidecartest.NewPrivacyCapture()
	withProgramShareWorld(t, func(t testing.TB, ctx context.Context, world *World, shares *programShareWorld) {
		first, second := shares.desktops[0], shares.desktops[1]
		program, review := shares.share(ctx, t)
		// the share id is the link's only secret, and no server learns what the page says
		capture := world.T3().Net().Capture()
		forbid := func(name string, text string) {
			capture.Forbid(name, []byte(text))
			requests.Forbid(name, []byte(text))
		}
		forbid("the share id", review.ShareId)
		forbid("the program's instructions", programShareInstructions)
		forbid("the share's description", programShareDescription)
		shares.serve(ctx, t, world, first)
		shares.serve(ctx, t, world, second)

		anonymous := shares.browser(t, world, "")
		seen := map[*programShareDesktop]bool{}
		for len(seen) < len(shares.desktops) {
			if err := ctx.Err(); err != nil {
				t.Fatalf("one desktop answered every visit: %v", err)
			}
			seen[shares.checkPublic(ctx, t, anonymous)] = true
			anonymous.reconnect()
		}
		for _, path := range []string{"/", "/" + strings.Repeat("a", len(review.ShareId)), shares.page + "/agents"} {
			if response, _ := anonymous.get(ctx, t, path); response.StatusCode != http.StatusNotFound {
				t.Errorf("%d for a path the host does not serve", response.StatusCode)
			}
		}
		for _, path := range []string{"/graph", "/program.agentx"} {
			response, body := anonymous.get(ctx, t, shares.page+path)
			shares.signIn(t, response)
			if bytes.Contains(body, []byte("counter")) {
				t.Errorf("%s showed the program to a visitor with no account", path)
			}
		}

		visitor := shares.browser(t, world, programShareOutsider(ctx, t, world, first.device.Network.NetworkId))
		shares.checkSignedIn(ctx, t, visitor, review)
		for _, row := range []struct{ off, on *programShareDesktop }{{off: first, on: second}, {off: second, on: first}} {
			shares.stop(t, row.off)
			visitor.reconnect()
			anonymous.reconnect()
			if desktop := shares.checkPublic(ctx, t, anonymous); desktop != row.on {
				t.Fatalf("%s answered for a share it no longer serves", desktop.device.Name)
			}
			if desktop := shares.checkSignedIn(ctx, t, visitor, review); desktop != row.on {
				t.Fatalf("%s answered a signed-in visitor for a share it no longer serves", desktop.device.Name)
			}
			shares.serve(ctx, t, world, row.off)
		}

		component, err := second.device.Sidecar().ProgramShares()
		if err != nil {
			t.Fatal(err)
		}
		revoked, err := component.Unshare(ctx, review.ShareId, true)
		if err != nil || !slices.Equal(revoked.Revoked, []string{review.ShareId}) {
			t.Fatalf("revoke the share: %+v, %v", revoked, err)
		}
		if active, err := component.Shares(ctx, program.Id); err != nil || len(active) != 0 {
			t.Fatalf("%d active shares after the revocation, %v", len(active), err)
		}
		clear(seen)
		for len(seen) < len(shares.desktops) {
			if err := ctx.Err(); err != nil {
				t.Fatalf("one desktop answered every visit: %v", err)
			}
			anonymous.reconnect()
			response, body := anonymous.get(ctx, t, shares.page)
			desktop := shares.answered(t, response)
			if response.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte(programShareDescription)) {
				t.Fatalf("%s answered %d for the revoked share", desktop.device.Name, response.StatusCode)
			}
			seen[desktop] = true
		}
		for _, path := range []string{"/graph", "/program.agentx"} {
			if response, _ := visitor.open(ctx, t, shares.page+path); response.StatusCode != http.StatusNotFound {
				t.Errorf("a signed-in visitor at the revoked %s: status %d", path, response.StatusCode)
			}
		}
		shares.awaitWithdrawn(ctx, t)

		// A share made while its desktop serves opens on the pass the share itself asks for: the next interval's is an
		// hour away, and the other desktop learns of it there alone.
		_, again := shares.share(ctx, t)
		forbid("the second share's id", again.ShareId)
		waitCtx, stopWait := context.WithTimeout(ctx, shares.stack.settings.Tls.Timeout)
		defer stopWait()
		if err := dnsCertsRetry(waitCtx, shares.stack.settings.Tls.RetryInterval, func() error {
			if hosts := first.server.Hosts(); !slices.Equal(hosts, []string{shares.host()}) {
				return fmt.Errorf("%d hosts after the second share", len(hosts))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		anonymous.reconnect()
		if desktop := shares.checkPublic(ctx, t, anonymous); desktop != first {
			t.Fatalf("%s answered for a share it has not read", desktop.device.Name)
		}

		// The servers carried every visit: what api was asked and answered, and what any of them keeps, holds none of it.
		if requests.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatal("the capture heard no request to api")
		}
		for _, finding := range requests.Scan() {
			t.Errorf("%s appeared in %s as %s", finding.Needle, finding.Source, finding.Form)
		}
		// the keys a service keeps for itself, each in the one Redis key its design gives it, as in the shared close
		for kind, row := range map[string]string{"socket_ticket_lease_key": "redis {sg_", "tls_visitor_fleet_daily": "redis {vhk}tls:"} {
			if err := capture.ExpectCredential(kind, sidecartest.PrivacyClassRedis, row); err != nil {
				t.Fatal(err)
			}
		}
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		prog1Private(t, capture, stores)
	}, captureProgramShareApi(requests))
}
