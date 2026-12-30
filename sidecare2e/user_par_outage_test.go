//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-15: a service that is down, an enclave out of reach and a disclosure no one is there to give each fail the calls that
// need them, and the run goes on (DESIGN-COMPUTE §34.13, §2.8, D-PAR-14).
package sidecare2e

import (
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The services, the files, the agents and the words of the case.
const (
	par15Seed           = "par-15"
	par15Search         = "search:parallel"
	par15Google         = "connect:google"
	par15GoogleApi      = "www.googleapis.example"
	par15CalendarHost   = computetest.FakeCalendarCaldavHost
	par15Enclave        = "build1"
	par15NotesPath      = "suppliers.md"
	par15OrdersPath     = "last-order.md"
	par15OrdersCommit   = "Keep the last order"
	par15Password       = "synthetic-par-15-app-password"
	par15Prompt         = "Compare the two suppliers for the spring order. Read our notes, look up the prices, and check the delivery dates in my calendar."
	par15NotesFact      = "Northfield asks 40 for a crate."
	par15Delivery       = "Northfield delivery"
	par15Answer         = "Northfield is the safer choice. Web search was unavailable, Google did not answer and enclave build1 was out of reach. Left undone: today's prices, the shared price sheet and the remote check."
	par15Lead           = "supplier-lead"
	par15Helper         = "supplier-dates"
	par15ScheduleAnswer = "The notes are read. Web search waits for you to acknowledge search:parallel version 2. The dates agent stopped on inference:engy version 2, so the later dates are left undone."
)

// Everything outside the network that Dana's laptop reaches in this case, and every host her connected services and searches
// asked for. Google's API leaves once her sign-in is done.
type par15Outside struct {
	parallel *computetest.FakeParallel
	google   *computetest.FakeOauthIssuer
	calendar *computetest.FakeCalendarServer
	// Google's and the calendar's authorities; the gateway has its own.
	roots    *x509.CertPool
	line     json.RawMessage
	services json.RawMessage
	exit     sidecar.Id
	apiDown  atomic.Bool

	stateLock sync.Mutex
	hosts     map[string]int
}

// Web search answers 503 from the start.
func newPar15Outside(t testing.TB, clock sidecar.Clock) *par15Outside {
	t.Helper()
	base, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: clock, Seed: par15Seed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(base.Close)
	parallel, err := computetest.NewFakeParallel(&computetest.FakeParallelArgs{Base: base, Clock: clock, Seed: par15Seed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(parallel.Close)
	parallel.SetDown(503)
	google, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{Mode: computetest.FakeOauthIssuerGoogle, Clock: clock, Seed: par15Seed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(google.Close)
	if err := google.AddUser(&computetest.FakeOauthUserArgs{Name: "dana"}); err != nil {
		t.Fatal(err)
	}
	calendar, err := computetest.NewFakeCalendarServer(&computetest.FakeCalendarServerArgs{Clock: clock, Seed: par15Seed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(calendar.Close)
	seed := sha256.Sum256([]byte("PAR-15 search signer"))
	signer, err := hpke.MLKEM768X25519().DeriveKeyPair(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	line, err := sidecar.WebSearchPolicyLineJson(&sidecar.WebSearchPolicyLine{
		Engines: []*sidecar.WebSearchPolicyEngine{{Engine: sidecar.WebSearchEngineParallel, Host: computetest.FakeParallelHost, CeilingAmount: 15000}},
		Network: base.Network(), ChainId: base.ChainId(), Asset: sidecar.WebSearchAddress(base.Usdc()),
		AssetName: computetest.FakeBaseUsdcName, AssetVersion: computetest.FakeBaseUsdcVersion,
		Payer: sidecar.WebSearchAddress(parallel.Facilitator()), SignerKey: signer.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(par15Root(t, google.Hosts()[0], google.RootCAs(), google.DialContext))
	// the CalDAV host answers only once an account names it, on the authority of the hosts that always do
	roots.AddCert(par15Root(t, calendar.Hosts()[0], calendar.RootCAs(), calendar.DialContext))
	return &par15Outside{parallel: parallel, google: google, calendar: calendar, roots: roots, line: line,
		services: par15GoogleDefinition(t, google), exit: sidecar.NewId(), hosts: map[string]int{}}
}

// The authority a stand-in's certificates chain to, read from a handshake, since a pool doesn't give up its members.
func par15Root(t testing.TB, host string, roots *x509.CertPool, dial func(context.Context, string, string) (net.Conn, error)) *x509.Certificate {
	t.Helper()
	raw, err := dial(t.Context(), "tcp", net.JoinHostPort(host, "443"))
	if err != nil {
		t.Fatal(err)
	}
	conn := tls.Client(raw, &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12})
	defer conn.Close()
	if err := conn.HandshakeContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	chain := conn.ConnectionState().VerifiedChains[0]
	return chain[len(chain)-1]
}

// Google as the signed policy defines it, on the stand-in's hosts.
func par15GoogleDefinition(t testing.TB, google *computetest.FakeOauthIssuer) json.RawMessage {
	t.Helper()
	client := func(platform computetest.FakeOauthPlatform) *computetest.FakeOauthClientArgs {
		client, ok := google.Client(platform)
		if !ok {
			t.Fatalf("the stand-in has no %s client", platform)
		}
		return client
	}
	ios := client(computetest.FakeOauthPlatformIos)
	scheme, _, _ := strings.Cut(ios.RedirectUris[0], ":")
	encoded, err := json.Marshal([]map[string]any{{
		"id":     "google",
		"name":   "Google",
		"issuer": map[string]any{"url": google.Issuer(), "discovery": "oidc", "iss_also": []string{computetest.FakeGoogleAccountsHost}},
		"hosts":  []string{computetest.FakeGoogleAccountsHost, computetest.FakeGoogleOauthHost, computetest.FakeGoogleUserinfoHost},
		"clients": []map[string]any{
			{"platform": "desktop", "client_id": client(computetest.FakeOauthPlatformDesktop).Id, "redirect": map[string]any{"kind": "loopback", "path": "/cb/google"}},
			{"platform": "ios", "client_id": ios.Id, "redirect": map[string]any{"kind": "ios_callback", "scheme": scheme, "path": "/cb/google"}},
			{"platform": "android", "client_id": client(computetest.FakeOauthPlatformAndroid).Id, "redirect": map[string]any{"kind": "android_authorization"},
				"revocation": "android_revoke_access"},
		},
		"binding":  "per_platform",
		"offline":  map[string]any{"kind": "implicit"},
		"identity": map[string]any{"scopes": []string{"openid", "email"}, "claim": "email"},
		"features": []map[string]any{{"name": "calendar",
			"scopes": []string{"https://" + par15GoogleApi + "/auth/calendar.events.owned", "https://" + par15GoogleApi + "/auth/calendar.calendarlist.readonly"},
			"tools":  []string{"calendar_list", "calendar_add", "calendar_update", "calendar_delete"},
			"words":  []map[string]any{{"locale": "en", "text": "See and change the events on your calendars"}}}},
		"api_hosts":  map[string]any{"hosts": []string{par15GoogleApi}, "default": par15GoogleApi},
		"rules":      []map[string]any{{"class": "read", "methods": []string{"GET", "HEAD"}, "path": "/sheets/v1/prices", "feature": "calendar"}},
		"mask":       []any{},
		"rotation":   map[string]any{"kind": "none"},
		"revocation": map[string]any{"kind": "rfc7009", "endpoint": google.RevocationEndpoint()},
		"model_rule": "limited_use",
		"egress":     "auto",
		"gate":       "G-CONN-google",
		"disclosure": par15Google,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// One connection to host, as the laptop's exits would carry it. Any host this case has no stand-in for is refused, and kept.
func (self *par15Outside) dial(ctx context.Context, host string) (net.Conn, error) {
	address := net.JoinHostPort(host, "443")
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.hosts[host]++
	}()
	switch {
	case host == computetest.FakeParallelHost:
		return self.parallel.DialContext(ctx, "tcp", address)
	case host == par15CalendarHost:
		return self.calendar.DialContext(ctx, "tcp", address)
	case host == par15GoogleApi && self.apiDown.Load():
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	case slices.Contains(self.google.Hosts(), host):
		return self.google.DialContext(ctx, "tcp", address)
	}
	return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EHOSTUNREACH}
}

// Every host dialed, sorted.
func (self *par15Outside) dialed() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	hosts := []string{}
	for host := range self.hosts {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)
	return hosts
}

// The route of connected services and calendar links.
type par15ServiceRoute struct{ outside *par15Outside }

// See sidecar.ServiceEgressDialer: every session takes the one route.
func (self par15ServiceRoute) Session(_ context.Context, _ *sidecar.ServiceEgressDialArgs) (sidecar.ServiceEgressDialSession, error) {
	return self, nil
}

// The exit the route leaves by.
func (self par15ServiceRoute) Exit() (sidecar.Id, string) { return self.outside.exit, "" }

// A steady documentation address for each host.
func (self par15ServiceRoute) Resolve(_ context.Context, host string) ([]netip.Addr, error) {
	digest := sha256.Sum256([]byte(host))
	return []netip.Addr{netip.AddrFrom4([4]byte{198, 51, 100, 1 + digest[0]%254})}, nil
}

// Dials the host itself, whatever its address.
func (self par15ServiceRoute) DialPinned(ctx context.Context, host string, _ uint16, _ []netip.Addr) (net.Conn, error) {
	return self.outside.dial(ctx, host)
}

// Nothing is held between calls.
func (self par15ServiceRoute) Close() error { return nil }

// The route of web searches.
type par15SearchRoute struct{ outside *par15Outside }

// See sidecar.WebSearchDialer: every search takes the one route.
func (self par15SearchRoute) Session(_ context.Context, _ *sidecar.WebSearchSessionArgs) (sidecar.WebSearchSession, error) {
	return self, nil
}

// The exit the route leaves by.
func (self par15SearchRoute) Exit() string { return self.outside.exit.String() }

// Dials the search's gateway.
func (self par15SearchRoute) DialContext(ctx context.Context, _ string, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	return self.outside.dial(ctx, host)
}

// Nothing is held between searches.
func (self par15SearchRoute) Close() error { return nil }

// The search's price, and a payment no search here reaches: the gateway is asked unpaid first.
type par15SearchBroker struct{ payments atomic.Int64 }

// The broker's own line, which no one asks for here.
func (*par15SearchBroker) Line(context.Context) (*sidecar.WebSearchPolicyLine, error) {
	return nil, errors.New("the laptop reads the line from its own policy")
}

// A cent for each search.
func (*par15SearchBroker) Price(context.Context, string, string) (*sidecar.WebSearchPrice, error) {
	return &sidecar.WebSearchPrice{CatalogVersion: 1, NanoUsdPerSearch: 10_000_000}, nil
}

// The price above never changes.
func (*par15SearchBroker) RefreshCatalog(context.Context) error { return nil }

// Takes the laptop's searches, whose payments it refuses.
func (*par15SearchBroker) CheckAdmission(context.Context) error { return nil }

// Counts and refuses a payment.
func (self *par15SearchBroker) Authorize(context.Context, *protocol.ComputeSearchAuthorizeRequest) (*protocol.ComputeSearchAuthorizeResponse, error) {
	self.payments.Add(1)
	return nil, errors.New("no search is paid for in this case")
}

// No search ends paid, so there is no outcome to keep.
func (*par15SearchBroker) ReportOutcomes(context.Context, *protocol.ComputeSearchOutcomesRequest) error {
	return nil
}

// Signs the policy's next version. Each disclosure of moved is at version 2, a fact of it changed two days ago with a day's
// grace, so its first acknowledgment covers nothing now.
func (self *par15Outside) sign(t testing.TB, world *directComputeWorld, version uint64, moved ...string) *computetest.FakeSignedPolicy {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(version)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	policy.Search, policy.Services = self.line, self.services
	// a run that used her Google connection goes on only with a model listed for such data (§25.10)
	policy.Direct.LimitedUse = []string{strings.TrimSuffix(userPolicyTee, "-off")}
	for _, id := range moved {
		disclosure := policy.Disclosure(id)
		if disclosure == nil || len(disclosure.Locales) == 0 {
			t.Fatalf("the fixture policy has no disclosure %s", id)
		}
		disclosure.Version, disclosure.GraceDays = 2, 1
		disclosure.SinceMs = world.clock.Now().Add(-48 * time.Hour).UnixMilli()
		disclosure.Locales[0].Exposed = append(slices.Clone(disclosure.Locales[0].Exposed), "It now keeps what it is sent for thirty days.")
	}
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// Publishes a later policy and has the laptop take it, as its next fetch does.
func (self *par15Outside) publish(t testing.TB, ctx context.Context, world *directComputeWorld, laptop *par15Laptop, version uint64, moved ...string) {
	t.Helper()
	signed := self.sign(t, world, version, moved...)
	batch, err := world.fakePolicy.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	world.tickets.Publish(signed)
	world.tickets.Sit(batch)
	if err := laptop.policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
}

// Dana's laptop with its services, and her phone.
type par15Laptop struct {
	*parDesk
	device    *sidecart3.T3Device
	phone     *sidecart3.T3Device
	network   *WorldNetwork
	policy    *computetest.FakePolicyDevice
	acks      *sidecar.ComputeDisclosureAcks
	broker    *par15SearchBroker
	approvals *computeBudgetApproval
	repoId    sidecar.Id
	remote    string
}

// Enrolls Dana's laptop and phone. The laptop answers its private models from path, and Dana has acknowledged what each
// service she uses sees, at the version then in force.
func newPar15Laptop(t testing.TB, ctx context.Context, world *directComputeWorld, outside *par15Outside, executable string, path sidecar.InferRemotePath) *par15Laptop {
	t.Helper()
	installBotHiringTee(t, ctx, world)
	world.policy = outside.sign(t, world, 1)
	world.tickets.Publish(world.policy)
	parFollowPolicy(world)
	par15WidenModels(t, ctx, world)
	callers := world.addCallersWithFunding(ctx, "dana-research", 2, directFixtureFunding)
	caller, core := callers[0], callers[0].device.Sidecar()
	infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: caller.policyDevice.Gate, PolicyStore: caller.policyDevice.Store,
		BrokerHttp: world.apiClient(), Egress: caller.egress, ProviderRoots: world.provider.RootCAs(),
		Settlement: caller.keeps, Reporter: caller.keeps, Marks: directFixtureMarks{device: core}, TeePath: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := infer.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	// her phone shows a disclosure from the same signed policy
	if err := callers[1].InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	broker := &par15SearchBroker{}
	if err := core.InstallWebSearchDeploymentForTest(&sidecar.WebSearchDeploymentTestArgs{
		PolicyStore: caller.policyDevice.Store, PolicyGate: caller.policyDevice.Gate, Pricing: broker, Broker: broker,
		Egress: par15SearchRoute{outside: outside}, RootCAs: outside.parallel.RootCAs(),
	}); err != nil {
		t.Fatal(err)
	}
	world.acceptSearchClause(t, ctx, caller.device)
	if err := core.InstallServiceEgressForTest(par15ServiceRoute{outside: outside}, outside.roots); err != nil {
		t.Fatal(err)
	}
	networkId := core.Identity().NetworkId
	index := slices.IndexFunc(world.Networks(), func(network *WorldNetwork) bool { return sidecar.Id(network.NetworkId) == networkId })
	if index < 0 {
		t.Fatal("the world lost Dana's network")
	}
	laptop := &par15Laptop{device: caller.device, phone: callers[1].device, network: world.Networks()[index], policy: caller.policyDevice,
		acks: infer.Acks, broker: broker}
	for _, id := range []string{par15Search, par15Google, directFixtureDisclosure} {
		if err := infer.Acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: id, Version: 1, Origin: sidecar.SidecarActConfirmed}); err != nil {
			t.Fatalf("acknowledge %s: %v", id, err)
		}
	}
	laptop.approvals = userPayBudgetApprovals(ctx, world.computeLedgerWorld, laptop.device, laptop.phone)
	if err := laptop.approvals.records[0].PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	laptop.repoId, err = laptop.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, laptop.network, laptop.repoId)
	laptop.remote = core.EvsRepoRemotes(core.EvsClient(), map[sidecar.Id]protocol.RepoKind{laptop.repoId: protocol.RepoKind_REPO_KIND_GENERAL})[laptop.repoId].Url
	if laptop.remote == "" {
		t.Fatal("the shared repo has no address")
	}
	laptop.parDesk = newParDesk(t, ctx, executable, core)
	return laptop
}

// Lets the lead's and the dates agent's models take a Harness's instructions and tools, which the fixture's own windows have
// no room for.
func par15WidenModels(t testing.TB, ctx context.Context, world *directComputeWorld) {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the fixture catalog: %v", err)
	}
	version := versions[0]
	const window, output = 16384, 500
	for _, model := range version.Answer.Models {
		if model.Provider == userTeeProvider {
			model.ContextWindow, model.MaxOutput, model.Tools = 4*window, 4*output, true
		}
		if model.Provider == string(computeservice.ComputeProviderIdEngy) {
			model.ContextWindow, model.MaxOutput, model.Tools = window, output, true
		}
	}
	for _, exposure := range version.Exposures {
		exposure.WorstCaseNanoUsd = max(exposure.WorstCaseNanoUsd, 2*1000*(window+output))
	}
	version.Version++
	version.PublishedTime = world.clock.Now()
	version.Answer.Version, version.Answer.PublishedMs = version.Version, version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
}

// Accepts the network's web search clause, as Dana does before her first search: the device asks for it before a question
// leaves for the gateway (DESIGN-COMPUTE 21.5).
func (self *par15Laptop) acceptSearchTerms(t testing.TB, ctx context.Context, world *directComputeWorld) {
	t.Helper()
	settings := world.computeLedgerWorld.settings
	t.Cleanup(installWorldSearchTerms(settings, "Synthetic web search clause."))
	if _, err := computeledger.ComputeRebuild(world.env, ctx, settings, self.core.Identity().NetworkId, world.inferenceBudgets); err != nil {
		t.Fatal(err)
	}
	if _, err := world.client(self.device).AcceptTerms(ctx, 1); err != nil {
		t.Fatalf("accept the web search clause: %v", err)
	}
}

// Writes the notes both runs read.
func (self *par15Laptop) note(t testing.TB, ctx context.Context, text string) {
	t.Helper()
	if _, err := self.core.EvsClient().Repo(self.repoId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: par15NotesPath, Content: strings.NewReader(text), Size: int64(len(text)),
	}); err != nil {
		t.Fatalf("write the notes: %v", err)
	}
}

// Shares a git repo that Dana's other device pushed with stock git, and gives its address on the laptop.
func (self *par15Laptop) orders(t testing.TB, ctx context.Context, world *directComputeWorld, git *userStoreGitDevice, text string) string {
	t.Helper()
	repoId, err := self.network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, self.network, repoId)
	remote := self.core.EvsRepoRemotes(self.core.EvsClient(), map[sidecar.Id]protocol.RepoKind{repoId: protocol.RepoKind_REPO_KIND_GENERAL})[repoId].Url
	if remote == "" {
		t.Fatal("the shared git repo has no address")
	}
	git.run("clone", "--quiet", remote, git.cloneDir)
	git.mount(repoId, "Dana")
	git.commit(par15OrdersPath, text, par15OrdersCommit)
	git.git("push", "origin", "HEAD:refs/heads/main")
	return remote
}

// Signs in to Google as Dana does, then takes its API away.
func (self *par15Laptop) connectGoogle(t testing.TB, ctx context.Context, outside *par15Outside) {
	t.Helper()
	// what the sign-in yields is sealed to the laptop's own key, which gkm takes some two seconds after it enrolled
	awaitPassiveVaultT3(t, ctx, "gkm to take the laptop's ReaderKey", func(context.Context) (bool, error) { return self.device.HoldsReaderKey(), nil })
	connector, err := self.core.Connector()
	if err != nil {
		t.Fatal(err)
	}
	flow, err := connector.Begin(ctx, &sidecar.ConnectArgs{Origin: sidecar.SidecarActConfirmed, ServiceId: "google", Features: []string{"calendar"}, Label: "work"})
	if err != nil {
		t.Fatalf("begin the Google sign-in: %v", err)
	}
	defer flow.Close()
	redirect, err := outside.google.SignIn(ctx, flow.AuthorizationUrl(), &computetest.FakeOauthConsent{User: "dana"})
	if err != nil || redirect.Url == "" {
		t.Fatalf("sign in to Google: %v", err)
	}
	if _, err := outside.google.Deliver(ctx, redirect); err != nil {
		t.Fatal(err)
	}
	result, err := flow.Wait(ctx)
	if err != nil || result == nil || result.Entry == nil {
		t.Fatalf("finish the Google sign-in: %v", err)
	}
	outside.apiDown.Store(true)
}

// Links the calendar Dana keeps on her own server, with one event at start.
func (self *par15Laptop) linkCalendar(t testing.TB, ctx context.Context, outside *par15Outside, start time.Time) {
	t.Helper()
	if err := outside.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarCaldav, Name: "dana", Password: par15Password}); err != nil {
		t.Fatal(err)
	}
	if _, err := outside.calendar.AddCalendar("dana", &computetest.FakeCalendarArgs{Id: "deliveries", Name: "Deliveries", TimeZone: "UTC"}); err != nil {
		t.Fatal(err)
	}
	const stamp = "20060102T150405Z"
	event := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//PAR-15//EN", "BEGIN:VEVENT", "UID:delivery@calendar.example",
		"DTSTAMP:" + start.Format(stamp), "DTSTART:" + start.Format(stamp), "DTEND:" + start.Add(time.Hour).Format(stamp),
		"SUMMARY:" + par15Delivery, "END:VEVENT", "END:VCALENDAR", ""}, "\r\n")
	if _, err := outside.calendar.PutCaldavObject("dana", "deliveries", "delivery.ics", event); err != nil {
		t.Fatal(err)
	}
	links, err := self.core.CalendarLinkStore()
	if err != nil {
		t.Fatal(err)
	}
	account := "https://" + par15CalendarHost + "/dav/dana/"
	if _, err := links.Save(ctx, &sidecar.CalendarLinkSaveArgs{Confirmed: true, Label: "deliveries", Form: sidecar.CalendarLinkFormCaldav,
		Url: account + "calendars/deliveries/", Username: "dana", Secret: []byte(par15Password), Calendar: &sidecar.CalendarLinkCalendar{Name: "Deliveries"},
		Account: account, TimeZone: "UTC", Default: true}); err != nil {
		t.Fatalf("link the calendar: %v", err)
	}
}

