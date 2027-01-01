//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What TEEP-1 to TEEP-5 add to the TEE world of user_tee_world_test.go: her phone, machines that each fail one check, a
// broker that lies between her device and the real one, and the surfaces that show a charge she disputes.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// A model the seller serves and the broker lists, which no policy pins.
	userTeepUnpinnedPart = "unpinnedmodel"
	userTeepUnpinned     = userTeeSlug + "-" + userTeepUnpinnedPart + "-off"
	userTeepUnpinnedId   = "5f0f4a52-7d5c-4a53-9a5b-6d1f0c9e2a13"
	// The advisory a policy here names, which no platform of the vendor's stands under.
	userTeepAdvisory = "INTEL-SA-99002"
	// What a device says of an answer that is not the one sealed to its call.
	userTeepUnopened = "the answer does not open under the call's envelope"
	// What the shared close calls her terminal's view of her charges.
	userTeepStatus = "ur status"
)

// What NVIDIA finds missing of a GPU that is not in its production mode, by its claims' names.
var userTeepGpuUnmeasured = []string{"measres", "x-nvidia-gpu-vbios-rim-fetched", "x-nvidia-gpu-vbios-rim-measurements-available"}

// Count plain machines whose ids start with prefix, for a second model's.
func userTeepMachines(prefix string, count int) []*computetest.FakeTeeInstanceArgs {
	machines := userTeeMachines(count)
	for _, machine := range machines {
		machine.Id = prefix + "-" + machine.Id
	}
	return machines
}

// Where her phone's agents keep their files.
type userTeepPhoneWorkspace string

// See sidecar.HarnessHost.
func (self userTeepPhoneWorkspace) WorkspaceDirectory() string { return string(self) }

// See sidecar.HarnessHost.
func (self userTeepPhoneWorkspace) Mobile() bool { return true }

// See sidecar.HarnessHost.
func (self userTeepPhoneWorkspace) Foreground() bool { return true }

