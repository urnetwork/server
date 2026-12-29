//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-3: who holds the machine a model runs on. A model on machines nobody names reads "anonymous holder" wherever the
// person meets it, and the seller's word for where they are shows as the seller's word; a model with no TEE, and one on
// her own laptop, name no holder at all.
//
// Step 3, an enclave in her own Google Cloud project, is two tests of its own: TestE2eUserTee3CreateSheet, the sheet on
// her phone, and TestE2eUserTee3OwnCloudEnclave, the card of one she makes, on FS-145's clouds.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/sidecartest/fault"
)

const (
	// The whole holder line of the seller's model.
	userTeeHolderLine = "AP · anonymous holder · seller says it’s in " + userTeeRegion
	// The seller's disclosure.
	userTeeDisclosure = "inference:" + userTeeSlug
	// What the shared close calls the surfaces that name a holder, beside the app's view of the runs.
	userTeePicker   = "the model picker"
	userTeeTerminal = "ur harness"
	userTeeSheet    = "the sheet of a new machine"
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
	args := &userTeeWorldArgs{Instances: userTeeMachines(4), FirstTokenP95: 2 * time.Second, LocalModel: true}
	// the model with no TEE holds an agent's head too
	args.Direct = &directComputeExtension{catalog: widenDirectFixtureModel}
	args.Close = func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeePicker, "In a TEE at chutes · AP · anonymous holder", userTeeHolderLine)
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: it opens at seven.")
		closing.Screens().Says(userTeeLaptop, userTeeTerminal, userTeeHolderLine+" · provider trusted", computetest.ScriptedModelDefaultName+" · on this device")
		closing.Screens().Says(userTeePhone, userTeeView, directFixtureAnswer, `"label":"none"`)
	}
	runUserTeeCase(t, 3, args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		dana := world.addPerson(ctx, "user-tee-3-dana")

		// Step 1: the row she picks the model from, and ur's list of the same models.
		checkUserTeePickerHolders(t, dana)
		checkUserTeeListedHolders(ctx, t, dana)

		// She chats: in the app each message's attestation says who holds its machine, and in the terminal its badge does.
		agent := dana.newAgent("harbor-notes", userTeeModel, sidecar.HarnessHedgeOff)
		plantUserTee("answer", "Maple canary: it opens at seven.")
		plantUserTee("answer", "It closes at nine.")
		world.script("Maple canary: it opens at seven.", "It closes at nine.")
		turn := agent.prompt(ctx, "Juniper canary: when does the harbor open?")
		if turn.failure != "" || len(turn.attestations) != 1 || len(turn.labels) != 1 || turn.labels[0] != string(sidecar.ComputeLabelAp) {
			t.Fatalf("the app's message carries %d attestations under %v: %q", len(turn.attestations), turn.labels, turn.failure)
		}
		requireUserTeeAnonymousHolder(t, "the app's badge", turn.attestations[0], userTeeRegion)
		world.cutAt(ctx, 0, 1, dana)
		shown := agent.terminal(ctx, "And when does it close?")
		showUserTee(userTeeLaptop, userTeeTerminal, shown)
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
		showUserTee(userTeeLaptop, userTeeTerminal, shown)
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
		checkUserTeeNoHolder(ctx, world, dana)

		// Step 3's machine in her record: what her laptop writes of one is what her other device reads.
		checkUserTeeOwnCloudRecord(ctx, t, dana)
		world.requirePrivate(map[string]string{"TEE-3 prompt": "Juniper canary", "TEE-3 answer": "Maple canary", "TEE-3 prompt with no TEE": "Linden canary"})
	})
}

