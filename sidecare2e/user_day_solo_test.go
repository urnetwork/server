//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-1's hosted development journey joins a signed Git checkout, the phone's
// file search, Codex's paid turns and web search through the gateway, and an
// approved restore. The desktop opens those same signed results and, in the whole
// day, publishes and mails the app and files the digest as a scheduled program.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/tlsedgeservice"
	"google.golang.org/protobuf/proto"
)

const (
	userDayAppPath     = "refresh.sh"
	userDayReleasePath = "release.txt"
	userDayGuidePath   = "refresh-guide.txt"
	userDayDigestPath  = "day-digest.json"
	userDayGuideTerm   = "waterclock"
	userDayOldPeriod   = "1"
)

// Dana's phone, laptop and desktop use the same hosted account and evidence.
func TestE2eUserDay1HostedDevelopment(t *testing.T) {
	runUserDay1HostedDevelopment(t, false, nil, nil)
}

// The private release continues on another enrolled device after the push.
func TestE2eUserDay1(t *testing.T) {
	stock := readUserDay1Qualification(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runUserDay1HostedDevelopment(t, true, stock, newCaseClose(t, "DAY-1", defaultPebbleCaseCloseSettings("DAY-1")))
}

// Keeps the original development workflow as the control for the release, which ends in the close.
func runUserDay1HostedDevelopment(t *testing.T, release bool, stock *userDay1Qualification, closing *caseClose) {
	t.Helper()
	requireUserSdkFixture(t)
	built := os.Getenv(nativePublicTlsBinaryEnv)
	if built == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's installed ur executable")
	}
	lifeGitHelperDigest(t, built)
	executable := installUserDayCli(t, built)
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock Git")
	}
	binDir := t.TempDir()
	installLifeGitHelper(t, binDir, executable)
	var purchase *computeLedgerStripeFixture
	if release {
		var closePurchase func()
		purchase, closePurchase = startUserDay1CreditFixture(t)
		defer closePurchase()
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		startedAt := time.Now()
		var nightModel *computetest.ScriptedModel
		if release {
			nightModel = newUserDay1NightModel(t)
		}
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			if release {
				closing.join(settings)
				// The publish front's issuer client uses the Go system root pool.
				t.Setenv("SSL_CERT_FILE", os.Getenv(connect.ExtraRootCAFileEnv))
				configureUserDay1Release(settings)
			}
			configureComputeLedgerWorld(settings, "")
		})
		defer world.Close()
		defer space.Close()
		timeout := 5 * time.Minute
		if release {
			timeout = 8 * time.Minute
		}
		ctx, cancel := world.StepContext(t.Context(), timeout)
		defer cancel()
		compute := startUserDay1Compute(ctx, t, world, purchase)
		origin := newUserStoreEvsOrigin(t, world)
		storage := world.T3().Net().Capture()
		private := func(name string) string {
			value := origin.privacy.CanaryText(name)
			storage.Forbid(name, []byte(value))
			return value
		}
		appCanary := private("Dana's app source")
		guideCanary := private("Dana's refresh guide")
		const newPeriod = "18"
		guide := userDayGuideTerm + "\nrefresh_seconds=" + newPeriod + "\n" + guideCanary + "\n"
		approvedRelease := "Dana's reviewed release note. " + private("Dana's release note") + "\n"
		firstApp := userDayApp(userDayOldPeriod, appCanary)

		var network *WorldNetwork
		var team *WorldTeam
		var stack *dnsCertsStack
		if release {
			stack = startDnsCertsOnWorld(t, defaultDnsCertsSettings(), world)
			team = newUserDay1ReleaseTeam(ctx, t, stack, compute)
			network = team.WorldNetwork
		} else {
			network = newUserDay1Network(ctx, t, compute)
		}
		laptop, desktop := network.Clients[0], network.Clients[1]
		var phone *userSdkPhone
		if release {
			phone = openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		} else {
			phone = openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		}
		defer phone.close(t)
		hearCaseApp(t, phone.app)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		compute.direct.awaitApiProjection(ctx, laptop)
		checkUserModelSpend(t, phone.app)
		phoneEvs := phone.app.GetEvs()
		codeId := userStoreCreateRepo(ctx, t, network, phoneEvs, "Refresh client")
		guideId := userStoreCreateRepo(ctx, t, network, phoneEvs, "Refresh guide")
		codeRepoId, guideRepoId := userDayRepoId(t, codeId), userDayRepoId(t, guideId)
		userStoreCatchUp(ctx, t, phone)
		awaitWorldRepoKeys(t, ctx, world, network, codeRepoId)
		awaitWorldRepoKeys(t, ctx, world, network, guideRepoId)
		vaultId := compute.openDesk(ctx, t, executable, network)
		writer, desktopRecord := compute.desk.writer, compute.desk.reader
		phoneCore := phone.app.Core()
		if _, err := phoneCore.ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("verify the vault registration on the phone: %v", err)
		}
		phoneRecord, err := phoneCore.Record()
		if err != nil {
			t.Fatal(err)
		}

		checkout := newUserStoreGitDevice(ctx, t, laptop, gitBinary, binDir)
		remote := "ur://" + checkout.label + "/id:" + codeRepoId.String()
		seed := *checkout
		seed.cloneDir = filepath.Join(t.TempDir(), "seed")
		seed.run("clone", "--quiet", remote, seed.cloneDir)
		seed.mount(codeRepoId, "Dana")
		seed.commit(userDayAppPath, firstApp, "Add the refresh client")
		base := seed.commit(userDayReleasePath, approvedRelease, "Keep the reviewed note")
		baseAck := pushUserDayGit(t, origin, codeRepoId, func() { seed.git("push", "origin", "HEAD:refs/heads/main") })
		checkout.run("clone", "--quiet", remote, checkout.cloneDir)
		checkout.mount(codeRepoId, "Dana")
		if checkout.git("rev-parse", "HEAD") != base {
			t.Fatal("Dana's checkout did not open the acknowledged base commit")
		}
		checkUserDayApp(ctx, t, checkout.cloneDir, userDayOldPeriod)

		signerId := laptop.Sidecar().Identity().SidecarId
		signedGuide := searchUserDayGuide(ctx, t, laptop, phone, guideId, guideRepoId, guide)
		_, settings, _ := strings.Cut(string(signedGuide.Data), "\nrefresh_seconds=")
		period, _, _ := strings.Cut(settings, "\n")
		if period != newPeriod {
			t.Fatal("the signed guide did not identify the repair verified by the app")
		}
		prompt := fmt.Sprintf("Change the checked-out refresh client at commit %s using my signed guide version %d.\n%s", base, signedGuide.Version, signedGuide.Data)
		wantPatch := userDayPatch{Path: userDayAppPath, Content: userDayApp(period, appCanary), DraftNote: "Draft note for the review"}
		modelReply := compute.runCodex(ctx, t, prompt, wantPatch)
		compute.reconcile(ctx, t, phone.app, modelReply, prompt)
		if modelReply.patch != wantPatch {
			t.Fatal("the recorded gateway answer did not carry the reviewed patch")
		}

		review, closeReview := openUserDayReview(ctx, t, laptop, gitBinary, checkout.cloneDir, base, modelReply)
		closeReview = sync.OnceFunc(closeReview)
		defer closeReview()
		review.edit(t, modelReply.patch.Path, modelReply.patch.Content)
		checkUserDayApp(ctx, t, checkout.cloneDir, period)
		draft := exec.CommandContext(ctx, "/bin/sh", "-c", `printf '%s\n' "$1" > release.txt`, "day-review", modelReply.patch.DraftNote)
		draft.Dir = checkout.cloneDir
		runUserDayReviewCommand(t, review, "day-draft", draft)
		previewId, approvalId := approveUserDayRestore(ctx, t, world, laptop, phone.app, writer, phoneRecord, review, approvedRelease, modelReply.patch.DraftNote+"\n")
		checkUserDayApp(ctx, t, checkout.cloneDir, period)
		if checkout.git("diff", "--name-only") != modelReply.patch.Path {
			t.Fatal("the approved restore did not leave exactly the gateway's fix to commit")
		}

		checkout.git("add", "--", modelReply.patch.Path)
		message := "Fix the refresh interval after review " + modelReply.responseId
		runUserDayReviewCommand(t, review, "day-commit", checkout.command("-C", checkout.cloneDir, "commit", "--quiet", "-m", message))
		commit := checkout.git("rev-parse", "HEAD")
		if commit == base || checkout.git("rev-parse", "HEAD^") != base || checkout.git("diff", "--name-only", base, commit) != modelReply.patch.Path {
			t.Fatal("the committed fix did not preserve the reviewed base and file set")
		}
		pushAck := pushUserDayGit(t, origin, codeRepoId, func() {
			runUserDayReviewCommand(t, review, "day-push", checkout.command("-C", checkout.cloneDir, "push", "origin", "HEAD:refs/heads/main"))
		})
		if pushAck.version <= baseAck.version {
			t.Fatal("the signed push did not advance its original EVS ref")
		}
		if err := review.harness.SessionEnd(review.sessionId, "prompt_input_exit"); err != nil {
			t.Fatalf("seal the checkout review: %v", err)
		}
		if err := writer.Flush(ctx); err != nil {
			t.Fatalf("upload the signed review and push: %v", err)
		}
		checkout.daemon.Close()
		t.Log("the phone approved the restore, and the laptop pushed the reviewed fix to the original Git repo")
		var releaseMember *WorldTeamMember
		var releaseReader *sidecart3.T3Device
		if release {
			releaseMember, releaseReader = enrollUserDay1ReleaseReader(ctx, t, world, team, desktop)
			closeReview()
			compute.loseLaptop(t, network, laptop)
			t.Log("Dana's laptop stopped after the acknowledged push")
		}

		desktopGit := newUserStoreGitDevice(ctx, t, desktop, gitBinary, binDir)
		desktopGit.run("clone", "--quiet", "ur://"+desktopGit.label+"/id:"+codeRepoId.String(), desktopGit.cloneDir)
		if desktopGit.git("rev-parse", "HEAD") != commit || desktopGit.git("show", "-s", "--format=%s", commit) != message {
			t.Fatal("the independent desktop did not clone the exact reviewed commit")
		}
		checkUserDayApp(ctx, t, desktopGit.cloneDir, period)
		userRestoreCheckFile(t, desktopGit.cloneDir, userDayReleasePath, approvedRelease)
		opened := userFindRead(ctx, t, phoneEvs, codeId, userDayAppPath, 0)
		if opened.CommitVersion != pushAck.version || opened.SignerSidecarId == nil || opened.SignerSidecarId.String() != signerId.String() ||
			string(opened.Data) != modelReply.patch.Content {
			t.Fatal("the phone did not open the file from the acknowledged laptop push")
		}
		stock.recover(ctx, t, world, userDay1AfterPush, phone, codeRepoId, opened)
		compute.checkPhoneSpend(ctx, t, phone.app, userDayFunding-userDaySpent)
		readDigest := func() userDayDigest {
			return readUserDayDigest(ctx, t, desktopRecord, vaultId, signerId, modelReply, review.runId, previewId, approvalId, commit, pushAck.version)
		}
		desktopId := desktop.Sidecar().Identity().SidecarId
		if release {
			screens := closing.Screens()
			screens.Showed("phone", "the reviewed file", string(opened.Data))
			screens.Showed("phone", "the signed guide", string(signedGuide.Data))
			note, err := os.ReadFile(filepath.Join(desktopGit.cloneDir, userDayReleasePath))
			if err != nil {
				t.Fatal(err)
			}
			screens.Showed("desktop", "the release note", string(note))
			screens.Says("desktop", "the release note", "Dana's reviewed release note.")
			published, gate := completeUserDay1Release(ctx, t, stack, team, desktop, releaseMember, releaseReader, desktopGit, phone.app,
				phoneRecord, vaultId, commit, period, private("the mailed release"), screens)
			stock.recover(ctx, t, world, userDay1AfterReleaseMail, phone, codeRepoId, opened)
			credit := buyUserDay1Credit(ctx, t, compute, network.NetworkId, desktop, phone.app, purchase)
			digest := readDigest()
			digest.Release, digest.Credit = published, credit
			night, closeNight := openUserDay1Night(ctx, t, desktop, desktopGit.daemon, gate, nightModel, phone, vaultId, guideRepoId)
			night.runDigest(ctx, t, modelReply, digest)
			closeNight()
			stock.recover(ctx, t, world, userDay1AfterDigest, phone, codeRepoId, opened)
		} else {
			writeUserDayDigest(ctx, t, desktopGit.evs.Repo(guideRepoId), desktopId, phoneEvs, guideId, readDigest())
		}
		compute.checkServiceLog(t, prompt)
		t.Log("the desktop verified Dana's Git revision and the sealed work before filing the digest")

		stores, err := sidecart3.CaptureStores(world.T3().Net(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if origin.privacy.ItemCount(sidecartest.PrivacyClassHandler) == 0 {
			t.Fatal("the privacy capture saw no hosted encrypted vault or file traffic")
		}
		for _, finding := range origin.privacy.Scan() {
			t.Error(life2PrivacyFindingText(finding))
		}
		for _, finding := range storage.Scan() {
			t.Error(life2PrivacyFindingText(finding))
		}
		if release {
			// the shared close lets the TLS edge's daily key stand in its own Redis rows (tls-2), so those are read by name
			const utcDay = 24 * time.Hour
			fleetRowCount, scannedAt := 0, time.Now().UTC()
			server.Redis(ctx, func(redis server.RedisClient) {
				for day := startedAt.UTC().Truncate(utcDay); !day.After(scannedAt); day = day.Add(utcDay) {
					key := tlsedgeservice.TlsVisitorFleetKeyName(day)
					length, lengthErr := redis.StrLen(ctx, key).Result()
					if lengthErr == nil && length == 0 {
						continue
					}
					ttl, ttlErr := redis.PTTL(ctx, key).Result()
					if lengthErr != nil || ttlErr != nil || length != 32 || ttl <= 0 || 25*time.Hour < ttl {
						t.Fatal("the documented TLS fleet Redis row must hold exactly 32 bytes and expire within 25 hours")
					}
					fleetRowCount++
				}
			})
			if fleetRowCount == 0 {
				t.Fatal("the TLS edge's documented daily Redis row is not there")
			}
			t.Logf("the TLS edge keeps %d documented daily Redis rows with bounded expiry", fleetRowCount)
		}
		objects, keys, rows := stores.Counts()
		if failures := stores.Errors(); objects == 0 || keys == 0 || rows == 0 || len(failures) != 0 {
			t.Fatalf("the hosted storage scan read %d objects, %d Redis keys and %d Postgres rows with %d read errors", objects, keys, rows, len(failures))
		}
		t.Logf("the hosted privacy scan read %d objects, %d Redis keys and %d Postgres rows", objects, keys, rows)
		stock.finish(t, world)
		if release {
			closeUserDay1(ctx, t, closing, network, phone, desktopGit, desktopGit.evs.Repo(guideRepoId), map[sidecar.Id]string{signerId: "laptop", desktopId: "desktop"},
				commit, len(guide)+len(firstApp)+len(approvedRelease))
		}
	})
}

