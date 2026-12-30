//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TEAM-4's rules on a computer that was away for longer than the log goes back (DESIGN-UI TM7, D-UI-101).

package sidecare2e

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// TEAM-4, the office computer that was off for months. Ana, the Team's owner, let its people reach one port of each
// other's devices. The computer was off as she opened another, and it stays off until the log no longer goes back to
// what it knew. On again it takes the rules as they are, and its app tells Ana so: who signed them, and that people reach
// the other port now, which it never saw anybody change. Her phone, which was on, tells her nothing. Once she has looked
// at it, it is gone on the computer too, also after its next start.
func TestE2eUserTeam4RulesTaken(t *testing.T) {
	run := newUserVariantRun(t, "TEAM-4", userVariantHosted)
	closing := newCaseClose(t, "TEAM-4", nil)
	settings := DefaultUserVariantSettings(run.Variant)
	settings.Configure = append(settings.Configure, closing.join, allowUserNetSaves)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), caseBound("TEAM-4"))
		defer cancel()
		acme := newUserNetTeam(ctx, t, world, closing, "acme")
		ana := acme.owner(ctx, t, "ana")
		ben := acme.join(ctx, t, "ben", bridge.MemberRole_MEMBER_ROLE_MEMBER)
		office := ana.computer(ctx, t, "office")
		const before, opened = 8080, 5432
		reach := func(port int) string {
			return fmt.Sprintf(`{ "src": ["autogroup:member"], "dst": ["autogroup:member"], "allow": ["dial"], "ip": ["tcp:%d"] }`, port)
		}
		acme.savePolicy(ctx, t, userNetPolicy(t, false, []string{reach(before)}), office)

		// 1. The computer is off. Ana opens the port, and changes the rules twice more. A chaos run loses api's answer to one.
		office.Stop()
		desk := acme.desk().Follower().Client()
		known := desk.Pin().GetVersion()
		disturbed := run.Disturb(t, world.World, 0, 1, userLostConfigBase())
		wide := userNetPolicy(t, false, []string{reach(before), reach(opened)})
		for range 3 {
			acme.savePolicy(ctx, t, wide)
		}
		disturbed()
		// A saved policy keeps the fold of the base before it, and the log goes back to there (§7.9's retention row). A day on
		// an admin's device folds through its end.
		folded, err := desk.ConfirmedWriter().PublishBase(ctx, true)
		if err != nil {
			t.Fatalf("fold the Team's log: %v", err)
		}
		hearUserNetLog(ctx, t, closing, desk)
		// the phones are on, and hold all of it before it is shortened
		for name, person := range map[string]*userNetPerson{"ana": ana, "ben": ben} {
			follower, err := person.Phone.app.Core().ConfigFollower().WaitStanding(ctx)
			if err != nil {
				t.Fatalf("%s's phone follows the Team's log: %v", name, err)
			}
			if _, err := follower.WaitFor(ctx, folded.GetVersion()); err != nil {
				t.Fatalf("%s's phone reads the rules: %v", name, err)
			}
		}
		// the taskworker's pass of a month later leaves the log from the base before the newest on
		sequencer, err := model.CurrentWorkerConfigLogSequencer()
		if err != nil {
			t.Fatal(err)
		}
		retention := model.DefaultConfigLogRetentionSettings()
		kept, err := sequencer.RetainNetwork(ctx, server.Id(acme.networkId()), time.Now().Add(retention.KeepAfterNewerBase+24*time.Hour), retention)
		if err != nil || kept.DeletedCount == 0 {
			t.Fatalf("shorten the log: %+v, %v", kept, err)
		}
		if kept.Point <= known+1 {
			t.Fatalf("the log goes back to %d, and the computer that is off knows it through %d", kept.Point, known)
		}

		// 2. The computer is on again, and its app says what it took.
		office.Start(ctx, t)
		office.AwaitConfig(ctx, t, desk.Pin().GetVersion())
		// Her apps are signed in to her account, each through an api of its own, as every page of them asks: to anybody else
		// they show nothing. The space of her phone has its client's token alone.
		account := userSdkAccountApi(ctx, t, ana.Phone.space, ana.Phone.root)
		page := openHomeDesktop(ctx, t, office).OpenTeamRulesViewController(account)
		defer page.Close()
		page.Start()
		var taken *sdk.SidecarTeamRulesTaken
		ana.sees(ctx, t, "office", "the rules it took", func() (string, error) {
			snapshot := page.GetSnapshot()
			if taken = snapshot.Taken; taken == nil {
				return "", fmt.Errorf("the page says nothing of them, read as %+v", snapshot.Read)
			}
			if !taken.Compared {
				// the computer compares them just after they are in force, and an open page reads again only a minute later
				page.Refresh()
			}
			text, err := json.Marshal(taken)
			return string(text), err
		}, `"compared":true`, fmt.Sprint(opened))
		deskId := acme.desk().Sidecar().Identity().SidecarId.String()
		if taken.MoreCount != 0 || taken.Gains.Len() == 0 || taken.SignedBy == nil || taken.SignedBy.DeviceId != deskId ||
			taken.BeforeMillis == 0 || taken.TakenMillis < taken.BeforeMillis {
			t.Fatalf("the computer says of the rules it took: %+v", taken)
		}

		// Her phone saw each change.
		phone := ana.Phone.app.OpenTeamRulesViewController(userSdkAccountApi(ctx, t, ana.Phone.space, ana.Phone.root))
		defer phone.Close()
		phone.Start()
		userRecoveryWait(ctx, t, "the rules on Ana's phone", func() (bool, error) {
			read := phone.GetSnapshot().Read
			return read.State == sdk.SidecarReadContent, fmt.Errorf("they are read as %+v", read)
		})
		if told := phone.GetSnapshot().Taken; told != nil {
			t.Fatalf("Ana's phone, which was on, says that it took rules: %+v", told)
		}

		// 3. She has looked at it, and the computer doesn't say it again.
		gone := func(page *sdk.SidecarTeamRulesViewController, when string) {
			t.Helper()
			userRecoveryWait(ctx, t, "the page without them "+when, func() (bool, error) {
				snapshot := page.GetSnapshot()
				return snapshot.Read.State == sdk.SidecarReadContent && snapshot.HasPolicy && snapshot.Taken == nil, fmt.Errorf("it says %+v", snapshot.Taken)
			})
		}
		page.SeeRulesTaken(taken.Key)
		gone(page, "after her look")
		page.Close()
		office.Stop()
		office.Start(ctx, t)
		again := openHomeDesktop(ctx, t, office).OpenTeamRulesViewController(account)
		defer again.Close()
		again.Start()
		gone(again, "after the next start")

		closing.expect(acme.expected())
		closing.finish(ctx, t)
	})
	run.Complete()
}
