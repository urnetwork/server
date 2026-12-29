//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Who a visitor may be charged by: the site's own published terms, under a key of the issuer's charge set.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// MERGE-10: Dana's network keeps its publishes where the issuer reads them, so no address her visitors are sent with
// says otherwise what they pay; Sam's and Bea's Community networks keep their logs at home, and their fronts say it.
// The issuer then changes the key it signs a visitor's consent with, and every consent goes on binding as long as its
// key is listed and it has not run out, and nothing else the issuer signs ever binds.
func TestE2eUserMerge10(t *testing.T) {
	runMergeTls(t, "MERGE-10", 2, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		dana := world.owner(ctx, t, "dana",
			mergeTlsRule("tips", sidecar.TlsPublishAudienceAccounts, `"visitor_pays":"ask"`),
			mergeTlsRule("paid", sidecar.TlsPublishAudienceAccounts, `"visitor_pays":"required"`),
			mergeTlsRule("free", sidecar.TlsPublishAudienceAccounts))
		tips := dana.publish(ctx, t, &sidecar.TlsPublishSettings{Host: "tips", SignIn: true, VisitorPays: "ask"})
		paid := dana.publish(ctx, t, &sidecar.TlsPublishSettings{Host: "paid", SignIn: true, VisitorPays: "required"})
		free := dana.publish(ctx, t, &sidecar.TlsPublishSettings{Host: "free", SignIn: true})
		ann := world.visitor(ctx, t, "ann", 1024*1024*1024*1024)

		merge10Stored(ctx, t, world, tips, paid, free, ann)
		merge10Community(ctx, t, world)
		merge10Keys(ctx, t, world, tips, paid, ann)
	})
}

// login with hint in place of what the front says its visitors pay, "" for none.
func merge10Hint(login url.Values, hint string) url.Values {
	changed := url.Values{}
	for name, values := range login {
		changed[name] = values
	}
	if changed.Del("ur_visitor_pays"); hint != "" {
		changed.Set("ur_visitor_pays", hint)
	}
	return changed
}

