//go:build sidecar_pending

// A cloud invite starts with a bound device, enrolls at most one ordinary device of the same member and
// authorizes no admission. Run entirely through the private API router (QD-2030).

package api

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The old key routes are still forbidden. The one new route binds the proof to this call and the key to the
// caller, including in the actual enrollment and in a second attempt with the same bearer.
func TestCloudInviteEnrollsOnce(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		ctx := t.Context()
		self := newRouteAccessDbFixture(t, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		bearer := mintStrictExpBearer(test, self)
		const path = "/sidecar/cloud-invite"
		args := map[string]int{"duration_seconds": 300}
		if response := self.serve(http.MethodPost, path, bearer.authorization(), args); response.Code != http.StatusForbidden {
			t.Fatalf("without proof got %d", response.Code)
		}
		if response := self.serve(http.MethodPost, path, self.root(), args); response.Code != http.StatusForbidden {
			t.Fatalf("network token got %d", response.Code)
		}
		if response := self.serveEdited(http.MethodPost, "/network/auth-keys", bearer.authorization(), args, bearer.proof()); response.Code != http.StatusForbidden {
			t.Fatalf("admin route got %d", response.Code)
		}
		mint := func(seconds int) string {
			t.Helper()
			args := map[string]int{"duration_seconds": seconds}
			proof := bearer.proof()
			response := self.serveEdited(http.MethodPost, path, bearer.authorization(), args, proof)
			result := map[string]string{}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil ||
				len(result) != 1 || result["auth_key"] == "" {
				t.Fatalf("the bound caller did not receive a single bearer, status %d", response.Code)
			}
			if response := self.serveEdited(http.MethodPost, path, bearer.authorization(), args, proof); response.Code != http.StatusForbidden {
				t.Fatalf("reused proof got %d", response.Code)
			}
			key, err := model.PeekAuthKey(ctx, result["auth_key"])
			if err != nil || key.NetworkId != self.networkId || key.CreatorUserId != self.userId || key.Ephemeral ||
				key.PreApproved || len(key.TagIds) != 0 || key.UseCount != 0 || key.MaxUses != 1 ||
				key.ExpireTime.Sub(key.CreateTime) != time.Duration(seconds)*time.Second {
				t.Fatal("the minted key exceeded the caller's invite authority")
			}
			return result["auth_key"]
		}
		invite := mint(900)
		publicKey, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		enroll := &model.NetworkEnrollArgs{
			AuthKey: invite, ClientPublicKey: publicKey, DeviceSpec: "cloud-vm", AdminRefused: true, StrictExp: true,
		}
		response := self.serve(http.MethodPost, "/network/enroll", "", enroll)
		enrolled := &model.NetworkEnrollResult{}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), enrolled) != nil || enrolled.ClientId == (server.Id{}) {
			t.Fatalf("enrollment got %d", response.Code)
		}
		var owned bool
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM network_client c JOIN network_client_owner o ON c.client_id = o.client_id
					WHERE c.client_id = $1 AND c.network_id = $2 AND o.owner_user_id = $3
						AND NOT o.tagged AND NOT o.ephemeral AND o.sponsor_user_id IS NULL AND o.auth_key_id IS NOT NULL
				)
			`, enrolled.ClientId, self.networkId, self.userId).Scan(&owned))
		})
		if !owned {
			t.Fatal("enrolled a VM outside the caller's membership")
		}
		// the VM that never heard its answer asks again and has the client its first try made; the spent key makes no other
		again := &model.NetworkEnrollResult{}
		if response := self.serve(http.MethodPost, "/network/enroll", "", enroll); response.Code != http.StatusOK ||
			json.Unmarshal(response.Body.Bytes(), again) != nil || again.ClientId != enrolled.ClientId {
			t.Fatalf("the enrollment asked again got %d", response.Code)
		}
		otherPublicKey, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		other := *enroll
		other.ClientPublicKey = otherPublicKey
		if response := self.serve(http.MethodPost, "/network/enroll", "", &other); response.Code != http.StatusUnauthorized {
			t.Fatalf("spent key got %d", response.Code)
		}
		lapsed := mint(300)
		key, err := model.PeekAuthKey(ctx, lapsed)
		if err != nil {
			t.Fatal("could not read the second invite")
		}
		defer model.Testing_SetAuthKeyClock(func() time.Time { return key.ExpireTime })()
		if _, err := model.PeekAuthKey(ctx, lapsed); !errors.Is(err, model.ErrAuthKeyExpired) {
			t.Fatal("an invite survived its deadline")
		}
	})
}

// An app's sidecar is a child of the client its device signed in as, and invites its member's VM as any sidecar does.
// Its own children cannot, nor can it once its device's client is gone.
func TestCloudInviteForAnAppsSidecar(test *testing.T) {
	server.DefaultTestEnv().Run(test, func(t testing.TB) {
		ctx := t.Context()
		self := newRouteAccessDbFixture(t, ctx)
		defer server.Testing_PushSidecarConfig(self.previewYaml())()
		deviceId, device := self.mintClient(t, self.root(), nil)
		child := bindStrictExpBearer(test, self, self.mintMarked(t, "Bearer "+device, map[string]any{
			"source_client_id": deviceId, "admin_refused": true, "strict_exp": true, "declares_no_egress": true,
		}, nil))
		mint := func(bearer *strictExpBearer) int {
			return self.serveEdited(http.MethodPost, "/sidecar/cloud-invite", bearer.authorization(),
				map[string]int{"duration_seconds": 300}, bearer.proof()).Code
		}
		if status := mint(child); status != http.StatusOK || cloudInviteKeyCount(ctx, self.networkId) != 1 {
			t.Fatalf("the app's sidecar got %d", status)
		}
		window := self.mintMarked(t, child.authorization(), map[string]any{"source_client_id": child.clientId}, child.proof())
		if status := mint(&strictExpBearer{clientId: *window.ClientId, token: *window.ByClientJwt, privateKey: child.privateKey}); status != http.StatusForbidden {
			t.Fatalf("the sidecar's own child got %d", status)
		}
		token, err := session.ParseByJwt(ctx, child.token)
		server.Raise(err)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, "UPDATE network_client SET active = false WHERE client_id = $1", deviceId))
		})
		if got, err := model.CreateCloudInvite(&model.CloudInviteArgs{DurationSeconds: 300}, &session.ClientSession{Ctx: ctx, ByJwt: token}); got != nil || err == nil {
			t.Fatal("the sidecar of a removed device received an invite")
		}
		if cloudInviteKeyCount(ctx, self.networkId) != 1 {
			t.Fatal("a refused child left a key")
		}
	})
}
