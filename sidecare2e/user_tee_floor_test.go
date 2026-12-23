//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-10: the CPU states a device refuses before it seals anything, by the check that refuses each.
package sidecare2e

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/fault"
)

// The numbers of Intel's collateral the case stands on: what the policy asks for, and the one before it, which PCS still
// served by default when Intel published it.
const (
	userTeeFloorEvaluation    = 22
	userTeeFloorOldEvaluation = 20
)

// The seller's machines in one state: names the machines listed from here on, one sound and two in it, each on a chip
// nobody has read before, so neither the device nor the broker's cache holds anything of theirs.
func (self *userTeeWorld) listFloorMachines(name string, faults ...computetest.FakeTeeFault) {
	self.t.Helper()
	service := self.seller.service
	listed := service.Instances(userTeeModelId)
	for index := range 3 {
		instance, err := service.AddInstance(userTeeModelId, &computetest.FakeTeeInstanceArgs{Id: fmt.Sprintf("%s-%d", name, index), Region: userTeeRegion})
		if err != nil {
			self.t.Fatal(err)
		}
		if 0 < index && 0 < len(faults) {
			if err := instance.SetFaults(&computetest.FakeTeeInstanceFaults{Cpu: faults}); err != nil {
				self.t.Fatal(err)
			}
		}
	}
	for _, instance := range listed {
		instance.Withdraw()
	}
}

// The device's own way out to the CPU vendors.
type userTeeVendorRoute struct{ net *computetest.FakeEvidenceNet }

// See sidecar.ServiceEgressDialer.
func (self userTeeVendorRoute) Session(_ context.Context, args *sidecar.ServiceEgressDialArgs) (sidecar.ServiceEgressDialSession, error) {
	if args.Egress != sidecar.AclComputeEgressAuto {
		return nil, sidecar.ErrServiceEgressUnavailable
	}
	return self, nil
}

// See sidecar.ServiceEgressDialSession.
func (self userTeeVendorRoute) Exit() (sidecar.Id, string) { return sidecar.Id{}, "" }

// See sidecar.ServiceEgressDialSession.
func (self userTeeVendorRoute) Resolve(ctx context.Context, host string) ([]netip.Addr, error) {
	return self.net.Resolve(ctx, host)
}

// See sidecar.ServiceEgressDialSession.
func (self userTeeVendorRoute) DialPinned(ctx context.Context, _ string, port uint16, addrs []netip.Addr) (net.Conn, error) {
	if len(addrs) == 0 {
		return nil, sidecar.ErrServiceEgressUnavailable
	}
	return self.net.Dial(ctx, netip.AddrPortFrom(addrs[0], port))
}

// See sidecar.ServiceEgressDialSession.
func (self userTeeVendorRoute) Close() error { return nil }

// How often a device looked up Intel's host for a fetch of its own, and how many requests Intel answered in all. The
// broker's cache reaches Intel without a lookup.
func (self *userTeeWorld) intelFetches() (int, int) {
	self.t.Helper()
	base, err := url.Parse(self.seller.evidence.AttestSettings().CollateralIntelPcsUrl)
	if err != nil {
		self.t.Fatal(err)
	}
	own, answered := 0, 0
	for _, call := range self.seller.net.Calls() {
		if call.Lookup && call.Host == base.Hostname() {
			own += 1
		}
	}
	for _, request := range self.seller.evidence.Requests() {
		if request.Host != base.Hostname() {
			continue
		}
		answered += 1
		// a TCB evaluation is asked for early, before it is Intel's default
		if (strings.HasSuffix(request.Path, "/tcb") || strings.HasSuffix(request.Path, "/qe/identity")) && !strings.Contains(request.RawQuery, "update=early") {
			self.t.Fatalf("Intel was asked for %s?%s, not its early collateral", request.Path, request.RawQuery)
		}
	}
	return own, answered
}

