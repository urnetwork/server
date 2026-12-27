//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The hosted STORE-1 burst uses eight fresh worktrees on Dana's two devices.
// A third enrolled device independently rebuilds their Git objects from EVS.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
)

// Push eight separate branches concurrently. The phone observes every signed
// update, and the export recovers each acknowledged Git object from the store.
func TestE2eUserStore1ConcurrentClones(t *testing.T) {
	run := newUserVariantRun(t, "STORE-1", userVariantHosted)
	closing := newCaseClose(t, "STORE-1", nil)
	requireUserSdkFixture(t)
	urBinary := os.Getenv("UR_S5_NATIVE_BINARY")
	if urBinary == "" {
		t.Skip("set UR_S5_NATIVE_BINARY to the paired ur binary")
	}
	if !filepath.IsAbs(urBinary) {
		t.Fatal("UR_S5_NATIVE_BINARY must be an absolute path")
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
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		storage := newUserStoreEvsOrigin(t, world)
		origin := &userStoreConcurrentOrigin{next: storage}
		api, service := world.T3().Api(), world.Block(WorldBlockEvs).service
		if err := api.ServeService(service, nil); err != nil {
			t.Fatal(err)
		}
		if err := api.ServeService(service, origin); err != nil {
			t.Fatal(err)
		}
		network := userStoreNetwork(ctx, t, world, 3)
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, network.Owner(), phone.app)
		evs := phone.app.GetEvs()
		sdkRepoId := userStoreCreateRepo(ctx, t, network, evs, "Dana's parallel drafts")
		userStoreCatchUp(ctx, t, phone)
		repoId, err := sidecar.ParseId(sdkRepoId.String())
		if err != nil {
			t.Fatal(err)
		}
		for _, device := range network.Clients {
			if _, err := worldKeysAwaitGeneration(ctx, device, repoId, 1, defaultWorldKeysSettings()); err != nil {
				t.Fatalf("%s cannot open the shared repo: %v", device.Name, err)
			}
		}
		writers := []*userStoreGitDevice{
			newUserStoreGitDevice(ctx, t, network.Clients[0], laptopGit, binDir),
			newUserStoreGitDevice(ctx, t, network.Clients[1], gitBinary, binDir),
		}
		if writers[0].label != writers[1].label {
			t.Fatal("the devices received different network labels")
		}
		seed := writers[0]
		t.Logf("the writers run %s and %s", writers[0].run("--version"), writers[1].run("--version"))
		remote := "ur://" + seed.label + "/id:" + sdkRepoId.String()
		seed.run("clone", "--quiet", remote, seed.cloneDir)
		seed.mount(repoId, "Dana")
		const seedPath, seedBody = "notes.txt", "Shared notes before the draft branches\n"
		seedTip := seed.commit(seedPath, seedBody, "Start the shared notes")
		seed.git("push", "origin", "HEAD:refs/heads/main")
		if file := userFindRead(ctx, t, evs, sdkRepoId, seedPath, 0); string(file.Data) != seedBody {
			t.Fatal("the phone could not open the shared notes before the burst")
		}
		changes := make(userStoreRepoChanges, 32)
		subscription := evs.AddRepoChangeListener(sdkRepoId, changes)
		defer subscription.Close()
		storage.awaitLease(ctx, t, userStoreLease{repoId: sdkRepoId.String(), sidecarId: phone.app.GetSidecarId().String()})

		const cloneCount = 8
		drafts := make([]userStoreConcurrentDraft, cloneCount)
		refNames := [][]byte{sidecar.EvsMainRefName}
		wantedSigners := map[sidecar.Id]sidecar.Id{}
		for index := range drafts {
			writerIndex := index % len(writers)
			clone := *writers[writerIndex]
			clone.cloneDir = filepath.Join(t.TempDir(), "clone")
			clone.run("clone", "--quiet", remote, clone.cloneDir)
			clone.mount(repoId, "Dana")
			if head := clone.git("rev-parse", "HEAD"); head != seedTip {
				t.Fatalf("clone %d started at %s, want %s", index+1, head, seedTip)
			}
			branch := fmt.Sprintf("draft-%d", index+1)
			path := branch + ".txt"
			body := fmt.Sprintf("Notes for draft %d\n", index+1)
			refName := []byte(branch)
			refId, err := clone.evs.Repo(repoId).RefIdOf(ctx, refName)
			if err != nil {
				t.Fatalf("resolve %s on its own device: %v", branch, err)
			}
			if _, duplicated := wantedSigners[refId]; duplicated {
				t.Fatalf("draft %s did not resolve to an independent ref", branch)
			}
			wantedSigners[refId] = network.Clients[writerIndex].Sidecar().Identity().SidecarId
			refNames = append(refNames, refName)
			drafts[index] = userStoreConcurrentDraft{
				device: &clone, gitRef: "refs/heads/" + branch,
				path: path, body: body, tip: clone.commit(path, body, "Write "+branch),
			}
		}
		// with chaos evs takes one of the eight pushes and its answer is lost
		over := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%cloneCount), repoId))
		acknowledged := origin.push(ctx, t, repoId, drafts, wantedSigners)
		over()
		notified := map[sidecar.Id]bool{}
		noticeCtx, cancelNotices := context.WithTimeout(ctx, 30*time.Second)
		defer cancelNotices()
		for len(notified) < len(acknowledged) {
			select {
			case notice := <-changes:
				change := notice.change
				if change.RefId == nil || change.RepoId == nil || change.RepoId.String() != sdkRepoId.String() {
					continue
				}
				refId, err := sidecar.ParseId(change.RefId.String())
				if err != nil {
					t.Fatalf("the app reported an invalid ref ID: %v", err)
				}
				push, wanted := acknowledged[refId]
				if !wanted {
					continue
				}
				if notified[refId] || change.Gap || change.Version != 1 || change.PushId == nil || change.PushId.String() != push.pushId.String() ||
					change.SignerSidecarId == nil || change.SignerSidecarId.String() != push.signerId.String() {
					t.Fatalf("the app did not report the expected signed update for ref %s: %+v", refId, change)
				}
				notified[refId] = true
			case <-noticeCtx.Done():
				t.Fatalf("the app received %d of %d signed draft updates: %v", len(notified), cloneCount, noticeCtx.Err())
			}
		}

		reader, err := network.Clients[2].EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		exportDir := filepath.Join(t.TempDir(), "drafts.git")
		export, err := reader.Repo(repoId).Export(ctx, &sidecar.EvsExportArgs{Dir: exportDir, RefNames: refNames})
		if err != nil {
			t.Fatalf("export the branches from a fresh device: %v", err)
		}
		if len(export.Refs) != len(refNames) {
			t.Fatalf("the fresh export recovered %d refs, want %d", len(export.Refs), len(refNames))
		}
		for _, ref := range export.Refs {
			if ref.Rewritten != 0 || len(ref.Refused) != 0 {
				t.Fatalf("export changed acknowledged history for %s: %+v", ref.GitRef, ref)
			}
		}
		if head := seed.run("-C", exportDir, "rev-parse", "refs/heads/main"); head != seedTip {
			t.Fatalf("pushing drafts changed main to %s, want %s", head, seedTip)
		}
		for _, draft := range drafts {
			if tip := seed.run("-C", exportDir, "rev-parse", draft.gitRef); tip != draft.tip {
				t.Fatalf("the fresh export of %s is %s, want %s", draft.gitRef, tip, draft.tip)
			}
			seed.run("-C", exportDir, "merge-base", "--is-ancestor", seedTip, draft.tip)
			if body := seed.run("-C", exportDir, "show", draft.gitRef+":"+draft.path); body != strings.TrimSpace(draft.body) {
				t.Fatalf("the fresh export returned different contents for %s", draft.path)
			}
		}
		seed.run("-C", exportDir, "fsck", "--strict")

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "shared notes", seedBody)
		effects := closing.Effects()
		effects.Did("ref", "refs/heads/main at "+seedTip)
		written := len(seedBody)
		for _, draft := range drafts {
			effects.Did("ref", draft.gitRef+" at "+draft.tip)
			written += len(draft.body)
			closing.Plant(capture, "draft", strings.TrimSpace(draft.body))
			closing.Screens().Showed("fresh export", draft.path, seed.run("-C", exportDir, "show", draft.gitRef+":"+draft.path))
			closing.Screens().Says("fresh export", draft.path, strings.TrimSpace(draft.body))
		}
		// a writer's own remote lists the refs it pushed or was hinted of, so the third device reads them all
		effects.Read("ref", func(ctx context.Context) ([]string, error) {
			closeDir := filepath.Join(t.TempDir(), "close.git")
			if _, err := reader.Repo(repoId).Export(ctx, &sidecar.EvsExportArgs{Dir: closeDir, RefNames: refNames}); err != nil {
				return nil, err
			}
			// the notes an export adds are its own, so only what a push may name counts
			refs, err := caseGitRefs(seed.command("-C", closeDir, "for-each-ref", "--format=%(objectname)%09%(refname)", "refs/heads", "refs/tags"))
			if err != nil {
				return nil, err
			}
			// an export takes the refs it is asked for, so evs's own heads say whether any other landed
			cluster, err := world.T3().Host().Blobs.FirstCluster()
			if err != nil {
				return nil, err
			}
			heads, more, err := cluster.List(ctx, evsservice.HeadRepoPrefix(repoId), "", 128)
			if err != nil || more {
				return nil, errors.Join(fmt.Errorf("the repo has %d heads and more %t", len(heads), more), err)
			}
			if len(heads) != len(refNames) {
				refs = append(refs, fmt.Sprintf("one of %d heads where the case names %d", len(heads), len(refNames)))
			}
			return refs, nil
		})
		phoneFiles := phone.app.Core().EvsClient().Repo(repoId)
		closing.Screens().Showed("phone", "shared notes", string(userFindRead(ctx, t, evs, sdkRepoId, seedPath, 0).Data))
		closing.Screens().Says("phone", "shared notes", seedBody)
		closing.expect(&caseNetwork{
			network: network.T3Network, client: network.Owner().Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				network.Clients[0].Sidecar().Identity().SidecarId: "first writer", network.Clients[1].Sidecar().Identity().SidecarId: "second writer",
				network.Clients[2].Sidecar().Identity().SidecarId: "reader", phone.app.Core().Identity().SidecarId: "phone",
			},
			files: []*caseRepoFile{{repo: phoneFiles, path: seedPath, versions: []*caseFileWrite{{"first writer", written}}}},
			statements: []string{
				"sidecar_admit by first writer", "sidecar_admit by first writer", "sidecar_admit by first writer",
				"repo_create by phone", "repo_grant by first writer",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Each fresh worktree holds its own change and targets its own shared branch.
type userStoreConcurrentDraft struct {
	device *userStoreGitDevice
	gitRef string
	path   string
	body   string
	tip    string
}

// An observed push is correlated to its independently verified app notice.
type userStoreConcurrentPush struct {
	refId    sidecar.Id
	pushId   sidecar.Id
	signerId sidecar.Id
}

// The origin holds only the selected repo's first pushes before service admission.
type userStoreConcurrentBarrier struct {
	path      string
	remaining atomic.Int32
	arrivals  chan userStoreConcurrentPush
	release   chan struct{}
}

// Passes normal traffic unchanged and preserves the signed requests at the barrier.
type userStoreConcurrentOrigin struct {
	next    http.Handler
	barrier atomic.Pointer[userStoreConcurrentBarrier]
}

// Every gated request still reaches the real EVS handler after the test releases it.
func (self *userStoreConcurrentOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if gate := self.barrier.Load(); gate != nil && r.Method == http.MethodPost && r.URL.Path == gate.path && gate.remaining.Add(-1) >= 0 {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(body))
		request := &protocol.EvsPushRequest{}
		if err == nil && proto.Unmarshal(body, request) == nil {
			statement, err := sidecar.ParseEvsStatementFormat2(request.GetStatement())
			if err != nil {
				statement, err = sidecar.ParseEvsStatement(request.GetStatement())
			}
			if err == nil && statement.Push.GetBaseVersion() == 0 {
				refId, refErr := sidecar.IdFromBytes(statement.Push.GetRefId())
				pushId, pushErr := sidecar.IdFromBytes(statement.Push.GetPushId())
				signerId, signerErr := sidecar.IdFromBytes(statement.Push.GetSignerSidecarId())
				if refErr == nil && pushErr == nil && signerErr == nil {
					gate.arrivals <- userStoreConcurrentPush{refId: refId, pushId: pushId, signerId: signerId}
				}
			}
		}
		select {
		case <-gate.release:
		case <-r.Context().Done():
			return
		}
	}
	self.next.ServeHTTP(w, r)
}

// Starts the stock Git pushes and requires all distinct requests to reach EVS
// before releasing any of them. Then checks every process's terminal reply.
func (self *userStoreConcurrentOrigin) push(ctx context.Context, t testing.TB, repoId sidecar.Id, drafts []userStoreConcurrentDraft, wantedSigners map[sidecar.Id]sidecar.Id) map[sidecar.Id]userStoreConcurrentPush {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	gate := &userStoreConcurrentBarrier{
		path: userStorePushPath(repoId), arrivals: make(chan userStoreConcurrentPush, len(drafts)), release: make(chan struct{}),
	}
	gate.remaining.Store(int32(len(drafts)))
	self.barrier.Store(gate)
	release := func() {
		if self.barrier.CompareAndSwap(gate, nil) {
			close(gate.release)
		}
	}
	defer release()
	type pushResult struct {
		ref    string
		output []byte
		err    error
	}
	finished := make(chan pushResult, len(drafts))
	for _, draft := range drafts {
		go func() {
			device := *draft.device
			device.ctx = ctx
			output, err := device.command("-C", device.cloneDir, "push", "origin", "HEAD:"+draft.gitRef).CombinedOutput()
			finished <- pushResult{ref: draft.gitRef, output: output, err: err}
		}()
	}
	arrived := map[sidecar.Id]userStoreConcurrentPush{}
	pushIds := map[sidecar.Id]bool{}
	for len(arrived) < len(drafts) {
		select {
		case request := <-gate.arrivals:
			if _, duplicate := arrived[request.refId]; duplicate || pushIds[request.pushId] || wantedSigners[request.refId] != request.signerId {
				t.Fatalf("unexpected first request at the EVS burst barrier: %+v", request)
			}
			arrived[request.refId] = request
			pushIds[request.pushId] = true
		case result := <-finished:
			t.Fatalf("Git finished for %s before all eight requests reached EVS: %s (%v)", result.ref, result.output, result.err)
		case <-ctx.Done():
			t.Fatalf("%d of %d simultaneous Git pushes reached EVS: %v", len(arrived), len(drafts), ctx.Err())
		}
	}
	release()
	for range drafts {
		select {
		case result := <-finished:
			if result.err != nil {
				t.Errorf("Git push of %s: %s (%v)", result.ref, result.output, result.err)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for the accepted Git pushes: %v", ctx.Err())
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	return arrived
}
