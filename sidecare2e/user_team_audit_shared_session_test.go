//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userTeam8BenSession = "Move the ferry times into the harbor's own table."
	userTeam8AnaSession = "Draft the letter to the harbor master."
	// the effect the close holds to one receipt for each object of an opened session
	userTeam8ReceiptEffect = "receipt of Gil's"
)

func userTeam8RequirePrivateNamespace(t *testing.T) {
	t.Helper()
	requireLoopbackOnly(t, "TEAM-8")
}

func userTeam8CompanionWorld(ctx context.Context, t testing.TB, name string) (*World, *WorldTeam, *WorldTeamMember) {
	t.Helper()
	settings := DefaultWorldSettings()
	settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
	settings.NetworkCount = 0
	settings.CaseClose = caseCloseRunning.Load()
	world := NewWorld(t, settings)
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name = name
	teamSettings.OwnerDeviceCount = 1
	teamSettings.Tags = nil
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, teamSettings)
	if err != nil {
		t.Fatal(err)
	}
	ana := team.Owner.Devices()[0]
	gil := joinTeamAuditMember(ctx, t, world, team, ana, "gil", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
	if _, err := team.ChangeRole(ctx, ana, gil, bridge.MemberRole_MEMBER_ROLE_AUDITOR); err != nil {
		t.Fatal(err)
	}
	if err := team.AwaitServerRole(ctx, gil, model.NetworkMemberRoleAuditor); err != nil {
		t.Fatal(err)
	}
	return world, team, gil
}

// What userTeam8CompanionWorld signs: the Team's directory and team record, then Gil, his device and his Auditor role.
func holdUserTeam8Gil(record *sidecartest.CaseRecord) {
	for _, kind := range []string{"repo_create(directory)", "repo_create(team_record)", "member_admit", "sidecar_admit", "member_admit"} {
		record.Holds(kind, "by ana's device")
	}
}

