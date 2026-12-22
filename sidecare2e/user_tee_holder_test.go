//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-3: who holds the machine a model runs on. A model on machines nobody names reads "anonymous holder" wherever the
// person meets it, and the seller's word for where they are shows as the seller's word; a model with no TEE, and one on
// her own laptop, name no holder at all.
//
// Step 3, an enclave in her own Google Cloud project, is two tests of its own: TestE2eUserTee3CreateSheet, the sheet on
// her phone, and TestE2eUserTee3OwnCloudEnclave, the card of one she makes, on FS-145's clouds.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/fault"
)

const (
	// The whole holder line of the seller's model.
	userTeeHolderLine = "AP · anonymous holder · seller says it’s in " + userTeeRegion
	// The seller's disclosure.
	userTeeDisclosure = "inference:" + userTeeSlug
)

// text names the seller's region only as what the seller says, and no custodian: no evidence named one.
func requireUserTeeClaimOnly(t testing.TB, surface string, text string) {
	t.Helper()
	if strings.Count(text, userTeeRegion) != strings.Count(text, "seller says it’s in "+userTeeRegion) {
		t.Fatalf("%s states the region as a fact:\n%s", surface, text)
	}
	if strings.Contains(strings.ToLower(text), "custodian") {
		t.Fatalf("%s names a custodian:\n%s", surface, text)
	}
}

// See INTEGRATION.md, TEE-3.
func TestE2eUserTee3(t *testing.T) {
	runUserTeeCase(t, 3, &userTeeWorldArgs{Instances: userTeeMachines(4), FirstTokenP95: 2 * time.Second, LocalModel: true}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		dana := world.addPerson(ctx, "user-tee-3-dana")

		// Step 1: the row she picks the model from, and ur's list of the same models.
		checkUserTeePickerHolders(t, dana)
		checkUserTeeListedHolders(ctx, t, dana)

		// She chats: in the app each message's attestation says who holds its machine, and in the terminal its badge does.
		agent := dana.newAgent("harbor-notes", userTeeModel, sidecar.HarnessHedgeOff)
		world.script("Maple canary: it opens at seven.", "It closes at nine.")
		turn := agent.prompt(ctx, "Juniper canary: when does the harbor open?")
		if turn.failure != "" || len(turn.attestations) != 1 || len(turn.labels) != 1 || turn.labels[0] != string(sidecar.ComputeLabelAp) {
			t.Fatalf("the app's message carries %d attestations under %v: %q", len(turn.attestations), turn.labels, turn.failure)
		}
		requireUserTeeAnonymousHolder(t, "the app's badge", turn.attestations[0], userTeeRegion)
		world.cutAt(ctx, 0, 1, dana)
		shown := agent.terminal(ctx, "And when does it close?")
		if !strings.Contains(shown, "It closes at nine.") || !strings.Contains(shown, "── "+userTeeModel+" · "+userTeeHolderLine+" · provider trusted") {
			t.Fatalf("the terminal's badge does not name the model, its label and who holds the machine:\n%s", shown)
		}
		requireUserTeeClaimOnly(t, "the terminal", shown)

		// A model on her own laptop has no holder to name.
		if err := world.local.Script(&computetest.ScriptedTurn{Text: []string{"Noted here."}, Usage: &sidecar.InferUsage{InputTokens: 20, OutputTokens: 4}}); err != nil {
			t.Fatal(err)
		}
		local := dana.newAgent("local-notes", computetest.ScriptedModelDefaultName, sidecar.HarnessHedgeOff)
		shown = local.terminal(ctx, "Note the opening hours.")
		if !strings.Contains(shown, "Noted here.") || !strings.Contains(shown, "── "+computetest.ScriptedModelDefaultName+" · on this device") || strings.Contains(shown, "holder") {
			t.Fatalf("the local model's badge:\n%s", shown)
		}

		// Step 2: her other device reads the same in the record.
		calls := dana.modelCalls(ctx)
		if len(calls) != 3 {
			t.Fatalf("the record holds %d calls, wanted the seller's two and the local one: %s", len(calls), dana.recordState())
		}
		sellerCount := 0
		for _, call := range calls {
			attestation := call.body.GetAttestation()
			if call.runId != agent.runId {
				if attestation.GetHolder() != "" || attestation.GetCustodian() != "" || attestation.GetRegionClaim() != "" {
					t.Fatalf("the local call's record names a holder: %v", attestation)
				}
				continue
			}
			sellerCount += 1
			requireUserTeeAnonymousHolder(t, "the record", attestation, userTeeRegion)
		}
		if sellerCount != 2 {
			t.Fatalf("the record holds %d of the seller's calls, wanted 2", sellerCount)
		}

		// Step 4, and the next version's: the text says what it must and asks nothing on either device.
		checkUserTeeDisclosure(ctx, world, dana, agent)
		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEE-3 prompt": "Juniper canary", "TEE-3 answer": "Maple canary"})
	})
}