// A site whose publish the issuer reads: every hint, the front's own among them, changes nothing, on the first consent
// and on the renewals after it.
func merge10Stored(ctx context.Context, t testing.TB, world *mergeTlsWorld, tips, paid, free *mergeTlsSite, ann *mergeTlsVisitor) {
	t.Helper()
	for _, row := range []struct {
		site *mergeTlsSite
		// what its publish says, and the hints that say otherwise
		stored string
		hints  []string
	}{
		{site: tips, stored: "ask", hints: []string{"required", "", "off"}},
		{site: paid, stored: "required", hints: []string{"ask", "", "off"}},
		{site: free, stored: "", hints: []string{"required", "ask"}},
	} {
		browser := world.browser(t, ann.credential, "203.0.113.60")
		login := world.login(t, browser.visit(ctx, t, row.site.origin+"/"), row.site.origin)
		if stated := login["ur_visitor_pays"]; strings.Join(stated, ",") != row.stored {
			t.Errorf("the front of %s states %q for what its visitors pay, want %q", row.site.host, stated, row.stored)
		}
		for _, hint := range row.hints {
			hinted := merge10Hint(login, hint)
			if shown := browser.consent(ctx, t, hinted); shown.VisitorPays != row.stored || !shown.ConsentRequired {
				t.Errorf("%s with the hint %q: the consent page shows %+v", row.site.host, hint, shown)
			}
			// the condition of entry is the stored one too
			refuse := false
			status, refusal := browser.ask(ctx, t, "/oauth/authorize", mergeTlsConsentRequest(hinted, &refuse), nil)
			if entered := status == http.StatusOK; entered == (row.stored == "required") {
				t.Errorf("%s with the hint %q, refusing to pay: status %d, %s", row.site.host, hint, status, refusal)
			}
		}
		if row.stored == "" {
			accept, hinted := true, merge10Hint(login, "required")
			if status, refusal := browser.ask(ctx, t, "/oauth/authorize", mergeTlsConsentRequest(hinted, &accept), nil); status != http.StatusBadRequest || !strings.HasPrefix(refusal, "invalid_request") {
				t.Errorf("paying at %s, which asks nothing: status %d, %s", row.site.host, status, refusal)
			}
			browser.returned(t, browser.approve(ctx, t, hinted, nil), "/")
			if world.issued.last(t).ChargeGrant != "" {
				t.Errorf("%s asks nothing of its visitors, and a hint got it a charge grant", row.site.host)
			}
			requireMergeTlsServed(t, row.site.host, browser.visit(ctx, t, row.site.origin+"/"))
			if request := row.site.service.only(t, "for Ann"); request.visitor == nil || request.visitor.Charge != "none" {
				t.Errorf("%s was told %+v", row.site.host, request.visitor)
			}
			continue
		}

		accept := true
		if row.site == tips {
			browser.losesConsent(ctx, t, ann, merge10Hint(login, row.hints[0]), &accept)
		} else {
			browser.returned(t, browser.approve(ctx, t, merge10Hint(login, row.hints[0]), &accept), "/")
		}
		first := mergeTlsGrant(t, world.issued.last(t).ChargeGrant)
		if first.VisitorPays != row.stored {
			t.Errorf("%s: the grant says %q, want %q", row.site.host, first.VisitorPays, row.stored)
		}
		requireMergeTlsServed(t, row.site.host, browser.visit(ctx, t, row.site.origin+"/"))
		if request := row.site.service.only(t, "for Ann"); request.visitor == nil || request.visitor.Charge != "visitor" {
			t.Errorf("%s was told %+v", row.site.host, request.visitor)
		}
		for _, hint := range row.hints {
			// a later sign-in of the remembered visitor, which nothing asks again
			renewal := world.browser(t, ann.credential, "203.0.113.60")
			login := merge10Hint(world.login(t, renewal.visit(ctx, t, row.site.origin+"/"), row.site.origin), hint)
			if shown := renewal.consent(ctx, t, login); shown.ConsentRequired || shown.VisitorPays != row.stored {
				t.Errorf("%s renewed with the hint %q: the consent page shows %+v", row.site.host, hint, shown)
			}
			renewal.returned(t, renewal.approve(ctx, t, login, nil), "/")
			grant := mergeTlsGrant(t, world.issued.last(t).ChargeGrant)
			if grant.VisitorPays != row.stored || grant.GrantId != first.GrantId || grant.ExpireAt < first.ExpireAt {
				t.Errorf("%s renewed with the hint %q: %+v, first %+v", row.site.host, hint, grant, first)
			}
		}
	}
}

// Publishes host from a Community network of name's, as they let their desktop from their phone, and answers the site
// with its owner's account and the client that reads its log. Community publishes one name, and none without such a yes.
func merge10CommunitySite(ctx context.Context, t testing.TB, world *mergeTlsWorld, name string, publish *sidecar.TlsPublishSettings) (*mergeTlsSite, *mergeTlsVisitor, *sidecar.ConfigClient) {
	t.Helper()
	settings := world.T3().Settings()
	store := settings.NetworkStore
	defer func() { settings.NetworkStore = store }()
	settings.NetworkStore = sidecart3.T3WorldStoreLocal
	network, err := world.AddNetworkBeforeMove(ctx, name, 2, world.configure)
	if err != nil {
		t.Fatal(err)
	}
	world.admit(ctx, t, network)
	if _, err := world.SaveAclPolicy(ctx, network, network.Owner(), mergeTlsRequests(t, "autogroup:self", publish.Host)); err != nil {
		t.Fatal(err)
	}
	publisher, service := world.publisher(ctx, t, network, network.Owner()), startMergeTlsService(t)
	publish.Target = strings.TrimPrefix(service.server.URL, "http://")
	var pending *sidecar.ApprovalPendingError
	if result, err := network.Owner().Sidecar().PublishTls(ctx, publish); result != nil || !errors.As(err, &pending) {
		t.Fatalf("%s is published with nobody's approval: %+v, %v", publish.Host, result, err)
	}
	publish.Decision = approveUserPay6Publish(ctx, t, network, pending.ApprovalId, publish.Host, protocol.AclAudience_ACL_AUDIENCE_MEMBERS, publish.Audience)
	result, err := publisher.publishTls(ctx, publish)
	if err != nil {
		t.Fatalf("publish %s once approved: %v", publish.Host, err)
	}
	// the two devices, and the one grant the phone's yes made
	names := map[sidecar.Id]string{network.Clients[0].Sidecar().Identity().SidecarId: "desktop", network.Clients[1].Sidecar().Identity().SidecarId: "phone"}
	client := network.Owner().Follower().Client()
	record := world.keepsRecord(name+"'s network", client, names)
	record.Holds("sidecar_admit", "by desktop")
	record.Holds("grant_activate", "by desktop")
	return publisher.serve(ctx, t, publish, result, service), world.account(ctx, t, name, network.OwnerUserId, network.NetworkId), client
}

