//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-4's hosted account and authorization scope. The last-Owner check goes
// through the real delete route. For a fresh account with no subscriptions,
// the fixture calls the production deletion transaction and cleanup directly.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// Sam keeps an exported file, leaves the team through its Owner's signed
// removal, and deletes the personal account. The former devices lose hosted
// access, and the surviving team keeps its own shared file and funded state.
func TestE2eUserLife4HostedDeauthorization(t *testing.T) {
	runUserLife4HostedDeauthorization(t, false, nil)
}

// Shares Sam's departure and deletion flow with the signed export and
// independent Team reader in the exact scenario.
func runUserLife4HostedDeauthorization(t *testing.T, withSignedExport bool, qualification *userLife4Qualification) {
	t.Helper()
	requireLoopbackOnly(t, "the account deletion fixture")
	closing := newLife4Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount = 0
		worldSettings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		worldSettings.T3 = sidecart3.DefaultT3WorldSettings()
		worldSettings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		if withSignedExport {
			worldSettings.KeyResyncInterval = time.Second
			worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		}
		closing.join(worldSettings)
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		api := world.T3().Api()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "life-close-team"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		if withSignedExport {
			teamSettings.OwnerDeviceCount = 2
		}
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "create the team that stays open", err, nil)
		}
		ana := team.Owner.Devices()[0]
		sam, err := world.NewPerson(ctx, "life-close-sam")
		if err != nil {
			t.Fatal(err)
		}
		invitation, err := team.Invite(ctx, team.Owner, ana, sam.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		defer invitation.invite.Erase()
		member, err := team.Accept(ctx, sam, invitation)
		if err != nil {
			t.Fatal(err)
		}
		admitted, err := team.AdmitMember(ctx, ana, member)
		if err != nil {
			t.Fatal(err)
		}
		teamDevices, err := team.AddMemberDevices(ctx, member, invitation, 1)
		if err != nil {
			t.Fatal(err)
		}
		teamSam := teamDevices[0]
		teamSamId := teamSam.Sidecar().Identity().SidecarId
		teamSamBearer := teamSam.Bearer()
		teamRepo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.Grant(ctx, ana, teamRepo.RepoId(), member.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatal(err)
		}
		var teamReaderGrant *bridge.AuthPin
		if withSignedExport {
			readerId := team.Owner.Devices()[1].Sidecar().Identity().SidecarId
			teamReaderGrant, err = team.Grant(ctx, ana, teamRepo.RepoId(), readerId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
			if err != nil || teamReaderGrant == nil {
				t.Fatalf("grant the second Owner device reader access to the Team repository: %v", err)
			}
		}
		if _, err := worldKeysAwaitGeneration(ctx, teamSam, teamRepo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Sam receives the team's first repository key: %v", err)
		}
		teamClient, err := teamSam.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		const teamPath = "shared/handoff.txt"
		const teamContent = "The team's handoff stays with its current members.\n"
		originalTeam := writeUserLife4File(ctx, t, teamRepo, teamPath, teamContent, withSignedExport)
		readUserLife4File(ctx, t, teamClient.Repo(teamRepo.RepoId()), teamPath, teamContent)
		lifePlant(world, "Sam's Team device", "Team's file", teamContent)
		requireUserLife4Identity(ctx, t, api, teamSamId, teamSamBearer, true)
		if withSignedExport {
			reader, verified := readUserLife4TeamVersions(ctx, t, api, team, teamRepo.RepoId(), teamPath, teamReaderGrant, nil,
				[]userLife4TeamRevision{{ack: originalTeam, body: teamContent}})
			t.Log("Ana's separate Owner device used its signed reader grant to verify the first Team revision before departure")
			qualification.read(ctx, t, world, life4BeforeTeamDeparture, reader, verified, teamContent)
		}

		// Ana's personal delete must stop before any store action while she is the only Owner.
		awaitUserLife4TeamAuditProjection(ctx, t, team, ana, admitted, "member_admit", model.AdminEventTargetNetwork, team.NetworkId)
		seatTime := server.NowUtc()
		before := userLife4Footprint(ctx, t, team.NetworkId, seatTime)
		if before.seats != 2 || before.balanceBytes <= 0 {
			t.Fatalf("the team did not hold two seats and its fixture balance: %+v", before)
		}
		status, answer, err := api.Call(ctx, http.MethodPost, "/auth/network-delete", team.Owner.PersonalRoot, nil)
		var refusal controller.NetworkRemoveResult
		if err != nil || status != http.StatusOK || json.Unmarshal(answer, &refusal) != nil || refusal.Error == nil ||
			refusal.Error.Code != "last_team_owner" || refusal.Error.TeamNetworkId == nil || *refusal.Error.TeamNetworkId != team.NetworkId ||
			refusal.Error.TeamNetworkName != team.networkName || !strings.Contains(refusal.Error.Message, "Make another member Owner") {
			t.Fatalf("the last-Owner delete did not name the team and the next step: HTTP %d, %v", status, err)
		}
		requireSameUserLife4TeamFootprint(ctx, t, team.NetworkId, seatTime, "the last-Owner refusal", before)
		if model.GetNetworkUser(ctx, team.Owner.UserId) == nil {
			t.Fatal("the last-Owner refusal removed Ana's account")
		}
		t.Log("LIFE-4 preserved the Team's seat count, balance and audit chain head after the last-Owner refusal")
		readUserLife4File(ctx, t, teamRepo, teamPath, teamContent)

		// since entry 23 a hosted store takes a compute plan, which Sam's own account pays for until he closes it
		if err := sidecart3.GrantComputePlan(ctx, sam.PersonalNetworkId, 30*24*time.Hour); err != nil {
			t.Fatalf("put Sam's own network on a compute plan: %v", err)
		}
		personal, err := world.T3().AddNetworkOf(ctx, &sidecart3.T3NetworkOf{
			Name: "life-close-sam", NetworkId: sam.PersonalNetworkId, OwnerUserId: sam.UserId,
			OwnerMemberId: sidecar.Id(sam.UserId), Root: sam.PersonalRoot,
		})
		if err != nil {
			t.Fatal(err)
		}
		devices, err := personal.AddSidecars(ctx, 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		owner, offline := devices[0], devices[1]
		if err := personal.Bootstrap(ctx, owner); err != nil {
			t.Fatal(err)
		}
		if err := personal.Admit(ctx, devices[1:]); err != nil {
			t.Fatal(err)
		}
		personalRepo, err := personal.CreateRepo(ctx, owner, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := personal.Grant(ctx, owner, personalRepo.RepoId(), personal.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, offline, personalRepo.RepoId(), 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Sam's second device receives the personal repository key: %v", err)
		}
		personalPath := "field-notes.txt"
		personalContent := "Sam keeps this fixture copy of the field notes.\n"
		var saved *userLife4SignedExport
		if withSignedExport {
			saved = exportUserLife4SignedHistory(ctx, t, personal, owner, offline, personalRepo.RepoId())
			defer clear(saved.words)
			lifePlantWords(world, saved.words)
			personalPath, personalContent = userHomeBackupSignedPath, saved.contents[1]
		} else {
			writeUserLife4File(ctx, t, personalRepo, personalPath, personalContent, false)
		}
		offlineEvs, err := offline.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		export := filepath.Join(t.TempDir(), filepath.Base(personalPath))
		exportedFile, err := os.OpenFile(export, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		info, readErr := offlineEvs.Repo(personalRepo.RepoId()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: personalPath, Fresh: true}, exportedFile)
		if err := exportedFile.Close(); err != nil || readErr != nil || info == nil {
			t.Fatalf("Sam exports the hosted file from the second device: read %v, close %v", readErr, err)
		}
		if data, err := os.ReadFile(export); err != nil || string(data) != personalContent {
			t.Fatalf("Sam's export differs from the saved file: %v", err)
		} else {
			lifePlant(world, "Sam's second device", "exported file", string(data))
		}
		offlineId := offline.Sidecar().Identity()
		offlineBearer := offline.Bearer()
		ownerId := owner.Sidecar().Identity()
		ownerBearer := owner.Bearer()
		requireUserLife4Identity(ctx, t, api, offlineId.SidecarId, offlineBearer, true)
		requireUserLife4Identity(ctx, t, api, ownerId.SidecarId, ownerBearer, true)
		personal.Retire(offline)
		if err := offline.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatalf("take Sam's second device offline before the deletion: %v", err)
		}
		if count, active := userLife4ClientCounts(ctx, t, sam.PersonalNetworkId); count != 2 || active != 2 {
			t.Fatalf("Sam's two clients should still be registered before account deletion: %d clients, %d active", count, active)
		}

		// The team's normal denial and signed revoke precede Sam's personal deletion.
		removed, err := team.RemoveMember(ctx, team.Owner, ana, member)
		if err != nil {
			world.FailProgress(t, "remove Sam from the team", err, nil)
		}
		verified := ana.Follower().Client().State()
		if verified.Member(member.MemberId) != nil || verified.SidecarRow(teamSamId).GetRevokedAt() != removed.GetVersion() ||
			model.GetNetworkMember(ctx, server.Id(member.MemberId)) != nil {
			t.Fatal("Sam's departure did not land as a server denial and signed device revocation")
		}
		requireUserLife4TeamDenialAudit(ctx, t, team, before.auditSeq, server.Id(member.MemberId))
		const nextTeamContent = "The team's private handoff after Sam leaves.\n"
		currentTeam := writeUserLife4File(ctx, t, teamRepo, teamPath, nextTeamContent, withSignedExport)
		readUserLife4File(ctx, t, teamRepo, teamPath, nextTeamContent)
		requireUserLife4Identity(ctx, t, api, teamSamId, teamSamBearer, false)
		requireUserLife4ReadRefused(ctx, t, api, teamSam, teamClient.Repo(teamRepo.RepoId()), teamPath)
		awaitUserLife4TeamAuditProjection(ctx, t, team, ana, removed, "member_revoke", model.AdminEventTargetMember, server.Id(member.MemberId))
		afterDeparture := userLife4Footprint(ctx, t, team.NetworkId, seatTime)
		if afterDeparture.seats != before.seats-1 || afterDeparture.balanceBytes != before.balanceBytes {
			t.Fatalf("the team departure did not release one seat while keeping the team balance: before %+v, now %+v", before, afterDeparture)
		}
		beforeClose := afterDeparture
		if qualification != nil && qualification.checkpoint == life4AfterTeamDeparture {
			reader, verified := readUserLife4TeamVersions(ctx, t, api, team, teamRepo.RepoId(), teamPath, teamReaderGrant, removed,
				[]userLife4TeamRevision{{ack: originalTeam, body: teamContent}, {ack: currentTeam, body: nextTeamContent}})
			qualification.read(ctx, t, world, life4AfterTeamDeparture, reader, verified, nextTeamContent)
			beforeClose = requireSameUserLife4TeamFootprint(ctx, t, team.NetworkId, seatTime, "the post-departure Team read", afterDeparture)
			t.Log("LIFE-4 preserved the settled Team footprint through the post-departure read")
		}

		claims, err := session.ParseByJwt(ctx, strings.TrimPrefix(sam.PersonalRoot, "Bearer "))
		if err != nil || claims.NetworkId != sam.PersonalNetworkId || claims.UserId != sam.UserId || claims.ClientId != nil {
			t.Fatalf("Sam's new personal sign-in has unexpected claims: %v", err)
		}
		signingIn := session.NewLocalClientSession(ctx, "", claims)
		defer signingIn.Cancel()
		if network := model.GetNetwork(signingIn); network == nil || network.AdminUserId == nil || *network.AdminUserId != sam.UserId {
			t.Fatal("the deletion target is not Sam's own fixture account")
		}
		if lastOwner := model.GetLastOwnerTeam(ctx, sam.UserId, sam.PersonalNetworkId); lastOwner != nil {
			t.Fatal("Sam unexpectedly owns a surviving team")
		}
		storeSnapshot := model.GetRemoveNetworkStoreSnapshot(ctx, sam.PersonalNetworkId)
		if len(storeSnapshot.AppleTransactionIds) != 0 || len(storeSnapshot.PlayPurchaseTokens) != 0 {
			t.Fatal("the fresh account unexpectedly holds a store subscription")
		}
		deletion := controller.RemoveNetworkAndContacts(signingIn, sam.PersonalNetworkId, &sam.UserId, storeSnapshot)
		if deletion.Outcome != model.RemoveNetworkRemoved || !deletion.UserAuths[sam.Email] ||
			model.GetNetwork(signingIn) != nil || model.GetNetworkUser(ctx, sam.UserId) != nil || !model.IsNetworkDeleted(ctx, sam.PersonalNetworkId) {
			t.Fatal("the production transaction did not remove Sam's account and sign-in")
		}
		requireUserLife4Identity(ctx, t, api, offlineId.SidecarId, offlineBearer, false)
		requireUserLife4Identity(ctx, t, api, ownerId.SidecarId, ownerBearer, false)
		requireUserLife4ReadRefused(ctx, t, api, owner, personalRepo, personalPath)
		if data, err := os.ReadFile(export); err != nil || string(data) != personalContent {
			t.Fatalf("Sam's independent export did not survive the hosted deletion: %v", err)
		}

		// Use the production client's retention boundaries on the cleanup clock.
		cleanupSettings := model.DefaultDeletedNetworkCleanupSettings()
		deleted := &model.DeletedNetwork{NetworkId: sam.PersonalNetworkId, UserIds: []server.Id{sam.UserId}}
		now := server.NowUtc()
		first := model.RemoveDeletedNetworkData(ctx, deleted, now, cleanupSettings)
		if first.NetworkExists || first.Complete || first.NextClientDueTime == nil || first.NextClientDueTime.Before(now) {
			t.Fatalf("cleanup did not keep the inactive clients until their due time: %+v", first)
		}
		if count, active := userLife4ClientCounts(ctx, t, sam.PersonalNetworkId); count != 2 || active != 0 {
			t.Fatalf("the first cleanup should retain two inactive clients: %d clients, %d active", count, active)
		}
		last := model.RemoveDeletedNetworkData(ctx, deleted, now.Add(cleanupSettings.ClientReapAfterDeactivate+time.Minute), cleanupSettings)
		if count, _ := userLife4ClientCounts(ctx, t, sam.PersonalNetworkId); !last.Complete || count != 0 || !model.IsNetworkDeleted(ctx, sam.PersonalNetworkId) {
			t.Fatalf("cleanup after the retention window did not reap Sam's clients: %+v", last)
		}
		readUserLife4File(ctx, t, teamRepo, teamPath, nextTeamContent)
		lifePlant(world, "Ana's device", "Team's file", nextTeamContent)
		requireSameUserLife4TeamFootprint(ctx, t, team.NetworkId, seatTime, "Sam's personal deletion and cleanup", beforeClose)
		if model.GetNetworkUser(ctx, team.Owner.UserId) == nil {
			t.Fatal("Sam's personal deletion removed Ana's account")
		}
		t.Log("LIFE-4 preserved the Team's seat count, balance and audit chain head through personal deletion and cleanup")
		if saved != nil {
			reader, verified := readUserLife4TeamVersions(ctx, t, api, team, teamRepo.RepoId(), teamPath, teamReaderGrant, removed,
				[]userLife4TeamRevision{{ack: originalTeam, body: teamContent}, {ack: currentTeam, body: nextTeamContent}})
			t.Log("Ana's separate Owner device verified both signed Team revisions after Sam's personal account cleanup")
			qualification.read(ctx, t, world, life4AfterAccountCleanup, reader, verified, nextTeamContent)
			if err := world.Stop(WorldBlockEvs); err != nil {
				t.Fatalf("stop private hosted EVS before the personal export restore: %v", err)
			}
			if _, available := world.Block(WorldBlockEvs).Status(); available {
				t.Fatal("private hosted EVS remained available to the export restore")
			}
			saved.restore(ctx, t)
		}
		closing.finish(ctx, t)
		t.Log("last-Owner refusal preserved the team, Sam's former devices lost hosted access, and the cleanup reaped the inactive clients at their retention deadline")
	})
}

