//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_page_console

// SITE-5 drives the SDK page Worker's JSON requests from Go. The team uses
// the normal API, EVS and GKM fixture services. Native memory instances stand
// in for the page's IndexedDB and its surrounding browser document.
// The private workspace includes the SDK's nested js module when it selects
// sidecar_page_console.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk/js/sidecarworker"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// An Admin reads the team and its shared content through a read-only page
// Worker. The page signer refuses a role change, and Ana revokes the open page.
func TestE2eUserSite5(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.NetworkCount = 0
		world := NewWorld(t, settings)
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "site-console"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "the browser console's team", err, nil)
		}
		ana := team.Owner.Devices()[0]
		join := func(name string, role bridge.MemberRole) (*WorldTeamMember, *sidecart3.T3Device) {
			t.Helper()
			person, err := world.NewPerson(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			invite, err := team.Invite(ctx, team.Owner, ana, person.Email, role)
			if err != nil {
				t.Fatalf("invite %s: %v", name, err)
			}
			member, err := team.Accept(ctx, person, invite)
			if err != nil {
				t.Fatalf("%s accepts the team: %v", name, err)
			}
			if _, err := team.AdmitMember(ctx, ana, member); err != nil {
				t.Fatalf("admit %s: %v", name, err)
			}
			if role == bridge.MemberRole_MEMBER_ROLE_ADMIN {
				if _, err := team.SetAdmins(ctx, ana, []*WorldTeamMember{member}); err != nil {
					t.Fatalf("set %s's admin role: %v", name, err)
				}
				if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleAdmin); err != nil {
					t.Fatalf("mirror %s's admin role: %v", name, err)
				}
			}
			devices, err := team.AddMemberDevices(ctx, member, invite, 1)
			if err != nil {
				t.Fatalf("%s's native device: %v", name, err)
			}
			return member, devices[0]
		}
		ben, benPhone := join("ben", bridge.MemberRole_MEMBER_ROLE_ADMIN)
		cleo, cleoWriter := join("cleo", bridge.MemberRole_MEMBER_ROLE_MEMBER)

		// A native fixture credential enrolls the candidate. Ben confirms
		// the candidate's read-only terms from the existing consented device.
		pages, err := team.EnrollMemberDevices(ctx, ben, 1, "ben-page")
		if err != nil {
			t.Fatalf("enroll Ben's candidate: %v", err)
		}
		page := pages[0]
		pageId := page.Sidecar().Identity().SidecarId
		if err := team.admitBy(ctx, benPhone, page, ben.MemberId, uint32(bridge.SidecarCapability_SIDECAR_CAPABILITY_READ_ONLY)); err != nil {
			t.Fatalf("Ben confirms the page: %v", err)
		}
		if err := benPhone.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if err := team.Follow(ctx, pages); err != nil {
			t.Fatalf("page's member replica: %v", err)
		}
		pageConfig := page.Follower().Client()
		pageEvs, err := page.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		pageRecord, err := page.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := pageRecord.BindMemberReplica(pageConfig, pageEvs); err != nil {
			t.Fatalf("bind the Worker's verified record streams: %v", err)
		}
		pageDirectory, err := page.Sidecar().DirectoryClient()
		if err != nil {
			t.Fatal(err)
		}
		cards, err := sidecar.NewDirectoryEvsCards(&sidecar.DirectoryEvsCardsArgs{Client: pageEvs})
		if err != nil {
			t.Fatal(err)
		}
		pageDirectory.Bind(cards, func() sidecar.DirectoryAuthView {
			return sidecar.NewDirectoryAuthView(pageConfig.State())
		})

		// Cleo writes the shared team record through her own EVS client.
		sharedRepo, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := sharedRepo.RepoId()
		if _, err := team.Grant(ctx, ana, repoId, cleo.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatalf("grant Cleo's writer: %v", err)
		}
		if _, err := team.Grant(ctx, ana, repoId, ben.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
			t.Fatalf("grant Ben's reader: %v", err)
		}
		for _, key := range []struct {
			device *sidecart3.T3Device
			repoId sidecar.Id
		}{
			{device: cleoWriter, repoId: repoId},
			{device: page, repoId: repoId},
			{device: page, repoId: team.DirectoryId()},
		} {
			if _, err := worldKeysAwaitGeneration(ctx, key.device, key.repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("load the verified repo key on %s: %v", key.device.Name, err)
			}
		}
		const recordPath = "team/meeting.txt"
		const recordText = "Cleo's fixture team meeting notes\n"
		cleoEvs, err := cleoWriter.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cleoEvs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{Path: recordPath, Content: strings.NewReader(recordText), Size: int64(len(recordText))}); err != nil {
			t.Fatalf("Cleo writes the team record: %v", err)
		}

		worker, err := sidecarworker.NewWorker(&sidecarworker.WorkerArgs{
			Sidecar: page.Sidecar(),
			Repo:    func(id sidecar.Id) (sidecarworker.WorkerRepo, error) { return pageEvs.Repo(id), nil },
			Drops:   func(id sidecar.Id) (sidecarworker.WorkerDrops, error) { return pageEvs.Repo(id), nil },
			Records: func() (sidecarworker.WorkerRecords, error) { return pageRecord.Reader(), nil },
			Directory: func() (sidecarworker.WorkerDirectory, error) {
				return pageDirectory, nil
			},
			Config: func() (*sidecarworker.WorkerConfigState, error) {
				state, head, policy, err := pageConfig.ReadMemberView(ctx)
				if err != nil {
					return nil, err
				}
				return &sidecarworker.WorkerConfigState{State: state, Head: head, Local: policy}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		pageBearer := strings.TrimPrefix(page.Bearer(), "Bearer ")
		if pageBearer == "" {
			t.Fatal("the admitted page has no fixture credential")
		}
		call := func(request sidecarworker.Request) *sidecarworker.Reply {
			t.Helper()
			wire, err := json.Marshal(&request)
			if err != nil {
				t.Fatal(err)
			}
			answer := worker.HandleJson(ctx, wire)
			if bytes.Contains(answer, []byte(pageBearer)) {
				t.Fatal("the page response contained its Worker's credential")
			}
			var reply sidecarworker.Reply
			if err := json.Unmarshal(answer, &reply); err != nil || reply.Id != request.Id {
				t.Fatalf("%s frame reply did not correlate: %v", request.Operation, err)
			}
			return &reply
		}
		config := call(sidecarworker.Request{Id: "console-config", Operation: sidecarworker.OperationConfigView})
		if !config.Ok || config.Config == nil || config.Config.NetworkId != team.NetworkId.String() || config.Config.Policy == nil || !config.Config.Policy.HasDocument {
			t.Fatalf("page could not read the team's verified rules: %s", config.Code)
		}
		for _, expected := range []struct{ id, role string }{
			{id: team.Owner.MemberId.String(), role: "owner"},
			{id: ben.MemberId.String(), role: "admin"},
			{id: cleo.MemberId.String(), role: "member"},
		} {
			if !slices.ContainsFunc(config.Config.Members, func(member *sidecarworker.ConfigMemberView) bool {
				return member.MemberId == expected.id && member.Role == expected.role
			}) {
				t.Fatalf("the page omitted member %s as %s", expected.id, expected.role)
			}
		}
		if !slices.ContainsFunc(config.Config.Sidecars, func(device *sidecarworker.ConfigSidecarView) bool {
			return device.SidecarId == pageId.String() && device.MemberId == ben.MemberId.String() && device.State == "live" && device.ReadOnly
		}) {
			t.Fatal("the verified page view did not show Ben's read-only device")
		}
		directory := call(sidecarworker.Request{Id: "team-directory", Operation: sidecarworker.OperationDirectoryView})
		if !directory.Ok || directory.Directory == nil || directory.Directory.DirectoryId != team.DirectoryId().String() {
			t.Fatalf("page could not read the team's directory: %s", directory.Code)
		}
		drops := call(sidecarworker.Request{Id: "team-drops", Operation: sidecarworker.OperationDropStates, RepoId: repoId.String()})
		if !drops.Ok || drops.DropStates == nil || drops.DropStates.RepoId != repoId.String() || len(drops.DropStates.Drops) != 0 {
			t.Fatalf("page did not see the record repo's empty drop list: %s", drops.Code)
		}
		read := sidecarworker.Request{Id: "shared-record", Operation: sidecarworker.OperationReadView, RepoId: repoId.String(), Path: recordPath}
		record := call(read)
		if !record.Ok || record.File == nil || record.File.SignerSidecarId != cleoWriter.Sidecar().Identity().SidecarId.String() ||
			record.File.ContentBase64 != base64.StdEncoding.EncodeToString([]byte(recordText)) {
			t.Fatalf("page did not open Cleo's signed shared record: %s", record.Code)
		}

		// The general repo above does not require receipts. Cleo shares a
		// record from her owner-bound vault with this exact page device.
		archive := writeUserSite5Archive(ctx, t, cleoWriter, cleoEvs, cleo.MemberId)
		vaultId := archive.vault.RepoId()
		cleoId := cleoWriter.Sidecar().Identity().SidecarId
		share, err := team.FileStatement(ctx, cleoWriter, bridge.SignedType_SIGNED_EVS_SHARE, &protocol.EvsShare{
			RepoId: vaultId.Bytes(), Subject: pageId.Bytes(),
		})
		if err != nil {
			t.Fatalf("Cleo shares her vault with Ben's page: %v", err)
		}
		cleoConfig := cleoWriter.Follower().Client()
		for _, config := range []*sidecar.ConfigClient{cleoConfig, pageConfig} {
			state, err := config.WaitFor(ctx, share.GetVersion())
			if err != nil {
				t.Fatalf("follow Cleo's vault share: %v", err)
			}
			shares := state.Repo(vaultId).GetShares()
			if !state.OnChain(share) || len(shares) != 1 || shares[0].GetAt() != share.GetVersion() ||
				!bytes.Equal(shares[0].GetSigner(), cleoId.Bytes()) || !bytes.Equal(shares[0].GetSubject(), pageId.Bytes()) ||
				!slices.Contains(state.RepoReaders(vaultId), pageId) ||
				slices.Contains(state.RepoWriters(vaultId), pageId) ||
				slices.Contains(state.RepoReaders(vaultId), benPhone.Sidecar().Identity().SidecarId) {
				t.Fatal("the signed vault share did not give read access to Ben's page alone")
			}
		}
		generation := archive.push.GetGeneration()
		if _, err := worldKeysAwaitGeneration(ctx, page, vaultId, generation, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("deliver the signed archive generation to the page: %v", err)
		}
		key, err := page.Gkm.RepoKey(ctx, vaultId, generation)
		if err != nil || key == nil || !bytes.Equal(key.Commitment(), archive.push.GetGenerationCommitment()) ||
			!bytes.Equal(key.GroupId().Bytes(), archive.push.GetGroupId()) {
			t.Fatalf("the page did not receive the key for Cleo's signed archive push: %v", err)
		}

		verifyUserSite5Receipts(ctx, t, cleoConfig, archive, pageId, share, 0)
		openArchive := sidecarworker.Request{Id: "shared-vault-context", Operation: sidecarworker.OperationRecordView, LogId: vaultId.String()}
		archived := call(openArchive)
		if !archived.Ok || archived.Record == nil || archived.Record.LogId != vaultId.String() ||
			!slices.ContainsFunc(archived.Record.Entries, func(entry *sidecarworker.RecordEntryView) bool {
				return entry.EntryId == archive.entryId.String() && entry.WriterSidecarId == cleoId.String() &&
					entry.RunId == archive.runId.String() && entry.Kind == "context" && entry.Source == "observed" &&
					entry.State == "live" && !entry.BodyInvalid && entry.BodyBase64 == archive.bodyBase64
			}) {
			t.Fatalf("the page did not open Cleo's original signed vault context: %s", archived.Code)
		}
		first := verifyUserSite5Receipts(ctx, t, cleoConfig, archive, pageId, share, 2)

		// Read the same physical record again through read_view, so the
		// Record reader's cached entry cannot stand in for another EVS read.
		repeated := call(sidecarworker.Request{
			Id: "same-archive-object", Operation: sidecarworker.OperationReadView, RepoId: vaultId.String(),
			Ref: string(sidecar.RecordStreamRefName(cleoId)), Path: archive.path,
			Version: strconv.FormatUint(archive.pathVersion, 10),
		})
		if !repeated.Ok || repeated.File == nil || repeated.File.SignerSidecarId != cleoId.String() ||
			repeated.File.PushId != archive.pushId.String() || repeated.File.ContentBase64 != archive.entryBase64 {
			t.Fatalf("the page could not reread the exact EVS record: %s", repeated.Code)
		}
		again := verifyUserSite5Receipts(ctx, t, cleoConfig, archive, pageId, share, 2)
		if !maps.Equal(first, again) {
			t.Fatal("rereading the same archive object changed the committed receipts")
		}
		t.Log("Cleo verified signed read receipts for the record file and body key slot opened by Ben's read-only Worker")

		// The Worker rejects the unsupported action. The native page identity
		// refuses to sign the corresponding config write.
		refused := call(sidecarworker.Request{Id: "change-role", Operation: "change_role"})
		if refused.Ok || refused.Code != sidecarworker.CodeUnknownOperation {
			t.Fatalf("page offered a role-change operation: %s", refused.Code)
		}
		before := ana.Follower().Client().Pin()
		_, err = team.SetAdmins(ctx, page, []*WorldTeamMember{cleo})
		if !errors.Is(err, sidecar.ErrSidecarSignReadOnly) {
			t.Fatalf("read-only page did not refuse to sign a role change: %v", err)
		}
		if err := ana.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if after := ana.Follower().Client().Pin(); !proto.Equal(before, after) {
			t.Fatal("refused page action advanced the team's verified authorization state")
		}
		revoked, err := team.RevokeDevice(ctx, ana, page, bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED)
		if err != nil {
			t.Fatalf("Ana revokes the open page: %v", err)
		}
		if row := ana.Follower().Client().State().SidecarRow(pageId); row.GetRevokedAt() != revoked.GetVersion() {
			t.Fatal("the revocation did not reach the verified team state")
		}
		read.Id = "after-revocation"
		if result := call(read); result.Ok || result.File != nil || result.Code != sidecarworker.CodeRefused {
			t.Fatalf("the already-open page was not refused after revocation: %s", result.Code)
		}
		openArchive.Id = "archive-after-revocation"
		if result := call(openArchive); result.Ok || result.Record != nil || result.Code != sidecarworker.CodeRefused {
			t.Fatalf("the revoked page kept access to Cleo's signed vault context: %s", result.Code)
		}
		var retained bytes.Buffer
		if _, err := cleoEvs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: recordPath}, &retained); err != nil || retained.String() != recordText {
			t.Fatalf("Cleo could not read her record after the page's revocation: %v", err)
		}
	})
}

