//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-4 and TEE-5: who may hold the machine a run goes to. A Team's residency and a member's own admit only machines
// whose place evidence binds, never a seller's word, and a member only narrows her Team's. A run that read her mail
// stays off machines nobody names until her network allows it, and a network nobody proved to be billed outside the EU
// waits for its Owner's choice before any run goes there.
//
// No custody evidence is accepted yet: the device's custody verifier is held (DESIGN-COMPUTE §19, CO-145), and so is the
// choice among sellers. TestE2eUserTee4CustodyEvidence and TestE2eUserTee5AnyVerifiedSeller stand for the steps that need
// them.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// Prompts the agent once and requires an answer from machines nobody names, labeled so, region the seller's claim.
func (self *userTeeAgent) requireServed(ctx context.Context, text string, answer string, region string) *userTeeTurn {
	world := self.person.world
	world.t.Helper()
	plantUserTee("answer", answer)
	world.script(answer)
	turn := self.prompt(ctx, text)
	if turn.failure != "" || turn.answer != answer || len(turn.attestations) == 0 {
		world.t.Fatalf("%s was not answered: %q, %q", self.agent.Name(), turn.answer, turn.failure)
	}
	for _, attestation := range turn.attestations {
		requireUserTeeAnonymousHolder(world.t, "the message's badge", attestation, region)
	}
	return turn
}

// The residency the person's settings show as her own and as her network's, each empty for none.
func (self *userTeePerson) requireResidency(own string, network string) {
	self.world.t.Helper()
	encoded, err := self.app.Models().Settings()
	if err != nil {
		self.world.t.Fatal(err)
	}
	settings := &sidecar.InferModelsSettings{}
	if err := json.Unmarshal([]byte(encoded), settings); err != nil {
		self.world.t.Fatal(err)
	}
	if string(settings.Residency) != own || string(settings.NetworkResidency) != network || settings.Unreadable {
		self.world.t.Fatalf("the settings show her own residency %s and the network's %s, wanted %s and %s", settings.Residency, settings.NetworkResidency, own, network)
	}
}

// ur infer on model is refused under code, naming rule, with nothing sent.
func (self *userTeePerson) requireInferRefused(ctx context.Context, model string, code sidecar.InferErrorCode, rule string) {
	world := self.world
	world.t.Helper()
	calls, requests := world.sentCounts()
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "infer", "--model="+model, "File the harbor's lease."))
	if err == nil || !bytes.Contains(output, []byte(code)) || !bytes.Contains(output, []byte(rule)) {
		world.t.Fatalf("ur infer on %s: %q, %v, wanted %s naming %q", model, output, err, code, rule)
	}
	if nextCalls, nextRequests := world.sentCounts(); nextCalls != calls || nextRequests != requests {
		world.t.Fatalf("ur infer on %s was refused and sent %d sealed requests", model, nextRequests-requests)
	}
}

// What ur models gives as its reason for each model it cannot offer.
func (self *userTeePerson) requireUnavailable(ctx context.Context, rule string, models ...string) {
	self.world.t.Helper()
	listing := &sidecar.InferModelsListing{}
	output := self.ur(ctx, "models", "--json")
	if err := json.Unmarshal([]byte(output), listing); err != nil {
		self.world.t.Fatalf("ur models --json: %v\n%s", err, output)
	}
	for _, model := range models {
		assertUserPolicyUnavailable(self.world.t, listing, model, rule)
	}
}

// Asks the broker itself, as a device that skipped its own check would: the device's own token and proof on an empty
// request. The answer's status and code.
func (self *userTeeWorld) askBroker(ctx context.Context, device *sidecart3.T3Device, path string) (int, computeservice.ComputeRefusalCode) {
	self.t.Helper()
	target := self.origin + path
	token, err := device.Sidecar().ServiceToken(ctx, self.t3.Api().ServiceOrigin(worldBlockComputeLedger), nil)
	if err != nil {
		self.t.Fatal(err)
	}
	signer, err := device.Sidecar().DpopSigner()
	if err != nil {
		self.t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(token))
	proof, err := signer(http.MethodPost, target, base64.RawURLEncoding.EncodeToString(digest[:]))
	if err != nil {
		self.t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, http.NoBody)
	if err != nil {
		self.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("DPoP", proof)
	request.Header.Set("Idempotency-Key", sidecar.NewId().String())
	response, err := self.apiClient().Do(request)
	if err != nil {
		self.t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64*1024))
	if err != nil {
		self.t.Fatal(err)
	}
	refusal := struct {
		Code computeservice.ComputeRefusalCode `json:"code"`
	}{}
	if err := json.Unmarshal(body, &refusal); err != nil {
		self.t.Fatalf("the broker's answer to %s: %d %q", path, response.StatusCode, body)
	}
	return response.StatusCode, refusal.Code
}

