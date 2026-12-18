//go:build sidecar_pending

// Account and Team deletion recheck the authority and store target in the
// transaction that removes the account, after all external work.
package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A real live sign-in to the Team and the exact tuple shown to its member.
func teamRemovalSignIn(t testing.TB, ctx context.Context, userId server.Id, teamId server.Id) (*session.ClientSession, *DeleteNetworkTeamArgs) {
	t.Helper()
	signIn := ResolveNetworkSignIn(ctx, userId, teamId, server.NowUtc())
	if signIn == nil || signIn.MemberId == nil {
		t.Fatal("missing live Team sign-in")
	}
	caller := session.Testing_CreateClientSession(ctx, NewNetworkSignInByJwt(signIn, false))
	t.Cleanup(caller.Cancel)
	return caller, &DeleteNetworkTeamArgs{NetworkId: teamId, NetworkName: signIn.NetworkName, MemberId: *signIn.MemberId}
}

// Hold the Owner's demotion open until the deletion is blocked on it.
// The earlier confirmation cannot authorize a deletion after the demotion.
func TestTeamDeletionWaitsForConcurrentDemotion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		first := newLastOwnerTestPerson(t, ctx, "held-owner")
		second := newLastOwnerTestPerson(t, ctx, "held-second")
		teamId, _ := first.createTeam(t, "held-team")
		second.join(t, ctx, teamId, NetworkMemberRoleOwner, false)
		caller, confirmation := teamRemovalSignIn(t, ctx, first.userId, teamId)
		prepared := PrepareTeamRemoval(caller, confirmation)
		if prepared == nil {
			t.Fatal("confirmed Owner was refused")
		}
		locked := make(chan int32, 1)
		release := make(chan struct{})
		demoted := runPaymentModelTest(func() error {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, confirmation.MemberId, NetworkMemberRoleAdmin))
				locked <- lastOwnerTestBackendPid(ctx, tx)
				select {
				case <-release:
				case <-ctx.Done():
					server.Raise(ctx.Err())
				}
			}, server.TxReadCommitted, server.OptNoRetry())
			return nil
		})
		var blocker int32
		select {
		case blocker = <-locked:
		case <-ctx.Done():
			t.Fatal("demotion did not lock")
		}
		var removal *RemoveNetworkResult
		deleted := runPaymentModelTest(func() error {
			removal = prepared.Remove(ctx, nil, nil)
			return nil
		})
		_, waitErr := waitForLastOwnerLockWaiter(ctx, blocker)
		close(release)
		demoteErr, removeErr := awaitPaymentModelTest(demoted), awaitPaymentModelTest(deleted)
		if waitErr != nil || demoteErr != nil || removeErr != nil {
			t.Fatalf("wait %v demote %v remove %v", waitErr, demoteErr, removeErr)
		}
		if removal.Outcome != RemoveNetworkNotFound || GetNetworkTeam(ctx, teamId) == nil || IsNetworkDeleted(ctx, teamId) ||
			PrepareTeamRemoval(caller, confirmation) != nil {
			t.Fatal("a demoted Owner deleted a Team or kept deletion authority")
		}
	})
}

// Self-deletion checks all Teams, including the one the session came from.
// A changed membership, a new sole ownership or a changed billing target
// after preflight must undo every local effect.
func TestAccountRemovalRechecksEveryTeamAndMembership(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		person := newLastOwnerTestPerson(t, ctx, "handoff")
		other := newLastOwnerTestPerson(t, ctx, "next-owner")
		first, _ := other.createTeam(t, "active-team")
		active := person.join(t, ctx, first, NetworkMemberRoleMember, false)
		second, name := person.createTeam(t, "handoff-team")
		caller, _ := teamRemovalSignIn(t, ctx, person.userId, first)
		prepared := PrepareAccountRemoval(caller)
		if prepared == nil || prepared.LastOwnerTeam(ctx) == nil || prepared.LastOwnerTeam(ctx).NetworkId != second {
			t.Fatal("self preflight missed sole ownership of another Team")
		}
		coOwner := other.join(t, ctx, second, NetworkMemberRoleOwner, false)
		if prepared.LastOwnerTeam(ctx) != nil {
			t.Fatal("a second Owner did not release the account")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, coOwner.MemberId, NetworkMemberRoleAdmin))
		})
		before := person.rows(ctx)
		requireLastOwnerRefusal(t, prepared.Remove(ctx, nil, nil), second, name)
		if person.rows(ctx) != before || IsNetworkDeleted(ctx, person.networkId) {
			t.Fatal("last Owner refusal changed the account")
		}
		testLeaveDeny(ctx, first, active.MemberId)
		person.join(t, ctx, first, NetworkMemberRoleMember, false)
		if PrepareAccountRemoval(caller) != nil || prepared.Remove(ctx, nil, nil).Outcome != RemoveNetworkNotFound {
			t.Fatal("a rejoin revived a confirmation from an earlier membership")
		}
	})
}

