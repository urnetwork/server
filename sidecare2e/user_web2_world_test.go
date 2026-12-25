//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-2's world (INTEGRATION.md section 7): WEB-1's, with Dana's desktop app over her laptop's daemon, where she turns
// a site's one switch, the issuer's charge keys at the edge, and visitors with accounts and balances of their own.
//
// On hosted any account signs in at Dana's site. On her own store api holds no rules of hers, so the issuer signs in
// her own account alone and names no network in what it says (D-TLS-16): there Dana is her site's visitor herself.

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/tlsedgeservice"
)

// What a visitor's page sends of its own, which a service hears on a public route alone.
var userWeb2OwnHeaders = map[string]string{"Authorization": "Bearer the-pages-own", "Ur-Visitor": "the-pages-own"}

// Dana's sites and who comes to them.
type userWeb2World struct {
	*userWeb1World
	// Dana's desktop app, over her laptop's daemon
	desktop *sdk.Sidecar
	// the desktop app's own sign-in, which it keeps over a restart
	desktopApi *sdk.Api
	// what a site's switch opens it to: any account on hosted, Dana's own on her store
	audience string
	// the accounts' one name on hosted, "" on a store
	networkNames map[server.Id]string
}

// Runs journey in the world of the scheduled variant.
func runUserWeb2(t *testing.T, journey func(ctx context.Context, t testing.TB, world *userWeb2World)) {
	t.Helper()
	settings := defaultUserWeb1Settings()
	settings.VisitorsPay = true
	runUserWebWorld(t, newUserVariantRun(t, "WEB-2", userVariantHosted, userVariantStore), settings, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		world.closing.Plant(world.privacy.Capture, "what Dana's app says to a visitor it knows", mergeTlsSecret)
		self := &userWeb2World{userWeb1World: world, audience: sidecar.TlsPublishAudienceAccounts, networkNames: map[server.Id]string{}}
		if world.run.Variant != userVariantHosted {
			self.audience = sidecar.TlsPublishAudienceMembers
		}
		t.Setenv("XDG_RUNTIME_DIR", world.Laptop.profile.dir)
		self.openDesktop(ctx, t)
		journey(ctx, t, self)
	})
}

// Opens the desktop app over the laptop's daemon, with Dana signed in to her account in it, as the same app each time:
// one that only dials the daemon is nobody's, and ends no visitor's charge.
func (self *userWeb2World) openDesktop(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.desktopApi == nil {
		// the installed app looks for the daemon of the default instance
		link := filepath.Join(self.Laptop.profile.dir, "ur", sdk.DefaultSidecarSettings().Instance+".sock")
		if err := os.Symlink("s5.sock", link); err != nil {
			t.Fatal(err)
		}
		api := self.signedIn(t, self.owner(ctx, t))
		client, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: "Dana's laptop", DeviceSpec: "synthetic laptop"})
		if err != nil || client == nil || client.Error != nil || client.ByClientJwt == "" {
			t.Fatalf("sign Dana's desktop app in: %+v, %v", client, err)
		}
		api.SetByJwt(client.ByClientJwt)
		self.desktopApi = api
	}
	desktop := self.desktopApi.OpenDesktopSidecar(nil)
	if desktop == nil {
		t.Fatalf("Dana's desktop app does not open the laptop's daemon\n%s", self.Laptop.recentLogs())
	}
	userVariantCleanup(t, desktop.Close)
	if id := desktop.GetSidecarId(); id == nil || id.String() != self.Laptop.Binding.SidecarId.String() {
		t.Fatalf("Dana's desktop app opened %v, not the laptop", id)
	}
	// what it asks of ur.io itself goes by her account's own session
	desktop.ConnectedApps().SetApi(self.signedIn(t, self.owner(ctx, t)))
	self.desktop = desktop
}

// The api an app of its own holds for the person signed in with session.
func (self *userWeb2World) signedIn(t testing.TB, session string) *sdk.Api {
	t.Helper()
	table, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	client := sidecar.DefaultSidecarSettings()
	if err := table.ApplyServiceUrls(client); err != nil {
		t.Fatal(err)
	}
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), client.ApiUrl, client.PlatformUrl, strategy)
	userVariantCleanup(t, space.Close)
	api := space.GetApi()
	api.SetByJwt(session)
	return api
}