// Holds the close to what the day did once: the reviewed commit on the remote, one version of the guide and one of the
// digest, the bytes the files drew and the spend the phone still shows.
func closeUserDay1(ctx context.Context, t testing.TB, closing *caseClose, network *WorldNetwork, phone *userSdkPhone, checkout *userStoreGitDevice,
	guide *sidecar.EvsRepo, deviceNames map[sidecar.Id]string, commit string, writtenByteCount int) {
	t.Helper()
	effects := closing.Effects()
	effects.Did("ref on the remote", "refs/heads/main at "+commit)
	effects.Read("ref on the remote", func(context.Context) ([]string, error) {
		return caseGitRefs(checkout.command("-C", checkout.cloneDir, "ls-remote", "--refs", "origin"))
	})
	effects.Did("file version", caseFileVersion(userDayGuidePath, 1, "laptop"))
	effects.Did("file version", caseFileVersion(userDayDigestPath, 1, "desktop"))
	effects.Read("file version", func(ctx context.Context) ([]string, error) {
		return caseFileVersions(ctx, guide, deviceNames, userDayGuidePath, userDayDigestPath)
	})
	ledger := closing.transferLedger(network.T3Network)
	ledger.DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, int64(writtenByteCount))
	// the Team member's browser opened the published release, whose answer names its commit
	ledger.DrawsAtLeast(sidecar.QuotaMeterTls+" "+network.Name, network.Name, int64(len(commit)))
	screens := closing.Screens()
	screens.Reads("phone", "the day's spend", func(context.Context) (string, error) {
		return phone.app.Compute().Spend(`{"by":"agent"}`)
	})
	screens.Says("phone", "the day's spend", strconv.FormatInt(userDaySpent, 10), string(sidecar.ComputeChargeKindWebSearch.Service()))
	if err := closing.Surprises().Expect("the fixture's search signer has no operator's exchange account to refill its float from, which its first pass says once",
		sidecartest.CaseSurpriseError, `\[searchsigner\] compute_search_float's pass failed: failed`, 0, 1); err != nil {
		t.Fatal(err)
	}
	closing.leaveOut("the desktop reads the day's signed steps from Dana's record as it writes the digest, each with its signer and in order",
		sidecartest.CaseCheckRecord)
	closing.finish(ctx, t)
}

