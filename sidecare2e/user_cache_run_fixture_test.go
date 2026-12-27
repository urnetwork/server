//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What CACHE-1, CACHE-3, CACHE-4 and CACHE-5 share: a TEE model whose seller keeps repeated prefixes, on the hosted
// test network. The policy, catalog, router, Harness, salts and the seller's own device half are the shipped ones. The
// seller past that half is synthetic: it proves nothing about its hardware, answers from a script, and reads the very
// bytes the half wrote into a cache that reports what it served.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The sealed seller's instance every call of these cases lands on, which alone holds its cache.
	userCacheInstance = "cache-instance"
	// The seller's prices per million tokens in nano-USD: input at $1.00, input served from the cache at $0.10 and
	// output at $4.00.
	userCacheInputNanoUsd  = 1_000_000_000
	userCacheCachedNanoUsd = 100_000_000
	userCacheOutputNanoUsd = 4_000_000_000
	// How the Harness's request for a summary begins.
	userCacheSummaryRequest = "Summarize the conversation above for your own later use:"
	// What the Harness opens its delivery check with, the call that grades a finished task in a conversation of its own.
	userCacheCheckRequest = "Grade the result."
)

// Signs the world's policy again with edit applied, before the broker and the devices read it.
func signUserCachePolicy(t testing.TB, world *directComputeWorld, edit func(*sidecar.ComputePolicy)) {
	t.Helper()
	policy := world.fakePolicy.NewPolicy(1)
	policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
	edit(policy)
	signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	world.policy = signed
	world.tickets.Publish(signed)
}

// Publishes the policy's TEE model as one that calls tools, reads images and serves repeated prefixes in steps of 128
// tokens at a tenth of its input price, with edit applied to the whole list after.
func publishUserCacheListing(t testing.TB, ctx context.Context, world *directComputeWorld, edit func(*protocol.InferCatalogAnswer)) {
	t.Helper()
	installBotHiringTee(t, ctx, world)
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	store := computeservice.NewComputeCatalogStore(db, world.settings.Broker)
	versions, err := store.Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		t.Fatalf("read the fixture broker catalog: %v", err)
	}
	version := versions[0]
	changed := 0
	for _, model := range version.Answer.Models {
		if model.Provider != userTeeProvider {
			continue
		}
		model.ContextWindow, model.MaxOutput = 200_000, 8192
		model.Tools = true
		model.Modalities = []string{"text", "image"}
		model.InputNanoUsdPerMillion, model.CachedInputNanoUsdPerMillion = userCacheInputNanoUsd, userCacheCachedNanoUsd
		model.OutputNanoUsdPerMillion = userCacheOutputNanoUsd
		model.Cache = &protocol.InferCatalogCache{
			Mode: protocol.InferCatalogCacheMode_INFER_CATALOG_CACHE_MODE_AUTOMATIC, MinPrefixTokens: 1024, StepTokens: 128,
			ReadRenews: true, HonorsSalt: true, ReportsCached: true, BillsCached: true,
			Affinity: protocol.InferCatalogCacheAffinity_INFER_CATALOG_CACHE_AFFINITY_CLIENT_PINNING,
		}
		changed += 1
	}
	if changed == 0 {
		t.Fatal("the fixture catalog lists no TEE model")
	}
	if edit != nil {
		edit(version.Answer)
	}
	version.Version += 1
	version.PublishedTime = world.clock.Now()
	version.Answer.Version = version.Version
	version.Answer.PublishedMs = version.PublishedTime.UnixMilli()
	if err := store.Publish(ctx, version); err != nil {
		t.Fatal(err)
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
}

// The Harness's daemon methods over the one network running hosts, so the daemon can tell the person's own act from a
// harness's.
func userCacheRunHarnessMethods(running *sidecar.Sidecar) []*sidecar.DaemonMethod {
	return sidecar.HarnessDaemonMethods(func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: running.Identity().NetworkId, Sidecar: running}}
	})
}

// One request as the seller's instance read it, and what it answered with.
type userCacheCall struct {
	RunId, AgentId sidecar.Id
	Model          string
	SaltLine       string
	// The body as the half wrote it, which the envelope would seal.
	Body  []byte
	Usage *computetest.FakePrefixCacheUsage
	// The Harness asks for a summary of the run in this one, beside the run's own turns.
	Summary bool
	// The Harness's delivery check of the run's result: a reviewer's call with its own head, and no turn of the run.
	Check bool
	// why the call got no answer, nil for one that did
	Err error
}

