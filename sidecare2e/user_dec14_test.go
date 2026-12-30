//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-14 (QD-1788, QD-1792, QD-1794): three rules that are off until every release reads them, or that nobody but the
// operator sees. QD-1788 let a seller's load hints weigh the draw up to a ratio of two, one by default. Q-TEE-3 has
// since taken the hints out of the draw (DESIGN-COMPUTE §6.6.1), so no machine passes the bound of ratio one, which is
// also within that of two, whatever its seller or the broker says.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// How many runs are drawn under each set of hints: enough that a draw at twice the weight passes its bound.
const userDec14RunCount = 400

// See INTEGRATION.md, DEC-14.
func TestE2eUserDec14(t *testing.T) {
	// far past what a busy host adds to a call, so the device's own times always show which machine answers first
	const slowFirstToken = time.Second
	machines := userTeeMachines(6)
	favored := machines[4]
	for _, machine := range machines {
		if machine != favored {
			machine.LoadHintMilli, machine.FirstToken = math.MaxUint32, slowFirstToken
		}
	}
	// the seller says one machine is idle and every other full. It answers first too, so it wins the pairs it is in.
	var closing *caseClose
	const marker = "the operator's staging-only name"
	runUserTeeCaseOf(t, "DEC-14", &userTeeWorldArgs{Instances: machines, GpuModel: "b200", Evidence: userTeeGpuEvidence(t), FirstTokenP95: time.Millisecond, FirstTokenWaits: true, PendingAudits: true, Close: func(made *caseClose) {
		closing = made
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.settings.Privacy.UnshownKindReasons[marker] = "no output may show it, and each refusal is held to naming its line alone"
		closing.Screens().Says(userTeeLaptop, userTeeView, "The first takes it.", "A third machine takes it.", "Under the new policy.")
	}}, func(ctx context.Context, world *userTeeWorld) {
		dana := world.addPerson(ctx, "user-dec-14-dana")
		gateway := dana.openGateway(ctx)
		defer gateway.close()

		// 1. The hints as far apart as the wire can carry them, first as the seller gives them, one machine idle and every
		// other full, then the other way round. The broker reads no hint of this seller's today, so its answer to the
		// device says them.
		hint := func(ofFavored, ofOthers uint32) {
			world.ingress.setNarrow(func(answer *protocol.InferPrepareAnswer) {
				for _, instance := range answer.Instances {
					instance.LoadHintMilli = ofOthers
					if instance.InstanceId == favored.Id {
						instance.LoadHintMilli = ofFavored
					}
				}
			})
		}
		hint(0, math.MaxUint32)
		// the refusals first, before the many runs' records stand in line before theirs
		checkUserDec14Refusals(ctx, world, dana, gateway, machines)
		world.reached("the refusals")
		runs := &userTeeRuns{person: dana, gateway: gateway, atOnce: userTeeCodexCount, seen: map[sidecar.Id]bool{}}
		for _, pair := range dana.pairs() {
			runs.seen[pair.RunId] = true
		}
		requireUserDec14Draws(ctx, world, runs, favored.Id, len(machines))
		world.cutAt(ctx, 0, 1, dana)
		hint(math.MaxUint32, 0)
		requireUserDec14Draws(ctx, world, runs, favored.Id, len(machines))
		world.ingress.setNarrow(nil)
		world.reached("the draws")

		// 2. and 3. The policy the next sitting would sign, held to the operator's registry and to its readers. The seller's
		// machines have GPUs by then, as the pipeline asks of what it signs, and its text says what is true of them and, as
		// those of the direct provider and the enclaves do, that its external audit is pending.
		world.listSoundGpuMachines("sitting")
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			provider := policy.Provider(world.seller.service.Slug())
			provider.Profiles = slices.DeleteFunc(provider.Profiles, func(profile *sidecar.ComputePolicyProfile) bool { return profile.GpuCount == 0 })
			text := policy.Disclosure(userTeeDisclosure).English()
			text.Exposed = append(text.Exposed, userTeeGpuDriverLine, userTeeGpuSharedLine, sidecar.ComputePolicyExternalAuditLine)
		})
		operator := newUserDec14Operator(world)
		closing.Plant(closing.currentCapture(), marker, operator.marker)
		operator.checkMarker()
		signed := operator.checkTransport()
		world.publishSigned(signed)
		dana.fetchPolicy(ctx)
		plantUserTee("answer", "Under the new policy.")
		world.script("Under the new policy.")
		agent := dana.newAgent("after-the-sitting", userTeeModel, sidecar.HarnessHedgeOff)
		requireUserTeeServedBy(world.t, agent.prompt(ctx, "Run this errand."), agent.requirePair().First.InstanceId)
		calls := world.seller.service.Calls()
		if served := calls[len(calls)-1]; served.InstanceId != agent.requirePair().First.InstanceId || served.Err != nil {
			world.t.Fatalf("the call under the signed policy was served by %s: %v", served.InstanceId, served.Err)
		}

		world.requireScriptSpent(0)
		// the broker's recovery comes round to the refused calls
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"DEC-14 marker": operator.marker, "DEC-14 prompt": "Run this errand.", "DEC-14 answer": "Under the new policy."})
	})
}

