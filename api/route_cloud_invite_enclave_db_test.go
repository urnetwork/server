//go:build sidecar_pending

// The one enrollment key of the network's indexer enclave in a person's own cloud account (POST /sidecar/cloud-invite with an
// enclave_id; owner decision 1628), through the private API router. No test here has a log that api could read, but where
// one says so: the enclave may be about to open the very disk that the log lies on.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const cloudInvitePath = "/sidecar/cloud-invite"

// The fixture without a log at api.
func newCloudEnclaveInviteFixture(test *testing.T, t testing.TB, team bool) *enclaveInviteFixture {
	t.Helper()
	self := newEnclaveInviteFixture(test, t, team)
	model.SetConfigLogSequencer(nil)
	return self
}

func (self *enclaveInviteFixture) askCloud(bearer *strictExpBearer, body string) *httptest.ResponseRecorder {
	return self.serveEdited(http.MethodPost, cloudInvitePath, bearer.authorization(), json.RawMessage(body), bearer.proof())
}

func cloudEnclaveInviteBody(enclaveId server.Id) string {
	return fmt.Sprintf(`{"duration_seconds":300,"enclave_id":%q}`, enclaveId)
}

// The key that bearer gets for enclaveId, required to carry the enclave's two tags and nothing else of its own.
func (self *enclaveInviteFixture) mintCloud(bearer *strictExpBearer, enclaveId server.Id) string {
	self.t.Helper()
	response := self.askCloud(bearer, cloudEnclaveInviteBody(enclaveId))
	result := map[string]string{}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || len(result) != 1 || result["auth_key"] == "" {
		self.t.Fatalf("no key: %d %s", response.Code, response.Body.String())
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		self.t.Fatal("a cache may keep the key")
	}
	key, err := model.PeekAuthKey(self.ctx, result["auth_key"])
	server.Raise(err)
	enclaveTagId, enclaveIdTagId := sidecar.EnclaveTagAtom(), sidecar.EnclaveIdTagAtom(sidecar.Id(enclaveId))
	tagged := len(key.TagIds) == 2 && slices.Equal(key.TagIds[0], enclaveTagId.Bytes()) && slices.Equal(key.TagIds[1], enclaveIdTagId.Bytes())
	if !tagged || key.NetworkId != self.networkId || key.CreatorUserId != self.userId || key.Ephemeral || key.PreApproved || key.UseCount != 0 ||
		key.MaxUses != 1 || key.ExpireTime.Sub(key.CreateTime) != 300*time.Second {
		self.t.Fatalf("the key: %+v", key)
	}
	return result["auth_key"]
}

// Requires the one refusal of an enclave's key, and that none was made.
func (self *enclaveInviteFixture) refusedCloud(what string, bearer *strictExpBearer, enclaveId server.Id) {
	self.t.Helper()
	before := cloudInviteKeyCount(self.ctx, self.networkId)
	response := self.askCloud(bearer, cloudEnclaveInviteBody(enclaveId))
	if response.Code != http.StatusForbidden || strings.TrimSpace(response.Body.String()) != "This device cannot invite that enclave." {
		self.t.Fatalf("%s: %d %s", what, response.Code, response.Body.String())
	}
	if after := cloudInviteKeyCount(self.ctx, self.networkId); after != before {
		self.t.Fatalf("%s: %d keys, then %d", what, before, after)
	}
}

