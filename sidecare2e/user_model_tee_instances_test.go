//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-4 over teeComputeWorld (compute_world_tee_test.go): a person's
// terminal and desktop app, her device's own TEE path and verifier, and the
// broker's relay, holds and settlement. The seller, its machines, their
// vendors and a lying relay are stand-ins.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userModel4Prompt  = "Private canary juniper: check the draft."
	userModel4Answer  = "Private canary maple: the draft holds."
	userModel4Swapped = "Private canary cedar: a swapped answer."
	userModel4Runs    = 10
	userModel4Turns   = 2

	// The same model at the second TEE provider. The policy and the catalog list it, and no build has its adapter: the
	// owner deferred Partner P's (QD-1836).
	userModel4Second  = "ptest-" + teeWorldModelPart + "-off"
	userModel4Unbuilt = "this build reaches no provider"

	// A sealed model the current signed policy does not cover is left out of the device's list. An open chat and the
	// terminal each say so.
	userModel4ChatUnlisted = "the model does not resolve in the catalog"
	userModel4Unlisted     = "no such model in the catalog"
)

// Dana turns TEE only on, picks the model and chats. Four of the seller's ten
// machines fail a check, and no call goes to one. Then the relay swaps keys,
// every machine fails, an answer comes back under another key, the policy's
// ticket lapses and the seller is withdrawn: each time her app refuses, and
// nothing more leaves, by this path or another. A second TEE provider lists the
// same model all along and never sees a call, not even once it is the only one
// the policy still admits.
func TestE2eUserModel4(t *testing.T) {
	qualification := readUserModel4Qualification(t)
	t.Cleanup(func() { qualification.report(t) })
	runUserModel4Case(t, userModel4Settings(10), func(ctx context.Context, world *teeComputeWorld, dana *userModel4Person) {
		t := world.t
		machines := world.chutes.Instances(teeWorldModelId)
		faulty := map[string]string{}
		for index, given := range []struct {
			name   string
			faults *computetest.FakeTeeInstanceFaults
		}{
			{string(computetest.FakeTeeFaultDebug), &computetest.FakeTeeInstanceFaults{Cpu: []computetest.FakeTeeFault{computetest.FakeTeeFaultDebug}}},
			{string(computetest.FakeInstanceFaultReplay), &computetest.FakeTeeInstanceFaults{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultReplay}}},
			{string(computetest.FakeInstanceFaultKey), &computetest.FakeTeeInstanceFaults{Wrapper: []computetest.FakeInstanceFault{computetest.FakeInstanceFaultKey}}},
			{string(computetest.FakeTeeFaultCollateralAged), &computetest.FakeTeeInstanceFaults{Cpu: []computetest.FakeTeeFault{computetest.FakeTeeFaultCollateralAged}}},
		} {
			machine := machines[2*index+1]
			if err := machine.SetFaults(given.faults); err != nil {
				t.Fatal(err)
			}
			faulty[machine.Id()] = given.name
		}

		dana.cli.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only=on")
		assertUserModelSettings(t, ctx, dana.cli, true, nil)
		dana.checkListing(ctx, teeWorldModel, userModel4Second)
		dana.refusedInTerminal(ctx, userModel4Second, 0, userModel4Unbuilt)

		// Her terminal's one question, before any chat.
		dana.script(&computetest.FakeTeeTurn{Text: userModel4Answer})
		if output, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, "infer", "--model="+teeWorldModel, userModel4Prompt)); err != nil ||
			!strings.Contains(string(output), userModel4Answer) {
			t.Fatalf("the TEE model in the terminal: %v\n%s", err, output)
		}

		// Over these runs the draw meets each machine that fails, and the first
		// check it fails is its last.
		sent := 1
		salts := map[string]bool{teeCallSaltLine(t, world.chutes.Calls()[0].Body): true}
		var chat *userModelPhoneChat
		for number := range userModel4Runs {
			// Dana's chats are minutes apart. A device opens at most 20 evidence tunnels a minute.
			world.clock.Advance(time.Minute)
			chat = dana.chat(ctx, fmt.Sprintf("dana-draft-%02d", number))
			salt := ""
			for range userModel4Turns {
				dana.answered(ctx, chat, userModel4Prompt, userModel4Answer)
				sent += 1
				calls := world.chutes.Calls()
				if len(calls) != sent || faulty[calls[sent-1].InstanceId] != "" {
					t.Fatalf("after %d answers the seller served %d calls, the last on a machine that is %q", sent, len(calls), faulty[calls[len(calls)-1].InstanceId])
				}
				call := calls[sent-1]
				if call.Err != nil || !bytes.Contains(call.Body, []byte(userModel4Prompt)) || bytes.Contains(call.Envelope, []byte("juniper")) || bytes.Contains(call.Sent, []byte("maple")) {
					t.Fatalf("answer %d was not sealed between Dana's device and the machine: %v", sent, call.Err)
				}
				line := teeCallSaltLine(t, call.Body)
				if salt == "" {
					salt = line
				}
				if line != salt {
					t.Fatalf("chat %d changed its cache salt between two turns", number)
				}
			}
			if salts[salt] {
				t.Fatalf("chat %d shares its cache salt with an earlier one", number)
			}
			salts[salt] = true
			if number == userModel4Runs/2 {
				qualification.cutBroker(t, ctx, world, dana)
			}
		}
		for machine, fault := range faulty {
			if world.chutes.FaultCount(fault) == 0 {
				t.Fatalf("machine %s never served its %s", machine, fault)
			}
		}
		world.requireNothingSent(ctx, dana.caller, sent, "the answered chats")
		dana.checkRecord(ctx, sent, faulty)

		// In the middle of a chat the relay gives each machine's key as one it holds itself, so no draw meets an honest
		// one. The chat's next call was admitted ahead, as its last answer ended, on a key no relay can change any more
		// (D-CACHE-21), so Dana comes back once that admission's one-use nonces have expired.
		world.clock.Advance(world.chutes.Settings().NonceLifetime)
		if err := world.faults.Set(computetest.FakeBrokerFaultForgeKeys); err != nil {
			t.Fatal(err)
		}
		dana.refused(ctx, chat, sent, "the relay swapped the keys", string(sidecar.InferErrorTeeUnverified))
		if world.faults.Count(computetest.FakeBrokerFaultForgeKeys) == 0 {
			t.Fatal("the relay never swapped a key")
		}
		if err := world.faults.Set(); err != nil {
			t.Fatal(err)
		}

		// Every machine fails, in the app and in the terminal.
		setFaults := func(faults *computetest.FakeTeeInstanceFaults) {
			t.Helper()
			for _, machine := range machines {
				if err := machine.SetFaults(faults); err != nil {
					t.Fatal(err)
				}
			}
		}
		setFaults(&computetest.FakeTeeInstanceFaults{Cpu: []computetest.FakeTeeFault{computetest.FakeTeeFaultDebug}})
		dana.refused(ctx, chat, sent, "every machine is a debug build", string(sidecar.InferErrorTeeUnverified))
		dana.refusedInTerminal(ctx, teeWorldModel, sent, string(sidecar.InferErrorTeeUnverified))
		setFaults(nil)

		// The answer is sealed to another key than the request asked for. The
		// call was made, so it is settled, and Dana sees none of its text.
		dana.script(&computetest.FakeTeeTurn{Text: userModel4Swapped, Tamper: computetest.FakeTeeTamperKey})
		if shown := dana.failed(ctx, chat, string(sidecar.InferErrorTeeUnverified)); strings.Contains(shown, "cedar") {
			t.Fatalf("Dana was shown an answer sealed to another key: %s", shown)
		}
		sent += 1
		world.recoverCharges(ctx)
		world.requireNothingSent(ctx, dana.caller, sent, "the answer under another key")

		// The policy's freshness ticket lapses with no newer one, a day after
		// the last of its batch, then a new policy no longer names the seller,
		// though the catalog still does. The next names no TEE provider at all.
		world.clock.Advance(sidecar.DefaultAttestSettings().TicketBatchMaxLifetime + 24*time.Hour)
		dana.refused(ctx, chat, sent, "the policy's ticket lapsed", "freshness ticket lapsed")
		withdrawUserModelTeePolicy(t, world.directComputeWorld, dana.caller.policyDevice, world.clock, 2, func(policy *sidecar.ComputePolicy) {
			world.evidence.ApplyPolicy(policy)
			world.evidence.ApplyGpuPolicy(policy)
			world.second.ApplyPolicy(policy)
		})
		dana.refused(ctx, chat, sent, "the seller is withdrawn", userModel4ChatUnlisted)
		dana.refusedInTerminal(ctx, teeWorldModel, sent, userModel4Unlisted)
		dana.checkListing(ctx, userModel4Second)
		withdrawUserModelTeePolicy(t, world.directComputeWorld, dana.caller.policyDevice, world.clock, 3, nil)
		dana.refused(ctx, chat, sent, "both sellers are withdrawn", userModel4ChatUnlisted)
		dana.checkListing(ctx)

		if world.chutes.Remaining() != 0 || world.signer.sign.Load() != 0 {
			t.Fatalf("%d scripted answers were never asked for, and the broker signed %d direct calls", world.chutes.Remaining(), world.signer.sign.Load())
		}
		if world.serviceLog.ItemCount(sidecartest.PrivacyClassLog) == 0 {
			t.Fatal("the broker wrote no log to scan")
		}
		if findings := world.serviceLog.Scan(); len(findings) != 0 {
			t.Fatalf("the broker's log holds Dana's text: %v", findings)
		}
		dana.closing.Screens().Says("laptop", userModelChatView, "freshness ticket lapsed", userModel4ChatUnlisted)
		dana.closing.Screens().Says("laptop", userModelTerminalView, string(sidecar.InferErrorTeeUnverified), userModel4Unlisted)
		qualification.finish()
	})
}

