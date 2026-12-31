//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world of CACHE-17 to CACHE-19: Dana's agent on a TEE model. The broker, its ledger and catalog, the enrolled
// device's TEE path with its evidence checks, pins and nonces ahead, the Harness, the daemon, the app and `ur` are the
// real ones. Stand-ins are the seller, whose instances attest themselves and keep each prefix they computed
// (computetest.FakeTeeService over FakePrefixCache), the vendors their evidence stands on, and the deployment's
// billing authority, which reads the seller's own usage records. One clock drives the seller, the policy, the device's
// path and the broker.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	cacheTeeFunding = 5_000_000_000
	// What a person leaves between an answer and the next message. Each call reads its evidence through a tunnel, and a
	// device opens at most 20 a minute (§5.7).
	cacheTeeMessageGap = 10 * time.Second
	// The seller's step and minimum, which its catalog row states.
	cacheTeeStep    = 128
	cacheTeeMinimum = 1024
	// The network's prices, the seller's at the 1.20 markup, in nano-USD a token.
	cacheTeeInputNanoUsd  = 480
	cacheTeeCachedNanoUsd = 48
	cacheTeeOutputNanoUsd = 1920
)

// What one case asks of the world.
type cacheTeeArgs struct {
	// The agent, as the app and the terminal both name it.
	agent string
	// How long the seller keeps a prefix nobody read.
	lifetime time.Duration
	// The signed policy's row for the model, as the case needs it.
	policyModel func(row *sidecar.ComputePolicyModel)
	// The tools the agent's spec names; none takes the profile's.
	tools []string
	// Stands in front of the device's TEE path; nil for none.
	path func(next sidecar.InferRemotePath) sidecar.InferRemotePath
}

// The world, Dana's device and the agent both her surfaces hold.
type cacheTeeWorld struct {
	*teeComputeWorld
	args        *cacheTeeArgs
	wire        *cacheTeeWire
	device      *sidecart3.T3Device
	phone       *sidecart3.T3Device
	vaultId     sidecar.Id
	record      *sidecar.SidecarRecord
	harness     *sidecar.Harness
	agent       sidecar.HarnessAgent
	cli         *userGatewayCli
	view        *sdk.SidecarHarness
	screen      *cacheTeeScreen
	ahead       chan struct{}
	canaryCount atomic.Int64
	// Writes each call's answer from the request its instance opened; set before the first prompt.
	answer func(request *cacheTeeRequest, turn *computetest.FakeTeeTurn)
	// the prompts sent so far
	promptCount int
}

// How many answers wait at the seller, more than calls one agent has open at once.
const cacheTeeTurnCount = 4

// One sealed call as it left the device: the admissions it and every call before it had begun by then.
type cacheTeeSend struct {
	prepares int
	evidence int
}

// Everything the device sends the broker, in order. Its bodies are what a URnetwork server sees of a call.
type cacheTeeWire struct {
	next    http.RoundTripper
	service *computetest.FakeTeeService
	capture *sidecartest.PrivacyCapture

	stateLock sync.Mutex
	prepares  int
	sends     []*cacheTeeSend
}

// Puts each request's address and body before the capture, which looks for Dana's words in them, and sends it on.
func (self *cacheTeeWire) RoundTrip(request *http.Request) (*http.Response, error) {
	forwarded := request.Clone(request.Context())
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
		forwarded.Body = io.NopCloser(bytes.NewReader(body))
		self.capture.Add(sidecartest.PrivacyClassHandler, "compute request "+request.URL.Path, body)
	}
	self.capture.Add(sidecartest.PrivacyClassHandler, "compute request line", []byte(request.URL.String()))
	evidence := len(self.service.EvidenceReads())
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		switch {
		case strings.HasSuffix(request.URL.Path, "/v1/infer/prepare"):
			self.prepares++
		case strings.HasSuffix(request.URL.Path, "/v1/infer"):
			self.sends = append(self.sends, &cacheTeeSend{prepares: self.prepares, evidence: evidence})
		}
	}()
	return self.next.RoundTrip(forwarded)
}