// The team's durable seat count, provisioned transfer balance and audit log head.
type userLife4TeamFootprint struct {
	seats        int64
	balanceCount int64
	balanceBytes int64
	events       int64
	auditSeq     int64
	auditChain   [sha256.Size]byte
}

// Reads independent server rows over the same seat accounting time in each phase.
func userLife4Footprint(ctx context.Context, t testing.TB, networkId server.Id, at time.Time) userLife4TeamFootprint {
	t.Helper()
	var footprint userLife4TeamFootprint
	var auditChain []byte
	server.Tx(ctx, func(tx server.PgTx) {
		footprint.seats = model.CountTeamSeatsInTx(ctx, tx, networkId, at)
		server.Raise(tx.QueryRow(ctx, `
			SELECT count(*), COALESCE(sum(balance_byte_count), 0)::bigint,
			       (SELECT count(*) FROM network_admin_event WHERE network_id = $1),
			       COALESCE((SELECT max(seq) FROM network_admin_event WHERE network_id = $1), 0),
			       (SELECT chain_sha256 FROM network_admin_event WHERE network_id = $1 ORDER BY seq DESC LIMIT 1)
			FROM transfer_balance WHERE network_id = $1
		`, networkId).Scan(&footprint.balanceCount, &footprint.balanceBytes, &footprint.events, &footprint.auditSeq, &auditChain))
	}, server.TxReadCommitted, server.OptReadOnly())
	if footprint.events == 0 || footprint.auditSeq == 0 || len(auditChain) != sha256.Size {
		t.Fatal("the Team audit snapshot did not contain a chain head")
	}
	copy(footprint.auditChain[:], auditChain)
	return footprint
}

