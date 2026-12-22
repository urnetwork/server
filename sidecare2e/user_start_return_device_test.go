//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// START-6's other ways for a laptop to come back (INTEGRATION.md 10.10): the team removed it while it was closed, and its
// state folder was put on another computer. The team and the laptop are user_start_return_month_test.go's.

package sidecare2e

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computer"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Runs a case with acme and Cleo's laptop in it, on one release of ur.
func runUserStart6(t *testing.T, host int, act func(ctx context.Context, t testing.TB, closing *caseClose, sent *userStart6Sent, team *userStart6Team, laptop *userStart6Laptop)) {
	run := newUserVariantRun(t, "START-6", userVariantHosted)
	kit := newReleaseKit(t, host)
	release := kit.promote(t, updMake(t, kit, kit.pair(t, 1), updRelease2, nil, nil))
	// the test's own folder is there before the close looks at what the case leaves
	t.TempDir()
	closing := newCaseClose(t, "START-6", nil)
	sent := &userStart6Sent{}
	e2eTestEnv().Run(t, func(outer testing.TB) {
		tb := &inst1Scope{TB: outer}
		defer tb.close()
		world := newUserOffWorld(t, tb, kit, release, userStart6Settings(sent))
		ctx, cancel := world.World.StepContext(t.Context(), 7*time.Minute)
		defer cancel()
		team := openUserStart6Team(ctx, tb, world)
		laptop := team.openLaptop(ctx, tb, nil)
		cutUserStart(tb, run, world.World, WorldBlockEvs)
		act(ctx, tb, closing, sent, team, laptop)
		closing.finish(ctx, tb)
	})
	run.Complete()
}

// The network of the case at its close: acme, whose log holds what set it up and then the statements named.
func (self *userStart6Team) atClose(laptop *userStart6Laptop, written int, statements ...string) *caseNetwork {
	return &caseNetwork{
		network: self.T3Network, client: self.ana.Follower().Client(),
		deviceNames: map[sidecar.Id]string{
			self.ana.Sidecar().Identity().SidecarId: "Ana's laptop", self.desktop.Sidecar().Identity().SidecarId: "Cleo's desktop",
			laptop.Binding.SidecarId: "Cleo's laptop",
		},
		files: []*caseRepoFile{{repo: self.repo, path: userStart6SharedPath, versions: []*caseFileWrite{{deviceName: "Cleo's laptop", byteCount: written}}}},
		statements: append([]string{
			"repo_create(directory) by Ana's laptop", "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop",
			"repo_create by Ana's laptop", "repo_grant by Ana's laptop", "sidecar_admit by Cleo's desktop",
		}, statements...),
	}
}

