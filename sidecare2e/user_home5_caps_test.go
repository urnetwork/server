//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-5 (INTEGRATION.md): a store at its cap, a phone's full cache and a full disk, and what the person is told of
// each.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

const (
	// past what one push seals inline, so each file has a segment of its own in the store and in the phone's cache
	userHome5FileByteCount = 384 * 1024
	// what the cap leaves above the store's size when Sam sets it: one photo fits, and the next, which passes the cap as
	// it uploads, is refused and leaves the store full
	userHome5RoomByteCount = userHome5FileByteCount * 3 / 2
	// past the minute between a full holder's figures and the dial after it
	userHome5FullLimit = 100 * time.Second
	// past the 30 seconds between a device's dials of a holder that was away, and the dial after them
	userHome5RedialLimit = 90 * time.Second
	// the reserve a store keeps free on its disk (D-EVS-75)
	userHome5ReserveByteCount = 1024 * 1024 * 1024
	// how far under the reserve the full disk goes
	userHome5PastReserveByteCount = 48 * 1024 * 1024
	// a test disk is smaller than this: a larger one is a person's, which the case must not fill
	userHome5DiskMaxByteCount = 4 * 1024 * 1024 * 1024
	// the writes a full store refused, as the close reads them
	userHome5RefusedEffect = "write to a full store"
)

// Answers one Status call.
type userHome5StatusCallback func(*sdk.SidecarStorageStatus, error)

// See sdk.SidecarStorageStatusCallback.
func (self userHome5StatusCallback) Result(status *sdk.SidecarStorageStatus, err error) {
	self(status, err)
}

// HOME-5: Sam caps the store his NAS holds and fills it, keeps a repo offline on his phone, fills the phone's cache, and
// then the NAS's disk fills. On island the store is the phone's own.
func TestE2eUserHome5(t *testing.T) {
	run := newUserVariantRun(t, "HOME-5", userVariantStore, userVariantIsland)
	if run.Variant == userVariantIsland {
		runUserHome5Island(t, run)
		return
	}
	runUserHome5Store(t, run)
}

// One of Sam's stores as his phone writes to it.
type userHome5Journey struct {
	world   *userVariantWorld
	run     *userVariantRun
	closing *caseClose
	repoId  *sdk.Id
	// every write a device was told landed, by its path, the newest last
	landed map[string][][]byte
}

// The world's store as the phone writes to it, with every refused write looked for again at the close.
func newUserHome5Journey(world *userVariantWorld, run *userVariantRun, closing *caseClose) *userHome5Journey {
	self := &userHome5Journey{world: world, run: run, closing: closing, landed: map[string][][]byte{}}
	closing.Effects().Read(userHome5RefusedEffect, func(ctx context.Context) ([]string, error) {
		held := []string{}
		repo := world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
		for _, name := range []string{"refused.bin", "small.txt", "from-the-laptop.txt"} {
			_, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: name, Fresh: true})
			if err == nil {
				held = append(held, name)
			} else if !errors.Is(err, sidecar.ErrEvsPathAbsent) {
				return nil, err
			}
		}
		return held, nil
	})
	return self
}

// The phone's storage as its app shows it now.
func (self *userHome5Journey) status(ctx context.Context, t testing.TB) *sdk.SidecarStorageStatus {
	t.Helper()
	return userHome5Status(ctx, t, self.world.Phone.app)
}

// The storage status one of the apps shows.
func userHome5Status(ctx context.Context, t testing.TB, app *sdk.Sidecar) *sdk.SidecarStorageStatus {
	t.Helper()
	type answer struct {
		status *sdk.SidecarStorageStatus
		err    error
	}
	answers := make(chan answer, 1)
	app.Storage().Status(userHome5StatusCallback(func(status *sdk.SidecarStorageStatus, err error) {
		answers <- answer{status: status, err: err}
	}))
	select {
	case got := <-answers:
		if got.err != nil || got.status == nil {
			t.Fatalf("the app's storage: %v", got.err)
		}
		return got.status
	case <-ctx.Done():
		t.Fatalf("the app's storage: %v", ctx.Err())
		return nil
	}
}

