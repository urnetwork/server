//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

// START-6's hosted returning laptop uses stock Git and a disk-backed native
// daemon. Its owned ref outlasts a stopped process, a signed policy change,
// and two repo-key rotations. The same profile changes and rotates its pass.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Cleo's stopped laptop carries an accepted local edit across Acme's new
// policy and keys. Its replacement process publishes the edit exactly once.
func TestE2eUserStart6HostedNativeReturnsWithQueuedEdit(t *testing.T) {
	runUserStartReturn(t, false, nil)
}

// START-6's EVS outages: the returning laptop also reads two independently signed edits sealed while it was away.
func TestE2eUserStart6QueuedEdit(t *testing.T) {
	stock := readUserStart6Qualification(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	runUserStartReturn(t, true, stock)
}

// Restarts the same native profile across real policy and key changes in its private Team.
func runUserStartReturn(t *testing.T, verifyPeerEdits bool, stock *userStart6Qualification) {
	closing := newCaseClose(t, "START-6", nil)
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	if binary == "" {
		t.Skip("set " + nativePublicTlsBinaryEnv + " to the private fixture's ur binary")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal(nativePublicTlsBinaryEnv + " must be an absolute path")
	}
	requireLoopbackOnly(t, "the native fixture")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	hosts, err := sidecar.SidecarHostListV1()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range hosts.Hosts {
		if !strings.HasSuffix(entry.Host, ".example") {
			t.Fatal("build the test and ur with the same synthetic .example host table")
		}
	}
	clientSettings := sidecar.DefaultSidecarSettings()
	if err := hosts.ApplyServiceUrls(clientSettings); err != nil {
		t.Fatal(err)
	}
	apiOrigin, err := url.Parse(clientSettings.ApiUrl)
	if err != nil || !strings.HasPrefix(apiOrigin.Host, "api.") || !strings.HasSuffix(apiOrigin.Host, ".example") {
		t.Fatal("the native fixture requires a synthetic API origin")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.Hosts.DnsRoot = clientSettings.UserRoot + "."
		settings.T3 = sidecart3.DefaultT3WorldSettings()
		settings.T3.Domain = strings.TrimPrefix(apiOrigin.Host, "api.")
		settings.T3.Sidecar.ApiOrigin = clientSettings.ApiUrl
		settings.T3.Sidecar.AuthOrigin = clientSettings.AuthUrl
		settings.T3.Sidecar.ServiceOriginFormat = "https://%s." + settings.T3.Domain
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.KeyResyncInterval = time.Second
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		closing.join(settings)
		world := NewWorld(t, settings)
		defer world.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()

		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name = "acme"
		teamSettings.OwnerDeviceCount = 1
		teamSettings.Tags = nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("open Acme's team: %v", err)
		}
		owner := team.WorldNetwork.Owner()
		cleo, err := world.NewPerson(ctx, "cleo")
		if err != nil {
			t.Fatal(err)
		}
		invite, err := team.Invite(ctx, team.Owner, owner, cleo.Email, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		if err != nil {
			t.Fatal(err)
		}
		member, err := team.Accept(ctx, cleo, invite)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := team.AdmitMember(ctx, owner, member); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, member, model.NetworkMemberRoleMember); err != nil {
			t.Fatal(err)
		}
		otherDevices, err := team.AddMemberDevices(ctx, member, invite, 1)
		if err != nil {
			t.Fatal(err)
		}
		repoCtx, cancelRepo := context.WithTimeout(ctx, time.Minute)
		defer cancelRepo()
		repo := createUserStartSelectionRepo(repoCtx, t, team.WorldNetwork, member.MemberId, "notes")
		t.Log("the Owner followed the signed team config and observed format 2 admission from the hosted gate")
		repoId := repo.RepoId()
		firstKey, err := worldKeysAwaitGeneration(ctx, owner, repoId, 1, defaultWorldKeysSettings())
		if err != nil {
			t.Fatal(err)
		}
		label, err := model.EnsureNetworkLabel(ctx, team.NetworkId, clientSettings.UserRoot)
		if err != nil || label == "" {
			t.Fatalf("reserve Acme's hosted label: %v", err)
		}
		home := t.TempDir()
		workingDir := userStartSelectionProject(t, home, "acme", label)
		profile := newUserStartSelectionProfile(t, binary, world, clientSettings, home)
		stateDir, socket := userStartReturnGitSocket(t, profile)
		const oldPass = "cleo's original fixture pass"
		const newPass = "cleo's rotated fixture pass"
		initUserStartReturnPass(t, ctx, stateDir, clientSettings, oldPass)
		native := startUserStartSelectionDaemon(ctx, t, profile)
		defer native.close()
		if err := native.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		requireUserStartReturnSocketOwner(t, socket)
		if err := userStartReturnTerminal(ctx, native, []string{"unlock"}, userStartReturnPrompt{"pass: ", oldPass}); err != nil {
			t.Fatalf("open the original keychain: %v", err)
		}
		binding := enrollUserStartSelectionNetwork(ctx, t, native, world, team.WorldNetwork, member.Root)
		approveUserStartSelectionDevice(ctx, t, otherDevices[0], binding, member.MemberId)
		awaitUserStartSelectionNetworks(ctx, t, native, binding)
		peers := []string{}
		for _, device := range []*sidecart3.T3Device{owner, otherDevices[0]} {
			peers = append(peers, regexp.QuoteMeta(device.Sidecar().Identity().ClientId.String()))
		}
		if err := closing.Surprises().Expect("Cleo's laptop quits three times, each perhaps as it opens a session to another device of acme", sidecartest.CaseSurpriseError,
			`\[tls\]`+regexp.QuoteMeta(binding.ClientId.String())+` client c=false (`+strings.Join(peers, "|")+`) completeHandshake failed: context canceled$`,
			0, 3*len(peers)); err != nil {
			t.Fatal(err)
		}

		gitTools := t.TempDir()
		if err := os.Symlink(binary, filepath.Join(gitTools, "git-remote-ur")); err != nil {
			t.Fatal(err)
		}
		gitEnv := append(append([]string(nil), native.env...), "PATH="+gitTools+string(os.PathListSeparator)+os.Getenv("PATH"))
		clone := &userStartReturnGit{binary: git, env: gitEnv, dir: workingDir}
		clone.run(ctx, t, "init", "--quiet", "-b", "main")
		clone.run(ctx, t, "config", "user.name", "Cleo")
		clone.run(ctx, t, "config", "user.email", "cleo@people.example")
		output, err := native.run(ctx, "mount", "add", workingDir, "--repo="+repoId.String())
		if err != nil {
			t.Fatalf("mount Acme's repo in the stock native daemon: %v", err)
		}
		bare := userStartReturnBareDir(t, output)
		clone.run(ctx, t, "remote", "add", "origin", "ur://"+label+"/id:"+repoId.String())
		const firstPath = "shared.txt"
		const firstContent = "Acme's notes before Cleo closed her laptop\n"
		clone.commit(ctx, t, firstPath, firstContent, "Start the notes")
		clone.run(ctx, t, "push", "--quiet", "origin", "HEAD:refs/heads/main")
		firstRead := readUserStartReturnFile(ctx, t, repo, nil, firstPath, firstContent, binding.SidecarId)
		heldConfig, err := model.ConfigTip(ctx, team.NetworkId)
		if err != nil {
			t.Fatal(err)
		}

		var peerId sidecar.Id
		if verifyPeerEdits {
			peerIdentity := otherDevices[0].Sidecar().Identity()
			if peerIdentity == nil {
				t.Fatal("the other admitted device is no longer online")
			}
			peerId = peerIdentity.SidecarId
			if peerId == (sidecar.Id{}) || peerId == binding.SidecarId {
				t.Fatal("the other admitted device must have its own signed identity")
			}
		}
		origin := newUserStartReturnEvsOrigin(t, world, repoId, binding.SidecarId, peerId)
		ownedRef := sidecar.EvsOwnedRefName(binding.SidecarId, "draft")
		const draftPath = "draft.txt"
		const draft = "Cleo's draft saved before her laptop left\n"
		clone.commit(ctx, t, draftPath, draft, "Keep the draft")
		wantCommit := clone.run(ctx, t, "rev-parse", "HEAD")
		wantBlob := clone.run(ctx, t, "rev-parse", "HEAD:"+draftPath)
		clone.run(ctx, t, "push", "--quiet", "origin", "HEAD:refs/heads/"+string(ownedRef))
		select {
		case <-origin.waiting:
		case <-ctx.Done():
			t.Fatalf("the owned-ref queue never reached the held hosted write: %v", ctx.Err())
		}
		bareGit := &userStartReturnGit{binary: git, env: native.env, dir: bare}
		if local := bareGit.run(ctx, t, "rev-parse", "refs/heads/"+string(ownedRef)); local != wantCommit {
			t.Fatal("the local Git endpoint did not keep the queued commit")
		}
		native.close()
		// the laptop's index of its first push follows in a push of its own, which it made before it left or did not
		away, awayPushCount, err := readUserStartReturnRefs(ctx, repo)
		if err != nil || len(away) != 1 || away["main"] != 1 {
			t.Fatalf("the hosted repo's refs while Cleo was away are %v, wanted main's first push alone, without the queued edit: %v", away, err)
		}
		t.Log("stock Git kept the owned ref on the laptop, and EVS still held only the original signed push")

		policy, err := team.SaveAclPolicy(ctx, owner, `{"grants":[{"src":["autogroup:member"],"dst":["autogroup:self"],"via":["autogroup:self"],"allow":["dial","route"]}]}`)
		if err != nil || policy.GetVersion() <= heldConfig.GetVersion() {
			t.Fatalf("verify the new team policy while the laptop is closed: %v", err)
		}
		const peerRef = "while-away"
		var peerNotes []userStartReturnNote
		for offset := uint64(1); offset <= 2; offset++ {
			if verifyPeerEdits && offset == 2 {
				next, err := team.SaveAclPolicy(ctx, owner, `{"grants":[{"src":["autogroup:member"],"dst":["autogroup:self"],"allow":["dial"]}]}`)
				if err != nil || next == nil || next.GetVersion() <= peerNotes[0].auth.GetVersion() {
					t.Fatalf("sign a second policy after the first offline edit: %v", err)
				}
				policy = next
			}
			key, err := owner.Gkm.RotateRepo(ctx, repoId)
			if err != nil || key == nil || key.Generation() != firstKey.Generation()+offset || key.Auth().GetVersion() < policy.GetVersion() {
				t.Fatalf("rotate the repo through GKM at the new policy, step %d: %v", offset, err)
			}
			if verifyPeerEdits {
				path := fmt.Sprintf("meeting-%d.txt", offset)
				content := fmt.Sprintf("Cleo's meeting note from her other device, part %d\n", offset)
				peerNotes = append(peerNotes, writeUserStartReturnNote(ctx, t, owner, otherDevices[0], repo, origin,
					policy, key, peerRef, path, content))
			}
		}
		if verifyPeerEdits && (peerNotes[0].file.RefId != peerNotes[1].file.RefId ||
			peerNotes[0].file.PushId == peerNotes[1].file.PushId ||
			peerNotes[0].file.CommitVersion+1 != peerNotes[1].file.CommitVersion) {
			t.Fatal("the two independently verified offline writes did not advance one ref")
		}
		origin.offline.Store(false)
		restarted := startUserStartSelectionDaemon(ctx, t, profile)
		defer restarted.close()
		if err := restarted.waitReady(ctx); err != nil {
			t.Fatal(err)
		}
		if err := userStartReturnTerminal(ctx, restarted, []string{"unlock"}, userStartReturnPrompt{"pass: ", oldPass}); err != nil {
			t.Fatal(err)
		}
		awaitUserStartSelectionNetworks(ctx, t, restarted, binding)
		if err := s5Wait(ctx, func() error { return restarted.status(ctx, policy.GetVersion()) }); err != nil {
			t.Fatalf("the returning laptop did not reach Acme's signed policy: %v", err)
		}
		var landed userStartReturnPush
		select {
		case landed = <-origin.landed:
		case <-ctx.Done():
			t.Fatalf("the restarted queue did not publish the owned edit: %v", ctx.Err())
		}
		if landed.statement.GetGeneration() != firstKey.Generation()+2 || landed.statement.GetAuth().GetVersion() < policy.GetVersion() {
			t.Fatalf("the queued push used generation %d at config %d, want generation %d at or past config %d",
				landed.statement.GetGeneration(), landed.statement.GetAuth().GetVersion(), firstKey.Generation()+2, policy.GetVersion())
		}
		read := readUserStartReturnFile(ctx, t, repo, ownedRef, draftPath, draft, binding.SidecarId)
		if read.CommitVersion != landed.version || read.HeadVersion != landed.version || read.GitOid.String() != wantBlob ||
			!bytes.Equal(read.PushId.Bytes(), landed.statement.GetPushId()) || !bytes.Equal(read.RefId.Bytes(), landed.statement.GetRefId()) {
			t.Fatalf("the independent Git read returned commit %d, head %d, blob %s, push %s, ref %s (EVS acknowledged commit %d, expected blob %s, push %x, ref %x)",
				read.CommitVersion, read.HeadVersion, read.GitOid, read.PushId, read.RefId, landed.version, wantBlob,
				landed.statement.GetPushId(), landed.statement.GetRefId())
		}
		if again := readUserStartReturnFile(ctx, t, repo, nil, firstPath, firstContent, binding.SidecarId); again.PushId != firstRead.PushId {
			t.Fatal("catching up replaced the original signed shared push")
		}
		t.Log("the returning laptop sealed its queued edit against the second new generation and the independent reader verified it")
		recoverAt := func(checkpoint uint64, label string) {
			if stock.selects(checkpoint) {
				stock.recoverDraft(ctx, t, world, owner, repo, ownedRef, draft, read, binding, label)
			}
		}
		recoverAt(userStart6Published, "after the queued publication")

		rotateUserStartReturnKeychain(ctx, t, restarted, stateDir, binding, oldPass, newPass)
		history, err := repo.History(ctx, &sidecar.EvsReadArgs{RefName: ownedRef, Path: draftPath, Fresh: true})
		if err != nil || len(history.Versions) != 1 || history.Versions[0].PushId != read.PushId {
			t.Fatalf("the owned draft did not have one signed publication after another unlock: %v", err)
		}
		after, afterPushCount, err := readUserStartReturnRefs(ctx, repo)
		if err != nil || afterPushCount != awayPushCount+uint64(len(peerNotes))+1 {
			t.Fatalf("the hosted repo took %d pushes, then %d, and holds %v, not exactly the peer writes and one queued publication: %v",
				awayPushCount, afterPushCount, after, err)
		}
		if _, err := restarted.run(ctx, "evs", "log", repoId.String(), "--ref="+string(ownedRef), draftPath); err != nil {
			t.Fatalf("the same laptop cannot read the draft after its keychain rotation: %v", err)
		}
		t.Log("the native CLI rejected the old pass, rotated both key wraps, and reopened the one published draft")
		recoverAt(userStart6Rotated, "after keychain rotation")
		if verifyPeerEdits {
			recoverUserStartReturnNotes(ctx, t, restarted, git, repoId, peerRef, peerNotes)
		}
		recoverAt(userStart6PeerReadback, "after the laptop reopened both peer edits")
		if stock != nil {
			stock.finish(t, world)
		}

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "shared notes", strings.TrimSpace(firstContent))
		closing.Plant(capture, "draft", strings.TrimSpace(draft))
		screens := closing.Screens()
		showUserStartReturnFile := func(what string, refName []byte, path string, body string) {
			screens.Reads("Ana's laptop", what, func(ctx context.Context) (string, error) {
				var content bytes.Buffer
				_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: refName, Path: path, Fresh: true}, &content)
				return content.String(), err
			})
			screens.Says("Ana's laptop", what, body)
		}
		showUserStartReturnFile("shared notes", nil, firstPath, firstContent)
		showUserStartReturnFile("draft", ownedRef, draftPath, draft)
		effects := closing.Effects()
		effects.Did("draft", fmt.Sprintf("version %d", read.Version))
		effects.Read("draft", func(ctx context.Context) ([]string, error) {
			history, err := repo.History(ctx, &sidecar.EvsReadArgs{RefName: ownedRef, Path: draftPath, Fresh: true})
			if err != nil {
				return nil, err
			}
			keys := []string{}
			for _, version := range history.Versions {
				keys = append(keys, fmt.Sprintf("version %d", version.Version))
			}
			return keys, nil
		})
		written := len(firstContent) + len(draft)
		for index := range peerNotes {
			written += len(fmt.Sprintf("Cleo's meeting note from her other device, part %d\n", index+1))
		}
		closing.expect(&caseNetwork{
			network: team.T3Network, client: owner.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				owner.Sidecar().Identity().SidecarId: "Ana's laptop", binding.SidecarId: "Cleo's laptop",
				otherDevices[0].Sidecar().Identity().SidecarId: "Cleo's other device",
			},
			files: []*caseRepoFile{{repo: repo, path: firstPath, versions: []*caseFileWrite{{"Cleo's laptop", written}}}},
			statements: []string{
				"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
				"repo_create by Ana's laptop", "repo_grant by Ana's laptop",
				"sidecar_admit by Cleo's other device",
			},
		})
		closing.finish(ctx, t)
	})
}

