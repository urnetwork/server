//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a published service learns of its visitors, and from whom alone.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// MERGE-9: Dana's Team publishes sites for the people she invites, for anyone with an account, and for her members.
// Each site learns who came from its own front alone, by a token made for it; an invitation, a token or a key of one
// site is worth nothing at another, and nothing a visitor writes passes for what the front says.
func TestE2eUserMerge9(t *testing.T) {
	runMergeTls(t, "MERGE-9", 2, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		team, dana := world.team(ctx, t, "dana-sites", worldAclPolicy(
			mergeTlsRule("room", sidecar.TlsPublishAudienceInvited, `"open_routes":true`),
			mergeTlsRule("den", sidecar.TlsPublishAudienceInvited),
			mergeTlsRule("tips", sidecar.TlsPublishAudienceAccounts, `"visitor_pays":"ask"`),
			mergeTlsRule("app", sidecar.TlsPublishAudienceAccounts),
			mergeTlsRule("desk", sidecar.TlsPublishAudienceMembers, `"open_routes":true`, `"visitor_pays":"ask"`),
			mergeTlsRule("safe", sidecar.TlsPublishAudienceMembersDevice, `"open_routes":true`, `"visitor_pays":"ask"`)))
		cleo, devices := joinMergeTeam(ctx, t, team, "cleo", 1, world.configure)
		sites := map[string]*mergeTlsSite{}
		for _, settings := range []*sidecar.TlsPublishSettings{
			{Host: "room", SignIn: true, Audience: sidecar.TlsPublishAudienceInvited, OpenRoutes: true},
			{Host: "den", SignIn: true, Audience: sidecar.TlsPublishAudienceInvited},
			{Host: "tips", SignIn: true, VisitorPays: "ask"},
			{Host: "desk", SignIn: true, Audience: sidecar.TlsPublishAudienceMembers, OpenRoutes: true, VisitorPays: "ask"},
			{Host: "safe", SignIn: true, Audience: sidecar.TlsPublishAudienceMembersDevice, OpenRoutes: true, VisitorPays: "ask"},
		} {
			sites[settings.Host] = dana.publish(ctx, t, settings)
		}
		for _, host := range []string{"room", "desk", "safe"} {
			sites[host].routes(ctx, t, sidecar.TlsSignInRoute{Prefix: "/", Mode: "required"}, sidecar.TlsSignInRoute{Prefix: "/news", Mode: "optional"}, sidecar.TlsSignInRoute{Prefix: "/open", Mode: "public"})
		}
		ann := world.visitor(ctx, t, "ann", 1024*1024*1024*1024)

		browser := merge9Invites(ctx, t, world, sites["room"], sites["den"], ann)
		merge9Headers(ctx, t, sites["room"], browser, ann)
		merge9Charge(ctx, t, world, sites["tips"], ann)
		merge9Handoff(ctx, t, world, sites["room"], sites["tips"], browser)
		merge9Listener(ctx, t, world, dana, sites["tips"], ann)
		merge9ClockCase(ctx, t)
		merge9Members(ctx, t, world, dana, sites["desk"], sites["safe"], cleo, devices[0])
		merge9Secrets(ctx, t, world, sites)
	})
}

// Sets the site's route table as its owner does on the desktop, and waits until the front serves by it.
func (self *mergeTlsSite) routes(ctx context.Context, t testing.TB, routes ...sidecar.TlsSignInRoute) {
	t.Helper()
	network := self.publisher.network
	result, err := self.publisher.device.Sidecar().SetTlsRoutes(ctx, sidecar.Id(network.NetworkId), self.name(), routes, sidecar.SidecarActConfirmed)
	if err != nil || result.Rules != sidecar.TlsSignInRulesSaved || result.GrantNeeded {
		t.Fatalf("set the routes of %s: %+v, %v", self.host, result, err)
	}
	self.follow(ctx, t)
}

// Sets the site's invite list as its owner does on the desktop.
func (self *mergeTlsSite) invite(ctx context.Context, t testing.TB, emails ...string) {
	t.Helper()
	if err := self.saveInvites(ctx, sidecar.TlsSignInRulesSaved, emails...); err != nil {
		t.Fatal(err)
	}
	self.follow(ctx, t)
}

// Asks once for emails to be the site's invitations, which must come to rules.
func (self *mergeTlsSite) saveInvites(ctx context.Context, rules string, emails ...string) error {
	result, err := self.publisher.device.Sidecar().SetTlsInvites(ctx, sidecar.Id(self.publisher.network.NetworkId), self.name(), emails, sidecar.SidecarActConfirmed)
	if err != nil || result.Rules != rules {
		return fmt.Errorf("invite to %s: %+v, %v", self.host, result, err)
	}
	return nil
}