// The app on the person's second device, her phone: its own Harness, view and record beside her laptop's.
func (self *userTeePerson) openPhone(ctx context.Context) *userTeePerson {
	world := self.world
	t := world.t
	t.Helper()
	device := self.network.Clients[1]
	phone := &userTeePerson{
		world: world, name: self.name + "'s phone", network: self.network, device: device, running: device.Sidecar(),
		vaultId: self.vaultId, reader: self.reader, workspace: t.TempDir(),
	}
	var err error
	if phone.writer, err = phone.running.Record(); err != nil {
		t.Fatal(err)
	}
	if err := phone.writer.PrepareDirectWrites(ctx); err != nil {
		t.Fatalf("read the head of the vault on %s: %v", phone.name, err)
	}
	harness, err := phone.running.Harness()
	if err != nil {
		t.Fatal(err)
	}
	harness.SetHost(userTeepPhoneWorkspace(phone.workspace))
	directory := ""
	phone.cli, directory = safeDeskDaemon(ctx, t, self.cli.executable, phone.running, sidecar.DaemonInferMethods(&sidecar.DaemonInferArgs{Ctx: ctx})...)
	t.Cleanup(phone.cli.daemon.Events().Attach(phone.running))
	// the app's own socket name, in a directory of its own, leads to the same daemon
	instance := phone.cli.instance
	sockets, err := os.MkdirTemp("", "ur-phone-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockets) })
	if err := os.Symlink(filepath.Join(directory, "ur", instance+".sock"), filepath.Join(sockets, sidecar.DaemonAppGroupSocketName(instance))); err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.Instance, settings.DaemonSocketDir = instance, sockets
	if phone.app, err = sdk.NewSidecarRemote(nil, settings); err != nil {
		t.Fatalf("open the app on %s: %v", phone.name, err)
	}
	t.Cleanup(phone.app.Close)
	hearCaseApp(t, phone.app)
	if phone.view, err = phone.app.NewHarness("{}"); err != nil {
		t.Fatalf("open the Harness on %s: %v", phone.name, err)
	}
	phone.events = newUserTeeEvents(t)
	phone.events.device = userTeePhone
	t.Cleanup(phone.view.AddListener(phone.events).Close)
	return phone
}

// Which run each call's cache salt belongs to.
type userTeepSalts struct {
	world *userTeeWorld
	// each run's salt line, and the run a line was first seen in
	lines  map[string]string
	owners map[string]string
	// the seller's calls read
	count int
}

// A log of salt lines that has seen none yet.
func newUserTeepSalts(world *userTeeWorld) *userTeepSalts {
	return &userTeepSalts{world: world, lines: map[string]string{}, owners: map[string]string{}}
}

// The seller's next count calls are run's, which has one salt, no other run's.
func (self *userTeepSalts) take(run string, count int) {
	t := self.world.t
	t.Helper()
	calls := self.world.seller.service.Calls()
	if len(calls) < self.count+count {
		t.Fatalf("%s made %d calls, wanted %d", run, len(calls)-self.count, count)
	}
	for _, call := range calls[self.count : self.count+count] {
		line := teeCallSaltLine(t, call.Body)
		if kept, ok := self.lines[run]; ok && kept != line {
			t.Fatalf("%s changed its cache salt between two calls", run)
		}
		if owner, ok := self.owners[line]; ok && owner != run {
			t.Fatalf("%s sends the cache salt of %s", run, owner)
		}
		self.lines[run], self.owners[line] = line, run
	}
	self.count += count
}

// Every call was read, and the salts by the run that sends each.
func (self *userTeepSalts) needles() map[string]string {
	t := self.world.t
	t.Helper()
	if calls := self.world.seller.service.Calls(); len(calls) != self.count {
		t.Fatalf("the seller opened %d calls, and %d were read", len(calls), self.count)
	}
	needles := map[string]string{}
	for run, line := range self.lines {
		needles["the cache salt of "+run] = line
	}
	return needles
}

// The seller's machine of instanceId answered a call the record keeps as body: the whole result of the device's own
// check, on evidence that machine gave, over the key it holds.
func (self *userTeeWorld) requireTeepAttested(body *protocol.ModelCallBody, since time.Time) {
	t := self.t
	t.Helper()
	modelIds := map[string]string{userTeeModel: userTeeModelId, userTeeMentor: userTeeMentorId}
	attestation, service := body.GetAttestation(), self.seller.service
	instance := service.Instance(attestation.GetInstanceId())
	if instance == nil || modelIds[body.GetModel()] == "" {
		t.Fatalf("the record names no machine of the seller's: %v", body)
	}
	key := sha256.Sum256(instance.PublicKey())
	profile := self.verified.Load().Provider(service.Slug()).Profile(attestation.GetProfileId())
	if body.GetProvider() != service.Slug() || body.GetRoute() != sidecar.RecordModelCallRouteTee || body.GetCatalogVersion() == 0 || profile == nil ||
		body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested || body.GetPlatform().GetValue() != profile.Id {
		t.Fatalf("the recorded call: %v", body)
	}
	if attestation.GetScheme() != sidecar.ComputePolicySchemeChutesE2e || attestation.GetCpu() != sidecar.ComputePolicyCpuTdx ||
		attestation.GetTcb() != sidecar.ComputePolicyTdxUpToDate || len(attestation.GetGpus()) != int(profile.GpuCount) || !bytes.Equal(attestation.GetKeySha256(), key[:]) ||
		attestation.GetPolicyVersion() != self.policy.Version || attestation.GetProviderModelId() != modelIds[body.GetModel()] ||
		attestation.GetVerifiedMillis() < since.UnixMilli() {
		t.Fatalf("the recorded check: %v", attestation)
	}
	requireUserTeeAnonymousHolder(t, "the record", attestation, userTeeRegion)
	if 0 < profile.GpuCount {
		requireUserTeeGpuSaid(t, "the record", attestation, "b200", 1, "single", userTeeGpuDriverLine)
	}
	if !slices.ContainsFunc(service.EvidenceReads(), func(read *computetest.FakeTeeEvidenceRead) bool {
		digest, answered := read.BodySha256s[instance.Id()]
		return answered && bytes.Equal(attestation.GetEvidenceSha256(), digest[:])
	}) {
		t.Fatalf("the record names evidence %s never gave", instance.Id())
	}
}

// Neither the sealed calls nor their answers and headers hold any of texts.
func (self *userTeeWorld) requireTeepSealed(texts ...string) {
	self.t.Helper()
	for index, call := range self.seller.service.Calls() {
		header := fmt.Sprint(call.Header())
		for _, text := range texts {
			if bytes.Contains(call.Envelope, []byte(text)) || bytes.Contains(call.Sent, []byte(text)) || strings.Contains(header, text) {
				self.t.Fatalf("call %d crossed the broker with %q in the clear", index, text)
			}
		}
	}
}

// One machine of a round, with at most one failure.
type userTeepMachine struct {
	id string
	// How many of its GPUs NVIDIA is asked about and finds something wrong with; 0 for one sound GPU.
	gpus int
	// Its CPU's, its own or its last GPU's.
	cpu     computetest.FakeTeeFault
	wrapper computetest.FakeInstanceFault
	gpu     computetest.FakeGpuFault
	// The claims NVIDIA's answer does not hold true, sorted; none where its GPUs have no fault.
	claims []string
	// The checks her device's refusal names; none for a machine that passes, or that is never one to check.
	checks []string
}

// The seller lists machines in place of those it had, each on a chip nobody has read before, so neither her device nor
// the broker's cache holds anything of theirs. What a run fetched of the last ones lapses with its nonces.
func (self *userTeeWorld) listTeepMachines(machines ...*userTeepMachine) {
	self.t.Helper()
	service := self.seller.service
	listed := service.Instances(userTeeModelId)
	for _, machine := range machines {
		args := &computetest.FakeTeeInstanceArgs{Id: machine.id, Region: userTeeRegion}
		for gpu := range max(1, machine.gpus) {
			args.Gpus = append(args.Gpus, fmt.Sprintf("%s-gpu-%d", machine.id, gpu))
		}
		instance, err := service.AddInstance(userTeeModelId, args)
		if err != nil {
			self.t.Fatal(err)
		}
		faults := &computetest.FakeTeeInstanceFaults{}
		if machine.cpu != "" {
			faults.Cpu = []computetest.FakeTeeFault{machine.cpu}
		}
		if machine.wrapper != "" {
			faults.Wrapper = []computetest.FakeInstanceFault{machine.wrapper}
		}
		if machine.gpu != "" {
			faults.Gpu = map[string][]computetest.FakeGpuFault{args.Gpus[machine.gpus-1]: {machine.gpu}}
		}
		if err := instance.SetFaults(faults); err != nil {
			self.t.Fatal(err)
		}
	}
	for _, instance := range listed {
		instance.Withdraw()
	}
	self.seller.clock.Advance(service.Settings().NonceLifetime)
}

// Every failure among machines was presented to a device that asked.
func (self *userTeeWorld) requireTeepPresented(machines ...*userTeepMachine) {
	self.t.Helper()
	service := self.seller.service
	for _, machine := range machines {
		if machine.cpu != "" && service.FaultCount(string(machine.cpu)) == 0 || machine.wrapper != "" && service.FaultCount(string(machine.wrapper)) == 0 ||
			machine.gpu != "" && service.GpuFaultCount(machine.gpu) == 0 {
			self.t.Fatalf("no device was shown what is wrong with %s", machine.id)
		}
	}
}

// Since judged verdicts were counted, NVIDIA was asked about machine's GPUs, and only where it has any, and each time
// found exactly what is wrong with them.
func (self *userTeeWorld) requireTeepJudged(machine *userTeepMachine, judged int) {
	self.t.Helper()
	verdicts := self.seller.evidence.NrasCalls()[judged:]
	if (0 < len(verdicts)) != (0 < machine.gpus) {
		self.t.Fatalf("%s: NVIDIA was asked %d times of %d GPUs", machine.id, len(verdicts), machine.gpus)
	}
	for _, verdict := range verdicts {
		if verdict.Err != nil || verdict.Passed || verdict.GpuCount != machine.gpus || !slices.Equal(verdict.Failed, machine.claims) {
			self.t.Fatalf("%s: NVIDIA read %d GPUs, passed %t and found %q, %v, wanted %q", machine.id, verdict.GpuCount, verdict.Passed, verdict.Failed, verdict.Err, machine.claims)
		}
	}
}

// Her device's own reading of NVIDIA's verdicts, through her tunnel and under the policy she holds: it takes a sound
// GPU's, and refuses one with confidential computing off, one in DevTools mode and one under another root, each for that.
// A machine is refused under the one check gpu whatever its GPUs lack, their floors and mode included, so a refused call
// alone does not say that the fault was seen.
func (self *userTeePerson) requireTeepGpusRead(ctx context.Context) {
	world := self.world
	t := world.t
	t.Helper()
	tunnel, err := self.running.AttestTunnel()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := sidecar.NewAttestNrasClient(&sidecar.AttestNrasClientArgs{Dialer: tunnel, Settings: world.seller.evidence.AttestSettings(), Clock: world.seller.clock})
	if err != nil {
		t.Fatal(err)
	}
	gate, err := self.running.ComputePolicyGate()
	if err != nil {
		t.Fatal(err)
	}
	policy, err := gate.PolicyCurrent()
	if err != nil {
		t.Fatal(err)
	}
	profiles := policy.Provider(world.seller.service.Slug()).Profiles
	single := slices.IndexFunc(profiles, func(profile *sidecar.ComputePolicyProfile) bool { return profile.GpuCount == 1 })
	if single < 0 {
		t.Fatal("the policy she holds pins no machine with one GPU")
	}
	for _, state := range []struct {
		name    string
		gpu     computetest.FakeGpuFault
		verdict computetest.FakeNrasFault
		// Why the verdict is refused; empty for one that is taken.
		refusal string
	}{
		{name: "sound"},
		{name: "cc-off", gpu: computetest.FakeGpuFaultCcOff, refusal: "overall result is not true"},
		{name: "devtools", gpu: computetest.FakeGpuFaultDevTools, refusal: "overall result is not true"},
		{name: "other-root", verdict: computetest.FakeNrasFaultRoot, refusal: "no root the policy pins for NRAS"},
	} {
		gpu := "read-" + state.name
		nonce := sha256.Sum256([]byte(gpu))
		args := &computetest.FakeGpuEvidenceArgs{Gpus: []string{gpu}, Nonce: nonce[:]}
		if state.gpu != "" {
			args.Faults = map[string][]computetest.FakeGpuFault{gpu: {state.gpu}}
		}
		evidence, err := world.seller.evidence.GpuEvidence(args)
		if err != nil {
			t.Fatal(err)
		}
		if state.verdict != "" {
			if err := world.seller.evidence.ScriptNras(state.verdict); err != nil {
				t.Fatal(err)
			}
		}
		claims, err := reader.VerifyGpusForTest(ctx, &sidecar.AttestGpuVerifyTestArgs{
			Evidence: evidence, Nonce: nonce[:], Policy: policy, Profile: profiles[single], Now: world.seller.clock.Now(),
		})
		if state.refusal == "" && (err != nil || len(claims) != 1) || state.refusal != "" && (err == nil || !strings.Contains(err.Error(), state.refusal)) {
			t.Fatalf("her device reads NVIDIA's verdict on a GPU that is %s as %d claims, %v; wanted it refused for %q", state.name, len(claims), err, state.refusal)
		}
	}
}

// The checks a refusal names, sorted, where her device verified passedCount of listedCount machines, too few.
func userTeepRefusedChecks(t testing.TB, surface string, text string, passedCount int, listedCount int) []string {
	t.Helper()
	counted := fmt.Sprintf("verified %d of %d independently listed TEE instances, need %d (", passedCount, listedCount, (listedCount+1)/2)
	_, named, ok := strings.Cut(text, counted)
	if !ok || !strings.Contains(text, string(sidecar.InferErrorTeeUnverified)) {
		t.Fatalf("%s says %q, wanted %s and %q", surface, text, sidecar.InferErrorTeeUnverified, counted)
	}
	named, _, _ = strings.Cut(named, ")")
	checks := strings.Split(named, ", ")
	slices.Sort(checks)
	return checks
}

// A new agent of hers and ur infer are both refused: her device verified passedCount of listedCount machines and names
// checks, no more and no fewer. Nothing was sealed or sent, to this seller or to another, on this route or outside it.
// The refused agent's run.
func (self *userTeePerson) requireTeepRefused(ctx context.Context, name string, passedCount int, listedCount int, checks ...string) sidecar.Id {
	world := self.world
	t := world.t
	t.Helper()
	slices.Sort(checks)
	checks = slices.Compact(checks)
	calls, requests := world.sentCounts()
	elsewhere := len(world.provider.Calls())
	agent := self.newAgent(name, userTeeModel, sidecar.HarnessHedgeOff)
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "infer", "--model="+userTeeModel, "Juniper canary: file the lease."))
	if err == nil {
		t.Fatalf("%s: ur infer was answered: %s", name, output)
	}
	for surface, text := range map[string]string{"the app": agent.refusal(ctx, "Juniper canary: file the lease."), "ur infer": string(output)} {
		if named := userTeepRefusedChecks(t, name+": "+surface, text, passedCount, listedCount); !slices.Equal(named, checks) {
			t.Fatalf("%s: %s names the checks %q, wanted %q", name, surface, named, checks)
		}
	}
	world.requireTeepNothingSent(name, calls, requests, elsewhere)
	return agent.runId
}

