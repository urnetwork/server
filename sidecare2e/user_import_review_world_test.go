//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world an IMP case reviews a pack in: Dana's desk and phone (user_tool_world_test.go), whose reads leave by a
// volunteer's exit for a git host, a file site and the sites that list skills. The git host answers under the forges'
// own names, since a pack is named owner/repo and the product alone knows where that is.
//
// Where a case features packs, the release's list is built from them by the release's own builder before any device
// starts, and every device in this process reads it.
//
// The compute block is the stock broker over a private catalog with one TEE model that uses tools, which the review
// picks and prices. Nothing here may be asked to infer: a review calls no model.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userImportForge        = "https://github.com/"
	userImportForgeHost    = "github.com"
	userImportForgeApi     = "api.github.com"
	userImportForgeArchive = "codeload.github.com"
	// a forge of somebody's own, which only a whole git URL reaches
	userImportOwnForge = "forge.example"
	userImportFiles    = "files.example"
	// a sentence every fixture skill holds and no review shows
	userImportSkillText = "Answer in plain words, and name what you read."

	// what a person reads before their first import, and before their first room at the provider
	userImportDisclosure       = "import:enclave"
	userImportLaunchDisclosure = "enclave:" + sidecar.EnclaveProviderCathedral
)

// What a case sets of the world its imports run in.
type userImportWorldSettings struct {
	// The person's network name.
	Name string
	// The fixture packs already on the git host.
	Packs []string
	// Those the release features, built into its list as a release's builder does. Give them in no order that matters.
	Featured []string
	// What the enclave provider asks for a running hour. Zero leaves the devices with none.
	HourNanoUsd int64
	// Whether the case gives the devices an enclave provider of its own once they stand.
	OwnProvider bool
	// Adjusts the hosted services before they start.
	ConfigureWorld func(*WorldSettings)
}

// A person's network whose devices import packs: the git host, the file site and the registry they come from, and the
// enclaves they build in.
type userImportWorld struct {
	*userToolWorld
	settings *userImportWorldSettings
	compute  *directComputeWorld
	tee      *userModelTeePath
	git      *computetest.FakeGitHost
	files    *computetest.FakeFileSite
	registry *computetest.FakeRegistry
	// where a pack's script leaves its mark if it ever runs
	markers string
	// today, a week after every repository's first commit
	today time.Time
	// by name, each with the commit its default branch is at
	packs   map[string]*computetest.FakePack
	commits map[string]string
	owners  map[string]bool
}