// The seller's instance, one for every device of a case: its cache, its script and each request it read.
type userCacheSeller struct {
	cache *computetest.FakePrefixCache
	model *computetest.ScriptedModel
	// answers the Harness's summary requests, which it may send while a turn runs
	summaries *computetest.ScriptedModel
	// answers its delivery checks
	checks *computetest.ScriptedModel

	stateLock sync.Mutex
	calls     []*userCacheCall
	// how far each of the next turns' answers moves clock, in order
	clock       *directFixtureClock
	answerTimes []time.Duration
	// how many of the run's turns the instance still takes before it is at capacity for one, 0 for never
	busyAfter int
	// the request it had no room for, and whether the next one held the same bytes
	refused    *userCacheCall
	askedAgain bool
}

// A seller whose cache is on the run's clock and keeps an entry for lifetime past its last read.
func newUserCacheSeller(t testing.TB, clock sidecar.Clock, edit func(*computetest.FakePrefixCacheSettings)) *userCacheSeller {
	t.Helper()
	settings := computetest.DefaultFakePrefixCacheSettings(computetest.FakePrefixCacheChatCompletions)
	settings.Scope = computetest.FakePrefixCacheScopeInstance
	settings.ReadRenews = true
	if edit != nil {
		edit(settings)
	}
	cache, err := computetest.NewFakePrefixCache(settings, clock)
	if err != nil {
		t.Fatal(err)
	}
	seller := &userCacheSeller{cache: cache}
	for _, model := range []**computetest.ScriptedModel{&seller.model, &seller.summaries, &seller.checks} {
		// attestations are read against the device's own clock
		if *model, err = computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Clock: sidecar.RealClock{}}); err != nil {
			t.Fatal(err)
		}
	}
	return seller
}

// Adds turns to the script.
func (self *userCacheSeller) script(t testing.TB, turns ...*computetest.ScriptedTurn) {
	t.Helper()
	if err := self.model.Script(turns...); err != nil {
		t.Fatal(err)
	}
}

// Has the answers to the run's next turns take times by clock, one each, so the agent is at work meanwhile.
func (self *userCacheSeller) answersTake(clock *directFixtureClock, times ...time.Duration) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.clock, self.answerTimes = clock, times
}

// Moves the clock as far as the answer to one of the run's turns takes.
func (self *userCacheSeller) takeAnswerTime() {
	clock, times := func() (*directFixtureClock, []time.Duration) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		next := self.answerTimes[:min(1, len(self.answerTimes))]
		self.answerTimes = self.answerTimes[len(next):]
		return self.clock, next
	}()
	// the timers it passes run what waits on them, so the seller's state is free by then
	for _, took := range times {
		clock.Advance(took)
	}
}

// Has the instance at capacity once under chaos, for the one of the run's next turns that its seed picks. A person's
// agent asks again by itself, and must send what it sent before: a retry that moved a byte would pay for the prefix.
func (self *userCacheSeller) busy(run *userVariantRun, turns uint64) {
	if !run.Chaos {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.busyAfter = 1 + int(run.Seed%turns)
}

// Whether the instance has no room for read, which its cache then never sees.
func (self *userCacheSeller) refuses(read *userCacheCall) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if read.Summary || read.Check {
		return false
	}
	if self.refused != nil && !self.askedAgain {
		self.askedAgain = read.AgentId == self.refused.AgentId && read.SaltLine == self.refused.SaltLine && bytes.Equal(read.Body, self.refused.Body)
	}
	if self.busyAfter == 0 {
		return false
	}
	self.busyAfter -= 1
	if self.busyAfter != 0 {
		return false
	}
	self.refused = read
	return true
}

// Requires the turn that found the instance busy to have come again with the same bytes, and counts the fault.
func (self *userCacheSeller) requireAskedAgain(t testing.TB, run *userVariantRun) {
	t.Helper()
	if !run.Chaos {
		return
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.refused == nil || !self.askedAgain {
		t.Fatalf("%s: the instance was at capacity %t, and the turn came again with the same bytes %t", run.Case, self.refused != nil, self.askedAgain)
	}
	run.AddFaults(1)
}

// Adds the answers to the next summary requests.
func (self *userCacheSeller) summarize(t testing.TB, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if err := self.summaries.Script(userCacheText(text)); err != nil {
			t.Fatal(err)
		}
	}
}

