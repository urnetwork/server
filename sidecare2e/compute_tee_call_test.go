//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M15-01's end-to-end half: a call to a model inside verified hardware, from the harnesses on a device to a TEE
// provider's instance and back, in teeComputeWorld (compute_world_tee_test.go).

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	teeCallHarnessPrompt = "Private canary heron: which trail is open?"
	teeCallHarnessAnswer = "Private canary osprey: the lakeside trail."
	teeCallGatewayPrompt = "Private canary plover: when does it close?"
	teeCallGatewayAnswer = "Private canary curlew: at dusk."
)

// The system text's first line a provider's instance was sent, where it is a cache salt.
func teeCallSaltLine(t testing.TB, body []byte) string {
	t.Helper()
	request := &struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}{}
	if err := json.Unmarshal(body, request); err != nil || len(request.Messages) == 0 {
		t.Fatalf("the provider's request does not read: %v", err)
	}
	text := ""
	if err := json.Unmarshal(request.Messages[0].Content, &text); err != nil {
		parts := []struct {
			Text string `json:"text"`
		}{}
		if err := json.Unmarshal(request.Messages[0].Content, &parts); err != nil || len(parts) == 0 {
			t.Fatalf("the provider's first message does not read: %v", err)
		}
		text = parts[0].Text
	}
	line, _ := sidecar.InferCacheSaltCut(text)
	if line == "" {
		t.Fatal("the provider's first message starts with no cache salt")
	}
	return line
}