// See INTEGRATION.md, TEE-10: the TDX states, which a TEE seller's machines are in.
func TestE2eUserTee10(t *testing.T) {
	evidence := computetest.DefaultFakeTeeEvidenceSettings()
	evidence.TcbEvaluationDataNumber, evidence.LowTcbEvaluationDataNumber = userTeeFloorEvaluation, userTeeFloorOldEvaluation
	runUserTeeCase(t, 10, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true, Evidence: evidence, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		// each refusal names the check it failed
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: three errands.", string(sidecar.InferErrorTeeUnverified),
			sidecar.AttestTeeCheckCollateral, sidecar.AttestTeeCheckTcb, sidecar.AttestTeeCheckTdAttributes, sidecar.AttestTeeCheckMeasurement)
	}}, func(ctx context.Context, world *userTeeWorld) {
		floor := func(policy *sidecar.ComputePolicy) {
			policy.Tcb.Tdx.MinTcbEvaluationDataNumber = userTeeFloorEvaluation
		}
		world.publishPolicy(floor)
		dana := world.addPerson(ctx, "user-tee-10-dana")
		if err := dana.running.InstallAttestCollateralEgressForTest(userTeeVendorRoute{net: world.seller.net}, world.seller.net.RootCAs()); err != nil {
			world.t.Fatal(err)
		}
		// TEE only is on, so what her machines are refused for is the end of it: the seller outside a TEE is no way round it.
		if err := dana.app.Models().SetSettings(`{"tee_only":true}`); err != nil {
			world.t.Fatal(err)
		}
		dana.requireUnavailable(ctx, userPolicyTeeOnlyText, directFixtureModel)
		dana.requireInferRefused(ctx, directFixtureModel, sidecar.InferErrorModelRefused, userPolicyTeeOnlyText)
		dana.newAgent("errands", userTeeModel, sidecar.HarnessHedgeOff).
			requireServed(ctx, "Juniper canary: list the errands.", "Maple canary: three errands.", userTeeRegion)
		if own, answered := world.intelFetches(); own != 0 || answered == 0 {
			world.t.Fatalf("with a fresh cache her device asked Intel itself %d times, and Intel answered %d", own, answered)
		}
		world.cutAt(ctx, 0, 3, dana)

		// Step 1: each state on two of the three machines listed. One sound machine is too few, and no other seller is
		// tried. Each run is a new one: a run under way keeps the machine it last verified, which is gone here.
		for _, state := range []struct {
			state computetest.FakeTeeFault
			check string
		}{
			{state: computetest.FakeTeeFaultTcbEvaluationLow, check: sidecar.AttestTeeCheckCollateral},
			{state: computetest.FakeTeeFaultTdRelaunchAdvised, check: sidecar.AttestTeeCheckTcb},
			{state: computetest.FakeTeeFaultConfigurationAndSwHardening, check: sidecar.AttestTeeCheckTcb},
			{state: computetest.FakeTeeFaultOutOfDateConfiguration, check: sidecar.AttestTeeCheckTcb},
			{state: computetest.FakeTeeFaultTdProfiling, check: sidecar.AttestTeeCheckTdAttributes},
			{state: computetest.FakeTeeFaultTdMigratable, check: sidecar.AttestTeeCheckTdAttributes},
			{state: computetest.FakeTeeFaultServiceTd, check: sidecar.AttestTeeCheckMeasurement},
		} {
			name := strings.ReplaceAll(string(state.state), "_", "-")
			world.listFloorMachines(name, state.state)
			elsewhere := len(world.provider.Calls())
			refusal := fmt.Sprintf("verified 1 of 3 independently listed TEE instances, need 2 (%s)", state.check)
			dana.newAgent(name, userTeeModel, sidecar.HarnessHedgeOff).requireRefused(ctx, "Run the next errand.", sidecar.InferErrorTeeUnverified, refusal)
			dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorTeeUnverified, refusal)
			if served := world.seller.service.FaultCount(string(state.state)); served == 0 {
				world.t.Fatalf("no machine presented %s", state.state)
			}
			if calls := len(world.provider.Calls()); calls != elsewhere {
				world.t.Fatalf("a run refused for %s was tried at another seller %d times", state.state, calls-elsewhere)
			}
		}
		world.reached("the refused states")
		world.cutAt(ctx, 1, 3, dana)

		// Sound machines again, and the run goes on. A day later the cache still holds the collateral it had, so her device
		// asks Intel itself.
		world.listFloorMachines("sound")
		dana.newAgent("next-errand", userTeeModel, sidecar.HarnessHedgeOff).requireServed(ctx, "Run the errand now.", "Done.", userTeeRegion)
		before, _ := world.intelFetches()
		world.seller.clock.Advance(25 * time.Hour)
		dana.fetchPolicy(ctx)
		// the clock passes the day in one step, past the last run's claim on its session, so this is a new run
		dana.newAgent("tomorrow", userTeeModel, sidecar.HarnessHedgeOff).requireServed(ctx, "Run tomorrow's errand.", "Done again.", userTeeRegion)
		if own, _ := world.intelFetches(); own <= before {
			world.t.Fatal("with the cache's copy over a day old her device did not ask Intel itself")
		}
		world.reached("the day-old collateral")
		world.cutAt(ctx, 2, 3, dana)

		// Also: a policy that asks for 23 refuses these very machines, whose platform stands at 22, from its first use on.
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			policy.Tcb.Tdx.MinTcbEvaluationDataNumber = userTeeFloorEvaluation + 1
		})
		dana.fetchPolicy(ctx)
		raised := fmt.Sprintf("verified 0 of 3 independently listed TEE instances, need 2 (%s)", sidecar.AttestTeeCheckCollateral)
		dana.newAgent("one-more", userTeeModel, sidecar.HarnessHedgeOff).requireRefused(ctx, "Run one more.", sidecar.InferErrorTeeUnverified, raised)
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorTeeUnverified, raised)

		world.requireScriptSpent(0)
		if calls := dana.modelCalls(ctx); len(calls) != 3 {
			world.t.Fatalf("the record holds %d model calls, wanted the three answered: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-10 prompt": "Juniper canary", "TEE-10 answer": "Maple canary"})
	})
}

