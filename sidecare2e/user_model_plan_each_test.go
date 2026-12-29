//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A plan's login stays on the device where its person signed in (DESIGN-COMPUTE.md 30.6), so somebody with several devices
// signs in on each of them, as the same person of the company.
package sidecare2e

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The plans of views that somebody is signed in to: a list also has a row for each plan that can be connected.
func userPlanLogins(views []*sidecar.PlanView) []*sidecar.PlanView {
	return slices.DeleteFunc(slices.Clone(views), func(view *sidecar.PlanView) bool { return view.State == sidecar.PlanStateNone })
}

// Signs the person in to planId in the app of each device that has no login of it, and waits until each has its own.
func (self *userPlanWorld) signInEach(t testing.TB, ctx context.Context, planId string, devices ...*userPlanDevice) {
	t.Helper()
	for _, device := range devices {
		views, err := device.Sidecar().PlanViews(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(userPlanLogins(views), func(view *sidecar.PlanView) bool { return view.Id == planId }) {
			continue
		}
		self.signInApp(t, ctx, device.app(t, ctx), planId, self.companies.name)
	}
	awaitUserPlan(t, ctx, planId, sidecar.ConnectionStateActive, devices...)
}

// Signs person in to planId in app: they take what the company receives, and answer its page in their own browser.
func (self *userPlanWorld) signInApp(t testing.TB, ctx context.Context, app *sdk.Sidecar, planId, person string) {
	t.Helper()
	// the app takes their yes only to a text it has shown them
	if notice := safetyRouteView(t, app, sidecar.PlanDisclosureId(planId)); notice.Summary == "" {
		t.Fatalf("the app's notice for %s says nothing: %+v", planId, notice)
	}
	if err := app.AckDisclosure(sidecar.PlanDisclosureId(planId)); err != nil {
		t.Fatalf("take %s's disclosure: %v", planId, err)
	}
	app.SetConnectHost(&userPlanHost{open: func(page *sidecar.PlanPresentation) (string, error) {
		if planId == sidecar.PlanIdGrok {
			return "", self.answerCode(ctx, page.Url, page.UserCode, person, "approve")
		}
		return "", self.approveBrowser(ctx, page.Url, person)
	}})
	if planId == sidecar.PlanIdGrok {
		app.Plans().AcceptGrokNotice()
	}
	if err := app.Plans().Connect(planId); err != nil {
		t.Fatalf("sign %s in to %s in the app: %v", person, planId, err)
	}
}

// device, an enclave or another person's, has no login of the plan whose login another device has as login, and no repo of
// the network has that login for it to read. Its question reaches no company.
func (self *userPlanWorld) requireNoLogin(t testing.TB, ctx context.Context, device *userPlanDevice, login sidecar.Id) {
	t.Helper()
	// an enclave may hold none at all, and says so
	if views, err := device.Sidecar().PlanViews(ctx); err == nil && len(userPlanLogins(views)) != 0 {
		t.Fatalf("%s lists a login: %s", device.Name, userPlanText(views))
	}
	requireUserPlanUnread(t, ctx, device, login)
	called := len(userPlanCalls(t, self.companies.chat)) + len(userPlanCalls(t, self.companies.grok))
	for _, model := range []string{userPlanChatGptModel, userPlanGrokModel} {
		if answer, err := device.ask(ctx, model, "Is there a plan here?"); err == nil || answer != "" {
			t.Fatalf("%s used %s: %q, %v", device.Name, model, answer, err)
		}
	}
	if now := len(userPlanCalls(t, self.companies.chat)) + len(userPlanCalls(t, self.companies.grok)); now != called {
		t.Fatalf("%s sent the companies %d calls", device.Name, now-called)
	}
}

// Waits until device, whose person ended its login or was removed, uses none: it lists none, or may hold none any more. A
// device that was removed has no state left to list one by.
func awaitUserPlanGone(t testing.TB, ctx context.Context, device *userPlanDevice) {
	t.Helper()
	userRecoveryWait(ctx, t, device.Name+" without a login", func() (bool, error) {
		views, err := device.Sidecar().PlanViews(ctx)
		if errors.Is(err, sidecar.ErrConnectionRefused) || errors.Is(err, sidecar.ErrDeviceSealRefused) {
			return true, nil
		}
		if err != nil && device.Sidecar().Status().State == sidecar.SidecarStateRevoked {
			return true, nil
		}
		if logins := userPlanLogins(views); err == nil && len(logins) != 0 {
			err = errors.New(userPlanText(logins))
		}
		return err == nil, err
	})
}

// The person's devices learn that they were removed, by the hint that each one's connection hands on. A login is in its
// device's own state alone (DESIGN-COMPUTE 30.6), so no store refuses it to one that has not heard. The team's directory
// ends a removed member's clients before the admin's device signs the removal, so a device can be refused before there is
// anything signed to read: it says that it is out, and never that a removal it did not read says so (DESIGN 5.6,
// D-CORE-29).
func (self *userPlanPerson) hearRemoval(t testing.TB, ctx context.Context) {
	t.Helper()
	for _, device := range self.devices {
		core := device.Sidecar()
		verified, err := core.VerifyRevocationClaim(ctx)
		if err != nil {
			t.Fatalf("%s did not judge its own removal: %v", device.Name, err)
		}
		status := core.Status()
		if isOut := !verified && status.State == sidecar.SidecarStateUnenrolled && status.Reason == sidecar.SidecarReasonRefused; !isOut &&
			(!verified || status.State != sidecar.SidecarStateRevoked) {
			t.Fatalf("%s stands at %s (%s) after its removal, verified: %t", device.Name, status.State, status.Reason, verified)
		}
	}
}

// device, a page or one that nobody signed in to ChatGPT on, asks OpenAI nothing and is given no answer.
func (self *userPlanWorld) requireNoChatGpt(t testing.TB, ctx context.Context, device *userPlanDevice) {
	t.Helper()
	called := len(userPlanCalls(t, self.companies.chat))
	if answer, err := device.ask(ctx, userPlanChatGptModel, "Is there a ChatGPT plan here?"); err == nil || answer != "" {
		t.Errorf("%s used ChatGPT: %q, %v", device.Name, answer, err)
	}
	if now := len(userPlanCalls(t, self.companies.chat)); now != called {
		t.Errorf("%s sent ChatGPT %d calls", device.Name, now-called)
	}
}
