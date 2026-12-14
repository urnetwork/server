//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

import (
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// A tagged device derives its own salt from the enrolled device's local
// store. Reopening the device restores that salt under the same provider.
func TestComputeTeeTaggedDeviceKeepsSeparateCacheSalt(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		settings := DefaultWorldTeamSettings()
		settings.OwnerDeviceCount = 1
		settings.SidecarLimits["config_bases_per_min"] = 6000
		team, err := world.AddTeamNetwork(ctx, settings)
		if err != nil {
			t.Fatal(err)
		}
		owner := team.Owner.Devices()[0]
		tagged, err := team.AddTagged(ctx, owner, settings.Tags[0], 1)
		if err != nil {
			t.Fatal(err)
		}
		runner := tagged[0]
		tagId, exists := team.TagId(settings.Tags[0])
		admission := runner.Follower().Client().Authority().Admission(runner.Sidecar().Identity().SidecarId)
		if !exists || admission == nil || len(admission.TagIds) != 1 || admission.TagIds[0] != tagId || admission.MemberId != (sidecar.Id{}) {
			t.Fatal("the runner does not have the team's tagged admission")
		}
		read := func(device *sidecart3.T3Device, provider string) (string, sidecar.InferCacheSecretSource) {
			secret, err := device.Sidecar().InferCacheSecret()
			if err != nil {
				t.Fatal(err)
			}
			key, err := secret.Secret(ctx)
			if err != nil {
				t.Fatal(err)
			}
			line, err := key.TeeSaltLine(provider)
			if err != nil {
				t.Fatal(err)
			}
			return line, key.Source()
		}
		ownerLine, _ := read(owner, "fixture")
		runnerLine, source := read(runner, "fixture")
		otherProviderLine, _ := read(runner, "otherfixture")
		if source != sidecar.InferCacheSecretOwn || runnerLine == ownerLine || runnerLine == otherProviderLine {
			t.Fatalf("tagged device cache salt source %q or salt separation failed", source)
		}
		if err := runner.Restart(ctx); err != nil {
			t.Fatal(err)
		}
		if restored, source := read(runner, "fixture"); restored != runnerLine || source != sidecar.InferCacheSecretOwn {
			t.Fatalf("tagged device did not restore its cache salt, source %q", source)
		}
	})
}
