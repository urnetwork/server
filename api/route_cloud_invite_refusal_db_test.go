//go:build sidecar_pending

// The proof, body, caller and transaction boundaries of the VM invite (QD-2030).

package api

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// A refused request must leave the network's key count unchanged.
func cloudInviteKeyCount(ctx context.Context, networkId server.Id) int {
	count := 0
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, "SELECT COUNT(*) FROM network_auth_key WHERE network_id = $1", networkId).Scan(&count))
	})
	return count
}

// Even a member with a fresh proof cannot widen the key. Old and foreign proofs fail before the handler.
func TestCloudInviteRefusesBroaderKeys(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		ctx := t.Context()
		self := newRouteAccessDbFixture(t, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		bearer := mintStrictExpBearer(test, self)
		const path = "/sidecar/cloud-invite"
		for _, body := range []string{
			`{}`, `null`, `{"duration_seconds":299}`, `{"duration_seconds":901}`, `{"duration_seconds":300.5}`,
			`{"duration_seconds":300,"max_uses":1}`, `{"duration_seconds":300,"pre_approved":true}`,
			`{"duration_seconds":300,"ephemeral":true}`, `{"duration_seconds":300,"tags":["tag"]}`,
			`{"duration_seconds":300,"member_id":null}`, `{"duration_seconds":300,"network_id":"other"}`,
			`{"duration_seconds":300,"client_id":"other"}`, `{"duration_seconds":300,"user_id":"other"}`,
			`{"duration_seconds":300,"device_id":"other"}`, `{"duration_seconds":300,"duration_seconds":600}`,
			`{"Duration_seconds":300}`, `{"duration_seconds":9223372036854775807}`,
		} {
			response := self.serveEdited(http.MethodPost, path, bearer.authorization(), json.RawMessage(body), bearer.proof())
			if response.Code != http.StatusBadRequest || strings.Contains(response.Body.String(), "ur-authkey-") {
				t.Fatalf("invalid request %s got %d", body, response.Code)
			}
		}
		args := map[string]int{"duration_seconds": 300}
		_, foreign, err := ed25519.GenerateKey(nil)
		server.Raise(err)
		for name, change := range map[string]func(r *http.Request){
			"expired": func(r *http.Request) {
				r.Header.Set(session.DpopHeader, session.Testing_SignDpopProof(bearer.privateKey, r.Method,
					session.Testing_DpopApiUrl(path), bearer.token, "cloud-old", server.NowUtc().Add(-time.Hour)))
			},
			"foreign": func(r *http.Request) {
				r.Header.Set(session.DpopHeader, session.Testing_SignDpopProof(foreign, r.Method,
					session.Testing_DpopApiUrl(path), bearer.token, "cloud-foreign", server.NowUtc()))
			},
			"other route": func(r *http.Request) {
				r.Header.Set(session.DpopHeader, session.Testing_SignDpopProof(bearer.privateKey, r.Method,
					session.Testing_DpopApiUrl("/network/auth-client"), bearer.token, "cloud-other", server.NowUtc()))
			},
		} {
			response := self.serveEdited(http.MethodPost, path, bearer.authorization(), args, change)
			if response.Code != http.StatusForbidden {
				t.Fatalf("%s proof got %d", name, response.Code)
			}
		}
		_, legacy := self.mintClient(t, self.root(), nil)
		if response := self.serve(http.MethodPost, path, "Bearer "+legacy, args); response.Code != http.StatusForbidden {
			t.Fatalf("unmarked client got %d", response.Code)
		}
		if cloudInviteKeyCount(ctx, self.networkId) != 0 {
			t.Fatal("a refused request left a key")
		}
	})
}

