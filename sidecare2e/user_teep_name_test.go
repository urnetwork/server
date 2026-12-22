//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-10: a provider that has not agreed to be named is called by a codename, in the staging policy alone. The case
// builds, checks and signs each policy as the pipeline does, has the broker and the policy's host offer a person what
// only staging may say, and reads everything she can be shown.
//
// QD-1792: a refusal names the entry of the operator's registry and where the text is, never the codename.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"gopkg.in/yaml.v3"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// The codename, which its slug form folds to as well, and the slug its staging line goes by.
	userTeepCodename     = "Partner P"
	userTeepCodenameSlug = "partner-p"
	userTeepStagingSlug  = "partnerp"
)

// The operator's registry of what only staging may say, and what a scan of a release holds each string to.
type userTeepCodenames struct {
	t        testing.TB
	registry []string
	list     *sidecar.ComputePolicyProductionDenyList
}

func newUserTeepCodenames(t testing.TB) *userTeepCodenames {
	t.Helper()
	self := &userTeepCodenames{t: t, registry: []string{userTeepCodename, userTeepStagingSlug}}
	list, err := sidecar.NewComputePolicyProductionDenyList(self.registry)
	if err != nil {
		t.Fatal(err)
	}
	self.list = list
	return self
}

// None of texts, which where shows, holds the codename in any form.
func (self *userTeepCodenames) requireAbsent(where string, texts ...string) {
	self.t.Helper()
	if len(texts) == 0 {
		self.t.Errorf("%s holds nothing to scan", where)
	}
	for _, text := range texts {
		if err := self.list.CheckReleaseText(text); err != nil {
			self.t.Errorf("%s holds a codename: %v", where, err)
		}
	}
}

// err refuses for the registry's line, and shows no codename itself.
func (self *userTeepCodenames) requireRefusal(what string, err error, line int) {
	self.t.Helper()
	if err == nil {
		self.t.Errorf("%s was accepted", what)
		return
	}
	if !sidecar.IsComputePolicyProductionDenyText(err) || !strings.HasSuffix(err.Error(), fmt.Sprintf("holds the staging-only identifier on registry line %d", line)) {
		self.t.Errorf("%s was refused with %v, wanted registry line %d", what, err, line)
	}
	self.requireAbsent("the refusal of "+what, err.Error())
}