// See INTEGRATION.md, TEE-4.
func TestE2eUserTee4(t *testing.T) {
	// a place every residency here would admit, were a seller's word enough
	const region = "Germany"
	const own, team = "the rule for where models may run needs a machine that a named company holds",
		"this device can't check your network's rule for where models may run yet"
	const floor = `{"allow":["EU/EEA"]}`
	runUserTeeCase(t, 4, &userTeeWorldArgs{Instances: userTeeMachinesIn(4, region), Region: region, FirstTokenP95: 2 * time.Second, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, "no step turns on her record: a refused run sends nothing (requireRefused), and TEE-3 reads the holder each served call is recorded with")
		// each refusal names the residency it met
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.", "Filed too.", string(sidecar.InferErrorModelRefused), team,
			string(sidecar.InferErrorTeeUnverified), own)
	}}, func(ctx context.Context, world *userTeeWorld) {
		dana, sam := world.addTeamPerson(ctx, "user-tee-4-dana")
		world.saveCompute(ctx, dana, sam, `{"anonymous_eu":true}`)
		agent := dana.newAgent("filing", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, "Juniper canary: file the harbor's lease.", "Maple canary: filed.", region)
		world.cutAt(ctx, 0, 3, dana)

		// Step 3: the Team's residency refuses machines nobody names and a model with no TEE, on her device by its name and
		// at the broker, which takes no placement under one.
		for _, path := range []string{"/v1/infer/prepare", "/v1/infer/authorize"} {
			if _, code := world.askBroker(ctx, dana.device, path); code == computeservice.ComputeRefusalUpgradeRequired {
				world.t.Fatalf("the broker refuses %s before the Team set a residency", path)
			}
		}
		world.saveCompute(ctx, dana, sam, `{"anonymous_eu":true,"residency":`+floor+`}`)
		dana.requireResidency("", floor)
		agent.requireRefused(ctx, "File the next one.", sidecar.InferErrorModelRefused, team)
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorModelRefused, team)
		dana.requireInferRefused(ctx, directFixtureModel, sidecar.InferErrorModelRefused, team)
		dana.requireUnavailable(ctx, team, userTeeModel, directFixtureModel)
		for _, path := range []string{"/v1/infer/prepare", "/v1/infer/authorize"} {
			if status, code := world.askBroker(ctx, dana.device, path); status != http.StatusServiceUnavailable || code != computeservice.ComputeRefusalUpgradeRequired {
				world.t.Fatalf("the broker answers %s under the Team's residency %d %s", path, status, code)
			}
		}
		world.cutAt(ctx, 1, 3, dana)

		// Step 4: she narrows it for herself. Taking that back leaves her Team's where it was.
		if err := dana.app.Models().SetSettings(`{"residency":"custodian"}`); err != nil {
			world.t.Fatal(err)
		}
		dana.requireResidency(`"custodian"`, floor)
		dana.cli.confirm(world.t, ctx, "set the models key?", "models", "set", "--residency=anywhere")
		dana.requireResidency("", floor)
		agent.requireRefused(ctx, "File it now?", sidecar.InferErrorModelRefused, team)

		// Her own residency alone, once sam takes the Team's away: the seller's word that its machines stand in Germany
		// meets neither a list with Germany in it nor any custodian.
		world.saveCompute(ctx, dana, sam, `{"anonymous_eu":true}`)
		dana.requireResidency("", "")
		agent.requireServed(ctx, "And now?", "Filed too.", region)
		for _, residency := range []string{`{"allow":["DE"]}`, `{"deny":["US"]}`, `"custodian"`} {
			if err := dana.app.Models().SetSettings(`{"residency":` + residency + `}`); err != nil {
				world.t.Fatal(err)
			}
			dana.requireResidency(residency, "")
			agent.requireRefused(ctx, "File one more.", sidecar.InferErrorTeeUnverified, own)
		}
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorTeeUnverified, own)
		dana.requireInferRefused(ctx, directFixtureModel, sidecar.InferErrorModelRefused, "the rule for where models may run needs a TEE, and this model has none")
		world.cutAt(ctx, 2, 3, dana)

		// no agent takes it back for her; she does, at her own terminal
		checkUserTeeAgentWrites(ctx, world, dana, "--residency=anywhere")
		dana.requireResidency(`"custodian"`, "")
		dana.cli.confirm(world.t, ctx, "set the models key?", "models", "set", "--residency=anywhere")
		dana.requireResidency("", "")
		agent.requireServed(ctx, "Close the file.", "Closed.", region)

		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-4 prompt": "Juniper canary", "TEE-4 answer": "Maple canary"})
	})
}