// Has the publisher read its own network's newest rules, as its follower does by itself a moment later. A new config is
// in force at once with every page closed and nobody invited, and its route tables and invitations follow once the
// publisher has read the head that it names: only then does the front serve by them.
func (self *mergeTlsSite) follow(ctx context.Context, t testing.TB) {
	t.Helper()
	network := self.publisher.network
	follower := self.publisher.device.Follower()
	client := follower.Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	version := client.Pin().GetVersion()
	if err := network.Sync(ctx, version); err != nil {
		t.Fatal(err)
	}
	acl := follower.AclFollower()
	for {
		state, detail := acl.RulesChanged()
		// the position first: the rules read after it are its own head's, or none yet
		installed, _ := acl.GrantsChanged()
		if local, _ := acl.Local(); version <= installed && local != nil {
			return
		}
		select {
		case <-state:
		case <-detail:
		case <-ctx.Done():
			t.Fatalf("the publisher of %s has the rules at %d and not those of the config at %d: %v", self.host, installed, version, ctx.Err())
		}
	}
}

// Ann has two verified addresses. Each site invites one, by a digest of its own.
func merge9Invites(ctx context.Context, t testing.TB, world *mergeTlsWorld, room, den *mergeTlsSite, ann *mergeTlsVisitor) *mergeTlsBrowser {
	t.Helper()
	const home, work, guest = "ann@home.example", "ann@work.example", "guest-canary-3b7d@outside.example"
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_user_auth_password (user_id, user_auth, auth_type, verified) VALUES ($1, $2, $3, true)
			ON CONFLICT (user_id, auth_type) DO UPDATE SET user_auth = EXCLUDED.user_auth, verified = true
		`, ann.userId, home, string(model.UserAuthTypeEmail)))
		server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_user_auth_sso (user_id, auth_type, auth_jwt, user_auth) VALUES ($1, $2, $3, $4)`,
			ann.userId, string(model.AuthTypeGoogle), "synthetic-jwt", work))
	})
	// no server of ours reads whom Dana invites
	world.T3().Net().Capture().Forbid("an invited person's address", []byte(guest))

	browser := world.browser(t, ann.credential, "203.0.113.90")
	login := func(site *mergeTlsSite, emails ...string) url.Values {
		t.Helper()
		query := world.login(t, browser.visit(ctx, t, site.origin+"/"), site.origin)
		want := []string{}
		for _, email := range emails {
			want = append(want, sidecar.TlsInviteHash(site.origin, email))
		}
		got := slices.Clone(query["ur_invite"])
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s invites %d digests, want those of its %d addresses", site.host, len(got), len(want))
		}
		return query
	}
	refused := func(when string, query url.Values) {
		t.Helper()
		for _, path := range []string{"/oauth/consent", "/oauth/authorize"} {
			if status, refusal := browser.ask(ctx, t, path, mergeTlsConsentRequest(query, nil), nil); status != http.StatusForbidden {
				t.Errorf("%s: %s answered %d, %s", when, path, status, refusal)
			}
		}
	}
	refused("a site that invites nobody", login(room))
	world.qualification.savesOnce(ctx, t, world.World, room.publisher.device, func(again bool) error {
		if again {
			return room.saveInvites(ctx, sidecar.TlsSignInRulesUnchanged, work, guest)
		}
		return room.saveInvites(ctx, sidecar.TlsSignInRulesSaved, work, guest)
	})
	room.follow(ctx, t)
	den.invite(ctx, t, guest)
	roomLogin, denLogin := login(room, work, guest), login(den, guest)
	refused("a site that invites others", denLogin)
	stolen := url.Values{}
	for name, values := range denLogin {
		stolen[name] = values
	}
	stolen["ur_invite"] = roomLogin["ur_invite"]
	refused("a site shown another site's invitation", stolen)
	roomLogin = browser.losesRedemption(ctx, t, roomLogin, "/", nil)
	browser.returned(t, browser.approve(ctx, t, roomLogin, nil), "/")
	requireMergeTlsServed(t, "the site that invites Ann", browser.visit(ctx, t, room.origin+"/"))

	// the other site invites her other address
	den.invite(ctx, t, home)
	if sidecar.TlsInviteHash(room.origin, home) == sidecar.TlsInviteHash(den.origin, home) {
		t.Error("two sites invite an address by one digest")
	}
	browser.returned(t, browser.approve(ctx, t, login(den, home), nil), "/")
	requireMergeTlsServed(t, "the other site once it invites Ann", browser.visit(ctx, t, den.origin+"/"))
	for _, site := range []*mergeTlsSite{room, den} {
		merge9Token(t, site, site.service.only(t, "for Ann"), ann, "required", "none")
	}

	// 64 people and no more, at the site and at the issuer
	many := []string{home}
	for len(many) < 64 {
		many = append(many, fmt.Sprintf("guest-%d@crowd.example", len(many)))
	}
	if _, err := den.publisher.device.Sidecar().SetTlsInvites(ctx, sidecar.Id(den.publisher.network.NetworkId), den.name(), append(slices.Clone(many), "one-more@crowd.example"), sidecar.SidecarActConfirmed); !errors.Is(err, sidecar.ErrTlsSignInRulesInvalid) {
		t.Errorf("a site takes 65 invitations: %v", err)
	}
	den.invite(ctx, t, many...)
	crowd := world.browser(t, ann.credential, "203.0.113.90")
	query := world.login(t, crowd.visit(ctx, t, den.origin+"/"), den.origin)
	if len(query["ur_invite"]) != 64 {
		t.Fatalf("a site of 64 invitations sends %d digests", len(query["ur_invite"]))
	}
	crowd.returned(t, crowd.approve(ctx, t, query, nil), "/")
	query.Add("ur_invite", sidecar.TlsInviteHash(den.origin, "one-more@crowd.example"))
	if status, refusal := crowd.ask(ctx, t, "/oauth/consent", mergeTlsConsentRequest(query, nil), nil); status != http.StatusBadRequest || !strings.HasPrefix(refusal, "invalid_request") {
		t.Errorf("the issuer takes 65 digests: status %d, %s", status, refusal)
	}
	return browser
}

