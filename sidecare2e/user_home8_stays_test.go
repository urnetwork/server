//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8 before the move: a hosted log stays after the plan ends until the person moves it home, and what a network may
// still do with our copy of its files: one whose plan ended reads them until their day, and one that never paid goes on as
// before (owner decision 1188).

package sidecare2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// Sam cancels Pro and has not moved his log home. The log stays and takes what his laptop signs. His files stay too, for
// the 30 days he is told: his laptop reads them, and our servers take no new one. No window of a move starts. Ada, whose
// log our servers held before networks kept their own, never paid: no day counts for her and no limit holds, and she
// writes and reads as before.
func TestE2eHome8LogStays(t *testing.T) {
	requireUserSdkFixture(t)
	binary := requireUserTierStorageCli(t)
	closing := newCaseClose(t, "HOME-8", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		world, _ := newUserHome8World(t, closing.join)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		journey := newUserHome8Journey(ctx, t, world, closing)
		defer journey.jobs.close()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		capture := closing.currentCapture()
		sam, ada := journey.open(ctx, "sam", capture.CanaryText("Sam's hosted notebook")), journey.open(ctx, "ada", capture.CanaryText("Ada's old notebook"))
		if plan := model.GetNetworkStoragePlan(ctx, ada.NetworkId); plan.Tier != model.NetworkTierFree || plan.OnCredits {
			t.Fatalf("Ada, who never paid, is on the storage plan %+v", plan)
		}
		store := openUserHome8Store(t, world)
		store.subscribe(ctx, sam)
		store.cancel(ctx, sam, server.NowUtc().Add(-time.Hour))
		requireUserHomeDowngradeExit(ctx, t, sam.NetworkId, model.NetworkTierPro)
		for _, network := range journey.networks {
			journey.count(ctx, network)
		}
		journey.pass(ctx)
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}

		laptopOf := func(network *userHome8Network) string { return network.Name + "'s laptop" }

		// 1. Sam's files have their 30 days, and Ada's no end. Each is told so, by mail and on the laptop.
		journey.requireNoGrace(ctx, sam, ada)
		journey.requirePlanEnd(ctx, sam, true, journey.looked)
		journey.requireNoPlanEnd(ctx, ada)
		journey.requireMails(ctx)
		for _, network := range journey.networks {
			journey.requireShown(ctx, network)
			journey.requireStays(ctx, network)
			says := []string{"mode:       hosted"}
			if network == sam {
				says = append(says, "ended. URnetwork keeps what you stored until "+sam.planEnd.day.UTC().Format("Jan 2, 2006")+" (",
					"You can still read everything. New mail and files need a plan or credit.")
			}
			words := journey.storageStatus(ctx, binary, network)
			if network == ada && (strings.Contains(words, "plan:") || strings.Contains(words, "grace:")) {
				t.Fatalf("ur storage status tells Ada, who never paid, of a plan's end:\n%s", words)
			}
			closing.Screens().Showed(laptopOf(network), "storage status", words)
			closing.Screens().Says(laptopOf(network), "storage status", says...)
		}
		if kept := sam.Owner().Sidecar().StorageStatus().PlanEnd; kept == nil || !kept.Chosen || kept.State != sidecar.QuotaPlanEndStateKept {
			t.Errorf("Sam ended his plan himself, and his laptop has it as %+v", kept)
		}
		closing.Screens().Showed("laptop", "ur storage status", journey.storageStatus(ctx, binary, sam))
		closing.Screens().Says("laptop", "ur storage status", "ended. URnetwork keeps what you stored until "+sam.planEnd.day.UTC().Format("Jan 2, 2006")+" (",
			"You can still read everything. New mail and files need a plan or credit.")
		if shown := journey.storageStatus(ctx, binary, ada); !strings.Contains(shown, "hosted") || strings.Contains(shown, "plan:") || strings.Contains(shown, "grace:") {
			t.Errorf("Ada, for whom no day counts, reads on her laptop:\n%s", shown)
		}

		// 2. Sam reads what he has, and a new file is refused. Ada writes and reads.
		journey.requireReadOnly(ctx, sam)
		const path = "after-the-plan.txt"
		text := capture.CanaryText("Ada's notebook after the plan")
		reader := ada.Owner().Sidecar().Identity().SidecarId
		written := requireUserHomeDowngradeWrite(ctx, t, ada.repo, path, text)
		closing.Screens().Showed(laptopOf(ada), path, requireUserHomeDowngradeRead(ctx, t, ada.repo, path, text, written, reader))
		closing.Screens().Says(laptopOf(ada), path, text)
		for _, network := range journey.networks {
			closing.Screens().Showed(laptopOf(network), userHome8FilePath, journey.requireRead(ctx, network))
			closing.Screens().Says(laptopOf(network), userHome8FilePath, network.text)
		}

		// 3. The log of each takes what its laptop signs.
		for _, network := range journey.networks {
			before, err := model.ConfigTip(ctx, network.NetworkId)
			if err != nil || before == nil {
				t.Fatalf("%s's log: %v, %v", network.Name, before, err)
			}
			if _, err := network.Grant(ctx, network.Owner(), network.repo.RepoId(), network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatalf("%s's log takes no statement: %v", network.Name, err)
			}
			journey.requireSettingsStay(ctx, network, before.GetVersion()+1)
			journey.requireRead(ctx, network)
		}

		expected := []*caseNetwork{}
		for _, network := range journey.networks {
			owner, laptop := network.Owner(), laptopOf(network)
			files := []*caseRepoFile{{repo: network.repo, path: userHome8FilePath, versions: []*caseFileWrite{{deviceName: laptop, byteCount: len(network.text)}}}}
			if network == ada {
				files = append(files, &caseRepoFile{repo: ada.repo, path: path, versions: []*caseFileWrite{{deviceName: laptop, byteCount: len(text)}}})
			}
			expected = append(expected, &caseNetwork{
				network: network.T3Network, client: owner.Follower().Client(),
				deviceNames: map[sidecar.Id]string{owner.Sidecar().Identity().SidecarId: laptop},
				files:       files,
				statements:  []string{"repo_create by " + laptop, "repo_grant by " + laptop, "repo_grant by " + laptop},
			})
		}
		// both at once: the two draw on one transfer ledger
		closing.expect(expected...)
		closing.finish(ctx, t)
	})
}