const (
	userStart6Rotated = iota
	userStart6PeerReadback
	userStart6Published
	userStart6CheckpointCount
)

type userStart6Qualification struct {
	seed        uint64
	chaos       bool
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserStart6Qualification(t testing.TB) *userStart6Qualification {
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
		t.Fatal("the START-6 schedule requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userStart6Qualification{seed: seed, chaos: chaos == "1"}
}

func (run *userStart6Qualification) selects(checkpoint uint64) bool {
	return run != nil && run.chaos && run.seed%userStart6CheckpointCount == checkpoint
}

// The existing Owner checks the laptop's original publication during the EVS
// interruption and after the owned block reopens its stores.
func (run *userStart6Qualification) recoverDraft(ctx context.Context, t testing.TB, world *World,
	owner *sidecart3.T3Device, repo *sidecar.EvsRepo, ref []byte, body string, want *sidecar.EvsFileInfo,
	writer *sidecar.SidecarIdentityBinding, checkpoint string,
) {
	t.Helper()
	client, err := owner.EvsClient()
	identity := owner.Sidecar().Identity()
	if err != nil || client == nil || repo.Client() != client || identity == nil ||
		identity.SidecarId == writer.SidecarId || want.SignerSidecarId != writer.SidecarId ||
		want.ClientId != writer.ClientId || want.PushId == (sidecar.Id{}) {
		t.Fatalf("START-6 requires the independently enrolled Owner's reader for the verified laptop push: %v", err)
	}
	args := &sidecar.EvsReadArgs{RefName: ref, Path: want.Path, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var bytesRead bytes.Buffer
		info, err := repo.ReadHead(window, args, &bytesRead)
		return info, bytesRead.String(), err
	}
	checkSigned := func() {
		t.Helper()
		got, content, err := read()
		if err != nil || got == nil || content != body || got.RefId != want.RefId || got.Path != want.Path ||
			got.Version != want.Version || got.CommitVersion != want.CommitVersion || got.HeadVersion != want.HeadVersion ||
			got.PushId != want.PushId || got.SignerSidecarId != want.SignerSidecarId || got.ClientId != want.ClientId ||
			got.GitOid != want.GitOid {
			t.Fatalf("the Owner could not recover the original signed queued draft %s: %v", checkpoint, err)
		}
	}
	checkSigned()
	evs := world.Block(WorldBlockEvs)
	starts := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop START-6's owned EVS block: %v", err)
	}
	file, content, outageErr := read()
	_, available := evs.Status()
	stoppedRuns := evs.RunCount()
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart START-6's owned EVS block: %v", err)
	}
	refusal, ok := sidecar.EvsErrorOf(outageErr)
	if file != nil || content != "" || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() ||
		available || stoppedRuns != starts || evs.RunCount() != starts+1 {
		t.Fatalf("the Owner did not observe a retryable hosted EVS 503 with zero bytes and one restart %s: %v", checkpoint, outageErr)
	}
	t.Logf("START-6 Owner observed a retryable EVS 503 with zero bytes %s", checkpoint)
	checkSigned()
	history, err := repo.History(ctx, args)
	if err != nil || history == nil || !history.Whole || history.RefId != want.RefId ||
		history.HeadVersion != want.HeadVersion || len(history.Versions) != 1 {
		t.Fatalf("the Owner could not verify a single signed draft version after EVS recovery %s: %v", checkpoint, err)
	}
	version := history.Versions[0]
	if version.PushId != want.PushId || version.Version != want.Version || version.CommitVersion != want.CommitVersion ||
		version.SignerSidecarId != want.SignerSidecarId || version.ClientId != want.ClientId || version.Removed || version.Ignored {
		t.Fatalf("the Owner recovered different signed draft history %s", checkpoint)
	}
	run.cuts++
	t.Logf("START-6 Owner recovered the original signed queued draft %s after one EVS restart", checkpoint)
}

