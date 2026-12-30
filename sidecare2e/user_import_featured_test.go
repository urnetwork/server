//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a release features (INTEGRATION.md IMP-23): the release's builder over candidates on a git host, the daily job
// between releases, and the devices that show the list and take a delisting from the signed policy. Every repository,
// reading, scan and key is made up, and nothing of a candidate runs.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The days before today of the first commit and the newest of a repository that is kept up.
const (
	imp23FirstDays  = 400
	imp23PinnedDays = 7
)

// The release's side: the candidates' host, the two scanners, and the person who reads.
type imp23Release struct {
	t        *testing.T
	clock    *sidecartest.FakeClock
	host     *computetest.FakeGitHost
	scanners *computetest.FakeSkillScanners
	markers  string
	// stackpack's setup steps, two published packages
	setup []sidecar.ProgramFeaturedTool
	// The names the test release reserves, stackpack's own repository behind its name.
	identities map[string]computetest.FakeFeaturedIdentity
}

// A release of packs a builder features, with the scanners that read them and the host they come from.
func newImp23Release(t *testing.T) *imp23Release {
	t.Helper()
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	self := &imp23Release{
		t: t, clock: clock, host: newWorldGitHost(t, &computetest.FakeGitHostArgs{Clock: clock}, "stackpack", "stackpak-improved", "fixtures", "docskills", "infracheck", "readerpack"),
		scanners: computetest.NewFakeSkillScanners(&computetest.FakeSkillScannersArgs{Clock: clock}), markers: filepath.Join(t.TempDir(), "markers"),
		identities: map[string]computetest.FakeFeaturedIdentity{},
	}
	site, err := computetest.NewFakeFileSite(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(site.Close)
	registry, err := computetest.NewFakeRegistry(site)
	if err != nil {
		t.Fatal(err)
	}
	for _, published := range computetest.FakeFeaturedPackages(self.markers) {
		artifact, err := registry.Publish(published)
		if err != nil {
			t.Fatal(err)
		}
		self.setup = append(self.setup, artifact.Tool())
	}
	t.Cleanup(func() {
		if err := self.scanners.Err(); err != nil {
			t.Errorf("the scanners: %v", err)
		}
		if ran, err := computetest.FakePackMarkers(self.markers); err != nil || len(ran) != 0 {
			t.Errorf("a candidate's scripts ran: %v %v", ran, err)
		}
	})
	return self
}

// The time that many days ago.
func (self *imp23Release) day(before int) time.Time {
	return self.clock.Now().AddDate(0, 0, -before)
}

// A fixture on the host: made firstDays ago, and as the fixture has it since pinnedDays ago. Answers it with the commit
// a release would pin.
func (self *imp23Release) put(ctx context.Context, name string, firstDays int, pinnedDays int) *computetest.FakeFeaturedSkill {
	self.t.Helper()
	pack, err := computetest.NewFakePack(name, &computetest.FakePackArgs{Markers: self.markers})
	if err != nil {
		self.t.Fatal(err)
	}
	owner, repository, _ := strings.Cut(pack.Repo, "/")
	files, modes := pack.Files.GitFiles()
	started := ""
	for path := range files {
		if started == "" || path < started {
			started = path
		}
	}
	if err := self.host.AddRepository(ctx, &computetest.FakeGitRepositoryArgs{
		Owner: owner, Name: repository, CreatedAt: self.day(firstDays), Files: map[string]string{started: "Started.\n"},
	}); err != nil {
		self.t.Fatal(err)
	}
	commit, err := self.host.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: pack.Repo, Message: "Say what it does", Files: files, Modes: modes, At: self.day(pinnedDays)})
	if err != nil {
		self.t.Fatal(err)
	}
	return &computetest.FakeFeaturedSkill{Pack: pack, Commit: commit}
}

// Pushes one more commit to a fixture's default branch, as its owner does today.
func (self *imp23Release) push(ctx context.Context, skill *computetest.FakeFeaturedSkill, message string, changed computetest.FakePackFiles) *computetest.FakeFeaturedSkill {
	self.t.Helper()
	files, modes := changed.GitFiles()
	commit, err := self.host.Commit(ctx, &computetest.FakeGitCommitArgs{Repository: skill.Pack.Repo, Message: message, Files: files, Modes: modes})
	if err != nil {
		self.t.Fatal(err)
	}
	pack := *skill.Pack
	pack.Files, pack.Upstream = skill.Pack.At(0), nil
	for path, file := range changed {
		pack.Files[path] = file
	}
	return &computetest.FakeFeaturedSkill{Pack: &pack, Commit: commit, Setup: skill.Setup, Name: skill.Name}
}

// The whole review of a skill at its commit, whose dates are the repository's own.
func (self *imp23Release) candidate(ctx context.Context, skill *computetest.FakeFeaturedSkill) *sidecar.ProgramFeaturedCandidate {
	self.t.Helper()
	candidate, err := computetest.NewFakeFeaturedCandidate(self.clock.Now(), skill, self.scanners)
	if err != nil {
		self.t.Fatal(err)
	}
	commits, err := self.host.Log(ctx, skill.Pack.Repo, skill.Commit, 0)
	if err != nil || len(commits) < 2 {
		self.t.Fatalf("%s has %d commits: %v", skill.Pack.Repo, len(commits), err)
	}
	candidate.Skill.Date = commits[0].CommittedAt.UTC().Format(time.DateOnly)
	candidate.First = commits[len(commits)-1].CommittedAt.UTC().Format(time.DateOnly)
	if skill.Pack.Repo == "stackpack/stackpack" {
		candidate.Skill.Earlier = []string{"stackpack-labs/stackpack"}
	}
	if _, ok := self.identities[candidate.Skill.Name]; !ok {
		self.identities[candidate.Skill.Name] = computetest.FakeFeaturedIdentity{Repo: skill.Pack.Repo, Category: candidate.Skill.Category}
	}
	return candidate
}

