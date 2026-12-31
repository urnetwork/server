//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-11: a model call leaves by the route the person chose, and their record says which. Dana chooses This device on
// her phone and her laptop, each with a VPN of its own, then her running enclave. The companies report the address each
// call came from. The routers and the exits are the fixture's; the stream to the enclave and its relay are the
// product's, and the enclave's exit keeps every byte that relay passes on.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userDec11Den = "dana-den"
	// The enclave relay's stream target, as a device's product names it.
	userDec11RelayTarget = "ur/enclave/model"
	// A name the enclave could reach, which no signed policy lists.
	userDec11Unlisted = "collect.example"
	userDec11HookCall = "dec11-hook-call"
	userDec11OldPlan  = "dec11-older-plan-call"
	userDec11OldPaid  = "dec11-older-paid-call"
	userDec11OldTier  = "interactive"
	// What a teammate asks of an enclave that is not hers.
	userDec11ErinQuestion = "May I use this enclave?"
)

// The ways out ur models settings lists on a device: this device by the address its route has now, and the enclave only
// where it is the person's own.
func requireUserDec11Offered(t testing.TB, ctx context.Context, closing *caseClose, name string, terminal *userGatewayCli, enclave bool) {
	t.Helper()
	const device = "egress choice device: the company sees this device's address, through your VPN while it is on\n"
	const den = "egress choice enclave:" + userDec11Den + ": the company sees your enclave's address\n"
	shown := strings.ReplaceAll(terminal.planRun(t, ctx, "models", "settings"), "\r\n", "\n")
	if !strings.Contains(shown, device) || strings.Contains(shown, den) != enclave || !enclave && strings.Contains(shown, userDec11Den) {
		t.Errorf("%s's ways out at the terminal, want this device and, for its own person alone (%t), %s:\n%s", name, enclave, userDec11Den, shown)
	}
	closing.Screens().Showed(name, "ur models settings", shown)
	closing.Screens().Says(name, "ur models settings", strings.TrimSpace(device))
}

// The phone's picker offers the same ways, each with the address its company would see and none refused.
func requireUserDec11Picker(t testing.TB, closing *caseClose, name string, app *sdk.Sidecar) {
	t.Helper()
	offered := struct {
		Choices []sidecar.ModelEgressChoice `json:"choices"`
	}{}
	if err := json.Unmarshal([]byte(app.ModelEgresses()), &offered); err != nil {
		t.Fatalf("the phone's choices: %v, %s", err, app.ModelEgresses())
	}
	want := []sidecar.ModelEgressChoice{
		{Egress: sidecar.ModelEgressDevice, AddressKind: sidecar.ModelEgressAddressDevice},
		{Egress: sidecar.ModelEgressAuto, AddressKind: sidecar.ModelEgressAddressNetworkExit},
		{Egress: "enclave:" + userDec11Den, AddressKind: sidecar.ModelEgressAddressEnclave},
	}
	if !slices.Equal(offered.Choices, want) {
		t.Errorf("the phone's picker offers %+v, want %+v", offered.Choices, want)
	}
	closing.Screens().Showed(name, "the picker", app.ModelEgresses())
	closing.Screens().Says(name, "the picker", string(sidecar.ModelEgressDevice), userDec11Den)
}

// What passed one way through a relay is TLS records and nothing else. The last may end short, where its connection did.
func requireUserDec11Records(t testing.TB, name string, data []byte) {
	t.Helper()
	const header, largest = 5, 16*1024 + 256
	if len(data) == 0 {
		t.Errorf("%s passed nothing", name)
	}
	for rest := data; header <= len(rest); {
		size := int(binary.BigEndian.Uint16(rest[3:header]))
		if rest[0] < 20 || 23 < rest[0] || rest[1] != 3 || largest < size {
			t.Errorf("%s passed something other than TLS %d bytes in", name, len(data)-len(rest))
			return
		}
		rest = rest[min(len(rest), header+size):]
	}
}

