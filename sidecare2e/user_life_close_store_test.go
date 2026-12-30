//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// LIFE-4 on Community, where the store is on the person's own NAS and outlives the account.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	life4StoreLetterPath = "letters/to-ana.txt"
	life4StoreNotePath   = "notes/harbor.txt"
	// past a device's dials and refreshes after its network came back or its sign-in ended
	life4StoreReturnLimit = 2 * time.Minute
)

// What a device's `ur status` says of its one network.
type life4DeviceStatus struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
	Config string `json:"config"`
}

// Sam's Community network, whose store is on his NAS, as he closes his account.
type life4Store struct {
	world  *userVariantWorld
	repoId *sdk.Id
	// what each file of the repo reads, by path
	texts map[string]string
}

// LIFE-4 on Community: Sam exports the store his NAS holds, and deletes his account in his app while the NAS is off the
// network. His sign-in, his phone and, once it returns, his NAS are refused, and his clients are gone at the end of
// their window. The store stays his: the NAS still holds it, reads it and exports it, and the export he made before
// stays whole.
func runUserLife4Store(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newLife4Close(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		defer server.Vault.PushSimpleResource("stripe.yml", []byte("api:\n  token: "+userLife4CloseStripeToken+"\n"))()
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = false
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		api, nas, phone := world.World.T3().Api(), world.Nas, world.Phone
		networkId, userId := world.Network.NetworkId, world.Network.OwnerUserId
		journey := &life4Store{world: world, texts: map[string]string{
			life4StoreLetterPath: privacy.Canary("letter") + "\n",
			life4StoreNotePath:   privacy.Canary("harbor note") + "\n",
		}}
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		journey.repoId = repoId
		world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		for _, path := range []string{life4StoreLetterPath, life4StoreNotePath} {
			if result := userStore3AppWrite(ctx, t, phone.app.GetEvs(), repoId, path, journey.texts[path], "on"); !result.Ok {
				t.Fatalf("Sam's app could not save %s on his NAS: %+v", path, result)
			}
		}
		read, err := phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes())).History(ctx, &sidecar.EvsReadArgs{Path: life4StoreNotePath, Fresh: true})
		if err != nil {
			t.Fatalf("read the history of his last file: %v", err)
		}

		before := t.TempDir()
		directory, exported := journey.export(ctx, t, before, read.HeadVersion)
		journey.requireReadOnNas(ctx, t, "before the account closed")

		sidecarIds := []sidecar.Id{phone.app.Core().Identity().SidecarId, nas.Binding.SidecarId}
		phoneBearer := "Bearer " + api.ClientToken(phone.app.Core().Identity().ClientId)
		requireUserLife4Identity(ctx, t, api, sidecarIds[0], phoneBearer, true)
		clients, active := userLife4ClientCounts(ctx, t, networkId)
		if clients < 2 || active != clients {
			t.Fatalf("Sam's phone and NAS have %d clients, %d of them active", clients, active)
		}

		// the NAS misses the whole deletion: its line is cut, and with chaos it is off as well
		world.Ingress.SetOffline(nas.Name, true)
		if run.Chaos {
			nas.Stop()
			run.AddFaults(1)
		}
		// the NAS hears of the end after the phone's account is gone, and may still ask the phone
		expectLife4UnansweredSessions(t, closing, "the closed account", phone.app.Core().Identity().ClientId)
		journey.deleteAccount(ctx, t)
		if !model.IsNetworkDeleted(ctx, networkId) || model.GetNetworkUser(ctx, userId) != nil {
			t.Fatal("the deletion left the account or its user")
		}
		for _, bearer := range []string{phoneBearer, "Bearer " + world.Credential} {
			for _, sidecarId := range sidecarIds {
				requireUserLife4Identity(ctx, t, api, sidecarId, bearer, false)
			}
		}
		awaitPassiveVaultWithinT3(t, ctx, life4StoreReturnLimit, "Sam's phone to learn that it is signed out", func(context.Context) (bool, error) {
			return phone.app.GetState() == string(sidecar.SidecarStateUnenrolled), nil
		})

		deletedNetwork := &model.DeletedNetwork{NetworkId: networkId, UserIds: []server.Id{userId}}
		cleanupSettings := model.DefaultDeletedNetworkCleanupSettings()
		now := server.NowUtc()
		if first := model.RemoveDeletedNetworkData(ctx, deletedNetwork, now, cleanupSettings); first.NetworkExists || first.Complete || first.NextClientDueTime == nil || !first.NextClientDueTime.After(now) {
			t.Fatalf("the first cleanup did not keep the clients for their window: %+v", first)
		}
		if kept, active := userLife4ClientCounts(ctx, t, networkId); kept != clients || active != 0 {
			t.Fatalf("in their window %d clients of %d are kept, %d active", kept, clients, active)
		}

		// it returns, is refused, and holds what it held
		world.Ingress.SetOffline(nas.Name, false)
		if run.Chaos {
			nas.Start(ctx, t)
			// it opens what is on its disk with no answer of api, which has none for a closed account (§5.4's Start)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		status := &life4DeviceStatus{}
		if err := s5Wait(ctx, func() error {
			status, err = journey.nasStatus(ctx)
			if err == nil && status.State != string(sidecar.SidecarStateUnenrolled) {
				err = fmt.Errorf("the NAS says it is %s", status.State)
			}
			return err
		}); err != nil {
			t.Fatalf("the returned NAS never learned that it is signed out: %v\n%s", err, nas.recentLogs())
		}
		// api tells a device whose account is gone so, and it erases nothing for that (owner decision 1170)
		if status.Reason != string(sidecar.SidecarReasonNetworkDeleted) {
			t.Errorf("the NAS says it is signed out for %q", status.Reason)
		}
		if _, active := userLife4ClientCounts(ctx, t, networkId); active != 0 {
			t.Errorf("the returned NAS brought %d clients back", active)
		}

		due := now.Add(cleanupSettings.ClientReapAfterDeactivate + time.Minute)
		if last := model.RemoveDeletedNetworkData(ctx, deletedNetwork, due, cleanupSettings); !last.Complete {
			t.Fatalf("the cleanup after the window left something: %+v", last)
		}
		if kept, _ := userLife4ClientCounts(ctx, t, networkId); kept != 0 {
			t.Errorf("%d clients are left after their window", kept)
		}

		journey.requireReadOnNas(ctx, t, "after the account closed")
		after := t.TempDir()
		journey.export(ctx, t, after, read.HeadVersion)
		if files := userDecFiles(t, before); !maps.EqualFunc(exported, files, bytes.Equal) {
			t.Error("the export Sam made before he left changed")
		}
		requireUserHome6Whole(t, before, directory, world.NetworkId(), sidecar.Id(repoId.Bytes()), read.HeadVersion, exported)
		requireUserHome5Local(ctx, t, world)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, before)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, after)
		privacy.Check(ctx, t)

		for path, text := range journey.texts {
			closing.Screens().Showed(nas.Name, path, text)
			closing.Screens().Says(nas.Name, path, strings.TrimSpace(text))
		}
		closing.Screens().Showed(nas.Name, "status", status.State+" "+status.Reason)
		closing.Screens().Says(nas.Name, "status", string(sidecar.SidecarStateUnenrolled))
		closing.keepsItsOwnStore(world.Network, sidecarIds, sidecar.Id(repoId.Bytes()))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Exports the NAS's store to dir at its terminal, and requires a whole export of Sam's network with the repo at
