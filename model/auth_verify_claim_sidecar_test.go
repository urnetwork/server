//go:build sidecar_pending

package model

// A take-over ends the sidecar's keys with every other credential made before it (auth_verify_claim_sidecar.go), on
// Postgres with MG0 and MG1.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// A sign-up handed to the verifier of its address keeps no auth key its claimant made, a pre-approved one among them:
// each is gone and enrolls nothing. Nor does a deleted API key leave an auth code of its own. Each key ended records
// one admin event, of the system, and the auth keys owe one notice. Another network's key enrolls on, and so does one
// the verifier makes.
func TestATakenOverSignUpKeepsNoKeyOfItsClaimants(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		userAuth := emailClaimTestAddress("handover-keys")
		networkId, userId := emailClaimSignUp(t, ctx, emailClaimTestSession(ctx, 1, nil), userAuth, "claimant-password")

		before := session.NewByJwt(networkId, userId, "handover-keys", false, false)
		_, err := session.MintNetworkSession(ctx, before, "password")
		server.Raise(err)
		claimant := emailClaimTestSession(ctx, 2, before)
		untagged := createTestAuthKey(t, claimant, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 4}, now)
		preApproved := createTestAuthKey(t, claimant, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 4, PreApproved: true}, now)
		apiKey, err := CreateApiKey(&CreateApiKeyArgs{Name: "before"}, claimant)
		if err != nil || apiKey.Error != nil {
			t.Fatalf("api key: %+v %v", apiKey, err)
		}
		authCodeId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO auth_code (auth_code_id, network_id, user_id, auth_code, create_time, end_time, uses, remaining_uses, api_key_id)
					VALUES ($1, $2, $3, $4, $5, $6, 1, 1, $7)
				`,
				authCodeId, networkId, userId, "synthetic-"+authCodeId.String(), now, now.Add(time.Hour), apiKey.Id,
			))
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO auth_code_role (auth_code_id, role) VALUES ($1, 'synthetic')`, authCodeId))
		})
		if _, err := consumeTestAuthKey(ctx, untagged.AuthKey, now); err != nil {
			t.Fatalf("the claimant's key before the take-over: %v", err)
		}
		_, _, other := authParityAccount(t, ctx, "handover-other")
		otherKey := createTestAuthKey(t, other, &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 4}, now)

		eventHead := testAdminEventHead(ctx, networkId)
		noticeCount := func() int {
			return countRows(ctx, `SELECT COUNT(*) FROM account_message_outbox WHERE network_id = $1 AND template_name = $2`, networkId, testAuthKeyNoticeTemplate)
		}
		server.Tx(ctx, func(tx server.PgTx) {
			// the creations' own notice, so the take-over's is the one counted
			server.RaisePgResult(tx.Exec(ctx, `DELETE FROM account_message_outbox WHERE network_id = $1`, networkId))
		})

		verifier := emailClaimTestSession(ctx, 3, nil)
		code := emailClaimCode(t, ctx, verifier, userAuth)
		result := emailClaimVerify(t, verifier, userAuth, code)
		if result.Error != nil || result.Network == nil || !result.NewAccount {
			t.Fatalf("the verifier was not signed in: %+v", result)
		}

		for _, created := range []*CreateAuthKeyResult{untagged, preApproved} {
			if testAuthKeyExists(t, ctx, *created.AuthKeyId) {
				t.Fatalf("auth key %s outlived the take-over", created.AuthKeyId)
			}
			if _, err := consumeTestAuthKey(ctx, created.AuthKey, now); !errors.Is(err, ErrAuthKeyRefused) {
				t.Fatalf("auth key %s still enrolls: %v", created.AuthKeyId, err)
			}
		}
		connect.AssertEqual(t, countRows(ctx, `SELECT COUNT(*) FROM account_api_key WHERE network_id = $1`, networkId), 0)
		connect.AssertEqual(t, countRows(ctx, `SELECT COUNT(*) FROM auth_code WHERE auth_code_id = $1`, authCodeId), 0)
		connect.AssertEqual(t, countRows(ctx, `SELECT COUNT(*) FROM auth_code_role WHERE auth_code_id = $1`, authCodeId), 0)
		connect.AssertEqual(t, noticeCount(), 1)

		// the API key's event, then the auth keys' in id order
		wantEvents := []struct {
			action     string
			targetKind string
			targetId   server.Id
		}{{AdminEventActionApiKeyDelete, AdminEventTargetApiKey, apiKey.Id}}
		authKeyIds := []server.Id{*untagged.AuthKeyId, *preApproved.AuthKeyId}
		if 0 < authKeyIds[0].Cmp(authKeyIds[1]) {
			authKeyIds[0], authKeyIds[1] = authKeyIds[1], authKeyIds[0]
		}
		for _, authKeyId := range authKeyIds {
			wantEvents = append(wantEvents, struct {
				action     string
				targetKind string
				targetId   server.Id
			}{AdminEventActionAuthKeyRevoke, AdminEventTargetAuthKey, authKeyId})
		}
		events := testAdminEventsAfter(ctx, networkId, eventHead)
		if len(events) != len(wantEvents) {
			t.Fatalf("the take-over recorded %d events, want %d", len(events), len(wantEvents))
		}
		for i, want := range wantEvents {
			event := events[i]
			if event.Action != want.action || event.TargetKind != want.targetKind || event.TargetId == nil || *event.TargetId != want.targetId {
				t.Fatalf("event %d is %s of %s %v, want %s of %s", i, event.Action, event.TargetKind, event.TargetId, want.action, want.targetId)
			}
			if event.ActorKind != AdminEventActorSystem || event.ActorId != nil || event.Result != AdminEventResultOk {
				t.Fatalf("event %d: %+v", i, event)
			}
		}

		if _, err := consumeTestAuthKey(ctx, otherKey.AuthKey, now); err != nil {
			t.Fatalf("another network's key: %v", err)
		}
		after, err := session.ParseByJwt(ctx, result.Network.ByJwt)
		server.Raise(err)
		afterKey := createTestAuthKey(t, emailClaimTestSession(ctx, 4, after), &CreateAuthKeyArgs{DurationSeconds: 3600, MaxUses: 1}, server.NowUtc())
		if _, err := consumeTestAuthKey(ctx, afterKey.AuthKey, server.NowUtc()); err != nil {
			t.Fatalf("the verifier's own key: %v", err)
		}
	})
}
