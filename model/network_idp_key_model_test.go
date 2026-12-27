//go:build sidecar_pending

package model

// A team's own keys at its IdP (network_idp_key_model.go), on Postgres with MG6.
// The assertion they sign, against a stand-in IdP, is in
// controller/network_idp_key_controller_test.go.

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Makes the team's first key, or its next one, as its Owner.
func testMakeIdpKey(t testing.TB, ownerSession *session.ClientSession, next ...bool) *NetworkTeamIdpState {
	t.Helper()
	made, err := MakeNetworkIdpKey(&NetworkIdpKeyArgs{Next: 0 < len(next) && next[0]}, ownerSession)
	requireIdpChange(t, "a key", made, err, "")
	return made.Idp
}

// The states of the keys the page shows, in its order.
func testIdpKeyStates(idp *NetworkTeamIdpState) string {
	states := []string{}
	for _, key := range idp.Keys {
		states = append(states, key.State)
	}
	return strings.Join(states, " ")
}

// The kids that the team publishes at a time.
func testPublishedKids(t testing.TB, ctx context.Context, networkId server.Id, at time.Time) (kids []string) {
	t.Helper()
	keySet, err := GetNetworkIdpPublicKeySet(ctx, networkId, at)
	if err != nil {
		t.Fatal(err)
	}
	if keySet != nil {
		for _, key := range keySet.Keys {
			kids = append(kids, key.KeyID)
		}
	}
	return
}

// The kid of what the team signs with now.
func testSigningKid(t testing.TB, ctx context.Context, networkId server.Id) string {
	t.Helper()
	key, err := GetNetworkIdpSigningKey(ctx, networkId)
	if err != nil {
		t.Fatal(err)
	}
	return key.kid
}

// A team's private key is stored sealed and opens for its own row alone. What
// the team answers, publishes and prints holds the public half and no more.
func TestATeamsKeyIsSealedToItsRow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestIdpTeam(t, ctx)
		sealKey := bytes.Repeat([]byte{7}, 32)
		defer Testing_SetNetworkIdpSecretKey(sealKey)()
		defer Testing_SetNetworkIdpKeyOrigin("https://api.example")()

		idp := testMakeIdpKey(t, ownerSession)
		connect.AssertEqual(t, testIdpKeyStates(idp), "used")
		connect.AssertEqual(t, idp.KeyUrl, "https://api.example/auth/sso/keys/"+networkId.String())
		stored := getNetworkIdpKeys(ctx, networkId, server.NowUtc())[0]
		opened, err := stored.open()
		if err != nil {
			t.Fatal(err)
		}
		if bits := opened.privateKey.N.BitLen(); bits != 2048 {
			t.Fatalf("a key of %d bits", bits)
		}

		// moved to another row, to another team, put with another public half, or
		// under another vault key it does not open
		another := getNetworkIdpKeys(ctx, func() server.Id {
			otherNetworkId, otherOwner := newTestIdpTeam(t, ctx)
			testMakeIdpKey(t, otherOwner)
			return otherNetworkId
		}(), server.NowUtc())[0]
		for what, change := range map[string]func(key *networkIdpKey){
			"another row":         func(key *networkIdpKey) { key.keyId = server.NewId() },
			"another team":        func(key *networkIdpKey) { key.networkId = server.NewId() },
			"another team's row":  func(key *networkIdpKey) { key.privateKeyCiphertext = another.privateKeyCiphertext },
			"another public half": func(key *networkIdpKey) { key.publicKey = another.publicKey },
			"a cut one": func(key *networkIdpKey) {
				key.privateKeyCiphertext = key.privateKeyCiphertext[:8]
			},
		} {
			moved := *stored
			change(&moved)
			if _, err := moved.open(); err == nil {
				t.Errorf("%s: a sealed key opened", what)
			}
		}
		restore := Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{8}, 32))
		if _, err := stored.open(); err == nil {
			t.Error("a sealed key opened under another vault key")
		}
		restore()

		// nothing that leaves holds the private half
		privateKeyDer, err := x509.MarshalPKCS8PrivateKey(opened.privateKey)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(stored.privateKeyCiphertext, privateKeyDer[len(privateKeyDer)-64:]) {
			t.Fatal("the private key is stored in the clear")
		}
		keySet, err := GetNetworkIdpPublicKeySet(ctx, networkId, server.NowUtc())
		if err != nil || len(keySet.Keys) != 1 {
			t.Fatalf("the public keys: %v %+v", err, keySet)
		}
		published, err := json.Marshal(keySet)
		if err != nil {
			t.Fatal(err)
		}
		members := struct {
			Keys []map[string]any `json:"keys"`
		}{}
		if err := json.Unmarshal(published, &members); err != nil {
			t.Fatal(err)
		}
		for name := range members.Keys[0] {
			switch name {
			case "kty", "kid", "alg", "use", "n", "e":
			default:
				t.Errorf("a public key carries %q", name)
			}
		}
		connect.AssertEqual(t, members.Keys[0]["alg"], "RS256")
		connect.AssertEqual(t, keySet.Keys[0].KeyID, opened.kid)
		if printed := fmt.Sprintf("%v %+v %#v %s", opened, opened, opened, opened); strings.Contains(printed, opened.privateKey.D.String()) || strings.Contains(printed, "privateKey") {
			t.Fatal("an open key prints itself")
		}
		block, rest := pem.Decode([]byte(idp.Keys[0].PublicKeyPem))
		if block == nil || block.Type != "PUBLIC KEY" || len(rest) != 0 {
			t.Fatalf("the public key as text: %q", idp.Keys[0].PublicKeyPem)
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil || !opened.privateKey.PublicKey.Equal(parsed) {
			t.Fatalf("the public key as text is another: %v", err)
		}

		// and what it signs verifies under the published one, by its kid
		signed, err := opened.SignJwt(gojwt.MapClaims{"sub": "synthetic-client"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := gojwt.Parse(signed, func(token *gojwt.Token) (any, error) {
			return keySet.Key(token.Header["kid"].(string))[0].Key.(*rsa.PublicKey), nil
		}, gojwt.WithValidMethods([]string{string(jose.RS256)})); err != nil {
			t.Fatal(err)
		}
	})
}