// The Owner's own device gets the key while the network's log can't be read anywhere. One computer enrolls with it, as the
// network's and nobody's own, and by that alone it is let in nowhere: api takes no admission with it, and the network's
// key administration stays closed to the device.
func TestCloudInviteOfAnEnclaveEnrollsOnce(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newCloudEnclaveInviteFixture(test, t, false)
		// the network keeps its storage itself, and with it its log
		t.Cleanup(model.Testing_SetNetworkEnrollLogLocal(func(ctx context.Context, networkId server.Id) (bool, bool, error) {
			return networkId == self.networkId, false, nil
		}))
		enclaveId := server.NewId()
		body := json.RawMessage(cloudEnclaveInviteBody(enclaveId))
		for name, authorization := range map[string]string{"no proof": self.bearer.authorization(), "a network token": self.root(), "an API key": self.key()} {
			if response := self.serve(http.MethodPost, cloudInvitePath, authorization, body); response.Code != http.StatusForbidden {
				t.Fatalf("%s: %d %s", name, response.Code, response.Body.String())
			}
		}
		if count := cloudInviteKeyCount(self.ctx, self.networkId); count != 0 {
			t.Fatalf("%d keys with no proof of a device", count)
		}

		authKey := self.mintCloud(self.bearer, enclaveId)
		proof := self.bearer.proof()
		for i, status := range []int{http.StatusOK, http.StatusForbidden} {
			if response := self.serveEdited(http.MethodPost, cloudInvitePath, self.bearer.authorization(), body, proof); response.Code != status {
				t.Fatalf("a proof's use %d: %d", i+1, response.Code)
			}
		}

		enrolled, status := self.enroll(authKey)
		if status != http.StatusOK {
			t.Fatalf("the enrollment: %d", status)
		}
		var clientCount int
		server.Db(self.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(self.ctx, `
				SELECT count(*) FROM network_client c JOIN network_client_owner o ON o.client_id = c.client_id
				WHERE c.client_id = $1 AND c.network_id = $2 AND o.tagged AND NOT o.ephemeral AND o.owner_user_id IS NULL AND o.sponsor_user_id = $3
			`, enrolled.ClientId, self.networkId, self.userId).Scan(&clientCount))
		})
		if clientCount != 1 {
			t.Fatal("the enclave enrolled as somebody's own device")
		}
		if _, status := self.enroll(authKey); status != http.StatusUnauthorized {
			t.Fatalf("a spent key: %d", status)
		}

		enclaveTagId := sidecar.EnclaveTagAtom()
		administered := map[string]any{"duration_seconds": 300, "max_uses": 1, "tags": []string{fmt.Sprintf("%x", enclaveTagId.Bytes())}}
		if response := self.serveEdited(http.MethodPost, "/network/auth-keys", self.bearer.authorization(), administered, self.bearer.proof()); response.Code != http.StatusForbidden {
			t.Fatalf("the key administration: %d", response.Code)
		}
	})
}

// The body is the lifetime and the enclave, whatever their order, and no caller names a tag, a use count or another owner.
// Without an enclave the key has no tags, as before.
func TestCloudInviteOfAnEnclaveBody(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newCloudEnclaveInviteFixture(test, t, false)
		id := server.NewId().String()
		for _, body := range []string{
			`{"enclave_id":"` + id + `"}`,
			`{"duration_seconds":299,"enclave_id":"` + id + `"}`,
			`{"duration_seconds":901,"enclave_id":"` + id + `"}`,
			`{"duration_seconds":0,"enclave_id":"` + id + `"}`,
			`{"duration_seconds":null,"enclave_id":"` + id + `"}`,
			`{"duration_seconds":300,"enclave_id":null}`,
			`{"duration_seconds":300,"enclave_id":""}`,
			`{"duration_seconds":300,"enclave_id":7}`,
			`{"duration_seconds":300,"enclave_id":["` + id + `"]}`,
			`{"duration_seconds":300,"enclave_id":"` + strings.Replace(id, "-", "", 1) + `"}`,
			`{"duration_seconds":300,"enclave_id":"{` + id + `}"}`,
			`{"duration_seconds":300,"enclave_id":"` + server.Id{}.String() + `"}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","enclave_id":"` + id + `"}`,
			`{"duration_seconds":300,"Enclave_id":"` + id + `"}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","incarnation":1}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","tags":["tag"]}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","max_uses":2}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","pre_approved":true}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `","member_id":null}`,
			`{"duration_seconds":300,"enclave_id":"` + id + `"`,
		} {
			response := self.askCloud(self.bearer, body)
			if response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), "ur-authkey-") {
				t.Fatalf("%s: %d", body, response.Code)
			}
		}
		if count := cloudInviteKeyCount(self.ctx, self.networkId); count != 0 {
			t.Fatalf("%d keys after refused bodies", count)
		}
		for body, tagCount := range map[string]int{
			`{"enclave_id":"` + id + `","duration_seconds":900}`:                              2,
			`{"enclave_id":"` + strings.ReplaceAll(id, "-", "") + `","duration_seconds":900}`: 2,
			`{"duration_seconds":900}`:                                                        0,
		} {
			response := self.askCloud(self.bearer, body)
			result := map[string]string{}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil {
				t.Fatalf("%s: %d", body, response.Code)
			}
			if key, err := model.PeekAuthKey(self.ctx, result["auth_key"]); err != nil || len(key.TagIds) != tagCount || key.MaxUses != 1 || key.PreApproved {
				t.Fatalf("%s: %+v %v", body, key, err)
			}
		}
	})
}

