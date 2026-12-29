//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The hosted storage flows exercise Dana's bound SDK and independent devices
// across the real API, exchange, EVS and key service in the private stack.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// STORE-1's hosted Git path. The SDK creates the repo and observes the signed
// update. Stock Git uses the shipped helper and hooks on two daemon sockets.
func TestE2eUserStore1(t *testing.T) {
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant == userVariantStore || variant == userVariantIsland {
		runUserStore1Native(t, newUserVariantRun(t, "STORE-1", userVariantStore, userVariantIsland))
		return
	}
	stock := userStore1StockRunFor(t)
	if stock != nil {
		// judged after the shared close, whose findings withhold the qualification
		t.Cleanup(func() { stock.report(t) })
	}
	closing := newCaseClose(t, "STORE-1", nil)
	requireUserSdkFixture(t)
	const binaryEnv = "UR_S5_NATIVE_BINARY"
	urBinary := os.Getenv(binaryEnv)
	if urBinary == "" {
		t.Skip("set " + binaryEnv + " to a paired ur binary for git-remote-ur and git-hook")
	}
	if !filepath.IsAbs(urBinary) {
		t.Fatalf("%s must be an absolute path", binaryEnv)
	}
	func() {
		binary, err := os.Open(urBinary)
		if err != nil {
			t.Fatal(err)
		}
		defer binary.Close()
		digest := sha256.New()
		if _, err := io.Copy(digest, binary); err != nil {
			t.Fatal(err)
		}
		t.Logf("ur binary SHA-256 %x", digest.Sum(nil))
	}()
	gitBinary, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	laptopGit := userStoreLaptopGit(t, gitBinary)
	binDir := t.TempDir()
	for _, name := range []string{"ur", "git-remote-ur"} {
		if err := os.Symlink(urBinary, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join, userStoreSetUpInSeconds)
		defer world.Close()
		defer space.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		origin := newUserStoreEvsOrigin(t, world)
		privacy := origin.privacy
		repoName := privacy.CanaryText("repo name")
		fileName := privacy.CanaryText("file name") + ".txt"
		author := privacy.CanaryText("commit author")
		message := privacy.CanaryText("commit message")
		body := privacy.CanaryText("committed file") + "\n"
		network := userStoreNetwork(ctx, t, world, 3)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		repoId := userStoreCreateRepo(ctx, t, network, phone.app.GetEvs(), repoName)
		userStoreCatchUp(ctx, t, phone)

		coreRepoId, err := sidecar.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		desktopId := network.Clients[1].Sidecar().Identity().SidecarId
		if _, err := network.FileStatement(ctx, network.Owner(), bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: coreRepoId.Bytes(), SidecarId: desktopId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}); err != nil {
			t.Fatalf("authorize the desktop to delete the test refs: %v", err)
		}
		for _, device := range network.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, coreRepoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s cannot open the application's repo: %v", device.Name, err)
			}
		}
		laptop := newUserStoreGitDevice(ctx, t, network.Clients[0], laptopGit, binDir)
		desktop := newUserStoreGitDevice(ctx, t, network.Clients[1], gitBinary, binDir)
		if laptop.label != desktop.label {
			t.Fatal("the two devices received different hosted network labels")
		}
		t.Logf("the laptop runs %s and the desktop %s", laptop.run("--version"), desktop.run("--version"))
		// the app gives the repo its name, which Dana then types in both clones' address
		callback, named := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		phone.app.GetEvs().SetRepoName(repoId, repoName, callback)
		if answer := userStoreAwait(ctx, t, "name the repo in the app", named); answer == nil || !answer.Ok {
			t.Fatalf("name the repo in the app: %+v", answer)
		}
		closing.Screens().Showed("phone", "repo", phone.app.GetEvs().RepoName(repoId))
		closing.Screens().Says("phone", "repo", repoName)
		for _, device := range network.Clients {
			awaitPassiveVaultT3(t, ctx, "the repo's name on "+device.Name, func(context.Context) (bool, error) {
				names, _ := device.Sidecar().StandingRepoNames()
				return names[coreRepoId] == repoName, nil
			})
		}
		url := "ur://" + laptop.label + "/" + repoName
		laptop.run("clone", "--quiet", url, laptop.cloneDir)
		desktop.run("clone", "--quiet", url, desktop.cloneDir)
		laptop.mount(coreRepoId, author)
		desktop.mount(coreRepoId, "Dana")
		initial := laptop.commit(fileName, "original notes\n", "Start the notes")
		laptop.git("push", "origin", "HEAD:refs/heads/main")
		desktop.git("pull", "--ff-only", "origin", "main")
		if head := desktop.git("rev-parse", "HEAD"); head != initial {
			t.Fatalf("the desktop pulled %s, want %s", head, initial)
		}
		effects := closing.Effects()
		effects.Did("commit", initial)
		effects.Did("file version", caseFileVersion(fileName, 1, "laptop"))
		initialFile := userFindRead(ctx, t, phone.app.GetEvs(), repoId, fileName, 0)
		if string(initialFile.Data) != "original notes\n" {
			t.Fatal("the app did not open the first pushed commit's file")
		}

		changes := make(userStoreRepoChanges, 32)
		listen := phone.app.GetEvs().AddRepoChangeListener(repoId, changes)
		defer listen.Close()
		origin.awaitLease(ctx, t, userStoreLease{repoId: repoId.String(), sidecarId: phone.app.GetSidecarId().String()})
		desktopCommit := desktop.commit("desktop.txt", "notes from the desktop\n", "Add desktop notes")
		laptopCommit := laptop.commit(fileName, body, message)
		if got := laptop.git("show", "-s", "--format=%ce", laptopCommit); got != laptop.committerEmail {
			t.Fatalf("the laptop's commit used a different committer: %s", got)
		}
		observed := &userStorePushWatch{path: userStorePushPath(coreRepoId), replies: make(chan userStorePushAck, 1)}
		origin.watch.Store(observed)
		laptop.git("push", "origin", "HEAD:refs/heads/main")
		var ack userStorePushAck
		select {
		case ack = <-observed.replies:
		default:
			t.Fatal("EVS did not acknowledge the Git push")
		}
		hintCtx, cancelHint := context.WithTimeout(ctx, 3*time.Second)
		defer cancelHint()
		var notice userStoreRepoNotice
		for notice.change == nil {
			select {
			case next := <-changes:
				if next.change.RepoId != nil && next.change.RepoId.String() == repoId.String() && next.change.Version == ack.version {
					notice = next
				}
			case <-hintCtx.Done():
				t.Fatalf("the app did not deliver the notified Git update: %v", hintCtx.Err())
			}
		}
		change := notice.change
		file := userFindRead(ctx, t, phone.app.GetEvs(), repoId, fileName, 0)
		writerId := network.Owner().Sidecar().Identity().SidecarId.String()
		if latency := notice.at.Sub(ack.at); latency > 2*time.Second {
			t.Fatalf("the app delivered the Git notification after %v, want at most two seconds", latency)
		}
		if ack.version <= initialFile.CommitVersion ||
			change.Gap || change.PushId == nil || change.SignerSidecarId == nil || change.SignerSidecarId.String() != writerId ||
			change.Version != file.CommitVersion || string(file.Data) != body || file.SignerSidecarId == nil || file.SignerSidecarId.String() != writerId {
			t.Fatal("the app's verified Git notification and file do not identify the laptop's push")
		}
		effects.Did("commit", laptopCommit)
		effects.Did("file version", caseFileVersion(fileName, 2, "laptop"))
		closing.Screens().Showed("phone", "notes", fileName+"\n"+string(file.Data))
		closing.Screens().Says("phone", "notes", fileName, body)

		out, err := desktop.command("-C", desktop.cloneDir, "push", "origin", "HEAD:refs/heads/main").CombinedOutput()
		if err == nil || !(strings.Contains(string(out), "non-fast-forward") || strings.Contains(string(out), "fetch first")) {
			t.Fatalf("the desktop's divergent push did not receive a non-fast-forward refusal: %s (%v)", out, err)
		}
		closing.Screens().Showed("desktop", "divergent push", string(out))
		closing.Screens().SaysError("desktop", "divergent push", "rejected", "git pull")
		desktop.git("fetch", "origin")
		desktop.git("merge", "--no-ff", "--no-edit", "origin/main")
		merged := desktop.git("rev-parse", "HEAD")
		desktop.git("push", "origin", "HEAD:refs/heads/main")
		effects.Did("commit", desktopCommit)
		effects.Did("commit", merged)
		effects.Did("file version", caseFileVersion("desktop.txt", 1, "desktop"))

		desktop.git("push", "origin", "HEAD:refs/heads/draft", "HEAD:refs/tags/snapshot")
		effects.Did("ref", "refs/heads/draft at "+merged)
		effects.Did("ref", "refs/tags/snapshot at "+merged)
		// The publishing daemon already follows these refs. Its Git endpoint
		// replays them from EVS when it advertises them to another process.
		if refs := desktop.git("ls-remote", "origin", "refs/heads/draft", "refs/tags/snapshot"); refs != merged+"\trefs/heads/draft\n"+merged+"\trefs/tags/snapshot" {
			t.Fatalf("the remote does not advertise the pushed branch and tag: %s", refs)
		}
		desktop.git("push", "origin", ":refs/heads/draft", ":refs/tags/snapshot")
		if refs := desktop.git("ls-remote", "origin", "refs/heads/draft", "refs/tags/snapshot"); refs != "" {
			t.Fatalf("the remote still advertises deleted refs: %s", refs)
		}
		effects.Undid("ref", "refs/heads/draft at "+merged)
		effects.Undid("ref", "refs/tags/snapshot at "+merged)
		branch := desktop.git("branch", "--show-current")
		desktop.git("switch", "--quiet", "-c", "try-unregistered")
		desktop.git("-c", "committer.email=another@people.example", "commit", "--quiet", "--allow-empty", "-m", "Unregistered committer")
		out, err = desktop.command("-C", desktop.cloneDir, "push", "origin", "HEAD:refs/heads/unregistered").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "history by others goes in with ur evs import") {
			t.Fatalf("the desktop's push with another committer was not refused at the receive hook: %s (%v)", out, err)
		}
		if refs := desktop.git("ls-remote", "origin", "refs/heads/unregistered"); refs != "" {
			t.Fatalf("the refused branch appeared on the remote: %s", refs)
		}
		effects.Refused("ref", "refs/heads/unregistered at "+desktop.git("rev-parse", "HEAD"))
		effects.Refused("commit", desktop.git("rev-parse", "HEAD"))
		closing.Screens().Showed("desktop", "refused push", string(out))
		closing.Screens().SaysError("desktop", "refused push", "history by others", "ur evs import")
		desktop.git("switch", "--quiet", branch)

		const recoveredPath, recoveredBody = "restart.txt", "saved during the restart\n"
		recovered := desktop.commit(recoveredPath, recoveredBody, "Keep the acknowledged write")
		runCount := world.Block(WorldBlockEvs).RunCount()
		restart := &userStorePushWatch{
			path: userStorePushPath(coreRepoId), replies: make(chan userStorePushAck, 1),
			afterAck: func() error { return world.Restart(WorldBlockEvs) },
		}
		origin.watch.Store(restart)
		out, err = desktop.command("-C", desktop.cloneDir, "push", "origin", "HEAD:refs/heads/main").CombinedOutput()
		if err != nil && !strings.Contains(string(out), "remote outcome pending") {
			t.Fatalf("push across the EVS restart: %s (%v)", out, err)
		}
		var recoveredAck userStorePushAck
		select {
		case recoveredAck = <-restart.replies:
			if recoveredAck.restartError != nil || world.Block(WorldBlockEvs).RunCount() != runCount+1 {
				t.Fatalf("EVS did not restart after committing the Git push: %v", recoveredAck.restartError)
			}
		default:
			t.Fatal("the Git push did not reach the armed post-commit restart")
		}
		laptop.git("pull", "--ff-only", "origin", "main")
		fresh := newUserStoreGitDevice(ctx, t, network.Clients[2], gitBinary, binDir)
		fresh.run("clone", "--quiet", url, fresh.cloneDir)
		for _, device := range []*userStoreGitDevice{laptop, desktop, fresh} {
			if head := device.git("rev-parse", "HEAD"); head != recovered {
				t.Fatalf("after the restart a clone has %s, want recovered commit %s", head, recovered)
			}
			for _, commit := range []string{initial, laptopCommit, desktopCommit, merged} {
				device.git("merge-base", "--is-ancestor", commit, recovered)
			}
			device.git("fsck", "--strict")
		}
		effects.Did("commit", recovered)
		effects.Did("ref", "refs/heads/main at "+recovered)
		effects.Did("file version", caseFileVersion(recoveredPath, 1, "desktop"))
		if stock != nil {
			// Consecutive seeds check the desktop's signed file from three other admitted devices.
			readers := [...]struct {
				name   string
				client *sidecar.EvsClient
			}{
				{"laptop", laptop.evs},
				{"fresh clone", fresh.evs},
				{"SDK phone", phone.app.Core().EvsClient()},
			}
			reader := readers[stock.seed%uint64(len(readers))]
			if reader.client == nil {
				t.Fatalf("the admitted %s has no EVS client", reader.name)
			}
			stock.verifiedCuts = checkUserStore1Availability(ctx, t, world, reader.name, reader.client.Repo(coreRepoId),
				recoveredPath, recoveredBody, uint64(recoveredAck.version), desktopId, stock.chaos)
		}

		laptopId, phoneId := network.Owner().Sidecar().Identity().SidecarId, phone.app.Core().Identity().SidecarId
		names := map[sidecar.Id]string{
			laptopId: "laptop", desktopId: "desktop", network.Clients[2].Sidecar().Identity().SidecarId: "fresh clone", phoneId: "phone",
		}
		effects.Read("commit", func(ctx context.Context) ([]string, error) {
			out, err := fresh.command("-C", fresh.cloneDir, "rev-list", "--all").Output()
			return strings.Fields(string(out)), err
		})
		effects.Read("ref", func(ctx context.Context) ([]string, error) {
			return caseGitRefs(fresh.command("-C", fresh.cloneDir, "ls-remote", "--refs", "origin"))
		})
		effects.Read("file version", func(ctx context.Context) ([]string, error) {
			return caseFileVersions(ctx, fresh.evs.Repo(coreRepoId), names, fileName, "desktop.txt", recoveredPath)
		})
		closing.Screens().Showed("fresh clone", "log", fresh.git("log", "--format=%an%n%s", "HEAD"))
		closing.Screens().Says("fresh clone", "log", author, message, "Keep the acknowledged write")
		closing.Screens().Reads("laptop", "notes", func(ctx context.Context) (string, error) {
			out, err := laptop.command("-C", laptop.cloneDir, "show", "HEAD:"+fileName).Output()
			return string(out), err
		})
		closing.Screens().Says("laptop", "notes", body)
		closing.transferLedger(network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+network.Name, network.Name,
			int64(len("original notes\n")+len(body)+len("notes from the desktop\n")+len(recoveredBody)))
		record := closing.authorityRecord("Dana's network", network.Owner().Follower().Client(), names)
		for range 3 {
			record.Holds("sidecar_admit", "by laptop")
		}
		record.Holds("repo_create", "by phone")
		record.Holds("repo_grant", "by laptop")
		record.Holds("repo_admin", "by laptop")
		closing.finish(ctx, t)
		if stock != nil {
			stock.completed = true
		}
	})
}