// The server reads live ownership and the newest binding even after authentication has succeeded.
func TestCloudInviteChecksCurrentDevice(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		ctx := t.Context()
		self := newRouteAccessDbFixture(t, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		bearer := mintStrictExpBearer(test, self)
		token, err := session.ParseByJwt(ctx, bearer.token)
		server.Raise(err)
		args := &model.CloudInviteArgs{DurationSeconds: 300}
		refused := func(name string, client *session.ClientSession) {
			t.Helper()
			if got, err := model.CreateCloudInvite(args, client); got != nil || err == nil {
				t.Fatalf("%s received an invite", name)
			}
		}
		other := server.NewId()
		for name, change := range map[string]func(*session.ByJwt){
			"other device":      func(caller *session.ByJwt) { caller.DeviceId = &other },
			"other client":      func(caller *session.ByJwt) { caller.ClientId = &other },
			"other network":     func(caller *session.ByJwt) { caller.NetworkId = other },
			"other user":        func(caller *session.ByJwt) { caller.UserId = other },
			"other member":      func(caller *session.ByJwt) { caller.MemberId = &other },
			"guest":             func(caller *session.ByJwt) { caller.GuestMode = true },
			"lag guest":         func(caller *session.ByJwt) { caller.LagGuest = true },
			"child":             func(caller *session.ByJwt) { caller.RootClientId = &other },
			"no proof required": func(caller *session.ByJwt) { caller.StrictExp = false },
			"egress window":     func(caller *session.ByJwt) { caller.EgressWindow = true },
		} {
			caller := *token
			change(&caller)
			refused(name, &session.ClientSession{Ctx: ctx, ByJwt: &caller})
		}
		caller := &session.ClientSession{Ctx: ctx, ByJwt: token}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := model.CreateCloudInvite(args, &session.ClientSession{Ctx: cancelled, ByJwt: token}); !errors.Is(err, context.Canceled) {
			t.Fatal("a cancelled mint did not stop")
		}
		for _, column := range []string{"forward_only", "tagged", "ephemeral"} {
			mark := func(value bool) {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, "UPDATE network_client_owner SET "+column+" = $2 WHERE client_id = $1", bearer.clientId, value))
				})
			}
			mark(true)
			refused(column, caller)
			mark(false)
		}
		var sidecarId server.Id
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, "SELECT sidecar_id FROM sidecar_identity_binding WHERE client_id = $1", bearer.clientId).Scan(&sidecarId))
		})
		if !model.SetSidecarIdentityRevoked(ctx, sidecarId, server.NowUtc()) {
			t.Fatal("failed to revoke the caller")
		}
		refused("revoked", caller)
		if cloudInviteKeyCount(ctx, self.networkId) != 0 {
			t.Fatal("a refused caller left a key")
		}
	})
}

// An ordinary member can mint on this membership. Losing the role or the membership after the role read
// must prevent the key in its transaction.
func TestCloudInviteRechecksMemberInKeyTransaction(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		ctx := t.Context()
		self := newRouteAccessDbFixture(t, ctx)
		teamId := server.NewId()
		model.Testing_CreateNetwork(ctx, teamId, "team-"+teamId.String(), server.NewId())
		var member *model.NetworkMember
		data := model.Pro().Pro.Data
		model.Pro().Pro.Data = 10 * model.Tib
		defer func() { model.Pro().Pro.Data = data }()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "INSERT INTO network_team(network_id) VALUES ($1)", teamId))
			// a team that is not paid for takes no first device
			now := server.NowUtc()
			_, err := model.AddTeamGrantInTx(ctx, tx, teamId, now.Add(-time.Hour), now.Add(30*24*time.Hour), 0)
			server.Raise(err)
			member, err = model.AddNetworkMemberInTx(ctx, tx, &model.AddNetworkMemberArgs{
				NetworkId: teamId, UserId: self.userId, Role: model.NetworkMemberRoleMember,
			})
			server.Raise(err)
		})
		self.networkId = teamId
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		signIn := model.ResolveNetworkSignIn(ctx, self.userId, teamId, server.NowUtc())
		if signIn == nil || signIn.MemberId == nil || *signIn.MemberId != member.MemberId {
			t.Fatal("the team sign-in is missing")
		}
		self.rootToken = model.NewNetworkSignInByJwt(signIn, false).Testing_Sign()
		bearer := mintStrictExpBearer(test, self)
		mint := func() int {
			return self.serveEdited(http.MethodPost, "/sidecar/cloud-invite", bearer.authorization(),
				map[string]int{"duration_seconds": 300}, bearer.proof()).Code
		}
		if status := mint(); status != http.StatusOK || cloudInviteKeyCount(ctx, teamId) != 1 {
			t.Fatalf("ordinary member got %d", status)
		}
		previous := model.Testing_CreateAuthKeyBeforeTx
		defer func() { model.Testing_CreateAuthKeyBeforeTx = previous }()
		for _, update := range []string{"role = 'unknown'", "pending = true"} {
			called := false
			model.Testing_CreateAuthKeyBeforeTx = func() {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, "UPDATE network_member SET "+update+" WHERE member_id = $1", member.MemberId))
				})
				called = true
			}
			if status := mint(); status != http.StatusForbidden || !called || cloudInviteKeyCount(ctx, teamId) != 1 {
				t.Fatalf("after %s got %d, role changed %t", update, status, called)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, "UPDATE network_member SET role = 'member', pending = false WHERE member_id = $1", member.MemberId))
			})
		}
	})
}
