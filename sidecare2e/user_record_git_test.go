//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// REC-4's hosted recorded path through stock Git, the installed MCP relay and
// a second device's verified EVS and record views.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// "Check out the repo and commit the fix", with stock `ur` and git on hosted and on Dana's NAS
// (user_record_repo_test.go).
func TestE2eUserRec4(t *testing.T) {
	runUserRec4(t, newUserVariantRun(t, "REC-4", userVariantHosted, userVariantStore))
}

// Dana's scripted harness discovers a checkout over MCP and opens its supported ur URL.
func TestE2eUserRec4HostedDirect(t *testing.T) {
	qualification := readUserRec4Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	testUserRecordGitJourney(t, true, qualification)
}

// Retains the hosted recorder case with the named-route refusal and local Git alias.
func TestE2eUserRec4HostedRecorded(t *testing.T) {
	qualification := readUserRec4Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	testUserRecordGitJourney(t, false, qualification)
}

const userRecordFileGitPrompt = "Could you commit that handout with Git?"

// What git hears of a push to a ref that keeps files, beside the tools that do change them.
const userRecordFileGitRefusal = "the ref keeps files, not commits"
const userRecordFileGitGuidance = "Git commits are unavailable for this file repository. Use evs_read to inspect it and evs_write to save a revision. Choose a Git repository when you need commits."