// The next key waits beside the used one, takes over once, and leaves the one
// before published for a day. No step leaves the team without a key it signs
// with, and none signs with a key that isn't published.
func TestATeamsKeysRotateInTwoSteps(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		networkId, ownerSession := newTestIdpTeam(t, ctx)
		defer Testing_SetNetworkIdpSecretKey(bytes.Repeat([]byte{7}, 32))()
		makeKey := func(next bool, refusal string) *NetworkTeamIdpState {
			t.Helper()
			made, err := MakeNetworkIdpKey(&NetworkIdpKeyArgs{Next: next}, ownerSession)
			requireIdpChange(t, "a key", made, err, refusal)
			return made.Idp
		}
		use := func(keyId server.Id, refusal string) *NetworkTeamIdpState {
			t.Helper()
			used, err := UseNetworkIdpKey(&NetworkIdpKeyUseArgs{KeyId: keyId}, ownerSession)
			requireIdpChange(t, "the next key", used, err, refusal)
			return used.Idp
		}

		if kids := testPublishedKids(t, ctx, networkId, server.NowUtc()); len(kids) != 0 {
			t.Fatalf("a team that made no key publishes %v", kids)
		}
		if _, err := GetNetworkIdpSigningKey(ctx, networkId); err == nil {
			t.Fatal("a team that made no key signs")
		}
		makeKey(true, networkIdpKeyNoneMessage)
		first := makeKey(false, "")
		connect.AssertEqual(t, testIdpKeyStates(first), "used")
		firstKid := testSigningKid(t, ctx, networkId)
		// the first is made once, however often it is asked for
		connect.AssertEqual(t, makeKey(false, "").Keys[0].KeyId, first.Keys[0].KeyId)

		waits := makeKey(true, "")
		connect.AssertEqual(t, testIdpKeyStates(waits), "used next")
		connect.AssertEqual(t, testSigningKid(t, ctx, networkId), firstKid)
		nextKeyId := waits.Keys[1].KeyId
		kids := testPublishedKids(t, ctx, networkId, server.NowUtc())
		if len(kids) != 2 || kids[0] != firstKid || kids[1] == firstKid {
			t.Fatalf("beside the used key the team publishes %v", kids)
		}
		nextKid := kids[1]
		makeKey(true, networkIdpKeyWaitsMessage)

		// neither a key that is no one's nor the past one takes over
		use(server.NewId(), networkIdpKeyGoneMessage)
		rotated := use(nextKeyId, "")
		connect.AssertEqual(t, testIdpKeyStates(rotated), "used past")
		connect.AssertEqual(t, rotated.Keys[0].KeyId, nextKeyId)
		connect.AssertEqual(t, testSigningKid(t, ctx, networkId), nextKid)
		// asked again, as after an answer that was lost, nothing changes
		again := use(nextKeyId, "")
		connect.AssertEqual(t, again.Keys[1].EndTime.Equal(*rotated.Keys[1].EndTime), true)
		use(first.Keys[0].KeyId, networkIdpKeyGoneMessage)

		// the one before stays for a day: reads leave it out from its end on, and
		// the sweep deletes it then and not before
		endTime := *rotated.Keys[1].EndTime
		if left := endTime.Sub(server.NowUtc()); left <= 23*time.Hour || 24*time.Hour < left {
			t.Fatalf("the key before stays for %s", left)
		}
		connect.AssertEqual(t, testPublishedKids(t, ctx, networkId, endTime.Add(-time.Second)), []string{nextKid, firstKid})
		connect.AssertEqual(t, testPublishedKids(t, ctx, networkId, endTime), []string{nextKid})
		connect.AssertEqual(t, RemoveExpiredNetworkIdpKeys(ctx, endTime.Add(-time.Second)), int64(0))
		connect.AssertEqual(t, RemoveExpiredNetworkIdpKeys(ctx, endTime), int64(1))
		connect.AssertEqual(t, RemoveExpiredNetworkIdpKeys(ctx, endTime.Add(365*24*time.Hour)), int64(0))
		connect.AssertEqual(t, testSigningKid(t, ctx, networkId), nextKid)

		// each step once in the log, and to the other Owners and Admins
		connect.AssertEqual(t, testAdminEventCount(ctx, networkId, AdminEventActionIdpKeyMake), 2)
		connect.AssertEqual(t, testAdminEventCount(ctx, networkId, AdminEventActionIdpKeyUse), 1)

		// a team that changes its key all day long is asked to wait before its
		// address grows without end
		for {
			made, err := MakeNetworkIdpKey(&NetworkIdpKeyArgs{Next: true}, ownerSession)
			if err != nil {
				t.Fatal(err)
			}
			if made.Error != nil {
				connect.AssertEqual(t, made.Error.Code, NetworkIdpErrorKeyLimit)
				break
			}
			if count := len(made.Idp.Keys); DefaultNetworkIdpKeySettings().MaxCount < count {
				t.Fatalf("the team publishes %d keys", count)
			}
			use(made.Idp.Keys[1].KeyId, "")
		}
		if kid := testSigningKid(t, ctx, networkId); kid == nextKid || testPublishedKids(t, ctx, networkId, server.NowUtc())[0] != kid {
			t.Fatal("at the limit the team signs with a key that it doesn't publish")
		}
	})
}