// Since calls, requests and elsewhere were counted, no machine opened a call, no sealed request left her device, no
// other seller was asked, and nothing went to the seller's route outside its TEE.
func (self *userTeeWorld) requireTeepNothingSent(what string, calls int, requests int64, elsewhere int) {
	self.t.Helper()
	nextCalls, nextRequests := self.sentCounts()
	if nextCalls != calls || nextRequests != requests || len(self.provider.Calls()) != elsewhere || len(self.seller.service.PlainRequests()) != 0 {
		self.t.Fatalf("%s: %d calls were opened, %d sealed requests sent, %d calls made to another seller and %d outside the TEE", what,
			nextCalls-calls, nextRequests-requests, len(self.provider.Calls())-elsewhere, len(self.seller.service.PlainRequests()))
	}
}

// Her other device reads each refusal in the session of the run it ended.
func (self *userTeePerson) requireTeepRefusalsRecorded(ctx context.Context, runIds ...sidecar.Id) {
	t := self.world.t
	t.Helper()
	if err := flushCaseRecord(ctx, self.writer); err != nil {
		t.Fatal(err)
	}
	if err := self.reader.Sync(ctx, self.vaultId); err != nil {
		t.Fatal(err)
	}
	refused := func(entry *sidecar.RecordReadEntry) (sidecar.Id, bool) {
		if entry.Header == nil || entry.Header.Header == nil || entry.Kind() != sidecar.RecordKindSessionEntry {
			return sidecar.Id{}, false
		}
		runId, err := sidecar.IdFromBytes(entry.Header.Header.GetRunId())
		return runId, err == nil && slices.Contains(runIds, runId)
	}
	if _, err := self.reader.FetchBodies(ctx, self.vaultId, func(entry *sidecar.RecordReadEntry) bool {
		_, ok := refused(entry)
		return ok
	}); err != nil {
		t.Fatal(err)
	}
	named := map[sidecar.Id]bool{}
	entries, _ := self.reader.EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindSessionEntry)
	for _, entry := range entries {
		runId, ok := refused(entry)
		if !ok {
			continue
		}
		body := &protocol.SessionEntryBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(body.GetItem(), []byte(sidecar.InferErrorTeeUnverified)) {
			named[runId] = true
		}
	}
	if len(named) != len(runIds) {
		t.Fatalf("the record names the refusal of %d of %d refused runs: %s", len(named), len(runIds), self.recordState())
	}
}