// Short runs under the hints as they stand. Every machine was drawn for its even share of them and no more, the favored
// one too.
func requireUserDec14Draws(ctx context.Context, world *userTeeWorld, runs *userTeeRuns, favoredId string, machineCount int) {
	t := world.t
	t.Helper()
	runs.reset()
	runs.codex(ctx, userDec14RunCount)
	runs.requireShares(favoredId, userDec14RunCount, machineCount)
	drawn := map[string]int{}
	for _, pair := range runs.pairs {
		drawn[pair.First.InstanceId] += 1
		drawn[pair.Second.InstanceId] += 1
	}
	share := 2 / float64(machineCount)
	// as far under the share as userTeeShareMax is over it
	least := userDec14RunCount - userTeeShareMax(userDec14RunCount, 1-share)
	for instanceId, count := range drawn {
		if count < least {
			t.Fatalf("machine %s was drawn for %d of %d runs, wanted at least %d", instanceId, count, userDec14RunCount, least)
		}
	}
	t.Logf("of %d runs under the hints each machine was drawn for %v", userDec14RunCount, drawn)
}

// A machine that answers 429 is not asked again for the same call, whatever the hints say of it.
func checkUserDec14Refusals(ctx context.Context, world *userTeeWorld, dana *userTeePerson, gateway *userTeeGateway, machines []*computetest.FakeTeeInstanceArgs) {
	t := world.t
	t.Helper()
	service := world.seller.service
	// the machines that refused since base, in order
	refused := func(base int) []string {
		t.Helper()
		named := []string{}
		for _, refusal := range service.Refusals()[base:] {
			index := slices.IndexFunc(machines, func(machine *computetest.FakeTeeInstanceArgs) bool {
				return strings.Contains(refusal.Reason, strconv.Quote(machine.Id))
			})
			if refusal.Status != http.StatusTooManyRequests || !errors.Is(refusal.Err, computetest.ErrFakeTeeCapacity) || index < 0 {
				t.Fatalf("the seller refused with %d %s", refusal.Status, refusal.Reason)
			}
			named = append(named, machines[index].Id)
		}
		return named
	}

	agent := dana.newAgent("moved", userTeeModel, sidecar.HarnessHedgeOff)
	plantUserTee("answer", "The first takes it.")
	world.script("The first takes it.")
	requireUserTeeServedBy(t, agent.prompt(ctx, "Run this errand."), agent.requirePair().First.InstanceId)
	pair := agent.requirePair()
	for _, target := range []sidecar.InferTeeTargetForTest{pair.First, pair.Second} {
		service.Instance(target.InstanceId).SetCapacity(-1)
	}
	base := len(service.Refusals())
	plantUserTee("answer", "A third machine takes it.")
	world.script("A third machine takes it.")
	turn := agent.prompt(ctx, "And one more.")
	if got, want := refused(base), []string{pair.First.InstanceId, pair.Second.InstanceId}; !slices.Equal(got, want) {
		t.Fatalf("the run's machines refused in the order %v, want %v", got, want)
	}
	moved, ok := dana.pair(agent.runId)
	if !ok || slices.Contains([]string{pair.First.InstanceId, pair.Second.InstanceId}, moved.First.InstanceId) {
		t.Fatalf("two refusals moved the run from %+v to %+v", pair, moved)
	}
	requireUserTeeServedBy(t, turn, moved.First.InstanceId)

	// Dana's other device reads the run's two answers in her record, and no call for a refusal.
	calls := dana.modelCalls(ctx)
	if len(calls) != 2 || calls[0].runId != agent.runId || calls[1].runId != agent.runId {
		t.Fatalf("the record holds %d calls, wanted the run's two: %s", len(calls), dana.recordState())
	}

	// Every machine full: each call asks as many as it may, no one twice, and then says there is no room.
	for _, machine := range machines {
		service.Instance(machine.Id).SetCapacity(-1)
	}
	tries := 1 + sidecar.DefaultInferSettings().Tee.CapacityMoveCount
	for range 6 {
		base := len(service.Refusals())
		token, exit := gateway.codex(ctx)
		status, answer, err := gateway.call(ctx, token, "Run one errand.", "")
		exit()
		if err != nil || status != http.StatusServiceUnavailable || !strings.Contains(answer, string(sidecar.InferErrorCapacity)) {
			t.Fatalf("a call to machines with no room answered %d %s, %v", status, answer, err)
		}
		asked := refused(base)
		if distinct := slices.Compact(slices.Sorted(slices.Values(asked))); len(asked) != tries || len(distinct) != tries {
			t.Fatalf("one call asked %v, want %d machines once each", asked, tries)
		}
	}
	for _, machine := range machines {
		service.Instance(machine.Id).SetCapacity(0)
	}
}

