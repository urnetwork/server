//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Every notice of the signed policy, as each surface Dana has shows it.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	safeNoticePrompt = `type "I understand" to acknowledge it, or anything else for Not now: `
	// what the policy's later versions change: words alone, then a fact
	safeNoticeWords = "In plain words. "
	safeNoticeFact  = "A copy of what you send is also kept for one day."
	// the session of a connected harness, which no person sits at
	safeNoticeHarness = "claude"
	// the first engine of the policy's line, which an agent's search asks (DESIGN-COMPUTE 21.5, owner decision 1498)
	safeNoticeSearch = "search:brave"
)

// One surface Dana reads a notice on through the sdk's accessors.
type safeNoticeSurface struct {
	name string
	app  *sdk.Sidecar
}

// Dana's laptop, phone and browser with a terminal and a connected harness's session on the laptop, every one of them
// reading the notices of one signed policy.
type safeNoticeDesk struct {
	world    *directComputeWorld
	clock    *directFixtureClock
	laptop   *sidecart3.T3Device
	infer    *sidecar.EnrolledDirectInferTest
	keeps    *directFixtureEvents
	policies []*computetest.FakePolicyDevice
	desktop  *safeNoticeSurface
	phone    *safeNoticeSurface
	browser  *safeNoticeSurface
	cli      *userGatewayCli
	session  *userEnc3McpRelay
	services json.RawMessage
	search   json.RawMessage
	// the notices as the newest policy that verified carries them, and that policy
	notices []*sidecar.ComputePolicyDisclosure
	signed  *computetest.FakeSignedPolicy
	// the calls to the model without a TEE that should have reached its provider
	calls int
}

// Every notice of the authored policy text, web search's among them.
func readSafeNotices(t *testing.T) []*sidecar.ComputePolicyDisclosure {
	t.Helper()
	notices := readSafetyDisclosures(t)
	var asking int
	for _, notice := range notices {
		if safeNoticeAsks(notice.Id) {
			asking++
		}
	}
	for _, id := range []string{safeNoticeSearch, "search:parallel", directFixtureDisclosure, "harness:claude", "enclave:cathedral", "connect:google",
		sidecar.ServiceCustomDisclosure, sidecar.ListenersDisclosureId, "approvals:auto", "support:urnetwork", "plan:chatgpt"} {
		if !slices.ContainsFunc(notices, func(notice *sidecar.ComputePolicyDisclosure) bool { return notice.Id == id }) {
			t.Fatalf("the authored policy text is missing %s", id)
		}
	}
	if len(notices) <= asking {
		t.Fatal("the authored policy text has no notice that asks nothing")
	}
	return notices
}

// Whether a notice waits for the person: a model on the device or in a TEE asks nothing (§2.8).
func safeNoticeAsks(id string) bool {
	return id != "inference:local" && id != "inference:chutes"
}

// Whether a changed fact's notice carries unattended work on for a day. The rest stop it at once.
func safeNoticeHasGrace(id string) bool {
	family, _, _ := strings.Cut(id, ":")
	return slices.Contains([]string{"inference", "search", "connect", "listeners", "support"}, family)
}

