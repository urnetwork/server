//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// GATE-4: a person's plan reaches another harness through the gateway only
// where that person turned it on for that harness on that device. The two
// companies are the review cases' issuers and APIs on private listeners.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userGatePlanModel  = "chatgpt-judge-off"
	userGatePlanAnswer = "The plan's model read the fixture notes."
)

const userGatePlanWarning = "Codex will use your ChatGPT plan through URnetwork. OpenAI gives this login to one app, and may block your account for using it in another. URnetwork keeps a full, encrypted copy of these calls in your own vault."

// Waits until a call has reached the plan's company and is held there.
func awaitUserGateStall(t testing.TB, ctx context.Context, stall *computetest.ScriptedStall, call *userGateHarnessWait) {
	t.Helper()
	awaitUserGateTaken(t, ctx, stall.Reached(), "a call to reach its company", call)
}

// Waits for taken, failing with the answer of any of calls that ended first.
func awaitUserGateTaken(t testing.TB, ctx context.Context, taken <-chan struct{}, what string, calls ...*userGateHarnessWait) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, userGateCommandTimeout)
	defer cancel()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-taken:
			return
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", what, ctx.Err())
		case <-tick.C:
		}
		for _, call := range calls {
			if !call.pending() {
				reply := call.reply()
				t.Fatalf("wait for %s: %s's call ended first with HTTP %d %s %s", what, call.harness.name, reply.Status, reply.Error, reply.Body)
			}
		}
	}
}

// Runs a case like runDirectComputeCase, on a world whose networks take format-2 files: a plan's login is kept in one.
func runUserGatePlanCase(t *testing.T, run func(context.Context, *directComputeWorld)) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		settings.CaseClose = caseCloseRunning.Load()
		configureComputeLedgerWorld(settings, "")
		settings.CaseClose = caseCloseRunning.Load()
		world := attachComputeLedgerWorld(t, NewWorld(t, settings))
		defer world.Close()
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		run(ctx, newDirectComputeWorld(t, ctx, world))
	})
}

// Turns plan's switch at Dana's terminal, which shows text before its question.
func confirmUserGatePlan(t testing.TB, desk *userGateDesk, plan, state, question, text string) {
	t.Helper()
	command := desk.cli.command(desk.ctx, desk.cli.executable, "plan", "gateway", plan, "--harness=codex", state)
	output, err := answerUserCliPrompt(t, command, text, question, "y", nil)
	if err != nil || !bytes.Contains(output, []byte("codex access to "+plan+" is "+state+" on this device.")) {
		t.Fatalf("ur plan gateway %s %s: %v: %s", plan, state, err, output)
	}
}