// Waits until the phone shows the store full on holder, or no longer full.
func (self *userHome5Journey) awaitFull(ctx context.Context, t testing.TB, full bool, holder string) *sdk.SidecarStorageStatus {
	t.Helper()
	var status *sdk.SidecarStorageStatus
	defer func() {
		if t.Failed() {
			t.Logf("the phone shows %+v", status)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, userHome5FullLimit, "the phone to show whether the store is full", func(ctx context.Context) (bool, error) {
		status = self.status(ctx, t)
		return status.Full == full && status.Holder == holder, nil
	})
	return status
}

// Waits until the phone reaches the store again, whose holder was away: reach answers nil then. On a failure the log
// says what the phone was last told and what the holder's daemon did.
func (self *userHome5Journey) awaitReached(ctx context.Context, t testing.TB, what string, reach func(ctx context.Context) error) {
	t.Helper()
	var last error
	defer func() {
		if !t.Failed() {
			return
		}
		t.Logf("the phone was last told: %v", last)
		if self.world.Nas != nil {
			t.Log(self.world.Nas.recentLogs())
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, userHome5RedialLimit, what, func(ctx context.Context) (bool, error) {
		last = reach(ctx)
		return last == nil, nil
	})
}

// Bytes no other content of the case holds, made from the name and the run's seed, so that a run can be made again.
func userHome5Content(seed uint64, name string) []byte {
	content := make([]byte, userHome5FileByteCount)
	random := rand.NewChaCha8([32]byte([]byte(name + strings.Repeat(" ", 32))[:32]))
	_, _ = random.Read(content)
	content[0] ^= byte(seed)
	return content
}

// Saves name's next version on the phone and answers what the app says of it.
func (self *userHome5Journey) save(ctx context.Context, t testing.TB, repoId *sdk.Id, name string, content []byte) *sdk.SidecarResult {
	t.Helper()
	result := userDecAnswer(ctx, t, "save "+name, func(callback sdk.SidecarResultCallback) {
		self.world.Phone.app.GetEvs().Write(repoId, name, content, "on", callback)
	})
	if result.Ok {
		key := repoId.String() + "/" + name
		self.landed[key] = append(self.landed[key], content)
	}
	return result
}

// Saves name with content of its own and holds the store to having taken it.
func (self *userHome5Journey) saved(ctx context.Context, t testing.TB, repoId *sdk.Id, name string) {
	t.Helper()
	if result := self.save(ctx, t, repoId, name, userHome5Content(self.run.Seed, repoId.String()[:8]+name)); !result.Ok || result.Value == "queued" {
		t.Fatalf("the store did not take %s: %+v", name, result)
	}
}

// A full store refuses what adds to it, a new file and one more version alike, and takes the rest: the phone reads its
// files, removes one and changes a setting.
func (self *userHome5Journey) requireFull(ctx context.Context, t testing.TB, limitKey string, kept string, removed string) {
	t.Helper()
	for _, name := range []string{"refused.bin", kept} {
		result := self.save(ctx, t, self.repoId, name, userHome5Content(self.run.Seed, "refused "+name))
		if result.Ok || result.Code != "EVS_QUOTA_LIMIT" {
			t.Fatalf("a full store answered the write of %s with %+v", name, result)
		}
	}
	repo := self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	refused := []byte("one more line")
	_, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: "small.txt", Content: bytes.NewReader(refused), Size: int64(len(refused))})
	if refusal, ok := sidecar.EvsErrorOf(err); !ok || refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_LIMIT || refusal.Quota.GetLimitKey() != limitKey {
		t.Fatalf("a full store answered a small write with %v, not %s", err, limitKey)
	}
	for _, name := range []string{"refused.bin", "small.txt"} {
		self.closing.Effects().Refused(userHome5RefusedEffect, name)
	}
	self.requireLanded(ctx, t, self.repoId, kept)
	if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: removed, Remove: true}); err != nil {
		t.Fatalf("remove %s from a full store: %v", removed, err)
	}
	if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: removed, Fresh: true}, io.Discard); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		t.Fatalf("%s still reads after its removal: %v", removed, err)
	}
	for _, name := range []string{"sams-phone", "phone"} {
		self.world.NameDevice(ctx, t, self.world.Phone.app.Core().Identity().SidecarId, name)
	}
}

