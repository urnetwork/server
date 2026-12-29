//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The compute rota at a sitting, as TEEP-7, TEEP-8, TEEP-10 and TEEP-11 need it: the production pipeline builds each
// policy from the one in force and its reviewed changes, holds it to a release's rules and has it signed, and the
// broker and every device take it as they take any other.
package sidecare2e

import (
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
	// The second seller, which the policy names and the broker lists but does not buy from, the name its text gives it,
	// and its disclosure.
	userTeepOther           = "ptest"
	userTeepOtherName       = "Ptest"
	userTeepOtherModel      = userTeepOther + "-" + userTeeModelPart + "-off"
	userTeepOtherDisclosure = "inference:" + userTeepOther
)

// Has the broker and each device take a new policy, gate result or catalog at their next question of it, and ends the
// case in the shared close, her app having shown her says.
func userTeepArgs(args *userTeeWorldArgs, says ...string) *userTeeWorldArgs {
	args.Close = func(closing *caseClose) {
		leaveUserTeeChecks(closing, userTeeRecorded)
		closing.Screens().Says(userTeeLaptop, userTeeView, says...)
	}
	args.Broker = func(settings *computeservice.ComputeEngineSettings) {
		settings.Providers.StatusMaxAge, settings.Broker.CatalogCacheMaxAge = 0, 0
	}
	args.Infer = func(settings *sidecar.InferSettings) { settings.RemoteCatalogMaxAge = time.Second }
	return args
}

// See the file header.
type userTeepRota struct {
	world *userTeeWorld
	// What only staging may say, one entry each.
	registry []string
	// Whether the external audit of the device's TEE checks has passed.
	auditPassed bool
}

// A rota over the world, whose registry names one provider.
func newUserTeepRota(world *userTeeWorld) *userTeepRota {
	return &userTeepRota{world: world, registry: []string{"Synthetic Provider Q"}}
}

// The production pipeline's builder. Every name the policy in force and changes show has a recorded agreement.
func (self *userTeepRota) builder(changes *sidecar.ComputePolicyChangeSet) *sidecar.ComputePolicyBuilder {
	policy := self.world.verified.Load()
	names := []string{}
	named := func(disclosureId string) {
		_, slug, _ := strings.Cut(disclosureId, ":")
		names = append(names, slug)
	}
	for _, provider := range policy.Providers {
		names = append(names, provider.Id)
	}
	for _, provider := range policy.Direct.Providers {
		names = append(names, provider.Slug)
	}
	for _, disclosure := range policy.Disclosures {
		named(disclosure.Id)
	}
	if changes != nil {
		for _, provider := range changes.Providers {
			names = append(names, provider.Id)
		}
		for _, change := range changes.Disclosures {
			named(change.Disclosure.Id)
		}
	}
	return userTeepBuilder(self.world, &sidecar.ComputePolicyProductionRelease{
		DenyIdentifiers: self.registry, ApprovedIdentities: names, ExternalAuditPassed: self.auditPassed,
	})
}

// A builder under release's rules, or the staging policy's for nil. The fixture's vendor floors and its sellers'
// transports are newer than the oldest release, so a sitting has said that every release reads both.
func userTeepBuilder(world *userTeeWorld, release *sidecar.ComputePolicyProductionRelease) *sidecar.ComputePolicyBuilder {
	settings := sidecar.DefaultComputePolicyBuildSettings()
	settings.SellerPolicySignable, settings.TeeTransportSignable = true, true
	return sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{
		Settings: settings, Staging: release == nil, ProductionRelease: release, Clock: world.fakePolicy.Clock(),
	})
}

// The next policy with changes, signed, or why the pipeline refuses it.
func (self *userTeepRota) sign(changes *sidecar.ComputePolicyChangeSet) (*computetest.FakeSignedPolicy, error) {
	changes = self.withAudits(changes)
	return userTeepSign(self.world, self.builder(changes), self.world.verified.Load(), changes)
}