// A site of Dana's and the program behind it, which trusts the bearer its laptop's front signs and nothing else.
type userWeb2Site struct {
	*userWeb1Site
	service *mergeTlsService
	// what the program is told once by whoever set it up
	visitors *sidecar.TlsVisitorService
}

// Publishes host from the laptop, as Dana lets it on her phone.
func (self *userWeb2World) open(ctx context.Context, t testing.TB, host, audience string, flags ...string) *userWeb2Site {
	t.Helper()
	service := startMergeTlsService(t)
	address := strings.TrimPrefix(service.server.URL, "http://")
	return self.publishAt(ctx, t, service, address, host, audience, flags...)
}

// Publishes what listens at address as host from the laptop, and tells service whom it may trust for its visitors.
func (self *userWeb2World) publishAt(ctx context.Context, t testing.TB, service *mergeTlsService, address, host, audience string, flags ...string) *userWeb2Site {
	t.Helper()
	_, target, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	site := &userWeb2Site{userWeb1Site: self.publish(ctx, t, self.Laptop, host, target, audience, flags...), service: service}
	site.visitors = &sidecar.TlsVisitorService{
		Directory: filepath.Join(self.Laptop.profile.dir, "ur", "s5", "tls", self.NetworkId().String()), Name: "tls/443/" + host, LocalAddress: address, Origin: site.origin,
	}
	service.verifyWith(site.visitors)
	// the laptop's own look at the port
	service.take()
	return site
}

// What an action of the app's sign-in screen answers.
type userWeb2Answer struct {
	Ok           bool   `json:"ok"`
	Rules        string `json:"rules"`
	GrantNeeded  bool   `json:"grant_needed"`
	SignIn       string `json:"sign_in"`
	ChargesEnded bool   `json:"charges_ended"`
	ApprovalId   string `json:"approval_id"`
	Code         string `json:"code"`
	Message      string `json:"message"`
}

// The site as the desktop app lists it, once until takes it.
func (self *userWeb2World) shown(ctx context.Context, t testing.TB, host string, until func(endpoint *sidecar.TlsSignInEndpoint) bool) *sidecar.TlsSignInEndpoint {
	t.Helper()
	var shown *sidecar.TlsSignInEndpoint
	raw := ""
	if err := s5Wait(ctx, func() error {
		self.desktop.TlsSignIn().Refresh()
		var err error
		if raw, err = self.desktop.TlsSignIn().State(); err != nil {
			return err
		}
		state := &sidecar.TlsSignInState{}
		if err := json.Unmarshal([]byte(raw), state); err != nil {
			return err
		}
		index := slices.IndexFunc(state.Endpoints, func(endpoint *sidecar.TlsSignInEndpoint) bool { return endpoint.Host == host && endpoint.Port == 443 })
		if index < 0 || !until(state.Endpoints[index]) {
			return fmt.Errorf("the app shows %s otherwise", host)
		}
		shown = state.Endpoints[index]
		return nil
	}); err != nil {
		t.Fatalf("%v: %s\n%s", err, raw, self.Laptop.recentLogs())
	}
	return shown
}

// Runs an action of the sign-in screen, again while the screen still reads the names or the daemon its rules.
func (self *userWeb2World) act(ctx context.Context, t testing.TB, act func() (string, error)) *userWeb2Answer {
	t.Helper()
	var answer *userWeb2Answer
	if err := s5Wait(ctx, func() error {
		raw, err := act()
		answer = userReviewJson[userWeb2Answer](t, raw, err)
		if answer.Code == "stale" || answer.Code == "unavailable" {
			return fmt.Errorf("the app answers %s: %s", answer.Code, answer.Message)
		}
		return nil
	}); err != nil {
		t.Fatalf("%v\n%s", err, self.Laptop.recentLogs())
	}
	return answer
}

// Dana's one switch: who signs in at the site, and who pays for what they carry.
func (self *userWeb2World) setSignIn(ctx context.Context, t testing.TB, host, audience, visitorsPay string) *userWeb2Answer {
	t.Helper()
	return self.act(ctx, t, func() (string, error) {
		return self.desktop.TlsSignIn().SetSignIn("tls/443/"+host, audience, visitorsPay)
	})
}