// The seller bills more than the most the call could take. Dana pays none of
// it past her hold, however often the broker settles it.
func TestE2eUserModel4PastTheHold(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-4", "default")
	settings := userModel4Settings(3)
	// An answer past the hold still fits the model's window, so the chat does not compact and ask again.
	settings.OutputMicroUsdPerMillion = 20 * settings.InputMicroUsdPerMillion
	runUserModel4Case(t, settings, func(ctx context.Context, world *teeComputeWorld, dana *userModel4Person) {
		t := world.t
		funding := world.teeSettings.FundingNanoUsd
		cost := func(input int64, output int64) int64 {
			return (input*world.teeSettings.InputMicroUsdPerMillion + output*world.teeSettings.OutputMicroUsdPerMillion) / 1000
		}
		hold := cost(world.teeSettings.ContextWindow, world.teeSettings.MaxOutput)
		past := &computetest.FakeInferenceUsage{InputTokens: 256, OutputTokens: uint64(10 * world.teeSettings.MaxOutput)}
		if cost(int64(past.InputTokens), int64(past.OutputTokens)) <= hold {
			t.Fatalf("a bill of %d output tokens is not past the hold of %d", past.OutputTokens, hold)
		}
		// The agent reads an answer this long as one cut at the limit and asks for the rest, once.
		rest := &computetest.FakeInferenceUsage{InputTokens: 300, OutputTokens: 24}
		for _, turn := range []*computetest.FakeTeeTurn{
			{Text: "Private canary cedar: the first part.", Usage: past}, {Text: userModel4Answer, Usage: rest},
		} {
			if err := world.chutes.Script(turn); err != nil {
				t.Fatal(err)
			}
		}
		chat := dana.chat(ctx, "dana-draft-past")
		// a chaos run loses the broker's answer to one of the requests that prepare the two calls
		authorized := stock.Disturb(t, world.World, 0, 1, userLostBrokerAnswer(1+int(stock.Seed%2), "/v1/infer/"))
		if err := chat.view.Prompt(chat.agent, userModel4Prompt); err != nil {
			t.Fatal(err)
		}
		for !strings.Contains(chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, userModel4Answer) {
		}
		if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
			t.Fatalf("Dana's turn: %s", settled.line)
		}
		authorized()
		calls, bound := world.chutes.Calls(), world.authority.Bound()
		if len(calls) != 2 || len(bound) != 2 {
			t.Fatalf("the seller opened %d calls and the broker bound %d operations, want 2 each", len(calls), len(bound))
		}
		open := sidecar.Id{}
		for range 3 {
			// A bill past the hold stays open for the operator, and each pass says so. The other call is charged once.
			for _, lookup := range bound {
				if err := world.engine.RecoverTeeCharge(ctx, lookup.OpKey); err == nil {
					continue
				}
				if open != (sidecar.Id{}) && open != lookup.OpKey {
					t.Fatal("the broker left both calls open")
				}
				open = lookup.OpKey
			}
			if open == (sidecar.Id{}) {
				t.Fatal("the broker settled a bill past its hold")
			}
			balance, err := world.client(dana.caller.device).Balance(ctx)
			if err != nil || balance.BalanceNanoUsd != funding-cost(int64(rest.InputTokens), int64(rest.OutputTokens)) ||
				balance.HeldNanoUsd <= 0 || hold < balance.HeldNanoUsd {
				t.Fatalf("a bill past a hold of at most %d: %+v, %v", hold, balance, err)
			}
		}
	})
	stock.Complete()
}