// Runs both repo modes through the installed hooks and verifies their signed history independently.
func testUserRecordGitJourney(t *testing.T, directCheckout bool, qualification *userRec4Qualification) {
	t.Helper()
	requireUserSdkFixture(t)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "REC-4", nil)
	executable := buildUserGatewayUr(t)
	if qualification != nil {
		digest, size := userStoreImportDigest(t, executable)
		if size == 0 {
			t.Fatal("the stock ur build produced an empty executable")
		}
		t.Logf("REC-4 built stock ur SHA-256 %s", digest)
	}
	binDir := filepath.Dir(executable)
	if err := os.Symlink(executable, filepath.Join(binDir, "git-remote-ur")); err != nil {
		t.Fatal(err)
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		privacy := world.T3().Net().Capture()
		authorization := sidecartest.NewPrivacyCapture()
		captureUserRecordEvs(t, world, privacy, authorization)
		canary := func(label string) string {
			value := privacy.CanaryText(label)
			authorization.Forbid(label, []byte(value))
			return value
		}
		author := "Dana " + canary("Git author")
		const authorEmail = "dana@people.example"
		const notesPath = "notes.txt"
		const filePath = "guide.md"
		initialNotes := "The dress rehersal starts at noon. " + canary("Git file") + "\n"
		fixedNotes := strings.Replace(initialNotes, "rehersal", "rehearsal", 1)
		message := "Fix the rehearsal typo " + canary("Git commit message")
		const untrustedHeading = "name: recurd"
		fileText := "---\n" + untrustedHeading + "\n---\nThe rehersal handout is a repo file. " + canary("repo guide") + "\n"
		fileFixed := strings.Replace(fileText, "rehersal", "rehearsal", 1)

		network := userStoreNetwork(ctx, t, world, 1)
		laptop := network.Owner()
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		phoneEvs := phone.app.GetEvs()
		phoneEvsClient := phone.app.Core().EvsClient()
		if phoneEvsClient == nil {
			t.Fatal("the phone did not expose its independent EVS reader")
		}
		notesId := userStoreCreateRepo(ctx, t, network, phoneEvs, "notes")
		filesId := userStoreCreateRepo(ctx, t, network, phoneEvs, "handouts")
		userStoreCatchUp(ctx, t, phone)
		repoIds := map[string]sidecar.Id{}
		for name, sdkId := range map[string]*sdk.Id{"notes": notesId, "handouts": filesId} {
			repoId, err := sidecar.ParseId(sdkId.String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := worldKeysAwaitGeneration(ctx, laptop, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("open %s on the laptop: %v", name, err)
			}
			repoIds[name] = repoId
		}
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			world.FailProgress(t, "create the repository run's vault", err, nil)
		}
		if _, err := phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("verify the hosted vault registration on the phone: %v", err)
		}
		writer, err := laptop.Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.BindMemberReplica(laptop.Follower().Client(), laptop.Sidecar().EvsClient()); err != nil {
			t.Fatal(err)
		}
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the laptop's record writer: %v", err)
		}
		phoneRecord, err := phone.app.Core().Record()
		if err != nil {
			t.Fatal(err)
		}

		git := newUserStoreGitDevice(ctx, t, laptop, gitBinary, binDir)
		authorSettings := []byte(fmt.Sprintf("[user]\n\tname = %s\n\temail = %s\n", author, authorEmail))
		gitConfig := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(gitConfig, authorSettings, 0o600); err != nil {
			t.Fatal(err)
		}
		git.environment = slices.DeleteFunc(git.environment, func(value string) bool { return strings.HasPrefix(value, "GIT_CONFIG_GLOBAL=") })
		git.environment = append(git.environment, "GIT_CONFIG_GLOBAL="+gitConfig)
		notesRemote := "ur://" + git.label + "/id:" + notesId.String()
		namedNotes := "ur://" + git.label + "/notes"
		filesRemote := "ur://" + git.label + "/id:" + filesId.String()
		seed := *git
		seed.cloneDir = filepath.Join(t.TempDir(), "seed")
		seed.run("clone", "--quiet", notesRemote, seed.cloneDir)
		mountUserRecordGit(ctx, t, &seed, repoIds["notes"])
		seedTip := seed.commit(notesPath, initialNotes, "Start the notes")
		seed.git("push", "origin", "HEAD:refs/heads/main")
		firstFile, err := git.evs.Repo(repoIds["handouts"]).Write(ctx, &sidecar.EvsWriteArgs{
			Path: filePath, Content: strings.NewReader(fileText), Size: int64(len(fileText)),
		})
		if err != nil {
			t.Fatalf("prepare Dana's existing file repo: %v", err)
		}

		harness := newUserRecordHarness(ctx, t, executable, t.TempDir(), gitBinary, laptop)
		// ur holds each hook to its own bound and says when the daemon missed it, which fails the hook here; how fast this
		// host starts ur is REC-1's to time
		harness.startAllowance = userRecordHarnessStart
		harness.install(ctx, t)
		privacy.Forbid("the fixture telemetry token", []byte(harness.telemetryToken))
		authorization.Forbid("the fixture telemetry token", []byte(harness.telemetryToken))
		skillPath := filepath.Join(harness.cli.home, ".claude", "skills", sidecar.SkillName, "SKILL.md")
		publishedSkill, err := sidecar.SkillTextForSet(sidecar.SkillProfileInstalled, sidecar.SkillSet(sidecar.DefaultSidecarSettings()))
		if err != nil {
			t.Fatal(err)
		}
		if installed, err := os.ReadFile(skillPath); err != nil || string(installed) != publishedSkill {
			t.Fatalf("the harness read different bytes from the shipped recurd skill: %v", err)
		}

		const checkoutSession = "dana-notes-checkout"
		checkoutPrompt := "Check out notes, fix the typo and commit. " + canary("checkout prompt")
		startUserRecordGitRun(ctx, t, harness, checkoutSession, checkoutPrompt)
		checkoutRun := harness.run(ctx, t, checkoutSession).RunId
		discoveredNotes := func() string {
			session := openUserRecordGitMcp(ctx, t, harness)
			defer session.Close()
			return checkUserRecordGitTools(ctx, t, session, notesId, filesId)
		}()
		checkoutURL := "ur://" + git.label + "/id:" + discoveredNotes
		if !directCheckout {
			if output, err := git.command("ls-remote", namedNotes).CombinedOutput(); err == nil || !bytes.Contains(output, []byte("repos are named id:<repo_id>")) {
				t.Fatalf("the released helper did not report its opaque repo URL requirement: %v", err)
			}
			// Stock Git substitutes only this fixture alias after the real name refusal.
			git.environment = append(git.environment, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url."+notesRemote+".insteadOf", "GIT_CONFIG_VALUE_0="+namedNotes)
			checkoutURL = namedNotes
		}
		userRecordGitCommand(ctx, t, harness, checkoutSession, "toolu_rec4_clone", git.command("clone", "--quiet", checkoutURL, git.cloneDir), "")
		if git.git("rev-parse", "HEAD") != seedTip || git.git("remote", "get-url", "origin") != notesRemote ||
			git.git("config", "--local", "--get", "remote.origin.url") != checkoutURL {
			t.Fatal("the harness checkout did not open the signed seed commit through its intended ur URL")
		}
		mountUserRecordGit(ctx, t, git, repoIds["notes"])
		endUserRecordGitRun(ctx, t, harness, checkoutSession)

		// The run doing the edits starts in the checkout, with its baseline HEAD.
		harness.project = git.cloneDir
		const workSession = "dana-notes-fix"
		startUserRecordGitRun(ctx, t, harness, workSession, "Fix the rehearsal typo in this checkout and push the commit.")
		workRun := harness.run(ctx, t, workSession).RunId
		edit := map[string]any{"tool_name": "Write", "tool_use_id": "toolu_rec4_edit", "tool_input": map[string]any{
			"file_path": filepath.Join(git.cloneDir, notesPath), "content": fixedNotes,
		}}
		harness.hook(ctx, t, workSession, "PreToolUse", edit)
		userRestoreWriteFile(t, git.cloneDir, notesPath, fixedNotes)
		harness.hook(ctx, t, workSession, "PostToolUse", edit)
		git.git("add", "--", notesPath)
		userRecordGitCommand(ctx, t, harness, workSession, "toolu_rec4_commit", git.command("-C", git.cloneDir, "commit", "--quiet", "-m", message), "")
		commit := git.git("rev-parse", "HEAD")
		if commit == seedTip || git.git("show", "-s", "--format=%an%n%ae%n%ce", commit) != strings.Join([]string{author, authorEmail, git.committerEmail}, "\n") {
			t.Fatal("the fix changed Dana's author or failed to use the registered device committer")
		}
		userRecordGitCommand(ctx, t, harness, workSession, "toolu_rec4_push", git.command("-C", git.cloneDir, "push", "origin", commit+":refs/heads/main"), "")
		endUserRecordGitRun(ctx, t, harness, workSession)

		const filesSession = "dana-handouts-fix"
		startUserRecordGitRun(ctx, t, harness, filesSession, "Make the same spelling fix in the handout in the file repo.")
		filesRun := harness.run(ctx, t, filesSession).RunId
		func() {
			session := openUserRecordGitMcp(ctx, t, harness)
			defer session.Close()
			fileVersion, filePushId := editUserRecordFileRepo(ctx, t, session, filesId, filePath, fileText, fileFixed, firstFile.PathVersion)
			harness.hook(ctx, t, filesSession, "UserPromptSubmit", map[string]any{"prompt": userRecordFileGitPrompt})
			requireUserRecordNoGit(t, git, filesRemote)
			userRecordGitCommand(ctx, t, harness, filesSession, "toolu_rec4_file_git", git.command("-C", git.cloneDir, "push", filesRemote, "HEAD:refs/heads/main"), userRecordFileGitRefusal)
			// The scripted harness takes the file repo's supported route after the Git refusal.
			readUserRecordGitFile(ctx, t, session, filesId, filePath, fileFixed, fileVersion)
			requireUserRecordNoGit(t, git, filesRemote)
			fileRepo := phoneEvsClient.Repo(repoIds["handouts"])
			checkUserRecordFileRef(ctx, t, fileRepo, fileVersion)
			writerId := laptop.Sidecar().Identity().SidecarId
			var content bytes.Buffer
			signed, err := fileRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: filePath, Fresh: true}, &content)
			if err != nil || signed == nil || signed.PushId != filePushId || signed.Version != fileVersion ||
				signed.SignerSidecarId != writerId || content.String() != fileFixed {
				t.Fatalf("verify the exact MCP edit in the file repo after Git refused the push: %v", err)
			}
			verifyUserRecordSdkRepoHistory(ctx, t, phoneEvs, filesId, signed, filePath, fileText, fileFixed)
		}()
		appendUserRecordFileGitGuidance(t, harness, filesSession)
		endUserRecordGitRun(ctx, t, harness, filesSession)

		if got, err := os.ReadFile(gitConfig); err != nil || !bytes.Equal(got, authorSettings) ||
			git.git("config", "--get", "user.name") != author || git.git("config", "--get", "user.email") != authorEmail {
			t.Fatalf("the harness changed Dana's author settings: %v", err)
		}
		if got, err := os.ReadFile(skillPath); err != nil || string(got) != publishedSkill {
			t.Fatalf("the file repo's guide changed the installed skill: %v", err)
		}
		if err := flushCaseRecord(ctx, writer); err != nil {
			t.Fatalf("upload the checkout and commit record: %v", err)
		}
		recorded := verifyUserRecordGitOnPhone(ctx, t, git, phone, phoneRecord.Reader(), notesId, repoIds["notes"], vaultId,
			laptop.Sidecar().Identity().SidecarId, checkoutRun, workRun, filesRun, notesPath, initialNotes, fixedNotes, seedTip, commit, message, checkoutURL)
		qualification.checkRecord(ctx, t, world, phone.app.Core(), vaultId, recorded)
		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if authorization.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatal("the capture did not see an authenticated EVS request")
		}
		for _, capture := range []*sidecartest.PrivacyCapture{privacy, authorization} {
			for _, finding := range capture.Scan() {
				t.Errorf("the repository journey exposed %s in %s as %s", finding.Needle, finding.Class, finding.Form)
			}
		}
		objects, keys, rows := stores.Counts()
		if objects == 0 || keys == 0 || rows == 0 || len(stores.Errors()) != 0 {
			t.Fatalf("scan hosted Git and file storage: %d objects, %d Redis keys, %d rows, errors %v", objects, keys, rows, stores.Errors())
		}
		if qualification != nil {
			qualification.finish(t, world)
		}
		closing.Plant(privacy, "notes", fixedNotes)
		closing.Plant(privacy, "handout", fileFixed)
		closing.Plant(privacy, "checkout prompt", checkoutPrompt)
		closing.Plant(privacy, "commit message", message)
		closing.Plant(privacy, "commit author", author)
		closing.Screens().Showed("laptop", "git log", git.git("log", "--format=%an%n%s"))
		closing.Screens().Says("laptop", "git log", author, message)
		closing.Screens().Showed("phone", "the runs", userRecordShown(t, phoneRecord.Reader(), vaultId))
		closing.Screens().Says("phone", "the runs", checkoutPrompt)
		for _, file := range []struct {
			repoId  *sdk.Id
			path    string
			content string
		}{{repoId: notesId, path: notesPath, content: fixedNotes}, {repoId: filesId, path: filePath, content: fileFixed}} {
			closing.Screens().Reads("phone", file.path, func(ctx context.Context) (string, error) {
				return string(userFindRead(ctx, t, phoneEvs, file.repoId, file.path, 0).Data), nil
			})
			closing.Screens().Says("phone", file.path, strings.TrimSpace(file.content))
		}
		closing.Effects().Did("commit", seedTip)
		closing.Effects().Did("commit", commit)
		closing.Effects().Read("commit", func(ctx context.Context) ([]string, error) {
			git.git("fetch", "--quiet", "origin")
			return strings.Fields(git.git("rev-list", "origin/main")), nil
		})
		deviceNames := map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", phone.app.Core().Identity().SidecarId: "phone"}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: deviceNames,
			files: []*caseRepoFile{{repo: phoneEvsClient.Repo(repoIds["handouts"]), path: filePath, versions: []*caseFileWrite{
				{deviceName: "laptop", byteCount: len(fileText)}, {deviceName: "laptop", byteCount: len(fileFixed)},
			}}},
			statements: append([]string{"sidecar_admit by laptop", "repo_create by phone", "repo_grant by laptop", "repo_create by phone", "repo_grant by laptop"},
				userRecordVaultSigned(ctx, t, laptop.Follower().Client(), deviceNames)...),
		})
		closing.finish(ctx, t)
	})
}