// request carries the front's token for visitor at site, exact in every claim.
func merge9Token(t testing.TB, site *mergeTlsSite, request *mergeTlsRequest, visitor *mergeTlsVisitor, route, charge string) {
	t.Helper()
	token := request.visitor
	if token == nil {
		t.Fatalf("%s got %s with no token it trusts", site.host, request.uri)
	}
	header, _, _ := strings.Cut(request.bearer, ".")
	raw, err := base64.RawURLEncoding.DecodeString(header)
	fields := struct {
		Alg string `json:"alg"`
	}{}
	if err := errors.Join(err, json.Unmarshal(raw, &fields)); err != nil || fields.Alg != "HS256" {
		t.Errorf("%s's token is signed by %q: %v", site.host, fields.Alg, err)
	}
	if token.Issuer != site.origin || token.Audience != site.origin || token.Subject != visitor.userId.String() || token.NetworkId != visitor.networkId.String() ||
		token.ClientId != "" || token.Route != route || token.Charge != charge || token.JwtId == "" ||
		token.ExpireAt <= token.IssuedAt || int64(5*time.Minute/time.Second) < token.ExpireAt-token.IssuedAt {
		t.Errorf("%s's token for %s on %s: %+v", site.host, visitor.name, request.uri, token)
	}
}

// What a service sees of a request on each kind of route, whatever the visitor writes in it.
func merge9Headers(ctx context.Context, t testing.TB, room *mergeTlsSite, browser *mergeTlsBrowser, ann *mergeTlsVisitor) {
	t.Helper()
	anyone := room.publisher.world.browser(t, "", "203.0.113.91")
	host := strings.TrimPrefix(room.origin, "https://")
	forge := func(request *http.Request) {
		request.Header.Set("Sec-Fetch-Mode", "cors")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		request.Header.Set("Authorization", "Bearer the-callers-own")
		// written as no canonical header is
		request.Header["uR-ViSiTor"] = []string{"forged"}
		request.Header["UR-NETWORK"] = []string{"forged"}
		for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "x-forwarded-ur"} {
			request.Header[name] = []string{"for=192.0.2.99"}
		}
		request.AddCookie(&http.Cookie{Name: "theme", Value: "dark"})
	}
	for _, row := range []struct {
		path, route string
		visitor     *mergeTlsBrowser
		// whether the service learns the visitor, and gets the caller's own headers
		signedIn, own bool
	}{
		{path: "/ledger", route: "required", visitor: browser, signedIn: true},
		{path: "/news/today", route: "optional", visitor: browser, signedIn: true},
		{path: "/news/today", route: "optional", visitor: anyone},
		{path: "/open/house", route: "public", visitor: browser, own: true},
		{path: "/open/house", route: "public", visitor: anyone, own: true},
	} {
		answer, err := row.visitor.send(ctx, http.MethodGet, room.origin+row.path, forge)
		if err != nil || answer.StatusCode != http.StatusOK {
			t.Fatalf("%s, signed in %t: %v, %+v", row.path, row.signedIn, err, answer)
		}
		request := room.service.only(t, "on "+row.path)
		if row.signedIn {
			merge9Token(t, room, request, ann, row.route, "none")
		} else if want := map[bool]string{true: "the-callers-own"}[row.own]; request.bearer != want || request.visitor != nil {
			t.Errorf("%s: the service got the bearer %q, want %q", row.path, request.bearer, want)
		}
		for _, name := range []string{"Ur-Visitor", "Ur-Network"} {
			if got := request.header.Get(name) != ""; got != row.own {
				t.Errorf("%s, signed in %t: the service got %s %t, want %t", row.path, row.signedIn, name, got, row.own)
			}
		}
		if request.header.Get("Forwarded") != "" || request.header.Get("X-Forwarded-For") != "" || request.header.Get("X-Forwarded-Ur") != "" ||
			request.header.Get("X-Forwarded-Host") != host || request.header.Get("X-Forwarded-Proto") != "https" || request.host != host {
			t.Errorf("%s, signed in %t: the service got %v for %s", row.path, row.signedIn, request.header, request.host)
		}
		if cookies := strings.Join(request.header["Cookie"], ";"); !strings.Contains(cookies, "theme=dark") || strings.Contains(cookies, "__Host-ur-") {
			t.Errorf("%s, signed in %t: the service got the cookies %q", row.path, row.signedIn, cookies)
		}
	}
	// without a session a required route takes nobody, whatever they claim
	if answer, err := anyone.send(ctx, http.MethodGet, room.origin+"/ledger", forge); err != nil || answer.StatusCode != http.StatusUnauthorized {
		t.Errorf("a stranger on the required route: %v, %+v", err, answer)
	}
	room.service.requireNone(t, "from a stranger on the required route")
}

