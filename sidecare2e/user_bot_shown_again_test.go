//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-4's conversation after a thief erased from it (DESIGN-UI D-UI-102; RECORD.md section 8): a tablet that was removed
// as stolen signed an erasure of two messages. The person's phone hides them, and the person answers for each.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The entry of the one node of view whose text is text.
func userBot4TextEntry(t testing.TB, view *sidecar.SessionRunView, text string) sidecar.Id {
	t.Helper()
	entryIds := []sidecar.Id{}
	for _, node := range view.Nodes {
		if strings.Contains(string(node.Body.GetItem()), text) {
			entryIds = append(entryIds, node.EntryId)
		}
	}
	if len(entryIds) != 1 {
		t.Fatalf("%d entries hold %q", len(entryIds), text)
	}
	return entryIds[0]
}

// BOT-4, a conversation from which a thief erased. Dana talks to her bot on her tablet, and her phone has read it all.
// The tablet is stolen, and whoever has it signs an erasure of her second question and its answer. Her Team's owner
// removes the tablet as stolen. Her phone deletes nothing: it shows two messages as erased by the tablet and asks her
// about each. She brings the answer back and keeps the question erased, and the open conversation shows both at once.
func TestE2eUserBot4ShownAgain(t *testing.T) {
	run := newUserVariantRun(t, "BOT-4", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-4", nil)
	closing.leaveOut("the stolen tablet's word on what it erased counts for nothing, and the case itself reads what her phone makes of it", sidecartest.CaseCheckRecord)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		tabletModel := newUserBot4Model(t, true,
			userBot4Turn(bot4PhoneModel, bot4FirstPrompt, bot4FirstAnswer), userBot4Turn(bot4PhoneModel, bot4SecondPrompt, bot4SecondAnswer))
		// the phone only reads
		phoneModel := newUserBot4Model(t, true)
		sidecar.UseInferReleaseManifestForTest(t, phoneModel.Manifest())
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("BOT-4"))
		defer cancel()
		acme := newUserNetTeam(ctx, t, world, closing, "acme")
		dana := acme.join(ctx, t, "dana", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		phone := &userBot4VariantApp{phone: dana.Phone, model: phoneModel, modelName: bot4PhoneModel}
		tablet := &userBot4VariantApp{phone: openBot4Tablet(ctx, t, dana), model: tabletModel, modelName: bot4PhoneModel}
		phone.open(ctx, t, dana.VaultId)
		tablet.open(ctx, t, dana.VaultId)
		phoneId, tabletId := phone.id(), tablet.id()

		// 1. She talks on the tablet, and the phone reads both answers.
		agentText, err := tablet.view.NewAgent(userBot4Json(t, map[string]string{"name": "dana-on-the-sofa", "model": tablet.modelName}))
		if err != nil {
			t.Fatal(err)
		}
		source := userBot4Agent(t, tablet.harness, agentText)
		defer source.Close()
		disturbed := run.Disturb(t, world.World, 0, 1, userLostPush(1, dana.VaultId))
		for _, prompt := range []string{bot4FirstPrompt, bot4SecondPrompt} {
			if err := tablet.view.Prompt(source.Id().String(), prompt); err != nil {
				t.Fatal(err)
			}
			userBot4Idle(ctx, t, source)
			userBot4Flush(ctx, t, tablet.record)
		}
		disturbed()
		runId := source.Run().Id()
		source.Close()
		view, _ := userBot4Rebuild(ctx, t, phone.record, dana.VaultId, runId, tabletId, bot4PhoneModel, 2)
		questionId, answerId := userBot4TextEntry(t, view, bot4SecondPrompt), userBot4TextEntry(t, view, bot4SecondAnswer)

		// 2. She once deleted a note on the tablet, so it may erase in her vault. The phone is off as the thief has the tablet
		// sign an erasure that no server carries out: its entry alone.
		notes, err := tablet.record.Writer().Append(&sidecar.RecordDraft{
			Kind: sidecar.RecordKindNote, Source: sidecar.RecordSourceObserved, NoSession: true, LogId: &dana.VaultId, Body: &protocol.CoordinationBody{Text: "A note to delete."},
		})
		if err != nil || len(notes) != 1 {
			t.Fatalf("a note on the tablet: %d entries, %v", len(notes), err)
		}
		if err := tablet.record.Land(ctx, notes); err != nil {
			t.Fatal(err)
		}
		if result, err := tablet.record.Eraser().Erase(ctx, &sidecar.RecordEraseArgs{
			LogId: dana.VaultId, EntryIds: []sidecar.Id{notes[0].EntryId}, Reason: sidecar.RecordErasureReasonPerson, Confirmed: true,
		}); err != nil || !slices.Equal(result.Erased, []sidecar.Id{notes[0].EntryId}) {
			t.Fatalf("delete the note on the tablet: %+v, %v", result, err)
		}
		userBot4Flush(ctx, t, tablet.record)
		if err := phone.phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		forged, err := tablet.record.Writer().Append(&sidecar.RecordDraft{
			Kind: sidecar.RecordKindErasure, Source: sidecar.RecordSourceApprover, NoSession: true, LogId: &dana.VaultId,
			Body: &protocol.ErasureBody{
				ErasureId: sidecar.NewId().Bytes(), EntryIds: [][]byte{questionId.Bytes(), answerId.Bytes()}, Reason: uint32(sidecar.RecordErasureReasonPerson),
			},
		})
		if err != nil || len(forged) != 1 {
			t.Fatalf("the thief's erasure: %d entries, %v", len(forged), err)
		}
		if err := tablet.record.Land(ctx, forged); err != nil {
			t.Fatal(err)
		}
		if err := tablet.phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		// the log goes on, and the tablet counts as stolen from there: what it signed before stays its own
		acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"] }`}))
		stolenAt := sidecar.NewRecordAuthView(acme.desk().Follower().Client().State()).Pin().GetVersion()
		if _, err := acme.team.FileStatement(ctx, acme.desk(), bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: tabletId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE, SinceN: stolenAt,
		}); err != nil {
			t.Fatalf("remove the tablet as stolen: %v", err)
		}
		hearUserNetLog(ctx, t, closing, acme.desk().Follower().Client())

		// 3. The phone is on again. The conversation says of both messages who erased them, and nothing of what they said.
		phone.phone.app = openUserSdkApp(t, phone.phone)
		userBot4AwaitReopened(ctx, t, phone.phone.app, phoneId)
		phone.open(ctx, t, dana.VaultId)
		api := phone.phone.space.GetApi()
		thread := phone.phone.app.OpenSessionThreadViewController(api, "", runId.String())
		defer thread.Close()
		thread.Start()
		rowOf := func(entryId sidecar.Id) *sdk.SidecarThreadRow {
			rows := thread.GetSnapshot().Rows
			for i := range rows.Len() {
				if row := rows.Get(i); slices.Contains(strings.Split(row.EntryIds, ","), entryId.String()) {
					return row
				}
			}
			return nil
		}
		awaitGone := func(entryId sidecar.Id, gone string) *sdk.SidecarThreadRow {
			t.Helper()
			var row *sdk.SidecarThreadRow
			userRecoveryWait(ctx, t, fmt.Sprintf("a message that reads %q in the open conversation", gone), func() (bool, error) {
				row = rowOf(entryId)
				return row != nil && row.Gone == gone, fmt.Errorf("its row is %+v", row)
			})
			return row
		}
		answerRow, questionRow := awaitGone(answerId, sdk.SidecarThreadGoneHidden), awaitGone(questionId, sdk.SidecarThreadGoneHidden)
		shown := userBot4Json(t, thread.GetSnapshot())
		if answerRow.GoneDevice == "" || strings.Contains(shown, bot4SecondAnswer) || strings.Contains(shown, bot4SecondPrompt) || !strings.Contains(shown, bot4FirstAnswer) {
			t.Fatalf("the conversation shows %s", shown)
		}

		// 4. She answers for each on its own. The conversation she has open reads itself again.
		review := func(row *sdk.SidecarThreadRow) (*sdk.SidecarHiddenTextsViewController, *sdk.SidecarHiddenTextsRow) {
			t.Helper()
			sheet := phone.phone.app.OpenHiddenTextsViewController(api, row.EntryIds)
			sheet.Start()
			var hidden *sdk.SidecarHiddenTextsRow
			userRecoveryWait(ctx, t, "the question about one message", func() (bool, error) {
				snapshot := sheet.GetSnapshot()
				if snapshot.Rows.Len() != 1 || !snapshot.CanShow || !snapshot.OneMessage {
					return false, fmt.Errorf("it is %+v with %d rows, %+v", snapshot, snapshot.Rows.Len(), snapshot.Read)
				}
				hidden = snapshot.Rows.Get(0)
				return true, nil
			})
			if hidden.Key != tabletId.String() || hidden.ConversationCount != 1 {
				t.Fatalf("it asks about %+v", hidden)
			}
			return sheet, hidden
		}
		answered := func(sheet *sdk.SidecarHiddenTextsViewController, noticeId string) {
			t.Helper()
			userRecoveryWait(ctx, t, "what became of the answer", func() (bool, error) {
				snapshot := sheet.GetSnapshot()
				return snapshot.NoticeId == noticeId, fmt.Errorf("it says %q, %q", snapshot.NoticeId, snapshot.NoticeErrorId)
			})
			closing.Screens().Showed("phone", "the question about a message the tablet erased", userBot4Json(t, sheet.GetSnapshot()))
			sheet.Close()
		}
		sheet, hidden := review(answerRow)
		sheet.ShowAgain(hidden.Key, hidden.Review)
		answered(sheet, sdk.SidecarHiddenTextsNoticeShown)
		awaitGone(answerId, "")
		dana.sees(ctx, t, "phone", "the conversation", func() (string, error) {
			text, err := json.Marshal(thread.GetSnapshot())
			return string(text), err
		}, bot4FirstAnswer, bot4SecondAnswer)
		awaitGone(questionId, sdk.SidecarThreadGoneHidden)

		sheet, hidden = review(questionRow)
		sheet.KeepErased(hidden.Key, hidden.Review)
		answered(sheet, sdk.SidecarHiddenTextsNoticeErased)
		awaitGone(questionId, sdk.SidecarThreadGoneErased)
		if row := rowOf(answerId); row == nil || row.Gone != "" {
			t.Fatalf("the answer she brought back reads %+v", row)
		}
		if list, err := phone.record.HiddenTexts(ctx, &dana.VaultId, nil); err != nil || len(list.Devices) != 0 {
			t.Fatalf("still asked about: %+v, %v", list, err)
		}

		const broughtBack = "message brought back"
		closing.Effects().Did(broughtBack, answerId.String())
		closing.Effects().Read(broughtBack, func(ctx context.Context) ([]string, error) {
			if err := phone.record.Reader().Sync(ctx, dana.VaultId); err != nil {
				return nil, err
			}
			if entry, ok := phone.record.Reader().Entry(dana.VaultId, answerId); !ok || entry.State != sidecar.RecordEntryLive && entry.State != sidecar.RecordEntryDeferred {
				return nil, nil
			}
			return []string{answerId.String()}, nil
		})
		plantUserBotWords(closing, map[string][]string{"a prompt": {bot4FirstPrompt, bot4SecondPrompt}, "an answer": {bot4FirstAnswer, bot4SecondAnswer}})
		if tabletModel.Remaining() != 0 {
			t.Fatal("a turn was not taken by its model")
		}
		closing.expect(acme.expected("repo_create(agents) by tablet", "repo_create(agent) by tablet", "sidecar_revoke by desk"))
		closing.finish(ctx, t)
	})
	run.Complete()
}
