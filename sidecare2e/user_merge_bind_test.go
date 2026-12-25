//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A visitor pays for one connection of one session, from the address they consented at.
package sidecare2e

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/tlsedgeservice"
)

// MERGE-11: Dana runs two sites, one whose visitors must pay for their own data and one that asks them to. Ann pays
// from the address she signed in at, over IPv4 and over IPv6, and nobody else's session rides on what she pays for.
// From another address family the asking site pays for her and the other stays shut, as it does with an empty balance,
// an edge that does not answer and an answer the front does not know.
func TestE2eUserMerge11(t *testing.T) {
	runMergeTls(t, "MERGE-11", 2, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		dana := world.owner(ctx, t, "dana",
			mergeTlsRule("paid", sidecar.TlsPublishAudienceAccounts, `"visitor_pays":"required"`),
			mergeTlsRule("tips", sidecar.TlsPublishAudienceAccounts, `"visitor_pays":"ask"`))
		paid := dana.publish(ctx, t, &sidecar.TlsPublishSettings{Host: "paid", SignIn: true, VisitorPays: "required"})
		tips := dana.publish(ctx, t, &sidecar.TlsPublishSettings{Host: "tips", SignIn: true, VisitorPays: "ask"})
		ann := world.visitor(ctx, t, "ann", 1024*1024*1024*1024)
		bob := world.visitor(ctx, t, "bob", 1024*1024*1024*1024)

		merge11SamePrefix(ctx, t, world, paid, ann, bob)
		merge11OtherFamily(ctx, t, world, paid, tips, ann)
		merge11NoAnswer(ctx, t, world, paid, tips, ann)
		merge11EmptyBalance(ctx, t, world, paid)
	})
}

// Binds a connection in the prefix the visitor signed in from, of each family, which no other session may use.
func merge11SamePrefix(ctx context.Context, t testing.TB, world *mergeTlsWorld, paid *mergeTlsSite, ann, bob *mergeTlsVisitor) {
	t.Helper()
	accept := true
	for _, place := range []struct {
		family string
		// where the sign-in and the site's connection come from, and the prefix that covers both
		signIn, site, prefix string
	}{
		{family: "IPv4", signIn: "203.0.113.20", site: "203.0.113.20", prefix: "203.0.113.20/32"},
		{family: "IPv6", signIn: "2001:db8:20:1::20", site: "2001:db8:20:1:9:8:7:6", prefix: "2001:db8:20:1::/64"},
	} {
		browser := world.browser(t, ann.credential, place.site)
		browser.issuerSource = netip.MustParseAddr(place.signIn)
		bound := mergeTlsBinds(t, "bound")
		if shown := browser.signIn(ctx, t, paid.origin, "/first", &accept); shown.VisitorPays != "required" || shown.AcceptChargeUnavailable || shown.EdgeAudience != sidecar.TlsPublishAudienceAccounts {
			t.Fatalf("%s: the consent page shows %+v", place.family, shown)
		}
		grant := mergeTlsGrant(t, world.issued.last(t).ChargeGrant)
		if grant.Prefix != place.prefix || grant.NetworkId != sidecar.Id(ann.networkId) || grant.Host != strings.TrimPrefix(paid.origin, "https://") {
			t.Fatalf("%s: the grant names prefix %s, network %s and host %s", place.family, grant.Prefix, grant.NetworkId, grant.Host)
		}
		paid.service.requireNone(t, "before the sign-in ended")
		binds := browser.losesBind(ctx, t, paid, "/first")
		for _, path := range []string{"/first", "/second"} {
			requireMergeTlsServed(t, place.family+" "+path, browser.visit(ctx, t, paid.origin+path))
			request := paid.service.only(t, place.family)
			if request.visitor == nil || request.visitor.Charge != "visitor" || request.visitor.Subject != ann.userId.String() || request.visitor.NetworkId != ann.networkId.String() {
				t.Fatalf("%s: the service was told %+v", place.family, request.visitor)
			}
		}
		if count := mergeTlsBinds(t, "bound") - bound; count != binds {
			t.Errorf("%s: the requests of one connection bound %d times, want %d", place.family, count, binds)
		}

		// Bob signs in on a connection of his own, and may not send a request on the one Ann pays for
		beside := world.browser(t, bob.credential, place.site)
		beside.issuerSource = browser.issuerSource
		beside.signIn(ctx, t, paid.origin, "/bob", &accept)
		answer := beside.over(browser).visit(ctx, t, paid.origin+"/bob")
		if !answer.reused {
			t.Fatalf("%s: Ann's browser kept no connection for the other session", place.family)
		}
		if answer.StatusCode != http.StatusMisdirectedRequest || !answer.Close {
			t.Fatalf("%s: another session on Ann's connection: status %d, close %t", place.family, answer.StatusCode, answer.Close)
		}
		paid.service.requireNone(t, "for another session on Ann's connection")
		requireMergeTlsServed(t, place.family+" Bob's own connection", beside.visit(ctx, t, paid.origin+"/bob"))
		if request := paid.service.only(t, place.family); request.visitor == nil || request.visitor.Charge != "visitor" || request.visitor.Subject != bob.userId.String() {
			t.Fatalf("%s: the service was told %+v", place.family, request.visitor)
		}

		browser.reconnect()
		beside.reconnect()
		record := paid.connection(ctx, t, place.family+" Ann's connection", func(record *tlsedgeservice.TlsConnectionRecord) bool {
			return record.GrantId == grant.GrantId
		})
		if record.PayerNetworkId != sidecar.Id(ann.networkId) || record.BoundByteCount <= 0 || record.ByteCount < record.BoundByteCount {
			t.Errorf("%s: %d of %d bytes are %s's", place.family, record.BoundByteCount, record.ByteCount, record.PayerNetworkId)
		}
	}
}

