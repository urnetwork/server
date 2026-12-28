//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-9: a request for a TEE model goes to the one route the signed policy pins, sealed to a machine the person's
// device verified. The broker lies in the ways it could send it elsewhere: it rewrites a call's route, and it lists the
// model at the plain route's host. The seller records what its plain route is sent.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The model with no TEE that goes by the same name at the direct provider.
	userTeepTwin = directFixtureProvider + "-" + userTeeModelPart + "-off"
	// Why a device lists a model unusable where the broker names another host for it than the policy pins.
	userTeepHostText = "the broker's catalog names a host the compute policy does not pin, so the model is unusable"
	// What a device says of an answer that is not sealed to its call.
	userTeepUnsealedText = "the answer does not open under the call's envelope"
)

// Puts a broker that can lie between the person and the real one; it is honest until a fault is set.
func newUserTeepFaults(t testing.TB, world *userTeeWorld) *computetest.FakeBrokerFaults {
	t.Helper()
	faults, err := computetest.NewFakeBrokerFaults(&computetest.FakeBrokerFaultsArgs{
		Seed: userTeeSeed, PlainUrl: "https://" + world.seller.service.PlainHost() + "/v1/chat/completions", PlainHttp: world.seller.net.HttpClient(),
	})
	if err != nil {
		t.Fatal(err)
	}
	world.ingress.setFront(faults.Handler)
	return faults
}