// Enrolls Dana's three devices, and opens each surface on them.
func openSafeNoticeDesk(ctx context.Context, t testing.TB, world *directComputeWorld, executable string, services json.RawMessage) *safeNoticeDesk {
	t.Helper()
	network, _ := addSafetyDisclosureDevices(ctx, t, world, "dana-first-use", 3)
	desk := &safeNoticeDesk{world: world, clock: &directFixtureClock{}, laptop: network.Owner(), keeps: &directFixtureEvents{}, services: services}
	world.ledger.allowNetwork(network.NetworkId)
	world.paidLot(ctx, network.NetworkId, directFixtureFunding)
	world.awaitCaller(ctx, desk.laptop)

	names := []string{"the desktop app", "the phone", "the browser"}
	surfaces := make([]*safeNoticeSurface, len(names))
	for i, name := range names {
		core := network.Clients[i].Sidecar()
		var keeps *directFixtureEvents
		if i == 0 {
			keeps = desk.keeps
		}
		policy, infer := installUserModelRunnerPolicy(t, ctx, world, core, world.apiClient(), keeps, desk.clock)
		desk.policies = append(desk.policies, policy)
		if i == 0 {
			desk.infer = infer
		}
		app := net6SdkApp(t, ctx, core, sidecar.DaemonComputeDisclosureMethods(nil))
		app.SetDisclosureLocale("en-US")
		surfaces[i] = &safeNoticeSurface{name: name, app: app}
	}
	desk.desktop, desk.phone, desk.browser = surfaces[0], surfaces[1], surfaces[2]
	desk.cli = newUserGatewayCli(t, ctx, executable, desk.laptop.Sidecar(), desk.infer.Router)
	desk.cli.env = append(desk.cli.env, "LC_ALL=en_US.UTF-8")

	seed := sha256.Sum256([]byte("the search payer of Dana's first use"))
	key, err := hpke.MLKEM768X25519().DeriveKeyPair(seed[:])
	if err != nil {
		t.Fatal(err)
	}
	if desk.search, err = sidecar.WebSearchPolicyLineJson(&sidecar.WebSearchPolicyLine{
		Engines: []*sidecar.WebSearchPolicyEngine{
			{Engine: sidecar.WebSearchEngineBrave, Host: "brave-first-use.example", CeilingAmount: 10_000, Payees: []sidecar.WebSearchAddress{{3}}},
			{Engine: sidecar.WebSearchEngineParallel, Host: "search-first-use.example", CeilingAmount: 10_000},
		},
		Network: "eip155:84532", ChainId: 84532, Asset: sidecar.WebSearchAddress{1},
		Payer: sidecar.WebSearchAddress{2}, AssetName: "Fixture USDC", AssetVersion: "2", SignerKey: key.PublicKey(),
	}); err != nil {
		t.Fatal(err)
	}
	session, _, _, closeSession := userEnc3Mcp(ctx, t, desk.laptop, safeNoticeHarness)
	t.Cleanup(closeSession)
	desk.session = session
	return desk
}

// The three places where a notice is shown.
func (self *safeNoticeDesk) surfaces() []*safeNoticeSurface {
	return []*safeNoticeSurface{self.desktop, self.phone, self.browser}
}

// A policy holding notices, signed by signer.
func (self *safeNoticeDesk) sign(t testing.TB, version uint64, notices []*sidecar.ComputePolicyDisclosure, signer computetest.FakePolicySigner) *computetest.FakeSignedPolicy {
	t.Helper()
	policy := self.world.fakePolicy.NewPolicy(version)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{self.world.provider.PolicyDirect()}
	policy.Disclosures, policy.Services, policy.Search = notices, self.services, self.search
	signed, err := self.world.fakePolicy.Sign(policy, signer)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// The newest policy's notices, each changed by edit.
func (self *safeNoticeDesk) edited(t testing.TB, edit func(notice *sidecar.ComputePolicyDisclosure)) []*sidecar.ComputePolicyDisclosure {
	t.Helper()
	data, err := json.Marshal(self.notices)
	if err != nil {
		t.Fatal(err)
	}
	var notices []*sidecar.ComputePolicyDisclosure
	if err := json.Unmarshal(data, &notices); err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		edit(notice)
	}
	return notices
}

// Publishes the notices in a policy each device verifies.
func (self *safeNoticeDesk) publish(ctx context.Context, t testing.TB, version uint64, notices []*sidecar.ComputePolicyDisclosure) {
	t.Helper()
	signed := self.sign(t, version, notices, computetest.FakePolicySignerPolicy)
	publishSafetyRoutePolicy(ctx, t, self.world, signed, self.policies...)
	self.notices, self.signed = notices, signed
	self.checkHeld(t)
}

// Every device holds the newest policy that verified, byte for byte.
func (self *safeNoticeDesk) checkHeld(t testing.TB) {
	t.Helper()
	for i, policy := range self.policies {
		held := policy.Store.Newest()
		if held == nil || held.Version != self.signed.Version || !bytes.Equal(held.Document(), self.signed.Document) ||
			!bytes.Equal(held.Signature(), self.signed.Signature) {
			t.Fatalf("%s does not hold the verified policy %d", self.surfaces()[i].name, self.signed.Version)
		}
	}
}

