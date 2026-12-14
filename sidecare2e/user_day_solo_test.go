//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DAY-1's hosted development journey joins a signed Git checkout, the phone's
// file search, a recorded Codex gateway turn, and an approved restore. The
// desktop opens those same signed results and writes the digest. The Codex
// client, its local engine, and the invocation of the digest are fixture inputs.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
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
	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"google.golang.org/protobuf/proto"
)

const (
	userDayAppPath      = "refresh.sh"
	userDayReleasePath  = "release.txt"
	userDayGuidePath    = "refresh-guide.txt"
	userDayDigestPath   = "day-digest.json"
	userDayGuideTerm    = "waterclock"
	userDayOldPeriod    = "1"
	userDayInputTokens  = 19
	userDayOutputTokens = 31
)

// Dana's phone, laptop and desktop use the same hosted account and evidence.
func TestE2eUserDay1HostedDevelopment(t *testing.T) {
	runUserDay1HostedDevelopment(t, false, nil)
}

// The private release continues on another enrolled device after the push.
func TestE2eUserDay1(t *testing.T) {
	stock := readUserDay1Qualification(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runUserDay1HostedDevelopment(t, true, stock)
}

// Keeps the original development workflow as the control for the release.
func runUserDay1HostedDevelopment(t *testing.T, release bool, stock *userDay1Qualification) {
	t.Helper()
	requireUserSdkFixture(t)
	const binaryEnv = "UR_DAY1_CLI"
	executable := os.Getenv(binaryEnv)
	if executable == "" {
		t.Skip("set " + binaryEnv + " to the private fixture's installed ur executable")
	}
	lifeGitHelperDigest(t, executable)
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
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
			if release {
				// The publish front's issuer client uses the Go system root pool.
				t.Setenv("SSL_CERT_FILE", os.Getenv(connect.ExtraRootCAFileEnv))
				configureUserDay1Release(settings)
			}
		})
		defer world.Close()
		defer space.Close()
		timeout := 5 * time.Minute
		if release {
			timeout = 8 * time.Minute
		}
		ctx, cancel := world.StepContext(t.Context(), timeout)
		defer cancel()
		defer installUserDaySpendView(t, world)()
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
			team = newUserDay1ReleaseTeam(ctx, t, stack)
			network = team.WorldNetwork
		} else {
			network = userStoreNetwork(ctx, t, world, 2)
		}
		laptop, desktop := network.Clients[0], network.Clients[1]
		var phone *userSdkPhone
		if release {
			phone = openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		} else {
			phone = openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		}
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop, phone.app)
		(&computeLedgerWorld{World: world}).awaitApiProjection(ctx, laptop)
		checkUserModelSpend(t, phone.app)
		phoneEvs := phone.app.GetEvs()
		codeId := userStoreCreateRepo(ctx, t, network, phoneEvs, "Refresh client")
		guideId := userStoreCreateRepo(ctx, t, network, phoneEvs, "Refresh guide")
		codeRepoId, guideRepoId := userDayRepoId(t, codeId), userDayRepoId(t, guideId)
		userStoreCatchUp(ctx, t, phone)
		awaitWorldRepoKeys(t, ctx, world, network, codeRepoId)
		awaitWorldRepoKeys(t, ctx, world, network, guideRepoId)
		vaultId, writer, desktopRecord := gatewaySessionRecords(t, ctx, world, network)
		if err := writer.PrepareDirectWrites(ctx); err != nil {
			t.Fatalf("prepare the laptop's signed records: %v", err)
		}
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
		modelReply := runUserDayGateway(ctx, t, executable, laptop, prompt, wantPatch)
		checkUserGatewayRecord(t, ctx, vaultId, writer, desktopRecord, modelReply.runId, modelReply.responseId,
			prompt, modelReply.text, userDayInputTokens, userDayOutputTokens)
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
			network.Retire(laptop)
			laptop.Close()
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
		checkUserModelSpend(t, phone.app)
		readDigest := func() userDayDigest {
			return readUserDayDigest(ctx, t, desktopRecord, vaultId, signerId, modelReply, review.runId, previewId, approvalId, commit, pushAck.version)
		}
		desktopId := desktop.Sidecar().Identity().SidecarId
		writeDigest := func(digest userDayDigest) *sidecar.EvsWriteResult {
			return writeUserDayDigest(ctx, t, desktopGit.evs.Repo(guideRepoId), desktopId, phoneEvs, guideId, digest)
		}
		if release {
			published := completeUserDay1Release(ctx, t, stack, team, desktop, releaseMember, releaseReader, desktopGit, phone.app,
				phoneRecord, vaultId, commit, period, private("the mailed release"))
			stock.recover(ctx, t, world, userDay1AfterReleaseMail, phone, codeRepoId, opened)
			credit := buyUserDay1Credit(ctx, t, world, network.NetworkId, desktop, phone.app, purchase)
			phoneRepos := phoneCore.EvsClient()
			if phoneRepos == nil {
				t.Fatal("the independent SDK phone has no EVS reader for the scheduled digest")
			}
			fileUserDay1NightDigest(ctx, t, phoneRepos.Repo(guideRepoId), desktopId, func() *sidecar.EvsWriteResult {
				digest := readDigest()
				digest.Release, digest.Credit = published, credit
				return writeDigest(digest)
			})
			stock.recover(ctx, t, world, userDay1AfterDigest, phone, codeRepoId, opened)
		} else {
			writeDigest(readDigest())
		}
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
		findings := storage.Scan()
		scannedAt := time.Now()
		fleetRows := map[string]struct{}{}
		var fleetMatches int
		for _, finding := range findings {
			if release {
				if key := life2TlsFleetKey(finding, startedAt, scannedAt); key != "" {
					fleetRows[key] = struct{}{}
					fleetMatches++
					continue
				}
			}
			t.Error(life2PrivacyFindingText(finding))
		}
		if release {
			if fleetMatches == 0 {
				t.Fatal("the privacy scan did not find the TLS edge's documented daily Redis row")
			}
			server.Redis(ctx, func(redis server.RedisClient) {
				for key := range fleetRows {
					length, lengthErr := redis.StrLen(ctx, key).Result()
					ttl, ttlErr := redis.PTTL(ctx, key).Result()
					if lengthErr != nil || ttlErr != nil || length != 32 || ttl <= 0 || 25*time.Hour < ttl {
						t.Fatal("the documented TLS fleet Redis row must hold exactly 32 bytes and expire within 25 hours")
					}
				}
			})
			t.Logf("the scan verified %d raw TLS fleet-key matches in %d documented daily Redis rows", fleetMatches, len(fleetRows))
		}
		objects, keys, rows := stores.Counts()
		if failures := stores.Errors(); objects == 0 || keys == 0 || rows == 0 || len(failures) != 0 {
			t.Fatalf("the hosted storage scan read %d objects, %d Redis keys and %d Postgres rows with %d read errors", objects, keys, rows, len(failures))
		}
		t.Logf("the hosted privacy scan read %d objects, %d Redis keys and %d Postgres rows", objects, keys, rows)
		stock.finish(t, world)
	})
}

