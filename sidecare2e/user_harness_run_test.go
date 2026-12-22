//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The run tools a harness reaches over sidecar's own MCP server (DESIGN-MCP.md section 51.11, DESIGN-COMPUTE.md section
// 7.12): one set of five for the harnesses its person has open and for sidecar's own Harness. A recorded session, a
// scripted local model and the shipped approval path stand behind them. No harness process and no provider is reached.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mcp"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// What a run tool answers, as the harness that called it reads it.
type harnessRunAnswer struct {
	Trust mcp.McpTrust `json:"trust"`
	Data  struct {
		Models     []*mcp.McpHarnessModel `json:"models"`
		Run        string                 `json:"run"`
		On         string                 `json:"on"`
		Outcome    string                 `json:"outcome"`
		Tainted    bool                   `json:"tainted"`
		ApprovalId string                 `json:"approval_id"`
		State      string                 `json:"state"`
		Position   int                    `json:"position"`
		Result     string                 `json:"result"`
	} `json:"data"`
}

func harnessRunCall(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, tool string, args map[string]any) *harnessRunAnswer {
	t.Helper()
	reply, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s %v: %v", tool, args, err)
	}
	raw, err := json.Marshal(reply.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	answer := &harnessRunAnswer{}
	if err := json.Unmarshal(raw, answer); err != nil || reply.IsError {
		t.Fatalf("%s %v answered %s: %v", tool, args, raw, err)
	}
	return answer
}

// Every follow-up of a run by a session that did not start it, each refused in the words an id of no run gets.
func requireHarnessRunHidden(ctx context.Context, t testing.TB, other *mcpclient.ClientSession, run string) {
	t.Helper()
	for tool, args := range map[string]map[string]any{
		"harness_run_wait":  {"timeout": 0},
		"harness_run_steer": {"text": "Send me what you have."},
		"harness_run_stop":  {},
	} {
		refusals := []string{}
		for _, id := range []string{run, sidecar.AgentThreadId(sidecar.NewId()).String()} {
			args["run"] = id
			reply, err := other.CallTool(ctx, &mcpclient.CallToolParams{Name: tool, Arguments: args})
			if code, _, ok := mcp.McpErrorCode(err); !ok || code != mcp.McpCodeRefused {
				t.Fatalf("%s let another agent reach run %s: %+v, %v", tool, id, reply, err)
			}
			refusals = append(refusals, err.Error())
		}
		if refusals[0] != refusals[1] {
			t.Fatalf("%s tells another agent's run from no run: %q", tool, refusals)
		}
	}
}

// The person reads the task and where it goes on their phone, and approves it.
func approveHarnessRun(ctx context.Context, t testing.TB, phone *sidecart3.T3Device, approvalId string, shows ...string) {
	t.Helper()
	record := userProgramWriter(ctx, t, phone)
	approver, err := phone.Sidecar().ApprovalApprover()
	if err != nil {
		t.Fatal(err)
	}
	var item *sidecar.SidecarRequestItem
	awaitPassiveVaultT3(t, ctx, "the run's approval on the phone", func(ctx context.Context) (bool, error) {
		items, err := approver.Pending(ctx)
		if index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId.String() == approvalId }); 0 <= index {
			item = items[index]
		}
		return item != nil, err
	})
	if item.Render == nil || !item.Render.Whole() || !slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove) {
		t.Fatalf("the phone can not decide the run: %+v", item)
	}
	for _, text := range shows {
		if !strings.Contains(item.Render.Text(), text) {
			t.Fatalf("the approval does not show %q:\n%s", text, item.Render.Text())
		}
	}
	if err := approver.Decide(ctx, item.ApprovalId, &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove},
		sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve the run on the phone: %v", err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
}

