//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TOOL-1 is the web search terms and a paid search, on user_tool_search_fixture_test.go's gateway.
//
// TOOL-4 uses hosted EVS and the shipped device seal, service egress, and
// approval components. The loopback browser and connector driver stand in
// for the pending app, terminal and connection manager.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The web search terms of TOOL-1's case. They are made up here, so the case is the same whatever text the release
// carries.
const userTool1Terms = "Made-up terms for web search, test only.\n\nWithout them your network has no web search.\n" +
	"- An Owner or Admin accepts them for everybody in the network.\n- A search that fails after it was paid is still charged.\n"

// TOOL-1 on the private stack: the Owner reads the web search terms in the app and accepts them, and only then does a
// search from their enrolled device get paid for and answered. The API, the ledger, the broker's admission, the desktop
// SDK and the device's search client are the real ones. The gateway, its chain and the payer are fakes that check and
// settle each payment for real, the signer signs as searchsigner does, and the case hands the ledger what searchsigner
// reports of each settlement.
//
//   - Before the terms the device refuses, terms_required, and nothing reaches the gateway, not even a question for the
//     price, nor the broker: nothing is signed, held or paid. That the broker refuses too is TermsAdmission's.
//   - An acceptance of a version that wasn't shown is refused, and changes nothing.
//   - After the terms, while our service says that searches aren't open, the device answers search_off, and again nothing
//     reaches the gateway.
//   - Once they are open a search is answered, for one payment of the offered price.
//   - A search that fails after its payment is charged too, and each payment is charged once, however often it is reported.
//   - No question reaches the broker.
//
// It doesn't run: the notice before a person's first search, `ur web-search`, MCP's web_search and a harness's search
// (sidecar's own tests), searchsigner's payee screen and watcher (sidecar's searchsigner, server's computet3), nor
// anything at Parallel itself, which is G-SRCH-parallel's.
func TestE2eUserTool1(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		configureComputeLedgerWorld(settings, "")
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		terms := computemodel.ComputeTermsClauseText{Clause: computemodel.ComputeTermsClauseWebSearch, Version: 7, Text: userTool1Terms}
		// The broker's word on whether searches are open is the case's own: the service that gives it isn't in this world.
		var searchOpen atomic.Bool
		t.Cleanup(handler.InstallComputeTermsSearchOpenForTest(world.settings, terms, searchOpen.Load))
		gateway := newUserTool1Gateway(t, world)
		broker := startTool1TermsBroker(ctx, t, world, gateway.line, gateway.sign)
		device := world.addNetwork(ctx, "dana-tool-1", 1, nil).Owner()
		core := device.Sidecar()
		networkId := core.Identity().NetworkId
		fundTool1Owner(ctx, t, world, broker, device)
		app, closeApp := openTool1App(ctx, t, core)
		defer closeApp()
		appTerms := func() *sidecar.ComputeTerms {
			t.Helper()
			body, err := app.Compute().Terms()
			if err != nil {
				t.Fatalf("read the terms in the app: %v", err)
			}
			view := &sidecar.ComputeTerms{}
			if err := json.Unmarshal([]byte(body), view); err != nil {
				t.Fatal(err)
			}
			if !view.MayAccept || view.WebSearchClause == nil || view.WebSearchClause.Version != terms.Version || view.WebSearchClause.Text != userTool1Terms {
				t.Fatalf("the app doesn't show the Owner the whole terms: %+v", view)
			}
			return view
		}
		wallet := func(settled, held int64) {
			t.Helper()
			balance, err := world.client(device).Balance(ctx)
			if err != nil || balance == nil || balance.BalanceNanoUsd != settled || balance.HeldNanoUsd != held || balance.AvailableNanoUsd != settled-held {
				t.Fatalf("the Owner's balance is %+v, %v, want %d with %d held", balance, err, settled, held)
			}
		}
		const funded = 25 * computeLedgerCredit
		wallet(funded, 0)
		client := gateway.client(ctx, t, world, core, world.client(device))
		// The question is in no request that a server of ours gets, in any phase.
		question := broker.privacy.CanaryText("the search's question")
		var paid []*sidecar.WebSearchPayment
		search := func() (*sidecar.WebSearchAnswer, error) {
			return client.Search(ctx, &sidecar.WebSearchQuery{Objective: question, Queries: []string{question}, BeforePay: func(payment *sidecar.WebSearchPayment) error {
				paid = append(paid, payment)
				return nil
			}})
		}
		refused := func(phase, code string) {
			t.Helper()
			answer, err := search()
			if answer != nil || sidecar.WebSearchErrorCode(err) != code {
				t.Fatalf("%s a search answered %+v, %v, want %s", phase, answer, err, code)
			}
			if len(paid) != 0 || broker.signCalls.Load() != 0 || len(gateway.parallel.Requests()) != 0 {
				t.Fatalf("%s the gateway got %d requests, and %d payments were signed", phase, len(gateway.parallel.Requests()), broker.signCalls.Load())
			}
			wallet(funded, 0)
		}

		if view := appTerms(); view.SearchAccepted || view.SearchCurrent {
			t.Fatal("the terms read as accepted before anybody accepted them")
		}
		refused("before the terms", sidecar.WebSearchCodeTermsRequired)
		if err := app.Compute().AcceptTerms("6"); err == nil || err.Error() != "compute refused: "+sidecar.ComputeRefusalTermsChanged {
			t.Fatalf("an acceptance of terms that weren't shown: %v", err)
		}
		refused("after the refused acceptance", sidecar.WebSearchCodeTermsRequired)

		if err := app.Compute().AcceptTerms(strconv.FormatInt(appTerms().WebSearchClause.Version, 10)); err != nil {
			t.Fatalf("accept the terms in the app: %v", err)
		}
		requireUserPay2TermsAcceptance(t, "the Owner in the app", appTerms(), &sidecar.ComputeTermsAcceptance{
			Clause: sidecar.ComputeTermsClauseWebSearch, Version: terms.Version, MemberId: device.MemberId, AcceptTime: world.clock.Now(),
		}, true)
		refused("before searches are open", sidecar.WebSearchCodeSearchOff)
		searchOpen.Store(true)

		answer, err := search()
		if err != nil || len(answer.Results) == 0 || answer.Amount != userTool1Amount || answer.PriceNanoUsd != userTool1Price {
			t.Fatalf("the first search after the terms: %+v, %v", answer, err)
		}
		gateway.checkPayments(t, 1)
		wallet(funded, userTool1Price)
		gateway.parallel.Script(&computetest.FakeParallelStep{Outcome: computetest.FakeParallelUpstreamFailure})
		if answer, err := search(); answer != nil || sidecar.WebSearchErrorCode(err) != sidecar.WebSearchCodeProviderError {
			t.Fatalf("a search that failed after its payment: %+v, %v", answer, err)
		}
		gateway.checkPayments(t, 2)
		wallet(funded, 2*userTool1Price)
		if len(paid) != 2 || broker.signCalls.Load() != 2 {
			t.Fatalf("two searches journaled %d payments and asked the signer %d times", len(paid), broker.signCalls.Load())
		}

		ledger := computeservice.NewComputeSearchLedger(world.env, world.settings)
		report := func(payment *sidecar.WebSearchPayment, want computeledger.ComputeSettleState) {
			t.Helper()
			requestId, err := sidecar.IdFromBytes(payment.RequestId)
			if err != nil {
				t.Fatal(err)
			}
			opKey, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, networkId, requestId, int16(payment.Attempt), time.Unix(payment.MinuteS, 0).UTC())
			if err != nil {
				t.Fatal(err)
			}
			state, err := ledger.Settle(ctx, &computeservice.ComputeSearchSettleRequest{NetworkId: networkId, OpKey: opKey, Outcome: &computemodel.ComputeOpOutcome{
				AmountNanoUsd: userTool1Price, CostNanoUsd: userTool1Amount * 1000, Units: computemodel.ComputeUnits{Searches: 1}, EndTime: minute, SettleTime: minute,
			}})
			if err != nil || state != want {
				t.Fatalf("report a settled payment: %s, %v, want %s", state, err, want)
			}
		}
		for _, payment := range paid {
			report(payment, computeledger.ComputeSettleSettled)
		}
		world.book(ctx, networkId, 2)
		wallet(funded-2*userTool1Price, 0)
		for _, payment := range paid {
			report(payment, computeledger.ComputeSettleRepeat)
		}
		world.book(ctx, networkId, 0)
		wallet(funded-2*userTool1Price, 0)

		if broker.providerCalls.Load() != 0 {
			t.Fatal("the broker called a provider for a search, which is the device's to send")
		}
		if broker.privacy.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatal("the capture saw no request at the broker")
		}
		if findings := broker.privacy.Scan(); len(findings) != 0 {
			t.Fatalf("the question reached the broker in %d places", len(findings))
		}
	})
}