type userStore1StockRun struct {
	seed         uint64
	chaos        bool
	verifiedCuts int
	storeFaults  atomic.Int64
	completed    bool
}

func userStore1StockRunFor(t *testing.T) *userStore1StockRun {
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
		t.Fatal("STORE-1 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	return &userStore1StockRun{seed: seed, chaos: chaos == "1"}
}

func (self *userStore1StockRun) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	if storeFaults := self.storeFaults.Load(); !self.completed || self.verifiedCuts != wantCuts || storeFaults != 0 {
		t.Fatalf("STORE-1 finished=%t, verified %d additional EVS cuts (want %d), and observed %d store fault plans",
			self.completed, self.verifiedCuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"STORE-1","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.verifiedCuts)
}

// A fresh authorized read exercises the same signed file before and after a
// service outage separate from the restart while Git is waiting for its reply.
func checkUserStore1Availability(ctx context.Context, t testing.TB, world *World, reader string, repo *sidecar.EvsRepo,
	path, body string, commitVersion uint64, signer sidecar.Id, chaos bool) int {
	t.Helper()
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		info, err := repo.ReadHead(window, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content)
		return info, content.String(), err
	}
	checkSigned := func() *sidecar.EvsFileInfo {
		t.Helper()
		info, content, err := read()
		if err != nil || info == nil || info.Path != path || info.Version == 0 ||
			info.RefId == (sidecar.Id{}) || info.PushId == (sidecar.Id{}) ||
			info.HeadVersion != commitVersion || info.CommitVersion != commitVersion ||
			info.SignerSidecarId != signer || content != body {
			t.Fatalf("the admitted %s did not verify the desktop's acknowledged signed file at commit %d: %v",
				reader, commitVersion, err)
		}
		return info
	}
	before := checkSigned()
	t.Logf("STORE-1 %s verified the desktop's signed file at commit %d", reader, commitVersion)
	if !chaos {
		return 0
	}
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private hosted EVS block: %v", err)
	}
	info, content, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if info != nil || content != "" || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("the admitted %s did not see a retryable EVS 503 with zero file bytes: %v", reader, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatal("the private hosted EVS block did not stay stopped through the authorized read")
	}
	t.Logf("STORE-1 %s observed the hosted EVS 503 with zero bytes", reader)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private hosted EVS block: %v", err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatal("the private hosted EVS block did not start exactly one new run")
	}
	after := checkSigned()
	if after.RefId != before.RefId || after.Version != before.Version || after.PushId != before.PushId {
		t.Fatalf("the admitted %s did not recover the original signed ref, path version and push", reader)
	}
	t.Logf("STORE-1 %s recovered the same signed file at commit %d", reader, commitVersion)
	return 1
}