// An enclave that the broker has any row for gets its key from the other route alone, whoever's it is and whatever became of
// it, and the refusal uses up nothing there.
func TestCloudInviteRefusesRentedEnclaves(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newCloudEnclaveInviteFixture(test, t, false)
		for name, room := range map[string]enclaveInviteRoom{
			"one that starts":             {},
			"one that ended":              {vmGone: true, removed: true},
			"a later start":               {incarnation: 7},
			"another network's":           {networkId: server.NewId(), sponsorId: server.NewId()},
			"one with nobody's approval":  {unapproved: true},
			"one that its keeper started": {incarnation: 2, keeperStart: true},
		} {
			room.enclaveId = server.NewId()
			self.room(room)
			self.refusedCloud(name, self.bearer, room.enclaveId)
			if self.keyOf(room.enclaveId, max(room.incarnation, 1)) != nil {
				t.Fatalf("%s: the refusal used up its one key", name)
			}
		}
		self.mintCloud(self.bearer, server.NewId())
	})
}

// A row that the broker writes while the key is being made refuses it too: the key's own transaction asks.
func TestCloudInviteAsksForARentedEnclaveInItsTransaction(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newCloudEnclaveInviteFixture(test, t, false)
		enclaveId, called := server.NewId(), false
		previous := model.Testing_CreateAuthKeyBeforeTx
		defer func() { model.Testing_CreateAuthKeyBeforeTx = previous }()
		model.Testing_CreateAuthKeyBeforeTx = func() {
			if !called {
				called = true
				self.room(enclaveInviteRoom{enclaveId: enclaveId})
			}
		}
		self.refusedCloud("an enclave rented meanwhile", self.bearer, enclaveId)
		if !called {
			t.Fatal("the row came before the caller was judged")
		}
	})
}