// The phone reads every version of name it was told landed, from the store itself.
func (self *userHome5Journey) requireLanded(ctx context.Context, t testing.TB, repoId *sdk.Id, name string) {
	t.Helper()
	versions := self.landed[repoId.String()+"/"+name]
	if len(versions) == 0 {
		t.Fatalf("no write of %s landed", name)
	}
	repo := self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes()))
	history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: name, Fresh: true})
	if err != nil || len(history.Versions) != len(versions) {
		t.Fatalf("%s's history is %+v, %v, not %d versions", name, history, err, len(versions))
	}
	for index, content := range versions {
		// the history lists the newest first, and a path's first version is numbered by the push that made it
		version := history.Versions[len(versions)-1-index].Version
		if file := userFindRead(ctx, t, self.world.Phone.app.GetEvs(), repoId, name, int64(version)); !bytes.Equal(file.Data, content) {
			t.Fatalf("version %d of %s is not what the phone saved", index+1, name)
		}
	}
	if file := userFindRead(ctx, t, self.world.Phone.app.GetEvs(), repoId, name, 0); !bytes.Equal(file.Data, versions[len(versions)-1]) {
		t.Fatalf("%s's newest version is not what the phone saved last", name)
	}
}

// Fills the disk that holds dir to under the store's reserve, and answers what frees it again.
func fillUserHome5Disk(t testing.TB, dir string) func() {
	t.Helper()
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		t.Fatal(err)
	}
	if byteCount := int64(stat.Blocks) * stat.Bsize; userHome5DiskMaxByteCount < byteCount {
		t.Fatalf("the store is on a disk of %d bytes, not on a small test disk", byteCount)
	}
	path := filepath.Join(dir, "ballast")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	free := func() { os.Remove(path) }
	userVariantCleanup(t, free)
	byteCount := int64(stat.Bavail)*stat.Bsize - userHome5ReserveByteCount + userHome5PastReserveByteCount
	if byteCount <= 0 {
		t.Fatalf("the test disk has %d bytes free, already under the store's reserve", int64(stat.Bavail)*stat.Bsize)
	}
	if err := unix.Fallocate(int(file.Fd()), 0, 0, byteCount); err != nil {
		t.Fatalf("fill the disk with %d bytes: %v", byteCount, err)
	}
	return free
}