// Renaming the Team or changing its signer invalidates a confirmation. A
// scheduler failure must roll back the user, credential and Team rows too.
func TestTeamRemovalRechecksNameAndRollsBack(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		person := newLastOwnerTestPerson(t, ctx, "check-name")
		id, name := person.createTeam(t, "before-name")
		caller, confirmation := teamRemovalSignIn(t, ctx, person.userId, id)
		target := PrepareTeamRemoval(caller, confirmation)
		if target == nil {
			t.Fatal("missing confirmed Team")
		}
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network SET network_name = $2 WHERE network_id = $1`, id, "after-"+name))
		})
		if target.Remove(ctx, nil, nil).Outcome != RemoveNetworkNotFound || PrepareTeamRemoval(caller, confirmation) != nil {
			t.Fatal("the old Team name still authorized deletion")
		}
		confirmation.NetworkName = "after-" + name
		target = PrepareTeamRemoval(caller, confirmation)
		if target == nil {
			t.Fatal("new name did not match")
		}
		before := person.rows(ctx)
		sentinel := errors.New("synthetic task rollback")
		triggered := false
		failure := server.HandleError(func() {
			target.Remove(ctx, nil, func(tx server.PgTx, deleted *DeletedNetwork, addresses map[string]bool) {
				triggered = true
				server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_member WHERE network_id = $1`, id))
				panic(sentinel)
			})
		})
		if failure == nil || !triggered || person.rows(ctx) != before || IsNetworkDeleted(ctx, id) || GetNetworkTeam(ctx, id) == nil {
			t.Fatalf("cleanup rollback failed: %v", failure)
		}
		if err := session.ValidateByJwtState(ctx, caller.ByJwt, false); err != nil {
			t.Fatalf("rollback invalidated the signer: %v", err)
		}
	})
}

