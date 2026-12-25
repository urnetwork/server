//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A call from Codex to a direct model through the loopback gateway, from the disclosure's stop to the one charge.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"
)

// Codex's pinned wire reaches a direct model through the loopback gateway. The
// disclosure stops the first turn, and the confirmed turn is held, answered and
// charged once by the counts the provider's own usage route reports.
func TestComputeDirectCallThroughTheCodexGateway(t *testing.T) {
	transcript, prompt := directCodexTranscript(t)
	runComputeDirectSettledCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		settled := world.attachSettledCaller(ctx, world.addCallers(ctx, "direct-codex", 1)[0])
		caller := settled.directComputeCaller
		target, err := conformance.NewGatewayTarget(ctx, &conformance.GatewayTargetArgs{
			Sidecar: caller.device.Sidecar(), NetworkId: caller.device.Sidecar().Identity().NetworkId,
			Router: caller.Router, Harness: conformance.HarnessCodex, StateDirectory: t.TempDir(),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer target.Close()
		replay := func(expect *conformance.TranscriptExpect) *conformance.Report {
			transcript.Sessions[0].Requests[0].Expect = expect
			report, err := conformance.Run(ctx, transcript, target.Target())
			if err != nil {
				t.Errorf("replay Codex's turn: %v", err)
				return nil
			}
			if !report.Passed() || len(report.Requests) != 1 {
				t.Errorf("Codex's turn broke its contract: %v", report.Failures())
				return nil
			}
			return report
		}

		if replay(&conformance.TranscriptExpect{Status: http.StatusForbidden, ErrorCode: string(sidecar.InferErrorDisclosureRequired)}) == nil {
			t.FailNow()
		}
		if world.authorizeCount.Load() != 0 || world.signer.sign.Load() != 0 || len(world.provider.Calls()) != 0 {
			t.Fatal("Codex's turn passed the disclosure before a confirmation")
		}
		world.heldDirect(ctx, caller, 0)
		world.confirmDirect(ctx, caller)

		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		turn := directFixtureTurn()
		turn.Stall = stall
		world.provider.Script(turn)
		reports := make(chan *conformance.Report, 1)
		go func() {
			reports <- replay(&conformance.TranscriptExpect{Status: http.StatusOK, Output: []string{"message"}, DroppedTools: []string{"web_search"}})
		}()
		var report *conformance.Report
		select {
		case <-stall.Reached():
		case <-reports:
			t.Fatal("Codex's turn finished before the provider checkpoint")
		case <-ctx.Done():
			t.Fatalf("wait for the provider checkpoint: %v", ctx.Err())
		}
		world.heldDirect(ctx, caller, directFixtureHold)
		stall.Release()
		select {
		case report = <-reports:
		case <-ctx.Done():
			t.Fatalf("wait for Codex's answer: %v", ctx.Err())
		}
		if report == nil {
			t.FailNow()
		}

		calls := world.provider.Calls()
		if len(calls) != 1 || !calls[0].ZeroRetentionAsked || calls[0].Hotkey != world.signer.key.Hotkey() || calls[0].DeclaredModel != directFixtureModelPart {
			t.Fatalf("the provider did not take one signed zero-retention call from Codex: %+v", calls)
		}
		if !bytes.Contains(calls[0].Body, []byte(prompt)) || !bytes.Contains(calls[0].Body, []byte(`"shell"`)) || bytes.Contains(calls[0].Body, []byte("web_search")) {
			t.Fatal("the provider's request lost Codex's prompt or its shell tool, or kept the hosted search tool")
		}
		recorded := target.Recorded()
		answered := recorded[len(recorded)-1]
		if answered.RunId == (sidecar.Id{}) || answered.ResponseId != report.Requests[0].ResponseId || answered.End == nil || answered.End.Usage == nil ||
			answered.End.Usage.InputTokens != 70 || answered.End.Usage.OutputTokens != 20 || answered.End.Usage.ChargeNanoUsd != directFixtureCharge {
			t.Fatalf("the gateway recorded Codex's turn as %+v", answered)
		}

		call := world.keptDirectCall(caller, 1)
		world.requireSettledCharge(settled, call, directFixtureCharge, directFixtureModelPart)
		world.repeatDirectSettlement(ctx, settled, call, directFixtureCharge)
		world.checkDirectSettlement(ctx, caller, call, directFixtureCharge, 0, 1)
		usage, err := world.directUsage(ctx, call)
		if err != nil || usage.State != computeservice.ComputeUsageFinished || usage.InputTokens != 70 || usage.OutputTokens != 20 {
			t.Fatalf("the provider's usage disagrees with the counts Codex was given: %+v, %v", usage, err)
		}
		world.checkDirectPrivacy(prompt, call)
	})
}

// The current pinned release's first turn with this fixture's direct model in
// the body, and the words the person typed in it.
func directCodexTranscript(t *testing.T) (*conformance.Transcript, string) {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	directory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar's pinned Codex wire: %v", err)
	}
	transcripts, err := conformance.LoadTranscripts(filepath.Join(strings.TrimSpace(string(directory)), "sidecartest", "conformance", "testdata"), conformance.HarnessCodex)
	if err != nil {
		t.Fatal(err)
	}
	transcript := conformance.TranscriptOfRole(transcripts, conformance.TranscriptRoleCurrent)
	if transcript == nil || len(transcript.Sessions) == 0 || len(transcript.Sessions[0].Requests) == 0 {
		t.Fatal("the pinned Codex wire has no first turn")
	}
	session := *transcript.Sessions[0]
	request := *session.Requests[0]
	body := map[string]json.RawMessage{}
	if err := json.Unmarshal(request.Body, &body); err != nil {
		t.Fatal(err)
	}
	var input []struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body["input"], &input); err != nil {
		t.Fatal(err)
	}
	prompt := ""
	for _, message := range input {
		if message.Role == "user" && len(message.Content) == 1 {
			prompt = message.Content[0].Text
		}
	}
	if prompt == "" {
		t.Fatal("the pinned Codex turn has no person's words")
	}
	body["model"] = json.RawMessage(`"` + directFixtureModel + `"`)
	if request.Body, err = json.Marshal(body); err != nil {
		t.Fatal(err)
	}
	// The fixture provider's own turn answers, so the pinned model's is left out.
	request.Model = nil
	session.Requests = []*conformance.TranscriptRequest{&request}
	pinned := *transcript
	pinned.Sessions = []*conformance.TranscriptSession{&session}
	return &pinned, prompt
}
