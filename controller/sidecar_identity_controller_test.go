//go:build sidecar_pending

package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// §5.15's routes through the controller, on bindings sidecar signs for real.

// A network with one client, and that client's session.
func newSidecarBindTestClient(t testing.TB, ctx context.Context, label string) (*session.ClientSession, server.Id) {
	t.Helper()
	networkId := server.NewId()
	userId := server.NewId()
	model.Testing_CreateNetwork(ctx, networkId, label, userId)
	userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: userId, NetworkName: label})
	authResult, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "synthetic", DeviceSpec: "synthetic"}, userSession)
	if err != nil || authResult.Error != nil || authResult.ByClientJwt == nil {
		t.Fatalf("client: %v %+v", err, authResult)
	}
	byJwt, err := session.ParseByJwt(ctx, *authResult.ByClientJwt)
	if err != nil {
		t.Fatal(err)
	}
	return session.Testing_CreateClientSession(ctx, byJwt), userId
}

// Fresh keys for one sidecar.
type sidecarBindTestKeys struct {
	identitySeed []byte
	sidecarId    server.Id
}

func newSidecarBindTestKeys(t testing.TB) *sidecarBindTestKeys {
	t.Helper()
	identitySeed := make([]byte, bridge.SigningSeedByteCount)
	if _, err := rand.Read(identitySeed); err != nil {
		t.Fatal(err)
	}
	return &sidecarBindTestKeys{identitySeed: identitySeed, sidecarId: server.NewId()}
}

// The identity key's public key.
func (self *sidecarBindTestKeys) identityPublicKey(t testing.TB) []byte {
	t.Helper()
	identityKey, err := bridge.SigningKeyFromSeed(self.identitySeed)
	if err != nil {
		t.Fatal(err)
	}
	return identityKey.PublicKey()
}

// A binding of generation for the session's client, signed by both keys.
func (self *sidecarBindTestKeys) bind(t testing.TB, clientSession *session.ClientSession, generation int64) []byte {
	t.Helper()
	clientKeySeed := make([]byte, 32)
	if _, err := rand.Read(clientKeySeed); err != nil {
		t.Fatal(err)
	}
	return self.bindWithClientKey(t, clientSession, generation, clientKeySeed)
}

// Auth-key enrollment commits the new client's public key before its dual-signed binding arrives.
func (self *sidecarBindTestKeys) bindWithClientKey(t testing.TB, clientSession *session.ClientSession, generation int64, clientKeySeed []byte) []byte {
	t.Helper()
	signedBinding, err := sidecar.NewSidecarIdentityBinding(&sidecar.SidecarIdentityBinding{
		NetworkId:  sidecar.Id(clientSession.ByJwt.NetworkId),
		SidecarId:  sidecar.Id(self.sidecarId),
		ClientId:   sidecar.Id(*clientSession.ByJwt.ClientId),
		Generation: generation,
		IssuedAt:   time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC),
	}, self.identitySeed, clientKeySeed)
	if err != nil {
		t.Fatal(err)
	}
	return signedBinding
}

// The code a refusal carries, or "".
func sidecarRefusalCode(err error) (int, string) {
	refusal := &sidecarIdentityRefusal{}
	if !errors.As(err, &refusal) {
		return 0, ""
	}
	return refusal.status, refusal.code
}

// A real binding appends, its retry answers the same generation, and the next
// generation's client appends under the same identity.
func TestSidecarBindAppendsAndRetries(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, _ := newSidecarBindTestClient(t, ctx, "sidecar-bind")
		keys := newSidecarBindTestKeys(t)
		signedBinding := keys.bind(t, clientSession, 1)
		for range 2 {
			result, err := SidecarBind(&SidecarBindArgs{Binding: signedBinding}, clientSession)
			if err != nil || result.Generation != 1 {
				t.Fatalf("bind: %v %+v", err, result)
			}
		}
		// the same client binding other bytes is refused
		_, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession)
		if status, code := sidecarRefusalCode(err); status != 409 || code != "client_bound" {
			t.Fatalf("other bytes: %v", err)
		}
	})
}

