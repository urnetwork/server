//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-13: what a relay between Dana's phone and her agents' enclave learns from the size and timing of what passes.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The enclave's records, as version one of its stream sends them (sidecar's enclave_stream.go): one each interval, in groups.
const (
	userTeeShapeInterval = 20 * time.Millisecond
	userTeeShapeBytes    = 1024
	userTeeShapeGroup    = 8
	// Of a long answer, the token no later than which the first has to be on the phone.
	userTeeFirstBound = 5
)

// One answer of the enclave's model, a token at a time. Before the fifth it waits for release, nil for no wait.
type userTeeSpoken struct {
	tokens  []string
	release chan struct{}
}

// The room's model, speaking the answers it was given in order.
type userTeeSpeaker struct {
	*userImportRoomModel

	speakLock sync.Mutex
	answers   []*userTeeSpoken
	// How many tokens left the model in all.
	spoken int
	// How often the model was asked, whether it had an answer or not.
	asked int
}

// See sidecar.InferLocalEngine.
func (self *userTeeSpeaker) Generate(ctx context.Context, _ *sidecar.InferCall, emit sidecar.InferEmit) error {
	self.speakLock.Lock()
	self.asked += 1
	if len(self.answers) == 0 {
		self.speakLock.Unlock()
		return fmt.Errorf("the enclave's model was asked once more than it was given answers")
	}
	answer := self.answers[0]
	self.answers = self.answers[1:]
	self.speakLock.Unlock()
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventStart})
	for index, token := range answer.tokens {
		if index == userTeeFirstBound-1 && answer.release != nil {
			select {
			case <-answer.release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		self.speakLock.Lock()
		self.spoken += 1
		self.speakLock.Unlock()
		emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: token})
	}
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 10, OutputTokens: uint64(len(answer.tokens))}})
	return ctx.Err()
}

// Queues an answer to speak.
func (self *userTeeSpeaker) give(answer *userTeeSpoken) {
	self.speakLock.Lock()
	defer self.speakLock.Unlock()
	self.answers = append(self.answers, answer)
}

// How many tokens were spoken.
func (self *userTeeSpeaker) spokenCount() int {
	self.speakLock.Lock()
	defer self.speakLock.Unlock()
	return self.spoken
}

// The relay between the phone and the enclave, at the enclave's own edge: it carries each flow and notes what the enclave
// sends on it.
type userTeeRelay struct {
	ctx     context.Context
	binding *sidecar.EnclaveSshBinding
	phoneId sidecar.Id
	enclave sidecar.Id

	stateLock sync.Mutex
	flows     []*userTeeRelayFlow
	// The enclave is out of the device's reach until it is back.
	away bool
}

// One write of the enclave's, as the relay saw it.
type userTeeRelayed struct {
	at   time.Time
	size int
}

// One connection through the relay, and each record of the enclave's that crossed it. The relay's goroutines add to it
// while the test reads.
type userTeeRelayFlow struct {
	stateLock sync.Mutex
	seen      []userTeeRelayed
	raw       bytes.Buffer
	ended     bool
	// Closes both ends, once.
	end func()
}

// See sidecar.SshDeviceDial. The enclave's end is a pipe without a buffer, which the overlay's stream reads at once. The
// relay does the same, and passes each piece on over a socket the device reads in its own time.
func (self *userTeeRelay) dial(_ context.Context, _ sidecar.Id, deviceId sidecar.Id) (net.Conn, error) {
	if deviceId != self.enclave {
		return nil, sidecar.ErrRemoteHarnessUnavailable
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	device, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		return nil, err
	}
	near, err := listener.Accept()
	if err != nil {
		device.Close()
		return nil, err
	}
	enclave, err := self.binding.AcceptForTest(self.ctx, self.phoneId, time.Now().Add(time.Hour))
	if err != nil {
		device.Close()
		near.Close()
		return nil, err
	}
	flow := &userTeeRelayFlow{}
	flow.end = sync.OnceFunc(func() {
		near.Close()
		enclave.Close()
		flow.stateLock.Lock()
		defer flow.stateLock.Unlock()
		flow.ended = true
	})
	self.stateLock.Lock()
	away := self.away
	if !away {
		self.flows = append(self.flows, flow)
	}
	self.stateLock.Unlock()
	if away {
		device.Close()
		flow.end()
		return nil, errUserBot5Asleep
	}
	go func() {
		defer flow.end()
		io.Copy(enclave, near)
	}()
	go func() {
		defer flow.end()
		flow.carry(near, enclave)
	}()
	return device, nil
}