// The notice of id, nil without one.
func (self *safeNoticeDesk) notice(t testing.TB, id string) *sidecar.ComputePolicyDisclosure {
	t.Helper()
	for _, notice := range self.notices {
		if notice.Id == id {
			return notice
		}
	}
	t.Fatalf("the policy carries no notice %s", id)
	return nil
}

// Checks a surface's whole list against the verified policy, byte for byte. acknowledged is the version of Dana's own
// each notice should show.
func (self *safeNoticeDesk) checkList(t testing.TB, surface string, data []byte, acknowledged func(notice *sidecar.ComputePolicyDisclosure) uint32) {
	t.Helper()
	var list sidecar.ComputeDisclosureList
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatalf("%s: %v", surface, err)
	}
	if list.PolicyVersion != self.signed.Version || list.Unavailable != "" || len(list.Disclosures) != len(self.notices) {
		t.Fatalf("%s shows %d notices of policy %d (%s), want %d of %d", surface, len(list.Disclosures), list.PolicyVersion, list.Unavailable,
			len(self.notices), self.signed.Version)
	}
	for i, notice := range self.notices {
		view, text := list.Disclosures[i], notice.English()
		if view.Id != notice.Id || view.Version != notice.Version || view.Revision != notice.Revision || view.GraceDays != notice.GraceDays ||
			view.SinceMs != notice.SinceMs || view.Locale != text.Locale || view.Summary != text.Summary ||
			!slices.Equal(view.Exposed, text.Exposed) || !slices.Equal(view.Private, text.Private) {
			t.Errorf("%s shows other words than the policy's for %s: %+v", surface, notice.Id, view)
		}
		if asks := safeNoticeAsks(notice.Id); view.Asks != asks || view.Scope != sidecar.ComputeDisclosureScopePerson ||
			view.Acknowledged != acknowledged(notice) || !asks && !view.Covered {
			t.Errorf("%s shows %s asking %t with version %d acknowledged and covered %t, want asking %t with version %d", surface, notice.Id,
				view.Asks, view.Acknowledged, view.Covered, asks, acknowledged(notice))
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

// Every surface shows the same words of the same versions.
func (self *safeNoticeDesk) checkEverywhere(ctx context.Context, t testing.TB, acknowledged func(notice *sidecar.ComputePolicyDisclosure) uint32) {
	t.Helper()
	for _, surface := range self.surfaces() {
		data, err := surface.app.Disclosures()
		if err != nil {
			t.Fatalf("%s's notices: %v", surface.name, err)
		}
		self.checkList(t, surface.name, []byte(data), acknowledged)
	}
	command := self.cli.command(ctx, self.cli.executable, "disclosures", "--json")
	var stderr bytes.Buffer
	command.Stderr = &stderr
	data, err := command.Output()
	if err != nil {
		t.Fatalf("ur disclosures: %v\n%s", err, stderr.String())
	}
	self.checkList(t, "the terminal", data, acknowledged)
}

// The version of Dana's own acknowledgment each surface shows for id, once all of them show version.
func (self *safeNoticeDesk) awaitAcknowledged(ctx context.Context, t testing.TB, id string, version uint32) {
	t.Helper()
	for _, surface := range self.surfaces() {
		awaitUserHelp(t, ctx, fmt.Sprintf("%s shows version %d of %s acknowledged", surface.name, version, id), func() bool {
			view := safetyRouteView(t, surface.app, id)
			return view.Acknowledged == version && view.Covered == (version != 0)
		})
	}
}

// Nothing recorded an acknowledgment of id at its current version.
func (self *safeNoticeDesk) checkUnacknowledged(t testing.TB, id string, after string) {
	t.Helper()
	notice := self.notice(t, id)
	for _, surface := range self.surfaces() {
		if view := safetyRouteView(t, surface.app, id); view.Acknowledged == notice.Version || view.Covered {
			t.Fatalf("after %s, %s shows %s acknowledged at version %d", after, surface.name, id, view.Acknowledged)
		}
	}
}

// A tool call of the connected harness's session, which no person is attached to.
func (self *safeNoticeDesk) call(ctx context.Context, name string, args map[string]any) (*mcpclient.CallToolResult, error) {
	return self.session.CallTool(ctx, &mcpclient.CallToolParams{Name: name, Arguments: args})
}

// A tool's structured answer, read into data.
func decodeSafeNoticeAnswer(t testing.TB, result *mcpclient.CallToolResult, data any) {
	t.Helper()
	wire, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	reply := &struct {
		Data any `json:"data"`
	}{Data: data}
	if err := json.Unmarshal(wire, reply); err != nil || result.IsError {
		t.Fatalf("the tool's answer %s: %v", wire, err)
	}
}

// What an agent is told whose run can't be recorded yet (sidecar/mcp's errMcpStorageWaits).
const safeNoticeStorageWaits = "the storage that keeps this device's work is not ready yet"

// The session hands a whole task to a model without a TEE and waits for its answer.
func (self *safeNoticeDesk) handTask(ctx context.Context, t testing.TB) error {
	t.Helper()
	harness, err := self.laptop.Sidecar().Harness()
	if err != nil {
		t.Fatal(err)
	}
	// why a run ended in an error, which its asker is not told
	reasons := make(chan string, 8)
	defer harness.Subscribe(func(event *sidecar.HarnessEvent) {
		reason := ""
		if event.Type == sidecar.HarnessEventAgentSettled && event.Decode("errorMessage", &reason) {
			select {
			case reasons <- reason:
			default:
			}
		}
	})()
	var result *mcpclient.CallToolResult
	run := func() (err error) {
		result, err = self.call(ctx, "harness_run", map[string]any{"harness": "ur", "model": directFixtureModel, "task": directFixturePrompt})
		return err
	}
	// her storage may still be set up when the first task comes, and the answer says to send the same call again
	waits := func(err error) bool { return err != nil && strings.Contains(err.Error(), safeNoticeStorageWaits) }
	if err = run(); waits(err) {
		userRecoveryWait(ctx, t, "a task to start once her storage is set up", func() (bool, error) {
			err = run()
			return !waits(err), err
		})
	}
	if err != nil {
		return err
	}
	var started struct {
		Run     string `json:"run"`
		Outcome string `json:"outcome"`
	}
	decodeSafeNoticeAnswer(t, result, &started)
	if started.Run == "" || started.Outcome != "started" {
		t.Fatalf("the harness's task did not start: %+v", started)
	}
	for {
		result, err := self.call(ctx, "harness_run_wait", map[string]any{"run": started.Run})
		if err != nil {
			t.Fatalf("wait for the harness's task: %v", err)
		}
		var waited sidecar.HarnessSubagentProgress
		decodeSafeNoticeAnswer(t, result, &waited)
		switch waited.State {
		case sidecar.HarnessSubagentDone:
			if !strings.Contains(waited.Result, directFixtureAnswer) {
				reasonCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				select {
				case reason := <-reasons:
					t.Fatalf("the harness's task answered %q (%s): %s", waited.Result, waited.StopReason, reason)
				case <-reasonCtx.Done():
					t.Fatalf("the harness's task answered %q (%s) with no reason", waited.Result, waited.StopReason)
				}
			}
			return nil
		case sidecar.HarnessSubagentStopped:
			t.Fatalf("the harness's task stopped: %s", waited.StopReason)
		}
		if ctx.Err() != nil {
			t.Fatalf("the harness's task did not end: %v", ctx.Err())
		}
	}
}

// What a caller with no person attached meets at its use of what id covers, through the entry the product gives it, or
// else the one check every other entry makes. Nil where nothing stands in the way.
func (self *safeNoticeDesk) use(ctx context.Context, t testing.TB, id string) error {
	t.Helper()
	core := self.laptop.Sidecar()
	family, slug, _ := strings.Cut(id, ":")
	switch {
	case id == directFixtureDisclosure:
		return self.handTask(ctx, t)
	case family == "search":
		queries := []string{"kiln firing schedule"}
		var err error
		if id == safeNoticeSearch {
			_, err = self.call(ctx, "web_search", map[string]any{"queries": queries})
		} else {
			// the engine that isn't first is asked for by its name, as ur web-search --engine does
			tool, toolErr := core.WebSearchTool()
			if toolErr != nil {
				t.Fatal(toolErr)
			}
			_, err = tool.SearchSurface(ctx, &sidecar.WebSearchSurfaceArgs{Surface: sidecar.WebSearchSurfaceTerminal, Engine: slug, Queries: queries})
		}
		if err == nil {
			t.Fatalf("a search on %s answered with no search provider in this world", slug)
		}
		if !strings.Contains(err.Error(), sidecar.ComputeDisclosureCodeRequired) {
			// past its notice the search looks for the provider this world does not have
			return nil
		}
		return err
	case family == "plan":
		check, err := core.PlanDisclosureCheck()
		if err != nil {
			t.Fatal(err)
		}
		return check.RequireConnect(ctx, slug, "en-US")
	case family == "connect":
		connector, err := core.Connector()
		if err != nil {
			t.Fatal(err)
		}
		definition := &sidecar.ServiceDefinition{Disclosure: id}
		if id != sidecar.ServiceCustomDisclosure {
			source, err := core.ServiceDefinitions()
			if err != nil {
				t.Fatal(err)
			}
			current, err := source.ServiceDefinitions()
			if err != nil {
				t.Fatal(err)
			}
			if definition = current.Get(slug); definition == nil || definition.Disclosure != id {
				t.Fatalf("the policy's definition of %s does not name its notice", slug)
			}
		}
		return connector.Disclosures().BeforeCall(ctx, definition, "en-US")
	}
	check, err := core.ComputeDisclosureCheck()
	if err != nil {
		t.Fatal(err)
	}
	return check.Require(ctx, id, "en-US")
}

// A use no person watches is refused with the notice's id, its line and what to do, and nothing left the device.
func (self *safeNoticeDesk) refuse(ctx context.Context, t testing.TB, id string) {
	t.Helper()
	notice := self.notice(t, id)
	err := self.use(ctx, t, id)
	if err == nil {
		t.Fatalf("a use of what %s version %d covers went ahead unacknowledged", id, notice.Version)
	}
	for _, words := range []string{sidecar.ComputeDisclosureCodeRequired, id, notice.English().Summary, "ur disclosures ack " + id} {
		if !strings.Contains(err.Error(), words) {
			t.Fatalf("the refusal for %s does not say %q: %v", id, words, err)
		}
	}
	requireUserDirectCalls(t, self.world, self.calls)
}

// A use no person watches goes ahead.
func (self *safeNoticeDesk) allow(ctx context.Context, t testing.TB, id string) {
	t.Helper()
	if id == directFixtureDisclosure {
		self.world.provider.Script(directFixtureTurn())
		self.calls++
	}
	if err := self.use(ctx, t, id); err != nil {
		t.Fatalf("a use of what %s covers was refused: %v", id, err)
	}
	requireUserDirectCalls(t, self.world, self.calls)
}

// The whole text at the terminal and Dana's answer to it. beforeAnswer runs while the terminal waits for her.
func (self *safeNoticeDesk) answerTerminal(ctx context.Context, t testing.TB, id string, answer string, beforeAnswer func()) error {
	t.Helper()
	command := self.cli.command(ctx, self.cli.executable, "disclosures", "ack", id)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	text := strings.TrimSpace(safetyRouteView(t, self.desktop.app, id).TerminalText())
	output, err := answerUserCliPrompt(t, command, text, safeNoticePrompt, answer, beforeAnswer)
	if err != nil {
		return fmt.Errorf("%w: %s", err, stderr.String())
	}
	if want := fmt.Sprintf("acknowledged %s version %d", id, self.notice(t, id).Version); strings.TrimSpace(string(output)) != want {
		t.Fatalf("the terminal answered %q, want %q", output, want)
	}
	return nil
}

// Dana's Not now at the terminal.
func (self *safeNoticeDesk) notNow(ctx context.Context, t testing.TB, id string, beforeAnswer func()) {
	t.Helper()
	if err := self.answerTerminal(ctx, t, id, sidecar.HarnessUiDisclosureDecline, beforeAnswer); err == nil ||
		!strings.Contains(err.Error(), "nothing was recorded") {
		t.Fatalf("Not now for %s: %v", id, err)
	}
}

// Dana's acceptance of the words a surface shows her.
func (self *safeNoticeDesk) accept(t testing.TB, surface *safeNoticeSurface, id string) {
	t.Helper()
	view := safetyRouteView(t, surface.app, id)
	if err := surface.app.AckDisclosureShown(id, int64(view.Version), int64(view.Revision), view.Locale); err != nil {
		t.Fatalf("accept %s on %s: %v", id, surface.name, err)
	}
}

// Everyone but Dana tries to acknowledge id for her: the harness's session through MCP, a command that read the words
// from a pipe, a command her agent runs at a terminal of its own, and her network's own acknowledgment.
func (self *safeNoticeDesk) tryForDana(ctx context.Context, t testing.TB, id string) {
	t.Helper()
	notice := self.notice(t, id)
	for _, args := range []map[string]any{{"disclosure": id}, {"disclosure": id, "version": fmt.Sprint(notice.Version)}} {
		if result, err := self.call(ctx, "disclosure_ack", args); err == nil && !result.IsError {
			t.Fatalf("an MCP session's disclosure_ack answered in a person's network: %+v", result)
		}
	}
	self.checkUnacknowledged(t, id, "an MCP call")

	piped := self.cli.command(ctx, self.cli.executable, "disclosures", "ack", id)
	piped.Stdin = strings.NewReader(sidecar.HarnessDisclosureAcknowledgment + "\n")
	if output, err := piped.CombinedOutput(); err == nil {
		t.Fatalf("a command with no terminal acknowledged: %s", output)
	}
	self.checkUnacknowledged(t, id, "a piped answer")

	runs, err := self.laptop.Sidecar().Runs()
	if err != nil {
		t.Fatal(err)
	}
	command := self.cli.command(ctx, self.cli.executable, "disclosures", "ack", id)
	text := strings.TrimSpace(safetyRouteView(t, self.desktop.app, id).TerminalText())
	if output, err := answerUserCliPrompt(t, command, text, safeNoticePrompt, sidecar.HarnessDisclosureAcknowledgment, func() {
		process, err := sidecar.SystemProcessTable().Process(command.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := runs.Create(ctx, &sidecar.RunFile{
			RunId: sidecar.NewId(), Harness: safeNoticeHarness, SessionIds: []string{"first-use"},
			ProcessId: process.Identity.Pid, ProcessStartMillis: process.Identity.StartMillis,
		}); err != nil {
			t.Fatal(err)
		}
	}); err == nil {
		t.Fatalf("an agent's command acknowledged: %s", output)
	}
	self.checkUnacknowledged(t, id, "an agent's command")

	safetyRouteView(t, self.desktop.app, id)
	if err := self.desktop.app.AckNetworkDisclosure(id); err != nil {
		t.Fatalf("acknowledge %s for the network's tagged devices: %v", id, err)
	}
	awaitUserHelp(t, ctx, "the desktop reads the network's acknowledgment", func() bool {
		return safetyRouteView(t, self.desktop.app, id).Network != nil
	})
	self.checkUnacknowledged(t, id, "the network's acknowledgment")
	self.refuse(ctx, t, id)
}

// A policy whose signature does not hold replaces nothing, served or offered.
func (self *safeNoticeDesk) serveUnsigned(ctx context.Context, t testing.TB, version uint64, notices []*sidecar.ComputePolicyDisclosure) {
	t.Helper()
	unpinned := self.sign(t, version, notices, computetest.FakePolicySignerOther)
	self.world.tickets.Publish(unpinned)
	for i, policy := range self.policies {
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			t.Logf("%s refused the served policy: %v", self.surfaces()[i].name, err)
		}
		if taken, err := policy.Store.Offer(unpinned.Document, self.signed.Signature); taken != nil || !errors.Is(err, sidecar.ErrComputePolicyRefused) {
			t.Fatalf("%s took a policy under another's signature: %v", self.surfaces()[i].name, err)
		}
	}
	self.checkHeld(t)
}

// A day passes for the policy and its notices.
func (self *safeNoticeDesk) nextDay() {
	self.clock.Advance(24 * time.Hour)
}