// The Harness and Codex both answer from a TEE model. Each call's instance passed the device's own checks over its
// tunnel, the broker relayed ciphertext alone under a hold of the call's worst case and booked the provider's usage, and
// another device of the member reads both calls in the record with the attestation of the instance that answered.
func TestComputeTeeCallEndToEnd(t *testing.T) {
	runTeeComputeCase(t, defaultTeeComputeWorldSettings(), func(ctx context.Context, world *teeComputeWorld) {
		t := world.t
		callers := world.addTeeCallers(ctx, "tee-call", 2)
		caller := callers[0]
		record, reader := world.bindRecords(callers)
		private := []string{teeCallHarnessPrompt, teeCallHarnessAnswer, teeCallGatewayPrompt, teeCallGatewayAnswer}
		for _, text := range private {
			world.serviceLog.Forbid("private TEE text", []byte(text))
		}
		usages := []*computetest.FakeInferenceUsage{
			{InputTokens: 1200, OutputTokens: 90, CachedInputTokens: 200}, {InputTokens: 700, OutputTokens: 40},
		}
		stall := computetest.NewScriptedStall(0)
		if err := world.chutes.Script(
			&computetest.FakeTeeTurn{Text: teeCallHarnessAnswer, Usage: usages[0]},
			&computetest.FakeTeeTurn{Text: teeCallGatewayAnswer, Usage: usages[1], Stall: stall},
		); err != nil {
			t.Fatal(err)
		}
		started := world.clock.Now()
		consumers := newComputeTeeConsumers(t, ctx, world.ledgerWorld, caller.device, record, caller.Router, teeWorldModel)
		defer consumers.close()
		if answer := consumers.prompt(ctx, teeCallHarnessPrompt); answer != teeCallHarnessAnswer {
			t.Fatalf("the Harness answered %q", answer)
		}
		world.heldDirect(ctx, caller, 0)
		replies := make(chan gatewaySessionReply, 1)
		go func() { replies <- consumers.respond(ctx, teeCallGatewayPrompt, "tee-call") }()
		select {
		case <-stall.Reached():
		case reply := <-replies:
			t.Fatalf("the gateway answered %d %s before the instance did: %v", reply.status, reply.body, reply.err)
		case <-ctx.Done():
			t.Fatalf("the gateway's call never reached the instance: %v", ctx.Err())
		}
		// while the instance works: the model's whole window in and its longest answer out, at the catalog's prices
		world.heldDirect(ctx, caller, int64(world.teeSettings.ContextWindow)*1000+int64(world.teeSettings.MaxOutput)*2000)
		stall.Release()
		var reply gatewaySessionReply
		select {
		case reply = <-replies:
		case <-ctx.Done():
			t.Fatalf("the gateway never answered: %v", ctx.Err())
		}
		if reply.err != nil || reply.status != http.StatusOK || !bytes.Contains(reply.body, []byte(teeCallGatewayAnswer)) {
			t.Fatalf("the gateway answered %d %s: %v", reply.status, reply.body, reply.err)
		}

		calls, envelopes := world.chutes.Calls(), world.faults.Envelopes()
		if len(calls) != 2 || len(envelopes) != 2 || world.chutes.Remaining() != 0 {
			t.Fatalf("%d calls, %d envelopes, %d turns left", len(calls), len(envelopes), world.chutes.Remaining())
		}
		for index, prompt := range []string{teeCallHarnessPrompt, teeCallGatewayPrompt} {
			call := calls[index]
			if call.Err != nil || !bytes.Contains(call.Body, []byte(prompt)) || !bytes.Equal(call.Envelope, envelopes[index]) {
				t.Fatalf("call %d at the instance: %v", index, call.Err)
			}
			for _, text := range private {
				if bytes.Contains(call.Envelope, []byte(text)) || bytes.Contains(call.Sent, []byte(text)) {
					t.Fatalf("call %d crossed the broker in the clear", index)
				}
			}
		}
		if teeCallSaltLine(t, calls[0].Body) == teeCallSaltLine(t, calls[1].Body) {
			t.Fatal("two runs share a cache salt")
		}
		if len(world.chutes.PlainRequests()) != 0 || len(world.second.Calls()) != 0 || len(world.provider.Calls()) != 0 || world.authorizeCount.Load() != 0 {
			t.Fatal("a TEE call reached another path")
		}
		tunneled := slices.ContainsFunc(world.net.Calls(), func(call *computetest.FakeEvidenceNetCall) bool {
			return call.Host == world.chutes.ApiHost() && call.Address.IsValid() && call.Err == nil
		})
		if !tunneled || len(world.chutes.EvidenceReads()) == 0 {
			t.Fatal("the device read no evidence through the broker's tunnel")
		}

		// the ledger: each call charged once at the catalog's price of the provider's counts, nothing left held
		networkId := caller.device.Sidecar().Identity().NetworkId
		world.book(ctx, networkId, 2)
		world.heldDirect(ctx, caller, 0)
		charges, err := world.client(caller.device).Charges(ctx, "")
		if err != nil || len(charges.Charges) != 2 {
			t.Fatalf("the device's charges: %+v, %v", charges, err)
		}
		want := []int64{}
		for _, usage := range usages {
			uncached := int64(usage.InputTokens - usage.CachedInputTokens)
			want = append(want, uncached*1000+int64(usage.CachedInputTokens)*100+int64(usage.OutputTokens)*2000)
		}
		booked := []int64{}
		for _, row := range charges.Charges {
			booked = append(booked, row.Charge.AmountNanoUsd)
			billed, err := world.chutes.Records().ByRequestId(row.Charge.ChargeId.Bytes())
			if err != nil || billed.ChargeMicroUsd*1000 != row.Charge.AmountNanoUsd {
				t.Fatalf("the provider's record of the charge: %+v, %v", billed, err)
			}
		}
		slices.Sort(want)
		slices.Sort(booked)
		if !slices.Equal(booked, want) {
			t.Fatalf("booked %v, want %v", booked, want)
		}

		// the record, as the member's other device reads it
		if err := record.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := reader.Sync(ctx, caller.vaultId); err != nil {
			t.Fatal(err)
		}
		if _, err := reader.FetchBodies(ctx, caller.vaultId, nil); err != nil {
			t.Fatal(err)
		}
		entries, _ := reader.EntriesOfKinds(caller.vaultId, 0, sidecar.RecordKindModelCall)
		if len(entries) != 2 {
			t.Fatalf("the peer read %d model calls", len(entries))
		}
		matched := map[string]bool{}
		for _, entry := range entries {
			body := &protocol.ModelCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			index := slices.IndexFunc(usages, func(usage *computetest.FakeInferenceUsage) bool { return body.GetOutputTokens() == usage.OutputTokens })
			if index < 0 || body.GetModel() != teeWorldModel || body.GetRoute() != sidecar.RecordModelCallRouteTee ||
				body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested {
				t.Fatalf("the peer's model call: %v", body)
			}
			call, attest := calls[index], body.GetAttestation()
			keySha256 := sha256.Sum256(world.chutes.Instance(call.InstanceId).PublicKey())
			if attest.GetProvider() != world.chutes.Slug() || attest.GetLabel() != string(sidecar.ComputeLabelAp) ||
				attest.GetScheme() != sidecar.ComputePolicySchemeChutesE2e || attest.GetCpu() != sidecar.ComputePolicyCpuTdx ||
				attest.GetInstanceId() != call.InstanceId || !bytes.Equal(attest.GetKeySha256(), keySha256[:]) ||
				attest.GetProviderModelId() != teeWorldModelId || attest.GetPolicyVersion() != world.policy.Version ||
				attest.GetTcb() != sidecar.ComputePolicyTdxUpToDate || world.verified.Load().Provider(world.chutes.Slug()).Profile(attest.GetProfileId()) == nil ||
				attest.GetVerifiedMillis() < started.UnixMilli() {
				t.Fatalf("the peer's attestation of call %d: %v", index, attest)
			}
			// the evidence it names is one the instance itself answered with
			if !slices.ContainsFunc(world.chutes.EvidenceReads(), func(read *computetest.FakeTeeEvidenceRead) bool {
				digest, answered := read.BodySha256s[call.InstanceId]
				return answered && bytes.Equal(attest.GetEvidenceSha256(), digest[:])
			}) {
				t.Fatalf("the peer's attestation of call %d names evidence the instance never gave", index)
			}
			matched[call.InvocationId] = true
		}
		if len(matched) != 2 {
			t.Fatal("the two entries name one call")
		}
		if world.serviceLog.ItemCount(sidecartest.PrivacyClassLog) == 0 {
			t.Fatal("the broker wrote no log to scan")
		}
		if findings := world.serviceLog.Scan(); len(findings) != 0 {
			t.Fatalf("the broker's log holds private text: %v", findings)
		}
	})
}