// changes with the audit's state in every direct provider's and enclave's text that they leave alone: a production policy
// states it in those too (sidecar's checkAudit), and the fixture's texts for them have no such line. A TEE provider's text
// is the case's own to change.
func (self *userTeepRota) withAudits(changes *sidecar.ComputePolicyChangeSet) *sidecar.ComputePolicyChangeSet {
	self.world.t.Helper()
	whole := *changes
	whole.Disclosures = slices.Clone(changes.Disclosures)
	policy := self.world.verified.Load()
	for _, disclosure := range policy.Disclosures {
		family, slug, _ := strings.Cut(disclosure.Id, ":")
		line, passed := "", false
		switch {
		case family == string(sidecar.ComputeDisclosureFamilyInference) && policy.DirectProvider(slug) != nil:
			line, passed = sidecar.ComputePolicyDirectAuditLine, self.auditPassed
		case family == string(sidecar.ComputeDisclosureFamilyEnclave):
			line = sidecar.ComputePolicyEnclaveAuditLine
		default:
			continue
		}
		text := disclosure.English()
		changed := slices.ContainsFunc(changes.Disclosures, func(change *sidecar.ComputePolicyDisclosureChange) bool { return change.Disclosure.Id == disclosure.Id })
		removed := changes.Remove != nil && slices.Contains(changes.Remove.Disclosures, disclosure.Id)
		if changed || removed || slices.Contains(text.Exposed, line) != passed {
			continue
		}
		if passed {
			text = userTeepText(self.world.t, text, line)
		} else {
			text = userTeepText(self.world.t, text, "", line)
		}
		whole.Disclosures = append(whole.Disclosures, self.fact(disclosure.Id, text))
	}
	return &whole
}

// The policy after previous with changes, built and signed as builder's kind of release is.
func userTeepSign(world *userTeeWorld, builder *sidecar.ComputePolicyBuilder, previous *sidecar.ComputePolicy, changes *sidecar.ComputePolicyChangeSet) (*computetest.FakeSignedPolicy, error) {
	built, err := builder.Build(&sidecar.ComputePolicyBuildArgs{Previous: previous, Changes: changes})
	if err != nil {
		return nil, err
	}
	policy, err := builder.CheckSignable(built.Document)
	if err != nil {
		return nil, err
	}
	signer := computetest.FakePolicySignerPolicy
	if builder.Staging() {
		signer = computetest.FakePolicySignerStaging
	}
	signature, err := world.fakePolicy.SignBytes(built.Document, signer)
	if err != nil {
		return nil, err
	}
	return &computetest.FakeSignedPolicy{Version: policy.Version, Policy: policy, Document: built.Document, Signature: signature, Signer: signer}, nil
}

// Signs and publishes the next policy with changes, and has each person's devices fetch it.
func (self *userTeepRota) publish(ctx context.Context, changes *sidecar.ComputePolicyChangeSet, people ...*userTeePerson) {
	self.world.t.Helper()
	signed, err := self.sign(changes)
	if err != nil {
		self.world.t.Fatalf("the pipeline refused the next policy: %v", err)
	}
	self.world.publishSigned(signed)
	for _, person := range people {
		person.fetchPolicy(ctx)
	}
}

// The next version of the disclosure id with text, whose facts changed.
func (self *userTeepRota) fact(id string, text *sidecar.ComputePolicyDisclosureText) *sidecar.ComputePolicyDisclosureChange {
	self.world.t.Helper()
	version, grace := uint32(1), uint32(14)
	if before := self.world.verified.Load().Disclosure(id); before != nil {
		version, grace = before.Version+1, before.GraceDays
	}
	return &sidecar.ComputePolicyDisclosureChange{Change: sidecar.ComputePolicyDisclosureFact, Disclosure: &sidecar.ComputePolicyDisclosure{
		Id: id, Version: version, GraceDays: grace, Locales: []*sidecar.ComputePolicyDisclosureText{text},
	}}
}