// A repo the phone made, which each of Sam's devices may write.
func (self *userHome5Journey) makeRepo(ctx context.Context, t testing.TB, name string) *sdk.Id {
	t.Helper()
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
		self.world.Phone.app.GetEvs().CreateRepo("general", name, false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	self.world.Grant(ctx, t, repoId, self.world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	return repoId
}

// What the NAS's own `ur storage status` says of its store.
func userHome5NasStatus(ctx context.Context, t testing.TB, nas *userVariantNative) (*sidecar.DaemonStorageState, string) {
	t.Helper()
	client, err := nas.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	reply := &sidecar.DaemonStorageReply{}
	if err := client.Call(ctx, sidecar.DaemonMethodStorageStatus, &sidecar.DaemonStorageStatusParams{}, false, reply); err != nil || reply.Storage == nil {
		t.Fatalf("the NAS's storage: %+v, %v", reply, err)
	}
	words, err := nas.run(ctx, "storage", "status")
	if err != nil {
		t.Fatalf("ur storage status on the NAS: %v\n%s", err, words)
	}
	return reply.Storage, words
}

// Sam types `ur storage cap <size>` on the NAS and answers its question.
func capUserHome5Nas(ctx context.Context, t testing.TB, nas *userVariantNative, size string, says string) {
	t.Helper()
	capping := nas.Terminal(ctx, t, "storage", "cap", size)
	capping.Await("[y/N] ")
	capping.Answer("yes")
	if words := capping.Finish(); !strings.Contains(words, says) {
		t.Fatalf("ur storage cap %s says %q, not %q", size, words, says)
	}
}

// HOME-5 with the store on Sam's NAS, whose cap and disk both fill.
func runUserHome5Store(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "HOME-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Configure = append(settings.Configure, closing.join)
		openPhone := func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
				// the phone tells two uses of a file apart by the hour, which the case cannot wait for; a second is the least
				settings.Evs.CacheAccessGranularity = time.Second
			})
			if err != nil {
				t.Fatalf("open the phone's app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		settings.OpenApp = openPhone
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		nas, laptop, app := world.Nas, world.Laptop, world.Phone.app
		world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas")
		journey := newUserHome5Journey(world, run, closing)
		if status := journey.status(ctx, t); status.CacheCapByteCount != 2*1024*1024*1024 || status.CapByteCount != 0 || status.Full {
			t.Fatalf("a new phone shows %+v, not a 2 GiB cache of a store with no cap", status)
		}
		photos := journey.makeRepo(ctx, t, privacy.Capture.CanaryText("photos repo name"))
		travel := journey.makeRepo(ctx, t, privacy.Capture.CanaryText("travel repo name"))
		journey.repoId = photos
		note := privacy.Canary("travel note")
		if result := journey.save(ctx, t, travel, "itinerary.txt", []byte(note)); !result.Ok {
			t.Fatalf("save the itinerary: %+v", result)
		}
		journey.saved(ctx, t, travel, "map.bin")
		for _, name := range []string{"old.bin", "removed.bin", "kept.bin"} {
			journey.saved(ctx, t, photos, name)
		}

		// a cap with room for one more photo; the laptop has none of its own to set, since the store is the NAS's
		before, _ := userHome5NasStatus(ctx, t, nas)
		awaitPassiveVaultWithinT3(t, ctx, userHome5FullLimit, "the laptop to say its store is on the NAS", func(ctx context.Context) (bool, error) {
			words, err := laptop.run(ctx, "storage", "status")
			if err == nil && strings.Contains(words, "Storage full") {
				t.Fatalf("the laptop's storage before the cap: %s", words)
			}
			return err == nil && strings.Contains(words, "On nas, your store indexer."), nil
		})
		capUserHome5Nas(ctx, t, nas, fmt.Sprintf("%dB", before.StoreBytes+userHome5RoomByteCount), "capped at ")
		journey.saved(ctx, t, photos, "last.bin")
		journey.requireFull(ctx, t, sidecar.QuotaLimitKeyStoreCap, "kept.bin", "removed.bin")

		// each of Sam's devices says where the storage is full
		state, words := userHome5NasStatus(ctx, t, nas)
		if !state.Full || state.CapBytes != before.StoreBytes+userHome5RoomByteCount || !strings.Contains(words, "Storage full on this device (nas)") {
			t.Fatalf("the NAS at its cap says %+v\n%s", state, words)
		}
		closing.Screens().Showed("nas", "storage status", words)
		closing.Screens().Says("nas", "storage status", "Storage full on this device (nas)", "cap")
		status := journey.awaitFull(ctx, t, true, "nas")
		if status.HolderThis || !status.HolderReachable || status.CapByteCount != state.CapBytes || status.StoreByteCount < status.CapByteCount {
			t.Fatalf("the phone shows %+v of the full store", status)
		}
		closing.Screens().Showed("phone", "storage", "Storage full on "+status.Holder)
		closing.Screens().Says("phone", "storage", "Storage full on nas")
		var refusal *userStartSelectionMcpError
		var wrote struct{}
		refusal, err := callUserStart2Mcp(ctx, privacy.Capture, laptop, "evs_write", map[string]any{
			"repo": photos.String(), "path": "from-the-laptop.txt", "content": "one more note", "base_version": 0,
		}, &wrote)
		if err != nil || refusal == nil {
			t.Fatalf("the laptop wrote to the full store: %v %+v", err, refusal)
		}
		closing.Effects().Refused(userHome5RefusedEffect, "from-the-laptop.txt")
		awaitPassiveVaultWithinT3(t, ctx, userHome5FullLimit, "the laptop to say the NAS is full", func(ctx context.Context) (bool, error) {
			output, err := laptop.run(ctx, "storage", "status")
			words = output
			return err == nil && strings.Contains(output, "Storage full on nas"), nil
		})
		closing.Screens().Showed("laptop", "storage status", words)
		closing.Screens().Says("laptop", "storage status", "Storage full on nas")
		// his laptop's cache has no cap until he gives it one, and none again at the default
		for _, cache := range []struct{ size, says, shows string }{
			{size: "1GiB", says: "cache capped at 1 GiB", shows: " of 1 GiB"},
			{size: "default", says: "cache at this device's default", shows: ", unbounded"},
		} {
			if output, err := laptop.run(ctx, "storage", "cache", cache.size); err != nil || !strings.Contains(output, cache.says) {
				t.Fatalf("ur storage cache %s: %v\n%s", cache.size, err, output)
			}
			output, err := laptop.run(ctx, "storage", "status")
			if err != nil || !regexp.MustCompile(`(?m)^cache: .*`+regexp.QuoteMeta(cache.shows)+`$`).MatchString(output) {
				t.Fatalf("with its cache at %s the laptop's ur storage status does not show %q: %v\n%s", cache.size, cache.shows, err, output)
			}
		}

		// the phone keeps one repo offline, and its cache fills while the NAS is off: what was used longest ago goes, never
		// the repo it keeps, nor a change that waits for the NAS
		keep := func(what string, call func(callback sdk.SidecarResultCallback)) {
			t.Helper()
			if kept := userVariantResult(ctx, t, what, call); kept != "true" {
				t.Fatalf("%s answers %q", what, kept)
			}
		}
		keep("keep the travel repo offline", func(callback sdk.SidecarResultCallback) { app.Storage().SetKeepOffline(travel, true, callback) })
		keep("ask whether the travel repo is kept", func(callback sdk.SidecarResultCallback) { app.Storage().KeepsOffline(travel, callback) })
		for _, used := range []struct {
			repoId *sdk.Id
			name   string
		}{
			{repoId: travel, name: "map.bin"}, {repoId: travel, name: "itinerary.txt"}, {repoId: photos, name: "old.bin"},
			{repoId: photos, name: "last.bin"}, {repoId: photos, name: "kept.bin"},
		} {
			// uses of one second are of one age to the cache, which may let either go first
			now := time.Now()
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(now.Truncate(time.Second).Add(time.Second).Sub(now)):
			}
			file := userFindRead(ctx, t, app.GetEvs(), used.repoId, used.name, 0)
			if used.name == "itinerary.txt" {
				closing.Screens().Showed("phone", used.name, string(file.Data))
			}
		}
		// the three saves the full store refused as Sam made them are kept as refused: nothing joins them from here on
		settled, err := app.Core().EvsClient().QueueStatus()
		if err != nil || settled.Count != 0 || settled.Refused != 3 || settled.Conflicts != 0 {
			t.Fatalf("before the NAS goes off the phone's queue is %+v, %v", settled, err)
		}
		store := &par15Store{world: world, run: run, repoId: photos, refusedBefore: settled.Refused}
		store.away(ctx, t)
		waiting := userHome5Content(run.Seed, "waiting")
		if result := journey.save(ctx, t, photos, "waiting.bin", waiting); !result.Ok || result.Value != "queued" {
			t.Fatalf("a photo saved while the NAS is off: %+v", result)
		}
		userVariantResult(ctx, t, "cap the phone's cache", func(callback sdk.SidecarResultCallback) {
			// room for the map, the waiting photo and the two photos used last
			app.Storage().SetCacheCap(4*userHome5FileByteCount+userHome5FileByteCount*3/5, callback)
		})
		requireUserHome5Cached(ctx, t, journey, travel, "map.bin", true)
		requireUserHome5Cached(ctx, t, journey, travel, "itinerary.txt", true)
		requireUserHome5Cached(ctx, t, journey, photos, "kept.bin", true)
		requireUserHome5Cached(ctx, t, journey, photos, "last.bin", true)
		requireUserHome5Cached(ctx, t, journey, photos, "old.bin", false)
		userVariantResult(ctx, t, "cap the phone's cache at next to nothing", func(callback sdk.SidecarResultCallback) {
			app.Storage().SetCacheCap(1, callback)
		})
		requireUserHome5Cached(ctx, t, journey, travel, "map.bin", true)
		requireUserHome5Cached(ctx, t, journey, photos, "kept.bin", false)
		if status := journey.status(ctx, t); status.QueuedCount != 1 || status.HolderReachable || !status.Full {
			entries, err := app.Core().EvsClient().QueueWaiting(false)
			for _, entry := range entries {
				t.Logf("%s waits: %s of %v in repo %s", entry.State, entry.Kind, entry.Paths, entry.RepoId)
			}
			t.Fatalf("with the NAS off the phone shows %+v, and %d changes wait in its queue: %v", status, len(entries), err)
		}

		// the phone's app is killed and opened again with the NAS still off, and its disk holds all of that: the repo it
		// keeps, the caps, what the cache let go of, and the photo that waits
		if err := app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the phone's app: %v", err)
		}
		app = openPhone(t, world.Phone)
		world.Phone.app = app
		s12SdkResult(ctx, t, "unlock the phone's app", func(callback sdk.SidecarResultCallback) { app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, app, sidecar.SidecarStateOnline, "")
		awaitPassiveVaultT3(t, ctx, "the reopened app to stand on what its disk holds", func(context.Context) (bool, error) {
			return app.Core().EvsClient() != nil && app.Core().StorageMode() == sidecar.StorageModeNetwork, nil
		})
		store.awaitAway(ctx, t)
		// the NAS's name is in the network's config, which the app reads from its own disk now
		awaitPassiveVaultT3(t, ctx, "the reopened app to say which device is off", func(context.Context) (bool, error) {
			return app.Core().StorageStatus().Holder == "nas", nil
		})
		requireUserHome5Cached(ctx, t, journey, travel, "map.bin", true)
		requireUserHome5Cached(ctx, t, journey, travel, "itinerary.txt", true)
		requireUserHome5Cached(ctx, t, journey, photos, "kept.bin", false)
		keep("ask the reopened app whether the travel repo is kept", func(callback sdk.SidecarResultCallback) { app.Storage().KeepsOffline(travel, callback) })
		if file := userFindRead(ctx, t, app.GetEvs(), photos, "waiting.bin", 0); !file.Queued || !bytes.Equal(file.Data, waiting) {
			t.Fatalf("the reopened app shows the waiting photo with %d bytes, queued %t, want its %d bytes, queued", len(file.Data), file.Queued, len(waiting))
		}
		if status := journey.status(ctx, t); status.QueuedCount != 1 || status.CacheCapByteCount != 1 || status.HolderReachable {
			t.Fatalf("with the NAS off the reopened app shows %+v", status)
		}

		// the NAS comes back as full as it was: the photo made meanwhile waits on the phone until there is room, and what Sam
		// removes there still goes through
		nas.Start(ctx, t)
		nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		repo := app.Core().EvsClient().Repo(sidecar.Id(photos.Bytes()))
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: "last.bin", Remove: true}); err != nil {
			t.Fatalf("remove a photo behind the one that waits: %v", err)
		}
		journey.awaitReached(ctx, t, "the removal to land past the waiting photo", func(ctx context.Context) error {
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "last.bin", Fresh: true, NoWait: true}, io.Discard)
			if !errors.Is(err, sidecar.ErrEvsPathAbsent) {
				return fmt.Errorf("last.bin reads: %v", err)
			}
			if count := app.Core().EvsClient().QueueCount(); count != 1 {
				return fmt.Errorf("%d changes wait", count)
			}
			return nil
		})
		if queue, err := app.Core().EvsClient().QueueStatus(); err != nil || queue.Count != 1 || queue.Refused != settled.Refused || queue.Conflicts != 0 {
			t.Fatalf("the photo that waits for room is %+v, %v, and the queue was %+v", queue, err, settled)
		}
		if run.Chaos {
			// the NAS goes off once more while the photo waits
			store.away(ctx, t)
			nas.Start(ctx, t)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			run.AddFaults(1)
		}
		capUserHome5Nas(ctx, t, nas, "none", "cap lifted")
		store.delivered(ctx, t)
		journey.awaitFull(ctx, t, false, "nas")
		userVariantResult(ctx, t, "the phone's default cache", func(callback sdk.SidecarResultCallback) { app.Storage().SetCacheCap(-1, callback) })
		if status := journey.status(ctx, t); status.CacheCapByteCount != 2*1024*1024*1024 || status.CapByteCount != 0 {
			t.Fatalf("with both caps lifted the phone shows %+v", status)
		}
		journey.saved(ctx, t, photos, "after.bin")

		// the NAS's disk fills under the store: nothing acknowledged is lost, and it goes on once there is room
		if state, _ := userHome5NasStatus(ctx, t, nas); state.Full || state.CapBytes != 0 {
			t.Fatalf("the NAS with its cap lifted shows %+v", state)
		}
		free := fillUserHome5Disk(t, nas.dir)
		state, words = userHome5NasStatus(ctx, t, nas)
		if !state.Full || !strings.Contains(words, "Storage full on this device (nas)") {
			t.Fatalf("the NAS with a full disk says %+v\n%s", state, words)
		}
		journey.requireFull(ctx, t, sidecar.QuotaLimitKeyStoreDisk, "kept.bin", "after.bin")
		journey.awaitFull(ctx, t, true, "nas")
		store.away(ctx, t)
		nas.Start(ctx, t)
		nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		free()
		if state, _ := userHome5NasStatus(ctx, t, nas); state.Full {
			t.Fatalf("the NAS with room again shows %+v", state)
		}
		journey.awaitReached(ctx, t, "the phone to reach the NAS again", func(ctx context.Context) error {
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "kept.bin", Fresh: true, NoWait: true}, io.Discard)
			return err
		})
		journey.saved(ctx, t, photos, "with-room.bin")
		for _, name := range []string{"old.bin", "kept.bin", "waiting.bin", "with-room.bin"} {
			journey.requireLanded(ctx, t, photos, name)
		}
		journey.requireLanded(ctx, t, travel, "map.bin")
		journey.requireLanded(ctx, t, travel, "itinerary.txt")

		requireUserHome5Local(ctx, t, world)
		privacy.Check(ctx, t)
		photosRepo, travelRepo := repo, app.Core().EvsClient().Repo(sidecar.Id(travel.Bytes()))
		closing.expect(&caseNetwork{
			network: world.Network, client: app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{nas.Binding.SidecarId: "nas", app.Core().Identity().SidecarId: "phone", laptop.Binding.SidecarId: "laptop"},
			files: []*caseRepoFile{
				{repo: travelRepo, path: "itinerary.txt", versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(note)}}},
				{repo: travelRepo, path: "map.bin", versions: []*caseFileWrite{{deviceName: "phone", byteCount: userHome5FileByteCount}}},
				{repo: photosRepo, path: "old.bin", versions: []*caseFileWrite{{deviceName: "phone", byteCount: userHome5FileByteCount}}},
				{repo: photosRepo, path: "kept.bin", versions: []*caseFileWrite{{deviceName: "phone", byteCount: userHome5FileByteCount}}},
				{repo: photosRepo, path: "waiting.bin", versions: []*caseFileWrite{{deviceName: "phone", byteCount: userHome5FileByteCount}}},
				{repo: photosRepo, path: "with-room.bin", versions: []*caseFileWrite{{deviceName: "phone", byteCount: userHome5FileByteCount}}},
			},
			statements: []string{"indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas",
				"repo_create by phone", "repo_grant by phone", "repo_create by phone", "repo_grant by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Whether the phone still holds name, with the NAS off: it opens the file, or says which device it is on.
func requireUserHome5Cached(ctx context.Context, t testing.TB, journey *userHome5Journey, repoId *sdk.Id, name string, held bool) {
	t.Helper()
	var body bytes.Buffer
	repo := journey.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(repoId.Bytes()))
	info, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: name, NoWait: true}, &body)
	if !held {
		if offline, ok := sidecar.EvsHolderOfflineOf(err); !ok || offline.Holder != "nas" {
			t.Fatalf("%s still opens, or fails for another reason than the NAS being off: %v", name, err)
		}
		return
	}
	versions := journey.landed[repoId.String()+"/"+name]
	if err != nil || info.Offline == nil || !bytes.Equal(body.Bytes(), versions[len(versions)-1]) {
		t.Fatalf("%s does not open from the phone's cache: %+v, %v", name, info, err)
	}
}