// Parses the same repo identifier the phone obtained at creation.
func userDayRepoId(t testing.TB, repo *sdk.Id) sidecar.Id {
	t.Helper()
	id, err := sidecar.ParseId(repo.String())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Dana's network of a laptop and a desktop, on a plan that keeps the hosted store.
func newUserDay1Network(ctx context.Context, t testing.TB, compute *userDay1Compute) *WorldNetwork {
	t.Helper()
	network, err := compute.direct.AddNetwork(ctx, "dana", 2, compute.deviceSettings)
	if err != nil {
		t.Fatalf("open Dana's network: %v", err)
	}
	if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatalf("prepare Dana's hosted plan: %v", err)
	}
	return network
}

// The sample program reports the hosted client's configured refresh period.
func userDayApp(period, canary string) string {
	return "#!/bin/sh\n# " + canary + "\nprintf '%s\\n' " + period + "\n"
}

// Executes the fixture's reviewed program in the actual Git checkout.
func checkUserDayApp(ctx context.Context, t testing.TB, dir, period string) {
	t.Helper()
	command := exec.CommandContext(ctx, "/bin/sh", userDayAppPath)
	command.Dir = dir
	output, err := command.Output()
	if err != nil || string(output) != period+"\n" {
		t.Fatalf("the checked-out program did not report %s seconds: %v", period, err)
	}
}