// Adds the answer to the next delivery check: every part of the task done, with quote from its files as the evidence.
func (self *userCacheSeller) passCheck(t testing.TB, quote string) {
	t.Helper()
	rows := []map[string]any{}
	for _, category := range []string{"delivery", "shape", "faithfulness", "consistency", "usability", "finish"} {
		rows = append(rows, map[string]any{"category": category, "criterion": "The files read as Dana asked", "met": true, "evidence": quote})
	}
	verdict, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := self.checks.Script(userCacheText(string(verdict))); err != nil {
		t.Fatal(err)
	}
}

// The requests read so far, in order; agentId's alone where one is given.
func (self *userCacheSeller) called(agentIds ...sidecar.Id) []*userCacheCall {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	calls := []*userCacheCall{}
	for _, call := range self.calls {
		if len(agentIds) == 0 || call.AgentId == agentIds[0] {
			calls = append(calls, call)
		}
	}
	return calls
}

// Logs the end of each request read so far, agentId's alone, for a case whose requests are not the ones it scripted.
func (self *userCacheSeller) trace(t testing.TB, agentId sidecar.Id) {
	t.Helper()
	const shown = 300
	for i, call := range self.called(agentId) {
		blocks := userCacheBlocksOf(t, call.Body)
		last := string(blocks.Blocks[len(blocks.Blocks)-1])
		t.Logf("request %d: %d blocks, summary %t, check %t, error %v, ends %q", i+1, len(blocks.Blocks), call.Summary, call.Check, call.Err, last[max(0, len(last)-shown):])
	}
}

// The path one device reaches the seller by, with the device's own salts and the seller's registered half.
type userCachePath struct {
	seller *userCacheSeller
	core   *sidecar.Sidecar
	half   sidecar.InferProviderHalf
}

