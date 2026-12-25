//go:build sidecar_pending

package model

// §7.5's conversion of a personal network into a team in place (owner decisions
// 831, 840, 854; QD-1487; team-create-in-place), which needs MG6: what the
// network keeps, who its first Owner is, what the owner of record may not do,
// and what becomes of every credential minted before.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A personal network as one person's devices, config and mail leave it: an
// untagged sidecar client whose owner row names the person's member, an
// untagged app client whose owner row names none, a tagged client its owner
// sponsored, a legacy client with no owner row, the config log's head, the mail
// zone and the network's label, an identity of its sidecar, an auth key, and an
// API key from before keys named their creator beside one that names it.
type testConvertNetwork struct {
	networkId server.Id
	userId    server.Id
	userAuth  string
	name      string
	// the owner's signed-in session, as a sign-in mints it
	ownerByJwt *session.ByJwt
	// clients, by what they are
	sidecarClientId server.Id
	sidecarDeviceId server.Id
	appClientId     server.Id
	appDeviceId     server.Id
	taggedClientId  server.Id
	taggedDeviceId  server.Id
	legacyClientId  server.Id
	legacyDeviceId  server.Id
	authKeyId       server.Id
	legacyApiKeyId  server.Id
	ownedApiKeyId   server.Id
	sidecarId       server.Id
	labelRoot       string
}

func newTestConvertNetwork(t testing.TB, ctx context.Context, label string) *testConvertNetwork {
	t.Helper()
	networkId, userId, userAuth, clientSession := testTeamPersonalNetwork(t, ctx, label)
	self := &testConvertNetwork{
		networkId:       networkId,
		userId:          userId,
		userAuth:        userAuth,
		name:            clientSession.ByJwt.NetworkName,
		sidecarClientId: server.NewId(),
		sidecarDeviceId: server.NewId(),
		appClientId:     server.NewId(),
		appDeviceId:     server.NewId(),
		taggedClientId:  server.NewId(),
		taggedDeviceId:  server.NewId(),
		legacyClientId:  server.NewId(),
		legacyDeviceId:  server.NewId(),
		authKeyId:       server.NewId(),
		legacyApiKeyId:  server.NewId(),
		ownedApiKeyId:   server.NewId(),
		sidecarId:       server.NewId(),
		labelRoot:       "convert.example",
	}
	signed, err := session.MintNetworkSession(ctx, session.NewByJwt(networkId, userId, self.name, false, false), "password")
	if err != nil {
		t.Fatalf("the owner's session: %v", err)
	}
	self.ownerByJwt, err = session.ParseByJwt(ctx, signed)
	if err != nil {
		t.Fatalf("the owner's session does not parse: %v", err)
	}

	Testing_CreateDevice(ctx, networkId, self.sidecarDeviceId, self.sidecarClientId, "sidecar", "sidecar")
	Testing_CreateDevice(ctx, networkId, self.appDeviceId, self.appClientId, "app", "app")
	Testing_CreateDevice(ctx, networkId, self.taggedDeviceId, self.taggedClientId, "tagged", "tagged")
	Testing_CreateDevice(ctx, networkId, self.legacyDeviceId, self.legacyClientId, "legacy", "legacy")
	now := server.NowUtc()
	server.Tx(ctx, func(tx server.PgTx) {
		// a sidecar's row names the person's member, a personal network's user
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_owner (client_id, owner_user_id, member_id, admin_refused, strict_exp)
			VALUES ($1, $2, $2, true, true)
		`, self.sidecarClientId, userId))
		// an app's marked client names no member
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_owner (client_id, owner_user_id, declares_no_egress)
			VALUES ($1, $2, true)
		`, self.appClientId, userId))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_owner (client_id, sponsor_user_id, tagged, admin_refused, strict_exp)
			VALUES ($1, $2, true, true, true)
		`, self.taggedClientId, userId))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_acl_head (network_id, version, chain, has_document)
			VALUES ($1, 7, $2, true)
		`, networkId, []byte("convert-config-head-chain-000000")))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_dns_zone (root, network_id, version, create_time, mail)
			VALUES ($1, $2, 3, $3, true)
		`, self.labelRoot, networkId, now))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO dns_label (root, label, network_id, kind, state, state_time)
			VALUES ($1, $2, $3, 'label', 'live', $4)
		`, self.labelRoot, strings.ReplaceAll(networkId.String(), "-", "")[16:32], networkId, now))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
			VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', $4)
		`, self.sidecarId, networkId, []byte("convert-identity-public-key-0000"), now))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_auth_key (auth_key_id, network_id, secret_sha256, creator_user_id, create_time, expire_time, max_uses)
			VALUES ($1, $2, $3, $4, $5, $6, 1)
		`, self.authKeyId, networkId, []byte("convert-auth-key-secret-sha256-0"), userId, now, now.Add(time.Hour)))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO account_api_key (api_key_id, network_id, name, api_key, create_time)
			VALUES ($1, $2, 'legacy', $3, $4)
		`, self.legacyApiKeyId, networkId, "convert-legacy-"+self.legacyApiKeyId.String(), now))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO account_api_key (api_key_id, network_id, name, api_key, create_time, creator_user_id)
			VALUES ($1, $2, 'owned', $3, $4, $5)
		`, self.ownedApiKeyId, networkId, "convert-owned-"+self.ownedApiKeyId.String(), now, userId))
	})
	return self
}

// The owner's session for the network, as the router hands it to a route.
func (self *testConvertNetwork) ownerSession(ctx context.Context) *session.ClientSession {
	byJwt := *self.ownerByJwt
	if self.ownerByJwt.MemberId != nil {
		memberId := *self.ownerByJwt.MemberId
		byJwt.MemberId = &memberId
	}
	return session.Testing_CreateClientSession(ctx, &byJwt)
}

