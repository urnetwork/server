//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// DEC-15 (QD-1773): what a member's plan login comes to when someone else removes them, and when they end it themselves.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// Dana's plan login under one membership of hers after another. Ben, an Admin, ends the first: her devices lose the
// shared copy and the company hears nothing. She ends the next three herself, by Leave, Disconnect and Replace, and the
// company ends each old login. No device renews with one that was ended.
func TestE2eUserDec15(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "DEC-15", 4, "default")
	closing := newCaseClose(t, "DEC-15", nil)
	closing.leaveOut("a plan's call is no charge, and the case ends with none at URnetwork's provider or broker (requireUserDirectCalls)", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads each removal, Leave, Disconnect and Replace where it ends: on both devices and at the company", sidecartest.CaseCheckRecord)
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

		// 1. Ben removes her.
		member := ending.join(t, ctx, "dana-removed")
		removed := ending.connect(t, ctx, member)
		shared := userPlanLogin(t, ctx, member.devices[1], sidecar.PlanIdChatGpt)
		qualification.at(t, ctx, plans, 0, member.devices[1])
		asked := ending.requests()
		closing.Effects().Refused(userDec15Ended, removed.Id)
		ending.remove(t, ctx, member)
		for _, device := range member.devices {
			var body bytes.Buffer
			userRecoveryWait(ctx, t, device.Name+" cut off from the shared copy", func() (bool, error) {
				body.Reset()
				_, err := device.Sidecar().EvsClient().Repo(shared).ReadHead(ctx, &sidecar.EvsReadArgs{Path: "connection.json", Fresh: true, MaxByteCount: 1024 * 1024}, &body)
				return err != nil && body.Len() == 0, errors.New("the copy still opens")
			})
		}
		ending.requireUnused(t, ctx, member)
		if grant := ending.grant(t, removed.Id); grant.Ended || ending.requests() != asked {
			t.Fatalf("Dana's removal told the company something: %+v, %d requests", grant, ending.requests()-asked)
		}

		// 2. She joins again and leaves by her own act: her app shows what that ends before she says yes. Ben's removal of
		// the member who left follows it.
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
		if now := len(ending.presentations()); now != since || ending.grant(t, old.Id).Ended {
			t.Fatalf("the app told the company %d times of Dana's Leave before she said yes", now-since)
		}
		sayUserReview("laptop", "what leaving ends", shown, sidecar.PlanIdChatGpt, string(sidecar.PlanEndRevoked))
		answer, err := leaving.Leave(shown, false)
		left := &sidecar.ConnectionLeaving{}
		if err != nil || json.Unmarshal([]byte(answer), left) != nil || len(left.Plans) != 1 || !left.Plans[0].Revoked || !left.Plans[0].Deleted {
			t.Fatalf("Dana's Leave: %s, %v", answer, err)
		}
		sayUserReview("laptop", "what leaving ended", answer, sidecar.PlanIdChatGpt)
		ending.awaitGone(t, ctx, member)
		ending.requireUnused(t, ctx, member)
		ending.requireEnded(t, old, since)
		ending.remove(t, ctx, member)

		// Disconnect, from the device that did not sign in: any of hers ends the whole login.
		member = ending.join(t, ctx, "dana-disconnects")
		old = ending.connect(t, ctx, member)
		qualification.at(t, ctx, plans, 2, member.devices[0])
		app := member.devices[1].app(t, ctx)
		since = len(ending.presentations())
		if err := app.Plans().Disconnect(sidecar.PlanIdChatGpt); err != nil {
			t.Fatal(err)
		}
		ending.awaitGone(t, ctx, member)
		if views := userPlanViews(t, app); len(views) != 0 {
			t.Fatalf("the phone's plans after Disconnect: %s", userPlanText(views))
		}
		ending.requireUnused(t, ctx, member)
		ending.requireEnded(t, old, since)
		ending.remove(t, ctx, member)

		// Replace: both devices go on with the new login, and each renews with nothing of the old one.
		member = ending.join(t, ctx, "dana-replaces")
		old = ending.connect(t, ctx, member)
		generation := ending.generation(t, ctx, member.devices[1])
		since = len(ending.presentations())
		connectUserPlanChatGpt(t, ctx, plans, member.devices[0].terminal(t, ctx, executable), plans.companies.name, "replace")
		for _, device := range member.devices {
			userRecoveryWait(ctx, t, device.Name+" with the new login", func() (bool, error) {
				now, err := ending.readGeneration(ctx, device)
				if err == nil && now <= generation {
					err = errors.New("the login is still the old one")
				}
				return err == nil, err
			})
		}
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, member.devices...)
		qualification.at(t, ctx, plans, 3, member.devices[1])
		renewed := userPlanRenewals(plans.companies.browser)
		plans.lapsed(func() { ending.use(t, ctx, member) })
		if count := userPlanRenewals(plans.companies.browser) - renewed; count != 1 {
			t.Fatalf("the two devices renewed the new login %d times, not once between them", count)
		}
		ending.requireEnded(t, old, since)

		// Four logins and the one that replaced the last: her own three acts ended three, and Ben's removals none.
		grants := plans.companies.browser.Oauth().Grants()
		ended := 0
		for _, grant := range grants {
			if grant.Ended {
				ended++
			}
		}
		if len(grants) != 5 || ended != 3 || ending.grant(t, removed.Id).Ended || len(plans.companies.browser.Oauth().RepeatedPresentations()) != 0 {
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

// Dana signs in at the terminal of her first device, and both devices use the login. The company's side of it.
func (self *userDec15) connect(t testing.TB, ctx context.Context, member *userPlanPerson) *computetest.FakeOauthGrant {
	t.Helper()
	count := len(self.plans.companies.browser.Oauth().Grants())
	connectUserPlanChatGpt(t, ctx, self.plans, member.devices[0].terminal(t, ctx, self.executable), self.plans.companies.name, "connect")
	awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, member.devices...)
	self.use(t, ctx, member)
	grants := self.plans.companies.browser.Oauth().Grants()
	if len(grants) != count+1 || grants[count].Ended {
		t.Fatalf("the company's logins after Dana signed in: %+v", grants)
	}
	return grants[count]
}