// One tool result as the agent's next request carries it, and whether the app showed the call as failed.
type par15Result struct {
	tool   string
	text   string
	failed bool
}

// Every tool result of a run: the app's word on each call, and what the model read of it.
func par15Results(t testing.TB, seen []*sidecar.HarnessEvent, calls []*computetest.ScriptedCall) map[string]*par15Result {
	t.Helper()
	results := map[string]*par15Result{}
	for _, event := range seen {
		switch event.Type {
		case sidecar.HarnessEventCallParked, sidecar.HarnessEventUiRequest:
			t.Fatalf("the run waited for a person: %s", event.Type)
		case sidecar.HarnessEventToolExecutionEnd:
			var id string
			result := &par15Result{}
			if !event.Decode("toolCallId", &id) || !event.Decode("toolName", &result.tool) || !event.Decode("isError", &result.failed) {
				t.Fatal("the app showed a tool result without its call")
			}
			if results[id] != nil {
				t.Fatalf("the app showed two results of the call %s", id)
			}
			results[id] = result
		}
	}
	for _, call := range calls {
		if call.Request == nil {
			continue
		}
		for _, message := range call.Request.Messages {
			if message.Role != sidecar.InferRoleTool {
				continue
			}
			if result := results[message.ToolCallId]; result != nil {
				if result.text != "" && result.text != message.Text() {
					t.Fatalf("the result of %s changed between requests", message.ToolCallId)
				}
				result.text = message.Text()
			}
		}
	}
	return results
}