func (run *userStart6Qualification) finish(t testing.TB, world *World) {
	t.Helper()
	wantCuts := 0
	if run.chaos {
		wantCuts = 1
	}
	if run.cuts != wantCuts || world.Block(WorldBlockEvs).RunCount() != 1+wantCuts ||
		world.Block(WorldBlockGkm).RunCount() != 1 || run.storeFaults.Load() != 0 {
		t.Fatalf("START-6 verified %d EVS cuts (want %d) and observed %d store fault plans",
			run.cuts, wantCuts, run.storeFaults.Load())
	}
	run.completed = true
}

// The stock runner takes a qualification marker after the journey and cleanup.
func (run *userStart6Qualification) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	if !run.completed {
		t.Fatal("START-6 did not complete the hosted journey")
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"START-6","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(run.seed, 10), run.chaos, run.cuts)
}

// The stock Git receive hook names its instance without an XDG runtime
// variable. Use the same native fallback on both sides of that connection.
func userStartReturnGitSocket(t testing.TB, profile *s5NativeUr) (string, string) {
	t.Helper()
	instance := "start6-" + strings.ReplaceAll(server.NewId().String(), "-", "")[12:]
	t.Setenv("XDG_RUNTIME_DIR", "")
	socket, err := sidecar.DaemonSocketPath(instance)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(socket)
	if err := os.Mkdir(dir, 0o700); err == nil {
		t.Cleanup(func() { os.Remove(dir) })
	} else if !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		t.Fatal("the fallback socket directory is not private to this fixture user")
	}
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the new fixture instance already has a socket path")
	}
	stateDir := filepath.Join(profile.dir, "ur", instance)
	// The shared native status fixture reads this private alias.
	if err := os.Mkdir(filepath.Dir(stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(socket, filepath.Join(profile.dir, "ur", "s5.sock")); err != nil {
		t.Fatal(err)
	}
	profile.env = append(profile.env, "XDG_RUNTIME_DIR=", "UR_INSTANCE="+instance)
	return stateDir, socket
}

// Checks the bound endpoint before using the stock Git service.
func requireUserStartReturnSocketOwner(t testing.TB, socket string) {
	t.Helper()
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0o077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		t.Fatal("the native Git endpoint is not this fixture user's private socket")
	}
}