// An agent's program running ur models set with change on a terminal of its own, and its MCP session writing the settings
// file, are both refused.
func checkUserTeeAgentWrites(ctx context.Context, world *userTeeWorld, dana *userTeePerson, change string) {
	t := world.t
	t.Helper()
	agent := dana.newAgent("helper", userTeeModel, sidecar.HarnessHedgeOff)
	runs, err := dana.running.Runs()
	if err != nil {
		t.Fatal(err)
	}
	command := dana.cli.command(ctx, "/bin/sh", "-c", `read start; "$0" models set "$1"; echo "ur ended with $?"`, dana.cli.executable, change)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	defer func() {
		if command.ProcessState == nil {
			command.Process.Kill()
			command.Wait()
		}
	}()
	shell, err := sidecar.SystemProcessTable().Process(command.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := runs.SetProcess(ctx, agent.runId, shell.Identity); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(terminal, "start\n"); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	buffer, answered := make([]byte, 4096), false
	for {
		count, err := terminal.Read(buffer)
		output.Write(buffer[:count])
		if !answered && bytes.Contains(output.Bytes(), []byte("set the models key?")) {
			answered = true
			if _, err := io.WriteString(terminal, "y\n"); err != nil {
				t.Fatal(err)
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
				t.Fatal(err)
			}
			break
		}
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), sidecar.ErrDaemonMethodPersonOnly.Error()) || strings.Contains(output.String(), "ur ended with 0") {
		t.Fatalf("an agent's ur models set was not refused:\n%s", output.String())
	}

	session, closeSession := userProg2Mcp(ctx, t, dana.device, shell.Identity, agent.agent.Name(), agent.runId)
	defer closeSession()
	answer, err := session.CallTool(ctx, &mcpclient.CallToolParams{Name: "evs_write", Arguments: map[string]any{
		"repo": dana.vaultId.String(), "path": sidecar.MemberHarnessConfigPath, "base_version": 0,
		"content": `{"version":1,"models":{}}`,
	}})
	refusal, _ := json.Marshal(answer)
	if err != nil {
		refusal = []byte(err.Error())
	} else if !answer.IsError {
		t.Fatalf("an MCP session wrote the member's settings: %s", refusal)
	}
	if !bytes.Contains(refusal, []byte("MCP never")) {
		t.Fatalf("the MCP session's write was refused with %s", refusal)
	}
}

// TEE-4, steps 1 and 2, step 3's German custodian and the revoked signer.
func TestE2eUserTee4CustodyEvidence(t *testing.T) {
	t.Skip("not run: no device accepts custody evidence for a seller's machine yet, only for a person's own cloud enclave (TEE-12). AttestVerifier's custody verifier is nil in every build (DESIGN-COMPUTE §19 holds " +
		"attest-m15-02, ctest-m15-01 and infer-m15-02 for CO-145, CA-181 and QD-1697), so every holder reads anonymous, and the broker refuses every " +
		"placement under a residency (computeservice/broker_residency.go)")
}

// See INTEGRATION.md, TEE-5.
func TestE2eUserTee5(t *testing.T) { runUserTee5(t, false) }

// The same on streamed answers, as a release's seller gives them (userTeeWorldArgs.Streams).
func TestE2eUserTee5Stream(t *testing.T) { runUserTee5(t, true) }