// STORE-2's hosted app path. Two app devices save files, keep the second draft
// after a same-path refusal, and restore an older signed version.
func TestE2eUserStore2(t *testing.T) {
	if os.Getenv("SIDECAR_E2E_VARIANT") == userVariantStore {
		runUserStore2Folder(t, newUserVariantRun(t, "STORE-2", userVariantStore))
		return
	}
	requireUserSdkFixture(t)
	stock := userStore2StockRunFor(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := newCaseClose(t, "STORE-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		origin := newUserStoreEvsOrigin(t, world)
		network := userStoreNetwork(ctx, t, world, 1)
		laptop := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer laptop.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), laptop.app)
		desktop := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer desktop.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), desktop.app)
		writer, reader := laptop.app.GetEvs(), desktop.app.GetEvs()
		repoId := userStoreCreateRepo(ctx, t, network, writer, "Shared notes")
		userStoreCatchUp(ctx, t, laptop)
		userStoreCatchUp(ctx, t, desktop)

		write := func(evs *sdk.SidecarEvs, path, body string) int64 {
			t.Helper()
			callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
			evs.Write(repoId, path, []byte(body), "on", callback)
			return userStoreWrittenVersion(t, path, userStoreAwait(ctx, t, "save "+path, result))
		}
		const shared = "notes/outline.txt"
		const original = "Original outline\n"
		laptopId, desktopId := laptop.app.GetSidecarId().String(), desktop.app.GetSidecarId().String()
		originalVersion := write(writer, shared, original)
		if file := userStoreAwaitPathVersion(ctx, t, reader, repoId, shared, originalVersion); string(file.Data) != original || file.Version != originalVersion {
			t.Fatal("the desktop did not start with the acknowledged version of the shared outline")
		}

		coreRepoId, err := sidecar.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		laptopWrite := userStoreFileWrite{evs: writer, sidecarId: laptopId, path: "notes/laptop.txt", body: "Laptop notes\n"}
		desktopWrite := userStoreFileWrite{evs: reader, sidecarId: desktopId, path: "notes/desktop.txt", body: "Desktop notes\n"}
		laptopResult, desktopResult := origin.raceWrites(ctx, t, repoId, laptopWrite, desktopWrite)
		laptopVersion := userStoreWrittenVersion(t, laptopWrite.path, laptopResult)
		desktopVersion := userStoreWrittenVersion(t, desktopWrite.path, desktopResult)
		verifyDisjoint := func(reader *sdk.SidecarEvs, write userStoreFileWrite, version int64) *sdk.SidecarBytes {
			t.Helper()
			file := userStoreAwaitPathVersion(ctx, t, reader, repoId, write.path, version)
			if string(file.Data) != write.body || file.Version != version || file.SignerSidecarId == nil || file.SignerSidecarId.String() != write.sidecarId {
				t.Fatalf("the other device did not retain the exact signed version of %s", write.path)
			}
			return file
		}
		laptopNotes := verifyDisjoint(reader, laptopWrite, laptopVersion)
		verifyDisjoint(writer, desktopWrite, desktopVersion)
		t.Log("STORE-2 both devices verified the other device's signed disjoint write")
		stock.checkFile(ctx, t, world, userStore2DisjointWrite, "desktop", desktop.app.Core(), repoId, laptopWrite.path, laptopNotes)

		laptopWrite.path, desktopWrite.path = shared, shared
		laptopResult, desktopResult = origin.raceWrites(ctx, t, repoId, laptopWrite, desktopWrite)
		winning, accepted, losing, refused := laptopWrite, laptopResult, desktopWrite, desktopResult
		winningDevice, winningCore := "laptop", laptop.app.Core()
		if desktopResult.Ok {
			winning, accepted, losing, refused = desktopWrite, desktopResult, laptopWrite, laptopResult
			winningDevice, winningCore = "desktop", desktop.app.Core()
		}
		if laptopResult.Ok == desktopResult.Ok || refused.Code != "EVS_PATH_CONFLICT" {
			t.Fatalf("the same-file race returned laptop %+v and desktop %+v", laptopResult, desktopResult)
		}
		winningVersion := userStoreWrittenVersion(t, shared, accepted)
		const keptPath = "notes/outline-conflict.txt"
		keptVersion := write(losing.evs, keptPath, losing.body)
		kept := userStoreAwaitPathVersion(ctx, t, winning.evs, repoId, keptPath, keptVersion)
		if string(kept.Data) != losing.body || kept.Version != keptVersion || kept.SignerSidecarId == nil || kept.SignerSidecarId.String() != losing.sidecarId {
			t.Fatal("keeping the conflicted draft did not save the losing device's bytes and signer")
		}
		t.Log("STORE-2 the losing device's signed conflict copy survived the same-path refusal")
		stock.checkFile(ctx, t, world, userStore2ConflictCopy, winningDevice, winningCore, repoId, keptPath, kept)
		callback, result := connect.NewBlockingApiCallback[*sdk.SidecarHistory](ctx)
		reader.History(repoId, shared, callback)
		history := userStoreAwait(ctx, t, "read outline history", result)
		if history == nil || !history.Ok || history.Versions == nil || history.Versions.Len() != 2 {
			t.Fatalf("the app's outline history does not contain two versions: %+v", history)
		}
		newest, oldest := history.Versions.Get(0), history.Versions.Get(1)
		if newest.Version != winningVersion || newest.Version <= oldest.Version || newest.State != "kept" || newest.TimeMillis < oldest.TimeMillis ||
			newest.SignerSidecarId == nil || newest.SignerSidecarId.String() != winning.sidecarId ||
			oldest.Version != originalVersion || oldest.State != "kept" || oldest.TimeMillis == 0 ||
			oldest.SignerSidecarId == nil || oldest.SignerSidecarId.String() != laptopId {
			t.Fatalf("the app's signed history rows do not match the edits: %+v, %+v", newest, oldest)
		}
		previous := userFindRead(ctx, t, reader, repoId, shared, oldest.Version)
		if string(previous.Data) != original || previous.TimeMillis != oldest.TimeMillis || previous.CommitVersion != oldest.CommitVersion {
			t.Fatal("the historical file did not match its first signed version")
		}
		restoredVersion := write(reader, shared, string(previous.Data))
		restored := userStoreAwaitPathVersion(ctx, t, writer, repoId, shared, restoredVersion)
		if string(restored.Data) != original || restored.Version != restoredVersion || restored.Version <= winningVersion || restored.SignerSidecarId == nil || restored.SignerSidecarId.String() != desktopId {
			t.Fatal("the original bytes were not restored as a new version on both devices")
		}
		if file := userFindRead(ctx, t, writer, repoId, shared, newest.Version); string(file.Data) != winning.body {
			t.Fatal("restoring the first version discarded the second version")
		}
		t.Log("STORE-2 the signed history, restored outline and previous winning version verified")
		stock.checkFile(ctx, t, world, userStore2RestoredOutline, "laptop", laptop.app.Core(), repoId, shared, restored)

		capture := world.T3().Net().Capture()
		for _, body := range []string{original, laptopWrite.body, desktopWrite.body} {
			closing.Plant(capture, "draft", body)
		}
		screens := closing.Screens()
		screens.Showed("laptop", "outline", string(restored.Data))
		screens.Says("laptop", "outline", original)
		screens.Showed("laptop", "conflict copies", string(userFindRead(ctx, t, writer, repoId, keptPath, 0).Data)+
			string(userFindRead(ctx, t, writer, repoId, shared, newest.Version).Data))
		screens.Says("laptop", "conflict copies", laptopWrite.body, desktopWrite.body)
		losingDevice := "desktop"
		if winningDevice == "desktop" {
			losingDevice = "laptop"
		}
		// the app words the next step from the code: the core only names the refusal
		screens.Showed(losingDevice, "refused save", refused.Code+" "+refused.Message)
		screens.Says(losingDevice, "refused save", "EVS_PATH_CONFLICT")
		files := laptop.app.Core().EvsClient().Repo(coreRepoId)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.app.Core().ConfigFollower().Client(),
			deviceNames: map[sidecar.Id]string{
				network.Owner().Sidecar().Identity().SidecarId: "first device",
				laptop.app.Core().Identity().SidecarId:         "laptop", desktop.app.Core().Identity().SidecarId: "desktop",
			},
			files: []*caseRepoFile{
				{repo: files, path: "notes/laptop.txt", versions: []*caseFileWrite{{"laptop", len(laptopWrite.body)}}},
				{repo: files, path: "notes/desktop.txt", versions: []*caseFileWrite{{"desktop", len(desktopWrite.body)}}},
				{repo: files, path: shared, versions: []*caseFileWrite{{"laptop", len(original)}, {winningDevice, len(winning.body)}, {"desktop", len(original)}}},
				{repo: files, path: keptPath, versions: []*caseFileWrite{{losingDevice, len(losing.body)}}},
			},
			statements: []string{
				"sidecar_admit by first device", "sidecar_admit by first device", "repo_create by laptop", "repo_grant by first device",
			},
		})
		closing.finish(ctx, t)
		if stock != nil {
			stock.complete(t, world)
		}
	})
}