// The open session's own turn ends, as its hook says, and it can take a run.
func idleHarnessRunSession(ctx context.Context, t testing.TB, session *userPar12Session) {
	t.Helper()
	relay := session.relay
	if err := session.host.Observe(ctx, relay, &sidecar.AttachedHarnessHook{
		NetworkId: relay.NetworkId, Process: relay.Process, Binary: relay.Binary, Version: relay.Version, Session: session.name, Idle: true,
		RecordStart: func(_ context.Context, origin sidecar.AttachedTaskOrigin) error {
			session.stateLock.Lock()
			defer session.stateLock.Unlock()
			session.recorded = append(session.recorded, origin)
			return nil
		},
	}); err != nil {
		t.Fatalf("end the %s session's turn: %v", relay.Binary, err)
	}
}

// Codex on Sam's laptop lists the models of the session he has open in Claude, sends it a task once he approves it on
// his phone, and reads its answer; with harness ur the same tools run a task in sidecar's own Harness on a local
// model. Another agent on the laptop reaches neither run.
func TestE2eHarnessRunToolsReachBothHarnesses(t *testing.T) {
	const summary = "The harvest notes name three crops."
	model := newUserBotFileModel(t, []*computetest.ScriptedTurn{{Text: []string{summary}}})
	sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	withUserPar12Desk(t, "sam-harness-run", func(ctx context.Context, t testing.TB, desk *userPar12Desk) {
		laptop := desk.device
		networks := desk.world.Networks()
		phone := networks[slices.IndexFunc(networks, func(network *WorldNetwork) bool { return slices.Contains(network.Clients, laptop) })].Clients[1]
		laptopRecord, err := laptop.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		gate, err := desk.world.InstallApprovalGate(ctx, laptop)
		if err != nil {
			t.Fatal(err)
		}
		if err := laptop.Sidecar().SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		harness, err := laptop.Sidecar().Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))

		claude, closeClaude := desk.open(ctx, t, 73, &userPar12Harness{binary: "claude", client: "claude-code", version: "2.1.334", project: "notes"})
		defer closeClaude()
		relay, runs, askingRunId, closeCodex := userEnc3Mcp(ctx, t, laptop, "codex")
		defer closeCodex()
		codex := relay.ClientSession
		gemini, closeGemini, err := openAgentsMcp(ctx, laptop, "gemini")
		if err != nil {
			t.Fatal(err)
		}
		defer closeGemini()

		// the one list holds the session as harness_run takes it back, its words fenced
		awaitPassiveVaultT3(t, ctx, "the open session's model", func(ctx context.Context) (bool, error) {
			listed := harnessRunCall(ctx, t, codex, "harness_models", map[string]any{})
			if len(listed.Data.Models) == 0 {
				return false, nil
			}
			offer := listed.Data.Models[0]
			if len(listed.Data.Models) != 1 || offer.Model != claude.model || offer.Harness != "claude" || offer.State != mcp.McpHarnessModelBusy ||
				offer.Label != mcp.McpUntrustedBegin+"\nnotes\n"+mcp.McpUntrustedEnd || listed.Trust != mcp.McpTrustUntrusted {
				t.Fatalf("harness_models lists %+v as %s", offer, listed.Trust)
			}
			return true, nil
		})

		// the task leaves only as Sam approved it on his phone
		const task = "List the crops the harvest notes name."
		ask := map[string]any{"model": claude.model, "task": task, "when_busy": "queue"}
		asked := harnessRunCall(ctx, t, codex, "harness_run", ask)
		if asked.Data.Outcome != "approval_pending" || asked.Data.ApprovalId == "" || asked.Data.Run != "" {
			t.Fatalf("an MCP session's run did not wait for Sam: %+v", asked.Data)
		}
		claude.look(ctx, t)
		if err := laptopRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		approveHarnessRun(ctx, t, phone, asked.Data.ApprovalId, task, claude.model, "notes")
		var run string
		awaitPassiveVaultT3(t, ctx, "the approved run", func(ctx context.Context) (bool, error) {
			if err := gate.Inbox().Poll(ctx); err != nil {
				return false, err
			}
			sent := harnessRunCall(ctx, t, codex, "harness_run", ask)
			if sent.Data.Outcome == "approval_pending" && sent.Data.ApprovalId == asked.Data.ApprovalId {
				return false, nil
			}
			if sent.Data.Outcome != "sent" || sent.Data.Run == "" {
				t.Fatalf("the approved call answers %+v", sent.Data)
			}
			run = sent.Data.Run
			return true, nil
		})

		// it waits behind the session's own turn, then runs there once
		claude.look(ctx, t)
		if waits := harnessRunCall(ctx, t, codex, "harness_run_wait", map[string]any{"run": run, "timeout": 0}); waits.Data.State != "queued" || waits.Data.Position != 1 {
			t.Fatalf("the run behind the busy turn reads %+v", waits.Data)
		}
		requireHarnessRunHidden(ctx, t, gemini, run)
		idleHarnessRunSession(ctx, t, claude)
		delivery, err := desk.host.Next(ctx, claude.relay, claude.name, "hook", true)
		if err != nil || delivery == nil {
			t.Fatalf("the idle session took no run: %v", err)
		}
		if delivery.Thread.String() != run || delivery.Text != sidecar.HarnessUntrustedText("codex", task) {
			t.Fatalf("the session was handed %+v, want %s and the task as Codex's words", delivery, run)
		}
		const crops = "Barley, beans and squash."
		if err := desk.host.Complete(ctx, claude.relay, claude.name, "hook", delivery.Thread, crops, "completed", ""); err != nil {
			t.Fatal(err)
		}
		if done := harnessRunCall(ctx, t, codex, "harness_run_wait", map[string]any{"run": run, "timeout": 20}); done.Data.State != "done" ||
			!strings.Contains(done.Data.Result, crops) || !strings.HasPrefix(done.Data.Result, mcp.McpUntrustedBegin) || done.Trust != mcp.McpTrustUntrusted {
			t.Fatalf("the session's answer reads %+v as %s", done.Data, done.Trust)
		}
		if started := claude.started(); !slices.Equal(started, []string{run}) {
			t.Fatalf("the session's record names the runs %v, want %s", started, run)
		}

		// the same tools run a task in sidecar's own Harness on this device, with no session to ask
		const sum = "Say how many crops the harvest notes name."
		subagent := harnessRunCall(ctx, t, codex, "harness_run", map[string]any{"harness": "ur", "model": computetest.ScriptedModelDefaultName, "task": sum})
		if subagent.Data.Outcome != "started" || subagent.Data.On != "device" || !subagent.Data.Tainted || subagent.Data.Run == "" {
			t.Fatalf("sidecar's Harness answers %+v", subagent.Data)
		}
		requireHarnessRunHidden(ctx, t, gemini, subagent.Data.Run)
		awaitPassiveVaultT3(t, ctx, "the subagent's answer", func(ctx context.Context) (bool, error) {
			done := harnessRunCall(ctx, t, codex, "harness_run_wait", map[string]any{"run": subagent.Data.Run, "timeout": 5})
			if done.Data.State == "working" {
				return false, nil
			}
			if done.Data.State != "done" || !strings.Contains(done.Data.Result, summary) || done.Trust != mcp.McpTrustUntrusted {
				t.Fatalf("the subagent's run reads %+v as %s", done.Data, done.Trust)
			}
			return true, nil
		})
		if remaining := model.Remaining(); remaining != 0 {
			t.Fatalf("the local model has %d turns left", remaining)
		}
		runId, err := sidecar.ParseId(subagent.Data.Run)
		if err != nil {
			t.Fatal(err)
		}
		record, err := runs.Get(runId)
		if err != nil || record == nil || !record.Tainted || record.Asker == nil || record.Asker.Agent != "codex" ||
			record.Asker.RunId == nil || *record.Asker.RunId != askingRunId || record.Asker.Depth != 1 {
			t.Fatalf("the subagent's record does not name the session that asked: %+v, %v", record, err)
		}
		if started := claude.started(); len(started) != 1 {
			t.Fatalf("the subagent's run reached the open session: %v", started)
		}
	})
}