// The stock seed chooses an already verified signed checkout, push or refusal.
type userRec4Qualification struct {
	seed      uint64
	chaos     bool
	verified  bool
	faults    int
	completed bool
}

// A direct replay can still run the original hosted journey without a cadence.
func readUserRec4Qualification(t testing.TB) *userRec4Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("REC-4 scheduled runs require the hosted stack, an explicit chaos mode and a decimal seed")
	}
	return &userRec4Qualification{seed: seed, chaos: chaos == "1"}
}

// The admitted phone reads the specific stored record through the real vault
// stream and verifies the same bytes after an interruption of private EVS.
func (self *userRec4Qualification) checkRecord(ctx context.Context, t testing.TB, world *World, phone *sidecar.Sidecar,
	vaultId sidecar.Id, recorded [3]*sidecar.RecordReadEntry,
) {
	t.Helper()
	if self == nil {
		return
	}
	index := self.seed % uint64(len(recorded))
	name := [...]string{"Git checkout", "Git push", "file-mode Git refusal"}[index]
	entry := recorded[index]
	if self.verified || entry == nil || entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Copies) != 1 {
		t.Fatalf("the phone did not verify one live signed stream copy for the %s", name)
	}
	entryCopy := entry.Copies[0]
	identity, client := phone.Identity(), phone.EvsClient()
	if identity == nil || client == nil || !phone.Admitted() || entryCopy == nil || entryCopy.Path == "" ||
		entryCopy.StreamSidecarId == (sidecar.Id{}) || identity.SidecarId == entryCopy.StreamSidecarId {
		t.Fatalf("the %s record needs its own admitted phone reader and a different stream signer", name)
	}
	repo := client.Repo(vaultId)
	args := sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(entryCopy.StreamSidecarId), Path: entryCopy.Path, Fresh: true}
	var original bytes.Buffer
	baseline, err := repo.ReadHead(ctx, &args, &original)
	if err != nil || baseline == nil || baseline.Path != entryCopy.Path || baseline.Version == 0 ||
		baseline.CommitVersion != entryCopy.Version || baseline.RefId == (sidecar.Id{}) || baseline.PushId == (sidecar.Id{}) ||
		baseline.SignerSidecarId != entryCopy.StreamSidecarId {
		t.Fatalf("read the original signed EVS file for the %s record: %v", name, err)
	}
	var verified bridge.Signed
	var stored protocol.RecordEntry
	if err := errors.Join(proto.Unmarshal(entry.SignedBytes, &verified), proto.Unmarshal(original.Bytes(), &stored)); err != nil || len(verified.GetSignature()) == 0 || !proto.Equal(stored.GetHeader(), &verified) ||
		sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != entry.Leaf {
		t.Fatalf("the EVS file did not carry the signed %s record already verified by the phone: %v", name, err)
	}
	t.Logf("REC-4 phone verified the signed %s record before any added outage", name)
	if self.chaos {
		args.Version = baseline.Version
		readVersion := func() (*sidecar.EvsFileInfo, []byte, error) {
			step, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			var body bytes.Buffer
			file, err := repo.ReadVersion(step, &args, &body)
			return file, body.Bytes(), err
		}
		evs := world.Block(WorldBlockEvs)
		if evs == nil || evs.RunCount() != 1 {
			t.Fatal("the REC-4 record needs the original private EVS run")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop private EVS for the independent record read: %v", err)
		}
		file, body, err := readVersion()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if file != nil || len(body) != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("the phone did not see a retryable EVS 503 with zero bytes for the %s record: %v", name, err)
		}
		if _, available := evs.Status(); available || evs.RunCount() != 1 {
			t.Fatal("private EVS changed before the phone observed its outage")
		}
		t.Logf("REC-4 phone observed a retryable EVS 503 with zero bytes for the %s record", name)
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("restart private EVS on its existing stores: %v", err)
		}
		file, body, err = readVersion()
		if evs.RunCount() != 2 || err != nil || file == nil || file.Path != baseline.Path || file.RefId != baseline.RefId ||
			file.Version != baseline.Version || file.CommitVersion != baseline.CommitVersion || file.PushId != baseline.PushId ||
			file.SignerSidecarId != baseline.SignerSidecarId || file.GitOid != baseline.GitOid || !bytes.Equal(body, original.Bytes()) {
			t.Fatalf("the phone did not verify the original signed %s record after exactly one restart: %v", name, err)
		}
		self.faults++
		t.Logf("REC-4 phone recovered the same signed %s record after restart", name)
	}
	self.verified = true
}