// Dana at her laptop's terminal and desktop app, with a second device that
// reads her record.
type userModel4Person struct {
	world  *teeComputeWorld
	caller *directComputeCaller
	record *sidecar.SidecarRecord
	reader *sidecar.RecordReader
	cli    *userGatewayCli
	app    *sdk.Sidecar
	// takes what her laptop shows
	closing *userModelClose
	// what the ledger should have charged her
	spentNanoUsd int64
	usages       map[uint64]*computetest.FakeInferenceUsage
}

// Count machines behind a model the app's own agent fits, on one clock with
// Dana's device, and the same model listed at the second TEE provider.
func userModel4Settings(count int) *teeComputeWorldSettings {
	settings := defaultTeeComputeWorldSettings()
	settings.Clock = &directFixtureClock{}
	settings.ContextWindow, settings.SecondListed = 128*1024, true
	// Each provider's gate is checked again every 90 days (G-PROV-any), so Chutes' stands past the last ticket of a batch.
	settings.Authority = &computetest.FakeTeeAuthoritySettings{CheckLifetime: 90 * 24 * time.Hour, QuoteLifetime: 90 * 24 * time.Hour}
	settings.Instances = nil
	for range count {
		settings.Instances = append(settings.Instances, &computetest.FakeTeeInstanceArgs{})
	}
	return settings
}