const (
	userStore2DisjointWrite   = "disjoint write"
	userStore2ConflictCopy    = "conflict copy"
	userStore2RestoredOutline = "restored outline"
)

// One point in the normal two-device flow gets an extra read in each stock run.
type userStore2StockRun struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	cuts       int
	completed  bool
}

func userStore2StockRunFor(t *testing.T) *userStore2StockRun {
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
		t.Fatal("STORE-2 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{userStore2DisjointWrite, userStore2ConflictCopy, userStore2RestoredOutline}
	return &userStore2StockRun{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// Reopen the exact version through the same admitted device's verified EVS reader.
func (self *userStore2StockRun) checkFile(ctx context.Context, t testing.TB, world *World, checkpoint, device string,
	reader *sidecar.Sidecar, repoId *sdk.Id, path string, file *sdk.SidecarBytes) {
	t.Helper()
	if self == nil || self.checkpoint != checkpoint {
		return
	}
	identity := reader.Identity()
	client := reader.EvsClient()
	if identity == nil || !reader.Admitted() || client == nil || file == nil || !file.Ok || file.Version <= 0 ||
		file.CommitVersion <= 0 || file.TimeMillis <= 0 || file.SignerSidecarId == nil || identity.SidecarId.String() == file.SignerSidecarId.String() {
		t.Fatalf("the admitted %s has no signed %s from the other device", device, checkpoint)
	}
	id, err := sidecar.ParseId(repoId.String())
	if err != nil {
		t.Fatalf("parse the existing shared repo id: %v", err)
	}
	repo := client.Repo(id)
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		info, err := repo.ReadVersion(window, &sidecar.EvsReadArgs{
			Path: path, Version: uint64(file.Version), Fresh: true, MaxByteCount: int64(len(file.Data)),
		}, &content)
		return info, content.Bytes(), err
	}
	checkSigned := func() *sidecar.EvsFileInfo {
		t.Helper()
		info, content, err := read()
		if err != nil || info == nil || info.Path != path || info.RefId == (sidecar.Id{}) || info.PushId == (sidecar.Id{}) ||
			info.Version != uint64(file.Version) || info.CommitVersion != uint64(file.CommitVersion) ||
			info.Time.UnixMilli() != file.TimeMillis || info.SignerSidecarId.String() != file.SignerSidecarId.String() || !bytes.Equal(content, file.Data) {
			t.Fatalf("the admitted %s did not verify the same signed %s at version %d, commit %d: %v",
				device, checkpoint, file.Version, file.CommitVersion, err)
		}
		return info
	}
	before := checkSigned()
	self.verified = true
	t.Logf("STORE-2 %s verified the signed %s at version %d, commit %d", device, checkpoint, file.Version, file.CommitVersion)
	if !self.chaos {
		return
	}
	evs := world.Block(WorldBlockEvs)
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the private hosted EVS block: %v", err)
	}
	info, content, err := read()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(content) != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("the admitted %s did not see a retryable EVS 503 with zero bytes for the %s: %v", device, checkpoint, err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatal("the private hosted EVS block did not stay stopped through the admitted device's read")
	}
	t.Logf("STORE-2 %s observed a retryable EVS 503 with zero bytes for the %s", device, checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the private hosted EVS block: %v", err)
	}
	if evs.RunCount() != runs+1 {
		t.Fatal("the private hosted EVS block did not start exactly one new run")
	}
	after := checkSigned()
	if after.RefId != before.RefId || after.PushId != before.PushId {
		t.Fatalf("the admitted %s did not recover the original ref and signed push for the %s", device, checkpoint)
	}
	self.cuts++
	t.Logf("STORE-2 %s recovered the same signed %s at version %d, commit %d", device, checkpoint, file.Version, file.CommitVersion)
}

// Check the actual fixture runs after the normal signed history verifies.
func (self *userStore2StockRun) complete(t testing.TB, world *World) {
	t.Helper()
	evsRuns := world.Block(WorldBlockEvs).RunCount()
	gkmRuns := world.Block(WorldBlockGkm).RunCount()
	if evsRuns != 1+self.cuts || gkmRuns != 1 {
		t.Fatalf("STORE-2 ran EVS %d times for %d added outages and GKM %d times", evsRuns, self.cuts, gkmRuns)
	}
	self.completed = true
}

// Record cadence qualification after the fixture and devices are closed.
func (self *userStore2StockRun) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	if !self.completed || !self.verified || self.cuts != wantCuts {
		t.Fatalf("STORE-2 finished=%t, verified %s=%t and recovered %d added outages (want %d)",
			self.completed, self.checkpoint, self.verified, self.cuts, wantCuts)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"STORE-2","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, self.cuts)
}

// Dana already has a paid network at the start of both scenarios.
func userStoreNetwork(ctx context.Context, t testing.TB, world *World, devices int, adjust ...func(*sidecar.SidecarSettings)) *WorldNetwork {
	t.Helper()
	network, err := world.AddNetwork(ctx, "dana", devices, func(_ string, settings *sidecar.SidecarSettings) {
		settings.UserRoot = userStoreLabelRoot
		for _, change := range adjust {
			change(settings)
		}
	})
	if err != nil {
		t.Fatalf("open Dana's existing network: %v", err)
	}
	if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
		t.Fatalf("prepare Dana's hosted plan: %v", err)
	}
	return network
}