// Puts a broker that lies as a test sets between her device and the real one; honest until then.
func (self *userTeeWorld) openTeepFaults() *computetest.FakeBrokerFaults {
	self.t.Helper()
	faults, err := computetest.NewFakeBrokerFaults(&computetest.FakeBrokerFaultsArgs{Seed: self.t.Name()})
	if err != nil {
		self.t.Fatal(err)
	}
	self.ingress.setFront(faults.Handler)
	return faults
}

// Has the broker lie as faults say from here on, or no more.
func (self *userTeeWorld) lieTeep(broker *computetest.FakeBrokerFaults, faults ...computetest.FakeBrokerFault) {
	self.t.Helper()
	if err := broker.Set(faults...); err != nil {
		self.t.Fatal(err)
	}
}

// What the broker's prepares gave her device, each as the device read it.
type userTeepPrepares struct {
	stateLock sync.Mutex
	edit      func(*protocol.InferPrepareAnswer)
	answers   []*protocol.InferPrepareAnswer
}

// Reads every prepare's answer from here on.
func (self *userTeeWorld) watchTeepPrepares() *userTeepPrepares {
	prepares := &userTeepPrepares{}
	self.ingress.setNarrow(func(answer *protocol.InferPrepareAnswer) {
		prepares.stateLock.Lock()
		defer prepares.stateLock.Unlock()
		if prepares.edit != nil {
			prepares.edit(answer)
		}
		prepares.answers = append(prepares.answers, proto.CloneOf(answer))
	})
	return prepares
}