// Holds a run's results to want, each call's tool, whether it fails and the words its result carries.
func par15Holds(t testing.TB, results map[string]*par15Result, want map[string]par15Result) {
	t.Helper()
	for id, expected := range want {
		result := results[id]
		if result == nil {
			t.Fatalf("the call %s has no result", id)
		}
		if result.tool != expected.tool || result.failed != expected.failed || !strings.Contains(strings.ToLower(result.text), strings.ToLower(expected.text)) {
			t.Fatalf("the call %s of %s answered failed=%t %q, want failed=%t with %q", id, result.tool, result.failed, result.text, expected.failed, expected.text)
		}
	}
	for id, result := range results {
		if _, ok := want[id]; !ok {
			t.Fatalf("an unexpected call %s of %s answered %q", id, result.tool, result.text)
		}
	}
}

// Steps 1 to 4. Dana's agent asks every service in turn. Three are out of reach, each fails its own call by name, and the
// tools it was built with work on a laptop that has none of them installed.
func runPar15Attended(t *testing.T, stock *parDeskStock) {
	t.Helper()
	closing := openParClose(t, "PAR-15", "the case reads that its one priced call, the search, paid nothing",
		"Dana's phone reads the signed run, a row for each of its model calls")
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("Dana's other device needs the test image's git: %v", err)
	}
	executable, binDir := parExecutable(t)
	// a socket path has little room, so the other device's folder takes a short name
	gitState, err := os.MkdirTemp("", "par-git-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(gitState) })
	// a connection and a calendar link are versionless records
	runUserPlanComputeUnder(t, closing, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		outside := newPar15Outside(t, world.clock)
		privacy := world.T3().Net().Capture()
		canary := privacy.CanaryText("PAR-15 private supplier note")
		world.serviceLog.Forbid("supplier note", []byte(canary))
		delivery := world.clock.Now().UTC().Truncate(time.Hour).Add(26 * time.Hour)

		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		dana := newPar15Laptop(t, ctx, world, outside, executable, &parTeeModels{clock: world.clock, model: model})
		dana.note(t, ctx, "# Suppliers\n\n"+par15NotesFact+" "+canary+"\n")
		orders := dana.orders(t, ctx, world, openUserStoreGitDeviceNamed(ctx, t, dana.phone, gitBinary, binDir, gitState, ""), "# Last order\n\n"+par15NotesFact+" "+canary+"\n")
		dana.connectGoogle(t, ctx, outside)
		dana.linkCalendar(t, ctx, outside, delivery)
		dana.acceptSearchTerms(t, ctx, world)
		// nothing the agent uses is installed here
		t.Setenv("PATH", t.TempDir())

		call := func(id, name string, args any) *computetest.ScriptedToolCall { return parDeskCall(t, id, name, args) }
		after := func(id string) *computetest.ScriptedMatch {
			return &computetest.ScriptedMatch{Model: userPolicyTee, ToolCallId: id}
		}
		turns := []*computetest.ScriptedTurn{
			parDeskCalls(&computetest.ScriptedMatch{Model: userPolicyTee, UserText: par15Prompt}, call("plan", sidecar.AgentToolWorkPlan, map[string]any{
				"goal": "Compare the two suppliers for the spring order.", "done": "The comparison names its sources and what is missing.",
				"first_pass": []string{"compare"}, "deadline": "in an hour",
				"steps": []map[string]string{{"id": "compare", "title": "Compare the suppliers", "state": string(sidecar.AgentWorkDoing)}}})),
			parDeskCalls(after("plan"),
				call("search", sidecar.WebSearchToolName, map[string]any{"objective": "Current crate prices", "queries": []string{"crate price"}}),
				call("notes-rg", sidecar.HarnessToolRg, map[string]any{"args": []string{"-n", "crate", dana.remote}}),
				call("notes-read", "evs_read", map[string]string{"repo": dana.repoId.String(), "path": par15NotesPath})),
			parDeskCalls(after("notes-read"),
				call("sheet", sidecar.ServiceToolCall, map[string]string{"connection": "work", "method": "GET", "path": "/sheets/v1/prices"}),
				call("calendar", sidecar.CalendarToolList, map[string]string{"calendar": "deliveries",
					"start": delivery.Add(-time.Hour).Format(time.RFC3339), "end": delivery.Add(2 * time.Hour).Format(time.RFC3339)})),
			parDeskCalls(after("calendar"),
				call("remote", "ssh_exec", map[string]string{"host": par15Enclave, "command": "make check"}),
				call("clone", sidecar.HarnessToolGit, map[string]any{"args": []string{"clone", orders, "orders"}})),
			parDeskCalls(after("clone"),
				call("local-rg", sidecar.HarnessToolRg, map[string]any{"args": []string{"-n", "crate", "orders"}}),
				call("log", sidecar.HarnessToolGit, map[string]any{"args": []string{"-C", "orders", "log", "--oneline"}})),
			parDeskText(after("log"), par15Answer),
		}
		gates := []*computetest.ScriptedStall{}
		for _, turn := range turns[2:5] {
			gate := computetest.NewScriptedStall(0)
			turn.Stall = gate
			gates = append(gates, gate)
		}
		if err := model.Script(turns...); err != nil {
			t.Fatal(err)
		}
		agent, workspace := dana.agent(t, map[string]any{"name": par15Lead, "model": userPolicyTee, "tools": []string{sidecar.AgentToolWorkPlan,
			sidecar.WebSearchToolName, sidecar.HarnessToolRg, "evs_read", sidecar.ServiceToolCall, sidecar.CalendarToolList, "ssh_exec", sidecar.HarnessToolGit}})
		events, closeEvents := dana.watch(t, ctx, agent)
		defer closeEvents()
		if err := dana.view.Prompt(agent.Id().String(), par15Prompt); err != nil {
			t.Fatal(err)
		}
		for index, gate := range gates {
			parDeskAwait(t, ctx, "the lead's turn "+strconv.Itoa(index+3), gate.Reached())
			if stock.cutsAt(uint64(index), uint64(len(gates))) {
				// the compute broker is away too, and the run goes on to its next turn, whose calls need none of it
				restartParBroker(t, ctx, world, dana.device, stock, func() {
					gate.Release()
					if index+1 < len(gates) {
						parDeskAwait(t, ctx, "the lead's next turn with the broker away", gates[index+1].Reached())
					}
				})
				continue
			}
			gate.Release()
		}
		if reason, message := events.settled(t); reason != sidecar.HarnessStopEnded {
			t.Fatalf("the run ended as %q: %s", reason, message)
		}
		if model.Remaining() != 0 {
			t.Fatalf("%d of the run's turns were not asked for", model.Remaining())
		}
		calls := model.Calls()
		results := par15Results(t, events.seen, calls)
		par15Holds(t, results, map[string]par15Result{
			"plan":       {tool: sidecar.AgentToolWorkPlan},
			"search":     {tool: sidecar.WebSearchToolName, failed: true, text: "web search"},
			"notes-rg":   {tool: sidecar.HarnessToolRg, text: par15NotesFact},
			"notes-read": {tool: "evs_read", text: par15NotesFact},
			"sheet":      {tool: sidecar.ServiceToolCall, failed: true, text: "Google"},
			"calendar":   {tool: sidecar.CalendarToolList, text: par15Delivery},
			"remote":     {tool: "ssh_exec", failed: true, text: `enclave "` + par15Enclave + `"`},
			"clone":      {tool: sidecar.HarnessToolGit},
			"local-rg":   {tool: sidecar.HarnessToolRg, text: par15NotesFact},
			"log":        {tool: sidecar.HarnessToolGit, text: par15OrdersCommit},
		})
		if text := results["search"].text; !strings.Contains(text, "unavailable") || !strings.Contains(text, "503") {
			t.Fatalf("the failed search reads %q", text)
		}
		if requests := len(outside.parallel.Requests()); requests == 0 || dana.broker.payments.Load() != 0 {
			t.Fatalf("the search asked the gateway %d times and paid %d times", requests, dana.broker.payments.Load())
		}
		known := append(outside.google.Hosts(), computetest.FakeParallelHost, par15CalendarHost, par15GoogleApi)
		for _, host := range outside.dialed() {
			if !slices.Contains(known, host) {
				t.Fatalf("the run asked %s, which no step of it names", host)
			}
		}
		var answer string
		for _, event := range events.seen {
			if event.Type != sidecar.HarnessEventMessageEnd {
				continue
			}
			var message sidecar.HarnessPiMessage
			if event.Decode("message", &message) && message.Role() == sidecar.HarnessPiRoleAssistant {
				answer = message.Text()
			}
		}
		if answer != par15Answer {
			t.Fatalf("the run's result reads %q", answer)
		}
		closing.parRunShown(t, "laptop", "the agent's run", events.seen, par15NotesFact, par15Delivery, "503", `enclave \"`+par15Enclave+`\"`, par15Answer)
		closing.Screens().Showed("phone", "the run's history", par15Reread(t, ctx, dana, agent.Run().Id(), calls))
		closing.Screens().Says("phone", "the run's history", par15Prompt, par15Answer)
		dana.close(t, agent, workspace)
		par15Private(t, world, outside, privacy, canary)
	})
}

