//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BOT-4's conversation where nobody checked its end (DESIGN.md owner decision 1125; DESIGN-UI D-UI-73): a tablet that
// was removed wrote on after the last look of any device of its person.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A tablet of the person's in the Team, which their phone lets in.
func openBot4Tablet(ctx context.Context, t testing.TB, person *userNetPerson) *userSdkPhone {
	t.Helper()
	tablet := openUserSdkPhoneWithApp(ctx, t, person.side.Space, person.side.Credential, func(t testing.TB, tablet *userSdkPhone) *sdk.Sidecar {
		tablet.presence = newUserHumanAuthenticator(t)
		return openUserSdkApp(t, tablet)
	}, sdk.SidecarComponentEvs)
	t.Cleanup(func() { tablet.close(t) })
	holder, ok := person.Phone.presence.(*userHumanAuthenticator)
	if !ok {
		t.Fatal("the person's phone has no passkey")
	}
	identity := tablet.app.Core().Identity()
	person.team.admitBy(ctx, t, person.Phone.app.Core(), holder.presenceCheck(), "tablet", person.Member,
		&sidecar.SidecarIdentityBinding{SidecarId: identity.SidecarId, IdentityPublicKey: identity.IdentityPublicKey})
	if _, err := tablet.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the tablet did not verify the Team: %v", err)
	}
	return tablet
}