// Initializes the private profile's first pass using the core constructor.
// Its headless key file lets the native process open that same profile.
func initUserStartReturnPass(t testing.TB, ctx context.Context, state string, clientSettings *sidecar.SidecarSettings, pass string) {
	t.Helper()
	backend, err := sidecar.NewSidecarOsBackend(state)
	if err != nil {
		t.Fatal(err)
	}
	keyStore := &userStartReturnSeedKeyStore{SidecarKeyStore: sidecar.NewSidecarMemoryKeyStore(), directory: filepath.Join(state, "keystore")}
	if err := os.Mkdir(keyStore.directory, 0o700); err != nil {
		t.Fatal(err)
	}
	instance, err := sidecar.NewSidecarInstance(ctx, &sidecar.SidecarInstanceArgs{
		Backend: backend, KeyStore: keyStore, MachineId: sidecar.SidecarMachineId(), Settings: clientSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()
	if err := instance.Unlock([]byte(pass)); err != nil {
		t.Fatalf("initialize the private laptop's first pass: %v", err)
	}
}

// Adapts the core's initial key-store write to the native headless file
// store's name and mode. After initialization only the stock CLI uses it.
type userStartReturnSeedKeyStore struct {
	sidecar.SidecarKeyStore
	directory string
}

// Persists the one new wrapping key in the private native profile.
func (self *userStartReturnSeedKeyStore) PutSecret(name string, value []byte) sidecar.SidecarKeyStoreStatus {
	item := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
	if err := os.WriteFile(filepath.Join(self.directory, item), value, 0o600); err != nil {
		return sidecar.SidecarKeyStoreFailed
	}
	return self.SidecarKeyStore.PutSecret(name, value)
}

// The stock Git clone and bare endpoint inherit the native socket and keep
// their identity settings within the laptop's private profile.
type userStartReturnGit struct {
	binary string
	env    []string
	dir    string
}

// Runs a stock Git action and returns the command's text response.
func (self *userStartReturnGit) run(ctx context.Context, t testing.TB, args ...string) string {
	t.Helper()
	command := exec.CommandContext(ctx, self.binary, args...)
	command.Dir = self.dir
	command.Env = append(append([]string(nil), self.env...), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v (%s)", strings.Join(args, " "), err, output)
	}
	return strings.TrimSpace(string(output))
}

// Makes a normal person-authored commit through the configured Git client.
func (self *userStartReturnGit) commit(ctx context.Context, t testing.TB, path string, body string, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(self.dir, path), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	self.run(ctx, t, "add", "--", path)
	self.run(ctx, t, "commit", "--quiet", "-m", message)
}

// Reads the local bare endpoint which the real mount command prints.
func userStartReturnBareDir(t testing.TB, output string) string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if bare, ok := strings.CutPrefix(strings.TrimSpace(line), "the daemon serves it from "); ok && filepath.IsAbs(bare) {
			return bare
		}
	}
	t.Fatal("the native mount did not report a bare repo")
	return ""
}