func requireSameUserLife4TeamFootprint(ctx context.Context, t testing.TB, networkId server.Id, at time.Time, step string, before userLife4TeamFootprint) userLife4TeamFootprint {
	t.Helper()
	after := userLife4Footprint(ctx, t, networkId, at)
	if after != before {
		for _, event := range model.GetNetworkAdminEvents(ctx, networkId, before.auditSeq, 0) {
			t.Logf("LIFE-4 added Team audit event %d action %s actor %s %v target %s %v request %v",
				event.Seq, event.Action, event.ActorKind, event.ActorId, event.TargetKind, event.TargetId, event.RequestId)
		}
		t.Fatalf("%s changed the Team's seat, balance or audit state: before %+v, after %+v", step, before, after)
	}
	return after
}

func requireUserLife4TeamDenialAudit(ctx context.Context, t testing.TB, team *WorldTeam, afterSeq int64, memberId server.Id) {
	t.Helper()
	var denial *model.NetworkAdminEvent
	for _, event := range model.GetNetworkAdminEvents(ctx, team.NetworkId, afterSeq, 0) {
		if event.Action != model.AdminEventActionMemberRemove || event.TargetKind != model.AdminEventTargetMember || event.TargetId == nil || *event.TargetId != memberId {
			continue
		}
		if denial != nil || event.ActorKind != model.AdminEventActorUser || event.ActorId == nil || *event.ActorId != team.Owner.UserId || event.Result != model.AdminEventResultOk {
			t.Fatalf("LIFE-4 Team API removal event %d did not match the Owner and member exactly once", event.Seq)
		}
		denial = event
	}
	if denial == nil {
		t.Fatal("LIFE-4 the Team API did not audit Sam's departure")
	}
	t.Logf("LIFE-4 observed member.remove at Team audit sequence %d, actor user %s, target member %s", denial.Seq, *denial.ActorId, memberId)
}