// Dana's phone reads the laptop's signed run, one row for each of its model calls, and shows what it returns.
func par15Reread(t testing.TB, ctx context.Context, dana *par15Laptop, runId sidecar.Id, calls []*computetest.ScriptedCall) string {
	t.Helper()
	if err := dana.approvals.records[0].Flush(ctx); err != nil {
		t.Fatal(err)
	}
	vaultId, err := dana.approvals.records[1].SessionReader().VaultId()
	if err != nil {
		t.Fatal(err)
	}
	if err := dana.approvals.records[1].Reader().Sync(ctx, vaultId); err != nil {
		t.Fatal(err)
	}
	view, err := dana.approvals.records[1].SessionReader().Open(ctx, vaultId, runId)
	if err != nil || len(view.Calls) != len(calls) {
		t.Fatalf("Dana's phone read %d of the run's %d calls: %v", len(view.Calls), len(calls), err)
	}
	return sessionRunText(view)
}

// Nothing Dana's notes hold reached a service, a store or a log.
func par15Private(t testing.TB, world *directComputeWorld, outside *par15Outside, privacy *sidecartest.PrivacyCapture, canary string) {
	t.Helper()
	asked, err := json.Marshal([]any{outside.parallel.Requests(), outside.google.Requests(), outside.calendar.Requests()})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(asked), canary) {
		t.Fatal("a service was sent Dana's private note")
	}
	stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, capture := range []*sidecartest.PrivacyCapture{privacy, world.serviceLog} {
		for _, finding := range capture.Scan() {
			t.Errorf("Dana's private text %s appeared in %s as %s", finding.Needle, finding.Class, finding.Form)
		}
	}
	if len(stores.Errors()) != 0 {
		t.Fatalf("the stores' capture failed: %v", stores.Errors())
	}
}