// How many machines of three a refusal says passed, and the checks it names; -1 for a refusal of another kind.
func teeRefusalChecks(refused *sidecar.InferError) (int, []string) {
	passed := -1
	if _, err := fmt.Sscanf(refused.Message, "verified %d of 3 independently listed TEE instances, need 2", &passed); err != nil {
		return -1, nil
	}
	_, checks, _ := strings.Cut(refused.Message, "(")
	return passed, strings.Split(strings.TrimSuffix(checks, ")"), ", ")
}

// A device that cannot verify the provider's machines sends its request to none: whichever check fails, for every
// instance or for more than half, the call ends tee_unverified naming that check, with nothing sealed, held or tried
// elsewhere. Half or more sound instances still answer, never one that failed. A broker that swaps, forges or withholds
// keys gets the same refusal, one that names a machine the provider does not list gets no call for it, one that sends
// the envelope outside the TEE gets bytes it cannot read, and an answer changed, cut, dropped or replaced on its way is
// refused rather than shown.
func TestComputeTeeAttestationFailureRefuses(t *testing.T) {
	runTeeComputeCase(t, defaultTeeComputeWorldSettings(), func(ctx context.Context, world *teeComputeWorld) {
		t := world.t
		caller := world.addTeeCallers(ctx, "tee-refused", 1)[0]
		instances := world.chutes.Instances(teeWorldModelId)
		sealedCount := 0
		prompt := "Private canary dunlin: is the bridge open?"
		answers := func(what string, wantText string) {
			t.Helper()
			if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: wantText, Usage: &computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
				t.Fatal(err)
			}
			if answer := callDirect(ctx, caller, teeWorldRequest(prompt)); answer.err != nil || answer.text != wantText {
				t.Fatalf("%s: answered %q, %v", what, answer.text, answer.err)
			}
			sealedCount += 1
			world.requireNothingSent(ctx, caller, sealedCount, what)
		}
		refuses := func(what string) *sidecar.InferError {
			t.Helper()
			answer := callDirect(ctx, caller, teeWorldRequest(prompt))
			refused := requireDirectInferError(t, answer.err, sidecar.InferErrorTeeUnverified, "")
			if answer.shown != "" {
				t.Fatalf("%s: the refused call showed %q", what, answer.shown)
			}
			world.requireNothingSent(ctx, caller, sealedCount, what)
			return refused
		}
		// a refusal at check, with passedCount machines of the three sound
		refusesAt := func(what string, passedCount int, check string) {
			t.Helper()
			refused := refuses(what)
			if passed, checks := teeRefusalChecks(refused); passed != passedCount || !slices.Contains(checks, check) {
				t.Fatalf("%s: refused for %q, want %d of 3 verified and %s failed", what, refused.Message, passedCount, check)
			}
		}
		setFaults := func(faults *computetest.FakeTeeInstanceFaults, faulty ...*computetest.FakeTeeInstance) {
			t.Helper()
			for _, instance := range instances {
				given := faults
				if !slices.Contains(faulty, instance) {
					given = nil
				}
				if err := instance.SetFaults(given); err != nil {
					t.Fatal(err)
				}
			}
		}
		answers("sound machines", "The bridge is open.")

		wrapper := func(fault computetest.FakeInstanceFault) *computetest.FakeTeeInstanceFaults {
			return &computetest.FakeTeeInstanceFaults{Wrapper: []computetest.FakeInstanceFault{fault}}
		}
		for _, failing := range []struct {
			fault  string
			faults *computetest.FakeTeeInstanceFaults
			check  string
		}{
			{fault: string(computetest.FakeTeeFaultDebug), faults: &computetest.FakeTeeInstanceFaults{Cpu: []computetest.FakeTeeFault{computetest.FakeTeeFaultDebug}}, check: sidecar.AttestTeeCheckDebug},
			{fault: string(computetest.FakeInstanceFaultReplay), faults: wrapper(computetest.FakeInstanceFaultReplay), check: sidecar.AttestCheckBody},
			{fault: string(computetest.FakeInstanceFaultKey), faults: wrapper(computetest.FakeInstanceFaultKey), check: sidecar.AttestTeeCheckBinding},
			{fault: string(computetest.FakeInstanceFaultRoot), faults: wrapper(computetest.FakeInstanceFaultRoot), check: sidecar.AttestCheckCertificate},
			{fault: string(computetest.FakeInstanceFaultFailed), faults: wrapper(computetest.FakeInstanceFaultFailed), check: sidecar.AttestCheckInstance},
		} {
			setFaults(failing.faults, instances...)
			refusesAt("every machine with "+failing.fault, 0, failing.check)
			if world.chutes.FaultCount(failing.fault) < len(instances) {
				t.Fatalf("%s was served %d times to a device that asked for %d machines", failing.fault, world.chutes.FaultCount(failing.fault), len(instances))
			}
		}
		forged := wrapper(computetest.FakeInstanceFaultSignature)
		setFaults(forged, instances[0], instances[1])
		refusesAt("two machines of three with a broken signature", 1, sidecar.AttestCheckBodySignature)
		setFaults(forged, instances[0])
		answers("one machine of three failing", "It is still open.")
		if last := world.chutes.Calls()[sealedCount-1]; last.InstanceId == instances[0].Id() {
			t.Fatal("the machine that failed its checks answered")
		}
		setFaults(nil)

		world.net.SetUnreachable(world.chutes.ApiHost(), true)
		refusedReads := world.net.UnreachableCount(world.chutes.ApiHost())
		if refused := refuses("no evidence to read"); refused.Message != "the device could not read its pinned TEE evidence" {
			t.Fatalf("no evidence to read: refused for %q", refused.Message)
		}
		if world.net.UnreachableCount(world.chutes.ApiHost()) == refusedReads {
			t.Fatal("the device never tried to read the evidence")
		}
		world.net.SetUnreachable(world.chutes.ApiHost(), false)

		// a broker that lies about the machines' keys
		lies := func(fault computetest.FakeBrokerFault, act func()) {
			t.Helper()
			if err := world.faults.Set(fault); err != nil {
				t.Fatal(err)
			}
			act()
			if world.faults.Count(fault) == 0 {
				t.Fatalf("%s never acted", fault)
			}
		}
		lies(computetest.FakeBrokerFaultSwapKeys, func() { refusesAt("two machines' keys swapped", 1, sidecar.AttestTeeCheckBinding) })
		lies(computetest.FakeBrokerFaultForgeKeys, func() { refusesAt("the broker's own key for every machine", 0, sidecar.AttestTeeCheckBinding) })
		lies(computetest.FakeBrokerFaultWithholdKeys, func() {
			if refused := refuses("two machines' keys withheld"); refused.Message != "prepare covers 1 of 3 instances, fewer than the required 2" {
				t.Fatalf("two machines' keys withheld: refused for %q", refused.Message)
			}
		})
		lies(computetest.FakeBrokerFaultForeignInstance, func() { answers("a machine the provider does not list", "It opens at nine.") })
		if last := world.chutes.Calls()[sealedCount-1]; !slices.ContainsFunc(instances, func(instance *computetest.FakeTeeInstance) bool { return instance.Id() == last.InstanceId }) {
			t.Fatalf("machine %s answered, which the provider does not list", last.InstanceId)
		}

		// one that sends the request to the provider's route outside the TEE
		if err := world.faults.Set(computetest.FakeBrokerFaultRoute); err != nil {
			t.Fatal(err)
		}
		// what comes back, from either place, is no answer sealed to this call
		unsealed := func(what string, answer directFixtureResult) {
			t.Helper()
			refused := requireDirectInferError(t, answer.err, sidecar.InferErrorTeeUnverified, "")
			if refused.Message != "the answer does not open under the call's envelope" || answer.shown != "" {
				t.Fatalf("%s: refused for %q after showing %q", what, refused.Message, answer.shown)
			}
		}
		unsealed("an answer from outside the TEE", callDirect(ctx, caller, teeWorldRequest(prompt)))
		plain, envelopes := world.chutes.PlainRequests(), world.faults.Envelopes()
		if len(plain) != 1 || len(envelopes) != sealedCount+1 || !bytes.Equal(plain[0].Body, envelopes[sealedCount]) || strings.Contains(string(plain[0].Body), prompt) ||
			len(world.chutes.Calls()) != sealedCount || world.faults.Opens(plain[0].Body) {
			t.Fatalf("the rewritten route saw %d requests", len(plain))
		}
		world.heldDirect(ctx, caller, 0)

		// and one that changes the answer, sends part of it, none of it, or the one before
		for index, fault := range []computetest.FakeBrokerFault{
			computetest.FakeBrokerFaultFlipAnswer, computetest.FakeBrokerFaultCutAnswer, computetest.FakeBrokerFaultDropAnswer, computetest.FakeBrokerFaultReplayAnswer,
		} {
			if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: "An answer nobody may see.", Usage: &computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
				t.Fatal(err)
			}
			lies(fault, func() { unsealed(string(fault), callDirect(ctx, caller, teeWorldRequest(prompt))) })
			if len(world.chutes.Calls()) != sealedCount+index+1 || len(world.provider.Calls()) != 0 || len(world.chutes.PlainRequests()) != 1 {
				t.Fatalf("%s: %d calls at the provider, %d outside its TEE, %d at the direct provider", fault,
					len(world.chutes.Calls()), len(world.chutes.PlainRequests()), len(world.provider.Calls()))
			}
			// the device left at the answer it could not open, so the charge may wait for the broker's recovery
			world.recoverCharges(ctx)
			world.heldDirect(ctx, caller, 0)
		}
	})
}