// Runs MODEL-4 with Dana at her laptop, and closes it.
func runUserModel4Case(t *testing.T, settings *teeComputeWorldSettings, run func(context.Context, *teeComputeWorld, *userModel4Person)) {
	t.Helper()
	requireUserSdkFixture(t)
	closing := newUserModelClose(t, "MODEL-4", "the case holds Dana's balance to the nano-USD to what each machine counted (balance)",
		"another of Dana's devices rebuilds each call with its evidence (checkRecord)")
	executable := buildUserGatewayUr(t)
	runTeeComputeCase(t, settings, func(ctx context.Context, world *teeComputeWorld) {
		t := world.t
		publishUserPolicyCatalog(t, ctx, world.directComputeWorld, func(answer *protocol.InferCatalogAnswer) {
			for _, model := range answer.Models {
				model.Tools = model.GetKind() == protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_TEE
			}
		})
		callers := world.addTeeCallers(ctx, "dana-verified-model", 2)
		dana := &userModel4Person{world: world, caller: callers[0], usages: map[uint64]*computetest.FakeInferenceUsage{}}
		dana.record, dana.reader = world.bindRecords(callers)
		if err := dana.caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{"MODEL-4 prompt": "canary juniper", "MODEL-4 answer": "canary maple", "MODEL-4 swapped answer": "canary cedar"} {
			world.serviceLog.Forbid(name, []byte(text))
		}
		running := dana.caller.device.Sidecar()
		dana.cli = newUserModelPolicyCli(t, ctx, executable, running, userCacheRunHarnessMethods(running)...)
		native, err := running.Harness()
		if err != nil {
			t.Fatal(err)
		}
		native.SetHost(userModelTerminalWorkspace(t.TempDir()))
		t.Setenv("XDG_RUNTIME_DIR", userGatewayCliEnv(t, dana.cli, "XDG_RUNTIME_DIR"))
		appSettings := sdk.DefaultSidecarSettings()
		appSettings.Instance = dana.cli.instance
		if dana.app, err = sdk.NewSidecarRemote(nil, appSettings); err != nil {
			t.Fatal(err)
		}
		defer dana.app.Close()
		dana.closing = closing
		run(ctx, world, dana)
		closing.plant(userModelAsked, userModel4Prompt)
		closing.plant(userModelTold, userModel4Answer)
		closing.Screens().Says("laptop", userModelChatView, userModel4Answer)
		closing.finish(ctx, t)
	})
}