// The versions of a hosted repo's refs by name, a ref no case names by its id, and how many pushes the repo took: both
// without the index of what the repo holds, which a device adds behind the pushes it is of.
func readUserStartReturnRefs(ctx context.Context, repo *sidecar.EvsRepo) (map[string]uint64, uint64, error) {
	listing, err := repo.ListRefs(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	names, err := userStart6RefNames(ctx, repo)
	if err != nil {
		return nil, 0, err
	}
	refs, pushCount := map[string]uint64{}, listing.PushSequence
	for _, ref := range listing.Refs {
		refId, err := sidecar.IdFromBytes(ref.GetRefId())
		if err != nil {
			return nil, 0, err
		}
		name := names[refId]
		switch name {
		case string(sidecar.EvsIndexRefName):
			pushCount -= ref.GetVersion()
			continue
		case "":
			name = refId.String()
		}
		refs[name] = ref.GetVersion()
	}
	return refs, pushCount, nil
}

// Opens the signed file independently through the owner's hosted EVS client.
func readUserStartReturnFile(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, refName []byte, path string, body string, signer sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	var content bytes.Buffer
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{RefName: refName, Path: path, Fresh: true}, &content)
	if err != nil || info == nil || info.SignerSidecarId != signer || content.String() != body {
		t.Fatalf("independently verify %s: %v", path, err)
	}
	return info
}

