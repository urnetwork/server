//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The Owner acknowledges the support disclosure in network settings. The
// tagged device verifies it at the signed config position before taking it.
func TestE2eUserSafe2SupportNetworkDisclosure(t *testing.T) {
	requireUserSdkFixture(t)
	runSafetyDisclosureWorld(t, func(ctx context.Context, t testing.TB, world *directComputeWorld) {
		const (
			id                   = sidecar.SupportDisclosureId
			version              = 2
			revision             = 1
			summary              = "The fixture support team reads what you send to support."
			configBasesPerMinute = 60
		)
		settings := DefaultWorldTeamSettings()
		settings.Name = "support-disclosure"
		settings.OwnerDeviceCount = 1
		settings.Tags = []string{"ci"}
		settings.OwnerDeviceSettings = world.configureDirectDevice
		settings.SidecarLimits["config_bases_per_min"] = configBasesPerMinute
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		// Team setup has just published its tagged ACL. The base limiter
		// allows a burst of one, with its next slot opening after one interval.
		nextBaseAt := time.Now().Add(time.Minute / configBasesPerMinute)
		owner := team.Owner.Devices()[0]
		vault, err := createWorldMemberVault(ctx, team.WorldNetwork)
		if err != nil {
			t.Fatal(err)
		}
		awaitWorldRepoKeys(t, ctx, world.World, team.WorldNetwork, vault)
		tagged, err := team.AddTagged(ctx, owner, "ci", 1)
		if err != nil {
			t.Fatal(err)
		}
		laptop, runner := owner.Sidecar(), tagged[0].Sidecar()
		laptopPolicy, _ := installUserModelRunnerPolicy(t, ctx, world, laptop, world.apiClient(), nil, world.clock)
		runnerPolicy, _ := installUserModelRunnerPolicy(t, ctx, world, runner, world.apiClient(), nil, world.clock)
		policy := world.fakePolicy.NewPolicy(2)
		policy.Direct.Providers = []*sidecar.ComputePolicyDirect{world.provider.PolicyDirect()}
		policy.Support = []byte(`{"host":"support.example","subprocessors":[]}`)
		notice := policy.Disclosure(id)
		notice.Version, notice.Revision, notice.GraceDays = version, revision, 0
		notice.Locales[0].Summary = summary
		notice.Locales[0].Exposed = []string{"The fixture support team can read the text and files you choose to send."}
		notice.Locales[0].Private = []string{"Other workspace data stays on your device."}
		signed, err := world.fakePolicy.Sign(policy, computetest.FakePolicySignerPolicy)
		if err != nil {
			t.Fatal(err)
		}
		publishSafetyRoutePolicy(ctx, t, world, signed, laptopPolicy, runnerPolicy)

		app := net6SdkApp(t, ctx, laptop, sidecar.DaemonComputeDisclosureMethods(nil))
		app.SetDisclosureLocale("en")
		shown := safetyRouteView(t, app, id)
		if shown.Version != version || shown.Revision != revision || shown.Locale != "en" ||
			shown.Summary != summary || !shown.Asks || shown.Scope != sidecar.ComputeDisclosureScopePerson ||
			shown.Acknowledged != 0 || shown.Covered || shown.Network != nil {
			t.Fatalf("the Owner's support disclosure before acknowledgment: %+v", shown)
		}
		check, err := runner.ComputeDisclosureCheck()
		if err != nil {
			t.Fatal(err)
		}
		var missing *sidecar.DisclosureRequiredError
		if err := check.Require(ctx, id, shown.Locale); !errors.As(err, &missing) ||
			missing.Scope != sidecar.ComputeDisclosureScopeNetwork || missing.Id != id ||
			missing.Version != version || missing.Summary != summary {
			t.Fatalf("the enrolled tagged device's missing support acknowledgment: %v", err)
		}
		if pin, err := runner.AckNetworkDisclosure(ctx, &sidecar.ComputeNetworkDisclosureAckArgs{
			Id: id, Version: shown.Version, Locale: shown.Locale, Revision: shown.Revision, Origin: sidecar.SidecarActConfirmed,
		}); pin != nil || !errors.Is(err, sidecar.ErrNetworkDisclosureRefused) {
			t.Fatalf("the tagged device attempted to give the network's support acknowledgment: %v, %v", pin, err)
		}

		select {
		case <-time.After(time.Until(nextBaseAt)):
		case <-ctx.Done():
		}
		if err := ctx.Err(); err != nil {
			t.Fatal(err)
		}
		ownerConfig := owner.Follower().Client()
		if err := ownerConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		before := ownerConfig.Pin().GetVersion()
		if err := app.AckNetworkDisclosure(id); err != nil {
			t.Fatalf("acknowledge the displayed support notice for the network: %v", err)
		}
		if err := ownerConfig.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		after := ownerConfig.Pin().GetVersion()
		if after <= before {
			t.Fatalf("the network acknowledgment did not advance config from %d: %d", before, after)
		}
		awaitUserModelRunnerPolicy(t, ctx, laptop, after)
		awaitUserModelRunnerPolicy(t, ctx, runner, after)
		disclosures, err := runner.ComputeNetworkDisclosures()
		if err != nil {
			t.Fatal(err)
		}
		entry, err := disclosures.Entry(ctx, id)
		if err != nil || entry == nil || !entry.Taken || !entry.Stands || entry.InGrace ||
			entry.Version != shown.Version || entry.Locale != shown.Locale || entry.Revision != shown.Revision ||
			entry.MemberId != owner.MemberId || entry.SidecarId != laptop.Identity().SidecarId ||
			entry.PinVersion < before || entry.PinVersion >= after || entry.SignedAtMs == 0 {
			t.Fatalf("the tagged device's verified network support acknowledgment: %+v, %v", entry, err)
		}
		runnerConfig := tagged[0].Follower().Client()
		chain, ok := runnerConfig.ChainAt(entry.PinVersion)
		if !ok {
			t.Fatalf("the tagged device did not retain the Owner's signing position %d", entry.PinVersion)
		}
		atSigning, err := runnerConfig.State().StateAt(&bridge.AuthPin{Version: entry.PinVersion, Chain: chain})
		if err != nil || atSigning.Member(entry.MemberId).GetRole() != bridge.MemberRole_MEMBER_ROLE_OWNER {
			t.Fatalf("the tagged device did not verify the signer's Owner role at %d: %v", entry.PinVersion, err)
		}
		verdict, err := check.Check(ctx, id)
		if err != nil || verdict.Scope != sidecar.ComputeDisclosureScopeNetwork ||
			verdict.Acknowledged != version || !verdict.Covered {
			t.Fatalf("the tagged device's support disclosure after consent: %+v, %v", verdict, err)
		}
		if view := safetyRouteView(t, app, id); view.Scope != sidecar.ComputeDisclosureScopePerson ||
			view.Covered || view.Acknowledged != 0 || view.Network == nil || *view.Network != *entry {
			t.Fatalf("the Owner's settings after network consent: %+v", view)
		}
		if err := app.AckDisclosure(id); err != nil {
			t.Fatalf("separately acknowledge the Owner's personal support notice: %v", err)
		}
		if view := safetyRouteView(t, app, id); view.Scope != sidecar.ComputeDisclosureScopePerson ||
			!view.Covered || view.Acknowledged != version || view.Network == nil || *view.Network != *entry {
			t.Fatalf("the Owner's settings after personal consent: %+v", view)
		}
		requireUserDirectCalls(t, world, 0)
	})
}