const (
	userTool4IssuerHost = "issuer.tool4.example"
	userTool4ClientId   = "tool4-fixture-desktop"
	userTool4Subject    = "tool4-fixture-subject"
	userTool4Account    = "dana@tool4.example"
	userTool4File       = "tool4-fixture-connection.json"
	userTool4Feature    = "access"
	userTool4ReadScope  = "notes.read"
	userTool4WriteScope = "notes.write"
	userTool4WriteClass = 1
)

// Exchanges a code once, reads and rotates after an independently verified
// EVS handoff, refuses a pending tainted write, and revokes the private grant.
func TestE2eUserTool4(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		privacy := world.T3().Net().Capture()
		captureUserRecordEvs(t, world, privacy, sidecartest.NewPrivacyCapture())
		network, err := world.AddNetwork(ctx, "dana-service-connection", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := world.VerifyNetwork(ctx, network, true, nil); err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		desktop := owner.Sidecar()
		device := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer device.close(t)
		phone := device.app.Core()
		userFindAdmitPhone(ctx, t, owner, device.app)
		phoneId := phone.Identity().SidecarId

		issuer, err := computetest.NewFakeOauthIssuer(&computetest.FakeOauthIssuerArgs{
			Mode: computetest.FakeOauthIssuerStrict, Host: userTool4IssuerHost, Realm: "notes", Seed: "tool-4-fixture", Clock: sidecar.RealClock{},
			Scopes: []string{"openid", "offline_access", userTool4ReadScope, userTool4WriteScope},
		})
		if err != nil {
			t.Fatal("create the local issuer")
		}
		defer issuer.Close()
		if err := issuer.AddUser(&computetest.FakeOauthUserArgs{Name: "dana", Subject: userTool4Subject, Email: userTool4Account}); err != nil {
			t.Fatal("create the synthetic issuer account")
		}
		overlay := &userTool4Overlay{issuer: issuer, address: netip.MustParseAddrPort("100.85.4.1:443")}
		for _, core := range []*sidecar.Sidecar{desktop, phone} {
			remove, err := core.InstallServiceEgressOverlay(overlay)
			if err != nil {
				t.Fatal(err)
			}
			defer remove()
		}
		egress, err := desktop.ServiceEgress()
		if err != nil {
			t.Fatal(err)
		}
		pin, err := egress.PrivateKeyPin(ctx, userTool4IssuerHost, 443)
		if err != nil || len(pin) != sha256.Size {
			t.Fatal("the issuer did not present a private TLS key")
		}
		desktopSession := openUserTool4Egress(t, desktop, []*sidecar.ServiceEgressHost{
			{Name: userTool4IssuerHost, Port: 443, Private: true, PinnedSpkiSha256: pin},
		})
		defer desktopSession.Close()
		settings := sidecar.DefaultOauthSettings()
		definition, err := sidecar.ServiceDefinitionDiscover(ctx, &sidecar.ServiceDefinitionDiscoverArgs{
			Issuer: issuer.Issuer(), ClientId: userTool4ClientId, ApiHosts: []string{userTool4IssuerHost},
			Scopes:       []string{userTool4ReadScope, userTool4WriteScope},
			PrivateHosts: []*sidecar.ServicePrivateHost{{Host: userTool4IssuerHost, SpkiSha256: hex.EncodeToString(pin)}},
			Fetch:        sidecar.ServiceDiscoveryFetch(desktopSession, "tool4-fixture", settings),
		})
		if err != nil || definition.Rotation.Kind != sidecar.ServiceRotationStrict || definition.Revocation.Kind != sidecar.ServiceRevocationRfc7009 {
			t.Fatal("discover the local issuer's strict rotation and revocation endpoints")
		}
		phoneSession := openUserTool4Egress(t, phone, definition.EgressHosts(definition.Hosts))
		defer phoneSession.Close()
		endpoints := definition.Issuer.Endpoints
		initial := connectUserTool4Fixture(ctx, t, issuer, definition, desktopSession, privacy)
		if !slices.Contains(initial.scopes(), userTool4ReadScope) || slices.Contains(initial.scopes(), userTool4WriteScope) ||
			definition.FeatureOn(userTool4Feature, initial.scopes()) {
			t.Fatal("the issuer's partial consent did not leave the requested access feature off")
		}
		checkUserTool4Presentations(t, issuer, 0)
		if len(issuer.Grants()) != 1 {
			t.Fatal("the browser grant did not create its one connection")
		}

		evs, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		repo, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
			Kind: protocol.RepoKind_REPO_KIND_SECRET, OwnerMemberId: &owner.MemberId, Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		repoId := repo.RepoId()
		if _, err := phone.ConfigFollower().Client().WaitFor(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		desktopKeeper := newUserTool4Keeper(t, desktop)
		phoneKeeper := newUserTool4Keeper(t, phone)
		defer desktopKeeper.Close()
		defer phoneKeeper.Close()
		stored := &userTool4SealedConnection{Scopes: initial.scopes(), Refresh: &sidecar.DeviceSealedSecret{
			Purpose: "tool4-fixture-refresh", Platform: sidecar.DeviceSealPlatformAny,
		}}
		sealUserTool4Refresh(ctx, t, desktopKeeper, repoId, stored, initial.Refresh)
		writeUserTool4Record(ctx, t, repo, stored, 0, privacy)
		userRecoveryWait(ctx, t, "the phone's signed credential ask", func() (bool, error) {
			result, err := phoneKeeper.SyncRepo(ctx, repoId)
			return err == nil && result.Asked, err
		})
		userRecoveryWait(ctx, t, "the desktop's verified answer to the phone's ask", func() (bool, error) {
			result, err := desktopKeeper.SyncRepo(ctx, repoId)
			return err == nil && result.AsksRemoved == 1 && slices.Contains(result.Sealed, phoneId), err
		})
		phoneEvs := phone.EvsClient()
		if phoneEvs == nil {
			t.Fatal("the admitted phone has no EVS client")
		}
		phoneRepo := phoneEvs.Repo(repoId)
		storedOnPhone, phoneVersion := readUserTool4Record(ctx, t, phoneRepo, privacy)
		rotated := refreshUserTool4Fixture(ctx, t, issuer, phoneSession, phoneKeeper, phoneRepo, storedOnPhone, initial.Refresh, privacy)
		writeUserTool4Record(ctx, t, phoneRepo, storedOnPhone, phoneVersion, privacy)
		readUserTool4Subject(ctx, t, phoneSession, endpoints.Userinfo, rotated.Access, http.StatusOK, privacy)
		storedOnDesktop, desktopVersion := readUserTool4Record(ctx, t, repo, privacy)
		last := refreshUserTool4Fixture(ctx, t, issuer, desktopSession, desktopKeeper, repo, storedOnDesktop, rotated.Refresh, privacy)
		writeUserTool4Record(ctx, t, repo, storedOnDesktop, desktopVersion, privacy)
		readUserTool4Subject(ctx, t, desktopSession, endpoints.Userinfo, last.Access, http.StatusOK, privacy)
		checkUserTool4Presentations(t, issuer, 2)
		if storedOnDesktop.Refresh.Entry(phoneId) == nil {
			t.Fatal("the phone lost its seal while it was still consented")
		}
		t.Log("both devices opened their own EVS seal before presenting the issuer's current refresh credential once")

		denyUserTool4FixtureWrite(ctx, t, world, network, owner, device.app, repoId, issuer, privacy)
		defer worldRunConfigLogEffects(world.T3().Context())()
		plan, err := desktop.PreviewDeviceRevoke(ctx, phoneId, "lost", time.Time{}, 0)
		if err != nil {
			t.Fatal(err)
		}
		retired, err := desktop.RevokeDevicePlan(ctx, plan.PlanId, nil, sidecar.SidecarActConfirmed, nil)
		if err != nil || retired == nil || retired.Entry == nil {
			t.Fatal("revoke the lost fixture phone")
		}
		state, err := owner.Follower().Client().WaitFor(ctx, retired.Entry.GetVersion())
		if err != nil || state.Sidecar(phoneId) == nil || state.Sidecar(phoneId).Row.GetRevokedAt() != retired.Entry.GetVersion() {
			t.Fatal("the verified log did not retire the same phone")
		}
		remaining, version := readUserTool4Record(ctx, t, repo, privacy)
		refresh := openUserTool4Refresh(ctx, t, desktopKeeper, repoId, remaining, last.Refresh)
		defer clear(refresh)
		// The next ordinary seal update removes recipients whose consent ended.
		sealUserTool4Refresh(ctx, t, desktopKeeper, repoId, remaining, string(refresh))
		writeUserTool4Record(ctx, t, repo, remaining, version, privacy)
		remaining, version = readUserTool4Record(ctx, t, repo, privacy)
		if holders := remaining.Refresh.Holders(); len(holders) != 1 || holders[0] != desktop.Identity().SidecarId {
			t.Fatal("the retired phone still has a seal in the connection file")
		}
		userTool4Post(ctx, t, desktopSession, endpoints.Revocation, url.Values{"client_id": {userTool4ClientId}, "token": {string(refresh)}}, nil)
		grant, ok := issuer.Grant(last.Refresh)
		if !ok || !grant.Ended || grant.EndReason != computetest.FakeOauthGrantRevoked || grant.Generation != 3 {
			t.Fatal("the issuer did not end the grant by revoking its latest refresh generation")
		}
		readUserTool4Subject(ctx, t, desktopSession, endpoints.Userinfo, last.Access, http.StatusUnauthorized, privacy)
		if _, err := repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: []*sidecar.EvsPathWrite{
			{Path: userTool4File, IfVersion: &version, Remove: true},
		}}); err != nil {
			t.Fatal("remove the disconnected fixture record at its verified version")
		}
		if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userTool4File, Fresh: true}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
			t.Fatal("the disconnected fixture record still opens")
		}
		checkUserTool4Presentations(t, issuer, 2)
		privacy.Add(sidecartest.PrivacyClassLog, "desktop log", []byte(strings.Join(world.SidecarLogLines(owner.Name), "\n")))
		if privacy.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatal("the privacy capture observed no hosted handler traffic")
		}
		if findings := privacy.Scan(); len(findings) != 0 {
			t.Fatalf("credential privacy scan found %d items", len(findings))
		}
		t.Log("the SDK reviewer denied the tainted request; the signed retirement removed its device seal and disconnect ended the provider grant")
	})
}