// A file independently verified by the Owner at the policy in force when it was written.
type userStartReturnNote struct {
	content string
	file    *sidecar.EvsFileInfo
	auth    *bridge.AuthPin
}

// Writes through Cleo's standing peer and binds the Owner's read to the exact signed push and generation.
func writeUserStartReturnNote(ctx context.Context, t testing.TB, owner, peer *sidecart3.T3Device,
	ownerRepo *sidecar.EvsRepo, origin *userStartReturnEvsOrigin, policy *bridge.AuthPin, key *sidecar.EvsRepoKey,
	ref, path, content string,
) userStartReturnNote {
	t.Helper()
	repoId := ownerRepo.RepoId()
	peerKey, err := worldKeysAwaitGeneration(ctx, peer, repoId, key.Generation(), defaultWorldKeysSettings())
	if err != nil || peerKey == nil || peerKey.Generation() != key.Generation() || peerKey.GroupId() != key.GroupId() ||
		!bytes.Equal(peerKey.Commitment(), key.Commitment()) {
		t.Fatalf("the peer did not hold the exact rotated key for the offline edit: %v", err)
	}
	peerClient, err := peer.EvsClient()
	if err != nil {
		t.Fatalf("open the other admitted device's EVS client: %v", err)
	}
	written, err := peerClient.Repo(repoId).Write(ctx, &sidecar.EvsWriteArgs{
		RefName: []byte(ref), Path: path, Content: strings.NewReader(content), Size: int64(len(content)),
	})
	if err != nil || written == nil || written.PushId == (sidecar.Id{}) {
		t.Fatalf("the other admitted device did not write the offline edit: %v", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var landed userStartReturnPush
	select {
	case landed = <-origin.peerLanded:
	case <-readCtx.Done():
		t.Fatalf("no hosted acknowledgement arrived for the peer's write: %v", readCtx.Err())
	}

	identity := peer.Sidecar().Identity()
	file := readUserStartReturnFile(readCtx, t, ownerRepo, []byte(ref), path, content, identity.SidecarId)
	push := landed.statement
	if push == nil || file.PushId != written.PushId || file.Version != written.PathVersion ||
		file.CommitVersion != written.Version || file.CommitVersion != landed.version ||
		file.ClientId != identity.ClientId || !bytes.Equal(push.GetPushId(), file.PushId.Bytes()) ||
		!bytes.Equal(push.GetRepoId(), repoId.Bytes()) || !bytes.Equal(push.GetRefId(), file.RefId.Bytes()) ||
		!bytes.Equal(push.GetClientId(), identity.ClientId.Bytes()) || push.GetGeneration() != key.Generation() ||
		!bytes.Equal(push.GetGroupId(), key.GroupId().Bytes()) || !bytes.Equal(push.GetGenerationCommitment(), key.Commitment()) {
		t.Fatal("the Owner's verified file did not identify the exact acknowledged signature and rotated generation")
	}
	auth := push.GetAuth()
	if auth.GetVersion() < policy.GetVersion() || auth.GetVersion() < key.Auth().GetVersion() {
		t.Fatal("the signed offline edit predates its policy or key")
	}
	state, err := owner.Follower().Client().WaitFor(readCtx, auth.GetVersion())
	if err != nil || state == nil || !state.OnChain(auth) || !state.OnChain(key.Auth()) || !state.OnChain(policy) {
		t.Fatalf("the Owner could not verify the offline edit and delivery on its signed log: %v", err)
	}
	return userStartReturnNote{content: content, file: file, auth: auth}
}

// Reconstructs the fresh export through the returning laptop and compares its data and displayed signer.
func recoverUserStartReturnNotes(ctx context.Context, t testing.TB, native *s5NativeUr, git string, repoId sidecar.Id,
	ref string, notes []userStartReturnNote,
) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	exported := filepath.Join(t.TempDir(), "caught-up.git")
	gitRef := sidecar.EvsGitRefOfName([]byte(ref))
	report, err := native.run(readCtx, "evs", "export", repoId.String(), exported, "--ref="+ref)
	if err != nil || !strings.Contains(report, gitRef+" at ") || strings.Contains(report, " refused:") {
		t.Fatalf("the native laptop did not export both signed edits: %v", err)
	}
	readback := &userStartReturnGit{binary: git, env: native.env, dir: exported}
	for _, note := range notes {
		object := gitRef + ":" + note.file.Path
		if readback.run(readCtx, t, "rev-parse", object) != note.file.GitOid.String() ||
			readback.run(readCtx, t, "show", object) != strings.TrimSpace(note.content) {
			t.Fatal("the native export did not contain the independently verified offline file")
		}
		history, err := native.run(readCtx, "evs", "log", repoId.String(), "--ref="+ref, note.file.Path)
		want := fmt.Sprintf("version %d at ref version %d by sidecar %s,", note.file.Version, note.file.CommitVersion, note.file.SignerSidecarId)
		if err != nil || !strings.Contains(history, want) {
			t.Fatalf("the returning laptop's history did not identify the verified offline signer and version: %v", err)
		}
	}
	t.Log("the returning laptop decrypted both independently signed files and verified their history after keychain rotation")
}

// Gates only the native laptop's chosen push route. Other devices' service
// requests and all authenticated writes after the simulated outage are live.
type userStartReturnEvsOrigin struct {
	handler    http.Handler
	path       string
	signer     string
	peerSigner string
	offline    atomic.Bool
	waiting    chan struct{}
	landed     chan userStartReturnPush
	peerLanded chan userStartReturnPush
}

// A successful hosted response and the actual signed push it acknowledged.
type userStartReturnPush struct {
	statement *protocol.EvsPush
	version   uint64
}

// Interposes the failing connection before the real EVS handler.
func newUserStartReturnEvsOrigin(t testing.TB, world *World, repoId, signer, peerSigner sidecar.Id) *userStartReturnEvsOrigin {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	origin := &userStartReturnEvsOrigin{
		handler: &worldLb{block: block}, path: "/evs/v1/repos/" + sidecar.EvsKeyId(repoId) + "/push", signer: signer.String(),
		waiting: make(chan struct{}, 1), landed: make(chan userStartReturnPush, 4),
	}
	if peerSigner != (sidecar.Id{}) {
		origin.peerSigner = peerSigner.String()
		origin.peerLanded = make(chan userStartReturnPush, 2)
	}
	origin.offline.Store(true)
	api := world.T3().Api()
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, origin); err != nil {
		t.Fatal(err)
	}
	return origin
}