// Edits every answer from here on; nil for none.
func (self *userTeepPrepares) setEdit(edit func(*protocol.InferPrepareAnswer)) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.edit = edit
}

// The answers so far, oldest first.
func (self *userTeepPrepares) all() []*protocol.InferPrepareAnswer {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.answers)
}

// The seller's answer to call's envelope sent to it again, headers and nonce as they were, as a relay that kept a copy
// would.
func (self *userTeeWorld) resendTeep(ctx context.Context, call *computetest.FakeTeeCall) (int, string) {
	self.t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+self.seller.service.ApiHost()+"/e2e/invoke", bytes.NewReader(call.Envelope))
	if err != nil {
		self.t.Fatal(err)
	}
	request.Header = call.Header()
	client := &http.Client{Transport: &http.Transport{
		DialContext:     self.seller.net.DialContext,
		TLSClientConfig: &tls.Config{RootCAs: self.seller.net.RootCAs(), MinVersion: tls.VersionTLS12},
	}}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		self.t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		self.t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

// What her laptop shows of a charge that does not match: the app's events and ur status.
type userTeepCharges struct {
	person *userTeePerson
	watch  *sidecar.InferChargeWatch
	heard  chan sidecar.Id
}

// Has her laptop's daemon tell its apps what the device raises and answer ur status its charge mismatches, as ur daemon
// does, and opens an app that listens.
func (self *userTeePerson) openCharges() *userTeepCharges {
	t := self.world.t
	t.Helper()
	watch, err := self.running.InferChargeWatch()
	if err != nil {
		t.Fatal(err)
	}
	charges := &userTeepCharges{person: self, watch: watch, heard: make(chan sidecar.Id, 64)}
	hosted := func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: self.running.Identity().NetworkId, Sidecar: self.running}}
	}
	for _, method := range append(sidecar.DaemonInferChargeMethods(hosted), sidecar.DaemonEventsMethod(self.cli.daemon.Events())) {
		if err := self.cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(self.cli.daemon.Events().Attach(self.running))
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = self.cli.instance
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	t.Cleanup(app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind != string(sidecar.SidecarEventChargeMismatch) || event.RequestId == nil {
			return
		}
		requestId, err := sidecar.ParseId(event.RequestId.String())
		if err != nil {
			t.Errorf("the app was given a charge mismatch with no request id: %v", err)
			return
		}
		select {
		case charges.heard <- requestId:
		default:
		}
	})).Close)
	return charges
}