// Records result as the rota does with `sidecarctl compute provider gate`, which this binary cannot link: the row after.
func (self *userTeepRota) record(ctx context.Context, result *computeservice.ComputeProviderGateResult) *computeservice.ComputeProviderRow {
	t := self.world.t
	t.Helper()
	db, err := self.world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	result.By = "rota-a"
	row, err := computeservice.NewComputeProviderStore(db, self.world.settings.Providers).RecordGate(ctx, computeservice.ComputeProviderIdChutes, result, self.world.clock.Now())
	if err != nil {
		t.Fatalf("record %s: %v", result.Gate, err)
	}
	return row
}

// Requires the pipeline to refuse the next policy with changes, saying why.
func (self *userTeepRota) requireRefused(changes *sidecar.ComputePolicyChangeSet, why string) {
	self.world.t.Helper()
	signed, err := self.sign(changes)
	if err == nil {
		self.world.t.Fatalf("the pipeline signed policy %d, wanted it refused: %s", signed.Version, why)
	}
	if !strings.Contains(err.Error(), why) {
		self.world.t.Fatalf("the pipeline refused with %v, wanted %q", err, why)
	}
}

// text with its line about what could be exposed that starts with head replaced by lines, or lines added where head is
// empty.
func userTeepText(t testing.TB, text *sidecar.ComputePolicyDisclosureText, head string, lines ...string) *sidecar.ComputePolicyDisclosureText {
	t.Helper()
	next := *text
	next.Exposed, next.Private = slices.Clone(text.Exposed), slices.Clone(text.Private)
	if head == "" {
		next.Exposed = append(next.Exposed, lines...)
		return &next
	}
	index := slices.IndexFunc(next.Exposed, func(line string) bool { return strings.HasPrefix(line, head) })
	if index < 0 {
		t.Fatalf("the text has no line on %q", head)
	}
	next.Exposed = slices.Replace(next.Exposed, index, index+1, lines...)
	return &next
}

// text in the words of a provider called name in place of the seller.
func userTeepNamed(text *sidecar.ComputePolicyDisclosureText, name string) *sidecar.ComputePolicyDisclosureText {
	named := func(line string) string { return strings.ReplaceAll(line, "Chutes", name) }
	other := &sidecar.ComputePolicyDisclosureText{Locale: text.Locale, Summary: named(text.Summary)}
	for _, line := range text.Exposed {
		other.Exposed = append(other.Exposed, named(line))
	}
	for _, line := range text.Private {
		other.Private = append(other.Private, named(line))
	}
	return other
}

// Adds a second seller of the model, which the policy names beside the first and the broker lists whatever else it
// does. Both disclosures stand at version 1 with text. The second seller's row is the broker's own word: it buys
// nothing there, so no call may ever reach it.
func (self *userTeeWorld) addBeside(text *sidecar.ComputePolicyDisclosureText) *userTeeOtherSeller {
	self.t.Helper()
	other := self.addSeller(userTeepOther, 100, userTeeWeights, userTeeBenchScore)
	self.publishPolicy(func(policy *sidecar.ComputePolicy) {
		other.service.ApplyPolicy(policy)
		policy.Disclosure(userTeeDisclosure).Locales = []*sidecar.ComputePolicyDisclosureText{text}
		disclosure := self.fakePolicy.Disclosure(userTeepOtherDisclosure, 1, time.Now().UTC())
		disclosure.Locales = []*sidecar.ComputePolicyDisclosureText{userTeepNamed(text, userTeepOtherName)}
		policy.Disclosures = append(policy.Disclosures, disclosure)
	})
	row := self.listedModel(other.model, userTeeRegion)
	row.Provider = other.service.Slug()
	self.ingress.setRelist(func(answer *protocol.InferCatalogAnswer) { answer.Models = append(answer.Models, proto.CloneOf(row)) })
	return other
}