// One session on two connections, of which Ann pays for one: each has a token that says so, and keeps it.
func merge9Charge(ctx context.Context, t testing.TB, world *mergeTlsWorld, tips *mergeTlsSite, ann *mergeTlsVisitor) {
	t.Helper()
	accept := true
	paying := world.browser(t, ann.credential, "203.0.113.92")
	paying.signIn(ctx, t, tips.origin, "/", &accept)
	// her cookies on a connection from another place, which her consent does not cover
	roaming := world.browser(t, ann.credential, "198.51.100.92")
	roaming.client.Jar = paying.client.Jar
	for {
		// one of the token's minutes holds all four requests
		minute := time.Now().Unix() / 60
		tokens := map[string][]string{}
		for range 2 {
			for charge, browser := range map[string]*mergeTlsBrowser{"visitor": paying, "none": roaming} {
				requireMergeTlsServed(t, "with charge "+charge, browser.visit(ctx, t, tips.origin+"/"))
				request := tips.service.only(t, "with charge "+charge)
				merge9Token(t, tips, request, ann, "required", charge)
				tokens[charge] = append(tokens[charge], request.bearer)
			}
		}
		if time.Now().Unix()/60 != minute {
			continue
		}
		if tokens["visitor"][0] != tokens["visitor"][1] || tokens["none"][0] != tokens["none"][1] || tokens["visitor"][0] == tokens["none"][0] {
			t.Error("a session's tokens of one minute do not follow who pays")
		}
		return
	}
}

// A token no front of today makes for origin: signed as the ones before the shared key were, by a pair of its own.
func merge9Legacy(t testing.TB, bearer string) string {
	t.Helper()
	key := oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetId)
	return mergeTlsResign(t, bearer, key, key.Kid, nil)
}

// The private file a desktop hands its service the visitor key in.
func (self *mergeTlsSite) keyFile() string {
	address := strings.TrimPrefix(self.service.server.URL, "http://")
	digest := sha256.Sum256([]byte(self.name() + "\x00" + address + "\x00" + self.origin))
	return filepath.Join(self.publisher.directory, "visitor-v1", hex.EncodeToString(digest[:]), "current")
}

// The key the site's service holds now, which nothing but that file may hold: no store, wire or log of ours either.
func (self *mergeTlsSite) secret(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile(self.keyFile())
	if err != nil || len(data) != 80 {
		t.Fatalf("the handoff of %s: %d bytes, %v", self.host, len(data), err)
	}
	key := data[48:]
	self.publisher.world.T3().Net().Capture().Forbid("a visitor key", key)
	return key
}