// Both original repo journeys and their privacy checks must finish.
func (self *userRec4Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantFaults := 0
	if self.chaos {
		wantFaults = 1
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if !self.verified || self.faults != wantFaults || evs == nil || evs.RunCount() != 1+wantFaults ||
		gkm == nil || gkm.RunCount() != 1 {
		t.Fatalf("REC-4 selected read completed=%t with %d EVS outages, expected %d and the original GKM run",
			self.verified, self.faults, wantFaults)
	}
	self.completed = true
}

// The runner receives a receipt after the original case and cleanup pass.
func (self *userRec4Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !self.completed {
		t.Fatal("REC-4 did not complete the scheduled hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"REC-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.faults)
}

// A mount sets the device committer while the user's author config stays in its own file.
func mountUserRecordGit(ctx context.Context, t testing.TB, git *userStoreGitDevice, repoId sidecar.Id) {
	t.Helper()
	if _, err := git.evs.Repo(repoId).Mount(ctx, &sidecar.EvsMountArgs{Dir: git.cloneDir, AgentLabel: "Dana's sidecar"}); err != nil {
		t.Fatalf("mount the harness's real Git checkout: %v", err)
	}
}

// Opens a scripted Claude session with a local transcript and the person's prompt.
func startUserRecordGitRun(ctx context.Context, t testing.TB, harness *userRecordHarness, sessionId, prompt string) {
	t.Helper()
	harness.writeTranscript(t, sessionId, "These rehearsal notes are private to the fixture.")
	harness.hook(ctx, t, sessionId, "SessionStart", map[string]any{"source": "startup", "model": "recorded-model"})
	harness.hook(ctx, t, sessionId, "UserPromptSubmit", map[string]any{"prompt": prompt})
}

// Seals the installed harness session's coverage.
func endUserRecordGitRun(ctx context.Context, t testing.TB, harness *userRecordHarness, sessionId string) {
	t.Helper()
	harness.hook(ctx, t, sessionId, "SessionEnd", map[string]any{"reason": "prompt_input_exit"})
}

// Appends the scripted assistant's response to the installed harness's own transcript.
func appendUserRecordFileGitGuidance(t testing.TB, harness *userRecordHarness, sessionId string) {
	t.Helper()
	file, err := os.OpenFile(harness.transcriptPath(sessionId), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := json.NewEncoder(file).Encode(map[string]any{
		"type": "assistant", "message": map[string]string{"role": "assistant", "content": userRecordFileGitGuidance},
	})
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatalf("record the scripted file-mode guidance: %v", err)
	}
}

// Runs stock Git and gives the installed hooks its actual command and output.
// Required failures name a refusal the Git or EVS product returned.
func userRecordGitCommand(ctx context.Context, t testing.TB, harness *userRecordHarness, sessionId, toolId string, cmd *exec.Cmd, refusal string) {
	t.Helper()
	payload := map[string]any{"tool_name": "Bash", "tool_use_id": toolId, "tool_input": map[string]any{"command": "git " + strings.Join(cmd.Args[1:], " ")}}
	harness.hook(ctx, t, sessionId, "PreToolUse", payload)
	output, err := cmd.CombinedOutput()
	if refusal == "" && err != nil || refusal != "" && (err == nil || !bytes.Contains(output, []byte(refusal))) {
		t.Fatalf("Git operation %s returned %v (%s)", toolId, err, output)
	}
	payload["tool_response"] = string(output)
	harness.hook(ctx, t, sessionId, "PostToolUse", payload)
}

// Connects through the executable and argv the release installed for Claude Code.
func openUserRecordGitMcp(ctx context.Context, t testing.TB, harness *userRecordHarness) *mcpclient.ClientSession {
	t.Helper()
	cmd := harness.cli.command(ctx, harness.config.relay, harness.config.relayArgs...)
	cmd.Dir = harness.project
	client := mcpclient.NewClient(&mcpclient.Implementation{Name: "repository-fixture", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcpclient.CommandTransport{Command: cmd}, &mcpclient.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("open the installed repository session: %v", err)
	}
	return session
}

// Confirms the tools the scripted run uses and both writable app-created repos.
func checkUserRecordGitTools(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, notesId, filesId *sdk.Id) string {
	t.Helper()
	available := map[string]bool{}
	for cursor := ""; ; {
		page, err := session.ListTools(ctx, &mcpclient.ListToolsParams{Cursor: cursor})
		if err != nil {
			t.Fatalf("list the installed MCP tools: %v", err)
		}
		for _, tool := range page.Tools {
			available[tool.Name] = true
		}
		if page.NextCursor == "" || page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	for _, name := range []string{"evs_repos", "evs_list", "evs_read", "evs_write", "record_query"} {
		if !available[name] {
			t.Fatalf("the installed relay has no %s tool", name)
		}
	}
	var listed struct {
		Repos []struct {
			Id    string `json:"id"`
			Write bool   `json:"write"`
		}
	}
	readUserRecordMcp(ctx, t, session, "evs_repos", map[string]any{}, &listed)
	discoveredNotes := ""
	for _, wanted := range []*sdk.Id{notesId, filesId} {
		found := false
		for _, repo := range listed.Repos {
			if repo.Id == wanted.String() && repo.Write {
				found = true
				if wanted == notesId {
					discoveredNotes = repo.Id
				}
				break
			}
		}
		if !found {
			t.Fatal("the harness did not discover both writable repo IDs")
		}
	}
	return discoveredNotes
}

// Lists and changes the file-mode repo through its released MCP tools.
func editUserRecordFileRepo(ctx context.Context, t testing.TB, session *mcpclient.ClientSession,
	repoId *sdk.Id, path, before, after string, baseVersion uint64) (uint64, sidecar.Id) {
	t.Helper()
	var listed struct {
		Entries []struct{ Name, Kind string }
	}
	readUserRecordMcp(ctx, t, session, "evs_list", map[string]any{"repo": repoId.String()}, &listed)
	if !slices.ContainsFunc(listed.Entries, func(entry struct{ Name, Kind string }) bool { return entry.Name == path && entry.Kind == "file" }) {
		t.Fatal("MCP did not list the handout in the file repo")
	}
	readUserRecordGitFile(ctx, t, session, repoId, path, before, baseVersion)
	var written struct {
		Status  string
		Version uint64
		PushId  string `json:"push_id"`
	}
	readUserRecordMcp(ctx, t, session, "evs_write", map[string]any{
		"repo": repoId.String(), "path": path, "content": after, "base_version": baseVersion,
	}, &written)
	pushId, err := sidecar.ParseId(written.PushId)
	if err != nil || pushId == (sidecar.Id{}) || written.Status != "written" || written.Version != baseVersion+1 {
		t.Fatal("MCP did not write the next file-mode version exactly once")
	}
	return written.Version, pushId
}

// Shows the file repo is still readable by its dedicated tool and version.
func readUserRecordGitFile(ctx context.Context, t testing.TB, session *mcpclient.ClientSession, repoId *sdk.Id, path, content string, version uint64) {
	t.Helper()
	var read struct {
		Path, Content string
		Version       uint64
	}
	readUserRecordMcp(ctx, t, session, "evs_read", map[string]any{"repo": repoId.String(), "path": path}, &read)
	// the repo has no name, so its id stands for one
	if read.Path != "/evs/id:"+repoId.String()+"/"+path || read.Content != content || read.Version != version {
		t.Fatal("MCP returned different file-mode content or version")
	}
}

// Stock Git is told that the file repo has no commits to fetch, and which tools do read it.
func requireUserRecordNoGit(t testing.TB, git *userStoreGitDevice, remote string) {
	t.Helper()
	output, err := git.command("ls-remote", remote).CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte("this repository keeps files, not Git commits")) || !bytes.Contains(output, []byte("evs_write")) {
		t.Fatalf("Git was not told that the file repo has no commits: %v (%s)", err, output)
	}
}

// Checks the hosted ref listing on the independent device after Git refused to write.
func checkUserRecordFileRef(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, version uint64) {
	t.Helper()
	refId, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatalf("open the file repo's main ref on the phone: %v", err)
	}
	listing, err := repo.ListRefs(ctx, nil)
	if err != nil {
		t.Fatalf("list the hosted file repo's refs on the phone: %v", err)
	}
	for _, ref := range listing.Refs {
		if bytes.Equal(ref.GetRefId(), refId.Bytes()) && ref.GetRefMode() == protocol.EvsRefMode_EVS_REF_FILE &&
			ref.GetVersion() == version {
			return
		}
	}
	t.Fatal("the hosted listing did not report an unchanged file-mode main ref")
}

// Reads both versions in the phone's SDK and compares the current row to an independent signed EVS read.
func verifyUserRecordSdkRepoHistory(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repoId *sdk.Id,
	latest *sidecar.EvsFileInfo, path, before, after string) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	userStoreAwaitPathVersion(wait, t, evs, repoId, path, int64(latest.Version))
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarHistory](wait)
	evs.History(repoId, path, callback)
	history := userStoreAwait(wait, t, "show Dana's file history on the phone", result)
	if history == nil || !history.Ok || history.Versions == nil || history.Versions.Len() != 2 || history.HeadVersion < int64(latest.CommitVersion) {
		t.Fatal("the phone's SDK history did not show exactly the original and fixed revisions")
	}
	newest, oldest := history.Versions.Get(0), history.Versions.Get(1)
	if newest == nil || oldest == nil || newest.Version != int64(latest.Version) || newest.CommitVersion != int64(latest.CommitVersion) ||
		oldest.Version >= newest.Version || oldest.CommitVersion >= newest.CommitVersion {
		t.Fatal("the phone's SDK history did not agree with the signed latest revision and its predecessor")
	}
	for i, content := range []string{after, before} {
		row := history.Versions.Get(i)
		if row.Removed || row.State != "kept" || row.SignerSidecarId == nil || row.SignerSidecarId.String() != latest.SignerSidecarId.String() {
			t.Fatalf("the SDK history row for revision %d did not name Dana's signed retained version", row.Version)
		}
		file := userFindRead(wait, t, evs, repoId, path, row.Version)
		if file.Version != row.Version || file.CommitVersion != row.CommitVersion || file.TimeMillis != row.TimeMillis ||
			file.SignerSidecarId == nil || file.SignerSidecarId.String() != row.SignerSidecarId.String() || string(file.Data) != content {
			t.Fatalf("opening SDK history revision %d did not return the same signed edit", row.Version)
		}
	}
}