// Runs a case in its world.
func runUserImportWorld(t *testing.T, settings *userImportWorldSettings, run func(ctx context.Context, t testing.TB, world *userImportWorld)) {
	t.Helper()
	self := &userImportWorld{
		settings: settings, markers: filepath.Join(t.TempDir(), "markers"), today: time.Now().UTC(),
		packs: map[string]*computetest.FakePack{}, commits: map[string]string{}, owners: map[string]bool{},
	}
	// before the devices: each reads the list its release was made with
	self.newSources(t)
	for _, pack := range settings.Packs {
		self.addPack(t.Context(), t, pack)
	}
	self.featureRelease(t.Context(), t)
	tool := defaultUserToolWorldSettings()
	tool.Name, tool.ConfigureWorld = settings.Name, settings.ConfigureWorld
	if settings.HourNanoUsd != 0 || settings.OwnProvider {
		// the provider is installed once the computer stands
		tool.ConfigureComputer = func(_ string, device *sidecar.SidecarSettings) { nameUserEnclaveSource(device) }
	}
	tool.StartCompute = func(ctx context.Context, t testing.TB, world *computeLedgerWorld, public *userPublicNet) {
		if err := world.Start(worldBlockComputeLedger); err != nil {
			t.Fatalf("start compute: %v", err)
		}
		self.compute = newExtendedDirectComputeWorld(t, ctx, world, &directFixtureClock{}, &directComputeExtension{policy: func(policy *sidecar.ComputePolicy) {
			// what a person reads before their first import, and Cathedral's notice as it is once its rooms are offered
			for id, version := range map[string]uint32{userImportDisclosure: 1, userImportLaunchDisclosure: 2} {
				policy.Disclosures = slices.DeleteFunc(policy.Disclosures, func(line *sidecar.ComputePolicyDisclosure) bool { return line.Id == id })
				policy.Disclosures = append(policy.Disclosures, &sidecar.ComputePolicyDisclosure{Id: id, Version: version, GraceDays: 14,
					SinceMs: policy.Disclosures[0].SinceMs, Locales: []*sidecar.ComputePolicyDisclosureText{{Locale: "en",
						Summary: "Synthetic text of " + id + ".", Exposed: []string{"What " + id + " could expose."}, Private: []string{"What " + id + " keeps private."}}}})
			}
		}})
		self.tee = installBotHiringTee(t, ctx, self.compute)
		publishUserReviewBudget(t, ctx, self.compute)
		self.compute.awaitBroker(ctx)
	}
	runUserToolWorld(t, tool, func(ctx context.Context, t testing.TB, world *userToolWorld) {
		self.userToolWorld = world
		self.serveSources()
		for _, method := range slices.Concat(sidecar.ProgramDaemonMethods(world.desk.daemon),
			sidecar.ProgramPackDaemonMethods(world.desk.daemon), sidecar.ProgramImportDaemonMethods(world.desk.daemon)) {
			if err := world.desk.daemon.RegisterMethod(method); err != nil {
				t.Fatalf("answer %s at the desk: %v", method.Name, err)
			}
		}
		self.chooseModel(ctx, t)
		run(ctx, t, self)
		self.requireNothingRan(t)
	})
}

// The parties the packs come from: the forges, the file sites and the package registries.
func (self *userImportWorld) newSources(t testing.TB) {
	t.Helper()
	var err error
	// the seed fixes their authorities' keys, whose roots the process has read (useUserPublicNetRoots)
	if self.git, err = computetest.NewFakeGitHost(&computetest.FakeGitHostArgs{Clock: sidecar.RealClock{}, Seed: userPublicNetSeed, Sites: []*computetest.FakeGitSite{
		{Dialect: computetest.FakeGitGithub, WebHost: userImportForgeHost, ApiHost: userImportForgeApi, ArchiveHost: userImportForgeArchive},
		{Dialect: computetest.FakeGitForgejo, WebHost: userImportOwnForge},
	}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.git.Close)
	if self.files, err = computetest.NewFakeFileSite(&computetest.FakeFileSiteArgs{Seed: userPublicNetSeed}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.files.Close)
	if self.registry, err = computetest.NewFakeRegistry(self.files); err != nil {
		t.Fatal(err)
	}
}

// Puts each source beyond the exits at an address of its own.
func (self *userImportWorld) serveSources() {
	for index, host := range []string{userImportForgeHost, userImportForgeApi, userImportForgeArchive, userImportOwnForge} {
		self.public.serve(host, netip.AddrFrom4([4]byte{203, 0, 113, byte(120 + index)}), func(ctx context.Context) (net.Conn, error) {
			return self.git.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
		})
	}
	self.serveFiles(userImportFiles, "203.0.113.130")
}

// Has the release feature its packs: each reviewed at its default branch's commit, through the builder a release runs.
func (self *userImportWorld) featureRelease(ctx context.Context, t testing.TB) {
	t.Helper()
	if len(self.settings.Featured) == 0 {
		return
	}
	setup := []sidecar.ProgramFeaturedTool{}
	for _, published := range computetest.FakeFeaturedPackages(self.markers) {
		artifact, err := self.registry.Publish(published)
		if err != nil {
			t.Fatal(err)
		}
		setup = append(setup, artifact.Tool())
	}
	scanners := computetest.NewFakeSkillScanners(&computetest.FakeSkillScannersArgs{Clock: sidecar.RealClock{}})
	release := &computetest.FakeFeaturedRelease{Identities: map[string]computetest.FakeFeaturedIdentity{}}
	candidates := []*sidecar.ProgramFeaturedCandidate{}
	for _, name := range self.settings.Featured {
		skill := &computetest.FakeFeaturedSkill{Pack: self.packs[name], Commit: self.commits[name]}
		if name == computetest.FakePackStack {
			skill.Setup = setup
		}
		candidate, err := computetest.NewFakeFeaturedCandidate(self.today, skill, scanners)
		if err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, candidate)
		release.Identities[name] = computetest.FakeFeaturedIdentity{Repo: skill.Pack.Repo, Category: candidate.Skill.Category}
	}
	install := func(list []byte) func() {
		release.Json = list
		restore, err := release.Install()
		if err != nil {
			t.Fatal(err)
		}
		return restore
	}
	// the builder holds a name to the repository the release reserves it for, so the names are reserved first
	t.Cleanup(install([]byte("[]")))
	built, err := sidecar.BuildProgramFeaturedRelease(ctx, &sidecar.ProgramFeaturedBuildArgs{
		Release: "0.4.2-1", Candidates: candidates, Clock: sidecar.RealClock{},
		Archive: func(ctx context.Context, repository string, commit string, limit int64) ([]byte, error) {
			for _, name := range self.settings.Featured {
				if self.packs[name].Repo == repository && self.commits[name] == commit {
					return self.packs[name].Files.TarGz(name + "-" + commit)
				}
			}
			return nil, fmt.Errorf("the release asked for %s at %s", repository, commit)
		},
	})
	if err != nil || len(built.Refused) != 0 {
		t.Fatalf("build the release's list: %+v, %v", built, err)
	}
	t.Cleanup(install(built.Json))
}