// Resolves and dials only the fixture authority through its local TLS listener.
type userTool4Overlay struct {
	issuer  *computetest.FakeOauthIssuer
	address netip.AddrPort
}

// Only the private fixture authority belongs to this overlay.
func (self *userTool4Overlay) PrivateName(host string) bool {
	return host == userTool4IssuerHost
}

// See the private service overlay interface.
func (self *userTool4Overlay) Resolve(_ context.Context, host string) (netip.Addr, bool, error) {
	if !self.PrivateName(host) {
		return netip.Addr{}, false, errors.New("the fixture has no such private host")
	}
	return self.address.Addr(), false, nil
}

// Routes the one owned synthetic destination to the fake issuer listener.
func (self *userTool4Overlay) Dial(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	if address != self.address {
		return nil, errors.New("the fixture has no such private route")
	}
	return self.issuer.DialContext(ctx, "tcp4", net.JoinHostPort(userTool4IssuerHost, "443"))
}

// Opens the actual core's egress with the device's verified connect policy.
func openUserTool4Egress(t testing.TB, core *sidecar.Sidecar, hosts []*sidecar.ServiceEgressHost) *sidecar.ServiceEgressSession {
	t.Helper()
	policy, err := core.ComputePolicy()
	if err != nil || !policy.AllowsService(sidecar.ServiceCustomId) || !policy.Connect().Custom {
		t.Fatal("the private device has no verified policy allowing its own issuer")
	}
	egress, err := core.ServiceEgress()
	if err != nil {
		t.Fatal(err)
	}
	route := policy.Connect().ComputeRoutePolicy
	session, err := egress.Session(&sidecar.ServiceEgressSessionArgs{Hosts: hosts, Policy: &route})
	if err != nil {
		t.Fatal("open service egress for the fixture authority")
	}
	return session
}