// The enclave carried one stream for each of the four calls just made, all of it encrypted between the device and the
// company: the relay learns the company's name and nothing of what was asked, answered or signed in with.
func requireUserDec11Streams(t testing.TB, plans *userPlanWorld, streams []*userPlanCarried, planned []userPlanStream) {
	t.Helper()
	hosts := map[string]int{}
	for _, stream := range streams {
		hosts[stream.host]++
	}
	if hosts[plans.provider.Host()] != 2 {
		t.Errorf("two paid calls took %d streams to the provider: %v", hosts[plans.provider.Host()], hosts)
	}
	if len(planned) != 2 {
		t.Errorf("the company took %d plan calls from the enclave, want 2", len(planned))
	}
	for _, call := range planned {
		if call.requests != 1 || !slices.ContainsFunc(streams, func(stream *userPlanCarried) bool { return stream.local == call.peer }) {
			t.Errorf("a plan call shared its stream among %d requests, or took none of the enclave's own", call.requests)
		}
	}
	forbidden := [][]byte{[]byte("Which way did this go"), []byte("Forty"), []byte(directFixtureAnswer), []byte(directFixtureModelPart)}
	forbidden = append(forbidden, plans.tokens()...)
	for _, stream := range streams {
		sent, received := stream.bytes()
		requireUserDec11Records(t, "the stream to "+stream.host, sent)
		requireUserDec11Records(t, "the stream from "+stream.host, received)
		if !bytes.Contains(sent, []byte(stream.host)) {
			t.Errorf("the relay's own view of a stream does not name %s, so this reads something else", stream.host)
		}
		for i, content := range forbidden {
			if bytes.Contains(sent, content) || bytes.Contains(received, content) {
				t.Errorf("the relay saw content %d of a call to %s", i, stream.host)
			}
		}
	}
}

// A plan call as its company saw it arrive, with how many requests came over the same connection.
type userPlanStream struct {
	peer     netip.AddrPort
	requests int
}

// The plan calls after skip that came from exit.
func userDec11Planned(t testing.TB, plans *userPlanWorld, skip int, exit *userPlanExit) []userPlanStream {
	t.Helper()
	planned := []userPlanStream{}
	for _, call := range userPlanCalls(t, plans.companies.chat)[skip:] {
		if call.Peer.Addr() != exit.source {
			continue
		}
		stream := userPlanStream{peer: call.Peer}
		for _, request := range plans.companies.chat.Requests() {
			if request.ConnectionId == call.ConnectionId {
				stream.requests++
			}
		}
		planned = append(planned, stream)
	}
	return planned
}

// Opens one stream to the enclave's relay for host, as a device's product does.
func openUserDec11Relay(ctx context.Context, streams *sidecar.Subprotocol, den *userPlanDevice, host string) (*sidecar.SubprotocolStream, error) {
	metadata, err := proto.Marshal(&protocol.EnclaveModelOpen{Host: host})
	if err != nil {
		return nil, err
	}
	return streams.OpenStream(ctx, den.Sidecar().Identity().ClientId, &sidecar.StreamOpenRequest{Target: userDec11RelayTarget, Metadata: metadata})
}

// How many connections the enclave has made to host. Dana's own devices ask her company for its models by it at times of
// their own, so a refusal is checked against the one host it is about.
func userDec11Connections(den *userPlanDevice, host string) int {
	count := 0
	for _, stream := range den.leaf.device.kept() {
		if stream.host == host {
			count++
		}
	}
	return count
}

// How many model calls the company and the provider have taken in all.
func userDec11Taken(t testing.TB, plans *userPlanWorld) int {
	t.Helper()
	return len(userPlanCalls(t, plans.companies.chat)) + len(plans.provider.Calls()) + len(plans.provider.Refusals())
}

// The relay itself turns a stream away, and connects to nothing for it.
func requireUserDec11Refused(t testing.TB, ctx context.Context, who string, streams *sidecar.Subprotocol, den *userPlanDevice, host string) {
	t.Helper()
	before := userDec11Connections(den, host)
	stream, err := openUserDec11Relay(ctx, streams, den, host)
	if stream != nil {
		stream.Close()
	}
	var reject *sidecar.StreamRejectError
	if !errors.As(err, &reject) || reject.Local {
		t.Errorf("%s asked the enclave for %s: %v, want the enclave's refusal", who, host, err)
	}
	if now := userDec11Connections(den, host); now != before {
		t.Errorf("the enclave made %d connections for %s, which it may not serve", now-before, who)
	}
}

// Dana's recorded call with this request id, as the reader's own copy of her record holds it.
func awaitUserDec11Call(t testing.TB, ctx context.Context, reader *userPlanDevice, vault sidecar.Id, requestId string) *protocol.ModelCallBody {
	t.Helper()
	var found *protocol.ModelCallBody
	userRecoveryWait(ctx, t, requestId+" in Dana's record on "+reader.Name, func() (bool, error) {
		calls := reader.modelCalls(t, ctx, vault)
		index := slices.IndexFunc(calls, func(call *protocol.ModelCallBody) bool { return call.RequestId == requestId })
		if 0 <= index {
			found = calls[index]
		}
		return 0 <= index, errors.New("no such call yet. " + reader.recorded(vault))
	})
	return found
}