// Answers for a host of the file site, which holds what a case puts there.
func (self *userImportWorld) serveFiles(host string, addr string) {
	self.public.serve(host, netip.MustParseAddr(addr), func(ctx context.Context) (net.Conn, error) {
		return self.files.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
	})
}

// Puts a fixture pack on the git host.
func (self *userImportWorld) addPack(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	pack, err := computetest.NewFakePack(name, &computetest.FakePackArgs{Markers: self.markers})
	if err != nil {
		t.Fatal(err)
	}
	files, modes := pack.Files.GitFiles()
	self.packs[name], self.commits[name] = pack, self.addRepository(ctx, t, pack.Repo, false, files, modes)
}

// Puts files on the git host as a repository's first commit, and answers it.
func (self *userImportWorld) addRepository(ctx context.Context, t testing.TB, fullName string, private bool, files, modes map[string]string) string {
	t.Helper()
	owner, name, _ := strings.Cut(fullName, "/")
	if !self.owners[owner] {
		if err := self.git.AddAccount(&computetest.FakeGitAccountArgs{Login: owner}); err != nil {
			t.Fatal(err)
		}
		self.owners[owner] = true
	}
	if err := self.git.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{Owner: owner, Name: name, Private: private, Files: files, Modes: modes, CreatedAt: self.today.AddDate(0, 0, -7)}); err != nil {
		t.Fatal(err)
	}
	commit, err := self.git.Head(ctx, fullName, "")
	if err != nil {
		t.Fatal(err)
	}
	return commit
}