// Signs in over IPv4 and visits over IPv6: the edge counts each bind it turns away.
func merge11OtherFamily(ctx context.Context, t testing.TB, world *mergeTlsWorld, paid, tips *mergeTlsSite, ann *mergeTlsVisitor) {
	t.Helper()
	accept := true
	outside, startTime := mergeTlsBinds(t, "outside_prefix"), time.Now().Add(-time.Second)
	browser := world.browser(t, ann.credential, "2001:db8:30:1::30")
	browser.issuerSource = netip.MustParseAddr("203.0.113.30")
	if shown := browser.signIn(ctx, t, tips.origin, "/", &accept); shown.VisitorPays != "ask" {
		t.Fatalf("the asking site's consent page shows %+v", shown)
	}
	grant := mergeTlsGrant(t, world.issued.last(t).ChargeGrant)
	requireMergeTlsServed(t, "the asking site from the other family", browser.visit(ctx, t, tips.origin+"/"))
	if request := tips.service.only(t, "from the other family"); request.visitor == nil || request.visitor.Charge != "none" || request.visitor.Subject != ann.userId.String() {
		t.Fatalf("the asking site was told %+v", request.visitor)
	}
	if count := mergeTlsBinds(t, "outside_prefix") - outside; count != 1 {
		t.Errorf("the edge counted %d binds outside the prefix, want 1", count)
	}
	browser.signIn(ctx, t, paid.origin, "/", &accept)
	answer := browser.visit(ctx, t, paid.origin+"/")
	merge11RequireUnavailable(t, "the paid site from the other family", answer)
	paid.service.requireNone(t, "from the other family")
	if count := mergeTlsBinds(t, "outside_prefix") - outside; count != 2 {
		t.Errorf("the edge counted %d binds outside the prefix, want 2", count)
	}
	browser.reconnect()
	record := tips.connection(ctx, t, "the asking site's connection", func(record *tlsedgeservice.TlsConnectionRecord) bool { return startTime.Before(record.StartTime) })
	if record.GrantId != (sidecar.Id{}) || record.PayerNetworkId != (sidecar.Id{}) || record.BoundByteCount != 0 || grant.GrantId == (sidecar.Id{}) {
		t.Errorf("the asking site's connection names the visitor's grant: %+v", record)
	}
}

// answer closes the site for now: 503, and when to try again.
func merge11RequireUnavailable(t testing.TB, when string, answer *mergeTlsAnswer) {
	t.Helper()
	seconds, err := strconv.Atoi(answer.Header.Get("Retry-After"))
	if answer.StatusCode != http.StatusServiceUnavailable || err != nil || seconds < 1 {
		t.Fatalf("%s: status %d, retry after %q", when, answer.StatusCode, answer.Header.Get("Retry-After"))
	}
}