// The device is judged as for any invite: its own live client, bound, of its person, and neither a tagged nor an ephemeral
// device, one that only forwards, a window, a guest nor a child of a child. An app's own sidecar is one.
func TestCloudInviteOfAnEnclaveChecksTheDevice(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newCloudEnclaveInviteFixture(test, t, false)
		token, err := session.ParseByJwt(self.ctx, self.bearer.token)
		server.Raise(err)
		enclaveId := server.NewId()
		args := &model.CloudInviteArgs{DurationSeconds: 300, EnclaveId: &enclaveId}
		refused := func(name string, client *session.ClientSession) {
			t.Helper()
			if got, err := model.CreateCloudInvite(args, client); got != nil || err == nil {
				t.Fatalf("%s received an enclave's key", name)
			}
		}
		other := server.NewId()
		for name, change := range map[string]func(*session.ByJwt){
			"another device":    func(caller *session.ByJwt) { caller.DeviceId = &other },
			"another client":    func(caller *session.ByJwt) { caller.ClientId = &other },
			"no client":         func(caller *session.ByJwt) { caller.ClientId = nil },
			"another network":   func(caller *session.ByJwt) { caller.NetworkId = other },
			"another user":      func(caller *session.ByJwt) { caller.UserId = other },
			"another member":    func(caller *session.ByJwt) { caller.MemberId = &other },
			"a guest":           func(caller *session.ByJwt) { caller.GuestMode = true },
			"a child":           func(caller *session.ByJwt) { caller.RootClientId = &other },
			"no proof required": func(caller *session.ByJwt) { caller.StrictExp = false },
			"an egress window":  func(caller *session.ByJwt) { caller.EgressWindow = true },
			"an API key's":      func(caller *session.ByJwt) { caller.ApiKeyId = &other },
		} {
			caller := *token
			change(&caller)
			refused(name, &session.ClientSession{Ctx: self.ctx, ByJwt: &caller})
		}
		refused("a session with no proof of who it is", &session.ClientSession{Ctx: self.ctx, ByJwt: token, UnsignedIdentity: true})
		refused("an API key", &session.ClientSession{Ctx: self.ctx, ByJwt: token, ApiKeyAuthenticated: true})
		for _, column := range []string{"forward_only", "tagged", "ephemeral"} {
			mark := func(value bool) {
				self.exec("UPDATE network_client_owner SET "+column+" = $2 WHERE client_id = $1", self.bearer.clientId, value)
			}
			mark(true)
			self.refusedCloud("a device marked "+column, self.bearer, enclaveId)
			mark(false)
		}

		deviceId, device := self.mintClient(t, self.root(), nil)
		child := bindStrictExpBearer(test, self.routeAccessDbFixture, self.mintMarked(t, "Bearer "+device, map[string]any{
			"source_client_id": deviceId, "admin_refused": true, "strict_exp": true, "declares_no_egress": true,
		}, nil))
		self.mintCloud(child, server.NewId())
		self.exec("UPDATE network_client SET active = false WHERE client_id = $1", deviceId)
		if response := self.askCloud(child, cloudEnclaveInviteBody(enclaveId)); response.Code == http.StatusOK {
			t.Fatal("the sidecar of a removed device received an enclave's key")
		}

		if !model.SetSidecarIdentityRevoked(self.ctx, self.sidecarId, server.NowUtc()) {
			t.Fatal("failed to revoke the caller")
		}
		refused("a revoked device", &session.ClientSession{Ctx: self.ctx, ByJwt: token})
	})
}

// In a Team an Owner or an Admin alone, whatever rights another role was given, judged again in the key's transaction. A
// role that owns tags has no log asked for it. An ordinary member still invites a machine of their own.
func TestCloudInviteOfAnEnclaveTeamRoles(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		self := newCloudEnclaveInviteFixture(test, t, true)
		set := func(update string) {
			self.exec("UPDATE network_member SET "+update+" WHERE network_id = $1 AND user_id = $2", self.networkId, self.userId)
		}
		for _, role := range []model.NetworkMemberRole{model.NetworkMemberRoleMember, model.NetworkMemberRoleNetworkAdmin, model.NetworkMemberRoleItAdmin,
			model.NetworkMemberRoleBillingAdmin, model.NetworkMemberRoleAuditor, "unknown"} {
			for _, rights := range []int{0, 1<<15 - 1} {
				set(fmt.Sprintf("role = '%s', rights = %d", role, rights))
				self.refusedCloud(fmt.Sprintf("%s with rights %d", role, rights), self.bearer, server.NewId())
			}
		}
		set("role = 'member', rights = 0")
		if response := self.askCloud(self.bearer, `{"duration_seconds":300}`); response.Code != http.StatusOK {
			t.Fatalf("a member's own machine: %d", response.Code)
		}

		set("role = 'admin'")
		previous := model.Testing_CreateAuthKeyBeforeTx
		defer func() { model.Testing_CreateAuthKeyBeforeTx = previous }()
		for _, update := range []string{"role = 'member'", "role = 'network_admin'", "pending = true"} {
			called := false
			model.Testing_CreateAuthKeyBeforeTx = func() { set(update); called = true }
			self.refusedCloud("after "+update, self.bearer, server.NewId())
			if !called {
				t.Fatalf("%s came before the role was read", update)
			}
			set("role = 'admin', pending = false")
		}
		model.Testing_CreateAuthKeyBeforeTx = nil
		self.mintCloud(self.bearer, server.NewId())
		set("role = 'owner'")
		self.mintCloud(self.bearer, server.NewId())
	})
}
