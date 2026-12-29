//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What a template meets outside the product: the release that carries it, which these tests rebuild with another
// version or the bench's report, and the deployment's reader of a repository and of the agents' enclave
// (sidecar.ProgramTemplateProvider), for which the product has an interface and no implementation.
package sidecare2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// What a scheduled run may still spend, and its model turns.
	templateRunNanoUsd = 500_000_000
	templateRunTurns   = 20
)

// One template archive, open for a change.
type templateArchive struct {
	// agentx.json, whose digests pack writes again.
	manifest map[string]any
	// The digest of agentx.json as shipped, which is the hash a program made from the template carries. A row of the
	// release's manifest holds the whole archive's instead.
	digest string
	files  map[string][]byte
}

// One row of a release's manifest.
type templateReleaseEntry struct {
	Id      string `json:"id"`
	Version string `json:"version"`
	Sha256  string `json:"sha256"`
}

// The template's own part of the manifest.
func (self *templateArchive) template() map[string]any {
	return self.manifest["template"].(map[string]any)
}

// The template's checks as the release pins them.
func (self *templateArchive) checks(t testing.TB) []sidecar.ProgramTemplateCheck {
	t.Helper()
	raw, err := json.Marshal(self.template()["checks"])
	if err != nil {
		t.Fatal(err)
	}
	var checks []sidecar.ProgramTemplateCheck
	if err := json.Unmarshal(raw, &checks); err != nil {
		t.Fatal(err)
	}
	return checks
}