// Observes the actual signed wire accepted after the native daemon returns.
func (self *userStartReturnEvsOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != self.path {
		self.handler.ServeHTTP(w, r)
		return
	}
	claims := evsConcurrencyBearerClaims(r)
	if claims == nil {
		self.handler.ServeHTTP(w, r)
		return
	}
	landed := self.landed
	if claims.SidecarId != self.signer {
		if self.peerSigner == "" || claims.SidecarId != self.peerSigner {
			self.handler.ServeHTTP(w, r)
			return
		}
		landed = self.peerLanded
	} else if self.offline.Load() {
		select {
		case self.waiting <- struct{}{}:
		default:
		}
		w.Header().Set("Retry-After", "1")
		http.Error(w, "fixture connection unavailable", http.StatusServiceUnavailable)
		return
	}
	var wire bytes.Buffer
	r.Body = struct {
		io.Reader
		io.Closer
	}{Reader: io.TeeReader(r.Body, &wire), Closer: r.Body}
	answer := httptest.NewRecorder()
	self.handler.ServeHTTP(answer, r)
	for name, values := range answer.Header() {
		w.Header()[name] = values
	}
	w.WriteHeader(answer.Code)
	w.Write(answer.Body.Bytes())
	if answer.Code != http.StatusOK {
		return
	}
	var request protocol.EvsPushRequest
	var statement bridge.Signed
	var push protocol.EvsPush
	var reply protocol.EvsPushReply
	if proto.Unmarshal(answer.Body.Bytes(), &reply) != nil || reply.GetVersion() == 0 || proto.Unmarshal(wire.Bytes(), &request) != nil ||
		proto.Unmarshal(request.GetStatement(), &statement) != nil || proto.Unmarshal(statement.GetBody(), &push) != nil {
		return
	}
	select {
	case landed <- userStartReturnPush{statement: &push, version: reply.GetVersion()}:
	default:
	}
}

