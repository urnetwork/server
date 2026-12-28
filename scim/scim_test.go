//go:build sidecar_pending

package scim

// §7.6's SCIM (scim.go; TEAM-M6-07), which needs MG6, through the router as an IdP calls it: the revocation suite's
// SCIM active=false (denied at once at the server, queued for a signature), in Okta's and Entra's PATCH forms and as a
// DELETE, each of which ends what the member connected to the team; provisioning queued for an invite and withdrawn;
// groups queued and read back; the queue's 7 days; every refusal of the bearer and the tier; RFC 7644's message shapes
// by fixture; and api's bearer source over network_team (QD-828), with bearers POST /network/scim-token issues. The
// team tier is stubbed on, and every test but the last installs a bearer source of its own.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// The test's SCIM bearer.
const scimTestBearer = "ur-scim-test-bearer-for-the-scim-tests"

// A bearer source a test fills.
type scimTestBearers struct {
	stateLock sync.Mutex
	hashes    map[server.Id][]byte
}

func (self *scimTestBearers) BearerSha256(ctx context.Context, networkId server.Id) ([]byte, bool) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	hash, ok := self.hashes[networkId]
	return hash, ok
}

// A team with an Owner and members, its bearer installed, the tier on, and the SCIM routes behind a router.
type scimFixture struct {
	ctx           context.Context
	teamNetworkId server.Id
	owner         *model.NetworkMember
	ownerSession  *session.ClientSession
	router        *router.Router
	now           time.Time
	nowLock       sync.Mutex
	tierOn        bool
	settings      *ScimSettings
}

func newScimFixture(t testing.TB, label string) *scimFixture {
	t.Helper()
	ctx := context.Background()
	_, restoreSearch := model.Testing_InMemoryNetworkNameSearch(ctx)
	t.Cleanup(restoreSearch)
	personalNetworkId := server.NewId()
	ownerUserId := server.NewId()
	suffix := strings.ReplaceAll(server.NewId().String(), "-", "")[24:32]
	personalName := fmt.Sprintf("%s-owner-%s", label, suffix)
	model.Testing_CreateNetwork(ctx, personalNetworkId, personalName, ownerUserId)
	personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalNetworkId, UserId: ownerUserId, NetworkName: personalName})
	created, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: fmt.Sprintf("%s-team-%s", label, suffix)}, personal)
	if err != nil || created.Error != nil || created.NetworkId == nil {
		t.Fatalf("team-create: %v %+v", err, created)
	}
	// a team with hosted storage, whose authorization log is api's to read: it has not begun, so no role is signed yet and
	// who may invite is what the memberships say
	if err := model.Testing_HoldNetworkLog(ctx, *created.NetworkId); err != nil {
		t.Fatal(err)
	}
	logs, err := sidecartest.NewFakeBlobs(sidecartest.NewFakeClock(server.NowUtc()), sidecartest.NewFaultQueue(), nil, sidecartest.DefaultFakeBlobsSettings()).FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	model.SetConfigLogSequencer(model.NewConfigLogSequencer(logs, nil, nil))
	t.Cleanup(func() { model.SetConfigLogSequencer(nil) })
	// its plan is paid, and of before seats were sold: nobody who joins waits for a seat
	t.Cleanup(model.Testing_SetSkuPrices(5, 10*model.Tib, nil))
	server.Tx(ctx, func(tx server.PgTx) {
		_, err := model.AddTeamGrantInTx(ctx, tx, *created.NetworkId, server.NowUtc().Add(-time.Hour), server.NowUtc().AddDate(1, 0, 0), 0)
		server.Raise(err)
	})
	self := &scimFixture{
		ctx:           ctx,
		teamNetworkId: *created.NetworkId,
		now:           server.NowUtc(),
		tierOn:        true,
		settings:      DefaultScimSettings(),
	}
	self.owner = model.GetNetworkMemberOfUser(ctx, self.teamNetworkId, ownerUserId)
	ownerMemberId := self.owner.MemberId
	self.ownerSession = session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: self.teamNetworkId, UserId: ownerUserId, MemberId: &ownerMemberId})
	hash := sha256.Sum256([]byte(scimTestBearer))
	SetBearerSource(&scimTestBearers{hashes: map[server.Id][]byte{self.teamNetworkId: hash[:]}})
	t.Cleanup(func() { SetBearerSource(nil) })
	t.Cleanup(testingSetService(self.settings, self.clock, func(ctx context.Context, networkId server.Id) error {
		if self.tierOn {
			return nil
		}
		return model.RequireTeamTier(ctx, server.NewId())
	}))
	self.router = router.NewRouter(ctx, Routes())
	return self
}

func (self *scimFixture) clock() time.Time {
	self.nowLock.Lock()
	defer self.nowLock.Unlock()
	return self.now
}

func (self *scimFixture) advance(timeout time.Duration) {
	self.nowLock.Lock()
	defer self.nowLock.Unlock()
	self.now = self.now.Add(timeout)
}

// A member of the team with an email and a role.
func (self *scimFixture) addMember(t testing.TB, email string, role model.NetworkMemberRole) *model.NetworkMember {
	t.Helper()
	var member *model.NetworkMember
	server.Tx(self.ctx, func(tx server.PgTx) {
		var err error
		member, err = model.AddNetworkMemberInTx(self.ctx, tx, &model.AddNetworkMemberArgs{NetworkId: self.teamNetworkId, UserId: server.NewId(), Email: &email, Role: role})
		server.Raise(err)
	})
	return member
}

// An untagged client of the member, as an enrollment's owner row records it.
func (self *scimFixture) addClient(t testing.TB, member *model.NetworkMember) server.Id {
	t.Helper()
	clientId := server.NewId()
	model.Testing_CreateDevice(self.ctx, self.teamNetworkId, server.NewId(), clientId, "scim-device", "test")
	server.Tx(self.ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(self.ctx, `INSERT INTO network_client_owner (client_id, owner_user_id, member_id) VALUES ($1, $2, $3)`, clientId, member.UserId, member.MemberId))
	})
	return clientId
}