// Writes the archive as the release's packer does: agentx.json first, then the other files in order.
func (self *templateArchive) pack(t testing.TB) []byte {
	t.Helper()
	digests := map[string]string{}
	for name, data := range self.files {
		digest := sha256.Sum256(data)
		digests[name] = hex.EncodeToString(digest[:])
	}
	self.manifest["files"] = digests
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(self.manifest); err != nil {
		t.Fatal(err)
	}
	files := maps.Clone(self.files)
	files["agentx.json"] = bytes.TrimSuffix(encoded.Bytes(), []byte("\n"))
	var packed bytes.Buffer
	zipped := gzip.NewWriter(&packed)
	writer := tar.NewWriter(zipped)
	for _, name := range append([]string{"agentx.json"}, slices.Sorted(maps.Keys(self.files))...) {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(files[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipped.Close(); err != nil {
		t.Fatal(err)
	}
	return packed.Bytes()
}

// Opens a release's archives, in its display order.
func openTemplateRelease(t testing.TB, release fs.FS) ([]templateReleaseEntry, map[string]*templateArchive) {
	t.Helper()
	raw, err := fs.ReadFile(release, "programtemplates/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	var entries []templateReleaseEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	archives := map[string]*templateArchive{}
	for _, entry := range entries {
		data, err := fs.ReadFile(release, "programtemplates/"+entry.Id+".agentx")
		if err != nil {
			t.Fatal(err)
		}
		zipped, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		archive := &templateArchive{files: map[string][]byte{}}
		reader := tar.NewReader(zipped)
		for {
			header, err := reader.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			if header.Name != "agentx.json" {
				archive.files[header.Name] = content
				continue
			}
			digest := sha256.Sum256(content)
			archive.digest = hex.EncodeToString(digest[:])
			if err := json.Unmarshal(content, &archive.manifest); err != nil {
				t.Fatal(err)
			}
		}
		archives[entry.Id] = archive
	}
	return entries, archives
}

// The embedded release with edit made to its archives. A template edit deletes is not in the release.
func newTemplateRelease(t testing.TB, edit func(map[string]*templateArchive)) fs.FS {
	t.Helper()
	entries, archives := openTemplateRelease(t, sidecar.ProgramTemplateReleaseForTest())
	edit(archives)
	release := fstest.MapFS{}
	packed := []templateReleaseEntry{}
	for _, entry := range entries {
		archive := archives[entry.Id]
		if archive == nil {
			continue
		}
		data := archive.pack(t)
		digest := sha256.Sum256(data)
		release["programtemplates/"+entry.Id+".agentx"] = &fstest.MapFile{Data: data}
		packed = append(packed, templateReleaseEntry{Id: entry.Id, Version: archive.template()["version"].(string), Sha256: hex.EncodeToString(digest[:])})
	}
	manifest, err := json.Marshal(packed)
	if err != nil {
		t.Fatal(err)
	}
	release["programtemplates/manifest.json"] = &fstest.MapFile{Data: manifest}
	return release
}

// The release checksum of one tool at one version, over the bytes templateTool answers.
func templateToolPin(tool, version string) sidecar.ProgramSha256 {
	return sha256.Sum256([]byte(templateTool(tool, version)))
}

// A tool's artifact: a name and a version stand in for its bytes.
func templateTool(tool, version string) string {
	return "synthetic " + tool + " " + version
}

// One repository as its host's reader gives it.
type templateRepository struct {
	base    string
	files   map[string]string
	hosted  bool
	actions bool
	// What each tool finds in it, by the tool's name.
	findings map[string]string
}

// One check the enclave ran for a template.
type templateCheckRun struct {
	repository string
	tool       string
	version    string
	run        sidecar.Id
}

// One checkout of the enclave's that a device asked the host for. run is zero for an install or an update.
type templateOpening struct {
	device     sidecar.Id
	repository string
	run        sidecar.Id
}

// One first run's delivery, with the schedule entry that approved it.
type templateDelivery struct {
	sidecar.ProgramTemplateDelivery
	repository string
	release    string
	entry      sidecar.Id
}

// What each reader takes for a tool that found nothing.
var templateCleanReports = map[string]string{
	"golangci": `{"Issues":[]}`, "paths": "", "json-lines": "", "json": "[]",
	"test2json": `{"Action":"run","Package":"api.example","Test":"TestApi"}
{"Action":"pass","Package":"api.example","Test":"TestApi"}
{"Action":"pass","Package":"api.example"}
`,
}

// What a deployment would know of its repositories and of the enclave that runs their checks. One host serves every
// device of the person.
type templateHost struct {
	stateLock    sync.Mutex
	repositories map[string]*templateRepository
	model        string
	cell         sidecar.ProgramTemplateCell
	runner       sidecar.Id
	runnerName   string
	hourNanoUsd  uint64
	pins         map[string]sidecar.ProgramSha256
	// each offer it answered, by the asking device
	offers     map[sidecar.Id]int
	deliveries []*templateDelivery
	checks     []templateCheckRun
	// the enclave runs its schedules, and so does each install once its approval stands
	hostsRuns bool
	// each checkout it opened, by the device that asked for it
	openings []templateOpening
	// each scheduled run whose private result it keeps
	retained []sidecar.ProgramTemplateRunScope
	changed  chan struct{}
}

// A host that reads repositories and serves model, with a pin for every tool of the embedded release.
func newTemplateHost(t testing.TB, model string, repositories map[string]*templateRepository) *templateHost {
	t.Helper()
	self := &templateHost{repositories: repositories, model: model, hourNanoUsd: uint64(enclaveWorldHourNanoUsd),
		pins: map[string]sidecar.ProgramSha256{}, offers: map[sidecar.Id]int{}, changed: make(chan struct{})}
	self.pinRelease(t, sidecar.ProgramTemplateReleaseForTest())
	return self
}

// Adds the checksums of every tool release carries.
func (self *templateHost) pinRelease(t testing.TB, release fs.FS) {
	t.Helper()
	_, archives := openTemplateRelease(t, release)
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, archive := range archives {
		for _, check := range archive.checks(t) {
			self.pins[check.Tool+"@"+check.Version] = templateToolPin(check.Tool, check.Version)
		}
	}
}

// Serves the person's next previews with model, measured as cell where that is not zero.
func (self *templateHost) serve(model string, cell sidecar.ProgramTemplateCell) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.model, self.cell = model, cell
}

// The offer of one read. Its revision is the digest of everything else in it, so any change makes another.
func (self *templateHost) offer(owner sidecar.ProgramTemplateOwner, repository, task string) (*sidecar.ProgramTemplateOffer, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := self.repositories[repository]
	if held == nil {
		return nil, sidecar.ErrProgramTemplateUnavailable
	}
	self.offers[owner.DeviceId]++
	offer := &sidecar.ProgramTemplateOffer{Owner: owner, Repository: repository, Task: task, RunnerId: self.runner, Runner: self.runnerName,
		Base: held.base, Files: maps.Clone(held.files), Model: self.model, Cell: self.cell, Zone: "UTC", CreatePriceNanoUsd: self.hourNanoUsd,
		Hosted: held.hosted, Actions: held.actions, ToolPins: maps.Clone(self.pins)}
	raw, err := json.Marshal(offer)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(raw)
	if offer.Revision, err = sidecar.IdFromBytes(digest[:16]); err != nil {
		return nil, err
	}
	return offer, nil
}

// How long a device waits for the enclave's first run, which proves its approval against the vault step by step.
const templateFirstRunWait = 2 * time.Minute

// One device's side of the host, over the provision source that launches its enclaves, or none.
type templateProvider struct {
	sidecar.EnclaveProvisionSource
	host   *templateHost
	device sidecar.Id
}

// Keeps which device asked for the checkout of scope, which no part of the scope says.
func (self *templateProvider) opened(scope sidecar.ProgramTemplateRunScope) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.openings = append(self.host.openings, templateOpening{device: self.device, repository: scope.Repository, run: scope.RunId})
}

// See sidecar.ProgramTemplateProvider.
func (self *templateProvider) TemplateOffer(ctx context.Context, owner sidecar.ProgramTemplateOwner, repository, task string) (*sidecar.ProgramTemplateOffer, error) {
	offer, err := self.host.offer(owner, repository, task)
	if err != nil {
		return nil, err
	}
	return offer, ctx.Err()
}

// The receipt of an installation of release, or none where the host never took its delivery.
func (self *templateProvider) TemplateInstalled(ctx context.Context, owner sidecar.ProgramTemplateOwner, revision sidecar.Id, repository string, program, schedule sidecar.Id, release string) (*sidecar.ProgramTemplateResult, error) {
	for _, delivery := range slices.Backward(self.host.delivered(repository)) {
		if delivery.Result.Program == program && delivery.Result.Schedule == schedule && delivery.release == release {
			result := delivery.Result
			return &result, ctx.Err()
		}
	}
	return nil, sidecar.ErrProgramTemplateUnavailable
}

// See sidecar.ProgramTemplateProvider.
func (self *templateProvider) OpenTemplateInstall(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateInstaller, error) {
	self.host.stateLock.Lock()
	waits := self.host.hostsRuns && self.device != checkout.Scope.RunnerId
	self.host.stateLock.Unlock()
	if waits {
		return &templateInstallView{templateInstaller: templateInstaller{templateGuest: templateGuest{host: self.host, checkout: checkout}}}, ctx.Err()
	}
	self.opened(checkout.Scope)
	return &templateInstaller{templateGuest: templateGuest{host: self.host, checkout: checkout}}, ctx.Err()
}

// See sidecar.ProgramTemplateProvider.
func (self *templateProvider) OpenTemplateRun(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) (sidecar.ProgramTemplateChecker, error) {
	self.opened(checkout.Scope)
	return &templateChecker{templateGuest: templateGuest{host: self.host, checkout: checkout}}, ctx.Err()
}

// One disposable checkout in the enclave.
type templateGuest struct {
	host     *templateHost
	checkout sidecar.ProgramTemplateCheckout
	files    map[string]string
}

// See sidecar.ProgramTemplateGuest: the checkout stands while its enclave is the one the host serves.
func (self *templateGuest) Current(ctx context.Context, checkout sidecar.ProgramTemplateCheckout) error {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	if checkout != self.checkout || checkout.Scope.RunnerId != self.host.runner {
		return sidecar.ErrProgramTemplateUnavailable
	}
	return ctx.Err()
}

// See sidecar.ProgramTemplateGuest.
func (self *templateGuest) Tool(ctx context.Context, tool, version string) (io.ReadCloser, sidecar.ProgramSha256, error) {
	return io.NopCloser(strings.NewReader(templateTool(tool, version))), templateToolPin(tool, version), ctx.Err()
}

// See sidecar.ProgramTemplateGuest.
func (self *templateGuest) Close() error { return nil }

// Runs one check: what the repository's findings hold for its tool, else a clean report.
func (self *templateGuest) check(check sidecar.ProgramTemplateCheck) ([]byte, int, error) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	scope := self.checkout.Scope
	self.host.checks = append(self.host.checks, templateCheckRun{repository: scope.Repository, tool: check.Tool, version: check.Version, run: scope.RunId})
	report, clean := templateCleanReports[check.Reader]
	if !clean {
		return nil, 0, sidecar.ErrProgramTemplateUnavailable
	}
	if found, ok := self.host.repositories[scope.Repository].findings[check.Tool]; ok {
		report = found
	}
	return []byte(report), 0, nil
}

// The checkout of one installation or update.
type templateInstaller struct {
	templateGuest
}

// See sidecar.ProgramTemplateInstaller.
func (self *templateInstaller) Receipt(ctx context.Context) (*sidecar.ProgramTemplateResult, error) {
	for _, delivery := range self.host.delivered(self.checkout.Scope.Repository) {
		if delivery.entry == self.checkout.InstallEntryId {
			result := delivery.Result
			return &result, ctx.Err()
		}
	}
	return nil, ctx.Err()
}

// The run an approved entry's install has, by the product's own rule for it (DESIGN-COMPUTE §41.29).
func templateFirstRun(entry sidecar.Id) sidecar.Id {
	digest := sha256.Sum256(append([]byte("ur template install\x00"), entry[:]...))
	return sidecar.Id(digest[:len(sidecar.Id{})])
}

// An install as a device that is not its enclave sees it: it waits for that one's delivery and has no checkout.
type templateInstallView struct {
	templateInstaller
}

// See sidecar.ProgramTemplateInstaller. An install the enclave gave up leaves no delivery, and fails the case here.
func (self *templateInstallView) Receipt(ctx context.Context) (*sidecar.ProgramTemplateResult, error) {
	ctx, cancel := context.WithTimeout(ctx, templateFirstRunWait)
	defer cancel()
	for {
		self.host.stateLock.Lock()
		changed := self.host.changed
		self.host.stateLock.Unlock()
		if receipt, err := self.templateInstaller.Receipt(ctx); err != nil || receipt != nil {
			return receipt, err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, fmt.Errorf("the enclave delivered no install on %s: %w", self.checkout.Scope.Repository, ctx.Err())
		}
	}
}

// See sidecar.ProgramTemplateInstaller.
func (self *templateInstaller) Prepare(ctx context.Context, files map[string]string) error {
	self.files = files
	return ctx.Err()
}

// See sidecar.ProgramTemplateInstaller.
func (self *templateInstaller) Check(ctx context.Context, check sidecar.ProgramTemplateCheck, verified sidecar.ProgramSha256, environment map[string]string) ([]byte, int, error) {
	return self.check(check)
}

// See sidecar.ProgramTemplateInstaller.
func (self *templateInstaller) Changes(ctx context.Context) (map[string]string, error) {
	return maps.Clone(self.files), ctx.Err()
}

// See sidecar.ProgramTemplateInstaller: one delivery an approval.
func (self *templateInstaller) Commit(ctx context.Context, checkout sidecar.ProgramTemplateCheckout, delivery *sidecar.ProgramTemplateDelivery) error {
	if receipt, err := self.Receipt(ctx); err != nil || receipt != nil {
		return sidecar.ErrProgramVersionConflict
	}
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.deliveries = append(self.host.deliveries, &templateDelivery{ProgramTemplateDelivery: *delivery, repository: checkout.Scope.Repository,
		release: checkout.ReleaseSha256, entry: checkout.InstallEntryId})
	self.host.wakeWithLock()
	return nil
}

// The checkout of one scheduled run.
type templateChecker struct {
	templateGuest
}

// See sidecar.ProgramTemplateChecker: the tree, and the template, release and model that run on it.
func (self *templateChecker) Base(ctx context.Context) (*sidecar.ProgramTemplateRunBase, error) {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	checkout := self.checkout
	return &sidecar.ProgramTemplateRunBase{Scope: checkout.Scope, Files: maps.Clone(self.host.repositories[checkout.Scope.Repository].files),
		Cell: sidecar.ProgramTemplateCell{Template: checkout.Template, Manifest: checkout.ReleaseSha256, Model: checkout.Scope.Model}}, ctx.Err()
}

// See sidecar.ProgramTemplateChecker.
func (self *templateChecker) Meter(ctx context.Context) (uint64, int, error) {
	return templateRunNanoUsd, templateRunTurns, ctx.Err()
}

// See sidecar.ProgramTemplateRunChecks.
func (self *templateChecker) CheckTree(ctx context.Context, tree map[string]string, check sidecar.ProgramTemplateCheck, pin sidecar.ProgramSha256, environment map[string]string) ([]byte, int, error) {
	return self.check(check)
}

// See sidecar.ProgramTemplateRunChecks: these repositories are clean between their updates, so nothing asks for a fix.
func (self *templateChecker) Fix(ctx context.Context, request sidecar.ProgramTemplateFixRequest) (map[string]string, error) {
	return nil, sidecar.ErrProgramTemplateUnavailable
}

// See Fix.
func (self *templateChecker) RegressionFailures(ctx context.Context, base, candidate map[string]string) (map[string]bool, error) {
	return nil, sidecar.ErrProgramTemplateUnavailable
}

// See Fix.
func (self *templateChecker) FinishEvidence(ctx context.Context, base, candidate map[string]string) (sidecar.ProgramTemplateFinishEvidence, error) {
	return sidecar.ProgramTemplateFinishEvidence{}, sidecar.ErrProgramTemplateUnavailable
}

// See sidecar.ProgramTemplateChecker.
func (self *templateChecker) Retain(ctx context.Context, checkout sidecar.ProgramTemplateCheckout, review *sidecar.ProgramTemplateRunReview) error {
	self.host.stateLock.Lock()
	defer self.host.stateLock.Unlock()
	self.host.retained = append(self.host.retained, checkout.Scope)
	self.host.wakeWithLock()
	return ctx.Err()
}

// Tells whoever waits that the host took something.
func (self *templateHost) wakeWithLock() {
	close(self.changed)
	self.changed = make(chan struct{})
}

// The deliveries of one repository, in order.
func (self *templateHost) delivered(repository string) []*templateDelivery {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.DeleteFunc(slices.Clone(self.deliveries), func(delivery *templateDelivery) bool { return delivery.repository != repository })
}

// Every delivery so far, by its repository and its title.
func (self *templateHost) titles() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	titles := []string{}
	for _, delivery := range self.deliveries {
		titles = append(titles, delivery.repository+": "+delivery.Title)
	}
	return titles
}