// Observe the live worker's independently committed effect before sampling the Team's audit state.
func awaitUserLife4TeamAuditProjection(ctx context.Context, t testing.TB, team *WorldTeam, device *sidecart3.T3Device,
	pin *bridge.AuthPin, kind string, targetKind string, targetId server.Id,
) {
	t.Helper()
	state := device.Follower().Client().State()
	if pin.GetVersion() == 0 || len(pin.GetChain()) != sha256.Size || state == nil || !state.OnChain(pin) {
		t.Fatalf("LIFE-4 %s lacks its verified config pin", kind)
	}
	signer := server.Id(device.Sidecar().Identity().SidecarId)
	// Recreate the config log effect's request ID from the independently verified signed pin.
	var position [8]byte
	binary.BigEndian.PutUint64(position[:], pin.GetVersion())
	requestHash := sha256.New()
	requestHash.Write([]byte("urnetwork config log effect v1"))
	requestHash.Write(team.NetworkId.Bytes())
	requestHash.Write(position[:])
	requestHash.Write(pin.GetChain())
	var requestId server.Id
	copy(requestId[:], requestHash.Sum(nil))
	action := model.AdminEventActionConfigPrefix + kind
	wait, cancel := context.WithTimeout(ctx, team.settings.RoleMirrorTimeout)
	defer cancel()
	poll := time.NewTicker(team.settings.RoleMirrorPollInterval)
	defer poll.Stop()
	for {
		var projected *model.NetworkAdminEvent
		for _, event := range model.GetNetworkAdminEvents(wait, team.NetworkId, 0, 0) {
			if event.Action != action || event.RequestId == nil || *event.RequestId != requestId {
				continue
			}
			if projected != nil || event.ActorKind != model.AdminEventActorSidecar || event.ActorId == nil || *event.ActorId != signer ||
				event.TargetKind != targetKind || event.TargetId == nil || *event.TargetId != targetId || event.Result != model.AdminEventResultOk {
				t.Fatalf("LIFE-4 %s audit sequence %d did not match its signed actor and target exactly once", action, event.Seq)
			}
			projected = event
		}
		if projected != nil {
			t.Logf("LIFE-4 observed %s at Team audit sequence %d for signed config version %d, actor sidecar %s, target %s %s, request %s",
				action, projected.Seq, pin.GetVersion(), signer, targetKind, targetId, requestId)
			return
		}
		select {
		case <-wait.Done():
			t.Fatalf("LIFE-4 the live Team worker did not project %s for signed config version %d and request %s: %v", action, pin.GetVersion(), requestId, wait.Err())
		case <-poll.C:
		}
	}
}

