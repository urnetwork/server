//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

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
	"slices"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	enclaveFixtureDisclosureId = "enclave:reference"
	enclaveFixtureShape        = "fixture-cpu"
	enclaveFixtureImage        = "computetest-1"
	enclaveFixturePrice        = 120_000_000
)

var errEnclaveFixtureReplyLost = errors.New("the fixture lost the provider create reply")

// The hosted ENC-1 slice exercises paid balance, signed disclosure, kind-19
// approval and the persisted approval receipt. The fixture is the kind-19
// effect and its provider. The stock C3 route remains closed throughout.
func TestE2eEnc1FakeProviderApprovalBoundary(t *testing.T) {
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		registry := newEnclaveFixtureDisclosure(t, world)
		publishEnclaveFixtureCatalog(ctx, world)

		launches := []*enclaveFixtureLaunch{
			{name: "dana", enclaveId: sidecar.NewId(), vmId: "fixture-dana-vm", loseReply: true},
			{name: "lee", enclaveId: sidecar.NewId(), vmId: "fixture-lee-vm", bootTimeout: true},
		}
		var scripts []computetest.FakeEnclaveVmScript
		for _, launch := range launches {
			scripts = append(scripts, launch.vmScript())
		}
		fake := computetest.NewFakeScriptedEnclaveProvider(computetest.FakeScriptedEnclaveProviderArgs{
			Clock: world.clock, Scripts: scripts,
		})
		provider := computeservice.NewReferenceProvider(fake)
		for _, launch := range launches {
			launch.approve(ctx, world, registry, provider)
			launch.checkBrokerBoundary(ctx, world)
		}
		if launches[0].approvalId == launches[1].approvalId || launches[0].approval.networkId == launches[1].approval.networkId {
			t.Fatal("the sponsors did not acquire separate approval and ledger identities")
		}
		if calls := fake.Calls(); len(calls) != 0 {
			t.Fatalf("the provider received %d calls before an authorized effect", len(calls))
		}
		if err := launches[0].approval.approver.Sidecar().CloseAndWait(ctx); err != nil {
			t.Fatalf("take Dana's phone offline after publishing its decision: %v", err)
		}

		var calls sync.WaitGroup
		for _, launch := range launches {
			calls.Go(func() {
				launch.spendErr = launch.approval.requester.Sidecar().Authorize(ctx, launch.action, nil)
			})
		}
		calls.Wait()
		for _, launch := range launches {
			outcome := launch.action.Outcome
			if launch.spendErr != nil || outcome == nil {
				t.Fatalf("%s's approved create did not reach the effect: %v", launch.name, launch.spendErr)
			}
			if launch.loseReply {
				if outcome.State != sidecar.ApprovalOutcomeUncertain || !errors.Is(outcome.Err, errEnclaveFixtureReplyLost) {
					t.Fatalf("the provider replied ambiguously but Dana's outcome was %+v", outcome)
				}
				launch.recover(ctx, world)
			}
			if outcome := launch.action.Outcome; outcome.State != sidecar.ApprovalOutcomeDone || !bytes.Equal(outcome.EffectRef, []byte(launch.vmId)) {
				t.Fatalf("%s's completed receipt: %+v", launch.name, outcome)
			}
			launch.finishVM(ctx, t, provider)
		}
		for _, launch := range launches {
			launch.checkCalls(t, fake)
		}
		if got, want := len(fake.Calls()), 4*len(launches); got != want {
			t.Fatalf("provider received %d calls, want %d for two independent launches", got, want)
		}

		block := world.Block(worldBlockComputeLedger)
		generation := block.RunCount()
		if err := world.Restart(worldBlockComputeLedger); err != nil || block.RunCount() != generation+1 {
			t.Fatalf("restart the broker over the purchased balances: %v", err)
		}
		for _, launch := range launches {
			launch.checkBrokerBoundary(ctx, world)
			launch.checkPaidBalance(ctx, world)
		}
	})
}

