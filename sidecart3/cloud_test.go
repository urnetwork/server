//go:build sidecar_localstack && sidecar_pending

// cloud.go's admin command runner, on a T3 Net: the cloud wizard's create from ur daemon's cloud.create on the person's
// device mints the VM's invite on POST /network/auth-keys as the owner's admin command (QD-1539), and the VM enrolls
// with it through server's api and comes Online on server's exchange. These need the log's tables and the stack:
// -tags 'sidecar_testhooks sidecar_pending sidecar_localstack'.

package sidecart3

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// One admin_token_use row: the member, the command's digest, and the auth key the stored answer names.
type cloudTestAdminUse struct {
	memberId  server.Id
	cmd       string
	authKeyId *server.Id
}

// Every admin_token_use row of memberId, oldest first.
func cloudTestAdminUses(t testing.TB, memberId server.Id) []*cloudTestAdminUse {
	ctx := t.Context()
	uses := []*cloudTestAdminUse{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT member_id, cmd, result FROM admin_token_use WHERE member_id = $1 ORDER BY use_time`, memberId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				use := &cloudTestAdminUse{}
				var answer []byte
				server.Raise(result.Scan(&use.memberId, &use.cmd, &answer))
				stored := &model.CreateAuthKeyResult{}
				if json.Unmarshal(answer, stored) == nil {
					use.authKeyId = stored.AuthKeyId
				}
				clear(answer)
				uses = append(uses, use)
			}
		})
	})
	return uses
}

// The stored key authKeyId: its network, creator, uses, lifetime, tags and pre-approval.
type cloudTestAuthKey struct {
	networkId     server.Id
	creatorUserId server.Id
	maxUses       int
	useCount      int
	lifetime      time.Duration
	tagCount      int
	preApproved   bool
}

func cloudTestAuthKeyOf(t testing.TB, authKeyId server.Id) *cloudTestAuthKey {
	ctx := t.Context()
	var key *cloudTestAuthKey
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, creator_user_id, max_uses, use_count, create_time, expire_time, cardinality(tag_ids), pre_approved
				FROM network_auth_key
				WHERE auth_key_id = $1
			`,
			authKeyId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				key = &cloudTestAuthKey{}
				var createTime, expireTime time.Time
				server.Raise(result.Scan(&key.networkId, &key.creatorUserId, &key.maxUses, &key.useCount, &createTime, &expireTime, &key.tagCount, &key.preApproved))
				key.lifetime = expireTime.Sub(createTime)
			}
		})
	})
	return key
}