// Rotates the actual profile keys after changing the person's pass. Digest
// comparisons observe the wrapped files without exposing their key material.
func rotateUserStartReturnKeychain(ctx context.Context, t testing.TB, native *s5NativeUr, state string, binding *sidecar.SidecarIdentityBinding, oldPass string, newPass string) {
	t.Helper()
	if err := userStartReturnTerminal(ctx, native, []string{"keychain", "pass"},
		userStartReturnPrompt{"current pass: ", oldPass},
		userStartReturnPrompt{"new pass: ", newPass},
		userStartReturnPrompt{"new pass again: ", newPass}); err != nil {
		t.Fatalf("change the native keychain pass: %v", err)
	}
	if _, err := native.run(ctx, "lock"); err != nil {
		t.Fatal(err)
	}
	if err := userStartReturnTerminal(ctx, native, []string{"unlock"}, userStartReturnPrompt{"pass: ", oldPass}); err == nil || !strings.Contains(err.Error(), "pass refused") {
		t.Fatalf("the old pass did not receive the native refusal: %v", err)
	}
	if err := userStartReturnTerminal(ctx, native, []string{"unlock"}, userStartReturnPrompt{"pass: ", newPass}); err != nil {
		t.Fatalf("open with the replacement pass: %v", err)
	}
	unlockPath := filepath.Join(state, "unlock.wrap")
	rootPath := filepath.Join(state, "net", binding.NetworkId.String(), "keychain.wrap")
	oldUnlock, oldRoot := hashUserStartReturnFile(t, unlockPath), hashUserStartReturnFile(t, rootPath)
	if err := userStartReturnTerminal(ctx, native, []string{"keychain", "rotate"}, userStartReturnPrompt{"pass: ", newPass}); err != nil {
		t.Fatalf("rotate the native keychain: %v", err)
	}
	if oldUnlock == hashUserStartReturnFile(t, unlockPath) || oldRoot == hashUserStartReturnFile(t, rootPath) {
		t.Fatal("the keychain rotation did not replace both the instance and the network's wrapped keys")
	}
	if _, err := native.run(ctx, "lock"); err != nil {
		t.Fatal(err)
	}
	if err := userStartReturnTerminal(ctx, native, []string{"unlock"}, userStartReturnPrompt{"pass: ", newPass}); err != nil {
		t.Fatalf("reopen the rotated keychain: %v", err)
	}
	awaitUserStartSelectionNetworks(ctx, t, native, binding)
}

// Reads only the on-disk digest of a wrapped fixture file.
func hashUserStartReturnFile(t testing.TB, path string) [sha256.Size]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

// One request from the stock pass CLI and its synthetic typed answer.
type userStartReturnPrompt struct {
	prompt string
	answer string
}

// Supplies passphrases through the controlling terminal as each prompt
// appears, and retains the actual command's refusal for assertions.
func userStartReturnTerminal(ctx context.Context, native *s5NativeUr, arguments []string, prompts ...userStartReturnPrompt) error {
	callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	command := native.command(callCtx, arguments...)
	terminal, err := pty.Start(command)
	if err != nil {
		return err
	}
	defer terminal.Close()
	defer func() {
		if command.ProcessState == nil {
			command.Process.Kill()
			command.Wait()
		}
	}()
	buffer := make([]byte, 4096)
	var output bytes.Buffer
	seen := 0
	next := 0
	for {
		n, readErr := terminal.Read(buffer)
		output.Write(buffer[:n])
		if next < len(prompts) {
			prompt := prompts[next]
			if at := bytes.Index(output.Bytes()[seen:], []byte(prompt.prompt)); at >= 0 {
				if _, err := terminal.WriteString(prompt.answer + "\n"); err != nil {
					return err
				}
				seen += at + len(prompt.prompt)
				next++
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, syscall.EIO) {
				return readErr
			}
			break
		}
	}
	if err := command.Wait(); err != nil || next != len(prompts) {
		reply := output.String()
		for _, prompt := range prompts {
			reply = strings.ReplaceAll(reply, prompt.answer, "[answer]")
		}
		return fmt.Errorf("%s (%v)", strings.TrimSpace(reply), err)
	}
	return nil
}