// Every mismatch her laptop keeps, newest first, once each dispute was answered.
func (self *userTeepCharges) mismatches() []*sidecar.InferChargeMismatch {
	t := self.person.world.t
	t.Helper()
	self.watch.Wait()
	mismatches, err := self.person.running.InferChargeMismatches()
	if err != nil {
		t.Fatal(err)
	}
	return mismatches
}

// The app hears of requestId's charge.
func (self *userTeepCharges) await(ctx context.Context, requestId sidecar.Id) {
	t := self.person.world.t
	t.Helper()
	select {
	case heard := <-self.heard:
		if heard != requestId {
			t.Fatalf("the app heard of the charge of %s, wanted %s", heard, requestId)
		}
	case <-ctx.Done():
		t.Fatalf("the app never heard of the charge of %s: %v", requestId, ctx.Err())
	}
}

// ur status says what the device counted, what was charged and that the charge is held.
func (self *userTeepCharges) requireStatus(ctx context.Context, mismatch *sidecar.InferChargeMismatch) {
	t := self.person.world.t
	t.Helper()
	line := fmt.Sprintf("inference:  charge_mismatch on %s, request %s: charged %d in, %d cached, %d out; this device counted %d in, %d cached, %d out; disputed: the charge is held for review\n",
		mismatch.Name, mismatch.RequestId, mismatch.Charged.InputTokens, mismatch.Charged.CachedTokens, mismatch.Charged.OutputTokens,
		mismatch.Device.InputTokens, mismatch.Device.CachedTokens, mismatch.Device.OutputTokens)
	output := self.person.ur(ctx, "status")
	if !strings.Contains(output, line) {
		t.Fatalf("ur status does not say %q:\n%s", line, output)
	}
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Screens().Showed(userTeeLaptop, userTeepStatus, output)
	}
}

