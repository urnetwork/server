//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A team member discloses a run with or without its vault content. Erasing the
// private entry and its team projection preserves the proof and its signed gap.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"google.golang.org/protobuf/proto"
)

// REC-5's disclosure and erasure flow on the hosted stack. An auditor verifies
// a packet offline and a second consented device shows the erasure through SDK.
func TestE2eUserVaultDisclosureAndErasure(t *testing.T) {
	runUserVaultDisclosureAndErasure(t, "", nil)
}

// Shares the hosted fixture with the separately named proof case.
func runUserVaultDisclosureAndErasure(t *testing.T, proofCli string, stock *userRec5StockRun) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t)
		defer world.Close()
		defer space.Close()
		if stock != nil {
			stock.watch(world)
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "vault-review"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "set up the team", err, nil)
		}
		laptop := team.Owner.Devices()[0]
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		phoneIdentity := phone.app.Core().Identity()
		if phoneIdentity == nil || phoneIdentity.SidecarId == laptop.Sidecar().Identity().SidecarId {
			t.Fatal("the SDK phone needs its own team device identity")
		}
		admission, err := laptop.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
			SidecarId: phoneIdentity.SidecarId, MemberId: team.Owner.MemberId, IdentityPublicKey: phoneIdentity.IdentityPublicKey,
		})
		if err != nil {
			t.Fatalf("preview the phone's admission: %v", err)
		}
		if err := laptop.Sidecar().DecideApproval(ctx, admission, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("consent to the phone's admission: %v", err)
		}
		phoneFollower := phone.app.Core().ConfigFollower()
		if phoneFollower == nil {
			t.Fatal("the SDK phone did not attach its configuration follower")
		}
		phoneConfig, err := phoneFollower.WaitStanding(ctx)
		if err != nil {
			t.Fatalf("follow the verified team configuration on the phone: %v", err)
		}
		phoneEvs := phone.app.GetEvs()
		if phoneEvs == nil {
			t.Fatal("the SDK phone did not attach EVS")
		}
		phoneRecord, err := phone.app.Core().Record()
		if err != nil {
			t.Fatalf("open the consented phone's record: %v", err)
		}
		teamRepo, err := team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_TEAM_RECORD)
		if err != nil {
			world.FailProgress(t, "create the team log", err, nil)
		}
		vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			world.FailProgress(t, "create the member vault", err, nil)
		}
		teamLogId := teamRepo.RepoId()
		for _, logId := range []sidecar.Id{vaultId, teamLogId} {
			if _, err := worldKeysAwaitGeneration(ctx, laptop, logId, 1, defaultWorldKeysSettings()); err != nil {
				world.FailProgress(t, "read the hosted record key", err, nil)
			}
		}
		if _, err := phoneConfig.WaitFor(ctx, laptop.Follower().VerifiedState().Pin().GetVersion()); err != nil {
			t.Fatalf("read the signed log and vault registrations on the phone: %v", err)
		}
		for _, logId := range []sidecar.Id{vaultId, teamLogId} {
			if erasures := readUserVaultErasures(t, ctx, phoneEvs, logId); erasures.Len() != 0 {
				t.Fatalf("the phone shows %d erasures before the user's decision", erasures.Len())
			}
		}
		record, err := laptop.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.BindMemberReplica(laptop.Follower().Client(), laptop.Sidecar().EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := record.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the member's record writer: %v", err)
		}
		if err := record.Log().On(ctx, &sidecar.RecordLogOnArgs{LogId: teamLogId, Confirmed: true}); err != nil {
			t.Fatalf("enable the team's verifiable log: %v", err)
		}

		privateTitle := "Private title " + sidecar.NewId().String()
		privatePath := "internal/" + sidecar.NewId().String() + ".go"
		capture := world.T3().Net().Capture()
		capture.Forbid("the run title", []byte(privateTitle))
		capture.Forbid("the changed path", []byte(privatePath))
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		checkPrivacy := func() {
			t.Helper()
			for _, finding := range capture.Scan() {
				t.Errorf("the privacy scan found %s in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
			objects, redisKeys, rows := stores.Counts()
			if objects == 0 || redisKeys == 0 || rows == 0 || len(stores.Errors()) != 0 {
				t.Fatalf("the privacy scan read %d objects, %d Redis keys and %d rows: %v", objects, redisKeys, rows, stores.Errors())
			}
		}

		runId := sidecar.NewId()
		runs, err := laptop.Sidecar().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "claude-code"}); err != nil {
			t.Fatal(err)
		}
		const oldContents = "return oldLimit"
		const newContents = "return newLimit"
		beforeSha256 := sha256.Sum256([]byte(oldContents))
		afterSha256 := sha256.Sum256([]byte(newContents))
		change := &protocol.ChangeBody{
			PathCount: 1, EditCount: 1, Capture: 1,
			Paths: []*protocol.ChangedPath{{Path: privatePath, BeforeSha256: beforeSha256[:], AfterSha256: afterSha256[:], Attribution: 1}},
		}
		if proofCli != "" {
			change.BaseCommit, change.Commits = userRec5GitChange(t, ctx, privatePath, oldContents, newContents)
		}
		file := func(kind sidecar.RecordKind, source sidecar.RecordSource, body proto.Message) (vaultEntryId, teamEntryId sidecar.Id) {
			t.Helper()
			refs, err := record.Writer().Append(&sidecar.RecordDraft{Kind: kind, Source: source, RunId: &runId, Body: body})
			if err != nil {
				t.Fatalf("capture %s: %v", kind, err)
			}
			if len(refs) != 2 || refs[0].LogId != vaultId || refs[1].LogId != teamLogId {
				t.Fatalf("capture %s did not file one vault entry and one team projection", kind)
			}
			if err := record.Land(ctx, refs); err != nil {
				t.Fatalf("commit %s to EVS: %v", kind, err)
			}
			return refs[0].EntryId, refs[1].EntryId
		}
		contextBody := &protocol.ContextBody{
			Stage: 1, Harness: "claude-code", Model: "fixture-model", Title: privateTitle,
		}
		vaultEntryId, teamEntryId := file(sidecar.RecordKindContext, sidecar.RecordSourceHook, contextBody)
		_, changeId := file(sidecar.RecordKindChange, sidecar.RecordSourceObserved, change)
		if err := phoneRecord.Reader().Sync(ctx, vaultId); err != nil {
			t.Fatalf("read the captured run in the phone's vault: %v", err)
		}
		if _, err := phoneRecord.Reader().FetchBodies(ctx, vaultId, nil); err != nil {
			t.Fatalf("open the vault bodies on the phone: %v", err)
		}
		entry, ok := phoneRecord.Reader().Entry(vaultId, vaultEntryId)
		var phoneContext protocol.ContextBody
		if !ok || proto.Unmarshal(entry.Body, &phoneContext) != nil || phoneContext.Title != privateTitle {
			t.Fatal("the consented phone did not open the member's captured context before erasure")
		}
		t.Log("the phone opened the member's context through the hosted vault")
		checkEvs := func(checkpoint userRec5Checkpoint, logId, entryId sidecar.Id, kind sidecar.RecordKind, want proto.Message) {
			t.Helper()
			if stock.at(checkpoint) {
				stock.checkRecord(ctx, t, world, phoneRecord.Reader(), phone.app.Core().EvsClient(),
					laptop.Sidecar().Identity(), logId, entryId, kind, want)
			}
		}
		checkEvs(userRec5AfterVaultOpening, vaultId, vaultEntryId, sidecar.RecordKindContext, contextBody)

		const recipient = "audit.example"
		const purpose = "Review the recorded limit change"
		disclosure := record.Disclosure()
		openArgs := &sidecar.RecordOpenArgs{EntryIds: []sidecar.Id{vaultEntryId}, Recipient: recipient, Purpose: purpose, Confirmed: true}
		discloseArgs := &sidecar.RecordDiscloseArgs{LogId: teamLogId, RunId: &runId, Recipient: recipient, Purpose: purpose}
		var reviewOpening *sidecar.RecordDisclosed
		if proofCli != "" {
			reviewOpening = openUserRec5Review(t, ctx, record, vaultId, runId, laptop.Sidecar().Identity(), change.Commits[0])
		}
		export := func(content [][]byte, expectErased bool) *sidecar.RecordDisclosed {
			t.Helper()
			discloseArgs.Content = content
			plan, err := disclosure.Plan(ctx, discloseArgs)
			if err != nil {
				t.Fatalf("preview the disclosure: %v", err)
			}
			if len(plan.Items) != 2 || plan.Items[0].EntryId != teamEntryId || plan.Items[0].Opened == expectErased ||
				plan.Items[0].Erased != expectErased || plan.Items[0].ContentCount != len(content) ||
				plan.Items[1].EntryId != changeId || !plan.Items[1].Opened || plan.Items[1].Erased {
				t.Fatal("the disclosure preview did not show the expected entries and openings")
			}
			confirmed := *discloseArgs
			confirmed.Confirmed = true
			confirmed.ExpectEntryIds = []sidecar.Id{teamEntryId, changeId}
			packet, err := disclosure.Disclose(ctx, &confirmed)
			if err != nil || packet == nil || packet.ReceiptsOnly {
				t.Fatalf("export the confirmed disclosure: %v", err)
			}
			return packet
		}
		if packet, err := disclosure.Disclose(ctx, discloseArgs); packet != nil || !errors.Is(err, sidecar.ErrRecordDisclosureUnconfirmed) {
			t.Fatalf("the unconfirmed packet was not refused: %v", err)
		}
		for _, changed := range [][]sidecar.Id{{teamEntryId}, {changeId, teamEntryId}} {
			args := *discloseArgs
			args.Confirmed, args.ExpectEntryIds = true, changed
			if packet, err := disclosure.Disclose(ctx, &args); packet != nil || !errors.Is(err, sidecar.ErrRecordDisclosureChanged) {
				t.Fatalf("the changed selection was not refused: %v", err)
			}
		}
		redacted := export(nil, false)
		opened, err := disclosure.Open(ctx, openArgs)
		if err != nil || opened == nil || len(opened.Plan.Items) != 1 || !opened.Plan.Items[0].Opened {
			t.Fatalf("open the author's vault entry: %v", err)
		}
		withContent := export([][]byte{opened.Packet}, false)
		status, err := record.Log().Status(teamLogId)
		if err != nil || status == nil || !status.On || status.LogKey == "" || len(status.Findings) != 0 {
			t.Fatalf("read the verified log's public key: %v", err)
		}
		verify := &sidecar.RecordVerifyArgs{LogKeys: []string{status.LogKey}}
		for _, packet := range []*sidecar.RecordDisclosed{redacted, withContent} {
			checkUserVaultPacket(t, packet, verify, teamLogId, teamEntryId, changeId, true, packet == withContent)
			if bytes.Contains(packet.Packet, []byte(privateTitle)) != (packet == withContent) || bytes.Contains(packet.Packet, []byte(privatePath)) {
				t.Fatal("the packet showed private fields outside the selected opening")
			}
		}
		checkUserVaultProofRefusal(t, redacted.Packet, verify)
		var auditor *userRec5Auditor
		var provedChange *protocol.ChangeBody
		if proofCli != "" {
			auditor = &userRec5Auditor{
				binary: proofCli, directory: t.TempDir(), logKey: status.LogKey, logId: teamLogId,
				writerId: laptop.Sidecar().Identity().SidecarId, entryIds: []sidecar.Id{teamEntryId, changeId},
			}
			provedChange = checkUserRec5Proofs(t, ctx, auditor, redacted, withContent, change)
			t.Log("the native offline auditor verified the signed Git change and refused the altered proof and selection")
		}
		checkPrivacy()
		t.Log("both packets verified offline, and only the selected opening carried private content")
		checkEvs(userRec5AfterGitProof, teamLogId, changeId, sidecar.RecordKindChange, provedChange)

		vaultErase := eraseUserVaultEntry(t, ctx, record, vaultId, vaultEntryId)
		teamErase := eraseUserVaultEntry(t, ctx, record, teamLogId, teamEntryId)
		gap, err := disclosure.Open(ctx, openArgs)
		if err != nil || gap == nil || len(gap.Plan.Items) != 1 || !gap.Plan.Items[0].Erased || gap.Plan.Items[0].Opened || bytes.Contains(gap.Packet, []byte(privateTitle)) {
			t.Fatalf("the author could not see the erased vault entry's signed gap: %v", err)
		}
		if err := phoneRecord.Reader().Sync(ctx, vaultId); err != nil {
			t.Fatalf("read the signed vault erasure on the phone: %v", err)
		}
		erasedEntry, ok := phoneRecord.Reader().Entry(vaultId, vaultEntryId)
		if !ok || erasedEntry.State != sidecar.RecordEntryErased || len(erasedEntry.Body) != 0 || len(erasedEntry.Salt) != 0 ||
			len(erasedEntry.Sealed) != 0 || erasedEntry.Leaf != entry.Leaf || !bytes.Equal(erasedEntry.SignedBytes, entry.SignedBytes) {
			t.Fatal("the second device did not lose the cached body and keep its signed header")
		}
		after := export(nil, true)
		checkUserVaultPacket(t, after, verify, teamLogId, teamEntryId, changeId, false, false)
		checkUserVaultPacket(t, withContent, verify, teamLogId, teamEntryId, changeId, true, true)
		if reviewOpening == nil {
			checkUserVaultRecords(t, ctx, record.Reader(), vaultId, vaultErase, opened, gap)
		} else {
			checkUserVaultRecords(t, ctx, record.Reader(), vaultId, vaultErase, reviewOpening, opened, gap)
			auditor.require(t, ctx, "after-erasure", after.Packet, false, 0)
			// An independently saved copy remains verifiable even after the
			// hosted slot is destroyed. The SDK counts hosted work only.
			auditor.require(t, ctx, "auditor-retained-copy", withContent.Packet, true, 0)
			t.Log("the native offline auditor verified the signed gap and its retained private proof")
		}
		checkUserVaultRecords(t, ctx, record.Reader(), teamLogId, teamErase, redacted, withContent, after)
		if stock.at(userRec5AfterErasure) {
			if err := record.Land(ctx, []*sidecar.RecordEntryRef{teamErase.Entry}); err != nil {
				t.Fatalf("publish the exact signed team erasure: %v", err)
			}
			checkEvs(userRec5AfterErasure, teamLogId, teamErase.Entry.EntryId, sidecar.RecordKindErasure, &protocol.ErasureBody{
				ErasureId: teamErase.ErasureId.Bytes(), EntryIds: [][]byte{teamEntryId.Bytes()},
				Reason: uint32(sidecar.RecordErasureReasonPerson),
			})
		}
		for _, result := range []*sidecar.RecordEraseResult{vaultErase, teamErase} {
			erasures := readUserVaultErasures(t, ctx, phoneEvs, result.LogId)
			if erasures.Len() != 1 {
				t.Fatalf("the phone shows %d erasures in %s, want one", erasures.Len(), result.LogId)
			}
			erasure := erasures.Get(0)
			if erasure.ErasureId == nil || erasure.ErasureId.String() != result.ErasureId.String() ||
				erasure.State != "done" || erasure.ObjectsLeft != 0 || erasure.BytesLeft != 0 {
				t.Fatalf("the phone did not show the completed erasure for %s: %+v", result.LogId, erasure)
			}
		}
		checkPrivacy()
		t.Log("the phone reported completed erasure, and the next packet verified with the signed gap")
		if stock != nil {
			stock.completed = true
		}
	})
}

