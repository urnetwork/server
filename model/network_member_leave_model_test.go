//go:build sidecar_pending

package model

// The network a person is given when the end of a membership leaves it with none
// to sign in to (owner decision 854, QD-1722), which needs MG6: who is given one,
// by each act that ends a membership, and what it holds.

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The networks userId owns, in network_id order.
func testLeaveOwnedNetworks(ctx context.Context, userId server.Id) (networkIds []server.Id) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT network_id FROM network WHERE admin_user_id = $1 ORDER BY network_id`, userId)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// The member's removal, as POST /network/member-remove makes it.
func testLeaveDeny(ctx context.Context, networkId server.Id, memberId server.Id) {
	server.Tx(ctx, func(tx server.PgTx) {
		_, err := DenyNetworkMemberInTx(ctx, tx, &NetworkMemberDenial{
			NetworkId: networkId,
			MemberId:  memberId,
			Time:      server.NowUtc(),
			Event: &AdminEvent{
				NetworkId:  networkId,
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
}

// Adds a member that keeps a personal network of its own.
func testLeaveJoin(t testing.TB, ctx context.Context, networkId server.Id, label string, role NetworkMemberRole) (userId server.Id, personalNetworkId server.Id, memberId server.Id) {
	t.Helper()
	personalNetworkId, userId, _, _ = testTeamPersonalNetwork(t, ctx, label)
	server.Tx(ctx, func(tx server.PgTx) {
		member, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{NetworkId: networkId, UserId: userId, Role: role})
		server.Raise(err)
		memberId = member.MemberId
	})
	return
}

// The first Owner of a converted network, removed by another Owner, is given a
// new personal network of its own: empty, with a server's name, a referral
// code, its name's search entry and its created event, and nothing of the team.
// Its password and seed phrase sign in there as its owner, where they signed in
// to the team, whose every earlier credential of it is refused. Its email is
// still its own.
func TestRemovedFirstOwnerIsGivenANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "leave-first")
		created := network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		earlier, err := session.ParseByJwt(ctx, created.ByJwt)
		if err != nil {
			t.Fatal(err)
		}
		seedphrase, err := GenerateSeedphrase(ctx, network.userId)
		if err != nil {
			t.Fatal(err)
		}
		testLeaveJoin(t, ctx, network.networkId, "leave-first-owner", NetworkMemberRoleOwner)
		if owned := testLeaveOwnedNetworks(ctx, network.userId); len(owned) != 0 {
			t.Fatalf("a converted network's first Owner owns %v", owned)
		}
		teamBefore := network.kept(ctx)

		testLeaveDeny(ctx, network.networkId, network.userId)
		owned := testLeaveOwnedNetworks(ctx, network.userId)
		if len(owned) != 1 || owned[0] == network.networkId {
			t.Fatalf("the removed first Owner owns %v", owned)
		}
		given := owned[0]
		name := networkNameOf(ctx, given)
		if validated, err := ValidateNetworkName(name); err != nil || validated != name || !strings.HasPrefix(name, networkMemberLeaveNamePrefix) {
			t.Fatalf("the given network is named %q: %v", name, err)
		}
		if err := sidecar.ValidateDnsName(name); err != nil {
			t.Fatalf("the given network's name %q is no label: %v", name, err)
		}
		for table, want := range map[string]int{
			"network_referral_code": 1,
			"network_client":        0,
			"network_member":        0,
			"network_team":          0,
			"network_acl_head":      0,
			"network_dns_zone":      0,
			"dns_label":             0,
			"sidecar_identity":      0,
			"network_auth_key":      0,
			"account_api_key":       0,
		} {
			if count := testTeamCount(ctx, `SELECT count(*) FROM `+table+` WHERE network_id = $1`, given); count != want {
				t.Errorf("the given network holds %d rows of %s, want %d", count, table, want)
			}
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM audit_network_event WHERE network_id = $1 AND event_type = $2`, given, string(AuditEventTypeNetworkCreated)); count != 1 {
			t.Fatalf("the given network has %d created events", count)
		}
		// the team keeps its own: only its members' rows and the person's
		// untagged clients changed
		for _, line := range teamBefore {
			if !strings.HasPrefix(line, "client ") && !strings.HasPrefix(line, "auth key ") && !strings.HasPrefix(line, "api key ") &&
				!slices.Contains(network.kept(ctx), line) {
				t.Fatalf("the removal changed the team's %q", line)
			}
		}

		for _, signIn := range []func() string{
			func() string {
				result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
				if err != nil || result.Network == nil || result.Network.ByJwt == nil {
					t.Fatalf("the password sign-in: %v %+v", err, result)
				}
				return *result.Network.ByJwt
			},
			func() string {
				result, err := LoginWithSeedphrase(ctx, seedphrase)
				if err != nil {
					t.Fatalf("the seed phrase sign-in: %v", err)
				}
				return result.ByJwt
			},
		} {
			byJwt, err := session.ParseByJwt(ctx, signIn())
			if err != nil || byJwt.NetworkId != given || byJwt.UserId != network.userId || byJwt.MemberId != nil {
				t.Fatalf("the sign-in's credential is %+v: %v", byJwt, err)
			}
			if err := session.ValidateByJwtState(ctx, byJwt, false); err != nil || byJwt.MemberId != nil {
				t.Fatalf("the sign-in's credential checks as %+v: %v", byJwt, err)
			}
		}
		for _, byJwt := range []*session.ByJwt{earlier, {NetworkId: network.networkId, UserId: network.userId, CreateTime: earlier.CreateTime}} {
			if err := session.ValidateByJwtState(ctx, byJwt, false); !errors.Is(err, session.ErrByJwtInactive) {
				t.Fatalf("a credential of the team passed after the removal: %v", err)
			}
		}
		if user := GetNetworkUser(ctx, network.userId); user == nil || user.NetworkName != name {
			t.Fatalf("the account reads %+v", user)
		}

		// the given network is the person's own in every way: it converts in its
		// turn, and no credential of the first team passes there
		again, err := testNetworkTeams(server.NowUtc).convert(&CreateNetworkTeamArgs{}, session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: given, UserId: network.userId}))
		if err != nil || again.Error != nil || *again.NetworkId != given || *again.MemberId != network.userId {
			t.Fatalf("the given network's conversion: %v %v", err, again)
		}
		session.Testing_ForgetStateRefusals()
		if err := session.ValidateByJwtState(ctx, earlier, false); !errors.Is(err, session.ErrByJwtInactive) {
			t.Fatalf("the first team's credential passed once its owner converted another network: %v", err)
		}
	})
}