// BOT-4, a conversation nobody checked to its end. Dana talks to her bot on her tablet, and her phone reads it. The phone
// is off as she goes on on the tablet, which then is lost: her Team's owner removes it, and the Team's rules change after.
// The phone is on again and hears all of that before it reaches her record. It shows the whole conversation and says once whose entries nobody checked. It doesn't go on from them, nor
// from anywhere else by itself: it offers the last answer it had checked, and a press of hers starts there.
func TestE2eUserBot4NotChecked(t *testing.T) {
	run := newUserVariantRun(t, "BOT-4", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "BOT-4", nil)
	closing.leaveOut("nobody checked what the removed tablet wrote last, and the case itself reads that her phone says so", sidecartest.CaseCheckRecord)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		tabletModel := newUserBot4Model(t, true,
			userBot4Turn(bot4PhoneModel, bot4FirstPrompt, bot4FirstAnswer), userBot4Turn(bot4PhoneModel, bot4SecondPrompt, bot4SecondAnswer))
		phoneModel := newUserBot4Model(t, true, userBot4Turn(bot4PhoneModel, bot4ContinuePrompt, bot4ContinueReply))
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

		// 1. She talks on the tablet, and the phone reads the first answer.
		agentText, err := tablet.view.NewAgent(userBot4Json(t, map[string]string{"name": "dana-on-the-sofa", "model": tablet.modelName}))
		if err != nil {
			t.Fatal(err)
		}
		source := userBot4Agent(t, tablet.harness, agentText)
		defer source.Close()
		say := func(app *userBot4VariantApp, agent sidecar.HarnessAgent, prompt string) {
			t.Helper()
			if err := app.view.Prompt(agent.Id().String(), prompt); err != nil {
				t.Fatal(err)
			}
			userBot4Idle(ctx, t, agent)
			userBot4Flush(ctx, t, app.record)
		}
		say(tablet, source, bot4FirstPrompt)
		runId := source.Run().Id()
		checked, _ := userBot4Rebuild(ctx, t, phone.record, dana.VaultId, runId, tabletId, bot4PhoneModel, 1)
		checkedId := userBot4AnswerNode(t, checked, bot4FirstAnswer)

		// 2. The phone is off. She goes on on the tablet, and loses it. The owner removes it and changes the rules after.
		phoneClientId := phone.phone.app.Core().Identity().ClientId
		if err := phone.phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		// a chaos run loses evs's answer to what the tablet writes last
		disturbed := run.Disturb(t, world.World, 0, 1, userLostPush(1, dana.VaultId))
		say(tablet, source, bot4SecondPrompt)
		disturbed()
		source.Close()
		userBot4Flush(ctx, t, tablet.record)
		if err := tablet.phone.app.CloseAndWait(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := acme.team.FileStatement(ctx, acme.desk(), bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: tabletId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_LOST,
		}); err != nil {
			t.Fatalf("remove the tablet: %v", err)
		}
		hearUserNetLog(ctx, t, closing, acme.desk().Follower().Client())
		// a device keeps the log's states from the base before the newest on
		for range 2 {
			acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"] }`}))
		}

		// 3. The phone is on again, and hears of the removal and of the rules before it reaches the vault. Where it reads the
		// vault first, it judges what the tablet wrote last by the states it kept from before it was off (RECORD.md section
		// 5.5), and has nothing to say of it.
		outOfReach, err := world.World.T3().Api().AddFault(userVaultOutOfReach(phoneClientId, dana.VaultId))
		if err != nil {
			t.Fatal(err)
		}
		defer outOfReach.Stop()
		phone.phone.app = openUserSdkApp(t, phone.phone)
		userBot4AwaitReopened(ctx, t, phone.phone.app, phoneId)
		if _, err := phone.phone.app.Core().ConfigFollower().Client().WaitFor(ctx, acme.desk().Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("the phone did not hear of the removal and the rules after it: %v", err)
		}
		outOfReach.Stop()
		userRecoveryWaitWithin(ctx, t, 90*time.Second, "the vault within the phone's reach", func() (bool, error) {
			err := userBot4Record(t, phone.phone.app.Core()).Reader().Sync(ctx, dana.VaultId)
			return err == nil, err
		})
		// It shows the conversation to its end, and says whose entries nobody checked.
		phone.open(ctx, t, dana.VaultId)
		// her app is signed in to her account, as every page of it asks: to anybody else they show nothing
		api, signOut := openUserSdkAccountApi(ctx, t, phone.phone.space, dana.side.Credential)
		defer signOut()
		thread := phone.phone.app.OpenSessionThreadViewController(api, "", runId.String())
		defer thread.Close()
		thread.Start()
		dana.sees(ctx, t, "phone", "the conversation", func() (string, error) {
			snapshot := thread.GetSnapshot()
			text, err := json.Marshal(snapshot)
			if err == nil && (snapshot.NotChecked == nil || snapshot.NotChecked.Len() != 1 || snapshot.NotChecked.Get(0).DeviceId != tabletId.String()) {
				err = fmt.Errorf("it says of what nobody checked %+v", snapshot.NotChecked)
			}
			// with what it shows, so that a mark that is missing never reads as a text that is
			return string(text), err
		}, bot4FirstAnswer, bot4SecondAnswer)
		page := phone.phone.app.OpenSessionsViewController(api)
		defer page.Close()
		page.Start()
		userRecoveryWait(ctx, t, "the conversation in the phone's list", func() (bool, error) {
			rows := page.GetSnapshot().Rows
			for i := range rows.Len() {
				if row := rows.Get(i); row.Key == runId.String() {
					return row.NotChecked, fmt.Errorf("its row is %+v", row)
				}
			}
			return false, fmt.Errorf("the list has %d rows without it", rows.Len())
		})

		// She goes on with it. The phone says why it doesn't, and offers the first answer.
		refused := &sdk.SidecarSessionSwitch{}
		// the tablet's hold on the conversation may outlast it
		userRecoveryWaitWithin(ctx, t, sidecar.DefaultHarnessSettings().SessionClaimDuration+35*time.Second, "the phone's answer", func() (bool, error) {
			switching := page.GetSnapshot().Switching
			switch {
			case switching == nil:
				page.OpenRun(runId.String(), "the conversation")
			case switching.State == sdk.SidecarSessionSwitchRefused && switching.ErrorId == sdk.SidecarSessionErrorNotChecked:
				refused = switching
				return true, nil
			case switching.State == sdk.SidecarSessionSwitchRefused || switching.State == sdk.SidecarSessionSwitchFailed:
				page.DismissSwitch()
			}
			return false, fmt.Errorf("it says %+v", switching)
		})
		if refused.CanSwitch || refused.NotCheckedDeviceId != tabletId.String() || refused.LastChecked == nil || refused.LastChecked.TimeMillis == 0 || refused.FromLastChecked {
			t.Fatalf("the phone goes on, or offers nothing: %+v", refused)
		}
		closing.Screens().Showed("phone", "why it doesn't go on", userBot4Json(t, refused))
		closing.Screens().Says("phone", "why it doesn't go on", sdk.SidecarSessionErrorNotChecked, tabletId.String())
		// nor is there another way in
		plain := &sidecar.SessionContinueSpec{RunId: runId, Act: sidecar.SessionContinueActContinue, Model: phone.modelName}
		if started, err := phone.view.Continue(userBot4Json(t, plain)); err == nil || started != "" {
			t.Fatalf("the phone went on from what nobody checked: %q, %v", started, err)
		}
		if agents := phone.harness.Agents(); len(agents) != 0 || phoneModel.Remaining() != 1 {
			t.Fatalf("the phone started %d agents by itself", len(agents))
		}

		// 4. Her press starts from there: her bot knows the first answer and nothing after it.
		page.PlanFromLastChecked()
		planned := &sdk.SidecarSessionSwitch{}
		userRecoveryWait(ctx, t, "the plan from the last answer that was checked", func() (bool, error) {
			if switching := page.GetSnapshot().Switching; switching != nil {
				planned = switching
			}
			return planned.State == sdk.SidecarSessionSwitchPlanned, fmt.Errorf("it is %+v", planned)
		})
		if !planned.CanSwitch || !planned.FromLastChecked {
			t.Fatalf("the plan from there: %+v", planned)
		}
		page.ConfirmSwitch(planned.Plan)
		userRecoveryWait(ctx, t, "the new conversation on the phone", func() (bool, error) {
			snapshot := page.GetSnapshot()
			return snapshot.OpenAgentId != "", fmt.Errorf("it is %+v", snapshot.Switching)
		})
		taken := userBot4Agent(t, phone.harness, page.GetSnapshot().OpenAgentId)
		defer taken.Close()
		showUserBotAgent(t, closing, "phone", "the new conversation", taken, bot4ContinueReply)
		say(phone, taken, bot4ContinuePrompt)
		takenRunId := taken.Run().Id()
		takenView, calls := userBot4Rebuild(ctx, t, phone.record, dana.VaultId, takenRunId, phoneId, bot4PhoneModel, 1)
		userBot4Parent(t, takenView, runId, checkedId)
		userBot4CallContains(t, calls[0], []string{bot4FirstPrompt, bot4FirstAnswer, bot4ContinuePrompt}, []string{bot4SecondPrompt, bot4SecondAnswer})
		if phoneModel.Remaining() != 0 || tabletModel.Remaining() != 0 {
			t.Fatal("a turn was not taken by its model")
		}

		showUserBotOutput(closing, "phone", "the conversation she goes on with", userBot4Json(t, calls[0].Request.Messages), bot4FirstAnswer, bot4ContinuePrompt)
		plantUserBotWords(closing, map[string][]string{
			"a prompt": {bot4FirstPrompt, bot4ContinuePrompt}, "an answer": {bot4FirstAnswer, bot4SecondAnswer, bot4ContinueReply},
		})
		const began = "conversation begun from another"
		closing.Effects().Did(began, runId.String()+" at "+checkedId.String())
		closing.Effects().Read(began, func(ctx context.Context) ([]string, error) {
			view, err := phone.record.SessionReader().Open(ctx, dana.VaultId, takenRunId)
			if err != nil {
				return nil, err
			}
			from := []string{}
			for _, node := range view.Nodes {
				if parentId, err := sidecar.IdFromBytes(node.Body.GetParentRunId()); err == nil {
					nodeId, err := sidecar.IdFromBytes(node.Body.GetParentNodeId())
					if err != nil {
						return nil, err
					}
					from = append(from, strings.Join([]string{parentId.String(), nodeId.String()}, " at "))
				}
			}
			return from, nil
		})
		closing.expect(acme.expected("repo_create(agents) by tablet", "repo_create(agent) by tablet", "sidecar_revoke by desk",
			"repo_create(agent) by dana's phone"))
		closing.finish(ctx, t)
	})
	run.Complete()
}