// The path from core to the seller, through the half the shipped TEE path takes for it.
func (self *userCacheSeller) path(t testing.TB, core *sidecar.Sidecar) *userCachePath {
	t.Helper()
	half, err := sidecar.InferRegisteredProviderHalfForTest(userTeeProvider, sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	return &userCachePath{seller: self, core: core, half: half}
}

// The body of request for the seller's instance, as the shipped path writes it: the run's salt line apart, first.
func (self *userCachePath) body(call *sidecar.InferCall) (string, []byte, error) {
	provider := call.Policy.Provider(call.Entry.Provider)
	if provider == nil {
		return "", nil, errors.New("the call's signed policy does not name the seller")
	}
	salts, err := self.core.InferRunSalts()
	if err != nil {
		return "", nil, err
	}
	line, salted, err := salts.SaltRequest(call.Request)
	if err != nil {
		return "", nil, err
	}
	saltedCall := *call
	saltedCall.Request = salted
	request, err := self.half.BuildRequest(&sidecar.InferProviderRequestArgs{
		Call: &saltedCall, ProviderModelId: provider.ProviderModelId(call.Entry.Model),
		EffortParameter: self.half.Efforts()[call.Effort], CacheSaltLine: line,
	})
	if err != nil {
		return "", nil, err
	}
	return line, request.Body, nil
}

// See InferRemotePath: the shipped router has admitted the call under the signed policy.
func (self *userCachePath) Infer(ctx context.Context, call *sidecar.InferCall, emit sidecar.InferEmit) error {
	provider := call.Policy.Provider(call.Entry.Provider)
	if provider == nil || len(provider.Profiles) == 0 || call.Policy.ProfileRevoked(provider.Profiles[0].Id) {
		return &sidecar.InferError{Code: sidecar.InferErrorTeeUnverified, Model: call.Name, Message: "the signed policy pins no profile for the fixture instance"}
	}
	line, body, err := self.body(call)
	if err != nil {
		return err
	}
	sidecar.InferObserveCacheBodyForTest(ctx, body)
	read := &userCacheCall{Model: call.Name, SaltLine: line, Body: body}
	if messages := call.Request.Messages; len(messages) != 0 {
		asked := messages[len(messages)-1].Text()
		read.Summary, read.Check = strings.HasPrefix(asked, userCacheSummaryRequest), strings.HasPrefix(asked, userCacheCheckRequest)
	}
	if call.Request.RunId != nil {
		read.RunId = *call.Request.RunId
	}
	if call.Request.AgentId != nil {
		read.AgentId = *call.Request.AgentId
	}
	if self.seller.refuses(read) {
		return &sidecar.InferError{Code: sidecar.InferErrorCapacity, Model: call.Name, Message: "the fixture instance is at capacity"}
	}
	usage, err := self.seller.cache.Observe(computetest.FakePrefixCacheKey{Instance: userCacheInstance}, body)
	if err != nil {
		return err
	}
	read.Usage = usage
	func() {
		self.seller.stateLock.Lock()
		defer self.seller.stateLock.Unlock()
		self.seller.calls = append(self.seller.calls, read)
	}()

	profile := provider.Profiles[0]
	providerModelId := provider.ProviderModelId(call.Entry.Model)
	evidence, key := sha256.Sum256([]byte(userTeeEvidence)), sha256.Sum256([]byte(userTeeKeyLabel))
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventAttestation, Attest: &protocol.AttestationResult{
		Provider: provider.Id, Label: string(provider.Label), Scheme: userTeeScheme, Cpu: profile.Cpu, ProfileId: profile.Id,
		ProfileReview: profile.Review, PolicyVersion: call.Policy.Version, EvidenceSha256: evidence[:], KeySha256: key[:],
		InstanceId: userCacheInstance, VerifiedMillis: self.seller.model.Clock().Now().UnixMilli(), Verifier: "fixture",
		ProviderModelId: providerModelId,
	}})
	model := self.seller.model
	switch {
	case read.Summary:
		model = self.seller.summaries
	case read.Check:
		model = self.seller.checks
	default:
		self.seller.takeAnswerTime()
	}
	answer, err := self.answer(ctx, model, call, providerModelId, usage)
	if err != nil {
		func() {
			self.seller.stateLock.Lock()
			defer self.seller.stateLock.Unlock()
			read.Err = err
		}()
		return err
	}
	end, err := self.half.ReadStream(ctx, &sidecar.InferProviderAnswer{
		StatusCode: http.StatusOK, Header: http.Header{}, Body: strings.NewReader(string(answer)), ProviderModelId: providerModelId,
	}, emit)
	if err != nil {
		return err
	}
	if end.Usage == nil || !end.Complete {
		return errors.New("the seller's half read no usage from a whole answer")
	}
	counted := *end.Usage
	counted.ChargeNanoUsd = userCacheCharge(call.Entry.Remote, &counted)
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &counted})
	return nil
}

// The scripted turn for call as the seller's own API answers it, with what the cache served in its usage.
func (self *userCachePath) answer(ctx context.Context, model *computetest.ScriptedModel, call *sidecar.InferCall, providerModelId string, usage *computetest.FakePrefixCacheUsage) ([]byte, error) {
	text, reasoning := strings.Builder{}, strings.Builder{}
	toolCalls := []map[string]any{}
	outputTokens, reasoningTokens := int64(0), int64(0)
	if err := model.Generate(ctx, call, func(event *sidecar.InferEvent) {
		switch event.Kind {
		case sidecar.InferEventText:
			text.WriteString(event.Text)
		case sidecar.InferEventReasoning:
			reasoning.WriteString(event.Text)
		case sidecar.InferEventToolCallEnd:
			toolCalls = append(toolCalls, map[string]any{"id": event.ToolCall.Id, "type": "function",
				"function": map[string]any{"name": event.ToolCall.Name, "arguments": event.ToolCall.Arguments}})
		case sidecar.InferEventUsage:
			outputTokens, reasoningTokens = int64(event.Usage.OutputTokens), int64(event.Usage.ReasoningTokens)
		}
	}); err != nil {
		return nil, err
	}
	counted, err := computetest.FakePrefixCacheUsageJson(computetest.FakePrefixCacheChatCompletions, usage, outputTokens, reasoningTokens)
	if err != nil {
		return nil, err
	}
	message, finish := map[string]any{"role": "assistant", "content": text.String()}, "stop"
	if reasoning.Len() != 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(toolCalls) != 0 {
		message["tool_calls"], finish = toolCalls, "tool_calls"
	}
	return json.Marshal(map[string]any{
		"id": "cache-fixture", "object": "chat.completion", "model": providerModelId,
		"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}},
		"usage":   json.RawMessage(counted),
	})
}