// See INTEGRATION.md, TEEP-10.
func runUserTeep10(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	args := userTeepArgs(&userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second}, answer)
	runUserTeeCaseOf(t, "TEEP-10", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		codenames := newUserTeepCodenames(t)
		pending := userTeePublishedText(t, userTeeDisclosure)
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			policy.Disclosure(userTeeDisclosure).Locales = []*sidecar.ComputePolicyDisclosureText{pending}
		})
		rota := newUserTeepRota(world)
		rota.registry = codenames.registry
		dana := world.addPerson(ctx, "user-teep-10-dana")

		// Step 1: the staging policy carries the codename's line. A staging build takes it and shows the banner.
		partner := world.addSeller(userTeepStagingSlug, 100, userTeeWeights, userTeeBenchScore)
		joining := func(seller *userTeeOtherSeller, name string) *sidecar.ComputePolicyChangeSet {
			return &sidecar.ComputePolicyChangeSet{
				Providers:   []*sidecar.ComputePolicyProvider{seller.service.PolicyProvider()},
				Disclosures: []*sidecar.ComputePolicyDisclosureChange{rota.fact("inference:"+seller.service.Slug(), userTeepNamed(pending, name))},
			}
		}
		staged, err := userTeepSign(world, userTeepBuilder(world, nil), world.verified.Load(), joining(partner, userTeepCodename))
		if err != nil {
			t.Fatalf("the pipeline refused the staging policy: %v", err)
		}
		staging, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Staging: true, Release: staged})
		if err != nil {
			t.Fatal(err)
		}
		held := staging.Store.Newest()
		if held == nil || held.Provider(userTeepStagingSlug) == nil || !staging.Gate.Staging() ||
			!strings.Contains(strings.Join(held.Disclosure("inference:"+userTeepStagingSlug).English().Exposed, " "), userTeepCodename) {
			t.Fatalf("a staging build does not take the staging policy: %+v", held)
		}
		shipped, err := world.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{Release: staged})
		if err != nil {
			t.Fatal(err)
		}
		if shipped.Store.Newest() != nil || shipped.Gate.Staging() {
			t.Fatalf("a production build took the staging policy: %+v", shipped.Store.Newest())
		}
		requireUserTeepBanner(ctx, world, dana, staging)

		// Also: the host serves Dana's devices that policy and the broker lists its model. Neither shows her anything.
		world.tickets.Publish(staged)
		for _, device := range dana.policies {
			err := device.Fetcher.Fetch(ctx)
			if newest := device.Store.Newest(); err == nil || newest == nil || newest.Version != world.verified.Load().Version || device.Gate.Staging() {
				t.Fatalf("a production device answered the staging policy with %v and holds %+v", err, newest)
			}
			codenames.requireAbsent("the device's refusal of the staging policy", err.Error())
		}
		row := world.listedModel(partner.model, userTeeRegion)
		row.Provider = userTeepStagingSlug
		hyphened := proto.CloneOf(row)
		hyphened.Provider = userTeepCodenameSlug
		world.ingress.setRelist(func(answer *protocol.InferCatalogAnswer) {
			answer.Models = append(answer.Models, proto.CloneOf(row), proto.CloneOf(hyphened))
		})
		dana.awaitCatalog(ctx)
		codenames.requireAbsentFor(ctx, dana)
		world.reached("the staging policy")

		// Step 2: the production signer refuses it all, whichever field the name is in.
		codenames.requireSignerRefusals(rota, partner, joining, pending)
		// and the scan of a release's strings finds it in a catalog's entry and in a translation, as it must to be a check
		for name, text := range map[string]string{
			"a catalog entry":      userTeepCodenameSlug + "-" + userTeeModelPart + "-off",
			"a staging entry":      userTeepStagingSlug + "-" + userTeeModelPart + "-off",
			"a locale's string":    "Dieses Modell läuft bei PARTNER\u00a0P in einer TEE.",
			"an app's placeholder": "{count} calls at partner_p",
		} {
			line := 1
			if name == "a staging entry" {
				line = 2
			}
			codenames.requireRefusal(name, codenames.list.CheckReleaseText(text), line)
		}

		// Step 3: the codename's own slug is no slug, in a policy or in a catalog.
		hyphenedLine := *partner.service.PolicyProvider()
		hyphenedLine.Id = userTeepCodenameSlug
		for name, builder := range map[string]*sidecar.ComputePolicyBuilder{"staging": userTeepBuilder(world, nil), "production": rota.builder(nil)} {
			_, err := userTeepSign(world, builder, world.verified.Load(), &sidecar.ComputePolicyChangeSet{Providers: []*sidecar.ComputePolicyProvider{&hyphenedLine}})
			if err == nil || !strings.Contains(err.Error(), "an id that is not a provider slug") {
				t.Errorf("the %s pipeline answered a line named %s with %v", name, userTeepCodenameSlug, err)
			}
		}
		_, faults, err := sidecar.InferCatalogAnswerEntries(&protocol.InferCatalogAnswer{Version: 1, Models: []*protocol.InferCatalogModel{hyphened}}, sidecar.DefaultInferSettings())
		if err != nil || !slices.Equal(faults, []string{"an entry whose provider is not a slug"}) {
			t.Errorf("a catalog's entry with the slug %s left the faults %v, %v", userTeepCodenameSlug, faults, err)
		}

		// Step 4: the provider agreed to its name, and its line and text carry it.
		named := world.addSeller(userTeepOther, 100, userTeeWeights, userTeeBenchScore)
		rota.publish(ctx, joining(named, userTeepOtherName), dana)
		namedRow := world.listedModel(named.model, userTeeRegion)
		namedRow.Provider = userTeepOther
		world.ingress.setRelist(func(answer *protocol.InferCatalogAnswer) {
			answer.Models = append(answer.Models, proto.CloneOf(namedRow))
		})
		dana.awaitEntry(ctx, userTeepOtherModel, "listed", func(entry *sidecar.InferModelsEntry) bool {
			return entry != nil && entry.Unavailable == "" && entry.DisclosureLine == userTeepNamed(pending, userTeepOtherName).Summary
		})
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, prompt, answer, userTeeRegion)
		codenames.requireAbsentFor(ctx, dana)
		codenames.requireAbsent("the signed production policy", userTeepStrings(t, json.RawMessage(world.policy.Document))...)
		codenames.requireAbsent("the broker's catalog", userTeepStrings(t, world.newestCatalog(ctx))...)
		published := userTeepPublishedDisclosures(t)
		if index := slices.IndexFunc(published, func(disclosure *sidecar.ComputePolicyDisclosure) bool { return 0 < len(disclosure.Locales) }); index < 0 {
			t.Fatal("the release publishes no disclosure")
		}
		codenames.requireAbsent("the release's disclosures", userTeepStrings(t, published)...)
		world.cutAt(ctx, 0, 1, dana)

		// ur infer's errors: no such model, no machine free and none that verifies.
		service := world.seller.service
		refusals := map[string]string{}
		ask := func(what string, model string, code sidecar.InferErrorCode) {
			output, err := runUserCliWithoutTty(dana.cli.command(ctx, dana.cli.executable, "infer", "--model="+model, "When does it close?"))
			if err == nil || !strings.Contains(string(output), string(code)) {
				t.Fatalf("ur infer with %s printed %q, %v, wanted %s", what, output, err, code)
			}
			refusals[what] = string(output)
		}
		ask("no such model", "ptest-nothing-off", sidecar.InferErrorModelRefused)
		for _, machine := range args.Instances {
			service.Instance(machine.Id).SetCapacity(-1)
		}
		ask("no machine free", userTeeModel, sidecar.InferErrorCapacity)
		for _, machine := range args.Instances {
			service.Instance(machine.Id).SetCapacity(0)
			service.Instance(machine.Id).SetImage("unannounced")
		}
		world.seller.clock.Advance(11 * time.Minute)
		ask("no machine that verifies", userTeeModel, sidecar.InferErrorTeeUnverified)
		for what, output := range refusals {
			codenames.requireAbsent("ur infer with "+what, output)
		}

		world.requireUntaken(partner, named)
		world.requireScriptSpent(0)
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-10 prompt": "Juniper canary", "TEEP-10 answer": "Maple canary"})
	})
}