// Chutes is paid in gamma: the broker signs its requests under a spending hotkey of Chutes' own, for the receiver Chutes
// publishes, and holds no API key to fall back to (CO-97, QD-2020). The hotkey's balance there pays each call exactly its
// charge. With nothing left, by Chutes' count or by the broker's own read of it, or with Chutes' gamma service down, a
// call ends at capacity: nothing shown, charged or held, and nothing sent another way. A payment Chutes credited opens
// the model again.
func TestComputeTeeChutesPaidInGamma(t *testing.T) {
	settings := defaultTeeComputeWorldSettings()
	settings.Gamma = true
	runTeeComputeCase(t, settings, func(ctx context.Context, world *teeComputeWorld) {
		t := world.t
		caller := world.addTeeCallers(ctx, "tee-gamma", 1)[0]
		world.awaitAccountRead(ctx, time.Time{})
		hotkey := world.payer.Hotkey()
		// 1000 tokens in at $1, 200 cached at $0.10 and 90 out at $2 a million: 1200 micro-USD
		const chargeMicroUsd = 1200
		usage := &computetest.FakeInferenceUsage{InputTokens: 1200, OutputTokens: 90, CachedInputTokens: 200}
		answered := 0
		answers := func(what string) {
			t.Helper()
			if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: directFixtureAnswer, Usage: usage}); err != nil {
				t.Fatal(err)
			}
			before := world.seller.Balance(hotkey)
			if answer := callDirect(ctx, caller, teeWorldRequest(directFixturePrompt)); answer.err != nil || answer.text != directFixtureAnswer {
				t.Fatalf("%s: %v", what, answer)
			}
			answered++
			calls := world.chutes.Calls()
			if len(calls) != answered || calls[answered-1].Hotkey != hotkey || world.seller.Balance(hotkey) != before-chargeMicroUsd {
				t.Fatalf("%s: %d calls of %d, not each by %q, or the balance went from %d to %d", what, len(calls), answered, hotkey, before, world.seller.Balance(hotkey))
			}
			world.heldDirect(ctx, caller, 0)
		}
		// the account as the broker keeps it: nothing held, and each charge counted until a read is known to reflect it
		kept := func(what string, balanceMicroUsd int64) {
			t.Helper()
			account, err := world.account(ctx)
			if err != nil || account.balanceUnits != 1000*balanceMicroUsd || account.heldUnits != 0 || account.unreflectedUnits != int64(answered)*1000*chargeMicroUsd {
				t.Fatalf("%s: the broker keeps %+v, %v", what, account, err)
			}
		}
		// how many requests Chutes refused for err
		refusals := func(err error) int {
			count := 0
			for _, refusal := range world.chutes.Refusals() {
				if errors.Is(refusal.Err, err) {
					count++
				}
			}
			return count
		}
		// a call that ends at capacity, with unpaidCount more calls refused by Chutes for its balance
		refuses := func(what string, unpaidCount int) {
			t.Helper()
			unpaid := refusals(computetest.ErrFakeTeeBalance)
			answer := callDirect(ctx, caller, teeWorldRequest(directFixturePrompt))
			requireDirectInferError(t, answer.err, sidecar.InferErrorCapacity, "")
			world.recoverCharges(ctx)
			world.heldDirect(ctx, caller, 0)
			if answer.shown != "" || len(world.chutes.Calls()) != answered || refusals(computetest.ErrFakeTeeBalance) != unpaid+unpaidCount ||
				len(world.chutes.PlainRequests()) != 0 || len(world.second.Calls()) != 0 || len(world.provider.Calls()) != 0 || world.authorizeCount.Load() != 0 {
				t.Fatalf("%s: showed %q; %d calls, %d of %d unpaid at Chutes, %d outside its TEE, %d at the direct provider", what, answer.shown,
					len(world.chutes.Calls()), refusals(computetest.ErrFakeTeeBalance)-unpaid, unpaidCount, len(world.chutes.PlainRequests()), len(world.provider.Calls()))
			}
		}

		answers("a paid call")
		kept("after a paid call", settings.AccountMicroUsd)

		world.seller.SetBalance(hotkey, 0)
		// the broker tells the device of a full instance, never of our own account there, so the device asks one after another
		refuses("nothing left at Chutes", 1+sidecar.DefaultInferSettings().Tee.CapacityMoveCount)
		kept("after an unpaid call", settings.AccountMicroUsd)

		world.restartAndRead(ctx, caller)
		kept("a read of nothing left", 0)
		refuses("nothing left by the broker's read", 0)

		const paidMicroUsd = 500_000
		world.seller.AddBalance(hotkey, paidMicroUsd)
		world.restartAndRead(ctx, caller)
		kept("a read of a payment", paidMicroUsd)
		world.chutes.SetGammaFailing(true)
		sent := len(world.faults.Envelopes())
		refuses("Chutes' gamma service down", 0)
		if len(world.faults.Envelopes()) != sent || refusals(computetest.ErrFakeTeeGammaFailing) == 0 {
			t.Fatalf("the device sealed %d requests for a provider whose gate was shut by %d failed reads", len(world.faults.Envelopes())-sent, refusals(computetest.ErrFakeTeeGammaFailing))
		}
		world.chutes.SetGammaFailing(false)
		answers("a call after the payment")
		kept("after the payment's call", paidMicroUsd)

		networkId := caller.device.Sidecar().Identity().NetworkId
		world.book(ctx, networkId, answered)
		charges, err := world.client(caller.device).Charges(ctx, "")
		if err != nil || len(charges.Charges) != answered {
			t.Fatalf("the device's charges: %+v, %v", charges, err)
		}
		for _, row := range charges.Charges {
			if row.Charge.AmountNanoUsd != 1000*chargeMicroUsd {
				t.Fatalf("a call was charged %d nano-USD", row.Charge.AmountNanoUsd)
			}
		}
	})
}

