//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-4's conversation after a thief erased from it (DESIGN-UI D-UI-102; RECORD.md section 8): a tablet that was removed
// as stolen signed an erasure that destroys one message and names two more. The person's phone hides those two, and the
// person answers for each.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The entry of the one message of view that says text.
func userBot4MessageEntry(t testing.TB, view *sidecar.SessionRunView, text string) sidecar.Id {
	t.Helper()
	entryIds := []sidecar.Id{}
	for _, node := range view.Nodes {
		entry := &sidecar.HarnessPiEntry{}
		if node.Invalid != nil || node.Body == nil || json.Unmarshal(node.Body.GetItem(), entry) != nil {
			continue
		}
		if message := entry.Message(); message != nil && strings.Contains(message.Text(), text) {
			entryIds = append(entryIds, node.EntryId)
		}
	}
	if len(entryIds) != 1 {
		t.Fatalf("%d messages say %q", len(entryIds), text)
	}
	return entryIds[0]
}

// Refuses every request of the device of clientId to repoId on evs, as a store that can't be reached, until stopped.
func userVaultOutOfReach(clientId sidecar.Id, repoId sidecar.Id) sidecart3.T3ApiFault {
	return sidecart3.T3ApiFault{
		Service: WorldBlockEvs, PathPrefix: "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/", Status: http.StatusServiceUnavailable, Match: userAskedBy(clientId),
	}
}