// Answers the phone's one-shot erasure read on its SDK callback thread.
type userVaultErasuresCallback func(*sdk.SidecarErasures, error)

// Sends the SDK result back to the test without asserting on the callback thread.
func (self userVaultErasuresCallback) Result(result *sdk.SidecarErasures, err error) {
	self(result, err)
}

// Reads the current authenticated erasure list from the app's EVS component.
func readUserVaultErasures(t testing.TB, ctx context.Context, evs *sdk.SidecarEvs, logId sidecar.Id) *sdk.SidecarErasureList {
	t.Helper()
	repoId, err := sdk.ParseId(logId.String())
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		result *sdk.SidecarErasures
		err    error
	}
	answers := make(chan answer, 1)
	evs.Erasures(repoId, userVaultErasuresCallback(func(result *sdk.SidecarErasures, err error) {
		answers <- answer{result: result, err: err}
	}))
	select {
	case reply := <-answers:
		if reply.err != nil || reply.result == nil || !reply.result.Ok || reply.result.Erasures == nil {
			t.Fatalf("the phone could not read erasures for %s: %+v, %v", logId, reply.result, reply.err)
		}
		return reply.result.Erasures
	case <-ctx.Done():
		t.Fatalf("the phone's erasure read for %s timed out: %v", logId, ctx.Err())
		return nil
	}
}