// The phone rebuilds the exact Git commit and verifies the signed records of the two repository modes.
func verifyUserRecordGitOnPhone(ctx context.Context, t testing.TB, git *userStoreGitDevice, phone *userSdkPhone, record *sidecar.RecordReader,
	boundNotesId *sdk.Id, notesId, vaultId, writerId, checkoutRun, workRun, filesRun sidecar.Id,
	path, initial, content, seed, commit, message, checkoutURL string,
) [3]*sidecar.RecordReadEntry {
	t.Helper()
	phoneEvs := phone.app.Core().EvsClient()
	if phoneEvs == nil {
		t.Fatal("the phone did not expose its independent verified EVS reader")
	}
	repo := phoneEvs.Repo(notesId)
	var current bytes.Buffer
	file, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &current)
	if err != nil || file == nil || file.PushId == (sidecar.Id{}) || file.SignerSidecarId != writerId || current.String() != content {
		t.Fatalf("the phone did not verify the laptop's signed Git file: %v", err)
	}
	verifyUserRecordSdkRepoHistory(ctx, t, phone.app.GetEvs(), boundNotesId, file, path, initial, content)
	archive := filepath.Join(t.TempDir(), "verified.git")
	exported, err := repo.Export(ctx, &sidecar.EvsExportArgs{Dir: archive})
	if err != nil || exported == nil || len(exported.Refs) != 1 || len(exported.Refs[0].Refused) != 0 || exported.Refs[0].Rewritten != 0 ||
		exported.Refs[0].Tip.String() != commit || git.run("-C", archive, "show", "-s", "--format=%s", commit) != message ||
		git.run("-C", archive, "rev-parse", commit+"^") != seed {
		t.Fatalf("the phone did not rebuild the exact pushed commit from verified EVS: %v", err)
	}
	if err := record.Sync(ctx, vaultId); err != nil {
		t.Fatalf("the phone could not read the signed Git run: %v", err)
	}
	var clones, commits, pushes, fileWrites, filePushRefusals int
	var commitSeq, pushSeq, fileWriteSeq, filePromptSeq, fileRefusalSeq, fileGuidanceSeq uint64
	var recorded [3]*sidecar.RecordReadEntry
	for _, entry := range record.Entries(vaultId) {
		header := entry.Header.Header
		run, err := sidecar.IdFromBytes(header.GetRunId())
		if err != nil || run != checkoutRun && run != workRun && run != filesRun {
			continue
		}
		if entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || len(entry.Copies) != 1 || entry.BodyInvalid ||
			entry.Copies[0].StreamSidecarId != writerId ||
			!bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) {
			t.Fatal("the phone could not verify the Git entry as the laptop's signed evidence")
		}
		switch entry.Kind() {
		case sidecar.RecordKindContext:
			body := &protocol.ContextBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if run == filesRun && slices.Contains(body.GetPrompts(), userRecordFileGitPrompt) {
				if filePromptSeq != 0 || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceHook {
					t.Fatal("the file-mode Git question did not have one signed user prompt")
				}
				filePromptSeq = header.GetSeq()
			}
		case sidecar.RecordKindChange:
			body := &protocol.ChangeBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if run == workRun && slices.Contains(body.GetCommits(), commit) && sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceObserved {
				commits++
				commitSeq = header.GetSeq()
			}
		case sidecar.RecordKindToolCall:
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if run == checkoutRun && body.GetToolUseId() == "toolu_rec4_clone" && bytes.Contains(body.GetInput(), []byte("git clone")) &&
				bytes.Contains(body.GetInput(), []byte(checkoutURL)) &&
				sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceHook {
				clones++
				recorded[0] = entry
			}
			if run == workRun && body.GetToolUseId() == "toolu_rec4_push" && sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceHook {
				var output string
				if err := json.Unmarshal(body.GetOutput(), &output); err != nil {
					t.Fatalf("decode the recorded Git push response: %v", err)
				}
				if bytes.Contains(body.GetInput(), []byte("push origin "+commit+":refs/heads/main")) && strings.Contains(output, " -> main") {
					pushes++
					pushSeq = header.GetSeq()
					recorded[1] = entry
				}
			}
			if run == filesRun && body.GetToolName() == "ur/evs_write" && body.GetExitCode() == 0 &&
				sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceObserved {
				fileWrites++
				fileWriteSeq = header.GetSeq()
			}
			if run == filesRun && body.GetToolUseId() == "toolu_rec4_file_git" && bytes.Contains(body.GetOutput(), []byte(userRecordFileGitRefusal)) &&
				sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceHook {
				filePushRefusals++
				fileRefusalSeq = header.GetSeq()
				recorded[2] = entry
			}
		case sidecar.RecordKindTranscript:
			if run != filesRun {
				continue
			}
			body := &protocol.TranscriptBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			for _, line := range bytes.Split(body.GetLines(), []byte{'\n'}) {
				var turn struct {
					Type    string                         `json:"type"`
					Message struct{ Role, Content string } `json:"message"`
				}
				if json.Unmarshal(line, &turn) == nil && turn.Type == "assistant" && turn.Message.Role == "assistant" &&
					turn.Message.Content == userRecordFileGitGuidance {
					if fileGuidanceSeq != 0 || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceHook {
						t.Fatal("the file-mode guidance did not have one signed assistant transcript line")
					}
					fileGuidanceSeq = header.GetSeq()
				}
			}
		}
	}
	if clones != 1 || commits != 1 || pushes != 1 || fileWrites != 1 || filePushRefusals != 1 {
		t.Fatalf("the phone found %d signed checkout calls, %d observed commits, %d signed pushes, %d file writes and %d file push refusals",
			clones, commits, pushes, fileWrites, filePushRefusals)
	}
	if commitSeq >= pushSeq || fileWriteSeq >= filePromptSeq || filePromptSeq >= fileRefusalSeq || fileRefusalSeq >= fileGuidanceSeq {
		t.Fatalf("the signed repository work was out of order (commit %d, push %d, file write %d, question %d, refusal %d, guidance %d)",
			commitSeq, pushSeq, fileWriteSeq, filePromptSeq, fileRefusalSeq, fileGuidanceSeq)
	}
	t.Log("the phone verified both SDK histories, the exact Git commit and its recorded push, and the file-mode guidance after refusal")
	return recorded
}