// Matches the actual Git push's success to its hosted EVS acknowledgement.
func pushUserDayGit(t testing.TB, origin *userStoreEvsOrigin, repoId sidecar.Id, push func()) userStorePushAck {
	t.Helper()
	watch := &userStorePushWatch{path: userStorePushPath(repoId), replies: make(chan userStorePushAck, 1)}
	origin.watch.Store(watch)
	push()
	select {
	case ack := <-watch.replies:
		if ack.version > 0 {
			return ack
		}
	default:
	}
	t.Fatal("Git succeeded without an observed EVS acknowledgement")
	return userStorePushAck{}
}

// A normal SDK search identifies the exact signed guide Dana gives to the model.
func searchUserDayGuide(ctx context.Context, t testing.TB, laptop *sidecart3.T3Device, phone *userSdkPhone,
	guideId *sdk.Id, repoId sidecar.Id, content string) *sdk.SidecarBytes {
	t.Helper()
	evs, err := laptop.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	awaitPassiveVaultT3(t, ctx, "the laptop's format-2 admission", func(context.Context) (bool, error) {
		return evs.Format2Admitted(), nil
	})
	if err := laptop.Sidecar().BindSearchWrites(evs); err != nil {
		t.Fatal(err)
	}
	commit, err := evs.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
		Path: userDayGuidePath, Content: strings.NewReader(content), Size: int64(len(content)),
	})
	if err != nil || commit == nil || commit.PathVersion == 0 {
		t.Fatalf("write the signed refresh guide: %v", err)
	}
	search := phone.app.GetSearch()
	if search == nil {
		t.Fatal("the phone did not expose search")
	}
	guide := userFindRead(ctx, t, phone.app.GetEvs(), guideId, userDayGuidePath, 0)
	if guide.CommitVersion != int64(commit.Version) || guide.Version != int64(commit.PathVersion) ||
		guide.SignerSidecarId == nil || guide.SignerSidecarId.String() != laptop.Sidecar().Identity().SidecarId.String() || string(guide.Data) != content {
		t.Fatal("the phone did not verify the exact signed guide")
	}
	search.SetConditions(true, true, false)
	search.SetForeground(true)
	s12SdkResult(ctx, t, "keep the guide search on the phone", func(callback sdk.SidecarResultCallback) {
		search.SetRemote(sidecar.SearchRemoteOff, callback)
	})
	s12SdkResult(ctx, t, "sync the guide index", func(callback sdk.SidecarResultCallback) {
		search.RunBackgroundSync(5_000, callback)
	})
	awaitPassiveVaultT3(t, ctx, "the guide's current index", func(context.Context) (bool, error) {
		status := search.GetStatus(guideId)
		return status != nil && status.IndexOn && status.FormatSupported && status.LatestFromMillis > 0, nil
	})
	repos := sdk.NewIdList()
	repos.Add(guideId)
	hits := readUserFindResults(ctx, t, search, &sdk.SidecarSearchQuery{
		Text: userDayGuideTerm, RepoIds: repos, Scope: sdk.SidecarSearchScopeLatest, Remote: sdk.SidecarSearchRemoteOff,
	})
	if len(hits) != 1 || hits[0].RepoId == nil || hits[0].RepoId.String() != guideId.String() || hits[0].Path != userDayGuidePath ||
		hits[0].Version != guide.Version || hits[0].By != "" {
		t.Fatal("the phone did not find its exact verified guide in the local index")
	}
	opened := userFindRead(ctx, t, phone.app.GetEvs(), hits[0].RepoId, hits[0].Path, hits[0].Version)
	if opened.Version != guide.Version || opened.CommitVersion != guide.CommitVersion || string(opened.Data) != content {
		t.Fatal("opening the search result did not return the verified guide version")
	}
	return opened
}