// result is a TEE's at AP on a machine whose holder no evidence named, region the seller's claim.
func requireUserTeeAnonymousHolder(t testing.TB, surface string, result *protocol.AttestationResult, region string) {
	t.Helper()
	if result.GetProvider() != userTeeSlug || result.GetLabel() != string(sidecar.ComputeLabelAp) || result.GetHolder() != "anonymous" ||
		result.GetCustodian() != "" || result.GetRegionClaim() != region || result.GetVerifiedMillis() <= 0 {
		t.Fatalf("%s says %v", surface, result)
	}
}

// Step 1's row: the seller, the label, the holder and the price, the region apart as the seller's claim. A provider with
// no TEE says it sees the work, and her own laptop's model that it stays there.
func checkUserTeePickerHolders(t testing.TB, dana *userTeePerson) {
	t.Helper()
	encoded, err := dana.app.Models().Picker("chat", true)
	if err != nil {
		t.Fatal(err)
	}
	picker := &sidecar.InferPicker{}
	if err := json.Unmarshal([]byte(encoded), picker); err != nil {
		t.Fatal(err)
	}
	row := picker.Entry(userTeeModel)
	if row == nil || row.Worker == nil || row.Disabled != "" {
		t.Fatalf("the picker does not offer the seller's model: %+v", row)
	}
	if line := row.Privacy + " · " + row.Price; line != "In a TEE at chutes · AP · anonymous holder · per token · $0.01 in / $0.04 out per M" {
		t.Fatalf("the picker's row reads %q", line)
	}
	if row.Worker.HolderLine != userTeeHolderLine {
		t.Fatalf("the row's holder line reads %q", row.Worker.HolderLine)
	}
	kindCounts := map[sidecar.InferCatalogKind]int{}
	for _, other := range picker.Rows {
		if other.Worker == nil || other.Mentor != nil {
			continue
		}
		kindCounts[other.Worker.Kind] += 1
		requireUserTeeClaimOnly(t, "the picker's "+other.Id, other.Privacy+" "+other.Worker.HolderLine)
		if other.Worker.Kind != sidecar.InferCatalogKindTee && (other.Worker.HolderLine != "" || strings.Contains(other.Privacy, "holder")) {
			t.Fatalf("%s has no TEE and names a holder: %q %q", other.Id, other.Privacy, other.Worker.HolderLine)
		}
	}
	if kindCounts[sidecar.InferCatalogKindTee] != 1 || kindCounts[sidecar.InferCatalogKindDirect] == 0 || kindCounts[sidecar.InferCatalogKindLocal] == 0 {
		t.Fatalf("the picker shows %v, wanted the seller's model beside one with no TEE and one on this laptop", kindCounts)
	}
}

// The same row from ur models, where no other row names a holder, and from ur models --tee the region as the claim it is.
func checkUserTeeListedHolders(ctx context.Context, t testing.TB, dana *userTeePerson) {
	t.Helper()
	output := dana.ur(ctx, "models")
	requireUserTeeClaimOnly(t, "ur models", output)
	seller, others := "", 0
	for line := range strings.Lines(output) {
		model, row, ok := strings.Cut(strings.TrimSpace(line), " · ")
		switch {
		case !ok:
		case model == userTeeModel:
			seller += row
		case strings.Contains(row, "holder"):
			t.Fatalf("ur models names a holder in the row of %s: %s", model, row)
		default:
			others += 1
		}
	}
	if !strings.Contains(seller, "In a TEE at chutes · AP · anonymous holder") || others < 2 {
		t.Fatalf("ur models does not say who holds the seller's machines:\n%s", output)
	}
	output = dana.ur(ctx, "models", "--tee")
	requireUserTeeClaimOnly(t, "ur models --tee", output)
	if !strings.Contains(output, "    "+userTeeHolderLine+"\n") {
		t.Fatalf("ur models --tee does not say who holds the seller's machines:\n%s", output)
	}
}