type userSite5Archive struct {
	vault       *sidecar.EvsRepo
	entryId     sidecar.Id
	runId       sidecar.Id
	bodyBase64  string
	entryBase64 string
	push        *protocol.EvsPush
	pushId      sidecar.Id
	path        string
	pathVersion uint64
	fileObjects map[string]bool
	bodyKeySlot sidecar.Id
}

// Cleo commits one normal Record entry. Her authenticated stream read
// identifies its signed EVS placement before the page receives the share.
func writeUserSite5Archive(ctx context.Context, t testing.TB, cleo *sidecart3.T3Device, evs *sidecar.EvsClient, memberId sidecar.Id) userSite5Archive {
	t.Helper()
	vault, err := evs.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true,
	})
	if err != nil {
		t.Fatalf("create Cleo's owner-bound vault: %v", err)
	}
	record, err := cleo.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(cleo.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("prepare Cleo's vault writer: %v", err)
	}
	// Coordination notes route to the Team directory. A context entry
	// gives this member's vault its original captured record.
	runId := sidecar.NewId()
	runs, err := cleo.Sidecar().Runs()
	if err != nil {
		t.Fatalf("open Cleo's run store: %v", err)
	}
	if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "codex"}); err != nil {
		t.Fatalf("create Cleo's fixture run: %v", err)
	}
	body := &protocol.ContextBody{Stage: 1, Harness: "codex", Title: "Cleo's retained fixture context for the team console"}
	refs, err := record.Writer().Append(&sidecar.RecordDraft{
		Kind: sidecar.RecordKindContext, Source: sidecar.RecordSourceObserved, RunId: &runId, Body: body,
	})
	if err != nil {
		t.Fatalf("append Cleo's signed vault context: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("Cleo's context produced %d refs, wanted one vault ref", len(refs))
	}
	ref := refs[0]
	if ref == nil || ref.Spooled {
		t.Fatal("Cleo's context lacked an immediately signed record ref")
	}
	if ref.LogId != vault.RepoId() {
		t.Fatalf("Cleo's context routed to %s, wanted vault %s", ref.LogId, vault.RepoId())
	}
	if err := record.Land(ctx, refs); err != nil {
		t.Fatalf("publish Cleo's signed vault context: %v", err)
	}
	cleoId := cleo.Sidecar().Identity().SidecarId
	streams, err := vault.ReadStreams(ctx, []*sidecar.EvsStreamRead{{RefName: sidecar.RecordStreamRefName(cleoId)}})
	for _, stream := range streams {
		defer stream.Close()
	}
	if err != nil || len(streams) != 1 || streams[0].More != 0 || streams[0].Behind != 0 ||
		len(streams[0].Versions) != 1 || len(streams[0].Versions[0].Files) != 1 {
		t.Fatalf("read the single signed file in Cleo's vault stream: %v", err)
	}
	version := streams[0].Versions[0]
	push := version.Statement.Statement.Push
	pushId, err := sidecar.IdFromBytes(push.GetPushId())
	if err != nil || push.GetGeneration() == 0 || !bytes.Equal(push.GetSignerSidecarId(), cleoId.Bytes()) {
		t.Fatal("Cleo's verified archive push did not identify its writer and generation")
	}
	file := version.Files[0]
	if file.Erased || file.Content == nil {
		t.Fatal("Cleo's signed vault context did not have a readable EVS file")
	}
	encoded, err := sidecar.RecordStreamBytes(file.Content)
	if err != nil {
		t.Fatalf("read Cleo's recorded entry: %v", err)
	}
	stored := &protocol.RecordEntry{}
	if proto.Unmarshal(encoded, stored) != nil ||
		bridge.VerifySigned(stored.GetHeader(), sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER,
			bridge.SignedKeyAlgEd25519, cleo.Follower().VerifiedState().IdentityKey(cleoId)) != nil ||
		sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != ref.Leaf {
		t.Fatal("the signed EVS placement did not contain Cleo's exact original record")
	}
	fileObjects := map[string]bool{}
	for _, location := range file.Entry.GetChain() {
		if id := location.GetId(); len(id) != 0 {
			fileObjects[string(id)] = true
		}
	}
	for _, id := range file.Entry.GetSlotIds() {
		fileObjects[string(id)] = true
	}
	if len(fileObjects) == 0 {
		t.Fatal("the signed vault entry had no physical EVS objects to receipt")
	}
	bodyKeySlot, err := sidecar.IdFromBytes(stored.GetKeySlotId())
	if err != nil || bodyKeySlot == (sidecar.Id{}) || fileObjects[string(bodyKeySlot.Bytes())] ||
		!slices.ContainsFunc(version.Payload.NewObjects, func(object *sidecar.EvsNewObject) bool {
			return object.Kind == protocol.EvsNewObjectKind_EVS_NEW_OBJECT_SLOT && bytes.Equal(object.Id, bodyKeySlot.Bytes())
		}) {
		t.Fatal("the signed archive push did not introduce the record's separate body key slot")
	}
	bodyBytes, err := proto.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	path, err := sidecar.RecordStreamPath(ref.Seq)
	if err != nil {
		t.Fatal(err)
	}
	return userSite5Archive{
		vault: vault, entryId: ref.EntryId, runId: runId, bodyBase64: base64.StdEncoding.EncodeToString(bodyBytes),
		entryBase64: base64.StdEncoding.EncodeToString(encoded), push: push, pushId: pushId,
		path: path, pathVersion: file.Entry.GetVersion(), fileObjects: fileObjects, bodyKeySlot: bodyKeySlot,
	}
}