// A client credential of the person's own, as its device holds it: no member,
// its root the client itself.
func (self *testConvertNetwork) clientByJwt(clientId server.Id, deviceId server.Id) *session.ByJwt {
	return session.NewByJwt(self.networkId, self.userId, self.name, false, false).Client(deviceId, clientId)
}

// What the network holds that a conversion must keep, as one comparable line
// per table.
func (self *testConvertNetwork) kept(ctx context.Context) []string {
	lines := []string{}
	read := func(name string, sql string, args ...any) {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, sql, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					values, err := result.Values()
					server.Raise(err)
					lines = append(lines, fmt.Sprintf("%s %v", name, values))
				}
			})
		})
	}
	read("network", `SELECT network_id, network_name FROM network WHERE network_id = $1`, self.networkId)
	read("client", `SELECT client_id, device_id, active, network_id FROM network_client WHERE network_id = $1 ORDER BY client_id`, self.networkId)
	read("config", `SELECT version, chain, has_document FROM network_acl_head WHERE network_id = $1`, self.networkId)
	read("zone", `SELECT root, version, mail FROM network_dns_zone WHERE network_id = $1`, self.networkId)
	read("label", `SELECT root, label, kind, state FROM dns_label WHERE network_id = $1`, self.networkId)
	read("identity", `SELECT sidecar_id, status FROM sidecar_identity WHERE network_id = $1`, self.networkId)
	read("auth key", `SELECT auth_key_id, creator_user_id FROM network_auth_key WHERE network_id = $1`, self.networkId)
	read("api key", `SELECT api_key_id FROM account_api_key WHERE network_id = $1 ORDER BY api_key_id`, self.networkId)
	return lines
}

// Whether two optional ids are the same, both none included.
func testConvertSameId(a *server.Id, b *server.Id) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// A client's owner row's member and tag, nil member for none.
func testConvertClientMember(ctx context.Context, clientId server.Id) (memberId *server.Id, tagged bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT member_id, tagged FROM network_client_owner WHERE client_id = $1`, clientId).Scan(&memberId, &tagged))
	})
	return
}

// Converts the network with the owner's session, failing on a refusal.
func (self *testConvertNetwork) convert(t testing.TB, ctx context.Context, teams *networkTeams) *CreateNetworkTeamResult {
	t.Helper()
	result, err := teams.convert(&CreateNetworkTeamArgs{}, self.ownerSession(ctx))
	if err != nil || result.Error != nil || result.NetworkId == nil || result.MemberId == nil {
		t.Fatalf("team-create: %v %v", err, result)
	}
	return result
}

// team-create turns the caller's personal network into the team in place: the
// same network id and name, its clients, config head, mail zone, label,
// identities and keys as they were; its admin_user_id a new synthetic owner of
// record with no sign-in; one member, the caller, the Owner, whose member_id is
// the caller's user id; its owner's member-less untagged client and creator-less
// API key named for that membership, its tagged client left the network's; the
// network's two admin events by the caller; and the caller's credential answered
// re-minted as the Owner's, its session kept.
func TestTeamConvertKeepsTheNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-keeps")
		before := network.kept(ctx)
		if len(before) < 10 {
			t.Fatalf("the fixture holds %d rows", len(before))
		}

		created := network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		if *created.NetworkId != network.networkId || created.NetworkName != network.name || *created.MemberId != network.userId ||
			created.Role != NetworkMemberRoleOwner {
			t.Fatalf("team-create answered %v", created)
		}
		if after := network.kept(ctx); !slices.Equal(before, after) {
			t.Fatalf("the conversion changed what the network holds:\nbefore %q\nafter  %q", before, after)
		}

		// the owner of record: a new user with no sign-in, never the caller
		ownerOfRecordUserId := testNetworkAdminUserId(ctx, network.networkId)
		if ownerOfRecordUserId == nil || *ownerOfRecordUserId == network.userId {
			t.Fatalf("the team's admin_user_id is %v", ownerOfRecordUserId)
		}
		if team := GetNetworkTeam(ctx, network.networkId); team == nil || team.SsoRequired {
			t.Fatalf("the team's row is %+v", team)
		}
		server.Db(ctx, func(conn server.PgConn) {
			var authType string
			var userAuth *string
			server.Raise(conn.QueryRow(ctx, `SELECT auth_type, user_auth FROM network_user WHERE user_id = $1`, *ownerOfRecordUserId).Scan(&authType, &userAuth))
			if authType != AuthTypeTeamOwnerOfRecord || userAuth != nil {
				t.Fatalf("the owner of record signs in by %s %v", authType, userAuth)
			}
		})

		// one member, the caller, the Owner and first seat, its member the user
		members := []*NetworkMember{}
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT `+networkMemberColumns+` FROM network_member WHERE network_id = $1`, network.networkId)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					members = append(members, scanNetworkMember(result))
				}
			})
		})
		if len(members) != 1 || members[0].MemberId != network.userId || members[0].UserId != network.userId ||
			members[0].Role != NetworkMemberRoleOwner || members[0].Pending || members[0].Email == nil || *members[0].Email != network.userAuth {
			t.Fatalf("the team's members are %+v", members)
		}
		if signIn := ResolveNetworkSignIn(ctx, network.userId, network.networkId, server.NowUtc()); signIn == nil || signIn.MemberId == nil ||
			*signIn.MemberId != network.userId || signIn.Role != NetworkMemberRoleOwner {
			t.Fatalf("the caller's sign-in is %+v", signIn)
		}

		// the owner's devices are the membership's; the tagged client the network's
		for _, clientId := range []server.Id{network.sidecarClientId, network.appClientId} {
			if memberId, tagged := testConvertClientMember(ctx, clientId); tagged || memberId == nil || *memberId != network.userId {
				t.Fatalf("client %s's owner row names member %v", clientId, memberId)
			}
		}
		if memberId, tagged := testConvertClientMember(ctx, network.taggedClientId); !tagged || memberId != nil {
			t.Fatalf("the tagged client's owner row names member %v", memberId)
		}
		// the legacy key names its creator, the person, as the other did
		if count := testTeamCount(ctx, `SELECT count(*) FROM account_api_key WHERE network_id = $1 AND creator_user_id = $2`, network.networkId, network.userId); count != 2 {
			t.Fatalf("%d of the network's API keys name the person", count)
		}

		// the two admin events by the caller, in the network's own chain
		actions := testAdminEventActions(ctx, network.networkId)
		if !slices.Equal(actions, []string{AdminEventActionTeamCreate, AdminEventActionMemberAdd}) {
			t.Fatalf("the network's admin events are %v", actions)
		}
		for _, event := range GetNetworkAdminEvents(ctx, network.networkId, 0, 0) {
			if event.ActorKind != AdminEventActorUser || event.ActorId == nil || *event.ActorId != network.userId {
				t.Fatalf("an admin event's actor is %s %v", event.ActorKind, event.ActorId)
			}
		}
		if err := VerifyNetworkAdminEventChain(ctx, network.networkId); err != nil {
			t.Fatal(err)
		}

		// the caller's credential, re-minted as the Owner's, its session kept
		byJwt, err := session.ParseByJwt(ctx, created.ByJwt)
		if err != nil {
			t.Fatalf("the answer's credential: %v", err)
		}
		if byJwt.NetworkId != network.networkId || byJwt.UserId != network.userId || byJwt.MemberId == nil || *byJwt.MemberId != network.userId ||
			byJwt.ClientId != nil || !testConvertSameId(byJwt.SessionId, network.ownerByJwt.SessionId) {
			t.Fatalf("the answer's credential is %+v", byJwt)
		}
		if err := session.ValidateByJwtState(ctx, byJwt, false); err != nil {
			t.Fatalf("the re-minted credential was refused: %v", err)
		}
		// the answer prints without it
		if text := fmt.Sprintf("%v %+v %#v", created, created, created); strings.Contains(text, created.ByJwt) {
			t.Fatal("the answer prints its credential")
		}
	})
}