// A hosted network's config takes one base a minute (§20.4's config_bases_per_min). A case stands Dana's network seconds
// before she names her repo, which writes a base as standing it did, so its world takes them that close together.
func userStoreSetUpInSeconds(settings *WorldSettings) {
	settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
	settings.ProSidecarLimits["config_bases_per_min"] = 6000
}

// The app creates the repo and its owner shares write access with Dana's devices.
func userStoreCreateRepo(ctx context.Context, t testing.TB, network *WorldNetwork, evs *sdk.SidecarEvs, name string) *sdk.Id {
	t.Helper()
	if evs == nil {
		t.Fatal("the app did not expose the EVS view")
	}
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	evs.CreateRepo("general", name, false, callback)
	answer := userStoreAwait(ctx, t, "create repo in the app", result)
	if answer == nil || !answer.Ok {
		t.Fatalf("create repo in the app: %+v", answer)
	}
	repoId, err := sidecar.ParseId(answer.Value)
	if err != nil {
		t.Fatalf("the app returned an invalid repo ID: %v", err)
	}
	if _, err := network.Grant(ctx, network.Owner(), repoId, network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
		t.Fatalf("share the app's repo with Dana's devices: %v", err)
	}
	boundId, err := sdk.ParseId(answer.Value)
	if err != nil {
		t.Fatal(err)
	}
	return boundId
}

// Observe the sharing grant through the app's verified config follower.
func userStoreCatchUp(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	if err := phone.app.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
		t.Fatalf("verify the app's repo grant: %v", err)
	}
}

// Each SDK operation must deliver a terminal reply within the scenario bound.
func userStoreAwait[R any](ctx context.Context, t testing.TB, phase string, result <-chan connect.ApiCallbackResult[R]) R {
	t.Helper()
	select {
	case answer := <-result:
		if answer.Error != nil {
			t.Fatalf("%s: %v", phase, answer.Error)
		}
		return answer.Result
	case <-ctx.Done():
		t.Fatalf("%s: %v", phase, ctx.Err())
		var zero R
		return zero
	}
}

// The app acknowledges a positive path version for each successful write.
func userStoreWrittenVersion(t testing.TB, path string, result *sdk.SidecarResult) int64 {
	t.Helper()
	if result == nil || !result.Ok {
		t.Fatalf("write %s returned %+v", path, result)
	}
	version, err := strconv.ParseInt(result.Value, 10, 64)
	if err != nil || version <= 0 {
		t.Fatalf("write %s acknowledged invalid path version %q", path, result.Value)
	}
	return version
}

func userStoreAwaitPathVersion(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repoId *sdk.Id, path string, version int64) *sdk.SidecarBytes {
	t.Helper()
	return userStoreAwaitHead(ctx, t, evs, repoId, path, version, func(file *sdk.SidecarBytes) int64 { return file.Version })
}

