//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// STORE-4 across a device's removal: the old versions of a file stand under the names from before it, which a device
// that comes later has never seen (§11.6, §11.9's epochs and serve rows).
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server/sidecart3"
)

const (
	userStore4NamesPlanPath  = "archive/plan.bin"
	userStore4NamesListPath  = "archive/list.bin"
	userStore4NamesDraftPath = "drafts/letter.bin"
	userStore4NamesTermsPath = "keep/terms.bin"
	// more than an entry holds, and more than one network's reads search at once
	userStore4NamesPlanCount = 10
	// past what a commit carries inline, so each version has objects of its own
	userStore4NamesByteCount = 64 * 1024
)

// Dana's laptop keeps a plan's versions and a draft's. Her tablet leaves, so the repo's names turn, and the laptop goes
// on writing and removes the draft. A computer she sets up then opens every old version by its number, all of them at
// once. She drops the plan's history and the removed draft's with no window: neither that computer nor one she sets up
// after the drop opens any version of them, though no job has listed the drop yet, and what she keeps still opens.
func TestE2eUserStore4OlderNames(t *testing.T) {
	run := newUserVariantRun(t, "STORE-4", userVariantHosted)
	closing := newCaseClose(t, "STORE-4", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		network := userStoreNetwork(ctx, t, world, 2)
		laptop, tablet := network.Clients[0], network.Clients[1]
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatalf("create the shared repo: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, world, network, repoId)
		laptopEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		repo, laptopId := laptopEvs.Repo(repoId), laptop.Sidecar().Identity().SidecarId
		worker, err := newEvsConcurrencyWorker(world)
		if err != nil {
			t.Fatal(err)
		}
		defer worker.close()

		seed := byte(1)
		write := func(path string) userStoreRetentionVersion {
			t.Helper()
			version := userStoreRetentionWrite(ctx, t, repo, path, seed, userStore4NamesByteCount)
			seed += 1
			return version
		}
		// a letter and terms that begin with Dana's own words, which no service may ever hold in the clear
		capture := world.T3().Net().Capture()
		letterText, termsText := capture.CanaryText("dropped letter"), capture.CanaryText("kept terms")
		writeText := func(path string, text string) userStoreRetentionVersion {
			t.Helper()
			rest := make([]byte, userStore4NamesByteCount)
			if _, err := rand.NewChaCha8([32]byte{seed}).Read(rest); err != nil {
				t.Fatal(err)
			}
			seed += 1
			body := append([]byte(text+"\n"), rest...)
			written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(body), Size: int64(len(body))})
			if err != nil || written == nil {
				t.Fatalf("write %s: %+v, %v", path, written, err)
			}
			return userStoreRetentionVersion{path: path, body: body, written: written}
		}
		var plan, draft, list []userStoreRetentionVersion
		for range userStore4NamesPlanCount {
			plan = append(plan, write(userStore4NamesPlanPath))
		}
		draft = append(draft, writeText(userStore4NamesDraftPath, letterText), write(userStore4NamesDraftPath))
		terms := writeText(userStore4NamesTermsPath, termsText)

		network.Retire(tablet)
		pin, err := network.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_SIDECAR_REVOKE, &bridge.SidecarRevoke{
			SidecarId: tablet.Sidecar().Identity().SidecarId.Bytes(), Reason: bridge.SidecarRevokeReason_SIDECAR_REVOKE_REASON_REMOVED,
		})
		if err != nil {
			t.Fatalf("remove the tablet: %v", err)
		}
		if err := world.T3().SyncGates(ctx, network.NetworkId, pin.GetVersion()); err != nil {
			t.Fatalf("the services hear of the removal: %v", err)
		}
		// the next write turns the repo's key, and the laptop then turns its names
		plan = append(plan, write(userStore4NamesPlanPath))
		took := awaitWorldPathEpoch(ctx, t, 2*time.Minute, laptop, repoId, userStore4NamesPlanPath, 2)
		copied := awaitUserStore4OneEpoch(ctx, t, worker, repo, 2)
		t.Logf("the names turned %s after the write, and stood in one place %s after that", took.Round(time.Millisecond), copied.Round(time.Millisecond))
		if _, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: userStore4NamesDraftPath, Remove: true}); err != nil {
			t.Fatalf("remove the draft: %v", err)
		}
		plan = append(plan, write(userStore4NamesPlanPath))
		list = append(list, write(userStore4NamesListPath), write(userStore4NamesListPath))

		desktop := addUserStore4Device(ctx, t, network, repoId)
		for _, answer := range readUserStore4AtOnce(ctx, desktop, slices.Concat(plan, draft, list)) {
			if version := answer.version; answer.err != nil || answer.info.PushId != version.written.PushId || answer.info.SignerSidecarId != laptopId ||
				answer.info.Drop != nil || !bytes.Equal(answer.content, version.body) {
				t.Errorf("the desktop does not open version %d of %s: %d bytes, %+v, %v", version.written.PathVersion, version.path, len(answer.content), answer.info, answer.err)
			}
			if answer.version.written.PushId == draft[0].written.PushId {
				showUserStore4Text(closing, "desktop", "the letter's first version", answer.content, letterText)
			}
		}
		for path, count := range map[string]int{userStore4NamesPlanPath: len(plan), userStore4NamesDraftPath: len(draft)} {
			history, err := desktop.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
			if err != nil {
				t.Fatalf("the desktop reads the history of %s: %v", path, err)
			}
			shown := 0
			for _, version := range history.Versions {
				if !version.Removed {
					shown += 1
				}
			}
			if shown != count || !history.Whole || history.BelowUnknown {
				t.Errorf("the desktop's history of %s shows %d versions of %d, whole %t, unknown below %t", path, shown, count, history.Whole, history.BelowUnknown)
			}
			closing.Screens().Showed("desktop", "history of "+path, fmt.Sprintf("%d versions", shown))
			closing.Screens().Says("desktop", "history of "+path, fmt.Sprintf("%d versions", count))
		}
		if t.Failed() {
			t.FailNow()
		}

		drops := map[string]sidecar.Id{userStore4NamesDraftPath: dropUserStore4Now(ctx, t, worker, repo, len(draft), userStore4NamesDraftPath)}
		archiveDrop := dropUserStore4Now(ctx, t, worker, repo, len(plan)+len(list), userStore4NamesPlanPath, userStore4NamesListPath)
		drops[userStore4NamesPlanPath], drops[userStore4NamesListPath] = archiveDrop, archiveDrop

		phone := addUserStore4Device(ctx, t, network, repoId)
		// evs reads a repo's drops once in five seconds. The list has no version from before the turn, so what this wait
		// reads tells the phone nothing of the older names.
		userRecoveryWait(ctx, t, "evs to meet the drops", func() (bool, error) {
			answer := readUserStore4AtOnce(ctx, phone, list[:1])[0]
			var dropped *sidecar.EvsDroppedError
			return errors.As(answer.err, &dropped), answer.err
		})
		for name, reader := range map[string]*sidecar.EvsRepo{"phone": phone, "desktop": desktop} {
			for _, answer := range readUserStore4AtOnce(ctx, reader, slices.Concat(plan, draft, list)) {
				var dropped *sidecar.EvsDroppedError
				if !errors.As(answer.err, &dropped) || dropped.Drop.DropId != drops[answer.version.path] || len(answer.content) != 0 {
					t.Errorf("the %s reads %d bytes of version %d of %s, which was dropped: %v", name, len(answer.content), answer.version.written.PathVersion, answer.version.path, answer.err)
				}
			}
			newest := plan[len(plan)-1]
			var head bytes.Buffer
			info, err := reader.ReadHead(ctx, &sidecar.EvsReadArgs{Path: newest.path, Fresh: true}, &head)
			if err != nil || info.Version <= newest.written.PathVersion || !bytes.Equal(head.Bytes(), newest.body) {
				t.Errorf("the %s's plan after the drop: %+v, %v", name, info, err)
			}
			userStoreRetentionRead(ctx, t, reader, terms, laptopId)
			showUserStore4Text(closing, name, "the terms", readUserStore4AtOnce(ctx, reader, []userStoreRetentionVersion{terms})[0].content, termsText)
		}

		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				laptopId: "laptop", tablet.Sidecar().Identity().SidecarId: "tablet",
				network.Devices()[2].Sidecar().Identity().SidecarId: "desktop", network.Devices()[3].Sidecar().Identity().SidecarId: "phone",
			},
			files: []*caseRepoFile{{repo: phone, path: terms.path, versions: []*caseFileWrite{{"laptop", len(terms.body)}}}},
			statements: []string{
				"sidecar_admit by laptop", "repo_create by laptop", "repo_grant by laptop", "sidecar_revoke by laptop",
				"sidecar_admit by laptop", "sidecar_admit by laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Runs the copy of the repo's turned names, as taskworker does, until main's names stand in epoch alone.
func awaitUserStore4OneEpoch(ctx context.Context, t testing.TB, worker *evsConcurrencyWorker, repo *sidecar.EvsRepo, epoch uint64) time.Duration {
	t.Helper()
	refId, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatal(err)
	}
	clusterId, err := worker.repoClusterId(ctx, repo.RepoId())
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := worker.host.Blobs.Cluster(clusterId)
	if err != nil {
		t.Fatal(err)
	}
	// no plan funds a copy, so its writes wait for what the cluster's loop allots
	budget, stopBudget := userStoreRetentionBudget(ctx, t, worker)
	defer stopBudget()
	host := *worker.host
	host.Budget = budget
	settings := evsservice.DefaultEvsSettings()
	settings.InstanceFormat = sidecar.EvsRepoFormat2
	heads := evsservice.NewHeadStore(host.ClockOrReal(), nil, nil, settings, sidecar.NewNoopLogger())
	started := time.Now()
	copyCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := s5Wait(copyCtx, func() error {
		result, err := evsservice.RunPathEpochCopy(copyCtx, &host, &evsservice.EvsEpochCopyDeps{Settings: settings}, evsservice.EvsEpochCopyArgs(repo.RepoId(), refId, epoch))
		if err != nil {
			return fmt.Errorf("the copy's run: %+v, %w", result, err)
		}
		head, err := heads.ReadCluster(copyCtx, cluster, repo.RepoId(), refId)
		if err != nil {
			return err
		}
		if names := head.Head.GetPathEpoch(); names.GetCurrent() != epoch || len(names.GetSources()) != 0 {
			return fmt.Errorf("they stand at %v after %+v", names, result)
		}
		return nil
	}); err != nil {
		t.Fatalf("the repo's names don't stand in one place: %v", err)
	}
	return time.Since(started)
}