// Step 5. Search's disclosure changed before the scheduled run and the dates agent's own model's changes during it, with no
// one there to acknowledge either. The search fails alone, the dates agent stops, and the run ends as completed.
func runPar15Scheduled(t *testing.T, stock *parDeskStock) {
	t.Helper()
	closing := openParClose(t, "PAR-15", "the case counts the one call its paid model served and reads that no search reached the gateway",
		"the case reads the occurrence's recorded outcome, and TestE2eUserPar15 a run's signed record")
	executable := parDeskExecutable(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		outside := newPar15Outside(t, world.clock)
		model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{})
		if err != nil {
			t.Fatal(err)
		}
		parDeskExplain(t, model)
		dana := newPar15Laptop(t, ctx, world, outside, executable, &parTeeModels{clock: world.clock, model: model})
		canary := closing.currentCapture().CanaryText("PAR-15 private delivery note")
		dana.note(t, ctx, "# Suppliers\n\n"+par15NotesFact+" "+canary+"\n")
		remove, err := dana.daemon.HostLocalProgramSchedules(dana.core.Identity().NetworkId)
		if err != nil {
			t.Fatal(err)
		}
		defer remove()

		call := func(id, name string, args any) *computetest.ScriptedToolCall { return parDeskCall(t, id, name, args) }
		changes := computetest.NewScriptedStall(0)
		later := parDeskCalls(&computetest.ScriptedMatch{Model: userPolicyTee, AfterToolCallId: "first"},
			call("search", sidecar.WebSearchToolName, map[string]any{"objective": "Current crate prices", "queries": []string{"crate price"}}),
			call("notes", "evs_read", map[string]string{"repo": dana.repoId.String(), "path": par15NotesPath}),
			call("more", sidecar.HarnessToolAgentPrompt, map[string]string{"agent": par15Helper, "text": "Now the dates after May."}))
		later.Stall = changes
		if err := model.Script(
			parDeskCalls(&computetest.ScriptedMatch{Model: userPolicyTee}, call("launch", sidecar.HarnessToolAgentLaunch, map[string]string{
				"name": par15Helper, "model": directFixtureModel, "instructions": "List the delivery dates up to May."})),
			parDeskCalls(&computetest.ScriptedMatch{Model: userPolicyTee, AfterToolCallId: "launch"},
				call("first", sidecar.HarnessToolAgentWait, map[string]string{"agent": par15Helper})),
			later,
			parDeskCalls(&computetest.ScriptedMatch{Model: userPolicyTee, AfterToolCallId: "more"},
				call("second", sidecar.HarnessToolAgentWait, map[string]string{"agent": par15Helper})),
			parDeskText(&computetest.ScriptedMatch{Model: userPolicyTee, AfterToolCallId: "second"}, par15ScheduleAnswer),
		); err != nil {
			t.Fatal(err)
		}
		world.provider.Script(directFixtureTurn())
		shown, names := &parDeskEvents{ctx: ctx, lines: &parDeskLines{changed: make(chan struct{}, 1)}}, &par15Names{}
		// the desktop app shows an agent's events once it opened the agent, and here a schedule opens them
		defer dana.harness.Subscribe(func(event *sidecar.HarnessEvent) {
			names.see(dana.harness, event.Agent)
			line, err := json.Marshal(event)
			if err != nil {
				t.Errorf("write a %s event: %v", event.Type, err)
				return
			}
			shown.lines.add(string(line))
		})()
		scheduleId := dana.schedule(t, ctx)
		outside.publish(t, ctx, world, dana, 2, par15Search)

		t.Cleanup(func() {
			if !t.Failed() {
				return
			}
			t.Logf("the scheduled run showed %s", shown.tail(t))
			if sheet, err := dana.core.ProgramSchedules(); err == nil {
				rows, err := sheet.List(context.WithoutCancel(ctx))
				for _, row := range rows {
					t.Logf("its schedule reads %+v", row)
				}
				t.Logf("the schedules were read with %v", err)
			}
		})
		parDeskAwait(t, ctx, "the lead's turn after the first dates", changes.Reached())
		if stock.cutsAt(0, 1) {
			restartParBroker(t, ctx, world, dana.device, stock, nil)
		}
		outside.publish(t, ctx, world, dana, 3, par15Search, directFixtureDisclosure)
		changes.Release()
		stops, seen := par15Stops(t, shown, names, 3)
		if want := []string{par15Helper + " " + sidecar.HarnessStopEnded, par15Helper + " " + sidecar.HarnessStopDisclosureRequired, par15Lead + " " + sidecar.HarnessStopEnded}; !slices.Equal(stops.reasons, want) {
			t.Fatalf("the run's agents stopped as %v, want %v", stops.reasons, want)
		}
		if message := stops.messages[1]; !strings.Contains(message, "disclosure "+directFixtureDisclosure+" version 2") {
			t.Fatalf("the dates agent's stop reads %q", message)
		}
		par15Completed(t, ctx, dana, scheduleId)
		if model.Remaining() != 0 || len(world.provider.Calls()) != 1 {
			t.Fatalf("%d of the lead's turns were not asked for and the dates agent's model was called %d times", model.Remaining(), len(world.provider.Calls()))
		}
		results := par15Results(t, seen, model.Calls())
		par15Holds(t, results, map[string]par15Result{
			"launch": {tool: sidecar.HarnessToolAgentLaunch, text: par15Helper},
			"first":  {tool: sidecar.HarnessToolAgentWait, text: directFixtureAnswer},
			"search": {tool: sidecar.WebSearchToolName, failed: true, text: sidecar.WebSearchCodeDisclosureRequired},
			"notes":  {tool: "evs_read", text: par15NotesFact},
			"more":   {tool: sidecar.HarnessToolAgentPrompt, text: par15Helper},
			"second": {tool: sidecar.HarnessToolAgentWait, text: "disclosure " + directFixtureDisclosure + " version 2"},
		})
		if text := results["search"].text; !strings.Contains(text, par15Search) {
			t.Fatalf("the refused search doesn't name its disclosure: %q", text)
		}
		if asked := len(outside.parallel.Requests()); asked != 0 {
			t.Fatalf("a search no one acknowledged reached the gateway %d times", asked)
		}
		closing.parRunShown(t, "laptop", "the scheduled run", seen, par15NotesFact, par15Search, "disclosure "+directFixtureDisclosure+" version 2", par15ScheduleAnswer)
		closing.finish(ctx, t)
	})
}

