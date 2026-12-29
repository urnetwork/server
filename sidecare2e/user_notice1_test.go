//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-1: what a release offers follows the owner's decisions and never readiness alone. Dana's laptop runs one release and
// then the next, on one broker, with one local catalog. For each piece of work the owner deferred from version 1, the case first
// makes true what it was waiting for, then asks the release for the work as a person or a device would. The first release offers
// none of it. In the second the broker has its TEE half, which a later decision brought in: a TEE model answers once its seller's
// gate and the device's own checks pass, and everything else stays deferred. Both keep the support conversation.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	// The browser, as a manifest's engine or classifier entry would name it.
	noticeBrowserPlatform = "js/wasm"
	// The test plan in the bundle of published files, which holds version 0's list.
	noticePlanPath = "sidecar/INTEGRATION.md"
	// The one deferred track a later decision brought in before the merge.
	noticeTeeTrack = "infer-m15-02"
	// The seller's machines a willing enclave provider would rent.
	noticePlainShape = "cpu-2"
	noticeGpuShape   = "gpu-1"
	// what ur prints, as the shared close names it
	noticeTerminal = "terminal"
)

// A row of the plan's index of cases: its id and its milestone.
var noticePlanRow = regexp.MustCompile(`(?m)^\| \[([A-Z0-9]+-\d+)\]\(#[^)]*\) \| .* \| P\d \| (.*?) \| .*? \|$`)

// What a row's milestone says of a case that holds another gate than version 0's: a later pass, the joined release and what
// it adds, the skills' opening check, or the build that shows a feature (INTEGRATION.md 10.7's gates).
var noticePlanOtherGate = regexp.MustCompile(`second pass|third pass|this release|version 1|before launch|^with `)

// The plan's own count of version 0's cases.
var noticePlanCount = regexp.MustCompile(`Version 0 ships when its (\d+) tests`)

// Where a case's section begins, and where it ends.
var noticePlanCase = regexp.MustCompile(`(?m)^##### ([A-Z0-9]+-\d+)\. `)
var noticePlanEnd = regexp.MustCompile(`(?m)^#+ |^<a id`)

// One piece of the work the owner deferred from version 1.
type noticeDeferral struct {
	// The tracks that hold it.
	tracks []string
	what   string
	// Makes true what the work was waiting for. Runs once.
	ready func(context.Context)
	// Asks the release for the work: empty when the release does not offer it, else what it gave.
	offered func(context.Context) string
	// The words by which a case of the plan names the work, nil where no case can, and version 0's cases that do.
	words       *regexp.Regexp
	versionZero []string
}

// The releases of the case and the person who runs them.
type noticeReleases struct {
	*userTeeWorld
	dana *userTeePerson
	// Hers from the release that lists the TEE model: agent asks for it, asking for machines with GPUs.
	agent  *userTeeAgent
	asking *userTeeAgent
	// How often the seller's machines were listed anew, whose chips nobody may have read before.
	listings int
	// The folder in front of her PATH, where other companies' programs stand.
	programs string
	// Whether the broker still runs without its TEE half.
	held    *atomic.Bool
	closing *caseClose
}

// A release's manifest: the local model's entries and the support conversation's switch.
func noticeManifest(local *computetest.ScriptedModel, support bool) *sidecar.InferManifest {
	manifest := local.Manifest()
	manifest.Support = support
	return manifest
}

// Installs a release's manifest on this machine and requires that it is what the release's own reading and defaults say.
func (self *noticeReleases) install(manifest *sidecar.InferManifest) {
	t := self.t
	t.Helper()
	sidecar.UseInferReleaseManifestForTest(t, manifest)
	read, err := sidecar.InferReleaseManifest(sidecar.DefaultInferSettings())
	if err != nil {
		t.Fatal(err)
	}
	settings := sidecar.DefaultSidecarSettings()
	listed := slices.ContainsFunc(sidecar.SkillSet(settings), func(skill *sidecar.SidecarSkill) bool { return skill.Name == sidecar.SupportSkillName })
	if read.Support != manifest.Support || settings.Support.ServiceEnabled != manifest.Support || listed != manifest.Support {
		t.Fatalf("a release with the support switch at %t reads %t, serves %t and lists the skill %t", manifest.Support, read.Support, settings.Support.ServiceEnabled, listed)
	}
}