// The admissions begun so far, by their prepares and their evidence reads, and the sealed calls sent.
func (self *cacheTeeWire) counts() (now cacheTeeSend, sends []*cacheTeeSend) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return cacheTeeSend{prepares: self.prepares, evidence: len(self.service.EvidenceReads())}, slices.Clone(self.sends)
}

// What the app's listener was shown.
type cacheTeeScreen struct {
	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
	settled   chan struct{}
}

// See sdk.SidecarHarnessListener.
func (self *cacheTeeScreen) OnEvent(line string) {
	event := &sidecar.HarnessEvent{}
	if json.Unmarshal([]byte(line), event) != nil {
		return
	}
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(cache21DeskLaptop, cache21DeskView, line)
	}
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.events = append(self.events, event)
	}()
	if event.Type == sidecar.HarnessEventAgentSettled {
		self.settled <- struct{}{}
	}
}

// Every event of kind so far, in order.
func (self *cacheTeeScreen) of(kind sidecar.HarnessEventType) []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	events := []*sidecar.HarnessEvent{}
	for _, event := range self.events {
		if event.Type == kind {
			events = append(events, event)
		}
	}
	return events
}

// Holds the newest turn to have ended in its answer, message being the one it answers.
func (self *cacheTeeScreen) checkAnswered(t testing.TB, message int) {
	t.Helper()
	settled := self.of(sidecar.HarnessEventAgentSettled)
	var stop, reason string
	last := settled[len(settled)-1]
	last.Decode("errorMessage", &reason)
	if !last.Decode("stopReason", &stop) || stop != sidecar.HarnessStopEnded {
		t.Fatalf("message %d got no answer: %s, %s", message, stop, reason)
	}
}

// The TEE world args ask for: four instances which each keep the prefixes they computed, and the network's prices at the
// markup over the seller's.
func (self *cacheTeeArgs) settings() *teeComputeWorldSettings {
	settings := defaultTeeComputeWorldSettings()
	settings.Instances = []*computetest.FakeTeeInstanceArgs{{}, {}, {}, {}}
	settings.ContextWindow, settings.MaxOutput = 131072, 8192
	settings.InputMicroUsdPerMillion, settings.CachedInputMicroUsdPerMillion, settings.OutputMicroUsdPerMillion = 400_000, 40_000, 1_600_000
	settings.AccountMicroUsd, settings.FundingNanoUsd = 1_000_000_000, cacheTeeFunding
	settings.Cache = computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheChatCompletions)
	settings.Cache.Scope, settings.Cache.Lifetime = computetest.FakePrefixCacheScopeInstance, self.lifetime
	settings.Cache.MinimumTokenCount, settings.Cache.StepTokenCount = cacheTeeMinimum, cacheTeeStep
	settings.PolicyModel = self.policyModel
	settings.CatalogModel = func(row *protocol.InferCatalogModel) {
		row.Tools = true
		row.InputNanoUsdPerMillion, row.CachedInputNanoUsdPerMillion = cacheTeeInputNanoUsd*1_000_000, cacheTeeCachedNanoUsd*1_000_000
		row.OutputNanoUsdPerMillion = cacheTeeOutputNanoUsd * 1_000_000
		row.Cache = &protocol.InferCatalogCache{Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC,
			MinPrefixTokens: cacheTeeMinimum, StepTokens: cacheTeeStep, HonorsSalt: true, ReportsCached: true, BillsCached: true,
			Affinity: protocol.InferCatalogCacheAffinity_INFER_CATALOG_CACHE_AFFINITY_CLIENT_PINNING}
	}
	return settings
}

// Runs one case in a TEE world of its own, with Dana enrolled and funded and her agent open in the app and the
// terminal.
func runCacheTeeCase(t *testing.T, executable string, args *cacheTeeArgs, run func(context.Context, *cacheTeeWorld)) {
	t.Helper()
	runTeeComputeCase(t, args.settings(), func(ctx context.Context, world *teeComputeWorld) {
		self := &cacheTeeWorld{teeComputeWorld: world, args: args,
			screen: &cacheTeeScreen{settled: make(chan struct{}, 64)}, ahead: make(chan struct{}, 256)}
		self.enroll(ctx)
		self.openDesk(ctx, executable)
		for range cacheTeeTurnCount {
			if err := self.script(); err != nil {
				self.t.Fatal(err)
			}
		}
		run(ctx, self)
	})
}

