//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-2: Dana opens the app she made to anyone signed in with URnetwork by one switch, and her visitors pay for their
// own data (owner decisions 811 to 813, 816). user_web2_world_test.go has the world, user_web_visitor_test.go the case
// of a member who leaves Dana's Team.
//
// An invite list is a whole endpoint's (§13.7), so "/admin invited" is the site opened to the invited alone with
// /admin required, / optional and /health public: TestE2eUserWeb2LiveChange turns the open site into that one.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
)

// The host of Dana's app.
const userWeb2Host = "app"

// Dana's route table: who each page is for.
var userWeb2Routes = []sidecar.TlsSignInRoute{{Prefix: "/", Mode: "optional"}, {Prefix: "/admin", Mode: "required"}, {Prefix: "/health", Mode: "public"}}

// See the file's comment.
func TestE2eUserWeb2(t *testing.T) {
	runUserWeb2(t, func(ctx context.Context, t testing.TB, world *userWeb2World) {
		site := world.open(ctx, t, userWeb2Host, sidecar.TlsPublishAudienceMembers)
		vic := world.account(ctx, t, "vic")
		stranger := world.visitor(t, "a stranger", nil, "203.0.113.101")
		world.turnsSwitch(ctx, t, site, stranger)
		world.checkStranger(ctx, t, site, stranger)

		// Vic opens the link, reads who asks him to pay for what, and says yes
		browser := world.visitor(t, "vic", vic, "203.0.113.102")
		login := browser.sentToSignIn(ctx, t, site.userWeb1Site, "/admin")
		if shown := browser.reads(ctx, t, login); !shown.ConsentRequired || shown.VisitorPays != "required" || shown.EdgeAudience != world.audience {
			t.Fatalf("the issuer's page shows Vic %+v", shown)
		}
		yes := true
		browser.agrees(ctx, t, login, "/admin", &yes)
		site.service.requireNone(t, "before Vic's sign-in ended")
		tokens := world.issuing.issued.last(t)
		world.checkIdToken(ctx, t, site, browser, login, tokens)
		grant := mergeTlsGrant(t, tokens.ChargeGrant)
		if grant.VisitorPays != "required" || grant.NetworkId != sidecar.Id(vic.networkId) || grant.Prefix != "203.0.113.102/32" || grant.Host != site.serverName {
			t.Fatalf("Vic agreed to pay for %+v", grant)
		}

		// he uses the app on one connection
		page := browser.page(ctx, t, site)
		admin := page.reads(ctx, t, "/admin", "required", "visitor", false)
		page.reads(ctx, t, "/", "optional", "visitor", false)
		if answer, err := page.send(ctx, "/health", userWeb2OwnHeaders, false); err != nil || answer.Status != http.StatusOK {
			t.Fatalf("Vic asks for /health: %v, %+v", err, answer)
		}
		site.passesOwn(t, "Vic's page on the public route")
		world.checkTokens(ctx, t, site, admin)
		world.checkUndelivered(ctx, t, site, browser, stranger)
		if world.run.Chaos {
			// the edge goes with the page, and Vic is still signed in
			if err := world.World.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			if _, err := page.send(ctx, "/admin", nil, false); err == nil {
				t.Fatal("Vic's page outlived the edge that carried it")
			}
			world.run.AddFaults(1)
			if err := s5Wait(ctx, func() error {
				answer, err := browser.send(ctx, http.MethodGet, site.origin+"/health", nil, nil)
				if err == nil && answer.Status != http.StatusOK {
					err = errors.New("the site is not back")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			site.service.take()
			page = browser.page(ctx, t, site)
			page.reads(ctx, t, "/admin", "required", "visitor", false)
		}
		page.reads(ctx, t, "/admin", "required", "visitor", true)
		page.leaves(t)
		page.paid(ctx, t, grant.GrantId)

		payers := []*mergeTlsVisitor{vic}
		if world.run.Variant == userVariantHosted {
			payers = append(payers, world.checkWes(ctx, t, site))
		} else {
			// an account of another network is nobody at a site only Dana's own rules open
			world.browser(t, "an outsider").refusedAtSignIn(ctx, t, site.userWeb1Site, world.stranger, "/admin")
			site.service.requireNone(t, "for an outsider")
		}
		world.checkRevoke(ctx, t, site, browser, grant)
		world.settle(ctx, t, payers...)
	})
}

// Dana marks the app's pages and turns the switch. Until she said yes on her phone the site goes on as it was, for her
// members alone and every page of it, and the change neither renews the publish nor starts another.
func (self *userWeb2World) turnsSwitch(ctx context.Context, t testing.TB, site *userWeb2Site, stranger *userWeb2Visitor) {
	t.Helper()
	published := func(endpoint *sidecar.TlsSignInEndpoint) bool {
		return endpoint.Published && endpoint.Granted && endpoint.Agreed && endpoint.ExpiresMs != 0
	}
	before, listenId := self.shown(ctx, t, site.host, published), self.listenId(ctx, t, site.host)
	if before.Audience != sidecar.TlsPublishAudienceMembers || before.OpenRoutes || before.VisitorPays != "off" {
		t.Fatalf("a plain publish is shown as %+v", before)
	}
	if answer := self.setRoutes(ctx, t, site.host, userWeb2Routes...); !answer.GrantNeeded {
		t.Fatalf("the app says nothing of the yes that open pages still need: %+v", answer)
	}
	self.asks(ctx, t, site.host, self.audience, "required")
	for _, path := range []string{"/health", "/", "/admin"} {
		stranger.sentToSignIn(ctx, t, site.userWeb1Site, path)
	}
	site.service.requireNone(t, "before Dana said yes")
	self.allows(ctx, t, site.host, self.audience, "visitor_pays: 3 (required)", "open_routes: true")
	if answer := self.settles(ctx, t, site.host, self.audience, "required"); !answer.Ok || answer.SignIn != "saved" || answer.ChargesEnded {
		t.Fatalf("turn the switch: %+v\n%s", answer, self.Laptop.recentLogs())
	}
	after := self.shown(ctx, t, site.host, func(endpoint *sidecar.TlsSignInEndpoint) bool {
		return published(endpoint) && endpoint.OpenRoutes && endpoint.VisitorPays == "required" && endpoint.Audience == self.audience
	})
	if after.ExpiresMs != before.ExpiresMs || self.listenId(ctx, t, site.host) != listenId {
		t.Fatalf("the switch published the site anew: until %d, before %d", after.ExpiresMs, before.ExpiresMs)
	}
}

// The one listener of the site's name: it is the same as long as the publish is.
func (self *userWeb2World) listenId(ctx context.Context, t testing.TB, host string) connect.Id {
	t.Helper()
	leases, err := model.NewSocketStore(nil, nil).ListListeners(ctx, connect.Id(self.NetworkId()), []byte("tls/443/"+host))
	if err != nil || len(leases) != 1 {
		t.Fatalf("%s has %d listeners: %v", host, len(leases), err)
	}
	return leases[0].Candidate.ListenId
}

// The program behind a public page got the caller's own headers as they were sent, and no word of who called.
func (self *userWeb2Site) passesOwn(t testing.TB, when string) {
	t.Helper()
	request := self.service.only(t, when)
	if request.visitor != nil || request.header.Get("Authorization") != userWeb2OwnHeaders["Authorization"] || request.header.Get("Ur-Visitor") != userWeb2OwnHeaders["Ur-Visitor"] {
		t.Fatalf("%s: the program got %v", when, request.header)
	}
}

// Somebody with no account reads what anyone may, as nobody, and is asked to sign in for the rest. A key a visitor
// could check a token with is at no address of the site's.
func (self *userWeb2World) checkStranger(ctx context.Context, t testing.TB, site *userWeb2Site, stranger *userWeb2Visitor) {
	t.Helper()
	fetch := map[string]string{}
	for _, set := range []map[string]string{userWeb1Typed, userWeb2OwnHeaders} {
		for name, value := range set {
			fetch[name] = value
		}
	}
	if answer := stranger.get(ctx, t, site.origin+"/health", fetch); answer.Status != http.StatusOK {
		t.Fatalf("a stranger opens /health: status %d to %q\n%s", answer.Status, answer.Location, self.Laptop.recentLogs())
	}
	site.passesOwn(t, "a stranger's /health")
	if answer := stranger.get(ctx, t, site.origin+"/", fetch); answer.Status != http.StatusOK {
		t.Fatalf("a stranger opens the first page: status %d", answer.Status)
	}
	if request := site.service.only(t, "for a stranger"); request.header.Get("Authorization") != "" || request.header.Get("Ur-Visitor") != "" {
		t.Fatalf("on an optional page the program got a stranger's own %v", request.header)
	}
	stranger.sentToSignIn(ctx, t, site.userWeb1Site, "/admin")
	if answer := stranger.get(ctx, t, site.origin+"/admin", userWeb1SameSite); answer.Status != http.StatusUnauthorized {
		t.Fatalf("a stranger's script on /admin was answered %d", answer.Status)
	}
	if answer := stranger.get(ctx, t, site.origin+"/.well-known/ur/jwks.json", userWeb1Typed); answer.Status != http.StatusNotFound {
		t.Fatalf("the retired address of the visitors' key answered %d", answer.Status)
	}
	site.service.requireNone(t, "for a stranger past the open pages")
}

// What the issuer told the front of Vic, checked against the issuer's own public keys as the front does.
func (self *userWeb2World) checkIdToken(ctx context.Context, t testing.TB, site *userWeb2Site, visitor *userWeb2Visitor, login *url.URL, tokens *mergeTlsTokens) {
	t.Helper()
	claims := verifyUserWebIssuerToken(t, ctx, visitor.client, self.issuer, site.origin, login.Query().Get("nonce"), oauth.EdgeTokenResponse{IdToken: tokens.IdToken, ExpiresIn: tokens.ExpiresIn})
	account := visitor.account
	userId := claims.Subject
	if self.audience == sidecar.TlsPublishAudienceMembers {
		if claims.UrUserId == nil {
			t.Fatal("the issuer's token names a member and no user")
		}
		userId = claims.UrUserId.String()
	}
	if userId != account.userId.String() || claims.NetworkId != account.networkId || claims.NetworkName != self.networkNames[account.networkId] || claims.UrClientId != nil {
		t.Fatalf("the issuer's token names %+v, not %s of network %q", claims, account.name, self.networkNames[account.networkId])
	}
}

// The program trusts its own front's newest word alone.
func (self *userWeb2World) checkTokens(ctx context.Context, t testing.TB, site *userWeb2Site, request *mergeTlsRequest) {
	t.Helper()
	if _, err := site.visitors.VerifyVisitorToken(request.bearer, time.Now()); err != nil {
		t.Fatalf("the program does not know Vic's token again: %v", err)
	}
	elsewhere := *site.visitors
	elsewhere.Origin = strings.Replace(site.origin, "https://"+site.host+".", "https://other.", 1)
	for _, row := range []struct {
		what    string
		service *sidecar.TlsVisitorService
		token   string
		now     time.Time
	}{
		{what: "an expired token", service: site.visitors, token: request.bearer, now: time.Unix(request.visitor.ExpireAt, 0)},
		{what: "a token of the format before", service: site.visitors, token: merge9Legacy(t, request.bearer), now: time.Now()},
		{what: "a token of another site", service: &elsewhere, token: request.bearer, now: time.Now()},
		{what: "a changed token", service: site.visitors, token: request.bearer[:len(request.bearer)-2] + "AA", now: time.Now()},
	} {
		if _, err := row.service.VerifyVisitorToken(row.token, row.now); !errors.Is(err, sidecar.ErrTlsVisitorToken) {
			t.Errorf("the program trusts %s: %v", row.what, err)
		}
	}
	// the key is in the laptop's private file and nowhere else
	files, err := filepath.Glob(filepath.Join(site.visitors.Directory, "visitor-v1", "*", "current"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the laptop handed out %d keys for one site: %v", len(files), err)
	}
	info, err := os.Stat(files[0])
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the visitors' key is not the laptop's alone: %v (%v)", info, err)
	}
	key, err := os.ReadFile(files[0])
	if err != nil || len(key) < 32 {
		t.Fatalf("read the visitors' key: %d bytes, %v", len(key), err)
	}
	self.privacy.Capture.Forbid("the key Dana's app checks its visitors by", key[len(key)-32:])
}

// Where the laptop cannot hand the program its key, nobody who signed in gets through, and strangers read on.
func (self *userWeb2World) checkUndelivered(ctx context.Context, t testing.TB, site *userWeb2Site, visitor, stranger *userWeb2Visitor) {
	t.Helper()
	state := filepath.Dir(filepath.Dir(site.visitors.Directory))
	if err := os.Chmod(state, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin", "/"} {
		if answer := visitor.get(ctx, t, site.origin+path, userWeb1Typed); answer.Status != http.StatusServiceUnavailable {
			t.Fatalf("with no key handed over %s answered a signed-in visitor %d", path, answer.Status)
		}
	}
	site.service.requireNone(t, "with no key handed over")
	if answer := stranger.get(ctx, t, site.origin+"/", userWeb1Typed); answer.Status != http.StatusOK {
		t.Fatalf("with no key handed over a stranger's first page answered %d", answer.Status)
	}
	if request := site.service.only(t, "for a stranger"); request.bearer != "" {
		t.Fatal("a stranger's visit carried a token")
	}
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if answer := visitor.get(ctx, t, site.origin+"/admin", userWeb1Typed); answer.Status != http.StatusOK {
		t.Fatalf("once the key is handed over again /admin answered %d\n%s", answer.Status, self.Laptop.recentLogs())
	}
	site.knows(t, site.service.only(t, "once the key is handed over again"), visitor, "required", "visitor")
}

// Wes will not pay and has nothing to pay with. He reads how to top up either way, and the app never hears of him.
func (self *userWeb2World) checkWes(ctx context.Context, t testing.TB, site *userWeb2Site) *mergeTlsVisitor {
	t.Helper()
	wes := self.issuing.visitor(ctx, t, "wes", 0)
	browser := self.visitor(t, "wes", wes, "203.0.113.103")
	topUp := func(when string, answer *userWeb1Answer) {
		t.Helper()
		if answer.Status != http.StatusPaymentRequired || !strings.Contains(string(answer.Body), "https://ur.io/buy-data") {
			t.Fatalf("%s: status %d\n%s", when, answer.Status, answer.Body)
		}
	}
	login := browser.sentToSignIn(ctx, t, site.userWeb1Site, "/admin")
	no, yes := false, true
	if shown := browser.reads(ctx, t, login); shown.VisitorPays != "required" {
		t.Fatalf("the issuer's page shows Wes %+v", shown)
	}
	if status, refusal := browser.ask(ctx, t, "/oauth/authorize", login, &no, nil); status != http.StatusForbidden || refusal != "accept_charge_required" {
		t.Fatalf("Wes refuses the charge: the issuer answers %d %s", status, refusal)
	}
	// the issuer's page takes him back as OAuth takes back anyone who declined
	declined := url.Values{"error": {"access_denied"}, "state": {login.Query().Get("state")}, "iss": {self.issuer.String()}}
	answer, err := browser.send(ctx, http.MethodGet, site.origin+oauth.EdgeCallbackPath+"?"+declined.Encode(), userWeb1Returned, nil)
	if err != nil {
		t.Fatal(err)
	}
	topUp("Wes refused the charge", answer)

	login = browser.sentToSignIn(ctx, t, site.userWeb1Site, "/admin")
	browser.agrees(ctx, t, login, "/admin", &yes)
	topUp("Wes accepted the charge with nothing to pay it", browser.get(ctx, t, site.origin+"/admin", userWeb1Typed))
	topUp("Wes looks at the first page", browser.get(ctx, t, site.origin+"/", userWeb1Typed))
	site.service.requireNone(t, "for Wes")
	return wes
}

// Vic sees in Connected apps what he paid for and takes it back: his open page ends, his session enters nothing more,
// and the site asks him again.
func (self *userWeb2World) checkRevoke(ctx context.Context, t testing.TB, site *userWeb2Site, visitor *userWeb2Visitor, grant *sidecar.TlsChargeGrantClaims) {
	t.Helper()
	account := self.openAccount(ctx, t, visitor.account)
	paidByteCount := int64(0)
	for _, record := range self.records(ctx) {
		if record.GrantId == grant.GrantId {
			paidByteCount += record.BoundByteCount
		}
	}
	account.site(ctx, t, site.origin, "what Vic paid for", func(listed *merge12Site) bool {
		return listed.AcceptCharge && listed.Charge != nil && !listed.Charge.Revoked && listed.Charge.VisitorPays == "required" &&
			listed.Charge.GrantId == grant.GrantId.String() && paidByteCount <= listed.Charge.MonthByteCount
	})
	page := visitor.page(ctx, t, site)
	page.reads(ctx, t, "/admin", "required", "visitor", false)
	raw, err := account.apps.Revoke(grant.GrantId.String())
	if answer := userReviewJson[sdk.SidecarResult](t, raw, err); !answer.Ok {
		t.Fatalf("Vic takes it back: %s", raw)
	}
	// §13.6: the edge ends what a revoked grant pays for within five seconds
	endCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s5Wait(endCtx, func() error {
		if _, err := page.send(endCtx, "/health", nil, false); err == nil {
			return errors.New("the page Vic no longer pays for is still open")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	account.site(ctx, t, site.origin, "once Vic took it back", func(listed *merge12Site) bool {
		return listed.Charge != nil && listed.Charge.Revoked && !listed.AcceptCharge && !listed.Refreshing
	})
	site.service.take()

	// a session is sent to sign in again for its grant once it is a minute old
	waitCtx, cancelWait := context.WithTimeout(ctx, 90*time.Second)
	defer cancelWait()
	var login *url.URL
	if err := s5Wait(waitCtx, func() error {
		answer, err := visitor.send(waitCtx, http.MethodGet, site.origin+"/admin", userWeb1Typed, nil)
		if err != nil {
			return err
		}
		if answer.Status == http.StatusOK {
			t.Fatal("the session Vic no longer pays for still reads the app")
		}
		login, err = url.Parse(answer.Location)
		if err == nil && (answer.Status != http.StatusFound || login.Host != self.issuer.Host) {
			err = errors.New("the site has not asked Vic to sign in again")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	site.service.requireNone(t, "after Vic took it back")
	if login.Query().Get("prompt") != "consent" {
		t.Fatal("the site does not ask for Vic's consent again")
	}
	if shown := visitor.reads(ctx, t, login); !shown.ConsentRequired || shown.VisitorPays != "required" {
		t.Fatalf("the issuer remembers a consent Vic took back: %+v", shown)
	}
	if status, refusal := visitor.ask(ctx, t, "/oauth/authorize", login, nil, nil); status != http.StatusForbidden || refusal != "accept_charge_required" {
		t.Fatalf("the issuer signs Vic in on the consent he took back: %d %s", status, refusal)
	}
}

// Two people at one address, one of them who moves to another, and Dana who changes what each page is for: everyone's
// open session goes on as the site now says, and everyone pays for their own.
func TestE2eUserWeb2Visitors(t *testing.T) {
	runUserWeb2(t, func(ctx context.Context, t testing.TB, world *userWeb2World) {
		site := world.open(ctx, t, userWeb2Host, sidecar.TlsPublishAudienceMembers)
		world.changes(ctx, t, site.host, world.audience, "required", "visitor_pays: 3 (required)")
		const shared = "203.0.113.111"
		vic := world.account(ctx, t, "vic")
		browser := world.visitor(t, "vic", vic, shared)
		grant := browser.enters(ctx, t, site, "/")
		page := browser.page(ctx, t, site)
		page.reads(ctx, t, "/", "required", "visitor", false)
		payers := []*mergeTlsVisitor{vic}

		if world.run.Variant == userVariantHosted {
			// on a store nobody but Dana signs in
			uma := world.account(ctx, t, "uma")
			beside := world.visitor(t, "uma", uma, shared)
			other := beside.enters(ctx, t, site, "/")
			if other.GrantId == grant.GrantId {
				t.Fatal("two people at one address share a consent")
			}
			open := beside.page(ctx, t, site)
			open.reads(ctx, t, "/", "required", "visitor", false)
			page.reads(ctx, t, "/", "required", "visitor", false)
			open.reads(ctx, t, "/", "required", "visitor", true)
			open.leaves(t)
			open.paid(ctx, t, other.GrantId)
			payers = append(payers, uma)
		}

		// Dana opens two pages while Vic reads one: his session and his connection go on, and each request is as the
		// page now says
		stranger := world.visitor(t, "a stranger", nil, "203.0.113.112")
		stranger.sentToSignIn(ctx, t, site.userWeb1Site, "/health")
		world.setRoutes(ctx, t, site.host, userWeb2Routes...)
		world.changes(ctx, t, site.host, world.audience, "required", "open_routes: true")
		if answer := stranger.get(ctx, t, site.origin+"/health", userWeb1Typed); answer.Status != http.StatusOK {
			t.Fatalf("a page Dana just opened answers a stranger %d", answer.Status)
		}
		site.service.only(t, "for a stranger")
		page.reads(ctx, t, "/", "optional", "visitor", false)
		page.reads(ctx, t, "/admin", "required", "visitor", false)
		if answer, err := page.send(ctx, "/health", userWeb2OwnHeaders, false); err != nil || answer.Status != http.StatusOK {
			t.Fatalf("Vic opens the page Dana just made public: %v, %+v", err, answer)
		}
		site.passesOwn(t, "Vic on the page Dana just made public")
		world.setRoutes(ctx, t, site.host, sidecar.TlsSignInRoute{Prefix: "/", Mode: "required"})
		if err := s5Wait(ctx, func() error {
			answer, err := stranger.send(ctx, http.MethodGet, site.origin+"/health", userWeb1Typed, nil)
			site.service.take()
			if err == nil && answer.Status != http.StatusFound {
				err = errors.New("the page Dana closed is still open")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		page.reads(ctx, t, "/health", "required", "visitor", true)
		page.leaves(t)
		page.paid(ctx, t, grant.GrantId)

		// Vic takes his laptop elsewhere. His consent is for the address he gave it at, so nothing he does there is
		// charged or answered until the site has sent him to sign in again, which asks him nothing
		moved := browser.movesTo(t, "198.51.100.113")
		var login *url.URL
		waitCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		if err := s5Wait(waitCtx, func() error {
			answer, err := moved.send(waitCtx, http.MethodGet, site.origin+"/", userWeb1Typed, nil)
			if err != nil {
				return err
			}
			if answer.Status == http.StatusOK {
				t.Fatal("a consent from another address let Vic in")
			}
			login, err = url.Parse(answer.Location)
			if err == nil && (answer.Status != http.StatusFound || login.Host != world.issuer.Host) {
				err = errors.New("the site has not sent Vic to sign in again")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		site.service.requireNone(t, "from Vic's new address")
		if shown := moved.reads(ctx, t, login); shown.ConsentRequired || login.Query().Get("prompt") == "consent" {
			t.Fatalf("a new address asks Vic for the consent he gave: %+v", shown)
		}
		moved.agrees(ctx, t, login, "/", nil)
		renewed := mergeTlsGrant(t, world.issuing.issued.last(t).ChargeGrant)
		if renewed.GrantId != grant.GrantId || renewed.Prefix != "198.51.100.113/32" {
			t.Fatalf("at the new address Vic's consent reads %+v, before %+v", renewed, grant)
		}
		if world.run.Chaos {
			if err := world.World.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			world.run.AddFaults(1)
			if err := s5Wait(ctx, func() error {
				_, err := stranger.send(ctx, http.MethodGet, site.origin+"/", userWeb1Typed, nil)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		again := moved.page(ctx, t, site)
		again.reads(ctx, t, "/", "required", "visitor", true)
		again.leaves(t)
		again.paid(ctx, t, grant.GrantId)
		world.settle(ctx, t, payers...)
	})
}

// Dana changes who enters a site while it serves (QD-1867). What she asked holds for the publish, the rules and the
// phone it was asked of: a second grant for the name and an approver of an older release leave the site as it was, and
// one that ended meanwhile, with her rules or by her, does not come back.
func TestE2eUserWeb2LiveChange(t *testing.T) {
	runUserWeb2(t, func(ctx context.Context, t testing.TB, world *userWeb2World) {
		hosted := world.run.Variant == userVariantHosted
		service := startMergeTlsService(t)
		address := strings.TrimPrefix(service.server.URL, "http://")
		site := world.publishAt(ctx, t, service, address, userWeb2Host, sidecar.TlsPublishAudienceMembers)
		// on hosted a member of Dana's Team, on her store Dana
		member := world.visitor(t, "a member", &mergeTlsVisitor{name: "a member", credential: world.member}, "203.0.113.121")
		member.enters(ctx, t, site, "/")
		page := member.page(ctx, t, site)
		serves := func(when string) {
			t.Helper()
			answer, err := page.send(ctx, "/", nil, false)
			if err != nil || answer.Status != http.StatusOK || string(answer.Body) != mergeTlsSecret {
				t.Fatalf("%s the site serves its member no more: %v, %+v\n%s", when, err, answer, world.Laptop.recentLogs())
			}
			if request := service.only(t, when); request.visitor == nil || request.visitor.Charge != "none" {
				t.Fatalf("%s the program was told %+v", when, request.visitor)
			}
		}
		serves("at first")
		// the app lists what it last heard of the name, so a publish anew is one whose end is another
		publishedAnew := func(last *sidecar.TlsSignInEndpoint) *sidecar.TlsSignInEndpoint {
			t.Helper()
			return world.shown(ctx, t, site.host, func(endpoint *sidecar.TlsSignInEndpoint) bool {
				return endpoint.Published && endpoint.ExpiresMs != 0 && (last == nil || endpoint.ExpiresMs != last.ExpiresMs)
			})
		}
		first := publishedAnew(nil)

		// asked, and then the rules change
		stale := world.asks(ctx, t, site.host, world.audience, "ask")
		serves("while Dana has not answered")
		policy := userVariantCommunityPolicy(t, string(sidecar.AclImplicitPolicySource()))
		const requests = `"dst": ["dns:*", "sock:tls/*", "sock:smtp/*"], "allow": ["publish", "listen"]`
		if strings.Count(policy, requests) != 1 {
			t.Fatal("the starting policy has another shape")
		}
		saves := func(policy string) {
			t.Helper()
			world.Laptop.AwaitConfig(ctx, t, world.savePolicy(ctx, t, []byte(policy)))
		}
		refused := func(when string) {
			t.Helper()
			if answer := world.setSignIn(ctx, t, site.host, world.audience, "ask"); answer.Ok || answer.Code != "refused" {
				t.Fatalf("%s the change is answered %+v", when, answer)
			}
			serves(when)
		}
		// the site is gone, and Dana's yes to the change she was asked for of it brings nothing back
		ended := func(when string) {
			t.Helper()
			if err := s5Wait(ctx, func() error {
				if _, err := page.send(ctx, "/", nil, false); err == nil {
					return fmt.Errorf("%s the member still reads the site", when)
				}
				if listeners := world.listeners(ctx, t, 443, site.host); len(listeners) != 0 {
					return fmt.Errorf("%s the name has listeners: %v", when, listeners)
				}
				return nil
			}); err != nil {
				t.Fatalf("%v\n%s", err, world.Laptop.recentLogs())
			}
		}
		saysYes := func(when string) {
			t.Helper()
			if _, err := world.dana.decide(ctx, "phone", world.Phone.app, &casePersonCard{
				Kind: sdk.SidecarApprovalKindRequest, Action: "publish", Reads: []string{"host: " + site.host, userWeb1Audience(t, world.audience), "predecessor_grant_id: "},
			}, sdk.SidecarDecisionApprove); err != nil {
				t.Logf("%s the phone says of a yes to a change of it: %v", when, err)
			}
			if listeners := world.listeners(ctx, t, 443, site.host); len(listeners) != 0 {
				t.Fatalf("%s a yes to a change of it brought it back: %v", when, listeners)
			}
		}
		// a publish ends with the rule it was approved under (§8, FS-14), and the rule's return is no new yes
		saves(strings.Replace(policy, requests, strings.Replace(requests, `"dns:*", "sock:tls/*"`, `"dns:elsewhere", "sock:tls/443/elsewhere"`, 1), 1))
		ended("once her rules let nobody publish the name")
		saves(policy)
		saysYes("once her rules had ended the publish")
		// the member is still signed in at the name, for 12 h from her first visit (§13.7)
		site = world.publishAt(ctx, t, service, address, userWeb2Host, sidecar.TlsPublishAudienceMembers)
		page = member.page(ctx, t, site)
		serves("under her rules again")
		before := publishedAnew(first)
		if hosted {
			// a paying network's rules may publish a name themselves, beside the publish she approved
			saves(strings.Replace(policy, `{ "grants": [`, `{ "grants": [ `+mergeTlsRule(site.host, sidecar.TlsPublishAudienceMembers)+`,`, 1))
			refused("while her rules publish the name too")
			saves(policy)
		}
		again := world.asks(ctx, t, site.host, world.audience, "ask")
		if hosted {
			world.checkOlderApprover(ctx, t, again)
		}
		if again == stale {
			t.Fatal("the yes to an ended publish changes the one after it")
		}
		stale = again

		// she ends the publish, and only then says yes to the change of it
		world.unpublish(ctx, t, site.userWeb1Site)
		ended("once Dana ended it")
		saysYes("once Dana ended it")
		// the member is still signed in at the name, for 12 h from her first visit (§13.7)
		site = world.publishAt(ctx, t, service, address, userWeb2Host, sidecar.TlsPublishAudienceMembers)
		page = member.page(ctx, t, site)
		serves("published again")
		fresh := world.asks(ctx, t, site.host, world.audience, "ask")
		if fresh == stale {
			t.Fatal("the yes to an ended publish changes the one after it")
		}
		published := publishedAnew(before)
		if published.Audience != sidecar.TlsPublishAudienceMembers || published.VisitorPays != "off" {
			t.Fatalf("the site published again is shown as %+v", published)
		}
		listenId := world.listenId(ctx, t, site.host)

		// one yes, one change: the listener serves on under the one grant that took the other's place, until the same end
		world.allows(ctx, t, site.host, world.audience, "visitor_pays: 2 (ask)")
		if answer := world.settles(ctx, t, site.host, world.audience, "ask"); !answer.Ok || answer.SignIn != "saved" {
			t.Fatalf("change who enters: %+v\n%s", answer, world.Laptop.recentLogs())
		}
		changed := world.shown(ctx, t, site.host, func(endpoint *sidecar.TlsSignInEndpoint) bool {
			return endpoint.Published && endpoint.Agreed && endpoint.Audience == world.audience && endpoint.VisitorPays == "ask"
		})
		if changed.ExpiresMs != published.ExpiresMs || world.listenId(ctx, t, site.host) != listenId {
			t.Fatalf("the change published the site anew: %+v, before %+v", changed, published)
		}
		vic := world.account(ctx, t, "vic")
		browser := world.visitor(t, "vic", vic, "203.0.113.122")
		browser.enters(ctx, t, site, "/")
		visit := browser.page(ctx, t, site)
		visit.reads(ctx, t, "/", "required", "visitor", true)
		visit.leaves(t)
		if world.run.Chaos {
			if err := world.World.Restart(WorldBlockTlsedge); err != nil {
				t.Fatal(err)
			}
			world.run.AddFaults(1)
		}
		if !hosted {
			// accounts and invitations are for a network whose rules ur.io keeps (D-TLS-16)
			return
		}

		// /admin for the invited: the switch again, to the people she names
		world.setRoutes(ctx, t, site.host, userWeb2Routes...)
		userWeb2Verified(ctx, vic, "vic@guests.example")
		raw, err := world.desktop.TlsSignIn().SetInvites("tls/443/"+site.host, `["vic@guests.example"]`)
		if answer := userReviewJson[userWeb2Answer](t, raw, err); !answer.Ok {
			t.Fatalf("invite Vic: %s", raw)
		}
		world.changes(ctx, t, site.host, sidecar.TlsPublishAudienceInvited, "off", "open_routes: true")
		uma := world.visitor(t, "uma", world.account(ctx, t, "uma"), "203.0.113.123")
		login := uma.sentToSignIn(ctx, t, site.userWeb1Site, "/admin")
		if status, _ := uma.ask(ctx, t, "/oauth/authorize", login, nil, nil); status != http.StatusForbidden {
			t.Fatalf("the issuer answers somebody nobody invited %d", status)
		}
		if answer := uma.get(ctx, t, site.origin+"/health", userWeb1Typed); answer.Status != http.StatusOK {
			t.Fatalf("the public page answers %d", answer.Status)
		}
		service.only(t, "for somebody nobody invited")
		browser.enters(ctx, t, site, "/admin")
		guest := browser.page(ctx, t, site)
		guest.reads(ctx, t, "/admin", "required", "none", true)
		guest.leaves(t)
		// Vic paid for his one page while the site asked him to, and Dana for the rest
		world.settle(ctx, t, vic)
	})
}

// Makes email a verified address of the account's, as the link ur.io mails to it does.
func userWeb2Verified(ctx context.Context, account *mergeTlsVisitor, email string) {
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_user_auth_password (user_id, user_auth, auth_type, verified) VALUES ($1, $2, $3, true)
			ON CONFLICT (user_id, auth_type) DO UPDATE SET user_auth = EXCLUDED.user_auth, verified = true
		`, account.userId, email, string(model.UserAuthTypeEmail)))
	})
}

// The change as a release before publishes could be changed reads it on another device of Dana's: it can answer
// nothing, while the release of today shows it whole there.
func (self *userWeb2World) checkOlderApprover(ctx context.Context, t testing.TB, approvalId string) {
	t.Helper()
	id, err := sidecar.ParseId(approvalId)
	if err != nil {
		t.Fatal(err)
	}
	record, _ := userDayTeamRecord(ctx, t, self.Owner)
	current := sidecar.NewApprovalApprover(self.Owner.Sidecar(), record.Approvals())
	older := sidecar.NewApprovalApprover(self.Owner.Sidecar(), merge8OlderLog{RecordApprovals: record.Approvals()})
	find := func(approver *sidecar.ApprovalApprover) (*sidecar.SidecarRequestItem, int, error) {
		items, err := approver.Pending(ctx)
		if err != nil {
			return nil, 0, err
		}
		unread := 0
		for _, item := range items {
			if item.ApprovalId == id {
				return item, 0, nil
			}
			if item.Refused != "" {
				unread++
			}
		}
		return nil, unread, nil
	}
	if err := s5Wait(ctx, func() error {
		item, _, err := find(current)
		if err == nil && (item == nil || item.Render == nil || !item.Render.Whole()) {
			err = errors.New("Dana's desktop does not show the change yet")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if item, unread, err := find(older); err != nil || item != nil && len(item.Decisions) != 0 || item == nil && unread == 0 {
		t.Fatalf("an older release shows the change as %+v, %d others unread: %v", item, unread, err)
	}
	if err := older.Decide(ctx, id, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove}, sidecar.SidecarActConfirmed, nil); !errors.Is(err, sidecar.ErrSidecarApprovalUnknown) {
		t.Fatalf("an older release answers the change: %v", err)
	}
}

// Dana stops charging her visitors while they read (QD-1868). ur.io's answer is lost, so the app says the charges have
// not ended, over its own restart too, until the same change asked again hears that they have. The visitor of a site
// that asked is read on at Dana's cost, one of a site that required it is cut off and let in again, a payment on its
// way is not taken, a third site goes on charging, and what the visitors agreed to is still theirs.
func TestE2eUserWeb2ChargesEnd(t *testing.T) {
	runUserWeb2(t, func(ctx context.Context, t testing.TB, world *userWeb2World) {
		hosted := world.run.Variant == userVariantHosted
		vic := world.account(ctx, t, "vic")
		browser := world.visitor(t, "vic", vic, "203.0.113.131")
		account := world.openAccount(ctx, t, vic)
		payers := []*mergeTlsVisitor{vic}
		// Community publishes one name: there the site that required it stands alone
		paid := world.open(ctx, t, "paid", world.audience, "--visitors-pay=required")
		paidGrant := browser.enters(ctx, t, paid, "/")
		paidPage := browser.page(ctx, t, paid)
		paidPage.reads(ctx, t, "/", "required", "visitor", false)
		world.ends(ctx, t, paid, nil)
		requireUserWeb2Cut(ctx, t, paidPage)
		after := browser.page(ctx, t, paid)
		after.reads(ctx, t, "/", "required", "none", true)
		after.leaves(t)
		if record := after.record(ctx, t); record.BoundByteCount != 0 {
			t.Fatalf("a visitor pays for %d bytes of a site that charges nobody", record.BoundByteCount)
		}
		world.requireEnded(ctx, t, account, vic, paid, paidGrant)

		if hosted {
			tips := world.open(ctx, t, "tips", world.audience, "--visitors-pay=ask")
			other := world.open(ctx, t, "other", world.audience, "--visitors-pay=required")
			tipsGrant, otherGrant := browser.enters(ctx, t, tips, "/"), browser.enters(ctx, t, other, "/")
			tipsPage, otherPage := browser.page(ctx, t, tips), browser.page(ctx, t, other)
			tipsPage.reads(ctx, t, "/", "required", "visitor", false)
			otherPage.reads(ctx, t, "/", "required", "visitor", false)
			uma := world.account(ctx, t, "uma")
			beside := world.visitor(t, "uma", uma, "203.0.113.132")
			beside.enters(ctx, t, tips, "/")
			payers = append(payers, uma)

			world.ends(ctx, t, tips, beside)
			tipsPage.reads(ctx, t, "/", "required", "none", true)
			tipsPage.leaves(t)
			if record := tipsPage.record(ctx, t); record.GrantId != tipsGrant.GrantId || record.BoundByteCount <= 0 || record.ByteCount-tipsPage.handshakeByteCount <= record.BoundByteCount {
				t.Fatalf("Vic paid for %d of the page's %d bytes", record.BoundByteCount, record.ByteCount)
			}
			world.requireEnded(ctx, t, account, vic, tips, tipsGrant)
			otherPage.reads(ctx, t, "/", "required", "visitor", true)
			otherPage.leaves(t)
			otherPage.paid(ctx, t, otherGrant.GrantId)

			// she asks her visitors to pay again, and Vic need not agree again
			world.changes(ctx, t, tips.host, world.audience, "ask", "visitor_pays: 2 (ask)")
			returning := world.visitor(t, "vic", vic, "203.0.113.131")
			login := returning.sentToSignIn(ctx, t, tips.userWeb1Site, "/")
			if shown := returning.reads(ctx, t, login); shown.ConsentRequired || shown.VisitorPays != "ask" {
				t.Fatalf("Vic's consent went with Dana's charges: %+v", shown)
			}
			returning.agrees(ctx, t, login, "/", nil)
			renewed := mergeTlsGrant(t, world.issuing.issued.last(t).ChargeGrant)
			if renewed.GrantId == tipsGrant.GrantId {
				t.Fatal("a charge Dana ended came back")
			}
			visit := returning.page(ctx, t, tips)
			visit.reads(ctx, t, "/", "required", "visitor", true)
			visit.leaves(t)
			visit.paid(ctx, t, renewed.GrantId)
		}
		world.settle(ctx, t, payers...)
	})
}

// Turns the site's charge off while ur.io's answers are lost, with paying, where there is one, in the middle of being
// asked to pay.
func (self *userWeb2World) ends(ctx context.Context, t testing.TB, site *userWeb2Site, paying *userWeb2Visitor) {
	t.Helper()
	self.asks(ctx, t, site.host, self.audience, "off")
	self.allows(ctx, t, site.host, self.audience, "visitor_pays: 0 (off)")
	const bind = "tlsedge.charge_bind.commit"
	barriers := self.World.T3().Net().Barriers()
	visited := make(chan error, 1)
	var page *userWeb2Page
	if paying != nil {
		// the edge has everything of the payment but its last word
		if err := barriers.Arm(bind, "", 0); err != nil {
			t.Fatal(err)
		}
		page = paying.page(ctx, t, site)
		go func() {
			answer, err := page.send(ctx, "/", nil, true)
			if err == nil && (answer.Status != http.StatusOK || string(answer.Body) != mergeTlsSecret) {
				err = fmt.Errorf("a visitor who was about to pay is answered %d, to %q: %.200q", answer.Status, answer.Location, answer.Body)
			}
			visited <- err
		}()
		if err := barriers.AwaitHeld(ctx, bind, ""); err != nil {
			t.Fatal(err)
		}
	}
	lost := self.Ingress.AddFault(userVariantFault{Method: http.MethodPost, PathPrefix: "/oauth/endpoint-charges-end"})
	answer := self.settles(ctx, t, site.host, self.audience, "off")
	// her yes was spent, whatever ur.io answers
	self.closing.published(self.Laptop.Name)
	if paying != nil {
		if err := barriers.Release(bind); err != nil {
			t.Fatal(err)
		}
		if err := <-visited; err != nil {
			t.Fatalf("%v\n%s", err, self.Laptop.recentLogs())
		}
		request := site.service.only(t, "for a visitor whose payment was on its way")
		site.knows(t, request, paying, "required", "none")
		page.leaves(t)
		if record := page.record(ctx, t); record.BoundByteCount != 0 {
			t.Fatalf("a payment on its way took %d bytes after Dana ended the charge", record.BoundByteCount)
		}
	}
	if answer.Ok || answer.Code != "charges_pending" || lost.Acted() == 0 {
		t.Fatalf("with ur.io's answer lost %d times the app says %+v", lost.Acted(), answer)
	}
	if self.run.Chaos && paying == nil {
		// the edge goes too, where nobody's page is to outlive it
		if err := self.World.Restart(WorldBlockTlsedge); err != nil {
			t.Fatal(err)
		}
		self.run.AddFaults(1)
	}
	self.desktop.Close()
	self.openDesktop(ctx, t)
	self.shown(ctx, t, site.host, func(endpoint *sidecar.TlsSignInEndpoint) bool {
		return endpoint.Published && endpoint.VisitorPays == "off"
	})
	if answer := self.setSignIn(ctx, t, site.host, self.audience, "off"); answer.Ok || answer.Code != "charges_pending" {
		t.Fatalf("after its restart the app says %+v", answer)
	}
	lost.Stop()
	if answer := self.setSignIn(ctx, t, site.host, self.audience, "off"); !answer.Ok || !answer.ChargesEnded {
		t.Fatalf("the same change asked again: %+v", answer)
	}
	if answer := self.setSignIn(ctx, t, site.host, self.audience, "off"); !answer.Ok || answer.ChargesEnded {
		t.Fatalf("a change that is done: %+v", answer)
	}
}

// §13.6: a connection whose visitor must pay ends within five seconds once nobody may charge them.
func requireUserWeb2Cut(ctx context.Context, t testing.TB, page *userWeb2Page) {
	t.Helper()
	endCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := s5Wait(endCtx, func() error {
		if _, err := page.send(endCtx, "/", nil, false); err == nil {
			return errors.New("a page that required a payment outlived it")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	page.site.service.take()
}

// ur.io ended the visitor's charge at the site, and their app still says they agreed to it.
func (self *userWeb2World) requireEnded(ctx context.Context, t testing.TB, account *userWeb2Account, visitor *mergeTlsVisitor, site *userWeb2Site, grant *sidecar.TlsChargeGrantClaims) {
	t.Helper()
	ended := false
	for _, row := range model.ListTlsChargeGrants(ctx, visitor.userId, visitor.networkId, time.Now().UTC()) {
		if sidecar.Id(row.GrantId) == grant.GrantId {
			ended = row.RevokeTime != nil && row.Host == site.serverName
		}
	}
	if !ended {
		t.Fatalf("%s's charge at %s stands", visitor.name, site.host)
	}
	account.site(ctx, t, site.origin, "once Dana ended the charge", func(listed *merge12Site) bool {
		return listed.AcceptCharge && (listed.Charge == nil || listed.Charge.Revoked)
	})
}