// OAuth replies stay within the local fixture driver and feed the privacy scan.
type userTool4Tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Id      string `json:"id_token"`
	Scope   string `json:"scope"`
}

// The words the provider granted.
func (self *userTool4Tokens) scopes() []string {
	return strings.Fields(self.Scope)
}

// Records each generated value in the privacy scanner without logging it.
func (self *userTool4Tokens) protect(t testing.TB, privacy *sidecartest.PrivacyCapture) {
	t.Helper()
	if self.Access == "" || self.Refresh == "" || self.Id == "" {
		t.Fatal("the local issuer did not return the expected token kinds")
	}
	privacy.Forbid("provider access credential", []byte(self.Access))
	privacy.Forbid("provider refresh credential", []byte(self.Refresh))
	privacy.Forbid("provider identity credential", []byte(self.Id))
}

// The fixture supplies the browser consent and code exchange that the SDK's
// connection shell cannot invoke. It uses only the honest, typed issuer.
func connectUserTool4Fixture(ctx context.Context, t testing.TB, issuer *computetest.FakeOauthIssuer,
	definition *sidecar.ServiceDefinition, session *sidecar.ServiceEgressSession, privacy *sidecartest.PrivacyCapture) *userTool4Tokens {
	t.Helper()
	client := definition.Client(sidecar.ServicePlatformDesktop)
	if client == nil || client.Redirect == nil || client.Redirect.Kind != sidecar.ServiceRedirectLoopback || client.ClientId != userTool4ClientId {
		t.Fatal("the discovered issuer has no desktop loopback client")
	}
	if err := issuer.AddClient(&computetest.FakeOauthClientArgs{
		Id: client.ClientId, Platform: computetest.FakeOauthPlatformDesktop, RedirectUris: []string{"http://127.0.0.1" + client.Redirect.Path},
	}); err != nil {
		t.Fatal("register the private loopback client")
	}
	state := privacy.CanaryText("OAuth browser state")
	nonce := privacy.CanaryText("OAuth browser nonce")
	verifier := privacy.CanaryText("OAuth code verifier")
	challenge := sha256.Sum256([]byte(verifier))
	received := make(chan string, 1)
	callback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != client.Redirect.Path || query.Get("state") != state ||
			query.Get("iss") != issuer.Issuer() || query.Get("code") == "" || query.Get("error") != "" {
			http.Error(w, "authorization did not complete", http.StatusBadRequest)
			return
		}
		select {
		case received <- query.Get("code"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusConflict)
		}
	}))
	defer callback.Close()
	redirectUri := callback.URL + client.Redirect.Path
	requested, err := definition.Scopes([]string{userTool4Feature})
	if err != nil {
		t.Fatal("read the discovered issuer's requested scopes")
	}
	query := url.Values{
		"client_id": {client.ClientId}, "redirect_uri": {redirectUri}, "response_type": {"code"}, "scope": {strings.Join(requested, " ")},
		"state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	endpoints := definition.Issuer.Endpoints
	redirect, err := issuer.SignIn(ctx, endpoints.Authorization+"?"+query.Encode(), &computetest.FakeOauthConsent{
		User: "dana", Withheld: []string{userTool4WriteScope},
	})
	if err != nil || redirect == nil || !redirect.IssPresent || redirect.State != state || redirect.Iss != issuer.Issuer() || redirect.Code == "" {
		t.Fatal("the honest browser consent did not return the matching issuer, state and code")
	}
	privacy.Forbid("provider authorization code", []byte(redirect.Code))
	delivery, err := issuer.Deliver(ctx, redirect)
	if err != nil || delivery == nil || delivery.Status != http.StatusNoContent || len(delivery.Body) != 0 {
		t.Fatal("deliver the browser callback to the local client")
	}
	var code string
	select {
	case code = <-received:
	case <-ctx.Done():
		t.Fatal("the loopback browser callback did not arrive")
	}
	if code != redirect.Code {
		t.Fatal("the exchange has a different code from the browser callback")
	}
	result := &userTool4Tokens{}
	userTool4Post(ctx, t, session, endpoints.Token, url.Values{
		"client_id": {client.ClientId}, "redirect_uri": {redirectUri}, "code": {code}, "code_verifier": {verifier},
		"grant_type": {computetest.FakeOauthGrantAuthorizationCode},
	}, result)
	result.protect(t, privacy)
	claims := &struct {
		jwt.RegisteredClaims
		Nonce string `json:"nonce"`
	}{}
	key, _ := issuer.SigningKey()
	token, err := jwt.ParseWithClaims(result.Id, claims, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer(issuer.Issuer()), jwt.WithAudience(client.ClientId))
	if err != nil || token == nil || !token.Valid || claims.Subject != userTool4Subject || claims.Nonce != nonce {
		t.Fatal("the fixture exchange returned a different account or browser nonce")
	}
	var browserConnection, exchangeConnection uint64
	for _, request := range issuer.Requests() {
		switch request.Endpoint {
		case computetest.FakeOauthEndpointAuthorization:
			browserConnection = request.ConnectionId
		case computetest.FakeOauthEndpointToken:
			exchangeConnection = request.ConnectionId
			if request.Header.Get("Cookie") != "" {
				t.Fatal("the provider exchange carried a browser cookie")
			}
		}
	}
	if browserConnection == 0 || exchangeConnection == 0 || browserConnection == exchangeConnection {
		t.Fatal("browser consent and the pinned exchange did not use separate connections")
	}
	return result
}

