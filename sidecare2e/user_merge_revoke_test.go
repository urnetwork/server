//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A visitor sees in the app the sites they signed in to and what they paid for on each, and takes it back.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/tlsedgeservice"
)

// Connected apps as the app reads it.
type merge12Apps struct {
	SignedIn    bool              `json:"signed_in"`
	Sites       []*merge12Site    `json:"sites"`
	Unavailable []json.RawMessage `json:"unavailable"`
}

// One site of merge12Apps.
type merge12Site struct {
	Origin       string `json:"origin"`
	LastSignInMs int64  `json:"last_sign_in_ms"`
	AcceptCharge bool   `json:"accept_charge"`
	Refreshing   bool   `json:"charge_refreshing"`
	Charge       *struct {
		GrantId        string `json:"grant_id"`
		VisitorPays    string `json:"visitor_pays"`
		Revoked        bool   `json:"revoked"`
		MonthStart     string `json:"month_start"`
		MonthByteCount int64  `json:"month_byte_count"`
	} `json:"charge"`
}

// The site of origin, nil when the app shows none.
func (self *merge12Apps) site(origin string) *merge12Site {
	index := slices.IndexFunc(self.Sites, func(site *merge12Site) bool { return site.Origin == origin })
	if index < 0 {
		return nil
	}
	return self.Sites[index]
}

// The two addresses Ann's browser comes from, which nothing she reads and no row of hers names.
var merge12Addresses = []string{"203.0.113.120", "2001:db8:120:1::120"}