// Lists the seller's model as a build does, in place of the row that stands: the hour takes a seller's claims off a row
// no build could have made.
func (self *userTeeWorld) relistAsBuilt(ctx context.Context) {
	self.t.Helper()
	self.editCatalog(ctx, func(answer *protocol.InferCatalogAnswer) {
		answer.Models = slices.DeleteFunc(answer.Models, func(model *protocol.InferCatalogModel) bool { return model.GetProvider() == userTeeSlug })
	})
	self.relistOffers(ctx, []*userTeeOffer{{part: userTeeModelPart, region: userTeeRegion, model: self.seller.model}})
}

// Plants what the case's person writes and what she is answered: the shared close looks for each in everything the
// platform kept, and for each on a screen of hers.
func plantUserTeepWords(prompt string, answer string) {
	if closing := caseCloseRunning.Load(); closing != nil {
		closing.Plant(closing.currentCapture(), "prompt", prompt)
		closing.Plant(closing.currentCapture(), "answer", answer)
	}
}

// The notices an app or ur's JSON lists, by id.
func userTeepNotices(t testing.TB, encoded string, err error) map[string]*sidecar.ComputeDisclosureView {
	t.Helper()
	list := userReviewJson[sidecar.ComputeDisclosureList](t, encoded, err)
	if list.Unavailable != "" {
		t.Fatalf("no disclosure is listed: %s", list.Unavailable)
	}
	views := map[string]*sidecar.ComputeDisclosureView{}
	for _, view := range list.Disclosures {
		views[view.Id] = view
	}
	return views
}

// Her app's models, as its list shows them.
func (self *userTeePerson) listing() *sidecar.InferModelsListing {
	self.world.t.Helper()
	encoded, err := self.app.Models().Catalog()
	return userReviewJson[sidecar.InferModelsListing](self.world.t, encoded, err)
}

// ur's list of the same models.
func (self *userTeePerson) urListing(ctx context.Context) *sidecar.InferModelsListing {
	self.world.t.Helper()
	return userReviewJson[sidecar.InferModelsListing](self.world.t, self.ur(ctx, "models", "--json"), nil)
}

// The entry named name, nil where the listing has none.
func userTeepEntry(listing *sidecar.InferModelsListing, name string) *sidecar.InferModelsEntry {
	index := slices.IndexFunc(listing.Entries, func(entry *sidecar.InferModelsEntry) bool { return entry.Name == name })
	if index < 0 {
		return nil
	}
	return listing.Entries[index]
}

// Waits until ur's list says what ready asks of name's entry, once her device's catalog is past its age: it lists what
// it holds and reads the next one beside.
func (self *userTeePerson) awaitEntry(ctx context.Context, name string, what string, ready func(*sidecar.InferModelsEntry) bool) *sidecar.InferModelsEntry {
	t := self.world.t
	t.Helper()
	var entry *sidecar.InferModelsEntry
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for ; ; <-tick.C {
		output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "models", "--json"))
		if ctx.Err() != nil {
			t.Fatalf("ur models never showed %s %s, at last %+v", name, what, entry)
		}
		if err != nil {
			t.Fatalf("%s runs ur models: %v\n%s", self.name, err, output)
		}
		if entry = userTeepEntry(userReviewJson[sidecar.InferModelsListing](t, string(output), nil), name); ready(entry) {
			return entry
		}
	}
}

// Every word of value a person could be shown, as the strings its JSON holds.
func userTeepStrings(t testing.TB, value any) []string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	texts := []string{}
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case string:
			texts = append(texts, value)
		case []any:
			for _, child := range value {
				walk(child)
			}
		case map[string]any:
			for key, child := range value {
				texts = append(texts, key)
				walk(child)
			}
		}
	}
	walk(decoded)
	return texts
}

// The broker's newest catalog, as it stands in its store.
func (self *userTeeWorld) newestCatalog(ctx context.Context) *protocol.InferCatalogAnswer {
	self.t.Helper()
	db, err := self.env.Db()
	if err != nil {
		self.t.Fatal(err)
	}
	versions, err := computeservice.NewComputeCatalogStore(db, self.settings.Broker).Newest(ctx, 1)
	if err != nil || len(versions) != 1 {
		self.t.Fatalf("read the broker's catalog: %v", err)
	}
	return versions[0].Answer
}