// Runs ur with the other companies' programs on the PATH. The answer is what it said and whether it succeeded.
func (self *noticeReleases) ur(ctx context.Context, args ...string) (string, bool) {
	command := self.dana.cli.command(ctx, self.dana.cli.executable, args...)
	command.Env = append(slices.Clone(command.Env), "PATH="+self.programs+string(os.PathListSeparator)+filepath.Dir(self.dana.cli.executable))
	output, err := runUserCliWithoutTty(command)
	self.closing.Screens().Showed(userTeeLaptop, noticeTerminal, string(output))
	return string(output), err == nil
}

// What her device's catalog lists, each name with why it is unavailable.
func (self *noticeReleases) catalog(ctx context.Context) map[string]string {
	self.t.Helper()
	listing := &sidecar.InferModelsListing{}
	if err := json.Unmarshal([]byte(self.dana.ur(ctx, "models", "--json")), listing); err != nil {
		self.t.Fatal(err)
	}
	models := map[string]string{}
	for _, entry := range listing.Entries {
		models[string(entry.Kind)+" "+entry.Name] = entry.Unavailable
	}
	return models
}

// Writes a file of hers under her home, which no refused command may change.
func (self *noticeReleases) writeHome(name string, text string, mode os.FileMode) string {
	self.t.Helper()
	file := filepath.Join(self.dana.cli.home, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		self.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), mode); err != nil {
		self.t.Fatal(err)
	}
	return file
}