// The recipient needs only the packet bytes and the independently pinned key.
func checkUserVaultPacket(t testing.TB, packet *sidecar.RecordDisclosed, verify *sidecar.RecordVerifyArgs, logId, contextId, changeId sidecar.Id, contextOpened, includesContent bool) {
	t.Helper()
	report, err := sidecar.VerifyRecordDisclosurePacket(packet.Packet, verify)
	if err != nil || report == nil || !report.Ok {
		t.Fatalf("the auditor could not verify the packet offline: %+v, %v", report, err)
	}
	if report.LogId != logId || len(report.Checkpoints) == 0 || len(report.Entries) != 2 {
		t.Fatal("the verified packet did not contain the two entries under the team's checkpoint")
	}
	context, change := report.Entries[0], report.Entries[1]
	if context.EntryId != contextId || context.Kind != sidecar.RecordKindContext || context.Opened != contextOpened ||
		(0 < context.ContentCount) != includesContent || change.EntryId != changeId || change.Kind != sidecar.RecordKindChange ||
		!change.Opened || change.ContentCount != 0 || context.LeafIndex >= change.LeafIndex {
		t.Fatal("the verified packet did not preserve the entries, openings and sequence")
	}
}

// The verifier rejects a changed opening even when its signed header and inclusion proof pass.
func checkUserVaultProofRefusal(t testing.TB, packetBytes []byte, verify *sidecar.RecordVerifyArgs) {
	t.Helper()
	packet, err := sidecar.ParseRecordDisclosurePacket(packetBytes)
	if err != nil {
		t.Fatal(err)
	}
	packet.Entries[0].Opening.Body[0] ^= 1
	changed, err := proto.Marshal(packet)
	if err != nil {
		t.Fatal(err)
	}
	report, err := sidecar.VerifyRecordDisclosurePacket(changed, verify)
	if err != nil || report == nil || report.Ok || report.Entries[0].Body || !report.Entries[0].Header || !report.Entries[0].Inclusion {
		t.Fatalf("the auditor did not refuse the changed body commitment: %v", err)
	}
}