// BOT-4, a conversation from which a thief erased. Dana talks to her bot on her tablet, and her phone has read it all.
// The tablet is stolen while the phone can't reach her record. Whoever has the tablet signs an erasure that destroys her
// first question and names her second and its answer too. Her Team's owner removes the tablet as stolen, which the phone
// hears before it reads the erasure. So it deletes nothing of what still stands: it shows both messages as erased by the
// tablet and asks her about each. She brings the answer back and keeps the question erased, and the open conversation
// shows each at once.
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
		tabletId := tablet.id()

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
		burntId := userBot4MessageEntry(t, view, bot4FirstPrompt)
		questionId, answerId := userBot4MessageEntry(t, view, bot4SecondPrompt), userBot4MessageEntry(t, view, bot4SecondAnswer)
		// her app is signed in to her account, as every page of it asks: to anybody else they show nothing
		api, signOut := openUserSdkAccountApi(ctx, t, phone.phone.space, dana.side.Credential)
		defer signOut()
		whole := phone.phone.app.OpenSessionThreadViewController(api, "", runId.String())
		whole.Start()
		dana.sees(ctx, t, "phone", "the conversation before the theft", func() (string, error) {
			text, err := json.Marshal(whole.GetSnapshot())
			return string(text), err
		}, bot4FirstPrompt, bot4FirstAnswer, bot4SecondPrompt, bot4SecondAnswer)
		whole.Close()

		// 2. The tablet may erase in her vault, as each of her devices may once she erased there. The phone is out of reach of
		// the vault from here on, and the thief has the tablet sign an ERASE of one key whose note names three messages.
		tabletCore := tablet.phone.app.Core()
		userRecoveryWait(ctx, t, "the tablet's right to erase in the vault", func() (bool, error) {
			if sidecar.NewRecordAuthView(tabletCore.ConfigFollower().Client().State()).Admins(dana.VaultId, tabletId) {
				return true, nil
			}
			return false, tabletCore.ConfirmedStatements(nil)(ctx, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
				RepoId: dana.VaultId.Bytes(), SidecarId: tabletId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
			})
		})
		if err := tablet.record.Reader().Sync(ctx, dana.VaultId); err != nil {
			t.Fatal(err)
		}
		burnt, ok := tablet.record.Reader().Entry(dana.VaultId, burntId)
		if !ok || len(burnt.Copies) == 0 {
			t.Fatalf("the tablet doesn't hold its own message: %+v", burnt)
		}
		outOfReach, err := world.World.T3().Api().AddFault(userVaultOutOfReach(phone.phone.app.Core().Identity().ClientId, dana.VaultId))
		if err != nil {
			t.Fatal(err)
		}
		defer outOfReach.Stop()
		erasureId := sidecar.NewId()
		note, err := proto.Marshal(&protocol.ErasureBody{
			ErasureId: erasureId.Bytes(), EntryIds: [][]byte{burntId.Bytes(), questionId.Bytes(), answerId.Bytes()}, Reason: uint32(sidecar.RecordErasureReasonPerson),
		})
		if err != nil {
			t.Fatal(err)
		}
		userRecoveryWait(ctx, t, "the thief's ERASE", func() (bool, error) {
			_, err := tabletCore.EvsClient().Repo(dana.VaultId).Erase(ctx, &sidecar.EvsEraseArgs{
				ErasureId: erasureId, Complete: true, Note: note,
				Keys: []*sidecar.EvsErasedKey{{SlotId: burnt.Copies[0].SlotId, KeyIndex: uint16(burnt.Copies[0].KeyIndex)}},
			})
			return err == nil, err
		})
		if err := tablet.phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		// the log goes on, and the tablet counts as stolen from there: what it wrote before stays her own
		acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"] }`}))
		// Its agent goes with it. The phone passes over both versions of the agent's card, the one that took its name and the one
		// that names its repo, and a stolen device's alarm, once each (sidecar's agents_reader.go). A phone that had read them
		// before it heard of the removal need not read them again.
		state := acme.desk().Follower().Client().State()
		acl, err := state.Acl()
		if err != nil {
			t.Fatal(err)
		}
		agentsRepoId, ok := acl.AgentsRepo(state.Sidecar(tabletId).MemberId)
		if !ok {
			t.Fatal("Dana has no repo of her agents, and the tablet has an agent")
		}
		if err := closing.Surprises().Expect("the stolen tablet's agent has a card of two versions, and the phone drops both and says so if it reads them once it heard of the removal",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventRecordAlarm)+" "+string(sidecar.SidecarRecordAlarmPathRule)+
				" repo "+agentsRepoId.String()+" peer "+tabletId.String()+"$", 0, 2); err != nil {
			t.Fatal(err)
		}
		removed, err := acme.team.FileStatement(ctx, acme.desk(), bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: tabletId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_COMPROMISE,
			SinceN: acme.desk().Follower().Client().Pin().GetVersion(),
		})
		if err != nil {
			t.Fatalf("remove the tablet as stolen: %v", err)
		}
		hearUserNetLog(ctx, t, closing, acme.desk().Follower().Client())

		// 3. The phone hears of the removal, and only then reaches the vault again. The conversation says of both messages who
		// erased them, and nothing of what they said.
		if _, err := phone.phone.app.Core().ConfigFollower().Client().WaitFor(ctx, removed.GetVersion()); err != nil {
			t.Fatalf("the phone did not hear that the tablet was removed: %v", err)
		}
		stateOf := func(entryId sidecar.Id) sidecar.RecordEntryState {
			entry, ok := phone.record.Reader().Entry(dana.VaultId, entryId)
			if !ok {
				t.Fatalf("the phone lost the message %s", entryId)
			}
			return entry.State
		}
		for _, entryId := range []sidecar.Id{questionId, answerId} {
			if state := stateOf(entryId); state.TextGone() {
				t.Fatalf("the phone read the erasure before it heard of the removal: a message is %s", state)
			}
		}
		outOfReach.Stop()
		userRecoveryWaitWithin(ctx, t, 90*time.Second, "both messages hidden on the phone", func() (bool, error) {
			if err := phone.record.Reader().Sync(ctx, dana.VaultId); err != nil {
				return false, err
			}
			question, answer := stateOf(questionId), stateOf(answerId)
			return question == sidecar.RecordEntryHidden && answer == sidecar.RecordEntryHidden, fmt.Errorf("the question is %s and the answer %s", question, answer)
		})
		// what waited while the vault was out of reach goes out first, so that her answers go at once
		userRecoveryWaitWithin(ctx, t, 90*time.Second, "the phone's own writes", func() (bool, error) {
			err := flushCaseRecord(ctx, phone.record)
			return err == nil, err
		})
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
		dana.sees(ctx, t, "phone", "the conversation with the answer back", func() (string, error) {
			text, err := json.Marshal(thread.GetSnapshot())
			return string(text), err
		}, bot4FirstAnswer, bot4SecondAnswer)
		awaitGone(questionId, sdk.SidecarThreadGoneHidden)

		sheet, hidden = review(questionRow)
		sheet.KeepErased(hidden.Key, hidden.Review)
		answered(sheet, sdk.SidecarHiddenTextsNoticeErased)
		// an erased message has nothing left to erase, so its row names no entry. It stands where the hidden one stood
		userRecoveryWait(ctx, t, "the question erased in the open conversation", func() (bool, error) {
			rows := thread.GetSnapshot().Rows
			for i := range rows.Len() {
				if row := rows.Get(i); row.Key == questionRow.Key {
					return row.Gone == sdk.SidecarThreadGoneErased && row.EntryIds == "", fmt.Errorf("its row is %+v", row)
				}
			}
			return false, errors.New("it has no row")
		})
		if row := rowOf(answerId); row == nil || row.Gone != "" {
			t.Fatalf("the answer she brought back reads %+v", row)
		}
		if list, err := phone.record.HiddenTexts(ctx, &dana.VaultId, []sidecar.Id{questionId, answerId}); err != nil || len(list.Devices) != 0 {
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