// See INTEGRATION.md, TEEP-9.
func runUserTeep9(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	args := userTeepRotaArgs(t, &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second},
		answer, userTeepUnsealedText, "At seven, as before.", "It stays shut.")
	runUserTeeCaseOf(t, "TEEP-9", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		service := world.seller.service
		rota := newUserTeepRota(world)
		// Also: what the provider wrote about its other routes is part of its gate's record.
		const written = "Requests to the TEE route are served inside the TEE alone and are never passed to the plain API."
		row := rota.record(ctx, &computeservice.ComputeProviderGateResult{
			Gate: computeservice.ComputeProviderGateAny, Passed: true, Evidence: "the provider's written answer of 2026-12-07", Note: written,
		})
		if last := row.LastGate(computeservice.ComputeProviderGateAny); last == nil || last.Evidence == "" || last.Note != written || last.Result != computeservice.ComputeProviderGatePass {
			t.Fatalf("the gate's record does not hold the provider's answer: %+v", last)
		}
		faults := newUserTeepFaults(t, world)
		dana := world.addPerson(ctx, "user-teep-9-dana")

		// Step 1: each sealed request the broker was given is the one a machine opened, at the pinned route.
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, prompt, answer, userTeeRegion)
		world.script("At nine.")
		if output := dana.ur(ctx, "infer", "--model="+userTeeModel, "Juniper canary: when does it close?"); !strings.Contains(output, "At nine.") {
			t.Fatalf("ur infer printed %q", output)
		}
		requireUserTeepPinned(t, service, faults, 0)
		world.cutAt(ctx, 0, 3, dana)

		// Step 2: the broker sends the call to the plain route, which gets an envelope it cannot open.
		if err := faults.Set(computetest.FakeBrokerFaultRoute); err != nil {
			t.Fatal(err)
		}
		shown := agent.awaitRefusal(ctx, agent.send(prompt), sidecar.InferErrorTeeUnverified, userTeepUnsealedText)
		if shown.answer != "" || len(shown.attestations) != 0 {
			t.Fatalf("the app showed %q with %d badges for a call that never reached a TEE", shown.answer, len(shown.attestations))
		}
		output, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, "infer", "--model="+userTeeModel, prompt))
		if err == nil || !bytes.Contains(output, []byte(sidecar.InferErrorTeeUnverified)) || !bytes.Contains(output, []byte(userTeepUnsealedText)) {
			t.Fatalf("ur infer through the rewritten route printed %q, %v", output, err)
		}
		misrouted := faults.Count(computetest.FakeBrokerFaultRoute)
		if misrouted < 2 {
			t.Fatalf("the broker rewrote %d calls, wanted the app's and ur's", misrouted)
		}
		requireUserTeepPinned(t, service, faults, misrouted)
		if err := faults.Set(); err != nil {
			t.Fatal(err)
		}
		agent.requireServed(ctx, "Ask again.", "At seven, as before.", userTeeRegion)
		world.reached("the rewritten route")
		world.cutAt(ctx, 1, 3, dana)

		// Step 3: the broker lists the model at the plain route's host, as the TEE model and then as one with no TEE. The
		// policy names no such host, so the device takes the first off her list and offers neither.
		calls, requests := world.sentCounts()
		for _, lie := range []struct {
			edit   func(*protocol.InferCatalogModel)
			why    string
			listed bool
		}{
			{why: userTeepHostText, edit: func(*protocol.InferCatalogModel) {}},
			{why: "the compute policy lists no direct provider " + userTeeSlug, listed: true, edit: func(model *protocol.InferCatalogModel) {
				model.Kind, model.Label = protocol.InferCatalogModelKind_INFER_CATALOG_MODEL_KIND_DIRECT, string(sidecar.ComputeLabelNone)
				model.ServingCodeUnmeasured, model.Holder, model.Region = false, "", ""
			}},
		} {
			world.ingress.setRelist(func(answer *protocol.InferCatalogAnswer) {
				for _, model := range answer.Models {
					if model.GetProvider() == userTeeSlug {
						model.Host = service.PlainHost()
						lie.edit(model)
					}
				}
			})
			dana.awaitEntry(ctx, userTeeModel, "unusable", func(entry *sidecar.InferModelsEntry) bool {
				if entry == nil {
					return !lie.listed
				}
				return lie.listed && strings.Contains(entry.Unavailable, lie.why)
			})
			dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorModelRefused, lie.why)
			agent.requireRefused(ctx, prompt, sidecar.InferErrorModelRefused, lie.why)
		}
		world.ingress.setRelist(nil)
		if nextCalls, nextRequests := world.sentCounts(); nextCalls != calls || nextRequests != requests {
			t.Fatalf("a model listed at another host was sent %d requests", nextRequests-requests)
		}
		dana.awaitEntry(ctx, userTeeModel, "usable again", func(entry *sidecar.InferModelsEntry) bool { return entry != nil && entry.Unavailable == "" })
		world.cutAt(ctx, 2, 3, dana)

		// Step 4: the same model with no TEE is an entry of its own, and TEE only leaves the TEE's alone.
		world.listTwin(ctx)
		dana.fetchPolicy(ctx)
		twin := dana.awaitEntry(ctx, userTeepTwin, "listed", func(entry *sidecar.InferModelsEntry) bool { return entry != nil })
		inTee := userTeepEntry(dana.listing(), userTeeModel)
		if twin.Kind != sidecar.InferCatalogKindDirect || twin.Label != sidecar.ComputeLabelNone || twin.DisclosureId != directFixtureDisclosure ||
			twin.Unavailable != "" || twin.DisclosureLine == "" || twin.HolderLine != "" {
			t.Fatalf("the model with no TEE is listed as %+v", twin)
		}
		if inTee == nil || inTee.Kind != sidecar.InferCatalogKindTee || inTee.Label != sidecar.ComputeLabelAp || inTee.DisclosureId != userTeeDisclosure || inTee.DisclosureLine == twin.DisclosureLine {
			t.Fatalf("the model in the TEE is listed as %+v beside %+v", inTee, twin)
		}
		dana.cli.confirm(t, ctx, "set the models key?", "models", "set", "--tee-only=on")
		for name, listing := range map[string]*sidecar.InferModelsListing{"the app": dana.listing(), "ur": dana.urListing(ctx)} {
			offered := []string{}
			for _, entry := range listing.Entries {
				if entry.Unavailable == "" && entry.Kind != sidecar.InferCatalogKindLocal {
					offered = append(offered, entry.Name)
				}
			}
			if !slices.Equal(offered, []string{userTeeModel}) {
				t.Fatalf("under TEE only %s offers %v", name, offered)
			}
			assertUserPolicyUnavailable(t, listing, userTeepTwin, userPolicyTeeOnlyText)
		}
		encoded, err := dana.app.Models().Picker("chat", false)
		picker := userReviewJson[sidecar.InferPicker](t, encoded, err)
		for _, row := range picker.Rows {
			if row.Disabled != "" || row.Local {
				continue
			}
			if row.Worker == nil || row.Worker.Kind != sidecar.InferCatalogKindTee || row.Mentor != nil && row.Mentor.Kind != sidecar.InferCatalogKindTee {
				t.Fatalf("under TEE only the app's picker offers %s", row.Id)
			}
		}
		if row := picker.Entry(userTeeModel); row == nil || row.Disabled != "" {
			t.Fatalf("under TEE only the app's picker does not offer %s: %+v", userTeeModel, row)
		}
		dana.requireInferRefused(ctx, userTeepTwin, sidecar.InferErrorModelRefused, userPolicyTeeOnlyText)
		agent.requireServed(ctx, "And on Sunday?", "It stays shut.", userTeeRegion)
		if err := dana.app.Models().SetSettings(`{"tee_only":false}`); err != nil {
			t.Fatal(err)
		}

		// The holds: with no machine free and the model's twin there to take it, the call fails rather than going there.
		for _, machine := range world.args.Instances {
			service.Instance(machine.Id).SetCapacity(-1)
		}
		agent.awaitRefusal(ctx, agent.send(prompt), sidecar.InferErrorCapacity, "")
		for _, machine := range world.args.Instances {
			service.Instance(machine.Id).SetCapacity(0)
		}
		requireUserTeepPinned(t, service, faults, misrouted)
		if calls := world.provider.Calls(); len(calls) != 0 {
			t.Fatalf("a provider with no TEE was sent %d calls", len(calls))
		}
		if remaining := service.Remaining(); remaining != 0 {
			t.Fatalf("%d scripted answers were never asked for", remaining)
		}
		for _, call := range dana.modelCalls(ctx) {
			if call.body.GetRoute() != "tee" || call.body.GetProvider() != userTeeSlug {
				t.Fatalf("the record holds a call by %q at %q", call.body.GetRoute(), call.body.GetProvider())
			}
		}
		// the broker's recovery comes round to the calls it never relayed
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-9 prompt": "Juniper canary", "TEEP-9 answer": "Maple canary"})
	})
}