// Gil's signed Auditor role grants no vault access. A separate author-signed,
// device-bound EvsShare enables the normal session reader and requires a
// signed receipt over each object before the hosted reader opens it.
func TestE2eUserTeam8HostedSharedSessionReceipts(t *testing.T) {
	userTeam8RequirePrivateNamespace(t)
	qualification := qualifyUserTeam(t, "TEAM-8", 1, "")
	closing := newCaseClose(t, "TEAM-8", nil)
	closing.leaveOut("the case reads one short session and moves no metered file", sidecartest.CaseCheckMoney)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		world, team, gil := userTeam8CompanionWorld(ctx, t, "audit-shared-session")
		defer world.Close()
		ana := team.Owner.Devices()[0]
		ben := joinTeamAuditMember(ctx, t, world, team, ana, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER, 1)
		benDevice, gilDevice := ben.Devices()[0], gil.Devices()[0]
		benId, gilId := benDevice.Sidecar().Identity().SidecarId, gilDevice.Sidecar().Identity().SidecarId
		benConfig, gilConfig := benDevice.Follower().Client(), gilDevice.Follower().Client()
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "Ben's session", userTeam8BenSession)
		const unshared = "Ana's session"
		closing.settings.Privacy.UnshownKindReasons[unshared] = "Ana shares her session with nobody, so no device may show it"
		closing.Plant(capture, unshared, userTeam8AnaSession)
		benVault := userTeam8WriteSession(ctx, t, benDevice, ben.MemberId, team.DirectoryId(), userTeam8BenSession)
		// The control is a real, separately signed and landed private session.
		anaVault := userTeam8WriteSession(ctx, t, ana, team.Owner.MemberId, team.DirectoryId(), userTeam8AnaSession)

		gilRecord, err := gilDevice.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := gilRecord.BindMemberReplica(gilConfig, evsFileModeEvs(t, gilDevice)); err != nil {
			t.Fatal(err)
		}
		if err := gilConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if gilConfig.State().Member(gil.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_AUDITOR {
			t.Fatal("Gil's replica did not verify the signed Auditor role")
		}
		refuse := func(session *userTeam8SessionWitness) {
			t.Helper()
			if opened, err := gilRecord.SessionReader().Open(ctx, session.vault.RepoId(), session.runId); !errors.Is(err, sidecar.ErrRecordNotReader) || opened != nil {
				t.Fatalf("Gil's private-session open returned %v, want no view and ErrRecordNotReader", err)
			}
			if entry, found := gilRecord.Reader().Entry(session.vault.RepoId(), session.node.Entry.EntryId); found || entry != nil {
				t.Fatal("Gil's reader retained an entry after refusing the private session")
			}
		}
		refuse(benVault)
		refuse(anaVault)
		t.Log("Gil's verified Auditor device was refused both private sessions")

		vaultId := benVault.vault.RepoId()
		share, err := team.FileStatement(ctx, benDevice, bridge.SignedType_SIGNED_EVS_SHARE, &protocol.EvsShare{
			RepoId: vaultId.Bytes(), Subject: gilId.Bytes(),
		})
		if err != nil {
			t.Fatalf("Ben shares his one-session vault with Gil's exact device: %v", err)
		}
		for _, config := range []*sidecar.ConfigClient{benConfig, gilConfig} {
			state, err := config.WaitFor(ctx, share.GetVersion())
			if err != nil {
				t.Fatalf("follow the author's signed share: %v", err)
			}
			shares := state.Repo(vaultId).GetShares()
			access, err := state.Acl()
			if err != nil || access == nil || !state.OnChain(share) || len(shares) != 1 ||
				shares[0].GetAt() != share.GetVersion() ||
				!bytes.Equal(shares[0].GetSigner(), benId.Bytes()) || !bytes.Equal(shares[0].GetSubject(), gilId.Bytes()) ||
				!slices.Contains(state.RepoReaders(vaultId), gilId) || slices.Contains(state.RepoWriters(vaultId), gilId) {
				t.Fatalf("the signed grant did not reach Ben and Gil as read access only: %v", err)
			}
			rights := access.EvsAccess(sidecar.AclSidecarSubject(gilId), vaultId, sidecar.AclTokenAudienceEvs, time.Now()).Rights
			if !rights.Has(sidecar.AclEvsRead) || rights.Has(sidecar.AclEvsWrite) {
				t.Fatal("the shared session unexpectedly granted Gil stream writes")
			}
		}
		if _, err := worldKeysAwaitGeneration(ctx, gilDevice, vaultId, benVault.generation, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("deliver Ben's exact vault generation to Gil: %v", err)
		}

		before := userTeam8ReadSessionReceipts(ctx, t, benConfig, benVault, gilId, share, nil)
		if len(before) != 0 {
			t.Fatal("Gil had receipts before opening any object")
		}
		headers, err := gilRecord.SessionReader().Headers(ctx, vaultId, benVault.runId)
		if err != nil || headers == nil || len(headers.Nodes) != 1 || headers.Nodes[0].Body != nil ||
			headers.Nodes[0].EntryId != benVault.node.Entry.EntryId || headers.Nodes[0].WriterSidecarId != benId {
			t.Fatalf("the headers-only read did not defer Ben's exact session body: %v", err)
		}
		headerReceipts := userTeam8ReadSessionReceipts(ctx, t, benConfig, benVault, gilId, share, benVault.headers)

		// evs's answer to Gil's receipt for the body is lost: he deposits the same one again before he is shown it, and Ben's
		// vault holds one for each object
		receipting := qualification.disturb(t, world, userLostPush(1, vaultId))
		opened, err := gilRecord.SessionReader().Open(ctx, vaultId, benVault.runId)
		receipting()
		if err != nil || opened == nil || opened.LogId != vaultId || opened.RunId != benVault.runId || len(opened.Nodes) != 1 || opened.Fetched != 1 {
			t.Fatalf("read Ben's hosted session through the production session reader: %v", err)
		}
		node, found := opened.Node(benVault.node.NodeId)
		verified, haveEntry := gilRecord.Reader().Entry(vaultId, benVault.node.Entry.EntryId)
		if !found || node.Invalid != nil || node.State != sidecar.RecordEntryLive || node.Body == nil ||
			node.WriterSidecarId != benId || !bytes.Equal(node.Body.GetItem(), benVault.node.Item) ||
			!bytes.Equal(node.Body.GetItemSha256(), benVault.node.ItemSha256[:]) ||
			!bytes.Equal(node.Body.GetChainSha256(), benVault.node.ChainSha256[:]) ||
			!haveEntry || verified.Leaf != benVault.node.Entry.Leaf || !bytes.Equal(verified.SignedBytes, benVault.signedHeader) {
			t.Fatal("Gil did not verify Ben's original signed session node and item")
		}
		closing.Screens().Showed("gil's phone", "Ben's session", string(node.Body.GetItem()))
		closing.Screens().Says("gil's phone", "Ben's session", userTeam8BenSession)
		refuse(anaVault)
		after := userTeam8ReadSessionReceipts(ctx, t, benConfig, benVault, gilId, share, benVault.allObjects)
		for id, prior := range headerReceipts {
			if after[id] != prior {
				t.Fatal("opening the body changed a previously receipted header object")
			}
		}
		// Bypass the Record reader cache and reopen the actual body file in EVS.
		var body bytes.Buffer
		file, err := evsFileModeEvs(t, gilDevice).Repo(vaultId).ReadHead(ctx, &sidecar.EvsReadArgs{
			RefName: sidecar.RecordStreamRefName(benId), Path: benVault.bodyPath, Fresh: true,
		}, &body)
		if err != nil || file == nil || file.SignerSidecarId != benId || file.PushId != benVault.bodyPush || file.CommitVersion != benVault.bodyVersion || body.Len() == 0 {
			t.Fatalf("the exact hosted body version could not be reopened: %v", err)
		}
		if again := userTeam8ReadSessionReceipts(ctx, t, benConfig, benVault, gilId, share, benVault.allObjects); !maps.Equal(after, again) {
			t.Fatal("rereading the same physical body created or mutated its receipts")
		}
		t.Logf("Ben verified Gil's signed receipts for %d hosted objects, including the separate session body and key slot", len(after))

		// Ben's vault holds one receipt of Gil's for each object of the session he opened, and Ana's holds none
		for object := range benVault.allObjects {
			closing.Effects().Did(userTeam8ReceiptEffect, hex.EncodeToString([]byte(object)))
		}
		closing.Effects().Read(userTeam8ReceiptEffect, func(ctx context.Context) ([]string, error) {
			keys := []string{}
			for object := range userTeam8ReadSessionReceipts(ctx, t, benConfig, benVault, gilId, share, benVault.allObjects) {
				keys = append(keys, hex.EncodeToString([]byte(object)))
			}
			err := anaVault.vault.ReadDeposits(ctx, gilId, 0, func(deposit *sidecar.EvsDeposit, body io.Reader) error {
				keys = append(keys, "in Ana's vault by push "+deposit.PushId.String())
				return nil
			})
			return keys, err
		})
		record := closing.authorityRecord("audit-shared-session", benConfig, map[sidecar.Id]string{
			ana.Sidecar().Identity().SidecarId: "ana's device", benId: "ben's device", gilId: "gil's device",
		})
		holdUserTeam8Gil(record)
		// Ben and his device, then the one share he signs himself
		record.Holds("member_admit", "by ana's device")
		record.Holds("sidecar_admit", "by ana's device")
		record.Holds("evs_share", "by ben's device")
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

type userTeam8SessionWitness struct {
	vault        *sidecar.EvsRepo
	runId        sidecar.Id
	node         *sidecar.SessionJournaled
	generation   uint64
	signedHeader []byte
	bodyPath     string
	bodyPush     sidecar.Id
	bodyVersion  uint64
	headers      map[string]bool
	allObjects   map[string]bool
}

// A session of one prompt, recorded in the writer's own vault.
func userTeam8WriteSession(ctx context.Context, t testing.TB, writer *sidecart3.T3Device, memberId, directoryId sidecar.Id, prompt string) *userTeam8SessionWitness {
	t.Helper()
	evs := evsFileModeEvs(t, writer)
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("create the author-bound session vault: %v", err)
	}
	ownerKey, err := worldKeysAwaitGeneration(ctx, writer, vault.RepoId(), 1, defaultWorldKeysSettings())
	if err != nil {
		t.Fatalf("%s waits for the author's vault key after creating it: %v", writer.Name, err)
	}
	config := writer.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("follow %s's verified Record routes: %v", writer.Name, err)
	}
	writerId := writer.Sidecar().Identity().SidecarId
	// PrepareDirectWrites verifies all direct destinations, not just the vault.
	// The standing device may still be waiting for its initial directory wrap.
	if slices.Contains(config.State().RepoWriters(directoryId), writerId) {
		if _, err := worldKeysAwaitGeneration(ctx, writer, directoryId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("%s waits for the directory key required by Record startup: %v", writer.Name, err)
		}
	}
	record, err := writer.Sidecar().Record()
	if err != nil {
		t.Fatalf("open %s's Record service: %v", writer.Name, err)
	}
	if err := record.BindMemberReplica(config, evs); err != nil {
		t.Fatalf("bind %s's verified Record replica: %v", writer.Name, err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare %s's Record stream writer with held vault generation %d: %v", writer.Name, ownerKey.Generation(), err)
	}
	runId := sidecar.NewId()
	runs, err := writer.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "codex"}); err != nil {
		t.Fatal(err)
	}
	journal, err := writer.Sidecar().SessionJournal()
	if err != nil {
		t.Fatal(err)
	}
	item, err := json.Marshal(map[string]string{"fixture_session": runId.String(), "prompt": prompt})
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := journal.Journal(ctx, &sidecar.SessionRun{RunId: runId}, &sidecar.SessionNode{
		Key: "fixture prompt", Type: sidecar.SessionNodeMessage, Item: item,
	})
	if err != nil || len(nodes) != 1 || nodes[0].Entry == nil || nodes[0].Entry.LogId != vault.RepoId() || nodes[0].Entry.Spooled {
		t.Fatalf("journal a real signed session node in its author-bound vault: %v", err)
	}
	node := nodes[0]
	if err := journal.TurnEnd(ctx, runId); err != nil {
		t.Fatal(err)
	}
	if err := record.Land(ctx, []*sidecar.RecordEntryRef{node.Entry}); err != nil {
		t.Fatalf("land the signed session node: %v", err)
	}
	streams, err := vault.ReadStreams(ctx, []*sidecar.EvsStreamRead{{RefName: sidecar.RecordStreamRefName(writerId)}})
	for _, stream := range streams {
		defer stream.Close()
	}
	if err != nil || len(streams) != 1 || streams[0].More != 0 || streams[0].Behind != 0 {
		t.Fatalf("read the author's signed hosted stream placements: %v", err)
	}
	witness := &userTeam8SessionWitness{vault: vault, runId: runId, node: node, headers: map[string]bool{}}
	bodyObjects := map[string]bool{}
	fileCount := 0
	var keySlot sidecar.Id
	for _, version := range streams[0].Versions {
		push := version.Statement.Statement.Push
		for _, file := range version.Files {
			fileCount++
			if file.Erased || file.Content == nil || !bytes.Equal(push.GetSignerSidecarId(), writerId.Bytes()) || push.GetGeneration() == 0 {
				t.Fatal("the session's hosted file lacked its signed placement")
			}
			if witness.generation != 0 && witness.generation != push.GetGeneration() {
				t.Fatal("the fixture's session header and body did not use one GKM generation")
			}
			witness.generation = push.GetGeneration()
			raw, err := sidecar.RecordStreamBytes(file.Content)
			if err != nil {
				t.Fatal(err)
			}
			var entry protocol.RecordEntry
			objects := bodyObjects
			if proto.Unmarshal(raw, &entry) == nil && entry.GetHeader() != nil {
				objects = witness.headers
				witness.signedHeader, err = proto.Marshal(entry.GetHeader())
				if err != nil || bridge.VerifySigned(entry.GetHeader(), sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER,
					bridge.SignedKeyAlgDouble, writer.Follower().Client().State().IdentityKey(writerId)) != nil ||
					sidecar.RecordLeafHash(entry.GetHeader().GetBody()) != node.Entry.Leaf || !entry.GetBodyApart() {
					t.Fatal("the stream did not contain the exact signed session header with a deferred body")
				}
				keySlot, err = sidecar.IdFromBytes(entry.GetKeySlotId())
				if err != nil || keySlot == (sidecar.Id{}) {
					t.Fatal("the signed session header lacked its record body key slot")
				}
			} else {
				witness.bodyPush, err = sidecar.IdFromBytes(push.GetPushId())
				if err != nil || witness.bodyPush == (sidecar.Id{}) {
					t.Fatal("the sealed session body lacked its signed push identity")
				}
			}
			for _, id := range file.Entry.GetSlotIds() {
				objects[string(id)] = true
			}
			for _, location := range file.Entry.GetChain() {
				if id := location.GetId(); len(id) != 0 {
					objects[string(id)] = true
				}
			}
		}
	}
	if fileCount != 2 || len(witness.headers) == 0 || len(bodyObjects) == 0 || witness.headers[string(keySlot.Bytes())] || bodyObjects[string(keySlot.Bytes())] {
		t.Fatal("the one-session fixture did not expose disjoint body-key, header and body placements")
	}
	if err := record.Reader().Sync(ctx, vault.RepoId()); err != nil {
		t.Fatalf("verify %s's original session stream locations: %v", writer.Name, err)
	}
	verified, found := record.Reader().EntryOfLeaf(vault.RepoId(), node.Entry.Leaf)
	if !found || len(verified.Copies) != 1 || verified.Copies[0].StreamSidecarId != writerId ||
		verified.Copies[0].BodyPath == "" || verified.Copies[0].BodyVersion == 0 ||
		!bytes.Equal(verified.SignedBytes, witness.signedHeader) {
		t.Fatal("the writer's Record reader did not find the original deferred session body placement")
	}
	witness.bodyPath, witness.bodyVersion = verified.Copies[0].BodyPath, verified.Copies[0].BodyVersion
	witness.allObjects = maps.Clone(witness.headers)
	maps.Copy(witness.allObjects, bodyObjects)
	if len(witness.allObjects) == len(witness.headers) {
		t.Fatal("the separate body introduced no newly receipted object")
	}
	witness.allObjects[string(keySlot.Bytes())] = true
	return witness
}