func (self *scimFixture) clientActive(t testing.TB, clientId server.Id) (active bool) {
	t.Helper()
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT active FROM network_client WHERE client_id = $1`, clientId).Scan(&active))
	})
	return
}

// One request through the router, with the bearer unless bearer is set to another or "" for none.
func (self *scimFixture) do(t testing.TB, method string, path string, body any, bearer ...string) (int, map[string]any, http.Header) {
	t.Helper()
	var reader *bytes.Reader
	switch value := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(value))
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	request := httptest.NewRequest(method, path, reader)
	request.RemoteAddr = "192.0.2.10:443"
	token := scimTestBearer
	if 0 < len(bearer) {
		token = bearer[0]
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	request.Header.Set("Content-Type", scimContentType)
	recorder := httptest.NewRecorder()
	self.router.ServeHTTP(recorder, request)
	answer := map[string]any{}
	if 0 < recorder.Body.Len() {
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatalf("%s %s answered no JSON: %q", method, path, recorder.Body.String())
		}
	}
	return recorder.Code, answer, recorder.Header()
}

func (self *scimFixture) path(rest string) string {
	return "/scim/v2/" + self.teamNetworkId.String() + rest
}

// The team's queued changes of a kind, unexpired at the fixture's clock.
func (self *scimFixture) queued(t testing.TB, kind model.NetworkScimChangeKind) []*model.NetworkScimChange {
	t.Helper()
	var changes []*model.NetworkScimChange
	server.Tx(self.ctx, func(tx server.PgTx) {
		changes = model.GetNetworkScimChangesInTx(self.ctx, tx, self.teamNetworkId, self.clock().Add(-self.settings.Queue.ChangeRetention), kind)
	})
	return changes
}

// The team's admin event actions, in order.
func (self *scimFixture) eventActions() []string {
	actions := []string{}
	for _, event := range model.GetNetworkAdminEvents(self.ctx, self.teamNetworkId, 0, 200) {
		actions = append(actions, event.Action)
	}
	return actions
}

// The revocation suite's SCIM active=false, in Okta's PATCH form, Entra's (a string value under a path) and as a
// DELETE: each member is denied at once, its row gone and its untagged client deactivated, and its MemberRevoke queued
// with its email and role, cryptographic only once signed; one switched off reads active=false while its queued change
// lasts; and each is an admin event by scim.
func TestScimDeactivationDeniesAtOnceAndQueuesTheMemberRevoke(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-deny")
		okta := self.addMember(t, "okta.person@example.com", model.NetworkMemberRoleMember)
		entra := self.addMember(t, "entra.person@example.com", model.NetworkMemberRoleAuditor)
		deleted := self.addMember(t, "deleted.person@example.com", model.NetworkMemberRoleItAdmin)
		oktaClient := self.addClient(t, okta)

		status, answer, header := self.do(t, "PATCH", self.path("/Users/"+okta.MemberId.String()), map[string]any{
			"schemas":    []string{schemaPatchOp},
			"Operations": []map[string]any{{"op": "replace", "value": map[string]any{"active": false}}},
		})
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		connect.AssertEqual(t, answer["id"], okta.MemberId.String())
		connect.AssertEqual(t, header.Get("Content-Type"), scimContentType)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, okta.MemberId) == nil, true)
		connect.AssertEqual(t, self.clientActive(t, oktaClient), false)

		status, answer, _ = self.do(t, "PATCH", self.path("/Users/"+entra.MemberId.String()), `{"schemas":["`+schemaPatchOp+`"],"Operations":[{"op":"Replace","path":"active","value":"False"}]}`)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, entra.MemberId) == nil, true)

		status, _, _ = self.do(t, "DELETE", self.path("/Users/"+deleted.MemberId.String()), nil)
		connect.AssertEqual(t, status, http.StatusNoContent)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, deleted.MemberId) == nil, true)

		revokes := self.queued(t, model.NetworkScimChangeKindMemberRevoke)
		connect.AssertEqual(t, len(revokes), 3)
		roles := map[server.Id]model.NetworkMemberRole{}
		for _, change := range revokes {
			detail := &model.NetworkScimMemberRevokeDetail{}
			connect.AssertEqual(t, json.Unmarshal(change.Detail, detail), nil)
			roles[*change.MemberId] = detail.Role
		}
		connect.AssertEqual(t, roles[okta.MemberId], model.NetworkMemberRoleMember)
		// an AdminSet member's removal needs k of n, which the console and admin devices read from the queue
		connect.AssertEqual(t, roles[deleted.MemberId], model.NetworkMemberRoleItAdmin)

		// a deactivated user reads active false while its queued change lasts, and a second deactivation is idempotent
		status, answer, _ = self.do(t, "GET", self.path("/Users/"+okta.MemberId.String()), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		connect.AssertEqual(t, answer["userName"], "okta.person@example.com")
		status, answer, _ = self.setActive(t, okta.MemberId, false)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 3)
		// a membership that ended is not made again by SCIM: only an invite makes one
		status, answer, _ = self.setActive(t, okta.MemberId, true)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, answer["scimType"], scimTypeInvalidValue)
		// and a deletion after the deactivation ends nothing more
		status, _, _ = self.do(t, "DELETE", self.path("/Users/"+okta.MemberId.String()), nil)
		connect.AssertEqual(t, status, http.StatusNoContent)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 3)

		deactivations := 0
		for _, action := range self.eventActions() {
			if action == model.AdminEventActionScimDeactivate {
				deactivations += 1
			}
		}
		connect.AssertEqual(t, deactivations, 3)

		// the console's and admin devices' read of the queue
		changes, err := model.Testing_GetNetworkScimChanges(&model.GetNetworkScimChangesArgs{}, self.ownerSession, self.clock, func(ctx context.Context, networkId server.Id) model.NetworkTier {
			return model.NetworkTierTeam
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(changes.Changes), 3)
	})
}

// A member with an account of its own, an application it approved for the team, and a site where it lets the team pay
// for its traffic, beside one that its own network pays for.
type scimConnectedMember struct {
	member     *model.NetworkMember
	grant      *oauth.Testing_Grant
	teamCharge server.Id
	ownCharge  server.Id
}

func (self *scimFixture) addConnectedMember(t testing.TB, label string) *scimConnectedMember {
	t.Helper()
	userId, personalNetworkId := server.NewId(), server.NewId()
	model.Testing_CreateNetwork(self.ctx, personalNetworkId, label+"-"+personalNetworkId.String(), userId)
	email := label + "@example.com"
	connected := &scimConnectedMember{}
	server.Tx(self.ctx, func(tx server.PgTx) {
		var err error
		connected.member, err = model.AddNetworkMemberInTx(self.ctx, tx, &model.AddNetworkMemberArgs{NetworkId: self.teamNetworkId, UserId: userId, Email: &email, Role: model.NetworkMemberRoleAdmin})
		server.Raise(err)
	})
	var err error
	connected.grant, err = oauth.Testing_CreateGrant(self.ctx, userId, self.teamNetworkId, server.NowUtc())
	connect.AssertEqual(t, err, nil)
	addCharge := func(networkId server.Id, host string) (grantId server.Id) {
		server.Tx(self.ctx, func(tx server.PgTx) {
			now := model.LockTlsSignInInTx(self.ctx, tx, userId, "https://"+host)
			issued := false
			grantId, issued = model.IssueTlsChargeGrantInTx(self.ctx, tx, &model.TlsChargeGrant{
				GrantId: server.NewId(), VisitorUserId: userId, VisitorNetworkId: networkId, EndpointNetworkId: server.NewId(), Host: host, Port: 443,
				VisitorPays: sidecar.TlsChargeVisitorPaysAsk, RenewTime: now, ExpireTime: now.Add(30 * 24 * time.Hour),
			}, now)
			connect.AssertEqual(t, issued, true)
		}, server.TxReadCommitted)
		return
	}
	connected.teamCharge = addCharge(self.teamNetworkId, "shop.example.user.example")
	connected.ownCharge = addCharge(personalNetworkId, "own.example.user.example")
	return connected
}

// Whether a grant's row is revoked and tlsedge is told so by its mark.
func (self *scimFixture) chargeEnded(grantId server.Id) (revoked bool, marked bool) {
	server.Db(self.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(self.ctx, `SELECT revoke_time IS NOT NULL FROM network_tls_charge_grant WHERE grant_id = $1`, grantId).Scan(&revoked))
	})
	server.Redis(self.ctx, func(r server.RedisClient) {
		count, err := r.Exists(self.ctx, sidecar.TlsChargeRevokedKey(sidecar.Id(grantId))).Result()
		server.Raise(err)
		marked = count == 1
	})
	return
}

// Whichever way an IdP removes a person, what the person connected to the team ends with the request: its application
// renews nothing and its access tokens are refused, and the team pays at no site for it any more. Another member's
// stands, and what the person's own network pays for.
func TestScimDeactivationEndsWhatTheMemberConnected(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-connected")
		kept := self.addConnectedMember(t, "kept")
		deactivate := `{"schemas":["` + schemaPatchOp + `"],"Operations":[%s]}`
		for label, request := range map[string]struct {
			method string
			body   any
			status int
		}{
			"okta":   {method: "PATCH", body: fmt.Sprintf(deactivate, `{"op":"replace","value":{"active":false}}`), status: http.StatusOK},
			"entra":  {method: "PATCH", body: fmt.Sprintf(deactivate, `{"op":"Replace","path":"active","value":"False"}`), status: http.StatusOK},
			"delete": {method: "DELETE", status: http.StatusNoContent},
		} {
			removed := self.addConnectedMember(t, label)
			tokenEnded := func(connected *scimConnectedMember) bool {
				ended, err := model.OauthApplicationEnded(self.ctx, self.teamNetworkId, connected.member.UserId, connected.grant.ClientId, server.NowUtc().Add(-time.Second))
				connect.AssertEqual(t, err, nil)
				return ended
			}
			connect.AssertEqual(t, tokenEnded(removed), false)

			status, _, _ := self.do(t, request.method, self.path("/Users/"+removed.member.MemberId.String()), request.body)
			connect.AssertEqual(t, status, request.status)

			if err := removed.grant.Testing_Refresh(self.ctx); err == nil {
				t.Errorf("%s: the application renewed its access to the team", label)
			}
			if err := removed.grant.Testing_RedeemPendingCode(self.ctx); err == nil {
				t.Errorf("%s: the application redeemed a code for the team", label)
			}
			connect.AssertEqual(t, tokenEnded(removed), true)
			if revoked, marked := self.chargeEnded(removed.teamCharge); !revoked || !marked {
				t.Errorf("%s: the team still pays: revoked %t, marked %t", label, revoked, marked)
			}
			if revoked, marked := self.chargeEnded(removed.ownCharge); revoked || marked {
				t.Errorf("%s: what its own network pays for ended: revoked %t, marked %t", label, revoked, marked)
			}
			connect.AssertEqual(t, tokenEnded(kept), false)
		}
		connect.AssertEqual(t, kept.grant.Testing_Refresh(self.ctx), nil)
		if revoked, marked := self.chargeEnded(kept.teamCharge); revoked || marked {
			t.Errorf("another member's charge ended: revoked %t, marked %t", revoked, marked)
		}
	})
}

// The IdP switches the person on or off, by a PATCH.
func (self *scimFixture) setActive(t testing.TB, id server.Id, active bool) (int, map[string]any, http.Header) {
	t.Helper()
	return self.do(t, "PATCH", self.path("/Users/"+id.String()), map[string]any{
		"schemas":    []string{schemaPatchOp},
		"Operations": []map[string]any{{"op": "replace", "path": "active", "value": active}},
	})
}

// The ids GET /Users answers for a filter, "" for none.
func (self *scimFixture) listed(t testing.TB, filter string) []string {
	t.Helper()
	path := self.path("/Users")
	if filter != "" {
		path += "?filter=" + url.QueryEscape(filter)
	}
	status, answer, _ := self.do(t, "GET", path, nil)
	resources, _ := answer["Resources"].([]any)
	if status != http.StatusOK || answer["totalResults"] != float64(len(resources)) {
		t.Fatalf("the list for %q: %d %v", filter, status, answer)
	}
	ids := []string{}
	for _, resource := range resources {
		ids = append(ids, resource.(map[string]any)["id"].(string))
	}
	return ids
}

// A person the IdP deletes is gone for it from that answer on (RFC 7644 §3.6): it asks again after a lost answer, or
// anything else of the id, and reads 404, and no list holds the person, whom it may provision anew. So is one it switched
// off first and deletes then, who read active=false in between, and one who came in under the address it provisioned with
// another id. Each removal waits for its signature all the same, with the email and the role the console shows.
func TestScimDeletedPersonIsGoneForTheIdp(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-delete")
		owner := self.owner.MemberId.String()
		ed := self.addMember(t, "ed@team.example", model.NetworkMemberRoleMember)
		off := self.addMember(t, "off@team.example", model.NetworkMemberRoleItAdmin)
		status, provisioned, _ := self.do(t, "POST", self.path("/Users"), map[string]any{"schemas": []string{schemaUser}, "userName": "apart@team.example"})
		connect.AssertEqual(t, status, http.StatusCreated)
		apartScimUserId, err := server.ParseId(provisioned["id"].(string))
		connect.AssertEqual(t, err, nil)
		apart := self.addMember(t, "apart@team.example", model.NetworkMemberRoleMember)

		status, answer, _ := self.setActive(t, off.MemberId, false)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		connect.AssertEqual(t, self.listed(t, `userName eq "off@team.example"`), []string{off.MemberId.String()})

		for _, deleted := range []struct {
			id    server.Id
			email string
		}{
			{id: ed.MemberId, email: "ed@team.example"},
			{id: off.MemberId, email: "off@team.example"},
			{id: apartScimUserId, email: "apart@team.example"},
		} {
			user := self.path("/Users/" + deleted.id.String())
			status, _, _ := self.do(t, "DELETE", user, nil)
			connect.AssertEqual(t, status, http.StatusNoContent)
			for what, ask := range map[string]func() (int, map[string]any, http.Header){
				"a second DELETE": func() (int, map[string]any, http.Header) { return self.do(t, "DELETE", user, nil) },
				"a GET":           func() (int, map[string]any, http.Header) { return self.do(t, "GET", user, nil) },
				"active=false":    func() (int, map[string]any, http.Header) { return self.setActive(t, deleted.id, false) },
				"active=true":     func() (int, map[string]any, http.Header) { return self.setActive(t, deleted.id, true) },
				"a PUT": func() (int, map[string]any, http.Header) {
					return self.do(t, "PUT", user, map[string]any{"schemas": []string{schemaUser}, "userName": deleted.email, "active": true})
				},
			} {
				if status, answer, _ := ask(); status != http.StatusNotFound || answer["status"] != "404" {
					t.Errorf("%s of %s after its deletion: %d %v", what, deleted.email, status, answer)
				}
			}
			connect.AssertEqual(t, self.listed(t, fmt.Sprintf("userName eq %q", deleted.email)), []string{})
			connect.AssertEqual(t, self.listed(t, fmt.Sprintf("id eq %q", deleted.id.String())), []string{})
		}
		connect.AssertEqual(t, self.listed(t, ""), []string{owner})

		waiting := map[server.Id]*model.NetworkScimMemberRevokeDetail{}
		for _, change := range self.queued(t, model.NetworkScimChangeKindMemberRevoke) {
			detail := &model.NetworkScimMemberRevokeDetail{}
			connect.AssertEqual(t, json.Unmarshal(change.Detail, detail), nil)
			waiting[*change.MemberId] = detail
		}
		connect.AssertEqual(t, len(waiting), 3)
		for _, member := range []*model.NetworkMember{ed, off, apart} {
			connect.AssertEqual(t, model.GetNetworkMember(self.ctx, member.MemberId) == nil, true)
			detail := waiting[member.MemberId]
			if detail == nil || !detail.Deleted || detail.Email == nil || *detail.Email != *member.Email || detail.Role != member.Role {
				t.Errorf("%s's removal waits as %+v", *member.Email, detail)
			}
		}

		// the IdP takes Ed back: it finds nobody by his address, provisions him, and is answered another id
		status, again, _ := self.do(t, "POST", self.path("/Users"), map[string]any{"schemas": []string{schemaUser}, "userName": "ed@team.example"})
		connect.AssertEqual(t, status, http.StatusCreated)
		connect.AssertEqual(t, again["id"] == ed.MemberId.String(), false)
		connect.AssertEqual(t, self.listed(t, `userName eq "ed@team.example"`), []string{again["id"].(string)})
	})
}

// POST /Users of a person who is no member queues a user_create for an admin device's invite, its id the change's;
// a filter finds it; a second provisioning of the same person, or of a member's email, is a conflict; and active=false
// withdraws it, after which it is not found.
func TestScimProvisioningQueuesAnInviteAndWithdraws(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-create")
		member := self.addMember(t, "already.member@example.com", model.NetworkMemberRoleMember)

		status, answer, _ := self.do(t, "POST", self.path("/Users"), map[string]any{
			"schemas":    []string{schemaUser},
			"userName":   "New.Person@Example.com",
			"externalId": "idp-00u1",
			"emails":     []map[string]any{{"value": "new.person@example.com", "primary": true}},
			"active":     true,
		})
		connect.AssertEqual(t, status, http.StatusCreated)
		connect.AssertEqual(t, answer["userName"], "new.person@example.com")
		createdId, _ := answer["id"].(string)
		creates := self.queued(t, model.NetworkScimChangeKindUserCreate)
		connect.AssertEqual(t, len(creates), 1)
		connect.AssertEqual(t, creates[0].ChangeId.String(), createdId)
		connect.AssertEqual(t, creates[0].MemberId == nil, true)

		status, answer, _ = self.do(t, "GET", self.path(`/Users?filter=userName+eq+%22new.person%40example.com%22`), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["totalResults"], float64(1))
		status, answer, _ = self.do(t, "GET", self.path(`/Users?filter=externalId+eq+%22idp-00u1%22`), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["totalResults"], float64(1))
		status, answer, _ = self.do(t, "GET", self.path(`/Users?filter=userName+eq+%22already.member%40example.com%22`), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		resources, _ := answer["Resources"].([]any)
		connect.AssertEqual(t, len(resources), 1)
		connect.AssertEqual(t, resources[0].(map[string]any)["id"], member.MemberId.String())

		for _, userName := range []string{"new.person@example.com", "already.member@example.com"} {
			status, answer, _ = self.do(t, "POST", self.path("/Users"), map[string]any{"schemas": []string{schemaUser}, "userName": userName})
			connect.AssertEqual(t, status, http.StatusConflict)
			connect.AssertEqual(t, answer["scimType"], scimTypeUniqueness)
		}
		// no member is made from SCIM
		server.Tx(self.ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, len(model.GetNetworkMembersByEmailInTx(self.ctx, tx, self.teamNetworkId, "new.person@example.com")), 0)
		})

		status, answer, _ = self.do(t, "PATCH", self.path("/Users/"+createdId), map[string]any{
			"schemas":    []string{schemaPatchOp},
			"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
		})
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindUserCreate)), 0)
		status, _, _ = self.do(t, "GET", self.path("/Users/"+createdId), nil)
		connect.AssertEqual(t, status, http.StatusNotFound)
		// the member itself was never touched
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, member.MemberId) != nil, true)
	})
}

// Groups are kept as the IdP tells them, each change with an entry in the queue: create with a member, add and remove by PATCH in
// Okta's and Entra's forms, replace the name, delete; roles never sync, so a group grants nothing here.
func TestScimGroupsReadBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-groups")
		alice := self.addMember(t, "alice@example.com", model.NetworkMemberRoleMember)
		bob := self.addMember(t, "bob@example.com", model.NetworkMemberRoleMember)

		engineering := map[string]any{
			"schemas":     []string{schemaGroup},
			"externalId":  "idp-group-1",
			"displayName": "engineering",
			"members":     []map[string]any{{"value": alice.MemberId.String()}},
		}
		status, answer, _ := self.do(t, "POST", self.path("/Groups"), engineering)
		connect.AssertEqual(t, status, http.StatusCreated)
		groupId, _ := answer["id"].(string)
		connect.AssertEqual(t, answer["displayName"], "engineering")
		connect.AssertEqual(t, answer["externalId"], "idp-group-1")
		status, _, _ = self.do(t, "POST", self.path("/Groups"), engineering)
		connect.AssertEqual(t, status, http.StatusConflict)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindGroup)), 1)
		// it outlasts the queue's 7 days, which the entry of its creation does not
		self.advance(8 * 24 * time.Hour)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindGroup)), 0)
		status, _, _ = self.do(t, "GET", self.path("/Groups/"+groupId), nil)
		connect.AssertEqual(t, status, http.StatusOK)

		status, _, _ = self.do(t, "PATCH", self.path("/Groups/"+groupId), map[string]any{
			"schemas": []string{schemaPatchOp},
			"Operations": []map[string]any{
				{"op": "add", "path": "members", "value": []map[string]any{{"value": bob.MemberId.String()}}},
				{"op": "replace", "path": "displayName", "value": "platform"},
			},
		})
		connect.AssertEqual(t, status, http.StatusNoContent)
		status, _, _ = self.do(t, "PATCH", self.path("/Groups/"+groupId), `{"schemas":["`+schemaPatchOp+`"],"Operations":[{"op":"Remove","path":"members[value eq \"`+alice.MemberId.String()+`\"]"}]}`)
		connect.AssertEqual(t, status, http.StatusNoContent)

		status, answer, _ = self.do(t, "GET", self.path("/Groups/"+groupId), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["displayName"], "platform")
		members, _ := answer["members"].([]any)
		connect.AssertEqual(t, len(members), 1)
		connect.AssertEqual(t, members[0].(map[string]any)["value"], bob.MemberId.String())
		status, answer, _ = self.do(t, "GET", self.path(`/Groups?filter=displayName+eq+%22platform%22`), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["totalResults"], float64(1))

		status, _, _ = self.do(t, "DELETE", self.path("/Groups/"+groupId), nil)
		connect.AssertEqual(t, status, http.StatusNoContent)
		status, _, _ = self.do(t, "GET", self.path("/Groups/"+groupId), nil)
		connect.AssertEqual(t, status, http.StatusNotFound)
		// and so is every change of one that the IdP deleted, or never told of
		for _, method := range []string{"DELETE", "PUT"} {
			status, _, _ = self.do(t, method, self.path("/Groups/"+groupId), map[string]any{"displayName": "again"})
			connect.AssertEqual(t, status, http.StatusNotFound)
		}
		// the two changes and the deletion since
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindGroup)), 3)

		// a member that is no user id is refused, and nothing is queued for it
		status, _, _ = self.do(t, "POST", self.path("/Groups"), map[string]any{"displayName": "bad", "members": []map[string]any{{"value": "not-an-id"}}})
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindGroup)), 3)
		// the members' roles are the config repo's, untouched by any group
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, bob.MemberId).Role, model.NetworkMemberRoleMember)
	})
}

// A team whose plan lapsed keeps its members and their sign-ins, so its IdP still ends one: the member is denied at
// once and the removal queued. It provisions nobody and changes no group.
func TestScimOnALapsedTeamEndsAndNeverAdds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-lapsed")
		member := self.addMember(t, "ben@team.example", model.NetworkMemberRoleMember)
		clientId := self.addClient(t, member)
		status, group, _ := self.do(t, "POST", self.path("/Groups"), map[string]any{"schemas": []string{schemaGroup}, "displayName": "Design"})
		connect.AssertEqual(t, status, http.StatusCreated)
		groupPath := self.path("/Groups/" + group["id"].(string))

		self.tierOn = false
		for name, refused := range map[string]func() (int, map[string]any, http.Header){
			"a provisioning": func() (int, map[string]any, http.Header) {
				return self.do(t, "POST", self.path("/Users"), map[string]any{"schemas": []string{schemaUser}, "userName": "ana@team.example"})
			},
			"a new group": func() (int, map[string]any, http.Header) {
				return self.do(t, "POST", self.path("/Groups"), map[string]any{"schemas": []string{schemaGroup}, "displayName": "Sales"})
			},
			"a group's members": func() (int, map[string]any, http.Header) {
				return self.do(t, "PUT", groupPath, map[string]any{"schemas": []string{schemaGroup}, "displayName": "Design", "members": []map[string]any{{"value": member.MemberId.String()}}})
			},
			"a group's deletion": func() (int, map[string]any, http.Header) { return self.do(t, "DELETE", groupPath, nil) },
		} {
			if status, answer, _ := refused(); status != http.StatusForbidden || answer["status"] != "403" {
				t.Errorf("%s on a lapsed team: %d %v", name, status, answer)
			}
		}
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindUserCreate)), 0)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindGroup)), 1)

		status, answer, _ := self.do(t, "GET", self.path(`/Users?filter=userName+eq+%22ben%40team.example%22`), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["totalResults"], float64(1))
		status, answer, _ = self.do(t, "PATCH", self.path("/Users/"+member.MemberId.String()), map[string]any{
			"schemas":    []string{schemaPatchOp},
			"Operations": []map[string]any{{"op": "replace", "path": "active", "value": false}},
		})
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, member.MemberId) == nil, true)
		connect.AssertEqual(t, self.clientActive(t, clientId), false)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 1)
	})
}

// Every read of the people folds the queue, so past its bound a provisioning and a group change are told to try again
// later, and nothing of them is kept; a member's removal is denied and queued whatever the queue holds, and somebody is
// taken out of a group; and once a change left, the
// next is taken.
func TestScimQueueIsBounded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-bound")
		member := self.addMember(t, "ben@team.example", model.NetworkMemberRoleMember)
		self.settings.Queue.ChangeMaxCount = 2
		provision := func(userName string) (int, map[string]any, http.Header) {
			return self.do(t, http.MethodPost, self.path("/Users"), map[string]any{"schemas": []string{schemaUser}, "userName": userName, "active": true})
		}
		code, first, _ := provision("ana@team.example")
		connect.AssertEqual(t, code, http.StatusCreated)
		code, group, _ := self.do(t, http.MethodPost, self.path("/Groups"), map[string]any{"schemas": []string{schemaGroup}, "displayName": "Design", "members": []map[string]any{{"value": member.MemberId.String()}}})
		connect.AssertEqual(t, code, http.StatusCreated)
		events := len(self.eventActions())

		groupPath := self.path("/Groups/" + group["id"].(string))
		for name, refused := range map[string]func() (int, map[string]any, http.Header){
			"a provisioning": func() (int, map[string]any, http.Header) { return provision("cem@team.example") },
			"a new group": func() (int, map[string]any, http.Header) {
				return self.do(t, http.MethodPost, self.path("/Groups"), map[string]any{"schemas": []string{schemaGroup}, "displayName": "Sales"})
			},
			"a group's deletion": func() (int, map[string]any, http.Header) { return self.do(t, http.MethodDelete, groupPath, nil) },
		} {
			code, answer, header := refused()
			if code != http.StatusTooManyRequests || header.Get("Retry-After") != "3600" || answer["status"] != "429" {
				t.Errorf("%s past the bound: %d %v, Retry-After %q", name, code, answer, header.Get("Retry-After"))
			}
			// what makes room, and nothing that does not: an applied group's change stays its days
			if detail, _ := answer["detail"].(string); !strings.Contains(detail, "leaves as they join, and each one after 7 days") || strings.Contains(detail, "apply") {
				t.Errorf("%s past the bound says %q", name, detail)
			}
		}
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindUserCreate)), 1)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindGroup)), 1)
		connect.AssertEqual(t, len(self.eventActions()), events)

		// a read is answered, and the IdP still ends a member
		code, _, _ = self.do(t, http.MethodGet, groupPath, nil)
		connect.AssertEqual(t, code, http.StatusOK)
		// a group's change that takes somebody out may end a role, so the bound doesn't stop it; one that adds is stopped
		patch := func(op string) int {
			code, _, _ := self.do(t, http.MethodPatch, groupPath, map[string]any{"schemas": []string{schemaPatchOp}, "Operations": []map[string]any{{
				"op": op, "path": "members", "value": []map[string]any{{"value": member.MemberId.String()}},
			}}})
			return code
		}
		connect.AssertEqual(t, patch("remove"), http.StatusNoContent)
		_, taken, _ := self.do(t, http.MethodGet, groupPath, nil)
		if members, _ := taken["members"].([]any); len(members) != 0 {
			t.Errorf("the group past the bound still has %v", members)
		}
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindGroup)), 1)
		connect.AssertEqual(t, len(self.eventActions()), events+1)
		connect.AssertEqual(t, patch("add"), http.StatusTooManyRequests)
		code, _, _ = self.do(t, http.MethodDelete, self.path("/Users/"+member.MemberId.String()), nil)
		connect.AssertEqual(t, code, http.StatusNoContent)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, member.MemberId) == nil, true)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 1)

		// a withdrawn provisioning leaves room for one
		code, _, _ = self.do(t, http.MethodDelete, self.path("/Users/"+first["id"].(string)), nil)
		connect.AssertEqual(t, code, http.StatusNoContent)
		code, _, _ = provision("cem@team.example")
		connect.AssertEqual(t, code, http.StatusCreated)
		// and the bound is on bytes too
		self.settings.Queue.ChangeMaxCount, self.settings.Queue.ChangeMaxByteCount = 100, 1
		code, _, _ = provision("dee@team.example")
		connect.AssertEqual(t, code, http.StatusTooManyRequests)
	})
}

// A queued change lasts 7 days: past them reads leave it out, a deactivated user is not found, and the sweep deletes
// the rows.
func TestScimQueueExpiresAtSevenDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-expiry")
		member := self.addMember(t, "expiring@example.com", model.NetworkMemberRoleMember)
		status, _, _ := self.setActive(t, member.MemberId, false)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 1)

		self.advance(self.settings.Queue.ChangeRetention - time.Second)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 1)
		status, answer, _ := self.do(t, "GET", self.path("/Users/"+member.MemberId.String()), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["active"], false)
		self.advance(2 * time.Second)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 0)
		status, _, _ = self.do(t, "GET", self.path("/Users/"+member.MemberId.String()), nil)
		connect.AssertEqual(t, status, http.StatusNotFound)
		changes, err := model.Testing_GetNetworkScimChanges(&model.GetNetworkScimChangesArgs{}, self.ownerSession, self.clock, func(ctx context.Context, networkId server.Id) model.NetworkTier {
			return model.NetworkTierTeam
		})
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(changes.Changes), 0)

		removed := model.RemoveExpiredNetworkScimChanges(self.ctx, self.clock().Add(-self.settings.Queue.ChangeRetention))
		connect.AssertEqual(t, 1 <= removed, true)
	})
}

// The refusals: no bearer source (503), no bearer or another bearer (401, with WWW-Authenticate), a network outside
// the team tier (403), a path naming no network (404). Each is a SCIM error, and none changes the team.
func TestScimRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-refuse")
		member := self.addMember(t, "refused@example.com", model.NetworkMemberRoleMember)
		target := self.path("/Users/" + member.MemberId.String())

		status, answer, header := self.do(t, "DELETE", target, nil, "")
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, header.Get("WWW-Authenticate") != "", true)
		connect.AssertEqual(t, answer["status"], "401")
		status, _, _ = self.do(t, "DELETE", target, nil, "ur-scim-another-bearer")
		connect.AssertEqual(t, status, http.StatusUnauthorized)

		// a bearer of a network that is no team, as a personal one's would be
		personalNetworkId := server.NewId()
		hash := sha256.Sum256([]byte(scimTestBearer))
		SetBearerSource(&scimTestBearers{hashes: map[server.Id][]byte{personalNetworkId: hash[:]}})
		status, _, _ = self.do(t, "GET", "/scim/v2/"+personalNetworkId.String()+"/Users", nil)
		connect.AssertEqual(t, status, http.StatusForbidden)

		status, _, _ = self.do(t, "GET", "/scim/v2/not-a-network/Users", nil)
		connect.AssertEqual(t, status, http.StatusNotFound)

		SetBearerSource(nil)
		status, answer, _ = self.do(t, "DELETE", target, nil)
		connect.AssertEqual(t, status, http.StatusServiceUnavailable)
		connect.AssertEqual(t, answer["schemas"], []any{schemaError})

		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, member.MemberId) != nil, true)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 0)
	})
}

// RFC 7644 conformance by fixture: the discovery documents' schemas and fields, a ListResponse's shape and paging, a
// filter this server does not answer (400 invalidFilter), and a malformed body (400 invalidSyntax).
func TestScimMessagesConformToRfc7644(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-rfc")
		for i := range 3 {
			self.addMember(t, fmt.Sprintf("listed-%d@example.com", i), model.NetworkMemberRoleMember)
		}
		status, answer, _ := self.do(t, "GET", self.path("/ServiceProviderConfig"), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["schemas"], []any{schemaServiceProviderConfig})
		connect.AssertEqual(t, answer["patch"].(map[string]any)["supported"], true)
		connect.AssertEqual(t, answer["bulk"].(map[string]any)["supported"], false)
		status, answer, _ = self.do(t, "GET", self.path("/ResourceTypes"), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["totalResults"], float64(2))
		status, answer, _ = self.do(t, "GET", self.path("/Schemas"), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["schemas"], []any{schemaListResponse})

		// four users (the Owner and three members), two to a page from the second
		status, answer, _ = self.do(t, "GET", self.path("/Users?startIndex=2&count=2"), nil)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["schemas"], []any{schemaListResponse})
		connect.AssertEqual(t, answer["totalResults"], float64(4))
		connect.AssertEqual(t, answer["itemsPerPage"], float64(2))
		connect.AssertEqual(t, answer["startIndex"], float64(2))
		resources, _ := answer["Resources"].([]any)
		connect.AssertEqual(t, len(resources), 2)
		connect.AssertEqual(t, resources[0].(map[string]any)["schemas"], []any{schemaUser})

		status, answer, _ = self.do(t, "GET", self.path(`/Users?filter=name.familyName+co+%22x%22`), nil)
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, answer["scimType"], scimTypeInvalidFilter)
		status, answer, _ = self.do(t, "POST", self.path("/Users"), "{not json")
		connect.AssertEqual(t, status, http.StatusBadRequest)
		connect.AssertEqual(t, answer["scimType"], scimTypeInvalidSyntax)
		connect.AssertEqual(t, answer["schemas"], []any{schemaError})
	})
}

// The team tier for the model's route, on as the fixture's is.
func scimTestTeamTier(ctx context.Context, networkId server.Id) model.NetworkTier {
	return model.NetworkTierTeam
}

// Issues the fixture's team a SCIM bearer as its Owner, through the model's route.
func (self *scimFixture) issueBearer(t testing.TB) *model.NetworkScimTokenResult {
	t.Helper()
	issued, err := model.Testing_SetNetworkScimToken(&model.NetworkScimTokenArgs{}, self.ownerSession, server.NowUtc, scimTestTeamTier)
	if err != nil || issued.Error != nil || !issued.ScimOn || !strings.HasPrefix(issued.ScimBearer, "ur-scim-") {
		t.Fatalf("the issue: %v %+v", err, issued)
	}
	return issued
}

// api's bearer source over network_team (QD-828): a team that holds no bearer answers 401, never 503; the bearer POST
// /network/scim-token issues authenticates, at the base URL its answer names too; another team's bearer and the
// fixture's own test bearer are refused; a second issue retires the first at once; and a removal turns SCIM off.
func TestScimNetworkTeamBearerSource(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-source")
		other := newScimFixture(t, "scim-source-other")
		SetBearerSource(NetworkTeamBearerSource())
		status, answer, header := self.do(t, "GET", self.path("/ServiceProviderConfig"), nil, "ur-scim-held-by-no-team")
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		connect.AssertEqual(t, header.Get("WWW-Authenticate") != "", true)
		connect.AssertEqual(t, answer["schemas"], []any{schemaError})

		first := self.issueBearer(t)
		status, _, _ = self.do(t, "GET", self.path("/ServiceProviderConfig"), nil, first.ScimBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		scimUrl, err := url.Parse(first.ScimUrl)
		if err != nil || scimUrl.Path != "/scim/v2/"+self.teamNetworkId.String() {
			t.Fatalf("the answered base URL %q: %v", first.ScimUrl, err)
		}
		status, answer, _ = self.do(t, "GET", scimUrl.Path+"/Users", nil, first.ScimBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, answer["totalResults"], float64(1))
		for _, refused := range []struct {
			path   string
			bearer string
		}{
			{path: self.path("/Users"), bearer: scimTestBearer},
			{path: self.path("/Users"), bearer: first.ScimBearer + "x"},
			{path: other.path("/Users"), bearer: first.ScimBearer},
		} {
			status, _, _ = self.do(t, "GET", refused.path, nil, refused.bearer)
			connect.AssertEqual(t, status, http.StatusUnauthorized)
		}

		second := self.issueBearer(t)
		status, _, _ = self.do(t, "GET", self.path("/Users"), nil, first.ScimBearer)
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		status, _, _ = self.do(t, "GET", self.path("/Users"), nil, second.ScimBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		// the other team's own bearer is its own
		otherBearer := other.issueBearer(t)
		status, _, _ = self.do(t, "GET", other.path("/Users"), nil, otherBearer.ScimBearer)
		connect.AssertEqual(t, status, http.StatusOK)
		status, _, _ = self.do(t, "GET", self.path("/Users"), nil, otherBearer.ScimBearer)
		connect.AssertEqual(t, status, http.StatusUnauthorized)

		removed, err := model.Testing_SetNetworkScimToken(&model.NetworkScimTokenArgs{Remove: true}, self.ownerSession, server.NowUtc, scimTestTeamTier)
		if err != nil || !removed.Removed || removed.ScimOn {
			t.Fatalf("the removal: %v %+v", err, removed)
		}
		status, _, _ = self.do(t, "GET", self.path("/Users"), nil, second.ScimBearer)
		connect.AssertEqual(t, status, http.StatusUnauthorized)
		status, _, _ = self.do(t, "GET", other.path("/Users"), nil, otherBearer.ScimBearer)
		connect.AssertEqual(t, status, http.StatusOK)
	})
}

// The team's last Owner stays a member and an Owner with nothing queued, by a DELETE and by active false, since only an
// Owner's signature makes another one; their access ends at once all the same (owner decision 1446). The IdP is
// answered as for any deactivated user, again at a repeat, and active true brings them back. With a second Owner the
// first may go. The queue names the rights that a deactivated person held.
func TestScimKeepsTheLastOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-last-owner")
		owner := self.path("/Users/" + self.owner.MemberId.String())
		active := func() bool {
			status, user, _ := self.do(t, "GET", owner, nil)
			connect.AssertEqual(t, status, http.StatusOK)
			return user["active"] == true
		}
		patchActive := func(active bool) int {
			status, user, _ := self.do(t, "PATCH", owner, map[string]any{
				"schemas":    []string{schemaPatchOp},
				"Operations": []map[string]any{{"op": "replace", "path": "active", "value": active}},
			})
			if status == http.StatusOK {
				connect.AssertEqual(t, user["active"], any(active))
			}
			return status
		}
		for name, act := range map[string]struct {
			end  func() int
			want int
		}{
			"DELETE": {func() int {
				status, _, _ := self.do(t, "DELETE", owner, nil)
				return status
			}, http.StatusNoContent},
			"PATCH": {func() int { return patchActive(false) }, http.StatusOK},
		} {
			// the second is the IdP's own repeat
			for range 2 {
				if status := act.end(); status != act.want {
					t.Errorf("%s of the last Owner answered %d, want %d", name, status, act.want)
				}
				member := model.GetNetworkMember(self.ctx, self.owner.MemberId)
				if member == nil || member.Role != model.NetworkMemberRoleOwner || !member.Pending || active() {
					t.Fatalf("after %s the last Owner is %+v", name, member)
				}
			}
			connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 0)
			connect.AssertEqual(t, patchActive(true), http.StatusOK)
			if member := model.GetNetworkMember(self.ctx, self.owner.MemberId); member == nil || member.Pending || !active() {
				t.Fatalf("brought back after %s the last Owner is %+v", name, member)
			}
		}

		second := self.addMember(t, "second.owner@example.com", model.NetworkMemberRoleOwner)
		// an Owner's end takes a log that reads, and one in which the other signs alone
		defer testingSetAdminSignatures(func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error) {
			return &model.NetworkAdminSignatures{Needed: 1, MemberIds: []server.Id{self.owner.MemberId, second.MemberId}}, nil
		})()
		status, _, _ := self.do(t, "DELETE", owner, nil)
		connect.AssertEqual(t, status, http.StatusNoContent)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, self.owner.MemberId) == nil, true)

		helper := self.addMember(t, "helper@example.com", model.NetworkMemberRoleMember)
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				self.ctx, `UPDATE network_member SET rights = $2 WHERE member_id = $1`,
				helper.MemberId, int32(sidecar.MemberRightRead|sidecar.MemberRightPeople),
			))
		})
		status, _, _ = self.do(t, "DELETE", self.path("/Users/"+helper.MemberId.String()), nil)
		connect.AssertEqual(t, status, http.StatusNoContent)
		for _, change := range self.queued(t, model.NetworkScimChangeKindMemberRevoke) {
			if *change.MemberId != helper.MemberId {
				continue
			}
			detail := &model.NetworkScimMemberRevokeDetail{}
			connect.AssertEqual(t, json.Unmarshal(change.Detail, detail), nil)
			connect.AssertEqual(t, detail.Rights, []string{"read", "people"})
		}
	})
}

// The end of an admin whose signature the others' ends still need waits: their access ends at once, the IdP reads
// active false, singly and in the list, and the membership stays with nothing queued. active true brings them back,
// but not somebody whom the team suspended too. An unread log makes an end wait and never leaves the access. With the
// others' ends signed the same request ends the membership.
func TestScimEndOfAnAdminWhoIsStillNeededWaits(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newScimFixture(t, "scim-waits")
		first := self.addMember(t, "first.admin@example.com", model.NetworkMemberRoleAdmin)
		second := self.addMember(t, "second.admin@example.com", model.NetworkMemberRoleAdmin)
		signatures := &model.NetworkAdminSignatures{Needed: 2, MemberIds: []server.Id{self.owner.MemberId, first.MemberId, second.MemberId}}
		var signaturesErr error
		defer testingSetAdminSignatures(func(ctx context.Context, networkId server.Id) (*model.NetworkAdminSignatures, error) {
			return signatures, signaturesErr
		})()
		setActive := func(member *model.NetworkMember, active bool) {
			t.Helper()
			status, user, _ := self.do(t, "PATCH", self.path("/Users/"+member.MemberId.String()), map[string]any{
				"schemas":    []string{schemaPatchOp},
				"Operations": []map[string]any{{"op": "replace", "path": "active", "value": active}},
			})
			if status != http.StatusOK || user["active"] != any(active) {
				t.Fatalf("active %t answered %d %v", active, status, user)
			}
		}
		requireListed := func(member *model.NetworkMember, active bool) {
			t.Helper()
			status, list, _ := self.do(t, "GET", self.path("/Users"), nil)
			connect.AssertEqual(t, status, http.StatusOK)
			found := false
			for _, resource := range list["Resources"].([]any) {
				user := resource.(map[string]any)
				if user["id"] == member.MemberId.String() {
					found = true
					connect.AssertEqual(t, user["active"], any(active))
				}
			}
			connect.AssertEqual(t, found, true)
		}
		stands := func(member *model.NetworkMember, pending bool) {
			t.Helper()
			if current := model.GetNetworkMember(self.ctx, member.MemberId); current == nil || current.Pending != pending {
				t.Fatalf("the membership is %+v, want pending %t", current, pending)
			}
		}

		setActive(first, false)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, first.MemberId) == nil, true)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 1)

		setActive(second, false)
		stands(second, true)
		requireListed(second, false)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 1)
		setActive(second, true)
		stands(second, false)
		requireListed(second, true)

		server.Tx(self.ctx, func(tx server.PgTx) {
			_, err := model.SuspendNetworkMemberInTx(self.ctx, tx, &model.NetworkMemberSuspend{
				NetworkId: self.teamNetworkId, MemberId: second.MemberId, Time: self.clock(),
				Event: &model.AdminEvent{
					NetworkId: self.teamNetworkId, ActorKind: model.AdminEventActorSystem, Action: model.AdminEventActionMemberSuspend,
					TargetKind: model.AdminEventTargetMember, TargetId: &second.MemberId, Result: model.AdminEventResultOk,
				},
			})
			server.Raise(err)
		})
		// the IdP's own word stays, which it never took back
		requireListed(second, true)
		setActive(second, false)
		setActive(second, true)
		stands(second, true)

		// the first's end signed: two and one signature, though the log doesn't read now
		signatures, signaturesErr = nil, errors.New("synthetic")
		setActive(second, false)
		stands(second, true)
		signatures, signaturesErr = &model.NetworkAdminSignatures{Needed: 1, MemberIds: []server.Id{self.owner.MemberId, second.MemberId}}, nil
		setActive(second, false)
		connect.AssertEqual(t, model.GetNetworkMember(self.ctx, second.MemberId) == nil, true)
		connect.AssertEqual(t, len(self.queued(t, model.NetworkScimChangeKindMemberRevoke)), 2)
	})
}