// The outside Codex fixture decodes and applies this small reviewed reply.
type userDayPatch struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	DraftNote string `json:"draft_note"`
}

// Codex's completed patch, the response that asked for its search before it, and the one signed run both are in.
type userDayModelReply struct {
	runId            sidecar.Id
	searchResponseId string
	responseId       string
	text             string
	patch            userDayPatch
}

// Binds the review to this checkout and records the gateway reply it acts on.
func openUserDayReview(ctx context.Context, t testing.TB, laptop *sidecart3.T3Device, git, dir, base string, reply userDayModelReply) (*userRestoreRun, func()) {
	t.Helper()
	restores := newUserRestoreMcp(t, laptop, git)
	run, closeRun := restores.openRun(ctx, t, dir, "dana-refresh-review")
	if err := run.harness.Hook(run.harness.Payload(run.sessionId, "UserPromptSubmit", map[string]any{
		"prompt": "Review gateway response " + reply.responseId + " on checked-out commit " + base,
	})); err != nil {
		t.Fatalf("record which gateway reply Dana reviewed: %v", err)
	}
	return run, func() {
		closeRun()
		restores.ingest.Close(ctx)
	}
}

// The installed hook sees the exact ordinary subprocess and its actual result.
func runUserDayReviewCommand(t testing.TB, run *userRestoreRun, toolId string, command *exec.Cmd) {
	t.Helper()
	fields := map[string]any{
		"tool_name": "Bash", "tool_use_id": toolId, "tool_input": map[string]any{"command": strings.Join(command.Args, " ")},
	}
	if err := run.harness.Hook(run.harness.Payload(run.sessionId, "PreToolUse", fields)); err != nil {
		t.Fatalf("record %s starting: %v", toolId, err)
	}
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("run %s: %v\n%s%s", toolId, err, stdout.String(), stderr.String())
	}
	fields["tool_response"] = map[string]string{"stdout": stdout.String(), "stderr": stderr.String()}
	if err := run.harness.Hook(run.harness.Payload(run.sessionId, "PostToolUse", fields)); err != nil {
		t.Fatalf("record %s finishing: %v", toolId, err)
	}
}