type userTeam8ReceiptIdentity struct {
	push sidecar.Id
	leaf [32]byte
}

// This is the author's separate hosted EVS client, not Gil's local receipt state.
func userTeam8ReadSessionReceipts(ctx context.Context, t testing.TB, config *sidecar.ConfigClient, session *userTeam8SessionWitness,
	gilId sidecar.Id, share *bridge.AuthPin, expected map[string]bool) map[string]userTeam8ReceiptIdentity {
	t.Helper()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state := config.State()
	publicKey := state.IdentityKey(gilId)
	receipts := map[string]userTeam8ReceiptIdentity{}
	maxBytes := sidecar.DefaultSidecarSettings().Record.DepositByteCount
	err := session.vault.ReadDeposits(ctx, gilId, 0, func(deposit *sidecar.EvsDeposit, body io.Reader) error {
		if deposit.SignerSidecarId != gilId || deposit.PushId == (sidecar.Id{}) || deposit.EntryVersion == 0 ||
			deposit.AuthPin.GetVersion() < share.GetVersion() || !state.OnChain(deposit.AuthPin) ||
			deposit.Size == 0 || deposit.Size > uint64(maxBytes) {
			return errors.New("the receipt deposit did not authenticate Gil under Ben's exact share")
		}
		raw, err := io.ReadAll(io.LimitReader(body, int64(maxBytes)+1))
		defer clear(raw)
		if err != nil || uint64(len(raw)) != deposit.Size {
			return errors.New("the hosted receipt batch was incomplete")
		}
		entries, err := sidecar.RecordDepositBatchParse(sidecar.BlobOf(raw), maxBytes)
		if err != nil || len(entries) != 1 {
			return errors.New("the deposit was not a single signed receipt")
		}
		entry := entries[0]
		defer clear(entry.Key)
		defer clear(entry.Salt)
		var signed bridge.Signed
		if proto.Unmarshal(entry.Signed, &signed) != nil || !bytes.Equal(signed.GetSignerId(), gilId.Bytes()) ||
			bridge.VerifySigned(&signed, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER, bridge.SignedKeyAlgDouble, publicKey) != nil {
			return errors.New("the receipt lacked Gil's valid enrolled-device signature")
		}
		header, err := sidecar.ParseStoredRecordHeader(signed.GetBody())
		if err != nil || header.Kind() != sidecar.RecordKindRead ||
			!bytes.Equal(header.Header.GetWriterSidecarId(), gilId.Bytes()) ||
			!bytes.Equal(header.Header.GetLogId(), session.vault.RepoId().Bytes()) ||
			header.Header.GetPolicyVersion() < share.GetVersion() || header.Header.GetPolicyVersion() > deposit.AuthPin.GetVersion() ||
			header.Header.GetSource() != uint32(sidecar.RecordSourceObserved) {
			return errors.New("the signed receipt did not bind Gil's observed read to Ben's vault and share")
		}
		sealed, err := sidecar.RecordStreamBytes(entry.SealedBody)
		if err != nil {
			return err
		}
		opened, err := sidecar.RecordOpen(header, sealed, entry.Key, entry.Salt)
		defer clear(opened)
		var read protocol.ReadBody
		if err != nil || proto.Unmarshal(opened, &read) != nil || sidecar.RecordBodyValidate(sidecar.RecordKindRead, &read) != nil ||
			read.GetPurpose() != uint32(sidecar.RecordReadPurposeRead) || len(read.GetReadLogId()) != 0 {
			return errors.New("the authenticated receipt was not an ordinary read of its own repo")
		}
		identity := userTeam8ReceiptIdentity{push: deposit.PushId, leaf: header.LeafHash()}
		for _, id := range read.GetObjectIds() {
			object := string(id)
			if !expected[object] {
				return errors.New("Gil's receipt named an object outside the witnessed read")
			}
			if _, duplicate := receipts[object]; duplicate {
				return errors.New("the same object was receipted more than once")
			}
			receipts[object] = identity
		}
		return nil
	})
	if err != nil || len(receipts) != len(expected) {
		t.Fatalf("Ben verified receipts for %d of %d exact hosted objects: %v", len(receipts), len(expected), err)
	}
	return receipts
}