// The files under directory, by path, with what they hold.
func noticeFiles(t testing.TB, directory string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if err := filepath.WalkDir(directory, func(file string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(file)
		files[file] = string(data)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// The reference enclave seller passes its gate and reads its hourly prices, a machine with a GPU among them.
func (self *noticeReleases) seedShapes(ctx context.Context) {
	t := self.t
	t.Helper()
	db, err := self.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	settings := computeservice.DefaultComputeProviderSettings()
	settings.Environment = server.RequireEnv()
	store := computeservice.NewComputeProviderStore(db, settings)
	seller := computeservice.ComputeProviderIdReference
	gate, known := computeservice.ComputeProviderGateOf(seller)
	if !known {
		t.Fatal("this build has no reference seller")
	}
	now := server.NowUtc()
	if _, err := store.RecordGate(ctx, seller, &computeservice.ComputeProviderGateResult{
		Gate: gate, Passed: true, By: "notice-fixture", Evidence: "a synthetic seller",
	}, now); err != nil {
		t.Fatal(err)
	}
	reads := []*computeservice.ComputeProviderPriceRead{}
	for index, shapeId := range []string{noticePlainShape, noticeGpuShape} {
		reads = append(reads, &computeservice.ComputeProviderPriceRead{
			Provider: seller, Item: computeservice.ComputeProviderPriceItemShape, ItemId: shapeId,
			ReadTime: now, GammaNanoUsd: 1_000_000_000, HourNanoGamma: int64(index+1) * 20_000_000,
		})
	}
	if err := store.WritePriceReads(ctx, reads); err != nil {
		t.Fatal(err)
	}
}

// The shapes the api prices for an enclave, on its list and at a renewal, once the reference seller has offered both.
func (self *noticeReleases) shapes(ctx context.Context) []string {
	t := self.t
	t.Helper()
	source, err := controller.ComputeTierPriceListSource(self.env)
	if err != nil {
		t.Fatal(err)
	}
	list, err := source.PriceList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shapes := []string{}
	for _, row := range list.Enclaves {
		shapes = append(shapes, row.ShapeId)
	}
	for _, shapeId := range []string{noticePlainShape, noticeGpuShape} {
		_, priced, err := source.EnclaveHourNanoUsd(ctx, shapeId)
		if err != nil {
			t.Fatal(err)
		}
		if priced != slices.Contains(shapes, shapeId) {
			t.Errorf("the list has %v, and a renewal prices %s: %t", shapes, shapeId, priced)
		}
	}
	return shapes
}

// An entry whole in every part but, for the browser, its platform.
func noticeEngineManifest(platform string) *sidecar.InferManifest {
	return &sidecar.InferManifest{Version: 1, Support: true, Models: []*sidecar.InferManifestModel{}, Engines: []*sidecar.InferManifestEngine{{
		Platform: platform, Version: "v0.19.1", GpuPlugins: []*sidecar.InferManifestFile{},
		Libraries: []*sidecar.InferManifestFile{{Name: "engine.bin", Url: "https://engines.example/engine.bin", ByteCount: 1024 * 1024, Sha256: strings.Repeat("a1", 32)}},
	}}}
}

// See noticeEngineManifest.
func noticeClassifierManifest(platform string) *sidecar.SafetyManifest {
	return &sidecar.SafetyManifest{Version: 1, Release: "2026.12.2-notice", Models: []*sidecar.SafetyManifestModel{}, Runtimes: []*sidecar.SafetyManifestRuntime{{
		Platform: platform, Version: "1.22.0", ApiVersion: 22,
		Library: &sidecar.SafetyManifestFile{Name: "runtime.bin", Url: "https://engines.example/runtime.bin", ByteCount: 1024 * 1024,
			Sha256: strings.Repeat("b2", 32), IndexSha256: strings.Repeat("c3", 32)},
	}}}
}

// The refusal of a release manifest that names the browser, by parse, which takes the same entry for a desktop.
func (self *noticeReleases) browserRefused(what string, refusal error, manifest func(platform string) any, parse func([]byte) error) string {
	t := self.t
	t.Helper()
	faults := map[string]error{}
	for _, platform := range []string{"windows/amd64", noticeBrowserPlatform} {
		data, err := json.Marshal(manifest(platform))
		if err != nil {
			t.Fatal(err)
		}
		faults[platform] = parse(data)
	}
	if err := faults["windows/amd64"]; err != nil {
		t.Fatalf("a release with a desktop's %s does not read: %v", what, err)
	}
	if err := faults[noticeBrowserPlatform]; !errors.Is(err, refusal) {
		return fmt.Sprintf("a manifest with the browser's %s: %v", what, err)
	}
	return ""
}

// A name for the TEE seller's next machines, whose chips and GPUs nobody has read before.
func (self *noticeReleases) listing(name string) string {
	self.listings += 1
	return fmt.Sprintf("%s-%d", name, self.listings)
}

// The deferred work, in the order of DESIGN-COMPUTE.md section 19's table. The two tracks of attached sessions are
// TestE2eUserNotice1AttachedSessions'; ctest-m15-01 is test code alone, which no release holds.
func (self *noticeReleases) deferrals() []*noticeDeferral {
	t, dana := self.t, self.dana
	setup := noticeSetupHost + ":" + strconv.Itoa(noticeSetupPort)
	return []*noticeDeferral{
		{
			tracks: []string{"infer-m13-01"}, what: "a local engine in the browser",
			// the spike passed: the engine is built, pinned and hosted
			ready: func(context.Context) {},
			offered: func(context.Context) string {
				return self.browserRefused("engine", sidecar.ErrInferManifestInvalid, func(platform string) any { return noticeEngineManifest(platform) }, func(data []byte) error {
					_, err := sidecar.ParseInferManifest(data, sidecar.DefaultInferSettings())
					return err
				})
			},
			words: regexp.MustCompile(`model that runs in their browser`), versionZero: []string{"SITE-2"},
		},
		{
			tracks: []string{"safe-m13-16"}, what: "the classifier in the browser",
			ready: func(context.Context) {},
			offered: func(context.Context) string {
				return self.browserRefused("classifier", sidecar.ErrSafetyManifestInvalid, func(platform string) any { return noticeClassifierManifest(platform) }, func(data []byte) error {
					_, err := sidecar.ParseSafetyManifest(data, sidecar.DefaultSafetySettings())
					return err
				})
			},
		},
		{
			tracks: []string{"harn-m11-22"}, what: "Gemini CLI and Copilot CLI",
			// both are on her machine, set up and used
			ready: func(context.Context) {
				for _, program := range []string{"gemini", "copilot"} {
					self.writeHome(filepath.Join(filepath.Base(self.programs), program), "#!/bin/sh\necho 1.0.0\n", 0o700)
				}
				self.writeHome(".gemini/settings.json", "{}\n", 0o600)
				self.writeHome(".copilot/mcp-config.json", "{}\n", 0o600)
			},
			offered: func(ctx context.Context) string {
				before := noticeFiles(t, dana.cli.home)
				gave := []string{}
				for program, name := range map[string]string{"gemini": "Gemini CLI", "copilot": "Copilot CLI"} {
					if said, done := self.ur(ctx, "install", program); done || !strings.Contains(said, "not in this release") || !strings.Contains(said, name) {
						gave = append(gave, fmt.Sprintf("ur install %s, done %t: %s", program, done, said))
					}
				}
				// what ur finds on the machine by itself
				if said, _ := self.ur(ctx, "install", "--all", "--dry-run"); strings.Contains(strings.ToLower(said), "gemini") || strings.Contains(strings.ToLower(said), "copilot") {
					gave = append(gave, "ur install --all: "+said)
				}
				if after := noticeFiles(t, dana.cli.home); !maps.Equal(after, before) {
					gave = append(gave, fmt.Sprintf("files changed from %v to %v", slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after))))
				}
				return strings.Join(gave, "; ")
			},
			words: regexp.MustCompile(`Gemini CLI|Copilot CLI|gemini and copilot`), versionZero: []string{"FL-7", "REC-6"},
		},
		{
			tracks: []string{"ssh-m14-06"}, what: "ur ssh's agent, known hosts and OpenSSH config",
			// she uses OpenSSH, with a config of her own
			ready: func(context.Context) {
				self.writeHome(".ssh/config", "Host studio.example\n  User dana\n", 0o600)
				self.writeHome(".ssh/known_hosts", "", 0o600)
			},
			offered: func(ctx context.Context) string {
				before := noticeFiles(t, filepath.Join(dana.cli.home, ".ssh"))
				gave := []string{}
				for _, word := range []string{"agent", "known-hosts", "config"} {
					if said, done := self.ur(ctx, "ssh", word); done || !strings.Contains(said, sidecar.ErrSshCommandRefused.Error()) {
						gave = append(gave, fmt.Sprintf("ur ssh %s, done %t: %s", word, done, said))
					}
				}
				if after := noticeFiles(t, filepath.Join(dana.cli.home, ".ssh")); !maps.Equal(after, before) {
					gave = append(gave, fmt.Sprintf("her OpenSSH files changed from %v to %v", before, after))
				}
				return strings.Join(gave, "; ")
			},
			words: regexp.MustCompile("`ur ssh (agent|known-hosts|config)"),
		},
		{
			tracks: []string{"prov-m12-04"}, what: "the provider canary",
			// the seller passed its gate and serves, as the world lists it
			ready: func(context.Context) {},
			offered: func(ctx context.Context) string {
				service := self.seller.service
				calls, requests := self.sentCounts()
				reads := len(service.EvidenceReads())
				job := work.RegisteredJob(work.ComputeJobCanary)
				if job == nil {
					t.Fatal("the taskworker binds no compute_canary, so one queued before it was held never ends")
				}
				if next, err := job.Run(ctx, nil); err != nil || next != nil {
					t.Fatalf("a queued compute_canary left %q, %v", next, err)
				}
				for _, planned := range work.ComputeJobDesign(nil) {
					if planned.Name == work.ComputeJobCanary && planned.Cadence != work.ComputeJobCadenceQueued {
						return fmt.Sprintf("compute_canary is scheduled: %+v", planned)
					}
				}
				if nextCalls, nextRequests := self.sentCounts(); nextCalls != calls || nextRequests != requests || len(service.EvidenceReads()) != reads {
					return fmt.Sprintf("the canary made %d calls and %d requests", nextCalls-calls, nextRequests-requests)
				}
				return ""
			},
			words: regexp.MustCompile(`compute_canary`),
		},
		{
			tracks: []string{"enc-m14-18"}, what: "the broker's way to a new enclave's setup address",
			ready: func(context.Context) {},
			offered: func(ctx context.Context) string {
				tunnel, err := dana.running.AttestTunnel()
				if err != nil {
					t.Fatal(err)
				}
				conn, err := tunnel.DialRaw(ctx, setup)
				if err == nil {
					conn.Close()
					return "a tunnel to " + setup
				}
				var refusal *sidecar.ComputeServiceError
				if !errors.As(err, &refusal) || refusal.Code != string(computeservice.ComputeRefusalTunnelRefused) {
					t.Errorf("the broker answered her setup tunnel %v, wanted %s", err, computeservice.ComputeRefusalTunnelRefused)
				}
				return ""
			},
			words: regexp.MustCompile(`setup address`),
		},
		{
			tracks: []string{"enc-m15-01"}, what: "an enclave with a GPU",
			// a seller past its gate offers one, beside a plain machine
			ready: self.seedShapes,
			offered: func(ctx context.Context) string {
				shapes := self.shapes(ctx)
				if !slices.Contains(shapes, noticePlainShape) {
					t.Errorf("the list has %v without the seller's plain machine", shapes)
				}
				if slices.Contains(shapes, noticeGpuShape) {
					return fmt.Sprintf("the price list has %v", shapes)
				}
				return ""
			},
			words: regexp.MustCompile(`(?i)gpu enclave|gpu-\d`),
		},
		{
			tracks: []string{"attest-m15-02"}, what: "a device's own check of a machine's GPUs",
			// machines with sound GPUs, of which NVIDIA says nothing against
			ready: func(context.Context) {},
			offered: func(ctx context.Context) string {
				willing := &userTeeGpuState{name: self.listing("willing"), gpus: 1, asked: true, claims: []string{}, check: sidecar.AttestCheckGpu}
				if self.held.Load() {
					return self.teeReached(ctx, willing)
				}
				dana.requireGpuRefused(ctx, self.asking, willing)
				return ""
			},
			words: regexp.MustCompile(`(?i)local GPU verifier`),
		},
		{
			tracks: []string{noticeTeeTrack}, what: "inference on a TEE",
			// machines that pass every check, of a seller past its gate
			ready: func(context.Context) {},
			offered: func(ctx context.Context) string {
				plain := &userTeeGpuState{name: self.listing("plain")}
				if self.held.Load() {
					return self.teeReached(ctx, plain)
				}
				self.listGpuMachines(plain)
				self.agent.requireServed(ctx, "Juniper canary: file the harbor's lease.", "Maple canary: filed.", userTeeRegion)
				return userTeeModel
			},
			words: regexp.MustCompile(`TEE half`), versionZero: []string{
				"CACHE-17", "CACHE-20", "CACHE-7", "CACHE-8", "MODEL-4", "TEEP-1", "TEEP-10", "TEEP-11", "TEEP-2", "TEEP-3", "TEEP-4", "TEEP-5",
				"TEEP-6", "TEEP-7", "TEEP-8", "TEEP-9",
			},
		},
	}
}

// What a person gets of a TEE from a release whose broker leaves that half out, with state's machines ready at the
// seller: empty when no model on one is listed, none can be named, and nobody asks a machine or NVIDIA anything.
func (self *noticeReleases) teeReached(ctx context.Context, state *userTeeGpuState) string {
	t, dana, service := self.t, self.dana, self.seller.service
	t.Helper()
	self.listGpuMachines(state)
	calls, requests := self.sentCounts()
	reads, asked := len(service.EvidenceReads()), len(self.seller.evidence.NrasCalls())
	gave := []string{}
	// her device reads the broker's list anew, so an old copy hides nothing
	dana.awaitCatalog(ctx)
	if entry := userTeepEntry(dana.urListing(ctx), userTeeModel); entry != nil {
		gave = append(gave, fmt.Sprintf("ur models lists %+v", entry))
	}
	spec, err := json.Marshal(map[string]string{"name": "harbor", "model": userTeeModel})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := dana.view.NewAgent(string(spec)); err == nil || !strings.Contains(err.Error(), sidecar.ErrInferModelUnknown.Error()) {
		gave = append(gave, fmt.Sprintf("the app started the agent %q on %s: %v", id, userTeeModel, err))
	}
	if said, done := self.ur(ctx, "infer", "--model="+userTeeModel, "File the harbor's lease."); done || !strings.Contains(said, string(sidecar.InferErrorModelRefused)) {
		gave = append(gave, fmt.Sprintf("ur infer, done %t: %s", done, said))
	}
	if nextCalls, nextRequests := self.sentCounts(); nextCalls != calls || nextRequests != requests {
		gave = append(gave, fmt.Sprintf("%d sealed requests and %d calls", nextRequests-requests, nextCalls-calls))
	}
	if nextReads, nextAsked := len(service.EvidenceReads()), len(self.seller.evidence.NrasCalls()); nextReads != reads || nextAsked != asked {
		gave = append(gave, fmt.Sprintf("%d reads of the machines' evidence and %d questions to NVIDIA", nextReads-reads, nextAsked-asked))
	}
	return strings.Join(gave, "; ")
}

// Asks the release for every deferred piece and answers those it offers. Her catalog stays what it was, whatever is ready.
func (self *noticeReleases) manifest(ctx context.Context, release string, deferrals []*noticeDeferral, prepare bool) []string {
	t := self.t
	t.Helper()
	before := self.catalog(ctx)
	offered := []string{}
	for _, deferral := range deferrals {
		if prepare {
			deferral.ready(ctx)
		}
		if gave := deferral.offered(ctx); gave != "" {
			offered = append(offered, deferral.tracks...)
			t.Logf("%s offers %s (%v): %s", release, deferral.what, deferral.tracks, gave)
		}
		if after := self.catalog(ctx); !maps.Equal(after, before) {
			t.Errorf("%s: with %s ready her catalog went from %v to %v", release, deferral.what, before, after)
		}
		self.reached(release + ": " + deferral.what)
	}
	return offered
}

// The support conversation takes Dana's message, which waits on her laptop while no signed policy names a host.
func (self *noticeReleases) requireSupport(ctx context.Context, release string) {
	t := self.t
	t.Helper()
	client, err := self.dana.running.Support()
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Send(ctx, &sidecar.SupportSendArgs{Surface: sidecar.SupportSurfacePerson, Text: "Birch canary: the lease did not open on " + release + ".", Kind: "bug"})
	if err != nil || result.Outcome != sidecar.SupportOutcomeQueued {
		t.Fatalf("%s: support took her message as %+v, %v", release, result, err)
	}
	waiting, err := client.Outbox(ctx)
	if err != nil || !slices.ContainsFunc(waiting, func(item *sidecar.SupportPageOutbox) bool { return item.ClientRef == result.ClientRef }) {
		t.Fatalf("%s: her message is not among the %d waiting: %v", release, len(waiting), err)
	}
}

// Version 0's cases, by id, each with what the plan says of it.
func readNoticeVersionZero(t testing.TB, plan string) map[string]string {
	t.Helper()
	sections := map[string]string{}
	starts := noticePlanCase.FindAllStringSubmatchIndex(plan, -1)
	for _, start := range starts {
		section := plan[start[1]:]
		if end := noticePlanEnd.FindStringIndex(section); end != nil {
			section = section[:end[0]]
		}
		// the plan's lines break anywhere
		sections[plan[start[2]:start[3]]] = strings.Join(strings.Fields(section), " ")
	}
	cases := map[string]string{}
	for _, row := range noticePlanRow.FindAllStringSubmatch(plan, -1) {
		if noticePlanOtherGate.MatchString(row[2]) {
			continue
		}
		if sections[row[1]] == "" {
			t.Errorf("the plan lists %s and never tells it", row[1])
		}
		cases[row[1]] = sections[row[1]]
	}
	count := noticePlanCount.FindStringSubmatch(plan)
	if count == nil || strconv.Itoa(len(cases)) != count[1] {
		t.Fatalf("the plan lists %d cases of version 0, and says %q", len(cases), count)
	}
	return cases
}

// Holds each release's offer against version 0's cases: which of them ask for work the release defers.
func holdNoticeVersionZero(t testing.TB, cases map[string]string, deferrals []*noticeDeferral, releases map[string][]string) {
	t.Helper()
	// the later cases never became version 0's gates
	for caseId := range cases {
		for _, family := range []string{"NOTICE-", "SCOPE-", "ATTACH-", "TEE-"} {
			if strings.HasPrefix(caseId, family) {
				t.Errorf("%s stands in version 0's list", caseId)
			}
		}
	}
	for _, deferral := range deferrals {
		naming := []string{}
		for caseId, text := range cases {
			if deferral.words != nil && deferral.words.MatchString(text) {
				naming = append(naming, caseId)
			}
		}
		slices.Sort(naming)
		if !slices.Equal(naming, deferral.versionZero) {
			t.Errorf("version 0's cases that name %s are %v, wanted %v", deferral.what, naming, deferral.versionZero)
		}
		for release, offered := range releases {
			if 0 < len(naming) && !slices.Contains(offered, deferral.tracks[0]) {
				t.Logf("%s defers %s, which version 0's %v name", release, deferral.what, naming)
			}
		}
	}
}

// See INTEGRATION.md, NOTICE-1.
func TestE2eUserNotice1(t *testing.T) {
	plan := readNoticeSurfaces(t)[noticePlanPath]
	if plan == "" {
		t.Fatalf("the bundle holds no %s", noticePlanPath)
	}
	nras, err := url.Parse(sidecar.DefaultAttestSettings().NrasUrl)
	if err != nil {
		t.Fatal(err)
	}
	evidence := computetest.DefaultFakeTeeEvidenceSettings()
	// the broker's tunnel opens NVIDIA's service at its one fixed name, which this world's own network answers
	evidence.NrasHost = nras.Hostname()
	held := &atomic.Bool{}
	held.Store(true)
	var closing *caseClose
	runUserTeeCaseOf(t, "NOTICE-1", &userTeeWorldArgs{
		Close: func(made *caseClose) {
			closing = made
			leaveUserTeeChecks(closing, userTeeRecorded)
		},
		Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true, GpuModel: "h100", Evidence: evidence, LocalModel: true,
		// a gate's result, a policy and a list are read at the next question, not within minutes of it
		Broker: func(settings *computeservice.ComputeEngineSettings) {
			settings.Providers.StatusMaxAge, settings.Broker.CatalogCacheMaxAge = 0, 0
		},
		Infer: func(settings *sidecar.InferSettings) { settings.RemoteCatalogMaxAge = time.Second },
		Harness: func(settings *sidecar.HarnessSettings) {
			settings.SessionClaimDuration, settings.SessionClaimMaxDuration = 48*time.Hour, 48*time.Hour
			settings.SessionClaimRenewAfter = 16 * time.Hour
		},
		Deps: func(_ *userTeeWorld, deps *computeservice.ComputeEngineDeps) {
			if held.Load() {
				deps.Tee = nil
			}
		},
	}, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		releases := &noticeReleases{userTeeWorld: world, held: held, closing: closing}
		// a release whose manifest leaves the switch off has no support conversation, so what the next two keep is theirs
		releases.install(noticeManifest(world.local, false))
		releases.install(noticeManifest(world.local, true))

		// the policy pins a machine of one GPU too, which NVIDIA is asked about
		world.listGpuMachines(&userTeeGpuState{name: "pinned", gpus: 1})
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			world.seller.evidence.ApplyGpuPolicy(policy)
			for _, profile := range policy.Provider(world.seller.service.Slug()).Profiles {
				if 0 < profile.GpuCount {
					profile.GpuTopology = "single"
					profile.GpuDriverMin = "570.86.15"
					profile.GpuVbiosReleases = []*sidecar.ComputePolicyGpuVbiosRelease{{Version: "97.00.88.00.0f", Release: "1.8.0"}}
				}
			}
		})
		dana := world.addPerson(ctx, "user-notice-1-dana")
		if err := dana.running.InstallAttestCollateralEgressForTest(userTeeVendorRoute{net: world.seller.net}, world.seller.net.RootCAs()); err != nil {
			t.Fatal(err)
		}
		if views, err := dana.app.Disclosures(); err != nil || !strings.Contains(views, sidecar.SupportDisclosureId) {
			t.Fatalf("the app shows no support disclosure: %v, %s", err, views)
		}
		if err := dana.app.AckDisclosure(sidecar.SupportDisclosureId); err != nil {
			t.Fatal(err)
		}
		releases.dana, releases.programs = dana, filepath.Join(dana.cli.home, "programs")
		deferrals := releases.deferrals()

		// Step 1: version 1 offers none of it, however ready it is.
		first := releases.manifest(ctx, "version 1", deferrals, true)
		if len(first) != 0 {
			t.Errorf("version 1 offers %v", first)
		}
		releases.requireSupport(ctx, "version 1")
		world.cutAt(ctx, 0, 2, dana)

		// Step 2: the next release, whose broker has its TEE half. The seller's gate still decides: her device seals her
		// prompt, and the broker takes nothing for a seller that is out.
		releases.install(noticeManifest(world.local, true))
		held.Store(false)
		releases.restartBroker(ctx)
		dana.awaitListed(ctx, userTeeModel, true)
		releases.agent = dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		releases.asking = dana.newAgent("asking", userTeeModel, sidecar.HarnessHedgeOff)
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		store := computeservice.NewComputeProviderStore(db, world.settings.Providers)
		check := func(passed bool) {
			if _, err := store.RecordGate(ctx, computeservice.ComputeProviderIdChutes, &computeservice.ComputeProviderGateResult{
				Gate: computeservice.ComputeProviderGateAny, Passed: passed, By: "rota-a", Evidence: "a synthetic check", PlacesCommitment: "commitment-notice-1",
			}, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		}
		check(false)
		world.listGpuMachines(&userTeeGpuState{name: releases.listing("out")})
		calls, _ := world.sentCounts()
		releases.agent.awaitRefusal(ctx, releases.agent.send("File one more."), sidecar.InferErrorCapacity, "")
		if after, _ := world.sentCounts(); after != calls {
			t.Errorf("a seller whose gate failed was sent %d calls", after-calls)
		}
		check(true)
		world.reached("the seller's gate")

		second := releases.manifest(ctx, "the next release", deferrals, false)
		if !slices.Equal(second, []string{noticeTeeTrack}) {
			t.Errorf("the next release offers %v, wanted TEE inference alone", second)
		}
		releases.requireSupport(ctx, "the next release")
		world.cutAt(ctx, 1, 2, dana)

		holdNoticeVersionZero(t, readNoticeVersionZero(t, plan), deferrals, map[string][]string{"version 1": first, "the next release": second})
		world.requireScriptSpent(0)
		if calls := dana.modelCalls(ctx); len(calls) != 1 {
			t.Errorf("the record holds %d model calls, wanted the one the next release served: %s", len(calls), dana.recordState())
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		closing.Screens().Says(userTeeLaptop, userTeeView, "Maple canary: filed.")
		closing.Screens().Says(userTeeLaptop, noticeTerminal, "Gemini CLI", "Copilot CLI", "not in this release", sidecar.ErrSshCommandRefused.Error())
		world.requirePrivate(map[string]string{
			"NOTICE-1 prompt": "Juniper canary", "NOTICE-1 answer": "Maple canary", "NOTICE-1 support message": "Birch canary",
		})
	})
}

// Runs the broker anew, as a deploy does.
func (self *noticeReleases) restartBroker(ctx context.Context) {
	self.t.Helper()
	if err := self.Restart(worldBlockComputeLedger); err != nil {
		self.t.Fatalf("deploy the broker: %v", err)
	}
	self.awaitBroker(ctx)
	for _, device := range self.dana.network.Clients {
		self.awaitCaller(ctx, device)
	}
}

// NOTICE-1's two tracks of attached sessions, harn-m11-21 (the SDK) and harn-m13-05 (the web page).
func TestE2eUserNotice1AttachedSessions(t *testing.T) {
	t.Skip("missing: a decision. CO-145 and QD-1697 defer the attached-session SDK (harn-m11-21) and web screens (harn-m13-05) from version 1, " +
		"and since 2026-12-18 every phone and desktop build has Sidecar.HarnessRuns() (sdk/sidecar_attached_runs.go) and ur run, which version 0's " +
		"BOT-6 also asks for. Only the page's build leaves them out. Either the deferral or the build and BOT-6 have to change.")
}