// The hosted services hold nothing of the network and were asked for nothing.
func requireUserHome5Local(ctx context.Context, t testing.TB, world *userVariantWorld) {
	t.Helper()
	calls := append(world.Ingress.Calls("", "evs", ""), world.Ingress.Calls("", "gkm", "")...)
	if tip := world.HostedTip(ctx, t); tip != 0 || len(calls) != 0 {
		t.Fatalf("api holds a log to %d, and evs and gkm were asked %+v", tip, calls)
	}
}

// HOME-5 with the store on the phone itself.
func runUserHome5Island(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "HOME-5", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 6*time.Minute)
		defer cancel()
		app := world.Phone.app
		world.NameDevice(ctx, t, app.Core().Identity().SidecarId, "phone")
		journey := newUserHome5Journey(world, run, closing)
		journey.repoId = journey.makeRepo(ctx, t, privacy.Capture.CanaryText("photos repo name"))
		note := privacy.Canary("photo note")
		if result := journey.save(ctx, t, journey.repoId, "note.txt", []byte(note)); !result.Ok {
			t.Fatalf("save the note: %+v", result)
		}
		for _, name := range []string{"removed.bin", "kept.bin", "after.bin"} {
			journey.saved(ctx, t, journey.repoId, name)
		}
		before := journey.awaitFull(ctx, t, false, "phone")
		if !before.HolderThis || before.CapByteCount != 0 || before.StoreByteCount < 3*userHome5FileByteCount {
			t.Fatalf("the phone's own island shows %+v", before)
		}
		// its island holds everything, so there is no cache to keep a repo in
		if result := userDecAnswer(ctx, t, "keep a repo offline on an island", func(callback sdk.SidecarResultCallback) {
			app.Storage().SetKeepOffline(journey.repoId, true, callback)
		}); result.Ok || result.Code != sidecar.StorageRefusalRefused {
			t.Fatalf("an island keeps a repo offline: %+v", result)
		}

		setCap := func(byteCount int64) {
			t.Helper()
			userVariantResult(ctx, t, "cap the phone's store", func(callback sdk.SidecarResultCallback) { app.Storage().SetCap(byteCount, callback) })
		}
		setCap(before.StoreByteCount + userHome5RoomByteCount)
		if run.Chaos {
			// with no network the island is as full as with one
			world.Ingress.SetOffline(userVariantPhone, true)
			run.AddFaults(1)
		}
		journey.saved(ctx, t, journey.repoId, "last.bin")
		journey.requireFull(ctx, t, sidecar.QuotaLimitKeyStoreCap, "kept.bin", "removed.bin")
		full := journey.awaitFull(ctx, t, true, "phone")
		if full.StoreByteCount < full.CapByteCount || full.CapByteCount != before.StoreByteCount+userHome5RoomByteCount {
			t.Fatalf("the full island shows %+v", full)
		}
		if run.Chaos {
			world.Ingress.SetOffline(userVariantPhone, false)
		}
		closing.Screens().Showed("phone", "storage", "Storage full on "+full.Holder)
		closing.Screens().Says("phone", "storage", "Storage full on phone")
		setCap(0)
		journey.awaitFull(ctx, t, false, "phone")
		journey.saved(ctx, t, journey.repoId, "with-room.bin")

		free := fillUserHome5Disk(t, world.Phone.settings.StateDir)
		journey.awaitFull(ctx, t, true, "phone")
		journey.requireFull(ctx, t, sidecar.QuotaLimitKeyStoreDisk, "kept.bin", "after.bin")
		free()
		journey.awaitFull(ctx, t, false, "phone")
		journey.saved(ctx, t, journey.repoId, "after-the-disk.bin")
		names := []string{"note.txt", "kept.bin", "last.bin", "with-room.bin", "after-the-disk.bin"}
		for _, name := range names {
			journey.requireLanded(ctx, t, journey.repoId, name)
		}
		closing.Screens().Showed("phone", "note.txt", string(userFindRead(ctx, t, app.GetEvs(), journey.repoId, "note.txt", 0).Data))

		requireUserHome5Local(ctx, t, world)
		privacy.Check(ctx, t)
		repo := app.Core().EvsClient().Repo(sidecar.Id(journey.repoId.Bytes()))
		files := []*caseRepoFile{}
		for _, name := range names {
			files = append(files, &caseRepoFile{repo: repo, path: name, versions: []*caseFileWrite{
				{deviceName: "phone", byteCount: len(journey.landed[journey.repoId.String()+"/"+name][0])},
			}})
		}
		closing.expect(&caseNetwork{
			network: world.Network, client: app.Core().ConfigFollower().Client(), community: true,
			deviceNames: map[sidecar.Id]string{app.Core().Identity().SidecarId: "phone"},
			files:       files,
			statements:  []string{"repo_create by phone", "repo_grant by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
