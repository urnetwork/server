//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-8's private hosted audit routes, signed role and device changes,
// and durable webhook delivery. The receiver is local to the test process.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The effect the close holds to one event for the key Ben made and the device Ana revoked.
const userTeam8HostedEffect = "audited change"

// The Auditor verifies a signed record checkpoint and continues the admin audit across pages.
func TestE2eUserTeam8(t *testing.T) {
	requireLoopbackOnly(t, "the hosted audit fixture")
	runUserTeam8HostedAudit(t, true, false, qualifyUserTeam(t, "TEAM-8", 1, ""))
}

// Exercises team authorization, audit-chain verification and the delivery cursor.
func TestE2eUserTeam8HostedAudit(t *testing.T) {
	runUserTeam8HostedAudit(t, false, false, nil)
}

// qualification, or nil, is the scheduled run's.
func runUserTeam8HostedAudit(t *testing.T, verifySignedReadback, recoverHosted bool, qualification *userTeamQualification) {
	t.Helper()
	var closing *caseClose
	if verifySignedReadback {
		closing = newCaseClose(t, "TEAM-8", nil)
		closing.leaveOut("the case changes a team's authority and moves no metered file", sidecartest.CaseCheckMoney)
		closing.leaveOut("the case reads the signed checkpoint and the network's own log", sidecartest.CaseCheckRecord)
		closing.leaveOut("the case reads what api answers Gil; TestE2eUserTeam8GilReadsEveryAct reads his phone", sidecartest.CaseCheckScreen)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Sidecar.RemoteAddr = "198.51.100.84:4000"
		settings.CaseClose = closing
		world := NewWorld(t, settings)
		defer world.Close()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "audit-fixture"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		ana := team.Owner.Devices()[0]
		anaId := server.Id(ana.Sidecar().Identity().SidecarId)
		ben := joinTeamAuditMember(ctx, t, world, team, ana, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 2)
		if _, err := team.SetAdmins(ctx, ana, []*WorldTeamMember{ben}); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, ben, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
		gil := joinTeamAuditMember(ctx, t, world, team, ana, "gil", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		member := joinTeamAuditMember(ctx, t, world, team, ana, "ordinary", bridge.MemberRole_MEMBER_ROLE_MEMBER, 0)
		gilDevice := gil.Devices()[0]
		gilId := gilDevice.Sidecar().Identity().SidecarId
		if _, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
			MemberId: gil.MemberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_AUDITOR,
		}); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, gil, model.NetworkMemberRoleAuditor); err != nil {
			t.Fatal(err)
		}
		if verifySignedReadback {
			userTeam8OpenSession(ctx, t, team.NetworkId, team.Owner, model.NetworkMemberRoleOwner)
			userTeam8OpenSession(ctx, t, team.NetworkId, ben, model.NetworkMemberRoleAdmin)
			userTeam8OpenSession(ctx, t, team.NetworkId, gil, model.NetworkMemberRoleAuditor)
		}
		// Restart with the same device store and replay the signed chain.
		if err := gilDevice.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		gilState, err := gilDevice.Follower().WaitStanding(ctx)
		if err != nil {
			t.Fatal(err)
		}
		verified := gilState.VerifiedState()
		acl, err := verified.Acl()
		if err != nil || acl == nil || verified.Member(gil.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR ||
			!acl.ConsentedFor(gilId, gil.MemberId) {
			t.Fatalf("the reopened replica lacks Gil's signed role or device consent: %v", err)
		}

		recordRequired := true
		filed, err := ana.Sidecar().SaveServiceSettings(ctx, &sidecar.ServiceSettingsChange{RecordRequired: &recordRequired}, sidecar.SidecarActConfirmed)
		if err != nil || filed == nil || !filed.RecordRequired {
			t.Fatalf("Ana could not file the signed recording requirement: %v", err)
		}
		for _, device := range []*sidecart3.T3Device{ben.Devices()[0], gilDevice} {
			awaitPassiveVaultT3(t, ctx, "the signed recording requirement on "+device.Name, func(ctx context.Context) (bool, error) {
				if err := device.Follower().Client().CatchUp(ctx); err != nil {
					return false, err
				}
				settings, err := device.Sidecar().TeamSettings()
				return err == nil && settings != nil && settings.Known && settings.RecordRequired, err
			})
		}
		privateTitle, checkpoint := checkTeamAuditRecord(ctx, t, team, ana, ben, gilDevice, verifySignedReadback)
		if closing != nil {
			const kind = "a session's title"
			closing.settings.Privacy.UnshownKindReasons[kind] = "it is in Ben's own vault, and the case reads what Gil is answered, which must not hold it"
			closing.Plant(world.T3().Net().Capture(), kind, privateTitle)
		}

		api := world.T3().Api()
		call := func(method, path, credential string, input any, expectedStatus int, output any) []byte {
			t.Helper()
			status, body, err := api.Call(ctx, method, path, credential, input)
			if err != nil || status != expectedStatus {
				t.Fatalf("%s %s returned %d, want %d: %v", method, path, status, expectedStatus, err)
			}
			if output != nil {
				if err := json.Unmarshal(body, output); err != nil {
					t.Fatalf("decode %s %s: %v", method, path, err)
				}
			}
			return body
		}
		const auditRoute = "/network/admin-events"
		const webhookRoute = "/network/audit-webhook"
		const sinkUrl = "https://siem.fixture.example/team"
		if !verifySignedReadback {
			call(http.MethodGet, auditRoute, member.Root, nil, http.StatusForbidden, nil)
		}
		call(http.MethodGet, "/network/clients", gil.Root, nil, http.StatusOK, nil)
		call(http.MethodGet, "/network/usage", gil.Root, nil, http.StatusOK, nil)
		if !verifySignedReadback {
			call(http.MethodGet, "/network/members", gil.Root, nil, http.StatusForbidden, nil)
			call(http.MethodPost, webhookRoute, gil.Root, &model.NetworkAuditWebhookArgs{Url: sinkUrl}, http.StatusForbidden, nil)
		}

		var rootKey [32]byte
		if _, err := rand.Read(rootKey[:]); err != nil {
			t.Fatal(err)
		}
		defer model.Testing_SetNetworkAuditWebhookRootKey(rootKey[:])()
		var added model.NetworkAuditWebhookResult
		call(http.MethodPost, webhookRoute, team.Owner.Root, &model.NetworkAuditWebhookArgs{Url: sinkUrl}, http.StatusOK, &added)
		signingKey, keyErr := base64.RawURLEncoding.DecodeString(added.SigningKey)
		if added.Error != nil || added.WebhookId == nil || len(signingKey) != 32 || keyErr != nil {
			t.Fatal("the Owner did not receive a webhook and its one-time signing key")
		}
		webhookId := *added.WebhookId
		var listed model.NetworkAuditWebhookResult
		call(http.MethodPost, webhookRoute, team.Owner.Root, &model.NetworkAuditWebhookArgs{}, http.StatusOK, &listed)
		if len(listed.Webhooks) != 1 || listed.Webhooks[0].WebhookId != webhookId || listed.SigningKey != "" {
			t.Fatal("listing the registered webhook disclosed its key or changed its identity")
		}

		var authKey model.CreateAuthKeyResult
		call(http.MethodPost, "/network/auth-keys", ben.Root, &model.CreateAuthKeyArgs{DurationSeconds: 300, MaxUses: 1}, http.StatusOK, &authKey)
		if authKey.Error != nil || authKey.AuthKeyId == nil || authKey.ExpireTime == nil || authKey.AuthKey == "" {
			t.Fatal("Ben could not create the fixture team key")
		}
		checkTeamAuditKeyNotice(ctx, t, team.NetworkId, *authKey.ExpireTime, team.Owner.Email, ben.Email)
		revoked := ben.Devices()[1]
		revokedId := server.Id(revoked.Sidecar().Identity().SidecarId)
		revokePin, err := team.RevokeDevice(ctx, ana, revoked, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST)
		if err != nil {
			t.Fatal(err)
		}
		if err := gilState.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		reviewed, err := gilState.WaitFor(ctx, revokePin.GetVersion())
		if err != nil || reviewed.SidecarRow(sidecar.Id(revokedId)).GetRevokedAt() == 0 {
			t.Fatalf("Gil did not verify the signed revocation: %v", err)
		}
		if verifySignedReadback && (!reviewed.OnChain(revokePin) || reviewed.SidecarRow(sidecar.Id(revokedId)).GetRevokedAt() != revokePin.GetVersion()) {
			t.Fatal("Gil's verified config does not bind the device revocation to the filed pin")
		}

		var audit model.GetNetworkAdminEventsResult
		var body []byte
		awaitPassiveVaultT3(t, ctx, "the signed revoke in the Auditor API", func(context.Context) (bool, error) {
			audit = model.GetNetworkAdminEventsResult{}
			body = call(http.MethodGet, auditRoute+"?limit=100", gil.Root, nil, http.StatusOK, &audit)
			return slices.ContainsFunc(audit.Events, func(event *model.NetworkAdminEventResult) bool {
				return auditEventNames(event, "config.sidecar_revoke", revokedId)
			}), nil
		})
		secrets := []string{authKey.AuthKey, added.SigningKey, privateTitle, "198.51.100.84"}
		for _, secret := range secrets {
			if bytes.Contains(body, []byte(secret)) {
				t.Fatal("the audit response included a forbidden credential or address")
			}
		}
		if audit.More || len(audit.Events) < 3 || audit.Events[0].Seq != 1 ||
			model.VerifyNetworkAdminEventResults(team.NetworkId, audit.Events) != nil {
			t.Fatal("the Auditor did not receive the complete verified chain")
		}
		key := oneTeamAuditEvent(t, audit.Events, model.AdminEventActionAuthKeyCreate, *authKey.AuthKeyId)
		revoke := oneTeamAuditEvent(t, audit.Events, "config.sidecar_revoke", revokedId)
		if key.ActorId == nil || *key.ActorId != ben.UserId || key.ActorKind != model.AdminEventActorUser ||
			revoke.ActorId == nil || *revoke.ActorId != anaId || revoke.ActorKind != model.AdminEventActorSidecar ||
			key.Seq >= revoke.Seq {
			t.Fatal("the account actor and signed revocation actor were not kept in order")
		}
		if verifySignedReadback {
			expectedRequest := userTeam8ConfigRequestId(team.NetworkId, revokePin)
			if revoke.TargetKind != model.AdminEventTargetSidecar || revoke.Result != model.AdminEventResultOk ||
				revoke.RequestId == nil || *revoke.RequestId != expectedRequest {
				t.Fatal("the hosted event did not bind Ana's signed revocation to the audited device and result")
			}
			userTeam8CheckAuditPages(ctx, t, api, team.NetworkId, gil.Root, audit.Events)
		}
		// the recovery is of the vault host's first run, so chaos comes after it
		if recoverHosted {
			userTeam8RecoverHostedAudit(ctx, t, world, gilDevice, checkpoint, func() {
				userTeam8CheckAuditPages(ctx, t, api, team.NetworkId, gil.Root, audit.Events, secrets...)
			})
		}
		if qualification != nil {
			qualification.checkpoint(t, world)
			checkpoint.verify(ctx, t)
		}
		checkTeamAuditChainRejections(t, team.NetworkId, audit.Events)
		checkTeamAuditWebhook(t, ctx, team.NetworkId, webhookId, signingKey, sinkUrl, audit.Events, func() {
			// A cursor retained under Auditor authority confers no authority after a signed role change.
			var page model.GetNetworkAdminEventsResult
			call(http.MethodGet, auditRoute+"?limit=1", gil.Root, nil, http.StatusOK, &page)
			if len(page.Events) != 1 || !page.More {
				t.Fatal("the Auditor did not obtain a continuation cursor")
			}
			if _, err := team.FileStatement(ctx, ana, bridge.SignedType_SIGNED_MEMBER_ADMIT, &protocol.MemberAdmit{
				MemberId: gil.MemberId.Bytes(), Role: bridge.MemberRole_MEMBER_ROLE_MEMBER,
			}); err != nil {
				t.Fatal(err)
			}
			if err := team.AwaitServerRole(ctx, gil, model.NetworkMemberRoleMember); err != nil {
				t.Fatal(err)
			}
			if !verifySignedReadback {
				call(http.MethodGet, fmt.Sprintf("%s?after=%d", auditRoute, page.Events[0].Seq), gil.Root, nil, http.StatusForbidden, nil)
			}
		})
		if closing != nil {
			// Each of the four devices enrolled with a one-use key its own person made, so those are audited too.
			enrolled := userTeam8EnrollmentKeys(t, audit.Events, key, map[server.Id]int{team.Owner.UserId: 1, ben.UserId: 2, gil.UserId: 1})
			for _, event := range append([]*model.NetworkAdminEventResult{key, revoke}, enrolled...) {
				closing.Effects().Did(userTeam8HostedEffect, fmt.Sprintf("%s %s", event.Action, event.TargetId))
			}
			closing.Effects().Read(userTeam8HostedEffect, func(context.Context) ([]string, error) {
				var page model.GetNetworkAdminEventsResult
				call(http.MethodGet, auditRoute+"?limit=100", team.Owner.Root, nil, http.StatusOK, &page)
				if err := model.VerifyNetworkAdminEventResults(team.NetworkId, page.Events); err != nil || page.More {
					return nil, fmt.Errorf("the log at the close is not one verified page: %w", err)
				}
				read := []string{}
				for _, event := range page.Events {
					if event.Action == key.Action || event.Action == revoke.Action {
						read = append(read, fmt.Sprintf("%s %s", event.Action, event.TargetId))
					}
				}
				return read, nil
			})
			closing.finish(ctx, t)
		}
		if qualification != nil {
			qualification.finish(t)
		}
	})
}