// The operator at a sitting: the registry of what only staging may say, and the policy that is to be signed.
type userDec14Operator struct {
	world *userTeeWorld
	// The registry's second line, which no output may show.
	marker   string
	registry []string
	// Every name the fixture's policy shows, approved as a recorded agreement would.
	release *sidecar.ComputePolicyProductionRelease
	// The policy in force, whose seller carries its transport descriptor.
	policy *sidecar.ComputePolicy
}

// The operator with a registry of three names and a release that approves every name the fixture's policy shows.
func newUserDec14Operator(world *userTeeWorld) *userDec14Operator {
	self := &userDec14Operator{world: world, marker: "Heron Fixture " + sidecar.NewId().String()[:8], policy: world.verified.Load()}
	self.registry = []string{"Alder Fixture Name", self.marker, "Cedar Fixture Name"}
	names := []string{}
	for _, provider := range self.policy.Providers {
		names = append(names, provider.Id)
	}
	for _, provider := range self.policy.Direct.Providers {
		names = append(names, provider.Slug)
	}
	for _, disclosure := range self.policy.Disclosures {
		_, slug, _ := strings.Cut(disclosure.Id, ":")
		names = append(names, slug)
	}
	self.release = &sidecar.ComputePolicyProductionRelease{
		DenyIdentifiers: self.registry, ApprovedIdentities: names,
		ExternalAuditPassed: sidecar.ComputePolicyExternalAuditPassed, EnclaveAuditPassed: sidecar.ComputePolicyEnclaveAuditPassed,
	}
	return self
}