// Reads both active and inactive client rows for the deleted fixture network.
func userLife4ClientCounts(ctx context.Context, t testing.TB, networkId server.Id) (count int64, active int64) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `
			SELECT count(*), count(*) FILTER (WHERE active)
			FROM network_client WHERE network_id = $1
		`, networkId).Scan(&count, &active))
	})
	return
}

// Commits the exact file through EVS, keeping the original push receipt.
func writeUserLife4File(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path, content string, retainHistory bool) *sidecar.EvsWriteResult {
	t.Helper()
	args := &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(content), Size: int64(len(content))}
	if retainHistory {
		args.Versioning = sidecar.EvsVersioningOn
	}
	ack, err := repo.Write(ctx, args)
	if err != nil || ack == nil {
		t.Fatalf("write the hosted fixture file: %v", err)
	}
	return ack
}

// Opens a verified head through the device's normal hosted EVS reader.
func readUserLife4File(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path, want string) {
	t.Helper()
	var out bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &out)
	if err != nil || info == nil || out.String() != want {
		t.Fatalf("the hosted file did not open with its exact body: %v", err)
	}
}

// Sends only the real fixture-issued client bearer to its own identity route.
func requireUserLife4Identity(ctx context.Context, t testing.TB, api *sidecart3.T3Api, sidecarId sidecar.Id, bearer string, allowed bool) {
	t.Helper()
	status, _, err := api.Call(ctx, http.MethodGet, "/sidecar/identity/"+sidecarId.String(), bearer, nil)
	if err != nil || (allowed && status != http.StatusOK) || (!allowed && status != http.StatusUnauthorized && status != http.StatusForbidden) {
		t.Fatalf("the fixture device's identity check returned HTTP %d with allowed=%t: %v", status, allowed, err)
	}
}

// A newly requested head after deauthorization releases no file payload.
func requireUserLife4ReadRefused(ctx context.Context, t testing.TB, api *sidecart3.T3Api, device *sidecart3.T3Device, repo *sidecar.EvsRepo, path string) {
	t.Helper()
	resource := api.ServiceOrigin(WorldBlockEvs)
	device.Sidecar().ForgetServiceToken(resource, []string{"repo:" + repo.RepoId().String() + ":r"})
	var out bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &out)
	if err == nil || info != nil || out.Len() != 0 {
		t.Fatalf("the deauthorized hosted read returned a file or a payload: %v", err)
	}
	t.Logf("the deauthorized EVS read released no bytes: %v", err)
}