// A peer can still read the previous cached head after EVS acknowledges a
// push. Wait for the exact version through the app's normal head read.
func userStoreAwaitHead(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repoId *sdk.Id, path string, version int64, versionOf func(*sdk.SidecarBytes) int64) *sdk.SidecarBytes {
	t.Helper()
	var file *sdk.SidecarBytes
	var staleCount int
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the peer's SDK read of %s at acknowledged version %d", path, version), func(ctx context.Context) (bool, error) {
		callback, result := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
		evs.ReadHead(repoId, path, callback)
		file = userStoreAwait(ctx, t, "read "+path, result)
		if file == nil {
			return false, fmt.Errorf("read %s returned no file", path)
		}
		if !file.Ok && file.Code != "EVS_NOT_FOUND" {
			return false, fmt.Errorf("read %s: %s (%s)", path, file.Message, file.Code)
		}
		readVersion := versionOf(file)
		if !file.Ok || readVersion < version {
			staleCount++
			return false, nil
		}
		if readVersion > version {
			return false, fmt.Errorf("read %s returned version %d, want %d", path, readVersion, version)
		}
		return true, nil
	})
	if staleCount != 0 {
		t.Logf("the peer's SDK read %s at version %d after %d older or absent replies", path, version, staleCount)
	}
	return file
}

// An app listener delivers without blocking the SDK's delivery worker.
type userStoreRepoChanges chan userStoreRepoNotice

// The delivered app change and its local arrival time.
type userStoreRepoNotice struct {
	change *sdk.SidecarRepoChange
	at     time.Time
}

// Queue the received app event for the assertions.
func (self userStoreRepoChanges) RepoChanged(change *sdk.SidecarRepoChange) {
	select {
	case self <- userStoreRepoNotice{change: change, at: time.Now()}:
	default:
	}
}

// Records a registered subscription without issuing one for the app.
type userStoreLease struct {
	repoId    string
	sidecarId string
}

// Two public SDK calls can be parked at the real EVS origin before either
// reaches the handler. This makes the concurrent-write case reproducible.
type userStoreEvsOrigin struct {
	lb      http.Handler
	privacy *sidecartest.PrivacyCapture
	leased  chan userStoreLease
	gate    atomic.Pointer[userStoreWriteGate]
	watch   atomic.Pointer[userStorePushWatch]
	hints   atomic.Pointer[userStoreHintLog]
}

// Add observation to the existing route without replacing the hosted service.
func newUserStoreEvsOrigin(t testing.TB, world *World) *userStoreEvsOrigin {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	privacy, lb := sidecartest.NewPrivacyCapture(), http.Handler(&worldLb{block: block})
	if world.settings.CaseClose != nil {
		// the world already keeps every block's traffic, and its close scans it for the canaries planted here
		privacy = world.T3().Net().Capture()
	} else {
		lb = privacy.WrapHandler("evs", lb)
	}
	origin := &userStoreEvsOrigin{lb: lb, privacy: privacy, leased: make(chan userStoreLease, 32)}
	api := world.T3().Api()
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, origin); err != nil {
		t.Fatal(err)
	}
	return origin
}

// Pass service traffic through unchanged, with an optional two-writer barrier
// for the repo being edited and observation of a successful listener lease.
func (self *userStoreEvsOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if gate := self.gate.Load(); gate != nil && r.URL.Path == gate.path {
			var signer string
			claims := evsConcurrencyBearerClaims(r)
			if claims != nil {
				signer = claims.SidecarId
			}
			if !gate.park(r.Context(), signer) {
				return
			}
		}
		if r.URL.Path == "/evs/v1/subscriptions" {
			self.serveLease(w, r)
			return
		}
		if watch := self.watch.Load(); watch != nil && r.URL.Path == watch.path {
			self.serveWatchedPush(w, r, watch)
			return
		}
		if hints := self.hints.Load(); hints != nil && r.URL.Path == hints.path {
			hints.serve(self.lb, w, r)
			return
		}
	}
	self.lb.ServeHTTP(w, r)
}

// The repo's real EVS push route.
func userStorePushPath(repoId sidecar.Id) string {
	return "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/push"
}

// Observe the first successful push reply on the chosen route.
type userStorePushWatch struct {
	path    string
	replies chan userStorePushAck
	// Interrupts a successful push after EVS commits it and before Git gets the answer.
	afterAck func() error
}

// The ref version and time when the EVS service returned success.
type userStorePushAck struct {
	version      int64
	at           time.Time
	restartError error
}

// Timestamp the acknowledgement at the service before forwarding it to Git.
func (self *userStoreEvsOrigin) serveWatchedPush(w http.ResponseWriter, r *http.Request, watch *userStorePushWatch) {
	recorder := httptest.NewRecorder()
	self.lb.ServeHTTP(recorder, r)
	acknowledged := time.Now()
	answer := &protocol.EvsPushReply{}
	if recorder.Code == http.StatusOK && proto.Unmarshal(recorder.Body.Bytes(), answer) == nil && answer.GetVersion() > 0 && self.watch.CompareAndSwap(watch, nil) {
		ack := userStorePushAck{version: int64(answer.GetVersion()), at: acknowledged}
		if watch.afterAck != nil {
			ack.restartError = watch.afterAck()
			watch.replies <- ack
			http.Error(w, "the EVS service restarted", http.StatusBadGateway)
			return
		}
		watch.replies <- ack
	}
	for name, values := range recorder.Header() {
		w.Header()[name] = values
	}
	w.WriteHeader(recorder.Code)
	w.Write(recorder.Body.Bytes())
}

// Observe a successful whole-repo lease from the app at the HTTP boundary.
func (self *userStoreEvsOrigin) serveLease(w http.ResponseWriter, r *http.Request) {
	var body bytes.Buffer
	r.Body = struct {
		io.Reader
		io.Closer
	}{Reader: io.TeeReader(r.Body, &body), Closer: r.Body}
	status := &evsConcurrencyStatusWriter{ResponseWriter: w}
	self.lb.ServeHTTP(status, r)
	if status.status != http.StatusOK {
		return
	}
	request := &protocol.EvsSubscriptionRequest{}
	if proto.Unmarshal(body.Bytes(), request) != nil || len(request.GetRefId()) != 0 {
		return
	}
	repoId, err := sidecar.IdFromBytes(request.GetRepoId())
	claims := evsConcurrencyBearerClaims(r)
	if err == nil && claims != nil {
		select {
		case self.leased <- userStoreLease{repoId: repoId.String(), sidecarId: claims.SidecarId}:
		default:
		}
	}
}

// Wait for EVS to acknowledge the lease created by the SDK listener.
func (self *userStoreEvsOrigin) awaitLease(ctx context.Context, t testing.TB, want userStoreLease) {
	t.Helper()
	leaseCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		select {
		case leased := <-self.leased:
			if leased == want {
				return
			}
		case <-leaseCtx.Done():
			t.Fatalf("EVS did not register the app's repo listener: %v", leaseCtx.Err())
		}
	}
}

// Keep every matching push parked until both expected SDK writers have a request waiting.
type userStoreWriteGate struct {
	path    string
	writers [2]string
	changed chan struct{}
	release chan struct{}

	mutex    sync.Mutex
	observed userStoreWriteGateState
}

type userStoreWriteGateState struct {
	matched    int
	parsed     int
	unexpected int
	canceled   int
	writers    [2]userStoreWriterCounts
}

type userStoreWriterCounts struct {
	arrived  int
	parked   int
	canceled int
}

func newUserStoreWriteGate(path, first, second string) *userStoreWriteGate {
	return &userStoreWriteGate{
		path: path, writers: [2]string{first, second},
		changed: make(chan struct{}, 1), release: make(chan struct{}),
	}
}