// The production pipeline's builder. The fixture's vendor floors are newer than the oldest release too, so their
// setting is on in each and the transport's alone differs.
func (self *userDec14Operator) builder(transport bool) *sidecar.ComputePolicyBuilder {
	settings := sidecar.DefaultComputePolicyBuildSettings()
	settings.SellerPolicySignable, settings.TeeTransportSignable = true, transport
	return sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{Settings: settings, ProductionRelease: self.release, Clock: self.world.fakePolicy.Clock()})
}

// text with its letters and digits alone, in lower case, so the marker is found however it is written.
func userDec14Plain(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, text)
}

// Requires err to be the refusal want, which says where the marker is and nothing of what it is.
func (self *userDec14Operator) requireNamed(name string, err error, want string) {
	t := self.world.t
	t.Helper()
	if err == nil {
		t.Errorf("%s was accepted", name)
		return
	}
	if strings.Contains(userDec14Plain(err.Error()), userDec14Plain(self.marker)) {
		t.Errorf("the refusal of %s shows the marker", name)
		return
	}
	if !strings.HasSuffix(err.Error(), want) {
		t.Errorf("%s was refused with %v, want %q", name, err, want)
	}
}

// 2. The registry's marker, in a policy's text and in a release's strings.
func (self *userDec14Operator) checkMarker() {
	t := self.world.t
	t.Helper()
	builder := self.builder(true)
	built, err := builder.Build(&sidecar.ComputePolicyBuildArgs{Previous: self.policy})
	if err != nil {
		t.Fatalf("reissue the fixture's policy: %v", err)
	}
	if _, err := builder.CheckSignable(built.Document); err != nil {
		t.Fatalf("a policy without the marker: %v", err)
	}
	words := strings.Fields(self.marker)
	fields := []struct {
		name string
		text string
		put  func(policy *sidecar.ComputePolicy, text string)
	}{
		{name: "a disclosure's summary in other case", text: "Synthetic text about " + strings.ToUpper(self.marker) + " machines.",
			put: func(policy *sidecar.ComputePolicy, text string) { policy.Disclosures[0].Locales[0].Summary = text }},
		{name: "a line of what could be exposed, with other separators", text: "Named " + strings.Join(words, "_-_") + ".",
			put: func(policy *sidecar.ComputePolicy, text string) {
				exposed := policy.Disclosures[2].Locales[0]
				exposed.Exposed = append(exposed.Exposed, text)
			}},
		{name: "a model's alias with an invisible character", text: strings.Join(words, "-")[:3] + "\u200b" + strings.Join(words, "-")[3:],
			put: func(policy *sidecar.ComputePolicy, text string) {
				model := policy.Direct.Providers[0].Models[0]
				model.Aliases = append(model.Aliases, text)
			}},
	}
	for _, field := range fields {
		policy := &sidecar.ComputePolicy{}
		if err := json.Unmarshal(built.Document, policy); err != nil {
			t.Fatal(err)
		}
		field.put(policy, field.text)
		document, err := self.world.fakePolicy.Document(policy)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(field.text)
		if err != nil {
			t.Fatal(err)
		}
		at := bytes.Index(document, encoded)
		if at < 0 {
			t.Fatalf("the document does not hold %s", field.name)
		}
		want := fmt.Sprintf("a production policy field ending at byte %d holds the staging-only identifier on registry line 2", at+len(encoded))
		for check, run := range map[string]func([]byte) (*sidecar.ComputePolicy, error){"signing": builder.CheckSignable, "publishing": builder.CheckProductionRelease} {
			refused, err := run(document)
			if refused != nil || !sidecar.IsComputePolicyProductionDenyText(err) || !errors.Is(err, sidecar.ErrComputePolicyBuildRefused) {
				t.Errorf("%s took %s", check, field.name)
			}
			self.requireNamed(field.name+" at "+check, err, want)
		}
	}

	// The release's corpus, one string a line, through the list `sidecarctl compute policy scan-corpus` holds it to.
	list, err := sidecar.NewComputePolicyProductionDenyList(self.registry)
	if err != nil {
		t.Fatal("the registry was refused")
	}
	corpus := []string{"Open settings", "The file could not be read: %s", "alder", "https://help.example/" + strings.ToLower(strings.Join(words, "-")) + "?from=app", "Fixture name"}
	matched := []int{}
	for i, text := range corpus {
		if err := list.CheckReleaseText(text); err != nil {
			matched = append(matched, i+1)
			self.requireNamed(fmt.Sprintf("corpus line %d", i+1), err, "a release string holds the staging-only identifier on registry line 2")
		}
	}
	if !slices.Equal(matched, []int{4}) {
		t.Errorf("the corpus was refused on the lines %v, want its fourth alone", matched)
	}
	// a registry that is itself wrong names its lines only
	_, err = sidecar.NewComputePolicyProductionDenyList(append(slices.Clone(self.registry), strings.Join(words, "_")))
	if !sidecar.IsComputePolicyProductionDenyConfig(err) {
		t.Error("a registry with the marker twice was accepted")
	}
	self.requireNamed("a registry with the marker twice", err, "registry line 4 repeats line 2 once folded")
}

