//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-4 with a stock ur: on two laptops of a Team, and over a person's NAS.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const (
	userStore4PlanPath  = "archive/plan.bin"
	userStore4NotesPath = "archive/notes.bin"
	userStore4TermsPath = "keep/terms.bin"
	// the file that held a secret, which goes whole
	userStore4SecretPath = "keep/secret.bin"
	// past what a commit carries inline, so each version has objects a drop frees
	userStore4FileByteCount = 64 * 1024
)

// STORE-4 with a stock `ur` on both laptops, beside TestE2eUserStore4's apps: Ana drops a folder's old history at her
// terminal, and Cleo, another member of acme whose laptop holds the old versions, finds them dropped. The window's end
// and the collection after it are TestE2eUserStore4's, which moves the worker's clock: `ur` runs on this host's, so
// here one drop has no window and the other is cancelled inside its own.
func TestE2eUserStore4Laptops(t *testing.T) {
	run := newUserVariantRun(t, "STORE-4", userVariantHosted)
	closing := newCaseClose(t, "STORE-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = true
		settings.Configure = append(settings.Configure, closing.join, func(settings *WorldSettings) {
			settings.SidecarYamlLines = slices.DeleteFunc(settings.SidecarYamlLines, func(line string) bool {
				return strings.HasPrefix(line, "  format2: ")
			})
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, userStoreRetentionFormat,
				"  file_clusters:", "    seg-1:", "      hdd_capacity_ops: 1000")
		})
		home := newUserVariantBase(t, settings)
		ctx, cancel := home.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		journey := newUserStore4Laptops(ctx, t, home, closing)
		privacy := newUserVariantPrivacy(t)
		journey.write(ctx, t)
		journey.keepOnCleos(ctx, t, privacy)
		if run.Chaos {
			if err := home.World.Restart(WorldBlockEvs); err != nil {
				t.Fatalf("restart evs before the drops: %v", err)
			}
			run.AddFaults(1)
		}
		journey.previewEverywhere(ctx, t, privacy)
		journey.dropNow(ctx, t, privacy)
		journey.cancelInTime(ctx, t)
		journey.eraseTheSecret(ctx, t, privacy)
		journey.arrangeClose(ctx, t)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// acme: Ana's first device, her phone and her laptop, and Cleo's laptop, with one repo they share.
type userStore4Laptops struct {
	home    *userVariantWorld
	closing *caseClose
	team    *WorldTeam
	ana     *sidecart3.T3Device
	cleo    *WorldTeamMember
	// Cleo's device that her invitation admitted
	cleoFirst *sidecart3.T3Device
	phone     *userSdkPhone
	onAnas    *userVariantNative
	onCleos   *userVariantNative
	repo      *sidecar.EvsRepo
	repoId    *sdk.Id
	// every version by path, oldest first, all written by Ana's first device
	versions map[string][]userStoreRetentionVersion
	// answers the dry runs, as taskworker does; nil over a held store, whose holder runs its own
	worker *evsConcurrencyWorker
	// the committed drops' ids, as `ur` prints them
	dropped   string
	cancelled string
}

// Makes acme with its two people, enrolls their devices and shares the repo.
func newUserStore4Laptops(ctx context.Context, t testing.TB, home *userVariantWorld, closing *caseClose) *userStore4Laptops {
	t.Helper()
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "acme", 1, nil
	// a general repo is given by its own grants, not to every member
	settings.Grants = []string{`{"src":["autogroup:member"],"dst":["autogroup:self"],"via":["autogroup:self"],"allow":["dial","route"]}`}
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := home.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		t.Fatalf("set up acme: %v", err)
	}
	self := &userStore4Laptops{home: home, closing: closing, team: team, ana: team.Owner.Devices()[0], versions: map[string][]userStoreRetentionVersion{}}
	self.cleo, self.cleoFirst = addUserTeam5Member(ctx, t, home.World, team, self.ana, "cleo")

	self.onAnas, self.onCleos = home.NewNative(ctx, t, userVariantLaptop), home.NewNative(ctx, t, "cleo's laptop")
	for _, admission := range []struct {
		native   *userVariantNative
		member   *WorldTeamMember
		approver *sidecart3.T3Device
	}{{native: self.onAnas, member: team.Owner, approver: self.ana}, {native: self.onCleos, member: self.cleo, approver: self.cleoFirst}} {
		admission.native.Binding = enrollUserStartSelectionNetwork(ctx, t, admission.native.s5NativeUr, home.World, team.WorldNetwork, admission.member.Root)
		approveUserStartSelectionDevice(ctx, t, admission.approver, admission.native.Binding, admission.member.MemberId)
		admission.native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
	}

	if self.repo, err = team.CreateRepo(ctx, self.ana, protocol.RepoKind_REPO_KIND_GENERAL); err != nil {
		t.Fatalf("create acme's repo: %v", err)
	}
	repoId := self.repo.RepoId()
	if self.repoId, err = sdk.ParseId(repoId.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := team.Grant(ctx, self.ana, repoId, self.cleo.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("give Cleo the repo: %v", err)
	}
	grant, err := team.Grant(ctx, self.ana, repoId, team.Owner.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatalf("give Ana's other devices the repo: %v", err)
	}
	self.phone = openUserSdkPhoneWithRoot(ctx, t, home.Space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
	userVariantCleanup(t, func() { self.phone.close(t) })
	approveUserTeam5Phone(ctx, t, self.ana, self.phone, team.Owner, repoId, grant)
	for _, admin := range []sidecar.Id{self.onAnas.Binding.SidecarId, self.phone.app.Core().Identity().SidecarId} {
		if _, err := team.FileStatement(ctx, self.ana, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: repoId.Bytes(), SidecarId: admin.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}); err != nil {
			t.Fatalf("make Ana's device an admin of the repo: %v", err)
		}
	}
	userStoreCatchUp(ctx, t, self.phone)
	if _, err := worldKeysAwaitGeneration(ctx, self.ana, repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	if self.worker, err = newEvsConcurrencyWorker(home.World); err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, self.worker.close)
	return self
}

// Writes the versions the case drops, once the repo takes format 2.
func (self *userStore4Laptops) write(ctx context.Context, t testing.TB) {
	t.Helper()
	userRecoveryWait(ctx, t, "the repo's format 2 on Ana's device", func() (bool, error) {
		client, err := self.ana.EvsClient()
		return err == nil && client.Format2Admitted(), err
	})
	seed := byte(1)
	for _, file := range []struct {
		path  string
		count int
	}{{userStore4PlanPath, 3}, {userStore4NotesPath, 2}, {userStore4TermsPath, 2}, {userStore4SecretPath, 2}} {
		for range file.count {
			self.versions[file.path] = append(self.versions[file.path], userStoreRetentionWrite(ctx, t, self.repo, file.path, seed, userStore4FileByteCount))
			seed++
		}
	}
}

// What evs_read answers for one version.
type userStore4McpFile struct {
	Version  uint64 `json:"version"`
	SignerId string `json:"signer_id"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
	State    string `json:"state"`
}

// One version of Ana's through Cleo's `ur mcp`: its bytes, or what the refusal says.
func (self *userStore4Laptops) readOnCleos(ctx context.Context, t testing.TB, privacy *userVariantPrivacy, version userStoreRetentionVersion) ([]byte, string) {
	t.Helper()
	return readUserStore4Version(ctx, t, privacy, self.onCleos, self.repoId, version, self.ana.Sidecar().Identity().SidecarId)
}

// One version signer wrote, through a device's `ur mcp`: its bytes, or what the refusal says.
func readUserStore4Version(ctx context.Context, t testing.TB, privacy *userVariantPrivacy, native *userVariantNative, repoId *sdk.Id, version userStoreRetentionVersion, signer sidecar.Id) ([]byte, string) {
	t.Helper()
	var file userStore4McpFile
	refusal, err := callUserStart2Mcp(ctx, privacy.Capture, native, "evs_read",
		map[string]any{"repo": repoId.String(), "path": version.path, "version": version.written.PathVersion}, &file)
	if err != nil {
		t.Fatalf("evs_read of %s version %d: %v", version.path, version.written.PathVersion, err)
	}
	if refusal != nil {
		return nil, refusal.Message
	}
	if file.SignerId != signer.String() || file.Version != version.written.PathVersion {
		t.Errorf("evs_read names version %d by %s, want version %d", file.Version, file.SignerId, version.written.PathVersion)
	}
	if file.Encoding != "base64" {
		t.Fatalf("evs_read gives binary content as %q", file.Encoding)
	}
	content, err := base64.StdEncoding.DecodeString(file.Content)
	if err != nil {
		t.Fatal(err)
	}
	return content, ""
}

// Cleo's laptop opens every version, so it holds the old ones before anything is dropped.
func (self *userStore4Laptops) keepOnCleos(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	userRecoveryWait(ctx, t, "the repo on Cleo's laptop", func() (bool, error) {
		output, err := self.onCleos.run(ctx, "evs", "log", self.repoId.String(), userStore4TermsPath)
		return err == nil && strings.Count(output, ", kept") == len(self.versions[userStore4TermsPath]), fmt.Errorf("%w: %s", err, output)
	})
	for _, versions := range self.versions {
		for _, version := range versions {
			if content, refusal := self.readOnCleos(ctx, t, privacy, version); !bytes.Equal(content, version.body) {
				t.Fatalf("Cleo's laptop does not open %s version %d: %s", version.path, version.written.PathVersion, refusal)
			}
		}
	}
}

// Runs act while a worker answers the dry runs it files.
func (self *userStore4Laptops) withDryRuns(ctx context.Context, t testing.TB, act func()) {
	t.Helper()
	if self.worker == nil {
		act()
		return
	}
	done, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := self.worker.runDryRuns(ctx, self.repo.RepoId(), 50*time.Millisecond, done)
		finished <- err
	}()
	defer func() {
		close(done)
		if err := <-finished; err != nil {
			t.Errorf("run the dry runs: %v", err)
		}
	}()
	act()
}

// The bytes a drop of path's old versions frees, by the store's own objects: each version here has its own.
func (self *userStore4Laptops) freed(ctx context.Context, t testing.TB, paths ...string) uint64 {
	t.Helper()
	total, perVersion := uint64(0), uint64(0)
	segments, versionCount := userStoreRetentionSegments(ctx, t, self.worker.host, self.repo.RepoId()), 0
	for _, versions := range self.versions {
		versionCount += len(versions)
	}
	for _, size := range segments {
		perVersion = uint64(size)
		total += uint64(size)
	}
	if len(segments) != versionCount || total != perVersion*uint64(versionCount) {
		t.Fatalf("%d versions lie in %d objects of %d bytes", versionCount, len(segments), total)
	}
	listed := 0
	for _, path := range paths {
		// an approved drop signs the kept head again, over the content it has
		listed += len(self.versions[path])
	}
	return uint64(listed) * perVersion
}

// Ana's terminal, her app and an agent's MCP session preview the same drop, and none of them drops anything. Cleo, who
// is no admin of the repo, is refused one.
func (self *userStore4Laptops) previewEverywhere(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	target := self.repoId.String() + ":archive"
	self.withDryRuns(ctx, t, func() {
		preview, err := self.onAnas.run(ctx, "history", "drop", target, "--recursive", "--dry-run")
		if err != nil {
			t.Fatalf("ur history drop --dry-run: %v\n%s", err, preview)
		}
		for path, count := range map[string]int{userStore4PlanPath: len(self.versions[userStore4PlanPath]), userStore4NotesPath: len(self.versions[userStore4NotesPath])} {
			if line := fmt.Sprintf("%s: %d older version(s) dropped, its head stays", path, count); !strings.Contains(preview, line) {
				t.Errorf("the dry run does not list %q:\n%s", line, preview)
			}
		}
		// exactly the folder's bytes come back, now or once they are old enough to delete
		want, figures := self.freed(ctx, t, userStore4PlanPath, userStore4NotesPath), userStore4Frees.FindStringSubmatch(preview)
		if figures == nil {
			t.Fatalf("the dry run names no bytes:\n%s", preview)
		}
		frees, freesErr := strconv.ParseUint(figures[1], 10, 64)
		young, youngErr := strconv.ParseUint(figures[2], 10, 64)
		if err := errors.Join(freesErr, youngErr); err != nil || frees+young != want {
			t.Errorf("the dry run frees %d and %d bytes of the folder's %d (%v):\n%s", frees, young, want, err, preview)
		}
		if strings.Contains(preview, userStore4TermsPath) {
			t.Errorf("the dry run of the archive lists %s:\n%s", userStore4TermsPath, preview)
		}
		self.closing.Screens().Showed(self.onAnas.Name, "drop preview", preview)
		self.closing.Screens().Says(self.onAnas.Name, "drop preview", userStore4PlanPath, userStore4NotesPath, "its head stays")

		callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarDropPreview](ctx)
		self.phone.app.GetEvs().DropHistoryPreview(self.repoId, userStore4TermsPath, false, callback)
		inApp := userStoreAwait(ctx, t, "preview in the app", reply)
		if inApp == nil || !inApp.Ok || !inApp.ListMatch || inApp.ConfirmPath != userStore4TermsPath || inApp.VersionCount != int64(len(self.versions[userStore4TermsPath])) {
			t.Fatalf("the app's preview of %s: %+v", userStore4TermsPath, inApp)
		}
		var byAgent struct {
			Versions   uint64 `json:"versions"`
			FreesBytes uint64 `json:"frees_bytes"`
			Young      uint64 `json:"young"`
			ListMatch  bool   `json:"list_match"`
		}
		refusal, err := callUserStart2Mcp(ctx, privacy.Capture, self.onAnas, "evs_drop_preview", map[string]any{"repo": self.repoId.String(), "path": userStore4TermsPath}, &byAgent)
		if err != nil || refusal != nil || !byAgent.ListMatch || byAgent.Versions != uint64(inApp.VersionCount) ||
			byAgent.FreesBytes+byAgent.Young != uint64(inApp.FreedBytes+inApp.YoungBytes) {
			t.Errorf("an agent's preview answers %+v (%v, %+v), the app's %+v", byAgent, err, refusal, inApp)
		}
		if output, err := self.onCleos.run(ctx, "history", "drop", target, "--recursive", "--dry-run"); err == nil {
			t.Errorf("Cleo, who is no admin of the repo, previews a drop:\n%s", output)
		}
	})
	if drops, err := self.onAnas.run(ctx, "history", "drops", self.repoId.String()); err != nil || strings.TrimSpace(drops) != "no drops" {
		t.Errorf("a preview dropped something: %v\n%s", err, drops)
	}
}

// The two figures of `ur history drop`'s dry run: what frees now, and what is too young to.
var userStore4Frees = regexp.MustCompile(`(?s)frees (\d+) bytes;.* and (\d+) bytes too young to delete yet`)

var userStore4Dropped = regexp.MustCompile(`drop ([0-9a-f]{32}) at ref version \d+, pending until `)

// `ur history drop` at Ana's terminal, which reads the path she types, and the word now for a drop with no window.
func (self *userStore4Laptops) drop(ctx context.Context, t testing.TB, path string, options ...string) string {
	t.Helper()
	words, world := "", self.onAnas.world
	self.withDryRuns(ctx, t, func() {
		var terminal *userVariantTerminal
		if err := world.Nas.AskPastClockStep(ctx, t, func() { world.awaitStoreAgain(ctx, t, self.repoId, self.onAnas) }, func() error {
			terminal = self.onAnas.Terminal(ctx, t, append([]string{"history", "drop", self.repoId.String() + ":" + path}, options...)...)
			_, err := terminal.await("type " + path + " to drop its history: ")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		terminal.Answer(path)
		if slices.Contains(options, "--now") {
			terminal.Await("type now to drop it with no week's window: ")
			terminal.Answer("now")
		}
		words = terminal.Finish()
	})
	dropped := userStore4Dropped.FindStringSubmatch(words)
	if dropped == nil {
		t.Fatalf("ur history drop names no drop: %q", words)
	}
	return dropped[1]
}

// Ana drops the archive's history with no window. Cleo's laptop held every old version and opens none of them any more,
// its history marks them, and the archive's files are still there.
func (self *userStore4Laptops) dropNow(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	self.dropped = self.drop(ctx, t, "archive", "--recursive", "--now")
	for _, path := range []string{userStore4PlanPath, userStore4NotesPath} {
		old := self.versions[path]
		log := ""
		userRecoveryWait(ctx, t, "the dropped versions of "+path+" in Cleo's history", func() (bool, error) {
			output, err := self.onCleos.run(ctx, "evs", "log", self.repoId.String(), path)
			log = output
			return err == nil && strings.Count(output, ", dropped") == len(old), fmt.Errorf("%w: %s", err, output)
		})
		if strings.Count(log, ", kept") != 1 {
			t.Errorf("Cleo's history of %s does not keep its head alone:\n%s", path, log)
		}
		self.closing.Screens().Showed(self.onCleos.Name, "history of "+path, log)
		self.closing.Screens().Says(self.onCleos.Name, "history of "+path, "dropped", "kept")
		for _, version := range old {
			if content, refusal := self.readOnCleos(ctx, t, privacy, version); content != nil || !strings.HasPrefix(refusal, "EVS_DROPPED") {
				t.Errorf("Cleo's laptop opens %d bytes of %s's dropped version %d: %q", len(content), path, version.written.PathVersion, refusal)
			}
		}
		var head bytes.Buffer
		info, err := self.phone.app.Core().EvsClient().Repo(self.repo.RepoId()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &head)
		if newest := old[len(old)-1]; err != nil || info.Version <= newest.written.PathVersion || !bytes.Equal(head.Bytes(), newest.body) {
			t.Errorf("the head of %s after the drop: %+v, %v", path, info, err)
		}
	}
	for _, version := range self.versions[userStore4TermsPath] {
		if content, refusal := self.readOnCleos(ctx, t, privacy, version); !bytes.Equal(content, version.body) {
			t.Errorf("a file outside the drop lost version %d: %s", version.written.PathVersion, refusal)
		}
	}
}

// The second drop has its week. Cleo sees it pending and may not cancel it; Ana's phone, another admin of the repo, does,
// and every version stays.
func (self *userStore4Laptops) cancelInTime(ctx context.Context, t testing.TB) {
	t.Helper()
	versions := self.versions[userStore4TermsPath]
	self.cancelled = self.drop(ctx, t, userStore4TermsPath)
	userRecoveryWait(ctx, t, "the pending drop in Cleo's history", func() (bool, error) {
		output, err := self.onCleos.run(ctx, "evs", "log", self.repoId.String(), userStore4TermsPath)
		return err == nil && strings.Count(output, ", drop pending until ") == len(versions), fmt.Errorf("%w: %s", err, output)
	})
	refused := self.onCleos.Terminal(ctx, t, "history", "cancel", self.repoId.String(), self.cancelled)
	refused.Await("[y/N] ")
	refused.Answer("yes")
	if words, err := refused.End(); err == nil {
		t.Errorf("Cleo, who is no admin of the repo, cancelled Ana's drop: %q", words)
	} else {
		self.closing.Screens().Showed(self.onCleos.Name, "refused cancel", words)
	}
	idBytes, err := hex.DecodeString(self.cancelled)
	if err != nil {
		t.Fatal(err)
	}
	dropId, err := sdk.IdFromBytes(idBytes)
	if err != nil {
		t.Fatal(err)
	}
	userVariantResult(ctx, t, "cancel the drop on Ana's phone", func(callback sdk.SidecarResultCallback) {
		self.phone.app.GetEvs().CancelDrop(self.repoId, dropId, callback)
	})
	listed := ""
	userRecoveryWait(ctx, t, "the cancelled drop on Ana's laptop", func() (bool, error) {
		output, err := self.onAnas.run(ctx, "history", "drops", self.repoId.String())
		listed = output
		return err == nil && regexp.MustCompile(`drop `+self.cancelled+` at ref version \d+: cancelled`).MatchString(output), fmt.Errorf("%w: %s", err, output)
	})
	if !strings.Contains(listed, "drop "+self.dropped+" ") {
		t.Errorf("ur history drops does not list the archive's drop:\n%s", listed)
	}
	self.closing.Screens().Showed(self.onAnas.Name, "drops", listed)
	self.closing.Screens().Says(self.onAnas.Name, "drops", self.cancelled, "cancelled", self.dropped)
	userRecoveryWait(ctx, t, "the kept versions in Cleo's history", func() (bool, error) {
		output, err := self.onCleos.run(ctx, "evs", "log", self.repoId.String(), userStore4TermsPath)
		// the drop signed the kept head again, and its cancel leaves that version too
		return err == nil && strings.Count(output, ", kept") == len(versions)+1 && !strings.Contains(output, "drop"), fmt.Errorf("%w: %s", err, output)
	})
	reader := self.phone.app.Core().EvsClient().Repo(self.repo.RepoId())
	for _, version := range versions {
		userStoreRetentionRead(ctx, t, reader, version, self.ana.Sidecar().Identity().SidecarId)
	}
}

// Ana's phone erases the file that held a secret. Cleo's laptop holds a copy and is off meanwhile, so the app names it;
// once it is back it opens no version of the file, and what else it holds still opens.
func (self *userStore4Laptops) eraseTheSecret(ctx context.Context, t testing.TB, privacy *userVariantPrivacy) {
	t.Helper()
	self.withDryRuns(ctx, t, func() {
		eraseUserStore4File(ctx, t, self.closing, self.phone, self.repoId, userStore4SecretPath, len(self.versions[userStore4SecretPath]), self.onCleos, sidecar.StorageModeHosted)
	})
	for _, version := range self.versions[userStore4SecretPath] {
		userRecoveryWait(ctx, t, "the erased secret on Cleo's laptop", func() (bool, error) {
			content, refusal := self.readOnCleos(ctx, t, privacy, version)
			return content == nil && strings.HasPrefix(refusal, "EVS_DROPPED"), fmt.Errorf("it opens %d bytes: %s", len(content), refusal)
		})
	}
	newest := self.versions[userStore4TermsPath][len(self.versions[userStore4TermsPath])-1]
	if content, refusal := self.readOnCleos(ctx, t, privacy, newest); !bytes.Equal(content, newest.body) {
		t.Errorf("the erasure took another file: %s", refusal)
	}
}

// Erases one file outright in the phone's app while away, a device that read it, is off: the app's preview and its list
// of erasures both name away among the devices that may still hold a copy. Answers with away back on.
func eraseUserStore4File(ctx context.Context, t testing.TB, closing *caseClose, phone *userSdkPhone, repoId *sdk.Id, path string, versionCount int,
	away *userVariantNative, mode sidecar.StorageMode,
) {
	t.Helper()
	away.Stop()
	away.EndSpawned(ctx, t)
	evs, awayId := phone.app.GetEvs(), away.Binding.SidecarId.String()
	preview, erased := fileEraseInApp(ctx, t, evs, repoId, path)
	if preview.VersionCount != int64(versionCount) || !slices.Contains(fileEraseHolders(preview.Holders), awayId) {
		t.Errorf("the app's preview of erasing %s, held by %v: %+v", path, fileEraseHolders(preview.Holders), preview)
	}
	listed := fileEraseListed(ctx, t, evs, repoId)
	holders := fileEraseHolders(listed.Holders)
	if listed.Path != path || listed.ErasureId.String() != erased.Erasure.ErasureId.String() || listed.EraserSidecarId.String() != phone.app.GetSidecarId().String() ||
		!listed.HoldersKnown || !slices.Contains(holders, awayId) {
		t.Errorf("the app lists the erasure of %s, held by %v, not by %s: %+v", path, holders, away.Name, listed)
	}
	closing.Screens().Showed("phone", "erased file", strings.Join(append(holders, listed.Path, sidecar.SidecarErasureUnknownCopies), "\n"))
	closing.Screens().Says("phone", "erased file", path, awayId)
	away.Start(ctx, t)
	away.AwaitStorage(ctx, t, mode)
}

// Hands the close the repo's files, each with the versions that are left.
func (self *userStore4Laptops) arrangeClose(ctx context.Context, t testing.TB) {
	t.Helper()
	repo := self.phone.app.Core().EvsClient().Repo(self.repo.RepoId())
	first, screens := &caseFileWrite{deviceName: userStore1Owner, byteCount: userStore4FileByteCount}, self.closing.Screens()
	files := []*caseRepoFile{}
	for _, path := range []string{userStore4PlanPath, userStore4NotesPath, userStore4TermsPath} {
		file := &caseRepoFile{repo: repo, path: path}
		for range self.versions[path] {
			file.versions = append(file.versions, first)
		}
		// a drop signs the kept head again (D-EVS-63)
		file.versions = append(file.versions, &caseFileWrite{deviceName: self.onAnas.Name})
		files = append(files, file)
	}
	newest := self.versions[userStore4TermsPath][len(self.versions[userStore4TermsPath])-1]
	screens.Reads("phone", "terms", func(ctx context.Context) (string, error) {
		var content strings.Builder
		_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userStore4TermsPath, Fresh: true}, &content)
		return content.String(), err
	})
	screens.Says("phone", "terms", string(newest.body))
	capture := self.home.World.T3().Net().Capture()
	self.closing.Plant(capture, "dropped file's path", userStore4PlanPath)
	self.closing.Plant(capture, "kept file", string(newest.body[:64]))
	self.closing.expect(&caseNetwork{
		network: self.team.T3Network, client: self.ana.Follower().Client(), files: files,
		deviceNames: map[sidecar.Id]string{
			self.ana.Sidecar().Identity().SidecarId: userStore1Owner, self.cleoFirst.Sidecar().Identity().SidecarId: "cleo's first device",
			self.onAnas.Binding.SidecarId: self.onAnas.Name, self.onCleos.Binding.SidecarId: self.onCleos.Name,
			self.phone.app.Core().Identity().SidecarId: "phone",
		},
		statements: []string{
			// Cleo joins, which makes the directory, and her first device; then the two laptops
			"repo_create(directory) by " + userStore1Owner, "member_admit by " + userStore1Owner, "sidecar_admit by " + userStore1Owner,
			"sidecar_admit by " + userStore1Owner, "sidecar_admit by cleo's first device", "repo_create by " + userStore1Owner, "repo_grant by " + userStore1Owner,
			"repo_grant by " + userStore1Owner, "sidecar_admit by " + userStore1Owner, "repo_admin by " + userStore1Owner, "repo_admin by " + userStore1Owner,
		},
	})
}

// STORE-4 over a NAS, whose store takes no format 2 until Dana turns it on there: until then a preview of a drop is
// refused on every screen and nothing goes. Then her laptop drops a folder's history and cancels in time the drop her
// phone signed, and her phone erases the file that held a secret, which opens nowhere again.
func TestE2eUserStore4Erasure(t *testing.T) {
	run := newUserVariantRun(t, "STORE-4", userVariantStore)
	closing := newCaseClose(t, "STORE-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Configure = append(settings.Configure, closing.join)
		settings.ClockGuarded = []string{userVariantNas}
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		phone, laptop := world.Phone, world.Laptop
		core, evs := phone.app.Core(), phone.app.GetEvs()
		phoneId := core.Identity().SidecarId

		// a group inbox keeps each version's key in a slot of its own, which an erasure destroys
		repo, err := core.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Inbox: protocol.RepoInbox_REPO_INBOX_GROUP, Confirmed: true})
		if err != nil {
			t.Fatalf("create the repo: %v", err)
		}
		repoId, err := sdk.ParseId(repo.RepoId().String())
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		const secretPath, keptPath = "archive/secret.bin", "archive/kept.bin"
		secret := []userStoreRetentionVersion{
			userStoreRetentionWrite(ctx, t, repo, secretPath, 71, userStore4FileByteCount),
			userStoreRetentionWrite(ctx, t, repo, secretPath, 72, userStore4FileByteCount),
		}
		kept := userStoreRetentionWrite(ctx, t, repo, keptPath, 73, userStore4FileByteCount)
		readOnLaptop := func(version userStoreRetentionVersion) ([]byte, string) {
			return readUserStore4Version(ctx, t, privacy, laptop, repoId, version, phoneId)
		}
		userRecoveryWait(ctx, t, "the secret's versions on the laptop", func() (bool, error) {
			output, err := laptop.run(ctx, "evs", "log", repoId.String(), secretPath)
			return err == nil && strings.Count(output, ", kept") == len(secret), fmt.Errorf("%w: %s", err, output)
		})
		for _, version := range append(secret, kept) {
			if content, refusal := readOnLaptop(version); !bytes.Equal(content, version.body) {
				t.Fatalf("the laptop does not open %s version %d: %s", version.path, version.written.PathVersion, refusal)
			}
		}

		// with format 2 off a preview answers and deletes nothing, and the store refuses the drop
		var preview *sdk.SidecarDropPreview
		if err := world.Nas.AskPastClockStep(ctx, t, func() { world.awaitStoreAgain(ctx, t, repoId, laptop) }, func() error {
			callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarDropPreview](ctx)
			evs.DropHistoryPreview(repoId, secretPath, false, callback)
			if preview = userStoreAwait(ctx, t, "preview a drop in the app", reply); preview == nil || !preview.Ok || preview.VersionCount != int64(len(secret)) {
				return fmt.Errorf("it shows %+v", preview)
			}
			return nil
		}); err != nil {
			t.Fatalf("the app's preview of a drop on the NAS: %v\n%s", err, world.Nas.recentLog())
		}
		dropCallback, dropReply := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		evs.DropHistory(repoId, preview.PreviewId, secretPath, true, dropCallback)
		if refused := userStoreAwait(ctx, t, "drop on a NAS with format 2 off", dropReply); refused == nil || refused.Ok || refused.Code != "EVS_VERSIONING" {
			t.Errorf("a NAS took a drop with its format 2 off: %+v", refused)
		} else {
			t.Logf("what the app says of a drop on a NAS with format 2 off: %s %s", refused.Code, refused.Message)
		}
		if drops, err := laptop.run(ctx, "history", "drops", repoId.String()); err != nil || strings.TrimSpace(drops) != "no drops" {
			t.Errorf("a refused drop is listed: %v\n%s", err, drops)
		}
		if content, refusal := readOnLaptop(secret[0]); !bytes.Equal(content, secret[0].body) {
			t.Errorf("a refused drop changed the history: %s", refusal)
		}
		if run.Chaos {
			world.Nas.Stop()
			world.Nas.EndSpawned(ctx, t)
			world.Nas.Start(ctx, t)
			world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			run.AddFaults(1)
		}

		world.Nas.TurnOnFormat2(ctx, t, userFormat2Drop)
		awaitUserFormat2(ctx, t, "the phone", core)
		dropUserStore4OnNas(ctx, t, world, closing, privacy)

		eraseUserStore4File(ctx, t, closing, phone, repoId, secretPath, len(secret), laptop, sidecar.StorageModeNetwork)
		for _, version := range secret {
			refused := ""
			userRecoveryWait(ctx, t, "the erased secret on the laptop", func() (bool, error) {
				content, refusal := readOnLaptop(version)
				refused = refusal
				return content == nil, fmt.Errorf("the laptop opens %d bytes", len(content))
			})
			closing.Screens().Showed(laptop.Name, "erased version", refused)
			closing.Screens().Says(laptop.Name, "erased version", "erased")
			callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
			evs.ReadVersion(repoId, secretPath, int64(version.written.PathVersion), callback)
			if file := userStoreAwait(ctx, t, "open the erased version in the app", reply); file == nil || file.Ok || file.Code != "EVS_ERASED" {
				t.Errorf("the app opens the erased version %d: %+v", version.written.PathVersion, file)
			}
		}
		if content, refusal := readOnLaptop(kept); !bytes.Equal(content, kept.body) {
			t.Errorf("the erasure took another file: %s", refusal)
		}
		erasuresCallback, erasuresReply := connect.NewBlockingApiCallback[*sdk.SidecarErasures](ctx)
		evs.Erasures(repoId, erasuresCallback)
		erasures := userStoreAwait(ctx, t, "list the erasures in the app", erasuresReply)
		if erasures == nil || !erasures.Ok || erasures.Erasures == nil || erasures.Erasures.Len() != 1 || erasures.Erasures.Get(0).State != "done" {
			t.Errorf("the app's erasures: %+v", erasures)
		}
		if calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...); len(calls) != 0 {
			t.Errorf("a Community network's repo went to the hosted services: %+v", calls)
		}
		privacy.Check(ctx, t)

		capture, screens := world.World.T3().Net().Capture(), closing.Screens()
		closing.Plant(capture, "kept file", string(kept.body[:64]))
		log, err := laptop.run(ctx, "evs", "log", repoId.String(), secretPath)
		if err != nil {
			t.Errorf("ur evs log of the erased file: %v\n%s", err, log)
		}
		screens.Showed(laptop.Name, "erased file's history", log)
		screens.Says(laptop.Name, "erased file's history", phoneId.String())
		screens.Reads("phone", "kept file", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: keptPath, Fresh: true}, &content)
			return content.String(), err
		})
		screens.Says("phone", "kept file", string(kept.body))
		nas := world.Nas
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{phoneId: "phone", laptop.Binding.SidecarId: laptop.Name, nas.Binding.SidecarId: nas.Name},
			files:       []*caseRepoFile{{repo: repo, path: keptPath, versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(kept.body)}}}},
			statements: []string{
				"indexer_set by " + nas.Name, "sidecar_admit by " + nas.Name, "sidecar_admit by " + nas.Name, "repo_create by phone", "repo_grant by phone",
				"repo_create by phone", "repo_grant by phone", "repo_admin by phone",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// A drop at once and a drop cancelled in time, in an ordinary repo of the phone's on the NAS. The NAS runs the dry runs
// itself, and its clock is this host's, so the waiting time's end is TestE2eUserStore4's.
func dropUserStore4OnNas(ctx context.Context, t testing.TB, world *userVariantWorld, closing *caseClose, privacy *userVariantPrivacy) {
	t.Helper()
	phone, laptop := world.Phone, world.Laptop
	evs, phoneId := phone.app.GetEvs(), phone.app.Core().Identity().SidecarId
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create the plans' repo", func(callback sdk.SidecarResultCallback) {
		evs.CreateRepo("general", "plans", false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	// her laptop administers the repo too, so it signs a drop
	laptop.AwaitConfig(ctx, t, world.FileStatement(ctx, t, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
		RepoId: repoId.Bytes(), SidecarId: laptop.Binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
	}))
	repo := phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes()))
	plans, terms := []userStoreRetentionVersion{}, []userStoreRetentionVersion{}
	for seed := range byte(3) {
		plans = append(plans, userStoreRetentionWrite(ctx, t, repo, userStore4PlanPath, 81+seed, userStore4FileByteCount))
	}
	for seed := range byte(2) {
		terms = append(terms, userStoreRetentionWrite(ctx, t, repo, userStore4TermsPath, 91+seed, userStore4FileByteCount))
	}
	awaitLog := func(path string, state string, count int) string {
		t.Helper()
		log := ""
		userRecoveryWait(ctx, t, fmt.Sprintf("%d versions of %s%s on the laptop", count, path, state), func() (bool, error) {
			output, err := laptop.run(ctx, "evs", "log", repoId.String(), path)
			log = output
			return err == nil && strings.Count(output, state) == count, fmt.Errorf("%w: %s", err, output)
		})
		return log
	}
	readOnLaptop := func(version userStoreRetentionVersion) ([]byte, string) {
		return readUserStore4Version(ctx, t, privacy, laptop, repoId, version, phoneId)
	}
	awaitLog(userStore4PlanPath, ", kept", len(plans))
	awaitLog(userStore4TermsPath, ", kept", len(terms))
	for _, version := range append(slices.Clone(plans), terms...) {
		if content, refusal := readOnLaptop(version); !bytes.Equal(content, version.body) {
			t.Fatalf("the laptop does not open %s version %d: %s", version.path, version.written.PathVersion, refusal)
		}
	}

	// the terminal, the app and an agent preview the same, and none of them drops anything
	target, line := repoId.String()+":archive", fmt.Sprintf("%s: %d older version(s) dropped, its head stays", userStore4PlanPath, len(plans))
	back := func() { world.awaitStoreAgain(ctx, t, repoId, laptop) }
	userRecoveryWait(ctx, t, "the laptop's preview of the folder", func() (bool, error) {
		world.Nas.ReopenAfterClockStep(ctx, t, back)
		preview, err := laptop.run(ctx, "history", "drop", target, "--recursive", "--dry-run")
		return err == nil && strings.Contains(preview, line) && !strings.Contains(preview, userStore4TermsPath), fmt.Errorf("%w: %s", err, preview)
	})
	previewInApp := func(path string, count int) *sdk.SidecarDropPreview {
		t.Helper()
		var preview *sdk.SidecarDropPreview
		if err := world.Nas.AskPastClockStep(ctx, t, back, func() error {
			callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarDropPreview](ctx)
			evs.DropHistoryPreview(repoId, path, false, callback)
			preview = userStoreAwait(ctx, t, "preview "+path+" in the app", reply)
			if preview == nil || !preview.Ok || !preview.ListMatch || preview.ConfirmPath != path || preview.VersionCount != int64(count) ||
				preview.FreedBytes+preview.YoungBytes < int64(count*userStore4FileByteCount) {
				return fmt.Errorf("it shows %+v", preview)
			}
			return nil
		}); err != nil {
			t.Fatalf("the app's preview of %s: %v", path, err)
		}
		return preview
	}
	inApp := previewInApp(userStore4PlanPath, len(plans))
	var byAgent struct {
		Versions   uint64 `json:"versions"`
		FreesBytes uint64 `json:"frees_bytes"`
		Young      uint64 `json:"young"`
		ListMatch  bool   `json:"list_match"`
	}
	if err := world.Nas.AskPastClockStep(ctx, t, back, func() error {
		refusal, err := callUserStart2Mcp(ctx, privacy.Capture, laptop, "evs_drop_preview", map[string]any{"repo": repoId.String(), "path": userStore4PlanPath}, &byAgent)
		if err != nil || refusal != nil || !byAgent.ListMatch || byAgent.Versions != uint64(inApp.VersionCount) ||
			byAgent.FreesBytes+byAgent.Young != uint64(inApp.FreedBytes+inApp.YoungBytes) {
			return fmt.Errorf("it answers %+v (%v, %+v)", byAgent, err, refusal)
		}
		return nil
	}); err != nil {
		t.Errorf("an agent's preview: %v, the app's %+v", err, inApp)
	}
	if drops, err := laptop.run(ctx, "history", "drops", repoId.String()); err != nil || strings.TrimSpace(drops) != "no drops" {
		t.Errorf("a preview dropped something: %v\n%s", err, drops)
	}

	// at the laptop's terminal, with no waiting time
	(&userStore4Laptops{onAnas: laptop, repoId: repoId}).drop(ctx, t, "archive", "--recursive", "--now")
	log := awaitLog(userStore4PlanPath, ", dropped", len(plans))
	if strings.Count(log, ", kept") != 1 {
		t.Errorf("the history of %s does not keep its head alone:\n%s", userStore4PlanPath, log)
	}
	closing.Screens().Showed(laptop.Name, "dropped history", log)
	closing.Screens().Says(laptop.Name, "dropped history", "dropped", "kept")
	for _, version := range plans {
		userRecoveryWait(ctx, t, "the NAS to read the drop", func() (bool, error) {
			content, refusal := readOnLaptop(version)
			return content == nil && strings.HasPrefix(refusal, "EVS_DROPPED"), fmt.Errorf("the laptop opens %d bytes: %s", len(content), refusal)
		})
		callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
		evs.ReadVersion(repoId, version.path, int64(version.written.PathVersion), callback)
		if file := userStoreAwait(ctx, t, "open the dropped version in the app", reply); file == nil || file.Ok || file.Code != "EVS_DROPPED" {
			t.Errorf("the app opens the dropped version %d: %+v", version.written.PathVersion, file)
		}
	}
	if head := userFindRead(ctx, t, evs, repoId, userStore4PlanPath, 0); !bytes.Equal(head.Data, plans[len(plans)-1].body) {
		t.Errorf("the drop changed the head of %s", userStore4PlanPath)
	}

	// signed in the app with its week, and cancelled in time on another of Dana's devices
	callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	evs.DropHistory(repoId, previewInApp(userStore4TermsPath, len(terms)).PreviewId, userStore4TermsPath, false, callback)
	dropId := userStoreRetentionDropId(t, userStoreAwait(ctx, t, "drop "+userStore4TermsPath+" in the app", reply))
	userStoreRetentionDrop(ctx, t, evs, repoId, dropId, "pending")
	awaitLog(userStore4TermsPath, ", drop pending until ", len(terms))
	cancelling := laptop.Terminal(ctx, t, "history", "cancel", repoId.String(), hex.EncodeToString(dropId.Bytes()))
	cancelling.Await("[y/N] ")
	cancelling.Answer("yes")
	cancelling.Finish()
	userStoreRetentionDrop(ctx, t, evs, repoId, dropId, "cancelled")
	// the drop signed the kept head again, and its cancel leaves that version too
	awaitLog(userStore4TermsPath, ", kept", len(terms)+1)
	for _, version := range terms {
		if content, refusal := readOnLaptop(version); !bytes.Equal(content, version.body) {
			t.Errorf("the cancelled drop took version %d: %s", version.written.PathVersion, refusal)
		}
	}
}