// The staging banner, on every surface that lists the disclosures: due on the rota's own laptop, whose build is
// staging's and holds the staging policy, and not on dana's devices.
func requireUserTeepBanner(ctx context.Context, world *userTeeWorld, dana *userTeePerson, staging *computetest.FakePolicyDevice) {
	t := world.t
	t.Helper()
	tester := world.addNetwork(ctx, "user-teep-10-rota", 1, world.configureTeeDevice).Owner().Sidecar()
	if err := sidecar.InstallComputePolicyForTest(tester, staging.Store, staging.Gate); err != nil {
		t.Fatal(err)
	}
	cli, _ := safeDeskDaemon(ctx, t, dana.cli.executable, tester)
	app := net6SdkApp(t, ctx, tester, sidecar.DaemonComputeDisclosureMethods(nil))
	for _, build := range []struct {
		name    string
		staging bool
		app     *sdk.Sidecar
		cli     *userGatewayCli
	}{
		{name: "the staging build", staging: true, app: app, cli: cli},
		{name: "Dana's build", app: dana.app, cli: dana.cli},
	} {
		encoded, err := build.app.Disclosures()
		if list := userReviewJson[sidecar.ComputeDisclosureList](t, encoded, err); list.Staging != build.staging || len(list.Disclosures) == 0 {
			t.Errorf("%s: the app is told of %d disclosures with a staging banner %t", build.name, len(list.Disclosures), list.Staging)
		}
		output, err := runUserCliWithoutTty(build.cli.command(ctx, build.cli.executable, "disclosures"))
		if err != nil {
			t.Fatalf("%s runs ur disclosures: %v\n%s", build.name, err, output)
		}
		if banner := strings.HasPrefix(string(output), "staging: "); banner != build.staging {
			t.Errorf("%s: ur disclosures shows a staging banner %t:\n%s", build.name, banner, output)
		}
	}
}