// The desktop's private handoff: a service trusts the front that is running now, over a file nobody else could have
// written, and a front that cannot hand its key over sends the service no visitor.
func merge9Handoff(ctx context.Context, t testing.TB, world *mergeTlsWorld, room, tips *mergeTlsSite, browser *mergeTlsBrowser) {
	t.Helper()
	verify := func(site *mergeTlsSite, token string, now time.Time) error {
		service := &sidecar.TlsVisitorService{
			Directory: site.publisher.directory, Name: site.name(), LocalAddress: strings.TrimPrefix(site.service.server.URL, "http://"), Origin: site.origin,
		}
		_, err := service.VerifyVisitorToken(token, now)
		return err
	}
	visit := func(when string) *mergeTlsRequest {
		t.Helper()
		requireMergeTlsServed(t, when, browser.visit(ctx, t, room.origin+"/"))
		request := room.service.only(t, when)
		if request.visitor == nil {
			t.Fatalf("%s: the service does not trust the front's token", when)
		}
		return request
	}
	current := visit("before anything changes")
	if bytes.Equal(room.secret(t), tips.secret(t)) {
		t.Error("two sites share a visitor key")
	}
	if err := verify(room, current.bearer, time.Now()); err != nil {
		t.Fatalf("the site's own token: %v", err)
	}
	other := tips.service.token(t)
	if err := verify(tips, other, time.Unix(merge9IssuedAt(t, other), 0)); err != nil {
		t.Fatalf("the other site's own token: %v", err)
	}
	for _, row := range []struct {
		what  string
		site  *mergeTlsSite
		token string
		now   time.Time
	}{
		{what: "a token of the format before", site: room, token: merge9Legacy(t, current.bearer), now: time.Now()},
		{what: "another site's token", site: room, token: other, now: time.Unix(merge9IssuedAt(t, other), 0)},
		{what: "its token at another site", site: tips, token: current.bearer, now: time.Now()},
		{what: "an expired token", site: room, token: current.bearer, now: time.Unix(current.visitor.ExpireAt, 0)},
		{what: "a changed token", site: room, token: current.bearer[:len(current.bearer)-2] + "AA", now: time.Now()},
	} {
		if err := verify(row.site, row.token, row.now); !errors.Is(err, sidecar.ErrTlsVisitorToken) {
			t.Errorf("the service takes %s: %v", row.what, err)
		}
	}

	path := room.keyFile()
	// a file others may read, and a copy that no running front holds locked
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verify(room, current.bearer, time.Now()); err == nil {
		t.Error("the service trusts a file others may read")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verify(room, current.bearer, time.Now()); err != nil {
		t.Errorf("the file made private again: %v", err)
	}
	left, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	copied := path + ".copy"
	if err := os.WriteFile(copied, left, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(copied, path); err != nil {
		t.Fatal(err)
	}
	if err := verify(room, current.bearer, time.Now()); err == nil {
		t.Error("the service trusts a file no front holds")
	}
	// the front sees that its handoff is gone, sends nobody, and hands a new key over
	if answer := browser.visit(ctx, t, room.origin+"/"); answer.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("with its handoff replaced the front answered %d", answer.StatusCode)
	}
	room.service.requireNone(t, "with the handoff replaced")
	replaced := visit("after a new handoff")
	if err := verify(room, current.bearer, time.Now()); err == nil {
		t.Error("the service trusts a token of the key before")
	}

	// delivery withheld: the directory is not private
	withhold := func(when string) *mergeTlsRequest {
		t.Helper()
		state := filepath.Dir(filepath.Dir(room.publisher.directory))
		if err := os.Chmod(state, 0o755); err != nil {
			t.Fatal(err)
		}
		merge9Withheld(ctx, t, room, browser, when+", with its directory open to others")
		if err := os.Chmod(state, 0o700); err != nil {
			t.Fatal(err)
		}
		return visit(when + ", with its directory private again")
	}
	restored := withhold("before the site is published again")

	// the owner publishes the name again, and then the whole desktop starts again
	left, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := room.publisher.device.Sidecar().UnpublishTls(ctx, room.host, 443, sidecar.SidecarActConfirmed); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the handoff outlived the publish: %v", err)
	}
	if err := os.WriteFile(path, left, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verify(room, restored.bearer, time.Now()); err == nil {
		t.Error("the service trusts the file a front left behind")
	}
	room.republish(ctx, t)
	tokens := []string{current.bearer, replaced.bearer, restored.bearer}
	// each new front starts over: its service takes its token and none of those before, and it withholds as the first did
	begin := func(when string) {
		t.Helper()
		token := visit(when).bearer
		if err := verify(room, token, time.Now()); err != nil {
			t.Errorf("%s, the site's own token: %v", when, err)
		}
		for index, earlier := range tokens {
			if err := verify(room, earlier, time.Now()); err == nil || earlier == token {
				t.Errorf("%s, the service trusts a token of generation %d", when, index)
			}
		}
		tokens = append(tokens, token, withhold(when).bearer)
		// the key of this generation
		room.secret(t)
	}
	begin("after the site is published again")
	room.publisher.restart(ctx, t)
	begin("after the desktop started again")
}

// When token was made, by its own claims.
func merge9IssuedAt(t testing.TB, token string) int64 {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatal("the site's bearer is no token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	claims := &sidecar.TlsVisitorToken{}
	if err := errors.Join(err, json.Unmarshal(raw, claims)); err != nil {
		t.Fatal(err)
	}
	return claims.IssuedAt
}

// The front cannot tell the service who a visitor is: it sends no signed-in request, and strangers still read what
// anyone may.
func merge9Withheld(ctx context.Context, t testing.TB, room *mergeTlsSite, browser *mergeTlsBrowser, when string) {
	t.Helper()
	for _, path := range []string{"/", "/news"} {
		if answer := browser.visit(ctx, t, room.origin+path); answer.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s: %s answered %d", when, path, answer.StatusCode)
		}
	}
	room.service.requireNone(t, when)
	answer := room.publisher.world.browser(t, "", "203.0.113.93").visit(ctx, t, room.origin+"/news")
	if answer.StatusCode != http.StatusOK {
		t.Errorf("%s: a stranger's optional visit answered %d", when, answer.StatusCode)
	}
	if request := room.service.only(t, when); request.bearer != "" {
		t.Errorf("%s: a stranger's optional visit carried a bearer", when)
	}
}

// An app that serves its name itself: its listener is the only one that can read its tokens.
func merge9Listener(ctx context.Context, t testing.TB, world *mergeTlsWorld, dana *mergeTlsPublisher, tips *mergeTlsSite, ann *mergeTlsVisitor) {
	t.Helper()
	origin := strings.Replace(tips.origin, "https://tips.", "https://app.", 1)
	type visit struct {
		bearer  string
		visitor *sidecar.TlsVisitorToken
	}
	listen := func() (*sidecar.TlsListener, chan *visit, func()) {
		t.Helper()
		listener, err := dana.device.Sidecar().ListenTls(ctx, "tls/443/app", nil)
		if err != nil {
			t.Fatalf("serve the app's name: %v", err)
		}
		visits := make(chan *visit, 16)
		app := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			visitor, err := listener.VerifyVisitorToken(origin, bearer, time.Now())
			if err != nil {
				http.Error(w, "no visitor", http.StatusForbidden)
				return
			}
			visits <- &visit{bearer: bearer, visitor: visitor}
			io.WriteString(w, mergeTlsSecret)
		})}
		go app.Serve(listener)
		return listener, visits, func() {
			app.Close()
			listener.Close()
		}
	}
	listener, visits, end := listen()
	site := &mergeTlsSite{publisher: dana, host: "app", origin: origin}
	dana.await(ctx, t, site)
	browser := world.browser(t, ann.credential, "203.0.113.94")
	browser.signIn(ctx, t, origin, "/", nil)
	requireMergeTlsServed(t, "the app's own listener", browser.visit(ctx, t, origin+"/"))
	first := <-visits
	merge9Token(t, site, &mergeTlsRequest{uri: "/", bearer: first.bearer, visitor: first.visitor}, ann, "required", "none")
	other := tips.service.token(t)
	refuse := func(when string, listener *sidecar.TlsListener, token string, now time.Time) {
		t.Helper()
		if _, err := listener.VerifyVisitorToken(origin, token, now); !errors.Is(err, sidecar.ErrTlsVisitorToken) {
			t.Errorf("the app takes %s: %v", when, err)
		}
	}
	refuse("a token of the format before", listener, merge9Legacy(t, first.bearer), time.Now())
	refuse("another site's token", listener, other, time.Unix(merge9IssuedAt(t, other), 0))
	refuse("an expired token", listener, first.bearer, time.Unix(first.visitor.ExpireAt, 0))
	if _, err := listener.VerifyVisitorToken(tips.origin, first.bearer, time.Now()); err == nil {
		t.Error("the app reads its token as another site's")
	}
	end()
	refuse("a token once it closed", listener, first.bearer, time.Now())

	listener, visits, end = listen()
	defer end()
	dana.await(ctx, t, site)
	browser.reconnect()
	requireMergeTlsServed(t, "the app started again", browser.visit(ctx, t, origin+"/"))
	second := <-visits
	merge9Token(t, site, &mergeTlsRequest{uri: "/", bearer: second.bearer, visitor: second.visitor}, ann, "required", "none")
	refuse("a token of its run before", listener, first.bearer, time.Now())
}