// The dispute the ledger holds of requestId's charge, nil for none.
func (self *userTeeWorld) teepDispute(ctx context.Context, requestId sidecar.Id) *computemodel.ComputeDispute {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	var dispute *computemodel.ComputeDispute
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		var err error
		dispute, err = computemodel.ComputeDisputeGetInTx(self.env, ctx, tx, requestId, false)
		return err
	}, operator.DbIsolationReadCommitted, operator.DbReadOnly); err != nil {
		self.t.Fatal(err)
	}
	return dispute
}

// The broker's newest catalog.
func (self *userTeeWorld) teepCatalog(ctx context.Context) *computeservice.ComputeCatalogVersion {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	versions, err := computeservice.NewComputeCatalogStore(db, self.settings.Broker).Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		self.t.Fatalf("read the broker's catalog: %v", err)
	}
	return versions[0]
}

// What a call of usage costs at the prices catalog gives the seller's model.
func userTeepPrice(t testing.TB, catalog *computeservice.ComputeCatalogVersion, usage *computetest.FakeInferenceUsage) int64 {
	t.Helper()
	for _, model := range catalog.Answer.Models {
		if model.Provider == userTeeSlug && model.Model == userTeeModelPart {
			return (int64(usage.InputTokens-usage.CachedInputTokens)*model.InputNanoUsdPerMillion +
				int64(usage.CachedInputTokens)*model.CachedInputNanoUsdPerMillion + int64(usage.OutputTokens)*model.OutputNanoUsdPerMillion) / 1_000_000
		}
	}
	t.Fatalf("catalog %d does not list the seller's model", catalog.Version)
	return 0
}

// The models ur lists.
func (self *userTeePerson) teepListing(ctx context.Context) *sidecar.InferModelsListing {
	self.world.t.Helper()
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(self.ur(ctx, "models", "--json")), listing); err != nil {
		self.world.t.Fatal(err)
	}
	return listing
}

// Whether the seller refused its last request because the nonce was spent.
func (self *userTeeWorld) teepNonceSpent() bool {
	refusals := self.seller.service.Refusals()
	return 0 < len(refusals) && errors.Is(refusals[len(refusals)-1].Err, computetest.ErrFakeTeeNonce)
}