// Sets the enclave that runs the checks, or none for the zero id.
func (self *templateHost) runsIn(runner sidecar.Id, name string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.runner, self.runnerName = runner, name
}

// The person merges a delivery's pull request.
func (self *templateHost) merge(delivery *templateDelivery) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := self.repositories[delivery.repository]
	held.files = maps.Clone(held.files)
	maps.Copy(held.files, delivery.Files)
	digest := sha256.Sum256([]byte(held.base + delivery.Branch))
	held.base = hex.EncodeToString(digest[:8])
}

// Sets what tool finds in a repository from now on.
func (self *templateHost) finds(repository, tool, report string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	held := self.repositories[repository]
	held.findings = maps.Clone(held.findings)
	if held.findings == nil {
		held.findings = map[string]string{}
	}
	held.findings[tool] = report
}

// The scheduled runs of a repository whose results it keeps, and the versions of tool they ran.
func (self *templateHost) ran(repository, tool string) (runs []sidecar.ProgramTemplateRunScope, versions []string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for _, scope := range self.retained {
		if scope.Repository != repository {
			continue
		}
		runs = append(runs, scope)
		for _, check := range self.checks {
			if check.run == scope.RunId && check.tool == tool {
				versions = append(versions, check.version)
			}
		}
	}
	return runs, versions
}