// The site's whole route table, as the app's screen saves it.
func (self *userWeb2World) setRoutes(ctx context.Context, t testing.TB, host string, routes ...sidecar.TlsSignInRoute) *userWeb2Answer {
	t.Helper()
	encoded, err := json.Marshal(append([]sidecar.TlsSignInRoute{}, routes...))
	if err != nil {
		t.Fatal(err)
	}
	answer := self.act(ctx, t, func() (string, error) { return self.desktop.TlsSignIn().SetRoutes("tls/443/"+host, string(encoded)) })
	if !answer.Ok || answer.Rules != sidecar.TlsSignInRulesSaved {
		t.Fatalf("save %s's routes: %+v", host, answer)
	}
	return answer
}

// Asks for the switch, which waits for a yes, and answers the request it waits on.
func (self *userWeb2World) asks(ctx context.Context, t testing.TB, host, audience, visitorsPay string) string {
	t.Helper()
	// she changes a name the app lists
	self.shown(ctx, t, host, func(endpoint *sidecar.TlsSignInEndpoint) bool { return endpoint.Published })
	answer := self.setSignIn(ctx, t, host, audience, visitorsPay)
	if answer.Ok || answer.Code != "approval_pending" || answer.ApprovalId == "" {
		t.Fatalf("a change of who enters %s waits for nobody's yes: %+v", host, answer)
	}
	return answer.ApprovalId
}

// Dana reads the change on her phone, the publish it replaces among it, and approves it.
func (self *userWeb2World) allows(ctx context.Context, t testing.TB, host, audience string, reads ...string) {
	t.Helper()
	self.dana.approve(ctx, t, "phone", self.Phone.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "publish", Reads: append([]string{"host: " + host, userWeb1Audience(t, audience), "predecessor_grant_id: "}, reads...),
	})
}

// The same change asked again once Dana said yes to it: its answer once it waits no more.
func (self *userWeb2World) settles(ctx context.Context, t testing.TB, host, audience, visitorsPay string) *userWeb2Answer {
	t.Helper()
	var answer *userWeb2Answer
	if err := s5Wait(ctx, func() error {
		if answer = self.setSignIn(ctx, t, host, audience, visitorsPay); answer.Code == "approval_pending" {
			return errors.New("the laptop has not heard Dana's yes")
		}
		return nil
	}); err != nil {
		t.Fatalf("%v\n%s", err, self.Laptop.recentLogs())
	}
	if answer.Ok {
		self.closing.published(self.Laptop.Name)
	}
	return answer
}

// Changes the site's switch with Dana's yes, reads what her phone says of it beside who enters.
func (self *userWeb2World) changes(ctx context.Context, t testing.TB, host, audience, visitorsPay string, reads ...string) {
	t.Helper()
	self.asks(ctx, t, host, audience, visitorsPay)
	self.allows(ctx, t, host, audience, reads...)
	if answer := self.settles(ctx, t, host, audience, visitorsPay); !answer.Ok || answer.SignIn != "saved" {
		t.Fatalf("change who enters %s: %+v\n%s", host, answer, self.Laptop.recentLogs())
	}
}