// A team's keys are its Owners' to change, by their own full sign-in or a command
// they agreed to, and no other team's. An IdP that takes assertions waits for the
// first one.
func TestATeamsKeysAreItsOwners(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		self := newIdpChangeFixture(t)
		ctx := self.ctx
		signing := &CreateNetworkIdpArgs{Issuer: "https://third.example", ClientId: "c", ClientAuth: NetworkIdpClientAuthPrivateKeyJwt}
		if refused, err := CreateNetworkIdp(signing, self.owner); err != nil || refused.Error == nil || refused.Error.Message != networkIdpKeyNoneMessage {
			t.Fatalf("an IdP that signs, before the team has a key: %v %+v", err, refused)
		}
		testMakeIdpKey(t, self.owner)
		if added, err := CreateNetworkIdp(signing, self.owner); err != nil || added.Error != nil || added.IdpId == nil {
			t.Fatalf("an IdP that signs: %v %+v", err, added)
		}
		nextKeyId := testMakeIdpKey(t, self.owner, true).Keys[1].KeyId
		usedKid := testSigningKid(t, ctx, self.networkId)

		_, _, admin := self.person(t, NetworkMemberRoleAdmin)
		_, _, member := self.person(t, NetworkMemberRoleMember)
		lateOwnerUserId, _, lateOwner := self.person(t, NetworkMemberRoleOwner)
		self.signIn(self.second, lateOwnerUserId, server.NowUtc().Add(-10*24*time.Hour))
		ofOwner := func(change func(program *session.ClientSession)) *session.ClientSession {
			byJwt := *self.owner.ByJwt
			program := session.Testing_CreateClientSession(ctx, &byJwt)
			t.Cleanup(program.Cancel)
			change(program)
			return program
		}
		clientId := server.NewId()
		for who, caller := range map[string]*session.ClientSession{
			"an Admin":                     admin,
			"a Member":                     member,
			"an Owner past their deadline": lateOwner,
			"an API key":                   ofOwner(func(program *session.ClientSession) { program.ApiKeyAuthenticated = true }),
			"a device or a sidecar":        ofOwner(func(program *session.ClientSession) { program.ByJwt.ClientId = &clientId }),
			"an unsigned identity":         ofOwner(func(program *session.ClientSession) { program.UnsignedIdentity = true }),
			"another scope's command":      testAdminCommandSession(t, ctx, self.owner, []string{"auth_keys"}, server.NewId().String()),
			"an Admin's command":           testAdminCommandSession(t, ctx, admin, []string{"all"}, server.NewId().String()),
		} {
			if _, err := MakeNetworkIdpKey(&NetworkIdpKeyArgs{Next: true}, caller); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Errorf("%s makes a key: %v", who, err)
			}
			if _, err := UseNetworkIdpKey(&NetworkIdpKeyUseArgs{KeyId: nextKeyId}, caller); err == nil || !strings.HasPrefix(err.Error(), "403 ") {
				t.Errorf("%s puts a key to use: %v", who, err)
			}
		}

		// another team's Owner reaches neither the key nor the team
		otherNetworkId, otherOwner := newTestIdpTeam(t, ctx)
		testMakeIdpKey(t, otherOwner)
		refused, err := UseNetworkIdpKey(&NetworkIdpKeyUseArgs{KeyId: nextKeyId}, otherOwner)
		requireIdpChange(t, "another team's key", refused, err, networkIdpKeyGoneMessage)
		connect.AssertEqual(t, testSigningKid(t, ctx, self.networkId), usedKid)
		if other := testSigningKid(t, ctx, otherNetworkId); other == usedKid {
			t.Fatal("two teams sign with one key")
		}

		// an Owner's command does each step once
		makes := testAdminEventCount(ctx, self.networkId, AdminEventActionIdpKeyMake)
		jti := server.NewId().String()
		for range 2 {
			used, err := UseNetworkIdpKey(&NetworkIdpKeyUseArgs{KeyId: nextKeyId}, testAdminCommandSession(t, ctx, self.owner, []string{"all"}, jti))
			requireIdpChange(t, "a command that puts the key to use", used, err, "")
			connect.AssertEqual(t, used.Idp.Keys[0].KeyId, nextKeyId)
		}
		jti = server.NewId().String()
		var made []server.Id
		for range 2 {
			next, err := MakeNetworkIdpKey(&NetworkIdpKeyArgs{Next: true}, testAdminCommandSession(t, ctx, self.owner, []string{"all"}, jti))
			requireIdpChange(t, "a command that makes a key", next, err, "")
			made = append(made, next.Idp.Keys[1].KeyId)
		}
		connect.AssertEqual(t, made[0], made[1])
		connect.AssertEqual(t, testAdminEventCount(ctx, self.networkId, AdminEventActionIdpKeyMake), makes+1)
		connect.AssertEqual(t, testAdminEventCount(ctx, self.networkId, AdminEventActionIdpKeyUse), 1)

		// the team's others are told
		told := map[string]bool{}
		for _, notice := range unsentTestNotices(t, ctx, self.networkId, SecurityNetworkAuthorityTemplateName) {
			for _, change := range notice.changes(t) {
				action, _ := change["action"].(string)
				told[action] = true
			}
		}
		if !told[SecurityNetworkAuthorityIdpKeyMade] || !told[SecurityNetworkAuthorityIdpKeyUsed] {
			t.Errorf("nobody was told of the keys: %v", told)
		}

		// with no vault key none is made, and none signs
		defer Testing_SetNetworkIdpSecretKey(nil)()
		keyless, keylessOwner := newTestIdpTeam(t, ctx)
		refused, err = MakeNetworkIdpKey(&NetworkIdpKeyArgs{}, keylessOwner)
		requireIdpChange(t, "a key with no vault key", refused, err, networkIdpKeyUnavailableMessage)
		if kids := testPublishedKids(t, ctx, keyless, server.NowUtc()); len(kids) != 0 {
			t.Fatalf("a refused key is published: %v", kids)
		}
		if _, err := GetNetworkIdpSigningKey(ctx, self.networkId); err == nil {
			t.Fatal("a key signs that no vault key opens")
		}
	})
}
