//go:build sidecar_testhooks

// A shared program's page against the real issuer (DESIGN-COMPUTE §29.11 and §29.12): the visitor's browser goes to the
// member's own front, from there to this issuer with the query the front wrote, and back with this issuer's code, which
// the front redeems at TokenHandler for the token it then checks. Neither side is given a session or a token the other
// did not make, which is how both sides' own tests could pass while no one could sign in.
package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The front's config as the page's own policy asks it: the network's members.
type testProgramShareConfig struct {
	stateLock sync.Mutex
	members   map[sidecar.Id]bool
}

func (self *testProgramShareConfig) set(memberId server.Id, active bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.members[sidecar.Id(memberId)] = active
}

func (self *testProgramShareConfig) MemberActive(memberId sidecar.Id, now time.Time) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.members[memberId]
}

func (self *testProgramShareConfig) PublishGrant(name string, host string, now time.Time) *sidecar.TlsPublishGrant {
	return nil
}

func (self *testProgramShareConfig) PublishGrantOf(signerId sidecar.Id, grantId []byte, name string, host string, now time.Time) *sidecar.TlsPublishGrant {
	return nil
}

func (self *testProgramShareConfig) IdentityKey(sidecarId sidecar.Id) []byte { return nil }

func (self *testProgramShareConfig) DeviceConsented(sidecarId sidecar.Id, memberId sidecar.Id, now time.Time) bool {
	return false
}

// The keychain namespace the front seals sessions under, in memory.
type testProgramShareSecrets struct {
	stateLock sync.Mutex
	values    map[string][]byte
}

func (self *testProgramShareSecrets) Get(name string) ([]byte, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	value, ok := self.values[name]
	if !ok {
		return nil, sidecar.ErrSidecarStoreAbsent
	}
	return slices.Clone(value), nil
}

func (self *testProgramShareSecrets) Put(name string, value []byte) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.values[name] = slices.Clone(value)
	return nil
}

func (self *testProgramShareSecrets) Delete(name string) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.values, name)
	return nil
}

func (self *testProgramShareSecrets) List(prefix string) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	names := []string{}
	for name := range self.values {
		if strings.HasPrefix(name, prefix) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// The issuer as the front reaches it over https: this package's own handlers.
type testProgramShareIssuer struct{}

func (self testProgramShareIssuer) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	served := request.Clone(request.Context())
	served.RequestURI, served.RemoteAddr = request.URL.RequestURI(), "198.51.100.9:443"
	switch request.URL.Path {
	case "/.well-known/ur/id-jwks.json":
		EdgeJwksHandler(recorder, served)
	case "/oauth/token":
		TokenHandler(recorder, served)
	default:
		recorder.WriteHeader(http.StatusNotFound)
	}
	return recorder.Result(), nil
}

// A certificate for serverName, on a key of its own.
func testProgramShareCertificate(t testing.TB, serverName string, now time.Time) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: serverName}, DNSNames: []string{serverName},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// One member's share host at the network's origin, and the setting both sides read.
type testProgramShareSite struct {
	t         testing.TB
	source    *testEdgeLoginSource
	networkId server.Id
	host      string
	origin    string
	config    *testProgramShareConfig
	pages     *sidecar.ProgramShareTestHost
	evidence  *sidecar.ProgramShareEvidence
}