// 3. A sitting signs a policy whose seller carries a transport descriptor, since every release reads one (lead's decision
// 1248), and with the setting off it is neither built nor signed. The policy that is signed is the answer.
func (self *userDec14Operator) checkTransport() *computetest.FakeSignedPolicy {
	t := self.world.t
	t.Helper()
	guarded, enabled := self.builder(false), self.builder(true)
	if !sidecar.DefaultComputePolicyBuildSettings().TeeTransportSignable {
		t.Fatal("a sitting signs no transport descriptor by default")
	}
	slug := self.world.seller.service.Slug()
	transport := self.policy.Provider(slug).Transport
	if transport == nil {
		t.Fatalf("the fixture's %s carries no transport", slug)
	}
	built, err := enabled.Build(&sidecar.ComputePolicyBuildArgs{Previous: self.policy})
	if err != nil {
		t.Fatalf("build with the setting on: %v", err)
	}
	reissued, buildErr := guarded.Build(&sidecar.ComputePolicyBuildArgs{Previous: self.policy})
	signable, signErr := guarded.CheckSignable(built.Document)
	if reissued != nil || signable != nil {
		t.Error("a refused policy was answered")
	}
	want := fmt.Sprintf("provider %s carries transport before every release in use reads it (TeeTransportSignable)", slug)
	for name, err := range map[string]error{"building": buildErr, "signing": signErr} {
		self.requireNamed(name+" a policy with a transport descriptor", err, want)
		if err == nil {
			continue
		}
		for _, text := range append([]string{transport.Evidence.Host, transport.Evidence.Path, transport.InstanceList.Host, transport.InstanceList.Path,
			transport.Invoke.Host, transport.Invoke.Path, transport.Envelope}, transport.InvokeHeaders...) {
			if strings.Contains(err.Error(), text) {
				t.Errorf("the refusal at %s shows the descriptor's %q", name, text)
			}
		}
	}
	// the same policy without the descriptor needs no setting
	plain := &sidecar.ComputePolicy{}
	if err := json.Unmarshal(built.Document, plain); err != nil {
		t.Fatal(err)
	}
	for _, provider := range plain.Providers {
		provider.Transport = nil
	}
	without, err := guarded.Build(&sidecar.ComputePolicyBuildArgs{Previous: plain})
	if err == nil {
		_, err = guarded.CheckSignable(without.Document)
	}
	if err != nil {
		t.Errorf("a policy without a descriptor: %v", err)
	}

	policy, err := enabled.CheckSignable(built.Document)
	if err != nil {
		t.Fatalf("sign with the setting on: %v", err)
	}
	signature, err := self.world.fakePolicy.SignBytes(built.Document, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	return &computetest.FakeSignedPolicy{Version: policy.Version, Policy: policy, Document: built.Document, Signature: signature, Signer: computetest.FakePolicySignerPolicy}
}