// The SDK's normal spend view reads the hosted account authorization routes.
func installUserDaySpendView(t testing.TB, world *World) func() {
	t.Helper()
	env, err := core.NewEnv(world.T3().Host(), &core.Grants{Db: true})
	if err != nil {
		t.Fatal(err)
	}
	previous := operator.GlobalEnv()
	operator.SetGlobalEnv(env)
	apiHost := *world.T3().Host()
	for _, part := range controller.ApiRoutesInstallParts(&apiHost, &controller.ApiRoutesInstallDeps{
		Clusters: func(context.Context) (sidecar.BlobStore, func(), error) {
			return world.clusters(), func() {}, nil
		},
	}) {
		if part.Name == controller.InstallPartApiAuthorization {
			remove := part.Install(world.T3().Context())
			return func() {
				remove()
				operator.SetGlobalEnv(previous)
			}
		}
	}
	operator.SetGlobalEnv(previous)
	t.Fatal("the hosted compute API has no authorization installation")
	return nil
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

// A completed response and its own signed gateway run.
type userDayModelReply struct {
	runId      sidecar.Id
	responseId string
	text       string
	patch      userDayPatch
}

// Installs and actually uses the Codex gateway credentials and Responses API.
func runUserDayGateway(ctx context.Context, t testing.TB, executable string, laptop *sidecart3.T3Device, prompt string, patch userDayPatch) userDayModelReply {
	t.Helper()
	const modelName = computetest.ScriptedModelDefaultName
	answer, err := json.Marshal(patch)
	if err != nil {
		t.Fatal(err)
	}
	model, err := computetest.NewScriptedModel(&computetest.ScriptedModelArgs{Turns: []*computetest.ScriptedTurn{{
		Match: &computetest.ScriptedMatch{Model: modelName, UserText: prompt}, Text: []string{string(answer)},
		Usage: &sidecar.InferUsage{InputTokens: userDayInputTokens, OutputTokens: userDayOutputTokens},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	router, err := model.Router(nil)
	if err != nil {
		t.Fatal(err)
	}
	running := laptop.Sidecar()
	cli := newUserGatewayCli(t, ctx, executable, running, router)
	cli.confirm(t, ctx, "set the models key?", "models", "set", "--harness=codex", "--tier=model", modelName)
	cli.confirm(t, ctx, "write these changes", "install-harness", "codex", "--gateway")
	profile := readUserGatewayProfile(t, filepath.Join(cli.home, ".codex", "ur.config.toml"))
	status := cli.status(t, ctx)
	if !status.Listener.Serving || len(status.Grants.Grants) != 1 {
		t.Fatal("Dana's installed Codex grant did not serve")
	}
	view := status.Grants.Grants[0]
	networkId := running.Identity().NetworkId
	wantUrl := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(status.Listener.Port)) + "/v1"
	if view.Grant == nil || view.NetworkId != networkId || view.Grant.Harness != "codex" || profile.baseUrl != wantUrl ||
		profile.model != modelName || profile.wireApi != "responses" || profile.command != executable ||
		!slices.Equal(profile.args, []string{"gateway", "token", "--harness", "codex", "--network", networkId.String(), "--instance", cli.instance}) {
		t.Fatal("the installed profile did not name Dana's local grant and credential command")
	}
	token, err := cli.command(ctx, profile.command, profile.args...).Output()
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(token)), sidecar.GatewayTokenPrefix) {
		t.Fatalf("obtain the actual installed gateway credential: %v", err)
	}
	request := &gatewaySessionRequest{
		url: profile.baseUrl + "/responses", token: strings.TrimSpace(string(token)), session: "dana-refresh-work", key: "dana-refresh-fix",
		body: fmt.Sprintf(`{"model":%q,"store":false,"stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, profile.model, prompt),
	}
	client := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response := request.send(ctx, client, nil)
	if response.err != nil || response.status != http.StatusOK {
		t.Fatalf("run the installed response stream: HTTP %d, %v", response.status, response.err)
	}
	result := readUserDayResponse(t, response.body)
	calls := model.Calls()
	if len(calls) != 1 || model.Remaining() != 0 || calls[0].Err != nil || calls[0].Request.RunId == nil ||
		calls[0].Request.Binding == nil || calls[0].Request.Binding.GrantId != view.Grant.GrantId {
		t.Fatal("the model did not receive exactly one turn under the installed grant")
	}
	result.runId = *calls[0].Request.RunId
	return result
}

// Takes the patch only from the gateway's completed response item.
func readUserDayResponse(t testing.TB, body []byte) userDayModelReply {
	t.Helper()
	for _, line := range bytes.Split(body, []byte("\n")) {
		data, found := bytes.CutPrefix(line, []byte("data: "))
		if !found {
			continue
		}
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Id     string `json:"id"`
				Output []struct {
					Role    string `json:"role"`
					Content []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"output"`
			} `json:"response"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatalf("read the gateway stream's JSON event: %v", err)
		}
		if event.Type != "response.completed" {
			continue
		}
		output := event.Response.Output
		if event.Response.Id == "" || len(output) != 1 || output[0].Role != "assistant" ||
			len(output[0].Content) != 1 || output[0].Content[0].Type != "output_text" {
			t.Fatal("the gateway did not complete a single reviewed patch reply")
		}
		result := userDayModelReply{responseId: event.Response.Id, text: output[0].Content[0].Text}
		if err := json.Unmarshal([]byte(result.text), &result.patch); err != nil {
			t.Fatalf("decode the patch delivered through the gateway: %v", err)
		}
		return result
	}
	t.Fatal("the gateway stream did not complete")
	return userDayModelReply{}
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

// The nightly digest input carries the IDs of the verified work and its costs.
type userDayDigest struct {
	GitCommit      string                 `json:"git_commit"`
	EvsRefVersion  int64                  `json:"evs_ref_version"`
	GatewayReply   string                 `json:"gateway_reply"`
	ModelCallEntry string                 `json:"model_call_entry"`
	LocalMicroUsd  uint64                 `json:"local_micro_usd"`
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
			if err := proto.Unmarshal(entry.Body, body); err != nil || body.GetRequestId() != modelReply.responseId ||
				body.GetRoute() != "local" || body.GetReportedMicroUsd() != 0 {
				t.Fatalf("the sealed model call did not reconcile with the local reply: %v", err)
			}
			digest.GatewayReply, digest.ModelCallEntry, digest.LocalMicroUsd = body.GetRequestId(), entry.EntryId.String(), body.GetReportedMicroUsd()
			modelCount++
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
	if modelCount != 1 || restoreCount != 1 || commitCount != 1 || pushCount != 1 {
		t.Fatalf("desktop verified %d model calls, %d restores, %d commits and %d pushes, want one each", modelCount, restoreCount, commitCount, pushCount)
	}
	return digest
}

// The test triggers this digest action. Its output is an ordinary signed EVS
// file which the other enrolled app can open at the exact write's version.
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