// Leaves api with nothing of owner's network's log, as once their own app has brought it home: api's record that it did, and
// no head row. client reads the log to its end first, for the network's record at the close.
func merge10LogGoesHome(ctx context.Context, t testing.TB, world *mergeTlsWorld, owner *mergeTlsVisitor, client *sidecar.ConfigClient) {
	t.Helper()
	if err := world.closing.logLeaves(ctx, client); err != nil {
		t.Fatalf("read %s's log to its end: %v", owner.name, err)
	}
	if moved, err := model.SetNetworkLogMoved(ctx, owner.networkId, server.NowUtc()); err != nil || !moved {
		t.Fatalf("%s's log is recorded as brought home %t: %v", owner.name, moved, err)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, owner.networkId))
	})
	if local, headed, err := model.NetworkLogLocal(ctx, owner.networkId); err != nil || !local || headed {
		t.Fatalf("%s's log is local %t, with a head row at api %t: %v", owner.name, local, headed, err)
	}
}

// Networks whose logs are in their owners' own stores: the word of each front is all the issuer has.
func merge10Community(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
	t.Helper()
	home, sam, samLog := merge10CommunitySite(ctx, t, world, "sam", &sidecar.TlsPublishSettings{Host: "home", SignIn: true, Audience: sidecar.TlsPublishAudienceMembers, VisitorPays: "required"})
	shed, bea, beaLog := merge10CommunitySite(ctx, t, world, "bea", &sidecar.TlsPublishSettings{Host: "shed", SignIn: true, Audience: sidecar.TlsPublishAudienceMembers})
	// both published while our servers still held their logs, which stay there until the person brings them home (owner
	// decisions 1188 and 1493). Sam and Bea do now
	merge10LogGoesHome(ctx, t, world, sam, samLog)
	merge10LogGoesHome(ctx, t, world, bea, beaLog)

	browser := world.browser(t, sam.credential, "203.0.113.70")
	login := world.login(t, browser.visit(ctx, t, home.origin+"/"), home.origin)
	if stated := login["ur_visitor_pays"]; strings.Join(stated, ",") != "required" {
		t.Fatalf("Sam's front states %q for what its visitors pay", stated)
	}
	if shown := browser.consent(ctx, t, login); shown.VisitorPays != "required" || !shown.ConsentRequired || shown.EdgeAudience != oauth.EdgeAudienceMembers {
		t.Fatalf("the consent page of Sam's site shows %+v", shown)
	}
	refuse, accept := false, true
	if status, refusal := browser.ask(ctx, t, "/oauth/authorize", mergeTlsConsentRequest(login, &refuse), nil); status != http.StatusForbidden || !strings.HasPrefix(refusal, "accept_charge_required") {
		t.Errorf("entering Sam's site without paying: status %d, %s", status, refusal)
	}
	if status, refusal := browser.ask(ctx, t, "/oauth/consent", mergeTlsConsentRequest(merge10Hint(login, "off"), nil), nil); status != http.StatusBadRequest || !strings.HasPrefix(refusal, "invalid_request") {
		t.Errorf("a hint no front writes: status %d, %s", status, refusal)
	}
	login = browser.losesRedemption(ctx, t, login, "/", &accept)
	browser.returned(t, browser.approve(ctx, t, login, &accept), "/")
	if kept := sam.grants(ctx); len(kept) != 1 {
		t.Errorf("Sam's one consent keeps the grants %v", kept)
	}
	if grant := mergeTlsGrant(t, world.issued.last(t).ChargeGrant); grant.VisitorPays != "required" || grant.NetworkId != sidecar.Id(sam.networkId) || grant.EndpointNetworkId != sidecar.Id(sam.networkId) {
		t.Errorf("the grant at Sam's site: %+v", grant)
	}
	requireMergeTlsServed(t, "Sam's site", browser.visit(ctx, t, home.origin+"/"))
	if request := home.service.only(t, "for Sam"); request.visitor == nil || request.visitor.Charge != "visitor" || request.visitor.Subject != sam.userId.String() {
		t.Errorf("Sam's site was told %+v", request.visitor)
	}

	// with payment off the front says nothing, and nothing is asked
	browser = world.browser(t, bea.credential, "203.0.113.71")
	login = world.login(t, browser.visit(ctx, t, shed.origin+"/"), shed.origin)
	if login.Has("ur_visitor_pays") {
		t.Errorf("a front whose visitors pay nothing states %q", login["ur_visitor_pays"])
	}
	if shown := browser.consent(ctx, t, login); shown.VisitorPays != "" || shown.ConsentRequired {
		t.Errorf("the consent page of Bea's site shows %+v", shown)
	}
	browser.returned(t, browser.approve(ctx, t, login, nil), "/")
	if world.issued.last(t).ChargeGrant != "" {
		t.Error("a site whose visitors pay nothing got a charge grant")
	}
	requireMergeTlsServed(t, "Bea's site", browser.visit(ctx, t, shed.origin+"/"))
	if request := shed.service.only(t, "for Bea"); request.visitor == nil || request.visitor.Charge != "none" {
		t.Errorf("Bea's site was told %+v", request.visitor)
	}
}