// headVersion. Answers the export's directory and its files.
func (self *life4Store) export(ctx context.Context, t testing.TB, dir string, headVersion uint64) (string, map[string][]byte) {
	t.Helper()
	words, err := self.world.Nas.run(ctx, "storage", "export", dir)
	if err != nil {
		t.Fatalf("ur storage export on the NAS: %v\n%s", err, self.world.Nas.recentLog())
	}
	if !strings.Contains(words, "exported ") {
		t.Errorf("ur storage export says %q", words)
	}
	directory, files := userHome6Directory(t, dir), userDecFiles(t, dir)
	requireUserHome6Whole(t, dir, directory, self.world.NetworkId(), sidecar.Id(self.repoId.Bytes()), headVersion, files)
	return directory, files
}

// Requires that the NAS itself still reads every file, each written out by `ur evs export` and read by git.
func (self *life4Store) requireReadOnNas(ctx context.Context, t testing.TB, when string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "sam.git")
	if words, err := self.world.Nas.run(ctx, "evs", "export", self.repoId.String(), dir); err != nil || strings.Contains(words, " refused:") {
		t.Fatalf("ur evs export on the NAS %s: %v\n%s\n%s", when, err, words, self.world.Nas.recentLog())
	}
	for path, text := range self.texts {
		content, err := exec.CommandContext(ctx, "git", "--git-dir="+dir, "show", string(sidecar.EvsMainRefName)+":"+path).Output()
		if err != nil || string(content) != text {
			t.Errorf("the NAS reads another %s %s, %d bytes: %v", path, when, len(content), err)
		}
	}
}

// What the NAS's daemon says of its one network.
func (self *life4Store) nasStatus(ctx context.Context) (*life4DeviceStatus, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := self.world.Nas.dial(callCtx)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	status := struct {
		Networks []*life4DeviceStatus `json:"networks"`
	}{}
	if err := client.Call(callCtx, "status", struct{}{}, false, &status); err != nil {
		return nil, err
	}
	if len(status.Networks) != 1 {
		return nil, fmt.Errorf("the NAS shows %d networks", len(status.Networks))
	}
	return status.Networks[0], nil
}

// Sam deletes his account in his app, through the route it calls. A private Stripe answers the one search the deletion
// makes, for a subscription he never had.
func (self *life4Store) deleteAccount(ctx context.Context, t testing.TB) {
	t.Helper()
	networkId := self.world.Network.NetworkId
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet || request.URL.Path != "/v1/subscriptions/search" ||
			request.URL.Query().Get("query") != fmt.Sprintf("metadata['network_id']:'%s'", networkId) {
			t.Errorf("the deletion asked Stripe for %s %s", request.Method, request.URL.Path)
			http.Error(w, "unexpected private Stripe request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"search_result","data":[],"has_more":false}`)
	}))
	defer stripe.Close()
	restoreOrigin, err := controller.Testing_UseLoopbackStripeOrigin(stripe.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreOrigin()
	app := self.world.Space.GetApi()
	app.SetByJwt(self.world.Credential)
	callback, replies := connect.NewBlockingApiCallback[*sdk.NetworkDeleteResult](ctx)
	app.NetworkDelete(callback)
	select {
	case reply := <-replies:
		if reply.Error != nil || reply.Result == nil || reply.Result.Error != nil {
			t.Fatalf("the app's deletion ended as %+v, %v", reply.Result, reply.Error)
		}
		// the app takes this id as its leave to forget the network's payout key
		if reply.Result.DeletedNetworkId != networkId.String() {
			t.Errorf("the app was told that %q is deleted, not %s", reply.Result.DeletedNetworkId, networkId)
		}
	case <-ctx.Done():
		t.Fatalf("the app's deletion did not answer: %v", ctx.Err())
	}
}