// The reader's judgment again, of what the scanner finds in what candidate turns on now.
func (self *imp23Release) judge(ctx context.Context, candidate *sidecar.ProgramFeaturedCandidate) {
	self.t.Helper()
	archive, err := self.archive(ctx, candidate.Skill.Repo, candidate.Skill.Commit, 64*1024*1024)
	if err != nil {
		self.t.Fatal(err)
	}
	found, err := sidecar.ScanProgramFeatured(candidate.Skill, archive)
	if err != nil {
		self.t.Fatal(err)
	}
	digest, err := found.Sha256()
	if err != nil {
		self.t.Fatal(err)
	}
	for i := range candidate.Scans {
		candidate.Scans[i].FindingsSha256 = digest
	}
}

// Has this process's devices read list as their release's, until the test ends or another is installed.
func (self *imp23Release) install(list []byte) {
	self.t.Helper()
	restore, err := (&computetest.FakeFeaturedRelease{Json: list, Identities: self.identities}).Install()
	if err != nil {
		self.t.Fatal(err)
	}
	self.t.Cleanup(restore)
}

// A commit's archive, fetched as a release's job fetches it.
func (self *imp23Release) archive(ctx context.Context, repository string, commit string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+computetest.FakeGitGithubArchives+"/"+repository+"/tar.gz/"+commit, nil)
	if err != nil {
		return nil, err
	}
	response, err := self.host.HttpClient().Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s at %s: %s", repository, commit, response.Status)
	}
	return io.ReadAll(io.LimitReader(response.Body, limit))
}

// The release's builder, each archive fetched from the host at the pinned commit.
func (self *imp23Release) build(ctx context.Context, version string, last []byte, candidates ...*sidecar.ProgramFeaturedCandidate) *sidecar.ProgramFeaturedBuild {
	self.t.Helper()
	build, err := sidecar.BuildProgramFeaturedRelease(ctx, &sidecar.ProgramFeaturedBuildArgs{
		Release: version, Candidates: candidates, Last: last, Clock: self.clock, Archive: self.archive,
	})
	if err != nil {
		self.t.Fatal(err)
	}
	return build
}

// Every refusal, as its repository and gate.
func imp23Refusals(build *sidecar.ProgramFeaturedBuild) []string {
	refusals := []string{}
	for _, refusal := range build.Refused {
		refusals = append(refusals, refusal.Repo+": "+refusal.Gate)
	}
	return refusals
}

// The reviews in a featured list.
func (self *imp23Release) entries(list []byte) []*computetest.FakeFeaturedReview {
	self.t.Helper()
	entries := []*computetest.FakeFeaturedReview{}
	if err := json.Unmarshal(list, &entries); err != nil {
		self.t.Fatal(err)
	}
	return entries
}

// One day's job: each pin's repository as its default branch stands, both scanners on the pinned files, and the queue a
// person reads.
func (self *imp23Release) daily(ctx context.Context, pinned ...*computetest.FakeFeaturedSkill) []sidecar.ProgramFeaturedReviewItem {
	self.t.Helper()
	pins, err := sidecar.ProgramFeaturedSources()
	if err != nil || len(pins) != len(pinned) {
		self.t.Fatalf("the release pins %d of %d: %v", len(pins), len(pinned), err)
	}
	observations := []*computetest.FakeObservation{}
	for _, pin := range pins {
		at := slices.IndexFunc(pinned, func(skill *computetest.FakeFeaturedSkill) bool { return skill.Pack.Repo == pin.Repository })
		if at < 0 || pinned[at].Commit != pin.Commit {
			self.t.Fatalf("the release pins %s at %s", pin.Repository, pin.Commit)
		}
		head, err := self.host.Head(ctx, pin.Repository, "")
		if err != nil {
			self.t.Fatal(err)
		}
		observation, err := self.scanners.Observe(pin, self.files(ctx, pin.Repository, pin.Commit), &computetest.FakeDefaultBranch{Commit: head, Files: self.files(ctx, pin.Repository, head)})
		if err != nil {
			self.t.Fatal(err)
		}
		observations = append(observations, observation)
	}
	bundle, err := computetest.FakeObservationBundle(observations...)
	if err != nil {
		self.t.Fatal(err)
	}
	queue, err := sidecar.ReviewProgramFeaturedSkills(bundle, pins, self.clock.Now())
	if err != nil {
		self.t.Fatal(err)
	}
	return queue
}

// A commit's files as the job reads them from its archive.
func (self *imp23Release) files(ctx context.Context, repository string, commit string) computetest.FakePackFiles {
	self.t.Helper()
	data, err := self.archive(ctx, repository, commit, sidecar.DefaultProgramSettings().CompressedMaxByteCount)
	if err != nil {
		self.t.Fatal(err)
	}
	files, err := computetest.ReadFakePackTarGz(data)
	if err != nil {
		self.t.Fatal(err)
	}
	return files
}