func runUserTee5(t *testing.T, streams bool) {
	t.Helper()
	const subject = "Directions to the workshop"
	const private, light = "the network keeps private runs from a machine whose holder isn't named", "your network turned Privacy light off"
	const protected = "anonymous_eu has no verified exception for this network"
	runUserTeeCase(t, 5, &userTeeWorldArgs{Instances: userTeeMachines(4), FirstTokenP95: 2 * time.Second, Mail: true, Streams: streams, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		// each refusal names its rule
		closing.Screens().Says(userTeeLaptop, userTeeView, subject, string(sidecar.InferErrorTeeUnverified), private, string(sidecar.InferErrorModelRefused), light, protected,
			"One message, with directions.")
	}}, func(ctx context.Context, world *userTeeWorld) {
		dana := world.addPerson(ctx, "user-tee-5-dana")
		plantUserTee("mail subject", subject)
		dana.receiveMail(ctx, subject, "Cedar canary: the west entrance opens at nine.")

		// Her network said no to anonymous_private before there were privacy tiers, and nobody has set those since. A run that
		// has read nothing of hers goes at once.
		world.saveCompute(ctx, dana, dana.device, `{"anonymous_eu":true,"anonymous_private":false}`)
		plans := dana.newAgent("plans", userTeeModel, sidecar.HarnessHedgeOff)
		plans.requireServed(ctx, "Say when you are ready.", "Ready.", userTeeRegion)
		world.cutAt(ctx, 0, 3, dana)

		// Step 1: the agent asks for her inbox, and what it read never leaves her laptop.
		inbox := dana.newAgent("inbox", userTeeModel, sidecar.HarnessHedgeOff)
		calls, requests := world.sentCounts()
		world.scriptTool(sidecar.HarnessToolMailList, struct{}{})
		requireUserTeeReadInbox(world.t, inbox.awaitRefusal(ctx, inbox.send("What is in my inbox?"), sidecar.InferErrorTeeUnverified, private), subject)
		if nextCalls, nextRequests := world.sentCounts(); nextCalls != calls+1 || nextRequests != requests+1 {
			world.t.Fatalf("after the inbox was read %d sealed requests were sent", nextRequests-requests-1)
		}
		if marks, err := inbox.agent.Run().Marks(); err != nil || marks&sidecar.HarnessMarkPrivate == 0 {
			world.t.Fatalf("the run that read her inbox carries marks %v: %v", marks, err)
		}
		// no other seller was opened to it, so it stays refused, and nothing moves it
		inbox.requireRefused(ctx, "Sum it up then.", sidecar.InferErrorTeeUnverified, private)
		// with Privacy light off the model takes no run's call, whatever the run has read
		world.saveCompute(ctx, dana, dana.device, `{"anonymous_eu":true,"tiers":["enterprise","not_private"]}`)
		inbox.requireRefused(ctx, "Sum it up now?", sidecar.InferErrorModelRefused, light)
		plans.requireRefused(ctx, "And the next plan?", sidecar.InferErrorModelRefused, light)
		world.cutAt(ctx, 1, 3, dana)

		// Step 2: her network turns Privacy light on, whose models may read mail (CO-204), and the next such run's calls go,
		// labeled.
		world.saveCompute(ctx, dana, dana.device, `{"anonymous_eu":true,"tiers":["enterprise","light","not_private"]}`)
		next := dana.newAgent("inbox-again", userTeeModel, sidecar.HarnessHedgeOff)
		world.scriptTool(sidecar.HarnessToolMailList, struct{}{})
		turn := next.requireServed(ctx, "What is in my inbox?", "One message, with directions.", userTeeRegion)
		requireUserTeeReadInbox(world.t, turn, subject)
		if len(turn.attestations) != 2 {
			world.t.Fatalf("the allowed run's answer took %d calls, wanted 2", len(turn.attestations))
		}

		// Step 3: a network nobody proved to be billed outside the EU and the UK, as one billed in Germany is.
		berlin := world.addPersonWithoutChoice(ctx, "user-tee-5-berlin")
		plain := berlin.newAgent("plans", userTeeModel, sidecar.HarnessHedgeOff)
		plain.requireRefused(ctx, "Say when you are ready.", sidecar.InferErrorTeeUnverified, protected)
		world.cutAt(ctx, 2, 3, dana, berlin)
		world.saveCompute(ctx, berlin, berlin.device, `{"anonymous_eu":true}`)
		plain.requireServed(ctx, "And now?", "Ready.", userTeeRegion)

		world.requireScriptSpent(0)
		dana.requireTeepRefusalsRecorded(ctx, inbox.runId)
		berlin.requireTeepRefusalsRecorded(ctx, plain.runId)
		for _, call := range world.requireServedRecorded(ctx, dana, berlin) {
			requireUserTeeAnonymousHolder(world.t, "the record", call.body.GetAttestation(), userTeeRegion)
		}
		world.requireLedger(ctx, directFixtureFunding, dana, berlin)
		world.requirePrivate(map[string]string{"TEE-5 mail": "Cedar canary"})
	})
}

// The turn's mail_list gave the agent the message named subject.
func requireUserTeeReadInbox(t testing.TB, turn *userTeeTurn, subject string) {
	t.Helper()
	for _, event := range turn.events {
		if event.Type != sidecar.HarnessEventToolExecutionEnd {
			continue
		}
		name, failed := "", true
		event.Decode("toolName", &name)
		event.Decode("isError", &failed)
		if name == sidecar.HarnessToolMailList && !failed && bytes.Contains(event.Field("result"), []byte(subject)) {
			return
		}
	}
	t.Fatalf("the agent did not read the message %q", subject)
}

// TEE-5, step 1's move to a seller whose custodian is named, with Any verified seller on.
func TestE2eUserTee5AnyVerifiedSeller(t *testing.T) {
	t.Skip("not run: no run leaves the seller its model names. The choice is built (sidecar/infer_tee_seller_run.go), and it compares only prices that " +
		"the device read at the seller: no reader is approved (inferTeeSellerPriceReaders, QD-2130), and no seller's custodian is named while the custody verifier is held (DESIGN-COMPUTE §19: attest-m15-02, infer-m15-02)")
}