// Gives both of Dana's devices the signed policy and the broker's catalog, as a released build has them, and makes the
// catalog's one model her default.
func (self *userImportWorld) chooseModel(ctx context.Context, t testing.TB) {
	t.Helper()
	self.compute.awaitCaller(ctx, self.desk.device)
	phone := self.phone.app.Core()
	for _, core := range []*sidecar.Sidecar{self.desk.core, phone} {
		policy, err := self.compute.fakePolicy.NewDevice(&computetest.FakePolicyDeviceArgs{
			Release: self.compute.policy, Sources: []sidecar.ComputePolicySource{self.compute.tickets},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := policy.Fetcher.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
		infer, err := sidecar.NewEnrolledDirectInferForTest(&sidecar.EnrolledDirectInferTestArgs{
			Device: core, Policy: policy.Gate, PolicyStore: policy.Store, BrokerHttp: self.compute.apiClient(),
			Egress:        &directFixtureEgress{provider: self.compute.provider, exitId: sidecar.NewId()},
			ProviderRoots: self.compute.provider.RootCAs(), Marks: directFixtureMarks{device: core}, TeePath: self.tee,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := infer.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		if self.settings.HourNanoUsd != 0 {
			remove, err := core.InstallEnclaveLaunchHost(userImportQuotes(self.settings.HourNanoUsd))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(remove)
		}
	}
	// the desk's scripted local model stays beside the catalog, so a call to it would show
	if err := self.desk.core.SetInferLocalEngine(self.desk.model); err != nil {
		t.Fatal(err)
	}
	model := userPolicyTee
	if _, err := self.desk.core.InferSetModels(ctx, &sidecar.InferModelsChange{Default: &model}); err != nil {
		t.Fatalf("make %s Dana's default: %v", model, err)
	}
	awaitPassiveVaultT3(t, ctx, "the phone to read Dana's default model", func(ctx context.Context) (bool, error) {
		settings, err := phone.InferModelsSettings(ctx)
		return err == nil && settings.Default == model, err
	})
}

// The enclave provider as far as a review asks it: its price for the hour. No review starts, decides or looks up a room.
type userImportQuotes int64

// One price for every review.
func (self userImportQuotes) Quote(ctx context.Context, review sidecar.EnclaveLaunchReview) (sidecar.EnclaveLaunchQuote, error) {
	return sidecar.EnclaveLaunchQuote{Provider: sidecar.EnclaveProviderCathedral, HourNanoUsd: int64(self), StoppedIncarnation: review.Incarnation - 1}, ctx.Err()
}

// A review asks for no decision.
func (self userImportQuotes) Decide(context.Context, []byte) (*bridge.Signed, error) {
	return nil, errors.New("a review asked for a decision")
}

// A review starts no room.
func (self userImportQuotes) Run(context.Context, sidecar.EnclaveLaunchReview, []byte, []byte) ([]byte, error) {
	return nil, errors.New("a review started a room")
}

// A review looks up no room.
func (self userImportQuotes) Lookup(context.Context, []byte, []byte) (*sidecar.SidecarOutcome, error) {
	return nil, errors.New("a review looked up a room")
}

// Reviews a source at the desk's terminal, as JSON.
func (self *userImportWorld) review(ctx context.Context, t testing.TB, source string, flags ...string) *sidecar.ProgramPackReview {
	t.Helper()
	return readUserImportReview(t, self.desk.mustRun(ctx, append([]string{"import", source, "--dry-run", "--json"}, flags...)...))
}

// Reads a pack's review, which must name what its reference's fields are.
func readUserImportReview(t testing.TB, text string) *sidecar.ProgramPackReview {
	t.Helper()
	review := &sidecar.ProgramPackReview{}
	if err := json.Unmarshal([]byte(text), review); err != nil || review.Reference == nil || review.Reference.Fields == nil {
		t.Fatalf("read a review: %v\n%s", err, text)
	}
	return review
}

// Fails unless the terminal refuses a source, saying want.
func (self *userImportWorld) requireRefused(ctx context.Context, t testing.TB, source string, want string) {
	t.Helper()
	output, errorOutput, err := self.desk.run(ctx, "import", source, "--dry-run")
	if err == nil || output != "" || !strings.Contains(errorOutput, want) {
		t.Fatalf("ur import %s answered %v, want a refusal saying %q\n%s%s", source, err, want, output, errorOutput)
	}
}

// Fails where a pack's script ran, a model was called, an approval waits, or an import was made.
func (self *userImportWorld) requireNothingRan(t testing.TB) {
	t.Helper()
	markers, err := computetest.FakePackMarkers(self.markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range markers {
		t.Errorf("%s of %s ran: %q", marker.Script, marker.Pack, marker.Runs)
	}
	if calls, invokes, authorizes := len(self.desk.model.Calls()), self.tee.invokes.Load(), self.compute.authorizeCount.Load(); calls != 0 || invokes != 0 || authorizes != 0 {
		t.Errorf("a model was called: %d local, %d in a TEE, %d authorized", calls, invokes, authorizes)
	}
	if err := errors.Join(self.git.Err(), self.files.Err()); err != nil {
		t.Errorf("a source was asked for what it doesn't serve: %v", err)
	}
	for _, request := range self.git.Requests() {
		if !request.Reads() || request.Login != "" || request.Token != "" || request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" {
			t.Errorf("the git host was asked %s %s%s as %q", request.Method, request.Host, request.Path, request.Login)
		}
	}
	for _, dial := range self.public.siteDials() {
		if !dial.Served || dial.Address.Port() != 443 {
			t.Errorf("an exit dialed %s", dial.Address)
		}
	}
}

// Fails where Dana has an import, or an approval waits for her.
func (self *userImportWorld) requireNothingFiled(ctx context.Context, t testing.TB) {
	t.Helper()
	if output := strings.TrimSpace(self.desk.mustRun(ctx, "import", "list", "--json")); output != "[]" && output != "null" {
		t.Fatalf("Dana has imports: %s", output)
	}
	pending := self.phone.app.GetApprovals().GetPending()
	if pending == nil {
		t.Fatal("the phone could not read its approvals")
	}
	if pending.Len() != 0 {
		t.Fatalf("%d approvals wait", pending.Len())
	}
}

// Fails where a file at the desk holds text.
func (self *userImportWorld) requireNotKept(t testing.TB, text string) {
	t.Helper()
	count := 0
	if err := filepath.WalkDir(filepath.Dir(self.desk.cli.home), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		count += 1
		if bytes.Contains(data, []byte(text)) {
			t.Errorf("%s keeps the pack's text", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count == 0 {
		t.Fatal("the desk keeps no file at all")
	}
}

// The row of a review at path.
func userImportItem(t testing.TB, review *sidecar.ProgramPackReview, path string) sidecar.ProgramImportItem {
	t.Helper()
	for _, item := range review.Items {
		if item.Path == path {
			return item
		}
	}
	t.Fatalf("the review of %s has no %s, only %+v", review.Reference.Name, path, review.Items)
	return sidecar.ProgramImportItem{}
}

// How a review lists an item: on; off until the person turns it on; or dropped, which nobody can turn on.
type userImportState string

const (
	userImportOn      userImportState = "on"
	userImportOff     userImportState = "off"
	userImportDropped userImportState = "dropped"
)

// Fails unless the review lists each path as said, a dropped one with why.
func requireUserImportItems(t testing.TB, review *sidecar.ProgramPackReview, states map[string]userImportState) {
	t.Helper()
	for path, want := range states {
		item := userImportItem(t, review, path)
		state := userImportOff
		switch {
		case item.Enabled:
			state = userImportOn
		case item.Blocked:
			state = userImportDropped
		}
		if state != want || want == userImportDropped && item.Reason == "" {
			t.Fatalf("%s for %s lists %s as %s (%q), want %s", review.Reference.Name, review.Reference.Fields.Harness, path, state, item.Reason, want)
		}
		if on := slices.Contains(review.Reference.Fields.On, path); on != (want == userImportOn) {
			t.Fatalf("%s's values turn %s on: %t", review.Reference.Name, path, on)
		}
	}
}

// Has a computer's settings name a source of enclaves, as an installed ur's do. Without one it asks nobody for a price,
// a template or an import and says that no cloud computer is on offer (NoEnclaveProvider). This source launches none.
func nameUserEnclaveSource(device *sidecar.SidecarSettings) {
	device.Enclave.Client.Provision = func(*sidecar.Sidecar) (sidecar.EnclaveProvisionSource, *sidecar.EnclaveLifecycle, error) {
		return nil, nil, sidecar.ErrComputeComponentUnavailable
	}
}