// The members' sites, on cookies an earlier front left and answers that name no user: nobody passes without one, and
// the service then learns the user, never the membership.
func merge9Members(ctx context.Context, t testing.TB, world *mergeTlsWorld, dana *mergeTlsPublisher, desk, safe *mergeTlsSite, cleo *WorldTeamMember, device *sidecart3.T3Device) {
	t.Helper()
	visitor := world.account(ctx, t, "cleo", cleo.UserId, dana.network.NetworkId)
	if server.Id(cleo.MemberId) == cleo.UserId {
		t.Fatal("Cleo's membership has her user's id, so the case proves nothing")
	}
	vouching := device.Sidecar().Identity().SidecarId
	binds := mergeTlsBinds(t, "")
	now := time.Now()
	for _, row := range []struct {
		site   *mergeTlsSite
		device sidecar.Id
	}{{site: desk}, {site: safe, device: vouching}} {
		cookies, err := dana.device.Sidecar().TlsEarlierCookiesForTest(row.site.origin, cleo.MemberId, row.device, now, now.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		for name, cookie := range map[string]*http.Cookie{"a first version's session": cookies.SessionV1, "a session that names no user": cookies.SessionV2} {
			for _, path := range []string{"/ledger", "/news"} {
				browser := world.browser(t, visitor.credential, "203.0.113.95")
				when := fmt.Sprintf("%s at %s%s", name, row.site.host, path)
				answer, err := browser.send(ctx, http.MethodGet, row.site.origin+path, func(request *http.Request) {
					mergeTlsNavigation("none")(request)
					request.AddCookie(cookie)
				})
				if err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				world.login(t, answer, row.site.origin)
				answer, err = browser.send(ctx, http.MethodGet, row.site.origin+path, func(request *http.Request) {
					request.Header.Set("Sec-Fetch-Mode", "cors")
					request.Header.Set("Sec-Fetch-Site", "same-origin")
					request.AddCookie(cookie)
				})
				if err != nil || answer.StatusCode != http.StatusUnauthorized {
					t.Errorf("%s, by a script: %v, %+v", when, err, answer)
				}
				row.site.service.requireNone(t, "on "+when)
			}
		}
		// the issuer's answer names the member and no user
		browser, accept := world.browser(t, visitor.credential, "203.0.113.95"), true
		login := world.login(t, browser.visit(ctx, t, row.site.origin+"/ledger"), row.site.origin)
		id := world.signers[len(world.signers)-1]
		world.issued.forgeNext(func(tokens *mergeTlsTokens) {
			tokens.IdToken = mergeTlsResign(t, tokens.IdToken, id, id.Kid, func(claims map[string]any) { delete(claims, "ur_user_id") })
		})
		answer := browser.approve(ctx, t, login, &accept)
		if answer.StatusCode < 400 || slices.ContainsFunc(answer.Cookies(), func(cookie *http.Cookie) bool {
			return cookie.Value != "" && (strings.HasPrefix(cookie.Name, "__Host-ur-session") || cookie.Name == "__Host-ur-device-pre")
		}) {
			t.Errorf("%s: an answer that names no user signs in: status %d, %v", row.site.host, answer.StatusCode, answer.Header["Set-Cookie"])
		}
		row.site.service.requireNone(t, "on an answer that names no user")
		if row.device == (sidecar.Id{}) {
			continue
		}
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			answer, err := browser.send(ctx, method, row.site.origin+"/.well-known/ur/device", func(request *http.Request) {
				request.Header.Set("Sec-Fetch-Site", "same-origin")
				request.Header.Set("Origin", row.site.origin)
				request.AddCookie(cookies.DeviceStepV1)
			})
			if err != nil || answer.StatusCode != http.StatusForbidden {
				t.Errorf("%s of a device step that names no user: %v, %+v", method, err, answer)
			}
		}
		row.site.service.requireNone(t, "on a device step that names no user")
	}
	if count := mergeTlsBinds(t, "") - binds; count != 0 {
		t.Errorf("visitors with no user bound %d connections", count)
	}

	// she signs in again, and each service learns her user. The first answer is signed again as the ones refused above
	// were, with every claim it had, so the missing user alone refused those.
	accept := true
	browser := world.browser(t, visitor.credential, "203.0.113.95")
	id := world.signers[len(world.signers)-1]
	world.issued.forgeNext(func(tokens *mergeTlsTokens) {
		tokens.IdToken = mergeTlsResign(t, tokens.IdToken, id, id.Kid, nil)
	})
	browser.signIn(ctx, t, desk.origin, "/ledger", &accept)
	requireMergeTlsServed(t, "Cleo at the members' site", browser.visit(ctx, t, desk.origin+"/ledger"))
	merge9Token(t, desk, desk.service.only(t, "for Cleo"), visitor, "required", "visitor")
	merge9DeviceStep(ctx, t, world, safe, browser, device)
	requireMergeTlsServed(t, "Cleo at the site that asks her device", browser.visit(ctx, t, safe.origin+"/ledger"))
	merge9Token(t, safe, safe.service.only(t, "for Cleo"), visitor, "required", "visitor")
	for _, request := range slices.Concat(desk.service.every(), safe.service.every()) {
		if request.visitor != nil && request.visitor.Subject == cleo.MemberId.String() {
			t.Error("a service was told Cleo's membership as its visitor")
		}
	}
}