// Nothing the person's app or ur shows of models and disclosures holds the codename.
func (self *userTeepCodenames) requireAbsentFor(ctx context.Context, person *userTeePerson) {
	self.t.Helper()
	disclosures, err := person.app.Disclosures()
	if err != nil {
		self.t.Fatal(err)
	}
	picker, err := person.app.Models().Picker("chat", true)
	if err != nil {
		self.t.Fatal(err)
	}
	catalog, err := person.app.Models().Catalog()
	if err != nil {
		self.t.Fatal(err)
	}
	for where, text := range map[string]string{
		"the app's disclosures": disclosures, "the app's picker": picker, "the app's models": catalog,
		"ur models": person.ur(ctx, "models"), "ur models --json": person.ur(ctx, "models", "--json"),
		"ur disclosures": person.ur(ctx, "disclosures"), "ur disclosures --json": person.ur(ctx, "disclosures", "--json"),
	} {
		if !strings.Contains(strings.ToLower(text), userTeeSlug) {
			self.t.Errorf("%s does not even name %s", where, userTeeSlug)
		}
		self.requireAbsent(where, text)
	}
}

// The production signer is given the codename in each field that could hold it.
func (self *userTeepCodenames) requireSignerRefusals(rota *userTeepRota, partner *userTeeOtherSeller, joining func(*userTeeOtherSeller, string) *sidecar.ComputePolicyChangeSet, text *sidecar.ComputePolicyDisclosureText) {
	self.t.Helper()
	world := rota.world
	german := *text
	german.Locale, german.Summary = "de", "In einer TEE auf einer Maschine von "+userTeepCodename+"."
	translated := rota.fact(userTeeDisclosure, text)
	translated.Disclosure.Locales = append(translated.Disclosure.Locales, &german)
	profile := *partner.service.PolicyProvider().Profiles[0]
	profile.Id = userTeepCodenameSlug + "-tdx"
	direct := world.verified.Load().Direct
	provider := *direct.Providers[0]
	provider.Models = []*sidecar.ComputePolicyDirectModel{}
	for _, model := range direct.Providers[0].Models {
		aliased := *model
		aliased.Aliases = append(slices.Clone(model.Aliases), userTeepCodenameSlug)
		provider.Models = append(provider.Models, &aliased)
	}
	direct.Providers = append([]*sidecar.ComputePolicyDirect{&provider}, direct.Providers[1:]...)
	for _, field := range []struct {
		name    string
		changes *sidecar.ComputePolicyChangeSet
		line    int
	}{
		{name: "the staging line", changes: joining(partner, userTeepOtherName), line: 2},
		{name: "a measurement profile", line: 1, changes: &sidecar.ComputePolicyChangeSet{Profiles: []*sidecar.ComputePolicyProfileChange{{Provider: userTeeSlug, Profile: &profile}}}},
		{name: "a disclosure's text", line: 1, changes: &sidecar.ComputePolicyChangeSet{
			Disclosures: []*sidecar.ComputePolicyDisclosureChange{rota.fact(userTeeDisclosure, userTeepNamed(text, userTeepCodename))},
		}},
		{name: "a disclosure's translation", line: 1, changes: &sidecar.ComputePolicyChangeSet{Disclosures: []*sidecar.ComputePolicyDisclosureChange{translated}}},
		{name: "a model's alias", line: 1, changes: &sidecar.ComputePolicyChangeSet{Direct: &direct}},
	} {
		signed, err := rota.sign(field.changes)
		if signed != nil {
			self.t.Errorf("the production signer signed %s", field.name)
		}
		self.requireRefusal(field.name, err, field.line)
	}
}

