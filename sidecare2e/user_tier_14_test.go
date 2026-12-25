//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TIER-14: what the gateway has a harness tell its person where the balance covers no remote model. This test binary
// plays the harness.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/conformance"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	servermodel "github.com/urnetwork/server/model"
)

// What both harnesses tell the person, word for word (§48.15).
const tier14Fix = "Your compute balance ran out. Compute Pro adds 15 compute credits each month: open sidecar, or run `ur compute plan`."

// Set in the environment of the harness stand-in alone, naming the recorded request it sends.
const tier14HarnessEnv = "UR_TIER14_HARNESS_REQUEST"

// Takes the process over before the test flags parse, since ur gateway run starts it as a harness.
func init() {
	if path := os.Getenv(tier14HarnessEnv); path != "" {
		if err := sendTier14Request(path); err != nil {
			fmt.Fprintln(os.Stderr, "harness stand-in:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// Sends one recorded request to the gateway ur gateway run named, with the key it gave, and prints the answer.
func sendTier14Request(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var recorded struct {
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	}
	if err := json.Unmarshal(data, &recorded); err != nil {
		return err
	}
	base := strings.TrimSuffix(os.Getenv(sidecar.GatewayRunBaseUrlVariable), "/v1")
	call, err := http.NewRequest(http.MethodPost, base+recorded.Path, bytes.NewReader(recorded.Body))
	if err != nil {
		return err
	}
	for name, value := range recorded.Headers {
		call.Header.Set(name, value)
	}
	key := os.Getenv(sidecar.GatewayRunKeyVariable)
	call.Header.Set("Authorization", "Bearer "+key)
	call.Header.Set("x-api-key", key)
	client := &http.Client{Transport: &http.Transport{}, Timeout: time.Minute}
	answer, err := client.Do(call)
	if err != nil {
		return err
	}
	defer answer.Body.Close()
	body, err := io.ReadAll(answer.Body)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(&tier14Answer{Status: answer.StatusCode, Body: string(body)})
}

// The pinned recordings of harness, the current version's.
func tier14Transcript(t *testing.T, harness string, file string) (*conformance.Transcript, *conformance.TranscriptRequest, string) {
	t.Helper()
	locate := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "github.com/urnetwork/sidecar")
	locate.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off")
	directory, err := locate.Output()
	if err != nil {
		t.Fatalf("locate the paired Sidecar's recordings: %v", err)
	}
	transcripts, err := conformance.LoadTranscripts(
		filepath.Join(strings.TrimSpace(string(directory)), "sidecartest", "conformance", "testdata"), harness)
	if err != nil {
		t.Fatal(err)
	}
	transcript := conformance.TranscriptOfRole(transcripts, conformance.TranscriptRoleCurrent)
	if transcript == nil {
		t.Fatalf("no current recording of %s", harness)
	}
	for _, session := range transcript.Sessions {
		if session.File == file {
			return transcript, session.Requests[0], session.Id
		}
	}
	t.Fatalf("the recording of %s has no %s", harness, file)
	return nil, nil, ""
}

// One recorded turn for model, with an output the fixture's model can give.
func tier14Request(t *testing.T, harness string, file string, model string) []byte {
	t.Helper()
	transcript, request, sessionId := tier14Transcript(t, harness, file)
	body := map[string]any{}
	if err := json.Unmarshal(request.Body, &body); err != nil {
		t.Fatal(err)
	}
	body["model"] = model
	if _, ok := body["max_tokens"]; ok {
		body["max_tokens"] = 200
	}
	headers := map[string]string{transcript.Manifest.SessionHeader: sessionId}
	for name, value := range transcript.Manifest.Headers {
		headers[name] = value
	}
	for name, value := range request.Headers {
		headers[name] = value
	}
	encoded, err := json.Marshal(map[string]any{"path": transcript.Manifest.Path, "headers": headers, "body": body})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// Dana has no plan and no balance. Codex and Claude Code each ask the gateway for a remote model, and each is told how
// to fix it in its own words. Dana's app learns of it, opens the plan sheet with Compute Pro chosen, and nothing is
// bought or spent.
func TestE2eUserTier14Open(t *testing.T) {
	run := readTierRun(t, "TIER-14")
	closing := newCaseClose(t, "TIER-14", nil)
	executable := buildUserGatewayUr(t)
	requests := map[string][]byte{
		conformance.HarnessCodex:      tier14Request(t, conformance.HarnessCodex, "02-quota.json", directFixtureModel),
		conformance.HarnessClaudeCode: tier14Request(t, conformance.HarnessClaudeCode, "01-read-and-count.json", directFixtureModel),
	}
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		dana := world.addCallersWithFunding(ctx, "dana-tier-14", 1, 0)[0]
		networkId := dana.device.Sidecar().Identity().NetworkId
		// while a plan still stores for her
		note := closing.tierNote(ctx, t, dana.network)
		world.endFixturePlan(ctx, networkId)
		if err := dana.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		if err := dana.acknowledge(ctx); err != nil {
			t.Fatalf("Dana reads the model's disclosure: %v", err)
		}
		app := openTierApp(ctx, t, dana.device, nil)
		if plans := app.tiers(); plans.NetworkPlan != "community" || plans.Period != nil {
			t.Fatalf("Dana starts on %q, %+v, want no plan", plans.NetworkPlan, plans.Period)
		}
		needed := make(chan string, 16)
		defer app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventComputeNeeded) {
				needed <- event.Outcome
			}
		})).Close()

		// (1) both harnesses ask for a remote model through ur gateway run
		cli := newUserGatewayCli(t, ctx, executable, dana.device.Sidecar(), dana.Router)
		for index, harness := range []struct {
			name string
			kind string
			code int
		}{
			{name: conformance.HarnessCodex, kind: "insufficient_quota", code: http.StatusTooManyRequests},
			{name: conformance.HarnessClaudeCode, kind: "billing_error", code: http.StatusPaymentRequired},
		} {
			run.checkpointBroker(ctx, world, index, 2, dana.device)
			request := filepath.Join(cli.home, harness.name+".json")
			if err := os.WriteFile(request, requests[harness.name], 0o600); err != nil {
				t.Fatal(err)
			}
			answer := cli.runTier14Harness(t, ctx, harness.name, request)
			var refusal struct {
				Error struct {
					Type    string `json:"type"`
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if answer.Status != harness.code || json.Unmarshal([]byte(answer.Body), &refusal) != nil ||
				refusal.Error.Type != harness.kind || !strings.HasSuffix(refusal.Error.Message, tier14Fix) {
				t.Fatalf("%s was answered %d %s, want %d %s with the fix", harness.name, answer.Status, answer.Body, harness.code, harness.kind)
			}
			select {
			case action := <-needed:
				if action != sidecar.ComputeActionModel {
					t.Fatalf("%s's refusal raised compute_needed for %q", harness.name, action)
				}
			case <-ctx.Done():
				t.Fatalf("%s's refusal raised no compute_needed on Dana's device: %v", harness.name, ctx.Err())
			}
		}

		// (2) Dana opens the app on the plan sheet, Compute Pro chosen
		action := &sidecar.ComputeAction{Action: sidecar.ComputeActionModel, Reason: sidecar.InferQuotaReasonBalance}
		if upsell := app.upsell(action); upsell.Sheet != "tiers" || upsell.Plan != "pro" {
			t.Fatalf("Dana's app opened %+v, want the plan sheet with Compute Pro chosen", upsell)
		}

		// the harnesses bought nothing, and no call reached a provider
		if calls := len(world.provider.Calls()); calls != 0 {
			t.Fatalf("%d calls reached the provider with no balance", calls)
		}
		world.heldDirect(ctx, dana, 0)
		if balance := app.balance(); balance.BalanceNanoUsd != 0 || balance.AvailableNanoUsd != 0 || len(balance.Reserves) != 0 {
			t.Fatalf("Dana's balance page shows %+v, want nothing bought or spent", balance)
		}
		if plans := app.tiers(); plans.NetworkPlan != "community" || plans.Period != nil || len(plans.Requests) != 0 {
			t.Fatalf("the harnesses left Dana on %q, %+v", plans.NetworkPlan, plans.Period)
		}
		world.serviceLog.Forbid("Codex's prompt", []byte("Summarize the README."))
		world.serviceLog.Forbid("Claude Code's prompt", []byte("Read the fixture notes."))
		if world.serviceLog.ItemCount(sidecartest.PrivacyClassLog) == 0 {
			t.Fatal("the broker logged nothing to look through")
		}
		if findings := world.serviceLog.Scan(); len(findings) != 0 {
			t.Fatalf("a refused call leaked %v", findings)
		}
		closing.plantPayWords("Summarize the README.", "Read the fixture notes.")
		closing.expectWallets(ctx, t, paySoloWallet(dana.network, note, 0, 0, nil))
		closing.finish(ctx, t)
		run.completed = true
	})
	run.report(t)
}