// Dana approves the named shell restore through her SDK phone on the same vault.
func approveUserDayRestore(ctx context.Context, t testing.TB, world *World, laptop *sidecart3.T3Device, phone *sdk.Sidecar,
	writer, phoneRecord *sidecar.SidecarRecord, run *userRestoreRun, original, draft string) (string, sidecar.Id) {
	t.Helper()
	gate, err := world.InstallApprovalGate(ctx, laptop)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{userDayReleasePath}
	preview, err := run.call(ctx, &userRestoreArgs{DryRun: true, Paths: paths})
	digest := sha256.Sum256([]byte(original))
	if err != nil || preview == nil || preview.Status != "preview" || preview.PreviewId == "" || len(preview.Diff) != 1 ||
		preview.Diff[0].Path != userDayReleasePath || !preview.Diff[0].Shell || preview.Diff[0].To.Sha256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("preview the approved release file's earlier signed version: %v", err)
	}
	apply := &userRestoreArgs{PreviewId: preview.PreviewId, Paths: paths}
	pending, err := run.call(ctx, apply)
	if err != nil || pending == nil || pending.Status != "approval_pending" || pending.PreviewId != preview.PreviewId {
		t.Fatalf("the exact preview did not wait for Dana's approval: %v", err)
	}
	approvalId, err := sidecar.ParseId(pending.ApprovalId)
	if err != nil {
		t.Fatal(err)
	}
	userRestoreCheckFile(t, run.repo, userDayReleasePath, draft)
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("file the pending restore in Dana's vault: %v", err)
	}
	approvals := phone.GetApprovals()
	if approvals == nil {
		t.Fatal("the phone has no approval view")
	}
	var item *sdk.SidecarApprovalItem
	awaitPassiveVaultT3(t, ctx, "the phone's exact restore request", func(context.Context) (bool, error) {
		items := approvals.GetPending()
		if items != nil {
			for index := 0; index < items.Len(); index++ {
				candidate := items.Get(index)
				if candidate != nil && candidate.ApprovalId != nil && candidate.ApprovalId.String() == approvalId.String() {
					item = candidate
					return true, nil
				}
			}
		}
		return false, nil
	})
	if item.Kind != sdk.SidecarApprovalKindRequest || item.Action != "restore" || item.Uses != 1 || item.Channel != "device" ||
		!strings.Contains(item.Text, userDayReleasePath) || !strings.Contains(item.Text, preview.PreviewId) {
		t.Fatal("the phone did not show the exact one-use preview")
	}
	s12SdkResult(ctx, t, "approve the release note restore", func(callback sdk.SidecarResultCallback) {
		approvals.Decide(item.ApprovalId, sdk.SidecarDecisionApprove, callback)
	})
	if err := phoneRecord.Flush(ctx); err != nil {
		t.Fatalf("file the phone's signed one-use decision: %v", err)
	}
	decision, err := writer.Approvals().Decision(ctx, approvalId)
	if err != nil || decision == nil || decision.Decision.GetUses() != 1 ||
		!bytes.Equal(decision.Signed.GetSignerId(), phone.Core().Identity().SidecarId.Bytes()) {
		t.Fatalf("verify the phone's signed approval on the laptop: %v", err)
	}
	if err := gate.Inbox().Poll(ctx); err != nil {
		t.Fatal(err)
	}
	applied, err := run.call(ctx, apply)
	if err != nil || applied == nil || applied.Status != "applied" || !slices.Equal(applied.Restored, paths) || len(applied.Conflicts) != 0 {
		t.Fatalf("apply the restore the phone authorized: %v", err)
	}
	userRestoreCheckFile(t, run.repo, userDayReleasePath, original)
	return preview.PreviewId, approvalId
}

