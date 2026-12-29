//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/sidecart3"
)

// The member's vault, made from the first device of their network.
func createWorldMemberVault(ctx context.Context, network *WorldNetwork) (sidecar.Id, error) {
	owner := network.Owner()
	return createDeviceMemberVault(ctx, owner.Sidecar(), owner.MemberId)
}

// A member's vault, made from core's device, which may be the app of their phone. The first of their devices to stand that
// runs a whole core, an app or ur's daemon, makes one by itself (recordVaultMember), and of two the earlier stands (DESIGN
// 11.12): none is made where core's device sees one, and the later goes before anything is written there, as a losing vault
// of the product's own does (RecordVault.Ensure). The one that stands is the answer. A device that did not make it waits
// for its key before it writes there. A case with such a device waits for its vault instead (awaitWorldMemberVault).
func createDeviceMemberVault(ctx context.Context, core *sidecar.Sidecar, memberId sidecar.Id) (sidecar.Id, error) {
	if follower := core.ConfigFollower(); follower != nil {
		if vaultId, ok := sidecar.NewRecordAuthView(follower.Client().State()).Vault(memberId); ok {
			return vaultId, nil
		}
	}
	repo, err := core.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{
		Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true,
	})
	if err != nil {
		return sidecar.Id{}, err
	}
	follower := core.ConfigFollower()
	if follower == nil {
		// nothing else of theirs runs beside a device that follows nothing yet
		return repo.RepoId(), nil
	}
	// the state that shows this vault shows every vault filed before it
	vaultId, ok := sidecar.NewRecordAuthView(follower.Client().State()).Vault(memberId)
	if !ok || vaultId == repo.RepoId() {
		return repo.RepoId(), nil
	}
	if err := repo.FiledBy(core.ConfirmedStatements(nil)).Delete(ctx, true); err != nil {
		return sidecar.Id{}, fmt.Errorf("delete the member's later vault: %w", err)
	}
	return vaultId, nil
}

type agentsHarness struct {
	harness *sidecar.Harness
	agent   sidecar.HarnessAgent
	model   *computetest.ScriptedModel
	events  <-chan *sidecar.HarnessEvent
}

func newAgentsHarness(ctx context.Context, device *sidecart3.T3Device, workspace, thread, body string) (*agentsHarness, error) {
	running := device.Sidecar()
	record, err := running.Record()
	if err != nil {
		return nil, err
	}
	if err := record.BindMemberReplica(device.Follower().Client(), running.EvsClient()); err != nil {
		return nil, err
	}
	journal, err := running.SessionJournal()
	if err != nil {
		return nil, err
	}
	runs, err := running.Runs()
	if err != nil {
		return nil, err
	}
	tools, err := running.AgentsTools()
	if err != nil {
		return nil, err
	}
	arguments, err := json.Marshal(&sidecar.AgentSendToolArgs{Thread: thread, To: "me", Body: body})
	if err != nil {
		return nil, err
	}
	// A person's prompt takes its first write only once the agent wrote down what it understood (DESIGN-COMPUTE.md §33.6
	// and §35.6), so the model plans its one step first, as every model is told to.
	const plan = `{"goal":"Report the test result","done":"The reply is on the thread","deadline":"in an hour","first_pass":["reply"],` +
		`"steps":[{"id":"reply","title":"Send the reply","state":"doing"}]}`
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{
		{Match: &computetest.ScriptedMatch{UserText: "Report the test result"}, ToolCalls: []*computetest.ScriptedToolCall{
			{Id: "plan", Name: sidecar.AgentToolWorkPlan, Arguments: plan},
		}},
		{Match: &computetest.ScriptedMatch{ToolCallId: "plan"}, ToolCalls: []*computetest.ScriptedToolCall{
			{Id: "reply", Name: sidecar.AgentToolSend, Arguments: string(arguments)},
		}},
		{Match: &computetest.ScriptedMatch{ToolCallId: "reply"}, Text: []string{"Report sent."}},
	}})
	if err != nil {
		return nil, err
	}
	router, err := newScriptedInferRouter(ctx, model)
	if err != nil {
		return nil, err
	}
	skill := sidecar.NewAgentsHarnessSkill(&sidecar.AgentsHarnessSkillArgs{
		Client: running.AgentsClient, Tools: tools, Harness: "ur test",
	})
	sources := sidecar.NewSessionHarnessSources(&sidecar.SessionHarnessSourcesArgs{Journal: journal, Runs: runs, Version: sidecar.Version})
	events := make(chan *sidecar.HarnessEvent, 1)
	harness, err := sidecar.NewHarness(&sidecar.HarnessArgs{
		Router: router, Journal: sources.Journal, Skill: skill, Runs: runs,
		WorkspaceParent: workspace,
		Observer: func(agentId sidecar.Id, event *sidecar.HarnessEvent) {
			sources.Observer(agentId, event)
			var callId string
			if event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("toolCallId", &callId) && callId == "reply" {
				select {
				case events <- event:
				default:
				}
			}
		},
	})
	if err != nil {
		return nil, err
	}
	sources.Bind(harness)
	agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{
		Name: "builder", Model: computetest.ScriptedModelDefaultName, Tools: []string{sidecar.AgentToolWorkPlan, sidecar.AgentToolSend},
	})
	if err != nil {
		harness.Close()
		return nil, err
	}
	if agent.Name() != "builder" || agent.Run().Tainted() {
		harness.Close()
		return nil, errors.New("the builder Harness did not start with its agent and an untainted run")
	}
	return &agentsHarness{harness: harness, agent: agent, model: model, events: events}, nil
}

func (self *agentsHarness) send(ctx context.Context) (*sidecar.AgentSendToolResult, error) {
	if err := self.agent.Prompt(ctx, "Report the test result", nil); err != nil {
		return nil, err
	}
	if err := self.agent.WaitForIdle(ctx); err != nil {
		return nil, err
	}
	if self.model.Remaining() != 0 {
		return nil, fmt.Errorf("the Harness left %d scripted model turns unused", self.model.Remaining())
	}
	select {
	case event := <-self.events:
		var failed bool
		var result struct {
			Details sidecar.AgentSendToolResult `json:"details"`
		}
		if !event.Decode("isError", &failed) || failed || !event.Decode("result", &result) || result.Details.Id == "" {
			return nil, fmt.Errorf("the Harness agent_send ended with %s", event.Field("result"))
		}
		return &result.Details, nil
	default:
		return nil, errors.New("the Harness completed without an agent_send result")
	}
}