// The phone sees which of the laptop's harnesses may use the plan, holds no switch of its own and is offered no plan.
func checkUserGatePlanPhone(t testing.TB, desk *userGateDesk) {
	t.Helper()
	phone := desk.phone.device.Sidecar()
	router := desk.attachRouter(desk.phone, nil)
	catalog, err := router.Router.Catalog(desk.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range catalog.Entries() {
		if entry.Kind == sidecar.InferCatalogKindPlan && entry.Unavailable == "" {
			t.Fatalf("the phone is offered %s", entry.Name(entry.DefaultEffort))
		}
	}
	request := &sidecar.InferRequest{Model: userGatePlanModel, Messages: []*sidecar.InferMessage{{
		Role: sidecar.InferRoleUser, Parts: []*sidecar.InferPart{{Kind: sidecar.InferPartText, Text: "On the phone."}},
	}}}
	if err := router.Router.Check(desk.ctx, request); err == nil {
		t.Fatal("the phone's call to the plan's model was accepted")
	}
	// its app shows the laptop's switch, and turns none even with the warning read
	app := net6SdkApp(t, desk.ctx, phone, userPlanMethods(desk.ctx))
	reported := []sidecar.PlanGatewayReport{{DeviceId: desk.laptop.device.Sidecar().Identity().SidecarId, Harnesses: []string{"codex"}}}
	awaitUserDec12Reports(t, desk.ctx, app, "the phone", sidecar.PlanIdChatGpt, reported)
	if warning := app.Plans().GatewayWarning(sidecar.PlanIdChatGpt, "codex"); warning != userGatePlanWarning {
		t.Fatalf("the phone's warning reads %q", warning)
	}
	for _, on := range []bool{false, true} {
		if err := app.Plans().SetGateway(sidecar.PlanIdChatGpt, "codex", on); err == nil {
			t.Fatalf("the phone set the laptop's switch to %t", on)
		}
	}
	awaitUserDec12Reports(t, desk.ctx, app, "the phone", sidecar.PlanIdChatGpt, reported)
}

// The app shows the plan's reset time and which harness holds the switch.
func checkUserGatePlanLimit(t testing.TB, desk *userGateDesk, reset time.Time) {
	t.Helper()
	answer, err := desk.app.Plans().List()
	if err != nil {
		t.Fatal(err)
	}
	var views []*sidecar.PlanView
	if err := json.Unmarshal([]byte(answer), &views); err != nil {
		t.Fatalf("read the app's plans: %v: %s", err, answer)
	}
	for _, view := range views {
		if view.Id != sidecar.PlanIdChatGpt {
			if len(view.Harnesses) != 0 {
				t.Fatalf("the app shows %s on for %v", view.Id, view.Harnesses)
			}
			continue
		}
		if view.Limit == nil || view.Limit.ResetAtMs != reset.UnixMilli() || !slices.Equal(view.Harnesses, []string{"codex"}) {
			t.Fatalf("the app shows the limited plan as %+v", view)
		}
		return
	}
	t.Fatalf("the app lists no ChatGPT plan: %s", answer)
}

// Sends one of a harness's requests with its token from the test's own process, as a program Dana pasted it into would.
func sendUserGatePasted(t testing.TB, ctx context.Context, desk *userGateDesk, token string, order *userGateHarnessOrder) *userGateHarnessReply {
	t.Helper()
	reply := startUserGatePasted(t, ctx, desk, token, order).reply()
	if reply.Error != "" {
		t.Fatalf("the pasted token's call: %s", reply.Error)
	}
	return reply
}

// The same, not waiting for the answer.
func startUserGatePasted(t testing.TB, ctx context.Context, desk *userGateDesk, token string, order *userGateHarnessOrder) *userGateHarnessWait {
	t.Helper()
	process := &userGateHarnessProcess{name: "script", config: &userGateHarnessConfig{baseUrl: "http://" + desk.gatewayAddress()},
		client: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}}
	sent := *order
	sent.Token = token
	wait := &userGateHarnessWait{harness: &userGateHarness{t: t, ctx: ctx, name: "the pasted token"}, replies: make(chan *userGateHarnessReply, 1)}
	go func() { wait.replies <- process.run(ctx, &sent) }()
	return wait
}

// The MCP server ur install wrote into Codex's own configuration, as Codex starts it.
func readUserGateCodexMcp(t testing.TB, cli *userGatewayCli) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cli.home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(data), "[mcp_servers.ur]\n")
	if !found {
		t.Fatalf("ur install codex wrote no MCP server: %s", data)
	}
	section, _, _ = strings.Cut(section, "\n[")
	server := []string{""}
	for _, line := range strings.Split(section, "\n") {
		key, value, _ := strings.Cut(line, " = ")
		switch key {
		case "command":
			server[0], err = strconv.Unquote(value)
		case "args":
			args := []string{}
			err = json.Unmarshal([]byte(value), &args)
			server = append(server, args...)
		}
		if err != nil {
			t.Fatalf("read Codex's MCP server %s: %v", key, err)
		}
	}
	if server[0] != cli.executable || len(server) < 2 {
		t.Fatalf("Codex would start %q as ur's MCP server", server)
	}
	return server
}