// Signs in at a site that asks the member's own device to vouch for the sign-in.
func merge9DeviceStep(ctx context.Context, t testing.TB, world *mergeTlsWorld, safe *mergeTlsSite, browser *mergeTlsBrowser, device *sidecart3.T3Device) {
	t.Helper()
	const step = "/.well-known/ur/device"
	accept := true
	login := world.login(t, browser.visit(ctx, t, safe.origin+"/ledger"), safe.origin)
	if answer := browser.approve(ctx, t, login, &accept); answer.StatusCode != http.StatusFound || answer.Header.Get("Location") != step {
		t.Fatalf("the callback did not ask for the device: status %d to %q", answer.StatusCode, answer.Header.Get("Location"))
	}
	if answer := browser.fetch(ctx, t, safe.origin+"/ledger"); answer.StatusCode != http.StatusUnauthorized {
		t.Errorf("before the device vouched the site answered %d", answer.StatusCode)
	}
	challenge := struct {
		Origin string `json:"origin"`
		Nonce  string `json:"nonce"`
	}{}
	answer := browser.fetch(ctx, t, safe.origin+step)
	if err := json.Unmarshal(answer.body, &challenge); err != nil || answer.StatusCode != http.StatusOK || challenge.Origin != safe.origin {
		t.Fatalf("the device step's challenge: status %d, %s", answer.StatusCode, answer.body)
	}
	nonce, err := base64.RawURLEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	statement, err := device.Sidecar().SignTlsEdgeLogin(safe.origin, nonce)
	if err != nil {
		t.Fatalf("Cleo's device vouches: %v", err)
	}
	form := []byte(url.Values{"s": {base64.RawURLEncoding.EncodeToString(statement)}}.Encode())
	posted, err := browser.send(ctx, http.MethodPost, safe.origin+step, func(request *http.Request) {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Origin", safe.origin)
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Body, request.ContentLength = io.NopCloser(bytes.NewReader(form)), int64(len(form))
	})
	if err != nil || posted.StatusCode != http.StatusSeeOther || posted.Header.Get("Location") != "/ledger" {
		t.Fatalf("the device's statement: %v, %+v", err, posted)
	}
}