// The keys the case's devices enrolled with, beside made, the one Ben made by hand: exactly as many by each person as
// they enrolled devices.
func userTeam8EnrollmentKeys(t testing.TB, events []*model.NetworkAdminEventResult, made *model.NetworkAdminEventResult, devices map[server.Id]int) []*model.NetworkAdminEventResult {
	t.Helper()
	keys := []*model.NetworkAdminEventResult{}
	counts := map[server.Id]int{}
	for _, event := range events {
		if event.Action != made.Action || event == made {
			continue
		}
		if event.ActorId == nil || event.ActorKind != model.AdminEventActorUser || event.TargetId == nil {
			t.Fatal("an enrollment key's event names no person or no key")
		}
		counts[*event.ActorId] += 1
		keys = append(keys, event)
	}
	if !maps.Equal(counts, devices) {
		t.Fatalf("the people made %v enrollment keys, want %v", counts, devices)
	}
	return keys
}

// Opens an ordinary signed team session for the verified fixture membership and mirrored role.
func userTeam8OpenSession(ctx context.Context, t testing.TB, networkId server.Id, member *WorldTeamMember, role model.NetworkMemberRole) {
	t.Helper()
	credential, signIn, err := model.MintNetworkSignIn(ctx, member.UserId, networkId, "password", false)
	if err != nil || credential == "" || signIn == nil || signIn.NetworkId != networkId || signIn.UserId != member.UserId ||
		signIn.MemberId == nil || sidecar.Id(*signIn.MemberId) != member.MemberId || signIn.Role != role {
		t.Fatalf("open %s's verified %s session: %v", member.Name, role, err)
	}
	member.Root = "Bearer " + credential
}