// Enrolls Dana's laptop and phone, funds the network and puts the laptop's calls on the TEE path, whose every request
// to the broker is kept.
func (self *cacheTeeWorld) enroll(ctx context.Context) {
	t := self.t
	t.Helper()
	install := self.extension.caller
	self.extension.caller = func(args *sidecar.EnrolledDirectInferTestArgs) {
		install(args)
		if self.wire != nil {
			// the phone, which only reads what the laptop's run recorded
			return
		}
		broker := *args.BrokerHttp
		self.wire = &cacheTeeWire{next: broker.Transport, service: self.chutes, capture: self.serviceLog}
		broker.Transport = self.wire
		args.BrokerHttp = &broker
		args.Clock, args.Tee.Front = self.clock, self.args.path
		args.Tee.Ahead = func(fetch func()) {
			go func() {
				fetch()
				self.ahead <- struct{}{}
			}()
		}
	}
	callers := self.addTeeCallers(ctx, self.args.agent, 2)
	self.record, _ = self.bindRecords(callers)
	self.device, self.phone, self.vaultId = callers[0].device, callers[1].device, callers[0].vaultId
	if err := self.record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	if err := callers[0].InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
}

// Starts the agent, then the daemon `ur` and the app reach it through.
func (self *cacheTeeWorld) openDesk(ctx context.Context, executable string) {
	t, running := self.t, self.device.Sidecar()
	t.Helper()
	var err error
	if self.harness, err = running.Harness(); err != nil {
		t.Fatal(err)
	}
	self.harness.SetHost(userBotFileWorkspace(t.TempDir()))
	desk := newCacheDesk(t, ctx, executable, running, sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx})...)
	self.cli = desk.cli
	if self.view, err = desk.app.NewHarness("{}"); err != nil {
		t.Fatal(err)
	}
	self.openAgent(ctx, self.args.agent)
	listener := self.view.AddListener(self.screen)
	t.Cleanup(listener.Close)
}

