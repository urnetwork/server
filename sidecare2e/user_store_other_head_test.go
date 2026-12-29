//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-1: two devices were shown different heads of one ref, and say so.

package sidecare2e

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// STORE-1's "A witness sees another head than the device: the device alarms", on hosted. evs is put back to before the
// laptop's push, which Dana's phone has read, and takes another push from her desktop, which saw nothing of the first:
// one ref, two histories. Her phone refuses the second and its app alarms, and git on her laptop does not move to it.
func TestE2eUserStore1OtherHead(t *testing.T) {
	run := newUserVariantRun(t, "STORE-1", userVariantHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	laptopGit := userStoreLaptopGit(t, git)
	closing := newCaseClose(t, "STORE-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Phone, settings.Laptop = true, true
		settings.GitBinaries = map[string]string{userVariantLaptop: laptopGit}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Dana", fileName: "notes.txt"}
		laptop, desktop, evs := world.Laptop, world.AddNative(ctx, t, userStore1Desktop), world.Phone.app.GetEvs()
		journey.desktop = desktop
		journey.repoId, err = sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			evs.CreateRepo("general", "notes", false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, journey.repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		alarms := make(chan *sdk.SidecarEvent, 16)
		listen := world.Phone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventHeadAlarm) {
				select {
				case alarms <- event:
				default:
				}
			}
		}))
		defer listen.Close()
		if err := closing.Surprises().Expect("evs shows the phone another history than the one it read, as it was put back and with the desktop's push on it, each head alarmed once (DESIGN.md 6.4)",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+" "+string(sidecar.SidecarHeadAlarmFork)+" repo "+journey.repoId.String()+`\b`, 1, 2); err != nil {
			t.Fatal(err)
		}

		// both devices stand at one commit, and the desktop is shut
		first, second := journey.clone(ctx, t, laptop), journey.clone(ctx, t, desktop)
		first.commit(ctx, t, journey.fileName, "the first notes\n", "Start the notes")
		first.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		second.run(ctx, t, "pull", "--ff-only", "origin", "main")
		desktop.Stop()
		stored := keepUserStoreObjects(ctx, t, world.World, sidecar.Id(journey.repoId.Bytes()))

		// the laptop's push, which the phone reads
		read, other := privacy.Canary("the laptop's note")+"\n", privacy.Canary("the desktop's note")+"\n"
		first.commit(ctx, t, journey.fileName, read, "Write on the laptop")
		first.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		if run.Chaos {
			if err := world.World.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		if file := userFindRead(ctx, t, evs, journey.repoId, journey.fileName, 0); string(file.Data) != read {
			t.Fatalf("the phone reads %q", file.Data)
		} else {
			closing.Screens().Showed("phone", "notes", string(file.Data))
			closing.Screens().Says("phone", "notes", read)
		}

		// evs as it was before that push, and the desktop's own on top of it
		if err := world.World.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		stored.restore(ctx, t)
		if err := world.World.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		desktop.EndSpawned(ctx, t)
		desktop.Start(ctx, t)
		desktop.AwaitStorage(ctx, t, world.mode())
		second.commit(ctx, t, journey.fileName, other, "Write on the desktop")
		second.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		closing.Screens().Showed(desktop.Name, "notes", second.run(ctx, t, "show", "HEAD:"+journey.fileName))
		closing.Screens().Says(desktop.Name, "notes", strings.TrimSpace(other))

		// the phone shows neither the other history nor an old answer as the newest, and says why
		answer := userStoreReadHead(ctx, t, evs, journey.repoId, journey.fileName)
		if answer.Ok || 0 < len(answer.Data) {
			t.Errorf("the phone took the other history: %+v", answer)
		}
		closing.Screens().Showed("phone", "notes after the alarm", answer.Message)
		closing.Screens().Says("phone", "notes after the alarm", "does not extend")
		select {
		case alarm := <-alarms:
			if alarm.HeadAlarm != string(sidecar.SidecarHeadAlarmFork) || alarm.RepoId == nil || alarm.RepoId.String() != journey.repoId.String() ||
				len(alarm.FirstEvidence) == 0 || len(alarm.SecondEvidence) == 0 {
				t.Errorf("the phone's app alarmed of something else: %+v", alarm)
			}
		case <-time.After(settings.TerminalTimeout):
			t.Error("the phone's app raised no alarm")
		}

		// git on the laptop keeps the history it has
		output, err := first.try(ctx, "fetch", "origin")
		if err == nil {
			t.Errorf("git on the laptop fetched the other history:\n%s", output)
		}
		closing.Screens().Showed(laptop.Name, "fetch", output)
		closing.Screens().Says(laptop.Name, "fetch", "another history of the repo")
		if head, want := first.run(ctx, t, "rev-parse", "origin/main"), first.head(ctx, t); head != want {
			t.Errorf("the laptop's git moved to %s from %s", head, want)
		}
		if output, err := first.try(ctx, "cat-file", "-e", second.head(ctx, t)); err == nil {
			t.Errorf("the laptop took the desktop's commit of the other history: %s", output)
		}

		privacy.Check(ctx, t)
		closing.leaveOut("the case put evs back to before a push that evs had taken, so what the store holds is not what its devices did",
			sidecartest.CaseCheckOnce)
		core := world.Phone.app.Core()
		closing.expect(&caseNetwork{
			network: world.Network, client: core.ConfigFollower().Client(),
			deviceNames: map[sidecar.Id]string{
				world.Owner.Sidecar().Identity().SidecarId: userStore1Owner, laptop.Binding.SidecarId: laptop.Name,
				desktop.Binding.SidecarId: desktop.Name, core.Identity().SidecarId: "phone",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: int64(len(read) + len(other))},
			statements: append(slices.Repeat([]string{"sidecar_admit by " + userStore1Owner}, 3),
				"repo_create by phone", "repo_grant by phone"),
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// What the app answers to a read of path at the newest head, a refusal included.
func userStoreReadHead(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repoId *sdk.Id, path string) *sdk.SidecarBytes {
	t.Helper()
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarBytes](ctx)
	evs.ReadHead(repoId, path, callback)
	answer := userStoreAwait(ctx, t, "read "+path, result)
	if answer == nil {
		t.Fatalf("the app answered nothing for %s", path)
	}
	return answer
}

// One repo's stored heads, log, index and key slots as they stood, by their keys, and its keys in Redis. Its segments
// stay: each is content of its own that nothing but a head names.
type userStoreObjects struct {
	world    *World
	cluster  sidecar.BlobCluster
	repoId   sidecar.Id
	prefixes []string
	objects  map[string]*userStoreObject
}

// One stored object.
type userStoreObject struct {
	body     []byte
	metadata map[string]string
}

// The repo's objects as they stand in the store, by the places evs keeps them at.
func keepUserStoreObjects(ctx context.Context, t testing.TB, world *World, repoId sidecar.Id) *userStoreObjects {
	t.Helper()
	blobs := world.T3().Host().Blobs
	first, err := blobs.FirstCluster()
	if err != nil {
		t.Fatal(err)
	}
	place, err := sidecar.ReadEvsRepoPlace(ctx, first, repoId)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := blobs.Cluster(place.ClusterId)
	if err != nil {
		t.Fatal(err)
	}
	repoKey := sidecar.EvsKeyId(repoId) + "/"
	kept := &userStoreObjects{world: world, cluster: cluster, repoId: repoId,
		prefixes: []string{evsservice.HeadRepoPrefix(repoId), "log/" + repoKey, "idx/" + repoKey, "slot/" + repoKey}}
	kept.objects = kept.read(ctx, t)
	if len(kept.objects) == 0 {
		t.Fatal("evs keeps nothing of the repo")
	}
	return kept
}

// Every object under the repo's prefixes, with its body.
func (self *userStoreObjects) read(ctx context.Context, t testing.TB) map[string]*userStoreObject {
	t.Helper()
	objects := map[string]*userStoreObject{}
	for _, prefix := range self.prefixes {
		infos, more, err := self.cluster.List(ctx, prefix, "", 1000)
		if err != nil || more {
			t.Fatalf("list %s: %v (more=%t)", prefix, err, more)
		}
		for _, info := range infos {
			object, err := self.cluster.Get(ctx, info.Key)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(object.Body)
			object.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			objects[info.Key] = &userStoreObject{body: body, metadata: object.Metadata}
		}
	}
	return objects
}

// Puts the repo back as it stood, with evs stopped: what came since is gone, what changed is as it was, and Redis
// remembers nothing of it.
func (self *userStoreObjects) restore(ctx context.Context, t testing.TB) {
	t.Helper()
	changed := 0
	for key, object := range self.read(ctx, t) {
		if kept := self.objects[key]; kept == nil || !bytes.Equal(kept.body, object.body) {
			if err := self.cluster.Delete(ctx, key); err != nil {
				t.Fatal(err)
			}
			changed += 1
		}
	}
	if changed == 0 {
		t.Fatal("the push left no trace in the store")
	}
	now := self.read(ctx, t)
	for key, kept := range self.objects {
		if now[key] != nil {
			continue
		}
		if _, err := self.cluster.PutIfNoneMatch(ctx, key, kept.body, &sidecar.BlobPutOptions{Metadata: kept.metadata}); err != nil {
			t.Fatalf("put %s back: %v", key, err)
		}
	}
	for _, key := range []string{evsservice.HeadCacheKey(self.repoId), evsservice.PushSequenceKey(self.repoId)} {
		if err := self.world.T3().Host().Redis.Delete(ctx, []string{key}); err != nil {
			t.Fatal(err)
		}
	}
}