type userSite5Receipt struct {
	pushId sidecar.Id
	leaf   [sha256.Size]byte
}

// The vault owner reads the page's standing deposits through her own EVS
// client and authenticates both the deposit and its signed receipt body.
func verifyUserSite5Receipts(ctx context.Context, t testing.TB, config *sidecar.ConfigClient, archive userSite5Archive,
	pageId sidecar.Id, share *bridge.AuthPin, want int) map[sidecar.EvsToken]userSite5Receipt {
	t.Helper()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("follow the page receipt's signed configuration: %v", err)
	}
	state := config.State()
	key := state.IdentityKey(pageId)
	maxBytes := sidecar.DefaultSidecarSettings().Record.DepositByteCount
	receipts := map[sidecar.EvsToken]userSite5Receipt{}
	fileRead, keyRead := false, false
	err := archive.vault.ReadDeposits(ctx, pageId, 0, func(deposit *sidecar.EvsDeposit, body io.Reader) error {
		if deposit.SignerSidecarId != pageId || deposit.AuthPin.GetVersion() < share.GetVersion() ||
			!state.OnChain(deposit.AuthPin) || deposit.Size == 0 || deposit.Size > uint64(maxBytes) {
			return errors.New("receipt deposit did not authenticate the page under Cleo's share")
		}
		encoded, err := io.ReadAll(io.LimitReader(body, int64(maxBytes)+1))
		defer clear(encoded)
		if err != nil || uint64(len(encoded)) != deposit.Size {
			return errors.New("receipt deposit body was incomplete")
		}
		entries, err := sidecar.RecordDepositBatchParse(sidecar.BlobOf(encoded), maxBytes)
		if err != nil || len(entries) != 1 {
			return errors.New("receipt deposit did not carry one record")
		}
		entry := entries[0]
		defer clear(entry.Key)
		defer clear(entry.Salt)
		signed := &bridge.Signed{}
		if proto.Unmarshal(entry.Signed, signed) != nil || !bytes.Equal(signed.GetSignerId(), pageId.Bytes()) ||
			bridge.VerifySigned(signed, sidecar.RecordEntryPurpose, bridge.SignedType_SIGNED_RECORD_HEADER, bridge.SignedKeyAlgEd25519, key) != nil {
			return errors.New("receipt record did not carry the page's authentic signature")
		}
		header, err := sidecar.ParseStoredRecordHeader(signed.GetBody())
		if err != nil || !bytes.Equal(header.Header.GetWriterSidecarId(), pageId.Bytes()) ||
			!bytes.Equal(header.Header.GetLogId(), archive.vault.RepoId().Bytes()) ||
			header.Header.GetPolicyVersion() < share.GetVersion() || header.Header.GetPolicyVersion() > deposit.AuthPin.GetVersion() ||
			header.Kind() != sidecar.RecordKindRead || header.Header.GetSource() != uint32(sidecar.RecordSourceObserved) {
			return errors.New("receipt did not describe an observed read in Cleo's vault")
		}
		sealed, err := sidecar.RecordStreamBytes(entry.SealedBody)
		if err != nil {
			return errors.New("receipt's sealed body was unavailable")
		}
		opened, err := sidecar.RecordOpen(header, sealed, entry.Key, entry.Salt)
		defer clear(opened)
		read := &protocol.ReadBody{}
		if err != nil || proto.Unmarshal(opened, read) != nil || sidecar.RecordBodyValidate(sidecar.RecordKindRead, read) != nil ||
			read.GetPurpose() != uint32(sidecar.RecordReadPurposeRead) || len(read.GetReadLogId()) != 0 {
			return errors.New("receipt did not describe an ordinary read")
		}
		ids := read.GetObjectIds()
		if len(ids) == 1 && bytes.Equal(ids[0], archive.bodyKeySlot.Bytes()) {
			if keyRead {
				return errors.New("the record body key slot received a duplicate receipt")
			}
			keyRead = true
		} else {
			seen := map[string]bool{}
			for _, id := range ids {
				seen[string(id)] = true
			}
			if !maps.Equal(seen, archive.fileObjects) || len(seen) != len(ids) {
				return errors.New("receipt object IDs differed from Cleo's signed EVS file")
			}
			if fileRead {
				return errors.New("the signed EVS file received a duplicate receipt")
			}
			fileRead = true
		}
		receipts[deposit.EntryId] = userSite5Receipt{pushId: deposit.PushId, leaf: header.LeafHash()}
		return nil
	})
	if err != nil || len(receipts) != want || (want != 0 && (!fileRead || !keyRead)) {
		t.Fatalf("Cleo verified %d signed page receipts, wanted %d: %v", len(receipts), want, err)
	}
	return receipts
}