// Somebody with a network of their own and data to spend. On a store it is Dana, whatever they are called.
func (self *userWeb2World) account(ctx context.Context, t testing.TB, name string) *mergeTlsVisitor {
	t.Helper()
	network := self.Network
	if self.run.Variant == userVariantHosted {
		added, err := self.World.AddNetwork(ctx, name, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		network = added.T3Network
		self.closing.visitors = append(self.closing.visitors, added)
		self.networkNames[network.NetworkId] = userWeb2NetworkName(ctx, network.NetworkId)
	}
	return self.issuing.account(ctx, t, name, network.OwnerUserId, network.NetworkId)
}

// The name ur.io keeps of a network.
func userWeb2NetworkName(ctx context.Context, networkId server.Id) string {
	name := ""
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT network_name FROM network WHERE network_id = $1`, networkId).Scan(&name))
	})
	return name
}

// Somebody at an address, with a browser of their own, and an account where they have one.
type userWeb2Visitor struct {
	*userWeb1Browser
	world   *userWeb2World
	account *mergeTlsVisitor
}

// A visitor's browser, with the account they sign in by.
func (self *userWeb2World) visitor(t testing.TB, name string, account *mergeTlsVisitor, address string) *userWeb2Visitor {
	t.Helper()
	return &userWeb2Visitor{userWeb1Browser: self.browserAt(t, name, netip.MustParseAddr(address)), world: self, account: account}
}

// Posts login's request to the issuer as its page does for the signed-in person, from their address as the lb in front
// of api writes it, and reads the answer into result: the status, and the error a refusal names.
func (self *userWeb2Visitor) ask(ctx context.Context, t testing.TB, path string, login *url.URL, accept *bool, result any) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.world.settings.VisitTimeout)
	defer cancel()
	body, err := json.Marshal(mergeTlsConsentRequest(login.Query(), accept))
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, self.world.issuer.ResolveReference(&url.URL{Path: path}).String(), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+self.account.credential)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-UR-Forwarded-For", self.source.String())
	response, err := self.client.Do(request)
	if err != nil {
		t.Fatalf("%s asks the issuer's %s: %v", self.name, path, err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	refusal := struct {
		Error string `json:"error"`
	}{}
	if response.StatusCode != http.StatusOK {
		result = &refusal
	}
	if result != nil {
		if err := json.Unmarshal(answer, result); err != nil {
			t.Fatalf("the issuer's %s answered %d with no json: %v", path, response.StatusCode, err)
		}
	}
	return response.StatusCode, refusal.Error
}

// What the issuer's page shows the person before they enter the site.
func (self *userWeb2Visitor) reads(ctx context.Context, t testing.TB, login *url.URL) *oauth.ConsentResult {
	t.Helper()
	shown := &oauth.ConsentResult{}
	if status, refusal := self.ask(ctx, t, "/oauth/consent", login, nil, shown); status != http.StatusOK {
		t.Fatalf("the issuer refuses %s: %d %s", self.name, status, refusal)
	}
	if shown.ClientUri != login.Query().Get("client_id") {
		t.Fatalf("the issuer's page names %s", shown.ClientUri)
	}
	return shown
}

// Agrees on the issuer's page, accept their choice of who pays where the page asks it, and comes back to the site
// with a session of its own.
func (self *userWeb2Visitor) agrees(ctx context.Context, t testing.TB, login *url.URL, path string, accept *bool) {
	t.Helper()
	choice := &oauth.AuthorizeResult{}
	if status, refusal := self.ask(ctx, t, "/oauth/authorize", login, accept, choice); status != http.StatusOK {
		t.Fatalf("the issuer refuses %s's yes: %d %s", self.name, status, refusal)
	}
	if !strings.HasPrefix(choice.RedirectUri, login.Query().Get("client_id")+oauth.EdgeCallbackPath+"?") {
		t.Fatalf("the issuer sends %s elsewhere than to the site", self.name)
	}
	answer, err := self.send(ctx, http.MethodGet, choice.RedirectUri, userWeb1Returned, nil)
	if err != nil {
		t.Fatalf("%s comes back to the site: %v", self.name, err)
	}
	if answer.Status != http.StatusFound || answer.Location != path || !slices.ContainsFunc(answer.Cookies, func(cookie *http.Cookie) bool {
		return cookie.Name == "__Host-ur-session" && cookie.Value != "" && cookie.Secure && cookie.HttpOnly && cookie.Path == "/" && cookie.Domain == ""
	}) {
		t.Fatalf("%s came back to status %d at %q with no session\n%s", self.name, answer.Status, answer.Location, self.world.Laptop.recentLogs())
	}
}

// Opens path, signs in and accepts the charge where the site asks one: the grant they gave.
func (self *userWeb2Visitor) enters(ctx context.Context, t testing.TB, site *userWeb2Site, path string) *sidecar.TlsChargeGrantClaims {
	t.Helper()
	login := self.sentToSignIn(ctx, t, site.userWeb1Site, path)
	accept := (*bool)(nil)
	if self.reads(ctx, t, login).VisitorPays != "" {
		yes := true
		accept = &yes
	}
	self.agrees(ctx, t, login, path, accept)
	if accept == nil {
		return nil
	}
	return mergeTlsGrant(t, self.world.issuing.issued.last(t).ChargeGrant)
}

// One connection of a visitor's to a site, kept open as the browser keeps an open page's.
type userWeb2Page struct {
	visitor *userWeb2Visitor
	site    *userWeb2Site
	conn    *userWeb1Conn
	tls     *tls.Conn
	reader  *bufio.Reader
	// what both ways had carried once the handshake was over, and once the first answer was read
	handshakeByteCount, firstByteCount int64
}

// What the connection carried so far, both ways.
func (self *userWeb2Page) byteCount() int64 {
	up, down := self.conn.wire.both()
	return int64(len(up) + len(down))
}

// Opens the site over a connection that stays the page's own.
func (self *userWeb2Visitor) page(ctx context.Context, t testing.TB, site *userWeb2Site) *userWeb2Page {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.world.settings.VisitTimeout)
	defer cancel()
	client, conn, err := self.handshake(ctx, site.serverName, site.port, &tls.Config{NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Fatalf("%s's connection to %s: %v", self.name, site.host, err)
	}
	t.Cleanup(func() { conn.Close() })
	page := &userWeb2Page{visitor: self, site: site, conn: conn, tls: client, reader: bufio.NewReader(client)}
	page.handshakeByteCount = page.byteCount()
	return page
}

// One request on the page's connection with the browser's cookies, as its last where last.
func (self *userWeb2Page) send(ctx context.Context, path string, headers map[string]string, last bool) (*userWeb1Answer, error) {
	timeout := self.visitor.world.settings.VisitTimeout
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := self.conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, self.site.origin+path, nil)
	if err != nil {
		return nil, err
	}
	for _, set := range []map[string]string{userWeb1Typed, headers} {
		for name, value := range set {
			request.Header.Set(name, value)
		}
	}
	for _, cookie := range self.visitor.client.Jar.Cookies(request.URL) {
		request.AddCookie(cookie)
	}
	request.Close = last
	if err := request.Write(self.tls); err != nil {
		return nil, err
	}
	response, err := http.ReadResponse(self.reader, request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	answer := &userWeb1Answer{Status: response.StatusCode, Header: response.Header, Cookies: response.Cookies(), Location: response.Header.Get("Location")}
	if answer.Body, err = io.ReadAll(response.Body); err != nil {
		return nil, err
	}
	self.visitor.client.Jar.SetCookies(request.URL, answer.Cookies)
	if self.firstByteCount == 0 {
		self.firstByteCount = self.byteCount()
	}
	return answer, nil
}

// The program behind the site answers path to the person it was told of, whom charge pays for: the request it got.
func (self *userWeb2Page) reads(ctx context.Context, t testing.TB, path, route, charge string, last bool) *mergeTlsRequest {
	t.Helper()
	answer, err := self.send(ctx, path, userWeb2OwnHeaders, last)
	if err != nil {
		t.Fatalf("%s asks for %s: %v\n%s", self.visitor.name, path, err, self.visitor.world.Laptop.recentLogs())
	}
	if answer.Status != http.StatusOK || string(answer.Body) != mergeTlsSecret {
		t.Fatalf("%s asks for %s at %s: status %d to %q\n%s", self.visitor.name, path, self.site.host, answer.Status, answer.Location, self.visitor.world.Laptop.recentLogs())
	}
	const view = "what Dana's app says"
	self.visitor.world.closing.Screens().Showed(self.visitor.name, view, string(answer.Body))
	self.visitor.world.closing.Screens().Says(self.visitor.name, view, mergeTlsSecret)
	request := self.site.service.only(t, "for "+self.visitor.name)
	self.site.knows(t, request, self.visitor, route, charge)
	return request
}

// The person leaves: the last request was sent as such, and each side's end is read, so nothing is on the way.
func (self *userWeb2Page) leaves(t testing.TB) {
	t.Helper()
	// from now on, however long ago the page was asked for
	if err := self.conn.SetDeadline(time.Now().Add(self.visitor.world.settings.VisitTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, self.reader); err != nil {
		t.Fatalf("%s did not end %s's page: %v", self.site.host, self.visitor.name, err)
	}
	if _, err := io.Copy(io.Discard, self.conn); err != nil {
		t.Fatalf("the edge did not end %s's connection: %v", self.visitor.name, err)
	}
	self.conn.Close()
}

// The program got the request over plain HTTP with one bearer, its own front's, exact in every claim, and nothing the
// visitor's page wrote in its place.
func (self *userWeb2Site) knows(t testing.TB, request *mergeTlsRequest, visitor *userWeb2Visitor, route, charge string) {
	t.Helper()
	token := request.visitor
	if token == nil {
		t.Fatalf("%s got %s with no token it trusts", self.host, request.uri)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.Split(request.bearer, ".")[0])
	header := struct {
		Alg string `json:"alg"`
	}{}
	if err := errors.Join(err, json.Unmarshal(raw, &header)); err != nil || header.Alg != "HS256" {
		t.Errorf("the token at %s is signed by %q: %v", self.host, header.Alg, err)
	}
	account := visitor.account
	if token.Issuer != self.origin || token.Audience != self.origin || token.Subject != account.userId.String() || token.NetworkId != account.networkId.String() ||
		token.NetworkName != visitor.world.networkNames[account.networkId] || token.ClientId != "" || token.Route != route || token.Charge != charge || token.JwtId == "" {
		t.Errorf("%s was told of %s on %s: %+v", self.host, visitor.name, request.uri, token)
	}
	if token.ExpireAt <= token.IssuedAt || int64(5*time.Minute/time.Second) < token.ExpireAt-token.IssuedAt {
		t.Errorf("the token at %s lives %d seconds", self.host, token.ExpireAt-token.IssuedAt)
	}
	if len(request.header.Values("Authorization")) != 1 || request.header.Get("Ur-Visitor") != "" || request.header.Get("X-Forwarded-Proto") != "https" {
		t.Errorf("%s got a signed-in visitor's own headers: %v", self.host, request.header)
	}
	for _, cookie := range (&http.Request{Header: request.header}).Cookies() {
		if strings.HasPrefix(strings.ToLower(cookie.Name), "__host-ur-") {
			t.Errorf("%s got the front's cookie %s", self.host, cookie.Name)
		}
	}
}

// The edge's record of a connection to the site once it ended, by all it carried.
func (self *userWeb2Page) record(ctx context.Context, t testing.TB) *tlsedgeservice.TlsConnectionRecord {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	want := self.byteCount()
	var found *tlsedgeservice.TlsConnectionRecord
	if err := s5Wait(waitCtx, func() error {
		counts := []int64{}
		for _, record := range self.visitor.world.records(waitCtx) {
			if record.Host == self.site.host && record.ByteCount == want {
				found = record
				return nil
			}
			counts = append(counts, record.ByteCount)
		}
		return fmt.Errorf("the edge recorded connections of %d bytes, none of %d", counts, want)
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

// The visitor's network paid for the connection from the first request that came with their session until it ended.
func (self *userWeb2Page) paid(ctx context.Context, t testing.TB, grantId sidecar.Id) *tlsedgeservice.TlsConnectionRecord {
	t.Helper()
	record := self.record(ctx, t)
	if record.GrantId != grantId || record.PayerNetworkId != sidecar.Id(self.visitor.account.networkId) ||
		record.BoundByteCount < record.ByteCount-self.firstByteCount || record.ByteCount-self.handshakeByteCount <= record.BoundByteCount {
		t.Fatalf("%s's page carried %d bytes, %d in its handshake and %d until its first answer, and %s paid for %d under %s",
			self.visitor.name, record.ByteCount, self.handshakeByteCount, self.firstByteCount, record.PayerNetworkId, record.BoundByteCount, record.GrantId)
	}
	return record
}

// Every connection to Dana's sites the edge has recorded.
func (self *userWeb2World) records(ctx context.Context) []*tlsedgeservice.TlsConnectionRecord {
	return model.Testing_ReadTlsConnectionRecords(ctx, self.NetworkId(), time.Now().Add(-time.Hour))
}

// Every connection has ended: each network's tls meter holds what its own people were to pay, and nobody else pays.
func (self *userWeb2World) settle(ctx context.Context, t testing.TB, payers ...*mergeTlsVisitor) {
	t.Helper()
	if err := self.World.Restart(WorldBlockTlsedge); err != nil {
		t.Fatal(err)
	}
	carriedByteCount := int64(0)
	for _, wire := range self.edge.all() {
		up, down := wire.both()
		carriedByteCount += int64(len(up) + len(down))
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s5Wait(waitCtx, func() error {
		paid := map[server.Id]int64{}
		recordedByteCount := int64(0)
		for _, record := range self.records(waitCtx) {
			recordedByteCount += record.ByteCount
			paid[server.Id(self.NetworkId())] += record.ByteCount - record.BoundByteCount
			if record.BoundByteCount != 0 {
				paid[server.Id(record.PayerNetworkId)] += record.BoundByteCount
			}
		}
		if recordedByteCount != carriedByteCount {
			return fmt.Errorf("the edge carried %d bytes and recorded %d", carriedByteCount, recordedByteCount)
		}
		ledgers, err := self.World.ReadLedgers(waitCtx, time.Time{})
		if err != nil {
			return err
		}
		metered := int64(0)
		for _, networkId := range append([]server.Id{server.Id(self.NetworkId())}, userWeb2Payers(payers, server.Id(self.NetworkId()))...) {
			count := ledgers.Meters.ByteCount(networkId, sidecar.QuotaMeterTls)
			if count != paid[networkId] {
				return fmt.Errorf("network %s is to pay for %d bytes and pays for %d: %s", networkId, paid[networkId], count, ledgers.Meters.Describe(networkId))
			}
			metered += count
		}
		if metered != carriedByteCount {
			return fmt.Errorf("the edge carried %d bytes, and Dana and her visitors pay for %d", carriedByteCount, metered)
		}
		self.closing.paid = paid
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The visitors' networks, each once and without except.
func userWeb2Payers(visitors []*mergeTlsVisitor, except server.Id) []server.Id {
	networkIds := []server.Id{}
	for _, visitor := range visitors {
		if visitor.networkId != except && !slices.Contains(networkIds, visitor.networkId) {
			networkIds = append(networkIds, visitor.networkId)
		}
	}
	return networkIds
}

// Account › Connected apps in the person's own app, read again until done takes the site. On a store it is Dana's
// phone, else an app of the visitor's.
type userWeb2Account struct {
	apps *sdk.SidecarConnectedApps
}

// The visitor's account in an app, on a phone of its own where the variant is hosted.
func (self *userWeb2World) openAccount(ctx context.Context, t testing.TB, visitor *mergeTlsVisitor) *userWeb2Account {
	t.Helper()
	phone := self.Phone
	if self.run.Variant == userVariantHosted {
		phone = openUserSdkPhone(ctx, t, self.Space, visitor.networkId, visitor.userId, sdk.SidecarComponentEvs)
		userVariantCleanup(t, func() { phone.close(t) })
	}
	apps := phone.app.ConnectedApps()
	apps.SetApi(self.signedIn(t, visitor.credential))
	return &userWeb2Account{apps: apps}
}

// Waits until the visitor's app shows the site at origin as done asks, and answers it.
func (self *userWeb2Account) site(ctx context.Context, t testing.TB, origin, when string, done func(site *merge12Site) bool) *merge12Site {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw := ""
	var site *merge12Site
	if err := s5Wait(waitCtx, func() error {
		self.apps.Refresh()
		var err error
		if raw, err = self.apps.State(); err != nil {
			return err
		}
		state := &merge12Apps{}
		if err := json.Unmarshal([]byte(raw), state); err != nil {
			return err
		}
		if site = state.site(origin); !state.SignedIn || len(state.Unavailable) != 0 || site == nil || !done(site) {
			return errors.New("the app shows the site otherwise")
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: %v: %s", when, err, raw)
	}
	return site
}

// A browser that shares another's cookies at another address, as a laptop that moved to another network.
func (self *userWeb2Visitor) movesTo(t testing.TB, address string) *userWeb2Visitor {
	t.Helper()
	moved := self.world.visitor(t, self.name, self.account, address)
	moved.client.Jar = self.client.Jar
	return moved
}