// The owner of record never signs in, and the person's credentials from before
// the conversion, network and client alike, pass only as the Owner's
// membership: the state check adopts them, naming the member; a session renewed
// from one is re-minted naming it; a check of the personal owner fails for
// them; and once the membership ends, as at a removal, every one is refused, a
// re-invite reviving none.
func TestTeamConvertCredentialsBecomeTheOwners(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-tokens")
		networkByJwt := *network.ownerByJwt
		sidecarByJwt := network.clientByJwt(network.sidecarClientId, network.sidecarDeviceId)
		legacyByJwt := network.clientByJwt(network.legacyClientId, network.legacyDeviceId)
		for _, byJwt := range []*session.ByJwt{&networkByJwt, sidecarByJwt, legacyByJwt} {
			if err := session.ValidateByJwtState(ctx, byJwt, false); err != nil || byJwt.MemberId != nil {
				t.Fatalf("before the conversion %+v: %v", byJwt, err)
			}
		}

		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		ownerOfRecordUserId := *testNetworkAdminUserId(ctx, network.networkId)

		// a credential naming the owner of record is refused, as at any team
		ownerOfRecordJwt := session.NewByJwt(network.networkId, ownerOfRecordUserId, network.name, false, false)
		if _, err := session.MintNetworkSession(ctx, ownerOfRecordJwt, "password"); !errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("a session for the owner of record minted: %v", err)
		}
		if err := session.ValidateByJwtState(ctx, ownerOfRecordJwt, false); !errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("a token for the owner of record passed: %v", err)
		}

		// each earlier credential passes, adopted as the Owner's membership
		adopted := func(byJwt *session.ByJwt) *session.ByJwt {
			copy := *byJwt
			copy.MemberId = nil
			return &copy
		}
		for _, byJwt := range []*session.ByJwt{adopted(&networkByJwt), adopted(sidecarByJwt), adopted(legacyByJwt)} {
			if err := session.ValidateByJwtState(ctx, byJwt, false); err != nil || byJwt.MemberId == nil || *byJwt.MemberId != network.userId {
				t.Fatalf("after the conversion %+v: %v", byJwt, err)
			}
			// none keeps the personal owner's authority: the network's admin is
			// the owner of record, never the credential's user
			if network := GetNetwork(session.Testing_CreateClientSession(ctx, byJwt)); network == nil || network.AdminUserId == nil ||
				*network.AdminUserId == byJwt.UserId {
				t.Fatalf("the network's admin is %+v", network)
			}
		}

		// a session renewed from the adopted network credential names the member
		routed := adopted(&networkByJwt)
		if err := session.ValidateByJwtState(ctx, routed, false); err != nil {
			t.Fatal(err)
		}
		signed, err := session.RenewSessionCredential(session.Testing_CreateClientSession(ctx, routed), network.name, false, nil)
		if err != nil {
			t.Fatalf("the renewal: %v", err)
		}
		renewed, err := session.ParseByJwt(ctx, signed)
		if err != nil || renewed.MemberId == nil || *renewed.MemberId != network.userId || renewed.UserId != network.userId ||
			!testConvertSameId(renewed.SessionId, networkByJwt.SessionId) {
			t.Fatalf("the renewal is %+v: %v", renewed, err)
		}

		// the membership ends: every credential of it is refused, the person's
		// untagged clients end with it and its tagged client stays the network's
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			memberId := network.userId
			_, err := DenyNetworkMemberInTx(ctx, tx, &NetworkMemberDenial{
				NetworkId: network.networkId,
				MemberId:  network.userId,
				Time:      now,
				Event: &AdminEvent{
					NetworkId:  network.networkId,
					ActorKind:  AdminEventActorSystem,
					Action:     AdminEventActionMemberRemove,
					TargetKind: AdminEventTargetMember,
					TargetId:   &memberId,
					Result:     AdminEventResultOk,
				},
			})
			server.Raise(err)
		})
		session.Testing_ForgetStateRefusals()
		for _, byJwt := range []*session.ByJwt{adopted(&networkByJwt), adopted(sidecarByJwt), adopted(legacyByJwt), renewed} {
			if err := session.ValidateByJwtState(ctx, byJwt, false); !errors.Is(err, session.ErrByJwtInactive) {
				t.Fatalf("after the removal %+v: %v", byJwt, err)
			}
		}
		active := func(clientId server.Id) (active bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, clientId).Scan(&active))
			})
			return
		}
		if active(network.sidecarClientId) || active(network.appClientId) || !active(network.taggedClientId) {
			t.Fatalf("after the removal the clients are active %v %v %v",
				active(network.sidecarClientId), active(network.appClientId), active(network.taggedClientId))
		}

		// a re-invite's new member_id revives none of them
		server.Tx(ctx, func(tx server.PgTx) {
			member, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{
				NetworkId: network.networkId,
				UserId:    network.userId,
				Role:      NetworkMemberRoleOwner,
			})
			server.Raise(err)
			if member.MemberId == network.userId {
				t.Fatal("a re-invite took the user's id as its member_id")
			}
		})
		session.Testing_ForgetStateRefusals()
		for _, byJwt := range []*session.ByJwt{adopted(&networkByJwt), adopted(legacyByJwt), renewed} {
			if err := session.ValidateByJwtState(ctx, byJwt, false); !errors.Is(err, session.ErrByJwtInactive) {
				t.Fatalf("after the re-invite %+v: %v", byJwt, err)
			}
		}
	})
}

