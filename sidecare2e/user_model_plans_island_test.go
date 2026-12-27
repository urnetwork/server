//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MODEL-7 on Community with no shared store: each device signs in to a plan for itself.

package sidecare2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Each device's own store. URnetwork's storage has no part in it, so an island reads on while that is away.
type userPlanIslandStore struct{ userPlanHostedStore }

// See userPlanStore.
func (self *userPlanIslandStore) readsOn() bool {
	return true
}

// Community's home with no shared store and Dana's devices in it, an island for each name, with the companies they use.
// The caller ends the context it answers when its case is done.
func newUserPlanIslands(t testing.TB, names ...string) (context.Context, context.CancelFunc, *userPlanWorld, []*sdk.Sidecar, []*userPlanDevice) {
	t.Helper()
	var plans *userPlanWorld
	opened := 0
	settings := DefaultUserVariantSettings(userVariantIsland)
	settings.Configure = append(settings.Configure, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
	if closing := caseCloseRunning.Load(); closing != nil {
		settings.Configure = append(settings.Configure, closing.join)
	}
	settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings,
			func(settings *sidecar.SidecarSettings) {
				plans.configure("", settings)
				plans.watchApp(names[opened], phone.settings.StateDir, settings)
				opened++
			})
		if err != nil {
			t.Fatalf("open the SDK app: %v", err)
		}
		return app
	}
	home := newUserVariantBase(t, settings)
	ctx, cancel := home.World.StepContext(t.Context(), 5*time.Minute)
	compute := attachComputeLedgerWorld(t, home.World)
	if err := compute.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	plans = newUserPlanWorld(t, ctx, newDirectComputeWorld(t, ctx, compute))
	plans.store = &userPlanIslandStore{userPlanHostedStore{world: home.World}}
	home.SignUp(ctx, t)
	apps, islands := []*sdk.Sidecar{}, []*userPlanDevice{}
	for _, name := range names {
		app := home.AddPhone(ctx, t).app
		if mode := app.Core().StorageMode(); mode != sidecar.StorageModeIsland {
			t.Fatalf("%s keeps its content on %s", name, mode)
		}
		apps, islands = append(apps, app), append(islands, plans.installCore(t, ctx, name, app.Core(), nil))
		// An island keeps a login's record once Dana turned format 2 on there.
		turnOnUserIslandFormat2(ctx, t, app, false, false)
		awaitUserFormat2(ctx, t, name, app.Core())
	}
	if closing := caseCloseRunning.Load(); closing != nil {
		sidecarIds := []sidecar.Id{}
		for _, app := range apps {
			sidecarIds = append(sidecarIds, app.Core().Identity().SidecarId)
		}
		closing.keepsItsOwnStore(home.Network, sidecarIds)
	}
	return ctx, cancel, plans, apps, islands
}