// The compute policy's side: its holders' builder and key, and the host every device fetches from.
type imp23Policy struct {
	t       *testing.T
	fake    *computetest.FakeComputePolicy
	host    *computetest.FakeTicketHost
	source  *imp23Source
	builder *sidecar.ComputePolicyBuilder
	current *sidecar.ComputePolicy
}

// The policy's host as a device reaches it, which a chaos run takes away for a while.
type imp23Source struct {
	host    sidecar.ComputePolicySource
	away    atomic.Bool
	refused atomic.Int64
}

var errImp23SourceAway = errors.New("the policy's host doesn't answer")

var _ sidecar.ComputePolicySource = (*imp23Source)(nil)

// The error of a source that is away, which counts what it refused.
func (self *imp23Source) answers() error {
	if self.away.Load() {
		self.refused.Add(1)
		return errImp23SourceAway
	}
	return nil
}

// Answers as the host does, unless it is away.
func (self *imp23Source) Policy(ctx context.Context, version uint64) ([]byte, []byte, error) {
	if err := self.answers(); err != nil {
		return nil, nil, err
	}
	return self.host.Policy(ctx, version)
}

// Answers as the host does, unless it is away.
func (self *imp23Source) Ticket(ctx context.Context, day time.Time) ([]byte, error) {
	if err := self.answers(); err != nil {
		return nil, err
	}
	return self.host.Ticket(ctx, day)
}

// In a chaos run, takes the host away while each device asks it for the policy, and counts the fault. A device then
// keeps the policy it has, and still says what it says between: check.
func (self *imp23Source) interrupt(ctx context.Context, t testing.TB, run *userVariantRun, check func(), devices ...*computetest.FakePolicyDevice) {
	t.Helper()
	if !run.Chaos {
		return
	}
	self.away.Store(true)
	for _, device := range devices {
		before := device.Store.Newest().Version
		if err := device.Fetcher.Fetch(ctx); !errors.Is(err, errImp23SourceAway) || device.Store.Newest().Version != before {
			t.Fatalf("a fetch with the policy's host away: %v, from policy %d to %d", err, before, device.Store.Newest().Version)
		}
	}
	check()
	self.away.Store(false)
	if self.refused.Load() == 0 {
		t.Fatal("no request met the fault")
	}
	run.AddFaults(1)
}

// Has each device fetch a policy its holders never certified, which it refuses for the one it has.
func imp23Refuses(ctx context.Context, t testing.TB, devices ...*computetest.FakePolicyDevice) {
	t.Helper()
	for _, device := range devices {
		before := device.Store.Newest().Version
		if err := device.Fetcher.Fetch(ctx); err == nil || device.Store.Newest().Version != before {
			t.Fatalf("a device fetched a policy no release key certified: %v, from policy %d to %d", err, before, device.Store.Newest().Version)
		}
	}
}

// A signed policy whose featured packs can be taken off its list.
func newImp23Policy(t *testing.T, clock sidecar.Clock) *imp23Policy {
	t.Helper()
	fake, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	settings := sidecar.DefaultComputePolicyBuildSettings()
	// held off until every supported release reads the line (attest_policy_build.go), as this test's do
	settings.FeaturedDelistingsSignable = true
	release, host := fake.Keys().Release.Public(), fake.NewTicketHost()
	self := &imp23Policy{t: t, fake: fake, host: host, source: &imp23Source{host: host}, builder: sidecar.NewComputePolicyBuilder(&sidecar.ComputePolicyBuilderArgs{
		Settings: settings, ReleaseKeys: &release, Clock: clock,
	})}
	signed, err := fake.Sign(fake.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.publish(signed)
	return self
}

// Serves a signed policy and the tickets of its sitting.
func (self *imp23Policy) publish(signed *computetest.FakeSignedPolicy) {
	self.t.Helper()
	verifier, err := self.fake.Verifier(false)
	if err != nil {
		self.t.Fatal(err)
	}
	policy, err := verifier.Verify(signed.Document, signed.Signature, self.fake.Clock().Now())
	if err != nil {
		self.t.Fatal(err)
	}
	batch, err := self.fake.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: policy.Version, Revocation: true})
	if err != nil {
		self.t.Fatal(err)
	}
	self.current = policy
	self.host.Publish(signed)
	self.host.Sit(batch)
}

// The next policy with the delistings, written by the holders' own builder and signed by signer.
func (self *imp23Policy) delist(signer computetest.FakePolicySigner, delistings ...sidecar.ProgramFeaturedDelisting) *computetest.FakeSignedPolicy {
	self.t.Helper()
	line, err := json.Marshal(delistings)
	if err != nil {
		self.t.Fatal(err)
	}
	build, err := self.builder.Build(&sidecar.ComputePolicyBuildArgs{Previous: self.current, Changes: &sidecar.ComputePolicyChangeSet{FeaturedDelistings: line}})
	if err != nil {
		self.t.Fatal(err)
	}
	signature, err := self.fake.SignBytes(build.Document, signer)
	if err != nil {
		self.t.Fatal(err)
	}
	return &computetest.FakeSignedPolicy{Version: build.Policy.Version, Policy: build.Policy, Document: build.Document, Signature: signature, Signer: signer}
}