// With the revocation record authoritative, a client credential the record
// took as the personal owner's before the conversion is not taken from it
// after: the conversion names the owner of record in the record before it
// commits, so the credential reads a miss, which SQL answers as the Owner's
// membership, and the record learns nothing of the member.
func TestTeamConvertMovesTheRevocationRecordsUser(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		defer session.Testing_SetRevocationRecordEnabled(true)()
		network := newTestConvertNetwork(t, ctx, "convert-record")
		credential := func() *session.ByJwt {
			byJwt := network.clientByJwt(network.sidecarClientId, network.sidecarDeviceId)
			byJwt.CreateTime = network.ownerByJwt.CreateTime
			return byJwt
		}
		key := session.Testing_RevocationRecordKey(network.networkId, network.sidecarClientId)
		first := credential()
		if err := session.ValidateByJwtState(ctx, first, false); err != nil || first.MemberId != nil {
			t.Fatalf("before the conversion %+v: %v", first, err)
		}
		// the fallback projected the personal owner
		if user, ok, err := session.Testing_RevocationRecordField(ctx, key, "n:user"); err != nil || !ok || user != network.userId.String() {
			t.Fatalf("the record's user before is %q %v %v", user, ok, err)
		}

		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		ownerOfRecordUserId := *testNetworkAdminUserId(ctx, network.networkId)
		for _, shardKey := range session.Testing_RevocationRecordShardKeys(network.networkId) {
			if user, ok, err := session.Testing_RevocationRecordField(ctx, shardKey, "n:user"); err != nil || !ok || user != ownerOfRecordUserId.String() {
				t.Fatalf("the record %s's user after is %q %v %v", shardKey, user, ok, err)
			}
		}
		for range 2 {
			after := credential()
			if err := session.ValidateByJwtState(ctx, after, false); err != nil || after.MemberId == nil || *after.MemberId != network.userId {
				t.Fatalf("after the conversion %+v: %v", after, err)
			}
		}
		if user, _, err := session.Testing_RevocationRecordField(ctx, key, "n:user"); err != nil || user != ownerOfRecordUserId.String() {
			t.Fatalf("the record's user is %q %v", user, err)
		}
	})
}