// Starts an agent of name and shows it in the app, which then holds it beside any earlier one.
func (self *cacheTeeWorld) openAgent(ctx context.Context, name string) {
	t := self.t
	t.Helper()
	// A run Dana attends asks a second instance when a first token is slower than this device's own times, which a busy
	// test machine decides; PAR-9 holds that, and these cases count one call a message.
	agent, err := self.harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: name, Model: teeWorldModel, Tools: self.args.tools, Hedge: sidecar.HarnessHedgeOff})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q}`, name)); err != nil || id != agent.Id().String() {
		t.Fatalf("the app did not open the terminal's agent: %q, %v", id, err)
	}
	self.agent = agent
}

// A text of byteCount bytes on one line, told from every other by its label, with a canary no server may see.
func (self *cacheTeeWorld) text(label string, byteCount int) string {
	canary := self.T3().Net().Capture().CanaryText("cache " + label)
	self.canaryCount.Add(1)
	self.serviceLog.Forbid("cache "+label, []byte(canary))
	text := &strings.Builder{}
	fmt.Fprintf(text, "%s %s.", label, canary)
	for line := 1; text.Len() < byteCount; line++ {
		fmt.Fprintf(text, " %s, line %d: the synthetic ledger holds %d entries.", label, line, line*7)
	}
	return text.String()[:byteCount]
}

// Keeps an answer waiting at the seller for each call, written by self.answer from the request the instance opened.
func (self *cacheTeeWorld) script() error {
	turn := &computetest.FakeTeeTurn{Usage: &computetest.FakeInferenceUsage{}}
	turn.OnOpen = func(body []byte) {
		if err := self.script(); err != nil {
			self.t.Errorf("script the seller's next answer: %v", err)
		}
		request, err := readCacheTeeRequest(body)
		if err != nil {
			self.t.Errorf("the instance opened a request that does not read: %v", err)
			return
		}
		self.answer(request, turn)
	}
	return self.chutes.Script(turn)
}

// Waits for the turn on the app's screen, then for the agent to be ready for the next.
func (self *cacheTeeWorld) awaitSettled(ctx context.Context) {
	self.t.Helper()
	select {
	case <-self.screen.settled:
	case <-ctx.Done():
		self.FailProgress(self.t, fmt.Sprintf("wait for the app to show the answer to message %d", self.promptCount), ctx.Err(), nil)
	}
	self.screen.checkAnswered(self.t, self.promptCount)
	if err := self.agent.WaitForIdle(ctx); err != nil {
		self.t.Fatal(err)
	}
}

// Dana's next message, sent from the app.
func (self *cacheTeeWorld) prompt(ctx context.Context, text string) {
	self.t.Helper()
	self.promptCount++
	if err := self.view.Prompt(self.agent.Id().String(), text); err != nil {
		self.t.Fatalf("send from the app: %v", err)
	}
	self.awaitSettled(ctx)
}

// Dana's next message, sent from `ur harness`'s line view, which shows a cache miss: what the terminal printed.
func (self *cacheTeeWorld) terminalPrompt(ctx context.Context, text string) string {
	self.t.Helper()
	self.promptCount++
	command := self.cli.command(ctx, self.cli.executable, "harness", "--plain", "--agent="+self.agent.Name())
	command.Stdin = strings.NewReader(text + "\n")
	output, err := runUserCliWithoutTty(command)
	if err != nil {
		self.t.Fatalf("ur harness: %v\n%s", err, output)
	}
	caseCloseRunning.Load().Screens().Showed(cache21DeskLaptop, cacheRunTerminal, string(output))
	self.awaitSettled(ctx)
	return string(output)
}

// Waits for the admission fetched ahead of the run's next call.
func (self *cacheTeeWorld) awaitAhead(ctx context.Context) {
	self.t.Helper()
	select {
	case <-self.ahead:
	case <-ctx.Done():
		self.FailProgress(self.t, "wait for the next call's nonces", ctx.Err(), nil)
	}
}

// Restarts the broker between two calls and waits until it knows Dana's laptop again.
func (self *cacheTeeWorld) restartBroker(ctx context.Context) {
	self.t.Helper()
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		self.t.Fatal(err)
	}
	self.awaitBroker(ctx)
	self.awaitCaller(ctx, self.device)
}

// One request as the instance opened it, its bytes kept as sent.
type cacheTeeRequest struct {
	// the body without the response key the envelope adds to it
	body     []byte
	array    []byte
	messages []json.RawMessage
	system   json.RawMessage
	tools    json.RawMessage
}

// Reads a request that an instance opened. The response key, which is new in every call, is left out of the body.
func readCacheTeeRequest(opened []byte) (*cacheTeeRequest, error) {
	end := bytes.LastIndex(opened, []byte(`,"e2e_response_pk":`))
	if end < 0 {
		return nil, errors.New("the request carries no response key")
	}
	request := &cacheTeeRequest{body: append(slices.Clone(opened[:end]), '}')}
	members := &struct {
		Messages json.RawMessage `json:"messages"`
		Tools    json.RawMessage `json:"tools"`
	}{}
	if err := json.Unmarshal(request.body, members); err != nil {
		return nil, err
	}
	request.array, request.tools = members.Messages, members.Tools
	if err := json.Unmarshal(members.Messages, &request.messages); err != nil {
		return nil, err
	}
	if len(request.messages) < 2 || !bytes.Contains(request.messages[0], []byte(`"role":"system"`)) {
		return nil, fmt.Errorf("a request of %d messages opens without its system text", len(request.messages))
	}
	request.system = request.messages[0]
	return request, nil
}

// The text of the message at index, counted from the end where negative.
func (self *cacheTeeRequest) text(index int) string {
	if index < 0 {
		index += len(self.messages)
	}
	message := &struct {
		Content json.RawMessage `json:"content"`
	}{}
	text := ""
	if json.Unmarshal(self.messages[index], message) != nil {
		return ""
	}
	if json.Unmarshal(message.Content, &text) == nil {
		return text
	}
	parts := []struct {
		Text string `json:"text"`
	}{}
	json.Unmarshal(message.Content, &parts)
	for _, part := range parts {
		text += part.Text
	}
	return text
}

// This request with message appended to its messages, every other byte as it is.
func (self *cacheTeeRequest) with(message json.RawMessage) []byte {
	at := bytes.Index(self.body, self.array) + len(self.array) - 1
	extended := append(slices.Clone(self.body[:at]), ',')
	extended = append(extended, message...)
	return append(extended, self.body[at:]...)
}

// The tokens the seller serves from its cache for a prompt that shares byteCount bytes with one it holds.
func cacheTeeServed(byteCount int) int64 {
	served := int64(byteCount) / 4 / cacheTeeStep * cacheTeeStep
	if served < cacheTeeMinimum {
		return 0
	}
	return served
}

// The network's price of usage.
func cacheTeeAmount(usage *computetest.FakeInferenceUsage) int64 {
	return int64(usage.InputTokens-usage.CachedInputTokens)*cacheTeeInputNanoUsd + int64(usage.CachedInputTokens)*cacheTeeCachedNanoUsd +
		int64(usage.OutputTokens)*cacheTeeOutputNanoUsd
}

// Books the run and holds the ledger to the seller: one charge for each call it served, at the call's own usage, the
// balance down by their sum and nothing left held. Answers the charges as the app reads them.
func (self *cacheTeeWorld) checkLedger(ctx context.Context) []*sidecar.ComputeChargeViewRow {
	t := self.t
	t.Helper()
	want := []int64{}
	spent := int64(0)
	for _, call := range self.chutes.Calls() {
		if call.Err != nil {
			t.Fatalf("the seller failed a call: %v", call.Err)
		}
		amount := cacheTeeAmount(call.Usage)
		want = append(want, amount)
		spent += amount
	}
	self.book(ctx, self.device.Sidecar().Identity().NetworkId, len(want))
	client := self.client(self.device)
	rows := []*sidecar.ComputeChargeViewRow{}
	got := []int64{}
	charged := map[sidecar.Id]bool{}
	for cursor := ""; ; {
		page, err := client.Charges(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Charges {
			if charged[row.Charge.ChargeId] || row.Charge.Kind != sidecar.ComputeChargeKindInference || row.Charge.OverrunNanoUsd != 0 {
				t.Fatalf("an unexpected charge: %+v", row.Charge)
			}
			charged[row.Charge.ChargeId] = true
			got = append(got, row.Charge.AmountNanoUsd)
			rows = append(rows, row)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("the network paid %v for %v", got, want)
	}
	balance, err := client.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != cacheTeeFunding-spent || balance.HeldNanoUsd != 0 {
		t.Fatalf("the balance after %d spent: %+v, %v", spent, balance, err)
	}
	return rows
}

// No text of the run was in what the laptop sent the broker or in the broker's log, and no call left the TEE. The case's
// close looks through every server's traffic, the stores, the logs and the metrics for the same canaries.
func (self *cacheTeeWorld) checkPrivacy() {
	t := self.t
	t.Helper()
	if requests := self.chutes.PlainRequests(); len(requests) != 0 {
		t.Fatalf("%d requests reached the seller outside its TEE", len(requests))
	}
	for _, finding := range self.serviceLog.Scan() {
		t.Errorf("%s appeared in %s of %s as %s", finding.Needle, finding.Class, finding.Source, finding.Form)
	}
	requests, lines := self.serviceLog.ItemCount(sidecartest.PrivacyClassHandler), self.serviceLog.ItemCount(sidecartest.PrivacyClassLog)
	if self.canaryCount.Load() == 0 || requests == 0 || lines == 0 {
		t.Fatalf("the scan read %d requests and %d log lines for %d canaries", requests, lines, self.canaryCount.Load())
	}
}