// Has the edge's own dispatchers answer binds as no edge of today does: unavailable, and a status of a later version.
func merge11NoAnswer(ctx context.Context, t testing.TB, world *mergeTlsWorld, paid, tips *mergeTlsSite, ann *mergeTlsVisitor) {
	t.Helper()
	accept := true
	browser := world.browser(t, ann.credential, "203.0.113.40")
	for _, site := range []*mergeTlsSite{paid, tips} {
		browser.signIn(ctx, t, site.origin, "/", &accept)
	}
	restore := world.mount.answerBinds(t, func() ([]byte, error) {
		return nil, &sidecar.SubprotocolError{Code: protocol.ErrorCode_ERR_UNAVAILABLE}
	})
	browser.reconnect()
	unavailable := mergeTlsBinds(t, "")
	merge11RequireUnavailable(t, "the paid site with no edge", browser.visit(ctx, t, paid.origin+"/"))
	paid.service.requireNone(t, "while the edge bound nothing")
	requireMergeTlsServed(t, "the asking site with no edge", browser.visit(ctx, t, tips.origin+"/"))
	if request := tips.service.only(t, "with no edge"); request.visitor == nil || request.visitor.Charge != "none" {
		t.Fatalf("the asking site was told %+v", request.visitor)
	}
	// each site asked once, and the edge itself answered neither
	if count := restore(); count != 2 {
		t.Errorf("the fronts asked an edge that did not answer %d times, want 2", count)
	}
	if count := mergeTlsBinds(t, "") - unavailable; count != 0 {
		t.Errorf("the edge answered %d binds as itself while it was unavailable", count)
	}

	for _, status := range []protocol.TlsChargeBindStatus{99, protocol.TlsChargeBindStatus_TLS_CHARGE_BIND_STATUS_UNSPECIFIED} {
		restore := world.mount.answerBinds(t, func() ([]byte, error) {
			return proto.Marshal(&protocol.TlsChargeBindResult{Status: status})
		})
		for _, site := range []*mergeTlsSite{paid, tips} {
			browser.reconnect()
			reset := mergeTlsCounter(t, "urnetwork_tlsedge_stream_ends_total", "reason", "listener_reset")
			if answer, err := browser.send(ctx, http.MethodGet, site.origin+"/", mergeTlsNavigation("none")); err == nil {
				t.Fatalf("%s answered %d to a bind status %d no version knows", site.host, answer.StatusCode, status)
			}
			site.service.requireNone(t, "after a bind status no version knows")
			// the front reset the connection it asked about
			waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := dnsCertsRetry(waitCtx, 100*time.Millisecond, func() error {
				if count := mergeTlsCounter(t, "urnetwork_tlsedge_stream_ends_total", "reason", "listener_reset") - reset; count < 1 {
					return errors.New("the front has not reset the connection")
				}
				return nil
			})
			cancel()
			if err != nil {
				t.Fatalf("%s after a bind status %d: %v", site.host, status, err)
			}
		}
		if count := restore(); count != 2 {
			t.Errorf("the edge answered %d binds with status %d, want 2", count, status)
		}
	}
	browser.reconnect()
	requireMergeTlsServed(t, "the paid site with its edge again", browser.visit(ctx, t, paid.origin+"/"))
	if request := paid.service.only(t, "with the edge again"); request.visitor == nil || request.visitor.Charge != "visitor" {
		t.Fatalf("the paid site was told %+v", request.visitor)
	}
}

// A visitor with nothing to pay with reads how to top up in the site's place, and gets in once they did.
func merge11EmptyBalance(ctx context.Context, t testing.TB, world *mergeTlsWorld, paid *mergeTlsSite) {
	t.Helper()
	accept := true
	cleo := world.visitor(ctx, t, "cleo", 0)
	browser := world.browser(t, cleo.credential, "203.0.113.50")
	browser.signIn(ctx, t, paid.origin, "/", &accept)
	answer := browser.visit(ctx, t, paid.origin+"/")
	if answer.StatusCode != http.StatusPaymentRequired || !strings.Contains(string(answer.body), "https://ur.io/buy-data") {
		t.Fatalf("an empty balance: status %d\n%s", answer.StatusCode, answer.body)
	}
	paid.service.requireNone(t, "for an empty balance")
	world.closing.Screens().Showed("Cleo's browser", "the site she cannot pay for", string(answer.body))
	world.closing.Screens().SaysError("Cleo's browser", "the site she cannot pay for", "Right now it is empty", "Top up your data balance")
	now := server.NowUtc()
	if err := model.AddBasicTransferBalance(ctx, cleo.networkId, 1024*1024*1024*1024, now, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// the edge asks for her balance again once its last reading is a few seconds old
	waitCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := dnsCertsRetry(waitCtx, time.Second, func() error {
		browser.reconnect()
		answer, err := browser.send(waitCtx, http.MethodGet, paid.origin+"/", mergeTlsNavigation("none"))
		if err != nil {
			return err
		}
		if answer.StatusCode == http.StatusPaymentRequired {
			return errors.New("the top-up page again")
		}
		requireMergeTlsServed(t, "after the top-up", answer)
		return nil
	}); err != nil {
		t.Fatalf("a minute after the top-up: %v", err)
	}
	if request := paid.service.only(t, "after the top-up"); request.visitor == nil || request.visitor.Charge != "visitor" || request.visitor.Subject != cleo.userId.String() {
		t.Fatalf("the paid site was told %+v", request.visitor)
	}
}
