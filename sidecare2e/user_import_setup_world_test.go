//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// What IMP-1 to IMP-5 add to the world of user_import_room_world_test.go: the package registries a setup installs from,
// a featured skill's signed steps, and an import's stop, wake and next incarnation. The rooms stay that world's stand-in
// for the import provider, so what a room does here is no evidence of one; what the owner's device, the phone, the
// broker and the git host's readers do is the product's.
package sidecare2e

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Opens npm's and PyPI's registries beyond the exits, with nothing published yet but what the product's rooms download
// (publishHarnesses), whose world has opened them.
func (self *userImportRoomWorld) openRegistry(t testing.TB) *computetest.FakeRegistry {
	t.Helper()
	if self.registry != nil {
		return self.registry
	}
	// the seed fixes its authority, whose root the process has read (useUserPublicNetRoots)
	site, err := computetest.NewFakeFileSite(&computetest.FakeFileSiteArgs{Seed: userPublicNetSeed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(site.Close)
	registry, err := computetest.NewFakeRegistry(site)
	if err != nil {
		t.Fatal(err)
	}
	for index, address := range []string{computetest.FakeRegistryNpmUrl, computetest.FakeRegistryPypiUrl, computetest.FakeRegistryWheelUrl} {
		host := strings.TrimPrefix(address, "https://")
		self.public.serve(host, netip.AddrFrom4([4]byte{203, 0, 113, byte(150 + index)}), func(ctx context.Context) (net.Conn, error) {
			return site.DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
		})
	}
	self.registry = registry
	return registry
}

// Publishes Claude Code and Codex under their publishers' names, which this process then pins as a release pins the real
// ones: each room of the product's fetches its harness from the registry, checks its digest and lays it down. The program
// in each only says its version, since the driver of these rooms runs the recorded harness in its place.
func (self *userImportRoomWorld) publishHarnesses(t testing.TB) {
	t.Helper()
	registry := self.openRegistry(t)
	pinned := []sidecar.ProgramImportPackageForTest{}
	for _, each := range []struct{ harness, name, version, published, folder, program string }{
		{userFlClaude, "@anthropic-ai/claude-code-linux-x64", "2.1.358", "2.1.358", "package", "claude"},
		{userFlCodex, "@openai/codex", "0.180.0", "0.180.0-linux-x64", "package/vendor/x86_64-unknown-linux-musl", "bin/codex"},
	} {
		file := strings.TrimPrefix(path.Join(each.folder, each.program), "package/")
		artifact, err := registry.Publish(&computetest.FakeRegistryPackage{Channel: computetest.FakeRegistryNpm, Name: each.name, Version: each.published,
			Files: computetest.FakePackFiles{file: {Data: fmt.Appendf(nil, "#!/bin/sh\necho '%s'\n", each.version), Executable: true}}})
		if err != nil {
			t.Fatalf("publish %s: %v", each.name, err)
		}
		integrity, hashed := strings.CutPrefix(artifact.Integrity, "sha512-")
		if !hashed {
			t.Fatalf("the registry gives %s the integrity %q", each.name, artifact.Integrity)
		}
		pinned = append(pinned, sidecar.ProgramImportPackageForTest{Harness: each.harness, Version: each.version, Address: artifact.Address,
			Integrity: integrity, ByteCount: int64(len(artifact.Body)), Folder: each.folder, Program: each.program})
	}
	restore, err := sidecar.SetProgramImportPackagesForTest(pinned...)
	if err != nil {
		t.Fatalf("pin the harnesses' packages: %v", err)
	}
	t.Cleanup(restore)
}

// Publishes what the featured stackpack's signed steps install, and answers the steps.
func (self *userImportRoomWorld) publishSteps(t testing.TB, registry *computetest.FakeRegistry) []sidecar.ProgramFeaturedTool {
	t.Helper()
	steps := []sidecar.ProgramFeaturedTool{}
	for _, published := range computetest.FakeFeaturedPackages(self.markers) {
		artifact, err := registry.Publish(published)
		if err != nil {
			t.Fatal(err)
		}
		steps = append(steps, artifact.Tool())
	}
	return steps
}

var userImportPackageAddress = regexp.MustCompile(`https://[^"#\\\s]+`)

// Installs the reviewed packages in order through the approved network, each at its version and with no install script,
// and answers the digest of each as the registry sent it. The owner compares them with the signed ones.
func (self *userImportRoomGuest) installPackages(ctx context.Context, request *sidecar.ProgramImportSetup, tools []sidecar.ProgramFeaturedTool) ([]sidecar.ProgramSha256, error) {
	environment, stop, err := self.openProxy(ctx, request.Network)
	if err != nil {
		return nil, err
	}
	defer stop()
	maps.Copy(environment, request.Environment)
	fetch := func(address string) ([]byte, error) {
		file := self.room.path("work/download")
		defer os.Remove(file)
		if _, err := self.room.exec(ctx, environment, "curl", "-fsS", "-m", "60", "-o", "download", address); err != nil {
			return nil, err
		}
		return os.ReadFile(file)
	}
	installed := []sidecar.ProgramSha256{}
	for _, tool := range tools {
		index := computetest.FakeRegistryNpmUrl + "/" + tool.Name
		if tool.Channel == string(computetest.FakeRegistryWheel) {
			index = computetest.FakeRegistryPypiUrl + "/simple/" + tool.Name + "/"
		}
		page, err := fetch(index)
		if err != nil {
			return nil, fmt.Errorf("read the registry's %s: %w", tool.Name, err)
		}
		addresses := userImportPackageAddress.FindAllString(string(page), -1)
		found := slices.IndexFunc(addresses, func(address string) bool {
			return strings.HasPrefix(address, "https://"+tool.Host+"/") && strings.Contains(path.Base(address), "-"+tool.Version)
		})
		if found < 0 {
			return nil, fmt.Errorf("the registry has no %s %s at %s", tool.Name, tool.Version, tool.Host)
		}
		data, err := fetch(addresses[found])
		if err != nil {
			return nil, fmt.Errorf("fetch %s %s: %w", tool.Name, tool.Version, err)
		}
		if err := writeUserImportRoomFile(self.room.path("tools/"+tool.Name+"/"+path.Base(addresses[found])), data, 0o600); err != nil {
			return nil, err
		}
		installed = append(installed, sidecar.ProgramSha256(sha256.Sum256(data)))
	}
	return installed, nil
}

// The packages a featured setup placed in the room, by file name.
func (self *userImportRoom) packages(t testing.TB) []string {
	t.Helper()
	names := []string{}
	if err := filepath.WalkDir(self.path("tools"), func(name string, entry os.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			names = append(names, filepath.Base(name))
		}
		return err
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	slices.Sort(names)
	return names
}

// What the setup of the last get used of its network, from the answer its terminal printed with --json: the import's page
// doesn't keep it.
func (self *userImportRoomWorld) gotUsage(t testing.TB) (reached map[string]uint64, refused map[string]bool) {
	t.Helper()
	at := strings.LastIndex(self.gotOutput, "\n{")
	if at < 0 {
		t.Fatalf("ur import --json printed no answer:\n%s", self.gotOutput)
	}
	answer, _, _ := strings.Cut(self.gotOutput[at+1:], "\n")
	reached, refused = map[string]uint64{}, map[string]bool{}
	for _, use := range decodeUserImport[sidecar.ProgramImportProgress](t, "Get's answer", answer, nil).Usage {
		if use.Denied {
			refused[use.Host] = true
		} else {
			reached[use.Host] += use.Bytes
		}
	}
	return reached, refused
}

// As userToolWorld's, for a person with enclaves.
func (self *userImportRoomWorld) requirePrivate(t testing.TB, values map[string]string) {
	t.Helper()
	self.expectEnrollmentKeys(t)
	requireCaseAuthKeys(t.Context(), t, self.T3().Net().Capture())
	self.userToolWorld.requirePrivate(t, values)
}

// Where the auth key an incarnation enrolls by may stand beside the answer api keeps of its mint, which every case's close
// holds to a spent one (case_close_auth_key_test.go): in api's answer that mints it and the enrollment that spends it.
func (self *userImportRoomWorld) expectEnrollmentKeys(t testing.TB) {
	t.Helper()
	capture := self.T3().Net().Capture()
	if err := errors.Join(
		capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api response body"),
		capture.ExpectCredential("enclave_auth_key", sidecartest.PrivacyClassHandler, "api request body"),
	); err != nil {
		t.Fatal(err)
	}
	kept, err := caseKeptAuthKeyCount(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if (kept == 0) != self.settings.EnrollsNone {
		t.Errorf("api keeps the answers of %d auth keys", kept)
	}
}

// Runs check once an import's own card is on the phone, before Dana answers it. Nil ends it.
func (self *userImportRoomWorld) whileCardWaits(check func() error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.whileAsked = check
}

// Has Dana answer her next cards with verdict, approve where empty.
func (self *userImportRoomWorld) answersCards(verdict string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.getVerdict = verdict
}

// The names of Dana's imports, as her terminal lists them.
func (self *userImportRoomWorld) importNames(ctx context.Context, t testing.TB) []string {
	t.Helper()
	rows := *decodeUserImport[[]*sidecar.ProgramImportProgress](t, "ur import list", self.desk.mustRun(ctx, "import", "list", "--json"), nil)
	names := []string{}
	for _, row := range rows {
		names = append(names, row.Reference.Name)
	}
	return names
}

// Takes one action the import's page offers now, as its button does.
func (self *userImportRoomWorld) press(t testing.TB, name string, action string) error {
	t.Helper()
	page := self.installed(t, name)
	if page.Live != nil {
		for _, offered := range page.Live.Actions {
			if offered.Action == action {
				_, err := self.desk.app.Programs().ControlPack(fmt.Sprintf(`{"input":%q,"action":%q,"review":%q}`, name, action, offered.Review))
				return err
			}
		}
	}
	return fmt.Errorf("the page of %s (%s) offers no %s: %+v", name, page.Phase, action, page.Live)
}

// The room of the import's newest incarnation.
func (self *userImportRoomWorld) newestRoom(t testing.TB, enclave string) *userImportRoom {
	t.Helper()
	var newest *userImportRoom
	incarnation := uint64(0)
	for _, room := range self.everyRoom() {
		room.stateLock.Lock()
		target := room.target
		room.stateLock.Unlock()
		if target.EnclaveId.String() == enclave && incarnation < target.Incarnation {
			newest, incarnation = room, target.Incarnation
		}
	}
	if newest == nil {
		t.Fatalf("no room is enclave %s's", enclave)
	}
	return newest
}

// Has Dana's message reach a stopped import, as its provider passes an authenticated send of hers on.
func (self *userImportRoom) wakeByPerson(ctx context.Context) error {
	self.stateLock.Lock()
	payments := self.payments
	self.stateLock.Unlock()
	if payments == nil {
		return errors.New("the import was never bound")
	}
	return payments.WakeByPerson(ctx)
}

// A run of Dana's own Harness on her desk, by its registered agent, and the enclave tools one live call of it holds.
func (self *userImportRoomWorld) callTools(ctx context.Context, t testing.TB, agentId sidecar.Id) *sidecar.EnclaveTools {
	t.Helper()
	core := self.desk.device.Sidecar()
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	runId := newUserSafeRun(ctx, t, runs)
	tools, err := core.EnclaveTools(ctx, runId, agentId, func(ctx context.Context) bool { return ctx.Err() == nil },
		func(ctx context.Context, reason sidecar.RunTaintReason) error { return runs.Taint(ctx, runId, reason) })
	if err != nil {
		t.Fatalf("the run's enclave tools: %v", err)
	}
	return tools
}

// Has one message of a run reach a stopped import, as its provider passes an authenticated send on. The run makes the
// same send again once its approval is decided.
func (self *userImportRoom) sendByRun(t testing.TB, tools *sidecar.EnclaveTools) func(ctx context.Context) error {
	t.Helper()
	self.stateLock.Lock()
	payments := self.payments
	self.stateLock.Unlock()
	if payments == nil {
		t.Fatal("the import was never bound")
	}
	return payments.WakeByRun(tools)
}

// Makes the links Claude Code reads an import's skills by, which a snapshot of files alone leaves out.
func (self *userImportRoom) linkSkills() error {
	install := self.installed()
	if install.Command[2] != "claude" {
		return nil
	}
	if err := os.MkdirAll(self.path("home/.claude/skills"), 0o700); err != nil {
		return err
	}
	for _, item := range install.Items {
		link := self.path("home/.claude/skills/" + item.Name)
		if item.Kind != "skill" {
			continue
		}
		if _, err := os.Lstat(link); errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink(self.path("home/.agents/skills/"+item.Name), link); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}