// She chats on a model with no TEE too, on her phone, once she read there what its provider can see and took it: the
// message's badge is that label alone and the call's record names nobody. The call is charged once, beside what the seller's cost her.
func checkUserTeeNoHolder(ctx context.Context, world *userTeeWorld, dana *userTeePerson) {
	t := world.t
	t.Helper()
	before, err := world.client(dana.device).Balance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	caller := world.attachDirectCaller(ctx, dana.network.Clients[1])
	if err := caller.InstallOnDevice(); err != nil {
		t.Fatal(err)
	}
	phone := dana.openPhone(ctx)
	encoded, err := phone.app.Disclosures()
	list := userReviewJson[sidecar.ComputeDisclosureList](t, encoded, err)
	index := slices.IndexFunc(list.Disclosures, func(view *sidecar.ComputeDisclosureView) bool { return view.Id == directFixtureDisclosure })
	if index < 0 || !list.Disclosures[index].Asks || list.Disclosures[index].Covered || list.Disclosures[index].Summary == "" {
		t.Fatalf("her phone does not ask before the first call with no TEE: %s", encoded)
	}
	if err := phone.app.AckDisclosure(directFixtureDisclosure); err != nil {
		t.Fatal(err)
	}
	chat := phone.newAgent("tide-notes", directFixtureModel, sidecar.HarnessHedgeOff)
	plantUserTee("answer", directFixtureAnswer)
	world.provider.Script(directFixtureTurn())
	turn := chat.prompt(ctx, "Linden canary: when is the next tide?")
	if turn.failure != "" || turn.answer != directFixtureAnswer || !slices.Equal(turn.labels, []string{string(sidecar.ComputeLabelNone)}) || len(turn.attestations) != 0 {
		t.Fatalf("a message of a model with no TEE carries %v and %v: %q, %q", turn.labels, turn.attestations, turn.answer, turn.failure)
	}

	if err := phone.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	calls := slices.DeleteFunc(dana.modelCalls(ctx), func(call *userTeeModelCall) bool { return call.runId != chat.runId })
	if len(calls) != 1 || calls[0].body.GetRoute() != sidecar.RecordModelCallRouteDirect || calls[0].body.GetAttestation() != nil {
		t.Fatalf("the record of the call with no TEE: %v; %s", calls, dana.recordState())
	}
	if settled := world.settleReceipt(ctx, world.keptDirectCall(caller, 1)); settled.State != computeledger.ComputeSettleSettled {
		t.Fatalf("the provider's signed receipt was not settled: %+v", settled)
	}
	after, err := world.client(dana.device).Balance(ctx)
	if err != nil || after.HeldNanoUsd != 0 || before.BalanceNanoUsd-after.BalanceNanoUsd != directFixtureCharge {
		t.Fatalf("the call with no TEE moved her balance from %+v to %+v, wanted %d less: %v", before, after, directFixtureCharge, err)
	}
	if count := len(world.provider.Calls()); count != 1 {
		t.Fatalf("the provider with no TEE served %d calls, wanted 1", count)
	}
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
	showUserTee(userTeeLaptop, userTeePicker, row.Privacy+"\n"+row.Worker.HolderLine)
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

// Plants the region a person picks for a machine of her own, which no service may learn. It is too short for plantUserTee,
// so the close looks for it raw alone.
func plantUserTeeRegion(region string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Plant(closing.currentCapture(), "region she picks", region)
	}
}