// Her link, once her phone manages the enclave: the one flow left open when the list's probes have ended.
func (self *userTeeRelay) link(ctx context.Context, t testing.TB) *userTeeRelayFlow {
	t.Helper()
	var link *userTeeRelayFlow
	awaitPassiveVaultT3(t, ctx, "her link to the enclave alone", func(context.Context) (bool, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		open := 0
		for _, flow := range self.flows {
			flow.stateLock.Lock()
			if !flow.ended {
				open += 1
				link = flow
			}
			flow.stateLock.Unlock()
		}
		return open == 1, nil
	})
	return link
}

// How many connections went through.
func (self *userTeeRelay) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.flows)
}

// Ends every open flow, as a lost network does, and answers how many there were.
func (self *userTeeRelay) drop() int {
	self.stateLock.Lock()
	flows := slices.Clone(self.flows)
	self.stateLock.Unlock()
	open := 0
	for _, flow := range flows {
		flow.stateLock.Lock()
		if !flow.ended {
			open += 1
		}
		flow.stateLock.Unlock()
		flow.end()
	}
	return open
}

// What each flow carried, for a failure.
func (self *userTeeRelay) told() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	flows := []string{}
	for index, flow := range self.flows {
		flow.stateLock.Lock()
		flows = append(flows, fmt.Sprintf("flow %d: %d writes, %d bytes, ended %t", index, len(flow.seen), flow.raw.Len(), flow.ended))
		flow.stateLock.Unlock()
	}
	return fmt.Sprintf("%d flows %v", len(flows), flows)
}