// Waits until the device has read the broker's catalog as it stands now.
func (self *userTeePerson) awaitCatalog(ctx context.Context) {
	self.world.t.Helper()
	// the first of them may have left before the change
	read := func() int64 { return self.world.ingress.count("GET", "/v1/catalog") }
	for before := read(); read() < before+int64(1+len(self.network.Clients)); {
		self.urListing(ctx)
		if ctx.Err() != nil {
			self.world.t.Fatalf("her device never read the catalog again: %v", ctx.Err())
		}
	}
	self.urListing(ctx)
}

// Every disclosure the design publishes, in each language it has.
func userTeepPublishedDisclosures(t testing.TB) []*sidecar.ComputePolicyDisclosure {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "sidecar", "testdata", "disclosure", "disclosures.json"))
	if err != nil {
		t.Fatal(err)
	}
	disclosures := []*sidecar.ComputePolicyDisclosure{}
	if err := json.Unmarshal(data, &disclosures); err != nil {
		t.Fatal(err)
	}
	return disclosures
}

// Every string value holds, a map's keys among them.
func userTeepStrings(value any) []string {
	texts := []string{}
	switch value := value.(type) {
	case string:
		texts = append(texts, value)
	case []any:
		for _, item := range value {
			texts = append(texts, userTeepStrings(item)...)
		}
	case map[string]any:
		for key, item := range value {
			texts = append(append(texts, key), userTeepStrings(item)...)
		}
	case map[any]any:
		for key, item := range value {
			texts = append(append(texts, userTeepStrings(key)...), userTeepStrings(item)...)
		}
	}
	return texts
}

// TEEP-10's scan of the apps' strings, in every locale. They are no part of the server's module: UR_SITE1_FRONTEND_ROOT
// names the site's checkout and the localizations checkout is beside it, as for TEE-14.
func TestE2eUserTeep10AppStrings(t *testing.T) {
	qualification := readUserTeeQualification(t, "TEEP-10")
	codenames := newUserTeepCodenames(t)
	frontend := os.Getenv("UR_SITE1_FRONTEND_ROOT")
	if frontend == "" {
		t.Skip("the apps' strings need UR_SITE1_FRONTEND_ROOT, a site checkout with the localizations checkout beside it: not run")
	}
	release := newTeeRelease(t)
	// the release's strings, read as TEE-14 reads them and held to the registry in place of its placement claims
	folder := filepath.Join(filepath.Dir(frontend), "localizations", "keys")
	if err := release.checkKeys(folder); err != nil {
		t.Fatal(err)
	}
	for locale := range release.locales {
		if release.languages[locale] == 0 {
			t.Fatalf("no release strings in %s", locale)
		}
	}
	files, err := filepath.Glob(filepath.Join(folder, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		// each line as it stands, a key's name and a note to translators too, and each text whole, which may run over
		// several. The file as one text would join a locale's last word to the next locale's code.
		var texts any
		if err := yaml.Unmarshal(data, &texts); err != nil {
			t.Fatalf("%s: %v", filepath.Base(file), err)
		}
		codenames.requireAbsent(filepath.Base(file), append(userTeepStrings(texts), strings.Split(string(data), "\n")...)...)
	}
	t.Logf("%d keys in %d locales hold no codename", len(files), len(release.languages))
	if qualification != nil {
		qualification.completed = true
	}
	qualification.report(t)
}
