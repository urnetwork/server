//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-3's agents: Dana's agent, a gateway session of her editor and an agent nobody watches spend the last credit. Each
// is refused by name on the paid model, goes on with the local one, and is served again after the top-up.
package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/mcp"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

// See the file's comment.
func TestE2eUserPay3Agents(t *testing.T) {
	const localAnswer, localGatewayAnswer = "The second shelf holds four boxes.", "The local model reads the same notes."
	const secondShelf, localNotes = "Count the second shelf.", "Read the notes on this laptop."
	closing := newPayBudgetClose(t, "PAY-3")
	var model *computetest.ScriptedModel
	prepare := func(t testing.TB) {
		var err error
		if model, err = computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{
			{Match: &computetest.ScriptedMatch{UserText: secondShelf}, Text: []string{localAnswer}},
			{Match: &computetest.ScriptedMatch{UserText: localNotes}, Text: []string{localGatewayAnswer}},
		}}); err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, model.Manifest())
	}
	// Two paid calls spend all of it.
	const funding = 2 * userPay4AgentReserve
	runUserPayDevices(t, "PAY-3", 2, funding, prepare, func(ctx context.Context, run *userPayRun, devices *userPay4Devices) {
		t := devices.t
		core := devices.laptop.device.Sidecar()
		if err := core.SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		computeledger.RegisterComputeSpendableService("pay3-agents", computeLedgerStripeBuyer{networkId: devices.networkId})
		// An enclave's hourly rate gives the balance its hour of grace.
		const hourly = computeLedgerCredit / 4
		computeledger.RegisterComputeEnclaveRates(pay3WalletGraceRates{networkId: devices.networkId, hourly: hourly})
		review := func() {
			t.Helper()
			job := work.RegisteredJob(work.ComputeJobSuspend)
			if job == nil {
				t.Fatal("the registered compute suspension job is missing")
			}
			for args := []byte(nil); ; {
				next, err := job.Run(ctx, args)
				if err != nil {
					t.Fatalf("run the registered suspension job: %v", err)
				}
				if len(next) == 0 {
					return
				}
				args = next
			}
		}
		requireState := func(state sidecar.ComputeAccountState, balance int64) {
			t.Helper()
			shown, err := devices.client(devices.laptop.device).Balance(ctx)
			if err != nil || shown.State != state || shown.BalanceNanoUsd != balance || shown.HeldNanoUsd != 0 {
				t.Fatalf("Dana reads %+v, %v, want %s with %s", shown, err, state, sidecar.ComputeMoneyText(balance))
			}
		}

		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		newAgent := func(name string) (sidecar.HarnessAgent, <-chan *sidecar.HarnessEvent) {
			t.Helper()
			agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: userPay4AgentModel, Tools: []string{"read"}})
			if err != nil {
				t.Fatalf("start %s: %v", name, err)
			}
			events := make(chan *sidecar.HarnessEvent, 256)
			agent.Subscribe(func(event *sidecar.HarnessEvent) {
				select {
				case events <- event:
				case <-ctx.Done():
				}
			})
			return agent, events
		}
		watched, watchedEvents := newAgent("dana-inventory")
		defer watched.Close()
		defer harness.UiBroker().AttachPerson(watched.Run().Id())()
		nightly, nightlyEvents := newAgent("dana-nightly")
		defer nightly.Close()
		editor := openUserPay3Editor(ctx, t, devices.laptop.device.Settings, core)
		defer editor.close()

		// The last credit serves one call each.
		const firstAnswer, editorAnswer = "The first shelf holds nine boxes.", "The notes list nine boxes."
		settlement := devices.settleInOrder()
		devices.provider.Script(userPay4AgentTurn(firstAnswer))
		if err := watched.Prompt(ctx, "Count the first shelf.", nil); err != nil {
			t.Fatal(err)
		}
		devices.settleNext(ctx, settlement, userPay4AgentReserve, nil)
		if answer, stop, message := awaitUserPay4End(t, ctx, watchedEvents); stop != sidecar.HarnessStopEnded || answer != firstAnswer {
			t.Fatalf("Dana's agent ended with %s, %q and %q", stop, answer, message)
		}
		devices.provider.Script(userPay4AgentTurn(editorAnswer))
		reply := editor.ask(ctx, userPay4AgentModel, "Read the notes.")
		devices.settleNext(ctx, settlement, userPay4AgentReserve, nil)
		requireUserPay3Answer(t, ctx, reply, editorAnswer)
		requireState(sidecar.ComputeAccountStateLow, 0)

		refusedAll := func(state sidecar.ComputeAccountState) {
			t.Helper()
			served := len(devices.provider.Calls())
			select {
			case got := <-editor.ask(ctx, userPay4AgentModel, "Read the notes in "+string(state)+"."):
				checkGatewayRefusal(t, got, http.StatusTooManyRequests, sidecar.GatewayErrorCodeInsufficientQuota)
				if !bytes.Contains(got.body, []byte("Your compute balance ran out.")) {
					t.Fatalf("the editor's refusal does not name the balance: %s", got.body)
				}
			case <-ctx.Done():
				t.Fatalf("the editor's refusal never came: %v", ctx.Err())
			}
			// Nobody watches this one, so it stops and says why.
			if err := nightly.Prompt(ctx, "Count every shelf in "+string(state)+".", nil); err != nil {
				t.Fatal(err)
			}
			if _, stop, message := awaitUserPay4End(t, ctx, nightlyEvents); stop != sidecar.HarnessStopError ||
				!strings.Contains(message, string(sidecar.InferErrorInsufficientQuota)) || !strings.Contains(message, sidecar.InferQuotaReasonBalance) {
				t.Fatalf("the agent nobody watches stopped with %s and %q in %s", stop, message, state)
			}
			if calls := len(devices.provider.Calls()); calls != served {
				t.Fatalf("the provider served %d paid calls in %s", calls-served, state)
			}
		}

		// In grace: refused by name, and Dana moves her agent to the local model.
		review()
		requireState(sidecar.ComputeAccountStateGrace, 0)
		run.at(0, func() { devices.restartBroker(ctx) })
		refusedAll(sidecar.ComputeAccountStateGrace)
		if err := watched.Prompt(ctx, secondShelf, nil); err != nil {
			t.Fatal(err)
		}
		respond := func(options []string, choice string) {
			t.Helper()
			request := awaitUserDirectEvent(t, ctx, watchedEvents, sidecar.HarnessEventUiRequest).UiRequest()
			if request == nil || request.Method != sidecar.HarnessUiSelect || !slices.Contains(request.Options, choice) {
				t.Fatalf("Dana's agent asks %+v, want %q among its options", request, choice)
			}
			for _, option := range options {
				if !slices.Contains(request.Options, option) {
					t.Fatalf("the refused run does not offer %q: %q", option, request.Options)
				}
			}
			if 0 < len(options) && (request.Title != userPay4AgentModel+" failed: "+string(sidecar.InferErrorInsufficientQuota) ||
				!strings.Contains(request.Message, sidecar.InferQuotaReasonBalance) || slices.Contains(request.Options, sidecar.HarnessFailureRaiseBudget)) {
				t.Fatalf("the run's question does not name the balance: %+v", request)
			}
			if err := harness.UiBroker().Respond(&sidecar.HarnessUiResponse{Id: request.Id, Value: &choice}); err != nil {
				t.Fatalf("choose %s: %v", choice, err)
			}
		}
		respond([]string{sidecar.HarnessFailureRetry, sidecar.HarnessFailureLocal, sidecar.HarnessFailureAddCredit}, sidecar.HarnessFailureAnotherModel)
		respond(nil, computetest.ScriptedModelDefaultName)
		if answer, stop, message := awaitUserPay4End(t, ctx, watchedEvents); stop != sidecar.HarnessStopEnded || answer != localAnswer {
			t.Fatalf("the agent on the local model ended with %s, %q and %q", stop, answer, message)
		}

		// Past the grace the local model still answers the editor, and the paid one refuses.
		devices.computeLedgerWorld.clock.AdvanceTo(devices.computeLedgerWorld.clock.Now().Add(time.Hour))
		review()
		requireState(sidecar.ComputeAccountStateSuspended, 0)
		run.at(1, func() { devices.restartBroker(ctx) })
		refusedAll(sidecar.ComputeAccountStateSuspended)
		requireUserPay3Answer(t, ctx, editor.ask(ctx, computetest.ScriptedModelDefaultName, localNotes), localGatewayAnswer)
		if model.Remaining() != 0 {
			t.Fatalf("the local model has %d turns left", model.Remaining())
		}
		requireState(sidecar.ComputeAccountStateSuspended, 0)

		// The top-up serves the same session and the agent nobody watches again.
		const topUp = 10 * computeLedgerCredit
		credited, err := computeledger.ComputeCreditLot(devices.env, ctx, devices.computeLedgerWorld.settings, &computeledger.ComputeCreditRequest{
			NetworkId: devices.networkId, Kind: computemodel.ComputeLotKindPurchase, Market: computemodel.ComputeMarketStripe,
			MarketRef: "pi_top_up_" + devices.networkId.String(), AmountNanoUsd: topUp,
		})
		if err != nil || !credited.Credited || !credited.Projected {
			t.Fatalf("Dana's top-up: %+v, %v", credited, err)
		}
		requireState(sidecar.ComputeAccountStateActive, topUp)
		devices.provider.Script(userPay4AgentTurn(editorAnswer))
		reply = editor.ask(ctx, userPay4AgentModel, "Read the notes again.")
		devices.settleNext(ctx, settlement, userPay4AgentReserve, nil)
		requireUserPay3Answer(t, ctx, reply, editorAnswer)
		const nightlyAnswer = "Every shelf holds thirteen boxes."
		devices.provider.Script(userPay4AgentTurn(nightlyAnswer))
		if err := nightly.Prompt(ctx, "Count every shelf again.", nil); err != nil {
			t.Fatal(err)
		}
		devices.settleNext(ctx, settlement, userPay4AgentReserve, nil)
		if answer, stop, message := awaitUserPay4End(t, ctx, nightlyEvents); stop != sidecar.HarnessStopEnded || answer != nightlyAnswer {
			t.Fatalf("the agent nobody watches ended with %s, %q and %q after the top-up", stop, answer, message)
		}
		requireState(sidecar.ComputeAccountStateActive, topUp-2*userPay4AgentReserve)
		if calls := len(devices.provider.Calls()); calls != 4 || devices.provider.Remaining() != 0 {
			t.Fatalf("the provider served %d paid calls, want 4", calls)
		}
		checkUserPayPrivacy(t, devices.World, devices.serviceLog, "Count the first shelf.", firstAnswer, "Read the notes", editorAnswer,
			secondShelf, localAnswer, localNotes, localGatewayAnswer, nightlyAnswer)
		// the worker books the four settled calls
		devices.computeLedgerWorld.book(ctx, devices.networkId, 4)
		closing.plantPayWords("Count the first shelf.", firstAnswer, "Read the notes", editorAnswer, secondShelf, localAnswer, localNotes,
			localGatewayAnswer, nightlyAnswer)
		closing.finishPayWallet(ctx, t, devices.laptop.network, funding+topUp, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: 4 * userPay4AgentReserve,
		}, "repo_create(agents)", "repo_create(agent)", "repo_create(agent)")
	})
}

