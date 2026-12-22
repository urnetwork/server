//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-8: the provider's gate, run again every 90 days. The compute rota judges each check and records it, as
// `sidecarctl compute provider gate` does; the hour's prices job, the broker and the person's device act on what is
// recorded. chutes plays the stand-in provider, the one TEE seller the broker buys from.
package sidecare2e

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// See INTEGRATION.md, TEEP-8.
func runUserTeep8(t *testing.T) {
	const interval = 90 * 24 * time.Hour
	// how the device refuses machines whose measurements no reviewed profile names
	const unmatched = "verified 0 of 3 independently listed TEE instances, need 2 (measurement)"
	const image = "rolled"
	now := time.Now().UTC().Truncate(time.Millisecond)
	args := userTeepArgs(&userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, GateTime: now.Add(-interval)},
		"Maple canary: filed.", "Filed too.", "Filed as well.", unmatched, "The lease is renewed.", "Filed again.")
	runUserTeeCaseOf(t, "TEEP-8", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		service := world.seller.service
		text := userTeePublishedText(t, userTeeDisclosure)
		ptest := world.addBeside(text)
		rota := newUserTeepRota(world)
		dana := world.addPerson(ctx, "user-teep-8-dana")
		listed := func(entry *sidecar.InferModelsEntry) bool { return entry != nil && entry.Unavailable == "" }
		gone := func(entry *sidecar.InferModelsEntry) bool { return entry == nil }
		check := func(passed bool, evidence string, note string) *computeservice.ComputeProviderRow {
			return rota.record(ctx, &computeservice.ComputeProviderGateResult{
				Gate: computeservice.ComputeProviderGateAny, Passed: passed, Evidence: evidence, PlacesCommitment: "a synthetic commitment", Note: note,
			})
		}
		clock := sidecartest.NewFakeClock(now)
		world.installPrices(clock, map[string]string{userTeeModelId: userTeeRegion})
		hour := func() []string {
			clock.Advance(time.Hour)
			return world.hourlyPrices(ctx)
		}
		before := world.hourlyPrices(ctx)
		if !slices.Contains(before, userTeeSlug+"-"+userTeeModelPart) {
			t.Fatalf("the hour before the recheck lists %v", before)
		}

		// Step 1: ninety days after the gate the recheck is due, and it passes. Nothing changes.
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		rows, err := computeservice.NewComputeProviderStore(db, world.settings.Providers).Providers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(rows, func(row *computeservice.ComputeProviderRow) bool {
			return row.Id == computeservice.ComputeProviderIdChutes
		})
		if index < 0 || !rows[index].RecheckDue(interval).Equal(now) {
			t.Fatalf("the recheck is not due ninety days after the gate: %d", index)
		}
		notices, policy := dana.ur(ctx, "disclosures", "--json"), world.verified.Load().Version
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, "Juniper canary: file the harbor's lease.", "Maple canary: filed.", userTeeRegion)
		if row := check(true, "a synthetic check", ""); row.Status != computeservice.ComputeProviderStatusGated || row.RecheckDue(interval).Before(now.Add(interval)) {
			t.Fatalf("the passed recheck left %+v, the next due %s", row, row.RecheckDue(interval))
		}
		if after := hour(); !slices.Equal(after, before) {
			t.Fatalf("the hour after the passed recheck lists %v, wanted %v", after, before)
		}
		dana.fetchPolicy(ctx)
		if after := dana.ur(ctx, "disclosures", "--json"); after != notices || world.verified.Load().Version != policy {
			t.Fatalf("a passed recheck changed what the person reads:\n%s\nto\n%s", notices, after)
		}
		agent.requireServed(ctx, "And the copy.", "Filed too.", userTeeRegion)
		world.cutAt(ctx, 0, 3, dana)

		// Step 2: a subprocessor of the provider's now keeps logs outside the TEE. The check passes with that recorded,
		// and the next version says so.
		const kept = "Harbor Logs Fixture, a company Chutes uses, keeps a log of each request's size and time outside the TEE."
		if row := check(true, "a synthetic check", kept); row.Status != computeservice.ComputeProviderStatusGated || row.LastGate(computeservice.ComputeProviderGateAny).Note != kept {
			t.Fatalf("the recheck that found a subprocessor left %+v", row)
		}
		named := userTeepText(t, text, "", kept)
		rota.publish(ctx, &sidecar.ComputePolicyChangeSet{Disclosures: []*sidecar.ComputePolicyDisclosureChange{rota.fact(userTeeDisclosure, named)}}, dana)
		encoded, err := dana.app.Disclosures()
		for surface, views := range map[string]map[string]*sidecar.ComputeDisclosureView{
			"the app": userTeepNotices(t, encoded, err), "ur": userTeepNotices(t, dana.ur(ctx, "disclosures", "--json"), nil),
		} {
			view := views[userTeeDisclosure]
			if view == nil || view.Version != 2 || !view.Changed || view.Asks || !slices.Contains(view.Exposed, kept) {
				t.Fatalf("%s does not show the version that names the subprocessor: %+v", surface, view)
			}
		}
		agent.requireServed(ctx, "One more copy.", "Filed as well.", userTeeRegion)
		world.reached("the subprocessor's version")

		// Step 3: every machine runs an image nobody announced. The call under way ends as it would; a new run's device
		// matches it to no reviewed profile and sends nothing.
		opened, held := make(chan struct{}), make(chan struct{})
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "The lease is renewed.", OnOpen: func([]byte) {
			close(opened)
			select {
			case <-held:
			case <-ctx.Done():
			}
		}})
		after := agent.send("Renew the lease.")
		select {
		case <-opened:
		case <-ctx.Done():
			t.Fatal("no machine opened the call that was to be under way")
		}
		for _, machine := range world.args.Instances {
			service.Instance(machine.Id).SetImage(image)
		}
		dana.newAgent("late", userTeeModel, sidecar.HarnessHedgeOff).requireRefused(ctx, "File the late one.", sidecar.InferErrorTeeUnverified, unmatched)
		if row := check(false, "E4: "+unmatched, ""); row.Status != computeservice.ComputeProviderStatusOut {
			t.Fatalf("the failed recheck left %+v", row)
		}
		if out := hour(); len(out) == 0 || slices.ContainsFunc(out, func(name string) bool { return strings.HasPrefix(name, userTeeSlug+"-") }) {
			t.Fatalf("the hour after the failed recheck lists %v", out)
		}
		dana.awaitEntry(ctx, userTeeModel, "gone", gone)
		if entry := userTeepEntry(dana.urListing(ctx), userTeepOtherModel); !listed(entry) {
			t.Fatalf("the other seller's model left too: %+v", entry)
		}
		close(held)
		if turn := agent.await(ctx, after); turn.failure != "" || turn.answer != "The lease is renewed." || len(turn.attestations) != 1 {
			t.Fatalf("the call under way ended with %q, %q", turn.answer, turn.failure)
		}
		agent.requireRefused(ctx, "File it now?", sidecar.InferErrorModelRefused, "the model does not resolve in the catalog")
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorModelRefused, "the model does not resolve in the catalog")
		world.requireUntaken(ptest)
		world.cutAt(ctx, 1, 3, dana)
		world.reached("the failed recheck")

		// Step 4: a review of the new image puts its profile in the next policy, in place of the old one's.
		relist := func() {
			world.editCatalog(ctx, func(answer *protocol.InferCatalogAnswer) {
				answer.Models = append(answer.Models, world.listedModel(world.seller.model, userTeeRegion))
			})
		}
		changes := &sidecar.ComputePolicyChangeSet{Remove: &sidecar.ComputePolicyRemovals{}}
		pinned := world.verified.Load().Provider(userTeeSlug)
		for _, profile := range pinned.Profiles {
			changes.Remove.Profiles = append(changes.Remove.Profiles, profile.Id)
		}
		for _, profile := range service.PolicyProvider().Profiles {
			if pinned.Profile(profile.Id) != nil {
				t.Fatalf("the rolled image matches the reviewed profile %s", profile.Id)
			}
			changes.Profiles = append(changes.Profiles, &sidecar.ComputePolicyProfileChange{Provider: userTeeSlug, Profile: profile})
		}
		rota.publish(ctx, changes, dana)
		if row := check(true, "a synthetic check of the new image", ""); row.Status != computeservice.ComputeProviderStatusGated {
			t.Fatalf("the recheck of the reviewed image left %+v", row)
		}
		relist()
		if back := hour(); !slices.Equal(back, before) {
			t.Fatalf("the hour after the new profile lists %v, wanted %v", back, before)
		}
		dana.awaitEntry(ctx, userTeeModel, "back", listed)
		agent.requireServed(ctx, "And now?", "Filed again.", userTeeRegion)
		world.cutAt(ctx, 2, 3, dana)

		// Also: the provider's public terms now bar embedding, which the next recheck reads.
		if row := check(false, "the public terms, read again", "The terms bar embedding (D-TEEP-9)."); row.Status != computeservice.ComputeProviderStatusOut {
			t.Fatalf("the recheck of the terms left %+v", row)
		}
		if out := hour(); slices.ContainsFunc(out, func(name string) bool { return strings.HasPrefix(name, userTeeSlug+"-") }) {
			t.Fatalf("the hour after the terms changed lists %v", out)
		}
		dana.awaitEntry(ctx, userTeeModel, "gone", gone)
		agent.requireRefused(ctx, "One last copy?", sidecar.InferErrorModelRefused, "the model does not resolve in the catalog")

		world.requireUntaken(ptest)
		if calls := len(world.provider.Calls()); calls != 0 {
			t.Fatalf("a failed recheck sent %d calls to a provider with no TEE", calls)
		}
		// a list of measurements the device or the broker had asked the provider for would be a request it refused
		world.requireScriptSpent(0)
		if calls := dana.modelCalls(ctx); len(calls) != 5 {
			t.Fatalf("the record holds %d model calls, wanted the five answered: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-8 prompt": "Juniper canary", "TEEP-8 answer": "Maple canary"})
	})
}

// TEEP-8's Also: a recheck that finds fewer than two machines of a model.
const userTeepFewInstancesWait = "not run: nothing counts a model's machines at a recheck. The rota judges E7 and records the result " +
	"(sidecarctl compute provider gate, computeservice.ComputeProviderStore.RecordGate), which pages nobody and names no model: " +
	"ComputeProviderGateAny is read only by the store and that command, the alarm kinds of computeservice have none for it, and " +
	"protocol.InferCatalogModel has no field for why a listed model is unavailable, so a failed check takes the whole provider's models out instead"
