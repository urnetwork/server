//go:build sidecar_pending

// Read the real placement and deletion parts on an isolated Team. The
// object store, users, keys and identity provider are synthetic.
package model

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
)

// Placement and deletion through the public model paths. Membership and
// IdP details change after placement. Other members' keys, newer records
// and reusable credentials must never enter this deletion's parts.
func TestHeldTeamAccountRemovalSnapshotsOnlyProvenMetadata(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		newTestLegalHoldStore(t)
		SetAbuseHoldSoftStateSource(&testHoldSoftStateSource{})
		defer SetAbuseHoldSoftStateSource(nil)
		network := newTestConvertNetwork(t, ctx, "held-member")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		id, user := network.networkId, network.userId
		caller, confirm := teamRemovalSignIn(t, ctx, user, id)
		target := PrepareAccountRemoval(caller)
		if target == nil {
			t.Fatal("missing authorized sign-in")
		}
		oldCode := insertTestApiKeyAuthCode(t, ctx, id, user, network.ownedApiKeyId)
		idpId := server.NewId()
		var caseId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			caseId, _, err = OpenAbuseCaseInTx(ctx, tx, &AbuseCaseArgs{
				NetworkId: &id, Category: AbuseCategoryOther,
				Target:        AbuseTarget{Kind: AbuseTargetKindNetwork, Name: id.String()},
				ReporterClass: AbuseReporterClassLawEnforcement, JoinKind: AbuseJoinKindNetwork, JoinKey: id.String(),
			}, server.NowUtc(), DefaultAbuseSettings())
			server.Raise(err)
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO network_idp (idp_id, network_id, issuer, client_id, client_auth)
				VALUES ($1, $2, 'https://issuer.invalid', 'synthetic', 'none')
			`, idpId, id))
			server.Raise(LinkIdpIdentityInTx(ctx, tx, idpId, "original-subject", user))
		})
		placed := server.NowUtc().Add(time.Second).Truncate(time.Millisecond)
		hold, created, err := PlaceLegalHold(ctx, &LegalHoldArgs{NetworkId: id, CaseId: caseId, Kind: sidecar.HoldKindPreserve2703f}, placed, nil)
		if err != nil || !created || hold == nil {
			t.Fatalf("placement failed: %v", err)
		}
		settings := DefaultAbuseHoldCopySettings()
		if complete, err := RunAbuseHoldCopy(ctx, id, caseId, placed, time.Now().Add(time.Minute), settings); !complete || err != nil {
			t.Fatalf("placement did not complete: %v", err)
		}
		parts := func() int {
			return testTeamCount(ctx, `SELECT COUNT(*) FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2`, id, caseId)
		}
		before := parts()
		if target.Remove(ctx, nil, nil).Outcome != RemoveNetworkLastTeamOwner || parts() != before {
			t.Fatal("the last Owner refusal wrote a deletion copy")
		}
		peer, _, _ := testLeaveJoin(t, ctx, id, "survivor", NetworkMemberRoleOwner)
		peerKey, lateKey := server.NewId(), server.NewId()
		lateCode := insertTestApiKeyAuthCode(t, ctx, id, user, network.ownedApiKeyId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO account_api_key (api_key_id, network_id, api_key, creator_user_id, create_time)
				VALUES ($1, $2, $3, $4, $5), ($6, $2, $7, $8, $9)
			`, peerKey, id, "peer-"+peerKey.String(), peer, placed.Add(-time.Hour), lateKey, "late-"+lateKey.String(), user, placed.Add(time.Minute)))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE auth_code SET create_time = $2 WHERE auth_code_id = $1`, lateCode, placed.Add(time.Minute)))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO auth_code_role (auth_code_id, role) VALUES ($1, 'added-later')`, oldCode))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_member SET role = $2 WHERE member_id = $1`, confirm.MemberId, NetworkMemberRoleMember))
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_idp_identity SET sub = 'changed-subject' WHERE idp_id = $1`, idpId))
		})

		failure := errors.New("synthetic rollback")
		rolledBack := server.HandleError(func() {
			server.Tx(ctx, func(tx server.PgTx) {
				copyHeldMemberKeysInTx(ctx, tx, &NetworkMember{NetworkId: id, UserId: user, MemberId: confirm.MemberId}, placed)
				panic(failure)
			}, server.OptNoRetry())
		})
		if rolledBack == nil || parts() != before || !testApiKeyExists(t, ctx, network.ownedApiKeyId) {
			t.Fatal("aborted revocation leaked a copy or changed credentials")
		}
		if target.Remove(ctx, nil, nil).Outcome != RemoveNetworkRemoved || !testApiKeyExists(t, ctx, peerKey) ||
			testApiKeyExists(t, ctx, lateKey) || testApiKeyExists(t, ctx, network.ownedApiKeyId) {
			t.Fatal("the affected member's keys were not revoked in isolation")
		}
		for _, code := range []server.Id{oldCode, lateCode} {
			if codes, roles := countTestAuthCodeRows(t, ctx, code); codes != 0 || roles != 0 {
				t.Fatal("a credential descended from a revoked key survived")
			}
		}
		copied := heldMemberRows(t, ctx, id, caseId)
		if len(copied["network_member"]) != 1 || !strings.Contains(copied["network_member"][0], string(NetworkMemberRoleOwner)) ||
			len(copied["network_idp_identity"]) != 1 || !strings.Contains(copied["network_idp_identity"][0], "original-subject") {
			t.Fatal("a later membership or Team identity supplanted the placement data")
		}
		if len(copied["network_auth_key"]) != 1 || len(copied["account_api_key"]) != 2 ||
			len(copied["auth_code"]) != 1 || !strings.Contains(copied["auth_code"][0], oldCode.String()) ||
			len(copied["auth_code_role"]) != 1 || !strings.Contains(copied["auth_code_role"][0], "synthetic") {
			t.Fatal("the issuance metadata did not match the keys and code at placement")
		}
		for _, rows := range copied {
			for _, row := range rows {
				for _, forbidden := range []string{lateCode.String(), lateKey.String(), peerKey.String(), "added-later", "changed-subject", "synthetic-code-", "convert-owned-", "convert-legacy-"} {
					if strings.Contains(row, forbidden) {
						t.Fatal("the copy contained unrelated or reusable credential data")
					}
				}
			}
		}
	})
}