// What usage costs at the catalog's prices, rounded up to a nano-USD.
func userCacheCharge(model *sidecar.InferRemoteModel, usage *sidecar.InferUsage) uint64 {
	shortWrite, longWrite := model.Cache.WritePrices()
	total := usage.FreshInputTokens()*uint64(model.InputNanoUsdPerMillion) + usage.CachedTokens*uint64(model.CachedInputNanoUsdPerMillion) +
		(usage.CacheWriteTokens-usage.CacheWriteLongTokens)*uint64(shortWrite) + usage.CacheWriteLongTokens*uint64(longWrite) +
		usage.OutputTokens*uint64(model.OutputNanoUsdPerMillion)
	return (total + 999_999) / 1_000_000
}

// Installs core's ordinary router over the signed fixture catalog, its TEE calls going to the seller, with edit applied.
func (self *userCacheSeller) install(t testing.TB, ctx context.Context, world *directComputeWorld, caller *directComputeCaller, edit func(*sidecar.EnrolledDirectInferTestArgs)) *userCachePath {
	t.Helper()
	core := caller.device.Sidecar()
	path := self.path(t, core)
	args := &sidecar.EnrolledDirectInferTestArgs{
		Device: core, Policy: caller.policyDevice.Gate, PolicyStore: caller.policyDevice.Store, BrokerHttp: world.apiClient(),
		Egress: caller.egress, ProviderRoots: world.provider.RootCAs(), Marks: directFixtureMarks{device: core}, TeePath: path,
	}
	if edit != nil {
		edit(args)
	}
	infer, err := sidecar.NewEnrolledDirectInferForTest(args)
	if err != nil {
		t.Fatal(err)
	}
	if err := infer.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	return path
}

// A turn that answers with text.
func userCacheText(text string) *computetest.ScriptedTurn {
	return &computetest.ScriptedTurn{Text: []string{text}, Usage: &sidecar.InferUsage{InputTokens: 1, OutputTokens: uint64(len(text)/4 + 1)}}
}

// A turn that makes one tool call with arguments as JSON.
func userCacheTool(t testing.TB, id string, name string, arguments any) *computetest.ScriptedTurn {
	t.Helper()
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.ScriptedTurn{ToolCalls: []*computetest.ScriptedToolCall{{Id: id, Name: name, Arguments: string(encoded)}},
		Usage: &sidecar.InferUsage{InputTokens: 1, OutputTokens: uint64(len(encoded)/4 + 1)}}
}

// The same turn with the agent's plan ahead of its calls, which the Harness asks of a strong agent before the first
// write of each prompt (DESIGN-COMPUTE §35.6).
func userCachePlanned(t testing.TB, turn *computetest.ScriptedTurn, goal string) *computetest.ScriptedTurn {
	t.Helper()
	planned := userCacheTool(t, "plan-"+turn.ToolCalls[0].Id, "work_plan", map[string]any{
		"goal": goal, "done": "The files read as Dana asked.", "first_pass": []string{"write the files"}, "deadline": "Within the hour",
	})
	turn.ToolCalls = append(planned.ToolCalls, turn.ToolCalls...)
	turn.Usage.OutputTokens += planned.Usage.OutputTokens
	return turn
}

// A request's prefix as the seller's cache reads it, block by block and each block's bytes as sent: the system message,
// the tools, then every other message; and how many of the blocks are the head's.
type userCacheBlocks struct {
	Blocks [][]byte
	Head   int
	Tools  int
}

// The blocks of a Chat Completions body.
func userCacheBlocksOf(t testing.TB, body []byte) *userCacheBlocks {
	t.Helper()
	sent := &struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}{}
	if err := json.Unmarshal(body, sent); err != nil || len(sent.Messages) < 2 {
		t.Fatalf("the seller's request does not read back as its API's body: %v", err)
	}
	blocks := &userCacheBlocks{Blocks: [][]byte{sent.Messages[0]}, Tools: len(sent.Tools)}
	for _, tool := range sent.Tools {
		blocks.Blocks = append(blocks.Blocks, tool)
	}
	blocks.Head = len(blocks.Blocks)
	for _, message := range sent.Messages[1:] {
		blocks.Blocks = append(blocks.Blocks, message)
	}
	return blocks
}