// The person's create of a GCP indexer from their device's daemon: the invite is minted once, as the owner's admin
// command under the auth_keys scope, for one use over the wizard's InviteLifetime, never pre-approved and untagged;
// server spent the admin token's use in the key's own transaction and holds the command's digest; the VM's Sidecar
// enrolled with the key, which server counts used, its client server's in the device's network and bound to the
// sidecar the stack's record names; a second enrollment with the same invite is refused by server. The runner itself
// refuses a command whose route takes no admin token.
func TestCloudInviteMintedAsTheAdminCommandOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		ctx := t.Context()
		net := NewNet(t, nil)
		defer net.Close()
		world := sidecartest.NewCloudWorld(tb, net, nil)
		defer world.Close()
		tierWorld := SidecarTierWorld(net)
		if tierWorld == nil {
			t.Fatal("the cloud world's device is on no sidecar tier")
		}
		networkId := world.Admission().NetworkId()
		networks := tierWorld.Networks()
		if len(networks) != 1 || networks[0].NetworkId != server.Id(networkId) {
			t.Fatalf("the tier holds networks %+v", networks)
		}
		owner := networks[0]
		if uses := cloudTestAdminUses(tb, server.Id(owner.MemberId())); len(uses) != 0 {
			t.Fatalf("%d admin commands ran before the create", len(uses))
		}

		if err := world.SignIn(sidecar.CloudGcp, sidecar.Id{}); err != nil {
			t.Fatal(err)
		}
		plan := sidecar.CloudPlanArgs{Cloud: sidecar.CloudGcp, Kind: sidecar.CloudKindIndexer, Shape: "cpu-2", Region: "us-central1"}
		created := &sidecar.CloudCreateResult{}
		if err := world.Call(sidecar.DaemonMethodCloudCreate, &sidecar.DaemonCloudCreateParams{CloudCreateParams: sidecar.CloudCreateParams{Plan: plan}}, created); err != nil {
			t.Fatalf("cloud.create: %v", err)
		}
		record := created.Record
		if created.Pending != "admission" || record == nil || record.SidecarId == nil || record.InviteCount != 1 {
			t.Fatalf("the create: %+v %+v", created, record)
		}

		// the invite's mint: one admin command, its digest the wizard's command's, its key the invite's
		uses := cloudTestAdminUses(tb, server.Id(owner.MemberId()))
		if len(uses) != 1 || uses[0].authKeyId == nil {
			t.Fatalf("server spent %d admin tokens for the create: %+v", len(uses), uses)
		}
		lifetime := world.CloudSettings().InviteLifetime
		body, err := json.Marshal(struct {
			DurationSeconds int64 `json:"duration_seconds"`
			MaxUses         int   `json:"max_uses"`
		}{DurationSeconds: int64(lifetime / time.Second), MaxUses: 1})
		if err != nil {
			t.Fatal(err)
		}
		digest, err := sidecar.AdminCommandDigest(http.MethodPost, "/network/auth-keys", body)
		if err != nil {
			t.Fatal(err)
		}
		if uses[0].cmd != digest {
			t.Errorf("server holds the command %s, not the invite's mint %s", uses[0].cmd, digest)
		}
		key := cloudTestAuthKeyOf(tb, *uses[0].authKeyId)
		if key == nil {
			t.Fatal("server holds no key for the admin command's answer")
		}
		if key.networkId != server.Id(networkId) || key.creatorUserId != owner.OwnerUserId || key.maxUses != 1 ||
			key.lifetime != lifetime || key.tagCount != 0 || key.preApproved {
			t.Errorf("the invite's key: %+v", key)
		}
		if key.useCount != 1 {
			t.Errorf("the VM's enrollment spent the invite %d times", key.useCount)
		}
		if invites := world.Invites(); len(invites) != 1 || invites[0].ExpiresAt.Sub(invites[0].IssuedAt) != lifetime {
			t.Errorf("the world kept the invites %+v", invites)
		}

		// the VM: server's client in the device's network, bound to the record's sidecar
		vm := world.Vm(record.StackId)
		if vm == nil {
			t.Fatal("the stack's VM did not boot")
		}
		if vm.Api != nil || vm.Client() != nil {
			t.Error("the VM's Sidecar reached the FakeApi or the exchange's fake platform")
		}
		identity := vm.Sidecar().Identity()
		if identity == nil || identity.SidecarId != *record.SidecarId {
			t.Fatalf("the VM's identity %+v is not the record's %s", identity, record.SidecarId)
		}
		client := model.GetNetworkClient(ctx, server.Id(identity.ClientId))
		if client == nil || client.NetworkId != server.Id(networkId) {
			t.Fatalf("the VM's client is not server's in the device's network: %+v", client)
		}
		binding := model.GetSidecarIdentityByClient(ctx, server.Id(networkId), server.Id(identity.ClientId))
		if binding == nil || binding.SidecarId != server.Id(identity.SidecarId) {
			t.Fatalf("server binds %+v to the VM's client", binding)
		}
		invite, ok := world.Cloud(sidecar.CloudGcp).Invite(record.StackId)
		if !ok {
			t.Fatal("the stack's metadata holds no invite")
		}
		if _, err := world.Enroll(sidecar.CloudGcp, record.StackId, invite); err == nil {
			t.Error("server enrolled a second sidecar with the VM's invite")
		}

		// the runner refuses a route that takes no admin token, sending nothing
		runner, err := net.AdminCommands(ctx, networkId)
		if err != nil || runner == nil {
			t.Fatalf("the tier's runner: %v, %v", runner, err)
		}
		if _, err := runner.RunAdminCommand(ctx, &sidecar.AdminCommand{Method: http.MethodPost, Path: "/network/rename-everything", Body: []byte(`{}`)}); err == nil {
			t.Error("the runner ran a command on a route that takes no admin token")
		}
		if uses := cloudTestAdminUses(tb, server.Id(owner.MemberId())); len(uses) != 1 {
			t.Errorf("server spent %d admin tokens after the refused command", len(uses))
		}
		if net.UsesPlatformFakes() {
			t.Error("the cloud world ran on the fake issuer")
		}
		if unapplied := net.Unapplied(); len(unapplied) != 0 {
			t.Errorf("the tier left unapplied %v", unapplied)
		}
	})
}

