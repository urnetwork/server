//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-15 (QD-1773): what a member's plan login comes to when someone else removes them, and when they end it themselves.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's plan under one membership of hers after another, each of her two devices with a login of its own. Ben, an Admin,
// ends the first membership: her devices use their logins no more and the company hears nothing. She ends a login of each of
// the next three herself, by Leave, by Disconnect and by another account in its place, and the company ends that one alone.
// No device renews with one that was ended.
func TestE2eUserDec15(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "DEC-15", 4, "default")
	closing := newCaseClose(t, "DEC-15", nil)
	closing.leaveOut("a plan's call is no charge, and the case ends with none at URnetwork's provider or broker (requireUserDirectCalls)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each removal, Leave, Disconnect and change of account where it ends: on both devices and at the company", sidecartest.CaseCheckRecord)
	executable := buildUserGatewayUr(t)
	runUserReviewCompute(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		plans := newUserPlanWorld(t, ctx, world)
		team := plans.newTeam(t, ctx, "ending-team")
		ben := plans.enroll(t, ctx, team, "ben-admin", 1, nil)
		if _, err := team.SetAdmins(ctx, team.Owner.Devices()[0], []*WorldTeamMember{ben.member}); err != nil {
			t.Fatal(err)
		}
		if err := team.AwaitServerRole(ctx, ben.member, model.NetworkMemberRoleAdmin); err != nil {
			t.Fatal(err)
		}
		dana, err := world.NewPerson(ctx, "dana")
		if err != nil {
			t.Fatal(err)
		}
		if err := plans.companies.browser.AddPerson(userDec15Other); err != nil {
			t.Fatal(err)
		}
		ending := &userDec15{plans: plans, team: team, ben: ben, dana: dana, executable: executable, closing: closing}
		// Each login the company ended, once for each revocation it took.
		closing.Effects().Read(userDec15Ended, func(context.Context) ([]string, error) {
			ended := []string{}
			for _, presented := range ending.presentations() {
				if presented.Endpoint == computetest.FakeOauthEndpointRevocation && presented.Accepted {
					ended = append(ended, presented.GrantId)
				}
			}
			return ended, nil
		})

		// Ben removes three of her memberships below, of two devices each. The team's directory ends a member's clients before
		// his device signs the removal, so each may be refused before there is a signature that says why (DESIGN 5.6,
		// D-CORE-29).
		if err := closing.Surprises().Expect("Dana's devices are refused before her removal is signed", sidecartest.CaseSurpriseAlarm,
			"^"+string(sidecar.SidecarEventRefused)+"$", 0, 3*2); err != nil {
			t.Fatal(err)
		}

		// 1. Ben removes her.
		member := ending.join(t, ctx, "dana-removed")
		removed := ending.connect(t, ctx, member)
		qualification.at(t, ctx, plans, 0, member.devices[1])
		asked := ending.requests()
		for _, login := range removed {
			closing.Effects().Refused(userDec15Ended, login.Id)
		}
		ending.remove(t, ctx, member)
		ending.awaitGone(t, ctx, member.devices...)
		ending.requireUnused(t, ctx, member.devices...)
		ending.requireStands(t, removed...)
		if count := ending.requests() - asked; count != 0 {
			t.Fatalf("Dana's removal told the company something: %d requests", count)
		}

		// 2. She joins again and leaves by her own act on her laptop: its app shows what that ends before she says yes, which
		// is the login made there. The phone's stands and serves the phone until Ben removes the member who left.
		member = ending.join(t, ctx, "dana-leaves")
		old := ending.connect(t, ctx, member)
		qualification.at(t, ctx, plans, 1, member.devices[1])
		leaving := ending.leavingApp(t, ctx, member.devices[0]).Connections()
		since := len(ending.presentations())
		shown, err := leaving.LeavePlan()
		plan := &sidecar.ConnectionLeavePlan{}
		if err != nil || json.Unmarshal([]byte(shown), plan) != nil || len(plan.Connections) != 0 || len(plan.Plans) != 1 || plan.Plans[0].How != sidecar.PlanEndRevoked {
			t.Fatalf("what the app says leaving would end: %s, %v", shown, err)
		}
		if now := len(ending.presentations()); now != since || ending.grant(t, old[0].Id).Ended {
			t.Fatalf("the app told the company %d times of Dana's Leave before she said yes", now-since)
		}
		sayUserReview("laptop", "what leaving ends", shown, sidecar.PlanIdChatGpt, string(sidecar.PlanEndRevoked))
		answer, err := leaving.Leave(shown, false)
		left := &sidecar.ConnectionLeaving{}
		if err != nil || json.Unmarshal([]byte(answer), left) != nil || len(left.Plans) != 1 || !left.Plans[0].Revoked || !left.Plans[0].Deleted {
			t.Fatalf("Dana's Leave: %s, %v", answer, err)
		}
		sayUserReview("laptop", "what leaving ended", answer, sidecar.PlanIdChatGpt)
		ending.awaitGone(t, ctx, member.devices[0])
		ending.requireUnused(t, ctx, member.devices[0])
		ending.use(t, ctx, member.devices[1])
		ending.requireEnded(t, old[0], since)
		ending.remove(t, ctx, member)
		ending.awaitGone(t, ctx, member.devices...)
		ending.requireUnused(t, ctx, member.devices...)
		ending.requireStands(t, old[1])

		// Disconnect on the phone ends the phone's login, and the laptop goes on with its own.
		member = ending.join(t, ctx, "dana-disconnects")
		old = ending.connect(t, ctx, member)
		qualification.at(t, ctx, plans, 2, member.devices[0])
		app := member.devices[1].app(t, ctx)
		since = len(ending.presentations())
		if err := app.Plans().Disconnect(sidecar.PlanIdChatGpt); err != nil {
			t.Fatal(err)
		}
		if views := userPlanViews(t, app); len(views) != 0 {
			t.Fatalf("the phone's plans after Disconnect: %s", userPlanText(views))
		}
		ending.requireUnused(t, ctx, member.devices[1])
		ending.use(t, ctx, member.devices[0])
		ending.requireEnded(t, old[1], since)
		ending.remove(t, ctx, member)
		ending.requireStands(t, old[0])

		// Another account takes the login's place on the laptop alone, once she was shown both names. The phone goes on with
		// the first, and each renews its own.
		member = ending.join(t, ctx, "dana-replaces")
		old = ending.connect(t, ctx, member)
		since = len(ending.presentations())
		connectUserPlanChatGpt(t, ctx, plans, member.devices[0].terminal(t, ctx, executable), userDec15Other, "another")
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, member.devices...)
		qualification.at(t, ctx, plans, 3, member.devices[1])
		renewed := userPlanRenewals(plans.companies.browser)
		plans.lapsed(func() { ending.use(t, ctx, member.devices...) })
		if count := userPlanRenewals(plans.companies.browser) - renewed; count != 2 {
			t.Fatalf("the two devices renewed %d times, not once each", count)
		}
		ending.requireEnded(t, old[0], since)
		ending.requireStands(t, old[1])

		// Two logins for each of four memberships and the one that took another's place: her own three acts ended one each,
		// and Ben's removals none.
		grants := plans.companies.browser.Oauth().Grants()
		ended := 0
		for _, grant := range grants {
			if grant.Ended {
				ended++
			}
		}
		if len(grants) != 9 || ended != 3 || len(plans.companies.browser.Oauth().RepeatedPresentations()) != 0 {
			t.Fatalf("the company's logins in the end: %+v", grants)
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t)
		requireUserDirectCalls(t, world, 0)
		closing.finish(ctx, t)
		qualification.complete()
	}, closing.join)
}