// No key a service trusts is anywhere a visitor, a service or the issuer's readers look, and the issuer's own keys do
// their own work alone.
func merge9Secrets(ctx context.Context, t testing.TB, world *mergeTlsWorld, sites map[string]*mergeTlsSite) {
	t.Helper()
	anyone := world.browser(t, "", "203.0.113.96")
	forwarded := []byte{}
	secrets := map[string][]byte{}
	for host, site := range sites {
		for _, visit := range []*mergeTlsAnswer{anyone.visit(ctx, t, site.origin+"/.well-known/ur/jwks.json"), anyone.fetch(ctx, t, site.origin+"/.well-known/ur/jwks.json")} {
			if visit.StatusCode != http.StatusNotFound || bytes.Contains(visit.body, []byte("keys")) {
				t.Errorf("%s publishes a visitor key set: status %d", host, visit.StatusCode)
			}
		}
		site.service.requireNone(t, "for a visitor key set")
		for _, request := range site.service.every() {
			forwarded = fmt.Appendf(forwarded, "%s %v\n", request.uri, request.header)
		}
	}
	// the sites a visitor signed in to since the desktop started
	for _, host := range []string{"room", "desk", "safe"} {
		secrets[host] = sites[host].secret(t)
	}
	answered := world.answered()
	for host, secret := range secrets {
		for form, text := range map[string]string{"raw": string(secret), "base64url": base64.RawURLEncoding.EncodeToString(secret), "base64": base64.RawStdEncoding.EncodeToString(secret), "hex": hex.EncodeToString(secret)} {
			if bytes.Contains(answered, []byte(text)) || bytes.Contains(forwarded, []byte(text)) {
				t.Errorf("the visitor key of %s left its file, in %s", host, form)
			}
		}
	}

	// the ID token's key set and the charge grant's
	answer := anyone.fetch(ctx, t, world.issuer.ResolveReference(&url.URL{Path: "/.well-known/ur/id-jwks.json"}).String())
	document := &oauth.PublicJwksDocument{}
	if err := json.Unmarshal(answer.body, document); err != nil || answer.StatusCode != http.StatusOK || len(document.Keys) != 1 {
		t.Fatalf("the issuer's ID keys: status %d, %v", answer.StatusCode, err)
	}
	if kid := mergeTlsKid(t, world.issued.last(t).IdToken); document.Keys[0].Kid != kid || kid == world.charge.Kid {
		t.Errorf("the ID token is signed under %s, and the issuer lists %s", kid, document.Keys[0].Kid)
	}
	keys, err := world.mount.load()
	if err != nil {
		t.Fatal(err)
	}
	grant := world.issued.last(t).ChargeGrant
	if claims, err := sidecar.ParseTlsChargeGrant(grant, keys, nil); err != nil || claims.Issuer != oauth.Issuer() {
		t.Errorf("the charge grant does not verify under the charge keys: %v", err)
	}
	if _, err := sidecar.ParseTlsChargeGrant(world.issued.last(t).IdToken, keys, nil); err == nil {
		t.Error("an ID token passes for a charge grant")
	}
	if _, err := sidecar.ParseTlsChargeGrantKeys(answer.body); err == nil {
		t.Error("the edge takes the ID keys for charge keys")
	}
}