// A member that keeps a personal network is given nothing by any act, and
// neither is a member whose user is gone; a person that is still a member of
// another team, but owns no network, is given one, since its sign-ins would
// find none.
func TestALeaverIsGivenANetworkOnlyWithNone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "leave-none")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		joinedUserId, joinedNetworkId, joinedMemberId := testLeaveJoin(t, ctx, network.networkId, "leave-none-joined", NetworkMemberRoleAdmin)
		testLeaveDeny(ctx, network.networkId, joinedMemberId)
		if owned := testLeaveOwnedNetworks(ctx, joinedUserId); !slices.Equal(owned, []server.Id{joinedNetworkId}) {
			t.Fatalf("a member with a personal network owns %v after its removal", owned)
		}

		// a member whose user row is gone
		var goneMemberId server.Id
		goneUserId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			member, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{NetworkId: network.networkId, UserId: goneUserId, Role: NetworkMemberRoleMember})
			server.Raise(err)
			goneMemberId = member.MemberId
		})
		testLeaveDeny(ctx, network.networkId, goneMemberId)
		if owned := testLeaveOwnedNetworks(ctx, goneUserId); len(owned) != 0 {
			t.Fatalf("a user that is gone was given %v", owned)
		}

		// the first Owner, still a member of another team
		other := newTestConvertNetwork(t, ctx, "leave-none-other")
		other.convert(t, ctx, testNetworkTeams(server.NowUtc))
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := AddNetworkMemberInTx(ctx, tx, &AddNetworkMemberArgs{NetworkId: other.networkId, UserId: network.userId, Role: NetworkMemberRoleMember})
			server.Raise(err)
		})
		testLeaveDeny(ctx, network.networkId, network.userId)
		owned := testLeaveOwnedNetworks(ctx, network.userId)
		if len(owned) != 1 {
			t.Fatalf("a person in another team, with no network of its own, owns %v after its removal", owned)
		}
		// a second end of a membership finds that network and makes none
		otherMember := func() (memberId server.Id) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT member_id FROM network_member WHERE network_id = $1 AND user_id = $2`, other.networkId, network.userId).Scan(&memberId))
			})
			return
		}()
		testLeaveDeny(ctx, other.networkId, otherMember)
		if after := testLeaveOwnedNetworks(ctx, network.userId); !slices.Equal(after, owned) {
			t.Fatalf("a second removal left the person owning %v, want %v", after, owned)
		}
	})
}

// A MemberRevoke in the config log gives the first Owner a network as the
// server's own removal does, and once the server denied the member, the log's
// later MemberRevoke gives nothing more.
func TestALogsMemberRevokeGivesANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		revoke := func(network *testConvertNetwork) {
			server.Tx(ctx, func(tx server.PgTx) {
				memberId := network.userId
				server.Raise(removeConfigMemberInTx(ctx, tx, network.networkId, network.userId, server.NowUtc(), &AdminEvent{
					NetworkId:  network.networkId,
					ActorKind:  AdminEventActorSystem,
					Action:     AdminEventActionMemberRemove,
					TargetKind: AdminEventTargetMember,
					TargetId:   &memberId,
					Result:     AdminEventResultOk,
				}))
			})
		}
		network := newTestConvertNetwork(t, ctx, "leave-revoke")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		testLeaveJoin(t, ctx, network.networkId, "leave-revoke-owner", NetworkMemberRoleOwner)
		revoke(network)
		owned := testLeaveOwnedNetworks(ctx, network.userId)
		if len(owned) != 1 || owned[0] == network.networkId {
			t.Fatalf("the revoked first Owner owns %v", owned)
		}

		denied := newTestConvertNetwork(t, ctx, "leave-denied")
		denied.convert(t, ctx, testNetworkTeams(server.NowUtc))
		testLeaveJoin(t, ctx, denied.networkId, "leave-denied-owner", NetworkMemberRoleOwner)
		testLeaveDeny(ctx, denied.networkId, denied.userId)
		owned = testLeaveOwnedNetworks(ctx, denied.userId)
		revoke(denied)
		if after := testLeaveOwnedNetworks(ctx, denied.userId); len(owned) != 1 || !slices.Equal(after, owned) {
			t.Fatalf("the log's revoke after the denial left the person owning %v, want %v", after, owned)
		}
	})
}

// A team's deletion gives its first Owner, and no member that keeps a personal
// network, a new one; the owner of record goes with the team.
func TestATeamsDeletionGivesItsFirstOwnerANetwork(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "leave-deleted")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		joinedUserId, joinedNetworkId, _ := testLeaveJoin(t, ctx, network.networkId, "leave-deleted-joined", NetworkMemberRoleMember)
		ownerOfRecordUserId := *testNetworkAdminUserId(ctx, network.networkId)

		if removed, _ := RemoveNetwork(ctx, network.networkId, nil); !removed {
			t.Fatal("the team was not deleted")
		}
		owned := testLeaveOwnedNetworks(ctx, network.userId)
		if len(owned) != 1 || owned[0] == network.networkId {
			t.Fatalf("the deleted team's first Owner owns %v", owned)
		}
		if owned := testLeaveOwnedNetworks(ctx, joinedUserId); !slices.Equal(owned, []server.Id{joinedNetworkId}) {
			t.Fatalf("the deleted team's other member owns %v", owned)
		}
		if owned := testLeaveOwnedNetworks(ctx, ownerOfRecordUserId); len(owned) != 0 {
			t.Fatalf("the owner of record owns %v", owned)
		}
		if count := testTeamCount(ctx, `SELECT count(*) FROM network_user WHERE user_id = $1`, ownerOfRecordUserId); count != 0 {
			t.Fatal("the owner of record outlived its team")
		}
		// the person signs in there
		result, err := AuthLoginWithPassword(AuthLoginWithPasswordArgs{UserAuth: network.userAuth, Password: "password"}, session.Testing_CreateClientSession(ctx, nil))
		if err != nil || result.Network == nil || result.Network.ByJwt == nil {
			t.Fatalf("the sign-in after the team's deletion: %v %+v", err, result)
		}
		if byJwt, err := session.ParseByJwt(ctx, *result.Network.ByJwt); err != nil || byJwt.NetworkId != owned[0] {
			t.Fatalf("the sign-in's credential is %+v: %v", byJwt, err)
		}
	})
}

// A name that is held is passed over for the next, and when every name tried is
// held the act fails whole: the membership stays.
func TestAGivenNetworksNameIsFree(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		_, userId, _, _ := testTeamPersonalNetwork(t, ctx, "leave-name")
		server.Tx(ctx, func(tx server.PgTx) {
			// the user as a removal leaves a first Owner, owning none
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network WHERE admin_user_id = $1`, userId))
		})
		heldSuffix := []byte{1, 2, 3, 4, 5, 6, 7, 8}
		freeSuffix := []byte{8, 7, 6, 5, 4, 3, 2, 1}
		heldName := networkMemberLeaveNamePrefix + hex.EncodeToString(heldSuffix)
		Testing_CreateNetwork(ctx, server.NewId(), heldName, server.NewId())

		leave := newNetworkMemberLeave()
		tried := 0
		leave.random = func(b []byte) error {
			copy(b, heldSuffix)
			tried++
			return nil
		}
		raised, _ := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				tried = 0
				leave.keepInTx(ctx, tx, userId, server.NowUtc())
			})
		}).(error)
		if !errors.Is(raised, errNetworkMemberLeaveName) || tried != leave.settings.NameTryCount {
			t.Fatalf("%d held names answered %v", tried, raised)
		}
		if owned := testLeaveOwnedNetworks(ctx, userId); len(owned) != 0 {
			t.Fatalf("a failed try left the person owning %v", owned)
		}

		tried = 0
		leave.random = func(b []byte) error {
			if tried == 0 {
				copy(b, heldSuffix)
			} else {
				copy(b, freeSuffix)
			}
			tried++
			return nil
		}
		var given *server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			tried = 0
			given = leave.keepInTx(ctx, tx, userId, server.NowUtc())
		})
		if given == nil || networkNameOf(ctx, *given) != networkMemberLeaveNamePrefix+hex.EncodeToString(freeSuffix) || tried != 2 {
			t.Fatalf("after %d tries the given network is %v", tried, given)
		}
	})
}