// The config effect's audit request id commits to the network and verified log pin.
func userTeam8ConfigRequestId(networkId server.Id, pin *bridge.AuthPin) server.Id {
	encoded := append([]byte("urnetwork config log effect v1"), networkId.Bytes()...)
	encoded = binary.BigEndian.AppendUint64(encoded, pin.GetVersion())
	digest := sha256.Sum256(append(encoded, pin.GetChain()...))
	var requestId server.Id
	copy(requestId[:], digest[:])
	return requestId
}

// Reads bounded pages as the Auditor and carries the verified chain across each cursor.
func userTeam8CheckAuditPages(ctx context.Context, t testing.TB, api *sidecart3.T3Api, networkId server.Id, bearer string, all []*model.NetworkAdminEventResult, secrets ...string) {
	t.Helper()
	const pageSize = 2
	events := make([]*model.NetworkAdminEventResult, 0, len(all))
	var after int64
	for start := 0; start < len(all); start += pageSize {
		path := fmt.Sprintf("/network/admin-events?after=%d&limit=%d", after, pageSize)
		status, raw, err := api.Call(ctx, http.MethodGet, path, bearer, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("Gil reads audit events after %d: HTTP %d, %v", after, status, err)
		}
		for _, secret := range secrets {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatal("the audit page included a forbidden credential or address")
			}
		}
		var page model.GetNetworkAdminEventsResult
		end := min(start+pageSize, len(all))
		if err := json.Unmarshal(raw, &page); err != nil || len(page.Events) != end-start || page.More != (end < len(all)) {
			t.Fatalf("Gil's audit page after %d has the wrong coverage or continuation: %v", after, err)
		}
		for i, event := range page.Events {
			expected := all[start+i]
			if event == nil || event.Seq != expected.Seq || event.ChainSha256 != expected.ChainSha256 {
				t.Fatalf("audit page disagrees with the original read at sequence %d", expected.Seq)
			}
		}
		events = append(events, page.Events...)
		after = events[len(events)-1].Seq
	}
	if err := model.VerifyNetworkAdminEventResults(networkId, events); err != nil {
		t.Fatalf("Gil's complete paged audit chain did not verify across its cursors: %v", err)
	}
	t.Logf("Gil verified %d ordered admin events across %d pages", len(events), (len(events)+pageSize-1)/pageSize)
}