// The devices that opened a checkout for a scheduled run, one for each run.
func (self *templateHost) runDevices() []sidecar.Id {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	devices := []sidecar.Id{}
	for _, opening := range self.openings {
		if opening.run != (sidecar.Id{}) {
			devices = append(devices, opening.device)
		}
	}
	return devices
}

// The version of tool at each of its checks by a scheduled run of a repository, whether or not the run ended well.
func (self *templateHost) scheduled(repository, tool string) []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	versions := []string{}
	for _, check := range self.checks {
		if check.repository == repository && check.tool == tool && check.run != (sidecar.Id{}) {
			versions = append(versions, check.version)
		}
	}
	return versions
}

// Names a source of enclaves in a device's settings, as ur daemon and the apps do from their start: whether a template or an import can be
// installed at all goes by that setting (enclave.provider). A case installs its own on the running device, and until then nobody opens a room.
func nameEnclaveProvider(settings *sidecar.SidecarSettings) {
	settings.Enclave.Client.Provision = func(*sidecar.Sidecar) (sidecar.EnclaveProvisionSource, *sidecar.EnclaveLifecycle, error) {
		return nil, nil, sidecar.ErrEnclaveNoProvider
	}
}

// Installs the host on a device, under a signed policy of its own. The device launches no enclave here.
func installTemplateHost(t testing.TB, ctx context.Context, core *sidecar.Sidecar, host *templateHost) {
	t.Helper()
	release, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: sidecar.RealClock{}, Seed: t.Name() + core.Identity().SidecarId.String()})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := release.Sign(release.NewPolicy(1), computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := release.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: signed.Version, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	tickets := release.NewTicketHost()
	tickets.Publish(signed)
	tickets.Sit(batch)
	policy, err := release.NewDevice(&computetest.FakePolicyDeviceArgs{Release: signed, Sources: []sidecar.ComputePolicySource{tickets}})
	if err != nil {
		t.Fatal(err)
	}
	if err := policy.Fetcher.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if err := sidecar.InstallComputePolicyForTest(core, policy.Store, policy.Gate); err != nil {
		t.Fatal(err)
	}
	store, err := core.EnclaveSettingsStore()
	if err != nil {
		t.Fatal(err)
	}
	remove, err := core.InstallEnclaveProvisioner(&templateProvider{host: host, device: core.Identity().SidecarId}, &sidecar.EnclaveLifecycle{Sidecar: core, Store: store,
		Keeper: &sidecar.EnclaveKeeper{Store: store, Clock: sidecar.RealClock{}, Observe: func(context.Context, sidecar.EnclaveLifecycleTarget) (*sidecar.EnclaveKeeperObservation, error) {
			return nil, sidecar.ErrEnclaveSettingsUnavailable
		}}})
	if err != nil {
		t.Fatalf("install the template host: %v", err)
	}
	t.Cleanup(remove)
}

// The one change of path, or nil.
func templateChange(changes []sidecar.ProgramTemplateChange, path string) *sidecar.ProgramTemplateChange {
	index := slices.IndexFunc(changes, func(change sidecar.ProgramTemplateChange) bool { return strings.EqualFold(change.Path, path) })
	if index < 0 {
		return nil
	}
	return &changes[index]
}