// An effect of the case, by the company's id of the login.
const userDec15Ended = "a login ended at the company"

// Dana's other account at the company.
const userDec15Other = "dana-at-work"

// Dana's memberships in Ben's team and her account at the company.
type userDec15 struct {
	plans      *userPlanWorld
	team       *WorldTeam
	ben        *userPlanPerson
	dana       *WorldPerson
	executable string
	closing    *caseClose
}

// A fresh membership of Dana's, with two new devices.
func (self *userDec15) join(t testing.TB, ctx context.Context, name string) *userPlanPerson {
	t.Helper()
	return self.plans.join(t, ctx, self.team, self.dana, name, 2, nil)
}

// The device's app, over a daemon that also serves the person's connections and their Leave.
func (self *userDec15) leavingApp(t testing.TB, ctx context.Context, device *userPlanDevice) *sdk.Sidecar {
	t.Helper()
	hosted := func() []sidecar.DaemonNetwork {
		return []sidecar.DaemonNetwork{{NetworkId: device.Sidecar().Identity().NetworkId, Sidecar: device.Sidecar()}}
	}
	return net6SdkApp(t, ctx, device.Sidecar(), slices.Concat(userPlanMethods(ctx), sidecar.DaemonConnectionMethods(), sidecar.HarnessDaemonMethods(hosted)))
}

// Dana signs in at the terminal of her first device and in the app of her second, and each uses its own login. The
// company's side of them, in that order.
func (self *userDec15) connect(t testing.TB, ctx context.Context, member *userPlanPerson) []*computetest.FakeOauthGrant {
	t.Helper()
	count := len(self.plans.companies.browser.Oauth().Grants())
	connectUserPlanChatGpt(t, ctx, self.plans, member.devices[0].terminal(t, ctx, self.executable), self.plans.companies.name, "connect")
	self.plans.signInEach(t, ctx, sidecar.PlanIdChatGpt, member.devices...)
	self.use(t, ctx, member.devices...)
	grants := self.plans.companies.browser.Oauth().Grants()
	if len(grants) != count+len(member.devices) {
		t.Fatalf("the company's logins after Dana signed in: %+v", grants)
	}
	self.requireStands(t, grants[count:]...)
	return grants[count:]
}

