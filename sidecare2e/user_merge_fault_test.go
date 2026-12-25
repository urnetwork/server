//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The faults of a chaos run of a merge case that a visitor meets at a site's front, at its issuer or at the edge: the
// answer to one act is lost after it was done, and whoever asked hears nothing and asks again.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// The next point of the case, where the run's fault meets requests of the case's own until the returned end.
func (self *mergeTlsWorld) disturb(t testing.TB, fault sidecart3.T3ApiFault) (over func()) {
	t.Helper()
	return self.qualification.disturb(t, self.World, fault)
}

// The next point of the case, the redemption of the visitor's sign-in by the site it is for. Where a chaos run loses the
// issuer's answer to it, the site opens no session and says that it could not finish; what the browser was sent there
// with is spent, and the site asks for a sign-in of its own again, which this answers in login's place.
func (self *mergeTlsBrowser) losesRedemption(ctx context.Context, t testing.TB, login url.Values, path string, accept *bool) url.Values {
	t.Helper()
	qualification := self.world.qualification
	if !qualification.falls() {
		return login
	}
	origin := login.Get("client_id")
	over := qualification.put(t, self.world.World, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/oauth/token", Count: 1, Match: func(request *http.Request) bool {
		// a device asks for its service tokens at the same path, with a proof of its key that a site's redemption lacks
		return request.Header.Get("DPoP") == ""
	}})
	answer := self.approve(ctx, t, login, accept)
	over()
	if answer.StatusCode != http.StatusBadGateway || slices.ContainsFunc(answer.Cookies(), func(cookie *http.Cookie) bool {
		return cookie.Name == "__Host-ur-session" && cookie.Value != ""
	}) {
		t.Fatalf("%s, which the issuer's answer never reached, answered the callback %d with the cookies %v", origin, answer.StatusCode, answer.Header["Set-Cookie"])
	}
	spent, err := self.send(ctx, http.MethodGet, answer.Request.URL.String(), mergeTlsNavigation("cross-site"))
	if err != nil || spent.StatusCode != http.StatusBadRequest {
		t.Fatalf("%s took the spent callback: %v, %+v", origin, err, spent)
	}
	return self.world.login(t, self.visit(ctx, t, origin+path), origin)
}

// The next point of the case, the visitor's yes on the issuer's page to paying at login's site. Where a chaos run loses
// the issuer's answer to it, the page can only say that it failed, and the visitor says yes again. A yes that no site
// redeemed lets nobody charge the visitor, so the two leave one grant, and the browser is back at the site.
func (self *mergeTlsBrowser) losesConsent(ctx context.Context, t testing.TB, visitor *mergeTlsVisitor, login url.Values, accept *bool) {
	t.Helper()
	qualification := self.world.qualification
	if !qualification.falls() {
		self.returned(t, self.approve(ctx, t, login, accept), "/")
		return
	}
	over := qualification.put(t, self.world.World, sidecart3.T3ApiFault{Method: http.MethodPost, PathPrefix: "/oauth/authorize", Count: 1})
	answer := self.post(ctx, t, "/oauth/authorize", mergeTlsConsentRequest(login, accept))
	over()
	if answer.StatusCode != http.StatusBadGateway {
		t.Fatalf("the issuer's lost answer reached the browser: %d, %s", answer.StatusCode, answer.body)
	}
	if left := visitor.grants(ctx); len(left) != 0 {
		t.Fatalf("a consent whose answer was lost, which no site redeemed, left the grants %v", left)
	}
	self.returned(t, self.approve(ctx, t, login, accept), "/")
	if kept := visitor.grants(ctx); len(kept) != 1 {
		t.Fatalf("one consent, given again after its answer was lost, keeps the grants %v", kept)
	}
}

// The grants the visitor's consents stand on.
func (self *mergeTlsVisitor) grants(ctx context.Context) []server.Id {
	ids := []server.Id{}
	for _, grant := range model.ListTlsChargeGrants(ctx, self.userId, self.networkId, server.NowUtc()) {
		ids = append(ids, grant.GrantId)
	}
	return ids
}

// The next point of the case, the first request of the visitor's connection to a site that asks them to pay. Where a chaos
// run loses the edge's answer to the site's bind, the edge has the visitor pay from then on and the site knows nothing of
// it: it answers nobody, and says when to try again. The visitor's next try on the same connection gets in, and binds it to
// the payer it has. Answers how many binds the edge took for the connection.
func (self *mergeTlsBrowser) losesBind(ctx context.Context, t testing.TB, site *mergeTlsSite, path string) int {
	t.Helper()
	qualification := self.world.qualification
	if !qualification.falls() {
		return 1
	}
	over := self.world.mount.loseBindAnswer(t)
	merge11RequireUnavailable(t, site.host+" with no answer to its bind", self.visit(ctx, t, site.origin+path))
	over()
	qualification.faults++
	site.service.requireNone(t, "while who pays is in doubt")
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := dnsCertsRetry(waitCtx, 250*time.Millisecond, func() error {
		answer, err := self.send(waitCtx, http.MethodGet, site.origin+path, mergeTlsNavigation("none"))
		if err != nil {
			return err
		}
		if answer.StatusCode == http.StatusServiceUnavailable {
			return errors.New("the site does not know yet who pays")
		}
		if !answer.reused {
			t.Fatalf("%s dropped the connection whose bind had no answer", site.host)
		}
		requireMergeTlsServed(t, site.host+" after its bind had no answer", answer)
		return nil
	}); err != nil {
		t.Fatalf("%s after its bind had no answer: %v", site.host, err)
	}
	site.service.only(t, "after the bind had no answer")
	return 2
}