// The head's bytes.
func (self *userCacheBlocks) head() []byte {
	head := []byte{}
	for _, block := range self.Blocks[:self.Head] {
		head = append(head, block...)
	}
	return head
}

// How many of earlier's blocks this request starts with, byte for byte.
func (self *userCacheBlocks) shared(earlier *userCacheBlocks) int {
	count := 0
	for count < len(earlier.Blocks) && count < len(self.Blocks) && string(earlier.Blocks[count]) == string(self.Blocks[count]) {
		count += 1
	}
	return count
}

// The first block holding text, -1 for none.
func (self *userCacheBlocks) index(text string) int {
	for i, block := range self.Blocks {
		if strings.Contains(string(block), text) {
			return i
		}
	}
	return -1
}

// Requires this request to start with every block of earlier, naming the first that moved.
func (self *userCacheBlocks) requireStarts(t testing.TB, name string, earlier *userCacheBlocks) {
	t.Helper()
	if shared := self.shared(earlier); shared != len(earlier.Blocks) {
		now := "(none)"
		if shared < len(self.Blocks) {
			now = string(self.Blocks[shared])
		}
		t.Fatalf("%s: block %d of %d moved:\n was %s\n now %s", name, shared, len(earlier.Blocks), userCacheClip(string(earlier.Blocks[shared])), userCacheClip(now))
	}
}

// Requires none of texts, by the name a finding gives, where URnetwork could read it: in the services' and the devices'
// logs, in a request a server got, or in what the servers' stores keep.
func userCacheRequirePrivate(t testing.TB, world *directComputeWorld, texts map[string]string) {
	t.Helper()
	capture := world.T3().Net().Capture()
	for name, text := range texts {
		world.serviceLog.Forbid(name, []byte(text))
		capture.Forbid(name, []byte(text))
	}
	stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if findings := append(world.serviceLog.Scan(), capture.Scan()...); len(findings) != 0 {
		t.Fatalf("URnetwork holds the run's content in %d places, first %+v", len(findings), findings[0])
	}
	if objects, keys, rows := stores.Counts(); objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the scan read %d objects, %d keys and %d rows, errors %v", objects, keys, rows, stores.Errors())
	}
}

// text short enough for a failure's line.
func userCacheClip(text string) string {
	const limit = 2000
	if len(text) <= limit {
		return text
	}
	return fmt.Sprintf("%s... (%d bytes)", text[:limit], len(text))
}

// Dana's network for one of these cases: her devices on the private broker and the signed fixture policy, and her vault.
type userCacheNetwork struct {
	*WorldNetwork
	world   *directComputeWorld
	vaultId sidecar.Id
	callers []*directComputeCaller
	records []*sidecar.SidecarRecord
}