// The old owner's membership keys and devices are revoked. Bounded cleanup
// runs against this person's rows only. The active Team survives intact.
func TestConvertedAccountRemovalRevokesOnlyThePerson(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		network := newTestConvertNetwork(t, ctx, "only-person")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		otherUserId, _, _ := testLeaveJoin(t, ctx, network.networkId, "peer", NetworkMemberRoleOwner)
		caller, _ := teamRemovalSignIn(t, ctx, network.userId, network.networkId)
		target := PrepareAccountRemoval(caller)
		if target == nil || target.StoreSession(caller) != nil || target.LastOwnerTeam(ctx) != nil {
			t.Fatal("an account without a personal network acquired a store target")
		}
		// A code belonging to the person in a held Team outlives removal
		// until the Team's hold expires. It cannot authenticate a gone user.
		codeId := insertTestApiKeyAuthCode(t, ctx, network.networkId, network.userId, server.NewId())
		now := server.NowUtc()
		expires := now.AddDate(0, 0, 1)
		testRetentionHold(t, ctx, network.networkId, now, expires)
		lateId := insertTestApiKeyAuthCode(t, ctx, network.networkId, network.userId, server.NewId())
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE auth_code SET create_time = $2 WHERE auth_code_id = $1`, lateId, now.Add(time.Minute)))
		})
		var cleanup *DeletedNetwork
		result := target.Remove(ctx, nil, func(tx server.PgTx, deleted *DeletedNetwork, addresses map[string]bool) {
			cleanup = deleted
		})
		if result.Outcome != RemoveNetworkRemoved || !result.UserAuths[network.userAuth] || cleanup == nil || !cleanup.UserOnly ||
			cleanup.NetworkId != (server.Id{}) || len(cleanup.UserIds) != 1 || cleanup.UserIds[0] != network.userId {
			t.Fatalf("user-only result %+v cleanup %+v", result, cleanup)
		}
		if testApiKeyExists(t, ctx, network.legacyApiKeyId) || testApiKeyExists(t, ctx, network.ownedApiKeyId) ||
			testTeamCount(ctx, `SELECT count(*) FROM network_auth_key WHERE auth_key_id = $1`, network.authKeyId) != 0 ||
			testTeamCount(ctx, `SELECT count(*) FROM network_user WHERE user_id = $1`, network.userId) != 0 ||
			len(testLeaveOwnedNetworks(ctx, network.userId)) != 0 {
			t.Fatal("removed person's user, API keys, auth key or fallback survived")
		}
		settings := DefaultDeletedNetworkCleanupSettings()
		settings.RowBatchCount = 1
		if run := RemoveDeletedNetworkData(ctx, cleanup, now.Add(2*time.Minute), settings); run.Complete || run.NextClientDueTime == nil {
			t.Fatalf("account cleanup ignored the Team's hold: %+v", run)
		}
		if codes, roles := countTestAuthCodeRows(t, ctx, lateId); codes != 0 || roles != 0 {
			t.Fatal("a Team hold kept a code created after placement")
		}
		if codes, roles := countTestAuthCodeRows(t, ctx, codeId); codes != 1 || roles != 1 {
			t.Fatal("held authentication evidence was swept")
		}
		if run := RemoveDeletedNetworkData(ctx, cleanup, expires.Add(time.Minute), settings); !run.Complete {
			t.Fatalf("bounded account cleanup did not finish: %+v", run)
		}
		if codes, roles := countTestAuthCodeRows(t, ctx, codeId); codes != 0 || roles != 0 {
			t.Fatal("expired hold prevented final account cleanup")
		}
		if IsNetworkDeleted(ctx, network.networkId) || GetNetworkTeam(ctx, network.networkId) == nil ||
			GetNetworkMemberOfUser(ctx, network.networkId, otherUserId) == nil ||
			testTeamCount(ctx, `SELECT count(*) FROM network_client WHERE client_id = $1 AND active`, network.taggedClientId) != 1 {
			t.Fatal("user cleanup removed the Team, another Owner or a tagged agent")
		}
	})
}

// Block an invitation acceptance at the account row while deletion holds
// it. A client that authenticated before removal must not join a Team after
// removal or consume an invite. The same preflight may never remove twice.
func TestAccountRemovalWaitsOutConcurrentJoin(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		team := newInviteFixture(t)
		id, userId, email, caller := testTeamPersonalNetwork(t, ctx, "closing")
		created := team.invite(t, email, NetworkMemberRoleMember)
		prepared := PrepareAccountRemoval(caller)
		if prepared == nil {
			t.Fatal("personal sign-in was refused")
		}
		locked := make(chan int32, 1)
		release := make(chan struct{})
		var result *RemoveNetworkResult
		closed := runPaymentModelTest(func() error {
			result = prepared.Remove(ctx, nil, func(tx server.PgTx, deleted *DeletedNetwork, addresses map[string]bool) {
				select {
				case locked <- lastOwnerTestBackendPid(ctx, tx):
				case <-ctx.Done():
					server.Raise(ctx.Err())
				}
				select {
				case <-release:
				case <-ctx.Done():
					server.Raise(ctx.Err())
				}
			})
			return nil
		})
		var blocker int32
		select {
		case blocker = <-locked:
		case err := <-closed:
			t.Fatalf("closed before the scheduler: %v", err)
		case <-ctx.Done():
			t.Fatal("deletion did not lock the person")
		}
		var accepted *AcceptNetworkMemberInviteResult
		joined := runPaymentModelTest(func() error {
			var err error
			accepted, err = team.invites.accept(&AcceptNetworkMemberInviteArgs{InviteBearer: created.InviteBearer}, caller)
			return err
		})
		_, waitErr := waitForLastOwnerLockWaiter(ctx, blocker)
		close(release)
		closeErr, joinErr := awaitPaymentModelTest(closed), awaitPaymentModelTest(joined)
		if waitErr != nil || closeErr != nil || joinErr != nil {
			t.Fatalf("wait %v remove %v join %v", waitErr, closeErr, joinErr)
		}
		found, _, _, _ := team.inviteRow(t, *created.InviteId)
		if !found || accepted == nil || accepted.Error == nil || GetNetworkMemberOfUser(ctx, team.teamNetworkId, userId) != nil {
			t.Fatal("a completed account deletion allowed a pending invitation to be spent")
		}
		if result.Outcome != RemoveNetworkRemoved || !IsNetworkDeleted(ctx, id) || prepared.Remove(ctx, nil, nil).Outcome != RemoveNetworkNotFound {
			t.Fatal("the account was not removed exactly once")
		}
	})
}