// Changes the issuer's charge key as an operator does: the successor is listed and mounted, then signs, then stands
// alone.
func merge10Keys(ctx context.Context, t testing.TB, world *mergeTlsWorld, tips, paid *mergeTlsSite, ann *mergeTlsVisitor) {
	t.Helper()
	accept := true
	// a browser whose session holds the grant the issuer answers, or forge's in its place
	signIn := func(forge func(grant string) string) *mergeTlsBrowser {
		t.Helper()
		browser := world.browser(t, ann.credential, "203.0.113.80")
		if forge != nil {
			world.issued.forgeNext(func(tokens *mergeTlsTokens) { tokens.ChargeGrant = forge(tokens.ChargeGrant) })
		}
		browser.signIn(ctx, t, tips.origin, "/", &accept)
		return browser
	}
	// who pays for browser's next connection
	requirePayer := func(when string, browser *mergeTlsBrowser, want string) {
		t.Helper()
		refused := mergeTlsBinds(t, "bad_grant")
		browser.reconnect()
		requireMergeTlsServed(t, when, browser.visit(ctx, t, tips.origin+"/"))
		if request := tips.service.only(t, when); request.visitor == nil || request.visitor.Charge != want {
			t.Errorf("%s: the site was told %+v, want charge %s", when, request.visitor, want)
		}
		if count := mergeTlsBinds(t, "bad_grant") - refused; (count == 0) != (want == "visitor") {
			t.Errorf("%s: the edge refused %d grants", when, count)
		}
	}
	mount := func(keys ...*oauth.SignerKey) {
		t.Helper()
		world.signCharges(keys...)
		world.mountCharges(t)
		world.mount.awaitLoaded(ctx, t)
	}
	current, successor := world.charge, oauth.Testing_NewSignerKeyPair(oauth.SignerKeySetCharge)
	early := signIn(nil)
	if kid := mergeTlsKid(t, world.issued.last(t).ChargeGrant); kid != current.Kid {
		t.Fatalf("the issuer signs with %s, want %s", kid, current.Kid)
	}
	requirePayer("under the first key", early, "visitor")
	ahead := signIn(func(grant string) string { return mergeTlsResign(t, grant, successor, successor.Kid, nil) })
	requirePayer("under a key nothing lists", ahead, "none")

	mount(current, successor)
	requirePayer("under the successor once it is mounted", ahead, "visitor")
	requirePayer("under the first key beside its successor", early, "visitor")
	signIn(nil)
	if kid := mergeTlsKid(t, world.issued.last(t).ChargeGrant); kid != current.Kid {
		t.Errorf("before its promotion the issuer signs with %s", kid)
	}

	mount(successor, current)
	late := signIn(nil)
	if kid := mergeTlsKid(t, world.issued.last(t).ChargeGrant); kid != successor.Kid {
		t.Errorf("after its promotion the issuer signs with %s", kid)
	}
	requirePayer("under the promoted key", late, "visitor")
	requirePayer("under the replaced key", early, "visitor")

	mount(successor)
	// the connection it bound while the key was listed goes on
	if answer := early.visit(ctx, t, tips.origin+"/"); !answer.reused {
		t.Error("the edge dropped a bound connection as its key left the mount")
	} else if request := tips.service.only(t, "on the bound connection"); request.visitor == nil || request.visitor.Charge != "visitor" {
		t.Errorf("on the connection bound under the retired key the site was told %+v", request.visitor)
	}
	tips.service.take()
	requirePayer("under the retired key", early, "none")
	requirePayer("under the only key", late, "visitor")

	// no other key of the issuer's binds, under its own name or a charge key's
	for _, other := range world.signers {
		for _, kid := range []string{other.Kid, successor.Kid} {
			browser := signIn(func(grant string) string { return mergeTlsResign(t, grant, other, kid, nil) })
			requirePayer("under the issuer's "+string(other.Set)+" key as "+kid, browser, "none")
		}
	}

	// a consent that ran out before it came, and one that runs out on an open connection
	past := signIn(func(grant string) string {
		return mergeTlsResign(t, grant, successor, successor.Kid, func(claims map[string]any) {
			claims["iat"], claims["exp"] = time.Now().Add(-time.Hour).Unix(), time.Now().Add(-time.Minute).Unix()
		})
	})
	requirePayer("under a consent that ran out", past, "none")
	expireTime := time.Time{}
	browser := world.browser(t, ann.credential, "203.0.113.80")
	world.issued.forgeNext(func(tokens *mergeTlsTokens) {
		expireTime = time.Now().Add(10 * time.Second).Truncate(time.Second)
		tokens.ChargeGrant = mergeTlsResign(t, tokens.ChargeGrant, successor, successor.Kid, func(claims map[string]any) {
			claims["exp"] = expireTime.Unix()
		})
	})
	browser.signIn(ctx, t, paid.origin, "/", &accept)
	requireMergeTlsServed(t, "before the consent runs out", browser.visit(ctx, t, paid.origin+"/"))
	if request := paid.service.only(t, "before the consent runs out"); request.visitor == nil || request.visitor.Charge != "visitor" {
		t.Errorf("before the consent runs out the site was told %+v", request.visitor)
	}
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := dnsCertsRetry(waitCtx, 500*time.Millisecond, func() error {
		answer, err := browser.send(waitCtx, http.MethodGet, paid.origin+"/", mergeTlsNavigation("none"))
		if err != nil {
			return err
		}
		if answer.StatusCode != http.StatusServiceUnavailable {
			return fmt.Errorf("the site answered %d", answer.StatusCode)
		}
		return nil
	}); err != nil {
		t.Fatalf("a consent that ran out still opens the site: %v", err)
	}
	if time.Now().Before(expireTime) {
		t.Errorf("the site closed before the consent ran out at %s", expireTime)
	}
	paid.service.take()
	merge11RequireUnavailable(t, "after the consent ran out", browser.visit(ctx, t, paid.origin+"/"))
	paid.service.requireNone(t, "after the consent ran out")
}