// The seller's disclosure as a device holds it, asking nothing.
func (self *userTeePerson) disclosure(list *sidecar.ComputeDisclosureList, version uint32) *sidecar.ComputeDisclosureView {
	self.world.t.Helper()
	for _, view := range list.Disclosures {
		if view.Id != userTeeDisclosure {
			continue
		}
		if view.Version != version || view.Asks || view.AsksText != "asks nothing" || !view.Covered {
			self.world.t.Fatalf("the seller's disclosure is version %d, asks %t (%q) and covers a use %t, wanted version %d asking nothing",
				view.Version, view.Asks, view.AsksText, view.Covered, version)
		}
		return view
	}
	self.world.t.Fatalf("policy %d carries no %s", list.PolicyVersion, userTeeDisclosure)
	return nil
}

// The text on every device before and after the next policy's version of it: in the app, in ur and on her other device.
func checkUserTeeDisclosure(ctx context.Context, world *userTeeWorld, dana *userTeePerson, agent *userTeeAgent) {
	t := world.t
	t.Helper()
	read := func(version uint32) []*sidecar.ComputeDisclosureView {
		t.Helper()
		views := []*sidecar.ComputeDisclosureView{}
		app, err := dana.app.Disclosures()
		if err != nil {
			t.Fatal(err)
		}
		for _, encoded := range []string{app, dana.ur(ctx, "disclosures", "--json")} {
			list := &sidecar.ComputeDisclosureList{}
			if err := json.Unmarshal([]byte(encoded), list); err != nil {
				t.Fatal(err)
			}
			views = append(views, dana.disclosure(list, version))
		}
		for _, device := range dana.network.Clients {
			list, err := device.Sidecar().ComputeDisclosures(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			views = append(views, dana.disclosure(list, version))
		}
		return views
	}
	first := read(1)[0].Summary

	published := userTeePublishedText(t, userTeeDisclosure)
	world.publishPolicy(func(policy *sidecar.ComputePolicy) {
		for index, disclosure := range policy.Disclosures {
			if disclosure.Id == userTeeDisclosure {
				next := world.fakePolicy.Disclosure(userTeeDisclosure, 2, time.Now().UTC())
				next.Locales = []*sidecar.ComputePolicyDisclosureText{published}
				policy.Disclosures[index] = next
			}
		}
	})
	dana.fetchPolicy(ctx)
	for _, view := range read(2) {
		exposed := strings.Join(view.Exposed, "\n")
		if view.Summary == first || view.Summary != published.Summary ||
			!strings.Contains(exposed, "Who holds the machine, and where it is: neither Chutes nor this device can tell.") ||
			!strings.Contains(exposed, "its holder can see the size and timing of each piece of the answer") {
			t.Fatalf("the next policy's text does not say who holds the machine and what the stream's shape shows: %q\n%s", view.Summary, exposed)
		}
	}
	if output := dana.ur(ctx, "disclosures"); !strings.Contains(output, userTeeDisclosure+"  version 2") || !strings.Contains(output, published.Summary) {
		t.Fatalf("ur disclosures does not list the new version:\n%s", output)
	}

	// she is asked nothing: her next message goes as the last did
	world.script("Until nine.")
	turn := agent.prompt(ctx, "Until when tonight?")
	if turn.failure != "" || turn.answer != "Until nine." || len(turn.attestations) != 1 {
		t.Fatalf("the message after the new version was not answered: %q, %q", turn.answer, turn.failure)
	}
	requireUserTeeAnonymousHolder(t, "the app's badge", turn.attestations[0], userTeeRegion)
}

// The English text the design publishes under id.
func userTeePublishedText(t testing.TB, id string) *sidecar.ComputePolicyDisclosureText {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "sidecar", "testdata", "disclosure", "disclosures.json"))
	if err != nil {
		t.Fatal(err)
	}
	disclosures := []*sidecar.ComputePolicyDisclosure{}
	if err := json.Unmarshal(data, &disclosures); err != nil {
		t.Fatal(err)
	}
	for _, disclosure := range disclosures {
		if disclosure.Id == id {
			return disclosure.English()
		}
	}
	t.Fatalf("the published texts hold no %s", id)
	return nil
}