// The fixture policy store runs the real verifier with its test release key.
// The same verifier in the production namespace must refuse a staging policy.
func newEnclaveFixtureDisclosure(t testing.TB, world *computeLedgerStripeFixture) *sidecar.ComputeDisclosureRegistry {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Seed: t.Name(), Clock: world.clock})
	if err != nil {
		t.Fatal(err)
	}
	policy := release.NewPolicy(1)
	policy.Disclosures = append(policy.Disclosures, release.Disclosure(enclaveFixtureDisclosureId, 1, world.clock.Now()))
	signed, err := release.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	device, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed})
	if err != nil {
		t.Fatal(err)
	}
	staging, err := release.Sign(policy, computetest.FakePolicySignerStaging)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := device.Verifier.Verify(staging.Document, staging.Signature, world.clock.Now()); !errors.Is(err, sidecar.ErrComputePolicyRefused) {
		t.Fatalf("the production policy verifier accepted the staging fixture: %v", err)
	}
	registry, err := sidecar.NewComputeDisclosureRegistry(&sidecar.ComputeDisclosureRegistryArgs{Source: device.Store})
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

type enclaveFixtureDisclosureLines struct {
	registry *sidecar.ComputeDisclosureRegistry
}

func (self enclaveFixtureDisclosureLines) ApprovalDisclosureLine(id string) (string, error) {
	return self.registry.Line(id, "")
}

type enclaveFixtureLaunch struct {
	name, vmId             string
	enclaveId              sidecar.Id
	loseReply, bootTimeout bool

	approval   *computeBudgetApproval
	approvalId sidecar.Id
	purchased  *sidecar.ComputeLotRow
	stored     *sidecar.StoredCanonicalAction
	action     *sidecar.SidecarAction
	effect     *enclaveFixtureCreateEffect
	spendErr   error
}

func (self *enclaveFixtureLaunch) vmScript() computetest.FakeEnclaveVmScript {
	state := computeservice.ComputeVmRunning
	nonce := sha256.Sum256([]byte(self.vmId))
	evidence := computetest.FakeEnclaveVmStep{Operation: computetest.FakeEnclaveEvidence, Nonce: nonce[:]}
	if self.bootTimeout {
		state = computeservice.ComputeVmCreating
		evidence.Err = context.DeadlineExceeded
	} else {
		evidence.Evidence = &computeservice.ComputeEvidence{
			Scheme: sidecar.ComputePolicySchemeEnclave, Document: []byte("fixture evidence for " + self.vmId),
		}
	}
	return computetest.FakeEnclaveVmScript{
		Match: computetest.FakeEnclaveVmMatch{EnclaveId: self.enclaveId, Incarnation: 1, ShapeId: enclaveFixtureShape, ImageVersion: enclaveFixtureImage},
		Vm:    &computeservice.ComputeVm{VmId: self.vmId, State: computeservice.ComputeVmCreating},
		Steps: []computetest.FakeEnclaveVmStep{
			{Operation: computetest.FakeEnclaveStatus, Vm: &computeservice.ComputeVm{VmId: self.vmId, State: state}},
			evidence,
			{Operation: computetest.FakeEnclaveDelete},
		},
	}
}

