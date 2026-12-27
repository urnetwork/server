//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-5's log that doesn't resume where it was: what serves a network's authorization log came back from an older copy
// and stays there, as a volume rolled back does (ENC-4). A device that holds more of the log takes nothing of the
// shorter one and says so to its person, once (DESIGN.md §6.4, §7.9's restore row).

package sidecare2e

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Ana owns acme, and Ben reads its shared plan on his phone. The log his phone is served goes back to before Ana's last
// two entries, which the phone holds. A first look says nothing, since what answers may only be behind. A minute on, still
// served the older log, the phone alarms, naming what it holds and what it was shown, and stays where it is: Ben reads and
// writes the plan as before, and no second alarm comes. When the log is whole again the phone follows what Ana does next.
// With chaos the answer to Ben's change is lost, or the phone's first look at the whole log fails.
func TestE2eUserLife5RolledBackLog(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-5", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "LIFE-5", nil)
	bensClock := newCaseWorldClock(t, closing).Skewed("ben's phone", 0)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		defer worldRunConfigLogEffects(world.T3().Context())()
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "acme", 1, nil
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			world.FailProgress(t, "make acme", err, nil)
		}
		ana := team.Owner.Devices()[0]
		benMember, ben := addUserTeam5Member(ctx, t, world, team, ana, "ben")
		// a repo of Ana's that Ben writes too
		share := func() sidecar.Id {
			t.Helper()
			created, err := team.CreateRepo(ctx, ana, protocol.RepoKind_REPO_KIND_GENERAL)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := team.Grant(ctx, ana, created.RepoId(), benMember.MemberId, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatal(err)
			}
			return created.RepoId()
		}
		repoId := share()
		sdkRepo, err := sdk.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		anaFiles, err := ana.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		capture := world.T3().Net().Capture()
		before, after := capture.CanaryText("acme's plan"), capture.CanaryText("ben's change on the older log")
		writeUserTeam5Version(ctx, t, anaFiles.Repo(repoId), "plan.md", before)

		if err := closing.Surprises().Expect("Ben's phone says once that the log it is served ends below what it holds",
			sidecartest.CaseSurpriseAlarm, "^"+string(sidecar.SidecarEventHeadAlarm)+" "+string(sidecar.SidecarHeadAlarmRollback)+`\b`, 1, 1); err != nil {
			t.Fatal(err)
		}
		alarms := make(chan *sdk.SidecarEvent, 16)
		benPhone := openUserSdkPhoneWithApp(ctx, t, space, strings.TrimPrefix(benMember.Root, "Bearer "), func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings,
				func(core *sidecar.SidecarSettings) { core.Clock = bensClock })
			if err != nil {
				t.Fatalf("open Ben's app: %v", err)
			}
			return app
		}, sdk.SidecarComponentEvs)
		defer benPhone.close(t)
		listen := benPhone.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
			if event.Kind == string(sidecar.SidecarEventHeadAlarm) {
				select {
				case alarms <- event:
				default:
				}
			}
		}))
		defer listen.Close()
		userFindAdmitPhone(ctx, t, ben, benPhone.app)
		core := benPhone.app.Core()
		follower := core.ConfigFollower().Client()
		reads := func(want string) {
			t.Helper()
			userRevokeWait(ctx, t, "acme's plan on Ben's phone", func() (bool, error) {
				read := readUserRevokeFile(ctx, t, benPhone.app.GetEvs(), sdkRepo, "plan.md")
				return read.Ok && string(read.Data) == want, fmt.Errorf("%s %s", read.Code, read.Message)
			})
			closing.Screens().Showed("ben's phone", "plan", want)
		}
		reads(before)
		quiet := func(when string) {
			t.Helper()
			select {
			case alarm := <-alarms:
				t.Fatalf("Ben's phone alarmed %s: %+v", when, alarm)
			default:
			}
		}
		// Ben's phone follows Ana's log to its end
		current := func() *bridge.AuthPin {
			t.Helper()
			if err := ana.Follower().Client().CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			tip := ana.Follower().Client().Pin()
			if _, err := follower.WaitFor(ctx, tip.GetVersion()); err != nil {
				t.Fatalf("Ben's phone does not hold the log at %d: %v", tip.GetVersion(), err)
			}
			return tip
		}
		// the vault Ben's phone makes by itself stands before the older log's end
		awaitWorldMemberVault(ctx, t, ana.Follower(), benMember.MemberId)
		older := current()
		sharedId := share()
		held := current()
		// a config base may stand among them, which a device files on its own time; the close reads each statement
		if held.GetVersion() < older.GetVersion()+2 || follower.State().Repo(sharedId) == nil {
			t.Fatalf("Ben's phone holds Ana's repo and its grant after %d at %d: %t", older.GetVersion(), held.GetVersion(),
				follower.State().Repo(sharedId) != nil)
		}

		// what answers Ben's phone holds the log as it was before both
		withholder := newUserStart4Withholder(core.Identity().ClientId)
		api := world.T3().Api()
		api.SetApiHook(withholder.hook)
		defer api.SetApiHook(nil)
		withholder.withhold(older)
		if err := follower.CatchUp(ctx); err != nil {
			t.Fatalf("Ben's phone asks the log that went back: %v", err)
		}
		if cut, _ := withholder.counts(); cut == 0 {
			t.Fatal("nothing told Ben's phone where the older log ends")
		}
		quiet("at the first look at a log that may only be behind")

		confirm := sidecar.DefaultConfigClientSettings().RollbackConfirmInterval
		bensClock.SetSkew(confirm)
		select {
		case alarm := <-alarms:
			mine, shown := &bridge.AuthPin{}, &bridge.AuthPin{}
			if err := proto.Unmarshal(alarm.FirstEvidence, mine); err != nil {
				t.Fatal(err)
			}
			if err := proto.Unmarshal(alarm.SecondEvidence, shown); err != nil {
				t.Fatal(err)
			}
			if alarm.HeadAlarm != string(sidecar.SidecarHeadAlarmRollback) || !proto.Equal(mine, held) || !proto.Equal(shown, older) {
				t.Fatalf("Ben's phone alarmed %q of the log at %d and %d, not of a rollback from %d to %d",
					alarm.HeadAlarm, mine.GetVersion(), shown.GetVersion(), held.GetVersion(), older.GetVersion())
			}
		case <-time.After(30 * time.Second):
			t.Fatal("Ben's phone raised no alarm that the log went back")
		}
		if pin := follower.Pin(); !proto.Equal(pin, held) {
			t.Fatalf("Ben's phone stands at %d, not at the %d it holds", pin.GetVersion(), held.GetVersion())
		}
		over := run.Disturb(t, world, 0, 2, userLostPush(1, repoId))
		if result := writeUserStart4Plan(ctx, t, benPhone.app, sdkRepo, after); !result.Ok {
			t.Fatalf("Ben's change while the log is older: %s %s", result.Code, result.Message)
		}
		over()
		reads(after)
		bensClock.SetSkew(2 * confirm)
		if err := follower.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		quiet("a second time")

		// the log is whole again
		over = run.Disturb(t, world, 1, 2, sidecart3.T3ApiFault{Method: http.MethodGet, PathPrefix: "/network/config/projection", Status: run.faultStatus(2),
			Count: 1, Match: userAskedBy(core.Identity().ClientId)})
		withholder.release()
		share()
		current()
		over()
		quiet("of a log that is whole again")

		closing.Plant(capture, "plan", before)
		closing.Plant(capture, "plan at the end", after)
		closing.Screens().Says("ben's phone", "plan", after)
		closing.expect(&caseNetwork{
			network: team.T3Network, client: ana.Follower().Client(), reached: true,
			deviceNames: map[sidecar.Id]string{
				ana.Sidecar().Identity().SidecarId: "ana's laptop", ben.Sidecar().Identity().SidecarId: "ben's laptop",
				core.Identity().SidecarId: "ben's phone",
			},
			files: []*caseRepoFile{{repo: anaFiles.Repo(repoId), path: "plan.md", versions: []*caseFileWrite{
				{deviceName: "ana's laptop", byteCount: len(before)}, {deviceName: "ben's phone", byteCount: len(after)},
			}}},
			statements: []string{
				"repo_create(directory) by ana's laptop", "member_admit by ana's laptop", "sidecar_admit by ana's laptop",
				"repo_create by ana's laptop", "repo_grant by ana's laptop", "sidecar_admit by ben's laptop",
				"repo_create by ana's laptop", "repo_grant by ana's laptop", "repo_create by ana's laptop", "repo_grant by ana's laptop",
			},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