// An erasure must name exactly one live entry and requires a person's decision.
func eraseUserVaultEntry(t testing.TB, ctx context.Context, record *sidecar.SidecarRecord, logId, entryId sidecar.Id) *sidecar.RecordEraseResult {
	t.Helper()
	eraser := record.Eraser()
	args := &sidecar.RecordEraseArgs{LogId: logId, EntryIds: []sidecar.Id{entryId}, Reason: sidecar.RecordErasureReasonPerson}
	plan, err := eraser.Plan(ctx, args)
	if err != nil || plan == nil || len(plan.Items) != 1 || plan.Items[0].EntryId != entryId || plan.Items[0].Erased || plan.Items[0].CopyCount != 1 {
		t.Fatalf("preview erasure of one live entry: %v", err)
	}
	if result, err := eraser.Erase(ctx, args); result != nil || !errors.Is(err, sidecar.ErrRecordEraseUnconfirmed) {
		t.Fatalf("the unconfirmed erasure was not refused: %v", err)
	}
	args.Confirmed = true
	result, err := eraser.Erase(ctx, args)
	if err != nil || result == nil || !slices.Equal(result.Erased, args.EntryIds) || len(result.Missing) != 0 || len(result.Keys) != 1 || result.Entry == nil {
		t.Fatalf("erase the confirmed entry in log %s: %v", logId, err)
	}
	return result
}