// MODEL-7 on Community with no shared store, where each device is an island. Dana signs in on her laptop, her phone is
// offered nothing of that login and signs in for itself, each renews its own, and ending one leaves the other.
func TestE2eUserModel7Island(t *testing.T) {
	requireUserSdkFixture(t)
	qualification := readUserPlanQualification(t, "MODEL-7", 1, "default")
	closing := newUserModelClose(t, "MODEL-7", userModelPlanPays, "a device's own call opens no chat, and the case reads that no store or log holds a token (checkTokens)")
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel, plans, apps, islands := newUserPlanIslands(t, "dana-laptop", "dana-phone")
		defer cancel()
		plans.closing = closing
		closing.plantSaid(nil, "Is anyone there?")
		laptop, phone := islands[0], islands[1]
		chat, issuer := plans.companies.chat, plans.companies.browser
		answer := func(when string, devices ...*userPlanDevice) {
			t.Helper()
			called := len(userPlanCalls(t, chat))
			exits := []*userPlanExit{}
			for _, device := range devices {
				if err := chat.Script(computetest.FakePlanTurn{Model: "judge", TextDeltas: []string{"Here."},
					Usage: computetest.FakeInferenceUsage{InputTokens: 9, OutputTokens: 1}}); err != nil {
					t.Fatal(err)
				}
				if text, err := device.ask(ctx, userPlanChatGptModel, "Is anyone there?"); err != nil || text != "Here." {
					t.Fatalf("%s %s: %q, %v", device.Name, when, text, err)
				}
				exits = append(exits, device.leaf.device)
			}
			requireUserPlanSources(t, chat, called, exits...)
		}

		laptopTerminal, phoneTerminal := laptop.terminal(t, ctx, executable), phone.terminal(t, ctx, executable)
		connectUserPlanChatGpt(t, ctx, plans, laptopTerminal, plans.companies.name, "connect")
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop)
		answer("after signing in", laptop)
		if views := phoneTerminal.planList(t, ctx); len(views) != 0 || len(userPlanViews(t, apps[1])) != 0 {
			t.Fatalf("the phone's island lists the laptop's login: %s", userPlanText(views))
		}
		if models := phoneTerminal.planRun(t, ctx, "models"); strings.Contains(models, userPlanChatGptModel) {
			t.Fatalf("the phone's island is offered the laptop's plan:\n%s", models)
		}
		called := len(userPlanCalls(t, chat))
		if _, err := phone.ask(ctx, userPlanChatGptModel, "Is anyone there?"); err == nil || len(userPlanCalls(t, chat)) != called {
			t.Fatalf("the phone's island used the laptop's login: %v", err)
		}

		// Each island's app made Dana's vault there by itself (SITE-6), and neither island reads the other's.
		vaults := []sidecar.Id{}
		for _, island := range islands {
			core := island.Sidecar()
			memberId, ok := sidecar.NewRecordAuthView(core.ConfigFollower().Client().State()).Member(core.Identity().SidecarId)
			if !ok {
				t.Fatalf("%s has no member on its own island", island.Name)
			}
			vault := makeUserPlanVault(ctx, t, core, memberId)
			awaitUserPlanVault(ctx, t, island.Name, core, vault)
			vaults = append(vaults, vault)
		}
		if vaults[0] == vaults[1] {
			t.Fatalf("Dana's vaults on the laptop's island and the phone's: %v", vaults)
		}

		// The phone signs in for itself: a second login at the company.
		connectUserPlanChatGpt(t, ctx, plans, phoneTerminal, plans.companies.name, "connect")
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop, phone)
		if grants := issuer.Oauth().Grants(); len(grants) != 2 || grants[0].Ended || grants[1].Ended {
			t.Fatalf("the company's logins for two islands: %+v", grants)
		}
		answer("with a login each", laptop, phone)
		qualification.at(t, ctx, plans, 0, laptop)

		// Each renews its own, and neither presents the other's token.
		renewed := userPlanRenewals(issuer)
		plans.lapsed(func() { answer("after its token lapsed", laptop, phone) })
		if count := userPlanRenewals(issuer) - renewed; count != 2 || len(issuer.Oauth().RepeatedPresentations()) != 0 {
			t.Fatalf("%d renewals for two logins, with %d tokens spent twice", count, len(issuer.Oauth().RepeatedPresentations()))
		}

		// Ending the laptop's login, at its terminal, leaves the phone's.
		if shown, err := laptopTerminal.planConverse(t, ctx, []userPlanStep{{prompt: "Disconnect chatgpt on all your devices?", answer: "y"}},
			"plan", "disconnect", "chatgpt"); err != nil || !strings.Contains(shown, "Disconnected chatgpt.") {
			t.Fatalf("ur plan disconnect chatgpt: %v\n%s", err, shown)
		}
		grants := issuer.Oauth().Grants()
		if len(grants) != 2 || !grants[0].Ended || grants[0].EndReason != computetest.FakeOauthGrantRevoked || grants[1].Ended {
			t.Fatalf("the company's logins after the laptop's ended: %+v", grants)
		}
		if _, err := laptop.ask(ctx, userPlanChatGptModel, "Still there?"); err == nil {
			t.Fatal("the laptop used a login it ended")
		}
		answer("after the laptop's login ended", phone)
		// The phone's ends in its app.
		if err := apps[1].Plans().Disconnect(sidecar.PlanIdChatGpt); err != nil {
			t.Fatalf("end the phone's login: %v", err)
		}
		if grants := issuer.Oauth().Grants(); len(grants) != 2 || !grants[1].Ended || grants[1].EndReason != computetest.FakeOauthGrantRevoked {
			t.Fatalf("the company's logins after the phone's ended: %+v", grants)
		}
		if plans.authorizeCount.Load() != 0 || len(plans.provider.Calls()) != 0 {
			t.Fatal("a plan's call reached the broker")
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t)
		plans.finishClose(ctx, t, map[[2]string][]string{{laptop.Name, userModelTerminalView}: {"Connect your chatgpt plan?", "Disconnected chatgpt."},
			{phone.Name, userModelTerminalView}: {"Connect your chatgpt plan?"}})
		qualification.complete()
	})
}