// Dana's laptop also ran a build from before a call's exit was recorded. Its entries keep their own selection: they
// count in what her plan did, and name no exit rather than a guess.
func requireUserDec11Transition(t testing.TB, ctx context.Context, terminal *userGatewayCli, laptop, phone *userPlanDevice, vault sidecar.Id) {
	t.Helper()
	record, err := laptop.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	calls := laptop.modelCalls(t, ctx, vault)
	planned := func(call *protocol.ModelCallBody) bool { return call.Route == sidecar.RecordModelCallRoutePlan }
	index := slices.IndexFunc(calls, planned)
	if index < 0 {
		t.Fatal("Dana's record holds no plan call to stand beside an older one")
	}
	for _, older := range []*protocol.ModelCallBody{
		{Model: calls[index].Model, Provider: sidecar.PlanIdChatGpt, RequestId: userDec11OldPlan, Route: sidecar.RecordModelCallRoutePlan,
			InputTokens: 70, OutputTokens: 7},
		{Model: directFixtureModel, Provider: userModel9Paid, RequestId: userDec11OldPaid, Route: sidecar.RecordModelCallRouteDirect,
			InputTokens: 50, OutputTokens: 5, CatalogVersion: 1, Tier: userDec11OldTier},
	} {
		if _, err := record.Writer().Append(&sidecar.RecordDraft{Kind: sidecar.RecordKindModelCall, Source: sidecar.RecordSourceObserved,
			NoSession: true, Body: older}); err != nil {
			t.Fatalf("an older build's entry %s: %v", older.RequestId, err)
		}
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	if call := awaitUserDec11Call(t, ctx, phone, vault, userDec11OldPlan); call.Exit != "" || call.Route != sidecar.RecordModelCallRoutePlan {
		t.Errorf("an older plan call reads exit %q by route %q, want an unknown exit by the plan", call.Exit, call.Route)
	}
	if call := awaitUserDec11Call(t, ctx, phone, vault, userDec11OldPaid); call.Exit != "" || call.Tier != userDec11OldTier {
		t.Errorf("an older paid call reads exit %q and tier %q, want an unknown exit and its own tier", call.Exit, call.Tier)
	}

	want := sidecar.PlanUsageCount{}
	for _, call := range laptop.modelCalls(t, ctx, vault) {
		if planned(call) {
			want.Calls++
			want.Tokens += call.InputTokens + call.OutputTokens
		}
	}
	view := &sidecar.ComputeSpendView{}
	raw := terminal.planRun(t, ctx, "compute", "spend", "--json")
	if err := json.Unmarshal([]byte(raw), view); err != nil {
		t.Fatalf("ur compute spend: %v\n%s", err, raw)
	}
	if len(view.Plans) != 1 || view.Plans[0].Plan != sidecar.PlanIdChatGpt || view.Plans[0].AllTime != want || view.Plans[0].Recent != want {
		t.Errorf("her plan's usage with an older entry in it, want one row of %+v:\n%s", want, raw)
	}
}

// Dana's own Codex reports a call through ur's installed hook. ur did not route it, so its record names no exit.
func requireUserDec11Hook(t testing.TB, ctx context.Context, executable string, laptop, phone *userPlanDevice, vault sidecar.Id) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("a harness works in a git project: %v", err)
	}
	const sessionId = "dana-route-codex"
	harness := newUserRecordHarnessOn(ctx, t, executable, newUserRestoreWorktree(ctx, t, git, map[string]string{"notes.txt": "a synthetic note\n"}), git,
		laptop.Sidecar(), laptop.T3Device.Settings)
	codex := userBotHarnessScenario{harness: "codex", model: "codex-recorded-model", provider: "openai"}
	codex.install(ctx, t, harness)
	harness.writeTranscript(t, sessionId, "I will read the notes.")
	codex.hook(ctx, t, harness, sessionId, "SessionStart", map[string]any{"source": "startup", "model": codex.model})
	codex.hook(ctx, t, harness, sessionId, "UserPromptSubmit", map[string]any{"prompt": "Read the notes."})
	codex.reportModel(ctx, t, harness, sessionId, userDec11HookCall)
	codex.hook(ctx, t, harness, sessionId, "SessionEnd", map[string]any{"reason": "exit"})
	record, err := laptop.Sidecar().Record()
	if err == nil {
		err = flushCaseRecord(ctx, record)
	}
	if err != nil {
		t.Fatal(err)
	}
	if call := awaitUserDec11Call(t, ctx, phone, vault, userDec11HookCall); call.Exit != "" || call.Route != "" || call.Provider != codex.provider {
		t.Errorf("Codex's own call reads exit %q by route %q of %s, want neither", call.Exit, call.Route, call.Provider)
	}
}