// MERGE-12: Ann remembers two sites and pays for her own data on one. The app counts what she paid for this month
// once, whether its hours are already added up or not, and starts again at the next month. She stops paying, and the
// site she stays signed in to asks before it charges her again; she forgets it, and it is gone; the other goes by
// itself 90 days after she last used it.
func TestE2eUserMerge12(t *testing.T) {
	runMergeTls(t, "MERGE-12", 2, nil, func(ctx context.Context, t testing.TB, world *mergeTlsWorld) {
		dana := world.owner(ctx, t, "dana",
			mergeTlsRule("tips", sidecar.TlsPublishAudienceAccounts, `"visitor_pays":"ask"`),
			mergeTlsRule("plain", sidecar.TlsPublishAudienceAccounts))
		tips := dana.publish(ctx, t, &sidecar.TlsPublishSettings{Host: "tips", SignIn: true, VisitorPays: "ask"})
		plain := dana.publish(ctx, t, &sidecar.TlsPublishSettings{Host: "plain", SignIn: true})
		network, err := world.AddNetwork(ctx, "ann", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		ann := world.account(ctx, t, "ann", network.OwnerUserId, network.NetworkId)
		phone := openUserSdkPhone(ctx, t, world.space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		api := world.space.GetApi()
		api.SetByJwt(ann.credential)
		apps := phone.app.ConnectedApps()
		apps.SetApi(api)

		// one site she pays for, over each family, and one she does not
		accept, bound, paid := true, int64(0), map[sidecar.Id]bool{}
		var grant *sidecar.TlsChargeGrantClaims
		var last *mergeTlsBrowser
		for _, address := range merge12Addresses {
			browser := world.browser(t, ann.credential, address)
			browser.signIn(ctx, t, tips.origin, "/", &accept)
			grant = mergeTlsGrant(t, world.issued.last(t).ChargeGrant)
			visitTime := time.Now().Truncate(time.Second)
			requireMergeTlsServed(t, "the site Ann pays for", browser.visit(ctx, t, tips.origin+"/"))
			if request := tips.service.only(t, "for Ann"); request.visitor == nil || request.visitor.Charge != "visitor" {
				t.Fatalf("the site was told %+v", request.visitor)
			}
			browser.reconnect()
			record := tips.connection(ctx, t, "Ann's connection from "+address, func(record *tlsedgeservice.TlsConnectionRecord) bool {
				return record.GrantId == grant.GrantId && !paid[record.ConnectionId] && !record.EndTime.Before(visitTime)
			})
			if record.BoundByteCount <= 0 || record.ByteCount <= record.BoundByteCount {
				t.Fatalf("Ann paid for %d of the connection's %d bytes", record.BoundByteCount, record.ByteCount)
			}
			bound += record.BoundByteCount
			paid[record.ConnectionId] = true
			last = browser
		}
		last.signIn(ctx, t, plain.origin, "/", nil)
		requireMergeTlsServed(t, "the site Ann does not pay for", last.visit(ctx, t, plain.origin+"/"))
		if request := plain.service.only(t, "for Ann"); request.visitor == nil || request.visitor.Charge != "none" {
			t.Fatalf("the site was told %+v", request.visitor)
		}
		listed := func(when string, count int64) {
			t.Helper()
			state := merge12Await(ctx, t, apps, when, func(state *merge12Apps) bool {
				site := state.site(tips.origin)
				return len(state.Sites) == 2 && site != nil && site.Charge != nil && site.Charge.MonthByteCount == count
			})
			site, other := state.site(tips.origin), state.site(plain.origin)
			if other == nil || other.Charge != nil || other.AcceptCharge || !site.AcceptCharge || site.Charge.Revoked ||
				site.Charge.VisitorPays != "ask" || site.Charge.GrantId != grant.GrantId.String() || !strings.HasSuffix(site.Charge.MonthStart, "-01") {
				t.Fatalf("%s: %+v, %+v and %+v", when, site, site.Charge, other)
			}
		}
		listed("before the hour retires", bound)
		raw, err := apps.State()
		if err != nil {
			t.Fatal(err)
		}
		world.closing.Screens().Showed("Ann's phone", "the sites she signed in to", raw)
		world.closing.Screens().Says("Ann's phone", "the sites she signed in to", tips.origin, plain.origin, grant.GrantId.String())
		// the hours below take the connections' records with them
		world.settle(ctx, t)
		world.visitsOn = true
		if paid := world.paidByteCounts[ann.networkId]; paid != bound {
			t.Errorf("Ann's network paid the edge for %d bytes, and her app counts %d", paid, bound)
		}
		dana.await(ctx, t, tips)
		dana.await(ctx, t, plain)
		charge := &merge12Charge{site: tips, visitor: ann, grantId: server.Id(grant.GrantId)}
		now := server.NowUtc()
		charge.retire(ctx, t, now, bound, now.Add(25*time.Hour), now.Add(25*time.Hour))
		listed("after the hour retired", bound)
		charge.months(ctx, t, now, bound)
		merge12NoAddress(ctx, t, grant.GrantId)

		merge12Revoke(ctx, t, world, apps, ann, tips, plain, last, grant)
		merge12Expire(ctx, t, world, apps, ann, tips, plain)
	})
}

// The app's list, read again until done takes it.
func merge12Await(ctx context.Context, t testing.TB, apps *sdk.SidecarConnectedApps, when string, done func(*merge12Apps) bool) *merge12Apps {
	t.Helper()
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw := ""
	var state *merge12Apps
	if err := dnsCertsRetry(waitCtx, 100*time.Millisecond, func() error {
		apps.Refresh()
		var err error
		if raw, err = apps.State(); err != nil {
			return err
		}
		state = &merge12Apps{}
		if err := json.Unmarshal([]byte(raw), state); err != nil {
			return err
		}
		if !state.SignedIn || len(state.Unavailable) != 0 || !done(state) {
			return errors.New("the app shows another list")
		}
		return nil
	}); err != nil {
		t.Fatalf("%s: %v\n%s", when, err, raw)
	}
	for _, address := range merge12Addresses {
		if strings.Contains(raw, address) {
			t.Errorf("%s: the app's list names Ann's address", when)
		}
	}
	return state
}

// What one visitor pays for on one site.
type merge12Charge struct {
	site    *mergeTlsSite
	visitor *mergeTlsVisitor
	grantId server.Id
}

// The bytes the visitor paid for in now's month.
func (self *merge12Charge) count(ctx context.Context, now time.Time) (int64, error) {
	grants := model.ListTlsChargeGrants(ctx, self.visitor.userId, self.visitor.networkId, now)
	index := slices.IndexFunc(grants, func(listed *model.TlsChargeGrant) bool { return listed.GrantId == self.grantId })
	if index < 0 {
		return 0, fmt.Errorf("the grant is not listed at %s", now)
	}
	return grants[index].MonthByteCount, nil
}

// The month of now counts want.
func (self *merge12Charge) require(ctx context.Context, t testing.TB, when string, now time.Time, want int64) {
	t.Helper()
	if count, err := self.count(ctx, now); err != nil || count != want {
		t.Errorf("%s: %s counts %d bytes, want %d: %v", when, now.Format("2006-01"), count, want, err)
	}
}

// Retires the hours past their time at each of times, reading the count of now's month all the while: a byte counts
// once, whether its hour is added up or not.
func (self *merge12Charge) retire(ctx context.Context, t testing.TB, now time.Time, want int64, times ...time.Time) {
	t.Helper()
	done, wrong := make(chan struct{}), make(chan error, 1)
	go func() {
		defer close(wrong)
		for {
			if count, err := self.count(ctx, now); err != nil || count != want {
				wrong <- fmt.Errorf("%d bytes: %w", count, err)
				return
			}
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	for _, retireTime := range times {
		if report := model.RollUpTlsConnectionHours(ctx, retireTime, time.Now().Add(time.Minute)); len(report.Blocked) != 0 {
			t.Errorf("hours stayed at %s: %+v", retireTime, report.Blocked)
		}
	}
	close(done)
	if err := <-wrong; err != nil {
		t.Errorf("while hours retired %s counted another count than %d: %v", now.Format("2006-01"), want, err)
	}
	self.require(ctx, t, "once the hours retired", now, want)
}

// Retires the hours on both sides of a month's end, of connections whose visitor paid for a part of each: a month
// counts what ended in it. visited is what the visitor paid for in the month of now.
func (self *merge12Charge) months(ctx context.Context, t testing.TB, now time.Time, visited int64) {
	t.Helper()
	// the first month's end past the hours retired by now
	end := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	if end.Before(now.Add(27 * time.Hour)) {
		end = time.Date(now.Year(), now.Month()+2, 1, 0, 0, 0, 0, time.UTC)
	}
	oldMonth, newMonth := int64(0), int64(0)
	if end.Add(-time.Hour).Month() == now.Month() {
		oldMonth = visited
	}
	siteNetworkId := self.site.publisher.network.NetworkId
	records := []*model.TlsConnectionRecord{}
	for _, part := range []struct {
		offset time.Duration
		bound  int64
	}{
		{offset: -90 * time.Minute, bound: 1000}, {offset: -30 * time.Minute, bound: 200}, {offset: -time.Millisecond, bound: 50},
		{offset: 0, bound: 7}, {offset: 30 * time.Minute, bound: 30}, {offset: 90 * time.Minute, bound: 4},
	} {
		if part.offset < 0 {
			oldMonth += part.bound
		} else {
			newMonth += part.bound
		}
		records = append(records, &model.TlsConnectionRecord{
			ConnectionId: server.NewId(), NetworkId: siteNetworkId, Host: self.site.host, StartTime: end.Add(part.offset - time.Minute), EndTime: end.Add(part.offset),
			// the bytes before the bind are the site's
			ByteCount: part.bound + 1_000_000, VisitorHash: []byte("0123456789abcdef"), GrantId: &self.grantId, PayerNetworkId: &self.visitor.networkId, BoundByteCount: part.bound,
		})
	}
	// a batch the edge sends twice counts once
	for range 2 {
		if result, err := model.Testing_WriteTlsConnectionRecordsAt(ctx, records, end.Add(2*time.Hour)); err != nil || result.WrittenCount != len(records) || result.RefusedCount != 0 {
			t.Fatalf("write the connections around the month's end: %+v, %v", result, err)
		}
	}
	before, after, last := end.Add(-time.Minute), end.Add(2*time.Hour), end.Add(25*time.Hour+time.Minute)
	self.require(ctx, t, "before the month's end", before, oldMonth)
	self.require(ctx, t, "after the month's end", after, newMonth)
	// the old month's two hours, the last of them asked for twice, and then the new month's
	self.retire(ctx, t, before, oldMonth, end.Add(22*time.Hour+time.Minute), end.Add(23*time.Hour+time.Minute), end.Add(23*time.Hour+time.Minute))
	self.retire(ctx, t, after, newMonth, end.Add(23*time.Hour+time.Minute), end.Add(24*time.Hour+time.Minute), last, last)
	if rows := model.Testing_ReadTlsConnectionRecords(ctx, sidecar.Id(siteNetworkId), end.Add(-3*time.Hour)); len(rows) != 0 {
		t.Errorf("%d connections around the month's end did not retire", len(rows))
	}
	// an hour that is gone takes nothing more, so its bytes are not counted again
	if result, err := model.Testing_WriteTlsConnectionRecordsAt(ctx, records, last); err != nil || result.WrittenCount != 0 || result.LateCount != len(records) {
		t.Errorf("connections of retired hours: %+v, %v", result, err)
	}
	self.require(ctx, t, "once every hour retired", after, newMonth)
	connections := int64(0)
	for _, day := range model.GetTlsConnectionDays(ctx, siteNetworkId, end.Add(-24*time.Hour)) {
		if day.Host == self.site.host {
			connections += day.ConnectionCount
		}
	}
	if connections != int64(len(records)) {
		t.Errorf("the site's days count %d connections around the month's end, want %d", connections, len(records))
	}
}

// The grant's row holds no address of the visitor's, in any column.
func merge12NoAddress(ctx context.Context, t testing.TB, grantId sidecar.Id) {
	t.Helper()
	row := ""
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT row_to_json(charge_grant)::text FROM network_tls_charge_grant charge_grant WHERE grant_id = $1`, server.Id(grantId)).Scan(&row))
	})
	columns := map[string]any{}
	if err := json.Unmarshal([]byte(row), &columns); err != nil {
		t.Fatal(err)
	}
	for name, value := range columns {
		text, _ := value.(string)
		_, addressErr := netip.ParseAddr(text)
		_, prefixErr := netip.ParsePrefix(text)
		if addressErr == nil || prefixErr == nil || strings.Contains(name, "address") || strings.Contains(name, "prefix") {
			t.Errorf("the grant's row holds an address in %s", name)
		}
	}
	for _, address := range merge12Addresses {
		if strings.Contains(row, address) {
			t.Error("the grant's row names Ann's address")
		}
	}
}

// The next point of the case, one of Ann's taps in the app. Where a chaos run loses the issuer's answer to it the app
// says that it could not reach the issuer, and claims nothing; she taps again, and what the first tap ended stays ended.
func merge12Tap(t testing.TB, world *mergeTlsWorld, what string, tap func() (string, error)) {
	t.Helper()
	if world.qualification.falls() {
		over := world.qualification.put(t, world.World, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/oauth/charge-grant-revoke", Count: 1})
		raw, err := tap()
		over()
		if answer := userReviewJson[sdk.SidecarResult](t, raw, err); answer.Ok || answer.Code != "unavailable" {
			t.Fatalf("%s, whose answer was lost: %s", what, raw)
		}
	}
	raw, err := tap()
	if answer := userReviewJson[sdk.SidecarResult](t, raw, err); !answer.Ok {
		t.Fatalf("%s: %s", what, raw)
	}
}

// Ann stops paying in the app: the site stays hers, and asks her again before it charges her.
func merge12Revoke(ctx context.Context, t testing.TB, world *mergeTlsWorld, apps *sdk.SidecarConnectedApps, ann *mergeTlsVisitor, tips, plain *mergeTlsSite, browser *mergeTlsBrowser, grant *sidecar.TlsChargeGrantClaims) {
	t.Helper()
	// another browser of hers signs in to a site that remembers her without asking anything
	fresh := world.browser(t, ann.credential, merge12Addresses[0])
	login := world.login(t, fresh.visit(ctx, t, tips.origin+"/"), tips.origin)
	if shown := fresh.consent(ctx, t, login); shown.ConsentRequired {
		t.Fatalf("a remembered site asks Ann again: %+v", shown)
	}

	merge12Tap(t, world, "stop paying", func() (string, error) { return apps.Revoke(grant.GrantId.String()) })
	state := merge12Await(ctx, t, apps, "after Ann stopped paying", func(state *merge12Apps) bool {
		site := state.site(tips.origin)
		return len(state.Sites) == 2 && site != nil && site.Charge != nil && site.Charge.Revoked && !site.Refreshing && !site.AcceptCharge
	})
	if state.site(tips.origin).Charge.GrantId != grant.GrantId.String() || state.site(plain.origin) == nil {
		t.Fatalf("after Ann stopped paying the app lists %+v", state.Sites)
	}

	// her open session still reads the site, which pays for her now
	revoked := mergeTlsBinds(t, "revoked")
	browser.reconnect()
	requireMergeTlsServed(t, "the site Ann stopped paying for", browser.visit(ctx, t, tips.origin+"/"))
	if request := tips.service.only(t, "after Ann stopped paying"); request.visitor == nil || request.visitor.Charge != "none" {
		t.Fatalf("the site was told %+v", request.visitor)
	}
	if count := mergeTlsBinds(t, "revoked") - revoked; count != 1 {
		t.Errorf("the edge refused %d binds of the revoked grant, want 1", count)
	}

	login = world.login(t, fresh.visit(ctx, t, tips.origin+"/"), tips.origin)
	if shown := fresh.consent(ctx, t, login); !shown.ConsentRequired || shown.VisitorPays != "ask" {
		t.Fatalf("the next sign-in does not ask who pays: %+v", shown)
	}
	refuse := false
	fresh.returned(t, fresh.approve(ctx, t, login, &refuse), "/")
	if world.issued.last(t).ChargeGrant != "" {
		t.Fatal("Ann left the box unticked and got a charge grant")
	}
	// ticked again, she pays again
	again := world.browser(t, ann.credential, merge12Addresses[0])
	accept := true
	again.signIn(ctx, t, tips.origin, "/", &accept)
	if next := mergeTlsGrant(t, world.issued.last(t).ChargeGrant); next.GrantId == grant.GrantId {
		t.Fatal("the grant Ann revoked came back")
	}
	requireMergeTlsServed(t, "the site Ann pays for again", again.visit(ctx, t, tips.origin+"/"))
	if request := tips.service.only(t, "once Ann pays again"); request.visitor == nil || request.visitor.Charge != "visitor" {
		t.Fatalf("the site was told %+v", request.visitor)
	}
}

// Ann forgets one site in the app, and the other goes 90 days after she last used it.
func merge12Expire(ctx context.Context, t testing.TB, world *mergeTlsWorld, apps *sdk.SidecarConnectedApps, ann *mergeTlsVisitor, tips, plain *mergeTlsSite) {
	t.Helper()
	merge12Tap(t, world, "forget the site", func() (string, error) { return apps.Forget(tips.origin) })
	state := merge12Await(ctx, t, apps, "after Ann forgot a site", func(state *merge12Apps) bool { return state.site(tips.origin) == nil })
	if len(state.Sites) != 1 || state.site(plain.origin) == nil {
		t.Fatalf("after Ann forgot a site the app lists %+v", state.Sites)
	}
	if signIn := model.GetTlsSignIn(ctx, ann.userId, tips.origin); signIn != nil {
		t.Fatalf("the issuer still remembers the site: %+v", signIn)
	}

	lastTime := model.GetTlsSignIn(ctx, ann.userId, plain.origin).LastTime
	for _, step := range []struct {
		when  string
		now   time.Time
		sites int
	}{
		{when: "just before 90 days", now: lastTime.Add(90*24*time.Hour - time.Minute), sites: 1},
		{when: "90 days on", now: lastTime.Add(90*24*time.Hour + time.Minute), sites: 0},
	} {
		if _, more := model.RemoveExpiredTlsSignIns(ctx, step.now); more {
			t.Errorf("%s: sign-ins were left to remove", step.when)
		}
		merge12Await(ctx, t, apps, step.when, func(state *merge12Apps) bool { return len(state.Sites) == step.sites })
	}
}