// A run sends one cache salt with every call to a remote model, inside a TEE or not, and no two runs share one: not on
// one device, nor on two devices of a member. A call outside any run sends one of its own. INTEGRATION.md's row says one
// salt a member; owner decision QD-1653 made it a run's own.
func TestComputeCacheSaltPerMember(t *testing.T) {
	runTeeComputeCase(t, defaultTeeComputeWorldSettings(), func(ctx context.Context, world *teeComputeWorld) {
		t := world.t
		callers := world.addTeeCallers(ctx, "tee-salt", 2)
		for _, caller := range callers {
			world.confirmDirect(ctx, caller)
		}
		// the salts that calls to the TEE model, the direct model and the TEE model again sent, in one run or in none
		read := func(caller *directComputeCaller, inRun bool) []string {
			t.Helper()
			runs, err := caller.device.Sidecar().Runs()
			if err != nil {
				t.Fatal(err)
			}
			runId := sidecar.NewId()
			if err := runs.Create(ctx, &sidecar.RunFile{RunId: runId, Harness: "codex"}); err != nil {
				t.Fatal(err)
			}
			binding := &sidecar.InferBinding{GrantId: sidecar.NewId(), Handle: "codex " + runId.String()}
			turn := &computetest.FakeTeeTurn{Text: directFixtureAnswer, Usage: &computetest.FakeInferenceUsage{InputTokens: 70, OutputTokens: 20}}
			if err := world.chutes.Script(turn, turn); err != nil {
				t.Fatal(err)
			}
			world.provider.Script(directFixtureTurn())
			for _, request := range []*sidecar.InferRequest{teeWorldRequest(directFixturePrompt), directFixtureRequest(), teeWorldRequest(directFixturePrompt)} {
				if inRun {
					request.RunId, request.Binding = &runId, binding
				}
				if answer := callDirect(ctx, caller, request); answer.err != nil || answer.text != directFixtureAnswer {
					t.Fatalf("%s answered %q, %v", request.Model, answer.text, answer.err)
				}
			}
			sealed, direct := world.chutes.Calls(), world.provider.Calls()
			return []string{
				teeCallSaltLine(t, sealed[len(sealed)-2].Body), teeCallSaltLine(t, direct[len(direct)-1].Body), teeCallSaltLine(t, sealed[len(sealed)-1].Body),
			}
		}
		seen := map[string]bool{}
		for _, caller := range []*directComputeCaller{callers[0], callers[0], callers[1]} {
			salts := read(caller, true)
			if salts[0] != salts[1] || salts[0] != salts[2] {
				t.Fatal("one run sent its calls different salts")
			}
			if seen[salts[0]] {
				t.Fatal("two runs share a cache salt")
			}
			seen[salts[0]] = true
		}
		for _, salt := range read(callers[0], false) {
			if seen[salt] {
				t.Fatal("a call outside any run sent a salt sent before")
			}
			seen[salt] = true
		}
	})
}