// The same ordinary account credential and audit cursor cross a signed
// Auditor-to-Member change. An Owner can still see the same next event.
func TestE2eUserTeam8HostedAuditCursorRoleRevocation(t *testing.T) {
	userTeam8RequirePrivateNamespace(t)
	qualification := qualifyUserTeam(t, "TEAM-8", 2, "")
	closing := newCaseClose(t, "TEAM-8", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Gil reads the log of what Ana did to the Team"
	closing.leaveOut("the case changes one role and moves no metered file", sidecartest.CaseCheckMoney)
	closing.leaveOut("each page and the one role change are read where they land", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case reads what api answers Gil's exporter; TestE2eUserTeam8GilReadsEveryAct reads his phone", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		world, team, gil := userTeam8CompanionWorld(ctx, t, "audit-cursor-revocation")
		defer world.Close()
		ana := team.Owner.Devices()[0]
		userTeam8OpenSession(ctx, t, team.NetworkId, team.Owner, model.NetworkMemberRoleOwner)
		userTeam8OpenSession(ctx, t, team.NetworkId, gil, model.NetworkMemberRoleAuditor)
		bearer := gil.Root
		api := world.T3().Api()
		page := func(path, credential string) *model.GetNetworkAdminEventsResult {
			t.Helper()
			status, raw, err := api.Call(ctx, http.MethodGet, path, credential, nil)
			var response model.GetNetworkAdminEventsResult
			if err != nil || status != http.StatusOK || json.Unmarshal(raw, &response) != nil || len(response.Events) != 1 {
				t.Fatalf("audit page from %s returned HTTP %d and %d events: %v", path, status, len(response.Events), err)
			}
			return &response
		}
		const route = "/network/admin-events"
		first := page(route+"?limit=1", bearer)
		if !first.More || first.Events[0].Seq <= 0 {
			t.Fatal("Gil did not obtain a live audit export cursor")
		}
		next := fmt.Sprintf("%s?limit=1&after=%d", route, first.Events[0].Seq)
		exported := page(next, bearer)
		if exported.Events[0].Seq != first.Events[0].Seq+1 ||
			model.VerifyNetworkAdminEventResults(team.NetworkId, append(slices.Clone(first.Events), exported.Events...)) != nil {
			t.Fatal("Gil's two export pages did not join along the verified chain")
		}
		// api's answer to the role Ana signs is lost: her laptop says that it is pending and posts it again, and Gil's role ends
		// once, as the log and api both have it
		if qualification.falls() {
			lost := qualification.put(t, world, userLostStatement(ana.Sidecar().Identity().ClientId))
			_, err := team.ChangeRole(ctx, ana, gil, bridge.MemberRole_MEMBER_ROLE_MEMBER)
			lost()
			if !errors.Is(err, sidecar.ErrSidecarActPending) {
				t.Fatalf("Ana takes Gil's role back and no answer comes: %v", err)
			}
			userPostAgain(ctx, t, ana.Sidecar())
			if err := team.Sync(ctx, userTeamTip(ctx, t, ana)); err != nil {
				t.Fatal(err)
			}
		} else if _, err := team.ChangeRole(ctx, ana, gil, bridge.MemberRole_MEMBER_ROLE_MEMBER); err != nil {
			t.Fatal(err)
		}
		pin := ana.Follower().Client().Pin()
		if err := team.AwaitServerRole(ctx, gil, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		// or the api that ended his role starts again. State: Gil's row at api and what his session may read, which the new
		// process takes from the stores and must not give back to the bearer and the cursor he still holds
		qualification.checkpoint(t, world, userTeamApi)
		state, err := gil.Devices()[0].Follower().Client().WaitFor(ctx, pin.GetVersion())
		if err != nil || !state.OnChain(pin) || state.Member(gil.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_MEMBER {
			t.Fatalf("Gil's admitted replica did not verify the signed role downgrade: %v", err)
		}
		status, raw, err := api.Call(ctx, http.MethodGet, next, bearer, nil)
		if err != nil || status != http.StatusForbidden || bytes.Contains(raw, []byte(exported.Events[0].ChainSha256)) ||
			bytes.Contains(raw, []byte(`"events"`)) {
			t.Fatalf("the old credential and cursor did not return a data-free HTTP 403 after demotion: HTTP %d, %v", status, err)
		}
		owner := page(next, team.Owner.Root)
		if owner.Events[0].Seq != exported.Events[0].Seq || owner.Events[0].ChainSha256 != exported.Events[0].ChainSha256 {
			t.Fatal("the authorized Owner's same cursor did not retain the original audit event")
		}
		t.Log("Gil's still-held session and export cursor returned HTTP 403 after the signed role downgrade; Ana verified the original continuation")
		record := closing.authorityRecord("audit-cursor-revocation", ana.Follower().Client(), map[sidecar.Id]string{
			ana.Sidecar().Identity().SidecarId: "ana's device", gil.Devices()[0].Sidecar().Identity().SidecarId: "gil's device",
		})
		holdUserTeam8Gil(record)
		// Gil is an ordinary member again
		record.Holds("member_admit", "by ana's device")
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