// Files the program and its one occurrence on the laptop, approved on Dana's phone.
func (self *par15Laptop) schedule(t testing.TB, ctx context.Context) sidecar.Id {
	t.Helper()
	tools := []string{sidecar.WebSearchToolName, "evs_read", sidecar.HarnessToolAgentLaunch, sidecar.HarnessToolAgentPrompt, sidecar.HarnessToolAgentWait}
	agent := func(name, model, instructions string, tools ...string) sidecar.ProgramAgent {
		return sidecar.ProgramAgent{Role: name, Spec: sidecar.HarnessAgentSpec{Name: name, Profile: sidecar.HarnessProfileLocal, Model: model,
			Instructions: instructions, Tools: tools, Reviewer: &sidecar.HarnessReviewer{Model: "auto", On: false}, SingleAttempt: true}}
	}
	program := &sidecar.Program{Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: par15Lead, Description: "Compare the suppliers each week",
		Entry: par15Lead, Trusted: true, Favorite: true,
		Agents: []sidecar.ProgramAgent{agent(par15Lead, userPolicyTee, par15Prompt, tools...), agent(par15Helper, directFixtureModel, "List delivery dates.", "evs_read")},
		Edges:  []sidecar.ProgramEdge{{From: par15Lead, To: par15Helper, Kind: sidecar.ProgramEdgeLaunches}, {From: par15Lead, To: par15Helper, Kind: sidecar.ProgramEdgeMessages}}}
	store, err := self.core.ProgramStore()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
		t.Fatalf("save the program: %v", err)
	}
	laptop, phone := self.approvals.records[0], self.approvals.records[1]
	if err := laptop.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	sheet, err := self.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	pause := uint32(60)
	target := time.Now().UTC().Add(90 * time.Second).Truncate(time.Minute)
	review, err := sheet.Review(ctx, program.Id, &sidecar.ProgramPageScheduleRequest{Trigger: "once " + target.Format("2006-01-02 15:04"), Zone: "UTC",
		Runner: self.core.Identity().SidecarId.String(), RunnerName: "Dana's laptop", Scope: &sidecar.ProgramStandingScope{}, Tools: tools,
		RunBudgetNanoUsd: 200_000_000, MonthBudgetNanoUsd: 1_000_000_000, PauseLimitMinutes: &pause})
	if err != nil {
		t.Fatalf("review the schedule: %v", err)
	}
	pending, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || pending.State != sidecar.ProgramPageStatePending || pending.ApprovalId == nil {
		t.Fatalf("ask for the schedule's approval: %v", err)
	}
	if err := laptop.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	requestSha256 := ""
	awaitPassiveVaultT3(t, ctx, "the schedule's request on Dana's phone", func(ctx context.Context) (bool, error) {
		items, err := self.approvals.approvals.Pending(ctx)
		index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == *pending.ApprovalId })
		if 0 <= index {
			requestSha256 = items[index].RequestSha256
		}
		return 0 <= index, err
	})
	if err := self.approvals.approvals.Decide(ctx, *pending.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: requestSha256}, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve the schedule on the phone: %v", err)
	}
	if err := phone.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.approvals.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	filed, err := sheet.Schedule(ctx, review.ReviewId)
	if err != nil || filed.State != sidecar.ProgramPageStateFiled || filed.ScheduleId == nil {
		t.Fatalf("file the approved schedule: %v", err)
	}
	if err := laptop.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return *filed.ScheduleId
}