// Sends a stock code, refresh or revocation request over the real egress.
// Provider responses and transport errors never go to the test log.
func userTool4Post(ctx context.Context, t testing.TB, session *sidecar.ServiceEgressSession, address string, form url.Values, result *userTool4Tokens) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal("prepare the fixture provider request")
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := session.Do(request)
	if err != nil {
		t.Fatal("the fixture provider did not answer the pinned request")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the fixture provider returned HTTP %d", response.StatusCode)
	}
	if result != nil && json.NewDecoder(io.LimitReader(response.Body, 64*1024)).Decode(result) != nil {
		t.Fatal("decode the private provider's token result")
	}
}

// Verifies a positive identity read or the issuer's denial after revocation.
func readUserTool4Subject(ctx context.Context, t testing.TB, session *sidecar.ServiceEgressSession, address, access string, status int, privacy *sidecartest.PrivacyCapture) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		t.Fatal("prepare the private account read")
	}
	request.Header.Set("Authorization", "Bearer "+access)
	response, err := session.Do(request)
	if err != nil {
		privacy.Add(sidecartest.PrivacyClassLog, "account request error", []byte(err.Error()))
		t.Fatal("the private account read did not receive an issuer response")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil || response.StatusCode != status {
		t.Fatalf("the account read returned HTTP %d, want %d", response.StatusCode, status)
	}
	privacy.Add(sidecartest.PrivacyClassMcp, "fixture account result", body)
	if status == http.StatusOK {
		var account struct {
			Subject string `json:"sub"`
		}
		if json.Unmarshal(body, &account) != nil || account.Subject != userTool4Subject {
			t.Fatal("the connected device did not read the fixture member's exact account")
		}
	}
}