// Passes what the enclave sends on to near and notes it: the pipe gives each of the enclave's writes as one read, since no
// SSH packet is as long as the buffer.
func (self *userTeeRelayFlow) carry(near io.Writer, enclave io.Reader) {
	buffer := make([]byte, 256*1024)
	for {
		count, err := enclave.Read(buffer)
		if 0 < count {
			self.stateLock.Lock()
			self.seen = append(self.seen, userTeeRelayed{at: time.Now(), size: count})
			self.raw.Write(buffer[:count])
			self.stateLock.Unlock()
			if _, err := near.Write(buffer[:count]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// How many records of the enclave's went through.
func (self *userTeeRelayFlow) count() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.seen)
}

// Waits until met holds of what the enclave has sent since the first from writes, and answers it.
func (self *userTeeRelayFlow) await(ctx context.Context, t testing.TB, what string, from int, met func(seen []userTeeRelayed) bool) []userTeeRelayed {
	t.Helper()
	tick := time.NewTicker(userTeeShapeInterval)
	defer tick.Stop()
	for {
		self.stateLock.Lock()
		seen := slices.Clone(self.seen[from:])
		self.stateLock.Unlock()
		if met(seen) {
			return seen
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("%s: the relay saw %d writes: %v", what, len(seen), ctx.Err())
		}
	}
}

// What the enclave sent since the first from writes, once it has sent nothing for ten intervals.
func (self *userTeeRelayFlow) settled(ctx context.Context, t testing.TB, what string, from int) []userTeeRelayed {
	t.Helper()
	return self.await(ctx, t, what, from, func(seen []userTeeRelayed) bool {
		return 0 < len(seen) && 10*userTeeShapeInterval < time.Since(seen[len(seen)-1].at)
	})
}

// Every write of seen is one record of one size, no two closer than the rate allows over the whole.
func requireUserTeeShaped(t testing.TB, what string, seen []userTeeRelayed) int {
	t.Helper()
	size, counts := seen[0].size, map[int]int{}
	for _, write := range seen {
		counts[write.size] += 1
	}
	if len(counts) != 1 || size < userTeeShapeBytes {
		t.Errorf("%s: %d writes, by their bytes %v, the first %d, wanted one size of %d or more", what, len(seen), counts, size, userTeeShapeBytes)
	}
	// the relay may note the first one late, by less than an interval on a runner that keeps up
	if span, least := seen[len(seen)-1].at.Sub(seen[0].at), time.Duration(len(seen)-2)*userTeeShapeInterval; span < least {
		t.Errorf("%s: %d records in %s, faster than one each %s", what, len(seen), span, userTeeShapeInterval)
	}
	return size
}

// A provider whose machines give evidence, for one of the person's own agents' enclaves. A phone attaches only to an
// enclave whose evidence it verifies in the session, which Cathedral's rooms, the only ones the broker offers, never
// give, and no build makes an enclave on another provider's machine and records it. This stands for that step alone: the
// room is launched, admitted and served as a person's is, then its guest quotes from a stand-in machine, her desk
// verifies the evidence and her settings name the provider that gave it. Every check of the attach stays the product's.
type userTeeEnclaves struct {
	image    *computetest.FakeEnclaveImage
	evidence *computetest.FakeTeeEvidence
	provider *computetest.FakeEnclaveProvider
	net      *computetest.FakeEvidenceNet
}

// The agents' image and the evidence its enclaves give.
func newUserTeeEnclaves(t testing.TB) *userTeeEnclaves {
	t.Helper()
	self := &userTeeEnclaves{image: &computetest.FakeEnclaveImage{Version: enclaveWorldImage, Payload: []byte("TEE-13's agents' image")}}
	evidence := computetest.DefaultFakeTeeEvidenceSettings()
	// the vendors' own names, which a phone's own fetch asks for and the stand-in answers on loopback
	released := sidecar.DefaultAttestSettings()
	for base, host := range map[string]*string{
		released.CollateralIntelPcsUrl: &evidence.IntelPcsHost, released.CollateralIntelCertificatesUrl: &evidence.IntelCertificatesHost,
	} {
		parsed, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		*host = parsed.Hostname()
	}
	var err error
	if self.evidence, err = computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Seed: t.Name(), Settings: evidence, Clock: sidecar.RealClock{}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.evidence.Close)
	settings := computetest.DefaultFakeEnclaveProviderSettings()
	settings.BootDelay = 0
	if self.provider, err = computetest.NewFakeEnclaveProvider(&computetest.FakeEnclaveProviderArgs{
		Tee: self.evidence, Seed: t.Name(), Settings: settings, Images: []*computetest.FakeEnclaveImage{self.image},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.provider.Close)
	self.net = computetest.NewFakeEvidenceNet(self.evidence)
	return self
}

// The machine's own quote of what the guest asks. See sidecar.EnclaveGuestQuoter.
type userTeeEnclaveQuoter struct{ machine *computetest.FakeEnclaveGuest }

// The machine's quote, as the guest reads it.
func (self userTeeEnclaveQuoter) Quote(_ context.Context, reportData [64]byte) (*sidecar.EnclaveGuestQuote, error) {
	quote, err := self.machine.Quote(reportData)
	if err != nil {
		return nil, err
	}
	return &sidecar.EnclaveGuestQuote{Provider: "tdx_guest", Evidence: quote.Evidence}, nil
}

// Has a device's own fetches of the CPU vendors' collateral reach the vendors' stand-ins. Call it before its first.
func (self *userTeeEnclaves) reachVendors(t testing.TB, core *sidecar.Sidecar) {
	t.Helper()
	if err := core.InstallAttestCollateralEgressForTest(userTeeVendorRoute{net: self.net}, self.net.RootCAs()); err != nil {
		t.Fatal(err)
	}
}

// Verifies fresh evidence of a measured room at one device, which says why it doesn't hold where an attach only refuses.
func (self *userTeeEnclaves) verify(ctx context.Context, t testing.TB, device string, core *sidecar.Sidecar, room *userImportRoom, bootstrap []byte) *sidecar.EnclaveVerified {
	t.Helper()
	verifier, err := core.EnclaveVerifier()
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := verifier.Nonce()
	if err != nil {
		t.Fatal(err)
	}
	answer, err := room.room.booted.Evidence(ctx, nonce)
	if err != nil {
		t.Fatalf("the enclave's evidence: %v", err)
	}
	providerId := string(computeservice.ComputeProviderIdReference)
	verified, err := verifier.Verify(ctx, &sidecar.EnclaveVerifyArgs{Approved: &protocol.EnclaveFields{Provider: providerId, EnclaveId: room.at().EnclaveId.Bytes()},
		Provider: providerId, Bootstrap: bootstrap, Nonce: nonce, Answer: answer})
	if err != nil {
		t.Fatalf("%s verifies the enclave: %v", device, err)
	}
	return verified
}

// Puts the person's running enclave on one of the provider's machines, and waits until her phone reads it so.
func (self *userTeeEnclaves) measure(ctx context.Context, t testing.TB, world *userImportRoomWorld, room *userImportRoom) {
	t.Helper()
	desk, phone, target := world.desk.core, world.phone.app.Core(), room.at()
	for _, core := range []*sidecar.Sidecar{desk, phone} {
		self.reachVendors(t, core)
	}
	store, err := desk.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(ctx, target.EnclaveId)
	if err != nil || read.File == nil || read.File.Incarnation(target.Incarnation) == nil {
		t.Fatalf("read the settings of Dana's enclave: %+v, %v", read, err)
	}
	bootstrap := read.File.Incarnation(target.Incarnation).Bootstrap
	digest := sidecar.EnclaveBootstrapSha256(bootstrap)
	vm, err := self.provider.CreateVm(ctx, &computeservice.ComputeVmSpec{EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
		ShapeId: "cpu-2", ImageVersion: self.image.Version, Bootstrap: bootstrap, BootstrapSha256: digest[:]})
	if err != nil {
		t.Fatal(err)
	}
	machine, err := self.provider.Guest(vm.VmId)
	if err != nil {
		t.Fatal(err)
	}
	room.room.booted.UseQuoterForTest(userTeeEnclaveQuoter{machine: machine})
	providerId := string(computeservice.ComputeProviderIdReference)
	verified := self.verify(ctx, t, "Dana's desk", desk, room, bootstrap)
	result, err := proto.MarshalOptions{Deterministic: true}.Marshal(verified.Result)
	if err != nil {
		t.Fatal(err)
	}
	file := *read.File
	file.Provider, file.Label, file.Incarnations = providerId, verified.Result.GetLabel(), slices.Clone(read.File.Incarnations)
	for index, state := range file.Incarnations {
		if state.Incarnation == target.Incarnation {
			measured := *state
			measured.Attestation = result
			file.Incarnations[index] = &measured
		}
	}
	if _, err := store.Write(ctx, read, &file); err != nil {
		t.Fatalf("name the enclave's provider in Dana's settings: %v", err)
	}
	if store, err = phone.EnclaveSettingsStore(); err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "her phone to read who runs the enclave", func(step context.Context) (bool, error) {
		read, err := store.Read(step, target.EnclaveId)
		return err == nil && read.File != nil && read.File.Provider == providerId, step.Err()
	})
}

// What the enclave's Harness and its SSH logged, which no run prints and no refusal tells the phone.
func userTeeHarnessLog(world *userImportRoomWorld, room *userImportRoom) string {
	lines := []string{}
	for _, body := range world.T3().Net().Capture().Bodies(sidecartest.PrivacyClassLog, "sidecar "+room.room.guest.Name) {
		if line := strings.TrimSpace(string(body)); strings.Contains(line, "[harness]") || strings.Contains(line, "[ssh]") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines[max(0, len(lines)-20):], "\n")
}

// Every event of the enclave's own Harness, also those its link never carries, kept for a failure.
type userTeeInside struct {
	stateLock sync.Mutex
	events    []*sidecar.HarnessEvent
}

// Keeps an event.
func (self *userTeeInside) take(event *sidecar.HarnessEvent) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.events = append(self.events, event)
}

