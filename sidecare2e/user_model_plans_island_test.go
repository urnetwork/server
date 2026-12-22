//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// MODEL-7 on Community with no shared store, where each device is an island. Dana signs in on her laptop, her phone is
// offered nothing of that login and signs in for itself, each renews its own, and ending one leaves the other.
func TestE2eUserModel7Island(t *testing.T) {
	requireUserSdkFixture(t)
	executable := buildUserGatewayUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		var plans *userPlanWorld
		settings := DefaultUserVariantSettings(userVariantIsland)
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, nil, phone.settings,
				func(settings *sidecar.SidecarSettings) { plans.configure("", settings) })
			if err != nil {
				t.Fatalf("open the SDK app: %v", err)
			}
			return app
		}
		home := newUserVariantBase(t, settings)
		ctx, cancel := home.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		compute := attachComputeLedgerWorld(t, home.World)
		if err := compute.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		plans = newUserPlanWorld(t, ctx, newDirectComputeWorld(t, ctx, compute))
		home.SignUp(ctx, t)
		apps, islands := []*sdk.Sidecar{}, []*userPlanDevice{}
		for _, name := range []string{"dana-laptop", "dana-phone"} {
			app := home.AddPhone(ctx, t).app
			if mode := app.Core().StorageMode(); mode != sidecar.StorageModeIsland {
				t.Fatalf("%s keeps its content on %s", name, mode)
			}
			awaitUserPlanVault(ctx, t, name, app.Core(), makeUserPlanVault(ctx, t, app.Core(), home.Network.MemberId()))
			apps, islands = append(apps, app), append(islands, plans.installCore(t, ctx, name, app.Core(), nil))
		}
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

		// The phone signs in for itself: a second login at the company.
		connectUserPlanChatGpt(t, ctx, plans, phoneTerminal, plans.companies.name, "connect")
		awaitUserPlan(t, ctx, sidecar.PlanIdChatGpt, sidecar.ConnectionStateActive, laptop, phone)
		if grants := issuer.Oauth().Grants(); len(grants) != 2 || grants[0].Ended || grants[1].Ended {
			t.Fatalf("the company's logins for two islands: %+v", grants)
		}
		answer("with a login each", laptop, phone)

		// Each renews its own, and neither presents the other's token.
		renewed := userPlanRenewals(issuer)
		plans.lapsed(func() { answer("after its token lapsed", laptop, phone) })
		if count := userPlanRenewals(issuer) - renewed; count != 2 || len(issuer.Oauth().RepeatedPresentations()) != 0 {
			t.Fatalf("%d renewals for two logins, with %d tokens spent twice", count, len(issuer.Oauth().RepeatedPresentations()))
		}

		// Ending the laptop's login leaves the phone's.
		if err := apps[0].Plans().Disconnect(sidecar.PlanIdChatGpt); err != nil {
			t.Fatalf("end the laptop's login: %v", err)
		}
		grants := issuer.Oauth().Grants()
		if len(grants) != 2 || !grants[0].Ended || grants[0].EndReason != computetest.FakeOauthGrantRevoked || grants[1].Ended {
			t.Fatalf("the company's logins after the laptop's ended: %+v", grants)
		}
		if _, err := laptop.ask(ctx, userPlanChatGptModel, "Still there?"); err == nil {
			t.Fatal("the laptop used a login it ended")
		}
		answer("after the laptop's login ended", phone)
		if plans.authorizeCount.Load() != 0 || len(plans.provider.Calls()) != 0 {
			t.Fatal("a plan's call reached the broker")
		}
		plans.checkUnnamed(t)
		plans.checkTokens(t, map[string][]byte{})
	})
}

// Makes Dana's vault on the store core uses. The product has the step (RecordVault.Ensure), and no device runs it yet.
func makeUserPlanVault(ctx context.Context, t testing.TB, core *sidecar.Sidecar, memberId sidecar.Id) sidecar.Id {
	t.Helper()
	vault, err := core.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true})
	if err != nil {
		t.Fatalf("make Dana's vault: %v", err)
	}
	return vault.RepoId()
}

// Waits until a device reads its member's config from that vault.
func awaitUserPlanVault(ctx context.Context, t testing.TB, name string, core *sidecar.Sidecar, vault sidecar.Id) {
	t.Helper()
	userRecoveryWait(ctx, t, name+"'s read of Dana's vault", func() (bool, error) {
		config, err := core.MemberHarnessConfig()
		if err != nil {
			return false, err
		}
		read, err := config.Read(ctx)
		return err == nil && read.VaultId == vault, err
	})
}