// TEE-3, step 3's create sheet: before she makes an enclave in her own Google Cloud project, her phone names Google
// Cloud as the machine's custodian, in the region she picked, for as long as the signed policy pins an image for that
// machine.
func TestE2eUserTee3CreateSheet(t *testing.T) {
	const region = "us-central1"
	args := &userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, Cloud: func(settings *sidecar.CloudSettings) {
		// a shape on each of Google's two kinds of confidential machine
		settings.Clouds[sidecar.CloudGcp].ShapeMachineTypes = map[string]string{"cpu-2": "c3-standard-4", "cpu-4": "n2d-standard-4"}
		// a version makes such a machine once its settings name the sign-in client and the kind's image
		settings.Gcp.OauthClientId = userEnc5OauthClient
		settings.Gcp.KindImages = map[string]string{
			sidecar.CloudKindAgentsEnclave: "projects/ur-images-test/global/images/family/ur-enclave",
			sidecar.CloudKindIndexer:       "projects/ur-images-test/global/images/family/ur-indexer",
		}
	}, Close: func(closing *caseClose) {
		leaveUserTeeChecks(closing, "a sheet is read before anything is made, so her record takes nothing of it")
		closing.Screens().Says(userTeePhone, userTeeSheet, "A1 · custodian: Google Cloud, "+region, "AP · custodian: Google Cloud, "+region)
	}}
	runUserTeeCase(t, 3, args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		// the signed release lists the image on each kind of machine from the start: what changes is what the policy pins
		evidence, root := world.seller.evidence, sha256.Sum256([]byte("user-tee enclave payload"))
		world.cloudRelease = newUserCloudRelease(t, evidence)
		google := world.cloudRelease.google
		tdx := google.TdxProfile("gcp-tdx-enclave", evidence.TdxImage("user-tee enclave"))
		snp := google.SnpProfile("gcp-snp-enclave", "user-tee enclave")
		tdx.PayloadRootSha256, snp.PayloadRootSha256 = hex.EncodeToString(root[:]), hex.EncodeToString(root[:])
		world.cloudRelease.list(sidecar.CloudGcp, tdx, snp)
		dana := world.addPerson(ctx, "user-tee-3-sheet")
		cloud := sdk.NewSidecarCloudSetupForTest(t, dana.network.Clients[1].Sidecar())
		plantUserTeeRegion(region)
		plan := func(ctx context.Context, kind string, size string) (*sdk.SidecarCloudPlan, error) {
			t.Helper()
			callback, answers := connect.NewBlockingApiCallback[*sdk.SidecarCloudPlan](ctx)
			cloud.Plan(&sdk.SidecarCloudSpec{Cloud: sidecar.CloudGcp, Kind: kind, Region: region, Size: size}, callback)
			select {
			case answer := <-answers:
				if answer.Error == nil && answer.Result == nil {
					t.Fatalf("her phone answered neither a plan of %s nor an error", kind)
				}
				return answer.Result, answer.Error
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// Her sheet for a machine reads want, and says what the label means wherever it shows one.
		requireSheet := func(kind string, size string, want string) {
			t.Helper()
			planned, err := plan(ctx, kind, size)
			if err != nil {
				t.Fatalf("her phone plans no %s of %s: %v", kind, size, err)
			}
			line := ""
			if planned.Label != "" || planned.Holder != "" {
				line = planned.Label + " · custodian: " + planned.Holder + ", " + planned.Spec.Region
			}
			if line != want || (planned.Disclosure == "") != (want == "") {
				t.Fatalf("her phone's sheet for %s of %s reads %q, %q, wanted %q", kind, size, line, planned.Disclosure, want)
			}
			showUserTee(userTeePhone, userTeeSheet, line+"\n"+planned.Disclosure)
		}
		// No evidence of such a machine could pass, so there is no sheet that could name its custodian: the wizard refuses
		// to plan what it could not check (sidecar/cloud_wizard.go, canMake).
		requireNoSheet := func(size string) {
			t.Helper()
			planned, err := plan(ctx, sidecar.CloudKindAgentsEnclave, size)
			if err == nil || !strings.Contains(err.Error(), sidecar.CloudCodeNotReleased) || !strings.Contains(err.Error(), "the policy pins no enclave image there") {
				t.Fatalf("her phone answered a machine whose image no policy pins with %+v, %v", planned, err)
			}
		}

		requireNoSheet("cpu-2")

		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			policy.Providers = append(policy.Providers, &sidecar.ComputePolicyProvider{
				Id: sidecar.EnclaveProviderGcp, Cpus: []string{sidecar.ComputePolicyCpuTdx, sidecar.ComputePolicyCpuSnp}, Label: sidecar.ComputeLabelA1,
				Schemes: []string{sidecar.ComputePolicySchemeEnclave, sidecar.ComputePolicySchemeEnclaveSession, sidecar.ComputePolicySchemeEnclaveSshSetup},
				Roots:   google.Roots(), Models: []*sidecar.ComputePolicyModel{},
				Profiles: []*sidecar.ComputePolicyProfile{tdx, snp},
			})
		})
		dana.fetchPolicy(ctx)
		world.cutAt(ctx, 0, 1, dana)
		// the first look has the signed release read in the background, and no enclave has a sheet until then
		awaitPassiveVaultT3(t, ctx, "the sheet of an enclave whose image the policy pins", func(ctx context.Context) (bool, error) {
			_, err := plan(ctx, sidecar.CloudKindAgentsEnclave, "cpu-2")
			return err == nil, nil
		})
		requireSheet(sidecar.CloudKindAgentsEnclave, "cpu-2", "A1 · custodian: Google Cloud, "+region)
		requireSheet(sidecar.CloudKindAgentsEnclave, "cpu-4", "AP · custodian: Google Cloud, "+region)
		// a plain VM is no enclave, whoever holds it
		requireSheet(sidecar.CloudKindIndexer, "cpu-2", "")

		// the next policy takes the images away, and the name with them
		world.publishPolicy(nil)
		dana.fetchPolicy(ctx)
		requireNoSheet("cpu-2")

		if calls, requests := world.sentCounts(); calls != 0 || requests != 0 {
			t.Fatalf("reading the sheet sent %d calls and %d requests", calls, requests)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
	})
}