// TEE-3, step 3's create sheet: before she makes an enclave in her own Google Cloud project, her phone names Google
// Cloud as the machine's custodian, in the region she picked, for as long as the signed policy pins an image for that
// machine.
func TestE2eUserTee3CreateSheet(t *testing.T) {
	const region = "us-central1"
	args := &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Cloud: func(settings *sidecar.CloudSettings) {
		// a shape on each of Google's two kinds of confidential machine
		settings.Clouds[sidecar.CloudGcp].ShapeMachineTypes = map[string]string{"cpu-2": "c3-standard-4", "cpu-4": "n2d-standard-4"}
	}}
	runUserTeeCase(t, 3, args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		dana := world.addPerson(ctx, "user-tee-3-sheet")
		cloud := sdk.NewSidecarCloudSetupForTest(t, dana.network.Clients[1].Sidecar())
		// Her sheet for a machine reads want, and says what the label means wherever it shows one.
		requireSheet := func(kind string, size string, want string) {
			t.Helper()
			callback, answers := connect.NewBlockingApiCallback[*sdk.SidecarCloudPlan](ctx)
			cloud.Plan(&sdk.SidecarCloudSpec{Cloud: sidecar.CloudGcp, Kind: kind, Region: region, Size: size}, callback)
			var plan *sdk.SidecarCloudPlan
			select {
			case answer := <-answers:
				if plan = answer.Result; answer.Error != nil || plan == nil {
					t.Fatalf("her phone plans no %s of %s: %v", kind, size, answer.Error)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			line := ""
			if plan.Label != "" || plan.Holder != "" {
				line = plan.Label + " · custodian: " + plan.Holder + ", " + plan.Spec.Region
			}
			if line != want || (plan.Disclosure == "") != (want == "") {
				t.Fatalf("her phone's sheet for %s of %s reads %q, %q, wanted %q", kind, size, line, plan.Disclosure, want)
			}
		}

		// no evidence of such a machine could pass yet, so nobody is named
		requireSheet(sidecar.CloudKindAgentsEnclave, "cpu-2", "")

		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			evidence := world.seller.evidence
			root := sha256.Sum256([]byte("user-tee enclave payload"))
			tdx := evidence.TdxProfile("gcp-tdx-enclave", evidence.TdxImage("user-tee enclave"), false)
			snp := evidence.SnpProfile("gcp-snp-enclave", evidence.SnpImage("user-tee enclave"))
			tdx.PayloadRootSha256, snp.PayloadRootSha256 = hex.EncodeToString(root[:]), hex.EncodeToString(root[:])
			policy.Providers = append(policy.Providers, &sidecar.ComputePolicyProvider{
				Id: sidecar.EnclaveProviderGcp, Cpus: []string{sidecar.ComputePolicyCpuTdx, sidecar.ComputePolicyCpuSnp}, Label: sidecar.ComputeLabelA1,
				Schemes: []string{sidecar.ComputePolicySchemeEnclave, sidecar.ComputePolicySchemeEnclaveSession, sidecar.ComputePolicySchemeEnclaveSshSetup},
				Roots:   []*sidecar.ComputePolicyProviderRoot{}, Models: []*sidecar.ComputePolicyModel{},
				Profiles: []*sidecar.ComputePolicyProfile{tdx, snp},
			})
		})
		dana.fetchPolicy(ctx)
		world.cutAt(ctx, 0, 1, dana)
		requireSheet(sidecar.CloudKindAgentsEnclave, "cpu-2", "A1 · custodian: Google Cloud, "+region)
		requireSheet(sidecar.CloudKindAgentsEnclave, "cpu-4", "AP · custodian: Google Cloud, "+region)
		// a plain VM is no enclave, whoever holds it
		requireSheet(sidecar.CloudKindIndexer, "cpu-2", "")

		// the next policy takes the images away, and the name with them
		world.publishPolicy(nil)
		dana.fetchPolicy(ctx)
		requireSheet(sidecar.CloudKindAgentsEnclave, "cpu-2", "")

		if calls, requests := world.sentCounts(); calls != 0 || requests != 0 {
			t.Fatalf("reading the sheet sent %d calls and %d requests", calls, requests)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
	})
}

// TEE-3, step 3's card: an agents' enclave she makes in her own Google Cloud project names Google Cloud as its
// custodian once her device verified the machine's evidence, and one whose machine gave none names nobody.
func TestE2eUserTee3OwnCloudEnclave(t *testing.T) {
	const checkpointCount = 2
	qualification := readUserTeeQualification(t, "TEE-3")
	restartAt := -1
	if qualification != nil {
		if qualification.chaos {
			seed, err := strconv.ParseUint(qualification.seed, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			restartAt = int(seed % checkpointCount)
			qualification.faults = 1
		}
		qualification.completed = true
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		sidecart3.Run(t, func(net *fault.Net) *fault.Schedule { return fault.Tee3OwnCloudHolder(net, restartAt) }, nil)
	})
	qualification.report(t)
}