// Each of devices asks the plan's model once.
func (self *userDec15) use(t testing.TB, ctx context.Context, devices ...*userPlanDevice) {
	t.Helper()
	for i, device := range devices {
		if err := self.plans.companies.chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"Forty", "-two boxes, on two shelves."},
			Usage: computetest.FakeInferenceUsage{InputTokens: 100, OutputTokens: 10}}); err != nil {
			t.Fatal(err)
		}
		const question, reply = "a question", "Forty-two boxes, on two shelves."
		text := fmt.Sprintf("How many boxes are in room %d?", i+1)
		self.closing.Plant(self.closing.currentCapture(), question, text)
		self.closing.Plant(self.closing.currentCapture(), "an answer", reply)
		self.closing.settings.Privacy.UnshownKindReasons[question] = "the case asks at the device's core, which gives back the answer alone"
		answer, err := device.ask(ctx, userPlanChatGptModel, text)
		if err != nil || answer != reply {
			t.Fatalf("%s's answer: %q, %v", device.Name, answer, err)
		}
		sayUserReview(device.Name, "the answer", answer, reply)
	}
}

// None of devices can use the login that ended or was withdrawn there, before its access token lapses or after, when only a
// renewal would do. None asks the company for anything.
func (self *userDec15) requireUnused(t testing.TB, ctx context.Context, devices ...*userPlanDevice) {
	t.Helper()
	asked := self.requests()
	refused := func(when string) {
		t.Helper()
		for _, device := range devices {
			if answer, err := device.ask(ctx, userPlanChatGptModel, "Can I still use it here?"); err == nil || answer != "" {
				t.Fatalf("%s still uses the login %s: %q, %v", device.Name, when, answer, err)
			}
		}
	}
	refused("at once")
	self.plans.lapsed(func() { refused("past its access token") })
	if count := self.requests() - asked; count != 0 {
		t.Fatalf("%d devices made %d requests of the company with no login", len(devices), count)
	}
}

// Ben removes the member, by his own act on his own device, and hers hear of it.
func (self *userDec15) remove(t testing.TB, ctx context.Context, member *userPlanPerson) {
	t.Helper()
	if _, err := self.team.RemoveMember(ctx, self.ben.member, self.ben.devices[0].T3Device, member.member); err != nil {
		t.Fatal(err)
	}
	// the logins are on the devices alone since they stay where she signed in (owner decision 1594), so no refused read of
	// her vault tells the devices, only the removal that the refusal of their credential carries
	hearUserPlanRemoval(t, ctx, member.devices...)
}

// Waits until none of devices uses a login.
func (self *userDec15) awaitGone(t testing.TB, ctx context.Context, devices ...*userPlanDevice) {
	t.Helper()
	for _, device := range devices {
		awaitUserPlanGone(t, ctx, device)
	}
}

// The company was never told to end any of logins.
func (self *userDec15) requireStands(t testing.TB, logins ...*computetest.FakeOauthGrant) {
	t.Helper()
	for _, login := range logins {
		if grant := self.grant(t, login.Id); grant.Ended {
			t.Fatalf("the company ended a login that Dana did not: %+v", grant)
		}
	}
}

// The company ended old by the one revocation presented since then, and was shown nothing else of it.
func (self *userDec15) requireEnded(t testing.TB, old *computetest.FakeOauthGrant, since int) {
	t.Helper()
	if grant := self.grant(t, old.Id); !grant.Ended || grant.EndReason != computetest.FakeOauthGrantRevoked {
		t.Fatalf("the company still holds the old login: %+v", grant)
	}
	revoked := 0
	for _, presented := range self.presentations()[since:] {
		if presented.GrantId != old.Id {
			continue
		}
		if presented.Endpoint != computetest.FakeOauthEndpointRevocation || !presented.Accepted {
			t.Fatalf("a device showed the ended login's %s to %s at %s", presented.Kind, presented.Endpoint, presented.At.Format(time.TimeOnly))
		}
		revoked++
	}
	if revoked != 1 {
		t.Fatalf("the old login was revoked %d times, not once", revoked)
	}
	self.closing.Effects().Did(userDec15Ended, old.Id)
}

// The company's login id.
func (self *userDec15) grant(t testing.TB, id string) *computetest.FakeOauthGrant {
	t.Helper()
	grants := self.plans.companies.browser.Oauth().Grants()
	i := slices.IndexFunc(grants, func(grant *computetest.FakeOauthGrant) bool { return grant.Id == id })
	if i < 0 {
		t.Fatalf("the company has no login %s", id)
	}
	return grants[i]
}

// Every token the company was shown, in order.
func (self *userDec15) presentations() []*computetest.FakeOauthPresentation {
	return self.plans.companies.browser.Oauth().Presentations()
}

// How many requests of any kind reached the company.
func (self *userDec15) requests() int {
	return len(self.plans.companies.browser.Requests()) + len(self.plans.companies.chat.Requests())
}
