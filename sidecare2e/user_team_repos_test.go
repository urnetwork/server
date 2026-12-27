//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEAM-1: the directory and the team record, which the Team's devices file with nobody asked.

package sidecare2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// TEAM-1's directory and team record, which Ana's laptop files with nobody asked once she has made the team (§7.5, §8.8;
// owner decision 303). The laptop stops between the two: the directory stands, no record does, and its next start files the
// record alone. She then deletes the record, which a Team may to decline it, and neither her laptop's next start nor Ben's
// desk, an Admin's that finds the team without one, files another.
func TestE2eUserTeam1FilesItsRepos(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-1", 2, "")
	closing := newCaseClose(t, "TEAM-1", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: the case makes the team's two repos and deletes one"
	closing.leaveOut("the case moves no file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case shows no person a screen: it reads the network's log as each device verified it", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.CaseClose = closing
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "files-its-repos", 1, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		// the laptop runs no evs before the case says so
		settings.LateDirectory = true
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("make Ana's team: %v", err)
		}
		ana := team.Owner.Devices()[0]
		requireUserTeam1Repos(t, "a team whose laptop runs no evs yet", ana, 0, 0)

		// api's answer to the directory the laptop files is lost: it finds the one it filed and files no other
		filed := qualification.disturb(t, world, userLostStatement(ana.Sidecar().Identity().ClientId))
		stopUserTeam1BetweenRepos(ctx, t, world, ana)
		filed()
		requireUserTeam1Repos(t, "after a stop between the two", ana, 1, 0)
		first, err := worldTeamReposOf(ana.Follower().Client().State(), protocol.RepoKind_REPO_KIND_DIRECTORY)
		if err != nil {
			t.Fatal(err)
		}
		if err := team.awaitTeamRepos(ctx, ana); err != nil {
			t.Fatalf("the laptop's next start: %v", err)
		}
		requireUserTeam1Repos(t, "after the next start", ana, 1, 1)
		if team.DirectoryId() != first[0] {
			t.Fatalf("the directory is %s, and %s before the stop", team.DirectoryId(), first[0])
		}

		record, err := team.RecordRepo(ana)
		if err != nil {
			t.Fatal(err)
		}
		// filed by the laptop's own act, as `ur evs delete` files it, and not by the world's poster, which keeps nothing it
		// heard no answer to
		record = record.FiledBy(ana.Sidecar().ConfirmedStatements(nil))
		// or its answer to the deletion, which the laptop then calls pending. The log holds it once, and evs follows it once
		// Ana asks again
		if qualification.falls() {
			lost := qualification.put(t, world, userLostStatement(ana.Sidecar().Identity().ClientId))
			if err := record.Delete(ctx, false); !errors.Is(err, sidecar.ErrSidecarActPending) {
				t.Fatalf("Ana deletes the team record and no answer comes: %v", err)
			}
			lost()
			userPostAgain(ctx, t, ana.Sidecar())
			// the laptop has read its deletion in the log by the time she asks, so it files no second one
			userTeamTip(ctx, t, ana)
		}
		if err := record.Delete(ctx, false); err != nil {
			t.Fatalf("Ana deletes the team record: %v", err)
		}
		if state, err := worldEvsRepoState(ctx, world, team.RecordId()); err != nil || state != protocol.EvsRepoState_EVS_REPO_DELETED {
			t.Fatalf("the deleted team record is %s at evs: %v", state, err)
		}
		if err := ana.Restart(ctx); err != nil {
			t.Fatalf("restart Ana's laptop: %v", err)
		}
		if _, err := ana.EvsClient(); err != nil {
			t.Fatal(err)
		}
		ben, invite := userTeam3Admin(ctx, t, world, team, ana)
		defer invite.invite.Erase()
		desk := userTeamIdpAdmitDevice(t, ctx, team, ben, invite)
		if _, err := desk.EvsClient(); err != nil {
			t.Fatal(err)
		}
		if !desk.Follower().Client().State().IsConfigWriter(desk.Sidecar().Identity().SidecarId) {
			t.Fatal("Ben's desk may not file for the team")
		}
		// a repo Ben makes: his desk and the laptop have looked at the config again by the time both hold it
		if _, err := team.CreateRepo(ctx, desk, protocol.RepoKind_REPO_KIND_GENERAL); err != nil {
			t.Fatalf("Ben makes a repo: %v", err)
		}
		if err := team.Sync(ctx, desk.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		for _, device := range []*sidecart3.T3Device{ana, desk} {
			requireUserTeam1Repos(t, "after the deletion, by "+device.Name, device, 1, 1)
			if repo := userTeam1LiveRecord(t, device); repo != nil {
				t.Fatalf("%s sees a live team record %x after its deletion", device.Name, repo.GetRepoId())
			}
		}

		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(), deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "Ana's laptop", desk.Sidecar().Identity().SidecarId: "Ben's desk",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			// the team record is stated by the directory's line, and a second one would be one too many
			statements: []string{
				"repo_create(directory) by Ana's laptop", "repo_delete by Ana's laptop", "member_admit by Ana's laptop",
				"admin_set by Ana's laptop", "sidecar_admit by Ana's laptop", "repo_create by Ben's desk",
			},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// TEAM-1's directory and team record with two of Ana's devices that start evs at the same moment, neither having seen the
// other file: the log takes the desk's of each, and the laptop, whose own the log refuses, goes on with those. A start of
// both at once later files nothing more.
func TestE2eUserTeam1TwoDevicesFileAtOnce(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-1", 2, "")
	closing := newCaseClose(t, "TEAM-1", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: the case makes the team's two repos and a third"
	closing.leaveOut("the case moves no file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case shows no person a screen: it reads the network's log as each device verified it", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.CaseClose = closing
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "files-at-once", 1, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		// the laptop runs no evs before the case says so
		settings.LateDirectory = true
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("make Ana's team: %v", err)
		}
		laptop := team.Owner.Devices()[0]
		requireUserTeam1Repos(t, "a team whose laptop runs no evs yet", laptop, 0, 0)
		desk := fileUserTeam1ReposAtOnce(ctx, t, world, team, laptop, qualification)
		if err := team.awaitTeamRepos(ctx, laptop); err != nil {
			t.Fatal(err)
		}

		for _, device := range []*sidecart3.T3Device{laptop, desk} {
			if err := device.Restart(ctx); err != nil {
				t.Fatalf("restart %s: %v", device.Name, err)
			}
		}
		for _, device := range []*sidecart3.T3Device{laptop, desk} {
			if _, err := device.EvsClient(); err != nil {
				t.Fatal(err)
			}
		}
		// both have looked at the config again by the time they hold another repo
		if _, err := team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL); err != nil {
			t.Fatalf("Ana makes a repo: %v", err)
		}
		if err := team.Sync(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		for _, device := range []*sidecart3.T3Device{laptop, desk} {
			requireUserTeam1Repos(t, "after both filed, by "+device.Name, device, 1, 1)
			directoryIds, err := worldTeamReposOf(device.Follower().Client().State(), protocol.RepoKind_REPO_KIND_DIRECTORY)
			if err != nil || directoryIds[0] != team.DirectoryId() {
				t.Fatalf("%s has the directory %v, not %s: %v", device.Name, directoryIds, team.DirectoryId(), err)
			}
			if record := userTeam1LiveRecord(t, device); record == nil || sidecar.Id(record.GetRepoId()) != team.RecordId() {
				t.Fatalf("%s has the live team record %v, not %s", device.Name, record, team.RecordId())
			}
		}

		closing.expect(&caseNetwork{
			network: team.T3Network, client: laptop.Follower().Client(), deviceNames: map[sidecar.Id]string{
				laptop.Sidecar().Identity().SidecarId: "Ana's laptop", desk.Sidecar().Identity().SidecarId: "Ana's desk",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			// the team record is stated by the directory's line, so one of the laptop's would be one too many
			statements: []string{"sidecar_admit by Ana's laptop", "repo_create(directory) by Ana's desk", "repo_create by Ana's laptop"},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// TEAM-1's team record with a laptop that stops right after it filed the record's creation and does not come back: evs holds
// no such repo, and the log takes no second record. Ana's desk, another device of an Owner's, makes the very record the
// laptop filed, with nobody asked and nothing more filed (§8.8, KF1), and lets the laptop in when that starts again.
func TestE2eUserTeam1DeskFinishesTheRecord(t *testing.T) {
	qualification := qualifyUserTeam(t, "TEAM-1", 1, "")
	closing := newCaseClose(t, "TEAM-1", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: the case makes the team's two repos"
	closing.leaveOut("the case moves no file", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case shows no person a screen: it reads the network's log as each device verified it", sidecartest.CaseCheckScreen)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.CaseClose = closing
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()

		settings := DefaultWorldTeamSettings()
		settings.Name, settings.OwnerDeviceCount, settings.Tags = "record-left-keying", 1, nil
		settings.SidecarLimits["config_bases_per_min"] = 6000
		// the laptop runs no evs before the case says so
		settings.LateDirectory = true
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatalf("make Ana's team: %v", err)
		}
		laptop := team.Owner.Devices()[0]
		barriers := world.T3().Net().Barriers()
		site := sidecartest.BarrierSite("team_record.file.after", laptop.Sidecar().Identity().SidecarId.String())
		if err := barriers.Arm(site, "", 0); err != nil {
			t.Fatal(err)
		}
		if _, err := laptop.EvsClient(); err != nil {
			t.Fatal(err)
		}
		if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
			t.Fatalf("the laptop never filed the team record: %v", err)
		}
		left := userTeam1LiveRecord(t, laptop)
		if left == nil {
			t.Fatal("the laptop filed no team record")
		}
		recordId := sidecar.Id(left.GetRepoId())
		if state, err := worldEvsRepoState(ctx, world, recordId); err == nil {
			t.Fatalf("the record the laptop only filed is %s at evs", state)
		}

		added, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
			Root: team.Owner.Root, MemberId: team.Owner.MemberId, Count: 1,
			Settings: func(name string, settings *sidecar.SidecarSettings) {
				if settings.Evs == nil {
					settings.Evs = sidecar.DefaultEvsSettings()
				}
				settings.Evs.TeamRepoOtherWait = 5 * time.Second
			},
		})
		if err != nil {
			t.Fatalf("enroll Ana's desk: %v", err)
		}
		if err := team.AdmitMemberDevices(ctx, team.Owner, nil, added); err != nil {
			t.Fatalf("Ana admits her desk: %v", err)
		}
		desk := added[0]
		// a start asks api for the tier; the desk's last came before it was in any network
		if err := desk.Restart(ctx); err != nil {
			t.Fatalf("start the desk in its team: %v", err)
		}
		// the laptop stops for good: what it was about to do goes on without it, and makes nothing
		stopped := laptop.Restart(ctx)
		if err := barriers.Release(site); err != nil {
			t.Fatal(err)
		}
		if stopped != nil {
			t.Fatalf("stop the laptop: %v", stopped)
		}
		qualification.checkpoint(t, world, WorldBlockEvs)

		if err := team.awaitTeamRepos(ctx, desk); err != nil {
			t.Fatalf("the desk leaves the team without a record: %v", err)
		}
		if team.RecordId() != recordId {
			t.Fatalf("the team record is %s, and the laptop filed %s", team.RecordId(), recordId)
		}
		if _, err := worldKeysAwaitGeneration(ctx, desk, recordId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("the desk holds no key to the record it made: %v", err)
		}
		requireUserTeam1Repos(t, "by the desk", desk, 1, 1)

		if _, err := laptop.EvsClient(); err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, recordId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("the desk does not let the laptop in to the record: %v", err)
		}
		if err := team.Sync(ctx, desk.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		requireUserTeam1Repos(t, "by the laptop, back again", laptop, 1, 1)

		closing.expect(&caseNetwork{
			network: team.T3Network, client: desk.Follower().Client(), deviceNames: map[sidecar.Id]string{
				laptop.Sidecar().Identity().SidecarId: "Ana's laptop", desk.Sidecar().Identity().SidecarId: "Ana's desk",
			},
			draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
			// the team record is stated by the directory's line, so one of the desk's would be one too many
			statements: []string{"repo_create(directory) by Ana's laptop", "sidecar_admit by Ana's laptop"},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}

// Has the laptop about to file the directory while Ana admits a desk, which waits no minute for it, and answers the desk.
// Both are about to file the directory, and then the team record, before either is filed: the desk's lands, and then the
// laptop comes to a log that holds it. A chaos run loses api's answer to one of the desk's two, which the desk then finds
// in the log as its own and goes on with.
func fileUserTeam1ReposAtOnce(ctx context.Context, t testing.TB, world *World, team *WorldTeam, laptop *sidecart3.T3Device,
	qualification *userTeamQualification,
) *sidecart3.T3Device {
	t.Helper()
	barriers := world.T3().Net().Barriers()
	site := func(point string, device *sidecart3.T3Device) string {
		return sidecartest.BarrierSite(point, device.Sidecar().Identity().SidecarId.String())
	}
	const directory, record = "team_directory.file", "team_record.file"
	arm := func(sites ...string) {
		for _, site := range sites {
			if err := barriers.Arm(site, "", 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	held := func(site string) {
		if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
			t.Fatalf("no device came to %s: %v", site, err)
		}
	}
	release := func(site string) {
		if err := barriers.Release(site); err != nil {
			t.Fatal(err)
		}
	}
	arm(site(directory+".before", laptop), site(record+".before", laptop))
	if _, err := laptop.EvsClient(); err != nil {
		t.Fatal(err)
	}
	held(site(directory+".before", laptop))

	added, err := team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Root: team.Owner.Root, MemberId: team.Owner.MemberId, Count: 1,
		Settings: func(name string, settings *sidecar.SidecarSettings) {
			if settings.Evs == nil {
				settings.Evs = sidecar.DefaultEvsSettings()
			}
			settings.Evs.TeamRepoOtherWait = time.Millisecond
		},
	})
	if err != nil {
		t.Fatalf("enroll Ana's desk: %v", err)
	}
	if err := team.AdmitMemberDevices(ctx, team.Owner, nil, added); err != nil {
		t.Fatalf("Ana admits her desk: %v", err)
	}
	desk := added[0]
	// a start asks api for the tier; the desk's last came before it was in any network
	if err := desk.Restart(ctx); err != nil {
		t.Fatalf("start the desk in its team: %v", err)
	}
	arm(site(directory+".before", desk), site(record+".before", desk))
	kinds := map[string]protocol.RepoKind{directory: protocol.RepoKind_REPO_KIND_DIRECTORY, record: protocol.RepoKind_REPO_KIND_TEAM_RECORD}
	if _, err := desk.EvsClient(); err != nil {
		t.Fatal(err)
	}
	for _, point := range []string{directory, record} {
		held(site(point+".before", desk))
		held(site(point+".before", laptop))
		if qualification.falls() {
			lost := qualification.put(t, world, userLostStatement(desk.Sidecar().Identity().ClientId))
			release(site(point+".before", desk))
			userRecoveryWait(ctx, t, "the desk's "+point+" in the log", func() (bool, error) {
				config := desk.Follower().Client()
				if err := config.CatchUp(ctx); err != nil {
					return false, err
				}
				ids, err := worldTeamReposOf(config.State(), kinds[point])
				return len(ids) == 1, err
			})
			lost()
			release(site(point+".before", laptop))
			if point == directory {
				held(site(record+".before", laptop))
			}
			continue
		}
		arm(site(point+".after", desk))
		release(site(point+".before", desk))
		held(site(point+".after", desk))
		release(site(point+".before", laptop))
		if point == directory {
			// refused its own directory, the laptop takes the desk's and comes to the team record before the desk does
			held(site(record+".before", laptop))
		}
		release(site(point+".after", desk))
	}
	return desk
}

// Starts evs on the laptop, and restarts it once it has made the directory and is about to file the team record.
func stopUserTeam1BetweenRepos(ctx context.Context, t testing.TB, world *World, laptop *sidecart3.T3Device) {
	t.Helper()
	barriers := world.T3().Net().Barriers()
	site := sidecartest.BarrierSite("team_record.file.before", laptop.Sidecar().Identity().SidecarId.String())
	if err := barriers.Arm(site, "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := laptop.EvsClient(); err != nil {
		t.Fatal(err)
	}
	if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
		t.Fatalf("the laptop never came to the team record: %v", err)
	}
	restarted := laptop.Restart(ctx)
	// what the stopped laptop was about to do goes on without it, and files nothing
	if err := barriers.Release(site); err != nil {
		t.Fatal(err)
	}
	if restarted != nil {
		t.Fatalf("restart the laptop: %v", restarted)
	}
}

// Holds the config, as device verified it, to so many directories and team records, deleted ones included.
func requireUserTeam1Repos(t testing.TB, when string, device *sidecart3.T3Device, directoryCount int, recordCount int) {
	t.Helper()
	for kind, count := range map[protocol.RepoKind]int{
		protocol.RepoKind_REPO_KIND_DIRECTORY: directoryCount, protocol.RepoKind_REPO_KIND_TEAM_RECORD: recordCount,
	} {
		ids, err := worldTeamReposOf(device.Follower().Client().State(), kind)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != count {
			t.Fatalf("%s: the log holds %d of %s, want %d", when, len(ids), kind, count)
		}
	}
}

// The live team record in the config device verified, nil for none.
func userTeam1LiveRecord(t testing.TB, device *sidecart3.T3Device) *protocol.AclRepo {
	t.Helper()
	acl, err := device.Follower().Client().State().Acl()
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range acl.Rows().GetRepos() {
		deletion := repo.GetDeletion()
		if repo.GetKind() == protocol.RepoKind_REPO_KIND_TEAM_RECORD && (deletion == nil || deletion.GetDeletedAt() == 0 || deletion.GetRestoredAt() != 0) {
			return repo
		}
	}
	return nil
}