// The invite's mint survives an answer lost after api acted, as a dying api host loses one: the runner sends the same
// admin token again with a fresh proof, server answers the retry with the first use's stored key and runs nothing
// again, so one key is made, the VM enrolls with it, and the create waits for the person's admission as before.
func TestCloudInviteMintSurvivesALostAnswerOnT3(t *testing.T) {
	testEnvWithSchema().Run(t, func(tb testing.TB) {
		net := NewNet(t, nil)
		defer net.Close()
		world := sidecartest.NewCloudWorld(tb, net, nil)
		defer world.Close()
		tierWorld := SidecarTierWorld(net)
		if tierWorld == nil {
			t.Fatal("the cloud world's device is on no sidecar tier")
		}
		owner := tierWorld.Networks()[0]
		stateLock := sync.Mutex{}
		sent := 0
		tierWorld.Api().SetApiHook(func(request *http.Request, serve func() (*http.Response, error)) (*http.Response, error) {
			if request.URL.Path != "/network/auth-keys" || !strings.HasPrefix(request.Header.Get("Authorization"), "DPoP ") {
				return serve()
			}
			stateLock.Lock()
			sent += 1
			first := sent == 1
			stateLock.Unlock()
			response, err := serve()
			if !first || err != nil {
				return response, err
			}
			response.Body.Close()
			return nil, errors.New("the api host died after it acted")
		})
		defer tierWorld.Api().SetApiHook(nil)

		if err := world.SignIn(sidecar.CloudGcp, sidecar.Id{}); err != nil {
			t.Fatal(err)
		}
		plan := sidecar.CloudPlanArgs{Cloud: sidecar.CloudGcp, Kind: sidecar.CloudKindIndexer, Shape: "cpu-2", Region: "us-central1"}
		created := &sidecar.CloudCreateResult{}
		if err := world.Call(sidecar.DaemonMethodCloudCreate, &sidecar.DaemonCloudCreateParams{CloudCreateParams: sidecar.CloudCreateParams{Plan: plan}}, created); err != nil {
			t.Fatalf("cloud.create: %v", err)
		}
		if record := created.Record; created.Pending != "admission" || record == nil || record.SidecarId == nil || record.InviteCount != 1 {
			t.Fatalf("the create: %+v %+v", created, record)
		}
		stateLock.Lock()
		if sent != 2 {
			t.Errorf("the runner sent the invite's mint %d times, not once and once again", sent)
		}
		stateLock.Unlock()
		uses := cloudTestAdminUses(tb, server.Id(owner.MemberId()))
		if len(uses) != 1 || uses[0].authKeyId == nil {
			t.Fatalf("server spent %d admin tokens: %+v", len(uses), uses)
		}
		key := cloudTestAuthKeyOf(tb, *uses[0].authKeyId)
		if key == nil || key.useCount != 1 {
			t.Fatalf("the one key the mint made: %+v", key)
		}
		adminKeys := 0
		ctx := t.Context()
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT create_time, expire_time FROM network_auth_key WHERE network_id = $1`, owner.NetworkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var createTime, expireTime time.Time
					server.Raise(result.Scan(&createTime, &expireTime))
					if expireTime.Sub(createTime) == world.CloudSettings().InviteLifetime {
						adminKeys += 1
					}
				}
			})
		})
		if adminKeys != 1 {
			t.Errorf("server made %d invite keys for one create", adminKeys)
		}
	})
}

// A runner on a closed tier runs nothing.
func TestCloudAdminCommandsRefuseOnAClosedTier(t *testing.T) {
	tier := &sidecarTier{closed: true}
	runner := &tierAdminCommands{tier: tier}
	if _, err := runner.RunAdminCommand(t.Context(), &sidecar.AdminCommand{Method: http.MethodPost, Path: "/network/auth-keys", Body: []byte(`{}`)}); err == nil {
		t.Fatal("a closed tier's runner ran a command")
	}
	if _, err := (&tierAdminCommands{tier: &sidecarTier{}}).RunAdminCommand(t.Context(), nil); err == nil {
		t.Fatal("the runner answered no command")
	}
}