// The repo on a computer or phone that Dana sets up now, once it can open what is written there.
func addUserStore4Device(ctx context.Context, t testing.TB, network *WorldNetwork, repoId sidecar.Id) *sidecar.EvsRepo {
	t.Helper()
	added, err := network.AddSidecars(ctx, 1, nil)
	if err != nil {
		t.Fatalf("set up another device: %v", err)
	}
	if err := network.Admit(ctx, []*sidecart3.T3Device{added[0]}); err != nil {
		t.Fatal(err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, added[0], repoId, 2, defaultWorldKeysSettings()); err != nil {
		t.Fatal(err)
	}
	client, err := added[0].EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	return client.Repo(repoId)
}

// What one read by number answered.
type userStore4Answer struct {
	version userStoreRetentionVersion
	info    *sidecar.EvsFileInfo
	content []byte
	err     error
}

// Reads each version by its number, all at the same time.
func readUserStore4AtOnce(ctx context.Context, repo *sidecar.EvsRepo, versions []userStoreRetentionVersion) []*userStore4Answer {
	answers := make([]*userStore4Answer, len(versions))
	var group sync.WaitGroup
	for index, version := range versions {
		group.Go(func() {
			var content bytes.Buffer
			info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: version.path, Version: version.written.PathVersion, Fresh: true}, &content)
			answers[index] = &userStore4Answer{version: version, info: info, content: content.Bytes(), err: err}
		})
	}
	group.Wait()
	return answers
}