// The gateway's answer to a harness's request, as the harness got it.
type tier14Answer struct {
	Status int    `json:"status"`
	Body   string `json:"body"`
}

// Runs one recorded harness under ur gateway run.
func (self *userGatewayCli) runTier14Harness(t testing.TB, ctx context.Context, harness string, request string) *tier14Answer {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := self.command(ctx, self.executable, "gateway", "run", harness, "--", binary)
	cmd.Env = append(slices.Clone(cmd.Env), tier14HarnessEnv+"="+request)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	answer := &tier14Answer{}
	if err != nil || json.Unmarshal(output, answer) != nil {
		t.Fatalf("ur gateway run %s: %v\n%s\n%s", harness, err, output, stderr.String())
	}
	return answer
}

// Ends the plan the shared fixture enrolled the network on, so the person has none: the Pro it includes through the
// product's own end of a period, its row, and any Pro the fixture paid for beside it.
func (self *computeLedgerWorld) endFixturePlan(ctx context.Context, networkId sidecar.Id) {
	self.t.Helper()
	reference := "fixture-plan-" + networkId.String()
	if ended, err := controller.ComputeTierEndPro(ctx, reference); err != nil || len(ended) != 1 {
		self.t.Fatalf("end the fixture plan's Pro: %d networks, %v", len(ended), err)
	}
	server.Tx(ctx, func(tx server.PgTx) {
		deleted := server.RaisePgResult(tx.Exec(ctx, `DELETE FROM compute_tier WHERE network_id = $1 AND market_ref = $2`,
			server.Id(networkId), reference))
		if deleted.RowsAffected() != 1 {
			self.t.Fatalf("the network had %d fixture plans, want one", deleted.RowsAffected())
		}
		now := server.NowUtc()
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE transfer_balance SET start_time = $2::timestamp - (end_time - start_time), end_time = $2
			WHERE network_id = $1 AND pro AND $2 < end_time
		`, server.Id(networkId), now))
	})
	servermodel.Testing_ExpireNetworkTierCache(ctx, server.Id(networkId))
	if tier := servermodel.NetworkTierOf(ctx, server.Id(networkId)); tier != servermodel.NetworkTierFree {
		self.t.Fatalf("the network is on %s after its plan ended, want none", tier)
	}
}

// The rest of the case: with the app closed the person's phone shows a notification, and the app opens on the plan
// sheet. Nothing in the product carries it yet, so there is nothing to drive.
func TestE2eUserTier14(t *testing.T) {
	t.Skip("not run: compute_needed never leaves the device that made the call. ComputeClient.Needed emits it to the apps " +
		"connected to that device at that moment, the event stream starts a new reader at its newest event, and neither " +
		"server's push nor sdk/sidecar_push.go has a kind for it, so a closed app gets no notification and an app that " +
		"opens later has no sheet to open on (DESIGN-COMPUTE §48.15). A phone's wakes carry mail, team, evs, core and " +
		"support alone (DESIGN §18.7), so a wake for compute is for the design to add first. TestE2eUserTier14Open has the open app")
}