// The statements a transaction runs, in order.
type recordingTx struct {
	server.PgTx
	statements []string
}

func (self *recordingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	self.statements = append(self.statements, sql)
	return self.PgTx.Exec(ctx, sql, args...)
}

func (self *recordingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	self.statements = append(self.statements, sql)
	return self.PgTx.Query(ctx, sql, args...)
}

func (self *recordingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	self.statements = append(self.statements, sql)
	return self.PgTx.QueryRow(ctx, sql, args...)
}

// A denial keeps for the hold what an account's deletion keeps, and nobody can
// tell from it that there is a hold: with none, with one, for a member who came
// after it and for one whose keys all did, the same statements run and the
// denial answers the same.
func TestADenialKeepsAHoldsMetadataAndDoesNotTellOfIt(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		_, restore := Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		newTestLegalHoldStore(t)
		network := newTestConvertNetwork(t, ctx, "held-denial")
		network.convert(t, ctx, testNetworkTeams(server.NowUtc))
		id := network.networkId
		// as every way into a team does it: the log's event says since when they are a member, and the hold asks it
		join := func(label string) (userId server.Id, memberId server.Id) {
			userId, _, memberId = testLeaveJoin(t, ctx, id, label, NetworkMemberRoleMember)
			server.Tx(ctx, func(tx server.PgTx) {
				AddAdminEventInTx(ctx, tx, &AdminEvent{
					NetworkId: id, ActorKind: AdminEventActorUser, ActorId: &userId, Action: AdminEventActionMemberAdd,
					TargetKind: AdminEventTargetMember, TargetId: &memberId, Result: AdminEventResultOk,
				})
			})
			return
		}
		freeUser, freeMember := join("held-free")
		heldUser, heldMember := join("held-held")
		newKeysUser, newKeysMember := join("held-new-keys")
		loggedUser, loggedMember := join("held-logged")
		// after they all joined, however long that took: the hold keeps what is of members of its time
		placed := server.NowUtc().Add(time.Second).Truncate(time.Millisecond)
		addKey := func(userId server.Id, createTime time.Time) server.Id {
			keyId := server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO account_api_key (api_key_id, network_id, api_key, creator_user_id, create_time)
					VALUES ($1, $2, $3, $4, $5)
				`, keyId, id, "held-"+keyId.String(), userId, createTime))
			})
			return keyId
		}
		statementsOf := func(userId server.Id, memberId server.Id) (statements []string) {
			rollback := errors.New("synthetic rollback")
			server.HandleError(func() {
				server.Tx(ctx, func(tx server.PgTx) {
					recording := &recordingTx{PgTx: tx}
					copyHeldMemberKeysInTx(ctx, recording, &NetworkMember{NetworkId: id, UserId: userId, MemberId: memberId}, placed)
					statements = recording.statements
					panic(rollback)
				}, server.OptNoRetry())
			})
			return
		}
		deny := func(memberId server.Id) *NetworkMemberDenied {
			denied := denyTestMember(t, ctx, id, memberId, newTestMemberRemovalEvent(id, memberId))
			// what differs between any two people
			denied.Member, denied.DeletedApiKeys = nil, make([]*PublicAccountApiKey, len(denied.DeletedApiKeys))
			return denied
		}

		addKey(freeUser, placed.Add(-time.Hour))
		heldKey := addKey(heldUser, placed.Add(-time.Hour))
		addKey(newKeysUser, placed.Add(time.Minute))
		loggedKey := addKey(loggedUser, placed.Add(-time.Hour))
		none := statementsOf(freeUser, freeMember)
		answerNone := deny(freeMember)
		if len(none) == 0 || len(answerNone.DeletedApiKeys) != 1 {
			t.Fatalf("with no hold: %d statements, %d keys ended", len(none), len(answerNone.DeletedApiKeys))
		}

		var caseId server.Id
		server.Tx(ctx, func(tx server.PgTx) {
			var err error
			caseId, _, err = OpenAbuseCaseInTx(ctx, tx, &AbuseCaseArgs{
				NetworkId: &id, Category: AbuseCategoryOther,
				Target:        AbuseTarget{Kind: AbuseTargetKindNetwork, Name: id.String()},
				ReporterClass: AbuseReporterClassLawEnforcement, JoinKind: AbuseJoinKindNetwork, JoinKey: id.String(),
			}, server.NowUtc(), DefaultAbuseSettings())
			server.Raise(err)
		})
		if hold, created, err := PlaceLegalHold(ctx, &LegalHoldArgs{NetworkId: id, CaseId: caseId, Kind: sidecar.HoldKindPreserve2703f}, placed, nil); err != nil || !created || hold == nil {
			t.Fatalf("placement failed: %v", err)
		}
		if complete, err := RunAbuseHoldCopy(ctx, id, caseId, placed, time.Now().Add(time.Minute), DefaultAbuseHoldCopySettings()); !complete || err != nil {
			t.Fatalf("placement did not complete: %v", err)
		}
		lateUser, lateMember := join("held-late")
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE network_admin_event SET event_time = $3 WHERE network_id = $1 AND action = $4 AND target_id = $2
			`, id, lateMember, placed.Add(time.Minute), AdminEventActionMemberAdd))
		})
		addKey(lateUser, placed.Add(time.Minute))

		for label, member := range map[string]struct{ userId, memberId server.Id }{
			"a member of the hold's time":      {heldUser, heldMember},
			"one whose keys are newer than it": {newKeysUser, newKeysMember},
			"one who came after it":            {lateUser, lateMember},
		} {
			if statements := statementsOf(member.userId, member.memberId); !slices.Equal(statements, none) {
				t.Errorf("%s: %d statements, %d with no hold, or other ones", label, len(statements), len(none))
			}
			if answer := deny(member.memberId); !reflect.DeepEqual(answer, answerNone) {
				t.Errorf("%s: the denial answered %+v, %+v with no hold", label, answer, answerNone)
			}
		}
		copied := heldMemberRows(t, ctx, id, caseId)
		if rows := copied["account_api_key"]; len(rows) != 1 || !strings.Contains(rows[0], heldKey.String()) {
			t.Fatalf("the denials kept %d API keys' metadata, want the one key that is as old as the hold", len(rows))
		}

		// a member whom the log removes with no denial before it
		server.Tx(ctx, func(tx server.PgTx) {
			server.Raise(removeConfigMemberInTx(ctx, tx, id, loggedMember, server.NowUtc(), newTestMemberRemovalEvent(id, loggedMember)))
		})
		copied = heldMemberRows(t, ctx, id, caseId)
		if rows := copied["account_api_key"]; len(rows) != 2 || !strings.Contains(rows[1], loggedKey.String()) {
			t.Fatalf("with the log's removal the hold keeps %d API keys' metadata, want both", len(rows))
		}
	})
}

// Decode only Team placement or deletion rows. No secret, verifier or
// personal authentication method is eligible to be in their header.
func heldMemberRows(t testing.TB, ctx context.Context, networkId, caseId server.Id) map[string][]string {
	t.Helper()
	copied := map[string][]string{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `SELECT copied_rows FROM abuse_legal_hold WHERE network_id = $1 AND case_id = $2 AND part > 0 ORDER BY part`, networkId, caseId)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var raw []byte
				server.Raise(rows.Scan(&raw))
				header, lines, err := ReadHoldCopyPart(raw, DefaultAbuseHoldCopySettings())
				server.Raise(err)
				if header.Kind != HoldCopyPartKindDeletion && header.Table != "network_member" && header.Table != "network_idp_identity" {
					continue
				}
				if strings.HasPrefix(header.Table, "network_user") {
					t.Error("a personal sign-in was copied into the Team's hold")
				}
				for _, name := range []string{"secret_sha256", "api_key", "auth_code", "remaining_uses", "use_count", "password"} {
					if slices.Contains(header.Columns, name) {
						t.Errorf("ineligible field %s", name)
					}
				}
				for _, line := range lines {
					copied[header.Table] = append(copied[header.Table], string(line))
				}
			}
		})
	})
	return copied
}