func newTestProgramShareSite(t testing.TB, networkId server.Id) *testProgramShareSite {
	t.Helper()
	source := installTestEdgeLoginSource(t)
	member := sidecar.NewId()
	host, err := sidecar.ProgramCommunityShareHost(member, sidecar.StorageStoreRef{Mode: sidecar.StorageModeHosted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	serverName := host + ".net1.root.example"
	site := &testProgramShareSite{
		t: t, source: source, networkId: networkId, host: host, origin: source.add(serverName, networkId, host, false),
		config: &testProgramShareConfig{members: map[sidecar.Id]bool{}}, evidence: &sidecar.ProgramShareEvidence{Member: member},
	}
	certificate := testProgramShareCertificate(t, serverName, time.Now())
	site.pages, err = sidecar.NewProgramShareTestHost(t.Context(), &sidecar.ProgramShareTestHostArgs{
		Front: &sidecar.TlsFrontArgs{
			NetworkId: sidecar.Id(networkId), SidecarId: sidecar.NewId(), Secrets: &testProgramShareSecrets{values: map[string][]byte{}},
			Certificate: func(string) (*tls.Certificate, error) { return certificate, nil },
			IssuerUrl:   Issuer(), IssuerClient: &http.Client{Transport: testProgramShareIssuer{}}, Clock: sidecar.RealClock{},
			Limits: func(ctx context.Context) (*sidecar.QuotaLimits, error) {
				return &sidecar.QuotaLimits{Tier: "team"}, nil
			},
		},
		Config: site.config, Host: host, ServerName: serverName, NetworkName: "example-network",
		Program: &sidecar.Program{
			Id: sidecar.NewId(), Kind: sidecar.ProgramKindPrompt, Name: "Example", Entry: "entry", Trusted: true,
			Agents: []sidecar.ProgramAgent{{Spec: sidecar.HarnessAgentSpec{
				Name: "entry", Model: "example-model", Profile: sidecar.HarnessProfileLocal, Instructions: "Review an example.\n",
			}, Role: "Reviewer"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(site.pages.Close)
	return site
}

// The network's programs.share, as the member's device and the issuer's projection both read it.
func (self *testProgramShareSite) set(mode protocol.ProgramsShareMode) {
	self.t.Helper()
	self.evidence.Mode = mode
	self.source.setEndpoint(self.networkId, self.host, 443, programShareAudience(self.evidence, self.host))
	self.pages.SetMode(mode)
	self.pages.Pass(self.t.Context())
}

// A visitor's browser, with cookies of its own, that follows no redirect.
func (self *testProgramShareSite) browser() *http.Client {
	self.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		self.t.Fatal(err)
	}
	transport := &http.Transport{DialTLSContext: func(ctx context.Context, network string, address string) (net.Conn, error) {
		conn, err := self.pages.Dial(ctx)
		if err != nil {
			return nil, err
		}
		serverName, _, _ := net.SplitHostPort(address)
		client := tls.Client(conn, &tls.Config{ServerName: serverName, InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}})
		if err := client.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		return client, nil
	}}
	self.t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Jar: jar, CheckRedirect: func(request *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// Opens address as a browser's navigation does.
func (self *testProgramShareSite) open(browser *http.Client, address string, from string) (*http.Response, string) {
	self.t.Helper()
	request, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		self.t.Fatal(err)
	}
	request.Header.Set("Sec-Fetch-Site", from)
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Sec-Fetch-Dest", "document")
	response, err := browser.Do(request)
	if err != nil {
		self.t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		self.t.Fatal(err)
	}
	return response, string(body)
}

// What opening a share's file came to for a visitor who signs in when asked: the page's file ("file"), the issuer's or
// the page's refusal of the sign-in ("refused by the issuer", "refused by the page"), or no such page ("not found").
func (self *testProgramShareSite) visit(browser *http.Client, share string, user *AuthorizingUser) string {
	self.t.Helper()
	address := self.origin + "/" + share + "/program.agentx"
	response, body := self.open(browser, address, "none")
	if response.StatusCode == http.StatusFound {
		location, err := url.Parse(response.Header.Get("Location"))
		if err != nil || !strings.HasPrefix(location.String(), Issuer()+"/oauth/authorize?") {
			self.t.Fatalf("sent to %q, %v", response.Header.Get("Location"), err)
		}
		// what ur.io's page posts for the query it was opened with
		query := location.Query()
		consent := &ConsentRequest{
			ClientId: query.Get("client_id"), RedirectUri: query.Get("redirect_uri"), ResponseType: query.Get("response_type"),
			Scope: query.Get("scope"), State: query.Get("state"), CodeChallenge: query.Get("code_challenge"),
			CodeChallengeMethod: query.Get("code_challenge_method"), Nonce: query.Get("nonce"), UrAudience: query.Get("ur_audience"),
		}
		code, err := Authorize(self.t.Context(), consent.authorizationRequest(), user)
		if err != nil {
			return "refused by the issuer"
		}
		back, err := authorizationRedirect(consent.RedirectUri, code, consent.State)
		if err != nil {
			self.t.Fatal(err)
		}
		if response, _ = self.open(browser, back, "cross-site"); response.StatusCode == http.StatusForbidden {
			return "refused by the page"
		}
		if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "/"+share+"/program.agentx" {
			self.t.Fatalf("the callback: %d to %q", response.StatusCode, response.Header.Get("Location"))
		}
		response, body = self.open(browser, address, "none")
	}
	switch {
	case response.StatusCode == http.StatusOK && body != "" && response.Header.Get("Content-Type") == "application/vnd.urnetwork.agentx":
		return "file"
	case response.StatusCode == http.StatusNotFound:
		return "not found"
	}
	self.t.Fatalf("/%s: %d %q", share, response.StatusCode, body)
	return ""
}

// Who opens a shared program's file, from the browser to the page through this issuer, under each of the network's
// settings: a member, a Team's member, another account, a guest and a member who was removed, at a share for any
// URnetwork account and at one for the network's members.
func TestProgramSharePageSignsInThroughTheIssuer(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg6Linked() {
			t.Skip("Teams are not in this build")
		}
		ctx := t.Context()
		installTestSignerKeys(t)
		networkId, _ := testEdgeNetwork(t, ctx)
		_, person := testEdgeNetwork(t, ctx)
		_, leaver := testEdgeNetwork(t, ctx)
		_, visitor := testEdgeNetwork(t, ctx)
		guest := *visitor
		guest.GuestMode = true
		memberIds := map[server.Id]server.Id{}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
			for _, user := range []*AuthorizingUser{person, leaver} {
				member, err := model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{NetworkId: networkId, UserId: user.UserId, Role: model.NetworkMemberRoleMember})
				server.Raise(err)
				memberIds[user.UserId] = member.MemberId
			}
		})
		site := newTestProgramShareSite(t, networkId)
		site.config.set(memberIds[person.UserId], true)
		site.config.set(memberIds[leaver.UserId], true)
		wide, members := site.pages.Share(sidecar.ProgramShareAudienceAnyone), site.pages.Share(sidecar.ProgramShareAudienceTeam)
		anyone, team, off := protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_ANYONE, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_TEAM, protocol.ProgramsShareMode_PROGRAMS_SHARE_MODE_OFF

		require := func(label string, share string, user *AuthorizingUser, want string) {
			t.Helper()
			if got := site.visit(site.browser(), share, user); got != want {
				t.Errorf("%s: %s, want %s", label, got, want)
			}
		}
		const refused = "refused by the issuer"
		site.set(anyone)
		require("anyone, the wide share, a member", wide, person, "file")
		require("anyone, the wide share, another account", wide, visitor, "file")
		require("anyone, the wide share, a guest", wide, &guest, refused)
		require("anyone, the members' share, a member", members, person, "file")
		require("anyone, the members' share, another account", members, visitor, refused)
		require("anyone, the members' share, a guest", members, &guest, refused)

		// one browser at both: a member's one session opens the wide share too, an account's session never the members'
		both := site.browser()
		if first, second := site.visit(both, members, person), site.visit(both, wide, nil); first != "file" || second != "file" {
			t.Errorf("a member's session at both: %s, %s", first, second)
		}
		account := site.browser()
		if first, second := site.visit(account, wide, visitor), site.visit(account, members, visitor); first != "file" || second != refused {
			t.Errorf("another account's session at both: %s, %s", first, second)
		}

		// removed while signed in: the session opens nothing at the next request, and signing in again finds no member
		leaving := site.browser()
		if got := site.visit(leaving, members, leaver); got != "file" {
			t.Errorf("before the removal: %s", got)
		}
		site.config.set(memberIds[leaver.UserId], false)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE member_id = $1`, memberIds[leaver.UserId]))
		})
		if got := site.visit(leaving, members, leaver); got != refused {
			t.Errorf("a removed member's session at the members' share: %s", got)
		}
		require("anyone, the members' share, a removed member", members, leaver, refused)
		// with an account of their own they are any other account
		require("anyone, the wide share, a removed member", wide, leaver, "file")

		// team: both shares are the members' alone, an account signed in before among those kept out
		site.set(team)
		for label, share := range map[string]string{"the wide share": wide, "the members' share": members} {
			require("team, "+label+", a member", share, person, "file")
			require("team, "+label+", another account", share, visitor, refused)
			require("team, "+label+", a guest", share, &guest, refused)
			require("team, "+label+", a removed member", share, leaver, refused)
		}
		if got := site.visit(account, wide, visitor); got != refused {
			t.Errorf("team, an account signed in before: %s", got)
		}

		// off: the host serves nothing, and the issuer signs no one in to it
		site.set(off)
		if _, err := site.pages.Dial(ctx); err == nil {
			t.Error("off, the host still takes connections")
		}
		if _, err := Authorize(ctx, testEdgeRequestAsking(t, site.origin, "nonce", "accounts"), person); err == nil {
			t.Error("off, the issuer signed a member in")
		}

		// anyone again: the wide share works again, until it is narrowed for good
		site.set(anyone)
		require("anyone again, the wide share, another account", wide, visitor, "file")
		reading := site.browser()
		if got := site.visit(reading, wide, visitor); got != "file" {
			t.Errorf("before the narrowing: %s", got)
		}
		site.pages.Rewrite(wide, sidecar.ProgramShareAudienceTeam)
		if got := site.visit(reading, wide, visitor); got != "not found" {
			t.Errorf("the request after the narrowing: %s", got)
		}
		site.pages.Pass(ctx)
		site.pages.Rewrite(wide, sidecar.ProgramShareAudienceAnyone)
		site.pages.Pass(ctx)
		require("narrowed, then written wide with no approval, another account", wide, visitor, refused)
		require("narrowed, a member", wide, person, "file")
	})
}