// Tells the close the first line of what a device read there, and what it has to say.
func showUserStore4Text(closing *caseClose, device string, screen string, content []byte, text string) {
	line, _, _ := bytes.Cut(content, []byte("\n"))
	closing.Screens().Showed(device, screen, string(line))
	closing.Screens().Says(device, screen, text)
}

// Drops the history of paths with no window, while the worker answers its dry run, and gives the drop's id.
func dropUserStore4Now(ctx context.Context, t testing.TB, worker *evsConcurrencyWorker, repo *sidecar.EvsRepo, versionCount int, paths ...string) sidecar.Id {
	t.Helper()
	done, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := worker.runDryRuns(ctx, repo.RepoId(), 50*time.Millisecond, done)
		finished <- err
	}()
	preview, err := repo.DropHistoryPreview(ctx, &sidecar.EvsDropPreviewArgs{Paths: paths})
	close(done)
	if workerErr := <-finished; err != nil || workerErr != nil {
		t.Fatalf("the dry run of %q: %v, %v", paths, err, workerErr)
	}
	if preview.VersionCount != uint64(versionCount) {
		t.Errorf("the dry run of %q lists %d versions, want %d", paths, preview.VersionCount, versionCount)
	}
	result, err := repo.DropHistory(ctx, &sidecar.EvsDropHistoryArgs{
		PreviewId: preview.PreviewId, ConfirmPath: sidecar.EvsDropConfirmText(preview), Now: true, ConfirmNow: sidecar.EvsDropConfirmNow,
	})
	if err != nil || len(result.Pushes) != 1 {
		t.Fatalf("drop the history of %q: %+v, %v", paths, result, err)
	}
	return result.Pushes[0].DropId
}