// Opens a chat with the TEE model in the laptop's app.
func (self *userModel4Person) chat(ctx context.Context, name string) *userModelPhoneChat {
	t := self.world.t
	t.Helper()
	view, err := self.app.NewHarness("{}")
	if err != nil {
		t.Fatal(err)
	}
	self.closing.hearChat(t, "laptop", view)
	return listenUserModelPhoneChat(ctx, t, self.caller.device.Sidecar(), view, name, teeWorldModel)
}

// Scripts one turn whose usage no other turn of the case has.
func (self *userModel4Person) script(turn *computetest.FakeTeeTurn) {
	self.world.t.Helper()
	turn.Usage = &computetest.FakeInferenceUsage{InputTokens: 1200, OutputTokens: uint64(20 + len(self.usages))}
	self.usages[turn.Usage.OutputTokens] = turn.Usage
	if err := self.world.chutes.Script(turn); err != nil {
		self.world.t.Fatal(err)
	}
}

// One turn the app shows with the badge of the machine that answered.
func (self *userModel4Person) answered(ctx context.Context, chat *userModelPhoneChat, prompt string, answer string) {
	t := self.world.t
	t.Helper()
	self.script(&computetest.FakeTeeTurn{Text: answer})
	if err := chat.view.Prompt(chat.agent, prompt); err != nil {
		t.Fatal(err)
	}
	badge := chat.await(ctx, t, sidecar.HarnessEventAttestation)
	event := struct {
		Result json.RawMessage `json:"result"`
	}{}
	shown := &protocol.AttestationResult{}
	if err := json.Unmarshal([]byte(badge.line), &event); err != nil {
		t.Fatal(err)
	}
	if err := protojson.Unmarshal(event.Result, shown); err != nil {
		t.Fatalf("the app's badge does not read: %v, %s", err, badge.line)
	}
	for !strings.Contains(chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, answer) {
	}
	if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
		t.Fatalf("Dana's turn: %s", settled.line)
	}
	calls := self.world.chutes.Calls()
	self.checkAttestation("the app's badge", shown, calls[len(calls)-1].InstanceId)
}

// Holds an attestation that surface shows to the instance's own key and provider.
func (self *userModel4Person) checkAttestation(surface string, attestation *protocol.AttestationResult, instanceId string) {
	t := self.world.t
	t.Helper()
	keySha256 := sha256.Sum256(self.world.chutes.Instance(instanceId).PublicKey())
	if attestation.GetInstanceId() != instanceId || !bytes.Equal(attestation.GetKeySha256(), keySha256[:]) ||
		attestation.GetProvider() != self.world.chutes.Slug() || attestation.GetLabel() != string(sidecar.ComputeLabelAp) ||
		attestation.GetPolicyVersion() != self.world.policy.Version || len(attestation.GetEvidenceSha256()) != sha256.Size || attestation.GetVerifiedMillis() <= 0 {
		t.Fatalf("%s for the answer of machine %s: %v", surface, instanceId, attestation)
	}
}

// Prompts chat, checks that the app offers a choice naming reason, and
// declines it: what the app showed.
func (self *userModel4Person) failed(ctx context.Context, chat *userModelPhoneChat, reason string) string {
	t := self.world.t
	t.Helper()
	if err := chat.view.Prompt(chat.agent, userModel4Prompt); err != nil {
		t.Fatal(err)
	}
	asked := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
	if asked.Method != sidecar.HarnessUiSelect || !strings.Contains(asked.line, reason) {
		t.Fatalf("the app did not say %q: %s", reason, asked.line)
	}
	chat.respond(t, asked, `{"cancelled":true}`)
	return asked.line + "\n" + chat.await(ctx, t, sidecar.HarnessEventAgentSettled).line
}

// The same where the call must not have left the device.
func (self *userModel4Person) refused(ctx context.Context, chat *userModelPhoneChat, sent int, what string, reason string) {
	self.world.t.Helper()
	self.failed(ctx, chat, reason)
	self.world.requireNothingSent(ctx, self.caller, sent, what)
}