// A network converts once: a second team-create on it is refused whatever
// credential asks, the Owner's re-minted one, one from before or a member's, and
// writes nothing; a user that converted one network converts no other; and only
// the owner's own signed-in session converts at all.
func TestTeamConvertRefusals(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-refusals")
		teams := testNetworkTeams(server.NowUtc)

		// not the owner's own signed-in session
		for _, clientSession := range []*session.ClientSession{
			func() *session.ClientSession {
				clientSession := network.ownerSession(ctx)
				clientSession.ApiKeyAuthenticated = true
				return clientSession
			}(),
			func() *session.ClientSession {
				clientSession := network.ownerSession(ctx)
				clientSession.UnsignedIdentity = true
				return clientSession
			}(),
		} {
			result, err := teams.convert(&CreateNetworkTeamArgs{}, clientSession)
			if err == nil || !strings.HasPrefix(err.Error(), fmt.Sprintf("%d ", http.StatusForbidden)) || result != nil {
				t.Fatalf("a key's or an unsigned identity's team-create answered %v %v", err, result)
			}
		}
		// a user that is not the network's owner
		_, strangerUserId, _, _ := testTeamPersonalNetwork(t, ctx, "convert-stranger")
		stranger := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: network.networkId, UserId: strangerUserId})
		result, err := teams.convert(&CreateNetworkTeamArgs{}, stranger)
		requireTeamConvertRefused(t, result, err, CreateNetworkTeamRefusalNotOwner)
		if GetNetworkTeam(ctx, network.networkId) != nil {
			t.Fatal("a refused conversion made a team")
		}

		created := network.convert(t, ctx, teams)
		eventCount := len(testAdminEventActions(ctx, network.networkId))

		// the re-minted credential, one from before and another member's
		reminted, err := session.ParseByJwt(ctx, created.ByJwt)
		if err != nil {
			t.Fatal(err)
		}
		_, memberUserId, _, _ := testTeamPersonalNetwork(t, ctx, "convert-member")
		var member *NetworkMember
		server.Tx(ctx, func(tx server.PgTx) {
			member, err = AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{NetworkId: network.networkId, UserId: memberUserId, Role: NetworkMemberRoleAdmin})
			server.Raise(err)
		})
		memberId := member.MemberId
		for _, byJwt := range []*session.ByJwt{
			reminted,
			{NetworkId: network.networkId, UserId: network.userId, NetworkName: network.name},
			{NetworkId: network.networkId, UserId: memberUserId, MemberId: &memberId},
		} {
			result, err := teams.convert(&CreateNetworkTeamArgs{}, session.Testing_CreateClientSession(ctx, byJwt))
			requireTeamConvertRefused(t, result, err, CreateNetworkTeamRefusalAlreadyTeam)
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_member WHERE network_id = $1`, network.networkId); count != 2 {
			t.Fatalf("the team holds %d members", count)
		}
		if count := len(testAdminEventActions(ctx, network.networkId)); count != eventCount {
			t.Fatalf("a refused team-create wrote %d admin events", count-eventCount)
		}

		// another network the same user owns: its first Owner's member_id, the
		// user's id, is held already
		otherNetworkId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network (network_id, network_name, admin_user_id, contains_profanity)
				VALUES ($1, $2, $3, false)
			`, otherNetworkId, testTeamName("convert-other"), network.userId))
		})
		result, err = teams.convert(&CreateNetworkTeamArgs{}, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: otherNetworkId, UserId: network.userId}))
		requireTeamConvertRefused(t, result, err, CreateNetworkTeamRefusalAlreadyTeam)
		if GetNetworkTeam(ctx, otherNetworkId) != nil || *testNetworkAdminUserId(ctx, otherNetworkId) != network.userId {
			t.Fatal("the user's other network converted")
		}
	})
}

func requireTeamConvertRefused(t testing.TB, result *CreateNetworkTeamResult, err error, code string) {
	t.Helper()
	if err != nil || result == nil || result.Error == nil || result.Error.Code != code || result.NetworkId != nil || result.ByJwt != "" {
		t.Fatalf("team-create answered %v %v, want a %s refusal", err, result, code)
	}
}

