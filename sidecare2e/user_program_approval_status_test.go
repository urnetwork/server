//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A hosted companion for PROG-3's approval wait. The model uses a real outward
// tool, and the separately admitted SDK phone verifies the signed state and
// makes the device decision. It does not exercise the unshipped Programs UI.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The same verified phone observes Working, Waiting for its exact approval,
// and Idle for both a declined and an approved attempt at a real shared edit. With chaos evs's answer is lost once: to the
// first word of the declined approval in the vault, or to the approved edit.
func TestE2eUserProg3HostedApprovalStatus(t *testing.T) {
	run := newUserVariantRun(t, "PROG-3", userVariantHosted)
	closing := newCaseClose(t, run.Case, nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		const sharedPath = "AGENTS.md"
		const before = "# Migration\n"
		const after = "# Migration\nReview the staging checklist.\n"

		model, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name = "dana-program-approval-status"
		settings.OwnerDeviceCount = 1
		settings.Tags = nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		settings.OwnerDeviceSettings = func(_ string, settings *sidecar.SidecarSettings) {
			skill := *settings.Skill
			skill.StatusMinInterval = time.Second
			settings.Skill = &skill
		}
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		laptop := team.Owner.Devices()[0]
		core := laptop.Sidecar()
		if _, err := team.SaveAclPolicy(ctx, laptop, `{"evidenceDefault":["device"]}`); err != nil {
			t.Fatal(err)
		}
		phone := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		laptopAgents := userBotAgentsClient(t, laptop)
		registration, err := laptopAgents.RegisterMe(ctx, nil)
		if err != nil || registration == nil {
			t.Fatalf("prepare the signed agents repo: %v", err)
		}
		vaultId, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world, team.WorldNetwork, registration.AgentsRepoId, vaultId)
		// Reuse the SDK approval replica's genuine vault-generation witness.
		userProgramWrite(ctx, t, core.EvsClient().Repo(vaultId), userBot5VaultPath, []byte(userBot5VaultNote))
		writer := userProgramWriter(ctx, t, laptop)
		gate, err := world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		phoneRecord := userBot5ApprovalReplica(ctx, t, phone.app, laptop, vaultId)
		phoneCore := phone.app.Core()
		phoneAgents, err := phoneCore.AgentsClient()
		if err != nil {
			t.Fatal(err)
		}
		phoneStatusRepo := phoneCore.EvsClient().Repo(registration.AgentsRepoId)
		laptopStatusRepo := core.EvsClient().Repo(registration.AgentsRepoId)

		sharedRepo, err := team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.Grant(ctx, laptop, sharedRepo.RepoId(), team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
			t.Fatal(err)
		}
		seed := userProgramWrite(ctx, t, sharedRepo, sharedPath, []byte(before))
		payload, err := json.Marshal(map[string]any{
			"repo": sharedRepo.RepoId().String(), "path": sharedPath, "content": after, "base_version": seed.PathVersion,
		})
		if err != nil {
			t.Fatal(err)
		}
		harness := userProgramHarness(t, core, model)
		laptopIdentity := core.Identity()
		phoneIdentity := phoneCore.Identity()

		checkFile := func(body string, version uint64) {
			t.Helper()
			data, signed, err := userProgramRead(ctx, sharedRepo, sharedPath)
			if err != nil || signed == nil || signed.Version != version || string(data) != body {
				t.Fatalf("the approved edit did not leave the expected signed file version %d: %v", version, err)
			}
		}
		checkStatus := func(agent sidecar.HarnessAgent, state sidecar.AgentState, activity string, previousVersion uint64) uint64 {
			t.Helper()
			var latest *sidecar.AgentStatusRead
			var signed *sidecar.EvsFileInfo
			defer func() {
				if t.Failed() && latest != nil && latest.Status != nil {
					t.Logf("the admitted phone verified %s's latest signed status at version %d, state %s, activity %q",
						agent.Name(), latest.Version, latest.State, latest.Status.Activity)
				}
			}()
			path := "status/" + agent.Name() + ".json"
			awaitPassiveVaultT3(t, ctx, agent.Name()+"'s signed "+string(state)+" status on the phone", func(ctx context.Context) (bool, error) {
				read, err := phoneAgents.Status(ctx, sidecar.AgentName(agent.Name()))
				if err != nil || read == nil || read.Status == nil {
					return false, err
				}
				latest = read
				if read.Version <= previousVersion || read.State != state {
					return false, nil
				}
				if read.Status.RunId != agent.Run().Id() || read.Status.Activity != activity || !read.Trusted ||
					read.WriterSidecarId != laptopIdentity.SidecarId {
					t.Fatalf("the phone opened %s for a different native run or owner", state)
				}
				body, observed, err := userProgramRead(ctx, phoneStatusRepo, path)
				if err != nil || observed == nil || observed.Version != read.Version {
					return false, err
				}
				written, pushed, err := userProgramRead(ctx, laptopStatusRepo, path)
				if err != nil || pushed == nil || pushed.Version != observed.Version {
					return false, err
				}
				if observed.RefId == (sidecar.Id{}) || observed.PushId == (sidecar.Id{}) ||
					observed.CommitVersion != pushed.CommitVersion || observed.RefId != pushed.RefId || observed.PushId != pushed.PushId ||
					observed.SignerSidecarId != laptopIdentity.SidecarId || observed.ClientId != laptopIdentity.ClientId ||
					observed.GitOid != pushed.GitOid || !bytes.Equal(body, written) {
					t.Fatalf("the phone did not independently verify the laptop's signed %s bytes", state)
				}
				signed = observed
				return true, nil
			})
			checkUserProg3SdkStatus(t, phone.app.Agents(), agent, state, activity, "")
			t.Logf("the phone opened signed %s status version %d for %s", state, signed.Version, agent.Name())
			return signed.Version
		}

		for index, decision := range []string{sdk.SidecarDecisionDeny, sdk.SidecarDecisionApprove} {
			func() {
				over := run.Disturb(t, world, uint64(index), 2, userLostPush(1, []sidecar.Id{vaultId, sharedRepo.RepoId()}[index]))
				agentName := "migration-approval-" + decision
				prompt := "Update the shared migration checklist for the " + decision + " attempt."
				stall := computetest.NewScriptedStall(0)
				defer stall.Release()
				// the call answers at once that it waits, and what came of it reaches the agent as a message
				wantText := "it was approved and ran"
				wantVerdict := protocol.ApprovalVerdict_APPROVAL_VERDICT_APPROVE
				if decision == sdk.SidecarDecisionDeny {
					wantText = "the person " + string(sidecar.ApprovalStatusDenied) + " it, so it did not run"
					wantVerdict = protocol.ApprovalVerdict_APPROVAL_VERDICT_DENY
				}
				if err := model.Script(&computetest.ScriptedTurn{
					Match: &computetest.ScriptedMatch{UserText: prompt}, Stall: stall,
					ToolCalls: []*computetest.ScriptedToolCall{{Id: agentName, Name: sidecar.HarnessToolEvsWrite, Arguments: string(payload)}},
				}, &computetest.ScriptedTurn{
					Match: &computetest.ScriptedMatch{ToolCallId: agentName, ToolResultText: "hasn't happened yet"}, Text: []string{"The attempt waits for its answer."},
				}, &computetest.ScriptedTurn{
					Match: &computetest.ScriptedMatch{AfterUserText: wantText}, Text: []string{"The attempt is complete."},
				}); err != nil {
					t.Fatal(err)
				}
				agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
					Name: agentName, Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.HarnessToolEvsWrite},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer agent.Close()
				events := make(chan *sidecar.HarnessEvent, 16)
				defer agent.Subscribe(func(event *sidecar.HarnessEvent) {
					switch event.Type {
					case sidecar.HarnessEventApprovalPending, sidecar.HarnessEventApprovalResolved, sidecar.HarnessEventAgentSettled:
						events <- event
					}
				})()
				if err := agent.Prompt(ctx, prompt, nil); err != nil {
					t.Fatal(err)
				}
				waitUserBot5Stall(ctx, t, stall, "the migration entry's inference")
				workingVersion := checkStatus(agent, sidecar.AgentStateWorking, "working on a turn", 0)
				stall.Release()
				pending := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventApprovalPending)
				var approvalIdText string
				if !pending.Decode("approvalId", &approvalIdText) || pending.Agent != agent.Id().String() {
					t.Fatal("the native Harness did not emit a request for this agent")
				}
				approvalId, err := sidecar.ParseId(approvalIdText)
				if err != nil {
					t.Fatal(err)
				}
				if err := flushCaseRecord(ctx, writer); err != nil {
					t.Fatal(err)
				}
				approvals := phone.app.GetApprovals()
				item := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
				if item.Kind != sdk.SidecarApprovalKindRequest || item.Channel != "device" || item.Uses != 1 ||
					!strings.Contains(item.Text, sharedPath) {
					t.Fatal("the phone opened a different SDK approval")
				}
				signedRequest := requireUserProg3ApprovalRequest(ctx, t, phoneRecord, approvalId, agent, sharedRepo.RepoId(),
					sharedPath, seed.PathVersion, sha256.Sum256([]byte(after)))
				showUserNet(closing, "phone", "the card of "+agentName, item.Text, sharedPath)
				t.Logf("the phone opened the public SDK approval %s for the same native run and exact one-use shared edit", approvalId)
				checkFile(before, seed.PathVersion)
				waitingVersion := checkStatus(agent, sidecar.AgentStateWaiting, "waiting for approval", workingVersion)
				s12SdkResult(ctx, t, "decide the exact pending request from the SDK phone", func(callback sdk.SidecarResultCallback) {
					userDecideShown(approvals, item, decision, callback)
				})
				if err := flushCaseRecord(ctx, phoneRecord); err != nil {
					t.Fatal(err)
				}
				stored, err := writer.Approvals().Decision(ctx, approvalId)
				if err != nil || stored == nil || !stored.Binds(signedRequest) ||
					!bytes.Equal(stored.Signed.GetSignerId(), phoneIdentity.SidecarId.Bytes()) ||
					stored.Decision.GetChannel() != uint32(protocol.ApprovalChannel_APPROVAL_CHANNEL_DEVICE) ||
					stored.Decision.GetDecision() != uint32(wantVerdict) {
					t.Fatalf("the requester could not verify the phone's signed %s decision: %v", decision, err)
				}
				if err := gate.Inbox().Poll(ctx); err != nil {
					t.Fatal(err)
				}
				resolutionCtx, stopResolution := context.WithTimeout(ctx, 25*time.Second)
				defer stopResolution()
				resolved := awaitUserDirectEvent(t, resolutionCtx, events, sidecar.HarnessEventApprovalResolved)
				var id, state string
				if !resolved.Decode("approvalId", &id) || id != approvalIdText || resolved.Agent != pending.Agent || resolved.Seq <= pending.Seq ||
					!resolved.Decode("state", &state) ||
					(decision == sdk.SidecarDecisionDeny && state != string(sidecar.ApprovalStatusDenied)) ||
					(decision == sdk.SidecarDecisionApprove && state != string(sidecar.ApprovalStatusSpent)) {
					t.Fatalf("the native Harness resolved a different request or state than the phone decided: %q", state)
				}
				settled := awaitUserDirectEvent(t, ctx, events, sidecar.HarnessEventAgentSettled)
				var stopReason string
				if !settled.Decode("stopReason", &stopReason) || stopReason != sidecar.HarnessStopEnded {
					t.Fatalf("the native Harness did not complete the turn after the %s decision: %q", decision, stopReason)
				}
				userProgramIdle(ctx, t, agent)
				checkStatus(agent, sidecar.AgentStateIdle, "idle", waitingVersion)
				if decision == sdk.SidecarDecisionDeny {
					checkFile(before, seed.PathVersion)
				} else {
					checkFile(after, seed.PathVersion+1)
				}
				over()
			}()
		}
		if model.Remaining() != 0 || len(model.Calls()) != 6 {
			t.Fatal("the native Harness did not consume both gated tool outcomes")
		}
		closing.Plant(closing.currentCapture(), "the approved edit", strings.TrimSpace(strings.TrimPrefix(after, before)))
		closing.Screens().Reads("phone", sharedPath, func(ctx context.Context) (string, error) {
			data, _, err := userProgramRead(ctx, phoneCore.EvsClient().Repo(sharedRepo.RepoId()), sharedPath)
			return string(data), err
		})
		closing.Screens().Says("phone", sharedPath, "Review the staging checklist.")
		deviceNames := map[sidecar.Id]string{laptopIdentity.SidecarId: "laptop", phoneIdentity.SidecarId: "phone"}
		phoneConfig := phoneCore.ConfigFollower().Client()
		closing.expect(&caseNetwork{
			network: team.T3Network, client: phoneConfig, deviceNames: deviceNames,
			// the declined edit wrote nothing
			files: []*caseRepoFile{{repo: phoneCore.EvsClient().Repo(sharedRepo.RepoId()), path: sharedPath, versions: []*caseFileWrite{
				{deviceName: "laptop", byteCount: len(before)}, {deviceName: "laptop", byteCount: len(after)}}}},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			statements: slices.Concat(
				// the registry's repos and the first agent's, then the vault, which her phone may have filed first
				[]string{"repo_create(directory) by laptop", "sidecar_admit by laptop", "repo_create(agents) by laptop", "repo_create(agent) by laptop"},
				lostVaultStatements(ctx, t, phoneConfig, team.MemberId(), deviceNames),
				// the shared repo, and an agent of each of the two entries
				[]string{"repo_create by laptop", "repo_grant by laptop", "repo_create(agent) by laptop", "repo_create(agent) by laptop"}),
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The approval ID identifies exactly the native run, agent and canonical file effect.
func requireUserProg3ApprovalRequest(ctx context.Context, t testing.TB, phoneRecord *sidecar.SidecarRecord, approvalId sidecar.Id,
	agent sidecar.HarnessAgent, repoId sidecar.Id, path string, version uint64, contentSha256 [32]byte) *sidecar.StoredApprovalRequest {
	t.Helper()
	items, err := phoneRecord.Approvals().Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		request := item.Request
		if request == nil || request.ApprovalId() != approvalId {
			continue
		}
		action := request.Action.Action
		if item.Refused != nil || action.GetKind() != uint32(sidecar.SidecarActionAgentConfigWrite) ||
			!bytes.Equal(action.GetRepoId(), repoId.Bytes()) || action.GetPath() != path ||
			action.GetBaseVersion() != version || !bytes.Equal(action.GetContentSha256(), contentSha256[:]) ||
			!bytes.Equal(request.Request.GetRunId(), agent.Run().Id().Bytes()) ||
			!bytes.Equal(request.Request.GetAgentId(), agent.Id().Bytes()) {
			t.Fatal("the SDK approval did not bind the signed request for this exact native run and file")
		}
		return request
	}
	t.Fatal("the matching approval did not exist in the phone's verified record")
	return nil
}