// Every stop of a run's agents, in order, as "<agent> <reason>" with its message.
type par15StopList struct {
	reasons  []string
	messages []string
}

// The names of a run's agents, kept past their closing.
type par15Names struct {
	stateLock sync.Mutex
	names     map[string]string
}

// Learns the names of the agents open now, if id is not known yet.
func (self *par15Names) see(harness *sidecar.Harness, id string) {
	if id == "" || self.of(id) != "" {
		return
	}
	agents := harness.Agents()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.names == nil {
		self.names = map[string]string{}
	}
	for _, agent := range agents {
		self.names[agent.Id().String()] = agent.Name()
	}
}

// The name of the agent with id, empty while it is unknown.
func (self *par15Names) of(id string) string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.names[id]
}

// Reads the run's events until its agents have stopped count times.
func par15Stops(t testing.TB, shown *parDeskEvents, names *par15Names, count int) (*par15StopList, []*sidecar.HarnessEvent) {
	t.Helper()
	stops := &par15StopList{}
	shown.until(t, fmt.Sprintf("the scheduled run's %d stops", count), func(event *sidecar.HarnessEvent) bool {
		if event.Type != sidecar.HarnessEventAgentSettled {
			return false
		}
		var reason, message string
		event.Decode("stopReason", &reason)
		event.Decode("errorMessage", &message)
		stops.reasons = append(stops.reasons, names.of(event.Agent)+" "+reason)
		stops.messages = append(stops.messages, message)
		return len(stops.reasons) == count
	})
	return stops, shown.seen
}

// The occurrence is recorded as completed, neither paused nor stopped.
func par15Completed(t testing.TB, ctx context.Context, dana *par15Laptop, scheduleId sidecar.Id) {
	t.Helper()
	sheet, err := dana.core.ProgramSchedules()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the occurrence's outcome", func(ctx context.Context) (bool, error) {
		rows, err := sheet.List(ctx)
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.ScheduleId == nil || *row.ScheduleId != scheduleId || row.LastOutcome == "" || row.LastOutcome == sidecar.ProgramScheduleRunning {
				continue
			}
			if row.LastOutcome != sidecar.ProgramScheduleCompleted {
				return false, errors.New("the occurrence ended as " + row.LastOutcome)
			}
			return true, nil
		}
		return false, nil
	})
}