// A conversion spends the user's team creation budget, one attempt: with none
// left it is refused and writes nothing.
func TestTeamConvertSpendsTheBudget(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		spent := newTestConvertNetwork(t, ctx, "convert-budget-spent")
		teams := testNetworkTeams(server.NowUtc)
		teams.settings.CreateLimit = 0
		result, err := teams.convert(&CreateNetworkTeamArgs{}, spent.ownerSession(ctx))
		requireTeamConvertRefused(t, result, err, CreateNetworkTeamRefusalRateLimited)
		if GetNetworkTeam(ctx, spent.networkId) != nil || *testNetworkAdminUserId(ctx, spent.networkId) != spent.userId {
			t.Fatal("a conversion past the budget converted the network")
		}

		network := newTestConvertNetwork(t, ctx, "convert-budget")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_user_action_attempt WHERE user_id = $1 AND action = $2`, network.userId, AccountActionTeamCreate); count != 1 {
			t.Fatalf("the conversion spent %d attempts, want 1", count)
		}
	})
}

// The team routes answer the person at once, with the credential it held
// before, as the router hands it on after its state check: no switch, the team
// tier aside, whose checkout is the plan's own (§20.5).
func TestTeamConvertTeamRoutesAnswerAtOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-routes")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))

		earlier := *network.ownerByJwt
		earlier.MemberId = nil
		if err := session.ValidateByJwtState(ctx, &earlier, false); err != nil {
			t.Fatal(err)
		}
		teams := testNetworkTeams(server.NowUtc)
		teams.tierOf = func(ctx context.Context, networkId server.Id) NetworkTier { return NetworkTierTeam }
		listed, err := teams.getMembers(&GetNetworkMembersArgs{}, session.Testing_CreateClientSession(ctx, &earlier))
		if err != nil || len(listed.Members) != 1 || listed.Members[0].MemberId != network.userId || listed.Members[0].Role != NetworkMemberRoleOwner {
			t.Fatalf("the Owner's member list: %v %+v", err, listed)
		}
		if access, ok := MemberRole(ctx, network.networkId, network.userId); !ok || access.Role != NetworkMemberRoleOwner {
			t.Fatalf("the role gate reads %s %v", access.Role, ok)
		}
		if !NetworkIsTeam(ctx, network.networkId) {
			t.Fatal("the network is no team")
		}
	})
}

// The person's own sign-ins land in the network it converted, as they landed in
// its personal network: the password sign-in mints the owner's credential there,
// which the state check takes as the Owner's membership; and the account read
// names the network.
func TestTeamConvertSignInLandsInTheTeam(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-sign-in")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))

		result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || result.Error != nil || result.Network == nil || result.Network.ByJwt == nil {
			t.Fatalf("the password sign-in: %v %+v", err, result)
		}
		byJwt, err := session.ParseByJwt(ctx, *result.Network.ByJwt)
		if err != nil || byJwt.NetworkId != network.networkId || byJwt.UserId != network.userId {
			t.Fatalf("the sign-in's credential is %+v: %v", byJwt, err)
		}
		if err := session.ValidateByJwtState(ctx, byJwt, false); err != nil || byJwt.MemberId == nil || *byJwt.MemberId != network.userId {
			t.Fatalf("the sign-in's credential checks as %+v: %v", byJwt, err)
		}

		user := GetNetworkUser(ctx, network.userId)
		if user == nil || user.NetworkName != network.name {
			t.Fatalf("the account reads %+v", user)
		}

		// a person who converted nothing still signs in to its own network alone
		otherNetworkId, _, otherUserAuth, _ := testTeamPersonalNetwork(t, ctx, "convert-sign-in-other")
		result, err = AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: otherUserAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || result.Network == nil || result.Network.ByJwt == nil {
			t.Fatalf("the other sign-in: %v %+v", err, result)
		}
		if other, err := session.ParseByJwt(ctx, *result.Network.ByJwt); err != nil || other.NetworkId != otherNetworkId {
			t.Fatalf("the other sign-in names %+v: %v", other, err)
		}
	})
}

// QD-1716: the person whose network converted into a team keeps its own
// account there, as every member does: a sign-in change of its own is told at
// its own addresses under the team, never to the team's admins; its auth code
// logs in as its membership; its email changes; and its password reset ends its
// own credentials and codes, none of another member's sessions, and tells its
// own address.
func TestTeamConvertedOwnerKeepsItsAccount(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-account")
		created := network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		ownerByJwt, err := session.ParseByJwt(ctx, created.ByJwt)
		if err != nil {
			t.Fatal(err)
		}

		// another member, signed in to the team
		_, memberUserId, _, _ := testTeamPersonalNetwork(t, ctx, "convert-account-member")
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{NetworkId: network.networkId, UserId: memberUserId, Role: NetworkMemberRoleMember})
			server.Raise(err)
		})
		memberSignIn := ResolveNetworkSignIn(ctx, memberUserId, network.networkId, server.NowUtc())
		memberSigned, err := session.MintNetworkSession(ctx, NewNetworkSignInByJwt(memberSignIn, false), "password")
		if err != nil {
			t.Fatal(err)
		}
		memberByJwt, err := session.ParseByJwt(ctx, memberSigned)
		if err != nil {
			t.Fatal(err)
		}

		// a sign-in change's notice: under the team, at the person's own address
		server.Tx(ctx, func(tx server.PgTx) {
			networkId, admin := securityNoticeNetworkInTx(ctx, tx, network.userId)
			if networkId == nil || *networkId != network.networkId || admin {
				t.Fatalf("the person's notices go under %v, admin %t", networkId, admin)
			}
			recipients := securityNoticeAccountRecipientsInTx(ctx, tx, *networkId, admin, network.userId)
			if !slices.Contains(recipients, strings.ToLower(network.userAuth)) {
				t.Fatalf("the person's notices go to %v", recipients)
			}
			// the member's go to its own network, which it owns
			memberNetworkId, memberAdmin := securityNoticeNetworkInTx(ctx, tx, memberUserId)
			if memberNetworkId == nil || *memberNetworkId == network.networkId || !memberAdmin {
				t.Fatalf("the member's notices go under %v, admin %t", memberNetworkId, memberAdmin)
			}
		})

		// an auth code of the person's logs in as its membership
		code, err := AuthCodeCreate(&AuthCodeCreateArgs{}, session.Testing_CreateClientSession(ctx, ownerByJwt))
		if err != nil || code.Error != nil || code.AuthCode == "" {
			t.Fatalf("the person's auth code: %v %+v", err, code)
		}
		login, err := AuthCodeLogin(&AuthCodeLoginArgs{AuthCode: code.AuthCode}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || login.Error != nil || login.ByJwt == "" {
			t.Fatalf("the person's code login: %v %+v", err, login)
		}
		codeByJwt, err := session.ParseByJwt(ctx, login.ByJwt)
		if err != nil || codeByJwt.NetworkId != network.networkId || codeByJwt.MemberId == nil || *codeByJwt.MemberId != network.userId {
			t.Fatalf("the code's login is %+v: %v", codeByJwt, err)
		}

		// the person's own email changes, as it did in its personal network
		ownerSession := session.Testing_CreateClientSession(ctx, ownerByJwt)
		defer ownerSession.Cancel()
		if _, err := StartEmailChange(ownerSession, DefaultEmailChangeSettings(), network.userId, network.networkId, "converted-owner-new@example.com"); errors.Is(err, ErrEmailChangeOwnerOnly) {
			t.Fatalf("the person's email change was refused as no owner's: %v", err)
		}
		// a stranger's credential in the team changes no email there
		_, strangerUserId, _, strangerSession := testTeamPersonalNetwork(t, ctx, "convert-account-stranger")
		defer strangerSession.Cancel()
		if _, err := StartEmailChange(strangerSession, DefaultEmailChangeSettings(), strangerUserId, network.networkId, "convert-stranger-new@example.com"); !errors.Is(err, ErrEmailChangeOwnerOnly) {
			t.Fatalf("a stranger's email change answered %v", err)
		}

		// the password reset
		reset, err := AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: network.userAuth}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || reset.ResetCode == nil {
			t.Fatalf("the reset code: %v %+v", err, reset)
		}
		set, err := AuthPasswordSet(AuthPasswordSetArgs{ResetCode: *reset.ResetCode, Password: "converted-owner-new-password"}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || set.Error != nil || set.NetworkId != network.networkId {
			t.Fatalf("the password reset: %v %+v", err, set)
		}
		session.Testing_ForgetStateRefusals()
		for _, byJwt := range []*session.ByJwt{ownerByJwt, codeByJwt} {
			if err := session.ValidateByJwtState(ctx, byJwt, false); !errors.Is(err, session.ErrByJwtInactive) {
				t.Fatalf("the person's credential from before the reset: %v", err)
			}
		}
		if err := session.ValidateByJwtState(ctx, memberByJwt, false); err != nil {
			t.Fatalf("the other member's session ended with the person's reset: %v", err)
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2 AND user_auth = $3`,
			network.networkId, AuthPasswordSetTemplateName, strings.ToLower(network.userAuth)); count != 1 {
			t.Fatalf("the password-changed notice went to the person %d times", count)
		}
		// the new password signs in to the team
		signIn, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "converted-owner-new-password"}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || signIn.Error != nil || signIn.Network == nil || signIn.Network.ByJwt == nil {
			t.Fatalf("the sign-in with the new password: %v %+v", err, signIn)
		}
	})
}

