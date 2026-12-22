//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CTEST-M15-01's end-to-end half: a call to a model inside verified hardware, from the harnesses on a device to a TEE
// provider's instance and back, in teeComputeWorld (compute_world_tee_test.go).

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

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
// tunnel, the broker relayed ciphertext alone and booked the provider's usage, and another device of the member reads
// both calls in the record with the attestation of the instance that answered.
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
		if err := world.chutes.Script(
			&computetest.FakeTeeTurn{Text: teeCallHarnessAnswer, Usage: usages[0]},
			&computetest.FakeTeeTurn{Text: teeCallGatewayAnswer, Usage: usages[1]},
		); err != nil {
			t.Fatal(err)
		}
		started := world.clock.Now()
		consumers := newComputeTeeConsumers(t, ctx, world.ledgerWorld, caller.device, record, caller.Router, teeWorldModel)
		defer consumers.close()
		if answer := consumers.prompt(ctx, teeCallHarnessPrompt); answer != teeCallHarnessAnswer {
			t.Fatalf("the Harness answered %q", answer)
		}
		reply := consumers.respond(ctx, teeCallGatewayPrompt, "tee-call")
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
				len(attest.GetEvidenceSha256()) != sha256.Size || attest.GetVerifiedMillis() < started.UnixMilli() {
				t.Fatalf("the peer's attestation of call %d: %v", index, attest)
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

// A device that cannot verify the provider's machines sends its request to none: whichever check fails, for every
// instance or for more than half, the call ends tee_unverified with nothing sealed, held or tried elsewhere. Half or
// more sound instances still answer, never one that failed. A broker that swaps, forges or withholds keys gets the same
// refusal, one that sends the envelope outside the TEE gets bytes it cannot read, and an answer changed on its way is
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
		refuses := func(what string) {
			t.Helper()
			answer := callDirect(ctx, caller, teeWorldRequest(prompt))
			requireDirectInferError(t, answer.err, sidecar.InferErrorTeeUnverified, "")
			world.requireNothingSent(ctx, caller, sealedCount, what)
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

		for _, faults := range []*computetest.FakeTeeInstanceFaults{
			{Cpu: []computetest.FakeTeeFault{computetest.FakeTeeFaultDebug}},
			{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultReplay}},
			{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultKey}},
			{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultRoot}},
			{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultFailed}},
		} {
			setFaults(faults, instances...)
			refuses("every machine failing its checks")
		}
		sound := &computetest.FakeTeeInstanceFaults{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultSignature}}
		setFaults(sound, instances[0], instances[1])
		refuses("two machines of three failing")
		setFaults(sound, instances[0])
		answers("one machine of three failing", "It is still open.")
		if last := world.chutes.Calls()[sealedCount-1]; last.InstanceId == instances[0].Id() {
			t.Fatal("the machine that failed its checks answered")
		}
		setFaults(nil)

		world.net.SetUnreachable(world.chutes.ApiHost(), true)
		refusedReads := world.net.UnreachableCount(world.chutes.ApiHost())
		evidenceErr := callDirect(ctx, caller, teeWorldRequest(prompt)).err
		if evidenceErr == nil || world.net.UnreachableCount(world.chutes.ApiHost()) == refusedReads {
			t.Fatalf("a call with no evidence to read ended %v", evidenceErr)
		}
		world.requireNothingSent(ctx, caller, sealedCount, "no evidence to read")
		world.net.SetUnreachable(world.chutes.ApiHost(), false)

		// a broker that lies about the machines' keys
		for _, fault := range []computetest.FakeBrokerFault{
			computetest.FakeBrokerFaultSwapKeys, computetest.FakeBrokerFaultForgeKeys, computetest.FakeBrokerFaultWithholdKeys,
		} {
			if err := world.faults.Set(fault); err != nil {
				t.Fatal(err)
			}
			refuses(string(fault))
			if world.faults.Count(fault) == 0 {
				t.Fatalf("%s never acted", fault)
			}
		}

		// one that sends the request to the provider's route outside the TEE
		if err := world.faults.Set(computetest.FakeBrokerFaultRoute); err != nil {
			t.Fatal(err)
		}
		answer := callDirect(ctx, caller, teeWorldRequest(prompt))
		requireDirectInferError(t, answer.err, sidecar.InferErrorTeeUnverified, "")
		plain, envelopes := world.chutes.PlainRequests(), world.faults.Envelopes()
		if len(plain) != 1 || len(envelopes) != sealedCount+1 || !bytes.Equal(plain[0].Body, envelopes[sealedCount]) || strings.Contains(string(plain[0].Body), prompt) ||
			len(world.chutes.Calls()) != sealedCount || world.faults.Opens(plain[0].Body) {
			t.Fatalf("the rewritten route saw %d requests", len(plain))
		}
		world.heldDirect(ctx, caller, 0)

		// and one that changes the answer
		if err := world.faults.Set(computetest.FakeBrokerFaultFlipAnswer); err != nil {
			t.Fatal(err)
		}
		if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: "An answer nobody may see.", Usage: &computetest.FakeInferenceUsage{InputTokens: 50, OutputTokens: 5}}); err != nil {
			t.Fatal(err)
		}
		answer = callDirect(ctx, caller, teeWorldRequest(prompt))
		requireDirectInferError(t, answer.err, sidecar.InferErrorTeeUnverified, "")
		if answer.text != "" || len(world.chutes.Calls()) != sealedCount+1 || len(world.provider.Calls()) != 0 || world.faults.Count(computetest.FakeBrokerFaultFlipAnswer) != 1 {
			t.Fatalf("a changed answer: %q after %d calls", answer.text, len(world.chutes.Calls()))
		}
		// the device left at the answer it could not open, so the charge may wait for the broker's recovery
		world.recoverCharges(ctx)
		world.heldDirect(ctx, caller, 0)
	})
}