// START-6, also: Cleo's desktop removes the laptop while it is closed. The laptop learns so when it opens, keeps the notes
// it had read, and gets nothing the team wrote since.
func TestE2eUserStart6Removed(t *testing.T) {
	runUserStart6(t, 142, func(ctx context.Context, t testing.TB, closing *caseClose, sent *userStart6Sent, team *userStart6Team, laptop *userStart6Laptop) {
		laptop.unit(ctx, t, "stop")
		desktop := team.desktop.Sidecar()
		plan, err := desktop.PreviewDeviceRevoke(ctx, laptop.Binding.SidecarId, sidecar.DeviceRevokeLost, time.Time{}, 0)
		if err != nil {
			t.Fatalf("Cleo's desktop previews the laptop's removal: %v", err)
		}
		if _, err := desktop.RevokeDevicePlan(ctx, plan.PlanId, nil, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("Cleo's desktop removes the laptop: %v", err)
		}
		const awayPath, away = "meeting-1.txt", "What acme wrote once Cleo's laptop was gone\n"
		team.position(ctx, t)
		team.rotateAndWrite(ctx, t, awayPath, away)

		sent.clear()
		laptop.unit(ctx, t, "start")
		laptop.unlockWith(ctx, t, 0, userStart6OldPass)
		const removed = "revoked (signed)"
		screen := laptop.awaitStatus(ctx, t, "that the laptop is out of acme", func(screen string) bool {
			return strings.Contains(screen, removed) || strings.Contains(screen, "unenrolled (")
		})
		closing.Screens().Showed("Cleo's laptop", "status", screen)
		updSays(t, "ur status", screen, removed)

		// the clone she had stays hers, and neither git nor ur brings it anything
		if read := laptop.git(ctx, t, 0, "show", "main:"+userStart6SharedPath); read != userStart6Shared {
			t.Errorf("the removed laptop's clone reads %q", read)
		}
		fetched, err := laptop.Run(ctx, &computer.Command{Argv: []string{"git", "-C", laptop.notes, "fetch", "origin"}, Env: laptop.Env})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("the removed laptop's fetch ends with %d:\n%s%s", fetched.Exit, fetched.Stdout, fetched.Stderr)
		laptop.requireRefused(ctx, t, "the removed laptop", "git", "-C", laptop.notes, "show", "refs/remotes/origin/"+userStart6AwayRef+":"+awayPath)
		laptop.requireRefused(ctx, t, "the removed laptop", "ur", "evs", "log", team.repo.RepoId().String(), "--ref="+userStart6AwayRef, awayPath)
		laptop.requireRefused(ctx, t, "the removed laptop", "git", "clone", "--quiet", "--branch="+userStart6AwayRef, laptop.address, laptop.Home()+"/again")
		if err := filepath.WalkDir(laptop.Host(laptop.Home()), func(name string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			data, err := os.ReadFile(name)
			if err == nil && strings.Contains(string(data), strings.TrimSpace(away)) {
				t.Errorf("the removed laptop holds the note written since in %s", name)
			}
			// a file its daemon took away meanwhile holds nothing
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		sent.requireNothing(t, "once it was removed")
		if row := team.ana.Follower().Client().State().SidecarRow(laptop.Binding.SidecarId); row != nil && row.GetRevokedAt() == 0 {
			t.Errorf("the laptop still stands in acme: %+v", row)
		}
		laptop.unit(ctx, t, "stop")

		written := team.closeNotes(closing, &userStart6Note{kind: "shared notes", path: userStart6SharedPath, content: userStart6Shared},
			&userStart6Note{kind: "meeting", path: awayPath, content: away, ref: userStart6AwayRef})
		closing.Screens().Says("Cleo's laptop", "status", removed)
		closing.expect(team.atClose(laptop, written, "sidecar_admit by Cleo's desktop", "sidecar_revoke by Cleo's desktop"))
	})
}

// `ur login --device` with more flags and Cleo's yes in her browser, which ends with exit. Answers the screen.
func (self *userStart6Laptop) loginAgain(ctx context.Context, t testing.TB, exit int, flags ...string) string {
	t.Helper()
	terminal := self.Open(ctx, t, append([]string{"ur", "login", "--device"}, flags...)...)
	if exit == 0 {
		return self.login(ctx, t, terminal)
	}
	self.Expect(ctx, t, terminal, "Approve only if the page shows this code:\r\n\r\n")
	self.Expect(ctx, t, terminal, "\r\n")
	prompt := userOffLoginPrompt.FindStringSubmatch(terminal.Screen())
	if prompt == nil {
		t.Fatalf("the %s's login shows no page and codes: %q", self.Name, terminal.Screen())
	}
	self.World.ConsentLogin(ctx, t, self.Name, prompt[2], prompt[3])
	return self.Finish(ctx, t, terminal, exit)
}

// START-6, also: Cleo puts a backup of the laptop's state folder on a new laptop. It does not run as the old one until she
// signs in with --replace, which makes it the same device under a client of its own and ends the old laptop.
func TestE2eUserStart6OtherHardware(t *testing.T) {
	runUserStart6(t, 143, func(ctx context.Context, t testing.TB, closing *caseClose, sent *userStart6Sent, team *userStart6Team, laptop *userStart6Laptop) {
		backup := filepath.Join(t.TempDir(), "backup")
		laptop.unit(ctx, t, "stop")
		laptop.copyOut(ctx, t, backup, ".")
		laptop.unit(ctx, t, "start")
		laptop.unlockWith(ctx, t, 0, userStart6OldPass)
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)

		on := &userStart6Laptop{userOffComputer: team.world.LayOut(t, "new laptop", computetest.FakeInstallByScript, nil), address: laptop.address}
		if err := on.WriteFile("/etc/machine-id", []byte(strings.Repeat("0", 31)+"2\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		updInstall(ctx, t, on.userOffComputer, computer.SudoFree)
		on.copyIn(ctx, t, backup, ".")
		on.Do(ctx, t, 0, "ur", "install-daemon")
		on.unit(ctx, t, "start")
		on.unlockWith(ctx, t, 0, userStart6OldPass)
		on.AwaitState(ctx, t, sidecar.SidecarStateUnenrolled, "")
		on.requireRefused(ctx, t, "the restored laptop", "ur", "evs", "log", team.repo.RepoId().String(), userStart6SharedPath)

		const asks = "restored or copied state: enroll with --replace"
		screen := on.loginAgain(ctx, t, 1)
		closing.Screens().Showed("Cleo's new laptop", "sign-in", screen)
		updSays(t, "ur login on the restored state", screen, asks)
		on.AwaitState(ctx, t, sidecar.SidecarStateUnenrolled, "")

		on.loginAgain(ctx, t, 0, "--replace")
		on.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		on.Binding = awaitUserStartSelectionBinding(ctx, t, on.networks, team.NetworkId, on.Name)
		if on.Binding.SidecarId != laptop.Binding.SidecarId || on.Binding.Generation != laptop.Binding.Generation+1 || on.Binding.ClientId == laptop.Binding.ClientId {
			t.Errorf("the replacement is bound as %s generation %d on client %s, and the old laptop was %s generation %d on client %s", on.Binding.SidecarId,
				on.Binding.Generation, on.Binding.ClientId, laptop.Binding.SidecarId, laptop.Binding.Generation, laptop.Binding.ClientId)
		}
		on.notes = on.Home() + "/notes"
		on.Do(ctx, t, 0, "git", "clone", "--quiet", on.address, on.notes)
		if read := on.git(ctx, t, 0, "show", "origin/main:"+userStart6SharedPath); read != userStart6Shared {
			t.Errorf("the new laptop reads the notes as %q", read)
		}

		// the old laptop is no device of acme's any more, and what it writes goes nowhere
		sent.clear()
		laptop.unit(ctx, t, "restart")
		laptop.unlockWith(ctx, t, 0, userStart6OldPass)
		laptop.AwaitState(ctx, t, sidecar.SidecarStateUnenrolled, sidecar.SidecarReasonRefused)
		laptop.commit(ctx, t, "late.txt", "Written on the old laptop\n", "Write on the old laptop")
		late, err := laptop.Run(ctx, &computer.Command{Argv: []string{"git", "-C", laptop.notes, "push", "origin", "main"}, Env: laptop.Env})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("the old laptop's push ends with %d:\n%s%s", late.Exit, late.Stdout, late.Stderr)
		sent.requireNothing(t, "once the new one took its place")
		if devices := model.GetSidecarIdentity(ctx, team.NetworkId, server.Id(on.Binding.SidecarId), 0); devices == nil || devices.Status != model.SidecarIdentityStatusActive {
			t.Errorf("the replaced device does not stand at api: %+v", devices)
		}
		laptop.unit(ctx, t, "stop")
		on.unit(ctx, t, "stop")

		written := team.closeNotes(closing, &userStart6Note{kind: "shared notes", path: userStart6SharedPath, content: userStart6Shared})
		closing.Screens().Says("Cleo's new laptop", "sign-in", asks)
		closing.expect(team.atClose(laptop, written, "sidecar_admit by Cleo's desktop"))
	})
}