// Each confirmed packet and erasure has a separate record in its source log.
func checkUserVaultRecords(t testing.TB, ctx context.Context, reader *sidecar.RecordReader, logId sidecar.Id, erase *sidecar.RecordEraseResult, packets ...*sidecar.RecordDisclosed) {
	t.Helper()
	if err := reader.Sync(ctx, logId); err != nil {
		t.Fatal(err)
	}
	entry, ok := reader.Entry(logId, erase.Erased[0])
	if !ok || entry.Header == nil || entry.State != sidecar.RecordEntryErased || len(entry.Body) != 0 || len(entry.Salt) != 0 {
		t.Fatal("the record did not keep the erased entry's header and discard its opening")
	}
	erasures, _ := reader.EntriesOfKinds(logId, 0, sidecar.RecordKindErasure)
	if len(erasures) != 1 {
		t.Fatalf("the record has %d erasures, want one", len(erasures))
	}
	var erasureBody protocol.ErasureBody
	if err := proto.Unmarshal(erasures[0].Body, &erasureBody); err != nil || !bytes.Equal(erasureBody.ErasureId, erase.ErasureId.Bytes()) ||
		len(erasureBody.EntryIds) != 1 || !bytes.Equal(erasureBody.EntryIds[0], erase.Erased[0].Bytes()) ||
		erasures[0].EntryId != erase.Entry.EntryId || erasureBody.Reason != uint32(sidecar.RecordErasureReasonPerson) {
		t.Fatalf("the erasure record did not name the requested entry: %v", err)
	}
	disclosures, _ := reader.EntriesOfKinds(logId, 0, sidecar.RecordKindDisclosure)
	if len(disclosures) != len(packets) {
		t.Fatalf("the record has %d disclosures, want %d", len(disclosures), len(packets))
	}
	for index, packet := range packets {
		var body protocol.DisclosureBody
		digest := sha256.Sum256(packet.Packet)
		if err := proto.Unmarshal(disclosures[index].Body, &body); err != nil || !bytes.Equal(body.PacketSha256, digest[:]) || packet.PacketSha256 != digest {
			t.Fatalf("disclosure %d did not record the file's digest: %v", index+1, err)
		}
		issuedAfterErase := erasures[0].Header.Header.GetSeq() < disclosures[index].Header.Header.GetSeq()
		if issuedAfterErase != (index == len(packets)-1) {
			t.Fatalf("the erased gap and disclosure %d were recorded out of order", index+1)
		}
	}
}