// A bearer identifies the writer for the fixture barrier only. EVS still authorizes
// the request and verifies its signed push after release.
func (self *userStoreWriteGate) park(ctx context.Context, signer string) bool {
	self.mutex.Lock()
	state := &self.observed
	state.matched++
	if signer != "" {
		state.parsed++
	}
	var writer *userStoreWriterCounts
	switch signer {
	case self.writers[0]:
		writer = &state.writers[0]
	case self.writers[1]:
		writer = &state.writers[1]
	case "":
	default:
		state.unexpected++
	}
	parked := writer != nil && ctx.Err() == nil
	if writer != nil {
		writer.arrived++
	}
	if parked {
		writer.parked++
	}
	self.mutex.Unlock()
	self.notify()
	select {
	case <-self.release:
	case <-ctx.Done():
	}
	canceled := ctx.Err() != nil
	self.mutex.Lock()
	if parked {
		writer.parked--
	}
	if canceled {
		state.canceled++
		if writer != nil {
			writer.canceled++
		}
	}
	self.mutex.Unlock()
	if canceled {
		self.notify()
	}
	return !canceled
}

// The waiter takes a fresh snapshot after each coalesced notification.
func (self *userStoreWriteGate) notify() {
	select {
	case self.changed <- struct{}{}:
	default:
	}
}

func (self *userStoreWriteGate) observation() userStoreWriteGateState {
	self.mutex.Lock()
	defer self.mutex.Unlock()
	return self.observed
}

func (self userStoreWriteGateState) ready() bool {
	return self.writers[0].parked > 0 && self.writers[1].parked > 0
}

// Report request counts without printing sidecar IDs, bearer data or file content.
func (self userStoreWriteGateState) String() string {
	first, second := self.writers[0], self.writers[1]
	distinct := 0
	for _, writer := range self.writers {
		if writer.arrived > 0 {
			distinct++
		}
	}
	return fmt.Sprintf("matched=%d parsed=%d unparsed=%d unexpected=%d distinct=%d repeats=%d canceled=%d "+
		"first-arrived=%d first-parked=%d first-canceled=%d second-arrived=%d second-parked=%d second-canceled=%d",
		self.matched, self.parsed, self.matched-self.parsed, self.unexpected, distinct, first.arrived+second.arrived-distinct,
		self.canceled, first.arrived, first.parked, first.canceled, second.arrived, second.parked, second.canceled)
}

// Repeated, unparsed, unrelated and canceled arrivals leave the other writer's place open.
func TestUserStoreWriteGateDistinctWriters(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstCtx, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	gate := newUserStoreWriteGate("/push", "first", "second")
	arrive := func(ctx context.Context, signer string) <-chan bool {
		done := make(chan bool, 1)
		go func() { done <- gate.park(ctx, signer) }()
		return done
	}
	wait := func(matched, canceled int) userStoreWriteGateState {
		t.Helper()
		for {
			observed := gate.observation()
			if observed.matched == matched && observed.canceled == canceled {
				return observed
			}
			select {
			case <-gate.changed:
			case <-ctx.Done():
				t.Fatalf("expected %d arrivals and %d cancels, got %s", matched, canceled, observed)
			}
		}
	}
	forwards := func(done <-chan bool) bool {
		t.Helper()
		select {
		case forward := <-done:
			return forward
		case <-ctx.Done():
			t.Fatal("the write gate did not release or cancel the request")
			return false
		}
	}
	first := arrive(firstCtx, "first")
	repeated := arrive(firstCtx, "first")
	unparsed := arrive(ctx, "")
	unrelated := arrive(ctx, "other")
	if observed := wait(4, 0); observed.ready() || observed.writers[0].parked != 2 || observed.parsed != 3 || observed.unexpected != 1 {
		t.Fatalf("the first writer and unrecognized requests occupied both places: %s", observed)
	}
	cancelFirst()
	if forwards(first) || forwards(repeated) {
		t.Fatal("a canceled request was forwarded")
	}
	second := arrive(ctx, "second")
	if observed := wait(5, 2); observed.ready() || observed.writers[0].parked != 0 || observed.writers[0].canceled != 2 {
		t.Fatalf("a canceled writer still satisfied the barrier: %s", observed)
	}
	replacement := arrive(ctx, "first")
	if observed := wait(6, 2); !observed.ready() || observed.writers[0].arrived != 3 || observed.writers[1].arrived != 1 {
		t.Fatalf("one live request from each device did not satisfy the barrier: %s", observed)
	}
	close(gate.release)
	for _, done := range []<-chan bool{replacement, second, unparsed, unrelated} {
		if !forwards(done) {
			t.Fatal("an uncanceled request did not continue to EVS after release")
		}
	}
}

// The first write request of one SDK device in a concurrent pair.
type userStoreFileWrite struct {
	evs       *sdk.SidecarEvs
	sidecarId string
	path      string
	body      string
}

// Prove both devices sent signed pushes before allowing either to commit.
func (self *userStoreEvsOrigin) raceWrites(ctx context.Context, t testing.TB, repoId *sdk.Id, first, second userStoreFileWrite) (*sdk.SidecarResult, *sdk.SidecarResult) {
	t.Helper()
	coreId, err := sidecar.ParseId(repoId.String())
	if err != nil {
		t.Fatal(err)
	}
	if first.sidecarId == "" || second.sidecarId == "" || first.sidecarId == second.sidecarId {
		t.Fatal("an EVS push race requires two distinct SDK writers")
	}
	gate := newUserStoreWriteGate(userStorePushPath(coreId), first.sidecarId, second.sidecarId)
	self.gate.Store(gate)
	release := func() {
		if self.gate.CompareAndSwap(gate, nil) {
			close(gate.release)
		}
	}
	defer release()
	firstCallback, firstResult := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	secondCallback, secondResult := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
	first.evs.Write(repoId, first.path, []byte(first.body), "on", firstCallback)
	second.evs.Write(repoId, second.path, []byte(second.body), "on", secondCallback)
	observation := time.NewTimer(20 * time.Second)
	defer observation.Stop()
	for {
		observed := gate.observation()
		if observed.ready() {
			t.Logf("EVS parked one push from each SDK writer (%s)", observed)
			release()
			break
		}
		select {
		case <-gate.changed:
		case answer := <-firstResult:
			t.Fatalf("the first app completed before both concurrent pushes reached EVS: %+v (%v), %s", answer.Result, answer.Error, gate.observation())
		case answer := <-secondResult:
			t.Fatalf("the second app completed before both concurrent pushes reached EVS: %+v (%v), %s", answer.Result, answer.Error, gate.observation())
		case <-observation.C:
			t.Logf("EVS write barrier after 20s (%s)", gate.observation())
		case <-ctx.Done():
			t.Fatalf("the concurrent pushes did not both reach EVS before the journey deadline: %v, %s", ctx.Err(), gate.observation())
		}
	}
	firstAnswer := userStoreAwait(ctx, t, "save the first concurrent draft", firstResult)
	secondAnswer := userStoreAwait(ctx, t, "save the second concurrent draft", secondResult)
	if firstAnswer == nil || secondAnswer == nil {
		t.Fatal("a concurrent write returned no app response")
	}
	return firstAnswer, secondAnswer
}