// A run sends one cache salt to every remote model it calls, inside a TEE or not, and no two runs share one: not on one
// device, nor on two devices of a member. INTEGRATION.md's row says one salt a member; owner decision QD-1653 made it a
// run's own.
func TestComputeCacheSaltPerMember(t *testing.T) {
	runTeeComputeCase(t, defaultTeeComputeWorldSettings(), func(ctx context.Context, world *teeComputeWorld) {
		t := world.t
		callers := world.addTeeCallers(ctx, "tee-salt", 2)
		for _, caller := range callers {
			world.confirmDirect(ctx, caller)
		}
		// the salts one run's TEE call and direct call sent
		read := func(caller *directComputeCaller) (string, string) {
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
			if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: directFixtureAnswer, Usage: &computetest.FakeInferenceUsage{InputTokens: 70, OutputTokens: 20}}); err != nil {
				t.Fatal(err)
			}
			world.provider.Script(directFixtureTurn())
			for _, request := range []*sidecar.InferRequest{teeWorldRequest(directFixturePrompt), directFixtureRequest()} {
				request.RunId, request.Binding = &runId, binding
				if answer := callDirect(ctx, caller, request); answer.err != nil || answer.text != directFixtureAnswer {
					t.Fatalf("%s answered %q, %v", request.Model, answer.text, answer.err)
				}
			}
			sealed, direct := world.chutes.Calls(), world.provider.Calls()
			return teeCallSaltLine(t, sealed[len(sealed)-1].Body), teeCallSaltLine(t, direct[len(direct)-1].Body)
		}
		seen := map[string]bool{}
		for _, caller := range []*directComputeCaller{callers[0], callers[0], callers[1]} {
			sealed, direct := read(caller)
			if sealed != direct {
				t.Fatal("one run sent its TEE model and its direct model different salts")
			}
			if seen[sealed] {
				t.Fatal("two runs share a cache salt")
			}
			seen[sealed] = true
		}
	})
}