// The digest carries the ids of the verified work and what it cost.
type userDayDigest struct {
	GitCommit      string                 `json:"git_commit"`
	EvsRefVersion  int64                  `json:"evs_ref_version"`
	GatewayReply   string                 `json:"gateway_reply"`
	ModelCallEntry string                 `json:"model_call_entry"`
	ModelMicroUsd  uint64                 `json:"model_micro_usd"`
	SpentNanoUsd   int64                  `json:"spent_nano_usd"`
	RestoreEntry   string                 `json:"restore_entry"`
	PhoneApproval  string                 `json:"phone_approval"`
	GitPushEntry   string                 `json:"git_push_entry"`
	Release        *userDay1ReleaseDigest `json:"release,omitempty"`
	Credit         *userDay1CreditDigest  `json:"credit,omitempty"`
}

// Reads the desktop's independent sealed view, so the digest can be filed only
// after the model turn, approved restore and acknowledged Git push all landed.
func readUserDayDigest(ctx context.Context, t testing.TB, reader *sidecar.RecordReader, vaultId, writerId sidecar.Id,
	modelReply userDayModelReply, reviewRunId sidecar.Id, previewId string, approvalId sidecar.Id, commit string, version int64) userDayDigest {
	t.Helper()
	if err := reader.Sync(ctx, vaultId); err != nil {
		t.Fatalf("sync Dana's signed work on the desktop: %v", err)
	}
	if _, err := reader.FetchBodies(ctx, vaultId, nil); err != nil {
		t.Fatalf("open the desktop's signed records for the digest: %v", err)
	}
	var digest userDayDigest
	var modelCount, restoreCount, commitCount, pushCount int
	for _, entry := range reader.Entries(vaultId) {
		if entry == nil || entry.Header == nil || entry.Header.Header == nil {
			continue
		}
		header := entry.Header.Header
		runId, err := sidecar.IdFromBytes(header.GetRunId())
		if err != nil || runId != modelReply.runId && runId != reviewRunId {
			continue
		}
		if entry.LogId != vaultId || entry.State != sidecar.RecordEntryLive || len(entry.SignedBytes) == 0 || entry.BodyInvalid ||
			!bytes.Equal(header.GetWriterSidecarId(), writerId.Bytes()) {
			t.Fatal("the desktop could not verify Dana's recorded run from the laptop")
		}
		switch entry.Kind() {
		case sidecar.RecordKindModelCall:
			if runId != modelReply.runId {
				continue
			}
			body := &protocol.ModelCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil || body.GetRoute() != "direct" || int64(body.GetReportedMicroUsd())*1000 != userGateTurnCharge {
				t.Fatalf("the sealed model call did not reconcile with its charge: %v", err)
			}
			digest.ModelMicroUsd += body.GetReportedMicroUsd()
			modelCount++
			if body.GetRequestId() == modelReply.responseId {
				digest.GatewayReply, digest.ModelCallEntry = body.GetRequestId(), entry.EntryId.String()
			}
		case sidecar.RecordKindRestore:
			if runId != reviewRunId {
				continue
			}
			checkUserRestoreRecord(t, entry, reviewRunId, writerId, previewId, &approvalId, 1, 0)
			digest.RestoreEntry, digest.PhoneApproval = entry.EntryId.String(), approvalId.String()
			restoreCount++
		case sidecar.RecordKindChange:
			if runId != reviewRunId {
				continue
			}
			body := &protocol.ChangeBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(body.GetCommits(), commit) && sidecar.RecordSource(header.GetSource()) == sidecar.RecordSourceObserved {
				digest.GitCommit = commit
				commitCount++
			}
		case sidecar.RecordKindToolCall:
			if runId != reviewRunId {
				continue
			}
			body := &protocol.ToolCallBody{}
			if err := proto.Unmarshal(entry.Body, body); err != nil {
				t.Fatal(err)
			}
			if body.GetToolUseId() != "day-push" {
				continue
			}
			var input struct {
				Command string `json:"command"`
			}
			var output struct {
				Stdout string `json:"stdout"`
				Stderr string `json:"stderr"`
			}
			if err := json.Unmarshal(body.GetInput(), &input); err != nil {
				t.Fatalf("decode the sealed Git push command: %v", err)
			}
			if err := json.Unmarshal(body.GetOutput(), &output); err != nil {
				t.Fatalf("decode the sealed Git push response: %v", err)
			}
			if body.GetToolName() != "Bash" || sidecar.RecordSource(header.GetSource()) != sidecar.RecordSourceHook ||
				!strings.HasSuffix(input.Command, " push origin HEAD:refs/heads/main") ||
				!strings.Contains(output.Stdout+output.Stderr, "HEAD -> main") {
				t.Fatal("the sealed Git hook did not report the acknowledged branch update")
			}
			digest.GitPushEntry, digest.EvsRefVersion = entry.EntryId.String(), version
			pushCount++
		}
	}
	if modelCount != userDayTurnCount || digest.GatewayReply == "" || restoreCount != 1 || commitCount != 1 || pushCount != 1 {
		t.Fatalf("desktop verified %d model calls, %d restores, %d commits and %d pushes, want %d and one each", modelCount, restoreCount, commitCount, pushCount, userDayTurnCount)
	}
	digest.SpentNanoUsd = userDaySpent
	return digest
}

// Files the digest from the desktop where the journey ends without a night. It
// is an ordinary signed EVS file, which the phone opens at the write's version.
func writeUserDayDigest(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, desktopId sidecar.Id, evs *sdk.SidecarEvs, repoId *sdk.Id, digest userDayDigest) *sidecar.EvsWriteResult {
	t.Helper()
	body, err := json.Marshal(digest)
	if err != nil {
		t.Fatal(err)
	}
	wrote, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: userDayDigestPath, Content: bytes.NewReader(body), Size: int64(len(body))})
	if err != nil || wrote == nil || wrote.PathVersion == 0 {
		t.Fatalf("file the verified digest on the desktop: %v", err)
	}
	file := userFindRead(ctx, t, evs, repoId, userDayDigestPath, int64(wrote.PathVersion))
	if file.SignerSidecarId == nil || file.SignerSidecarId.String() != desktopId.String() || file.CommitVersion != int64(wrote.Version) ||
		!bytes.Equal(file.Data, body) {
		t.Fatal("the phone did not verify the desktop's exact signed digest")
	}
	return wrote
}