// Enrolls count devices with their settings edited before each starts, binds each one's record to Dana's vault and
// points each at the signed fixture policy.
func newUserCacheNetwork(t testing.TB, ctx context.Context, world *directComputeWorld, name string, count int, configure func(int, *sidecar.SidecarSettings)) *userCacheNetwork {
	t.Helper()
	account, err := world.T3().AddNetwork(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := world.VerifyNetwork(ctx, &WorldNetwork{T3Network: account}, true, nil); err != nil {
		t.Fatal(err)
	}
	network, err := world.addNetworkDevices(ctx, account, count, func(deviceName string, settings *sidecar.SidecarSettings) {
		world.configureDirectDevice(deviceName, settings)
		if configure == nil {
			return
		}
		// the devices enroll at once, in no order, each named after its index
		index, err := strconv.Atoi(deviceName[strings.LastIndex(deviceName, "-")+1:])
		if err != nil {
			t.Errorf("the device %q names no index: %v", deviceName, err)
			return
		}
		configure(index, settings)
	})
	if err != nil {
		t.Fatal(err)
	}
	world.awaitApiProjection(ctx, network.Clients[len(network.Clients)-1])
	for _, device := range network.Clients {
		if _, err := device.EvsClient(); err != nil {
			t.Fatal(err)
		}
	}
	vaultId, err := createWorldMemberVault(ctx, network)
	if err != nil {
		t.Fatal(err)
	}
	awaitWorldRepoKeys(t, ctx, world.World, network, vaultId)
	identity := network.Owner().Sidecar().Identity()
	world.paidLot(ctx, identity.NetworkId, directFixtureFunding)
	world.ledger.allowNetwork(identity.NetworkId)
	dana := &userCacheNetwork{WorldNetwork: network, world: world, vaultId: vaultId}
	for _, device := range network.Clients {
		dana.callers = append(dana.callers, world.attachDirectCaller(ctx, device))
		dana.records = append(dana.records, bindUserMailApprovalRecord(ctx, t, device, vaultId))
	}
	return dana
}

// A device's Harness on clock, with the fewest retries the settings allow. The seller keeps every request it reads, so a
// repeated one fails a case's count.
func userCacheHarnessSettings(settings *sidecar.SidecarSettings, clock sidecar.Clock) {
	// a copy, since the devices of a world start from the same settings and each has a clock of its own
	harness := *sidecar.DefaultHarnessSettings()
	if settings.Harness != nil {
		harness = *settings.Harness
	}
	settings.Harness = &harness
	settings.Harness.RetryCount = 1
	settings.Harness.SetClockForTest(clock)
	// An open run renews its session's lease every 30 seconds of the Harness's clock, which a case moves by minutes at
	// once: the lease outlasts the case, where one move would lapse it as it does on a device left asleep.
	settings.Harness.SessionClaimDuration, settings.Harness.SessionClaimMaxDuration = 24*time.Hour, 24*time.Hour
	settings.Harness.SessionClaimRenewAfter = 12 * time.Hour
}

// The run's events from the Harness, as a person's view of the agent receives them.
type userCacheEvents struct {
	events chan *sidecar.HarnessEvent
}

// Listens to agent until the case ends.
func newUserCacheEvents(t testing.TB, agent sidecar.HarnessAgent) *userCacheEvents {
	t.Helper()
	listening := &userCacheEvents{events: make(chan *sidecar.HarnessEvent, 4096)}
	t.Cleanup(agent.Subscribe(func(event *sidecar.HarnessEvent) {
		select {
		case listening.events <- event:
		default:
			t.Errorf("the case's listener fell behind at event %s", event.Type)
		}
	}))
	return listening
}

// The events up to and including the next of kind.
func (self *userCacheEvents) until(t testing.TB, ctx context.Context, kind sidecar.HarnessEventType) []*sidecar.HarnessEvent {
	t.Helper()
	seen := []*sidecar.HarnessEvent{}
	for {
		select {
		case event := <-self.events:
			seen = append(seen, event)
			if event.Type == kind {
				return seen
			}
		case <-ctx.Done():
			last := []string{}
			for _, event := range seen[max(0, len(seen)-8):] {
				last = append(last, userCacheEventText(event))
			}
			t.Fatalf("wait for the Harness's %s: %v; it last sent %s", kind, ctx.Err(), strings.Join(last, "\n"))
		}
	}
}

// An event's JSON, short enough for a failure's line.
func userCacheEventText(event *sidecar.HarnessEvent) string {
	encoded, err := event.Json()
	if err != nil {
		return string(event.Type) + ": " + err.Error()
	}
	return userCacheClip(string(encoded))
}

// Requires the last of events to be a run that ended as asked, not on an error or a limit; else it names the run's
// messages in order, every tool call that failed and what the run last sent.
func userCacheRequireSettled(t testing.TB, name string, events []*sidecar.HarnessEvent) {
	t.Helper()
	stop := ""
	if last := events[len(events)-1]; last.Decode("stopReason", &stop) && stop == sidecar.HarnessStopEnded {
		return
	}
	lines := []string{}
	for i, event := range events {
		if event.Type == sidecar.HarnessEventMessageEnd && event.Message() != nil {
			message, names := event.Message(), []string{}
			for _, call := range message.ToolCalls() {
				names = append(names, call.Name)
			}
			lines = append(lines, fmt.Sprintf("%s %v %.160q", message.Role(), names, message.Text()))
		}
		failed := false
		if event.Type == sidecar.HarnessEventToolExecutionEnd && event.Decode("isError", &failed) && failed || len(events)-12 <= i {
			lines = append(lines, userCacheEventText(event))
		}
	}
	t.Fatalf("%s settled as %q:\n%s", name, stop, strings.Join(lines, "\n"))
}

// Waits until agent takes the next prompt: its run says it settled a moment before.
func userCacheAwaitIdle(t testing.TB, ctx context.Context, agent sidecar.HarnessAgent) {
	t.Helper()
	if err := agent.WaitForIdle(ctx); err != nil {
		t.Fatalf("%s stays at work after it settled: %v", agent.Name(), err)
	}
}

// Starts an agent from Dana's app and answers the Harness's own view of it.
func newUserCacheAgent(t testing.TB, view *sdk.SidecarHarness, harness *sidecar.Harness, specJson string) sidecar.HarnessAgent {
	t.Helper()
	idText, err := view.NewAgent(specJson)
	if err != nil {
		t.Fatalf("start the agent from the app: %v", err)
	}
	id, err := sidecar.ParseId(idText)
	if err != nil {
		t.Fatal(err)
	}
	agent, ok := harness.Agent(id)
	if !ok {
		t.Fatal("the app's agent is not the Harness's")
	}
	return agent
}

// Sends Dana's prompt from the app and waits until the agent has answered it, with the events in between.
func userCachePrompt(t testing.TB, ctx context.Context, view *sdk.SidecarHarness, agent sidecar.HarnessAgent, events *userCacheEvents, text string) []*sidecar.HarnessEvent {
	t.Helper()
	if err := view.Prompt(agent.Id().String(), text); err != nil {
		t.Fatalf("prompt %s from the app: %v", agent.Name(), err)
	}
	seen := events.until(t, ctx, sidecar.HarnessEventAgentSettled)
	userCacheRequireSettled(t, agent.Name(), seen)
	userCacheAwaitIdle(t, ctx, agent)
	return seen
}

// Requires everything of two bodies but their messages and tools to be the same: the settings a provider's cache counts.
func userCacheRequireSettings(t testing.TB, name string, earlier []byte, later []byte) {
	t.Helper()
	members := func(body []byte) map[string]json.RawMessage {
		object := map[string]json.RawMessage{}
		if err := json.Unmarshal(body, &object); err != nil {
			t.Fatal(err)
		}
		delete(object, "messages")
		delete(object, "tools")
		return object
	}
	before, after := members(earlier), members(later)
	if len(before) != len(after) {
		t.Fatalf("%s has %d settings, the one before %d", name, len(after), len(before))
	}
	for member, value := range before {
		if string(after[member]) != string(value) {
			t.Fatalf("%s sends %s as %s, the one before %s", name, member, after[member], value)
		}
	}
}

// The cache miss label of the one call among events, empty for none.
func userCacheMissOf(t testing.TB, events []*sidecar.HarnessEvent) string {
	t.Helper()
	labels := userCacheMissesOf(events)
	if len(labels) != 1 {
		t.Fatalf("%d calls reported usage, want one", len(labels))
	}
	return labels[0]
}

// Each call's cache miss label among events, in order, empty for a call with none.
func userCacheMissesOf(events []*sidecar.HarnessEvent) []string {
	labels := []string{}
	for _, event := range events {
		if event.Type != sidecar.HarnessEventUsage {
			continue
		}
		label := ""
		if miss := event.CacheMiss(); miss != nil {
			label = miss.Text()
		}
		labels = append(labels, label)
	}
	return labels
}

// The share of a call's input the seller's cache served.
func userCacheShareOf(usage *computetest.FakePrefixCacheUsage) float64 {
	if usage.InputTokenCount == 0 {
		return 0
	}
	return float64(usage.ReadTokenCount) / float64(usage.InputTokenCount)
}

// The folder the Harness made under workspaces for its one agent.
func userCacheWorkspaceOf(t testing.TB, workspaces string) string {
	t.Helper()
	entries, err := os.ReadDir(workspaces)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("find the agent's workspace: %d entries, %v", len(entries), err)
	}
	return filepath.Join(workspaces, entries[0].Name())
}