// §7.6's SSO-required holds for the person whose network converted: while the
// team takes its IdP's sign-ins alone, the person's password, verification
// code, seed phrase and auth code are each refused 403 team_sso_required, with
// no code spent, while the IdP's sign-in mints and a session from before still
// passes; once the team takes other sign-ins again, each signs in. Another
// person's personal network is untouched.
func TestTeamConvertSignInsMeetSsoRequired(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-sso")
		created := network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		ownerByJwt, err := session.ParseByJwt(ctx, created.ByJwt)
		if err != nil {
			t.Fatal(err)
		}
		seedphrase, err := GenerateSeedphrase(ctx, network.userId)
		if err != nil {
			t.Fatal(err)
		}
		code, err := AuthCodeCreate(&AuthCodeCreateArgs{}, session.Testing_CreateClientSession(ctx, ownerByJwt))
		if err != nil || code.Error != nil || code.AuthCode == "" {
			t.Fatalf("the person's auth code: %v %+v", err, code)
		}
		verify, err := AuthVerifyCreateCode(AuthVerifyCreateCodeArgs{UserAuth: network.userAuth}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || verify.VerifyCode == nil {
			t.Fatalf("the verification code: %v %+v", err, verify)
		}
		setSsoRequired := func(ssoRequired bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_team SET sso_required = $2 WHERE network_id = $1`, network.networkId, ssoRequired))
			})
		}
		// each sign-in, nil error and a credential where it signed in
		signIns := []struct {
			name   string
			signIn func() (string, error)
		}{
			{"password", func() (string, error) {
				result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
				if err != nil || result.Network == nil || result.Network.ByJwt == nil {
					return "", err
				}
				return *result.Network.ByJwt, nil
			}},
			{"seed phrase", func() (string, error) {
				result, err := AuthLogin(AuthLoginArgs{Seedphrase: &seedphrase}, session.Testing_CreateClientSession(ctx, nil))
				if err != nil || result.Network == nil {
					return "", err
				}
				return result.Network.ByJwt, nil
			}},
			{"verification code", func() (string, error) {
				result, err := AuthVerify(AuthVerifyArgs{UserAuth: network.userAuth, VerifyCode: *verify.VerifyCode}, session.Testing_CreateClientSession(ctx, nil))
				if err != nil || result.Network == nil {
					return "", err
				}
				return result.Network.ByJwt, nil
			}},
			{"auth code", func() (string, error) {
				result, err := AuthCodeLogin(&AuthCodeLoginArgs{AuthCode: code.AuthCode}, session.Testing_CreateClientSession(ctx, nil))
				if err != nil || result.Error != nil {
					return "", err
				}
				return result.ByJwt, nil
			}},
		}

		setSsoRequired(true)
		for _, each := range signIns {
			signed, err := each.signIn()
			var refusal *session.SessionError
			if signed != "" || !errors.As(err, &refusal) || refusal.Status != http.StatusForbidden || !session.IsTeamSsoRequired(err) {
				t.Fatalf("the %s sign-in to an IdP-only team answered %t %v", each.name, signed != "", err)
			}
		}
		// a switch is refused as before, and the team's own IdP signs in
		if _, _, err := MintNetworkSignIn(ctx, network.userId, network.networkId, "switch", false); !errors.Is(err, ErrNetworkSsoRequired) {
			t.Fatalf("a switch into an IdP-only team answered %v", err)
		}
		if signed, signIn, err := MintNetworkSignIn(ctx, network.userId, network.networkId, session.NetworkSsoSessionKind, true); err != nil || signIn == nil || signed == "" {
			t.Fatalf("the IdP's sign-in: %v %+v", err, signIn)
		}
		// a session signed in before the rule stays, as any member's does
		if err := session.ValidateByJwtState(ctx, ownerByJwt, false); err != nil {
			t.Fatalf("the Owner's session from before the rule: %v", err)
		}
		// a personal network reads no such rule
		_, _, otherUserAuth, _ := testTeamPersonalNetwork(t, ctx, "convert-sso-other")
		if result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: otherUserAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil)); err != nil || result.Network == nil || result.Network.ByJwt == nil {
			t.Fatalf("a personal network's sign-in: %v %+v", err, result)
		}

		// nothing was spent: each signs in once the rule ends
		setSsoRequired(false)
		for _, each := range signIns {
			signed, err := each.signIn()
			if err != nil || signed == "" {
				t.Fatalf("the %s sign-in: %v", each.name, err)
			}
			byJwt, err := session.ParseByJwt(ctx, signed)
			if err != nil || byJwt.NetworkId != network.networkId || byJwt.UserId != network.userId {
				t.Fatalf("the %s sign-in's credential is %+v: %v", each.name, byJwt, err)
			}
		}
	})
}

// A converted network is renamed by role, as its owner renamed it before: its
// first Owner and an Admin rename it; a Member, a removed Admin's credential and
// a credential naming no member, which only the state check adopts, do not, and
// the name stays.
func TestTeamConvertedNetworkIsRenamedByRole(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-rename")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		join := func(label string, role NetworkMemberRole) (*session.ClientSession, server.Id) {
			_, userId, _, _ := testTeamPersonalNetwork(t, ctx, label)
			var member *NetworkMember
			server.Tx(ctx, func(tx server.PgTx) {
				var err error
				member, err = AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{NetworkId: network.networkId, UserId: userId, Role: role})
				server.Raise(err)
			})
			memberId := member.MemberId
			return session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: network.networkId, UserId: userId, MemberId: &memberId}), memberId
		}
		ownerMemberId := network.userId
		owner := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: network.networkId, UserId: network.userId, MemberId: &ownerMemberId})
		admin, adminMemberId := join("convert-rename-admin", NetworkMemberRoleAdmin)
		member, _ := join("convert-rename-member", NetworkMemberRoleMember)

		ownerName := testTeamName("renamed-by-owner")
		requireRenamed(t, ctx, RenameNetwork(owner, &RenameNetworkArgs{NewName: ownerName}), network.networkId, ownerName)
		adminName := testTeamName("renamed-by-admin")
		requireRenamed(t, ctx, RenameNetwork(admin, &RenameNetworkArgs{NewName: adminName}), network.networkId, adminName)

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE member_id = $1`, adminMemberId))
		})
		unadopted := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: network.networkId, UserId: network.userId})
		for _, clientSession := range []*session.ClientSession{member, admin, unadopted} {
			requireRenameRefused(t, RenameNetwork(clientSession, &RenameNetworkArgs{NewName: testTeamName("renamed-by-none")}), RenameNetworkRefusalNotOwner)
		}
		if stored := networkNameOf(ctx, network.networkId); stored != adminName {
			t.Fatalf("the network is named %q, want %q", stored, adminName)
		}
	})
}