// Every event so far.
func (self *userTeeInside) all() []*sidecar.HarnessEvent {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.events)
}

// The last 40 of events, a line each.
func userTeeEventLines(events []*sidecar.HarnessEvent) string {
	lines := []string{}
	for _, event := range events[max(0, len(events)-40):] {
		data, err := json.Marshal(event)
		if err != nil {
			data = []byte(err.Error())
		}
		lines = append(lines, fmt.Sprintf("%d %s %s", event.Seq, event.Type, data[:min(len(data), 400)]))
	}
	return strings.Join(lines, "\n")
}

// Every whole message the phone has shown, a line each, as its app reads them.
func (self *userBot5Device) messagesText(t testing.TB) string {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	text := &strings.Builder{}
	for _, event := range self.events {
		if event.Type != sidecar.HarnessEventMessageEnd {
			continue
		}
		data, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		text.Write(data)
		text.WriteByte('\n')
	}
	return text.String()
}

// See INTEGRATION.md, TEE-13.
func TestE2eUserTee13(t *testing.T) {
	qualification := readUserToolQualification(t, "TEE-13")
	closing := newCaseClose(t, "TEE-13", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.ConfigureWorld = closing.join
	settings.Name, settings.Measured = "dana-tee13", newUserTeeEnclaves(t)
	settings.Egress = string(sidecar.EnclaveEgressNone)
	for _, published := range readSafetyDisclosures(t) {
		if published.Id == userTeeDisclosure {
			settings.Disclosures = []*sidecar.ComputePolicyDisclosure{{Id: published.Id, Version: 1, GraceDays: published.GraceDays,
				SinceMs: time.Now().Add(-time.Hour).UnixMilli(), Locales: []*sidecar.ComputePolicyDisclosureText{published.English()}}}
		}
	}
	// the enclave's own provider has its line in the policy, as every provider has whose enclave takes a new agent
	// (DESIGN-COMPUTE §59.5)
	settings.Disclosures = append(settings.Disclosures, &sidecar.ComputePolicyDisclosure{Id: enclaveFixtureDisclosureId, Version: 1, GraceDays: 14,
		SinceMs: time.Now().Add(-time.Hour).UnixMilli(), Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en",
			Summary: "Synthetic text of the measured enclaves' provider.", Exposed: []string{"What the provider could see."}, Private: []string{"What the enclave keeps private."}}}})
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const name, first, prompt = "harbor", "Maple-canary", "Juniper canary: tell me the whole story."
		world.public.expectImportWindows(closing)
		// at her desk she reads who runs the room before she launches her first
		world.readsNotice(t, userImportRoomProviderText)
		room := world.launchAgents(ctx, t, name)
		settings.Measured.measure(ctx, t, world, room)
		core := room.room.guest.Sidecar()
		// the one mode ur's enclave daemon applies (cli/cmd_enclave_daemon.go), without which its Harness starts no agent
		(&par15RoomEdge{}).installMode(ctx, t, core, sidecar.EnclaveEgressNone)
		speaker := &userTeeSpeaker{userImportRoomModel: room.model}
		if err := core.SetInferLocalEngine(speaker); err != nil {
			t.Fatal(err)
		}
		app := world.phone.app
		relay := &userTeeRelay{ctx: ctx, binding: room.binding, phoneId: app.Core().Identity().SidecarId, enclave: core.Identity().SidecarId}
		app.Core().UseEnclaveSshDialForTest(t, relay.dial)

		// her phone lists the enclave, manages it and starts an agent there
		phone := newUserBot5Device(ctx, t, app, sidecar.Id{})
		phone.harness = "enclave:" + name
		listed, err := app.RemoteHarnesses().List()
		if err != nil || !strings.Contains(listed, `"`+name+`"`) {
			t.Fatalf("her phone lists %s, %v, relayed %s", listed, err, relay.told())
		}
		if err := phone.view.Manage(phone.harness); err != nil {
			t.Fatalf("manage %s from her phone, which listed %s: %v, link states %v, relayed %s", phone.harness, listed, err, phone.shown(), relay.told())
		}
		agentId, err := phone.view.Launch(phone.harness, userBot4Json(t, map[string]any{
			"name": "teller", "model": userImportRoomModelName, "instructions": "Tell what you are asked for.",
		}))
		if err != nil {
			t.Fatalf("start an agent in %s from her phone: %v, relayed %s\nthe enclave logged:\n%s", phone.harness, err, relay.told(), userTeeHarnessLog(world, room))
		}
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		inside := &userTeeInside{}
		defer harness.Subscribe(inside.take)()
		defer func() {
			if !t.Failed() {
				return
			}
			speaker.speakLock.Lock()
			asked, spoken := speaker.asked, speaker.spoken
			speaker.speakLock.Unlock()
			phone.stateLock.Lock()
			shown := slices.Clone(phone.events)
			phone.stateLock.Unlock()
			t.Logf("the model was asked %d times and said %d tokens, relayed %s\nthe enclave's events:\n%s\nher phone's events:\n%s\nthe enclave logged:\n%s",
				asked, spoken, relay.told(), userTeeEventLines(inside.all()), userTeeEventLines(shown), userTeeHarnessLog(world, room))
		}()
		phone.watch(ctx, t, agentId)
		flow := relay.link(ctx, t)
		flow.settled(ctx, t, "the link", 0)

		// whether the phone shows text in an event of kind after its first from events
		shows := func(from int, kind sidecar.HarnessEventType, text string) func([]*sidecar.HarnessEvent, []string) bool {
			return func(events []*sidecar.HarnessEvent, _ []string) bool {
				return slices.ContainsFunc(events[min(from, len(events)):], func(event *sidecar.HarnessEvent) bool {
					data, err := json.Marshal(event)
					return err == nil && event.Type == kind && bytes.Contains(data, []byte(text))
				})
			}
		}
		shown := func() int {
			phone.stateLock.Lock()
			defer phone.stateLock.Unlock()
			return len(phone.events)
		}

		// Step 1: a long answer, whose model stops before its fifth token until the phone shows the first. So the first is
		// there no later than the fifth, and the enclave's records go on at their rate through the silence. Each token ends
		// its word: the Harness keeps text that ends inside a word until the word's end, shaped or not, since it could be
		// the start of a credential (sidecar's harness_scrub.go), and tokens said at once reach it as one text.
		const last = "word199"
		story := &userTeeSpoken{tokens: []string{first + " "}, release: make(chan struct{})}
		for index := range 199 {
			story.tokens = append(story.tokens, fmt.Sprintf("word%03d ", index))
		}
		story.tokens = append(story.tokens, last)
		speaker.give(story)
		from, start := flow.count(), shown()
		if err := phone.view.Prompt(agentId, prompt); err != nil {
			t.Fatal(err)
		}
		phone.await(ctx, t, "the first token", shows(start, sidecar.HarnessEventMessageUpdate, first))
		if spoken := speaker.spokenCount(); userTeeFirstBound <= spoken {
			t.Errorf("the phone showed the first token after the model said %d", spoken)
		}
		quiet := flow.count()
		silence := flow.await(ctx, t, "the silence", quiet, func(seen []userTeeRelayed) bool { return 3*userTeeShapeGroup <= len(seen) })
		gaps := []time.Duration{}
		for index := range len(silence) - 1 {
			gaps = append(gaps, silence[index+1].at.Sub(silence[index].at))
		}
		slices.Sort(gaps)
		if median := gaps[len(gaps)/2]; 2*userTeeShapeInterval < median {
			t.Errorf("while the model said nothing the enclave sent a record each %s, wanted %s", median, userTeeShapeInterval)
		}
		close(story.release)
		phone.await(ctx, t, "the whole answer", shows(start, sidecar.HarnessEventMessageEnd, last))
		phone.await(ctx, t, "the story's end", shows(start, sidecar.HarnessEventAgentSettled, ""))
		long := flow.settled(ctx, t, "the long answer", from)
		size := requireUserTeeShaped(t, "the long answer", long)

		// Also: an answer of one word leaves in records of the same size, and both totals are padded to whole groups.
		speaker.give(&userTeeSpoken{tokens: []string{"Yes."}})
		from, start = flow.count(), shown()
		if err := phone.view.Prompt(agentId, "Was that all?"); err != nil {
			t.Fatal(err)
		}
		phone.await(ctx, t, "the short answer", shows(start, sidecar.HarnessEventMessageEnd, "Yes."))
		phone.await(ctx, t, "the short answer's end", shows(start, sidecar.HarnessEventAgentSettled, ""))
		short := flow.settled(ctx, t, "the short answer", from)
		if other := requireUserTeeShaped(t, "the short answer", short); other != size {
			t.Errorf("the short answer's records have %d bytes, the long one's %d", other, size)
		}
		if len(long)%userTeeShapeGroup != 0 || len(short)%userTeeShapeGroup != 0 {
			t.Errorf("the long answer took %d records and the short one %d, not whole groups of %d", len(long), len(short), userTeeShapeGroup)
		}
		t.Logf("the relay saw %d records for 201 tokens and %d for one, %d bytes each", len(long), len(short), size)
		flow.stateLock.Lock()
		plain := bytes.Contains(flow.raw.Bytes(), []byte(first))
		flow.stateLock.Unlock()
		if plain {
			t.Error("the relay read the answer")
		}

		// Step 2: of a seller that sends its stream as it comes, her phone's disclosure says who can tell what from its shape.
		awaitPassiveVaultT3(t, ctx, "her phone to hold the seller's disclosure", func(context.Context) (bool, error) {
			encoded, err := app.Disclosures()
			if err != nil {
				return false, nil
			}
			list := &sidecar.ComputeDisclosureList{}
			if err := json.Unmarshal([]byte(encoded), list); err != nil {
				return false, err
			}
			for _, view := range list.Disclosures {
				if view.Id != userTeeDisclosure {
					continue
				}
				for _, line := range view.Exposed {
					if strings.Contains(line, "its holder can see the size and timing of each piece of the answer, as can the network it crosses, which can tell the conversation's topic") {
						return true, nil
					}
				}
				return false, fmt.Errorf("the disclosure does not say that the host and the network can tell the topic: %v", view.Exposed)
			}
			return false, nil
		})

		// once each, in the model and in the signed history her phone reads
		if spoken := speaker.spokenCount(); spoken != len(story.tokens)+1 {
			t.Errorf("the model said %d tokens, wanted each once: %d", spoken, len(story.tokens)+1)
		}
		runId := userBot4Agent(t, harness, agentId).Run().Id()
		qualification.interruptRead(ctx, t, world.World, world.phoneRecord.SessionReader(), world.vaultId, runId)
		world.requireHistory(ctx, t, runId, first)

		// what she typed and what the model said are for her devices alone
		capture := closing.currentCapture()
		closing.Plant(capture, "a prompt", prompt)
		closing.Plant(capture, "an answer's first token", first)
		closing.Plant(capture, "an answer", first+" word000 word001")
		closing.Screens().Showed("phone", "the agent's run", phone.messagesText(t))
		closing.Screens().Says("phone", "the agent's run", prompt, first+" word000 word001", last, "Yes.")
		closing.Screens().Showed("phone", "the run's history", world.historyText(ctx, t, runId))
		closing.Screens().Says("phone", "the run's history", prompt, first, last)
		world.expectRoomEnds(closing, room)
		world.finishClose(ctx, t, closing, room)
		qualification.hold()
	})
}