// Holds that the terminal refuses the model for reason, with no call sent past the sent ones.
func (self *userModel4Person) refusedInTerminal(ctx context.Context, model string, sent int, reason string) {
	t := self.world.t
	t.Helper()
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "infer", "--model="+model, userModel4Prompt))
	self.closing.ran("laptop", "infer --model="+model+" "+userModel4Prompt, output)
	if err == nil || !strings.Contains(string(output), reason) {
		t.Fatalf("the terminal did not say %q: %v\n%s", reason, err, output)
	}
	self.world.requireNothingSent(ctx, self.caller, sent, "ur infer: "+reason)
}

// Her app and terminal list the same models. Of the remote ones she may pick
// the TEE models of offered alone, or none and is told so.
func (self *userModel4Person) checkListing(ctx context.Context, offered ...string) {
	t := self.world.t
	t.Helper()
	output, err := self.cli.command(ctx, self.cli.executable, "models", "--json").CombinedOutput()
	listing := &sidecar.InferModelsListing{}
	if err != nil || json.Unmarshal(output, listing) != nil {
		t.Fatalf("Dana's models in the terminal: %v\n%s", err, output)
	}
	raw, err := self.app.Models().Catalog()
	shown := &sidecar.InferModelsListing{}
	if err != nil || json.Unmarshal([]byte(raw), shown) != nil || len(shown.Entries) != len(listing.Entries) || shown.RemoteUnavailable != listing.RemoteUnavailable {
		t.Fatalf("Dana's models in the app: %v\n%s\nand in the terminal\n%s", err, raw, output)
	}
	assertUserPolicyUnavailable(t, listing, directFixtureModel, userPolicyTeeOnlyText)
	picks := []string{}
	for index, entry := range listing.Entries {
		if shown.Entries[index].Name != entry.Name || shown.Entries[index].Unavailable != entry.Unavailable {
			t.Fatalf("the app lists %+v, the terminal %+v", shown.Entries[index], entry)
		}
		if entry.Kind == sidecar.InferCatalogKindLocal || entry.Unavailable != "" {
			continue
		}
		if entry.Kind != sidecar.InferCatalogKindTee || entry.Label != sidecar.ComputeLabelAp || !entry.Signed {
			t.Fatalf("Dana may pick a remote model with no verified label: %+v", entry)
		}
		picks = append(picks, entry.Name)
	}
	if !slices.Equal(slices.Sorted(slices.Values(picks)), slices.Sorted(slices.Values(offered))) || (0 < len(offered)) != (listing.RemoteUnavailable == "") {
		t.Fatalf("Dana may pick %v, told %q: %s", picks, listing.RemoteUnavailable, output)
	}
}

// Dana's other device reads each call with the machine that answered it, and
// the ledger charged each once at the price of the seller's counts.
func (self *userModel4Person) checkRecord(ctx context.Context, sent int, faulty map[string]string) {
	t := self.world.t
	t.Helper()
	if err := self.record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := self.reader.Sync(ctx, self.caller.vaultId); err != nil {
		t.Fatal(err)
	}
	if _, err := self.reader.FetchBodies(ctx, self.caller.vaultId, nil); err != nil {
		t.Fatal(err)
	}
	entries, _ := self.reader.EntriesOfKinds(self.caller.vaultId, 0, sidecar.RecordKindModelCall)
	if len(entries) != sent {
		t.Fatalf("Dana's other device reads %d model calls, want %d.\n%s", len(entries), sent, self.describeRecord())
	}
	machines, requested := map[uint64]string{}, map[string]bool{}
	for _, call := range self.world.chutes.Calls() {
		machines[call.Usage.OutputTokens] = call.InstanceId
	}
	for _, entry := range entries {
		body := &protocol.ModelCallBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		machine := machines[body.GetOutputTokens()]
		if machine == "" || faulty[machine] != "" || body.GetModel() != teeWorldModel || body.GetRoute() != sidecar.RecordModelCallRouteTee ||
			body.GetPlatform().GetEvidence() != sidecar.RecordModelEvidenceAttested {
			t.Fatalf("the recorded call: %v", body)
		}
		self.checkAttestation("the record", body.GetAttestation(), machine)
		delete(machines, body.GetOutputTokens())
		requested[body.GetRequestId()] = true
	}

	networkId := self.caller.device.Sidecar().Identity().NetworkId
	self.world.book(ctx, networkId, sent)
	charges, err := self.world.client(self.caller.device).Charges(ctx, "")
	if err != nil || len(charges.Charges) != sent {
		t.Fatalf("Dana's charges: %+v, %v, want %d", charges, err, sent)
	}
	want, booked := []int64{}, []int64{}
	for _, usage := range self.usages {
		want = append(want, int64(usage.InputTokens*1000+usage.OutputTokens*2000))
	}
	for _, row := range charges.Charges {
		// each charge names the request her record names, so either leads her to the other
		if id := row.Charge.SubjectRef.String(); !requested[id] {
			t.Errorf("the charge for request %s is of no call in Dana's record: %v", id, requested)
		} else {
			delete(requested, id)
		}
		booked = append(booked, row.Charge.AmountNanoUsd)
		self.spentNanoUsd += row.Charge.AmountNanoUsd
	}
	slices.Sort(want)
	slices.Sort(booked)
	if !slices.Equal(booked, want) {
		t.Fatalf("booked %v, want %v", booked, want)
	}
	balance, err := self.world.client(self.caller.device).Balance(ctx)
	if err != nil || balance.BalanceNanoUsd != self.world.teeSettings.FundingNanoUsd-self.spentNanoUsd || balance.HeldNanoUsd != 0 {
		t.Fatalf("Dana's balance after %d charged: %+v, %v", self.spentNanoUsd, balance, err)
	}
}