// Counts the issuer's accepted token-endpoint inputs without logging any.
func checkUserTool4Presentations(t testing.TB, issuer *computetest.FakeOauthIssuer, wantRefreshes int) {
	t.Helper()
	codes, refreshes := 0, 0
	for _, event := range issuer.Presentations() {
		if event.Endpoint != computetest.FakeOauthEndpointToken {
			continue
		}
		if !event.Accepted || event.ClientId != userTool4ClientId {
			t.Fatal("the issuer received an unexpected token exchange")
		}
		switch event.Kind {
		case computetest.FakeOauthCode:
			codes++
		case computetest.FakeOauthRefreshToken:
			refreshes++
			if event.Generation != refreshes {
				t.Fatal("the device did not present the issuer's next refresh generation")
			}
		}
	}
	if codes != 1 || refreshes != wantRefreshes || len(issuer.RepeatedPresentations()) != 0 {
		t.Fatalf("the issuer observed %d code and %d refresh presentations", codes, refreshes)
	}
}

// The keeper receives one fixture record kind while the broker's connection
// schema is pending. Only the encrypted refresh credential is stored here.
type userTool4SealedConnection struct {
	Scopes  []string                    `json:"scopes"`
	Refresh *sidecar.DeviceSealedSecret `json:"refresh"`
}

// Exposes the sealed value to the regular keeper's per-device sync.
func (self *userTool4SealedConnection) SealedSecrets() []*sidecar.DeviceSealedSecret {
	return []*sidecar.DeviceSealedSecret{self.Refresh}
}

// Serializes the metadata and ciphertext after a keeper or rotation update.
func (self *userTool4SealedConnection) Marshal() ([]byte, error) {
	return json.Marshal(self)
}