// What ur storage status prints in the owner's terminal on the network's laptop.
func (self *userHome8Journey) storageStatus(ctx context.Context, binary string, network *userHome8Network) string {
	t := self.t
	t.Helper()
	cli := newUserPay2CliOf(t, ctx, binary, network.Owner().Sidecar(), nil)
	for _, method := range sidecar.DaemonStorageMethods(cli.daemon) {
		if err := cli.daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	words, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, "storage", "status"))
	if err != nil {
		t.Fatalf("ur storage status on %s's laptop: %v\n%s", network.Name, err, words)
	}
	return string(words)
}

// After the plan ended and before the move the network's storage stays where it is, and its laptop reads that it can go
// home, with the day of its files where one counts. evs refuses its files only then, at just what is stored, until it pays.
func (self *userHome8Journey) requireStays(ctx context.Context, network *userHome8Network) {
	t := self.t
	t.Helper()
	status, body, err := self.world.T3().Api().Call(ctx, http.MethodGet, "/sidecar/limits", network.Owner().Bearer(), nil)
	limits := &sidecar.QuotaLimits{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, limits) != nil || limits.Tier != string(model.NetworkTierFree) ||
		limits.StorageRule != sidecar.QuotaStorageRuleStays || limits.StorageHosted == nil || !*limits.StorageHosted || limits.Limits["storage"] != -1 ||
		limits.GraceKind != "" || !limits.StorageHomeOpen || !network.planEnd.shows(limits.PlanEnd, network.fell) {
		t.Fatalf("%s's laptop reads where the storage is after the plan as HTTP %d, %s, %v, want %+v", network.Name, status, body, err, network.planEnd)
	}
	refusal, err := worldStorageOverLimit(ctx, network.NetworkId)
	if err != nil || (refusal != nil) != (network.planEnd != nil) {
		t.Fatalf("%s's files, whose day is %+v, are refused as %+v, %v", network.Name, network.planEnd, refusal, err)
	}
	if refusal != nil && (refusal.LimitKey != "storage" || refusal.Limit < int64(len(network.text)) || refusal.Used != refusal.Limit || !refusal.Upgrade) {
		t.Fatalf("%s's new files are refused as %+v", network.Name, refusal)
	}
}