// A converted network is still one its people sign in to, so a purchase named
// for it is no guest network's: its owner of record has no login method, and its
// first Owner answers for it, as its owner did before. One whose Owner has none
// is a guest's, and so is one whose only person with a login method is no Owner
// or is pending.
func TestTeamConvertedNetworkIsNoGuestNetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "convert-guest")
		if !NetworkHasAnyAuthMethod(ctx, network.networkId) {
			t.Fatal("the personal network has no login method")
		}
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		if HasAnyAuthMethod(ctx, *testNetworkAdminUserId(ctx, network.networkId)) {
			t.Fatal("the owner of record has a login method")
		}
		if !NetworkHasAnyAuthMethod(ctx, network.networkId) {
			t.Fatal("the converted network reads as a guest network")
		}

		// a Member with a login method answers for no team
		_, memberUserId, _, _ := testTeamPersonalNetwork(t, ctx, "convert-guest-member")
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{NetworkId: network.networkId, UserId: memberUserId, Role: NetworkMemberRoleMember})
			server.Raise(err)
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_user_auth_password WHERE user_id = $1`, network.userId))
		})
		if NetworkHasAnyAuthMethod(ctx, network.networkId) {
			t.Fatal("a Member's login method answered for the team")
		}
		// nor a pending Owner, whom nothing admits
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2, pending = true WHERE user_id = $1`, memberUserId, string(NetworkMemberRoleOwner)))
		})
		if NetworkHasAnyAuthMethod(ctx, network.networkId) {
			t.Fatal("a pending Owner's login method answered for the team")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET pending = false WHERE user_id = $1`, memberUserId))
		})
		if !NetworkHasAnyAuthMethod(ctx, network.networkId) {
			t.Fatal("a second Owner's login method did not answer for the team")
		}
		if NetworkHasAnyAuthMethod(ctx, server.NewId()) {
			t.Fatal("a network that does not exist has a login method")
		}
	})
}

// A network whose own devices hold its log becomes no team, since a team's log has to be here and none can move yet: the
// owner is told, and nothing of the network changes.
func TestTeamConversionRefusedWhileTheDevicesHoldTheLog(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		network := newTestConvertNetwork(t, ctx, "convert-at-home")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_acl_head WHERE network_id = $1`, network.networkId))
		})
		result, err := testNetworkTeams(server.NowUtc).convert(&CreateNetworkTeamArgs{}, network.ownerSession(ctx))
		requireTeamConvertRefused(t, result, err, CreateNetworkTeamRefusalOwnStorage)
		if result != nil && result.Error != nil && result.Error.Message != NetworkPlanSaleOwnStorageMessage {
			t.Errorf("the owner reads %q", result.Error.Message)
		}
		if GetNetworkTeam(ctx, network.networkId) != nil {
			t.Error("the refused network is a team")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			if adminUserId, ok := GetNetworkAdminUserIdInTx(tx, ctx, network.networkId); !ok || adminUserId != network.userId {
				t.Errorf("its owner reads %v, %t", adminUserId, ok)
			}
		})
	})
}