func (self *enclaveFixtureLaunch) approve(ctx context.Context, world *computeLedgerStripeFixture, registry *sidecar.ComputeDisclosureRegistry, provider computeservice.ComputeProvider) {
	t := world.t
	t.Helper()
	network := world.addNetwork(ctx, self.name+"-enclave", 2, func(name string, settings *sidecar.SidecarSettings) {
		world.configureDevice(name, settings)
		world.configureStripeBuyer(name, settings)
	})
	buyer := world.client(network.Owner())
	pack := &sidecar.ComputeCheckoutArgs{Credits: 25}
	sessions := world.stripe.RequestCount("POST /v1/checkout/sessions")
	_, err := buyer.Checkout(ctx, pack)
	requireComputeRefusal(t, err, http.StatusConflict, sidecar.ComputeRefusalSalesClosed)
	if world.stripe.RequestCount("POST /v1/checkout/sessions") != sessions {
		t.Fatal("the closed checkout reached the synthetic payment processor")
	}
	computeledger.RegisterComputeSpendableService("enc1-"+self.name, computeLedgerStripeBuyer{networkId: sidecar.Id(network.NetworkId)})
	intent, lot := world.purchase(ctx, buyer, pack)
	world.checkCharge(intent, lot.AmountNanoUsd, 0)
	self.purchased = lot
	self.approval = newComputeBudgetApproval(ctx, world.computeLedgerWorld, network)
	laptop, phone := self.approval.requester.Sidecar(), self.approval.approver.Sidecar()
	if laptop.Identity().SidecarId == phone.Identity().SidecarId || self.approval.requester.MemberId != self.approval.approver.MemberId {
		t.Fatal("the sponsor needs two devices of one member")
	}
	line := acknowledgeEnclaveFixtureDisclosure(ctx, t, registry, laptop, phone)

	self.stored, err = laptop.SealActionDetail5(ctx, &protocol.CanonicalAction{
		Kind: uint32(sidecar.SidecarActionEnclaveCreate), Version: 5,
		EgressMode: uint32(bridge.BridgeEgressMode_BRIDGE_EGRESS_MODE_NONE),
		Enclave: &protocol.EnclaveFields{
			Shape: enclaveFixtureShape, Provider: string(provider.Id()),
			Label: string(sidecar.ComputeLabelAp), PricePerHour: enclaveFixturePrice,
		},
	}, &protocol.CanonicalActionDetail5{Name: self.name + "-workbench", Role: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := sidecar.CheckCanonicalActionForServer(self.stored); err != nil {
		t.Fatalf("check kind 19 for broker presentation: %v", err)
	}
	self.effect = &enclaveFixtureCreateEffect{
		canonical: self.stored.Bytes, provider: provider, loseReply: self.loseReply,
		spec: computeservice.ComputeVmSpec{EnclaveId: self.enclaveId, Incarnation: 1, ShapeId: enclaveFixtureShape, ImageVersion: enclaveFixtureImage},
	}
	self.action, err = sidecar.NewSidecarAction(self.stored, sidecar.SidecarRiskNormal, sidecar.SidecarRiskNormal, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	self.action.Effect = self.effect
	var pending *sidecar.ApprovalPendingError
	if err := laptop.Authorize(ctx, self.action, nil); !errors.As(err, &pending) {
		t.Fatalf("the enclave create should wait for a sponsor: %v", err)
	}
	self.approvalId = pending.ApprovalId
	if err := flushCaseRecord(ctx, self.approval.records[0]); err != nil {
		t.Fatal(err)
	}
	_, filed, err := self.approval.records[0].Approvals().VaultRequest(ctx, self.approvalId)
	if err != nil {
		t.Fatal(err)
	}
	verified := self.approval.approvals.WithDisclosureLines(enclaveFixtureDisclosureLines{registry: registry})
	items, err := verified.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	index := slices.IndexFunc(items, func(item *sidecar.SidecarRequestItem) bool { return item.ApprovalId == self.approvalId })
	if index < 0 {
		t.Fatalf("%s's phone did not see the approval request", self.name)
	}
	item := items[index]
	if item.RequestSha256 != filed.Sha256Hex() {
		t.Fatalf("%s's phone shows another request than the laptop filed", self.name)
	}
	if item.Render == nil || item.Render.Compute == nil || item.Render.Compute.DisclosureId != enclaveFixtureDisclosureId ||
		item.Render.Compute.Disclosure != line || !item.Render.Opened || !slices.Contains(item.Decisions, sidecar.SidecarDecisionApprove) {
		t.Fatalf("%s's phone did not show the signed disclosure and open the private create detail: %+v", self.name, item.Render)
	}
	decide := &sidecar.SidecarRequestDecision{Decision: sidecar.SidecarDecisionApprove, RequestSha256: item.RequestSha256}
	unverified := self.approval.approvals.WithDisclosureLines(nil)
	if err := unverified.Decide(ctx, self.approvalId, decide, sidecar.SidecarActConfirmed, nil); !errors.Is(err, sidecar.ErrApprovalUnshown) {
		t.Fatalf("approval without a verified provider disclosure: %v", err)
	}
	if err := verified.Decide(ctx, self.approvalId, decide, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve %s's create on the phone: %v", self.name, err)
	}
	if err := flushCaseRecord(ctx, self.approval.records[1]); err != nil {
		t.Fatal(err)
	}
	if err := self.approval.gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := laptop.Authorize(ctx, self.action, nil); !errors.Is(err, sidecar.ErrApprovalNoLookup) {
		t.Fatalf("the stock create effect lookup should remain unlinked: %v", err)
	}
	state, err := self.approval.ledger.State(self.approvalId)
	if err != nil || state == nil || len(state.Decisions) != 1 || len(state.Reserves) != 0 {
		t.Fatalf("the approved request did not retain one vote and zero uses before linking its fixture: %v", err)
	}
	t.Cleanup(laptop.RegisterEffectLookup(self.action.Kind, self.effect.lookup))
}

func acknowledgeEnclaveFixtureDisclosure(ctx context.Context, t testing.TB, registry *sidecar.ComputeDisclosureRegistry, laptop, phone *sidecar.Sidecar) string {
	t.Helper()
	acksFor := func(device *sidecar.Sidecar) *sidecar.ComputeDisclosureAcks {
		acks, err := sidecar.NewComputeDisclosureAcks(&sidecar.ComputeDisclosureAcksArgs{Registry: registry, Store: device.MemberHarnessConfig})
		if err != nil {
			t.Fatal(err)
		}
		return acks
	}
	check, err := sidecar.NewComputeDisclosureCheck(&sidecar.ComputeDisclosureCheckArgs{Registry: registry, Acks: acksFor(laptop)})
	if err != nil {
		t.Fatal(err)
	}
	if before, err := check.Check(ctx, enclaveFixtureDisclosureId); err != nil || before == nil || before.Covered || before.Scope != sidecar.ComputeDisclosureScopePerson {
		t.Fatalf("the laptop must wait for the sponsor to acknowledge the provider: %+v, %v", before, err)
	}
	disclosure, err := registry.Disclosure(enclaveFixtureDisclosureId)
	if err != nil {
		t.Fatal(err)
	}
	if err := acksFor(phone).Ack(ctx, &sidecar.ComputeDisclosureAckArgs{
		Id: enclaveFixtureDisclosureId, Version: disclosure.Version(), Origin: sidecar.SidecarActConfirmed,
	}); err != nil {
		t.Fatalf("acknowledge the verified disclosure on the phone: %v", err)
	}
	if after, err := check.Check(ctx, enclaveFixtureDisclosureId); err != nil || after == nil || !after.Covered || after.Acknowledged != disclosure.Version() {
		t.Fatalf("the laptop did not read the phone's durable acknowledgment: %+v, %v", after, err)
	}
	return disclosure.Text("").Summary
}

// A provider receipt kept independently of a device lifetime. The real
// approval gate controls the use and calls this fixture after reservation.
type enclaveFixtureCreateEffect struct {
	canonical []byte
	provider  computeservice.ComputeProvider
	spec      computeservice.ComputeVmSpec
	loseReply bool

	stateLock sync.Mutex
	key       []byte
	receipt   []byte
}

func (self *enclaveFixtureCreateEffect) Run(ctx context.Context, key []byte) ([]byte, error) {
	spend, ok := sidecar.ApprovalSpendFromContext(ctx)
	if !ok || len(spend.Decisions) != 1 || !bytes.Equal(spend.Action, self.canonical) {
		return nil, errors.New("fixture create requires the approved kind-19 action")
	}
	want := sidecar.ApprovalEffectKey(spend.ApprovalId, sidecar.ApprovalActionId(spend.ApprovalId, self.canonical))
	if !bytes.Equal(key, want[:]) {
		return nil, errors.New("fixture create received another use's effect key")
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if bytes.Equal(self.key, key) {
		return bytes.Clone(self.receipt), nil
	}
	vm, err := self.provider.CreateVm(ctx, &self.spec)
	if err != nil {
		return nil, err
	}
	self.key, self.receipt = bytes.Clone(key), []byte(vm.VmId)
	if self.loseReply {
		return nil, errEnclaveFixtureReplyLost
	}
	return bytes.Clone(self.receipt), nil
}

func (self *enclaveFixtureCreateEffect) lookup(_ context.Context, canonical []byte, key []byte) (*sidecar.SidecarOutcome, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if !bytes.Equal(canonical, self.canonical) || !bytes.Equal(key, self.key) {
		return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeUncertain}, nil
	}
	return &sidecar.SidecarOutcome{State: sidecar.ApprovalOutcomeDone, EffectRef: bytes.Clone(self.receipt)}, nil
}

func (self *enclaveFixtureLaunch) recover(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	device := self.approval.requester
	before := device.Sidecar()
	deviceId := before.Identity().SidecarId
	if err := device.Restart(ctx); err != nil {
		t.Fatalf("restart Dana's laptop after the lost reply: %v", err)
	}
	after := device.Sidecar()
	if after == before || after.Identity().SidecarId != deviceId {
		t.Fatal("the laptop restart did not reopen the same enrolled device")
	}
	record, err := after.Record()
	if err != nil {
		t.Fatal(err)
	}
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(device.Follower().Client(), evs); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(after.RegisterEffectLookup(self.action.Kind, self.effect.lookup))
	if _, err := world.InstallApprovalGate(ctx, device); err != nil {
		t.Fatalf("reconcile the kept create when the laptop restarts: %v", err)
	}
	ledger, err := after.ApprovalLedger()
	if err != nil {
		t.Fatal(err)
	}
	state, err := ledger.State(self.approvalId)
	actionId := self.stored.ActionId(self.approvalId)
	if err != nil || state == nil || len(state.Reserves) != 1 {
		t.Fatalf("the restart lost or duplicated the durable create reservation: %v", err)
	}
	if outcome := state.Outcome(actionId[:]); outcome == nil || outcome.State != sidecar.ApprovalOutcomeDone || !bytes.Equal(outcome.EffectRef, []byte(self.vmId)) {
		t.Fatalf("reconciliation did not commit the provider receipt: %+v", outcome)
	}
	self.action.Outcome = nil
	if err := after.Authorize(ctx, self.action, nil); err != nil || self.action.Outcome == nil {
		t.Fatalf("read the reconciled approval without Dana's phone: %v", err)
	}
}

func (self *enclaveFixtureLaunch) finishVM(ctx context.Context, t testing.TB, provider computeservice.ComputeProvider) {
	t.Helper()
	report, err := provider.VmStatus(ctx, self.vmId)
	if err != nil {
		t.Fatalf("read %s's fixture VM status: %v", self.name, err)
	}
	want := computeservice.ComputeVmRunning
	if self.bootTimeout {
		want = computeservice.ComputeVmCreating
	}
	if report == nil || report.State != want || report.VmId != self.vmId || report.ReadTime.IsZero() {
		t.Fatalf("%s's fixture VM status: %+v, want %d", self.name, report, want)
	}
	nonce := sha256.Sum256([]byte(self.vmId))
	evidence, err := provider.VmEvidence(ctx, self.vmId, nonce[:])
	if self.bootTimeout {
		if !errors.Is(err, context.DeadlineExceeded) || evidence != nil {
			t.Fatalf("the unbooted fixture VM should time out without evidence: %+v, %v", evidence, err)
		}
	} else if err != nil || evidence == nil || evidence.Scheme != sidecar.ComputePolicySchemeEnclave || !bytes.Equal(evidence.Document, []byte("fixture evidence for "+self.vmId)) {
		t.Fatalf("read %s's opaque fixture evidence: %v", self.name, err)
	}
	if err := provider.DeleteVm(ctx, self.vmId); err != nil {
		t.Fatalf("tear down %s's fixture VM: %v", self.name, err)
	}
}

func (self *enclaveFixtureLaunch) checkCalls(t testing.TB, fake *computetest.FakeScriptedEnclaveProvider) {
	t.Helper()
	want := []computetest.FakeEnclaveOperation{
		computetest.FakeEnclaveCreate, computetest.FakeEnclaveStatus, computetest.FakeEnclaveEvidence, computetest.FakeEnclaveDelete,
	}
	var got []computetest.FakeEnclaveOperation
	for _, call := range fake.Calls() {
		if call.VmId == self.vmId {
			var wantErr error
			if self.bootTimeout && call.Operation == computetest.FakeEnclaveEvidence {
				wantErr = context.DeadlineExceeded
			}
			if !errors.Is(call.Err, wantErr) ||
				(call.Operation == computetest.FakeEnclaveCreate && (call.Match.EnclaveId != self.enclaveId || call.Match.Incarnation != 1)) {
				t.Fatalf("%s's provider call did not use its authorized incarnation: %+v", self.name, call)
			}
			got = append(got, call.Operation)
		}
	}
	if !slices.Equal(want, got) {
		t.Fatalf("%s's provider trace after replay and teardown: %v, want %v", self.name, got, want)
	}
}

func publishEnclaveFixtureCatalog(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	catalog := computeservice.NewComputeCatalogStore(db, nil)
	now := world.clock.Now()
	if err := catalog.Publish(ctx, &computeservice.ComputeCatalogVersion{
		Version: 1, PublishedTime: now, ExposureTime: now,
		Answer: &protocol.InferCatalogAnswer{Version: 1, PublishedMs: now.UnixMilli()},
	}); err != nil {
		t.Fatalf("publish the control catalog for the broker authentication check: %v", err)
	}
}

func (self *enclaveFixtureLaunch) checkBrokerBoundary(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	device := self.approval.requester
	pin := device.Follower().Client().Pin()
	if err := world.T3().SyncGates(ctx, device.Network.NetworkId, pin.GetVersion()); err != nil {
		t.Fatalf("wait for %s's verified network state on the broker generation: %v", self.name, err)
	}
	status, catalog := world.catalog(ctx, device, worldBlockComputeLedger)
	if status != http.StatusOK || catalog.GetVersion() != 1 {
		t.Fatalf("%s's authenticated broker control returned HTTP %d", self.name, status)
	}
	target := world.origin + "/v1/enclaves"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := device.Sidecar().ServiceToken(ctx, world.t3.Api().ServiceOrigin(worldBlockComputeLedger), nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := device.Sidecar().DpopSigner()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(token))
	proof, err := signer(request.Method, target, base64.RawURLEncoding.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("DPoP", proof)
	key := sidecar.ApprovalEffectKey(self.approvalId, self.stored.ActionId(self.approvalId))
	request.Header.Set("Idempotency-Key", base64.RawURLEncoding.EncodeToString(key[:]))
	response, err := world.apiClient().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var refusal struct {
		Code computeservice.ComputeRefusalCode `json:"code"`
	}
	err = json.NewDecoder(io.LimitReader(response.Body, 1<<14)).Decode(&refusal)
	if err != nil || response.StatusCode != http.StatusServiceUnavailable || refusal.Code != computeservice.ComputeRefusalUnavailable || response.Header.Get("Retry-After") == "" {
		t.Fatalf("%s's stock create route returned HTTP %d %s: %v", self.name, response.StatusCode, refusal.Code, err)
	}
}

func (self *enclaveFixtureLaunch) checkPaidBalance(ctx context.Context, world *computeLedgerStripeFixture) {
	t := world.t
	t.Helper()
	client := world.client(self.approval.requester)
	amount := self.purchased.AmountNanoUsd
	balance, err := client.Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != amount || balance.AvailableNanoUsd != amount || balance.HeldNanoUsd != 0 {
		t.Fatalf("%s's paid balance after fixture create, cleanup, and broker restart: %+v, %v", self.name, balance, err)
	}
	statement, err := client.Statement(ctx, self.purchased.CreateTime.Format("2006-01"))
	if err != nil || statement == nil || len(statement.Rows) != 0 || len(statement.Lots) != 1 ||
		statement.Lots[0].LotId != self.purchased.LotId || statement.Lots[0].RemainingNanoUsd != amount {
		t.Fatalf("%s's statement did not retain just its own paid lot and zero charges: %+v, %v", self.name, statement, err)
	}
}