// One scheduled run of MODEL-4, and the faults it added.
type userModel4Qualification struct {
	seed      string
	chaos     bool
	faults    int
	completed bool
}

// The run the schedule's environment names, nil for one no schedule started.
func readUserModel4Qualification(t *testing.T) *userModel4Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seed := os.Getenv(worldBurstSeedEnv)
	value, err := strconv.ParseUint(seed, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(value, 10) != seed {
		t.Fatal("MODEL-4 scheduling requires the default stack variant, an explicit chaos mode, and a canonical decimal seed")
	}
	return &userModel4Qualification{seed: seed, chaos: chaos == "1"}
}

// Restarts the broker between two of Dana's chats, under chaos.
func (self *userModel4Qualification) cutBroker(t testing.TB, ctx context.Context, world *teeComputeWorld, dana *userModel4Person) {
	t.Helper()
	if self == nil || !self.chaos {
		return
	}
	if err := world.Restart(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	world.awaitBroker(ctx)
	world.awaitCaller(ctx, dana.caller.device)
	self.faults += 1
}

// Marks the run as complete. A run by itself has nothing to mark.
func (self *userModel4Qualification) finish() {
	if self != nil {
		self.completed = true
	}
}

// Prints the line the schedule reads, once the run has passed.
func (self *userModel4Qualification) report(t *testing.T) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	if !self.completed || (self.chaos && self.faults != 1) {
		t.Fatal("MODEL-4 did not complete its scheduled journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"MODEL-4","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`, self.seed, self.chaos, self.faults)
}

// Says how the first chats were recorded, for a case whose calls are missing from the
// record: a call whose context the record does not hold exactly is a gap there and no
// error anywhere else.
func (self *userModel4Person) describeRecord() string {
	lines := []string{}
	for _, line := range self.world.SidecarLogLines(self.caller.device.Name) {
		if strings.Contains(line, "record") || strings.Contains(line, "[harness]") {
			lines = append(lines, line)
		}
	}
	for index, call := range self.world.chutes.Calls() {
		if count := bytes.Count(call.Body, []byte("[REDACTED:")); 0 < count {
			lines = append(lines, fmt.Sprintf("call %d was sent with %d markers", index, count))
		}
	}
	entries, _ := self.reader.EntriesOfKinds(self.caller.vaultId, 0, sidecar.RecordKindSessionEntry)
	for index, entry := range entries[:min(len(entries), 12)] {
		body := &protocol.SessionEntryBody{}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			lines = append(lines, fmt.Sprintf("session entry %d: %v", index, err))
			continue
		}
		omitted := 0
		for _, part := range body.GetParts() {
			if part.GetOmitted() {
				omitted += 1
			}
		}
		lines = append(lines, fmt.Sprintf("session entry %d of run %x: type %d, %d bytes, %d parts, %d omitted, %d redactions, %d stubs, same as %x",
			index, entry.Header.Header.GetRunId(), body.GetType(), len(body.GetItem()), len(body.GetParts()), omitted, body.GetRedactions(), body.GetStubs(), body.GetSameAs()))
	}
	return strings.Join(lines, "\n")
}