// The normal key route owes the two privileged recipients one change each in
// its real account-message outbox. The fixture does not send outside mail.
func checkTeamAuditKeyNotice(ctx context.Context, t testing.TB, networkId server.Id, expiry time.Time, ownerEmail, adminEmail string) {
	t.Helper()
	recipients := map[string]int{}
	server.Db(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT user_auth, template_json::text
			FROM account_message_outbox
			WHERE network_id = $1 AND template_name = $2
		`, networkId, model.SecurityAuthKeyTemplateName)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var email, data string
				server.Raise(rows.Scan(&email, &data))
				var notice model.SecurityAuthKeyNotice
				if err := json.Unmarshal([]byte(data), &notice); err != nil {
					t.Fatal(err)
				}
				for _, change := range notice.Changes {
					if change.Action == model.SecurityAuthKeyCreated && change.ExpireTime.Equal(expiry) {
						recipients[email]++
					}
				}
			}
		})
	})
	if len(recipients) != 2 || recipients[ownerEmail] != 1 || recipients[adminEmail] != 1 {
		t.Fatal("the auth key did not owe one notice each to the Owner and Admin")
	}
}

// Writes Ben's private record and its team projection, then reads the
// projection as Gil and checks the ordinary vault grant still refuses him.
func checkTeamAuditRecord(ctx context.Context, t testing.TB, team *WorldTeam, ana *sidecart3.T3Device, ben *WorldTeamMember, gil *sidecart3.T3Device, verifySignedReadback bool) (string, *userTeam8Checkpoint) {
	t.Helper()
	writer := ben.Devices()[0]
	writerEvs := evsFileModeEvs(t, writer)
	// a member with a phone has the vault it made
	vaultId, held := sidecar.NewRecordAuthView(writer.Follower().Client().State()).Vault(ben.MemberId)
	if !held {
		vault, err := writerEvs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
			Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &ben.MemberId, Confirmed: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		vaultId = vault.RepoId()
	}
	teamLog, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_TEAM_RECORD)
	if err != nil {
		t.Fatal(err)
	}
	teamLogId := teamLog.RepoId()
	if _, err := team.Grant(ctx, ana, teamLogId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("grant Ana the team record's ingest rights: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, ana, teamLogId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("Ana did not receive the team-record key: %v", err)
	}
	anaRecord, err := ana.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	anaConfig := ana.Follower().Client()
	if err := anaRecord.BindMemberReplica(anaConfig, evsFileModeEvs(t, ana)); err != nil {
		t.Fatal(err)
	}
	if err := anaRecord.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	if err := anaRecord.Log().On(ctx, &sidecar.RecordLogOnArgs{LogId: teamLogId, Confirmed: true}); err != nil {
		t.Fatalf("Ana enables the team record: %v", err)
	}
	for _, repoId := range []sidecar.Id{teamLogId, vaultId} {
		if _, err := worldKeysAwaitGeneration(ctx, writer, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ben did not receive the record key: %v", err)
		}
	}
	if _, err := worldKeysAwaitGeneration(ctx, gil, teamLogId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("Gil did not receive the team-record key: %v", err)
	}
	record, err := writer.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(writer.Follower().Client(), writerEvs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	runId := sidecar.NewId()
	runs, err := writer.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "claude-code"}); err != nil {
		t.Fatal(err)
	}
	privateTitle := "private-audit-fixture-" + sidecar.NewId().String()
	refs, err := record.Writer().Append(&sidecar.RecordDraft{
		Kind: sidecar.RecordKindContext, Source: sidecar.RecordSourceHook, RunId: &runId,
		Body: &protocol.ContextBody{Stage: 1, Harness: "claude-code", Title: privateTitle},
	})
	if err != nil {
		t.Fatalf("append Ben's context: %v", err)
	}
	if len(refs) != 3 || refs[0].LogId != vaultId || refs[1].LogId != teamLogId || refs[2].LogId != vaultId {
		t.Fatalf("deposit-only context returned %d refs, want the vault context, team projection, and vault copy", len(refs))
	}
	vaultRef, teamRef, copyRef := refs[0], refs[1], refs[2]
	if err := record.Land(ctx, refs); err != nil {
		t.Fatalf("land Ben's private context and send its signed team deposit: %v", err)
	}
	if err := record.Ingester().Ingest(ctx, teamLogId); !errors.Is(err, sidecar.ErrRecordNotIngester) {
		t.Fatalf("Ben's deposit-only ingester returned %v, want ErrRecordNotIngester", err)
	}
	if _, err := anaConfig.WaitFor(ctx, writer.Follower().Client().Pin().GetVersion()); err != nil {
		t.Fatalf("Ana's ingester did not follow the depositor's signed configuration: %v", err)
	}
	if err := anaRecord.Ingester().Ingest(ctx, teamLogId); err != nil {
		t.Fatalf("Ana reads Ben's signed deposit: %v", err)
	}
	if err := anaRecord.Flush(ctx); err != nil {
		t.Fatalf("Ana lands Ben's queued team projection: %v", err)
	}
	if err := anaRecord.Reader().Sync(ctx, teamLogId); err != nil {
		t.Fatal(err)
	}
	landed, found := anaRecord.Reader().EntryOfLeaf(teamLogId, teamRef.Leaf)
	if !found || landed.EntryId != teamRef.EntryId || landed.PushTimeMillis <= 0 {
		t.Fatal("Ana's stream did not land the exact leaf Ben deposited")
	}
	if err := anaRecord.Ingester().Ingest(ctx, teamLogId); err != nil {
		t.Fatalf("settle Ben's landed deposit: %v", err)
	}
	reader, err := gil.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.BindMemberReplica(gil.Follower().Client(), evsFileModeEvs(t, gil)); err != nil {
		t.Fatal(err)
	}
	if err := reader.Reader().Sync(ctx, teamLogId); err != nil {
		t.Fatalf("Gil cannot verify the team record: %v", err)
	}
	if _, err := reader.Reader().FetchBodies(ctx, teamLogId, nil); err != nil {
		t.Fatalf("Gil cannot open the team projection: %v", err)
	}
	entry, found := reader.Reader().Entry(teamLogId, teamRef.EntryId)
	var projection protocol.ContextBody
	if !found || entry.Header == nil || entry.Header.Header == nil || entry.Leaf != teamRef.Leaf || entry.PushTimeMillis <= 0 ||
		!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writer.Sidecar().Identity().SidecarId.Bytes()) ||
		!bytes.Equal(entry.Header.Header.GetRunId(), runId.Bytes()) {
		t.Fatal("the team projection did not match the committed leaf, run and writer")
	}
	if len(entry.Body) == 0 || proto.Unmarshal(entry.Body, &projection) != nil ||
		projection.GetStage() != 1 || projection.GetHarness() != "claude-code" || projection.GetTitle() != "" ||
		bytes.Contains(entry.Body, []byte(privateTitle)) {
		t.Fatal("the team projection did not contain the permitted context fields alone")
	}
	var checkpoint *userTeam8Checkpoint
	if verifySignedReadback {
		checkpoint = userTeam8CheckCheckpoint(ctx, t, ana.Sidecar().Identity().SidecarId, anaRecord, reader, teamRef)
	}
	if err := record.Reader().Sync(ctx, vaultId); err != nil {
		t.Fatal(err)
	}
	if _, err := record.Reader().FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatal(err)
	}
	original, found := record.Reader().Entry(vaultId, vaultRef.EntryId)
	var body protocol.ContextBody
	if !found || original.Header == nil || original.Header.Header == nil || original.Leaf != vaultRef.Leaf ||
		!bytes.Equal(original.Header.Header.GetRunId(), runId.Bytes()) ||
		!bytes.Equal(original.Header.Header.GetWriterSidecarId(), writer.Sidecar().Identity().SidecarId.Bytes()) ||
		proto.Unmarshal(original.Body, &body) != nil || body.GetStage() != 1 ||
		body.GetHarness() != "claude-code" || body.GetTitle() != privateTitle {
		t.Fatal("Ben's vault did not return the original signed context and its private title")
	}
	copyEntry, found := record.Reader().EntryOfLeaf(vaultId, copyRef.Leaf)
	if !found || copyEntry.EntryId != copyRef.EntryId || copyEntry.Kind() != sidecar.RecordKindCopy ||
		copyEntry.Header == nil || copyEntry.Header.Header == nil || !bytes.Equal(copyEntry.Header.Header.GetRunId(), runId.Bytes()) {
		t.Fatal("Ben's vault did not retain the signed deposit copy for its original run")
	}
	gilAcl, err := gil.Follower().VerifiedState().Acl()
	if err != nil {
		t.Fatal(err)
	}
	subject := sidecar.AclSidecarSubject(gil.Sidecar().Identity().SidecarId)
	if gilAcl.EvsAccess(subject, vaultId, sidecar.AclTokenAudienceEvs, time.Now()).Rights.Has(sidecar.AclEvsRead) {
		t.Fatal("the signed Auditor role grants access to Ben's private vault")
	}
	if err := reader.Reader().Sync(ctx, vaultId); !errors.Is(err, sidecar.ErrRecordNotReader) {
		t.Fatalf("Gil's private vault sync returned %v, want ErrRecordNotReader", err)
	}
	if count, err := reader.Reader().FetchBodies(ctx, vaultId, nil); count != 0 || !errors.Is(err, sidecar.ErrRecordNotReader) {
		t.Fatalf("Gil's private vault fetch returned %d bodies and %v, want no bodies and ErrRecordNotReader", count, err)
	}
	if _, found := reader.Reader().Entry(vaultId, vaultRef.EntryId); found {
		t.Fatal("Gil retained a private vault entry after the refusals")
	}
	return privateTitle, checkpoint
}

type userTeam8Checkpoint struct {
	writer sidecar.Id
	owner  *sidecar.RecordLogStatus
	result *sidecar.RecordLogCheckpointResult
	ref    *sidecar.RecordEntryRef
	reader *sidecar.SidecarRecord
}

// Commits an authorized checkpoint, then verifies the exact projected leaf from the Auditor's own replica.
func userTeam8CheckCheckpoint(ctx context.Context, t testing.TB, anaId sidecar.Id, anaRecord, gilRecord *sidecar.SidecarRecord, ref *sidecar.RecordEntryRef) *userTeam8Checkpoint {
	t.Helper()
	logId := ref.LogId
	checkpoint, err := anaRecord.Log().Checkpoint(ctx, logId, true)
	if err != nil || checkpoint == nil || checkpoint.Batch == 0 || checkpoint.Size == 0 {
		t.Fatalf("Ana did not land the Team record checkpoint: %v", err)
	}
	owner, err := anaRecord.Log().Status(logId)
	if err != nil || !owner.On || !owner.ThisDevice || owner.Batch != checkpoint.Batch || owner.Size != checkpoint.Size {
		t.Fatalf("Ana's verified log did not retain the checkpoint she signed: %v", err)
	}
	signed := &userTeam8Checkpoint{writer: anaId, owner: owner, result: checkpoint, ref: ref, reader: gilRecord}
	signed.verify(ctx, t)
	t.Logf("Gil verified Ben's signed Team projection in checkpoint batch %d, tree size %d", checkpoint.Batch, checkpoint.Size)
	return signed
}

func (checkpoint *userTeam8Checkpoint) verify(ctx context.Context, t testing.TB) {
	t.Helper()
	logId := checkpoint.ref.LogId
	if err := checkpoint.reader.Reader().Sync(ctx, logId); err != nil {
		t.Fatalf("Gil could not sync the signed Team record checkpoint: %v", err)
	}
	gil, err := checkpoint.reader.Log().Status(logId)
	if err != nil || gil == nil || !gil.On || gil.ThisDevice || gil.CheckpointerSidecarId == nil || *gil.CheckpointerSidecarId != checkpoint.writer ||
		gil.LogKey == "" || gil.LogKey != checkpoint.owner.LogKey || gil.Batch != checkpoint.owner.Batch || gil.Size != checkpoint.owner.Size ||
		!bytes.Equal(gil.Root, checkpoint.owner.Root) || len(gil.Findings) != 0 {
		t.Fatalf("Gil did not independently rebuild the same verified checkpoint under Ana's governing log key: %v", err)
	}
	proof, err := checkpoint.reader.Log().Proof(logId, checkpoint.ref.Leaf)
	if err != nil || proof == nil || proof.Batch != checkpoint.result.Batch || proof.Size != checkpoint.result.Size ||
		!bytes.Equal(proof.Checkpoint, checkpoint.result.Note) {
		t.Fatalf("Gil did not obtain a proof for Ben's exact projected leaf under the landed note: %v", err)
	}
	key, err := sidecar.ParseRecordLogVerifierKey(gil.LogKey)
	if err != nil {
		t.Fatalf("parse the verified Team record log key: %v", err)
	}
	note, err := sidecar.ParseRecordLogNote(proof.Checkpoint)
	if err != nil || note.Origin != sidecar.RecordLogOrigin(logId) || note.Size != proof.Size || !bytes.Equal(note.Root[:], gil.Root) {
		t.Fatalf("the checkpoint note did not name the verified Team record tree: %v", err)
	}
	if _, err := note.SignedBy(key); err != nil {
		t.Fatalf("Gil could not verify Ana's checkpoint signature: %v", err)
	}
	if !sidecar.RecordLogVerifyInclusion(checkpoint.ref.Leaf, proof.LeafIndex, note.Size, proof.InclusionPath, note.Root) {
		t.Fatal("Gil's proof did not include the signed Team projection Ben deposited")
	}
}

// Uses real invite acceptance and the first device's signed consent, if requested.
func joinTeamAuditMember(ctx context.Context, t testing.TB, world *World, team *WorldTeam, signer *sidecart3.T3Device, name string, role bridge.MemberRole, count int) *WorldTeamMember {
	t.Helper()
	person, err := world.NewPerson(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := team.Invite(ctx, team.Owner, signer, person.Email, role)
	if err != nil {
		t.Fatal(err)
	}
	defer invite.invite.Erase()
	member, err := team.Accept(ctx, person, invite)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := team.AdmitMember(ctx, signer, member); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		if _, err := team.AddMemberDevices(ctx, member, invite, count); err != nil {
			t.Fatal(err)
		}
	}
	return member
}

// Checks an event's public action and target.
func auditEventNames(event *model.NetworkAdminEventResult, action string, targetId server.Id) bool {
	return event.Action == action && event.TargetId != nil && *event.TargetId == targetId
}

// An action against a fresh target must appear exactly once.
func oneTeamAuditEvent(t testing.TB, events []*model.NetworkAdminEventResult, action string, targetId server.Id) *model.NetworkAdminEventResult {
	t.Helper()
	var found *model.NetworkAdminEventResult
	for _, event := range events {
		if auditEventNames(event, action, targetId) {
			if found != nil {
				t.Fatalf("duplicate %s event", action)
			}
			found = event
		}
	}
	if found == nil {
		t.Fatalf("no %s event", action)
	}
	return found
}

// Corrupts the received copy and keeps the real durable chain untouched.
func checkTeamAuditChainRejections(t testing.TB, networkId server.Id, events []*model.NetworkAdminEventResult) {
	t.Helper()
	changed := slices.Clone(events)
	modified := *changed[1]
	modified.Result = "altered"
	changed[1] = &modified
	reordered := slices.Clone(events)
	reordered[1], reordered[2] = reordered[2], reordered[1]
	missing := append(slices.Clone(events[:1]), events[2:]...)
	for _, broken := range []struct {
		name   string
		events []*model.NetworkAdminEventResult
		// where the chain breaks, as its reader is told
		at string
	}{
		{name: "changed", events: changed, at: fmt.Sprintf("event %d does not hash to its chain value", events[1].Seq)},
		{name: "reordered", events: reordered, at: fmt.Sprintf("event %d follows %d", events[2].Seq, events[0].Seq)},
		{name: "missing", events: missing, at: fmt.Sprintf("event %d follows %d", events[2].Seq, events[0].Seq)},
	} {
		if err := model.VerifyNetworkAdminEventResults(networkId, broken.events); err == nil || !strings.HasSuffix(err.Error(), broken.at) {
			t.Fatalf("the audit verifier says of a log with an event %s: %v, want %q", broken.name, err, broken.at)
		}
	}
}

// Preserves the actual signed delivery bytes in an in-process SIEM sink.
type teamAuditDelivery struct {
	url    string
	header http.Header
	body   []byte
}

// Captures synchronous calls from the production delivery pass.
type teamAuditSink struct {
	fail       bool
	deliveries []teamAuditDelivery
}

// A failing receipt advances the retry state without consuming the cursor.
func (self *teamAuditSink) Send(_ context.Context, url string, header http.Header, body []byte) error {
	self.deliveries = append(self.deliveries, teamAuditDelivery{url: url, header: header.Clone(), body: bytes.Clone(body)})
	if self.fail {
		return errors.New("synthetic SIEM outage")
	}
	return nil
}

// Exercises the installed sender's durable retry and verifies against the API's chain.
func checkTeamAuditWebhook(t testing.TB, ctx context.Context, networkId, webhookId server.Id, key []byte, sinkUrl string, audit []*model.NetworkAdminEventResult, queueNextPage func()) {
	t.Helper()
	sink := &teamAuditSink{fail: true}
	model.SetNetworkAuditWebhookSender(sink)
	defer model.SetNetworkAuditWebhookSender(nil)
	settings := model.DefaultNetworkAuditWebhookSettings()
	now := server.NowUtc()
	before := model.GetNetworkAuditWebhook(ctx, webhookId)
	result := model.DeliverNetworkAuditWebhooks(ctx, now, nil, settings)
	pending := model.GetNetworkAuditWebhook(ctx, webhookId)
	if before == nil || pending == nil || pending.NextTime == nil || pending.FailTime == nil ||
		pending.DeliveredSeq != before.DeliveredSeq || result.FailedCount != 1 || len(sink.deliveries) != 1 {
		t.Fatal("the failed delivery did not retain its durable cursor and retry deadline")
	}
	model.DeliverNetworkAuditWebhooks(ctx, pending.NextTime.Add(-time.Second), nil, settings)
	if len(sink.deliveries) != 1 {
		t.Fatal("the webhook retried early")
	}
	sink.fail = false
	result = model.DeliverNetworkAuditWebhooks(ctx, *pending.NextTime, nil, settings)
	if result.DeliveredCount != 1 || len(sink.deliveries) != 2 {
		t.Fatal("the webhook did not deliver once at its retry deadline")
	}
	for index, send := range sink.deliveries {
		at := now
		if index == 1 {
			at = *pending.NextTime
		}
		if send.url != sinkUrl || send.header.Get(model.NetworkAuditWebhookIdHeader) != webhookId.String() ||
			!model.VerifyNetworkAuditWebhookSignature(key, send.header.Get(model.NetworkAuditWebhookSignatureHeader), send.body, at, time.Minute) {
			t.Fatal("the SIEM receipt has an invalid webhook identity or signature")
		}
	}
	first, second := sink.deliveries[0], sink.deliveries[1]
	if !bytes.Equal(first.body, second.body) {
		t.Fatal("retry changed the signed event page")
	}
	var received model.NetworkAuditWebhookDelivery
	if err := json.Unmarshal(second.body, &received); err != nil || received.NetworkId != networkId ||
		received.WebhookId != webhookId || len(received.Events) == 0 ||
		model.VerifyNetworkAdminEventResults(networkId, received.Events) != nil {
		t.Fatalf("invalid signed webhook event page: %v", err)
	}
	if before.DeliveredSeq < 0 || before.DeliveredSeq >= int64(len(audit)) {
		t.Fatalf("webhook cursor %d lies outside the captured audit chain", before.DeliveredSeq)
	}
	want := audit[before.DeliveredSeq:]
	if len(received.Events) != len(want) {
		t.Fatal("the webhook did not deliver precisely the outstanding API events")
	}
	for index, event := range received.Events {
		if event.Seq != want[index].Seq || event.ChainSha256 != want[index].ChainSha256 {
			t.Fatal("the webhook page disagrees with the Auditor API")
		}
	}
	model.DeliverNetworkAuditWebhooks(ctx, pending.NextTime.Add(time.Second), nil, settings)
	if len(sink.deliveries) != 2 {
		t.Fatal("a settled page was delivered again")
	}

	queueNextPage()
	sink.fail = true
	outageStart := pending.NextTime.Add(2 * time.Second)
	result = model.DeliverNetworkAuditWebhooks(ctx, outageStart, nil, settings)
	outage := model.GetNetworkAuditWebhook(ctx, webhookId)
	if result.FailedCount != 1 || outage == nil || outage.FailTime == nil || outage.DeliveredSeq != int64(len(audit)) {
		t.Fatal("the second outage did not retain the settled cursor")
	}
	windowEnd := outage.FailTime.Add(24 * time.Hour)
	result = model.DeliverNetworkAuditWebhooks(ctx, windowEnd.Add(-time.Second), nil, settings)
	outage = model.GetNetworkAuditWebhook(ctx, webhookId)
	if result.FailedCount != 1 || result.SkippedCount != 0 || outage == nil || outage.NextTime == nil ||
		!outage.NextTime.Equal(windowEnd) || outage.DeliveredSeq != int64(len(audit)) {
		t.Fatal("a failing delivery was not retained through its 24-hour retry window")
	}
	result = model.DeliverNetworkAuditWebhooks(ctx, windowEnd, nil, settings)
	outage = model.GetNetworkAuditWebhook(ctx, webhookId)
	if result.SkippedCount != 1 || outage == nil || outage.FailTime != nil || outage.NextTime != nil || outage.DeliveredSeq <= int64(len(audit)) {
		t.Fatal("the 24-hour deadline did not settle the undeliverable page")
	}
	sink.fail = false
	result = model.DeliverNetworkAuditWebhooks(ctx, windowEnd, nil, settings)
	final := sink.deliveries[len(sink.deliveries)-1]
	var skip model.NetworkAuditWebhookDelivery
	if result.DeliveredCount != 1 || json.Unmarshal(final.body, &skip) != nil ||
		!model.VerifyNetworkAuditWebhookSignature(key, final.header.Get(model.NetworkAuditWebhookSignatureHeader), final.body, windowEnd, time.Minute) ||
		len(skip.Events) != 1 || !auditEventNames(skip.Events[0], model.AdminEventActionAuditWebhookSkip, webhookId) ||
		skip.Events[0].Seq != outage.DeliveredSeq+1 {
		t.Fatal("the recovered SIEM did not receive the signed skip receipt")
	}
}