// Reads the fixture's small schema without returning a field value in errors.
func readUserTool4Connection(content []byte) (*userTool4SealedConnection, error) {
	record := &userTool4SealedConnection{}
	if err := json.Unmarshal(content, record); err != nil || record.Refresh == nil || !slices.Contains(record.Scopes, userTool4ReadScope) {
		return nil, errors.New("the fixture connection record did not decode")
	}
	return record, nil
}

// Reuses the Sidecar's actual EVS store and GKM-backed device sealer.
func newUserTool4Keeper(t testing.TB, core *sidecar.Sidecar) *sidecar.DeviceSealKeeper {
	t.Helper()
	keeper, err := core.NewDeviceSealFixtureKeeper(&sidecar.DeviceSealRecordKind{
		FileName: userTool4File,
		Parse: func(content []byte) (sidecar.DeviceSealRecord, error) {
			record, err := readUserTool4Connection(content)
			if err != nil {
				return nil, err
			}
			return record, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return keeper
}

// Uses a current verified EVS path version for updates to the sealed record.
func writeUserTool4Record(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, stored *userTool4SealedConnection,
	version uint64, privacy *sidecartest.PrivacyCapture) {
	t.Helper()
	data, err := stored.Marshal()
	if err != nil {
		t.Fatal("encode the fixture connection record")
	}
	privacy.Add(sidecartest.PrivacyClassObject, "fixture connection record before EVS encryption", data)
	if _, err := repo.WritePaths(ctx, &sidecar.EvsWritePathsArgs{Writes: []*sidecar.EvsPathWrite{
		{Path: userTool4File, IfVersion: &version, Content: bytes.NewReader(data)},
	}}); err != nil {
		t.Fatal("persist the sealed fixture connection in EVS")
	}
}

// Independently verifies the committed file through the caller's own EVS client.
func readUserTool4Record(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, privacy *sidecartest.PrivacyCapture) (*userTool4SealedConnection, uint64) {
	t.Helper()
	var content bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userTool4File, Fresh: true}, &content)
	if err != nil || info == nil || info.Version == 0 {
		t.Fatal("read the fixture connection's verified EVS version")
	}
	privacy.Add(sidecartest.PrivacyClassObject, "fixture connection record after EVS decryption", content.Bytes())
	record, err := readUserTool4Connection(content.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return record, info.Version
}

// Waits for the actual device's GKM ReaderKey before writing a refresh seal.
func sealUserTool4Refresh(ctx context.Context, t testing.TB, keeper *sidecar.DeviceSealKeeper, repoId sidecar.Id, record *userTool4SealedConnection, refresh string) {
	t.Helper()
	value := []byte(refresh)
	defer clear(value)
	userRecoveryWait(ctx, t, "a GKM ReaderKey to seal the fixture refresh credential", func() (bool, error) {
		err := record.Refresh.Seal(ctx, keeper.Sealer(), repoId, value)
		return err == nil, err
	})
}

// Reads the device's own seal before use. The caller clears the opened value.
func openUserTool4Refresh(ctx context.Context, t testing.TB, keeper *sidecar.DeviceSealKeeper, repoId sidecar.Id, record *userTool4SealedConnection, want string) []byte {
	t.Helper()
	value, _, err := record.Refresh.Open(ctx, keeper.Sealer(), repoId)
	if err != nil || string(value) != want {
		clear(value)
		t.Fatal("this device could not open its own copy of the current refresh credential")
	}
	return value
}

// Hands the credential read from EVS to the private issuer and prepares its
// replacement seal. The caller persists that seal before the next device acts.
func refreshUserTool4Fixture(ctx context.Context, t testing.TB, issuer *computetest.FakeOauthIssuer, session *sidecar.ServiceEgressSession,
	keeper *sidecar.DeviceSealKeeper, repo *sidecar.EvsRepo, record *userTool4SealedConnection, want string, privacy *sidecartest.PrivacyCapture) *userTool4Tokens {
	t.Helper()
	value := openUserTool4Refresh(ctx, t, keeper, repo.RepoId(), record, want)
	defer clear(value)
	result := &userTool4Tokens{}
	userTool4Post(ctx, t, session, issuer.TokenEndpoint(), url.Values{
		"client_id": {userTool4ClientId}, "refresh_token": {string(value)}, "grant_type": {computetest.FakeOauthGrantRefreshToken},
	}, result)
	result.protect(t, privacy)
	if result.Refresh == want || !slices.Equal(result.scopes(), record.Scopes) {
		t.Fatal("refresh did not rotate the credential while preserving the granted scopes")
	}
	sealUserTool4Refresh(ctx, t, keeper, repo.RepoId(), record, result.Refresh)
	return result
}

// The shipped gate and SDK sign and read a denial for a tainted service write.
// The fixture supplies the canonical action that the pending tool would file.
func denyUserTool4FixtureWrite(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, owner *sidecart3.T3Device,
	app *sdk.Sidecar, repoId sidecar.Id, issuer *computetest.FakeOauthIssuer, privacy *sidecartest.PrivacyCapture) {
	t.Helper()
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Core().ConfigFollower().Client().WaitFor(ctx, owner.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatal(err)
	}
	core := owner.Sidecar()
	writer, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.BindMemberReplica(owner.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
	reader, err := app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	gate, err := world.InstallApprovalGate(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := newUserSafeRun(ctx, t, runs)
	if err := runs.Taint(ctx, runId, sidecar.RunTaintUntrustedData); err != nil {
		t.Fatal(err)
	}
	const path = "/v1/notes"
	const body = `{"title":"Studio rehearsal notes"}`
	bodySha256 := sha256.Sum256([]byte(body))
	kind := sidecar.SidecarActionServiceWrite
	matcher, err := core.SecretMatcher()
	if err != nil {
		t.Fatal(err)
	}
	fields := sidecar.SafetyAutoFields(kind, &sidecar.SafetyAutoFacts{Text: body, Secrets: matcher, OwnDefinition: true}, nil)
	canonical, err := sidecar.NewCanonicalAction(&protocol.CanonicalAction{
		Kind: uint32(kind), Host: userTool4IssuerHost, BodySha256: bodySha256[:], Auto: fields,
		TaintReasons: []string{string(sidecar.RunTaintUntrustedData)},
		ServiceCall: &protocol.ServiceCallFields{
			Connection: repoId.Bytes(), Label: "Fixture notes", Service: sidecar.ServiceCustomId, Account: userTool4Account,
			Method: http.MethodPost, Path: path, ContentType: "application/json", Body: body, Class: userTool4WriteClass, Feature: userTool4Feature,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	action, err := sidecar.NewSidecarAction(canonical, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, &runId, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := len(issuer.Requests())
	if err := core.Authorize(ctx, action, nil); !errors.Is(err, sidecar.ErrSidecarActionInvalid) {
		t.Fatalf("the gate must refuse the unfinished action before the fixture attaches its effect: %T", err)
	}
	effect := &userTool4WriteWitness{}
	action.Effect = effect
	var pending *sidecar.ApprovalPendingError
	if err := core.Authorize(ctx, action, nil); !errors.As(err, &pending) || pending.ApprovalId == (sidecar.Id{}) {
		t.Fatalf("the tainted write must return a pending request, got %T (invalid action %t, missing lookup %t)",
			err, errors.Is(err, sidecar.ErrSidecarActionInvalid), errors.Is(err, sidecar.ErrApprovalNoLookup))
	}
	if action.Outcome != nil || effect.runCount != 0 || len(issuer.Requests()) != before {
		t.Fatal("the pending write acquired an outcome, ran its effect, or contacted the private issuer")
	}
	if err := writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := reader.Reader().Sync(ctx, vaultId); err != nil {
		t.Fatal(err)
	}
	approvals := app.GetApprovals()
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, pending.ApprovalId)
	if !strings.Contains(shown.Text, path) || !strings.Contains(shown.Text, userTool4Account) || shown.Channel != "device" {
		t.Fatal("the SDK did not show the tainted write's account and requested path")
	}
	privacy.Add(sidecartest.PrivacyClassLog, "SDK service approval", []byte(shown.Text))
	ledger, err := core.ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	state, err := ledger.State(pending.ApprovalId)
	if err != nil || state == nil {
		t.Fatal("the SDK request did not have a local signed approval record")
	}
	privacy.Add(sidecartest.PrivacyClassObject, "signed service approval request", state.Request)
	request, err := sidecar.ParseStoredApprovalRequest(state.Request)
	if err != nil || request.ApprovalId() != pending.ApprovalId || !request.Request.GetTainted() ||
		!bytes.Equal(request.Request.GetRequesterSidecarId(), core.Identity().SidecarId.Bytes()) ||
		!bytes.Equal(request.Request.GetRunId(), runId.Bytes()) || !bytes.Equal(request.Action.Bytes, canonical.Bytes) {
		t.Fatal("the pending record did not bind the exact requester, tainted run and action")
	}
	approveUserRecordAction(ctx, t, approvals, reader, writer, gate, pending.ApprovalId, sdk.SidecarDecisionDeny, app.Core().Identity().SidecarId, request)
	if err := core.Authorize(ctx, action, nil); !errors.Is(err, sidecar.ErrApprovalDenied) {
		t.Fatalf("the gate must return the SDK's signed denial, got %T", err)
	}
	if action.Outcome != nil || effect.runCount != 0 || len(issuer.Requests()) != before {
		t.Fatal("the denied write acquired an outcome, ran its effect, or contacted the private issuer")
	}
	settled, err := ledger.State(pending.ApprovalId)
	if err != nil || settled == nil || len(settled.Reserves) != 0 || len(settled.Outcomes) != 0 {
		t.Fatal("the denied service write acquired a durable use")
	}
}

// A denial-only connector effect with no transport. It records an unexpected
// invocation so the test can distinguish an executed effect from a refusal.
type userTool4WriteWitness struct {
	runCount int
}

func (self *userTool4WriteWitness) Run(context.Context, []byte) ([]byte, error) {
	self.runCount++
	return nil, sidecar.ErrSidecarEffectNotDone
}