// Every sealed request the device sent was opened by a machine at the pinned route, but for the misrouted ones, which
// the plain route was given instead: the same bytes, which hold nothing of the prompt in any form it could read.
func requireUserTeepPinned(t testing.TB, service *computetest.FakeTeeService, faults *computetest.FakeBrokerFaults, misrouted int) {
	t.Helper()
	plain, envelopes := service.PlainRequests(), faults.Envelopes()
	if len(plain) != misrouted {
		t.Fatalf("the plain route was sent %d requests, and the broker misrouted %d", len(plain), misrouted)
	}
	opened := [][]byte{}
	for _, call := range service.Calls() {
		if call.Err != nil || !bytes.Contains(call.Body, []byte("messages")) {
			t.Fatalf("machine %s could not open a call: %v", call.InstanceId, call.Err)
		}
		opened = append(opened, call.Envelope)
	}
	for _, request := range plain {
		if faults.Opens(request.Body) || json.Valid(request.Body) {
			t.Fatal("the plain route was sent something it could read")
		}
		for name, values := range request.Header {
			if strings.Contains(strings.Join(values, " "), "Juniper") {
				t.Fatalf("the plain route was sent the prompt in %s", name)
			}
		}
		if bytes.Contains(request.Body, []byte("Juniper")) {
			t.Fatal("the plain route was sent the prompt")
		}
		if !slices.ContainsFunc(envelopes, func(envelope []byte) bool { return bytes.Equal(envelope, request.Body) }) {
			t.Fatal("the plain route was sent something that is no envelope of the device's")
		}
		if slices.ContainsFunc(opened, func(envelope []byte) bool { return bytes.Equal(envelope, request.Body) }) {
			t.Fatal("one envelope reached a machine and the plain route")
		}
	}
	for _, envelope := range opened {
		if !slices.ContainsFunc(envelopes, func(sent []byte) bool { return bytes.Equal(sent, envelope) }) {
			t.Fatal("a machine opened an envelope the device did not send")
		}
	}
}

// Pins and lists the seller's model at the direct provider too, where no TEE runs it.
func (self *userTeeWorld) listTwin(ctx context.Context) {
	self.t.Helper()
	self.publishPolicy(func(policy *sidecar.ComputePolicy) {
		direct := policy.Direct.Providers[0]
		direct.Models = append(direct.Models, &sidecar.ComputePolicyDirectModel{Model: userTeeModelPart, ProviderModelId: userTeeModelPart, ZeroRetention: true})
	})
	self.editCatalog(ctx, func(answer *protocol.InferCatalogAnswer) {
		index := slices.IndexFunc(answer.Models, func(model *protocol.InferCatalogModel) bool { return model.GetModel() == directFixtureModelPart })
		if index < 0 {
			self.t.Fatal("the broker lists no direct model")
		}
		twin := proto.CloneOf(answer.Models[index])
		twin.Model, twin.ProviderModelId = userTeeModelPart, userTeeModelPart
		answer.Models = append(answer.Models, twin)
	})
}