// A client of another member does not take the next generation, with a code of
// its own, and one of the same member does.
func TestSidecarBindRefusesAnotherMember(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, _ := newSidecarBindTestClient(t, ctx, "sidecar-bind-member")
		keys := newSidecarBindTestKeys(t)
		// the row that says whose a client is, which a client with no mark gets none of
		ownedBy := func(clientSession *session.ClientSession, memberId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network_client_owner (client_id, owner_user_id, member_id) VALUES ($1, $2, $3)`,
					*clientSession.ByJwt.ClientId, clientSession.ByJwt.UserId, memberId,
				))
			})
		}
		memberId := server.NewId()
		ownedBy(clientSession, memberId)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
			t.Fatal(err)
		}
		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: clientSession.ByJwt.NetworkId, UserId: clientSession.ByJwt.UserId, NetworkName: clientSession.ByJwt.NetworkName,
		})
		nextClient := func() *session.ClientSession {
			authResult, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "synthetic", DeviceSpec: "synthetic"}, userSession)
			if err != nil || authResult.Error != nil || authResult.ByClientJwt == nil {
				t.Fatalf("client: %v %+v", err, authResult)
			}
			byJwt, err := session.ParseByJwt(ctx, *authResult.ByClientJwt)
			if err != nil {
				t.Fatal(err)
			}
			return session.Testing_CreateClientSession(ctx, byJwt)
		}
		other := nextClient()
		ownedBy(other, server.NewId())
		_, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, other, 2)}, other)
		if status, code := sidecarRefusalCode(err); status != 403 || code != "other_member" {
			t.Fatalf("another member's client: %v", err)
		}
		same := nextClient()
		ownedBy(same, memberId)
		if result, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, same, 2)}, same); err != nil || result.Generation != 2 {
			t.Fatalf("the same member's next client: %v %+v", err, result)
		}
	})
}

// The bearer must be the binding's client in its network, and a binding that
// does not verify is refused, each as binding_invalid with its coded body.
func TestBindRefusesOtherClient(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, _ := newSidecarBindTestClient(t, ctx, "sidecar-bind-own")
		otherSession, _ := newSidecarBindTestClient(t, ctx, "sidecar-bind-other")
		keys := newSidecarBindTestKeys(t)
		signedBinding := keys.bind(t, otherSession, 1)
		_, err := SidecarBind(&SidecarBindArgs{Binding: signedBinding}, clientSession)
		if status, code := sidecarRefusalCode(err); status != 400 || code != "binding_invalid" {
			t.Fatalf("another client's binding: %v", err)
		}
		tampered := append([]byte{}, keys.bind(t, clientSession, 1)...)
		tampered[len(tampered)-1] ^= 0x01
		_, err = SidecarBind(&SidecarBindArgs{Binding: tampered}, clientSession)
		if status, code := sidecarRefusalCode(err); status != 400 || code != "binding_invalid" {
			t.Fatalf("a tampered binding: %v", err)
		}
		_, err = SidecarBind(&SidecarBindArgs{Binding: nil}, clientSession)
		if status, code := sidecarRefusalCode(err); status != 400 || code != "binding_invalid" {
			t.Fatalf("no binding: %v", err)
		}
		// the refusal's body is the server's coded shape, and repeats no binding
		refusal := &sidecarIdentityRefusal{}
		errors.As(err, &refusal)
		body, _ := json.Marshal(refusal.HttpErrorResultBody())
		if !strings.Contains(string(body), `"code":"binding_invalid"`) || !strings.HasPrefix(err.Error(), "400 ") {
			t.Fatalf("body %s, error %v", body, err)
		}
		if model.GetSidecarIdentity(ctx, clientSession.ByJwt.NetworkId, keys.sidecarId, 0) != nil {
			t.Fatal("a refused bind created an identity")
		}
	})
}

// GET /sidecar/identity answers ids, keys, status and bindings, and never the
// member's user_id.
func TestIdentityNeverReturnsUserId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, userId := newSidecarBindTestClient(t, ctx, "sidecar-identity")
		keys := newSidecarBindTestKeys(t)
		signedBinding := keys.bind(t, clientSession, 1)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: signedBinding}, clientSession); err != nil {
			t.Fatal(err)
		}
		for _, lookup := range []*GetSidecarIdentityArgs{{SidecarId: &keys.sidecarId}, {ClientId: clientSession.ByJwt.ClientId}} {
			result, err := GetSidecarIdentity(lookup, clientSession)
			if err != nil || result.SidecarId != keys.sidecarId || string(result.Binding) != string(signedBinding) {
				t.Fatalf("lookup: %v %+v", err, result)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "user_id") || strings.Contains(string(encoded), userId.String()) {
				t.Fatalf("the answer names the user: %s", encoded)
			}
			// a device whose client is live has nothing more to say, and an older reader sees no new field
			if strings.Contains(string(encoded), "clients_gone") {
				t.Fatalf("a live client is gone: %s", encoded)
			}
		}
		otherSession, _ := newSidecarBindTestClient(t, ctx, "sidecar-identity-other")
		if _, err := GetSidecarIdentity(&GetSidecarIdentityArgs{SidecarId: &keys.sidecarId}, otherSession); err == nil || !strings.HasPrefix(err.Error(), "404 ") {
			t.Fatalf("another network: %v", err)
		}
	})
}

func TestOwnBoundBrowserAdmissionIdentity(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkId, ownerId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "browser-identity", ownerId)
		t.Cleanup(server.Testing_PushSidecarConfig(fmt.Sprintf("sidecar:\n  preview_networks: [%q]\n", networkId)))
		parent := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: networkId, UserId: ownerId, NetworkName: "browser-identity"})
		bind := func(keys *sidecarBindTestKeys, generation int64, ephemeral bool) (*session.ClientSession, []byte) {
			t.Helper()
			mint, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{Description: "sidecar", DeviceSpec: "synthetic",
				AdminRefused: true, StrictExp: true, DeclaresNoEgress: true, Ephemeral: ephemeral}, parent)
			if err != nil || mint == nil || mint.Error != nil || mint.ByClientJwt == nil {
				t.Fatalf("mint: %v %+v", err, mint)
			}
			jwt, err := session.ParseByJwt(ctx, *mint.ByClientJwt)
			if err != nil {
				t.Fatal(err)
			}
			device := session.Testing_CreateClientSession(ctx, jwt)
			binding := keys.bind(t, device, generation)
			if _, err := SidecarBind(&SidecarBindArgs{Binding: binding}, device); err != nil {
				t.Fatal(err)
			}
			return device, binding
		}
		signer, page, burner := newSidecarBindTestKeys(t), newSidecarBindTestKeys(t), newSidecarBindTestKeys(t)
		consumer, _ := bind(signer, 1, false)
		_, pageBinding := bind(page, 1, false)
		_, burnerBinding := bind(burner, 1, true)
		check := func(who *session.ClientSession, target *sidecarBindTestKeys, mode string, before int64, want []byte) {
			t.Helper()
			args := &GetSidecarIdentityArgs{SidecarId: &target.sidecarId, BeforeGeneration: before}
			if mode != "" {
				args.BrowserAdmission = &mode
			}
			reply, err := GetSidecarIdentity(args, who)
			if want == nil {
				if reply != nil || err == nil || !strings.HasPrefix(err.Error(), "404 ") {
					t.Fatalf("%s before %d: %+v %v", mode, before, reply, err)
				}
				return
			}
			if err != nil || reply == nil || reply.BrowserAdmission != mode || !bytes.Equal(reply.Binding, want) {
				t.Fatalf("%s binding: %+v %v", mode, reply, err)
			}
			encoded, err := json.Marshal(reply)
			if err != nil || strings.Contains(string(encoded), ownerId.String()) || (mode == "") != !strings.Contains(string(encoded), "browser_admission") {
				t.Fatalf("identity response fields: %v %s", err, encoded)
			}
		}
		check(consumer, page, "page", 0, pageBinding)
		check(consumer, burner, "burner", 0, burnerBinding)
		check(consumer, page, "burner", 0, nil)
		check(consumer, burner, "page", 0, nil)
		check(consumer, page, "page", 1, nil)
		check(consumer, page, "unknown", 0, nil)
		check(parent, page, "page", 0, nil)
		other, _ := newSidecarBindTestClient(t, ctx, "browser-other-member")
		check(other, page, "page", 0, nil)
		check(consumer, page, "", 0, pageBinding)
		current, _ := bind(signer, 2, false)
		check(consumer, page, "page", 0, nil)
		check(current, page, "page", 0, pageBinding)
	})
}

func TestTeamEnrollmentCarriesItsCurrentMembershipIntoBrowserApproval(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newEnrollFixture(t, true)
		creatorId := server.NewId()
		// a Team's grant is Pro's data, which the tests' environment has none of
		defer model.Testing_SetSkuPrices(5, 10*model.Tib, nil)()
		model.Testing_CreateNetwork(f.ctx, server.NewId(), "browser-team-member", creatorId)
		var member *model.NetworkMember
		server.Tx(f.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(f.ctx, `INSERT INTO network_team(network_id) VALUES($1)`, f.networkId))
			var err error
			member, err = model.AddNetworkMemberInTx(f.ctx, tx, &model.AddNetworkMemberArgs{NetworkId: f.networkId, UserId: creatorId, Role: model.NetworkMemberRoleAdmin})
			server.Raise(err)
			// a team takes its first device once it is paid
			now := server.NowUtc()
			_, err = model.AddTeamGrantInTx(f.ctx, tx, f.networkId, now.Add(-time.Hour), now.Add(30*24*time.Hour), 0)
			server.Raise(err)
		})
		signIn := model.ResolveNetworkSignIn(f.ctx, creatorId, f.networkId, server.NowUtc())
		if signIn == nil || signIn.MemberId == nil || *signIn.MemberId != member.MemberId {
			t.Fatal("team member missing")
		}
		f.root = session.Testing_CreateClientSession(f.ctx, model.NewNetworkSignInByJwt(signIn, false))
		bearer, _ := f.authKey(t, &model.CreateAuthKeyArgs{})
		clientPub, clientKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		enrolled, err := f.enroll(&model.NetworkEnrollArgs{AuthKey: bearer, DeviceSpec: "native member device", ClientPublicKey: clientPub, DeclaresNoEgress: true})
		if err != nil || enrolled == nil {
			t.Fatalf("enroll: %v", err)
		}
		jwt, err := session.ParseByJwt(f.ctx, enrolled.ByClientJwt)
		if err != nil || jwt.MemberId == nil || *jwt.MemberId != member.MemberId {
			t.Fatalf("team device membership: %v", err)
		}
		row := readEnrollOwnerRow(t, f.ctx, enrolled.ClientId)
		if row == nil || row.memberId == nil || *row.memberId != member.MemberId || row.ownerUserId == nil || *row.ownerUserId != creatorId {
			t.Fatalf("team enrollment owner: %+v", row)
		}
		signer := session.Testing_CreateClientSession(f.ctx, jwt)
		keys := newSidecarBindTestKeys(t)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bindWithClientKey(t, signer, 1, clientKey.Seed())}, signer); err != nil {
			t.Fatal(err)
		}
		mint, err := model.AuthNetworkClient(&model.AuthNetworkClientArgs{DeviceSpec: "browser", Description: "browser", AdminRefused: true, StrictExp: true, DeclaresNoEgress: true}, f.root)
		if err != nil || mint == nil || mint.ByClientJwt == nil {
			t.Fatalf("page mint: %v %+v", err, mint)
		}
		jwt, err = session.ParseByJwt(f.ctx, *mint.ByClientJwt)
		if err != nil {
			t.Fatal(err)
		}
		page := session.Testing_CreateClientSession(f.ctx, jwt)
		candidate := newSidecarBindTestKeys(t)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: candidate.bind(t, page, 1)}, page); err != nil {
			t.Fatal(err)
		}
		mode := "page"
		lookup := &GetSidecarIdentityArgs{SidecarId: &candidate.sidecarId, BrowserAdmission: &mode}
		if reply, err := GetSidecarIdentity(lookup, signer); err != nil || reply == nil || reply.BrowserAdmission != "page" {
			t.Fatalf("eligible team page: %v %+v", err, reply)
		}
		// A returning user has a new member_id. The old signer and old page still name the prior membership.
		server.Tx(f.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(f.ctx, `DELETE FROM network_member WHERE member_id=$1`, member.MemberId))
			_, err := model.AddNetworkMemberInTx(f.ctx, tx, &model.AddNetworkMemberArgs{NetworkId: f.networkId, UserId: creatorId, Role: model.NetworkMemberRoleAdmin})
			server.Raise(err)
		})
		if reply, err := GetSidecarIdentity(lookup, signer); reply != nil || err == nil || !strings.HasPrefix(err.Error(), "404 ") {
			t.Fatalf("old team membership: %v %+v", err, reply)
		}
	})
}

// A strict_exp client api holds no binding for refreshes to restore_required,
// which is no refusal, and refreshes as usual once it has bound (§5.6, §19.10).
func TestRefreshAnswersRestoreRequired(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientSession, _ := newSidecarBindTestClient(t, ctx, "sidecar-restore")
		strictByJwt := clientSession.ByJwt.Renew()
		strictByJwt.SetStrictExp(true)
		strictExpSession := session.Testing_CreateClientSession(ctx, strictByJwt)

		result, err := RefreshToken(strictExpSession)
		if err != nil || result.Error == nil || result.Error.Code != RefreshTokenCodeRestoreRequired || result.ByJwt != "" {
			t.Fatalf("no binding: %v %+v", err, result)
		}
		// a client without the mark refreshes as ever
		result, err = RefreshToken(clientSession)
		if err != nil || result.Error != nil || result.ByJwt == "" {
			t.Fatalf("an unmarked client: %v %+v", err, result)
		}

		keys := newSidecarBindTestKeys(t)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
			t.Fatal(err)
		}
		result, err = RefreshToken(strictExpSession)
		if err != nil || (result.Error != nil && result.Error.Code == RefreshTokenCodeRestoreRequired) {
			t.Fatalf("a bound client: %v %+v", err, result)
		}
	})
}

// Across an active §8.11 share (CORE-M6-04) the lookups answer the other
// network's identity as they answer the caller's own, ids, keys, status and
// bindings, and still never a user_id; once the share's row goes they answer
// 404 again.
func TestIdentityAcrossShareNeverReturnsUserId(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		restore := model.Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			return true, nil
		})
		defer restore()
		hostSession, hostUserId := newSidecarBindTestClient(t, ctx, "sidecar-identity-host")
		keys := newSidecarBindTestKeys(t)
		signedBinding := keys.bind(t, hostSession, 1)
		if _, err := SidecarBind(&SidecarBindArgs{Binding: signedBinding}, hostSession); err != nil {
			t.Fatal(err)
		}
		routerSession, _ := newSidecarBindTestClient(t, ctx, "sidecar-identity-router")
		lookups := []*GetSidecarIdentityArgs{{SidecarId: &keys.sidecarId}, {ClientId: hostSession.ByJwt.ClientId}}
		for _, lookup := range lookups {
			if _, err := GetSidecarIdentity(lookup, routerSession); err == nil || !strings.HasPrefix(err.Error(), "404 ") {
				t.Fatalf("no share: %v", err)
			}
		}

		// the host's network shares, and the router's accepts
		shareId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			if err := model.CreateNetworkBridgeShareInTx(ctx, tx, shareId, hostSession.ByJwt.NetworkId, []byte("targets sealed under K"), 1); err != nil {
				t.Fatalf("create: %v", err)
			}
		})
		server.Tx(ctx, func(tx server.PgTx) {
			if err := model.AcceptNetworkBridgeShareInTx(ctx, tx, shareId, routerSession.ByJwt.NetworkId, []byte("aliases sealed under K"), 1, model.NetworkBridgeShareAcceptStatusActive); err != nil {
				t.Fatalf("accept: %v", err)
			}
		})
		for _, lookup := range lookups {
			result, err := GetSidecarIdentity(lookup, routerSession)
			if err != nil || result.SidecarId != keys.sidecarId || string(result.Binding) != string(signedBinding) {
				t.Fatalf("across the share: %v %+v", err, result)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "user_id") || strings.Contains(string(encoded), hostUserId.String()) {
				t.Fatalf("the answer names the user: %s", encoded)
			}
		}

		if !model.RemoveNetworkBridgeShare(ctx, shareId) {
			t.Fatal("the share's row did not go")
		}
		for _, lookup := range lookups {
			if _, err := GetSidecarIdentity(lookup, routerSession); err == nil || !strings.HasPrefix(err.Error(), "404 ") {
				t.Fatalf("a revoked share: %v", err)
			}
		}
	})
}

// The device_name field of a sidecar's lookup by reader, "" for one that is left out.
func identityDeviceName(t testing.TB, sidecarId server.Id, reader *session.ClientSession) string {
	t.Helper()
	result, err := GetSidecarIdentity(&GetSidecarIdentityArgs{SidecarId: &sidecarId}, reader)
	if err != nil || result.SidecarId != sidecarId || len(result.Binding) == 0 {
		t.Fatalf("lookup: %v %+v", err, result)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	field, present := fields["device_name"]
	if !present {
		return ""
	}
	name := ""
	if err := json.Unmarshal(field, &name); err != nil || name == "" {
		t.Fatalf("the field without a name: %s", encoded)
	}
	return name
}

// A device's name goes to its own network alone, by sidecar_id, and only while the device is one of the network's: a
// network that a share binds reads the identity without the field, also where its own device has the same name.
func TestIdentityNamesADeviceToItsOwnNetworkAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetNetworkBridgeShareOutboundCheck(func(ctx context.Context, networkId server.Id) (bool, error) {
			return true, nil
		})()
		// both networks' devices are called synthetic
		sessions, keys := []*session.ClientSession{}, []*sidecarBindTestKeys{}
		for _, label := range []string{"sidecar-name-host", "sidecar-name-router"} {
			clientSession, _ := newSidecarBindTestClient(t, ctx, label)
			deviceKeys := newSidecarBindTestKeys(t)
			if _, err := SidecarBind(&SidecarBindArgs{Binding: deviceKeys.bind(t, clientSession, 1)}, clientSession); err != nil {
				t.Fatal(err)
			}
			sessions, keys = append(sessions, clientSession), append(keys, deviceKeys)
			if name := identityDeviceName(t, deviceKeys.sidecarId, clientSession); name != "synthetic" {
				t.Fatalf("%s: its own device is called %q", label, name)
			}
		}
		host, router := sessions[0], sessions[1]
		if _, err := GetSidecarIdentity(&GetSidecarIdentityArgs{SidecarId: &keys[0].sidecarId}, router); err == nil || !strings.HasPrefix(err.Error(), "404 ") {
			t.Fatalf("another network: %v", err)
		}

		shareId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			if err := model.CreateNetworkBridgeShareInTx(ctx, tx, shareId, host.ByJwt.NetworkId, []byte("targets sealed under K"), 1); err != nil {
				t.Fatalf("create: %v", err)
			}
		})
		server.Tx(ctx, func(tx server.PgTx) {
			if err := model.AcceptNetworkBridgeShareInTx(ctx, tx, shareId, router.ByJwt.NetworkId, []byte("aliases sealed under K"), 1, model.NetworkBridgeShareAcceptStatusActive); err != nil {
				t.Fatalf("accept: %v", err)
			}
		})
		if name := identityDeviceName(t, keys[0].sidecarId, router); name != "" {
			t.Fatalf("a network it shares with reads the name %q", name)
		}
		if name := identityDeviceName(t, keys[1].sidecarId, host); name != "" {
			t.Fatalf("the sharing network reads the other's name %q", name)
		}
		// a lookup by the client has no name for anybody
		if result, err := GetSidecarIdentity(&GetSidecarIdentityArgs{ClientId: host.ByJwt.ClientId}, host); err != nil || result.DeviceName != nil {
			t.Fatalf("by client: %v %+v", err, result)
		}

		// a new name is the one that is answered, and a revoked or removed device has none
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE device SET device_name = 'renamed'
				WHERE device_id = (SELECT device_id FROM network_client WHERE client_id = $1)
			`, host.ByJwt.ClientId))
		})
		if name := identityDeviceName(t, keys[0].sidecarId, host); name != "renamed" {
			t.Fatalf("renamed: %q", name)
		}
		setStatus := func(status string) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE sidecar_identity SET status = $2 WHERE sidecar_id = $1`, keys[0].sidecarId, status))
			})
		}
		setStatus(model.SidecarIdentityStatusRevoked)
		if name := identityDeviceName(t, keys[0].sidecarId, host); name != "" {
			t.Fatalf("a revoked device: %q", name)
		}
		setStatus(model.SidecarIdentityStatusActive)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET active = false WHERE client_id = $1`, host.ByJwt.ClientId))
		})
		if name := identityDeviceName(t, keys[0].sidecarId, host); name != "" {
			t.Fatalf("a removed device: %q", name)
		}
	})
}