// Each of her devices asks the plan's model once.
func (self *userDec15) use(t testing.TB, ctx context.Context, member *userPlanPerson) {
	t.Helper()
	for i, device := range member.devices {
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

// Neither device can use the ended or withdrawn login, before its access token lapses or after, when only a renewal
// would do. Neither asks the company for anything.
func (self *userDec15) requireUnused(t testing.TB, ctx context.Context, member *userPlanPerson) {
	t.Helper()
	asked := self.requests()
	refused := func(when string) {
		t.Helper()
		for _, device := range member.devices {
			if answer, err := device.ask(ctx, userPlanChatGptModel, "Can I still use it here?"); err == nil || answer != "" {
				t.Fatalf("%s still uses the login %s: %q, %v", device.Name, when, answer, err)
			}
		}
	}
	refused("at once")
	self.plans.lapsed(func() { refused("past its access token") })
	if count := self.requests() - asked; count != 0 {
		t.Fatalf("%s's devices made %d requests of the company with no login", member.member.Name, count)
	}
}

// Ben removes the member, by his own act on his own device.
func (self *userDec15) remove(t testing.TB, ctx context.Context, member *userPlanPerson) {
	t.Helper()
	if _, err := self.team.RemoveMember(ctx, self.ben.member, self.ben.devices[0].T3Device, member.member); err != nil {
		t.Fatal(err)
	}
}

// Waits until neither device lists a plan.
func (self *userDec15) awaitGone(t testing.TB, ctx context.Context, member *userPlanPerson) {
	t.Helper()
	for _, device := range member.devices {
		userRecoveryWait(ctx, t, device.Name+" without the login", func() (bool, error) {
			views, err := device.Sidecar().PlanViews(ctx)
			if err == nil && len(views) != 0 {
				err = errors.New(userPlanText(views))
			}
			return err == nil, err
		})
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

// The generation of the login device reads.
func (self *userDec15) readGeneration(ctx context.Context, device *userPlanDevice) (uint64, error) {
	store, err := device.Sidecar().PlanStore()
	if err != nil {
		return 0, err
	}
	entry, err := store.Get(ctx, sidecar.PlanIdChatGpt)
	if err != nil {
		return 0, err
	}
	if len(entry.Connection.Tokens) != 1 {
		return 0, errors.New("the login holds no token")
	}
	return entry.Connection.Tokens[0].Generation, nil
}

// readGeneration of a login that stands.
func (self *userDec15) generation(t testing.TB, ctx context.Context, device *userPlanDevice) uint64 {
	t.Helper()
	generation, err := self.readGeneration(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	return generation
}