// Dana's editor, a harness whose model calls pass through the laptop's own gateway.
type userPay3Editor struct {
	fronts  *sidecar.GatewayFronts
	gateway *sidecar.GatewayServer
	client  *http.Client
	url     string
	token   string
	asked   int
}

// An editor of Dana's that reaches models through ur's gateway, on a session of its own.
func openUserPay3Editor(ctx context.Context, t testing.TB, settings *sidecar.SidecarSettings, core *sidecar.Sidecar) *userPay3Editor {
	t.Helper()
	router, err := core.InferRouter()
	if err != nil {
		t.Fatal(err)
	}
	hosts := &gatewaySessionNetwork{Sidecar: core, router: router}
	processes := sidecartest.NewFakeProcessTable(sidecar.RealClock{})
	mcpSettings := mcp.NewMcpServerSettings(settings, sidecar.Version)
	mcpSettings.Processes = processes
	gatewaySettings := sidecar.DefaultGatewaySettings()
	gatewaySettings.PortFirst, gatewaySettings.PortLast = 51000, 59000
	gateway := sidecar.NewGatewayServer(&sidecar.GatewayServerArgs{StateDirectory: t.TempDir(), Settings: gatewaySettings, Processes: processes})
	gateway.SetHosts(hosts)
	gateway.SetRunBinder(mcp.NewMcpServer(nil, mcpSettings).Binder().GatewayRunBinder())
	fronts := gateway.MountFronts(&sidecar.GatewayFrontsArgs{
		Recorder: sidecar.NewGatewayCallRecorder(&sidecar.GatewayCallRecorderArgs{Hosts: hosts}),
	})
	_, token := mintGatewaySession(t, ctx, gateway, processes, "dana-editor")
	return &userPay3Editor{
		fronts: fronts, gateway: gateway, token: token.Token,
		client: &http.Client{Transport: &http.Transport{}},
		url:    "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(gateway.Status().Port)) + "/v1/chat/completions",
	}
}