// Has her laptop write what its cloud wizard does of an agents' enclave in her own project, by the recorder the wizard
// takes: that it runs, with who holds the machine, and that she stopped it. Her other device reads both from her vault.
// The cloud, its machine and the evidence are the schedule's (TestE2eUserTee3OwnCloudEnclave).
func checkUserTeeOwnCloudRecord(ctx context.Context, t testing.TB, dana *userTeePerson) {
	t.Helper()
	laptop, enclaveId, sidecarId := dana.running, sidecar.NewId(), sidecar.NewId()
	payloadRoot := sha256.Sum256([]byte("a fixture's payload root"))
	bootstrap, err := proto.MarshalOptions{Deterministic: true}.Marshal(&protocol.EnclaveBootstrap{
		EnclaveId: enclaveId.Bytes(), Incarnation: 1, NetworkId: laptop.Identity().NetworkId.Bytes(), SidecarId: laptop.Identity().SidecarId.Bytes(),
		Role: protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, ImageVersion: "fixture", PayloadRootSha256: payloadRoot[:],
		Cloud: sidecar.CloudGcp,
	})
	if err != nil {
		t.Fatal(err)
	}
	attestation := &protocol.AttestationResult{Provider: sidecar.CloudGcp, Label: string(sidecar.ComputeLabelAp), Custodian: "Google Cloud"}
	attested, err := proto.MarshalOptions{Deterministic: true}.Marshal(attestation)
	if err != nil {
		t.Fatal(err)
	}
	store, err := laptop.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(ctx, enclaveId)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write(ctx, read, &sidecar.EnclaveSettingsFile{
		Version: 1, EnclaveId: enclaveId, Name: "harbor-cloud", Shape: "cpu-4", Role: "agents", Provider: sidecar.CloudGcp, Label: attestation.Label,
		Egress: string(sidecar.EnclaveEgressAuto), Incarnations: []*sidecar.EnclaveProvisionState{{
			Incarnation: 1, Step: sidecar.EnclaveStepRunning, Tries: 1, Bootstrap: bootstrap, Attestation: attested, SidecarId: &sidecarId,
			StepMs: time.Now().UnixMilli(),
		}},
	}); err != nil {
		t.Fatalf("write the settings of her enclave: %v", err)
	}
	recorder, err := laptop.EnclaveRecorder(store)
	if err != nil {
		t.Fatal(err)
	}
	target := sidecar.EnclaveLifecycleTarget{EnclaveId: enclaveId, Incarnation: 1, SidecarId: sidecarId}
	if err := recorder.Running(ctx, target, sidecar.EnclaveReadiness{HarnessServing: true, CardsTakenOver: true}); err != nil {
		t.Fatalf("record that her enclave runs: %v", err)
	}
	if err := recorder.Stop(ctx, target, sidecar.EnclaveStopRecord{Cause: sidecar.EnclaveStopPerson}); err != nil {
		t.Fatalf("record that she stopped it: %v", err)
	}
	if err := dana.writer.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err := dana.reader.Sync(ctx, dana.vaultId); err != nil {
		t.Fatal(err)
	}
	entries, _ := dana.reader.EntriesOfKinds(dana.vaultId, 0, sidecar.RecordKindEnclave)
	bodies := []*protocol.EnclaveEntryBody{}
	for _, entry := range entries {
		body := &protocol.EnclaveEntryBody{}
		if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || entry.BodyGeneric || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), laptop.Identity().SidecarId.Bytes()) {
			t.Fatalf("her other device reads an enclave entry as %s: %+v", entry.State, entry.Header.Header)
		}
		if err := proto.Unmarshal(entry.Body, body); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(body.GetEnclaveId(), enclaveId.Bytes()) || !bytes.Equal(body.GetSidecarId(), sidecarId.Bytes()) || body.GetIncarnation() != 1 ||
			body.GetProvider() != sidecar.CloudGcp || body.GetRole() != uint32(protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS) {
			t.Fatalf("her other device reads another enclave: %v", body)
		}
		bodies = append(bodies, body)
	}
	if len(bodies) != 2 || !proto.Equal(bodies[0].GetAttestation(), attestation) || bodies[0].GetCause() != 0 ||
		bodies[1].GetAttestation() != nil || bodies[1].GetCause() == 0 || bodies[0].GetEvent() == bodies[1].GetEvent() {
		t.Fatalf("her other device reads %v, want that her enclave runs and that she stopped it", bodies)
	}
}

// TEE-3, step 3's card: an agents' enclave she makes in her own Google Cloud project names Google Cloud as its
// custodian once her device verified the machine's evidence, and one whose machine gave none names nobody.
func TestE2eUserTee3OwnCloudEnclave(t *testing.T) {
	runUserOwnCloudSchedule(t, "TEE-3", 2, fault.Tee3OwnCloudHolder)
}