// Dana's calls leave by This device through whichever VPN that device has on, and by her enclave as one encrypted stream
// each. A colleague's device and a company outside the policy get nothing from the enclave, and her record names each
// call's choice.
func TestE2eUserDec11(t *testing.T) {
	closing := newCaseClose(t, "DEC-11", nil)
	closing.leaveOut("the case reads each call, who took it and its way out in Dana's sealed record, from her other device (requireRecorded, awaitUserDec11Call)", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "DEC-11", 2, "default")
	executable, local := buildUserGatewayUr(t), newUserModel9Local(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		// every device could reach this name, the enclave too: only the relay's own list keeps it out
		plans.hosts[userDec11Unlisted] = plans.hosts["api."+sidecar.PlanIdGrok+".plan.example"]
		plans.widenModel9(t, ctx)
		team := plans.newTeam(t, ctx, "route-team")
		dana := plans.enroll(t, ctx, team, "dana-route", 2, local)
		laptop, phone := dana.devices[0], dana.devices[1]
		erin := plans.enroll(t, ctx, team, "erin-route", 1, nil).devices[0]
		den := plans.addEnclave(t, ctx, team, dana, userDec11Den)
		den.leaf.device.keepCarried()
		if _, err := team.SaveAclPolicy(ctx, team.Owner.Devices()[0], plans.exitPolicy(t, sidecar.AclComputeModelEgressAny, laptop, phone)); err != nil {
			t.Fatalf("the Owner's saved policy: %v", err)
		}
		plans.paidLot(ctx, sidecar.Id(team.NetworkId), directFixtureFunding)
		terminal, app := laptop.terminal(t, ctx, executable), phone.app(t, ctx)
		models := sdk.NewSidecarModelsForTest(t, phone.Sidecar())
		awaitUserModel9Listed(t, ctx, laptop, phone, erin)
		connectUserPlanChatGpt(t, ctx, plans, terminal, plans.companies.name, "connect")
		plans.signInEach(t, ctx, sidecar.PlanIdChatGpt, laptop, phone)
		acknowledgeUserModel9(t, ctx, terminal)
		chat := &userModel9Calls{plans: plans, terminal: terminal, laptop: laptop, phone: phone, app: app, recorded: map[string]int{},
			plan: newUserPlanChat(t, ctx, app, phone, "phone-plan-chat", userPlanChatGptModel),
			paid: newUserPlanChat(t, ctx, app, phone, "phone-paid-chat", directFixtureModel)}

		// Step 1: This device, chosen on each of them. The pickers say whose address that is, and each device's calls leave
		// by its own route as its own VPN goes on and off, whatever the other's does.
		requireUserDec11Offered(t, ctx, closing, laptop.Name, terminal, true)
		requireUserDec11Picker(t, closing, phone.Name, app)
		device := userModel9Route{choice: sidecar.ModelEgressDevice, exits: func(device *userPlanDevice) []*userPlanExit {
			return []*userPlanExit{device.leaf.direct()}
		}}
		setUserModel9OnPhone(t, models, userModel9Default, device.choice)
		setUserModel9AtTerminal(t, ctx, terminal, sidecar.PlanIdChatGpt, "unset", device.choice)
		awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: device.choice, sidecar.PlanIdChatGpt: device.choice}, laptop, phone)
		laptopVpn, phoneVpn := plans.newExit("dana-laptop-vpn", "nl"), plans.newExit("dana-phone-vpn", "se")
		for _, round := range []struct {
			when          string
			laptop, phone *userPlanExit
		}{
			{when: "with both VPNs off"},
			{when: "with the laptop's VPN on", laptop: laptopVpn},
			{when: "with both VPNs on", laptop: laptopVpn, phone: phoneVpn},
			{when: "with the phone's VPN on alone", phone: phoneVpn},
		} {
			laptop.leaf.setVpn(round.laptop)
			phone.leaf.setVpn(round.phone)
			chat.ask(t, ctx, round.when, device, device)
		}
		qualification.at(t, ctx, plans, 0, laptop)

		// Step 2: her running enclave. The phone's VPN stays on, and no call leaves by it.
		enclave := userModel9Route{choice: "enclave:" + userDec11Den, exits: func(*userPlanDevice) []*userPlanExit { return []*userPlanExit{den.leaf.device} }}
		setUserModel9OnPhone(t, models, userModel9Default, enclave.choice)
		setUserModel9AtTerminal(t, ctx, terminal, sidecar.PlanIdChatGpt, string(device.choice), enclave.choice)
		awaitUserModel9(t, ctx, map[string]sidecar.ModelEgress{userModel9Default: enclave.choice, sidecar.PlanIdChatGpt: enclave.choice}, laptop, phone)
		streams, planned := len(den.leaf.device.kept()), len(userPlanCalls(t, plans.companies.chat))
		chat.ask(t, ctx, "by her enclave", enclave, enclave)
		requireUserDec11Streams(t, plans, den.leaf.device.kept()[streams:], userDec11Planned(t, plans, planned, den.leaf.device))
		for _, line := range plans.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, userPlanLogSource(den.Name)) {
			if bytes.Contains(line, []byte("Which way did this go")) || bytes.Contains(line, []byte(directFixtureAnswer)) {
				t.Errorf("the enclave's daemon logged a call's content: %s", line)
			}
		}

		// Erin is on the same team, and her device is no device of Dana's: the enclave is not hers to choose or to reach.
		erinTerminal := erin.terminal(t, ctx, executable)
		requireUserDec11Offered(t, ctx, closing, erin.Name, erinTerminal, false)
		acknowledgeUserModel9(t, ctx, erinTerminal)
		setUserModel9AtTerminal(t, ctx, erinTerminal, userModel9Default, "unset", enclave.choice)
		listed := plans.provider.Host()
		taken, connected := userDec11Taken(t, plans), userDec11Connections(den, listed)
		output, err := runUserCliWithoutTty(erinTerminal.command(ctx, erinTerminal.executable, "infer", "--model="+directFixtureModel, userDec11ErinQuestion))
		if err == nil || !strings.Contains(string(output), string(enclave.choice)) {
			t.Errorf("Erin's call by Dana's enclave: %v, want a refusal that names it\n%s", err, output)
		}
		if calls, connections := userDec11Taken(t, plans)-taken, userDec11Connections(den, listed)-connected; calls != 0 || connections != 0 {
			t.Errorf("Erin's refused call reached a company %d times, and the enclave connected %d times for it", calls, connections)
		}
		danaStreams, erinStreams := registerNet6RpcOn(t, ctx, laptop.Sidecar(), nil), registerNet6RpcOn(t, ctx, erin.Sidecar(), nil)
		requireUserDec11Refused(t, ctx, "Erin's device", erinStreams, den, listed)
		requireUserDec11Refused(t, ctx, "Dana's laptop", danaStreams, den, userDec11Unlisted)
		requireUserDec11Refused(t, ctx, "Dana's laptop", danaStreams, den, listed+"."+userDec11Unlisted)
		// the same request, from her own device for a listed company, is served
		if stream, err := openUserDec11Relay(ctx, danaStreams, den, listed); err != nil {
			t.Errorf("Dana's laptop asked the enclave for %s: %v", listed, err)
		} else {
			stream.Close()
		}
		qualification.at(t, ctx, plans, 1, phone)

		// Step 3: her record names each call's own choice, and none where ur chose no way out.
		if output := terminal.planRun(t, ctx, "infer", "--model="+userPolicyLocal, "Stay here."); strings.TrimSpace(output) != userModel9Local {
			t.Fatalf("the local model: %s", output)
		}
		chat.requireRecorded(t, ctx, dana.vault)
		requireUserDec11Transition(t, ctx, terminal, laptop, phone, dana.vault)
		requireUserDec11Hook(t, ctx, executable, laptop, phone, dana.vault)

		plans.checkUnnamed(t)
		plans.checkTokens(t, userPlanRecord(t, ctx, laptop, dana.vault))
		// each device asked her plan and the paid provider once a round: the VPNs' four and the enclave's
		const rounds, devices = 5, 2
		closing.plantSaid([]string{"Forty-two.", directFixtureAnswer}, "Which way did this go from my phone?", "Which way did this go from my laptop?", userDec11ErinQuestion)
		closing.expectPlans(t, plans, map[string]int{sidecar.PlanIdChatGpt: rounds * devices}, sidecar.PlanIdChatGpt, sidecar.PlanIdChatGpt)
		if booked := world.bookNetworks(ctx, sidecar.Id(team.NetworkId)); booked != rounds*devices {
			t.Errorf("%d of her paid calls were booked, want %d", booked, rounds*devices)
		}
		ledger := closing.computeLedger(team.T3Network)
		ledger.Moves("credits "+team.Name, team.Name, directFixtureFunding)
		ledger.Moves("inference "+team.Name, team.Name, -rounds*devices*directFixtureCharge)
		closing.finish(ctx, t)
		qualification.complete()
	}, closing.join)
}