// Closes the editor's gateway and its connections.
func (self *userPay3Editor) close() {
	self.client.CloseIdleConnections()
	self.fronts.Close()
	self.gateway.Close()
}

// Asks model prompt in the editor's one session.
func (self *userPay3Editor) ask(ctx context.Context, model string, prompt string) <-chan gatewaySessionReply {
	self.asked++
	request := &gatewaySessionRequest{
		url: self.url, token: self.token, session: "dana-editor-session", key: "dana-editor-" + strconv.Itoa(self.asked),
		body: fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"stream":true}`, model, prompt),
	}
	replies := make(chan gatewaySessionReply, 1)
	go func() { replies <- request.send(ctx, self.client, nil) }()
	return replies
}

// Waits for the next reply, which must be whole and hold answer.
func requireUserPay3Answer(t testing.TB, ctx context.Context, replies <-chan gatewaySessionReply, answer string) {
	t.Helper()
	select {
	case reply := <-replies:
		if reply.err != nil || reply.status != http.StatusOK || !bytes.Contains(reply.body, []byte(answer)) || !bytes.Contains(reply.body, []byte("data: [DONE]")) {
			t.Fatalf("the editor got HTTP %d, %s, %v, want %q", reply.status, reply.body, reply.err, answer)
		}
	case <-ctx.Done():
		t.Fatalf("the editor's answer never came: %v", ctx.Err())
	}
}