// A removed member reads nothing with the device they had, and that device has no name for the Team any more.
func TestIdentityNameEndsWithTheMembership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newMemberRemoveFixture(t, "identity-name")
		self.pay(t)
		device := func(role model.NetworkMemberRole) (*session.ByJwt, *sidecarBindTestKeys) {
			member := self.members[role]
			clientId := self.addClient(t, member, false)
			var deviceId server.Id
			server.Db(self.ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(self.ctx, `SELECT device_id FROM network_client WHERE client_id = $1`, clientId).Scan(&deviceId))
			})
			byJwt := session.NewByJwt(self.teamNetworkId, member.UserId, "identity-name", false, false).Client(deviceId, clientId)
			byJwt.MemberId = &member.MemberId
			clientSession := session.Testing_CreateClientSession(self.ctx, byJwt)
			keys := newSidecarBindTestKeys(t)
			if _, err := SidecarBind(&SidecarBindArgs{Binding: keys.bind(t, clientSession, 1)}, clientSession); err != nil {
				t.Fatal(err)
			}
			return byJwt, keys
		}
		_, ownerKeys := device(model.NetworkMemberRoleOwner)
		// signing in asks for the person's own row, which the fixture's members don't have
		server.Tx(self.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				self.ctx,
				`INSERT INTO network_user (user_id, user_name, auth_type) VALUES ($1, 'member', $2)`,
				self.members[model.NetworkMemberRoleMember].UserId, string(model.AuthTypePassword),
			))
		})
		memberJwt, memberKeys := device(model.NetworkMemberRoleMember)
		// the member's reads, each signed in as a request to the api is
		signedIn := func() (*session.ClientSession, error) {
			request := httptest.NewRequest("GET", "/sidecar/identity/"+ownerKeys.sidecarId.String(), nil)
			request.RemoteAddr = "127.0.0.1:54321"
			request.Header.Set("Authorization", "Bearer "+memberJwt.Testing_Sign())
			clientSession, err := session.NewClientSessionFromRequest(request)
			if err != nil {
				return nil, err
			}
			return clientSession, clientSession.Auth(request)
		}
		member, err := signedIn()
		if err != nil {
			t.Fatalf("a member's device: %v", err)
		}
		owner := self.sessions[model.NetworkMemberRoleOwner]
		for _, sidecarId := range []server.Id{ownerKeys.sidecarId, memberKeys.sidecarId} {
			if byMember, byOwner := identityDeviceName(t, sidecarId, member), identityDeviceName(t, sidecarId, owner); byMember != "remove-device" || byOwner != "remove-device" {
				t.Fatalf("within the Team: %q, %q", byMember, byOwner)
			}
		}
		if result, err := self.removals.remove(&RemoveNetworkMemberArgs{MemberId: self.members[model.NetworkMemberRoleMember].MemberId}, owner); err != nil || result.Error != nil {
			t.Fatalf("the removal: %v %+v", err, result)
		}
		if _, err := signedIn(); err == nil {
			t.Fatal("a removed member's device still signs in")
		}
		if name := identityDeviceName(t, memberKeys.sidecarId, owner); name != "" {
			t.Fatalf("a removed member's device: %q", name)
		}
	})
}