// A stock Git process and a daemon composition on one enrolled device.
type userStoreGitDevice struct {
	t              testing.TB
	ctx            context.Context
	gitBinary      string
	environment    []string
	evs            *sidecar.EvsClient
	daemon         *sidecar.Daemon
	daemonDone     <-chan struct{}
	label          string
	cloneDir       string
	committerEmail string
}

const userStoreLabelRoot = "storage.example"

// Wire the daemon's production Git mode, mount registry and receive hooks to
// the device's real EVS client. Each device has its own state and socket.
func newUserStoreGitDevice(ctx context.Context, t testing.TB, device *sidecart3.T3Device, gitBinary, binDir string) *userStoreGitDevice {
	t.Helper()
	state, err := os.MkdirTemp("", "ur-store-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(state) })
	return openUserStoreGitDevice(ctx, t, device, gitBinary, binDir, state)
}

// Wire a new daemon to its own Git state, which a scheduled kill can reopen.
func openUserStoreGitDevice(ctx context.Context, t testing.TB, device *sidecart3.T3Device, gitBinary, binDir, state string) *userStoreGitDevice {
	t.Helper()
	return openUserStoreGitDeviceNamed(ctx, t, device, gitBinary, binDir, state, userStoreDeviceLabel(ctx, t, device))
}

// The same in a world that gives its networks no label, whose repos an address names by the network's id: label is then "".
func openUserStoreGitDeviceNamed(ctx context.Context, t testing.TB, device *sidecart3.T3Device, gitBinary, binDir, state, label string) *userStoreGitDevice {
	t.Helper()
	const instance = "store"
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: instance, StateDirectory: state, SocketPath: filepath.Join(state, "ur", instance+".sock"),
		Home: state, Local: sidecar.DefaultSidecarSettings().LocalSettings, Version: sidecar.Version, LabelRoot: userStoreLabelRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = daemon.Run()
	}()
	t.Cleanup(func() {
		daemon.Close()
		<-done
		if runErr != nil {
			t.Errorf("stop the Git daemon: %v", runErr)
		}
	})
	if err := daemon.AddSidecar(device.Sidecar().Identity().NetworkId, device.Sidecar()); err != nil {
		t.Fatal(err)
	}
	git := serveUserStoreGit(ctx, t, device, daemon, gitBinary, binDir, state, []string{"UR_INSTANCE=" + instance, "XDG_RUNTIME_DIR=" + state})
	git.daemonDone, git.label = done, label
	return git
}

// The device's git over a daemon that has its Sidecar, whose commands find the daemon by environment.
func serveUserStoreGit(ctx context.Context, t testing.TB, device *sidecart3.T3Device, daemon *sidecar.Daemon, gitBinary, binDir, state string,
	environment []string) *userStoreGitDevice {
	t.Helper()
	client, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	runner, err := sidecar.NewEvsGitRunner(ctx, gitBinary, state, sidecar.DefaultEvsSettings(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mounts, err := sidecar.NewEvsMounts(client, state, runner)
	if err != nil {
		t.Fatal(err)
	}
	mounts.SetOwnClients(device.Sidecar().ClientIds)
	if err := mounts.SetHookCommand([]string{filepath.Join(binDir, "ur"), "git-hook"}, environment); err != nil {
		t.Fatal(err)
	}
	if err := daemon.RegisterMode(sidecar.DaemonModeGit, sidecar.NewDaemonGitMode(daemon, client.ServeGit)); err != nil {
		t.Fatal(err)
	}
	if err := daemon.RegisterMode(sidecar.DaemonModeGitHook, func(ctx context.Context, hello *sidecar.DaemonHello, stream io.ReadWriter) error {
		return mounts.ServeGitHook(ctx, hello.Service, stream)
	}); err != nil {
		t.Fatal(err)
	}
	return &userStoreGitDevice{
		t: t, ctx: ctx, gitBinary: gitBinary, evs: client, daemon: daemon,
		cloneDir:       filepath.Join(state, "clone"),
		committerEmail: sidecar.SidecarCommitterEmail(device.Sidecar().Identity().ClientId),
		environment: append(environment, "PATH="+binDir+string(os.PathListSeparator)+userStoreGitPath(gitBinary),
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"),
	}
}

// Fetch the existing network's label from the real API into the device's table.
func userStoreDeviceLabel(ctx context.Context, t testing.TB, device *sidecart3.T3Device) string {
	t.Helper()
	return userStoreCoreLabel(ctx, t, device.Sidecar())
}

// The same for the core of an app.
func userStoreCoreLabel(ctx context.Context, t testing.TB, running *sidecar.Sidecar) string {
	t.Helper()
	remove, err := running.AddComponent(running.NewNetworkLabelRefreshComponent(&sidecar.NetworkLabelRefreshSettings{
		RetryInterval: time.Second, RetryMaxInterval: 2 * time.Second,
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	table, err := running.NetworkLabels()
	if err != nil {
		t.Fatal(err)
	}
	var label string
	awaitPassiveVaultT3(t, ctx, "the device's hosted network label", func(context.Context) (bool, error) {
		for _, row := range table.Networks() {
			if row.Root == userStoreLabelRoot && row.NetworkId == running.Identity().NetworkId && row.Label != "" {
				label = row.Label
				return true, nil
			}
		}
		return false, nil
	})
	return label
}

// The environment selects this device and excludes the caller's Git config.
func (self *userStoreGitDevice) command(args ...string) *exec.Cmd {
	command := exec.CommandContext(self.ctx, self.gitBinary, args...)
	command.Env = self.environment
	// no checkout around the tests is theirs
	command.Dir = filepath.Dir(self.cloneDir)
	command.WaitDelay = 5 * time.Second
	return caseTyped(command)
}

// Run a stock Git command outside the working directory.
func (self *userStoreGitDevice) run(args ...string) string {
	self.t.Helper()
	command := self.command(args...)
	output, err := command.CombinedOutput()
	casePrinted(command, string(output))
	if err != nil {
		self.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

// Run a stock Git command inside the device's working directory.
func (self *userStoreGitDevice) git(args ...string) string {
	self.t.Helper()
	return self.run(append([]string{"-C", self.cloneDir}, args...)...)
}

// The device's mount configures Git's committer. The person supplies their own author.
func (self *userStoreGitDevice) mount(repoId sidecar.Id, author string) {
	self.t.Helper()
	if _, err := self.evs.Repo(repoId).Mount(self.ctx, &sidecar.EvsMountArgs{Dir: self.cloneDir, AgentLabel: "Dana's sidecar"}); err != nil {
		self.t.Fatalf("mount the stock Git clone: %v", err)
	}
	self.git("config", "user.name", author)
	self.git("config", "user.email", "dana@people.example")
}

// Save and commit one file in this device's clone.
func (self *userStoreGitDevice) commit(path, body, message string) string {
	self.t.Helper()
	if err := os.WriteFile(filepath.Join(self.cloneDir, path), []byte(body), 0o600); err != nil {
		self.t.Fatal(err)
	}
	self.git("add", "--", path)
	self.git("commit", "--quiet", "-m", message)
	return self.git("rev-parse", "HEAD")
}