// Runs schedule, which has stateCount states her device refuses, on the T3 fixture. Under chaos her daemon restarts
// before one of them.
func runUserTee10OwnCloud(t *testing.T, stateCount uint64, schedule func(net *fault.Net, restartAt int) *fault.Schedule) {
	t.Helper()
	qualification := readUserTeeQualification(t, "TEE-10")
	restartAt := -1
	if qualification != nil {
		if qualification.chaos {
			seed, err := strconv.ParseUint(qualification.seed, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			restartAt = int(seed % stateCount)
			qualification.faults = 1
		}
		qualification.completed = true
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		sidecart3.Run(t, func(net *fault.Net) *fault.Schedule { return schedule(net, restartAt) }, nil)
	})
	qualification.report(t)
}

// See INTEGRATION.md, TEE-10: the SEV-SNP states, which a VM in her own cloud is in. Each time she confirms an enclave
// there her device reads the VM's report itself, refuses it by name, deletes the VM and admits nothing.
func TestE2eUserTee10OwnCloudEnclave(t *testing.T) {
	runUserTee10OwnCloud(t, 8, fault.Fs145SnpFloors)
}

// The other half of the inference rows: SEV-SNP.
func TestE2eUserTee10InferenceSmt(t *testing.T) {
	t.Skip("not run: no seller's SEV-SNP machine can be called. The device reads a TEE seller's evidence of type tdx alone " +
		"(the chutes scheme refuses every other tee_type, whose body is not published), so an inference machine with SMT on at the " +
		"microcode floor has no route to pass on")
}

// Milan at a verified custodian: her enclave on Google Cloud's AMD machine, in her own project, passes at the family's
// lowest firmware with its mitigation, held to the signed release and to the vTPM's quote beside the report, and its
// card names Google Cloud. Anything else about the machine is refused as ever, and the same chip on AWS, where nobody is
// named for it, is too.
func TestE2eUserTee10MilanCustodian(t *testing.T) {
	runUserTee10OwnCloud(t, 8, fault.Tee10MilanCustodian)
}