// Loses the edge's answer to the next bind it takes. The returned end requires that one was lost.
func (self *mergeTlsMount) loseBindAnswer(t testing.TB) (over func()) {
	t.Helper()
	clients := func() []*sidecar.SocketEdgeClient {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		return self.clients
	}()
	restores := []func() bool{}
	for _, client := range clients {
		restore, err := client.Subprotocol.LoseAnswerForTest(protocol.MessageType_TLS_CHARGE_BIND)
		if err != nil {
			t.Fatalf("lose the edge's answer to a bind: %v", err)
		}
		restores = append(restores, restore)
	}
	return func() {
		t.Helper()
		lost := 0
		for _, restore := range restores {
			if restore() {
				lost++
			}
		}
		if lost != 1 {
			t.Fatalf("the edge lost its answer to %d binds, want 1", lost)
		}
	}
}

// Loses the answer to device's next push that evs took, whichever of its repos it is to.
func mergeLostPushOf(device *sidecart3.T3Device) sidecart3.T3ApiFault {
	return mergeLostPushBy(device.Sidecar().Identity().ClientId)
}

// mergeLostPushOf the device with this client.
func mergeLostPushBy(clientId sidecar.Id) sidecart3.T3ApiFault {
	fault := userLostPush(1)
	push, asks := fault.Match, userAskedBy(clientId)
	fault.Match = func(request *http.Request) bool { return push(request) && asks(request) }
	return fault
}

// The next point of the case, one save of the network's config by a person. Where a chaos run loses api's answer to it, the
// person is told that it was not made and saves again, which finds their own save in force: the config moves once. again
// says that save was asked again, and answers for a config that holds it already.
func (self *userReviewQualification) savesOnce(ctx context.Context, t testing.TB, world *World, reader *sidecart3.T3Device, save func(again bool) error) {
	t.Helper()
	version := func() uint64 {
		t.Helper()
		if err := reader.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatalf("%s reads the network's config: %v", reader.Name, err)
		}
		return reader.Follower().VerifiedState().Base().GetConfigVersion()
	}
	before, again := version(), false
	if self.falls() {
		over := self.put(t, world, userLostConfigBase())
		err := save(again)
		over()
		if err == nil {
			t.Fatal("a save that had no answer says that it was made")
		}
		if after := version(); after != before+1 {
			t.Fatalf("the save whose answer was lost took the config from version %d to %d: %v", before, after, err)
		}
		again = true
	}
	if err := save(again); err != nil {
		t.Fatalf("save the network's config: %v", err)
	}
	if after := version(); after != before+1 {
		t.Errorf("one person's one save took the config from version %d to %d", before, after)
	}
}

// Requires that the log holds want decisions of the request: one of each person who answered it, however often the
// device each answered on asked for it to be kept.
func requireUserDecidedOnce(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord, logId, approvalId sidecar.Id, want int) {
	t.Helper()
	if err := record.Reader().Sync(ctx, logId); err != nil {
		t.Fatal(err)
	}
	entries, _ := record.Reader().EntriesOfKinds(logId, 0, sidecar.RecordKindApprovalDecision)
	count := 0
	for _, entry := range entries {
		decision, err := sidecar.ParseStoredApprovalDecision(entry.Body)
		if err != nil {
			t.Fatalf("read a decision of the record: %v", err)
		}
		if bytes.Equal(decision.Decision.GetApprovalId(), approvalId.Bytes()) {
			count++
		}
	}
	if count != want {
		t.Errorf("the record holds %d decisions of one request, want %d", count, want)
	}
}

// The next point of the case, one statement a device files. Where a chaos run loses api's answer to it, the device sends
// the same signed bytes again, and api answers with the entry it made of the first.
func (self *userReviewQualification) filesOnce(ctx context.Context, t testing.TB, network *sidecart3.T3Network, world *World, signer *sidecart3.T3Device,
	signedType bridge.SignedType, body proto.Message,
) (*bridge.AuthPin, error) {
	t.Helper()
	if !self.falls() {
		return network.FileStatement(ctx, signer, signedType, body)
	}
	signed, err := network.SignStatement(signer, signedType, body)
	if err != nil {
		return nil, err
	}
	over := self.put(t, world, userLostConfigDelta())
	if pin, err := network.PostStatement(ctx, signer, signed); err == nil {
		t.Fatalf("the lost answer to %s's %s arrived: %d", signer.Name, signedType, pin.GetVersion())
	}
	over()
	client := signer.Follower().Client()
	if err := client.CatchUp(ctx); err != nil {
		return nil, err
	}
	filed := client.State().Pin().GetVersion()
	pin, err := network.PostStatement(ctx, signer, signed)
	if err != nil {
		return nil, err
	}
	if pin.GetVersion() != filed {
		t.Errorf("%s's %s, sent again, is entry %d of the log and was entry %d", signer.Name, signedType, pin.GetVersion(), filed)
	}
	return pin, network.Sync(ctx, pin.GetVersion())
}

// The Owner's deletion of the Team in the app, with what her app was told of it.
func tryDeleteUserTeam9(ctx context.Context, space *sdk.NetworkSpace, team *WorldTeam, owner *WorldTeamMember) (*sdk.NetworkDeleteResult, error) {
	api := space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(strings.TrimPrefix(owner.Root, "Bearer "))
	defer api.SetByJwt(previous)
	return userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.NetworkDeleteResult]) {
		api.TeamDelete(team.NetworkId.String(), team.networkName, owner.MemberId.String(), callback)
	})
}