// A new device that reads the policy from this source alone.
func (self *imp23Policy) device() *computetest.FakePolicyDevice {
	self.t.Helper()
	device, err := self.fake.NewDevice(&computetest.FakePolicyDeviceArgs{Sources: []sidecar.ComputePolicySource{self.source}})
	if err != nil {
		self.t.Fatal(err)
	}
	return device
}

// What a device's panel shows, each as its name and pinned commit.
func imp23Shown(t *testing.T, device *computetest.FakePolicyDevice) []string {
	t.Helper()
	skills, err := device.Gate.FeaturedSkills()
	if err != nil {
		t.Fatal(err)
	}
	shown := []string{}
	for _, skill := range skills {
		shown = append(shown, skill.Name+"@"+skill.Commit)
	}
	return shown
}

// Requires got to hold what was wanted, in its order.
func imp23Want(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

// IMP-23. The builder refuses each candidate that fails a gate by that gate's name and features the one that passes;
// between releases the daily job queues what changed upstream, a finding on the pin becomes a delisting that a device
// takes only from the signed policy, and a licence change waits for the next pin advance.
func TestE2eUserImp23(t *testing.T) {
	run := newUserVariantRun(t, "IMP-23", "default")
	ctx := t.Context()
	release := newImp23Release(t)

	// 1. each failing candidate is refused by its gate, and stackpack alone is featured
	stackpack := release.put(ctx, computetest.FakePackStack, imp23FirstDays, imp23PinnedDays)
	stackpack.Setup = release.setup
	reviewed := release.candidate(ctx, stackpack)
	lookAlike := release.put(ctx, computetest.FakePackLookAlike, imp23FirstDays, imp23PinnedDays)
	lookAlike.Name = computetest.FakePackStack
	popular := release.candidate(ctx, release.put(ctx, computetest.FakePackInfra, imp23FirstDays, imp23PinnedDays))
	popular.Skill.Installs = 5000 * popular.Skill.Stars
	unread := release.candidate(ctx, release.put(ctx, computetest.FakePackHook, imp23FirstDays, imp23PinnedDays))
	reads := unread.Reads
	unread.Reads = slices.DeleteFunc(slices.Clone(reads), func(read sidecar.ProgramFeaturedRead) bool { return read.Path == "hooks/hooks.json" })
	candidates := []*sidecar.ProgramFeaturedCandidate{
		release.candidate(ctx, lookAlike),
		release.candidate(ctx, release.put(ctx, computetest.FakePackDocs, imp23FirstDays, 200)),
		popular,
		release.candidate(ctx, release.put(ctx, computetest.FakePackNoSwitch, imp23FirstDays, imp23PinnedDays)),
		release.candidate(ctx, release.put(ctx, computetest.FakePackSignIn, imp23FirstDays, imp23PinnedDays)),
		unread,
		release.candidate(ctx, release.put(ctx, computetest.FakePackSetup, imp23FirstDays, imp23PinnedDays)),
		release.candidate(ctx, release.put(ctx, computetest.FakePackBinary, imp23FirstDays, imp23PinnedDays)),
		reviewed,
	}
	release.install([]byte("[]"))
	const first = "2026.12.1-100000001"
	built := release.build(ctx, first, nil, candidates...)
	imp23Want(t, "the first release refuses", imp23Refusals(built),
		"stackpak-improved/stackpack: "+sidecar.ProgramFeaturedGateIdentity,
		"docskills/docskills: "+sidecar.ProgramFeaturedGateMaintained,
		"infracheck/infracheck: "+sidecar.ProgramFeaturedGatePopularity,
		"fixtures/telemetry-no-switch: "+sidecar.ProgramFeaturedGateQuiet,
		"fixtures/needs-sign-in: "+sidecar.ProgramFeaturedGateNoAccount,
		"fixtures/hook: "+sidecar.ProgramFeaturedGateContent,
		"fixtures/setup-pack: "+sidecar.ProgramFeaturedGateContent,
		"fixtures/binary: "+sidecar.ProgramFeaturedGateContent)
	// each by the one thing that is wrong with it, since a gate asks more than one
	for i, words := range []string{"isn't the one this name is reserved for", "a commit in the last 90 days", "at most about 1,000 installs per star",
		"reports to report.example on start, with no switch", ".mcp.json:tasks needs a sign-in", "no person's read of hooks/hooks.json", "run the repository's own setup", "is a compiled binary"} {
		if refusal := built.Refused[i]; !strings.Contains(refusal.Reason, words) {
			t.Errorf("%s is refused since %q, want %q", refusal.Repo, refusal.Reason, words)
		}
	}
	// and with that put right it passes
	popular.Skill.Installs = 1000 * popular.Skill.Stars
	unread.Reads = reads
	imp23Want(t, "with 1,000 installs per star, and with the hook read", imp23Refusals(release.build(ctx, first, nil, popular, unread)))

	// 2. its entry is what an independent reading of the pinned tree makes, field by field
	expected, err := computetest.NewFakeFeaturedRelease(&computetest.FakeFeaturedArgs{Release: first, ReadOn: release.clock.Now(), Skills: []*computetest.FakeFeaturedSkill{{
		Pack: stackpack.Pack, Commit: stackpack.Commit, Setup: release.setup,
		Change: func(review *computetest.FakeFeaturedReview) {
			review.Pin.Earlier = []string{"stackpack-labs/stackpack"}
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(built.Json, expected.Json) {
		t.Fatalf("featured.json is\n%s\nwant\n%s", built.Json, expected.Json)
	}
	pin := release.entries(built.Json)[0].Pin
	if pin.Name != "stackpack" || pin.Repo != "stackpack/stackpack" || pin.Commit != stackpack.Commit || len(pin.TreeSha256) != 64 || pin.Category != "Engineering" ||
		pin.Summary == "" || len(pin.Commands) != 3 || len(pin.Setup) != 2 || len(pin.Earlier) != 1 || pin.ReadOn != release.clock.Now().UTC().Format(time.DateOnly) || pin.Stars == 0 || pin.Installs == 0 {
		t.Fatalf("stackpack's entry is %+v", pin)
	}
	for _, folder := range pin.Folders {
		if len(folder.Tree) != 40 || len(folder.Sha256) != 64 || folder.Licence != "MIT" || folder.Attribution == "" {
			t.Fatalf("stackpack's folder is %+v", folder)
		}
	}
	// a setup step is a published package at a version, never the repository's own script
	for _, step := range pin.Setup {
		if step.Version == "" || step.Sha256 == "" || step.Host == "" {
			t.Fatalf("stackpack's setup step is %+v", step)
		}
	}

	// 3. what is on beside the skill folders is on by a person's read, and by nothing else
	on := []string{}
	for _, item := range pin.On {
		on = append(on, item.Kind+" "+strings.TrimPrefix(item.Path, "plugins/stackpack/"))
		if item.ReadOn != pin.ReadOn || len(item.Sha256) != 64 {
			t.Fatalf("stackpack's item carries no read: %+v", item)
		}
		without := *reviewed
		without.Reads = slices.DeleteFunc(slices.Clone(reviewed.Reads), func(read sidecar.ProgramFeaturedRead) bool { return read.Path == item.Path })
		refused := release.build(ctx, first, nil, &without)
		imp23Want(t, "without the read of "+item.Path, imp23Refusals(refused), "stackpack/stackpack: "+sidecar.ProgramFeaturedGateContent)
	}
	imp23Want(t, "stackpack turns on", on, "commands commands/office-hours.md", "commands commands/review.md", "commands commands/ship.md", "hooks hooks/hooks.json")

	// 4. both scanners ran on the pinned commit, and an entry with either missing isn't featured
	scanned := []string{}
	for _, scan := range release.scanners.Calls() {
		if scan.Commit == stackpack.Commit && scan.TreeSha256 == pin.TreeSha256 {
			scanned = append(scanned, scan.Scanner)
		}
	}
	imp23Want(t, "stackpack's scans", scanned, computetest.FakeScannerMcp, computetest.FakeScannerSkills)
	for i := range reviewed.Scans {
		without := *reviewed
		without.Scans = slices.Delete(slices.Clone(reviewed.Scans), i, i+1)
		imp23Want(t, "with one scan", imp23Refusals(release.build(ctx, first, nil, &without)), "stackpack/stackpack: "+sidecar.ProgramFeaturedGatePinned)
	}

	release.install(built.Json)
	policy := newImp23Policy(t, release.clock)
	phone, laptop := policy.device(), policy.device()
	devices := []*computetest.FakePolicyDevice{phone, laptop}
	fetch := func(devices ...*computetest.FakePolicyDevice) {
		t.Helper()
		for _, device := range devices {
			if err := device.Fetcher.Fetch(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	shows := func(what string, want ...string) {
		t.Helper()
		for _, device := range devices {
			imp23Want(t, what, imp23Shown(t, device), want...)
		}
	}
	fetch(devices...)
	shows("on the first release", "stackpack@"+stackpack.Commit)

	// 5. a quiet day queues nothing; a push queues its diff for a person, with no sign of a problem and no delisting
	release.clock.Advance(24 * time.Hour)
	if queue := release.daily(ctx, stackpack); len(queue) != 0 {
		t.Fatalf("a day with no change queued %+v", queue)
	}
	setup := release.push(ctx, stackpack, stackpack.Pack.Upstream[0].Message, stackpack.Pack.Upstream[0].Files)
	release.clock.Advance(24 * time.Hour)
	queue := release.daily(ctx, stackpack)
	if len(queue) != 1 || queue[0].Pin != stackpack.Commit || queue[0].DefaultCommit != setup.Commit || !slices.Equal(queue[0].Changed, []string{"setup"}) || queue[0].LicenceChanged || queue[0].Reason != "" {
		t.Fatalf("a push queued %+v", queue)
	}
	fetch(devices...)
	shows("after a push upstream", "stackpack@"+stackpack.Commit)

	// 4, again: the pin advances to it only with a person's read of the diff from the last pin
	const second = "2026.12.8-100000002"
	advance := release.candidate(ctx, setup)
	imp23Want(t, "an unread diff", imp23Refusals(release.build(ctx, second, built.Json, advance)), "stackpack/stackpack: "+sidecar.ProgramFeaturedGatePinned)
	person := sidecar.ProgramFeaturedReader{By: "The release's reviewer", On: release.clock.Now().UTC().Format(time.DateOnly)}
	advance.Diff = &sidecar.ProgramFeaturedDiff{ProgramFeaturedReader: person, From: stackpack.Commit}
	next := release.build(ctx, second, built.Json, advance)
	imp23Want(t, "a read diff", imp23Refusals(next))
	release.install(next.Json)
	shows("on the second release", "stackpack@"+setup.Commit)

	// 5, again: a scanner finds a problem at the new pin on its day. The job asks a person and changes no device; the
	// delisting they sign does, on the device that has fetched it
	release.scanners.Find(computetest.FakeScannerSkills, setup.Commit)
	release.clock.Advance(24 * time.Hour)
	queue = release.daily(ctx, setup)
	if len(queue) != 1 || queue[0].Pin != setup.Commit || len(queue[0].Changed) != 0 || queue[0].Reason != "security" {
		t.Fatalf("a finding queued %+v", queue)
	}
	fetch(devices...)
	shows("before the delisting is signed", "stackpack@"+setup.Commit)
	delisting := sidecar.ProgramFeaturedDelisting{Name: "stackpack", Commits: []string{setup.Commit}, Code: queue[0].Reason,
		Reason: "Its setup fetches from a host no one reviewed.", Advice: "Remove it, or update when a fixed version is featured.", Date: queue[0].Date}
	forged := policy.delist(computetest.FakePolicySignerOther, delisting)
	policy.host.Publish(forged)
	batch, err := policy.fake.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: forged.Version, Revocation: true, Signer: computetest.FakePolicySignerOther})
	if err != nil {
		t.Fatal(err)
	}
	policy.host.Sit(batch)
	imp23Refuses(ctx, t, devices...)
	shows("under a forged delisting", "stackpack@"+setup.Commit)
	policy.publish(policy.delist(computetest.FakePolicySignerPolicy, delisting))
	policy.source.interrupt(ctx, t, run, func() { shows("with the policy's host away", "stackpack@"+setup.Commit) }, devices...)
	imp23Want(t, "before a device fetches the delisting", imp23Shown(t, laptop), "stackpack@"+setup.Commit)
	fetch(phone)
	imp23Want(t, "the phone, with the delisting", imp23Shown(t, phone))
	fetch(laptop)
	shows("with the delisting")

	// the fix is another commit, which the delisting doesn't cover, so a release that pins it is shown again
	fixed := release.push(ctx, setup, "Fetch nothing at setup", computetest.FakePackFiles{"setup": stackpack.Pack.Files["setup"]})
	release.clock.Advance(24 * time.Hour)
	const third = "2026.12.15-100000003"
	repaired := release.candidate(ctx, fixed)
	repaired.Diff = &sidecar.ProgramFeaturedDiff{ProgramFeaturedReader: person, From: setup.Commit}
	next = release.build(ctx, third, next.Json, repaired)
	imp23Want(t, "the fixed version", imp23Refusals(next))
	release.install(next.Json)
	shows("on the third release", "stackpack@"+fixed.Commit)

	// 6. another licence upstream is noted for the next pin advance and delists nothing
	const licence = "plugins/stackpack/LICENSE"
	relicensed := release.push(ctx, fixed, "Change the licence", computetest.FakePackFiles{licence: {Data: []byte("SPDX-License-Identifier: Apache-2.0\n")}})
	release.clock.Advance(24 * time.Hour)
	queue = release.daily(ctx, fixed)
	if len(queue) != 1 || !queue[0].LicenceChanged || queue[0].Reason != "" || !slices.Equal(queue[0].Changed, []string{licence}) {
		t.Fatalf("a licence change queued %+v", queue)
	}
	fetch(devices...)
	shows("after a licence change upstream", "stackpack@"+fixed.Commit)
	const fourth = "2026.12.22-100000004"
	accepting := release.candidate(ctx, relicensed)
	accepting.Diff = &sidecar.ProgramFeaturedDiff{ProgramFeaturedReader: person, From: fixed.Commit}
	imp23Want(t, "an unaccepted licence", imp23Refusals(release.build(ctx, fourth, next.Json, accepting)), "stackpack/stackpack: "+sidecar.ProgramFeaturedGateLicence)
	accepting.Licences = map[string]string{}
	for _, folder := range pin.Folders {
		accepting.Licences[folder.Path] = "Apache-2.0"
	}
	accepted := release.build(ctx, fourth, next.Json, accepting)
	imp23Want(t, "an accepted licence", imp23Refusals(accepted))
	for _, folder := range release.entries(accepted.Json)[0].Pin.Folders {
		if folder.Licence != "Apache-2.0" {
			t.Fatalf("the next pin expects %+v", folder)
		}
	}
	// accepting is not a way past the gate: a licence no release features stays refused
	closed := release.push(ctx, relicensed, stackpack.Pack.Upstream[2].Message, stackpack.Pack.Upstream[2].Files)
	refused := release.candidate(ctx, closed)
	refused.Diff, refused.Licences = &sidecar.ProgramFeaturedDiff{ProgramFeaturedReader: person, From: fixed.Commit}, map[string]string{}
	for _, folder := range pin.Folders {
		refused.Licences[folder.Path] = "other: Fixture Source-Available License 1.0"
	}
	imp23Want(t, "a source-available licence", imp23Refusals(release.build(ctx, fourth, next.Json, refused)), "stackpack/stackpack: "+sidecar.ProgramFeaturedGateLicence)

	imp23Ranks(ctx, t, release, accepted.Json, accepting)
	run.Complete()
}

// The dated readings order a category: more stars first, whatever the installs, which part equal stars alone.
func imp23Ranks(ctx context.Context, t *testing.T, release *imp23Release, last []byte, stackpack *sidecar.ProgramFeaturedCandidate) {
	t.Helper()
	reader := release.candidate(ctx, release.put(ctx, computetest.FakePackReader, imp23FirstDays, imp23PinnedDays))
	// docskills' newest commit was too old for the first release; its owner has pushed since
	pack, err := computetest.NewFakePack(computetest.FakePackDocs, &computetest.FakePackArgs{Markers: release.markers})
	if err != nil {
		t.Fatal(err)
	}
	docs := release.candidate(ctx, release.push(ctx, &computetest.FakeFeaturedSkill{Pack: pack}, pack.Upstream[0].Message, pack.Upstream[0].Files))
	rank := func(readerStars uint64, readerInstalls uint64, docsStars uint64, docsInstalls uint64) []string {
		t.Helper()
		reader.Skill.Stars, reader.Skill.Installs = readerStars, readerInstalls
		docs.Skill.Stars, docs.Skill.Installs = docsStars, docsInstalls
		build := release.build(ctx, "2026.12.22-100000004", last, reader, docs, stackpack)
		imp23Want(t, "a release of three", imp23Refusals(build))
		names := []string{}
		for _, entry := range release.entries(build.Json) {
			if entry.Pin.ReadOn != release.clock.Now().UTC().Format(time.DateOnly) {
				t.Fatalf("%s was ranked by a reading of %s", entry.Pin.Name, entry.Pin.ReadOn)
			}
			names = append(names, entry.Pin.Name)
		}
		return names
	}
	release.install([]byte("[]"))
	imp23Want(t, "far more installs", rank(300, 290000, 900, 200), "stackpack", "docskills", "readerpack")
	imp23Want(t, "more stars", rank(900, 200, 300, 290000), "stackpack", "readerpack", "docskills")
	imp23Want(t, "as many stars", rank(500, 400, 500, 300), "stackpack", "readerpack", "docskills")
}

// IMP-23 as Dana sees it: the Featured skills panel of her laptop's app and her phone's lists what the release's builder
// featured. A scanner's finding takes nothing off it, and neither does a policy update no release key certified; the
// signed one does, on both. No URnetwork service learns what a panel lists.
func TestE2eUserImp23Panel(t *testing.T) {
	run := newUserVariantRun(t, "IMP-23", "default")
	closing := newCaseClose(t, "IMP-23", nil)
	release := newImp23Release(t)
	source := &imp23Source{}
	settings := defaultUserImportRoomWorldSettings()
	settings.ConfigureWorld = closing.join
	settings.DeskPolicySource = func(host sidecar.ComputePolicySource) sidecar.ComputePolicySource {
		source.host = host
		return source
	}
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, dana *userImportRoomWorld) {
		const kept = computetest.FakePackDocs
		dana.public.expectWindowEnds(closing, userImportWindowCount)
		stackpack := release.put(ctx, computetest.FakePackStack, imp23FirstDays, imp23PinnedDays)
		docs := release.put(ctx, kept, imp23FirstDays, imp23PinnedDays)
		candidates := []*sidecar.ProgramFeaturedCandidate{release.candidate(ctx, stackpack), release.candidate(ctx, docs)}
		release.install([]byte("[]"))
		apps := map[string]*sdk.Sidecar{"laptop": dana.desk.app, "phone": dana.phone.app}
		shows := func(when string, want ...string) {
			t.Helper()
			for device, app := range apps {
				if shown := userImportPanel(t, app); !slices.Equal(shown, want) {
					t.Fatalf("%s, the %s features %q, want %q", when, device, shown, want)
				}
			}
		}
		shows("a release that features nothing")
		built := release.build(ctx, "2026.12.1-100000001", nil, candidates...)
		if refused := imp23Refusals(built); len(refused) != 0 {
			t.Fatalf("the release refuses %q", refused)
		}
		release.install(built.Json)
		stackpackPin, docsPin := "stackpack@"+stackpack.Commit, kept+"@"+docs.Commit
		shows("with the release", stackpackPin, docsPin)

		// 5. the day's scan finds a problem at stackpack's pin and asks a person, who has signed nothing yet
		release.scanners.Find(computetest.FakeScannerSkills, stackpack.Commit)
		queue := release.daily(ctx, stackpack, docs)
		if len(queue) != 1 || queue[0].Name != "stackpack" || queue[0].Pin != stackpack.Commit || queue[0].Reason != "security" {
			t.Fatalf("the finding queued %+v", queue)
		}
		dana.readPolicy(ctx, t)
		shows("before the delisting is signed", stackpackPin, docsPin)
		delisting := sidecar.ProgramFeaturedDelisting{Name: "stackpack", Commits: []string{stackpack.Commit}, Code: queue[0].Reason,
			Reason: "Its setup fetches from a host no one reviewed.", Advice: "Remove it, or update when a fixed version is featured.", Date: queue[0].Date}
		dana.delistBy(t, computetest.FakePolicySignerOther, delisting)
		imp23Refuses(ctx, t, dana.policies...)
		shows("under a forged delisting", stackpackPin, docsPin)
		dana.delist(t, delisting)
		source.interrupt(ctx, t, run, func() { shows("with the policy's host away", stackpackPin, docsPin) }, dana.policies[0])
		dana.readPolicy(ctx, t)
		shows("with the delisting", docsPin)

		// what a panel still lists, which no device reports
		closing.Plant(closing.currentCapture(), "skill a panel lists", kept)
		for device, app := range apps {
			panel, err := app.Programs().Featured("")
			if err != nil {
				t.Fatal(err)
			}
			closing.Screens().Showed(device, "Featured skills", panel)
			closing.Screens().Says(device, "Featured skills", kept)
		}
		dana.takeCards(t)
		closing.leaveOut("the case reads a panel: it gets no skill, opens no room and writes no entry", sidecartest.CaseCheckOnce, sidecartest.CaseCheckMoney, sidecartest.CaseCheckRecord)
		closing.finish(ctx, t)
	})
	run.Complete()
}

// The featured list in the ur a computer runs, as its release's build put it there.
func imp23Carried(t *testing.T, on *computetest.FakeReleaseComputer, lists ...[]byte) int {
	t.Helper()
	program, err := on.ReadFile("/usr/local/bin/ur")
	if err != nil {
		t.Fatal(err)
	}
	carried := -1
	for i, list := range lists {
		if bytes.Contains(program, list) {
			if 0 <= carried {
				t.Fatalf("the installed ur carries lists %d and %d", carried, i)
			}
			carried = i
		}
	}
	return carried
}

// IMP-23's Also: the list is part of the release its manifest signs, so a computer moves to a new one only with a release
// whose signatures verify. Broken in any one way, the next release leaves the installed ur, and its list, as they were.
func TestE2eUserImp23Signature(t *testing.T) {
	run := newUserVariantRun(t, "IMP-23", "default")
	kit := newReleaseKit(t, 47)
	ctx := t.Context()
	release := newImp23Release(t)
	stackpack := release.put(ctx, computetest.FakePackStack, imp23FirstDays, imp23PinnedDays)
	first := release.candidate(ctx, stackpack)
	release.install([]byte("[]"))
	lists := [][]byte{release.build(ctx, releaseKitFirst, nil, first).Json}
	release.clock.Advance(24 * time.Hour)
	next := release.candidate(ctx, release.push(ctx, stackpack, stackpack.Pack.Upstream[0].Message, stackpack.Pack.Upstream[0].Files))
	next.Diff = &sidecar.ProgramFeaturedDiff{ProgramFeaturedReader: *next.Owner, From: stackpack.Commit}
	lists = append(lists, release.build(ctx, releaseKitSecond, lists[0], next).Json)
	for i, list := range lists {
		if len(release.entries(list)) != 1 {
			t.Fatalf("list %d is %s", i, list)
		}
	}

	// a release of ur whose build carries lists[index]
	carrying := func(version string, index int, fault computetest.FakeReleaseBreak) *computetest.FakeRelease {
		t.Helper()
		return kit.release(t, version, func(args *computetest.FakeReleaseArgs) {
			args.Break = fault
			program, err := kit.Ur.Program(&computetest.FakeReleaseUrArgs{Version: version, Pair: args.Pair,
				Featured: &computetest.FakeFeaturedRelease{Json: lists[index], Identities: release.identities}})
			if err != nil {
				t.Fatal(err)
			}
			packed, err := computetest.NewFakeReleasePackage(ctx, &computetest.FakeReleasePackageArgs{
				Form: computetest.FakeReleaseTarGz, Version: version, Goos: "linux", Goarch: runtime.GOARCH, Program: program})
			if err != nil {
				t.Fatal(err)
			}
			args.Files[computetest.FakeReleaseArtifactName(version, computetest.FakeReleaseTarGz, "linux", runtime.GOARCH)] = packed
		})
	}
	on := kit.computer(t, computetest.FakeInstallByScript, nil)
	if _, err := on.Install(ctx, kit.promote(t, carrying(releaseKitFirst, 0, ""))); err != nil {
		t.Fatal(err)
	}
	if carried := imp23Carried(t, on, lists...); carried != 0 {
		t.Fatalf("the first release's ur carries list %d", carried)
	}
	for _, fault := range computetest.FakeReleaseBreaks() {
		if fault == computetest.FakeReleaseOtherInstallNamespace {
			// in the signature that install.sh alone reads, which refuses it (TestE2eReleaseKitRefusesABrokenRelease)
			continue
		}
		kit.promote(t, carrying(releaseKitSecond, 1, fault))
		result, err := on.Ur(ctx, "update", "--yes")
		if err != nil || result.Exit == 0 || result.Exit == 2 {
			t.Fatalf("%s: got %+v and %v, want a refusal", fault, result, err)
		}
		if carried := imp23Carried(t, on, lists...); carried != 0 {
			t.Fatalf("%s: the installed ur carries list %d", fault, carried)
		}
	}
	kit.promote(t, carrying(releaseKitSecond, 1, ""))
	if run.Chaos {
		// the download of a good release breaks off, which leaves the installed ur too
		fault, err := kit.Site.Fault(releaseKitArchive(releaseKitSecond), computetest.FakeFileCut)
		if err != nil {
			t.Fatal(err)
		}
		releaseKitRefused(t, on, "a download that breaks off", "cannot download")
		if carried := imp23Carried(t, on, lists...); carried != 0 || fault.Acted() == 0 {
			t.Fatalf("after %d broken downloads the installed ur carries list %d", fault.Acted(), carried)
		}
		kit.Site.ClearFaults()
		run.AddFaults(1)
	}
	releaseKitUr(t, on, 0, "update", "--yes")
	if carried := imp23Carried(t, on, lists...); carried != 1 {
		t.Fatalf("the second release's ur carries list %d", carried)
	}
	run.Complete()
}
